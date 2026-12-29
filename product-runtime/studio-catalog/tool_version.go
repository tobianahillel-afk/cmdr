// Package studiocatalog implements CAP-STD-006 — Tool Versioning, Compatibility and Deprecation
// conforming to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-006-tool-versioning-compatibility-and-deprecation.md,
// OBJ-VERSION (cmdr-product-spec/05-domain-model/objects/version.md), REQ-PROD-006, REQ-PROD-016,
// REQ-OBJ-009, and REQ-SEC-001.
//
// Core invariants:
//   - Deprecated != disabled != deleted != superseded != retired-reference.
//   - Historical pinned versions remain resolvable and visible; silent upgrade is strictly forbidden.
//   - Unknown, unavailable, or stale provider/runtime state yields explicit unknown/partial/stale
//     compatibility rather than fabricated compatibility.
//   - Version comparison and compatibility assessment operate deterministically with AI off.
//   - All 5 execution verbs remain permanently blocked with 400 execution-blocked (REQ-PROD-006).
package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxInMemoryVersionAudit = 2048

// Canonical CAP-STD-006 compatibility & lifecycle status labels.
type ToolCompatibilityStatus string

const (
	ToolCompatCompatible   ToolCompatibilityStatus = "compatible"
	ToolCompatPartial      ToolCompatibilityStatus = "partial"
	ToolCompatUnknown      ToolCompatibilityStatus = "unknown"
	ToolCompatStale        ToolCompatibilityStatus = "stale"
	ToolCompatIncompatible ToolCompatibilityStatus = "incompatible"
)

// Canonical CAP-STD-006 version comparison verdict labels.
type ToolVersionComparisonVerdict string

const (
	ComparisonVerdictCompatible         ToolVersionComparisonVerdict = "compatible"
	ComparisonVerdictConditionalMigrate ToolVersionComparisonVerdict = "conditional-migration"
	ComparisonVerdictBreakingIncompat   ToolVersionComparisonVerdict = "breaking-incompatible"
)

// CanonicalToolVersionState normalizes internal ToolFunctionalState to CAP-STD-006 §14 states:
// draft, current (available-reference / review-ready), deprecated, disabled, superseded, retired-reference.
func CanonicalToolVersionState(state ToolFunctionalState) string {
	switch state {
	case ToolStateDraft:
		return "draft"
	case ToolStateAvailableReference, ToolStateReviewReady:
		return "current"
	case ToolStateDeprecated:
		return "deprecated"
	case ToolStateDisabled:
		return "disabled"
	case ToolStateSuperseded:
		return "superseded"
	case ToolStateRetiredReference:
		return "retired-reference"
	default:
		return "unknown"
	}
}

// ToolVersionSummary is a secret-safe summary row for a pinned Tool version.
type ToolVersionSummary struct {
	ToolID                  string              `json:"tool_id"`
	VersionID               string              `json:"version_id"`
	SemVer                  string              `json:"semver"`
	FunctionalState         ToolFunctionalState `json:"functional_state"`
	CanonicalState          string              `json:"canonical_state"`
	IsImmutable             bool                `json:"is_immutable"`
	HistoricalRefResolvable bool                `json:"historical_ref_resolvable"`
	SupersededBy            string              `json:"superseded_by,omitempty"`
	Supersedes              string              `json:"supersedes,omitempty"`
	BreakingChangeCount     int                 `json:"breaking_change_count,omitempty"`
	CreatedAt               time.Time           `json:"created_at"`
}

// HistoricalToolCallRef is a read-only provenance reference to a historical Tool Call pinning this version (CAP-STD-006 §9).
type HistoricalToolCallRef struct {
	CallID        string                 `json:"call_id"`
	RunID         string                 `json:"run_id,omitempty"`
	ToolVersion   string                 `json:"tool_version"`
	State         ToolCallLifecycleState `json:"state"`
	CorrelationID string                 `json:"correlation_id"`
	PreparedAt    time.Time              `json:"prepared_at"`
}

// ToolVersionReplacementRef is a read-only navigable replacement pointer (never triggers auto-upgrade, CAP-STD-006 §17).
type ToolVersionReplacementRef struct {
	ToolID          string `json:"tool_id"`
	Version         string `json:"version"`
	InspectPath     string `json:"inspect_path"`
	NoSilentUpgrade bool   `json:"no_silent_upgrade"`
}

// ToolVersionDetailView is the Class 0 CAP-STD-006 version inspection projection.
type ToolVersionDetailView struct {
	Tool                    *ToolDefinition            `json:"tool"`
	PinnedVersion           string                     `json:"pinned_version"`
	CanonicalState          string                     `json:"canonical_state"`
	HistoricalRefResolvable bool                       `json:"historical_ref_resolvable"`
	SilentUpgradePerformed  bool                       `json:"silent_upgrade_performed"` // Always false
	NoSilentUpgrade         bool                       `json:"no_silent_upgrade"`        // Always true
	ReproducibilityImpact   string                     `json:"reproducibility_impact"`
	DeprecationNotice       *ToolDeprecationNotice     `json:"deprecation_notice,omitempty"`
	DisabledNotice          *ToolLifecycleActionNotice `json:"disabled_notice,omitempty"`
	RetiredNotice           *ToolLifecycleActionNotice `json:"retired_notice,omitempty"`
	Supersession            Supersession               `json:"supersession"`
	ReplacementRef          *ToolVersionReplacementRef `json:"replacement_ref,omitempty"`
	VersionProvenance       *ToolVersionMetadata       `json:"version_provenance,omitempty"`
	HistoricalCallRefs      []HistoricalToolCallRef    `json:"historical_call_refs,omitempty"`
	HistoricalCallCount     int                        `json:"historical_call_count"`
	HistoricalCallsFiltered bool                       `json:"historical_calls_filtered,omitempty"`
	AvailableVersions       []ToolVersionSummary       `json:"available_versions"`
	IsExecutable            bool                       `json:"is_executable"` // Always false (REQ-PROD-006)
	CorrelationID           string                     `json:"correlation_id"`
	InspectedAt             time.Time                  `json:"inspected_at"`
}

// ToolVersionDiffEntry captures a single deterministic contract difference between two pinned versions.
type ToolVersionDiffEntry struct {
	Category   string `json:"category"`
	Field      string `json:"field"`
	Breaking   bool   `json:"breaking"`
	OldValue   string `json:"old_value,omitempty"`
	NewValue   string `json:"new_value,omitempty"`
	ImpactNote string `json:"impact_note"`
}

// ToolVersionMatrixRow is a deterministic AI-free comparison matrix row (CAP-STD-006 §13, §25 Given 3).
type ToolVersionMatrixRow struct {
	Dimension  string `json:"dimension"`
	FromValue  string `json:"from_value"`
	ToValue    string `json:"to_value"`
	Changed    bool   `json:"changed"`
	Breaking   bool   `json:"breaking"`
	Assessment string `json:"assessment"`
}

