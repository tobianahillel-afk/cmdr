// Package studiocatalog implements CAP-STD-013 — Skill Versioning, Lifecycle and Deprecation
// conforming strictly to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-013-skill-versioning-lifecycle-and-deprecation.md,
// OBJ-SKILL (cmdr-product-spec/05-domain-model/objects/skill.md),
// OBJ-VERSION (cmdr-product-spec/05-domain-model/objects/version.md),
// STD-SKL-001 (cmdr-product-spec/09-cmdr-studio/skills/screens/skill-detail.md),
// REQ-PROD-006, REQ-PROD-016, REQ-OBJ-009, and REQ-SEC-001.
//
// Core invariants:
//   - Deprecated != disabled != deleted != superseded != retired-reference.
//   - Historical pinned Skill versions remain resolvable and visible; silent replacement is strictly forbidden.
//   - Published / historical version contract fields are strictly immutable; lifecycle transitions modify
//     lifecycle/notice/supersession/audit metadata only.
//   - Incompatible, missing, cyclic, or unknown dependencies explicitly block candidate promotion or yield
//     honest incompatible/unknown/stale/partial compatibility without fabricating compatibility.
//   - Version comparison and compatibility assessment operate 100% deterministically with AI off.
//   - All 5 execution verbs remain permanently blocked with 400 execution-blocked (REQ-PROD-006).
//   - Detailed publishing/deployment pipelines remain strictly deferred to STD-4.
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

// SkillCompatibilityStatus enumerates honest CAP-STD-013 compatibility statuses.
type SkillCompatibilityStatus string

const (
	SkillCompatCompatible   SkillCompatibilityStatus = "compatible"
	SkillCompatPartial      SkillCompatibilityStatus = "partial"
	SkillCompatUnknown      SkillCompatibilityStatus = "unknown"
	SkillCompatStale        SkillCompatibilityStatus = "stale"
	SkillCompatIncompatible SkillCompatibilityStatus = "incompatible"
)

// SkillVersionComparisonVerdict enumerates deterministic CAP-STD-013 comparison verdicts.
type SkillVersionComparisonVerdict string

const (
	SkillComparisonCompatible         SkillVersionComparisonVerdict = "compatible"
	SkillComparisonConditionalMigrate SkillVersionComparisonVerdict = "conditional-migration"
	SkillComparisonBreakingIncompat   SkillVersionComparisonVerdict = "breaking-incompatible"
)

// CanonicalSkillVersionState maps SkillFunctionalState to its canonical CAP-STD-013 §14 label.
func CanonicalSkillVersionState(state SkillFunctionalState) string {
	switch state {
	case SkillStateDraft:
		return "draft"
	case SkillStateReviewReady:
		return "review-ready"
	case SkillStateAvailable:
		return "available"
	case SkillStatePartial:
		return "partial"
	case SkillStateDeprecated:
		return "deprecated"
	case SkillStateDisabled:
		return "disabled"
	case SkillStateSuperseded:
		return "superseded"
	case SkillStateRetiredReference:
		return "retired-reference"
	default:
		return "unknown"
	}
}

// SkillVersionSummary is a secret-safe summary row for one pinned Skill version.
type SkillVersionSummary struct {
	SkillID                 string               `json:"skill_id"`
	VersionID               string               `json:"version_id"`
	SemVer                  string               `json:"semver"`
	FunctionalState         SkillFunctionalState `json:"functional_state"`
	CanonicalState          string               `json:"canonical_state"`
	IsImmutable             bool                 `json:"is_immutable"`
	HistoricalRefResolvable bool                 `json:"historical_ref_resolvable"`
	SupersededBy            string               `json:"superseded_by,omitempty"`
	Supersedes              string               `json:"supersedes,omitempty"`
	BreakingChangeCount     int                  `json:"breaking_change_count,omitempty"`
	CreatedAt               time.Time            `json:"created_at"`
}

// SkillVersionReplacementRef is a read-only navigable replacement pointer (never auto-upgrades consumers, §17).
type SkillVersionReplacementRef struct {
	SkillID         string `json:"skill_id"`
	Version         string `json:"version"`
	InspectPath     string `json:"inspect_path"`
	NoSilentUpgrade bool   `json:"no_silent_upgrade"`
}

// SkillVersionMetrics tracks CAP-STD-013 §23 governance and reproducibility indicators.
type SkillVersionMetrics struct {
	DeprecatedUsageCount       int  `json:"deprecated_usage_count"`
	IncompatibleConsumersCount int  `json:"incompatible_consumers_count"`
	OrphanedSupersessionCount  int  `json:"orphaned_supersession_count"`
	ProvenanceComplete         bool `json:"provenance_complete"`
}

// SkillVersionDetailView is the Class 0 CAP-STD-013 version inspection projection (§15, §17, §25 Given 1).
type SkillVersionDetailView struct {
	Skill                          *SkillDefinition            `json:"skill"`
	PinnedVersion                  string                      `json:"pinned_version"`
	CanonicalState                 string                      `json:"canonical_state"`
	HistoricalRefResolvable        bool                        `json:"historical_ref_resolvable"`
	SilentUpgradePerformed         bool                        `json:"silent_upgrade_performed"` // Always false
	NoSilentUpgrade                bool                        `json:"no_silent_upgrade"`        // Always true
	ReproducibilityImpact          string                      `json:"reproducibility_impact"`
	DeprecationNotice              *SkillDeprecationNotice     `json:"deprecation_notice,omitempty"`
	DisabledNotice                 *SkillLifecycleActionNotice `json:"disabled_notice,omitempty"`
	RetiredNotice                  *SkillLifecycleActionNotice `json:"retired_notice,omitempty"`
	Supersession                   Supersession                `json:"supersession"`
	ReplacementRef                 *SkillVersionReplacementRef `json:"replacement_ref,omitempty"`
	MigrationLinkMissing           bool                        `json:"migration_link_missing,omitempty"`
	VersionProvenance              *SkillVersionMetadata       `json:"version_provenance,omitempty"`
	AvailableVersions              []SkillVersionSummary       `json:"available_versions"`
	Metrics                        SkillVersionMetrics         `json:"metrics"`
	IsExecutable                   bool                        `json:"is_executable"`                     // Always false (REQ-PROD-006)
	ToolInvokePermissionsInherited bool                        `json:"tool_invoke_permissions_inherited"` // Always false
	DeploymentDeferredSTD4         bool                        `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                      `json:"correlation_id"`
	InspectedAt                    time.Time                   `json:"inspected_at"`
}

// MarshalJSON enforces permanent CAP-STD-013 non-execution and non-replacement invariants.
func (v SkillVersionDetailView) MarshalJSON() ([]byte, error) {
	type alias SkillVersionDetailView
	safe := alias(v)
	safe.HistoricalRefResolvable = true
	safe.SilentUpgradePerformed = false
	safe.NoSilentUpgrade = true
	safe.IsExecutable = false
	safe.ToolInvokePermissionsInherited = false
	safe.DeploymentDeferredSTD4 = true
	if safe.Skill != nil {
		safe.Skill = safe.Skill.Clone()
	}
	return json.Marshal(safe)
}

// SkillVersionDiffEntry captures a single secret-safe contract difference between two pinned Skill versions.
type SkillVersionDiffEntry struct {
	Category   string `json:"category"`
	Field      string `json:"field"`
	Breaking   bool   `json:"breaking"`
	OldValue   string `json:"old_value,omitempty"`
	NewValue   string `json:"new_value,omitempty"`
	ImpactNote string `json:"impact_note"`
}

// SkillVersionMatrixRow is one row of the deterministic AI-free 8-dimension comparison matrix (§13, §25 Given 3).
type SkillVersionMatrixRow struct {
	Dimension  string `json:"dimension"`
	FromValue  string `json:"from_value"`
	ToValue    string `json:"to_value"`
	Changed    bool   `json:"changed"`
	Breaking   bool   `json:"breaking"`
	Assessment string `json:"assessment"`
}

// CompareSkillVersionsRequest compares two exact pinned versions of a Skill (Class 0, AI-off).
type CompareSkillVersionsRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	FromVersion   string `json:"from_version"`
	ToVersion     string `json:"to_version"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only: avoids read-amplification during passive GET hydration
}

// CompareSkillVersionsResult is the deterministic AI-off CAP-STD-013 version comparison matrix.
type CompareSkillVersionsResult struct {
	SkillID                        string                        `json:"skill_id"`
	TenantID                       string                        `json:"tenant_id"`
	EnvironmentID                  string                        `json:"environment_id,omitempty"`
	FromVersion                    string                        `json:"from_version"`
	ToVersion                      string                        `json:"to_version"`
	FromState                      string                        `json:"from_state"`
	ToState                        string                        `json:"to_state"`
	Verdict                        SkillVersionComparisonVerdict `json:"verdict"`
	HasBreakingChanges             bool                          `json:"has_breaking_changes"`
	SemVerAlignmentWarning         string                        `json:"semver_alignment_warning,omitempty"`
	BreakingChanges                []SkillVersionDiffEntry       `json:"breaking_changes,omitempty"`
	NonBreakingChanges             []SkillVersionDiffEntry       `json:"non_breaking_changes,omitempty"`
	MatrixRows                     []SkillVersionMatrixRow       `json:"matrix_rows"`
	MigrationChecklist             []string                      `json:"migration_checklist"`
	DeterministicMatrix            bool                          `json:"deterministic_matrix"`              // Always true
	AIRequired                     bool                          `json:"ai_required"`                       // Always false (REQ-PROD-016)
	SilentUpgradePerformed         bool                          `json:"silent_upgrade_performed"`          // Always false
	IsExecutable                   bool                          `json:"is_executable"`                     // Always false
	ToolInvokePermissionsInherited bool                          `json:"tool_invoke_permissions_inherited"` // Always false
	DeploymentDeferredSTD4         bool                          `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                        `json:"correlation_id"`
	ComparedAt                     time.Time                     `json:"compared_at"`
}

// MarshalJSON enforces permanent AI-off, non-execution, and non-upgrade invariants.
func (r CompareSkillVersionsResult) MarshalJSON() ([]byte, error) {
	type alias CompareSkillVersionsResult
	safe := alias(r)
	safe.DeterministicMatrix = true
	safe.AIRequired = false
	safe.SilentUpgradePerformed = false
	safe.IsExecutable = false
	safe.ToolInvokePermissionsInherited = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// SkillDependencyCompatibilityItem captures one pinned Tool, Skill, or Settings provider dependency check.
type SkillDependencyCompatibilityItem struct {
	Kind                string                   `json:"kind"` // "tool", "skill", "provider", "runtime-health"
	RefID               string                   `json:"ref_id"`
	PinnedVersion       string                   `json:"pinned_version,omitempty"`
	Optional            bool                     `json:"optional"`
	Transitive          bool                     `json:"transitive,omitempty"`
	Depth               int                      `json:"depth,omitempty"`
	Status              SkillCompatibilityStatus `json:"status"`
	LifecycleState      string                   `json:"lifecycle_state,omitempty"`
	ToolInvokeInherited bool                     `json:"tool_invoke_inherited"` // Always false
	Substituted         bool                     `json:"substituted"`           // Always false
	Reason              string                   `json:"reason"`
}

// SkillConsumerCompatibilityItem captures consumer reproducibility and migration impact for a pinned Skill version.
type SkillConsumerCompatibilityItem struct {
	ConsumerKind             string `json:"consumer_kind"` // "skill", "declared"
	ConsumerRef              string `json:"consumer_ref"`
	PinnedVersion            string `json:"pinned_version"`
	Status                   string `json:"status"` // "compatible", "deprecated-pinned", "superseded-pinned", "retired-pinned", "disabled-pinned", "incompatible", "unresolved"
	ReproducibilityPreserved bool   `json:"reproducibility_preserved"`
	SilentUpgradeBlocked     bool   `json:"silent_upgrade_blocked"` // Always true
	Note                     string `json:"note"`
}

// AssessSkillCompatibilityRequest evaluates dependency and consumer compatibility for a pinned Skill version (Class 1).
type AssessSkillCompatibilityRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	SkillVersion  string `json:"skill_version"`
	TargetVersion string `json:"target_version,omitempty"` // Optional migration candidate
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"` // Internal-only: avoids read-amplification during passive GET hydration
}

// SkillCompatibilityAssessmentResult is the deterministic Class 1 CAP-STD-013 compatibility verdict.
type SkillCompatibilityAssessmentResult struct {
	AssessmentID                   string                             `json:"assessment_id"`
	SkillID                        string                             `json:"skill_id"`
	SkillVersion                   string                             `json:"skill_version"`
	TargetVersion                  string                             `json:"target_version,omitempty"`
	TenantID                       string                             `json:"tenant_id"`
	EnvironmentID                  string                             `json:"environment_id,omitempty"`
	CanonicalState                 string                             `json:"canonical_state"`
	OverallCompatibility           SkillCompatibilityStatus           `json:"overall_compatibility"`
	UIState                        string                             `json:"ui_state"` // "ready", "partial", "stale"
	ReproducibilityStatus          string                             `json:"reproducibility_status"`
	DependencyResults              []SkillDependencyCompatibilityItem `json:"dependency_results"`
	ConsumerResults                []SkillConsumerCompatibilityItem   `json:"consumer_results"`
	UnresolvedDependencies         []string                           `json:"unresolved_dependencies,omitempty"`
	UnresolvedConsumers            []string                           `json:"unresolved_consumers,omitempty"`
	StaleConsumerRefs              []string                           `json:"stale_consumer_refs,omitempty"`
	PermissionFilteredConsumers    int                                `json:"permission_filtered_consumers,omitempty"`
	TargetComparison               *CompareSkillVersionsResult        `json:"target_comparison,omitempty"`
	Metrics                        SkillVersionMetrics                `json:"metrics"`
	DeterministicEvaluated         bool                               `json:"deterministic_evaluated"`           // Always true
	AIRequired                     bool                               `json:"ai_required"`                       // Always false
	SilentUpgradePerformed         bool                               `json:"silent_upgrade_performed"`          // Always false
	GrantsExecutionAuthorization   bool                               `json:"grants_execution_authorization"`    // Always false
	ToolInvokePermissionsInherited bool                               `json:"tool_invoke_permissions_inherited"` // Always false
	IsExecutable                   bool                               `json:"is_executable"`                     // Always false
	DeploymentDeferredSTD4         bool                               `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                             `json:"correlation_id"`
	AssessedAt                     time.Time                          `json:"assessed_at"`
}

// MarshalJSON enforces permanent CAP-STD-013 compatibility boundary invariants.
func (r SkillCompatibilityAssessmentResult) MarshalJSON() ([]byte, error) {
	type alias SkillCompatibilityAssessmentResult
	safe := alias(r)
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.SilentUpgradePerformed = false
	safe.GrantsExecutionAuthorization = false
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// CreateSkillVersionedRequest creates a new distinct pinned SemVer Skill version from any BaseVersion (Class 2).
type CreateSkillVersionedRequest struct {
	TenantRef              string                       `json:"tenant_ref"`
	EnvironmentID          string                       `json:"environment_id,omitempty"`
	SkillID                string                       `json:"skill_id"`
	BaseVersion            string                       `json:"base_version,omitempty"` // Defaults to latest stored version
	NewVersion             string                       `json:"new_version"`            // Strict SemVer required
	TargetState            SkillFunctionalState         `json:"target_state,omitempty"` // "available" (default), "draft", or "review-ready"
	Name                   string                       `json:"name,omitempty"`
	DisplayName            string                       `json:"display_name,omitempty"`
	Purpose                string                       `json:"purpose,omitempty"`
	BehaviorSummary        string                       `json:"behavior_summary,omitempty"`
	IntendedConsumers      []string                     `json:"intended_consumers,omitempty"`
	InputSchema            []Parameter                  `json:"input_schema,omitempty"`
	OutputSchema           []Parameter                  `json:"output_schema,omitempty"`
	ToolInputMappings      []SkillToolInputMapping      `json:"tool_input_mappings,omitempty"`
	ConsumerOutputMappings []SkillConsumerOutputMapping `json:"consumer_output_mappings,omitempty"`
	ToolDependencies       []SkillToolDependencyRef     `json:"tool_dependencies,omitempty"`
	SkillDependencies      []SkillDependencyRef         `json:"skill_dependencies,omitempty"`
	Preconditions          []string                     `json:"preconditions,omitempty"`
	Constraints            *SkillConstraints            `json:"constraints,omitempty"`
	Boundary               *SkillContractBoundary       `json:"boundary,omitempty"`
	ChangeSummary          string                       `json:"change_summary,omitempty"`
	Reason                 string                       `json:"reason"`
	CorrelationID          string                       `json:"correlation_id,omitempty"`
}

// CreateSkillVersionedResponse returns the newly created version, its deterministic comparison, and compatibility assessment.
type CreateSkillVersionedResponse struct {
	Skill                          *SkillDefinition                    `json:"skill"`
	BaseVersion                    string                              `json:"base_version"`
	Comparison                     *CompareSkillVersionsResult         `json:"comparison,omitempty"`
	Compatibility                  *SkillCompatibilityAssessmentResult `json:"compatibility,omitempty"`
	SilentUpgradePerformed         bool                                `json:"silent_upgrade_performed"`          // Always false
	IsExecutable                   bool                                `json:"is_executable"`                     // Always false
	ToolInvokePermissionsInherited bool                                `json:"tool_invoke_permissions_inherited"` // Always false
	DeploymentDeferredSTD4         bool                                `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                              `json:"correlation_id"`
	CreatedAt                      time.Time                           `json:"created_at"`
}

// MarshalJSON enforces permanent CAP-STD-013 creation invariants.
func (r CreateSkillVersionedResponse) MarshalJSON() ([]byte, error) {
	type alias CreateSkillVersionedResponse
	safe := alias(r)
	safe.SilentUpgradePerformed = false
	safe.IsExecutable = false
	safe.ToolInvokePermissionsInherited = false
	safe.DeploymentDeferredSTD4 = true
	if safe.Skill != nil {
		safe.Skill = safe.Skill.Clone()
	}
	return json.Marshal(safe)
}

