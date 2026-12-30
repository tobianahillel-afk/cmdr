// Package studiocatalog implements CAP-STD-011 — Skill Composition, Dependencies and Preconditions
// conforming to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-011-skill-composition-dependencies-and-preconditions.md,
// OBJ-SKILL (cmdr-product-spec/05-domain-model/objects/skill.md), REQ-PROD-006, REQ-PROD-016,
// and REQ-OBJ-009.
//
// Core invariants:
//   - Skill composition != Workflow orchestration (no branches, retries, schedulers, or control-flow graphs).
//   - Referencing a Tool NEVER inherits Tool invocation permissions (ToolInvokePermissionsInherited = false).
//   - Missing required dependencies transition deterministically to dependency-missing/Partial with zero silent substitution.
//   - Denied or out-of-scope dependency metadata is strictly masked without revealing unauthorized target details.
//   - Settings provider/runtime compatibility context preserves explicit freshness and never fabricates compatibility.
//   - All 5 REQ-PROD-006 execution verbs remain permanently blocked with HTTP 400 execution-blocked.
package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxInMemoryCompositionAudit = 2048
	maxCompositionGraphDepth    = 32
	maxCompositionGraphNodes    = 256
)

// SkillCompositionState captures the 6 canonical CAP-STD-011 §14 functional states.
type SkillCompositionState string

const (
	CompositionStateComplete          SkillCompositionState = "complete"
	CompositionStatePartial           SkillCompositionState = "partial"
	CompositionStateDependencyMissing SkillCompositionState = "dependency-missing"
	CompositionStateIncompatible      SkillCompositionState = "incompatible"
	CompositionStateCycleCandidate    SkillCompositionState = "cycle-candidate"
	CompositionStateBlocked           SkillCompositionState = "blocked"
)

// SkillCompositionNode represents one typed, version-pinned node in a Skill composition graph (CAP-STD-011 §11, §16).
type SkillCompositionNode struct {
	NodeID              string `json:"node_id"`
	Kind                string `json:"kind"` // "skill", "tool", "provider", "runtime", "integration", "secret-reference"
	RefID               string `json:"ref_id"`
	PinnedVersion       string `json:"pinned_version,omitempty"`
	DisplayName         string `json:"display_name"`
	OwnerDisplay        string `json:"owner_display"`
	LifecycleState      string `json:"lifecycle_state,omitempty"`
	CanonicalState      string `json:"canonical_state"`
	Depth               int    `json:"depth"`
	Direct              bool   `json:"direct"`
	Transitive          bool   `json:"transitive"`
	Required            bool   `json:"required"`
	EffectiveRequired   bool   `json:"effective_required"`
	Status              string `json:"status"` // "resolved", "deprecated", "superseded", "missing", "incompatible-version", "unavailable", "cycle-candidate", "denied-masked", "stale", "degraded", "unknown"
	Masked              bool   `json:"masked"`
	MaskReason          string `json:"mask_reason,omitempty"`
	ToolInvokeInherited bool   `json:"tool_invoke_inherited"` // Always false
	Substituted         bool   `json:"substituted"`           // Always false
	InspectPath         string `json:"inspect_path,omitempty"`
}

// SkillCompositionEdge represents a directed dependency edge between parent/child nodes in a Skill composition graph.
type SkillCompositionEdge struct {
	FromNodeID          string   `json:"from_node_id"`
	ToNodeID            string   `json:"to_node_id"`
	DependencyType      string   `json:"dependency_type"` // "tool", "skill", "provider", "runtime", "integration", "secret-reference"
	PinnedVersion       string   `json:"pinned_version,omitempty"`
	Required            bool     `json:"required"`
	EffectiveRequired   bool     `json:"effective_required"`
	Direct              bool     `json:"direct"`
	Transitive          bool     `json:"transitive"`
	Depth               int      `json:"depth"`
	ViaPath             []string `json:"via_path,omitempty"`
	Purpose             string   `json:"purpose,omitempty"`
	Status              string   `json:"status"`
	Masked              bool     `json:"masked"`
	ToolInvokeInherited bool     `json:"tool_invoke_inherited"` // Always false
}

// SkillPreconditionItem projects a declared Skill precondition and its deterministic check status.
type SkillPreconditionItem struct {
	Text            string   `json:"text"`
	SatisfiedStatus string   `json:"satisfied_status"` // "declared", "missing-dependency-context", "incompatible", "unverified"
	LinkedRefs      []string `json:"linked_refs,omitempty"`
}

// SkillCompositionIncompatibility records an explicit dependency or constraint incompatibility (CAP-STD-011 §11, §22).
type SkillCompositionIncompatibility struct {
	Code           string                     `json:"code"`
	Kind           string                     `json:"kind"`
	RefID          string                     `json:"ref_id"`
	PinnedVersion  string                     `json:"pinned_version,omitempty"`
	Required       bool                       `json:"required"`
	Severity       string                     `json:"severity"` // "error", "warning"
	Reason         string                     `json:"reason"`
	ReplacementRef *ToolVersionReplacementRef `json:"replacement_ref,omitempty"` // Read-only hint; never auto-upgraded
}

// SkillSettingsProviderStatus projects Settings-owned provider/runtime freshness for Tools referenced by a Skill (§8, §18).
type SkillSettingsProviderStatus struct {
	RefID         string     `json:"ref_id"`
	Kind          string     `json:"kind"`
	ViaToolRef    string     `json:"via_tool_ref,omitempty"`
	SettingsOwner string     `json:"settings_owner"` // Always "Settings"
	HealthState   string     `json:"health_state"`   // "available", "degraded", "stale", "unavailable", "incompatible", "unauthorized", "unknown"
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	Masked        bool       `json:"masked"`
	Reason        string     `json:"reason"`
}

// SkillCompatibilityContext summarizes Settings dependency & runtime freshness context for a Skill composition.
type SkillCompatibilityContext struct {
	FreshnessVisible bool                          `json:"freshness_visible"`
	OverallStatus    string                        `json:"overall_status"` // "fresh", "degraded", "stale", "unavailable", "incompatible", "unauthorized", "unknown", "none-declared"
	Providers        []SkillSettingsProviderStatus `json:"providers"`
}

// SkillCompositionGraph is the typed, versioned CAP-STD-011 §16 composition projection.
// Invariants locked in MarshalJSON: composition != orchestration, Tool invoke permissions are never inherited,
// no silent substitution/upgrade, AI-free deterministic evaluation, and non-executable.
type SkillCompositionGraph struct {
	ParentSkillID                  string                            `json:"parent_skill_id"`
	ParentVersion                  string                            `json:"parent_version"`
	ParentDisplayName              string                            `json:"parent_display_name"`
	TenantID                       string                            `json:"tenant_id"`
	EnvironmentID                  string                            `json:"environment_id,omitempty"`
	ParentLifecycleState           SkillFunctionalState              `json:"parent_lifecycle_state"`
	CompositionState               SkillCompositionState             `json:"composition_state"`
	UIState                        string                            `json:"ui_state"` // "ready", "partial", "stale"
	Nodes                          []SkillCompositionNode            `json:"nodes"`
	Edges                          []SkillCompositionEdge            `json:"edges"`
	Preconditions                  []SkillPreconditionItem           `json:"preconditions"`
	Constraints                    SkillConstraints                  `json:"constraints"`
	Incompatibilities              []SkillCompositionIncompatibility `json:"incompatibilities,omitempty"`
	CycleCandidatePaths            [][]string                        `json:"cycle_candidate_paths,omitempty"`
	CompatibilityContext           SkillCompatibilityContext         `json:"compatibility_context"`
	MaskedDependencyCount          int                               `json:"masked_dependency_count"`
	CompositionIsNotOrchestration  bool                              `json:"composition_is_not_orchestration"`  // Always true
	WorkflowOrchestrationForbidden bool                              `json:"workflow_orchestration_forbidden"`  // Always true
	ToolInvokePermissionsInherited bool                              `json:"tool_invoke_permissions_inherited"` // Always false
	InheritedToolInvokePermissions []string                          `json:"inherited_tool_invoke_permissions"` // Always []
	Substituted                    bool                              `json:"substituted"`                       // Always false
	SilentUpgradePerformed         bool                              `json:"silent_upgrade_performed"`          // Always false
	IsExecutable                   bool                              `json:"is_executable"`                     // Always false
	DeterministicEvaluated         bool                              `json:"deterministic_evaluated"`           // Always true
	AIRequired                     bool                              `json:"ai_required"`                       // Always false
	DeploymentDeferredSTD4         bool                              `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                            `json:"correlation_id"`
	EvaluatedAt                    time.Time                         `json:"evaluated_at"`
}

// MarshalJSON locks all CAP-STD-011 non-orchestration, non-inheritance, and non-execution invariants.
func (g SkillCompositionGraph) MarshalJSON() ([]byte, error) {
	type alias SkillCompositionGraph
	safe := alias(g)
	safe.CompositionIsNotOrchestration = true
	safe.WorkflowOrchestrationForbidden = true
	safe.ToolInvokePermissionsInherited = false
	safe.InheritedToolInvokePermissions = []string{}
	safe.Substituted = false
	safe.SilentUpgradePerformed = false
	safe.IsExecutable = false
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// InspectSkillCompositionRequest requests Class 0 read-only composition graph inspection.
type InspectSkillCompositionRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	Version       string `json:"version,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only: avoids read-amplification flood on passive GET hydration
}