// CompareToolVersionsRequest compares two exact pinned versions of a Tool (Class 0, AI-free).
type CompareToolVersionsRequest struct {
	TenantRef     string `json:"tenant_ref"`
	ToolID        string `json:"tool_id"`
	FromVersion   string `json:"from_version"`
	ToVersion     string `json:"to_version"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only: avoids read-amplification audit flood during passive GET page hydration
}

// CompareToolVersionsResult is the deterministic CAP-STD-006 version comparison matrix.
type CompareToolVersionsResult struct {
	ToolID                 string                       `json:"tool_id"`
	TenantID               string                       `json:"tenant_id"`
	EnvironmentID          string                       `json:"environment_id,omitempty"`
	FromVersion            string                       `json:"from_version"`
	ToVersion              string                       `json:"to_version"`
	FromState              string                       `json:"from_state"`
	ToState                string                       `json:"to_state"`
	Verdict                ToolVersionComparisonVerdict `json:"verdict"`
	HasBreakingChanges     bool                         `json:"has_breaking_changes"`
	SemVerAlignmentWarning string                       `json:"semver_alignment_warning,omitempty"`
	BreakingChanges        []ToolVersionDiffEntry       `json:"breaking_changes,omitempty"`
	NonBreakingChanges     []ToolVersionDiffEntry       `json:"non_breaking_changes,omitempty"`
	MatrixRows             []ToolVersionMatrixRow       `json:"matrix_rows"`
	MigrationChecklist     []string                     `json:"migration_checklist"`
	DeterministicMatrix    bool                         `json:"deterministic_matrix"`     // Always true
	AIRequired             bool                         `json:"ai_required"`              // Always false (REQ-PROD-016)
	SilentUpgradePerformed bool                         `json:"silent_upgrade_performed"` // Always false
	CorrelationID          string                       `json:"correlation_id"`
	ComparedAt             time.Time                    `json:"compared_at"`
}

// DependencyCompatibilityItem captures a single provider/runtime/dependency compatibility assessment.
type DependencyCompatibilityItem struct {
	RefID       string                  `json:"ref_id"`
	Kind        string                  `json:"kind"`
	Optional    bool                    `json:"optional"`
	Status      ToolCompatibilityStatus `json:"status"`
	HealthState string                  `json:"health_state,omitempty"`
	Reason      string                  `json:"reason"`
}

// ConsumerCompatibilityItem captures consumer reproducibility and migration impact for a pinned Tool version.
type ConsumerCompatibilityItem struct {
	ConsumerKind             string `json:"consumer_kind"` // "skill", "workflow", "automation-agent", "tool-call", "declared"
	ConsumerRef              string `json:"consumer_ref"`
	PinnedVersion            string `json:"pinned_version"`
	Status                   string `json:"status"` // "compatible", "deprecated-pinned", "superseded-pinned", "incompatible", "unresolved"
	ReproducibilityPreserved bool   `json:"reproducibility_preserved"`
	SilentUpgradeBlocked     bool   `json:"silent_upgrade_blocked"` // Always true
	Note                     string `json:"note"`
}

// AssessToolCompatibilityRequest evaluates provider/runtime/dependency & consumer compatibility (Class 1).
type AssessToolCompatibilityRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	ToolID        string `json:"tool_id"`
	ToolVersion   string `json:"tool_version"`
	TargetVersion string `json:"target_version,omitempty"` // Optional migration candidate for consumer impact
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only: avoids read-amplification audit flood during passive GET page hydration
}

// ToolCompatibilityAssessmentResult is the deterministic Class 1 CAP-STD-006 compatibility verdict.
type ToolCompatibilityAssessmentResult struct {
	AssessmentID                 string                        `json:"assessment_id"`
	ToolID                       string                        `json:"tool_id"`
	ToolVersion                  string                        `json:"tool_version"`
	TargetVersion                string                        `json:"target_version,omitempty"`
	TenantID                     string                        `json:"tenant_id"`
	EnvironmentID                string                        `json:"environment_id,omitempty"`
	CanonicalState               string                        `json:"canonical_state"`
	OverallCompatibility         ToolCompatibilityStatus       `json:"overall_compatibility"`
	UIState                      string                        `json:"ui_state"` // "ready", "partial", "stale"
	ReproducibilityStatus        string                        `json:"reproducibility_status"`
	DependencyResults            []DependencyCompatibilityItem `json:"dependency_results"`
	ConsumerResults              []ConsumerCompatibilityItem   `json:"consumer_results"`
	UnresolvedDependencies       []string                      `json:"unresolved_dependencies,omitempty"`
	UnresolvedConsumers          []string                      `json:"unresolved_consumers,omitempty"`
	PermissionFilteredConsumers  int                           `json:"permission_filtered_consumers,omitempty"`
	TargetComparison             *CompareToolVersionsResult    `json:"target_comparison,omitempty"`
	DeterministicEvaluated       bool                          `json:"deterministic_evaluated"`        // Always true
	AIRequired                   bool                          `json:"ai_required"`                    // Always false
	SilentUpgradePerformed       bool                          `json:"silent_upgrade_performed"`       // Always false
	GrantsExecutionAuthorization bool                          `json:"grants_execution_authorization"` // Always false
	CorrelationID                string                        `json:"correlation_id"`
	AssessedAt                   time.Time                     `json:"assessed_at"`
}

// CreateToolVersionRequest creates a new immutable pinned SemVer snapshot from an existing Tool (Class 2).
type CreateToolVersionRequest struct {
	TenantRef           string                `json:"tenant_ref"`
	ToolID              string                `json:"tool_id"`
	BaseVersion         string                `json:"base_version,omitempty"` // Defaults to latest stored version
	NewVersion          string                `json:"new_version"`            // Strict SemVer required
	Description         string                `json:"description,omitempty"`
	Purpose             string                `json:"purpose,omitempty"`
	ExecutionNature     ExecutionNature       `json:"execution_nature,omitempty"`
	Boundary            *ToolContractBoundary `json:"boundary,omitempty"`
	SupportedOperations []string              `json:"supported_operations,omitempty"`
	Operations          []ToolOperation       `json:"operations,omitempty"`
	Parameters          []Parameter           `json:"parameters,omitempty"`
	OutputParameters    []Parameter           `json:"output_parameters,omitempty"`
	Dependencies        []Dependency          `json:"dependencies,omitempty"`
	ProviderRefs        []ProviderReference   `json:"provider_refs,omitempty"`
	Consumers           []Consumer            `json:"consumers,omitempty"`
	ActionClass         *ActionClass          `json:"action_class,omitempty"`
	RiskClassification  RiskClassification    `json:"risk_classification,omitempty"`
	SideEffects         *SideEffectContext    `json:"side_effects,omitempty"`
	Limitations         []string              `json:"limitations,omitempty"`
	ChangeSummary       string                `json:"change_summary,omitempty"`
	Reason              string                `json:"reason"`
	CorrelationID       string                `json:"correlation_id,omitempty"`
}

// CreateToolVersionResponse returns the newly registered immutable version and its comparison vs BaseVersion.
type CreateToolVersionResponse struct {
	Tool                   *ToolDefinition            `json:"tool"`
	BaseVersion            string                     `json:"base_version"`
	Comparison             *CompareToolVersionsResult `json:"comparison,omitempty"`
	SilentUpgradePerformed bool                       `json:"silent_upgrade_performed"` // Always false
	IsExecutable           bool                       `json:"is_executable"`            // Always false
	CorrelationID          string                     `json:"correlation_id"`
	CreatedAt              time.Time                  `json:"created_at"`
}

// DeprecateToolVersionRequest deprecates an exact pinned Tool version without deleting or upgrading consumers (Class 2).
type DeprecateToolVersionRequest struct {
	TenantRef          string     `json:"tenant_ref"`
	ToolID             string     `json:"tool_id"`
	ToolVersion        string     `json:"tool_version"`
	Reason             string     `json:"reason"`
	MigrationNotice    string     `json:"migration_notice,omitempty"`
	ReplacementToolID  string     `json:"replacement_tool_id,omitempty"`
	ReplacementVersion string     `json:"replacement_version,omitempty"`
	TargetRetirementAt *time.Time `json:"target_retirement_at,omitempty"`
	CorrelationID      string     `json:"correlation_id,omitempty"`
}

// SupersedeToolVersionRequest atomically marks OlderVersion superseded by NewerVersion on the same Tool (Class 2).
type SupersedeToolVersionRequest struct {
	TenantRef       string `json:"tenant_ref"`
	ToolID          string `json:"tool_id"`
	OlderVersion    string `json:"older_version"`
	NewerVersion    string `json:"newer_version"`
	Reason          string `json:"reason"`
	MigrationNotice string `json:"migration_notice,omitempty"`
	CorrelationID   string `json:"correlation_id,omitempty"`
}

// SupersedeToolVersionResponse returns both versions after atomic supersession.
type SupersedeToolVersionResponse struct {
	OlderVersion            *ToolDefinition `json:"older_version"`
	NewerVersion            *ToolDefinition `json:"newer_version"`
	HistoricalRefResolvable bool            `json:"historical_ref_resolvable"` // Always true
	SilentUpgradePerformed  bool            `json:"silent_upgrade_performed"`  // Always false
	CorrelationID           string          `json:"correlation_id"`
	SupersededAt            time.Time       `json:"superseded_at"`
}

// ToolVersionLifecycleActionRequest disables or retires-reference on an exact pinned Tool version (Class 2).
type ToolVersionLifecycleActionRequest struct {
	TenantRef     string `json:"tenant_ref"`
	ToolID        string `json:"tool_id"`
	ToolVersion   string `json:"tool_version"`
	Reason        string `json:"reason"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// ToolVersionAuditRecord captures immutable CAP-STD-006 §20 provenance.
type ToolVersionAuditRecord struct {
	EventID             string    `json:"event_id"`
	Action              string    `json:"action"` // create-version, compare-versions, assess-compatibility, deprecate-version, supersede-version, disable-version, retire-reference
	TenantID            string    `json:"tenant_id"`
	EnvironmentID       string    `json:"environment_id,omitempty"`
	ToolID              string    `json:"tool_id"`
	OldVersion          string    `json:"old_version,omitempty"`
	NewVersion          string    `json:"new_version,omitempty"`
	ActorPrincipalID    string    `json:"actor_principal_id"`
	Reason              string    `json:"reason"`
	CompatibilityResult string    `json:"compatibility_result,omitempty"`
	DependencySnapshot  []string  `json:"dependency_snapshot,omitempty"`
	SupersessionRef     string    `json:"supersession_ref,omitempty"`
	CorrelationID       string    `json:"correlation_id"`
	Timestamp           time.Time `json:"timestamp"`
}

// ToolVersionService implements CAP-STD-006 (Tool Versioning, Compatibility and Deprecation).
type ToolVersionService struct {
	store               VersionLifecycleStore
	toolSvc             *DefaultToolService
	boundaries          *DependencyBoundaryService
	calls               ToolCallStore
	outputContracts     ToolOutputContractStore
	skills              SkillStore
	runtimeHealthMaxAge time.Duration
	now                 func() time.Time
	seq                 uint64
	mu                  sync.RWMutex
	audit               []ToolVersionAuditRecord
}

// NewToolVersionService constructs a CAP-STD-006 ToolVersionService over a VersionLifecycleStore.
func NewToolVersionService(store ToolStore, toolSvc *DefaultToolService, boundaries *DependencyBoundaryService) *ToolVersionService {
	var vls VersionLifecycleStore
	if cast, ok := store.(VersionLifecycleStore); ok {
		vls = cast
	}
	return &ToolVersionService{
		store:               vls,
		toolSvc:             toolSvc,
		boundaries:          boundaries,
		runtimeHealthMaxAge: DefaultRuntimeHealthMaxAge,
		now:                 func() time.Time { return time.Now().UTC() },
	}
}

// WithToolCallStore wires read-only historical Tool Call provenance lookup (CAP-STD-006 §9).
func (s *ToolVersionService) WithToolCallStore(calls ToolCallStore) *ToolVersionService {
	s.calls = calls
	return s
}

// WithOutputContractStore wires versioned output contract comparison (CAP-STD-005 <-> CAP-STD-006).
func (s *ToolVersionService) WithOutputContractStore(contracts ToolOutputContractStore) *ToolVersionService {
	s.outputContracts = contracts
	return s
}

// WithSkillStore wires live Skill consumer impact assessment (CAP-STD-010 <-> CAP-STD-006).
func (s *ToolVersionService) WithSkillStore(skills SkillStore) *ToolVersionService {
	s.skills = skills
	return s
}

// WithClock overrides the service clock for deterministic testing.
func (s *ToolVersionService) WithClock(fn func() time.Time) *ToolVersionService {
	if fn != nil {
		s.now = fn
	}
	return s
}

func (s *ToolVersionService) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *ToolVersionService) nextID(prefix string) string {
	return generateUniqueStudioID(prefix, &s.seq)
}

func (s *ToolVersionService) resolveCorrelation(raw string) (string, *ErrorEnvelope) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return s.nextID("corr-std006"), nil
	}
	if raw != trimmed || len(trimmed) > maxStoreIdentifierLen || hasControlRune(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", s.nextID("corr-std006"), 400, false)
	}
	return trimmed, nil
}

func sanitizeVersionText(raw, fieldName, corrID string, required bool) (string, *ErrorEnvelope) {
	if hasControlRune(raw) {
		return "", NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s contains forbidden control characters", fieldName), corrID, 400, false)
	}
	if looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeRestrictedInput, fmt.Sprintf("%s must not contain raw credentials or secrets", fieldName), corrID, 400, false)
	}
	trimmed := strings.TrimSpace(raw)
	if required && trimmed == "" {
		return "", NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s is required", fieldName), corrID, 400, false)
	}
	return trimmed, nil
}

func (s *ToolVersionService) appendAudit(rec ToolVersionAuditRecord) {
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	if looksLikeRawSecret(rec.Reason) || hasControlRune(rec.Reason) {
		rec.Reason = "[REDACTED]"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audit) >= maxInMemoryVersionAudit {
		// Evict oldest volatile entry to keep memory strictly bounded (Class 2 mutations persist durably in ToolDefinition.AuditTrail).
		copy(s.audit, s.audit[1:])
		s.audit[len(s.audit)-1] = rec
		return
	}
	s.audit = append(s.audit, rec)
}

// parseToolVersionRef splits a canonical "<tool_id>@<version>" reference on the LAST '@',
// preserving tool IDs that legitimately contain '@' (e.g. "team@dns-tool@2.0.0").
func parseToolVersionRef(ref string) (toolID, version string, ok bool) {
	s := strings.TrimSpace(ref)
	idx := strings.LastIndexByte(s, '@')
	if idx <= 0 || idx >= len(s)-1 {
		return "", "", false
	}
	return s[:idx], s[idx+1:], true
}