// DeprecateSkillVersionRequest deprecates an exact pinned Skill version without deleting or auto-upgrading consumers (Class 2).
type DeprecateSkillVersionRequest struct {
	TenantRef          string     `json:"tenant_ref"`
	EnvironmentID      string     `json:"environment_id,omitempty"`
	SkillID            string     `json:"skill_id"`
	SkillVersion       string     `json:"skill_version"`
	Reason             string     `json:"reason"`
	MigrationNotice    string     `json:"migration_notice,omitempty"`
	ReplacementSkillID string     `json:"replacement_skill_id,omitempty"`
	ReplacementVersion string     `json:"replacement_version,omitempty"`
	TargetRetirementAt *time.Time `json:"target_retirement_at,omitempty"`
	CorrelationID      string     `json:"correlation_id,omitempty"`
}

// SupersedeSkillVersionRequest atomically marks OlderVersion superseded by NewerSkillID@NewerVersion (Class 2).
type SupersedeSkillVersionRequest struct {
	TenantRef       string `json:"tenant_ref"`
	EnvironmentID   string `json:"environment_id,omitempty"`
	SkillID         string `json:"skill_id"`
	OlderVersion    string `json:"older_version"`
	NewerSkillID    string `json:"newer_skill_id,omitempty"` // Defaults to SkillID (same-Skill supersession)
	NewerVersion    string `json:"newer_version"`
	Reason          string `json:"reason"`
	MigrationNotice string `json:"migration_notice,omitempty"`
	CorrelationID   string `json:"correlation_id,omitempty"`
}

// SupersedeSkillVersionResponse returns both versions after atomic dual-commit supersession.
type SupersedeSkillVersionResponse struct {
	OlderVersion                   *SkillDefinition `json:"older_version"`
	NewerVersion                   *SkillDefinition `json:"newer_version"`
	HistoricalRefResolvable        bool             `json:"historical_ref_resolvable"`         // Always true
	SilentUpgradePerformed         bool             `json:"silent_upgrade_performed"`          // Always false
	IsExecutable                   bool             `json:"is_executable"`                     // Always false
	ToolInvokePermissionsInherited bool             `json:"tool_invoke_permissions_inherited"` // Always false
	DeploymentDeferredSTD4         bool             `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string           `json:"correlation_id"`
	SupersededAt                   time.Time        `json:"superseded_at"`
}

// MarshalJSON enforces permanent CAP-STD-013 supersession invariants.
func (r SupersedeSkillVersionResponse) MarshalJSON() ([]byte, error) {
	type alias SupersedeSkillVersionResponse
	safe := alias(r)
	safe.HistoricalRefResolvable = true
	safe.SilentUpgradePerformed = false
	safe.IsExecutable = false
	safe.ToolInvokePermissionsInherited = false
	safe.DeploymentDeferredSTD4 = true
	if safe.OlderVersion != nil {
		safe.OlderVersion = safe.OlderVersion.Clone()
	}
	if safe.NewerVersion != nil {
		safe.NewerVersion = safe.NewerVersion.Clone()
	}
	return json.Marshal(safe)
}

// SkillVersionLifecycleActionRequest disables or retires-reference on an exact pinned Skill version (Class 2).
type SkillVersionLifecycleActionRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	SkillID       string `json:"skill_id"`
	SkillVersion  string `json:"skill_version"`
	Reason        string `json:"reason"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// SkillVersionAuditRecord captures CAP-STD-013 §20 provenance and lifecycle audit evidence.
type SkillVersionAuditRecord struct {
	EventID             string    `json:"event_id"`
	Action              string    `json:"action"` // create-skill-version, compare-skill-versions, assess-skill-compatibility, deprecate-skill-version, supersede-skill-version, disable-skill-version, retire-skill-version-reference
	TenantID            string    `json:"tenant_id"`
	EnvironmentID       string    `json:"environment_id,omitempty"`
	SkillID             string    `json:"skill_id"`
	OldVersion          string    `json:"old_version,omitempty"`
	NewVersion          string    `json:"new_version,omitempty"`
	ActorPrincipalID    string    `json:"actor_principal_id"`
	Reason              string    `json:"reason,omitempty"`
	CompatibilityResult string    `json:"compatibility_result,omitempty"`
	DependencySnapshot  []string  `json:"dependency_snapshot,omitempty"`
	SupersessionRef     string    `json:"supersession_ref,omitempty"`
	CorrelationID       string    `json:"correlation_id"`
	Timestamp           time.Time `json:"timestamp"`
}

// -------------------------------------------------------------------------
// CAP-STD-013 SkillVersionService
// -------------------------------------------------------------------------

// SkillVersionService implements CAP-STD-013 (Skill Versioning, Lifecycle and Deprecation).
type SkillVersionService struct {
	skillStore      SkillStore
	lifecycleStore  SkillVersionLifecycleStore
	toolStore       ToolStore
	outputContracts ToolOutputContractStore
	boundaries      *DependencyBoundaryService
	compositionSvc  *SkillCompositionService
	ioSvc           *SkillIOService
	linkStore       SkillLinkStore
	now             func() time.Time

	mu     sync.RWMutex
	seq    uint64
	audits []SkillVersionAuditRecord
}

// NewSkillVersionService constructs a fail-closed CAP-STD-013 SkillVersionService.
func NewSkillVersionService(skillStore SkillStore, toolStore ToolStore, boundaries *DependencyBoundaryService) *SkillVersionService {
	var lc SkillVersionLifecycleStore
	if s, ok := skillStore.(SkillVersionLifecycleStore); ok {
		lc = s
	}
	return &SkillVersionService{
		skillStore:     skillStore,
		lifecycleStore: lc,
		toolStore:      toolStore,
		boundaries:     boundaries,
		now:            func() time.Time { return time.Now().UTC() },
	}
}

// WithOutputContractStore attaches the versioned ToolOutputContractStore for pinned Tool output resolution.
func (s *SkillVersionService) WithOutputContractStore(contracts ToolOutputContractStore) *SkillVersionService {
	if s != nil {
		s.outputContracts = contracts
	}
	return s
}

// WithSkillCompositionService attaches SkillCompositionService for shared composition boundary awareness.
func (s *SkillVersionService) WithSkillCompositionService(comp *SkillCompositionService) *SkillVersionService {
	if s != nil {
		s.compositionSvc = comp
	}
	return s
}

// WithSkillIOService attaches SkillIOService for live CAP-STD-012 candidate I/O mapping and output contract validation.
func (s *SkillVersionService) WithSkillIOService(ioSvc *SkillIOService) *SkillVersionService {
	if s != nil {
		s.ioSvc = ioSvc
	}
	return s
}

// WithSkillLinkStore attaches the CAP-STD-014 SkillLinkStore so version impact assessment includes
// live explicit consumer reuse links (and opaque PermissionFilteredConsumers counts for out-of-env links).
func (s *SkillVersionService) WithSkillLinkStore(linkStore SkillLinkStore) *SkillVersionService {
	if s != nil {
		s.linkStore = linkStore
	}
	return s
}

// WithClock overrides the service clock for deterministic testing.
func (s *SkillVersionService) WithClock(fn func() time.Time) *SkillVersionService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

func (s *SkillVersionService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *SkillVersionService) nextID(prefix string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return fmt.Sprintf("%s-%d", prefix, s.seq)
}

func (s *SkillVersionService) resolveCorr(raw string) (string, *ErrorEnvelope) {
	return validateSkillCorrelationID(raw)
}

func (s *SkillVersionService) appendAudit(rec SkillVersionAuditRecord) {
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audits) >= maxInMemoryVersionAudit {
		copy(s.audits, s.audits[1:])
		s.audits[len(s.audits)-1] = rec
		return
	}
	s.audits = append(s.audits, rec)
}

// Permanent REQ-PROD-006 nil-safe execution guards across all 5 verbs.
func (s *SkillVersionService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}
func (s *SkillVersionService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}
func (s *SkillVersionService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}
func (s *SkillVersionService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}
func (s *SkillVersionService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

func checkSkillVersionReadAuth(auth AuthContext, tenantRef, corr string) *ErrorEnvelope {
	if errEnv := checkSkillReadAuth(auth, tenantRef, corr); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermCmdrStudioVersionRead) {
		return NewPermissionDeniedError(PermCmdrStudioVersionRead, corr)
	}
	return nil
}

func checkSkillVersionManageAuth(auth AuthContext, tenantRef, corr string) *ErrorEnvelope {
	if errEnv := checkSkillManageAuth(auth, tenantRef, corr); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermCmdrStudioVersionManage) {
		return NewPermissionDeniedError(PermCmdrStudioVersionManage, corr)
	}
	return nil
}

func parseSkillVersionRef(ref string) (skillID, version string, ok bool) {
	return parseToolVersionRef(ref)
}

func snapshotSkillDependencyRefs(sk *SkillDefinition) []string {
	if sk == nil {
		return nil
	}
	out := make([]string, 0, len(sk.ToolDependencies)+len(sk.SkillDependencies))
	for _, td := range sk.ToolDependencies {
		req := "optional"
		if td.Required {
			req = "required"
		}
		out = append(out, fmt.Sprintf("tool:%s@%s(%s)", strings.TrimSpace(td.ToolID), strings.TrimSpace(td.PinnedVersion), req))
	}
	for _, sd := range sk.SkillDependencies {
		req := "optional"
		if sd.Required {
			req = "required"
		}
		out = append(out, fmt.Sprintf("skill:%s@%s(%s)", strings.TrimSpace(sd.SkillID), strings.TrimSpace(sd.PinnedVersion), req))
	}
	sort.Strings(out)
	return out
}

func buildSkillVersionSummary(sk *SkillDefinition) SkillVersionSummary {
	sum := SkillVersionSummary{
		SkillID:                 sk.ID,
		VersionID:               sk.Version.VersionID,
		SemVer:                  sk.Version.SemVer,
		FunctionalState:         sk.FunctionalState,
		CanonicalState:          CanonicalSkillVersionState(sk.FunctionalState),
		IsImmutable:             sk.Version.IsImmutable,
		HistoricalRefResolvable: true,
		SupersededBy:            sk.SupersededBy,
		Supersedes:              sk.Supersedes,
		CreatedAt:               sk.Version.CreatedAt,
	}
	if sum.SupersededBy == "" {
		sum.SupersededBy = sk.Supersession.SupersededBy
	}
	if sum.Supersedes == "" {
		sum.Supersedes = sk.Supersession.Supersedes
	}
	if sum.CreatedAt.IsZero() {
		sum.CreatedAt = sk.CreatedAt
	}
	if sk.VersionProvenance != nil {
		sum.BreakingChangeCount = sk.VersionProvenance.BreakingChangeCount
	}
	return sum
}

func skillReproducibilityImpact(state SkillFunctionalState) string {
	switch state {
	case SkillStateAvailable:
		return "Current available pinned version; immutable contract guarantees deterministic consumer reproducibility."
	case SkillStateReviewReady:
		return "Candidate review-ready version; immutable until explicitly transitioned or superseded."
	case SkillStateDraft, SkillStatePartial:
		return "Mutable draft or partial version; not suitable for production consumer pinning until dependencies and contract are validated."
	case SkillStateDeprecated:
		return "Deprecated version remains visible and resolvable for existing pinned consumers with zero silent replacement; new consumers should evaluate the replacement link."
	case SkillStateSuperseded:
		return "Superseded historical version remains resolvable for reproducibility with zero silent upgrade; review migration notice and replacement pointer explicitly."
	case SkillStateDisabled:
		return "Disabled version cannot be newly adopted; historical pinned references remain inspectable for audit and reproducibility."
	case SkillStateRetiredReference:
		return "Retired read-only historical reference preserved permanently for audit/reproducibility; no further lifecycle mutations permitted."
	default:
		return "Unknown lifecycle state; verify pinned Skill provenance explicitly."
	}
}

func skillCompatSeverity(st SkillCompatibilityStatus) int {
	switch st {
	case SkillCompatIncompatible:
		return 5
	case SkillCompatUnknown:
		return 4
	case SkillCompatStale:
		return 3
	case SkillCompatPartial:
		return 2
	case SkillCompatCompatible:
		return 1
	default:
		return 0
	}
}

func mergeSkillCompat(a, b SkillCompatibilityStatus) SkillCompatibilityStatus {
	if skillCompatSeverity(b) > skillCompatSeverity(a) {
		return b
	}
	return a
}

func (s *SkillVersionService) lookupPinnedTool(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	if s == nil || s.toolStore == nil {
		return nil, ErrAssetNotFound
	}
	if vStore, ok := s.toolStore.(VersionedToolStore); ok {
		return vStore.GetByVersion(ctx, tenantID, toolID, version)
	}
	td, err := s.toolStore.Get(ctx, tenantID, toolID)
	if err != nil || td == nil {
		return nil, ErrAssetNotFound
	}
	if strings.TrimSpace(td.Version.SemVer) != strings.TrimSpace(version) {
		return nil, ErrAssetNotFound
	}
	return td, nil
}

func (s *SkillVersionService) resolveScopedVersion(
	ctx context.Context,
	auth AuthContext,
	tenantID, skillID, version, reqEnv, corr string,
) (*SkillDefinition, string, *ErrorEnvelope) {
	if s == nil || s.skillStore == nil {
		return nil, "", NewError(ErrorCodeInternalError, "skill version store unavailable", corr, 500, false)
	}
	skID := strings.TrimSpace(skillID)
	if validateStoreIdentifier(skID, "skill_id") != nil {
		return nil, "", NewError(ErrorCodeInvalidInput, "invalid skill_id", corr, 400, false)
	}
	var (
		sk  *SkillDefinition
		err error
	)
	ver := strings.TrimSpace(version)
	if ver != "" {
		if !isStrictPinnedSkillSemVer(ver) {
			return nil, "", NewError(ErrorCodeInvalidInput, fmt.Sprintf("version %q must be an explicit pinned semantic version (floating tags forbidden)", version), corr, 400, false)
		}
		sk, err = s.skillStore.GetByVersion(ctx, tenantID, skID, ver)
	} else {
		sk, err = s.skillStore.Get(ctx, tenantID, skID)
	}
	if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, "", NewAssetNotFoundError(skID, tenantID, corr)
	}
	if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
		return nil, "", NewAssetNotFoundError(skID, tenantID, corr)
	}
	effEnv := sk.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	return sk.Clone(), effEnv, nil
}

func (s *SkillVersionService) resolveVisibleReplacementRef(
	ctx context.Context,
	auth AuthContext,
	tenantID string,
	sk *SkillDefinition,
) (*SkillVersionReplacementRef, bool) {
	if sk == nil {
		return nil, false
	}
	var repSkillID, repVer string
	if sk.Deprecation != nil && strings.TrimSpace(sk.Deprecation.ReplacementVersion) != "" {
		repSkillID = strings.TrimSpace(sk.Deprecation.ReplacementSkillID)
		if repSkillID == "" {
			repSkillID = sk.ID
		}
		repVer = strings.TrimSpace(sk.Deprecation.ReplacementVersion)
	} else if supRef := strings.TrimSpace(sk.SupersededBy); supRef != "" {
		if idPart, vPart, ok := parseSkillVersionRef(supRef); ok {
			repSkillID = idPart
			repVer = vPart
		} else if validateStoreIdentifier(supRef, "skill_id") == nil {
			repSkillID = supRef
			if latestRep, err := s.skillStore.Get(ctx, tenantID, repSkillID); err == nil && latestRep != nil {
				repVer = latestRep.Version.SemVer
			} else {
				return nil, true // Bare-ID supersession pointer exists but target is orphaned (L2 P3-3)
			}
		}
	}
	if repSkillID == "" || repVer == "" {
		return nil, false
	}
	target, err := s.skillStore.GetByVersion(ctx, tenantID, repSkillID, repVer)
	if err != nil || target == nil || !EnvironmentVisibleToCaller(auth, target.EnvironmentID) || !dependencyEnvCompatible(sk.EnvironmentID, target.EnvironmentID) {
		return nil, true // Pointer exists but target is orphaned or outside caller scope
	}
	return &SkillVersionReplacementRef{
		SkillID:         target.ID,
		Version:         target.Version.SemVer,
		InspectPath:     fmt.Sprintf("/studio/skills/%s?version=%s", url.PathEscape(target.ID), url.QueryEscape(target.Version.SemVer)),
		NoSilentUpgrade: true,
	}, false
}

func (s *SkillVersionService) computeMetricsForSkillVersion(
	ctx context.Context,
	auth AuthContext,
	tenantID string,
	sk *SkillDefinition,
	consumers []SkillConsumerCompatibilityItem,
	orphanedReplacement bool,
) SkillVersionMetrics {
	m := SkillVersionMetrics{
		ProvenanceComplete: strings.TrimSpace(sk.Provenance.CreatedBy) != "" &&
			!sk.CreatedAt.IsZero() &&
			len(sk.AuditTrail) > 0,
	}
	if orphanedReplacement {
		m.OrphanedSupersessionCount++
	}
	for _, c := range consumers {
		switch c.Status {
		case "deprecated-pinned", "superseded-pinned", "retired-pinned":
			m.DeprecatedUsageCount++
		case "incompatible", "disabled-pinned":
			m.IncompatibleConsumersCount++
		}
	}
	// Also count any orphaned supersession links among visible versions of this Skill.
	if versions, err := s.skillStore.ListVersions(ctx, tenantID, sk.ID); err == nil {
		for _, v := range versions {
			if v == nil || !EnvironmentVisibleToCaller(auth, v.EnvironmentID) {
				continue
			}
			if v.Version.SemVer == sk.Version.SemVer {
				continue
			}
			if v.FunctionalState == SkillStateSuperseded || v.Supersession.IsSuperseded {
				if _, orphaned := s.resolveVisibleReplacementRef(ctx, auth, tenantID, v); orphaned {
					m.OrphanedSupersessionCount++
				}
			}
		}
	}
	return m
}