// ValidateSkillCompositionRequest runs Class 1 deterministic AI-free composition validation.
type ValidateSkillCompositionRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	Version       string `json:"version,omitempty"`
	AIEnabled     bool   `json:"ai_enabled"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only
}

// SkillCompositionValidationResult is the Class 1 CAP-STD-011 validation verdict.
type SkillCompositionValidationResult struct {
	SkillID                        string                 `json:"skill_id"`
	Version                        string                 `json:"version"`
	Valid                          bool                   `json:"valid"`
	CompositionState               SkillCompositionState  `json:"composition_state"`
	UIState                        string                 `json:"ui_state"`
	Graph                          *SkillCompositionGraph `json:"graph"`
	MissingDependencies            []string               `json:"missing_dependencies,omitempty"`
	IncompatibleDependencies       []string               `json:"incompatible_dependencies,omitempty"`
	CycleCandidatePaths            [][]string             `json:"cycle_candidate_paths,omitempty"`
	StaleContextRefs               []string               `json:"stale_context_refs,omitempty"`
	Issues                         []ValidationIssue      `json:"issues,omitempty"`
	DeterministicValidationUsed    bool                   `json:"deterministic_validation_used"`     // Always true
	AIUsed                         bool                   `json:"ai_used"`                           // Always false
	CorePathFunctionalWithAIOff    bool                   `json:"core_path_functional_with_ai_off"`  // Always true
	CompositionIsNotOrchestration  bool                   `json:"composition_is_not_orchestration"`  // Always true
	WorkflowOrchestrationForbidden bool                   `json:"workflow_orchestration_forbidden"`  // Always true
	ToolInvokePermissionsInherited bool                   `json:"tool_invoke_permissions_inherited"` // Always false
	InheritedToolInvokePermissions []string               `json:"inherited_tool_invoke_permissions"` // Always []
	Substituted                    bool                   `json:"substituted"`                       // Always false
	IsExecutable                   bool                   `json:"is_executable"`                     // Always false
	CorrelationID                  string                 `json:"correlation_id"`
	ValidatedAt                    time.Time              `json:"validated_at"`
}

// MarshalJSON locks all CAP-STD-011 deterministic, non-orchestration, and non-inheritance invariants.
func (r SkillCompositionValidationResult) MarshalJSON() ([]byte, error) {
	type alias SkillCompositionValidationResult
	safe := alias(r)
	safe.DeterministicValidationUsed = true
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	safe.CompositionIsNotOrchestration = true
	safe.WorkflowOrchestrationForbidden = true
	safe.ToolInvokePermissionsInherited = false
	safe.InheritedToolInvokePermissions = []string{}
	safe.Substituted = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// UpdateSkillCompositionDraftRequest performs Class 2 draft dependency/precondition/constraint editing.
// Explicit orchestration fields (Branches, Retries, Scheduler, ControlFlow, ExecutionOrder, Parallelism,
// ErrorFallbackGraph) are recognized SOLELY to reject Workflow orchestration attempts fail-closed (CAP-STD-011 §4, §25 Given 3).
type UpdateSkillCompositionDraftRequest struct {
	TenantRef             string                   `json:"tenant_ref"`
	EnvironmentID         string                   `json:"environment_id,omitempty"`
	SkillID               string                   `json:"skill_id"`
	ExpectedRevision      uint64                   `json:"expected_revision"`
	ToolDependencies      []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
	ClearToolDependencies bool                     `json:"clear_tool_dependencies,omitempty"`
	SkillDependencies     []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
	ClearSkillDeps        bool                     `json:"clear_skill_dependencies,omitempty"`
	Preconditions         []string                 `json:"preconditions,omitempty"`
	ClearPreconditions    bool                     `json:"clear_preconditions,omitempty"`
	Constraints           *SkillConstraints        `json:"constraints,omitempty"`
	Boundary              *SkillContractBoundary   `json:"boundary,omitempty"`
	RejectCycleCandidates bool                     `json:"reject_cycle_candidates,omitempty"`
	Reason                string                   `json:"reason"`
	CorrelationID         string                   `json:"correlation_id,omitempty"`

	// Forbidden Workflow orchestration payload fields — non-empty values ALWAYS fail closed with 400!
	Branches           []string `json:"branches,omitempty"`
	Retries            any      `json:"retries,omitempty"`
	Scheduler          string   `json:"scheduler,omitempty"`
	ControlFlow        string   `json:"control_flow,omitempty"`
	ExecutionOrder     []string `json:"execution_order,omitempty"`
	Parallelism        int      `json:"parallelism,omitempty"`
	ErrorFallbackGraph string   `json:"error_fallback_graph,omitempty"`
}

// SkillCompositionChangeDelta records exact added, removed, and changed dependency refs for §20 audit provenance.
type SkillCompositionChangeDelta struct {
	AddedRefs   []string `json:"added_refs,omitempty"`
	RemovedRefs []string `json:"removed_refs,omitempty"`
	ChangedRefs []string `json:"changed_refs,omitempty"`
}

// UpdateSkillCompositionDraftResult returns the updated draft Skill, exact §20 delta, and post-edit validation.
type UpdateSkillCompositionDraftResult struct {
	Skill                         *SkillDefinition                  `json:"skill"`
	Delta                         SkillCompositionChangeDelta       `json:"delta"`
	Validation                    *SkillCompositionValidationResult `json:"validation"`
	CompositionIsNotOrchestration bool                              `json:"composition_is_not_orchestration"`
	IsExecutable                  bool                              `json:"is_executable"`
	CorrelationID                 string                            `json:"correlation_id"`
	UpdatedAt                     time.Time                         `json:"updated_at"`
}

// SkillCompositionAuditRecord captures CAP-STD-011 §20 provenance for composition inspect/validate/update operations.
type SkillCompositionAuditRecord struct {
	EventID          string    `json:"event_id"`
	Action           string    `json:"action"` // "inspect-composition", "validate-composition", "update-composition"
	TenantID         string    `json:"tenant_id"`
	EnvironmentID    string    `json:"environment_id,omitempty"`
	SkillID          string    `json:"skill_id"`
	ParentVersion    string    `json:"parent_version"`
	ActorPrincipalID string    `json:"actor_principal_id"`
	Reason           string    `json:"reason"`
	AddedRefs        []string  `json:"added_refs,omitempty"`
	RemovedRefs      []string  `json:"removed_refs,omitempty"`
	ChangedRefs      []string  `json:"changed_refs,omitempty"`
	ValidationState  string    `json:"validation_state"`
	CorrelationID    string    `json:"correlation_id"`
	Timestamp        time.Time `json:"timestamp"`
}

// SkillCompositionService implements CAP-STD-011 (Skill Composition, Dependencies and Preconditions).
type SkillCompositionService struct {
	skillStore  SkillStore
	toolStore   ToolStore
	boundaries  *DependencyBoundaryService
	toolVersion *ToolVersionService
	now         func() time.Time

	mu    sync.RWMutex
	seq   uint64
	audit []SkillCompositionAuditRecord
}

// NewSkillCompositionService constructs a CAP-STD-011 service over durable SkillStore, ToolStore, and Settings boundaries.
func NewSkillCompositionService(skillStore SkillStore, toolStore ToolStore, boundaries *DependencyBoundaryService) *SkillCompositionService {
	return &SkillCompositionService{
		skillStore: skillStore,
		toolStore:  toolStore,
		boundaries: boundaries,
		now:        func() time.Time { return time.Now().UTC() },
	}
}

// WithToolVersionService attaches ToolVersionService for CAP-STD-006 version/replacement metadata interop.
func (s *SkillCompositionService) WithToolVersionService(tvs *ToolVersionService) *SkillCompositionService {
	if s != nil {
		s.toolVersion = tvs
	}
	return s
}

// WithClock overrides the service clock for deterministic testing.
func (s *SkillCompositionService) WithClock(fn func() time.Time) *SkillCompositionService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

func (s *SkillCompositionService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *SkillCompositionService) nextID(prefix string) string {
	if s == nil {
		return fmt.Sprintf("%s-%s-0", prefix, GenerateCorrelationID())
	}
	s.mu.Lock()
	s.seq++
	n := s.seq
	s.mu.Unlock()
	return fmt.Sprintf("%s-%s-%d", prefix, GenerateCorrelationID(), n)
}

func (s *SkillCompositionService) resolveCorr(raw string) (string, *ErrorEnvelope) {
	c := strings.TrimSpace(raw)
	if c == "" {
		return s.nextID("corr-std011"), nil
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(c) || len(c) > 128 || validateStoreIdentifier(c, "correlation_id") != nil {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", GenerateCorrelationID(), 400, false)
	}
	return c, nil
}

func validateCompositionReqEnv(auth AuthContext, rawEnv, corrID string) (string, *ErrorEnvelope) {
	reqEnv := strings.TrimSpace(rawEnv)
	if reqEnv == "" {
		return "", nil
	}
	if hasControlRune(rawEnv) || validateStoreIdentifier(reqEnv, "environment_id") != nil || isWildcardScopeSelector(reqEnv) || !EnvironmentVisibleToCaller(auth, reqEnv) {
		return "", NewError(ErrorCodeCrossScopeBlocked, "environment scope is invalid or not authorized for caller", corrID, 403, false)
	}
	return reqEnv, nil
}

func (s *SkillCompositionService) appendAudit(rec SkillCompositionAuditRecord) {
	if s == nil {
		return
	}
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	if containsPotentialSecretLiteral(rec.Reason) || hasControlRune(rec.Reason) {
		rec.Reason = "[REDACTED]"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audit) >= maxInMemoryCompositionAudit {
		copy(s.audit, s.audit[1:])
		s.audit[len(s.audit)-1] = rec
		return
	}
	s.audit = append(s.audit, rec)
}

// Permanent REQ-PROD-006 execution guards across all 5 verbs.
func (s *SkillCompositionService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill composition governance cannot execute tools or skills (REQ-PROD-006)", s.nextID("corr-std011"), 400, false)
}
func (s *SkillCompositionService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill composition governance cannot execute tools or skills (REQ-PROD-006)", s.nextID("corr-std011"), 400, false)
}
func (s *SkillCompositionService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill composition governance cannot execute tools or skills (REQ-PROD-006)", s.nextID("corr-std011"), 400, false)
}
func (s *SkillCompositionService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill composition governance cannot execute tools or skills (REQ-PROD-006)", s.nextID("corr-std011"), 400, false)
}
func (s *SkillCompositionService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Skill composition governance cannot execute tools or skills (REQ-PROD-006)", s.nextID("corr-std011"), 400, false)
}

var forbiddenOrchestrationDirectives = []string{
	"workflow_graph:",
	"retry_policy:",
	"cron_schedule:",
	"branch_on:",
	"control_flow:",
	"parallel_fanout",
	"auto_retry",
	"dag_scheduler",
}

func detectOrchestrationViolation(text string) (string, bool) {
	low := strings.ToLower(strings.TrimSpace(text))
	if low == "" {
		return "", false
	}
	for _, kw := range forbiddenOrchestrationDirectives {
		if strings.Contains(low, kw) {
			return kw, true
		}
	}
	return "", false
}

func validateNoOrchestrationInUpdate(req UpdateSkillCompositionDraftRequest, corrID string) *ErrorEnvelope {
	if len(req.Branches) > 0 || req.Retries != nil || strings.TrimSpace(req.Scheduler) != "" ||
		strings.TrimSpace(req.ControlFlow) != "" || len(req.ExecutionOrder) > 0 ||
		req.Parallelism != 0 || strings.TrimSpace(req.ErrorFallbackGraph) != "" {
		return NewError(ErrorCodeInvalidContract,
			"Skill composition forbids Workflow orchestration semantics (branches, retries, scheduler, control_flow, execution_order, parallelism, error_fallback_graph belong to STD-2; CAP-STD-011 §1, §4, §25 Given 3)",
			corrID, 400, false)
	}
	if req.Boundary != nil {
		if issues := validateSkillBoundary(*req.Boundary); len(issues) > 0 {
			return NewError(ErrorCodeInvalidContract, issues[0].Message, corrID, 400, false)
		}
	}
	for _, pre := range req.Preconditions {
		if kw, bad := detectOrchestrationViolation(pre); bad {
			return NewError(ErrorCodeInvalidContract, fmt.Sprintf("precondition contains forbidden workflow orchestration directive %q (CAP-STD-011 §1, §4)", kw), corrID, 400, false)
		}
	}
	for _, td := range req.ToolDependencies {
		if kw, bad := detectOrchestrationViolation(td.Purpose); bad {
			return NewError(ErrorCodeInvalidContract, fmt.Sprintf("tool dependency purpose contains forbidden workflow orchestration directive %q (CAP-STD-011 §1, §4)", kw), corrID, 400, false)
		}
	}
	for _, sd := range req.SkillDependencies {
		if kw, bad := detectOrchestrationViolation(sd.Purpose); bad {
			return NewError(ErrorCodeInvalidContract, fmt.Sprintf("skill dependency purpose contains forbidden workflow orchestration directive %q (CAP-STD-011 §1, §4)", kw), corrID, 400, false)
		}
	}
	if req.Constraints != nil {
		for _, lim := range req.Constraints.ExplicitLimitations {
			if kw, bad := detectOrchestrationViolation(lim); bad {
				return NewError(ErrorCodeInvalidContract, fmt.Sprintf("explicit_limitations contains forbidden workflow orchestration directive %q", kw), corrID, 400, false)
			}
		}
	}
	return nil
}

func validateCompositionUpdateTextAndRefs(req UpdateSkillCompositionDraftRequest, corrID string) *ErrorEnvelope {
	checkSafe := func(val, field string, required bool) *ErrorEnvelope {
		tr := strings.TrimSpace(val)
		if required && tr == "" {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s is required", field), corrID, 400, false)
		}
		if val == "" {
			return nil
		}
		if hasControlRune(val) {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s contains invalid control characters", field), corrID, 400, false)
		}
		if containsPotentialSecretLiteral(val) {
			return NewError(ErrorCodeRestrictedInput, fmt.Sprintf("%s must not contain raw secret values", field), corrID, 400, false)
		}
		return nil
	}
	if err := checkSafe(req.Reason, "reason", true); err != nil {
		return err
	}
	seenTools := make(map[string]bool)
	for _, td := range req.ToolDependencies {
		id := strings.TrimSpace(td.ToolID)
		ver := strings.TrimSpace(td.PinnedVersion)
		if err := validateStoreIdentifier(id, "tool_id"); err != nil {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid tool_id %q in tool_dependencies", td.ToolID), corrID, 400, false)
		}
		if !isPinnedToolVersion(ver) {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("tool dependency %q requires an explicit pinned SemVer (got %q)", id, td.PinnedVersion), corrID, 400, false)
		}
		if _, svErr := parseStrictSemVer(ver); svErr != nil {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("tool dependency %q has invalid SemVer %q: %v", id, ver, svErr), corrID, 400, false)
		}
		if err := checkSafe(td.Purpose, "tool_dependencies.purpose", false); err != nil {
			return err
		}
		key := id + "@" + ver
		if seenTools[key] {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate tool dependency %q", key), corrID, 400, false)
		}
		seenTools[key] = true
	}
	seenSkills := make(map[string]bool)
	for _, sd := range req.SkillDependencies {
		id := strings.TrimSpace(sd.SkillID)
		ver := strings.TrimSpace(sd.PinnedVersion)
		if err := validateStoreIdentifier(id, "skill_id"); err != nil {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid skill_id %q in skill_dependencies", sd.SkillID), corrID, 400, false)
		}
		if !isPinnedToolVersion(ver) {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("skill dependency %q requires an explicit pinned SemVer (got %q)", id, sd.PinnedVersion), corrID, 400, false)
		}
		if _, svErr := parseStrictSemVer(ver); svErr != nil {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("skill dependency %q has invalid SemVer %q: %v", id, ver, svErr), corrID, 400, false)
		}
		if err := checkSafe(sd.Purpose, "skill_dependencies.purpose", false); err != nil {
			return err
		}
		key := id + "@" + ver
		if seenSkills[key] {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate skill dependency %q", key), corrID, 400, false)
		}
		seenSkills[key] = true
	}
	for _, pre := range req.Preconditions {
		if err := checkSafe(pre, "preconditions", false); err != nil {
			return err
		}
	}
	if req.Constraints != nil {
		for _, pl := range req.Constraints.PermissionLimits {
			if err := checkSafe(pl, "constraints.permission_limits", false); err != nil {
				return err
			}
		}
		for _, al := range req.Constraints.AILimits {
			if err := checkSafe(al, "constraints.ai_limits", false); err != nil {
				return err
			}
		}
		for _, el := range req.Constraints.ExplicitLimitations {
			if err := checkSafe(el, "constraints.explicit_limitations", false); err != nil {
				return err
			}
		}
		if err := checkSafe(req.Constraints.NonAIFallbackDescription, "constraints.non_ai_fallback_description", false); err != nil {
			return err
		}
	}
	return nil
}

func (s *SkillCompositionService) resolveParentSkill(
	ctx context.Context,
	auth AuthContext,
	tenantID, skillID, version, corrID string,
) (*SkillDefinition, *ErrorEnvelope) {
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store is unavailable", corrID, 500, false)
	}
	if err := validateStoreIdentifier(skillID, "skill_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	var sk *SkillDefinition
	var err error
	v := strings.TrimSpace(version)
	if v != "" {
		if !isPinnedToolVersion(v) {
			return nil, NewError(ErrorCodeInvalidInput, "pinned skill version is required (floating tags forbidden)", corrID, 400, false)
		}
		sk, err = s.skillStore.GetByVersion(ctx, tenantID, skillID, v)
	} else {
		sk, err = s.skillStore.Get(ctx, tenantID, skillID)
	}
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, NewAssetNotFoundError(skillID, tenantID, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to load skill", corrID, 500, true)
	}
	if sk == nil || strings.TrimSpace(sk.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(skillID, tenantID, corrID)
	}
	return sk, nil
}

func formatOwnerDisplaySafe(o Owner) string {
	if o.IsUnknown {
		return "owner unknown"
	}
	if d := strings.TrimSpace(o.DisplayName); d != "" {
		return d
	}
	if d := strings.TrimSpace(o.OwnerName); d != "" {
		return d
	}
	if d := strings.TrimSpace(o.OwnerID); d != "" {
		return d
	}
	return "owner unknown"
}

func skillNodeInspectPath(skillID, version string) string {
	return fmt.Sprintf("/studio/skills/%s?version=%s", url.PathEscape(skillID), url.QueryEscape(version))
}

func toolNodeInspectPath(toolID, version string) string {
	return fmt.Sprintf("/studio/tools/%s?version=%s", url.PathEscape(toolID), url.QueryEscape(version))
}

// buildCompositionEvaluation computes the complete CAP-STD-011 composition graph, compatibility context,
// cycle candidates, incompatibilities, and deterministic 6-state verdict without AI.
func (s *SkillCompositionService) buildCompositionEvaluation(
	ctx context.Context,
	auth AuthContext,
	parent *SkillDefinition,
	effEnv string,
	aiEnabled bool,
	corrID string,
	now time.Time,
) (*SkillCompositionGraph, []ValidationIssue, []string, []string, []string) {
	parentKey := skillVersionNodeKey(parent.ID, parent.Version.SemVer)
	parentNodeID := "skill:" + parentKey
	canReadVersionMeta := auth.HasPermission(PermCmdrStudioVersionRead)

	nodes := make([]SkillCompositionNode, 0)
	nodeIndex := make(map[string]int)
	edges := make([]SkillCompositionEdge, 0)
	edgeIndex := make(map[string]int)
	incompatibilities := make([]SkillCompositionIncompatibility, 0)
	incompatIndex := make(map[string]int)
	var cyclePaths [][]string
	var issues []ValidationIssue
	var missingDeps []string
	var incompatibleDeps []string
	var staleContextRefs []string
	seenMissing := make(map[string]bool)
	seenIncompat := make(map[string]bool)
	seenStale := make(map[string]bool)
	seenCycle := make(map[string]bool)

	addMissing := func(ref string) {
		if !seenMissing[ref] {
			seenMissing[ref] = true
			missingDeps = append(missingDeps, ref)
		}
	}
	addIncompat := func(ref string) {
		if !seenIncompat[ref] {
			seenIncompat[ref] = true
			incompatibleDeps = append(incompatibleDeps, ref)
		}
	}
	addStale := func(ref string) {
		if !seenStale[ref] {
			seenStale[ref] = true
			staleContextRefs = append(staleContextRefs, ref)
		}
	}

	upsertNode := func(n SkillCompositionNode) {
		n.ToolInvokeInherited = false
		n.Substituted = false
		if idx, exists := nodeIndex[n.NodeID]; exists {
			if n.EffectiveRequired {
				nodes[idx].EffectiveRequired = true
			}
			if n.Required {
				nodes[idx].Required = true
			}
			if n.Direct {
				nodes[idx].Direct = true
			}
			if n.Depth < nodes[idx].Depth {
				nodes[idx].Depth = n.Depth
			}
			if n.Masked {
				nodes[idx].Masked = true
			}
			if n.MaskReason != "" && nodes[idx].MaskReason == "" {
				nodes[idx].MaskReason = n.MaskReason
			}
			return
		}
		nodeIndex[n.NodeID] = len(nodes)
		nodes = append(nodes, n)
	}

	upsertEdge := func(e SkillCompositionEdge) {
		k := e.FromNodeID + "|" + e.ToNodeID + "|" + e.DependencyType
		if idx, exists := edgeIndex[k]; exists {
			if e.EffectiveRequired {
				edges[idx].EffectiveRequired = true
			}
			if e.Required {
				edges[idx].Required = true
			}
			if e.Direct {
				edges[idx].Direct = true
				edges[idx].Transitive = false
			}
			if e.Depth < edges[idx].Depth {
				edges[idx].Depth = e.Depth
			}
			if e.Masked {
				edges[idx].Masked = true
				edges[idx].Purpose = ""
			}
			return
		}
		edgeIndex[k] = len(edges)
		edges = append(edges, e)
	}

	upsertIncompat := func(inc SkillCompositionIncompatibility) {
		k := inc.Code + "|" + inc.Kind + "|" + inc.RefID + "|" + inc.PinnedVersion
		if idx, exists := incompatIndex[k]; exists {
			if inc.Required {
				incompatibilities[idx].Required = true
			}
			if inc.Severity == "error" {
				incompatibilities[idx].Severity = "error"
			}
			if inc.ReplacementRef != nil && incompatibilities[idx].ReplacementRef == nil {
				incompatibilities[idx].ReplacementRef = inc.ReplacementRef
			}
			return
		}
		incompatIndex[k] = len(incompatibilities)
		incompatibilities = append(incompatibilities, inc)
	}

	// Root parent node
	upsertNode(SkillCompositionNode{
		NodeID:            parentNodeID,
		Kind:              "skill",
		RefID:             parent.ID,
		PinnedVersion:     parent.Version.SemVer,
		DisplayName:       parent.DisplayName,
		OwnerDisplay:      formatOwnerDisplaySafe(parent.Owner),
		LifecycleState:    string(parent.FunctionalState),
		CanonicalState:    string(parent.FunctionalState),
		Depth:             0,
		Direct:            true,
		Transitive:        false,
		Required:          true,
		EffectiveRequired: true,
		Status:            "resolved",
		InspectPath:       skillNodeInspectPath(parent.ID, parent.Version.SemVer),
	})

	// State severity flags
	hasBlocked := false
	hasCycle := false
	hasRequiredMissing := false
	hasRequiredIncompat := false
	hasPartialOrDegraded := false
	hasStale := false
	maskedCount := 0

	// Check parent boundary & orchestration violations
	if bIssues := validateSkillBoundary(parent.Boundary); len(bIssues) > 0 {
		issues = append(issues, bIssues...)
		hasBlocked = true
	}
	if parent.FunctionalState == SkillStateDisabled {
		hasBlocked = true
		issues = append(issues, ValidationIssue{
			Field:    "functional_state",
			Code:     "parent-skill-disabled",
			Severity: "error",
			Message:  fmt.Sprintf("Parent Skill %q is disabled; composition is blocked", parentKey),
		})
	} else if parent.FunctionalState == SkillStateRetiredReference {
		hasBlocked = true
		issues = append(issues, ValidationIssue{
			Field:    "functional_state",
			Code:     "parent-skill-retired-reference",
			Severity: "error",
			Message:  fmt.Sprintf("Parent Skill %q is retired-reference (read-only historical reference); composition is blocked", parentKey),
		})
	}
	if parent.Constraints.IsAIPowered && !parent.Constraints.HasNonAIFallback {
		hasRequiredIncompat = true
		issues = append(issues, ValidationIssue{
			Field:    "constraints.has_non_ai_fallback",
			Code:     "missing-non-ai-fallback",
			Severity: "error",
			Message:  "AI-powered Skill must document a deterministic non-AI fallback (REQ-PROD-016)",
		})
	}
	if !aiEnabled && parent.Constraints.IsAIPowered && strings.TrimSpace(parent.Constraints.NonAIFallbackDescription) == "" {
		hasPartialOrDegraded = true
		issues = append(issues, ValidationIssue{
			Field:    "constraints.non_ai_fallback_description",
			Code:     "ai-off-fallback-undocumented",
			Severity: "warning",
			Message:  "AI is off and non-AI fallback description is blank; composition remains partial",
		})
	}

	// Collect resolved Tools so we evaluate their Settings provider/runtime freshness once each
	type resolvedToolEntry struct {
		tool     *ToolDefinition
		ref      string
		required bool
	}
	resolvedTools := make(map[string]resolvedToolEntry)

	// Bounded recursive DFS over skill@version -> (tools, child skills)
	visitedStrength := make(map[string]bool) // nodeKey -> expanded as effectiveRequired
	inStack := make(map[string]bool)
	nodeBudget := 0
	graphTruncated := false

	var walk func(cur *SkillDefinition, depth int, parentEffReq bool, viaPath []string)
	walk = func(cur *SkillDefinition, depth int, parentEffReq bool, viaPath []string) {
		curKey := skillVersionNodeKey(cur.ID, cur.Version.SemVer)
		curNodeID := "skill:" + curKey

		if depth > maxCompositionGraphDepth {
			graphTruncated = true
			hasBlocked = true
			issues = append(issues, ValidationIssue{
				Field:    "skill_dependencies",
				Code:     "composition-depth-exceeded",
				Severity: "error",
				Message:  fmt.Sprintf("Skill composition graph exceeded max depth %d at %q", maxCompositionGraphDepth, curKey),
			})
			return
		}

		// 1. Evaluate Tool dependencies declared on cur
		for _, td := range cur.ToolDependencies {
			nodeBudget++
			if nodeBudget > maxCompositionGraphNodes {
				graphTruncated = true
				hasBlocked = true
				issues = append(issues, ValidationIssue{
					Field:    "tool_dependencies",
					Code:     "composition-node-budget-exceeded",
					Severity: "error",
					Message:  fmt.Sprintf("Skill composition graph exceeded max %d nodes", maxCompositionGraphNodes),
				})
				return
			}
			tID := strings.TrimSpace(td.ToolID)
			tVer := strings.TrimSpace(td.PinnedVersion)
			tRef := tID + "@" + tVer
			tNodeID := "tool:" + tRef
			effReq := parentEffReq && td.Required
			isDirect := depth == 1

			var toolDef *ToolDefinition
			var otherAny *ToolDefinition
			if s.toolStore != nil && validateStoreIdentifier(tID, "tool_id") == nil {
				if isPinnedToolVersion(tVer) {
					if vt, ok := s.toolStore.(VersionedToolStore); ok {
						toolDef, _ = vt.GetByVersion(ctx, cur.TenantID, tID, tVer)
					} else if curTool, _ := s.toolStore.Get(ctx, cur.TenantID, tID); curTool != nil && canonicalToolVersionKey(curTool) == tVer {
						toolDef = curTool
					}
				}
				otherAny, _ = s.toolStore.Get(ctx, cur.TenantID, tID)
			}

			node := SkillCompositionNode{
				NodeID:            tNodeID,
				Kind:              "tool",
				RefID:             tID,
				PinnedVersion:     tVer,
				Depth:             depth,
				Direct:            isDirect,
				Transitive:        !isDirect,
				Required:          td.Required,
				EffectiveRequired: effReq,
			}
			edge := SkillCompositionEdge{
				FromNodeID:        curNodeID,
				ToNodeID:          tNodeID,
				DependencyType:    "tool",
				PinnedVersion:     tVer,
				Required:          td.Required,
				EffectiveRequired: effReq,
				Direct:            isDirect,
				Transitive:        !isDirect,
				Depth:             depth,
				ViaPath:           append([]string(nil), viaPath...),
				Purpose:           td.Purpose,
			}

			switch {
			case !isPinnedToolVersion(tVer):
				node.DisplayName = tID
				node.OwnerDisplay = "unknown"
				node.CanonicalState = "invalid-version"
				node.Status = "incompatible-version"
				edge.Status = node.Status
				addIncompat("tool:" + tRef)
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "unpinned-tool-version", Kind: "tool", RefID: tID, PinnedVersion: tVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: fmt.Sprintf("Tool dependency %q must specify an exact pinned version (no floating tags)", tRef),
				})
				if effReq {
					hasRequiredIncompat = true
				} else {
					hasPartialOrDegraded = true
				}

			case toolDef != nil && !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID):
				// Restricted/denied dependency metadata MUST be masked without revealing target details (CAP-STD-011 §15, §22)!
				node.DisplayName = "[RESTRICTED]"
				node.OwnerDisplay = "[RESTRICTED]"
				node.LifecycleState = ""
				node.CanonicalState = "restricted"
				node.Status = "denied-masked"
				node.Masked = true
				node.MaskReason = "dependency-metadata-restricted-in-scope"
				edge.Status = "denied-masked"
				edge.Masked = true
				edge.Purpose = ""
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "restricted-tool-dependency", Kind: "tool", RefID: tID, PinnedVersion: tVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: "Referenced Tool metadata is restricted in caller environment scope",
				})
				if effReq {
					hasBlocked = true
					issues = append(issues, ValidationIssue{
						Field: "tool_dependencies", Code: "dependency-restricted", Severity: "error",
						Message: fmt.Sprintf("Required Tool dependency %q is restricted in caller scope (metadata masked)", tRef),
					})
				} else {
					hasPartialOrDegraded = true
				}

			case toolDef != nil && (!dependencyEnvCompatible(cur.EnvironmentID, toolDef.EnvironmentID) || !dependencyEnvCompatible(parent.EnvironmentID, toolDef.EnvironmentID)):
				// Cross-environment Tool dependency visible to a multi-env caller is strictly incompatible with parent/current Skill environment (P1-2).
				node.DisplayName = toolDef.DisplayName
				node.OwnerDisplay = formatOwnerDisplaySafe(toolDef.Owner)
				node.LifecycleState = string(toolDef.FunctionalState)
				node.CanonicalState = "cross-env-incompatible"
				node.Status = "cross-env-incompatible"
				edge.Status = "cross-env-incompatible"
				addIncompat("tool:" + tRef)
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "cross-env-tool-dependency", Kind: "tool", RefID: tID, PinnedVersion: tVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: fmt.Sprintf("Referenced Tool %q belongs to incompatible environment %q (parent environment %q)", tRef, toolDef.EnvironmentID, parent.EnvironmentID),
				})
				if effReq {
					hasBlocked = true
					issues = append(issues, ValidationIssue{
						Field: "tool_dependencies", Code: "cross-env-tool-dependency", Severity: "error",
						Message: fmt.Sprintf("Required Tool dependency %q is in an incompatible environment", tRef),
					})
				} else {
					hasPartialOrDegraded = true
				}

			case toolDef == nil:
				if otherAny != nil && EnvironmentVisibleToCaller(auth, otherAny.EnvironmentID) && dependencyEnvCompatible(cur.EnvironmentID, otherAny.EnvironmentID) && dependencyEnvCompatible(parent.EnvironmentID, otherAny.EnvironmentID) {
					node.DisplayName = otherAny.DisplayName
					node.OwnerDisplay = formatOwnerDisplaySafe(otherAny.Owner)
					node.CanonicalState = "incompatible-version"
					node.Status = "incompatible-version"
					edge.Status = node.Status
					addIncompat("tool:" + tRef)
					upsertIncompat(SkillCompositionIncompatibility{
						Code: "tool-version-mismatch", Kind: "tool", RefID: tID, PinnedVersion: tVer,
						Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
						Reason: fmt.Sprintf("Pinned Tool version %q does not exist (no silent upgrade to latest %s)", tRef, canonicalToolVersionKey(otherAny)),
					})
					if effReq {
						hasRequiredIncompat = true
						issues = append(issues, ValidationIssue{
							Field: "tool_dependencies", Code: "incompatible-tool-version", Severity: "error",
							Message: fmt.Sprintf("Required Tool dependency %q is not present; no silent substitution performed", tRef),
						})
					} else {
						hasPartialOrDegraded = true
					}
				} else {
					node.DisplayName = tID
					node.OwnerDisplay = "unknown"
					node.CanonicalState = "missing"
					node.Status = "missing"
					edge.Status = "missing"
					addMissing("tool:" + tRef)
					if effReq {
						hasRequiredMissing = true
						issues = append(issues, ValidationIssue{
							Field: "tool_dependencies", Code: "missing-tool-dependency", Severity: "error",
							Message: fmt.Sprintf("Required Tool dependency %q is missing; no substitution performed", tRef),
						})
					} else {
						hasPartialOrDegraded = true
					}
				}

			default:
				// Resolved exact pinned Tool version inside caller-visible scope!
				canonState := CanonicalToolVersionState(toolDef.FunctionalState)
				node.DisplayName = toolDef.DisplayName
				node.OwnerDisplay = formatOwnerDisplaySafe(toolDef.Owner)
				node.LifecycleState = string(toolDef.FunctionalState)
				node.CanonicalState = canonState
				node.InspectPath = toolNodeInspectPath(toolDef.ID, tVer)

				var repRef *ToolVersionReplacementRef
				if canReadVersionMeta {
					repRef = buildReplacementRef(toolDef)
				} else if toolDef.FunctionalState == ToolStateDeprecated || toolDef.FunctionalState == ToolStateSuperseded {
					// P3-3: Keep node.Masked=false so HTML & JSON InspectPath stay consistent for in-scope Tools while recording masked migration metadata.
					node.MaskReason = "version-migration-metadata-requires-version-read"
				}

				switch toolDef.FunctionalState {
				case ToolStateAvailableReference:
					node.Status = "resolved"
				case ToolStateDeprecated:
					node.Status = "deprecated"
					hasPartialOrDegraded = true
					upsertIncompat(SkillCompositionIncompatibility{
						Code: "tool-version-deprecated", Kind: "tool", RefID: tID, PinnedVersion: tVer,
						Required: effReq, Severity: "warning",
						Reason:         fmt.Sprintf("Pinned Tool %q is deprecated; exact version retained with zero silent upgrade", tRef),
						ReplacementRef: repRef,
					})
				case ToolStateSuperseded:
					node.Status = "superseded"
					addIncompat("tool:" + tRef)
					upsertIncompat(SkillCompositionIncompatibility{
						Code: "tool-version-superseded", Kind: "tool", RefID: tID, PinnedVersion: tVer,
						Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
						Reason:         fmt.Sprintf("Pinned Tool %q is superseded; explicit designer migration required (no silent upgrade)", tRef),
						ReplacementRef: repRef,
					})
					if effReq {
						hasRequiredIncompat = true
						issues = append(issues, ValidationIssue{
							Field: "tool_dependencies", Code: "superseded-tool-dependency", Severity: "error",
							Message: fmt.Sprintf("Required Tool dependency %q is superseded; no silent upgrade performed", tRef),
						})
					} else {
						hasPartialOrDegraded = true
					}
				default: // disabled, retired-reference, draft, review-ready
					node.Status = "unavailable"
					addMissing("tool:" + tRef)
					upsertIncompat(SkillCompositionIncompatibility{
						Code: "tool-version-unavailable", Kind: "tool", RefID: tID, PinnedVersion: tVer,
						Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
						Reason: fmt.Sprintf("Pinned Tool %q is in state %q and unavailable for composition", tRef, canonState),
					})
					if effReq {
						hasRequiredMissing = true
						issues = append(issues, ValidationIssue{
							Field: "tool_dependencies", Code: "unavailable-tool-dependency", Severity: "error",
							Message: fmt.Sprintf("Required Tool dependency %q is %q; Skill becomes unavailable without substitution", tRef, canonState),
						})
					} else {
						hasPartialOrDegraded = true
					}
				}
				edge.Status = node.Status
				if existingEntry, ok := resolvedTools[tRef]; !ok || (effReq && !existingEntry.required) {
					resolvedTools[tRef] = resolvedToolEntry{tool: toolDef, ref: tRef, required: effReq}
				}
			}
			upsertNode(node)
			upsertEdge(edge)
		}

		// 2. Evaluate child Skill dependencies declared on cur
		for _, sd := range cur.SkillDependencies {
			nodeBudget++
			if nodeBudget > maxCompositionGraphNodes {
				graphTruncated = true
				hasBlocked = true
				issues = append(issues, ValidationIssue{
					Field:    "skill_dependencies",
					Code:     "composition-node-budget-exceeded",
					Severity: "error",
					Message:  fmt.Sprintf("Skill composition graph exceeded max %d nodes", maxCompositionGraphNodes),
				})
				return
			}
			cID := strings.TrimSpace(sd.SkillID)
			cVer := strings.TrimSpace(sd.PinnedVersion)
			cKey := skillVersionNodeKey(cID, cVer)
			cNodeID := "skill:" + cKey
			effReq := parentEffReq && sd.Required
			isDirect := depth == 1

			node := SkillCompositionNode{
				NodeID:            cNodeID,
				Kind:              "skill",
				RefID:             cID,
				PinnedVersion:     cVer,
				Depth:             depth,
				Direct:            isDirect,
				Transitive:        !isDirect,
				Required:          sd.Required,
				EffectiveRequired: effReq,
			}
			edge := SkillCompositionEdge{
				FromNodeID:        curNodeID,
				ToNodeID:          cNodeID,
				DependencyType:    "skill",
				PinnedVersion:     cVer,
				Required:          sd.Required,
				EffectiveRequired: effReq,
				Direct:            isDirect,
				Transitive:        !isDirect,
				Depth:             depth,
				ViaPath:           append([]string(nil), viaPath...),
				Purpose:           sd.Purpose,
			}

			// Cycle candidate detection on exact skill_id@pinned_version
			if inStack[cKey] {
				cyclePath := append(append([]string(nil), viaPath...), cKey)
				cycleSig := strings.Join(cyclePath, "->")
				if !seenCycle[cycleSig] {
					seenCycle[cycleSig] = true
					cyclePaths = append(cyclePaths, cyclePath)
				}
				hasCycle = true
				node.DisplayName = cID
				node.OwnerDisplay = "cycle-candidate"
				node.CanonicalState = "cycle-candidate"
				node.Status = "cycle-candidate"
				edge.Status = "cycle-candidate"
				issues = append(issues, ValidationIssue{
					Field:    "skill_dependencies",
					Code:     "skill-dependency-cycle",
					Severity: "error",
					Message:  fmt.Sprintf("Cycle candidate detected in Skill composition graph: %s", strings.Join(cyclePath, " -> ")),
				})
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "skill-cycle-candidate", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: "error",
					Reason: fmt.Sprintf("Cyclic dependency path detected: %s", strings.Join(cyclePath, " -> ")),
				})
				upsertNode(node)
				upsertEdge(edge)
				continue
			}

			if !isPinnedToolVersion(cVer) {
				node.DisplayName = cID
				node.OwnerDisplay = "unknown"
				node.CanonicalState = "invalid-version"
				node.Status = "incompatible-version"
				edge.Status = node.Status
				addIncompat("skill:" + cKey)
				if effReq {
					hasRequiredIncompat = true
				} else {
					hasPartialOrDegraded = true
				}
				upsertNode(node)
				upsertEdge(edge)
				continue
			}

			childSkill, cErr := s.skillStore.GetByVersion(ctx, cur.TenantID, cID, cVer)
			if cErr != nil || childSkill == nil {
				latestChild, _ := s.skillStore.Get(ctx, cur.TenantID, cID)
				if latestChild != nil && EnvironmentVisibleToCaller(auth, latestChild.EnvironmentID) && dependencyEnvCompatible(cur.EnvironmentID, latestChild.EnvironmentID) && dependencyEnvCompatible(parent.EnvironmentID, latestChild.EnvironmentID) {
					node.DisplayName = latestChild.DisplayName
					node.OwnerDisplay = formatOwnerDisplaySafe(latestChild.Owner)
					node.CanonicalState = "incompatible-version"
					node.Status = "incompatible-version"
					edge.Status = node.Status
					addIncompat("skill:" + cKey)
					upsertIncompat(SkillCompositionIncompatibility{
						Code: "skill-version-mismatch", Kind: "skill", RefID: cID, PinnedVersion: cVer,
						Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
						Reason: fmt.Sprintf("Pinned child Skill %q not found (no silent substitution to %s)", cKey, latestChild.Version.SemVer),
					})
					if effReq {
						hasRequiredIncompat = true
						issues = append(issues, ValidationIssue{
							Field: "skill_dependencies", Code: "incompatible-skill-version", Severity: "error",
							Message: fmt.Sprintf("Required child Skill %q not found; no silent substitution performed", cKey),
						})
					} else {
						hasPartialOrDegraded = true
					}
				} else {
					node.DisplayName = cID
					node.OwnerDisplay = "unknown"
					node.CanonicalState = "missing"
					node.Status = "missing"
					edge.Status = "missing"
					addMissing("skill:" + cKey)
					if effReq {
						hasRequiredMissing = true
						issues = append(issues, ValidationIssue{
							Field: "skill_dependencies", Code: "missing-skill-dependency", Severity: "error",
							Message: fmt.Sprintf("Required child Skill dependency %q is missing; no substitution performed", cKey),
						})
					} else {
						hasPartialOrDegraded = true
					}
				}
				upsertNode(node)
				upsertEdge(edge)
				continue
			}

			if !EnvironmentVisibleToCaller(auth, childSkill.EnvironmentID) {
				// Mask cross-environment restricted child Skill metadata without recursing into unauthorized graph!
				node.DisplayName = "[RESTRICTED]"
				node.OwnerDisplay = "[RESTRICTED]"
				node.LifecycleState = ""
				node.CanonicalState = "restricted"
				node.Status = "denied-masked"
				node.Masked = true
				node.MaskReason = "dependency-metadata-restricted-in-scope"
				edge.Status = "denied-masked"
				edge.Masked = true
				edge.Purpose = ""
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "restricted-skill-dependency", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: "Referenced child Skill metadata is restricted in caller environment scope",
				})
				if effReq {
					hasBlocked = true
					issues = append(issues, ValidationIssue{
						Field: "skill_dependencies", Code: "dependency-restricted", Severity: "error",
						Message: fmt.Sprintf("Required child Skill %q is restricted in caller scope (metadata masked)", cKey),
					})
				} else {
					hasPartialOrDegraded = true
				}
				upsertNode(node)
				upsertEdge(edge)
				continue
			}

			if !dependencyEnvCompatible(cur.EnvironmentID, childSkill.EnvironmentID) || !dependencyEnvCompatible(parent.EnvironmentID, childSkill.EnvironmentID) {
				// Multi-env caller cross-environment child Skill is strictly incompatible with parent/current Skill environment (P1-2); do not recurse.
				node.DisplayName = childSkill.DisplayName
				node.OwnerDisplay = formatOwnerDisplaySafe(childSkill.Owner)
				node.LifecycleState = string(childSkill.FunctionalState)
				node.CanonicalState = "cross-env-incompatible"
				node.Status = "cross-env-incompatible"
				edge.Status = "cross-env-incompatible"
				addIncompat("skill:" + cKey)
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "cross-env-skill-dependency", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: fmt.Sprintf("Referenced child Skill %q belongs to incompatible environment %q (parent environment %q)", cKey, childSkill.EnvironmentID, parent.EnvironmentID),
				})
				if effReq {
					hasBlocked = true
					issues = append(issues, ValidationIssue{
						Field: "skill_dependencies", Code: "cross-env-skill-dependency", Severity: "error",
						Message: fmt.Sprintf("Required child Skill %q is in an incompatible environment", cKey),
					})
				} else {
					hasPartialOrDegraded = true
				}
				upsertNode(node)
				upsertEdge(edge)
				continue
			}

			node.DisplayName = childSkill.DisplayName
			node.OwnerDisplay = formatOwnerDisplaySafe(childSkill.Owner)
			node.LifecycleState = string(childSkill.FunctionalState)
			node.CanonicalState = string(childSkill.FunctionalState)
			node.InspectPath = skillNodeInspectPath(childSkill.ID, cVer)

			switch childSkill.FunctionalState {
			case SkillStateAvailable:
				node.Status = "resolved"
			case SkillStateDeprecated:
				node.Status = "deprecated"
				hasPartialOrDegraded = true
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "skill-deprecated", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: "warning",
					Reason: fmt.Sprintf("Child Skill %q is deprecated; pinned version retained without silent replacement", cKey),
				})
			case SkillStateSuperseded:
				node.Status = "superseded"
				addIncompat("skill:" + cKey)
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "skill-superseded", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: fmt.Sprintf("Child Skill %q is superseded by %q; explicit update required", cKey, childSkill.SupersededBy),
				})
				if effReq {
					hasRequiredIncompat = true
				} else {
					hasPartialOrDegraded = true
				}
			default: // draft, review-ready, partial, disabled
				node.Status = "unavailable"
				addMissing("skill:" + cKey)
				if effReq {
					hasRequiredMissing = true
					issues = append(issues, ValidationIssue{
						Field: "skill_dependencies", Code: "unavailable-skill-dependency", Severity: "error",
						Message: fmt.Sprintf("Required child Skill %q is in state %q and unavailable", cKey, childSkill.FunctionalState),
					})
				} else {
					hasPartialOrDegraded = true
				}
			}
			// P3-1: Full parity with parent Skill & SkillService for AI-powered non-AI fallback contract rules.
			if childSkill.Constraints.IsAIPowered && !childSkill.Constraints.HasNonAIFallback {
				addIncompat("skill:" + cKey)
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "child-skill-ai-fallback-missing", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: ternaryStr(effReq, "error", "warning"),
					Reason: fmt.Sprintf("Child Skill %q is AI-powered with no deterministic non-AI fallback (REQ-PROD-016)", cKey),
				})
				if effReq {
					hasRequiredIncompat = true
				} else {
					hasPartialOrDegraded = true
				}
			} else if !aiEnabled && childSkill.Constraints.IsAIPowered && strings.TrimSpace(childSkill.Constraints.NonAIFallbackDescription) == "" {
				hasPartialOrDegraded = true
				upsertIncompat(SkillCompositionIncompatibility{
					Code: "child-skill-ai-off-fallback-undocumented", Kind: "skill", RefID: cID, PinnedVersion: cVer,
					Required: effReq, Severity: "warning",
					Reason: fmt.Sprintf("Child Skill %q is AI-powered with blank non-AI fallback description while AI is off", cKey),
				})
			}
			edge.Status = node.Status
			upsertNode(node)
			upsertEdge(edge)

			// Recurse if unseen or upgraded from optional -> effectiveRequired (F05 diamond parity)
			prevReq, seen := visitedStrength[cKey]
			if !seen || (effReq && !prevReq) {
				visitedStrength[cKey] = prevReq || effReq
				inStack[cKey] = true
				walk(childSkill, depth+1, effReq, append(append([]string(nil), viaPath...), cKey))
				delete(inStack, cKey)
			}
		}
	}

	inStack[parentKey] = true
	visitedStrength[parentKey] = true
	walk(parent, 1, true, []string{parentKey})
	delete(inStack, parentKey)
	_ = graphTruncated

	// 3. Evaluate Settings provider/runtime compatibility context & freshness across all resolved Tools (CAP-STD-011 §8, §18, §22)
	providers := make([]SkillSettingsProviderStatus, 0)
	seenProv := make(map[string]bool)
	provHasUnauthorized := false
	provHasIncompatible := false
	provHasStale := false
	provHasDegraded := false
	provHasUnavailable := false
	provHasUnknown := false

	toolRefsSorted := make([]string, 0, len(resolvedTools))
	for ref := range resolvedTools {
		toolRefsSorted = append(toolRefsSorted, ref)
	}
	sort.Strings(toolRefsSorted)

	for _, tRef := range toolRefsSorted {
		entry := resolvedTools[tRef]
		td := entry.tool
		canonVer := canonicalToolVersionKey(td)

		type depTarget struct {
			refID              string
			kind               StudioDependencyKind
			expectedSecretType string
			requiredScope      string
		}
		var targets []depTarget
		// P2-3: Collect CAP-STD-015 Studio bindings FIRST so stricter ExpectedSecretType / RequiredScope
		// constraints are preserved when deduplicating against declared ProviderRefs & Dependencies.
		if s.boundaries != nil {
			for _, b := range s.boundaries.listBindingsForAssetVersion(parent.TenantID, td.ID, AssetKindTool, canonVer, strings.TrimSpace(td.Version.VersionID), effEnv) {
				targets = append(targets, depTarget{
					refID:              strings.TrimSpace(b.RefID),
					kind:               b.Kind,
					expectedSecretType: b.ExpectedSecretType,
					requiredScope:      b.RequiredScope,
				})
			}
		}
		for _, pr := range td.ProviderRefs {
			if k := mapToolDepKindToStudioKind(pr.ProviderType); k != "" && strings.TrimSpace(pr.ProviderID) != "" {
				targets = append(targets, depTarget{refID: strings.TrimSpace(pr.ProviderID), kind: k})
			}
		}
		for _, d := range td.Dependencies {
			if k := mapToolDepKindToStudioKind(d.Kind); k != "" && strings.TrimSpace(d.RefID) != "" {
				targets = append(targets, depTarget{refID: strings.TrimSpace(d.RefID), kind: k})
			}
		}

		for _, tgt := range targets {
			pk := string(tgt.kind) + "|" + tgt.refID + "|" + tRef
			if seenProv[pk] {
				continue
			}
			seenProv[pk] = true
			if s.boundaries == nil {
				provHasUnknown = true
				hasPartialOrDegraded = true
				providers = append(providers, SkillSettingsProviderStatus{
					RefID: tgt.refID, Kind: string(tgt.kind), ViaToolRef: tRef,
					SettingsOwner: "Settings", HealthState: "unknown",
					Reason: "Platform Settings dependency projection service unavailable; freshness unknown",
				})
				continue
			}
			res, depErr := s.boundaries.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
				TenantRef:          parent.TenantID,
				EnvironmentID:      effEnv,
				RefID:              tgt.refID,
				Kind:               tgt.kind,
				TargetAssetKind:    AssetKindTool,
				ExpectedSecretType: tgt.expectedSecretType,
				RequiredScope:      tgt.requiredScope,
				CorrelationID:      corrID,
			})
			if depErr != nil || res == nil {
				provHasUnknown = true
				hasPartialOrDegraded = true
				providers = append(providers, SkillSettingsProviderStatus{
					RefID: tgt.refID, Kind: string(tgt.kind), ViaToolRef: tRef,
					SettingsOwner: "Settings", HealthState: "unknown",
					Reason: "Platform Settings projection lookup failed; compatibility stays unknown",
				})
				continue
			}
			st := SkillSettingsProviderStatus{
				RefID:         tgt.refID,
				Kind:          string(tgt.kind),
				ViaToolRef:    tRef,
				SettingsOwner: "Settings",
				HealthState:   string(res.State),
				CheckedAt:     timePtrIfNonZero(res.CheckedAt),
				ExpiresAt:     timePtrIfNonZero(res.ExpiresAt),
			}
			switch res.State {
			case StudioDepStateAvailable:
				st.Reason = "Settings dependency projection fresh and available"
			case StudioDepStateDegraded:
				provHasDegraded = true
				hasPartialOrDegraded = true
				st.Reason = "Settings dependency projection is degraded"
			case StudioDepStateStale:
				provHasStale = true
				hasStale = true
				hasPartialOrDegraded = true
				addStale(string(tgt.kind) + ":" + tgt.refID)
				st.Reason = "Settings dependency projection is stale; freshness expired"
			case StudioDepStateIncompatible:
				provHasIncompatible = true
				addIncompat(string(tgt.kind) + ":" + tgt.refID)
				st.Reason = "Settings dependency is incompatible with referenced Tool"
				if entry.required {
					hasRequiredIncompat = true
				} else {
					hasPartialOrDegraded = true
				}
			case StudioDepStateUnauthorized:
				provHasUnauthorized = true
				st.Masked = true
				st.CheckedAt = nil
				st.ExpiresAt = nil
				st.Reason = "Settings dependency metadata is unauthorized/restricted (masked)"
				if entry.required {
					hasBlocked = true
				} else {
					hasPartialOrDegraded = true
				}
			default: // unavailable / unknown
				provHasUnavailable = true
				hasPartialOrDegraded = true
				st.Reason = fmt.Sprintf("Settings dependency is %s", res.State)
			}
			providers = append(providers, st)
		}

		// P2-1: Check Tool's own attested RuntimeAvailability proof for ALL non-OK states (stale, degraded, unavailable, unverified/mismatch)!
		if isRuntimeAvailabilityAttested(td.RuntimeAvailability) {
			rtStatus, rtOK := evaluateToolRuntimeHealthProof(td, td.RuntimeAvailability, now, DefaultRuntimeHealthMaxAge)
			if !rtOK {
				rtHealth := strings.ToLower(strings.TrimSpace(rtStatus.HealthStatus))
				reason := strings.TrimSpace(rtStatus.Message)
				switch rtHealth {
				case "stale":
					provHasStale = true
					hasStale = true
					hasPartialOrDegraded = true
					addStale("tool-runtime:" + tRef)
					if reason == "" {
						reason = "Tool runtime availability proof is stale"
					}
				case "degraded":
					provHasDegraded = true
					hasPartialOrDegraded = true
					if reason == "" {
						reason = "Tool runtime availability is degraded"
					}
				case "unavailable":
					provHasUnavailable = true
					hasPartialOrDegraded = true
					if reason == "" {
						reason = "Tool runtime availability is unavailable"
					}
				default:
					rtHealth = "unknown"
					provHasUnknown = true
					hasPartialOrDegraded = true
					if reason == "" {
						reason = "Tool runtime availability proof could not be verified for pinned version/dependencies"
					}
				}
				providers = append(providers, SkillSettingsProviderStatus{
					RefID:         td.ID,
					Kind:          "tool-runtime",
					ViaToolRef:    tRef,
					SettingsOwner: "Settings",
					HealthState:   rtHealth,
					CheckedAt:     timePtrIfNonZero(rtStatus.CheckedAt),
					ExpiresAt:     timePtrIfNonZero(rtStatus.ExpiresAt),
					Reason:        reason,
				})
			}
		}
	}

	overallProvStatus := "none-declared"
	if len(providers) > 0 || provHasStale || provHasDegraded || provHasUnavailable || provHasUnknown {
		switch {
		case provHasUnauthorized:
			overallProvStatus = "unauthorized"
		case provHasIncompatible:
			overallProvStatus = "incompatible"
		case provHasStale:
			overallProvStatus = "stale"
		case provHasUnavailable:
			overallProvStatus = "unavailable"
		case provHasDegraded:
			overallProvStatus = "degraded"
		case provHasUnknown:
			overallProvStatus = "unknown"
		default:
			overallProvStatus = "fresh"
		}
	}

	// P2-2: Compute MaskedDependencyCount deterministically from unique masked nodes/version-read gates + unique masked providers.
	maskedCount = 0
	for _, nd := range nodes {
		if nd.Masked || nd.MaskReason != "" {
			maskedCount++
		}
	}
	for _, p := range providers {
		if p.Masked {
			maskedCount++
		}
	}

	// 4. Project declared Preconditions with deterministic satisfaction status
	preItems := make([]SkillPreconditionItem, 0, len(parent.Preconditions))
	for _, pre := range parent.Preconditions {
		tr := strings.TrimSpace(pre)
		if tr == "" {
			continue
		}
		item := SkillPreconditionItem{Text: tr, SatisfiedStatus: "declared"}
		if kw, bad := detectOrchestrationViolation(tr); bad {
			item.SatisfiedStatus = "incompatible"
			hasBlocked = true
			issues = append(issues, ValidationIssue{
				Field: "preconditions", Code: "skill-composition-forbids-orchestration", Severity: "error",
				Message: fmt.Sprintf("Precondition %q contains forbidden workflow orchestration directive %q", tr, kw),
			})
		} else if hasRequiredMissing {
			item.SatisfiedStatus = "missing-dependency-context"
		} else if hasRequiredIncompat || hasCycle {
			item.SatisfiedStatus = "incompatible"
		} else if hasStale || provHasUnknown {
			item.SatisfiedStatus = "unverified"
		}
		preItems = append(preItems, item)
	}

	// 5. Resolve canonical 6-state CAP-STD-011 §14 verdict
	compState := CompositionStateComplete
	switch {
	case hasBlocked:
		compState = CompositionStateBlocked
	case hasCycle:
		compState = CompositionStateCycleCandidate
	case hasRequiredMissing:
		compState = CompositionStateDependencyMissing
	case hasRequiredIncompat:
		compState = CompositionStateIncompatible
	case hasPartialOrDegraded || hasStale || maskedCount > 0:
		compState = CompositionStatePartial
	}

	uiState := "ready"
	if compState != CompositionStateComplete {
		if compState == CompositionStatePartial && hasStale && len(missingDeps) == 0 && len(incompatibleDeps) == 0 && len(cyclePaths) == 0 && maskedCount == 0 {
			uiState = "stale"
		} else {
			uiState = "partial"
		}
	}

	sort.Strings(missingDeps)
	sort.Strings(incompatibleDeps)
	sort.Strings(staleContextRefs)

	graph := &SkillCompositionGraph{
		ParentSkillID:                  parent.ID,
		ParentVersion:                  parent.Version.SemVer,
		ParentDisplayName:              parent.DisplayName,
		TenantID:                       parent.TenantID,
		EnvironmentID:                  effEnv,
		ParentLifecycleState:           parent.FunctionalState,
		CompositionState:               compState,
		UIState:                        uiState,
		Nodes:                          nodes,
		Edges:                          edges,
		Preconditions:                  preItems,
		Constraints:                    parent.Constraints.Clone(),
		Incompatibilities:              incompatibilities,
		CycleCandidatePaths:            cyclePaths,
		CompatibilityContext:           SkillCompatibilityContext{FreshnessVisible: true, OverallStatus: overallProvStatus, Providers: providers},
		MaskedDependencyCount:          maskedCount,
		CompositionIsNotOrchestration:  true,
		WorkflowOrchestrationForbidden: true,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		Substituted:                    false,
		SilentUpgradePerformed:         false,
		IsExecutable:                   false,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corrID,
		EvaluatedAt:                    now,
	}
	return graph, issues, missingDeps, incompatibleDeps, staleContextRefs
}

// -------------------------------------------------------------------------
// Class 0 — Inspect Skill Composition Dependency Graph (CAP-STD-011 §11, §12, §15, §16)
// -------------------------------------------------------------------------

// InspectSkillCompositionGraph returns the typed, versioned composition dependency graph
// for an exact pinned Skill version (or latest) with restricted metadata masking and zero
// Tool invoke permission inheritance.
func (s *SkillCompositionService) InspectSkillCompositionGraph(
	ctx context.Context,
	auth AuthContext,
	req InspectSkillCompositionRequest,
) (*SkillCompositionGraph, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill composition service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	parent, errEnv := s.resolveParentSkill(ctx, auth, tenantID, req.SkillID, req.Version, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if reqEnv != "" && parent.EnvironmentID != "" && parent.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corr)
	}
	effEnv := strings.TrimSpace(parent.EnvironmentID)
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	now := s.nowUTC()
	graph, _, _, _, _ := s.buildCompositionEvaluation(ctx, auth, parent, effEnv, false, corr, now)
	if !req.SkipAudit {
		s.appendAudit(SkillCompositionAuditRecord{
			EventID:          s.nextID("aud-std011"),
			Action:           "inspect-composition",
			TenantID:         tenantID,
			EnvironmentID:    effEnv,
			SkillID:          parent.ID,
			ParentVersion:    parent.Version.SemVer,
			ActorPrincipalID: auth.PrincipalID,
			Reason:           "inspect-skill-composition-graph",
			ValidationState:  string(graph.CompositionState),
			CorrelationID:    corr,
			Timestamp:        now,
		})
	}
	return graph, nil
}

// -------------------------------------------------------------------------
// Class 1 — Deterministic AI-Free Composition Validation (CAP-STD-011 §12, §13, §25)
// -------------------------------------------------------------------------

// ValidateSkillComposition deterministically validates direct and transitive Tool/Skill
// dependencies, preconditions, constraints, Settings provider freshness, and cycle candidates
// without AI or silent substitution.
func (s *SkillCompositionService) ValidateSkillComposition(
	ctx context.Context,
	auth AuthContext,
	req ValidateSkillCompositionRequest,
) (*SkillCompositionValidationResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill composition service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	parent, errEnv := s.resolveParentSkill(ctx, auth, tenantID, req.SkillID, req.Version, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if reqEnv != "" && parent.EnvironmentID != "" && parent.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corr)
	}
	effEnv := strings.TrimSpace(parent.EnvironmentID)
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	now := s.nowUTC()
	graph, issues, missingDeps, incompatDeps, staleRefs := s.buildCompositionEvaluation(ctx, auth, parent, effEnv, req.AIEnabled, corr, now)
	valid := graph.CompositionState == CompositionStateComplete
	res := &SkillCompositionValidationResult{
		SkillID:                        parent.ID,
		Version:                        parent.Version.SemVer,
		Valid:                          valid,
		CompositionState:               graph.CompositionState,
		UIState:                        graph.UIState,
		Graph:                          graph,
		MissingDependencies:            missingDeps,
		IncompatibleDependencies:       incompatDeps,
		CycleCandidatePaths:            graph.CycleCandidatePaths,
		StaleContextRefs:               staleRefs,
		Issues:                         issues,
		DeterministicValidationUsed:    true,
		AIUsed:                         false,
		CorePathFunctionalWithAIOff:    true,
		CompositionIsNotOrchestration:  true,
		WorkflowOrchestrationForbidden: true,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		Substituted:                    false,
		IsExecutable:                   false,
		CorrelationID:                  corr,
		ValidatedAt:                    now,
	}
	if !req.SkipAudit {
		s.appendAudit(SkillCompositionAuditRecord{
			EventID:          s.nextID("aud-std011"),
			Action:           "validate-composition",
			TenantID:         tenantID,
			EnvironmentID:    effEnv,
			SkillID:          parent.ID,
			ParentVersion:    parent.Version.SemVer,
			ActorPrincipalID: auth.PrincipalID,
			Reason:           "validate-skill-composition",
			ValidationState:  string(graph.CompositionState),
			CorrelationID:    corr,
			Timestamp:        now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 2 — Edit Draft Skill Composition Dependencies & Preconditions (CAP-STD-011 §10, §12, §20)
// -------------------------------------------------------------------------

func computeSkillCompositionDelta(before, after *SkillDefinition) SkillCompositionChangeDelta {
	toMap := func(sk *SkillDefinition) map[string]bool {
		m := make(map[string]bool)
		if sk == nil {
			return m
		}
		for _, td := range sk.ToolDependencies {
			m["tool:"+strings.TrimSpace(td.ToolID)+"@"+strings.TrimSpace(td.PinnedVersion)] = td.Required
		}
		for _, sd := range sk.SkillDependencies {
			m["skill:"+strings.TrimSpace(sd.SkillID)+"@"+strings.TrimSpace(sd.PinnedVersion)] = sd.Required
		}
		return m
	}
	bm := toMap(before)
	am := toMap(after)
	var delta SkillCompositionChangeDelta
	for k, aReq := range am {
		if bReq, existed := bm[k]; !existed {
			delta.AddedRefs = append(delta.AddedRefs, fmt.Sprintf("%s(required=%t)", k, aReq))
		} else if bReq != aReq {
			delta.ChangedRefs = append(delta.ChangedRefs, fmt.Sprintf("%s(required:%t->%t)", k, bReq, aReq))
		}
	}
	for k, bReq := range bm {
		if _, exists := am[k]; !exists {
			delta.RemovedRefs = append(delta.RemovedRefs, fmt.Sprintf("%s(required=%t)", k, bReq))
		}
	}
	sort.Strings(delta.AddedRefs)
	sort.Strings(delta.RemovedRefs)
	sort.Strings(delta.ChangedRefs)
	return delta
}

// UpdateSkillCompositionDraft edits dependency references, preconditions, and constraints
// on a mutable draft/partial Skill with optimistic CAS, anti-orchestration enforcement,
// durable persistence, and §20 audit provenance.
func (s *SkillCompositionService) UpdateSkillCompositionDraft(
	ctx context.Context,
	auth AuthContext,
	req UpdateSkillCompositionDraftRequest,
) (*UpdateSkillCompositionDraftResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill composition service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required for optimistic CAS composition update", corr, 400, false)
	}
	if orchErr := validateNoOrchestrationInUpdate(req, corr); orchErr != nil {
		return nil, orchErr
	}
	if txtErr := validateCompositionUpdateTextAndRefs(req, corr); txtErr != nil {
		return nil, txtErr
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	existing, errEnv := s.resolveParentSkill(ctx, auth, tenantID, req.SkillID, "", corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if reqEnv != "" && existing.EnvironmentID != "" && existing.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corr)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, NewError(ErrorCodeConcurrencyConflict, fmt.Sprintf("skill %q revision mismatch: expected %d, current %d", existing.ID, req.ExpectedRevision, existing.Revision), corr, 409, true)
	}
	if !existing.FunctionalState.IsMutable() || existing.Version.IsImmutable {
		return nil, NewError(ErrorCodeImmutableAssetMutation, fmt.Sprintf("skill %q version %q in state %q is immutable; create a new draft version to modify composition", existing.ID, existing.Version.SemVer, existing.FunctionalState), corr, 400, false)
	}

	updated := existing.Clone()
	if req.ClearToolDependencies {
		updated.ToolDependencies = nil
	} else if req.ToolDependencies != nil {
		deps := make([]SkillToolDependencyRef, 0, len(req.ToolDependencies))
		for _, td := range req.ToolDependencies {
			deps = append(deps, SkillToolDependencyRef{
				ToolID:               strings.TrimSpace(td.ToolID),
				PinnedVersion:        strings.TrimSpace(td.PinnedVersion),
				Required:             td.Required,
				Purpose:              strings.TrimSpace(td.Purpose),
				PermissionDisclosure: "tool-invoke-not-inherited",
			})
		}
		updated.ToolDependencies = deps
	}
	if req.ClearSkillDeps {
		updated.SkillDependencies = nil
	} else if req.SkillDependencies != nil {
		deps := make([]SkillDependencyRef, 0, len(req.SkillDependencies))
		for _, sd := range req.SkillDependencies {
			cid := strings.TrimSpace(sd.SkillID)
			cver := strings.TrimSpace(sd.PinnedVersion)
			if cid == existing.ID && cver == existing.Version.SemVer {
				return nil, NewError(ErrorCodeCircularSupersession, fmt.Sprintf("skill %q@%s cannot directly depend on itself (cycle-candidate rejected)", cid, cver), corr, 400, false)
			}
			deps = append(deps, SkillDependencyRef{
				SkillID:       cid,
				PinnedVersion: cver,
				Required:      sd.Required,
				Purpose:       strings.TrimSpace(sd.Purpose),
			})
		}
		updated.SkillDependencies = deps
	}
	if req.ClearPreconditions {
		updated.Preconditions = nil
	} else if req.Preconditions != nil {
		pres := make([]string, 0, len(req.Preconditions))
		for _, p := range req.Preconditions {
			if tr := strings.TrimSpace(p); tr != "" {
				pres = append(pres, tr)
			}
		}
		updated.Preconditions = pres
	}
	if req.Constraints != nil {
		normC := req.Constraints.Clone()
		normC.PermissionLimits = trimNonEmptyStrings(normC.PermissionLimits)
		normC.AILimits = trimNonEmptyStrings(normC.AILimits)
		normC.ExplicitLimitations = trimNonEmptyStrings(normC.ExplicitLimitations)
		normC.NonAIFallbackDescription = strings.TrimSpace(normC.NonAIFallbackDescription)
		if len(normC.PermissionLimits) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "constraints.permission_limits must declare at least one permission limit", corr, 400, false)
		}
		updated.Constraints = normC
	}
	if req.Boundary != nil {
		updated.Boundary = *req.Boundary
	}

	effEnv := strings.TrimSpace(updated.EnvironmentID)
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}

	now := s.nowUTC()
	// Evaluate composition deterministically BEFORE persisting so RejectCycleCandidates can fail closed cleanly
	// regardless of whether an unrelated blocking condition (restricted/cross-env dep) takes aggregate state precedence.
	graph, issues, missingDeps, incompatDeps, staleRefs := s.buildCompositionEvaluation(ctx, auth, updated, effEnv, false, corr, now)
	if req.RejectCycleCandidates && (graph.CompositionState == CompositionStateCycleCandidate || len(graph.CycleCandidatePaths) > 0) {
		return nil, NewError(ErrorCodeCircularSupersession, "composition edit introduces a transitive cycle-candidate path", corr, 400, false)
	}

	delta := computeSkillCompositionDelta(existing, updated)
	actor := sanitizeAuditActor(auth.PrincipalID)
	reason := strings.TrimSpace(req.Reason)
	updated.Revision = existing.Revision + 1
	updated.UpdatedAt = now
	updated.Provenance.UpdatedBy = actor
	updated.Provenance.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         actor,
		Reason:        reason,
		OldMetadata:   fmt.Sprintf("removed=%s", strings.Join(delta.RemovedRefs, ";")),
		NewMetadata:   fmt.Sprintf("state=%s|added=%s|changed=%s", graph.CompositionState, strings.Join(delta.AddedRefs, ";"), strings.Join(delta.ChangedRefs, ";")),
		Version:       updated.Version.SemVer,
		TenantID:      tenantID,
		EnvironmentID: updated.EnvironmentID,
		CorrelationID: corr,
		Action:        "update-skill-composition",
	})

	if err := s.skillStore.Update(ctx, updated, req.ExpectedRevision); err != nil {
		if errors.Is(err, ErrSkillImmutable) {
			return nil, NewError(ErrorCodeImmutableAssetMutation, "skill version is immutable", corr, 400, false)
		}
		if errors.Is(err, ErrConcurrencyConflict) {
			return nil, NewError(ErrorCodeConcurrencyConflict, "concurrent modification detected on skill composition update", corr, 409, true)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to persist skill composition update", corr, 500, true)
	}
	reloaded, _ := s.skillStore.GetByVersion(ctx, tenantID, updated.ID, updated.Version.SemVer)
	if reloaded == nil {
		reloaded = updated
	}

	s.appendAudit(SkillCompositionAuditRecord{
		EventID:          s.nextID("aud-std011"),
		Action:           "update-composition",
		TenantID:         tenantID,
		EnvironmentID:    reloaded.EnvironmentID,
		SkillID:          reloaded.ID,
		ParentVersion:    reloaded.Version.SemVer,
		ActorPrincipalID: actor,
		Reason:           reason,
		AddedRefs:        cloneStrings(delta.AddedRefs),
		RemovedRefs:      cloneStrings(delta.RemovedRefs),
		ChangedRefs:      cloneStrings(delta.ChangedRefs),
		ValidationState:  string(graph.CompositionState),
		CorrelationID:    corr,
		Timestamp:        now,
	})

	valRes := &SkillCompositionValidationResult{
		SkillID:                        reloaded.ID,
		Version:                        reloaded.Version.SemVer,
		Valid:                          graph.CompositionState == CompositionStateComplete,
		CompositionState:               graph.CompositionState,
		UIState:                        graph.UIState,
		Graph:                          graph,
		MissingDependencies:            missingDeps,
		IncompatibleDependencies:       incompatDeps,
		CycleCandidatePaths:            graph.CycleCandidatePaths,
		StaleContextRefs:               staleRefs,
		Issues:                         issues,
		DeterministicValidationUsed:    true,
		AIUsed:                         false,
		CorePathFunctionalWithAIOff:    true,
		CompositionIsNotOrchestration:  true,
		WorkflowOrchestrationForbidden: true,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		Substituted:                    false,
		IsExecutable:                   false,
		CorrelationID:                  corr,
		ValidatedAt:                    now,
	}

	return &UpdateSkillCompositionDraftResult{
		Skill:                         reloaded,
		Delta:                         delta,
		Validation:                    valRes,
		CompositionIsNotOrchestration: true,
		IsExecutable:                  false,
		CorrelationID:                 corr,
		UpdatedAt:                     now,
	}, nil
}

// -------------------------------------------------------------------------
// §20 Provenance & Audit Query (Cold-Restart Durable + Bounded Volatile)
// -------------------------------------------------------------------------

func splitAuditCSV(raw string) []string {
	tr := strings.TrimSpace(raw)
	if tr == "" {
		return nil
	}
	parts := strings.Split(tr, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ListCompositionAudit returns tenant- and environment-filtered CAP-STD-011 §20 provenance
// audit records, merging durable persisted Class 2 composition edits from SkillStore
// (surviving cold restarts) with bounded in-memory volatile inspect/validate records.
func (s *SkillCompositionService) ListCompositionAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, skillID string,
) ([]SkillCompositionAuditRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std011")
	if s == nil {
		return nil, NewError(ErrorCodeInternalError, "skill composition service is unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	out := make([]SkillCompositionAuditRecord, 0)
	seen := make(map[string]bool)
	dedupKey := func(action, skID, ver, cID string, ts time.Time) string {
		return fmt.Sprintf("%s|%s|%s|%s|%d", action, skID, ver, cID, ts.UTC().UnixNano())
	}

	s.mu.RLock()
	for _, rec := range s.audit {
		if rec.TenantID != tenantID {
			continue
		}
		if skillID != "" && rec.SkillID != skillID {
			continue
		}
		if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		cp := rec
		cp.AddedRefs = cloneStrings(rec.AddedRefs)
		cp.RemovedRefs = cloneStrings(rec.RemovedRefs)
		cp.ChangedRefs = cloneStrings(rec.ChangedRefs)
		out = append(out, cp)
		seen[dedupKey(rec.Action, rec.SkillID, rec.ParentVersion, rec.CorrelationID, rec.Timestamp)] = true
	}
	s.mu.RUnlock()

	if s.skillStore != nil {
		var ids []string
		if skillID != "" {
			ids = []string{skillID}
		} else if all, lErr := s.skillStore.List(ctx, tenantID); lErr == nil {
			for _, sk := range all {
				if sk != nil {
					ids = append(ids, sk.ID)
				}
			}
		}
		for _, sid := range ids {
			versions, vErr := s.skillStore.ListVersions(ctx, tenantID, sid)
			if vErr != nil {
				continue
			}
			for _, sv := range versions {
				if sv == nil || strings.TrimSpace(sv.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, sv.EnvironmentID) {
					continue
				}
				for _, ar := range sv.AuditTrail {
					if ar.Action != "update-skill-composition" {
						continue
					}
					k := dedupKey("update-composition", sv.ID, ar.Version, ar.CorrelationID, ar.Timestamp)
					if seen[k] {
						continue
					}
					seen[k] = true
					valState := ""
					var added, changed, removed []string
					if strings.HasPrefix(ar.OldMetadata, "removed=") {
						removed = splitAuditCSV(strings.TrimPrefix(ar.OldMetadata, "removed="))
					}
					for _, seg := range strings.Split(ar.NewMetadata, "|") {
						if v, ok := strings.CutPrefix(seg, "state="); ok {
							valState = strings.TrimSpace(v)
						} else if v, ok := strings.CutPrefix(seg, "added="); ok {
							added = splitAuditCSV(v)
						} else if v, ok := strings.CutPrefix(seg, "changed="); ok {
							changed = splitAuditCSV(v)
						}
					}
					out = append(out, SkillCompositionAuditRecord{
						EventID:          fmt.Sprintf("persisted-%s-%s-%d", sv.ID, ar.Version, ar.Timestamp.UTC().UnixNano()),
						Action:           "update-composition",
						TenantID:         tenantID,
						EnvironmentID:    sv.EnvironmentID,
						SkillID:          sv.ID,
						ParentVersion:    ar.Version,
						ActorPrincipalID: sanitizeAuditActor(ar.Actor),
						Reason:           ar.Reason,
						AddedRefs:        added,
						RemovedRefs:      removed,
						ChangedRefs:      changed,
						ValidationState:  valState,
						CorrelationID:    ar.CorrelationID,
						Timestamp:        ar.Timestamp,
					})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})
	return out, nil
}

func timePtrIfNonZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t
	return &v
}

func isRuntimeAvailabilityAttested(rt RuntimeAvailabilityStatus) bool {
	if !rt.CheckedAt.IsZero() || !rt.ExpiresAt.IsZero() || rt.IsAvailable ||
		strings.TrimSpace(rt.AuthoritativeSource) != "" || strings.TrimSpace(rt.EvidenceRef) != "" {
		return true
	}
	hs := strings.ToLower(strings.TrimSpace(rt.HealthStatus))
	return hs != "" && hs != "unverified" && hs != "unknown"
}

func trimNonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if tr := strings.TrimSpace(s); tr != "" {
			out = append(out, tr)
		}
	}
	return out
}

// Clone returns a deep copy of SkillConstraints so caller mutations never alias store state.
func (c SkillConstraints) Clone() SkillConstraints {
	return SkillConstraints{
		PermissionLimits:         cloneStringsPreserveEmpty(c.PermissionLimits),
		AILimits:                 cloneStringsPreserveEmpty(c.AILimits),
		IsAIPowered:              c.IsAIPowered,
		HasNonAIFallback:         c.HasNonAIFallback,
		NonAIFallbackDescription: c.NonAIFallbackDescription,
		ExplicitLimitations:      cloneStringsPreserveEmpty(c.ExplicitLimitations),
	}
}