func snapshotToolDependencyRefs(tool *ToolDefinition) []string {
	if tool == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, d := range tool.Dependencies {
		entry := strings.ToLower(strings.TrimSpace(d.Kind)) + ":" + strings.TrimSpace(d.RefID)
		if d.VersionConstraint != "" {
			entry += "@" + strings.TrimSpace(d.VersionConstraint)
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	for _, p := range tool.ProviderRefs {
		entry := strings.ToLower(strings.TrimSpace(p.ProviderType)) + ":" + strings.TrimSpace(p.ProviderID)
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	sort.Strings(out)
	return out
}

func (s *ToolVersionService) resolveScopedVersion(
	ctx context.Context,
	auth AuthContext,
	tenantID, toolID, version string,
	corrID string,
) (*ToolDefinition, *ErrorEnvelope) {
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "version lifecycle store is unavailable", corrID, 500, false)
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil || looksLikeRawSecret(toolID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid tool_id", corrID, 400, false)
	}
	var tool *ToolDefinition
	var err error
	v := strings.TrimSpace(version)
	if v != "" {
		if !isPinnedToolVersion(v) || looksLikeRawSecret(v) {
			return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required (floating tags such as latest/any/ranges are forbidden)", corrID, 400, false)
		}
		tool, err = s.store.GetByVersion(ctx, tenantID, toolID, v)
	} else {
		tool, err = s.store.Get(ctx, tenantID, toolID)
	}
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to load tool version", corrID, 500, true)
	}
	if tool == nil || strings.TrimSpace(tool.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, tool.EnvironmentID) {
		return nil, NewAssetNotFoundError(toolID, tenantID, corrID)
	}
	return tool, nil
}

func buildToolVersionSummary(t *ToolDefinition) ToolVersionSummary {
	bc := 0
	if t.VersionProvenance != nil {
		bc = t.VersionProvenance.BreakingChangeCount
	}
	return ToolVersionSummary{
		ToolID:                  t.ID,
		VersionID:               t.Version.VersionID,
		SemVer:                  t.Version.SemVer,
		FunctionalState:         t.FunctionalState,
		CanonicalState:          CanonicalToolVersionState(t.FunctionalState),
		IsImmutable:             t.Version.IsImmutable,
		HistoricalRefResolvable: true,
		SupersededBy:            t.Supersession.SupersededBy,
		Supersedes:              t.Supersession.Supersedes,
		BreakingChangeCount:     bc,
		CreatedAt:               t.Version.CreatedAt,
	}
}

func buildReplacementRef(tool *ToolDefinition) *ToolVersionReplacementRef {
	if tool == nil {
		return nil
	}
	if tool.Deprecation != nil && strings.TrimSpace(tool.Deprecation.ReplacementVersion) != "" {
		repID := strings.TrimSpace(tool.Deprecation.ReplacementToolID)
		if repID == "" {
			repID = tool.ID
		}
		repVer := strings.TrimSpace(tool.Deprecation.ReplacementVersion)
		return &ToolVersionReplacementRef{
			ToolID:          repID,
			Version:         repVer,
			InspectPath:     fmt.Sprintf("/studio/tools/%s?version=%s", url.PathEscape(repID), url.QueryEscape(repVer)),
			NoSilentUpgrade: true,
		}
	}
	if tool.Supersession.IsSuperseded && strings.TrimSpace(tool.Supersession.SupersededBy) != "" {
		if idPart, verPart, ok := parseToolVersionRef(tool.Supersession.SupersededBy); ok {
			return &ToolVersionReplacementRef{
				ToolID:          idPart,
				Version:         verPart,
				InspectPath:     fmt.Sprintf("/studio/tools/%s?version=%s", url.PathEscape(idPart), url.QueryEscape(verPart)),
				NoSilentUpgrade: true,
			}
		}
	}
	return nil
}

func reproducibilityImpactForState(state ToolFunctionalState) string {
	switch state {
	case ToolStateDraft:
		return "mutable-draft-not-pinned-for-reproduction"
	case ToolStateAvailableReference, ToolStateReviewReady:
		return "reproducible-pinned-current"
	case ToolStateDeprecated:
		return "reproducible-pinned-deprecated-no-silent-upgrade"
	case ToolStateSuperseded:
		return "reproducible-pinned-superseded-explicit-migration-required"
	case ToolStateDisabled:
		return "historical-ref-preserved-invocation-blocked-disabled"
	case ToolStateRetiredReference:
		return "historical-ref-preserved-read-only-retired-reference"
	default:
		return "unknown"
	}
}

// -------------------------------------------------------------------------
// Class 0 — Inspect Pinned Tool Version Detail (CAP-STD-006 §1, §14, §15, §25 Given 1)
// -------------------------------------------------------------------------

// InspectToolVersionDetail inspects an exact pinned Tool version without ever silently
// upgrading a deprecated, superseded, disabled, or retired-reference version.
func (s *ToolVersionService) InspectToolVersionDetail(
	ctx context.Context,
	auth AuthContext,
	tenantRef, toolID, version, correlationID string,
) (*ToolVersionDetailView, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(correlationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionRead) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionRead, corr)
	}
	tenantID := strings.TrimSpace(tenantRef)
	tool, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, toolID, version, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	now := s.nowTime()
	safeTool := sanitizeToolForHTTP(tool)
	if s.toolSvc != nil {
		safeTool.RuntimeAvailability = s.toolSvc.projectToolRuntimeAvailability(safeTool, now)
	} else {
		safeTool.RuntimeAvailability, _ = evaluateToolRuntimeHealthProof(safeTool, safeTool.RuntimeAvailability, now, s.runtimeHealthMaxAge)
	}

	pinnedSemVer := canonicalToolVersionKey(safeTool)
	allRaw, _ := s.store.ListVersions(ctx, tenantID, safeTool.ID)
	summaries := make([]ToolVersionSummary, 0, len(allRaw))
	for _, vt := range allRaw {
		if vt == nil || !EnvironmentVisibleToCaller(auth, vt.EnvironmentID) {
			continue
		}
		summaries = append(summaries, buildToolVersionSummary(vt))
	}

	var histCalls []HistoricalToolCallRef
	histCount := 0
	histFiltered := false
	if s.calls != nil {
		if calls, cErr := s.calls.List(ctx, tenantID); cErr == nil {
			canReadCalls := auth.HasPermission(PermStudioControlRoomRead)
			for _, c := range calls {
				if c == nil || c.ToolID != safeTool.ID || !EnvironmentVisibleToCaller(auth, c.EnvironmentID) {
					continue
				}
				if strings.TrimSpace(c.ToolVersion) != pinnedSemVer && strings.TrimSpace(c.ToolVersion) != strings.TrimSpace(safeTool.Version.VersionID) {
					continue
				}
				histCount++
				if canReadCalls {
					histCalls = append(histCalls, HistoricalToolCallRef{
						CallID:        c.CallID,
						RunID:         c.RunID,
						ToolVersion:   c.ToolVersion,
						State:         c.State,
						CorrelationID: c.CorrelationID,
						PreparedAt:    c.CreatedAt,
					})
				} else {
					histFiltered = true
				}
			}
			sort.Slice(histCalls, func(i, j int) bool { return histCalls[i].CallID < histCalls[j].CallID })
		}
	}

	return &ToolVersionDetailView{
		Tool:                    safeTool,
		PinnedVersion:           pinnedSemVer,
		CanonicalState:          CanonicalToolVersionState(safeTool.FunctionalState),
		HistoricalRefResolvable: true,
		SilentUpgradePerformed:  false,
		NoSilentUpgrade:         true,
		ReproducibilityImpact:   reproducibilityImpactForState(safeTool.FunctionalState),
		DeprecationNotice:       safeTool.Deprecation,
		DisabledNotice:          safeTool.DisabledNotice,
		RetiredNotice:           safeTool.RetiredNotice,
		Supersession:            safeTool.Supersession,
		ReplacementRef:          buildReplacementRef(safeTool),
		VersionProvenance:       safeTool.VersionProvenance,
		HistoricalCallRefs:      histCalls,
		HistoricalCallCount:     histCount,
		HistoricalCallsFiltered: histFiltered,
		AvailableVersions:       summaries,
		IsExecutable:            false,
		CorrelationID:           corr,
		InspectedAt:             now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 0 — Deterministic AI-Free Version Comparison Matrix (CAP-STD-006 §11, §13, §25 Given 3)
// -------------------------------------------------------------------------

func riskRank(r RiskClassification) int {
	switch r {
	case RiskClassificationLow:
		return 1
	case RiskClassificationMedium:
		return 2
	case RiskClassificationHigh:
		return 3
	case RiskClassificationCritical:
		return 4
	default:
		return 0
	}
}

func effectiveToolParameters(tool *ToolDefinition) []Parameter {
	if tool == nil {
		return nil
	}
	if tool.InputContract != nil && len(tool.InputContract.Parameters) > 0 {
		out := make([]Parameter, 0, len(tool.InputContract.Parameters))
		for _, p := range tool.InputContract.Parameters {
			out = append(out, Parameter{
				Name:         p.Name,
				Type:         string(p.FunctionalType),
				Required:     p.Required,
				Description:  p.Description,
				DefaultValue: p.DefaultValue,
			})
		}
		return out
	}
	return tool.Parameters
}

func (s *ToolVersionService) computeDeterministicComparison(
	ctx context.Context,
	fromTool, toTool *ToolDefinition,
	corrID string,
	now time.Time,
) *CompareToolVersionsResult {
	var breaking []ToolVersionDiffEntry
	var nonBreaking []ToolVersionDiffEntry
	var matrix []ToolVersionMatrixRow
	var checklist []string

	record := func(entry ToolVersionDiffEntry) {
		if entry.Breaking {
			breaking = append(breaking, entry)
		} else {
			nonBreaking = append(nonBreaking, entry)
		}
	}

	// 1. Execution nature
	natureChanged := fromTool.ExecutionNature != toTool.ExecutionNature
	if natureChanged {
		record(ToolVersionDiffEntry{
			Category:   "execution-nature",
			Field:      "execution_nature",
			Breaking:   true,
			OldValue:   string(fromTool.ExecutionNature),
			NewValue:   string(toTool.ExecutionNature),
			ImpactNote: "Execution nature changed; verify AI-off fallback and consumer expectations",
		})
		checklist = append(checklist, fmt.Sprintf("Verify execution_nature change from %s to %s against consumer AI/determinism policy", fromTool.ExecutionNature, toTool.ExecutionNature))
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "execution_nature",
		FromValue:  string(fromTool.ExecutionNature),
		ToValue:    string(toTool.ExecutionNature),
		Changed:    natureChanged,
		Breaking:   natureChanged,
		Assessment: ternaryStr(natureChanged, "breaking-nature-change", "unchanged"),
	})

	// 2. Action class
	acChanged := fromTool.ActionClass != toTool.ActionClass
	acBreaking := toTool.ActionClass > fromTool.ActionClass
	if acChanged {
		record(ToolVersionDiffEntry{
			Category:   "action-class",
			Field:      "action_class",
			Breaking:   acBreaking,
			OldValue:   fmt.Sprintf("class-%d", fromTool.ActionClass),
			NewValue:   fmt.Sprintf("class-%d", toTool.ActionClass),
			ImpactNote: ternaryStr(acBreaking, "Action class escalated; additional governance/permissions may be required", "Action class reduced"),
		})
		if acBreaking {
			checklist = append(checklist, fmt.Sprintf("Review escalated ActionClass class-%d -> class-%d for Govern / OPEN-013 impact", fromTool.ActionClass, toTool.ActionClass))
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "action_class",
		FromValue:  fmt.Sprintf("class-%d", fromTool.ActionClass),
		ToValue:    fmt.Sprintf("class-%d", toTool.ActionClass),
		Changed:    acChanged,
		Breaking:   acBreaking,
		Assessment: ternaryStr(acBreaking, "breaking-governance-escalation", ternaryStr(acChanged, "non-breaking-reduction", "unchanged")),
	})

	// 3. Risk classification
	riskChanged := fromTool.RiskClassification != toTool.RiskClassification
	riskBreaking := riskRank(toTool.RiskClassification) > riskRank(fromTool.RiskClassification)
	if riskChanged {
		record(ToolVersionDiffEntry{
			Category:   "risk-classification",
			Field:      "risk_classification",
			Breaking:   riskBreaking,
			OldValue:   string(fromTool.RiskClassification),
			NewValue:   string(toTool.RiskClassification),
			ImpactNote: ternaryStr(riskBreaking, "Risk classification escalated; sensitive invocation policy or Govern approval may now apply", "Risk classification lowered"),
		})
		if riskBreaking {
			checklist = append(checklist, fmt.Sprintf("Re-evaluate CAP-STD-007 eligibility for escalated risk %s -> %s", fromTool.RiskClassification, toTool.RiskClassification))
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "risk_classification",
		FromValue:  string(fromTool.RiskClassification),
		ToValue:    string(toTool.RiskClassification),
		Changed:    riskChanged,
		Breaking:   riskBreaking,
		Assessment: ternaryStr(riskBreaking, "breaking-risk-escalation", ternaryStr(riskChanged, "non-breaking-reduction", "unchanged")),
	})

	// 4. Side effects
	seChanged := fromTool.SideEffects.HasSideEffects != toTool.SideEffects.HasSideEffects ||
		fromTool.SideEffects.IsReversible != toTool.SideEffects.IsReversible ||
		fromTool.SideEffects.MutationScope != toTool.SideEffects.MutationScope
	seBreaking := (!fromTool.SideEffects.HasSideEffects && toTool.SideEffects.HasSideEffects) ||
		(fromTool.SideEffects.IsReversible && !toTool.SideEffects.IsReversible)
	if seChanged {
		record(ToolVersionDiffEntry{
			Category:   "side-effects",
			Field:      "side_effects",
			Breaking:   seBreaking,
			OldValue:   fmt.Sprintf("side_effects=%t,reversible=%t,scope=%s", fromTool.SideEffects.HasSideEffects, fromTool.SideEffects.IsReversible, fromTool.SideEffects.MutationScope),
			NewValue:   fmt.Sprintf("side_effects=%t,reversible=%t,scope=%s", toTool.SideEffects.HasSideEffects, toTool.SideEffects.IsReversible, toTool.SideEffects.MutationScope),
			ImpactNote: ternaryStr(seBreaking, "New side effects or reduced reversibility introduced", "Side-effect metadata updated"),
		})
		if seBreaking {
			checklist = append(checklist, "Audit consumers for newly introduced or irreversible side effects")
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "side_effects",
		FromValue:  fmt.Sprintf("side_effects=%t,reversible=%t", fromTool.SideEffects.HasSideEffects, fromTool.SideEffects.IsReversible),
		ToValue:    fmt.Sprintf("side_effects=%t,reversible=%t", toTool.SideEffects.HasSideEffects, toTool.SideEffects.IsReversible),
		Changed:    seChanged,
		Breaking:   seBreaking,
		Assessment: ternaryStr(seBreaking, "breaking-side-effect-change", ternaryStr(seChanged, "non-breaking-change", "unchanged")),
	})

	// 5. Supported operations
	fromOps := make(map[string]bool)
	for _, op := range fromTool.SupportedOperations {
		if tr := strings.TrimSpace(op); tr != "" {
			fromOps[tr] = true
		}
	}
	for _, op := range fromTool.Operations {
		if tr := strings.TrimSpace(op.OperationID); tr != "" {
			fromOps[tr] = true
		}
	}
	toOps := make(map[string]bool)
	for _, op := range toTool.SupportedOperations {
		if tr := strings.TrimSpace(op); tr != "" {
			toOps[tr] = true
		}
	}
	for _, op := range toTool.Operations {
		if tr := strings.TrimSpace(op.OperationID); tr != "" {
			toOps[tr] = true
		}
	}
	opsBreaking := false
	opsChanged := false
	for _, op := range sortedKeysBool(fromOps) {
		if !toOps[op] {
			opsBreaking = true
			opsChanged = true
			record(ToolVersionDiffEntry{
				Category:   "operations",
				Field:      "supported_operations." + op,
				Breaking:   true,
				OldValue:   op,
				NewValue:   "(removed)",
				ImpactNote: fmt.Sprintf("Supported operation %q removed in target version", op),
			})
			checklist = append(checklist, fmt.Sprintf("Migrate consumers relying on removed operation %q", op))
		}
	}
	for _, op := range sortedKeysBool(toOps) {
		if !fromOps[op] {
			opsChanged = true
			record(ToolVersionDiffEntry{
				Category:   "operations",
				Field:      "supported_operations." + op,
				Breaking:   false,
				OldValue:   "(absent)",
				NewValue:   op,
				ImpactNote: fmt.Sprintf("New operation %q added", op),
			})
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "operations",
		FromValue:  strings.Join(sortedKeysBool(fromOps), ", "),
		ToValue:    strings.Join(sortedKeysBool(toOps), ", "),
		Changed:    opsChanged,
		Breaking:   opsBreaking,
		Assessment: ternaryStr(opsBreaking, "breaking-operation-removed", ternaryStr(opsChanged, "non-breaking-operation-added", "unchanged")),
	})

	// 6. Input parameters (never expose raw default values of sensitive/secret parameters!)
	fromParams := make(map[string]Parameter)
	for _, p := range effectiveToolParameters(fromTool) {
		fromParams[p.Name] = p
	}
	toParams := make(map[string]Parameter)
	for _, p := range effectiveToolParameters(toTool) {
		toParams[p.Name] = p
	}
	inChanged, inBreaking := false, false
	for _, name := range sortedParamNames(fromParams) {
		fp := fromParams[name]
		tp, exists := toParams[name]
		if !exists {
			inChanged, inBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "input-contract",
				Field:      "parameters." + name,
				Breaking:   true,
				OldValue:   fmt.Sprintf("%s (required=%t)", fp.Type, fp.Required),
				NewValue:   "(removed)",
				ImpactNote: fmt.Sprintf("Input parameter %q was removed", name),
			})
			checklist = append(checklist, fmt.Sprintf("Remove bindings for deleted input parameter %q", name))
			continue
		}
		if NormalizeFunctionalType(fp.Type) != NormalizeFunctionalType(tp.Type) {
			inChanged, inBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "input-contract",
				Field:      "parameters." + name + ".type",
				Breaking:   true,
				OldValue:   fp.Type,
				NewValue:   tp.Type,
				ImpactNote: fmt.Sprintf("Input parameter %q type changed from %s to %s", name, fp.Type, tp.Type),
			})
			checklist = append(checklist, fmt.Sprintf("Update consumer bindings for parameter %q type change %s -> %s", name, fp.Type, tp.Type))
		} else if !fp.Required && tp.Required {
			inChanged, inBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "input-contract",
				Field:      "parameters." + name + ".required",
				Breaking:   true,
				OldValue:   "optional",
				NewValue:   "required",
				ImpactNote: fmt.Sprintf("Input parameter %q became required (explicit binding required regardless of default per CAP-STD-004 §25)", name),
			})
			checklist = append(checklist, fmt.Sprintf("Supply explicit binding for newly required parameter %q", name))
		} else if fp.Required && !tp.Required {
			inChanged = true
			record(ToolVersionDiffEntry{
				Category:   "input-contract",
				Field:      "parameters." + name + ".required",
				Breaking:   false,
				OldValue:   "required",
				NewValue:   "optional",
				ImpactNote: fmt.Sprintf("Input parameter %q relaxed from required to optional", name),
			})
		}
	}
	for _, name := range sortedParamNames(toParams) {
		if _, exists := fromParams[name]; exists {
			continue
		}
		tp := toParams[name]
		isBreak := tp.Required
		inChanged = true
		if isBreak {
			inBreaking = true
			checklist = append(checklist, fmt.Sprintf("Bind new required input parameter %q (%s)", name, tp.Type))
		}
		record(ToolVersionDiffEntry{
			Category:   "input-contract",
			Field:      "parameters." + name,
			Breaking:   isBreak,
			OldValue:   "(absent)",
			NewValue:   fmt.Sprintf("%s (required=%t)", tp.Type, tp.Required),
			ImpactNote: ternaryStr(isBreak, "New required input parameter added (explicit binding required regardless of default per CAP-STD-004 §25)", "New optional input parameter added"),
		})
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "input_parameters",
		FromValue:  fmt.Sprintf("%d parameter(s)", len(fromParams)),
		ToValue:    fmt.Sprintf("%d parameter(s)", len(toParams)),
		Changed:    inChanged,
		Breaking:   inBreaking,
		Assessment: ternaryStr(inBreaking, "breaking-input-schema-change", ternaryStr(inChanged, "non-breaking-input-addition", "unchanged")),
	})

	// 7. Output contract & OutputParameters (including versioned ToolOutputContractStore when wired)
	fromOut := make(map[string]string)
	for _, p := range fromTool.OutputParameters {
		fromOut[p.Name] = p.Type
	}
	toOut := make(map[string]string)
	for _, p := range toTool.OutputParameters {
		toOut[p.Name] = p.Type
	}
	if vsOut, ok := s.outputContracts.(VersionedToolOutputContractStore); ok {
		if ocFrom, err := vsOut.GetByVersion(ctx, fromTool.TenantID, fromTool.ID, canonicalToolVersionKey(fromTool)); err == nil && ocFrom != nil {
			for _, f := range ocFrom.Fields {
				fromOut[f.Name] = f.FunctionalType
			}
		}
		if ocTo, err := vsOut.GetByVersion(ctx, toTool.TenantID, toTool.ID, canonicalToolVersionKey(toTool)); err == nil && ocTo != nil {
			for _, f := range ocTo.Fields {
				toOut[f.Name] = f.FunctionalType
			}
		}
	}
	outChanged, outBreaking := false, false
	for _, name := range sortedMapKeysStr(fromOut) {
		ft := fromOut[name]
		tt, exists := toOut[name]
		if !exists {
			outChanged, outBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "output-contract",
				Field:      "output." + name,
				Breaking:   true,
				OldValue:   ft,
				NewValue:   "(removed)",
				ImpactNote: fmt.Sprintf("Output field %q removed", name),
			})
			checklist = append(checklist, fmt.Sprintf("Update downstream consumers reading removed output field %q", name))
		} else if NormalizeFunctionalType(ft) != NormalizeFunctionalType(tt) {
			outChanged, outBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "output-contract",
				Field:      "output." + name + ".type",
				Breaking:   true,
				OldValue:   ft,
				NewValue:   tt,
				ImpactNote: fmt.Sprintf("Output field %q type changed from %s to %s", name, ft, tt),
			})
			checklist = append(checklist, fmt.Sprintf("Update downstream parsers for output field %q type change %s -> %s", name, ft, tt))
		}
	}
	for _, name := range sortedMapKeysStr(toOut) {
		if _, exists := fromOut[name]; !exists {
			outChanged = true
			record(ToolVersionDiffEntry{
				Category:   "output-contract",
				Field:      "output." + name,
				Breaking:   false,
				OldValue:   "(absent)",
				NewValue:   toOut[name],
				ImpactNote: fmt.Sprintf("Output field %q added", name),
			})
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "output_contract",
		FromValue:  fmt.Sprintf("%d field(s)", len(fromOut)),
		ToValue:    fmt.Sprintf("%d field(s)", len(toOut)),
		Changed:    outChanged,
		Breaking:   outBreaking,
		Assessment: ternaryStr(outBreaking, "breaking-output-schema-change", ternaryStr(outChanged, "non-breaking-output-addition", "unchanged")),
	})

	// 8. Dependencies & Provider references
	fromDeps := snapshotToolDependencyRefs(fromTool)
	toDeps := snapshotToolDependencyRefs(toTool)
	fromDepSet := make(map[string]bool, len(fromDeps))
	for _, d := range fromDeps {
		fromDepSet[d] = true
	}
	toDepSet := make(map[string]bool, len(toDeps))
	for _, d := range toDeps {
		toDepSet[d] = true
	}
	depChanged, depBreaking := false, false
	for _, d := range toDeps {
		if !fromDepSet[d] {
			depChanged, depBreaking = true, true
			record(ToolVersionDiffEntry{
				Category:   "dependencies",
				Field:      "dependency." + d,
				Breaking:   true,
				OldValue:   "(absent)",
				NewValue:   d,
				ImpactNote: fmt.Sprintf("New dependency or provider requirement %q introduced", d),
			})
			checklist = append(checklist, fmt.Sprintf("Verify Platform Settings availability & authorization for new dependency %q", d))
		}
	}
	for _, d := range fromDeps {
		if !toDepSet[d] {
			depChanged = true
			record(ToolVersionDiffEntry{
				Category:   "dependencies",
				Field:      "dependency." + d,
				Breaking:   false,
				OldValue:   d,
				NewValue:   "(removed)",
				ImpactNote: fmt.Sprintf("Dependency %q no longer required", d),
			})
		}
	}
	matrix = append(matrix, ToolVersionMatrixRow{
		Dimension:  "dependencies_and_providers",
		FromValue:  fmt.Sprintf("%d ref(s)", len(fromDeps)),
		ToValue:    fmt.Sprintf("%d ref(s)", len(toDeps)),
		Changed:    depChanged,
		Breaking:   depBreaking,
		Assessment: ternaryStr(depBreaking, "breaking-dependency-added", ternaryStr(depChanged, "non-breaking-dependency-removed", "unchanged")),
	})

	verdict := ComparisonVerdictCompatible
	if len(breaking) > 0 {
		verdict = ComparisonVerdictBreakingIncompat
	} else if len(nonBreaking) > 0 {
		verdict = ComparisonVerdictConditionalMigrate
	}
	if len(checklist) == 0 {
		checklist = []string{"No breaking contract changes detected; validate runtime/provider compatibility before explicit consumer opt-in."}
	}

	semVerWarning := ""
	fromSV, errFrom := parseStrictSemVer(canonicalToolVersionKey(fromTool))
	toSV, errTo := parseStrictSemVer(canonicalToolVersionKey(toTool))
	if errFrom == nil && errTo == nil && len(breaking) > 0 && toSV.major <= fromSV.major {
		semVerWarning = fmt.Sprintf("Breaking changes (%d) detected between %s and %s without a major SemVer increment", len(breaking), canonicalToolVersionKey(fromTool), canonicalToolVersionKey(toTool))
	}

	return &CompareToolVersionsResult{
		ToolID:                 fromTool.ID,
		TenantID:               fromTool.TenantID,
		EnvironmentID:          fromTool.EnvironmentID,
		FromVersion:            canonicalToolVersionKey(fromTool),
		ToVersion:              canonicalToolVersionKey(toTool),
		FromState:              CanonicalToolVersionState(fromTool.FunctionalState),
		ToState:                CanonicalToolVersionState(toTool.FunctionalState),
		Verdict:                verdict,
		HasBreakingChanges:     len(breaking) > 0,
		SemVerAlignmentWarning: semVerWarning,
		BreakingChanges:        breaking,
		NonBreakingChanges:     nonBreaking,
		MatrixRows:             matrix,
		MigrationChecklist:     checklist,
		DeterministicMatrix:    true,
		AIRequired:             false,
		SilentUpgradePerformed: false,
		CorrelationID:          corrID,
		ComparedAt:             now,
	}
}