// -------------------------------------------------------------------------
// Class 0 — Pinned Skill Version Inspection (CAP-STD-013 §12, §15, §17, §25 Given 1)
// -------------------------------------------------------------------------

// InspectSkillVersionDetail inspects an exact pinned Skill version without performing any silent upgrade.
func (s *SkillVersionService) InspectSkillVersionDetail(
	ctx context.Context,
	auth AuthContext,
	tenantRef, environmentID, skillID, pinnedVersion, correlationID string,
) (*SkillVersionDetailView, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(correlationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := checkSkillVersionReadAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, environmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	tenantID := strings.TrimSpace(tenantRef)
	sk, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, skillID, pinnedVersion, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	rawVersions, _ := s.skillStore.ListVersions(ctx, tenantID, sk.ID)
	summaries := make([]SkillVersionSummary, 0, len(rawVersions))
	for _, v := range rawVersions {
		if v != nil && EnvironmentVisibleToCaller(auth, v.EnvironmentID) {
			summaries = append(summaries, buildSkillVersionSummary(v))
		}
	}

	repRef, orphanedRep := s.resolveVisibleReplacementRef(ctx, auth, tenantID, sk)
	migMissing := false
	if sk.Deprecation != nil {
		migMissing = sk.Deprecation.MigrationLinkMissing || (repRef == nil && strings.TrimSpace(sk.Deprecation.MigrationNotice) == "")
	} else if sk.FunctionalState == SkillStateDeprecated || sk.FunctionalState == SkillStateSuperseded {
		migMissing = repRef == nil
	}

	consumers, _, _, _ := s.evaluateConsumersForSkill(ctx, auth, tenantID, sk, nil)
	metrics := s.computeMetricsForSkillVersion(ctx, auth, tenantID, sk, consumers, orphanedRep)

	return &SkillVersionDetailView{
		Skill:                          sk.Clone(),
		PinnedVersion:                  sk.Version.SemVer,
		CanonicalState:                 CanonicalSkillVersionState(sk.FunctionalState),
		HistoricalRefResolvable:        true,
		SilentUpgradePerformed:         false,
		NoSilentUpgrade:                true,
		ReproducibilityImpact:          skillReproducibilityImpact(sk.FunctionalState),
		DeprecationNotice:              sk.Deprecation,
		DisabledNotice:                 sk.DisabledNotice,
		RetiredNotice:                  sk.RetiredNotice,
		Supersession:                   sk.Supersession,
		ReplacementRef:                 repRef,
		MigrationLinkMissing:           migMissing,
		VersionProvenance:              sk.VersionProvenance,
		AvailableVersions:              summaries,
		Metrics:                        metrics,
		IsExecutable:                   false,
		ToolInvokePermissionsInherited: false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		InspectedAt:                    s.nowUTC(),
	}, nil
}

// -------------------------------------------------------------------------
// Class 0 — Deterministic AI-Off 8-Dimension Version Comparison Matrix (§13, §25 Given 3)
// -------------------------------------------------------------------------

func safeParamDefaultLabel(p Parameter) string {
	if p.DefaultValue == nil {
		return "<none>"
	}
	if NormalizeFunctionalType(p.Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name) || containsSecretInAny(p.DefaultValue) {
		return "***"
	}
	return fmt.Sprintf("%v", p.DefaultValue)
}

func safeToolMappingSig(m SkillToolInputMapping) string {
	base := fmt.Sprintf("%s@%s.%s<-%s", strings.TrimSpace(m.ToolID), strings.TrimSpace(m.ToolVersion), strings.TrimSpace(m.TargetParameter), m.SourceKind)
	switch m.SourceKind {
	case SkillIOMappingSourceSkillInput:
		return fmt.Sprintf("%s:%s(req=%t)", base, strings.TrimSpace(m.SkillInputName), m.Required)
	case SkillIOMappingSourceSecretRef:
		refID := ""
		if m.SecretRef != nil {
			refID = strings.TrimSpace(m.SecretRef.RefID)
		}
		return fmt.Sprintf("%s:Settings:%s(***,req=%t)", base, refID, m.Required)
	case SkillIOMappingSourceEntityRef:
		refID := ""
		if m.EntityRef != nil {
			refID = strings.TrimSpace(m.EntityRef.RefID)
		}
		return fmt.Sprintf("%s:entity:%s(req=%t)", base, refID, m.Required)
	case SkillIOMappingSourceAssetRef:
		refID := ""
		if m.QueryAssetRef != nil {
			refID = strings.TrimSpace(m.QueryAssetRef.AssetID)
		}
		return fmt.Sprintf("%s:asset:%s(req=%t)", base, refID, m.Required)
	case SkillIOMappingSourceLiteral:
		if m.IsSensitive || looksLikeSensitiveParamName(m.TargetParameter) || containsSecretInAny(m.LiteralValue) {
			return fmt.Sprintf("%s:***(req=%t)", base, m.Required)
		}
		return fmt.Sprintf("%s:%v(req=%t)", base, m.LiteralValue, m.Required)
	default:
		return fmt.Sprintf("%s(req=%t)", base, m.Required)
	}
}

func (s *SkillVersionService) computeDeterministicComparison(
	fromSk, toSk *SkillDefinition,
	corr string,
	now time.Time,
) *CompareSkillVersionsResult {
	var breaking []SkillVersionDiffEntry
	var nonBreaking []SkillVersionDiffEntry
	var matrix []SkillVersionMatrixRow
	var checklist []string

	addDiff := func(cat, field string, isBreak bool, oldV, newV, note string) {
		entry := SkillVersionDiffEntry{
			Category: cat, Field: field, Breaking: isBreak,
			OldValue: oldV, NewValue: newV, ImpactNote: note,
		}
		if isBreak {
			breaking = append(breaking, entry)
		} else {
			nonBreaking = append(nonBreaking, entry)
		}
	}

	// Dimension 1: input_schema
	fromIn := make(map[string]Parameter, len(fromSk.InputSchema))
	for _, p := range fromSk.InputSchema {
		fromIn[strings.TrimSpace(p.Name)] = p
	}
	toIn := make(map[string]Parameter, len(toSk.InputSchema))
	for _, p := range toSk.InputSchema {
		toIn[strings.TrimSpace(p.Name)] = p
	}
	inBreak, inChanged := false, false
	for _, name := range sortedParamNames(fromIn) {
		fp := fromIn[name]
		tp, exists := toIn[name]
		if !exists {
			inBreak, inChanged = true, true
			addDiff("input_schema", name, true, fp.Type, "<removed>", "Removed declared Skill input breaks callers supplying it")
			continue
		}
		if NormalizeFunctionalType(fp.Type) != NormalizeFunctionalType(tp.Type) {
			inBreak, inChanged = true, true
			addDiff("input_schema", name+".type", true, fp.Type, tp.Type, "Input functional type changed")
		}
		if !fp.Required && tp.Required {
			inBreak, inChanged = true, true
			addDiff("input_schema", name+".required", true, "false", "true", "Optional Skill input tightened to required")
		} else if fp.Required && !tp.Required {
			inChanged = true
			addDiff("input_schema", name+".required", false, "true", "false", "Required Skill input relaxed to optional")
		}
		if safeParamDefaultLabel(fp) != safeParamDefaultLabel(tp) {
			inChanged = true
			addDiff("input_schema", name+".default_value", false, safeParamDefaultLabel(fp), safeParamDefaultLabel(tp), "Optional input default changed (sensitive values masked)")
		}
	}
	for _, name := range sortedParamNames(toIn) {
		if _, existed := fromIn[name]; existed {
			continue
		}
		tp := toIn[name]
		inChanged = true
		if tp.Required {
			inBreak = true
			addDiff("input_schema", name, true, "<absent>", tp.Type+" (required)", "New required Skill input breaks existing consumers")
		} else {
			addDiff("input_schema", name, false, "<absent>", tp.Type+" (optional)", "Added optional Skill input")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "input_schema",
		FromValue:  fmt.Sprintf("%d input(s)", len(fromSk.InputSchema)),
		ToValue:    fmt.Sprintf("%d input(s)", len(toSk.InputSchema)),
		Changed:    inChanged,
		Breaking:   inBreak,
		Assessment: ternaryStr(inBreak, "breaking input contract change", ternaryStr(inChanged, "compatible input evolution", "unchanged")),
	})

	// Dimension 2: output_schema
	fromOut := make(map[string]Parameter, len(fromSk.OutputSchema))
	for _, p := range fromSk.OutputSchema {
		fromOut[strings.TrimSpace(p.Name)] = p
	}
	toOut := make(map[string]Parameter, len(toSk.OutputSchema))
	for _, p := range toSk.OutputSchema {
		toOut[strings.TrimSpace(p.Name)] = p
	}
	outBreak, outChanged := false, false
	for _, name := range sortedParamNames(fromOut) {
		fp := fromOut[name]
		tp, exists := toOut[name]
		if !exists {
			outBreak, outChanged = true, true
			addDiff("output_schema", name, true, fp.Type, "<removed>", "Removed Skill output breaks consumers expecting it")
			continue
		}
		if NormalizeFunctionalType(fp.Type) != NormalizeFunctionalType(tp.Type) {
			outBreak, outChanged = true, true
			addDiff("output_schema", name+".type", true, fp.Type, tp.Type, "Output functional type changed")
		}
		if fp.Required && !tp.Required {
			outBreak, outChanged = true, true
			addDiff("output_schema", name+".required", true, "true", "false", "Guaranteed Skill output relaxed to optional")
		} else if !fp.Required && tp.Required {
			outChanged = true
			addDiff("output_schema", name+".required", false, "false", "true", "Optional Skill output promoted to required")
		}
	}
	for _, name := range sortedParamNames(toOut) {
		if _, existed := fromOut[name]; !existed {
			outChanged = true
			addDiff("output_schema", name, false, "<absent>", toOut[name].Type, "Added Skill output field")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "output_schema",
		FromValue:  fmt.Sprintf("%d output(s)", len(fromSk.OutputSchema)),
		ToValue:    fmt.Sprintf("%d output(s)", len(toSk.OutputSchema)),
		Changed:    outChanged,
		Breaking:   outBreak,
		Assessment: ternaryStr(outBreak, "breaking output contract change", ternaryStr(outChanged, "compatible output addition", "unchanged")),
	})

	// Dimension 3: tool_dependencies (tool_invoke_inherited=false; preserves multi-version pins per Tool ID, L2 P3-2)
	fromTDByID := make(map[string][]SkillToolDependencyRef, len(fromSk.ToolDependencies))
	for _, d := range fromSk.ToolDependencies {
		id := strings.TrimSpace(d.ToolID)
		fromTDByID[id] = append(fromTDByID[id], d)
	}
	toTDByID := make(map[string][]SkillToolDependencyRef, len(toSk.ToolDependencies))
	for _, d := range toSk.ToolDependencies {
		id := strings.TrimSpace(d.ToolID)
		toTDByID[id] = append(toTDByID[id], d)
	}
	tdBreak, tdChanged := false, false
	allTDIDs := make(map[string]bool, len(fromTDByID)+len(toTDByID))
	for k := range fromTDByID {
		allTDIDs[k] = true
	}
	for k := range toTDByID {
		allTDIDs[k] = true
	}
	for _, id := range sortedKeysBool(allTDIDs) {
		fList := fromTDByID[id]
		tList := toTDByID[id]
		if len(fList) <= 1 && len(tList) <= 1 {
			inF, inT := len(fList) == 1, len(tList) == 1
			switch {
			case inF && !inT:
				fd := fList[0]
				tdChanged = true
				if fd.Required {
					tdBreak = true
					addDiff("tool_dependencies", id, true, fd.PinnedVersion, "<removed>", "Removed required Tool dependency (tool-invoke-not-inherited)")
				} else {
					addDiff("tool_dependencies", id, false, fd.PinnedVersion, "<removed>", "Removed optional Tool dependency")
				}
			case !inF && inT:
				td := tList[0]
				tdChanged = true
				if td.Required {
					tdBreak = true
					addDiff("tool_dependencies", id, true, "<absent>", td.PinnedVersion, "Added new required Tool dependency; consumers require compatibility verification")
				} else {
					addDiff("tool_dependencies", id, false, "<absent>", td.PinnedVersion, "Added optional Tool dependency")
				}
			case inF && inT && (fList[0].PinnedVersion != tList[0].PinnedVersion || fList[0].Required != tList[0].Required):
				fd, td := fList[0], tList[0]
				tdChanged = true
				isB := fd.PinnedVersion != td.PinnedVersion && (fd.Required || td.Required) || (!fd.Required && td.Required)
				if isB {
					tdBreak = true
				}
				addDiff("tool_dependencies", id, isB,
					fmt.Sprintf("%s(req=%t)", fd.PinnedVersion, fd.Required),
					fmt.Sprintf("%s(req=%t)", td.PinnedVersion, td.Required),
					"Pinned Tool dependency version or requiredness changed (no silent upgrade)")
			}
			continue
		}
		// Multi-version pins for the same Tool ID: compare cleanly by id@version without overwriting.
		fMap := make(map[string]SkillToolDependencyRef, len(fList))
		tMap := make(map[string]SkillToolDependencyRef, len(tList))
		allVers := make(map[string]bool, len(fList)+len(tList))
		for _, fd := range fList {
			k := id + "@" + strings.TrimSpace(fd.PinnedVersion)
			fMap[k] = fd
			allVers[k] = true
		}
		for _, td := range tList {
			k := id + "@" + strings.TrimSpace(td.PinnedVersion)
			tMap[k] = td
			allVers[k] = true
		}
		for _, vk := range sortedKeysBool(allVers) {
			fd, inF := fMap[vk]
			td, inT := tMap[vk]
			switch {
			case inF && !inT:
				tdChanged = true
				if fd.Required {
					tdBreak = true
				}
				addDiff("tool_dependencies", vk, fd.Required, fd.PinnedVersion, "<removed>", "Removed pinned Tool version dependency (tool-invoke-not-inherited)")
			case !inF && inT:
				tdChanged = true
				if td.Required {
					tdBreak = true
				}
				addDiff("tool_dependencies", vk, td.Required, "<absent>", td.PinnedVersion, "Added pinned Tool version dependency")
			case fd.Required != td.Required:
				tdChanged = true
				isB := !fd.Required && td.Required
				if isB {
					tdBreak = true
				}
				addDiff("tool_dependencies", vk, isB, fmt.Sprintf("req=%t", fd.Required), fmt.Sprintf("req=%t", td.Required), "Pinned Tool version requiredness changed")
			}
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "tool_dependencies",
		FromValue:  fmt.Sprintf("%d tool dep(s)", len(fromSk.ToolDependencies)),
		ToValue:    fmt.Sprintf("%d tool dep(s)", len(toSk.ToolDependencies)),
		Changed:    tdChanged,
		Breaking:   tdBreak,
		Assessment: ternaryStr(tdBreak, "breaking required Tool dependency change", ternaryStr(tdChanged, "non-breaking Tool dependency adjustment", "unchanged")),
	})

	// Dimension 4: skill_dependencies (preserves multi-version pins per Skill ID, L2 P3-2)
	fromSDByID := make(map[string][]SkillDependencyRef, len(fromSk.SkillDependencies))
	for _, d := range fromSk.SkillDependencies {
		id := strings.TrimSpace(d.SkillID)
		fromSDByID[id] = append(fromSDByID[id], d)
	}
	toSDByID := make(map[string][]SkillDependencyRef, len(toSk.SkillDependencies))
	for _, d := range toSk.SkillDependencies {
		id := strings.TrimSpace(d.SkillID)
		toSDByID[id] = append(toSDByID[id], d)
	}
	sdBreak, sdChanged := false, false
	allSDIDs := make(map[string]bool, len(fromSDByID)+len(toSDByID))
	for k := range fromSDByID {
		allSDIDs[k] = true
	}
	for k := range toSDByID {
		allSDIDs[k] = true
	}
	for _, id := range sortedKeysBool(allSDIDs) {
		fList := fromSDByID[id]
		tList := toSDByID[id]
		if len(fList) <= 1 && len(tList) <= 1 {
			inF, inT := len(fList) == 1, len(tList) == 1
			switch {
			case inF && !inT:
				fd := fList[0]
				sdChanged = true
				if fd.Required {
					sdBreak = true
					addDiff("skill_dependencies", id, true, fd.PinnedVersion, "<removed>", "Removed required Skill dependency")
				} else {
					addDiff("skill_dependencies", id, false, fd.PinnedVersion, "<removed>", "Removed optional Skill dependency")
				}
			case !inF && inT:
				td := tList[0]
				sdChanged = true
				if td.Required {
					sdBreak = true
					addDiff("skill_dependencies", id, true, "<absent>", td.PinnedVersion, "Added required Skill dependency")
				} else {
					addDiff("skill_dependencies", id, false, "<absent>", td.PinnedVersion, "Added optional Skill dependency")
				}
			case inF && inT && (fList[0].PinnedVersion != tList[0].PinnedVersion || fList[0].Required != tList[0].Required):
				fd, td := fList[0], tList[0]
				sdChanged = true
				isB := fd.PinnedVersion != td.PinnedVersion && (fd.Required || td.Required) || (!fd.Required && td.Required)
				if isB {
					sdBreak = true
				}
				addDiff("skill_dependencies", id, isB,
					fmt.Sprintf("%s(req=%t)", fd.PinnedVersion, fd.Required),
					fmt.Sprintf("%s(req=%t)", td.PinnedVersion, td.Required),
					"Pinned Skill dependency version or requiredness changed")
			}
			continue
		}
		fMap := make(map[string]SkillDependencyRef, len(fList))
		tMap := make(map[string]SkillDependencyRef, len(tList))
		allVers := make(map[string]bool, len(fList)+len(tList))
		for _, fd := range fList {
			k := id + "@" + strings.TrimSpace(fd.PinnedVersion)
			fMap[k] = fd
			allVers[k] = true
		}
		for _, td := range tList {
			k := id + "@" + strings.TrimSpace(td.PinnedVersion)
			tMap[k] = td
			allVers[k] = true
		}
		for _, vk := range sortedKeysBool(allVers) {
			fd, inF := fMap[vk]
			td, inT := tMap[vk]
			switch {
			case inF && !inT:
				sdChanged = true
				if fd.Required {
					sdBreak = true
				}
				addDiff("skill_dependencies", vk, fd.Required, fd.PinnedVersion, "<removed>", "Removed pinned Skill version dependency")
			case !inF && inT:
				sdChanged = true
				if td.Required {
					sdBreak = true
				}
				addDiff("skill_dependencies", vk, td.Required, "<absent>", td.PinnedVersion, "Added pinned Skill version dependency")
			case fd.Required != td.Required:
				sdChanged = true
				isB := !fd.Required && td.Required
				if isB {
					sdBreak = true
				}
				addDiff("skill_dependencies", vk, isB, fmt.Sprintf("req=%t", fd.Required), fmt.Sprintf("req=%t", td.Required), "Pinned Skill version requiredness changed")
			}
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "skill_dependencies",
		FromValue:  fmt.Sprintf("%d skill dep(s)", len(fromSk.SkillDependencies)),
		ToValue:    fmt.Sprintf("%d skill dep(s)", len(toSk.SkillDependencies)),
		Changed:    sdChanged,
		Breaking:   sdBreak,
		Assessment: ternaryStr(sdBreak, "breaking required Skill dependency change", ternaryStr(sdChanged, "non-breaking Skill dependency adjustment", "unchanged")),
	})

	// Dimension 5: io_mappings (Tool input mappings + Consumer output mappings; secrets strictly masked)
	fromTM := make(map[string]string, len(fromSk.ToolInputMappings))
	for _, m := range fromSk.ToolInputMappings {
		k := fmt.Sprintf("tool:%s@%s.%s", strings.TrimSpace(m.ToolID), strings.TrimSpace(m.ToolVersion), strings.TrimSpace(m.TargetParameter))
		fromTM[k] = safeToolMappingSig(m)
	}
	toTM := make(map[string]string, len(toSk.ToolInputMappings))
	for _, m := range toSk.ToolInputMappings {
		k := fmt.Sprintf("tool:%s@%s.%s", strings.TrimSpace(m.ToolID), strings.TrimSpace(m.ToolVersion), strings.TrimSpace(m.TargetParameter))
		toTM[k] = safeToolMappingSig(m)
	}
	fromOM := make(map[string]string, len(fromSk.ConsumerOutputMappings))
	for _, m := range fromSk.ConsumerOutputMappings {
		k := fmt.Sprintf("out:%s->%s.%s", strings.TrimSpace(m.SkillOutputName), strings.TrimSpace(m.ConsumerProduct), strings.TrimSpace(m.ConsumerField))
		fromOM[k] = fmt.Sprintf("%s@%s.%s(type=%s,req=%t)", strings.TrimSpace(m.SourceToolID), strings.TrimSpace(m.SourceToolVersion), strings.TrimSpace(m.SourceToolOutputField), strings.TrimSpace(m.FunctionalType), m.Required)
	}
	toOM := make(map[string]string, len(toSk.ConsumerOutputMappings))
	for _, m := range toSk.ConsumerOutputMappings {
		k := fmt.Sprintf("out:%s->%s.%s", strings.TrimSpace(m.SkillOutputName), strings.TrimSpace(m.ConsumerProduct), strings.TrimSpace(m.ConsumerField))
		toOM[k] = fmt.Sprintf("%s@%s.%s(type=%s,req=%t)", strings.TrimSpace(m.SourceToolID), strings.TrimSpace(m.SourceToolVersion), strings.TrimSpace(m.SourceToolOutputField), strings.TrimSpace(m.FunctionalType), m.Required)
	}
	ioBreak, ioChanged := false, false
	allTM := make(map[string]bool)
	for k := range fromTM {
		allTM[k] = true
	}
	for k := range toTM {
		allTM[k] = true
	}
	for _, k := range sortedKeysBool(allTM) {
		if fromTM[k] != toTM[k] {
			ioChanged = true
			addDiff("io_mappings", k, false, fromTM[k], toTM[k], "Tool input mapping changed (secret values masked)")
		}
	}
	allOM := make(map[string]bool)
	for k := range fromOM {
		allOM[k] = true
	}
	for k := range toOM {
		allOM[k] = true
	}
	for _, k := range sortedKeysBool(allOM) {
		fv, inF := fromOM[k]
		tv, inT := toOM[k]
		if inF && !inT {
			ioBreak, ioChanged = true, true
			addDiff("io_mappings", k, true, fv, "<removed>", "Removed consumer output mapping breaks downstream consumers")
		} else if !inF && inT {
			ioChanged = true
			addDiff("io_mappings", k, false, "<absent>", tv, "Added consumer output mapping (AutoPromoted=false)")
		} else if fv != tv {
			ioBreak, ioChanged = true, true
			addDiff("io_mappings", k, true, fv, tv, "Modified consumer output mapping signature")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "io_mappings",
		FromValue:  fmt.Sprintf("%d tool / %d output map(s)", len(fromSk.ToolInputMappings), len(fromSk.ConsumerOutputMappings)),
		ToValue:    fmt.Sprintf("%d tool / %d output map(s)", len(toSk.ToolInputMappings), len(toSk.ConsumerOutputMappings)),
		Changed:    ioChanged,
		Breaking:   ioBreak,
		Assessment: ternaryStr(ioBreak, "breaking consumer output mapping change", ternaryStr(ioChanged, "compatible I/O mapping update", "unchanged")),
	})

	// Dimension 6: preconditions
	fromPre := make(map[string]bool, len(fromSk.Preconditions))
	for _, p := range fromSk.Preconditions {
		fromPre[strings.TrimSpace(p)] = true
	}
	toPre := make(map[string]bool, len(toSk.Preconditions))
	for _, p := range toSk.Preconditions {
		toPre[strings.TrimSpace(p)] = true
	}
	preBreak, preChanged := false, false
	for _, p := range sortedKeysBool(toPre) {
		if !fromPre[p] {
			preBreak, preChanged = true, true
			addDiff("preconditions", p, true, "<absent>", p, "Added new Skill precondition tightens adoption requirements")
		}
	}
	for _, p := range sortedKeysBool(fromPre) {
		if !toPre[p] {
			preChanged = true
			addDiff("preconditions", p, false, p, "<removed>", "Removed Skill precondition")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "preconditions",
		FromValue:  fmt.Sprintf("%d precondition(s)", len(fromSk.Preconditions)),
		ToValue:    fmt.Sprintf("%d precondition(s)", len(toSk.Preconditions)),
		Changed:    preChanged,
		Breaking:   preBreak,
		Assessment: ternaryStr(preBreak, "new precondition requires consumer verification", ternaryStr(preChanged, "precondition relaxed", "unchanged")),
	})

	// Dimension 7: constraints (permission_limits, AI fallback, explicit_limitations)
	conBreak, conChanged := false, false
	fromPerms := make(map[string]bool, len(fromSk.Constraints.PermissionLimits))
	for _, p := range fromSk.Constraints.PermissionLimits {
		fromPerms[strings.TrimSpace(p)] = true
	}
	toPerms := make(map[string]bool, len(toSk.Constraints.PermissionLimits))
	for _, p := range toSk.Constraints.PermissionLimits {
		toPerms[strings.TrimSpace(p)] = true
	}
	for _, p := range sortedKeysBool(toPerms) {
		if !fromPerms[p] {
			conBreak, conChanged = true, true
			addDiff("constraints", "permission_limits."+p, true, "<absent>", p, "Added required permission limit may block existing consumers")
		}
	}
	for _, p := range sortedKeysBool(fromPerms) {
		if !toPerms[p] {
			conChanged = true
			addDiff("constraints", "permission_limits."+p, false, p, "<removed>", "Relaxed permission limit")
		}
	}
	if fromSk.Constraints.HasNonAIFallback && !toSk.Constraints.HasNonAIFallback {
		conBreak, conChanged = true, true
		addDiff("constraints", "has_non_ai_fallback", true, "true", "false", "Removed deterministic non-AI fallback violates AI-off consumers")
	} else if fromSk.Constraints.IsAIPowered != toSk.Constraints.IsAIPowered {
		conChanged = true
		isB := toSk.Constraints.IsAIPowered && !toSk.Constraints.HasNonAIFallback
		if isB {
			conBreak = true
		}
		addDiff("constraints", "is_ai_powered", isB, fmt.Sprintf("%t", fromSk.Constraints.IsAIPowered), fmt.Sprintf("%t", toSk.Constraints.IsAIPowered), "AI-powered posture changed")
	}
	fromLim := make(map[string]bool, len(fromSk.Constraints.ExplicitLimitations))
	for _, l := range fromSk.Constraints.ExplicitLimitations {
		fromLim[strings.TrimSpace(l)] = true
	}
	for _, l := range toSk.Constraints.ExplicitLimitations {
		lt := strings.TrimSpace(l)
		if lt != "" && !fromLim[lt] {
			conChanged = true
			addDiff("constraints", "explicit_limitations", false, "<absent>", lt, "Added explicit limitation documentation")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "constraints",
		FromValue:  fmt.Sprintf("perms=%d ai=%t fallback=%t", len(fromSk.Constraints.PermissionLimits), fromSk.Constraints.IsAIPowered, fromSk.Constraints.HasNonAIFallback),
		ToValue:    fmt.Sprintf("perms=%d ai=%t fallback=%t", len(toSk.Constraints.PermissionLimits), toSk.Constraints.IsAIPowered, toSk.Constraints.HasNonAIFallback),
		Changed:    conChanged,
		Breaking:   conBreak,
		Assessment: ternaryStr(conBreak, "breaking permission or AI-fallback constraint change", ternaryStr(conChanged, "constraint metadata updated", "unchanged")),
	})

	// Dimension 8: intended_consumers
	fromCons := make(map[string]bool, len(fromSk.IntendedConsumers))
	for _, c := range fromSk.IntendedConsumers {
		fromCons[strings.ToLower(strings.TrimSpace(c))] = true
	}
	toCons := make(map[string]bool, len(toSk.IntendedConsumers))
	for _, c := range toSk.IntendedConsumers {
		toCons[strings.ToLower(strings.TrimSpace(c))] = true
	}
	consBreak, consChanged := false, false
	for _, c := range sortedKeysBool(fromCons) {
		if !toCons[c] {
			consBreak, consChanged = true, true
			addDiff("intended_consumers", c, true, c, "<removed>", "Removed declared intended consumer product")
		}
	}
	for _, c := range sortedKeysBool(toCons) {
		if !fromCons[c] {
			consChanged = true
			addDiff("intended_consumers", c, false, "<absent>", c, "Added declared intended consumer product")
		}
	}
	matrix = append(matrix, SkillVersionMatrixRow{
		Dimension:  "intended_consumers",
		FromValue:  strings.Join(sortedKeysBool(fromCons), ", "),
		ToValue:    strings.Join(sortedKeysBool(toCons), ", "),
		Changed:    consChanged,
		Breaking:   consBreak,
		Assessment: ternaryStr(consBreak, "consumer scope narrowed", ternaryStr(consChanged, "consumer scope expanded", "unchanged")),
	})

	verdict := SkillComparisonCompatible
	if len(breaking) > 0 {
		verdict = SkillComparisonBreakingIncompat
	} else if len(nonBreaking) > 0 {
		verdict = SkillComparisonConditionalMigrate
	}

	var semverWarn string
	if len(breaking) > 0 {
		fSV, fErr := parseStrictSemVer(fromSk.Version.SemVer)
		tSV, tErr := parseStrictSemVer(toSk.Version.SemVer)
		if fErr == nil && tErr == nil && tSV.major <= fSV.major {
			semverWarn = fmt.Sprintf("Breaking changes detected between %s and %s without a major SemVer increment", fromSk.Version.SemVer, toSk.Version.SemVer)
		}
	}

	if len(breaking) > 0 {
		checklist = append(checklist, fmt.Sprintf("Review %d breaking contract change(s) before migrating pinned consumers (no silent upgrade).", len(breaking)))
		if inBreak {
			checklist = append(checklist, "Update consumer Skill input bindings for added required or re-typed inputs.")
		}
		if outBreak || ioBreak {
			checklist = append(checklist, "Verify downstream consumer output field projections against removed or changed outputs.")
		}
		if tdBreak || sdBreak {
			checklist = append(checklist, "Validate pinned Tool and Skill dependency availability in the target environment (Tool invoke permissions are never inherited).")
		}
		if preBreak || conBreak {
			checklist = append(checklist, "Confirm preconditions, permission limits, and AI-off fallback parity for all affected consumers.")
		}
	} else if len(nonBreaking) > 0 {
		checklist = append(checklist, "Verify non-breaking evolution and explicitly re-pin consumers when ready (zero silent replacement).")
	} else {
		checklist = append(checklist, "No contract differences detected between compared pinned versions; existing consumer pins remain compatible.")
	}

	return &CompareSkillVersionsResult{
		SkillID:                        fromSk.ID,
		TenantID:                       fromSk.TenantID,
		EnvironmentID:                  fromSk.EnvironmentID,
		FromVersion:                    fromSk.Version.SemVer,
		ToVersion:                      toSk.Version.SemVer,
		FromState:                      CanonicalSkillVersionState(fromSk.FunctionalState),
		ToState:                        CanonicalSkillVersionState(toSk.FunctionalState),
		Verdict:                        verdict,
		HasBreakingChanges:             len(breaking) > 0,
		SemVerAlignmentWarning:         semverWarn,
		BreakingChanges:                breaking,
		NonBreakingChanges:             nonBreaking,
		MatrixRows:                     matrix,
		MigrationChecklist:             checklist,
		DeterministicMatrix:            true,
		AIRequired:                     false,
		SilentUpgradePerformed:         false,
		IsExecutable:                   false,
		ToolInvokePermissionsInherited: false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		ComparedAt:                     now,
	}
}

// CompareSkillVersions deterministically compares two exact pinned versions of a Skill with AI off (Class 0, §13, §25 Given 3).
func (s *SkillVersionService) CompareSkillVersions(
	ctx context.Context,
	auth AuthContext,
	req CompareSkillVersionsRequest,
) (*CompareSkillVersionsResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := checkSkillVersionReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if !isStrictPinnedSkillSemVer(req.FromVersion) || !isStrictPinnedSkillSemVer(req.ToVersion) {
		return nil, NewError(ErrorCodeInvalidInput, "from_version and to_version must be explicit pinned semantic versions (floating tags forbidden)", corr, 400, false)
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	fromSk, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, req.FromVersion, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	toSk, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, req.ToVersion, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	now := s.nowUTC()
	res := s.computeDeterministicComparison(fromSk, toSk, corr, now)
	if !req.SkipAudit {
		s.appendAudit(SkillVersionAuditRecord{
			EventID:             s.nextID("aud-std013"),
			Action:              "compare-skill-versions",
			TenantID:            tenantID,
			EnvironmentID:       fromSk.EnvironmentID,
			SkillID:             fromSk.ID,
			OldVersion:          fromSk.Version.SemVer,
			NewVersion:          toSk.Version.SemVer,
			ActorPrincipalID:    auth.PrincipalID,
			Reason:              "deterministic-ai-off-comparison",
			CompatibilityResult: string(res.Verdict),
			DependencySnapshot:  snapshotSkillDependencyRefs(toSk),
			CorrelationID:       corr,
			Timestamp:           now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 1 — Honest Dependency & Consumer Compatibility Assessment (§8, §15, §22, §25 Given 2)
// -------------------------------------------------------------------------

func (s *SkillVersionService) evaluateConsumersForSkill(
	ctx context.Context,
	auth AuthContext,
	tenantID string,
	sk *SkillDefinition,
	targetCmp *CompareSkillVersionsResult,
) ([]SkillConsumerCompatibilityItem, []string, []string, int) {
	var items []SkillConsumerCompatibilityItem
	var unresolved []string
	var staleRefs []string
	filtered := 0

	var allVersions []*SkillDefinition
	if s.lifecycleStore != nil {
		allVersions, _ = s.lifecycleStore.ListAllVersions(ctx, tenantID)
	} else if s.skillStore != nil {
		allVersions, _ = s.skillStore.List(ctx, tenantID)
	}

	parentCount := 0
	for _, cand := range allVersions {
		if cand == nil || (cand.ID == sk.ID && cand.Version.SemVer == sk.Version.SemVer) {
			continue
		}
		var matched *SkillDependencyRef
		for i := range cand.SkillDependencies {
			sd := cand.SkillDependencies[i]
			if strings.TrimSpace(sd.SkillID) == sk.ID && strings.TrimSpace(sd.PinnedVersion) == sk.Version.SemVer {
				cp := sd
				matched = &cp
				break
			}
		}
		if matched == nil {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, cand.EnvironmentID) {
			filtered++
			continue
		}
		parentCount++
		ref := fmt.Sprintf("skill:%s@%s", cand.ID, cand.Version.SemVer)
		status := "compatible"
		repro := true
		note := "Parent Skill pins this exact Skill version; reproducibility preserved without silent upgrade."
		switch sk.FunctionalState {
		case SkillStateDeprecated:
			status = "deprecated-pinned"
			note = "Parent Skill pins a deprecated version; pinned version preserved without silent upgrade."
		case SkillStateSuperseded:
			status = "superseded-pinned"
			note = fmt.Sprintf("Parent Skill pins a superseded version (replacement: %s); pinned version preserved without silent upgrade.", sk.SupersededBy)
			staleRefs = append(staleRefs, ref)
		case SkillStateRetiredReference:
			status = "retired-pinned"
			note = "Parent Skill pins a retired-reference version; historical reference remains resolvable read-only."
			staleRefs = append(staleRefs, ref)
		case SkillStateDisabled:
			status = "disabled-pinned"
			note = "Parent Skill pins a disabled Skill version; explicit review required (no silent substitution)."
			staleRefs = append(staleRefs, ref)
		case SkillStateDraft, SkillStatePartial:
			if matched.Required {
				status = "incompatible"
				note = fmt.Sprintf("Parent Skill requires %s@%s which is in mutable state %q.", sk.ID, sk.Version.SemVer, sk.FunctionalState)
			}
		}
		if targetCmp != nil && targetCmp.HasBreakingChanges {
			status = "incompatible"
			note = fmt.Sprintf("Migrating parent %s to %s introduces %d breaking change(s); explicit consumer update required.", ref, targetCmp.ToVersion, len(targetCmp.BreakingChanges))
		}
		items = append(items, SkillConsumerCompatibilityItem{
			ConsumerKind:             "skill",
			ConsumerRef:              ref,
			PinnedVersion:            sk.Version.SemVer,
			Status:                   status,
			ReproducibilityPreserved: repro,
			SilentUpgradeBlocked:     true,
			Note:                     note,
		})
	}

	explicitLinkCount := 0
	if s.linkStore != nil {
		if links, err := s.linkStore.ListBySkill(ctx, tenantID, sk.ID); err == nil {
			for _, l := range links {
				if l == nil || l.Status != ConsumerSkillLinkActive || l.PinnedVersion != sk.Version.SemVer {
					continue
				}
				if !EnvironmentVisibleToCaller(auth, l.EnvironmentID) {
					filtered++
					continue
				}
				explicitLinkCount++
				ref := fmt.Sprintf("%s:%s", l.ConsumerProduct, l.ConsumerObjectRef)
				status := "compatible"
				note := fmt.Sprintf("Explicit consumer link (%s) pins exact version %s (zero silent upgrade).", l.LinkID, sk.Version.SemVer)
				switch sk.FunctionalState {
				case SkillStateDeprecated:
					status = "deprecated-pinned"
					note = fmt.Sprintf("Explicit consumer link (%s) pins deprecated version %s; exact pin retained without silent upgrade.", l.LinkID, sk.Version.SemVer)
				case SkillStateSuperseded:
					status = "superseded-pinned"
					note = fmt.Sprintf("Explicit consumer link (%s) pins superseded version %s (replacement: %s); zero silent upgrade.", l.LinkID, sk.Version.SemVer, sk.SupersededBy)
					staleRefs = append(staleRefs, ref)
				case SkillStateRetiredReference:
					status = "retired-pinned"
					note = fmt.Sprintf("Explicit consumer link (%s) pins retired-reference version %s (read-only historical ref).", l.LinkID, sk.Version.SemVer)
					staleRefs = append(staleRefs, ref)
				case SkillStateDisabled:
					status = "disabled-pinned"
					note = fmt.Sprintf("Explicit consumer link (%s) pins disabled version %s; explicit review required.", l.LinkID, sk.Version.SemVer)
					staleRefs = append(staleRefs, ref)
				case SkillStateDraft, SkillStatePartial:
					status = "incompatible"
					note = fmt.Sprintf("Explicit consumer link (%s) references version %s in state %q.", l.LinkID, sk.Version.SemVer, sk.FunctionalState)
				}
				if targetCmp != nil && targetCmp.HasBreakingChanges {
					status = "incompatible"
					note = fmt.Sprintf("Migrating explicit consumer link %s (%s) to %s introduces %d breaking change(s); explicit consumer update required.", l.LinkID, ref, targetCmp.ToVersion, len(targetCmp.BreakingChanges))
				}
				items = append(items, SkillConsumerCompatibilityItem{
					ConsumerKind:             "explicit-link",
					ConsumerRef:              ref,
					PinnedVersion:            l.PinnedVersion,
					Status:                   status,
					ReproducibilityPreserved: true,
					SilentUpgradeBlocked:     true,
					Note:                     note,
				})
			}
		}
	}

	for _, dc := range sk.IntendedConsumers {
		prod := strings.TrimSpace(dc)
		if prod == "" {
			continue
		}
		status := "compatible"
		note := fmt.Sprintf("Declared consumer product %q pins exact version %s (zero silent upgrade).", prod, sk.Version.SemVer)
		switch sk.FunctionalState {
		case SkillStateDeprecated:
			status = "deprecated-pinned"
			note = fmt.Sprintf("Declared consumer %q should review deprecation notice; pinned version %s retained.", prod, sk.Version.SemVer)
		case SkillStateSuperseded:
			status = "superseded-pinned"
			note = fmt.Sprintf("Declared consumer %q references superseded version %s; no silent replacement.", prod, sk.Version.SemVer)
		case SkillStateRetiredReference:
			status = "retired-pinned"
			note = fmt.Sprintf("Declared consumer %q references retired-reference version %s (read-only historical ref).", prod, sk.Version.SemVer)
		case SkillStateDisabled:
			status = "disabled-pinned"
			note = fmt.Sprintf("Declared consumer %q cannot adopt disabled version %s.", prod, sk.Version.SemVer)
		}
		if targetCmp != nil && targetCmp.HasBreakingChanges {
			status = "incompatible"
			note = fmt.Sprintf("Candidate target version %s introduces %d breaking change(s) for %q.", targetCmp.ToVersion, len(targetCmp.BreakingChanges), prod)
		}
		items = append(items, SkillConsumerCompatibilityItem{
			ConsumerKind:             "declared",
			ConsumerRef:              prod,
			PinnedVersion:            sk.Version.SemVer,
			Status:                   status,
			ReproducibilityPreserved: true,
			SilentUpgradeBlocked:     true,
			Note:                     note,
		})
	}
	if parentCount == 0 && explicitLinkCount == 0 && len(sk.IntendedConsumers) == 0 {
		unresolved = append(unresolved, "no-declared-or-live-consumers")
	}
	sort.Strings(staleRefs)
	return items, unresolved, staleRefs, filtered
}

func (s *SkillVersionService) evaluateSkillDependenciesForCompatibility(
	ctx context.Context,
	auth AuthContext,
	sk *SkillDefinition,
	tenantID, effEnv, corr string,
	now time.Time,
) ([]SkillDependencyCompatibilityItem, []string, SkillCompatibilityStatus, bool) {
	var depItems []SkillDependencyCompatibilityItem
	var unresolved []string
	overall := SkillCompatCompatible
	hasStale := false

	seenDep := make(map[string]bool)
	addUnresolved := func(ref string) {
		if !seenDep["unres:"+ref] {
			seenDep["unres:"+ref] = true
			unresolved = append(unresolved, ref)
		}
	}

	// Self AI-off fallback parity check (REQ-PROD-016).
	if sk.Constraints.IsAIPowered && (!sk.Constraints.HasNonAIFallback || strings.TrimSpace(sk.Constraints.NonAIFallbackDescription) == "") {
		overall = mergeSkillCompat(overall, SkillCompatIncompatible)
		depItems = append(depItems, SkillDependencyCompatibilityItem{
			Kind:                "skill",
			RefID:               sk.ID,
			PinnedVersion:       sk.Version.SemVer,
			Optional:            false,
			Depth:               0,
			Status:              SkillCompatIncompatible,
			LifecycleState:      string(sk.FunctionalState),
			ToolInvokeInherited: false,
			Substituted:         false,
			Reason:              "AI-powered Skill lacks documented deterministic non-AI fallback (REQ-PROD-016)",
		})
	}

	rootKey := sk.ID + "@" + sk.Version.SemVer
	inStack := map[string]bool{rootKey: true}
	visited := map[string]int{rootKey: 2}
	nodesVisited := 0

	var walk func(cur *SkillDefinition, depth int, parentRequired bool)
	walk = func(cur *SkillDefinition, depth int, parentRequired bool) {
		if depth > maxSkillDepGraphDepth || nodesVisited >= maxSkillDepGraphNodes {
			overall = mergeSkillCompat(overall, SkillCompatUnknown)
			addUnresolved("dependency-graph-bound-exceeded")
			return
		}
		nodesVisited++

		// 1. Evaluate pinned Tool dependencies
		for _, td := range cur.ToolDependencies {
			effReq := parentRequired && td.Required
			opt := !effReq
			tID := strings.TrimSpace(td.ToolID)
			tVer := strings.TrimSpace(td.PinnedVersion)
			key := fmt.Sprintf("tool:%s@%s", tID, tVer)
			toolDef, tErr := s.lookupPinnedTool(ctx, tenantID, tID, tVer)
			if tErr != nil || toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, toolDef.EnvironmentID) ||
				!dependencyEnvCompatible(sk.EnvironmentID, toolDef.EnvironmentID) ||
				(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
				st := SkillCompatIncompatible
				if opt {
					st = SkillCompatPartial
				}
				overall = mergeSkillCompat(overall, st)
				addUnresolved(key)
				depItems = append(depItems, SkillDependencyCompatibilityItem{
					Kind: "tool", RefID: tID, PinnedVersion: tVer, Optional: opt,
					Transitive: depth > 1, Depth: depth, Status: st,
					ToolInvokeInherited: false, Substituted: false,
					Reason: fmt.Sprintf("Pinned Tool %s@%s is missing, version-mismatched, or outside authorized environment (no silent substitution)", tID, tVer),
				})
				continue
			}

			toolStatus := SkillCompatCompatible
			toolReason := "Pinned Tool dependency resolved (tool-invoke-not-inherited)."
			switch toolDef.FunctionalState {
			case ToolStateDraft, ToolStateReviewReady, ToolStateDisabled, ToolStateRetiredReference, ToolStateSuperseded:
				toolStatus = SkillCompatIncompatible
				if opt {
					toolStatus = SkillCompatPartial
				}
				toolReason = fmt.Sprintf("Pinned Tool %s@%s is in state %q and cannot satisfy compatibility (no silent substitution)", tID, tVer, toolDef.FunctionalState)
				addUnresolved(key)
			case ToolStateDeprecated:
				toolStatus = SkillCompatPartial
				toolReason = fmt.Sprintf("Pinned Tool %s@%s is deprecated; exact version retained without silent upgrade", tID, tVer)
			}

			// Evaluate Tool runtime availability freshness if explicitly reported.
			if toolStatus == SkillCompatCompatible || toolStatus == SkillCompatPartial {
				ra := toolDef.RuntimeAvailability
				hs := strings.ToLower(strings.TrimSpace(ra.HealthStatus))
				switch {
				case hs == "unavailable":
					toolStatus = mergeSkillCompat(toolStatus, ternarySkillCompat(opt, SkillCompatPartial, SkillCompatIncompatible))
					toolReason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is unavailable", tID, tVer)
					addUnresolved("runtime:" + key)
				case hs == "degraded" || hs == "partial":
					toolStatus = mergeSkillCompat(toolStatus, SkillCompatPartial)
					toolReason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is %s", tID, tVer, hs)
				case hs == "stale" || (!ra.ExpiresAt.IsZero() && now.After(ra.ExpiresAt)):
					hasStale = true
					toolStatus = mergeSkillCompat(toolStatus, ternarySkillCompat(opt, SkillCompatPartial, SkillCompatStale))
					toolReason = fmt.Sprintf("Pinned Tool %s@%s runtime availability projection is stale/expired", tID, tVer)
					addUnresolved("runtime:" + key)
				case hs == "unknown":
					toolStatus = mergeSkillCompat(toolStatus, ternarySkillCompat(opt, SkillCompatPartial, SkillCompatUnknown))
					toolReason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is unknown", tID, tVer)
					addUnresolved("runtime:" + key)
				}
			}

			overall = mergeSkillCompat(overall, toolStatus)
			depItems = append(depItems, SkillDependencyCompatibilityItem{
				Kind: "tool", RefID: tID, PinnedVersion: tVer, Optional: opt,
				Transitive: depth > 1, Depth: depth, Status: toolStatus,
				LifecycleState: string(toolDef.FunctionalState), ToolInvokeInherited: false, Substituted: false,
				Reason: toolReason,
			})

			// Check live Platform Settings provider/integration projections referenced by this Tool.
			type providerProbe struct {
				refID              string
				kind               StudioDependencyKind
				rawKind            string
				optional           bool
				expectedSecretType string
				requiredScope      string
			}
			var probes []providerProbe
			seenProbe := make(map[string]bool)
			addProbe := func(p providerProbe) {
				pk := string(p.kind) + "|" + p.rawKind + "|" + p.refID + "|" + p.expectedSecretType + "|" + p.requiredScope
				if seenProbe[pk] {
					return
				}
				seenProbe[pk] = true
				probes = append(probes, p)
			}
			for _, pr := range toolDef.ProviderRefs {
				addProbe(providerProbe{
					refID:    strings.TrimSpace(pr.ProviderID),
					kind:     mapToolDepKindToStudioKind(pr.ProviderType),
					rawKind:  strings.TrimSpace(pr.ProviderType),
					optional: opt,
				})
			}
			for _, d := range toolDef.Dependencies {
				k := mapToolDepKindToStudioKind(d.Kind)
				if k == "" {
					continue
				}
				addProbe(providerProbe{
					refID:    strings.TrimSpace(d.RefID),
					kind:     k,
					rawKind:  strings.TrimSpace(d.Kind),
					optional: opt || d.IsOptional,
				})
			}
			if s.boundaries != nil {
				bound := s.boundaries.listBindingsForAssetVersion(tenantID, toolDef.ID, AssetKindTool, canonicalToolVersionKey(toolDef), strings.TrimSpace(toolDef.Version.VersionID), effEnv)
				for _, b := range bound {
					addProbe(providerProbe{
						refID:              strings.TrimSpace(b.RefID),
						kind:               b.Kind,
						rawKind:            string(b.Kind),
						optional:           opt,
						expectedSecretType: b.ExpectedSecretType,
						requiredScope:      b.RequiredScope,
					})
				}
			}

			for _, pr := range probes {
				if pr.refID == "" || pr.kind == "" {
					pSt := ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatUnknown)
					overall = mergeSkillCompat(overall, pSt)
					addUnresolved("provider:" + pr.refID)
					depItems = append(depItems, SkillDependencyCompatibilityItem{
						Kind: "provider", RefID: pr.refID, PinnedVersion: tVer, Optional: pr.optional,
						Transitive: depth > 1, Depth: depth, Status: pSt,
						ToolInvokeInherited: false, Substituted: false,
						Reason: "Provider/dependency reference is incomplete or unmapped; compatibility remains unknown",
					})
					continue
				}
				if s.boundaries == nil {
					pSt := ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatUnknown)
					overall = mergeSkillCompat(overall, pSt)
					addUnresolved("provider:" + pr.refID)
					depItems = append(depItems, SkillDependencyCompatibilityItem{
						Kind: "provider", RefID: pr.refID, PinnedVersion: tVer, Optional: pr.optional,
						Transitive: depth > 1, Depth: depth, Status: pSt,
						ToolInvokeInherited: false, Substituted: false,
						Reason: "Platform Settings DependencyBoundaryService unavailable; provider compatibility remains unknown",
					})
					continue
				}
				bRes, bErr := s.boundaries.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
					TenantRef:          tenantID,
					EnvironmentID:      effEnv,
					RefID:              pr.refID,
					Kind:               pr.kind,
					TargetAssetKind:    AssetKindTool,
					ExpectedSecretType: pr.expectedSecretType,
					RequiredScope:      pr.requiredScope,
					CorrelationID:      corr,
				})
				if bErr != nil || bRes == nil {
					pSt := ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatUnknown)
					overall = mergeSkillCompat(overall, pSt)
					addUnresolved("provider:" + pr.refID)
					depItems = append(depItems, SkillDependencyCompatibilityItem{
						Kind: "provider", RefID: pr.refID, PinnedVersion: tVer, Optional: pr.optional,
						Transitive: depth > 1, Depth: depth, Status: pSt,
						ToolInvokeInherited: false, Substituted: false,
						Reason: "Platform Settings provider validation unavailable or restricted; compatibility kept unknown",
					})
					continue
				}
				var pSt SkillCompatibilityStatus
				pReason := fmt.Sprintf("Settings dependency %s (%s) state=%s", pr.refID, pr.kind, bRes.State)
				switch bRes.State {
				case StudioDepStateAvailable:
					pSt = SkillCompatCompatible
				case StudioDepStateStale:
					hasStale = true
					pSt = ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatStale)
					addUnresolved("provider:" + pr.refID)
				case StudioDepStateDegraded:
					pSt = SkillCompatPartial
				case StudioDepStateIncompatible, StudioDepStateUnauthorized:
					pSt = ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatIncompatible)
					addUnresolved("provider:" + pr.refID)
				default:
					pSt = ternarySkillCompat(pr.optional, SkillCompatPartial, SkillCompatUnknown)
					addUnresolved("provider:" + pr.refID)
				}
				overall = mergeSkillCompat(overall, pSt)
				depItems = append(depItems, SkillDependencyCompatibilityItem{
					Kind: "provider", RefID: pr.refID, PinnedVersion: tVer, Optional: pr.optional,
					Transitive: depth > 1, Depth: depth, Status: pSt,
					LifecycleState: string(bRes.State), ToolInvokeInherited: false, Substituted: false,
					Reason: pReason,
				})
			}
		}

		// 2. Evaluate pinned Skill dependencies recursively with cycle detection
		for _, sd := range cur.SkillDependencies {
			effReq := parentRequired && sd.Required
			opt := !effReq
			cID := strings.TrimSpace(sd.SkillID)
			cVer := strings.TrimSpace(sd.PinnedVersion)
			depKey := cID + "@" + cVer
			refKey := "skill:" + depKey

			if inStack[depKey] {
				overall = mergeSkillCompat(overall, SkillCompatIncompatible)
				addUnresolved(refKey)
				depItems = append(depItems, SkillDependencyCompatibilityItem{
					Kind: "skill", RefID: cID, PinnedVersion: cVer, Optional: opt,
					Transitive: depth > 1, Depth: depth, Status: SkillCompatIncompatible,
					ToolInvokeInherited: false, Substituted: false,
					Reason: fmt.Sprintf("Skill dependency cycle detected at %s", depKey),
				})
				continue
			}

			child, cErr := s.skillStore.GetByVersion(ctx, tenantID, cID, cVer)
			if cErr != nil || child == nil || !EnvironmentVisibleToCaller(auth, child.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, child.EnvironmentID) ||
				!dependencyEnvCompatible(sk.EnvironmentID, child.EnvironmentID) ||
				(effEnv != "" && !dependencyEnvCompatible(effEnv, child.EnvironmentID)) {
				st := ternarySkillCompat(opt, SkillCompatPartial, SkillCompatIncompatible)
				overall = mergeSkillCompat(overall, st)
				addUnresolved(refKey)
				depItems = append(depItems, SkillDependencyCompatibilityItem{
					Kind: "skill", RefID: cID, PinnedVersion: cVer, Optional: opt,
					Transitive: depth > 1, Depth: depth, Status: st,
					ToolInvokeInherited: false, Substituted: false,
					Reason: fmt.Sprintf("Pinned Skill dependency %s is missing, version-mismatched, or outside authorized environment (no silent substitution)", depKey),
				})
				continue
			}

			cStatus := SkillCompatCompatible
			cReason := "Pinned Skill dependency resolved."
			switch child.FunctionalState {
			case SkillStateDraft, SkillStateReviewReady, SkillStatePartial, SkillStateDisabled, SkillStateRetiredReference, SkillStateSuperseded:
				cStatus = ternarySkillCompat(opt, SkillCompatPartial, SkillCompatIncompatible)
				cReason = fmt.Sprintf("Pinned Skill dependency %s is in state %q and cannot satisfy compatibility (no silent substitution)", depKey, child.FunctionalState)
				addUnresolved(refKey)
			case SkillStateDeprecated:
				cStatus = SkillCompatPartial
				cReason = fmt.Sprintf("Pinned Skill dependency %s is deprecated; pinned version retained without silent upgrade", depKey)
			}
			if child.Constraints.IsAIPowered && (!child.Constraints.HasNonAIFallback || strings.TrimSpace(child.Constraints.NonAIFallbackDescription) == "") {
				cStatus = mergeSkillCompat(cStatus, ternarySkillCompat(opt, SkillCompatPartial, SkillCompatIncompatible))
				cReason = fmt.Sprintf("Pinned AI-powered Skill dependency %s lacks deterministic non-AI fallback", depKey)
				addUnresolved(refKey)
			}
			overall = mergeSkillCompat(overall, cStatus)
			depItems = append(depItems, SkillDependencyCompatibilityItem{
				Kind: "skill", RefID: cID, PinnedVersion: cVer, Optional: opt,
				Transitive: depth > 1, Depth: depth, Status: cStatus,
				LifecycleState: string(child.FunctionalState), ToolInvokeInherited: false, Substituted: false,
				Reason: cReason,
			})

			reqStrength := 1
			if effReq {
				reqStrength = 2
			}
			if visited[depKey] >= reqStrength {
				continue
			}
			visited[depKey] = reqStrength
			inStack[depKey] = true
			walk(child, depth+1, effReq)
			delete(inStack, depKey)
		}
	}

	walk(sk, 1, true)
	sort.Strings(unresolved)
	return depItems, unresolved, overall, hasStale
}