// CompareToolVersions compares two exact pinned versions deterministically with AI off (CAP-STD-006 §12, §13, §25 Given 3).
func (s *ToolVersionService) CompareToolVersions(
	ctx context.Context,
	auth AuthContext,
	req CompareToolVersionsRequest,
) (*CompareToolVersionsResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionRead) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionRead, corr)
	}
	fromVer := strings.TrimSpace(req.FromVersion)
	toVer := strings.TrimSpace(req.ToVersion)
	if !isPinnedToolVersion(fromVer) || !isPinnedToolVersion(toVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned from_version and to_version are required for comparison", corr, 400, false)
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	fromTool, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, fromVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	toTool, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, toVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	now := s.nowTime()
	res := s.computeDeterministicComparison(ctx, fromTool, toTool, corr, now)
	if !req.SkipAudit {
		s.appendAudit(ToolVersionAuditRecord{
			EventID:             s.nextID("aud-std006"),
			Action:              "compare-versions",
			TenantID:            tenantID,
			EnvironmentID:       fromTool.EnvironmentID,
			ToolID:              fromTool.ID,
			OldVersion:          res.FromVersion,
			NewVersion:          res.ToVersion,
			ActorPrincipalID:    auth.PrincipalID,
			Reason:              "deterministic-version-comparison",
			CompatibilityResult: string(res.Verdict),
			DependencySnapshot:  snapshotToolDependencyRefs(toTool),
			CorrelationID:       corr,
			Timestamp:           now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 1 — Honest Dependency, Provider & Consumer Compatibility Assessment (CAP-STD-006 §8, §15, §22, §25 Given 2)
// -------------------------------------------------------------------------

// AssessToolCompatibility deterministically evaluates provider/runtime/dependency and consumer
// compatibility for an exact pinned Tool version. Unknown or stale provider metadata stays
// explicitly unknown/partial/stale and is NEVER fabricated as compatible.
func (s *ToolVersionService) AssessToolCompatibility(
	ctx context.Context,
	auth AuthContext,
	req AssessToolCompatibilityRequest,
) (*ToolCompatibilityAssessmentResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionRead) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionRead, corr)
	}
	if req.EnvironmentID != "" && (hasControlRune(req.EnvironmentID) || isWildcardScopeSelector(req.EnvironmentID) || !EnvironmentVisibleToCaller(auth, req.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
	}
	pinnedVer := strings.TrimSpace(req.ToolVersion)
	if !isPinnedToolVersion(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required for compatibility assessment", corr, 400, false)
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	tool, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, pinnedVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if req.EnvironmentID != "" && tool.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != tool.EnvironmentID {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment does not match tool environment", corr, 403, false)
	}

	now := s.nowTime()
	effEnv := tool.EnvironmentID
	if effEnv == "" {
		effEnv = strings.TrimSpace(req.EnvironmentID)
	}
	canonVer := canonicalToolVersionKey(tool)

	var depResults []DependencyCompatibilityItem
	var unresolvedDeps []string
	hasIncompatible := false
	hasStale := false
	hasUnknown := false
	hasPartial := false

	// 1. Evaluate declared ProviderRefs, Dependencies, and bound StudioDependencyBindings via Settings boundary.
	type depProbe struct {
		refID              string
		versionConstraint  string
		kind               StudioDependencyKind
		rawKind            string
		optional           bool
		expectedSecretType string
		requiredScope      string
	}
	var probes []depProbe
	seenProbe := make(map[string]bool)
	addProbe := func(p depProbe) {
		key := string(p.kind) + "|" + p.rawKind + "|" + p.refID + "|" + p.versionConstraint + "|" + p.expectedSecretType + "|" + p.requiredScope
		if seenProbe[key] {
			return
		}
		seenProbe[key] = true
		probes = append(probes, p)
	}
	for _, pr := range tool.ProviderRefs {
		addProbe(depProbe{
			refID:   strings.TrimSpace(pr.ProviderID),
			kind:    mapToolDepKindToStudioKind(pr.ProviderType),
			rawKind: strings.TrimSpace(pr.ProviderType),
		})
	}
	for _, d := range tool.Dependencies {
		addProbe(depProbe{
			refID:             strings.TrimSpace(d.RefID),
			versionConstraint: strings.TrimSpace(d.VersionConstraint),
			kind:              mapToolDepKindToStudioKind(d.Kind),
			rawKind:           strings.TrimSpace(d.Kind),
			optional:          d.IsOptional,
		})
	}
	if s.boundaries != nil {
		bound := s.boundaries.listBindingsForAssetVersion(tenantID, tool.ID, AssetKindTool, canonVer, strings.TrimSpace(tool.Version.VersionID), effEnv)
		for _, b := range bound {
			addProbe(depProbe{
				refID:              strings.TrimSpace(b.RefID),
				kind:               b.Kind,
				rawKind:            string(b.Kind),
				expectedSecretType: b.ExpectedSecretType,
				requiredScope:      b.RequiredScope,
			})
		}
	}

	for _, pr := range probes {
		if pr.refID == "" || validateStoreIdentifier(pr.refID, "ref_id") != nil {
			item := DependencyCompatibilityItem{
				RefID:    pr.refID,
				Kind:     pr.rawKind,
				Optional: pr.optional,
				Status:   ToolCompatUnknown,
				Reason:   "dependency reference identifier is blank or invalid; compatibility stays unknown",
			}
			depResults = append(depResults, item)
			unresolvedDeps = append(unresolvedDeps, pr.rawKind+":"+pr.refID)
			hasUnknown = true
			continue
		}
		if pr.kind == "" {
			// Internal Studio tool reference check — honor declared VersionConstraint without silent upgrade to latest (Codex P2).
			if strings.EqualFold(pr.rawKind, string(AssetKindTool)) {
				verConstraint := strings.TrimSpace(pr.versionConstraint)
				depLabel := pr.refID
				if verConstraint != "" {
					depLabel = pr.refID + "@" + verConstraint
				}
				var depTool *ToolDefinition
				var dErr error
				if verConstraint != "" {
					if !isPinnedToolVersion(verConstraint) {
						depResults = append(depResults, DependencyCompatibilityItem{
							RefID:    depLabel,
							Kind:     pr.rawKind,
							Optional: pr.optional,
							Status:   ToolCompatUnknown,
							Reason:   fmt.Sprintf("internal tool dependency constraint %q is not an exact pinned version; compatibility remains unknown", verConstraint),
						})
						unresolvedDeps = append(unresolvedDeps, "tool:"+depLabel)
						hasUnknown = true
						continue
					}
					depTool, dErr = s.store.GetByVersion(ctx, tenantID, pr.refID, verConstraint)
				} else {
					depTool, dErr = s.store.Get(ctx, tenantID, pr.refID)
				}
				if dErr != nil || depTool == nil || !EnvironmentVisibleToCaller(auth, depTool.EnvironmentID) {
					depResults = append(depResults, DependencyCompatibilityItem{
						RefID:    depLabel,
						Kind:     pr.rawKind,
						Optional: pr.optional,
						Status:   ToolCompatUnknown,
						Reason:   "referenced internal tool or declared pinned version is missing or invisible in scope",
					})
					unresolvedDeps = append(unresolvedDeps, "tool:"+depLabel)
					hasUnknown = true
					continue
				}
				if depTool.FunctionalState == ToolStateDisabled || depTool.FunctionalState == ToolStateRetiredReference {
					depResults = append(depResults, DependencyCompatibilityItem{
						RefID:       depLabel,
						Kind:        pr.rawKind,
						Optional:    pr.optional,
						Status:      ToolCompatIncompatible,
						HealthState: string(depTool.FunctionalState),
						Reason:      fmt.Sprintf("referenced tool %q is %s", depLabel, depTool.FunctionalState),
					})
					if !pr.optional {
						hasIncompatible = true
					} else {
						hasPartial = true
					}
					continue
				}
				depResults = append(depResults, DependencyCompatibilityItem{
					RefID:       depLabel,
					Kind:        pr.rawKind,
					Optional:    pr.optional,
					Status:      ToolCompatCompatible,
					HealthState: string(depTool.FunctionalState),
					Reason:      "internal studio tool reference resolved at declared version",
				})
				continue
			}
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:    pr.refID,
				Kind:     pr.rawKind,
				Optional: pr.optional,
				Status:   ToolCompatUnknown,
				Reason:   "unsupported or external dependency kind; compatibility remains unknown",
			})
			unresolvedDeps = append(unresolvedDeps, pr.rawKind+":"+pr.refID)
			hasUnknown = true
			continue
		}
		if s.boundaries == nil {
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:    pr.refID,
				Kind:     string(pr.kind),
				Optional: pr.optional,
				Status:   ToolCompatUnknown,
				Reason:   "Platform Settings dependency projection service is unavailable; provider compatibility remains unknown",
			})
			unresolvedDeps = append(unresolvedDeps, string(pr.kind)+":"+pr.refID)
			hasUnknown = true
			continue
		}
		res, depErr := s.boundaries.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
			TenantRef:          tenantID,
			EnvironmentID:      effEnv,
			RefID:              pr.refID,
			Kind:               pr.kind,
			TargetAssetKind:    AssetKindTool,
			ExpectedSecretType: pr.expectedSecretType,
			RequiredScope:      pr.requiredScope,
			CorrelationID:      corr,
		})
		if depErr != nil || res == nil {
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:    pr.refID,
				Kind:     string(pr.kind),
				Optional: pr.optional,
				Status:   ToolCompatUnknown,
				Reason:   "unable to retrieve Platform Settings provider projection; compatibility remains unknown",
			})
			unresolvedDeps = append(unresolvedDeps, string(pr.kind)+":"+pr.refID)
			hasUnknown = true
			continue
		}
		switch res.State {
		case StudioDepStateAvailable:
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:       pr.refID,
				Kind:        string(pr.kind),
				Optional:    pr.optional,
				Status:      ToolCompatCompatible,
				HealthState: string(res.State),
				Reason:      "Settings provider/dependency projection is available and compatible",
			})
		case StudioDepStateDegraded:
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:       pr.refID,
				Kind:        string(pr.kind),
				Optional:    pr.optional,
				Status:      ToolCompatPartial,
				HealthState: string(res.State),
				Reason:      "Settings provider/dependency projection is degraded (partial compatibility)",
			})
			hasPartial = true
		case StudioDepStateStale:
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:       pr.refID,
				Kind:        string(pr.kind),
				Optional:    pr.optional,
				Status:      ToolCompatStale,
				HealthState: string(res.State),
				Reason:      "Settings provider/dependency projection is stale; compatibility cannot be attested fresh",
			})
			unresolvedDeps = append(unresolvedDeps, string(pr.kind)+":"+pr.refID)
			hasStale = true
		case StudioDepStateIncompatible, StudioDepStateUnauthorized:
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:       pr.refID,
				Kind:        string(pr.kind),
				Optional:    pr.optional,
				Status:      ToolCompatIncompatible,
				HealthState: string(res.State),
				Reason:      fmt.Sprintf("Settings dependency is %s for this tool", res.State),
			})
			if !pr.optional {
				hasIncompatible = true
			} else {
				hasPartial = true
			}
		default: // unavailable / unknown
			depResults = append(depResults, DependencyCompatibilityItem{
				RefID:       pr.refID,
				Kind:        string(pr.kind),
				Optional:    pr.optional,
				Status:      ToolCompatUnknown,
				HealthState: string(res.State),
				Reason:      fmt.Sprintf("Settings dependency state is %q; compatibility stays unknown/partial", res.State),
			})
			unresolvedDeps = append(unresolvedDeps, string(pr.kind)+":"+pr.refID)
			hasUnknown = true
		}
	}

	// Check Tool's own decoupled RuntimeAvailability proof freshness (STD-09 / CAP-STD-006 §25 Given 2).
	rtStatus, rtOK := evaluateToolRuntimeHealthProof(tool, tool.RuntimeAvailability, now, s.runtimeHealthMaxAge)
	if !rtOK {
		if rtStatus.HealthStatus == "stale" {
			hasStale = true
			unresolvedDeps = append(unresolvedDeps, "runtime:self-stale")
		} else {
			hasUnknown = true
			unresolvedDeps = append(unresolvedDeps, "runtime:self-"+rtStatus.HealthStatus)
		}
		depResults = append(depResults, DependencyCompatibilityItem{
			RefID:       tool.ID + "@" + canonVer,
			Kind:        "runtime-availability",
			Status:      ternaryCompat(rtStatus.HealthStatus == "stale", ToolCompatStale, ToolCompatUnknown),
			HealthState: rtStatus.HealthStatus,
			Reason:      rtStatus.Message,
		})
	}

	// 2. Optional target version comparison for consumer migration impact
	var targetComp *CompareToolVersionsResult
	targetVer := strings.TrimSpace(req.TargetVersion)
	if targetVer != "" {
		if !isPinnedToolVersion(targetVer) {
			return nil, NewError(ErrorCodeInvalidInput, "pinned target_version is required when specified", corr, 400, false)
		}
		targetTool, tErr := s.resolveScopedVersion(ctx, auth, tenantID, tool.ID, targetVer, corr)
		if tErr != nil {
			return nil, tErr
		}
		targetComp = s.computeDeterministicComparison(ctx, tool, targetTool, corr, now)
		if targetComp.HasBreakingChanges {
			hasIncompatible = true
		}
	}

	// 3. Evaluate declared & live Studio consumers (Skills + Historical Tool Calls), preserving strict permission boundaries!
	var consumerResults []ConsumerCompatibilityItem
	var unresolvedConsumers []string
	permFilteredConsumers := 0

	consumerStatusForState := func() (string, string) {
		breakingSuffix := ""
		if targetComp != nil && targetComp.HasBreakingChanges {
			breakingSuffix = fmt.Sprintf("; migration to %s introduces %d breaking change(s)", targetComp.ToVersion, len(targetComp.BreakingChanges))
		}
		switch tool.FunctionalState {
		case ToolStateDeprecated:
			return "deprecated-pinned", "Tool version is deprecated; pinned consumer retains exact version without silent upgrade" + breakingSuffix
		case ToolStateSuperseded:
			return "superseded-pinned", "Tool version is superseded; explicit consumer migration required without silent upgrade" + breakingSuffix
		case ToolStateDisabled, ToolStateRetiredReference:
			return "incompatible", fmt.Sprintf("Tool version is %s; historical ref preserved but new invocations are blocked", tool.FunctionalState) + breakingSuffix
		default:
			if targetComp != nil && targetComp.HasBreakingChanges {
				return "incompatible", fmt.Sprintf("Migration to %s introduces %d breaking change(s)", targetComp.ToVersion, len(targetComp.BreakingChanges))
			}
			return "compatible", "Consumer pinned version matches tool contract"
		}
	}
	baseConsumerStatus, baseConsumerNote := consumerStatusForState()

	for _, c := range tool.Consumers {
		cRef := strings.TrimSpace(c.ConsumerRef)
		cKind := strings.TrimSpace(c.ConsumerType)
		if cRef == "" || cKind == "" {
			unresolvedConsumers = append(unresolvedConsumers, "declared:unresolved")
			consumerResults = append(consumerResults, ConsumerCompatibilityItem{
				ConsumerKind:             cKind,
				ConsumerRef:              cRef,
				PinnedVersion:            canonVer,
				Status:                   "unresolved",
				ReproducibilityPreserved: true,
				SilentUpgradeBlocked:     true,
				Note:                     "Declared consumer reference is incomplete/unresolved (CAP-STD-006 §22)",
			})
			hasPartial = true
			continue
		}
		consumerResults = append(consumerResults, ConsumerCompatibilityItem{
			ConsumerKind:             cKind,
			ConsumerRef:              cRef,
			PinnedVersion:            canonVer,
			Status:                   baseConsumerStatus,
			ReproducibilityPreserved: true,
			SilentUpgradeBlocked:     true,
			Note:                     baseConsumerNote,
		})
	}

	if s.skills != nil {
		if allSkills, sErr := s.skills.List(ctx, tenantID); sErr == nil {
			canReadSkills := auth.HasPermission(PermStudioSkillRead)
			for _, sk := range allSkills {
				if sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
					continue
				}
				versions, _ := s.skills.ListVersions(ctx, tenantID, sk.ID)
				if len(versions) == 0 {
					versions = []*SkillDefinition{sk}
				}
				for _, sv := range versions {
					if sv == nil || !EnvironmentVisibleToCaller(auth, sv.EnvironmentID) {
						continue
					}
					for _, td := range sv.ToolDependencies {
						if td.ToolID != tool.ID || strings.TrimSpace(td.PinnedVersion) != canonVer {
							continue
						}
						if !canReadSkills {
							permFilteredConsumers++
							continue
						}
						consumerResults = append(consumerResults, ConsumerCompatibilityItem{
							ConsumerKind:             "skill",
							ConsumerRef:              sv.ID + "@" + sv.Version.SemVer,
							PinnedVersion:            td.PinnedVersion,
							Status:                   baseConsumerStatus,
							ReproducibilityPreserved: true,
							SilentUpgradeBlocked:     true,
							Note:                     baseConsumerNote,
						})
					}
				}
			}
		}
	}

	if s.calls != nil {
		if allCalls, cErr := s.calls.List(ctx, tenantID); cErr == nil {
			canReadCalls := auth.HasPermission(PermStudioControlRoomRead)
			for _, c := range allCalls {
				if c == nil || c.ToolID != tool.ID || !EnvironmentVisibleToCaller(auth, c.EnvironmentID) {
					continue
				}
				if strings.TrimSpace(c.ToolVersion) != canonVer && strings.TrimSpace(c.ToolVersion) != strings.TrimSpace(tool.Version.VersionID) {
					continue
				}
				if !canReadCalls {
					permFilteredConsumers++
					continue
				}
				consumerResults = append(consumerResults, ConsumerCompatibilityItem{
					ConsumerKind:             "tool-call",
					ConsumerRef:              c.CallID,
					PinnedVersion:            c.ToolVersion,
					Status:                   baseConsumerStatus,
					ReproducibilityPreserved: true,
					SilentUpgradeBlocked:     true,
					Note:                     "Historical Tool Call exact-version provenance preserved without silent upgrade",
				})
			}
		}
	}

	if permFilteredConsumers > 0 {
		hasPartial = true
		unresolvedConsumers = append(unresolvedConsumers, fmt.Sprintf("permission-filtered-consumers:%d", permFilteredConsumers))
	}

	// 4. Compute honest overall compatibility verdict & UI state (never fabricate compatible when unknown/stale!).
	overall := ToolCompatCompatible
	uiState := "ready"
	switch {
	case tool.FunctionalState == ToolStateDisabled || tool.FunctionalState == ToolStateRetiredReference || hasIncompatible:
		overall = ToolCompatIncompatible
		uiState = "partial"
		if hasStale {
			uiState = "stale"
		}
	case hasStale:
		overall = ToolCompatStale
		uiState = "stale"
	case hasUnknown && len(depResults) == len(unresolvedDeps):
		overall = ToolCompatUnknown
		uiState = "partial"
	case hasUnknown || hasPartial:
		overall = ToolCompatPartial
		uiState = "partial"
	}

	reproStatus := "reproducible"
	switch {
	case tool.FunctionalState == ToolStateDeprecated:
		reproStatus = "reproducible-with-deprecation"
	case tool.FunctionalState == ToolStateSuperseded || tool.FunctionalState == ToolStateDisabled || tool.FunctionalState == ToolStateRetiredReference:
		reproStatus = "reproducible-historical-only"
	case overall == ToolCompatUnknown || overall == ToolCompatStale || overall == ToolCompatPartial:
		reproStatus = "degraded-unknown-runtime"
	}

	sort.Strings(unresolvedDeps)
	sort.Strings(unresolvedConsumers)
	res := &ToolCompatibilityAssessmentResult{
		AssessmentID:                 s.nextID("compat-std006"),
		ToolID:                       tool.ID,
		ToolVersion:                  canonVer,
		TargetVersion:                targetVer,
		TenantID:                     tenantID,
		EnvironmentID:                effEnv,
		CanonicalState:               CanonicalToolVersionState(tool.FunctionalState),
		OverallCompatibility:         overall,
		UIState:                      uiState,
		ReproducibilityStatus:        reproStatus,
		DependencyResults:            depResults,
		ConsumerResults:              consumerResults,
		UnresolvedDependencies:       unresolvedDeps,
		UnresolvedConsumers:          unresolvedConsumers,
		PermissionFilteredConsumers:  permFilteredConsumers,
		TargetComparison:             targetComp,
		DeterministicEvaluated:       true,
		AIRequired:                   false,
		SilentUpgradePerformed:       false,
		GrantsExecutionAuthorization: false,
		CorrelationID:                corr,
		AssessedAt:                   now,
	}

	if !req.SkipAudit {
		s.appendAudit(ToolVersionAuditRecord{
			EventID:             s.nextID("aud-std006"),
			Action:              "assess-compatibility",
			TenantID:            tenantID,
			EnvironmentID:       effEnv,
			ToolID:              tool.ID,
			OldVersion:          canonVer,
			NewVersion:          targetVer,
			ActorPrincipalID:    auth.PrincipalID,
			Reason:              "deterministic-compatibility-assessment",
			CompatibilityResult: string(overall),
			DependencySnapshot:  snapshotToolDependencyRefs(tool),
			CorrelationID:       corr,
			Timestamp:           now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 2 — Create Immutable Pinned Version Snapshot (CAP-STD-006 §10, §11, §17, §20)
// -------------------------------------------------------------------------

// CreateToolVersion creates a brand-new immutable pinned SemVer snapshot from a base version
// while preserving the base version untouched and recording deterministic diff & §20 provenance.
func (s *ToolVersionService) CreateToolVersion(
	ctx context.Context,
	auth AuthContext,
	req CreateToolVersionRequest,
) (*CreateToolVersionResponse, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionManage) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionManage, corr)
	}
	newVer := strings.TrimSpace(req.NewVersion)
	if hasControlRune(req.NewVersion) || !isPinnedToolVersion(newVer) {
		return nil, NewError(ErrorCodeInvalidInput, "new_version must be an explicit pinned SemVer (floating tags/ranges forbidden)", corr, 400, false)
	}
	if _, svErr := parseStrictSemVer(newVer); svErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("new_version must follow strict SemVer major.minor.patch: %v", svErr), corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}
	changeSummary, cErr := sanitizeVersionText(req.ChangeSummary, "change_summary", corr, false)
	if cErr != nil {
		return nil, cErr
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	baseTool, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, req.BaseVersion, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	baseVer := canonicalToolVersionKey(baseTool)
	if baseVer == newVer {
		return nil, NewError(ErrorCodeImmutableAssetMutation, fmt.Sprintf("tool version %q already exists; versions are immutable", newVer), corr, 409, false)
	}

	now := s.nowTime()
	candidate := baseTool.Clone()
	if strings.TrimSpace(req.Description) != "" {
		desc, dErr := sanitizeVersionText(req.Description, "description", corr, false)
		if dErr != nil {
			return nil, dErr
		}
		candidate.Description = desc
	}
	if strings.TrimSpace(req.Purpose) != "" {
		purp, pErr := sanitizeVersionText(req.Purpose, "purpose", corr, false)
		if pErr != nil {
			return nil, pErr
		}
		candidate.Purpose = purp
	}
	if req.ExecutionNature != "" {
		if !req.ExecutionNature.IsValid() {
			return nil, NewError(ErrorCodeInvalidContract, fmt.Sprintf("invalid execution_nature %q", req.ExecutionNature), corr, 400, false)
		}
		candidate.ExecutionNature = req.ExecutionNature
	}
	if req.Boundary != nil {
		candidate.Boundary = *req.Boundary
	}
	if req.SupportedOperations != nil {
		candidate.SupportedOperations = cloneStrings(req.SupportedOperations)
	}
	if req.Operations != nil {
		candidate.Operations = cloneToolOperations(req.Operations)
	}
	if req.Parameters != nil {
		candidate.Parameters = cloneParameters(req.Parameters)
		candidate.InputContract = nil // Re-derived cleanly from Parameters
	} else if candidate.InputContract != nil {
		// Rebind cloned InputContract to the new immutable version so CAP-STD-004/008 remain valid (P1-1).
		candidate.InputContract.ToolVersion = newVer
	}
	if req.OutputParameters != nil {
		candidate.OutputParameters = cloneParameters(req.OutputParameters)
	}
	if req.Dependencies != nil {
		candidate.Dependencies = cloneDependencies(req.Dependencies)
	}
	if req.ProviderRefs != nil {
		normRefs, pErr := normalizeProviderRefs(req.ProviderRefs)
		if pErr != nil {
			return nil, NewError(ErrorCodeInvalidContract, pErr.Error(), corr, 400, false)
		}
		candidate.ProviderRefs = normRefs
	}
	if req.Consumers != nil {
		candidate.Consumers = cloneConsumers(req.Consumers)
	}
	if req.ActionClass != nil {
		if *req.ActionClass < ActionClass0Observation || *req.ActionClass > ActionClass4Destructive {
			return nil, NewError(ErrorCodeInvalidContract, "invalid action_class", corr, 400, false)
		}
		candidate.ActionClass = *req.ActionClass
	}
	if req.RiskClassification != "" {
		candidate.RiskClassification = req.RiskClassification
	}
	if req.SideEffects != nil {
		candidate.SideEffects = *req.SideEffects
	}
	if req.Limitations != nil {
		candidate.Limitations = cloneStrings(req.Limitations)
	}
	if textErr := validateCreateToolVersionTextFields(req, corr); textErr != nil {
		return nil, textErr
	}

	// New version starts with unverified decoupled runtime availability (STD-09: never copy old version health proofs!).
	candidate.RuntimeAvailability = unverifiedRuntimeAvailability()
	candidate.FunctionalState = ToolStateAvailableReference
	candidate.Deprecation = nil
	candidate.DisabledNotice = nil
	candidate.RetiredNotice = nil
	candidate.Supersession = Supersession{}
	candidate.Version = VersionInfo{
		VersionID:   fmt.Sprintf("ver-%s-%s", candidate.ID, newVer),
		SemVer:      newVer,
		CreatedAt:   now,
		IsImmutable: true,
	}
	candidate.UpdatedAt = now
	candidate.Provenance.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	candidate.Provenance.UpdatedAt = now

	// Validate contract & REQ-AI-002 anti-agent boundary deterministically before registering!
	if s.toolSvc != nil {
		valRes, valErr := s.toolSvc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{
			TenantRef: TenantRef(tenantID),
			Tool:      candidate,
		})
		if valErr != nil {
			return nil, mapStudioErrToEnvelope(valErr)
		}
		if valRes == nil || !valRes.Valid {
			msg := "candidate version failed deterministic Tool contract validation"
			if valRes != nil && len(valRes.Issues) > 0 {
				msg = valRes.Issues[0].Message
			}
			return nil, NewError(ErrorCodeInvalidContract, msg, corr, 400, false)
		}
	} else if issues := validateToolContractBoundary(candidate.Boundary); len(issues) > 0 {
		return nil, NewError(ErrorCodeInvalidContract, issues[0].Message, corr, 400, false)
	}

	comp := s.computeDeterministicComparison(ctx, baseTool, candidate, corr, now)
	breakingLabels := make([]string, 0, len(comp.BreakingChanges))
	for _, bc := range comp.BreakingChanges {
		breakingLabels = append(breakingLabels, bc.Category+":"+bc.Field)
	}
	candidate.VersionProvenance = &ToolVersionMetadata{
		SourceVersion:        baseVer,
		CompatibilitySummary: string(comp.Verdict),
		BreakingChangeCount:  len(comp.BreakingChanges),
		BreakingChanges:      breakingLabels,
		ChangeSummary:        changeSummary,
		CreatedBy:            sanitizeAuditActor(auth.PrincipalID),
		CreatedAt:            now,
		CorrelationID:        corr,
	}
	candidate.AuditTrail = append(candidate.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         sanitizeAuditActor(auth.PrincipalID),
		Reason:        reason,
		OldMetadata:   "version=" + baseVer,
		NewMetadata:   fmt.Sprintf("version=%s,verdict=%s,breaking=%d", newVer, comp.Verdict, len(comp.BreakingChanges)),
		Version:       newVer,
		TenantID:      tenantID,
		EnvironmentID: candidate.EnvironmentID,
		CorrelationID: corr,
		Action:        "create-tool-version",
	})

	if err := s.store.RegisterVersion(ctx, candidate); err != nil {
		if errors.Is(err, ErrImmutableAssetMutation) {
			return nil, NewError(ErrorCodeImmutableAssetMutation, fmt.Sprintf("tool version %q already exists and cannot be overwritten", newVer), corr, 409, false)
		}
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(ToolVersionAuditRecord{
		EventID:             s.nextID("aud-std006"),
		Action:              "create-version",
		TenantID:            tenantID,
		EnvironmentID:       candidate.EnvironmentID,
		ToolID:              candidate.ID,
		OldVersion:          baseVer,
		NewVersion:          newVer,
		ActorPrincipalID:    auth.PrincipalID,
		Reason:              reason,
		CompatibilityResult: string(comp.Verdict),
		DependencySnapshot:  snapshotToolDependencyRefs(candidate),
		CorrelationID:       corr,
		Timestamp:           now,
	})

	return &CreateToolVersionResponse{
		Tool:                   sanitizeToolForHTTP(candidate),
		BaseVersion:            baseVer,
		Comparison:             comp,
		SilentUpgradePerformed: false,
		IsExecutable:           false,
		CorrelationID:          corr,
		CreatedAt:              now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 2 — Deprecate, Supersede, Disable, Retire-Reference (Distinct Semantics!)
// -------------------------------------------------------------------------

// DeprecateToolVersion marks an exact pinned version deprecated while keeping it visible,
// resolvable, and free from any silent consumer upgrade (CAP-STD-006 §1, §14, §25 Given 1).
func (s *ToolVersionService) DeprecateToolVersion(
	ctx context.Context,
	auth AuthContext,
	req DeprecateToolVersionRequest,
) (*ToolDefinition, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionManage) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionManage, corr)
	}
	pinnedVer := strings.TrimSpace(req.ToolVersion)
	if !isPinnedToolVersion(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required to deprecate a version", corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}
	migNotice, mErr := sanitizeVersionText(req.MigrationNotice, "migration_notice", corr, false)
	if mErr != nil {
		return nil, mErr
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	current, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, pinnedVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	repToolID := strings.TrimSpace(req.ReplacementToolID)
	repVer := strings.TrimSpace(req.ReplacementVersion)
	if repToolID != "" || repVer != "" {
		if repToolID == "" {
			repToolID = current.ID
		}
		if !isPinnedToolVersion(repVer) {
			return nil, NewError(ErrorCodeInvalidInput, "replacement_version must be an explicit pinned version", corr, 400, false)
		}
		if repToolID == current.ID && repVer == canonicalToolVersionKey(current) {
			return nil, NewError(ErrorCodeCircularSupersession, "replacement version cannot reference the same tool version", corr, 400, false)
		}
		repTool, repErr := s.resolveScopedVersion(ctx, auth, tenantID, repToolID, repVer, corr)
		if repErr != nil {
			return nil, repErr
		}
		if repTool.FunctionalState == ToolStateDraft || repTool.FunctionalState == ToolStateDisabled || repTool.FunctionalState == ToolStateRetiredReference {
			return nil, NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("replacement version %s@%s cannot be in state %q", repToolID, repVer, repTool.FunctionalState), corr, 400, false)
		}
		repVer = canonicalToolVersionKey(repTool)
	}

	now := s.nowTime()
	var targetRet *time.Time
	if req.TargetRetirementAt != nil {
		t := req.TargetRetirementAt.UTC()
		targetRet = &t
	}
	actor := sanitizeAuditActor(auth.PrincipalID)

	updated, err := s.store.UpdateVersionLifecycle(ctx, tenantID, current.ID, canonicalToolVersionKey(current), func(td *ToolDefinition) error {
		switch td.FunctionalState {
		case ToolStateDraft:
			return NewError(ErrorCodeInvalidMetadata, "draft tool version cannot be deprecated; edit or delete draft instead", corr, 400, false)
		case ToolStateDisabled, ToolStateSuperseded, ToolStateRetiredReference:
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("cannot deprecate tool version already in state %q (deprecated != disabled != superseded != retired-reference)", td.FunctionalState), corr, 400, false)
		}
		oldState := td.FunctionalState
		td.FunctionalState = ToolStateDeprecated
		td.Deprecation = &ToolDeprecationNotice{
			DeprecatedAt:       now,
			DeprecatedBy:       actor,
			Reason:             reason,
			MigrationNotice:    migNotice,
			ReplacementToolID:  repToolID,
			ReplacementVersion: repVer,
			TargetRetirementAt: targetRet,
			NoSilentUpgrade:    true,
		}
		td.UpdatedAt = now
		td.AuditTrail = append(td.AuditTrail, AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   "state=" + string(oldState),
			NewMetadata:   fmt.Sprintf("state=deprecated,replacement=%s@%s,no_silent_upgrade=true", repToolID, repVer),
			Version:       canonicalToolVersionKey(td),
			TenantID:      tenantID,
			EnvironmentID: td.EnvironmentID,
			CorrelationID: corr,
			Action:        "deprecate-tool-version",
		})
		return nil
	})
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(ToolVersionAuditRecord{
		EventID:            s.nextID("aud-std006"),
		Action:             "deprecate-version",
		TenantID:           tenantID,
		EnvironmentID:      updated.EnvironmentID,
		ToolID:             updated.ID,
		OldVersion:         canonicalToolVersionKey(updated),
		NewVersion:         repVer,
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotToolDependencyRefs(updated),
		CorrelationID:      corr,
		Timestamp:          now,
	})
	return sanitizeToolForHTTP(updated), nil
}

// SupersedeToolVersion atomically marks OlderVersion as superseded by NewerVersion on the same Tool,
// rejecting self-supersession, transitive cycles, and invalid states while keeping OlderVersion resolvable (CAP-STD-006 §10, §11, §22).
func (s *ToolVersionService) SupersedeToolVersion(
	ctx context.Context,
	auth AuthContext,
	req SupersedeToolVersionRequest,
) (*SupersedeToolVersionResponse, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionManage) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionManage, corr)
	}
	oldVer := strings.TrimSpace(req.OlderVersion)
	newVer := strings.TrimSpace(req.NewerVersion)
	if !isPinnedToolVersion(oldVer) || !isPinnedToolVersion(newVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned older_version and newer_version are required", corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}
	migNotice, mErr := sanitizeVersionText(req.MigrationNotice, "migration_notice", corr, false)
	if mErr != nil {
		return nil, mErr
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	oldRec, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, oldVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	newRec, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, newVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	oldCanon := canonicalToolVersionKey(oldRec)
	newCanon := canonicalToolVersionKey(newRec)
	if oldCanon == newCanon {
		return nil, NewCircularSupersessionError(oldRec.ID+"@"+oldCanon, corr)
	}

	now := s.nowTime()
	actor := sanitizeAuditActor(auth.PrincipalID)
	supRef := oldRec.ID + "@" + newCanon
	oldRef := oldRec.ID + "@" + oldCanon

	updatedOld, updatedNew, err := s.store.RecordVersionSupersessionAtomic(ctx, tenantID, oldRec.ID, oldCanon, newCanon, func(older, newer *ToolDefinition, allVersions []*ToolDefinition) error {
		if older.FunctionalState == ToolStateDraft || newer.FunctionalState == ToolStateDraft {
			return NewError(ErrorCodeInvalidMetadata, "draft versions cannot participate in formal supersession", corr, 400, false)
		}
		if older.FunctionalState == ToolStateSuperseded || older.Supersession.IsSuperseded {
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("tool version %s is already superseded by %q and cannot be re-superseded", oldCanon, older.Supersession.SupersededBy), corr, 400, false)
		}
		if older.FunctionalState == ToolStateDisabled || older.FunctionalState == ToolStateRetiredReference {
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("cannot supersede tool version in state %q (prohibited migration)", older.FunctionalState), corr, 400, false)
		}
		if newer.FunctionalState == ToolStateDisabled || newer.FunctionalState == ToolStateRetiredReference {
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("replacement version %s cannot be in state %q", newCanon, newer.FunctionalState), corr, 400, false)
		}
		// Detect direct & transitive supersession cycles: walking newer -> SupersededBy must never reach older!
		// Split on the LAST '@' and verify matching tool.ID prefix so tool IDs containing '@' never bypass cycle checks (P1-2).
		nextByVer := make(map[string]string, len(allVersions))
		for _, v := range allVersions {
			if v == nil || !v.Supersession.IsSuperseded {
				continue
			}
			if idPart, nextV, ok := parseToolVersionRef(v.Supersession.SupersededBy); ok && idPart == oldRec.ID && nextV != "" {
				nextByVer[canonicalToolVersionKey(v)] = nextV
			}
		}
		nextByVer[oldCanon] = newCanon
		visited := map[string]bool{oldCanon: true}
		cur := newCanon
		for cur != "" {
			if visited[cur] {
				return NewCircularSupersessionError(oldRec.ID+"@"+cur, corr)
			}
			visited[cur] = true
			cur = nextByVer[cur]
		}

		oldState := older.FunctionalState
		older.FunctionalState = ToolStateSuperseded
		older.Supersession.IsSuperseded = true
		older.Supersession.SupersededBy = supRef
		if older.Deprecation == nil {
			older.Deprecation = &ToolDeprecationNotice{
				DeprecatedAt:       now,
				DeprecatedBy:       actor,
				Reason:             reason,
				MigrationNotice:    migNotice,
				ReplacementToolID:  newer.ID,
				ReplacementVersion: newCanon,
				NoSilentUpgrade:    true,
			}
		} else {
			older.Deprecation.ReplacementToolID = newer.ID
			older.Deprecation.ReplacementVersion = newCanon
			if migNotice != "" {
				older.Deprecation.MigrationNotice = migNotice
			}
			older.Deprecation.NoSilentUpgrade = true
		}
		older.UpdatedAt = now
		older.AuditTrail = append(older.AuditTrail, AuditRecord{
			Timestamp:       now,
			Actor:           actor,
			Reason:          reason,
			OldMetadata:     "state=" + string(oldState),
			NewMetadata:     "state=superseded,superseded_by=" + supRef,
			Version:         oldCanon,
			TenantID:        tenantID,
			EnvironmentID:   older.EnvironmentID,
			CorrelationID:   corr,
			Action:          "supersede-tool-version",
			SupersessionRef: supRef,
		})

		prevSupersedes := newer.Supersession.Supersedes
		newer.Supersession.Supersedes = oldRef
		newer.UpdatedAt = now
		newer.AuditTrail = append(newer.AuditTrail, AuditRecord{
			Timestamp:       now,
			Actor:           actor,
			Reason:          reason,
			OldMetadata:     "supersedes=" + prevSupersedes,
			NewMetadata:     "supersedes=" + oldRef,
			Version:         newCanon,
			TenantID:        tenantID,
			EnvironmentID:   newer.EnvironmentID,
			CorrelationID:   corr,
			Action:          "supersede-tool-version-target",
			SupersessionRef: oldRef,
		})
		return nil
	})
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(ToolVersionAuditRecord{
		EventID:            s.nextID("aud-std006"),
		Action:             "supersede-version",
		TenantID:           tenantID,
		EnvironmentID:      updatedOld.EnvironmentID,
		ToolID:             updatedOld.ID,
		OldVersion:         oldCanon,
		NewVersion:         newCanon,
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotToolDependencyRefs(updatedNew),
		SupersessionRef:    supRef,
		CorrelationID:      corr,
		Timestamp:          now,
	})
	return &SupersedeToolVersionResponse{
		OlderVersion:            sanitizeToolForHTTP(updatedOld),
		NewerVersion:            sanitizeToolForHTTP(updatedNew),
		HistoricalRefResolvable: true,
		SilentUpgradePerformed:  false,
		CorrelationID:           corr,
		SupersededAt:            now,
	}, nil
}