func (s *SkillVersionService) evaluateCandidateIOContract(
	ctx context.Context,
	auth AuthContext,
	sk *SkillDefinition,
	tenantID, effEnv, refPrefix string,
) ([]SkillDependencyCompatibilityItem, []string, SkillCompatibilityStatus) {
	if sk == nil || (len(sk.ToolInputMappings) == 0 && len(sk.ConsumerOutputMappings) == 0) {
		return nil, nil, SkillCompatCompatible
	}
	ioSvc := s.ioSvc
	if ioSvc == nil {
		ioSvc = NewSkillIOService(s.skillStore, s.toolStore, s.outputContracts, nil).WithClock(s.now)
	}
	_, _, issues, _, _, _, _ := ioSvc.evaluateMappingsAndOutputs(ctx, auth, sk, tenantID, effEnv, nil, nil, nil, nil, false)
	if len(issues) == 0 {
		return nil, nil, SkillCompatCompatible
	}
	var items []SkillDependencyCompatibilityItem
	var unres []string
	seen := make(map[string]bool)
	overall := SkillCompatCompatible
	for _, iss := range issues {
		if strings.ToLower(strings.TrimSpace(iss.Severity)) != "error" {
			continue
		}
		st := SkillCompatIncompatible
		if iss.Code == "secret-authority-unavailable" {
			st = SkillCompatUnknown
		}
		overall = mergeSkillCompat(overall, st)
		ref := strings.TrimSpace(iss.MappingRef)
		if ref == "" {
			ref = strings.TrimSpace(iss.Field)
		}
		if ref == "" {
			ref = iss.Code
		}
		uk := refPrefix + "io-mapping:" + ref
		if !seen[uk] {
			seen[uk] = true
			unres = append(unres, uk)
		}
		items = append(items, SkillDependencyCompatibilityItem{
			Kind:                refPrefix + "io-mapping",
			RefID:               ref,
			PinnedVersion:       sk.Version.SemVer,
			Optional:            false,
			Status:              st,
			LifecycleState:      string(iss.State),
			ToolInvokeInherited: false,
			Substituted:         false,
			Reason:              iss.Message,
		})
	}
	sort.Strings(unres)
	return items, unres, overall
}