// DisableToolVersion marks an exact pinned Tool version disabled (distinct from deprecated,
// superseded, deleted, and retired-reference) while preserving historical resolvability (CAP-STD-006 §1, §14).
func (s *ToolVersionService) DisableToolVersion(
	ctx context.Context,
	auth AuthContext,
	req ToolVersionLifecycleActionRequest,
) (*ToolDefinition, *ErrorEnvelope) {
	return s.applyTerminalOrDisableState(ctx, auth, req, ToolStateDisabled, "disable-tool-version", "disable-version")
}

// RetireToolVersionReference marks an exact pinned Tool version as retired-reference:
// terminal read-only historical reference (never deleted, always resolvable, no silent upgrade; CAP-STD-006 §14).
func (s *ToolVersionService) RetireToolVersionReference(
	ctx context.Context,
	auth AuthContext,
	req ToolVersionLifecycleActionRequest,
) (*ToolDefinition, *ErrorEnvelope) {
	return s.applyTerminalOrDisableState(ctx, auth, req, ToolStateRetiredReference, "retire-tool-version-reference", "retire-reference")
}

func (s *ToolVersionService) applyTerminalOrDisableState(
	ctx context.Context,
	auth AuthContext,
	req ToolVersionLifecycleActionRequest,
	targetState ToolFunctionalState,
	recordAction, auditAction string,
) (*ToolDefinition, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionManage) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionManage, corr)
	}
	pinnedVer := strings.TrimSpace(req.ToolVersion)
	if !isPinnedToolVersion(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required", corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	current, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.ToolID, pinnedVer, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	now := s.nowTime()
	actor := sanitizeAuditActor(auth.PrincipalID)
	updated, err := s.store.UpdateVersionLifecycle(ctx, tenantID, current.ID, canonicalToolVersionKey(current), func(td *ToolDefinition) error {
		if td.FunctionalState == ToolStateRetiredReference {
			return NewError(ErrorCodeInvalidMetadata, "retired-reference is terminal and cannot transition further", corr, 400, false)
		}
		if targetState == ToolStateRetiredReference && td.FunctionalState == ToolStateDraft {
			return NewError(ErrorCodeInvalidMetadata, "draft tool version cannot transition directly to retired-reference", corr, 400, false)
		}
		oldState := td.FunctionalState
		td.FunctionalState = targetState
		notice := &ToolLifecycleActionNotice{
			ActionAt:                now,
			ActionBy:                actor,
			Reason:                  reason,
			HistoricalRefResolvable: true,
		}
		if targetState == ToolStateDisabled {
			td.DisabledNotice = notice
		} else {
			td.RetiredNotice = notice
		}
		td.UpdatedAt = now
		td.AuditTrail = append(td.AuditTrail, AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   "state=" + string(oldState),
			NewMetadata:   "state=" + string(targetState) + ",historical_ref_resolvable=true",
			Version:       canonicalToolVersionKey(td),
			TenantID:      tenantID,
			EnvironmentID: td.EnvironmentID,
			CorrelationID: corr,
			Action:        recordAction,
		})
		return nil
	})
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(ToolVersionAuditRecord{
		EventID:            s.nextID("aud-std006"),
		Action:             auditAction,
		TenantID:           tenantID,
		EnvironmentID:      updated.EnvironmentID,
		ToolID:             updated.ID,
		OldVersion:         canonicalToolVersionKey(updated),
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotToolDependencyRefs(updated),
		CorrelationID:      corr,
		Timestamp:          now,
	})
	return sanitizeToolForHTTP(updated), nil
}

// validateCreateToolVersionTextFields enforces secret-free & control-rune-free invariants
// across all nested metadata fields of CreateToolVersionRequest (P2-1).
func validateCreateToolVersionTextFields(req CreateToolVersionRequest, corr string) *ErrorEnvelope {
	checkVal := func(val, field string) *ErrorEnvelope {
		if val == "" {
			return nil
		}
		if hasControlRune(val) {
			return NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s contains invalid control characters", field), corr, 400, false)
		}
		if looksLikeRawSecret(val) {
			return NewError(ErrorCodeRestrictedInput, fmt.Sprintf("%s must not contain raw secret values", field), corr, 400, false)
		}
		return nil
	}
	checkParam := func(p Parameter, prefix string) *ErrorEnvelope {
		if err := checkVal(p.Name, prefix+".name"); err != nil {
			return err
		}
		if err := checkVal(p.Description, prefix+".description"); err != nil {
			return err
		}
		if s, ok := p.DefaultValue.(string); ok {
			if err := checkVal(s, prefix+".default_value"); err != nil {
				return err
			}
		}
		return nil
	}
	for _, op := range req.SupportedOperations {
		if err := checkVal(op, "supported_operations"); err != nil {
			return err
		}
	}
	for _, op := range req.Operations {
		if err := checkVal(op.OperationID, "operations.operation_id"); err != nil {
			return err
		}
		if err := checkVal(op.Name, "operations.name"); err != nil {
			return err
		}
		if err := checkVal(op.Description, "operations.description"); err != nil {
			return err
		}
		if err := checkVal(op.SideEffectContext.MutationScope, "operations.mutation_scope"); err != nil {
			return err
		}
		for _, p := range op.Parameters {
			if err := checkParam(p, "operations.parameters"); err != nil {
				return err
			}
		}
		for _, p := range op.OutputParameters {
			if err := checkParam(p, "operations.output_parameters"); err != nil {
				return err
			}
		}
	}
	for _, p := range req.Parameters {
		if err := checkParam(p, "parameters"); err != nil {
			return err
		}
	}
	for _, p := range req.OutputParameters {
		if err := checkParam(p, "output_parameters"); err != nil {
			return err
		}
	}
	for _, d := range req.Dependencies {
		if err := checkVal(d.Kind, "dependencies.kind"); err != nil {
			return err
		}
		if err := checkVal(d.RefID, "dependencies.ref_id"); err != nil {
			return err
		}
		if err := checkVal(d.VersionConstraint, "dependencies.version_constraint"); err != nil {
			return err
		}
	}
	for _, c := range req.Consumers {
		if err := checkVal(c.ConsumerType, "consumers.consumer_type"); err != nil {
			return err
		}
		if err := checkVal(c.ConsumerRef, "consumers.consumer_ref"); err != nil {
			return err
		}
	}
	if req.SideEffects != nil {
		if err := checkVal(req.SideEffects.MutationScope, "side_effects.mutation_scope"); err != nil {
			return err
		}
	}
	for _, lim := range req.Limitations {
		if err := checkVal(lim, "limitations"); err != nil {
			return err
		}
	}
	return nil
}