func ternarySkillCompat(cond bool, t, f SkillCompatibilityStatus) SkillCompatibilityStatus {
	if cond {
		return t
	}
	return f
}

// AssessSkillCompatibility deterministically evaluates pinned Tool/Skill dependency compatibility,
// live Platform Settings freshness, and consumer reproducibility/migration impact (Class 1, §8, §15, §22, §25 Given 2).
func (s *SkillVersionService) AssessSkillCompatibility(
	ctx context.Context,
	auth AuthContext,
	req AssessSkillCompatibilityRequest,
) (*SkillCompatibilityAssessmentResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if errEnv := checkSkillVersionReadAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	if strings.TrimSpace(req.SkillVersion) != "" && !isStrictPinnedSkillSemVer(req.SkillVersion) {
		return nil, NewError(ErrorCodeInvalidInput, "skill_version must be an explicit pinned semantic version", corr, 400, false)
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	sk, effEnv, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, req.SkillVersion, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	now := s.nowUTC()
	var targetSk *SkillDefinition
	var targetCmp *CompareSkillVersionsResult
	targetVer := strings.TrimSpace(req.TargetVersion)
	if targetVer != "" {
		if !isStrictPinnedSkillSemVer(targetVer) {
			return nil, NewError(ErrorCodeInvalidInput, "target_version must be an explicit pinned semantic version", corr, 400, false)
		}
		resolvedTarget, _, tErr := s.resolveScopedVersion(ctx, auth, tenantID, sk.ID, targetVer, reqEnv, corr)
		if tErr != nil {
			return nil, tErr
		}
		targetSk = resolvedTarget
		targetCmp = s.computeDeterministicComparison(sk, targetSk, corr, now)
	}

	depItems, unresolvedDeps, overall, hasStale := s.evaluateSkillDependenciesForCompatibility(ctx, auth, sk, tenantID, effEnv, corr, now)
	// Codex P2-1: Validate declared I/O mappings & consumer outputs against pinned Tool & Skill contracts.
	ioItems, ioUnres, ioOverall := s.evaluateCandidateIOContract(ctx, auth, sk, tenantID, effEnv, "")
	if len(ioItems) > 0 {
		depItems = append(depItems, ioItems...)
		unresolvedDeps = append(unresolvedDeps, ioUnres...)
		overall = mergeSkillCompat(overall, ioOverall)
	}

	// Codex P2-2: Include migration target's lifecycle, dependency, and I/O compatibility (not just structural diff!).
	targetIncompatible := false
	if targetSk != nil {
		targetStateStatus := SkillCompatCompatible
		switch targetSk.FunctionalState {
		case SkillStateDisabled, SkillStateRetiredReference, SkillStateDraft, SkillStatePartial, SkillStateSuperseded:
			targetStateStatus = SkillCompatIncompatible
			targetIncompatible = true
			unresolvedDeps = append(unresolvedDeps, fmt.Sprintf("target:%s@%s(%s)", targetSk.ID, targetSk.Version.SemVer, targetSk.FunctionalState))
		case SkillStateDeprecated, SkillStateReviewReady:
			targetStateStatus = SkillCompatPartial
		}
		if targetStateStatus != SkillCompatCompatible {
			overall = mergeSkillCompat(overall, targetStateStatus)
			depItems = append(depItems, SkillDependencyCompatibilityItem{
				Kind:                "target-version",
				RefID:               targetSk.ID,
				PinnedVersion:       targetSk.Version.SemVer,
				Optional:            false,
				Status:              targetStateStatus,
				LifecycleState:      string(targetSk.FunctionalState),
				ToolInvokeInherited: false,
				Substituted:         false,
				Reason:              fmt.Sprintf("Migration target %s@%s is in lifecycle state %q", targetSk.ID, targetSk.Version.SemVer, targetSk.FunctionalState),
			})
		}
		tDeps, tUnres, tOverall, tStale := s.evaluateSkillDependenciesForCompatibility(ctx, auth, targetSk, tenantID, effEnv, corr, now)
		if tStale {
			hasStale = true
		}
		overall = mergeSkillCompat(overall, tOverall)
		if tOverall == SkillCompatIncompatible {
			targetIncompatible = true
		}
		for _, td := range tDeps {
			if td.Status != SkillCompatCompatible {
				td.Kind = "target-" + td.Kind
				depItems = append(depItems, td)
			}
		}
		for _, u := range tUnres {
			unresolvedDeps = append(unresolvedDeps, "target:"+u)
		}
		tIOItems, tIOUnres, tIOOverall := s.evaluateCandidateIOContract(ctx, auth, targetSk, tenantID, effEnv, "target-")
		if len(tIOItems) > 0 {
			depItems = append(depItems, tIOItems...)
			unresolvedDeps = append(unresolvedDeps, tIOUnres...)
			overall = mergeSkillCompat(overall, tIOOverall)
			if tIOOverall == SkillCompatIncompatible {
				targetIncompatible = true
			}
		}
	}
	sort.Strings(unresolvedDeps)

	consumerItems, unresolvedCons, staleCons, filteredCons := s.evaluateConsumersForSkill(ctx, auth, tenantID, sk, targetCmp)
	if targetIncompatible && targetSk != nil {
		for i := range consumerItems {
			if consumerItems[i].Status != "incompatible" {
				consumerItems[i].Status = "incompatible"
				consumerItems[i].Note = fmt.Sprintf("Migration target %s@%s is unavailable or incompatible (state=%s); pinned version %s preserved without silent upgrade.", targetSk.ID, targetSk.Version.SemVer, targetSk.FunctionalState, sk.Version.SemVer)
			}
		}
	}
	// Honest lifecycle & consumer compatibility aggregation (L2 P1-1: never fabricate compatible for disabled/retired or incompatible consumers).
	switch sk.FunctionalState {
	case SkillStateDisabled, SkillStateRetiredReference:
		overall = mergeSkillCompat(overall, SkillCompatIncompatible)
	case SkillStateDeprecated, SkillStateSuperseded:
		overall = mergeSkillCompat(overall, SkillCompatPartial)
	}
	for _, c := range consumerItems {
		if c.Status == "incompatible" || c.Status == "disabled-pinned" {
			overall = mergeSkillCompat(overall, SkillCompatIncompatible)
		}
	}
	if targetCmp != nil && targetCmp.HasBreakingChanges {
		overall = mergeSkillCompat(overall, SkillCompatIncompatible)
	}
	if len(unresolvedCons) > 0 {
		overall = mergeSkillCompat(overall, SkillCompatUnknown)
	}
	if len(staleCons) > 0 {
		overall = mergeSkillCompat(overall, SkillCompatPartial)
	}

	uiState := "ready"
	if hasStale || overall == SkillCompatStale {
		uiState = "stale"
	} else if overall != SkillCompatCompatible || len(unresolvedDeps) > 0 || len(unresolvedCons) > 0 || filteredCons > 0 {
		uiState = "partial"
	}

	_, orphanedRep := s.resolveVisibleReplacementRef(ctx, auth, tenantID, sk)
	metrics := s.computeMetricsForSkillVersion(ctx, auth, tenantID, sk, consumerItems, orphanedRep)

	res := &SkillCompatibilityAssessmentResult{
		AssessmentID:                   s.nextID("compat-std013"),
		SkillID:                        sk.ID,
		SkillVersion:                   sk.Version.SemVer,
		TargetVersion:                  targetVer,
		TenantID:                       sk.TenantID,
		EnvironmentID:                  effEnv,
		CanonicalState:                 CanonicalSkillVersionState(sk.FunctionalState),
		OverallCompatibility:           overall,
		UIState:                        uiState,
		ReproducibilityStatus:          skillReproducibilityImpact(sk.FunctionalState),
		DependencyResults:              depItems,
		ConsumerResults:                consumerItems,
		UnresolvedDependencies:         unresolvedDeps,
		UnresolvedConsumers:            unresolvedCons,
		StaleConsumerRefs:              staleCons,
		PermissionFilteredConsumers:    filteredCons,
		TargetComparison:               targetCmp,
		Metrics:                        metrics,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		SilentUpgradePerformed:         false,
		GrantsExecutionAuthorization:   false,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		AssessedAt:                     now,
	}
	if res.DependencyResults == nil {
		res.DependencyResults = []SkillDependencyCompatibilityItem{}
	}
	if res.ConsumerResults == nil {
		res.ConsumerResults = []SkillConsumerCompatibilityItem{}
	}

	if !req.SkipAudit {
		s.appendAudit(SkillVersionAuditRecord{
			EventID:             s.nextID("aud-std013"),
			Action:              "assess-skill-compatibility",
			TenantID:            tenantID,
			EnvironmentID:       effEnv,
			SkillID:             sk.ID,
			OldVersion:          sk.Version.SemVer,
			NewVersion:          targetVer,
			ActorPrincipalID:    auth.PrincipalID,
			Reason:              "deterministic-compatibility-assessment",
			CompatibilityResult: string(overall),
			DependencySnapshot:  snapshotSkillDependencyRefs(sk),
			CorrelationID:       corr,
			Timestamp:           now,
		})
	}
	return res, nil
}

// -------------------------------------------------------------------------
// Class 2 — Create Pinned Version & Distinct Lifecycle Transitions (§10, §14, §20, §25)
// -------------------------------------------------------------------------

// CreateSkillVersion creates a new distinct pinned SemVer Skill version from any BaseVersion,
// preserving all prior versions immutably and blocking incompatible/unknown required dependencies
// when promoting to review-ready or available (CAP-STD-013 §25 Given 2).
func (s *SkillVersionService) CreateSkillVersion(
	ctx context.Context,
	auth AuthContext,
	req CreateSkillVersionedRequest,
) (*CreateSkillVersionedResponse, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.lifecycleStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill version lifecycle store unavailable", corr, 500, false)
	}
	if errEnv := checkSkillVersionManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	newVer := strings.TrimSpace(req.NewVersion)
	if !isStrictPinnedSkillSemVer(newVer) {
		return nil, NewError(ErrorCodeInvalidInput, "new_version must be an explicit pinned semantic version (floating tags forbidden)", corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}
	changeSummary, cErr := sanitizeVersionText(req.ChangeSummary, "change_summary", corr, false)
	if cErr != nil {
		return nil, cErr
	}
	targetState := req.TargetState
	if targetState == "" {
		targetState = SkillStateAvailable
	}
	switch targetState {
	case SkillStateDraft, SkillStateReviewReady, SkillStateAvailable:
	default:
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("target_state %q is invalid for version creation; allowed: draft, review-ready, available", targetState), corr, 400, false)
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	baseSk, effEnv, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, req.BaseVersion, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if baseSk.Version.SemVer == newVer {
		return nil, NewAssetAlreadyExistsError(baseSk.ID+"@"+newVer, corr)
	}

	cand := baseSk.Clone()
	if strings.TrimSpace(req.Name) != "" {
		n, nErr := sanitizeVersionText(req.Name, "name", corr, true)
		if nErr != nil {
			return nil, nErr
		}
		cand.Name = n
	}
	if strings.TrimSpace(req.DisplayName) != "" {
		dn, dnErr := sanitizeVersionText(req.DisplayName, "display_name", corr, true)
		if dnErr != nil {
			return nil, dnErr
		}
		cand.DisplayName = dn
	}
	if strings.TrimSpace(req.Purpose) != "" {
		p, pErr := sanitizeVersionText(req.Purpose, "purpose", corr, true)
		if pErr != nil {
			return nil, pErr
		}
		cand.Purpose = p
	}
	if strings.TrimSpace(req.BehaviorSummary) != "" {
		bs, bsErr := sanitizeVersionText(req.BehaviorSummary, "behavior_summary", corr, true)
		if bsErr != nil {
			return nil, bsErr
		}
		cand.BehaviorSummary = bs
	}
	if req.IntendedConsumers != nil {
		list, lErr := normalizeSkillTextList(req.IntendedConsumers)
		if lErr != nil || len(list) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "intended_consumers must contain at least one clean consumer product", corr, 400, false)
		}
		cand.IntendedConsumers = list
	}
	if req.InputSchema != nil {
		if pIssues := validateSkillParameters("input_schema", req.InputSchema); len(pIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, pIssues[0].Message, corr, 400, false)
		}
		cand.InputSchema = cloneParameters(req.InputSchema)
	}
	if req.OutputSchema != nil {
		if pIssues := validateSkillParameters("output_schema", req.OutputSchema); len(pIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, pIssues[0].Message, corr, 400, false)
		}
		cand.OutputSchema = cloneParameters(req.OutputSchema)
	}
	if req.ToolDependencies != nil {
		tds, tdErr := normalizeSkillToolDeps(req.ToolDependencies)
		if tdErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid tool_dependencies: explicit pinned versions without secrets required", corr, 400, false)
		}
		cand.ToolDependencies = tds
	}
	if req.SkillDependencies != nil {
		sds, sdErr := normalizeSkillSkillDeps(req.SkillDependencies)
		if sdErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid skill_dependencies: explicit pinned SemVer versions without secrets required", corr, 400, false)
		}
		cand.SkillDependencies = sds
	}
	if req.Preconditions != nil {
		pres, pErr := normalizeSkillTextList(req.Preconditions)
		if pErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid preconditions", corr, 400, false)
		}
		cand.Preconditions = pres
	}
	if req.Constraints != nil {
		permLimits, pErr := normalizeSkillTextList(req.Constraints.PermissionLimits)
		if pErr != nil || len(permLimits) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "constraints.permission_limits is required", corr, 400, false)
		}
		aiLimits, aErr := normalizeSkillTextList(req.Constraints.AILimits)
		if aErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.ai_limits", corr, 400, false)
		}
		expLimits, eErr := normalizeSkillTextList(req.Constraints.ExplicitLimitations)
		if eErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.explicit_limitations", corr, 400, false)
		}
		if hasControlRune(req.Constraints.NonAIFallbackDescription) || containsPotentialSecretLiteral(req.Constraints.NonAIFallbackDescription) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid non_ai_fallback_description", corr, 400, false)
		}
		cand.Constraints = SkillConstraints{
			PermissionLimits:         permLimits,
			AILimits:                 aiLimits,
			IsAIPowered:              req.Constraints.IsAIPowered,
			HasNonAIFallback:         req.Constraints.HasNonAIFallback,
			NonAIFallbackDescription: strings.TrimSpace(req.Constraints.NonAIFallbackDescription),
			ExplicitLimitations:      expLimits,
		}
	}
	if req.Boundary != nil {
		if bIssues := validateSkillBoundary(*req.Boundary); len(bIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, bIssues[0].Message, corr, 400, false)
		}
		b := *req.Boundary
		b.ObjectKind = string(AssetKindSkill)
		cand.Boundary = b
	}
	if req.ToolInputMappings != nil {
		normTM, tmErr := validateAndNormalizeToolInputMappings(auth, tenantID, effEnv, req.ToolInputMappings, corr)
		if tmErr != nil {
			return nil, tmErr
		}
		cand.ToolInputMappings = normTM
	}
	if req.ConsumerOutputMappings != nil {
		normOM, omErr := validateAndNormalizeConsumerOutputMappings(req.ConsumerOutputMappings, corr)
		if omErr != nil {
			return nil, omErr
		}
		cand.ConsumerOutputMappings = normOM
	}

	// Enforce CAP-STD-012 sensitive-target literal & Skill-default guards before persisting candidate!
	sensitiveInputs := make(map[string]bool)
	for _, tm := range cand.ToolInputMappings {
		toolDef, _ := s.lookupPinnedTool(ctx, tenantID, tm.ToolID, tm.ToolVersion)
		if toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
			!dependencyEnvCompatible(cand.EnvironmentID, toolDef.EnvironmentID) ||
			(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
			continue
		}
		tc := projectToolInputContract(toolDef)
		for _, tp := range tc.Parameters {
			if strings.TrimSpace(tp.Name) != strings.TrimSpace(tm.TargetParameter) {
				continue
			}
			tpType := NormalizeFunctionalType(string(tp.FunctionalType))
			if tpType == FunctionalTypeSecretRef || tp.IsSensitive || tp.SecretRefPolicy != nil {
				if tm.SourceKind == SkillIOMappingSourceLiteral {
					return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("literal mapping on sensitive Tool parameter %q is forbidden; use Platform Settings secret-ref", tm.TargetParameter), corr, 400, false)
				}
				if tm.SourceKind == SkillIOMappingSourceSkillInput && strings.TrimSpace(tm.SkillInputName) != "" {
					sensitiveInputs[strings.TrimSpace(tm.SkillInputName)] = true
				}
			}
			break
		}
	}
	for _, p := range cand.InputSchema {
		pName := strings.TrimSpace(p.Name)
		isSens := sensitiveInputs[pName] || NormalizeFunctionalType(p.Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(pName)
		if p.DefaultValue != nil && !isNilLiteral(p.DefaultValue) && (isSens || containsSecretInAny(p.DefaultValue)) {
			return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("Skill input %q feeds a sensitive Tool parameter or contains raw secret default_value", pName), corr, 400, false)
		}
	}

	now := s.nowUTC()
	cand.FunctionalState = targetState
	cand.Version = VersionInfo{
		VersionID:   fmt.Sprintf("%s@%s", cand.ID, newVer),
		SemVer:      newVer,
		CreatedAt:   now,
		IsImmutable: targetState == SkillStateAvailable,
	}
	// Fresh version clears prior version's deprecation/disable/retire/supersession notices!
	cand.Supersedes = ""
	cand.SupersededBy = ""
	cand.Supersession = Supersession{}
	cand.Deprecation = nil
	cand.DisabledNotice = nil
	cand.RetiredNotice = nil

	// CAP-STD-013 §25 Given 2 + CAP-STD-012 §17: Evaluate deterministic dependency AND I/O mapping contract compatibility BEFORE persisting!
	depItems, unresolvedDeps, depOverall, hasStale := s.evaluateSkillDependenciesForCompatibility(ctx, auth, cand, tenantID, effEnv, corr, now)
	ioItems, ioUnres, ioOverall := s.evaluateCandidateIOContract(ctx, auth, cand, tenantID, effEnv, "")
	if len(ioItems) > 0 {
		depItems = append(depItems, ioItems...)
		unresolvedDeps = append(unresolvedDeps, ioUnres...)
		sort.Strings(unresolvedDeps)
		depOverall = mergeSkillCompat(depOverall, ioOverall)
	}
	compatRes := &SkillCompatibilityAssessmentResult{
		AssessmentID:                   s.nextID("compat-std013"),
		SkillID:                        cand.ID,
		SkillVersion:                   newVer,
		TenantID:                       cand.TenantID,
		EnvironmentID:                  effEnv,
		CanonicalState:                 CanonicalSkillVersionState(targetState),
		OverallCompatibility:           depOverall,
		UIState:                        ternaryStr(hasStale || depOverall == SkillCompatStale, "stale", ternaryStr(depOverall != SkillCompatCompatible, "partial", "ready")),
		ReproducibilityStatus:          skillReproducibilityImpact(targetState),
		DependencyResults:              depItems,
		ConsumerResults:                []SkillConsumerCompatibilityItem{},
		UnresolvedDependencies:         unresolvedDeps,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		SilentUpgradePerformed:         false,
		GrantsExecutionAuthorization:   false,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		AssessedAt:                     now,
	}
	if compatRes.DependencyResults == nil {
		compatRes.DependencyResults = []SkillDependencyCompatibilityItem{}
	}

	if targetState == SkillStateAvailable || targetState == SkillStateReviewReady {
		// Enforce REQ-OBJ-009 ownership & CAP-STD-010 structural contract readiness parity before promoting (L2 P1-2).
		if cand.Owner.IsUnknown || strings.TrimSpace(cand.Owner.OwnerID) == "" || strings.EqualFold(strings.TrimSpace(cand.Owner.OwnerID), "unknown") {
			return nil, NewError(ErrorCodeInvalidInput, "REQ-OBJ-009: explicit canonical Skill owner is required for review-ready or available versions", corr, 400, false)
		}
		if strings.TrimSpace(cand.Purpose) == "" || strings.TrimSpace(cand.BehaviorSummary) == "" {
			return nil, NewError(ErrorCodeInvalidInput, "purpose and behavior_summary are required for review-ready or available versions", corr, 400, false)
		}
		if len(cand.IntendedConsumers) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "intended_consumers is required for review-ready or available versions", corr, 400, false)
		}
		if len(cand.Constraints.PermissionLimits) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "constraints.permission_limits is required for review-ready or available versions", corr, 400, false)
		}
		if pIssues := validateSkillParameters("input_schema", cand.InputSchema); len(pIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, pIssues[0].Message, corr, 400, false)
		}
		if pIssues := validateSkillParameters("output_schema", cand.OutputSchema); len(pIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, pIssues[0].Message, corr, 400, false)
		}
		if bIssues := validateSkillBoundary(cand.Boundary); len(bIssues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, bIssues[0].Message, corr, 400, false)
		}
		if depOverall == SkillCompatIncompatible || depOverall == SkillCompatUnknown || depOverall == SkillCompatStale {
			errEnv := NewError(
				ErrorCodeInvalidInput,
				fmt.Sprintf("cannot create %s Skill version %s@%s: dependency compatibility is %s (unresolved=%d); no silent substitution",
					targetState, cand.ID, newVer, depOverall, len(unresolvedDeps)),
				corr,
				400,
				false,
			)
			errEnv.PartialResult = compatRes
			return nil, errEnv
		}
	}

	cmp := s.computeDeterministicComparison(baseSk, cand, corr, now)
	breakMsgs := make([]string, 0, len(cmp.BreakingChanges))
	for _, bc := range cmp.BreakingChanges {
		breakMsgs = append(breakMsgs, fmt.Sprintf("%s.%s: %s", bc.Category, bc.Field, bc.ImpactNote))
	}
	actor := sanitizeAuditActor(auth.PrincipalID)
	depSnap := snapshotSkillDependencyRefs(cand)

	cand.VersionProvenance = &SkillVersionMetadata{
		SourceVersion:        baseSk.Version.SemVer,
		CompatibilitySummary: fmt.Sprintf("comparison=%s|dependencies=%s", cmp.Verdict, depOverall),
		BreakingChangeCount:  len(cmp.BreakingChanges),
		BreakingChanges:      breakMsgs,
		DependencySnapshot:   depSnap,
		ChangeSummary:        changeSummary,
		CreatedBy:            actor,
		CreatedAt:            now,
		CorrelationID:        corr,
	}
	cand.Revision = baseSk.Revision + 1
	cand.UpdatedAt = now
	cand.Provenance.UpdatedBy = actor
	cand.Provenance.UpdatedAt = now
	cand.Provenance.ProvenanceChain = append(cand.Provenance.ProvenanceChain, fmt.Sprintf("version:%s@%s", cand.ID, newVer))
	cand.AuditTrail = append(cand.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         actor,
		Reason:        reason,
		OldMetadata:   fmt.Sprintf("base_version=%s;state=%s", baseSk.Version.SemVer, baseSk.FunctionalState),
		NewMetadata:   fmt.Sprintf("version=%s;state=%s;compat=%s;verdict=%s;deps=%s", newVer, targetState, depOverall, cmp.Verdict, encodeAuditDeps(depSnap)),
		Version:       newVer,
		TenantID:      tenantID,
		EnvironmentID: cand.EnvironmentID,
		CorrelationID: corr,
		Action:        "create-skill-version",
	})

	if err := s.lifecycleStore.RegisterVersion(ctx, cand); err != nil {
		if errors.Is(err, ErrSkillVersionExists) {
			return nil, NewAssetAlreadyExistsError(cand.ID+"@"+newVer, corr)
		}
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(SkillVersionAuditRecord{
		EventID:             s.nextID("aud-std013"),
		Action:              "create-skill-version",
		TenantID:            tenantID,
		EnvironmentID:       cand.EnvironmentID,
		SkillID:             cand.ID,
		OldVersion:          baseSk.Version.SemVer,
		NewVersion:          newVer,
		ActorPrincipalID:    actor,
		Reason:              reason,
		CompatibilityResult: string(depOverall),
		DependencySnapshot:  depSnap,
		CorrelationID:       corr,
		Timestamp:           now,
	})

	return &CreateSkillVersionedResponse{
		Skill:                          cand.Clone(),
		BaseVersion:                    baseSk.Version.SemVer,
		Comparison:                     cmp,
		Compatibility:                  compatRes,
		SilentUpgradePerformed:         false,
		IsExecutable:                   false,
		ToolInvokePermissionsInherited: false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		CreatedAt:                      now,
	}, nil
}

// DeprecateSkillVersion marks an exact pinned Skill version deprecated while keeping it visible
// and resolvable with zero silent consumer replacement (CAP-STD-013 §1, §14, §22, §25 Given 1).
func (s *SkillVersionService) DeprecateSkillVersion(
	ctx context.Context,
	auth AuthContext,
	req DeprecateSkillVersionRequest,
) (*SkillDefinition, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.lifecycleStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill version lifecycle store unavailable", corr, 500, false)
	}
	if errEnv := checkSkillVersionManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	pinnedVer := strings.TrimSpace(req.SkillVersion)
	if !isStrictPinnedSkillSemVer(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned skill_version is required to deprecate a version", corr, 400, false)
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
	current, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, pinnedVer, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}

	repSkillID := strings.TrimSpace(req.ReplacementSkillID)
	repVer := strings.TrimSpace(req.ReplacementVersion)
	if repSkillID != "" || repVer != "" {
		if repSkillID == "" {
			repSkillID = current.ID
		}
		if !isStrictPinnedSkillSemVer(repVer) {
			return nil, NewError(ErrorCodeInvalidInput, "replacement_version must be an explicit pinned semantic version", corr, 400, false)
		}
		if repSkillID == current.ID && repVer == current.Version.SemVer {
			return nil, NewCircularSupersessionError(current.ID+"@"+current.Version.SemVer, corr)
		}
		repSk, _, repErr := s.resolveScopedVersion(ctx, auth, tenantID, repSkillID, repVer, reqEnv, corr)
		if repErr != nil {
			return nil, repErr
		}
		if !dependencyEnvCompatible(current.EnvironmentID, repSk.EnvironmentID) {
			return nil, NewAssetNotFoundError(repSkillID, tenantID, corr)
		}
		if repSk.FunctionalState != SkillStateAvailable {
			return nil, NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("replacement Skill version %s@%s must be in state available, got %q", repSkillID, repVer, repSk.FunctionalState), corr, 400, false)
		}
		repVer = repSk.Version.SemVer
	}

	now := s.nowUTC()
	var targetRet *time.Time
	if req.TargetRetirementAt != nil {
		t := req.TargetRetirementAt.UTC()
		targetRet = &t
	}
	actor := sanitizeAuditActor(auth.PrincipalID)
	migMissing := repVer == "" && migNotice == ""

	updated, err := s.lifecycleStore.UpdateVersionLifecycle(ctx, tenantID, current.ID, current.Version.SemVer, func(sk *SkillDefinition) error {
		switch sk.FunctionalState {
		case SkillStateDraft, SkillStatePartial, SkillStateReviewReady:
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("Skill version in pre-available state %q cannot be deprecated", sk.FunctionalState), corr, 400, false)
		case SkillStateDeprecated, SkillStateDisabled, SkillStateSuperseded, SkillStateRetiredReference:
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("cannot deprecate Skill version already in state %q (deprecated != disabled != superseded != retired-reference)", sk.FunctionalState), corr, 400, false)
		}
		oldState := sk.FunctionalState
		sk.FunctionalState = SkillStateDeprecated
		sk.Version.IsImmutable = true
		sk.Deprecation = &SkillDeprecationNotice{
			DeprecatedAt:         now,
			DeprecatedBy:         actor,
			Reason:               reason,
			MigrationNotice:      migNotice,
			ReplacementSkillID:   repSkillID,
			ReplacementVersion:   repVer,
			TargetRetirementAt:   targetRet,
			NoSilentUpgrade:      true,
			MigrationLinkMissing: migMissing,
		}
		sk.Revision++
		sk.UpdatedAt = now
		sk.Provenance.UpdatedBy = actor
		sk.Provenance.UpdatedAt = now
		sk.AuditTrail = append(sk.AuditTrail, AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   "state=" + string(oldState),
			NewMetadata:   fmt.Sprintf("state=deprecated;replacement=%s@%s;no_silent_upgrade=true;migration_link_missing=%t;deps=%s", repSkillID, repVer, migMissing, encodeAuditDeps(snapshotSkillDependencyRefs(sk))),
			Version:       sk.Version.SemVer,
			TenantID:      tenantID,
			EnvironmentID: sk.EnvironmentID,
			CorrelationID: corr,
			Action:        "deprecate-skill-version",
		})
		return nil
	})
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(SkillVersionAuditRecord{
		EventID:            s.nextID("aud-std013"),
		Action:             "deprecate-skill-version",
		TenantID:           tenantID,
		EnvironmentID:      updated.EnvironmentID,
		SkillID:            updated.ID,
		OldVersion:         updated.Version.SemVer,
		NewVersion:         repVer,
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotSkillDependencyRefs(updated),
		CorrelationID:      corr,
		Timestamp:          now,
	})
	return updated.Clone(), nil
}