func mapPersistedVersionAuditAction(action string) (string, bool) {
	switch action {
	case "create-tool-version":
		return "create-version", true
	case "deprecate-tool-version":
		return "deprecate-version", true
	case "supersede-tool-version":
		return "supersede-version", true
	case "disable-tool-version":
		return "disable-version", true
	case "retire-tool-version-reference":
		return "retire-reference", true
	default:
		return "", false
	}
}

// ListVersionAudit returns tenant- and environment-filtered CAP-STD-006 §20 provenance audit records,
// merging durable persisted Class 2 mutation audit records from ToolStore (surviving cold restarts)
// with bounded in-memory volatile assessment/comparison records (P2-3).
func (s *ToolVersionService) ListVersionAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, toolID string,
) ([]ToolVersionAuditRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std006")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corr)
	}
	if !auth.HasPermission(PermCmdrStudioVersionRead) {
		return nil, NewPermissionDeniedError(PermCmdrStudioVersionRead, corr)
	}
	tenantID := strings.TrimSpace(tenantRef)
	out := make([]ToolVersionAuditRecord, 0)
	seen := make(map[string]bool)
	dedupKey := func(action, tID, ver, cID string, ts time.Time) string {
		return fmt.Sprintf("%s|%s|%s|%s|%d", action, tID, ver, cID, ts.UTC().UnixNano())
	}

	// 1. Collect bounded in-memory records (Class 0/1 reads + current-process Class 2 writes).
	s.mu.RLock()
	for _, rec := range s.audit {
		if rec.TenantID != tenantID {
			continue
		}
		if toolID != "" && rec.ToolID != toolID {
			continue
		}
		if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		cp := rec
		cp.DependencySnapshot = cloneStrings(rec.DependencySnapshot)
		out = append(out, cp)
		verKey := rec.OldVersion
		if rec.Action == "create-version" && rec.NewVersion != "" {
			verKey = rec.NewVersion
		}
		seen[dedupKey(rec.Action, rec.ToolID, verKey, rec.CorrelationID, rec.Timestamp)] = true
	}
	s.mu.RUnlock()

	// 2. Merge durable persisted Class 2 mutation audit records from ToolStore so ListVersionAudit survives cold reloads!
	if s.store != nil {
		var toolIDs []string
		if toolID != "" {
			toolIDs = []string{toolID}
		} else if allTools, lErr := s.store.List(ctx, tenantID); lErr == nil {
			for _, t := range allTools {
				if t != nil {
					toolIDs = append(toolIDs, t.ID)
				}
			}
		}
		for _, tid := range toolIDs {
			versions, vErr := s.store.ListVersions(ctx, tenantID, tid)
			if vErr != nil {
				continue
			}
			for _, vt := range versions {
				if vt == nil || strings.TrimSpace(vt.TenantID) != tenantID || !EnvironmentVisibleToCaller(auth, vt.EnvironmentID) {
					continue
				}
				for _, ar := range vt.AuditTrail {
					mappedAction, ok := mapPersistedVersionAuditAction(ar.Action)
					if !ok {
						continue
					}
					k := dedupKey(mappedAction, vt.ID, ar.Version, ar.CorrelationID, ar.Timestamp)
					if seen[k] {
						continue
					}
					seen[k] = true
					oldVer := ar.Version
					newVer := ""
					compatResult := ""
					if mappedAction == "create-version" {
						newVer = ar.Version
						if strings.HasPrefix(ar.OldMetadata, "version=") {
							oldVer = strings.TrimPrefix(ar.OldMetadata, "version=")
						}
						// Restore persisted compatibility verdict from NewMetadata or VersionProvenance (CAP-STD-006 §20 / Codex P2).
						for _, tok := range strings.Split(ar.NewMetadata, ",") {
							if v, okV := strings.CutPrefix(strings.TrimSpace(tok), "verdict="); okV && strings.TrimSpace(v) != "" {
								compatResult = strings.TrimSpace(v)
								break
							}
						}
						if compatResult == "" && vt.VersionProvenance != nil {
							compatResult = strings.TrimSpace(vt.VersionProvenance.CompatibilitySummary)
						}
					} else if mappedAction == "supersede-version" {
						if _, nv, okRef := parseToolVersionRef(ar.SupersessionRef); okRef {
							newVer = nv
						}
					}
					out = append(out, ToolVersionAuditRecord{
						EventID:             fmt.Sprintf("persisted-%s-%s-%d", vt.ID, ar.Version, ar.Timestamp.UTC().UnixNano()),
						Action:              mappedAction,
						TenantID:            tenantID,
						EnvironmentID:       vt.EnvironmentID,
						ToolID:              vt.ID,
						OldVersion:          oldVer,
						NewVersion:          newVer,
						ActorPrincipalID:    sanitizeAuditActor(ar.Actor),
						Reason:              ar.Reason,
						CompatibilityResult: compatResult,
						DependencySnapshot:  snapshotToolDependencyRefs(vt),
						SupersessionRef:     ar.SupersessionRef,
						CorrelationID:       ar.CorrelationID,
						Timestamp:           ar.Timestamp,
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

// Permanently blocked REQ-PROD-006 execution verbs on ToolVersionService (all return 400 execution-blocked).
func (s *ToolVersionService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Tool version governance cannot execute tools (REQ-PROD-006)", s.nextID("corr-std006"), 400, false)
}
func (s *ToolVersionService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Tool version governance cannot execute tools (REQ-PROD-006)", s.nextID("corr-std006"), 400, false)
}
func (s *ToolVersionService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Tool version governance cannot execute tools (REQ-PROD-006)", s.nextID("corr-std006"), 400, false)
}
func (s *ToolVersionService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Tool version governance cannot execute tools (REQ-PROD-006)", s.nextID("corr-std006"), 400, false)
}
func (s *ToolVersionService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Tool version governance cannot execute tools (REQ-PROD-006)", s.nextID("corr-std006"), 400, false)
}

func ternaryStr(cond bool, t, f string) string {
	if cond {
		return t
	}
	return f
}

func ternaryCompat(cond bool, t, f ToolCompatibilityStatus) ToolCompatibilityStatus {
	if cond {
		return t
	}
	return f
}

func sortedKeysBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedParamNames(m map[string]Parameter) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedMapKeysStr(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