// SupersedeSkillVersion atomically marks OlderVersion superseded by NewerSkillID@NewerVersion
// (same-Skill or cross-Skill), rejecting self-supersession, transitive cycles across all versions,
// and prohibited states while keeping OlderVersion resolvable without silent upgrade (CAP-STD-013 §10, §14, §22).
func (s *SkillVersionService) SupersedeSkillVersion(
	ctx context.Context,
	auth AuthContext,
	req SupersedeSkillVersionRequest,
) (*SupersedeSkillVersionResponse, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.lifecycleStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill version lifecycle store unavailable", corr, 500, false)
	}
	if errEnv := checkSkillVersionManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	oldVer := strings.TrimSpace(req.OlderVersion)
	newVer := strings.TrimSpace(req.NewerVersion)
	if !isStrictPinnedSkillSemVer(oldVer) || !isStrictPinnedSkillSemVer(newVer) {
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
	oldRec, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, oldVer, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	newerSkillID := strings.TrimSpace(req.NewerSkillID)
	if newerSkillID == "" {
		newerSkillID = oldRec.ID
	}
	newRec, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, newerSkillID, newVer, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	if !dependencyEnvCompatible(oldRec.EnvironmentID, newRec.EnvironmentID) {
		return nil, NewAssetNotFoundError(newerSkillID, tenantID, corr)
	}
	oldRef := oldRec.ID + "@" + oldRec.Version.SemVer
	supRef := newRec.ID + "@" + newRec.Version.SemVer
	if oldRef == supRef {
		return nil, NewCircularSupersessionError(oldRef, corr)
	}

	now := s.nowUTC()
	actor := sanitizeAuditActor(auth.PrincipalID)

	updatedOld, updatedNew, err := s.lifecycleStore.RecordVersionSupersessionAtomic(
		ctx, tenantID, oldRec.ID, oldRec.Version.SemVer, newRec.ID, newRec.Version.SemVer,
		func(older, newer *SkillDefinition, allTenantVersions []*SkillDefinition) error {
			if older.FunctionalState == SkillStateDraft || older.FunctionalState == SkillStatePartial || older.FunctionalState == SkillStateReviewReady ||
				newer.FunctionalState == SkillStateDraft || newer.FunctionalState == SkillStatePartial || newer.FunctionalState == SkillStateReviewReady {
				return NewError(ErrorCodeInvalidMetadata, "draft, partial, or review-ready Skill versions cannot participate in formal supersession", corr, 400, false)
			}
			if older.FunctionalState == SkillStateSuperseded || older.Supersession.IsSuperseded {
				return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("Skill version %s is already superseded by %q and cannot be re-superseded", oldRef, older.SupersededBy), corr, 400, false)
			}
			if older.FunctionalState == SkillStateDisabled || older.FunctionalState == SkillStateRetiredReference {
				return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("cannot supersede Skill version in state %q (prohibited transition)", older.FunctionalState), corr, 400, false)
			}

			// Full transitive cycle detection across ALL tenant Skill versions (same-Skill, cross-Skill,
			// AND legacy bare-ID supersessions from SkillService.TransitionSkillState, L2 P2-6)
			// runs before rejecting superseded targets so 2-node and N-node cycles always report circular-supersession.
			latestVerBySkillID := make(map[string]string, len(allTenantVersions))
			for _, v := range allTenantVersions {
				if v == nil {
					continue
				}
				if prev, ok := latestVerBySkillID[v.ID]; !ok || shouldAdvanceLatestVersion(prev, v.Version.SemVer) {
					latestVerBySkillID[v.ID] = v.Version.SemVer
				}
			}
			nextByRef := make(map[string]string, len(allTenantVersions)+1)
			for _, v := range allTenantVersions {
				if v == nil {
					continue
				}
				vRef := v.ID + "@" + v.Version.SemVer
				sb := strings.TrimSpace(v.Supersession.SupersededBy)
				if sb == "" {
					sb = strings.TrimSpace(v.SupersededBy)
				}
				if sb != "" {
					if idPart, verPart, ok := parseSkillVersionRef(sb); ok {
						nextByRef[vRef] = idPart + "@" + verPart
					} else if lv, hasLV := latestVerBySkillID[sb]; hasLV {
						nextByRef[vRef] = sb + "@" + lv
					}
				}
			}
			nextByRef[oldRef] = supRef
			visited := map[string]bool{oldRef: true}
			cur := supRef
			for cur != "" {
				if visited[cur] {
					return NewCircularSupersessionError(cur, corr)
				}
				visited[cur] = true
				cur = nextByRef[cur]
			}

			if newer.FunctionalState == SkillStateDisabled || newer.FunctionalState == SkillStateRetiredReference || newer.FunctionalState == SkillStateSuperseded {
				return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("replacement Skill version %s cannot be in state %q", supRef, newer.FunctionalState), corr, 400, false)
			}

			oldState := older.FunctionalState
			older.FunctionalState = SkillStateSuperseded
			older.Version.IsImmutable = true
			older.SupersededBy = supRef
			older.Supersession.IsSuperseded = true
			older.Supersession.SupersededBy = supRef
			if older.Deprecation == nil {
				older.Deprecation = &SkillDeprecationNotice{
					DeprecatedAt:         now,
					DeprecatedBy:         actor,
					Reason:               reason,
					MigrationNotice:      migNotice,
					ReplacementSkillID:   newer.ID,
					ReplacementVersion:   newer.Version.SemVer,
					NoSilentUpgrade:      true,
					MigrationLinkMissing: false,
				}
			} else {
				older.Deprecation.ReplacementSkillID = newer.ID
				older.Deprecation.ReplacementVersion = newer.Version.SemVer
				if migNotice != "" {
					older.Deprecation.MigrationNotice = migNotice
				}
				older.Deprecation.NoSilentUpgrade = true
				older.Deprecation.MigrationLinkMissing = false
			}
			older.Revision++
			older.UpdatedAt = now
			older.Provenance.UpdatedBy = actor
			older.Provenance.UpdatedAt = now
			older.AuditTrail = append(older.AuditTrail, AuditRecord{
				Timestamp:       now,
				Actor:           actor,
				Reason:          reason,
				OldMetadata:     "state=" + string(oldState),
				NewMetadata:     fmt.Sprintf("state=superseded;superseded_by=%s;deps=%s", supRef, encodeAuditDeps(snapshotSkillDependencyRefs(newer))),
				Version:         older.Version.SemVer,
				TenantID:        tenantID,
				EnvironmentID:   older.EnvironmentID,
				CorrelationID:   corr,
				Action:          "supersede-skill-version",
				SupersessionRef: supRef,
			})

			prevSupersedes := newer.Supersedes
			newer.Supersedes = oldRef
			newer.Supersession.Supersedes = oldRef
			newer.Revision++
			newer.UpdatedAt = now
			newer.Provenance.UpdatedBy = actor
			newer.Provenance.UpdatedAt = now
			newer.AuditTrail = append(newer.AuditTrail, AuditRecord{
				Timestamp:       now,
				Actor:           actor,
				Reason:          reason,
				OldMetadata:     "supersedes=" + prevSupersedes,
				NewMetadata:     "supersedes=" + oldRef,
				Version:         newer.Version.SemVer,
				TenantID:        tenantID,
				EnvironmentID:   newer.EnvironmentID,
				CorrelationID:   corr,
				Action:          "supersede-skill-version-target",
				SupersessionRef: oldRef,
			})
			return nil
		},
	)
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(SkillVersionAuditRecord{
		EventID:            s.nextID("aud-std013"),
		Action:             "supersede-skill-version",
		TenantID:           tenantID,
		EnvironmentID:      updatedOld.EnvironmentID,
		SkillID:            updatedOld.ID,
		OldVersion:         updatedOld.Version.SemVer,
		NewVersion:         updatedNew.Version.SemVer,
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotSkillDependencyRefs(updatedNew),
		SupersessionRef:    supRef,
		CorrelationID:      corr,
		Timestamp:          now,
	})

	return &SupersedeSkillVersionResponse{
		OlderVersion:                   updatedOld.Clone(),
		NewerVersion:                   updatedNew.Clone(),
		HistoricalRefResolvable:        true,
		SilentUpgradePerformed:         false,
		IsExecutable:                   false,
		ToolInvokePermissionsInherited: false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corr,
		SupersededAt:                   now,
	}, nil
}

// DisableSkillVersion disables an exact pinned Skill version while keeping historical references resolvable (Class 2).
func (s *SkillVersionService) DisableSkillVersion(
	ctx context.Context,
	auth AuthContext,
	req SkillVersionLifecycleActionRequest,
) (*SkillDefinition, *ErrorEnvelope) {
	return s.applyDisableOrRetire(ctx, auth, req, SkillStateDisabled, "disable-skill-version")
}

// RetireSkillVersionReference transitions a non-draft pinned Skill version to terminal read-only retired-reference (Class 2).
func (s *SkillVersionService) RetireSkillVersionReference(
	ctx context.Context,
	auth AuthContext,
	req SkillVersionLifecycleActionRequest,
) (*SkillDefinition, *ErrorEnvelope) {
	return s.applyDisableOrRetire(ctx, auth, req, SkillStateRetiredReference, "retire-skill-version-reference")
}

func (s *SkillVersionService) applyDisableOrRetire(
	ctx context.Context,
	auth AuthContext,
	req SkillVersionLifecycleActionRequest,
	targetState SkillFunctionalState,
	action string,
) (*SkillDefinition, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorr(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.lifecycleStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill version lifecycle store unavailable", corr, 500, false)
	}
	if errEnv := checkSkillVersionManageAuth(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}
	pinnedVer := strings.TrimSpace(req.SkillVersion)
	if !isStrictPinnedSkillSemVer(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned skill_version is required", corr, 400, false)
	}
	reason, rErr := sanitizeVersionText(req.Reason, "reason", corr, true)
	if rErr != nil {
		return nil, rErr
	}

	tenantID := strings.TrimSpace(req.TenantRef)
	current, _, errEnv := s.resolveScopedVersion(ctx, auth, tenantID, req.SkillID, pinnedVer, reqEnv, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	now := s.nowUTC()
	actor := sanitizeAuditActor(auth.PrincipalID)

	updated, err := s.lifecycleStore.UpdateVersionLifecycle(ctx, tenantID, current.ID, current.Version.SemVer, func(sk *SkillDefinition) error {
		if sk.FunctionalState == SkillStateRetiredReference {
			return NewError(ErrorCodeInvalidMetadata, "retired-reference Skill version is terminal read-only and forbids further transitions", corr, 400, false)
		}
		if targetState == SkillStateDisabled && sk.FunctionalState == SkillStateDisabled {
			return NewError(ErrorCodeInvalidMetadata, "Skill version is already disabled", corr, 400, false)
		}
		if targetState == SkillStateRetiredReference && (sk.FunctionalState == SkillStateDraft || sk.FunctionalState == SkillStatePartial) {
			return NewError(ErrorCodeInvalidMetadata, fmt.Sprintf("Skill version in mutable state %q cannot transition directly to retired-reference", sk.FunctionalState), corr, 400, false)
		}
		oldState := sk.FunctionalState
		sk.FunctionalState = targetState
		if targetState == SkillStateRetiredReference || !oldState.IsMutable() {
			sk.Version.IsImmutable = true
		}
		notice := &SkillLifecycleActionNotice{
			ActionAt:                now,
			ActionBy:                actor,
			Reason:                  reason,
			HistoricalRefResolvable: true,
		}
		if targetState == SkillStateDisabled {
			sk.DisabledNotice = notice
		} else {
			sk.RetiredNotice = notice
		}
		sk.Revision++
		sk.UpdatedAt = now
		sk.Provenance.UpdatedBy = actor
		sk.Provenance.UpdatedAt = now
		sk.AuditTrail = append(sk.AuditTrail, AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   "state=" + string(oldState),
			NewMetadata:   fmt.Sprintf("state=%s;historical_ref_resolvable=true;deps=%s", targetState, encodeAuditDeps(snapshotSkillDependencyRefs(sk))),
			Version:       sk.Version.SemVer,
			TenantID:      tenantID,
			EnvironmentID: sk.EnvironmentID,
			CorrelationID: corr,
			Action:        action,
		})
		return nil
	})
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}

	s.appendAudit(SkillVersionAuditRecord{
		EventID:            s.nextID("aud-std013"),
		Action:             action,
		TenantID:           tenantID,
		EnvironmentID:      updated.EnvironmentID,
		SkillID:            updated.ID,
		OldVersion:         updated.Version.SemVer,
		ActorPrincipalID:   actor,
		Reason:             reason,
		DependencySnapshot: snapshotSkillDependencyRefs(updated),
		CorrelationID:      corr,
		Timestamp:          now,
	})
	return updated.Clone(), nil
}

// -------------------------------------------------------------------------
// Class 0 — Cold-Restart Durable + Volatile Audit Query (§20)
// -------------------------------------------------------------------------

func isPersistedSkillVersionAuditAction(action string) bool {
	switch strings.TrimSpace(action) {
	case "create-skill-version", "deprecate-skill-version", "supersede-skill-version", "disable-skill-version", "retire-skill-version-reference":
		return true
	default:
		return false
	}
}

func encodeAuditDeps(deps []string) string {
	if len(deps) == 0 {
		return "none"
	}
	return strings.Join(deps, "|")
}

func decodeAuditDeps(raw string) ([]string, bool) {
	tr := strings.TrimSpace(raw)
	if tr == "" {
		return nil, false
	}
	if tr == "none" {
		return []string{}, true
	}
	parts := strings.Split(tr, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if pt := strings.TrimSpace(p); pt != "" {
			out = append(out, pt)
		}
	}
	return out, true
}

func extractAuditKV(meta, key string) string {
	for _, seg := range strings.FieldsFunc(meta, func(r rune) bool { return r == ';' || r == ',' }) {
		seg = strings.TrimSpace(seg)
		if strings.HasPrefix(seg, key+"=") {
			return strings.TrimSpace(strings.TrimPrefix(seg, key+"="))
		}
	}
	return ""
}

func hydratePersistedSkillVersionAudit(sk *SkillDefinition, ae AuditRecord) SkillVersionAuditRecord {
	depSnap, hasRecordedDeps := decodeAuditDeps(extractAuditKV(ae.NewMetadata, "deps"))
	if !hasRecordedDeps {
		depSnap = snapshotSkillDependencyRefs(sk)
	}
	rec := SkillVersionAuditRecord{
		EventID:            fmt.Sprintf("persisted-%s-%s-%d", sk.ID, ae.Action, ae.Timestamp.UnixNano()),
		Action:             ae.Action,
		TenantID:           sk.TenantID,
		EnvironmentID:      sk.EnvironmentID,
		SkillID:            sk.ID,
		OldVersion:         ae.Version,
		ActorPrincipalID:   ae.Actor,
		Reason:             ae.Reason,
		DependencySnapshot: depSnap,
		SupersessionRef:    ae.SupersessionRef,
		CorrelationID:      ae.CorrelationID,
		Timestamp:          ae.Timestamp,
	}
	switch ae.Action {
	case "create-skill-version":
		if bv := extractAuditKV(ae.OldMetadata, "base_version"); bv != "" {
			rec.OldVersion = bv
		} else if lv := extractAuditKV(ae.OldMetadata, "version"); lv != "" {
			rec.OldVersion = lv
		}
		rec.NewVersion = ae.Version
		if nv := extractAuditKV(ae.NewMetadata, "version"); nv != "" {
			rec.NewVersion = nv
		}
		if compat := extractAuditKV(ae.NewMetadata, "compat"); compat != "" {
			rec.CompatibilityResult = compat
		}
	case "deprecate-skill-version":
		rec.OldVersion = ae.Version
		if rep := extractAuditKV(ae.NewMetadata, "replacement"); rep != "" {
			if _, verPart, ok := parseSkillVersionRef(rep); ok {
				rec.NewVersion = verPart
			}
		}
	case "supersede-skill-version":
		rec.OldVersion = ae.Version
		supRef := strings.TrimSpace(ae.SupersessionRef)
		if supRef == "" {
			supRef = extractAuditKV(ae.NewMetadata, "superseded_by")
		}
		rec.SupersessionRef = supRef
		if _, verPart, ok := parseSkillVersionRef(supRef); ok {
			rec.NewVersion = verPart
		}
	}
	return rec
}

// ListVersionAudit returns tenant- and environment-scoped CAP-STD-013 audit records, merging durable
// SkillDefinition.AuditTrail entries across cold restarts with the bounded in-memory audit ring.
func (s *SkillVersionService) ListVersionAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, skillID string,
) ([]SkillVersionAuditRecord, *ErrorEnvelope) {
	corr := GenerateCorrelationID()
	if s == nil {
		return nil, NewError(ErrorCodeInternalError, "skill version service unavailable", corr, 500, false)
	}
	if errEnv := checkSkillVersionReadAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	skFilter := strings.TrimSpace(skillID)
	if skFilter != "" && validateStoreIdentifier(skFilter, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corr, 400, false)
	}

	out := make([]SkillVersionAuditRecord, 0)
	seen := make(map[string]bool)
	dedupKey := func(rec SkillVersionAuditRecord) string {
		return fmt.Sprintf("%s|%s|%s|%s|%s|%d", rec.Action, rec.SkillID, rec.OldVersion, rec.NewVersion, rec.CorrelationID, rec.Timestamp.UnixNano())
	}

	s.mu.RLock()
	for _, rec := range s.audits {
		if rec.TenantID != tenantID {
			continue
		}
		if skFilter != "" && rec.SkillID != skFilter {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		k := dedupKey(rec)
		seen[k] = true
		cp := rec
		cp.DependencySnapshot = cloneStrings(rec.DependencySnapshot)
		out = append(out, cp)
	}
	s.mu.RUnlock()

	if s.skillStore != nil {
		var versions []*SkillDefinition
		if skFilter != "" {
			versions, _ = s.skillStore.ListVersions(ctx, tenantID, skFilter)
		} else if s.lifecycleStore != nil {
			versions, _ = s.lifecycleStore.ListAllVersions(ctx, tenantID)
		} else {
			versions, _ = s.skillStore.List(ctx, tenantID)
		}
		for _, sk := range versions {
			if sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
				continue
			}
			for _, ae := range sk.AuditTrail {
				if !isPersistedSkillVersionAuditAction(ae.Action) {
					continue
				}
				rec := hydratePersistedSkillVersionAudit(sk, ae)
				k := dedupKey(rec)
				if seen[k] {
					continue
				}
				seen[k] = true
				out = append(out, rec)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].Timestamp.Equal(out[j].Timestamp) {
			return out[i].Timestamp.Before(out[j].Timestamp)
		}
		return out[i].EventID < out[j].EventID
	})
	return out, nil
}
