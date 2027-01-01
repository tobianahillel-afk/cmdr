package studiocatalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// -------------------------------------------------------------------------
// CAP-STD-024: Subworkflow Composition and Reusable Workflow References
// Canonical specification:
//   cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-024-subworkflow-composition-and-reusable-workflow-references.md
// Requirements: REQ-PROD-006, REQ-PROD-016, REQ-PROD-019, REQ-OBJ-009, REQ-SEC-001, REQ-AI-002
// Open decisions: none (0 OPEN-*)
// -------------------------------------------------------------------------

// SubworkflowReferenceState represents all 6 canonical CAP-STD-024 §14 functional states.
type SubworkflowReferenceState string

const (
	SubworkflowStateUnresolved          SubworkflowReferenceState = "unresolved"
	SubworkflowStateCompatible          SubworkflowReferenceState = "compatible"
	SubworkflowStateIncompatible        SubworkflowReferenceState = "incompatible"
	SubworkflowStateRecursionInvalid    SubworkflowReferenceState = "recursion-invalid"
	SubworkflowStateDeprecatedReference SubworkflowReferenceState = "deprecated-reference"
	SubworkflowStateValidForReview      SubworkflowReferenceState = "valid-for-review"
)

// IsValid reports whether s is one of the 6 canonical CAP-STD-024 §14 states.
func (s SubworkflowReferenceState) IsValid() bool {
	switch s {
	case SubworkflowStateUnresolved,
		SubworkflowStateCompatible,
		SubworkflowStateIncompatible,
		SubworkflowStateRecursionInvalid,
		SubworkflowStateDeprecatedReference,
		SubworkflowStateValidForReview:
		return true
	default:
		return false
	}
}

// VersionConstraintMode distinguishes exact pinned SemVer references from explicit SemVer constraints.
// Both modes ALWAYS retain an explicit PinnedVersion for reproducibility with zero silent upgrades.
type VersionConstraintMode string

const (
	VersionConstraintModeExact      VersionConstraintMode = "exact"
	VersionConstraintModeConstraint VersionConstraintMode = "constraint"
)

// IsValid reports whether m is a supported VersionConstraintMode.
func (m VersionConstraintMode) IsValid() bool {
	return m == VersionConstraintModeExact || m == VersionConstraintModeConstraint
}

// SubworkflowSourceKind identifies the parent data source feeding a Subworkflow input mapping.
type SubworkflowSourceKind string

const (
	SubworkflowSourceWorkflowInput SubworkflowSourceKind = "workflow-input"
	SubworkflowSourceStepOutput    SubworkflowSourceKind = "step-output"
	SubworkflowSourceVariable      SubworkflowSourceKind = "variable"
	SubworkflowSourceSecretRef     SubworkflowSourceKind = "secret-ref"
	SubworkflowSourceEntityRef     SubworkflowSourceKind = "entity-ref"
)

// IsValid reports whether k is a supported parent input mapping source kind.
func (k SubworkflowSourceKind) IsValid() bool {
	switch k {
	case SubworkflowSourceWorkflowInput,
		SubworkflowSourceStepOutput,
		SubworkflowSourceVariable,
		SubworkflowSourceSecretRef,
		SubworkflowSourceEntityRef:
		return true
	default:
		return false
	}
}

// FailurePropagationMode defines explicit functional failure propagation semantics from a subworkflow.
type FailurePropagationMode string

const (
	FailurePropagationPropagate           FailurePropagationMode = "propagate"
	FailurePropagationMapExplicit         FailurePropagationMode = "map-explicit"
	FailurePropagationContainWithFallback FailurePropagationMode = "contain-with-fallback"
)

// IsValid reports whether m is a supported FailurePropagationMode.
func (m FailurePropagationMode) IsValid() bool {
	switch m {
	case FailurePropagationPropagate,
		FailurePropagationMapExplicit,
		FailurePropagationContainWithFallback:
		return true
	default:
		return false
	}
}

// SubworkflowParamSpec describes a functional input or output parameter on a Workflow version contract.
// Physical JSON Schema/serializer formats are explicitly excluded (CAP-STD-024 §4).
type SubworkflowParamSpec struct {
	Name               string         `json:"name"`
	FunctionalType     FunctionalType `json:"functional_type"`
	Required           bool           `json:"required,omitempty"`
	Sensitive          bool           `json:"sensitive,omitempty"`
	HasExplicitDefault bool           `json:"has_explicit_default,omitempty"`
	Description        string         `json:"description,omitempty"`
}

// WorkflowIOContractRecord stores a Workflow version's functional I/O and failure-mode contract
// plus version deprecation/supersession status without mutating WorkflowGraphStore schemas.
type WorkflowIOContractRecord struct {
	TenantID            string                 `json:"tenant_id"`
	EnvironmentID       string                 `json:"environment_id,omitempty"`
	WorkflowID          string                 `json:"workflow_id"`
	BaseVersion         string                 `json:"base_version"`
	Inputs              []SubworkflowParamSpec `json:"inputs,omitempty"`
	Outputs             []SubworkflowParamSpec `json:"outputs,omitempty"`
	FailureModes        []string               `json:"failure_modes,omitempty"`
	LifecycleState      LifecycleState         `json:"lifecycle_state"`
	DeprecationReason   string                 `json:"deprecation_reason,omitempty"`
	SupersededByVersion string                 `json:"superseded_by_version,omitempty"`
	Revision            uint64                 `json:"revision"`
	CreatedBy           string                 `json:"created_by"`
	CreatedAt           time.Time              `json:"created_at"`
	UpdatedBy           string                 `json:"updated_by"`
	UpdatedAt           time.Time              `json:"updated_at"`
}

// Clone returns a deep copy of WorkflowIOContractRecord.
func (c *WorkflowIOContractRecord) Clone() *WorkflowIOContractRecord {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Inputs != nil {
		cp.Inputs = append([]SubworkflowParamSpec(nil), c.Inputs...)
	}
	if c.Outputs != nil {
		cp.Outputs = append([]SubworkflowParamSpec(nil), c.Outputs...)
	}
	if c.FailureModes != nil {
		cp.FailureModes = append([]string(nil), c.FailureModes...)
	}
	return &cp
}

// SubworkflowInputMapping binds a parent Workflow data source to a referenced Subworkflow input.
type SubworkflowInputMapping struct {
	ParentSourceKind       SubworkflowSourceKind `json:"parent_source_kind"`
	ParentSourceRef        string                `json:"parent_source_ref"`
	ParentFunctionalType   FunctionalType        `json:"parent_functional_type"`
	TargetSubworkflowInput string                `json:"target_subworkflow_input"`
	Required               bool                  `json:"required,omitempty"`
	Sensitive              bool                  `json:"sensitive,omitempty"`
	SecretRefID            string                `json:"secret_ref_id,omitempty"`
	Description            string                `json:"description,omitempty"`
}

// SubworkflowReturnMapping binds a referenced Subworkflow output back to a parent Workflow target.
type SubworkflowReturnMapping struct {
	SubworkflowOutputName      string         `json:"subworkflow_output_name"`
	SubworkflowFunctionalType  FunctionalType `json:"subworkflow_functional_type"`
	ParentTargetRef            string         `json:"parent_target_ref"`
	ParentTargetFunctionalType FunctionalType `json:"parent_target_functional_type"`
	Required                   bool           `json:"required,omitempty"`
	Sensitive                  bool           `json:"sensitive,omitempty"`
	Description                string         `json:"description,omitempty"`
}

// SubworkflowFailureMapping maps a specific subworkflow failure mode to parent handling semantics.
type SubworkflowFailureMapping struct {
	SubworkflowFailureMode string `json:"subworkflow_failure_mode"`
	ParentOutcomeCode      string `json:"parent_outcome_code"`
	PropagateToParent      bool   `json:"propagate_to_parent"`
	FallbackStepNodeID     string `json:"fallback_step_node_id,omitempty"`
	Note                   string `json:"note,omitempty"`
}

// SubworkflowFailurePropagation defines how failures from the referenced subworkflow propagate to parent.
type SubworkflowFailurePropagation struct {
	Mode                    FailurePropagationMode      `json:"mode"`
	DefaultPropagate        bool                        `json:"default_propagate"`
	PropagatePartialFailure bool                        `json:"propagate_partial_failure,omitempty"`
	FailureMappings         []SubworkflowFailureMapping `json:"failure_mappings,omitempty"`
	EscalationNote          string                      `json:"escalation_note,omitempty"`
}

// Clone returns a deep copy of SubworkflowFailurePropagation.
func (fp SubworkflowFailurePropagation) Clone() SubworkflowFailurePropagation {
	cp := fp
	if fp.FailureMappings != nil {
		cp.FailureMappings = append([]SubworkflowFailureMapping(nil), fp.FailureMappings...)
	}
	return cp
}

// SubworkflowReference is owned by the parent Workflow configuration only (CAP-STD-024 §19).
// It references a versioned Workflow without copying or mutating it, without silently upgrading
// pinned versions, and without inheriting execution permissions.
type SubworkflowReference struct {
	ReferenceID                    string                        `json:"reference_id"`
	TenantID                       string                        `json:"tenant_id"`
	EnvironmentID                  string                        `json:"environment_id,omitempty"`
	ParentWorkflowID               string                        `json:"parent_workflow_id"`
	ParentBaseVersion              string                        `json:"parent_base_version"`
	StepNodeID                     string                        `json:"step_node_id,omitempty"`
	ReferencedWorkflowID           string                        `json:"referenced_workflow_id"`
	ConstraintMode                 VersionConstraintMode         `json:"constraint_mode"`
	PinnedVersion                  string                        `json:"pinned_version"`
	VersionConstraint              string                        `json:"version_constraint,omitempty"`
	ReferencedOwnerProduct         string                        `json:"referenced_owner_product"`
	InputMappings                  []SubworkflowInputMapping     `json:"input_mappings,omitempty"`
	ReturnMappings                 []SubworkflowReturnMapping    `json:"return_mappings,omitempty"`
	FailurePropagation             SubworkflowFailurePropagation `json:"failure_propagation"`
	AcknowledgeDeprecated          bool                          `json:"acknowledge_deprecated,omitempty"`
	MarkedForReview                bool                          `json:"marked_for_review,omitempty"`
	Reason                         string                        `json:"reason,omitempty"`
	ReturnOrigin                   string                        `json:"return_origin,omitempty"`
	Revision                       uint64                        `json:"revision"`
	ReferenceHash                  string                        `json:"reference_hash"`
	CreatedBy                      string                        `json:"created_by"`
	CreatedAt                      time.Time                     `json:"created_at"`
	UpdatedBy                      string                        `json:"updated_by"`
	UpdatedAt                      time.Time                     `json:"updated_at"`
	CorrelationID                  string                        `json:"correlation_id,omitempty"`
	ReferenceOnly                  bool                          `json:"reference_only"`
	CopyPerformed                  bool                          `json:"copy_performed"`
	SilentUpgradePerformed         bool                          `json:"silent_upgrade_performed"`
	NoSilentUpgrade                bool                          `json:"no_silent_upgrade"`
	VersionSubstituted             bool                          `json:"version_substituted"`
	ExecutionPermissionsInherited  bool                          `json:"execution_permissions_inherited"`
	ToolInvokePermissionsInherited bool                          `json:"tool_invoke_permissions_inherited"`
	RuntimeExecutionPerformed      bool                          `json:"runtime_execution_performed"`
	IsExecutable                   bool                          `json:"is_executable"`
	DeploymentDeferredSTD4         bool                          `json:"deployment_deferred_std4"`
}

// MarshalJSON locks permanent CAP-STD-024 structural invariants.
func (r SubworkflowReference) MarshalJSON() ([]byte, error) {
	type alias SubworkflowReference
	safe := alias(r)
	if strings.TrimSpace(safe.ReferencedOwnerProduct) == "" {
		safe.ReferencedOwnerProduct = "CMDR Studio"
	}
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.NoSilentUpgrade = true
	safe.VersionSubstituted = false
	safe.ExecutionPermissionsInherited = false
	safe.ToolInvokePermissionsInherited = false
	safe.RuntimeExecutionPerformed = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// Clone returns a deep copy of SubworkflowReference.
func (r *SubworkflowReference) Clone() *SubworkflowReference {
	if r == nil {
		return nil
	}
	cp := *r
	if r.InputMappings != nil {
		cp.InputMappings = append([]SubworkflowInputMapping(nil), r.InputMappings...)
	}
	if r.ReturnMappings != nil {
		cp.ReturnMappings = append([]SubworkflowReturnMapping(nil), r.ReturnMappings...)
	}
	cp.FailurePropagation = r.FailurePropagation.Clone()
	if strings.TrimSpace(cp.ReferencedOwnerProduct) == "" {
		cp.ReferencedOwnerProduct = "CMDR Studio"
	}
	cp.ReferenceOnly = true
	cp.CopyPerformed = false
	cp.SilentUpgradePerformed = false
	cp.NoSilentUpgrade = true
	cp.VersionSubstituted = false
	cp.ExecutionPermissionsInherited = false
	cp.ToolInvokePermissionsInherited = false
	cp.RuntimeExecutionPerformed = false
	cp.IsExecutable = false
	cp.DeploymentDeferredSTD4 = true
	return &cp
}

// SubworkflowRecursionCycle captures one exact direct or transitive subworkflow recursion cycle.
type SubworkflowRecursionCycle struct {
	CycleID               string   `json:"cycle_id"`
	CycleKind             string   `json:"cycle_kind"`
	WorkflowVersionChain  []string `json:"workflow_version_chain"`
	OffendingReferenceIDs []string `json:"offending_reference_ids,omitempty"`
	OffendingNodeIDs      []string `json:"offending_node_ids,omitempty"`
}

// SubworkflowRecursionReport summarizes deterministic transitive recursion analysis across
// WorkflowGraphStore and SubworkflowRefStore.
type SubworkflowRecursionReport struct {
	HasCycle                bool                        `json:"has_cycle"`
	CycleKind               string                      `json:"cycle_kind"`
	Cycles                  []SubworkflowRecursionCycle `json:"cycles,omitempty"`
	MaxDepthObserved        int                         `json:"max_depth_observed"`
	DepthLimit              int                         `json:"depth_limit"`
	TransitiveUnresolvedRef []string                    `json:"transitive_unresolved_refs,omitempty"`
	TraversalTruncated      bool                        `json:"traversal_truncated,omitempty"`
}

// SubworkflowContractDiff captures one deterministic difference between the pinned subworkflow
// version and a newer/superseding version (CAP-STD-024 §25 Given 2 visibility without auto-upgrade).
type SubworkflowContractDiff struct {
	Dimension string `json:"dimension"`
	Field     string `json:"field"`
	Kind      string `json:"kind"`
	Breaking  bool   `json:"breaking"`
	Summary   string `json:"summary"`
}

// SubworkflowUpdateDrift surfaces referenced subworkflow version changes while preserving
// exact pinned reference reproducibility (CAP-STD-024 §25 Given 2).
type SubworkflowUpdateDrift struct {
	PinnedVersion            string                    `json:"pinned_version"`
	PinnedLifecycleState     string                    `json:"pinned_lifecycle_state,omitempty"`
	ReproducibilityPreserved bool                      `json:"reproducibility_preserved"`
	NewerVersionAvailable    bool                      `json:"newer_version_available"`
	LatestAvailableVersion   string                    `json:"latest_available_version,omitempty"`
	LatestSatisfyingVersion  string                    `json:"latest_satisfying_version,omitempty"`
	DeprecatedReference      bool                      `json:"deprecated_reference"`
	DeprecationReason        string                    `json:"deprecation_reason,omitempty"`
	SupersededByVersion      string                    `json:"superseded_by_version,omitempty"`
	BreakingDriftDetected    bool                      `json:"breaking_drift_detected"`
	CompatibilityDelta       []SubworkflowContractDiff `json:"compatibility_delta,omitempty"`
	ReplacementOwnerRoute    string                    `json:"replacement_owner_route,omitempty"`
	SilentUpgradePerformed   bool                      `json:"silent_upgrade_performed"`
	NoSilentUpgrade          bool                      `json:"no_silent_upgrade"`
}

// MarshalJSON locks permanent anti-silent-upgrade invariants on drift reports.
func (d SubworkflowUpdateDrift) MarshalJSON() ([]byte, error) {
	type alias SubworkflowUpdateDrift
	safe := alias(d)
	safe.SilentUpgradePerformed = false
	safe.NoSilentUpgrade = true
	return json.Marshal(safe)
}

// SubworkflowCompatibilityAssessment is the deterministic output consumed by CAP-STD-030.
type SubworkflowCompatibilityAssessment struct {
	AssessmentID                   string                     `json:"assessment_id"`
	ReferenceID                    string                     `json:"reference_id,omitempty"`
	TenantID                       string                     `json:"tenant_id"`
	EnvironmentID                  string                     `json:"environment_id,omitempty"`
	ParentWorkflowID               string                     `json:"parent_workflow_id"`
	ParentBaseVersion              string                     `json:"parent_base_version"`
	StepNodeID                     string                     `json:"step_node_id,omitempty"`
	ReferencedWorkflowID           string                     `json:"referenced_workflow_id"`
	PinnedVersion                  string                     `json:"pinned_version"`
	ConstraintMode                 VersionConstraintMode      `json:"constraint_mode"`
	VersionConstraint              string                     `json:"version_constraint,omitempty"`
	State                          SubworkflowReferenceState  `json:"state"`
	UIState                        string                     `json:"ui_state"`
	Compatible                     bool                       `json:"compatible"`
	ReadinessBlocked               bool                       `json:"readiness_blocked"`
	ValidForReview                 bool                       `json:"valid_for_review"`
	BlockReasons                   []string                   `json:"block_reasons,omitempty"`
	Warnings                       []string                   `json:"warnings,omitempty"`
	RestrictedRead                 bool                       `json:"restricted_read,omitempty"`
	Masked                         bool                       `json:"masked,omitempty"`
	ConstraintSatisfied            bool                       `json:"constraint_satisfied"`
	ParentContractRegistered       bool                       `json:"parent_contract_registered"`
	TargetContractRegistered       bool                       `json:"target_contract_registered"`
	InputFindings                  []ValidationIssue          `json:"input_findings,omitempty"`
	ReturnFindings                 []ValidationIssue          `json:"return_findings,omitempty"`
	FailureFindings                []ValidationIssue          `json:"failure_findings,omitempty"`
	RecursionReport                SubworkflowRecursionReport `json:"recursion_report"`
	UpdateDrift                    SubworkflowUpdateDrift     `json:"update_drift"`
	ReferencedGraphState           WorkflowGraphState         `json:"referenced_graph_state,omitempty"`
	ReferencedOwnerDisplay         string                     `json:"referenced_owner_display,omitempty"`
	ReferencedOwnerRoute           string                     `json:"referenced_owner_route,omitempty"`
	ValidationDurationMs           int64                      `json:"validation_duration_ms"`
	CorrelationID                  string                     `json:"correlation_id"`
	AssessedAt                     time.Time                  `json:"assessed_at"`
	ReferenceOnly                  bool                       `json:"reference_only"`
	CopyPerformed                  bool                       `json:"copy_performed"`
	SilentUpgradePerformed         bool                       `json:"silent_upgrade_performed"`
	NoSilentUpgrade                bool                       `json:"no_silent_upgrade"`
	VersionSubstituted             bool                       `json:"version_substituted"`
	ExecutionPermissionsInherited  bool                       `json:"execution_permissions_inherited"`
	ToolInvokePermissionsInherited bool                       `json:"tool_invoke_permissions_inherited"`
	RuntimeExecutionPerformed      bool                       `json:"runtime_execution_performed"`
	IsExecutable                   bool                       `json:"is_executable"`
	DeploymentDeferredSTD4         bool                       `json:"deployment_deferred_std4"`
	DeterministicEvaluated         bool                       `json:"deterministic_evaluated"`
	AIRequired                     bool                       `json:"ai_required"`
	AIUsed                         bool                       `json:"ai_used"`
	CorePathFunctionalWithAIOff    bool                       `json:"core_path_functional_with_ai_off"`
}

// MarshalJSON locks permanent CAP-STD-024 assessment invariants.
func (a SubworkflowCompatibilityAssessment) MarshalJSON() ([]byte, error) {
	type alias SubworkflowCompatibilityAssessment
	safe := alias(a)
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.NoSilentUpgrade = true
	safe.VersionSubstituted = false
	safe.ExecutionPermissionsInherited = false
	safe.ToolInvokePermissionsInherited = false
	safe.RuntimeExecutionPerformed = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	return json.Marshal(safe)
}

// SubworkflowAuditEvent records CAP-STD-024 §20 provenance and audit events (scrubbed).
type SubworkflowAuditEvent struct {
	EventID              string                    `json:"event_id"`
	Action               string                    `json:"action"`
	TenantID             string                    `json:"tenant_id"`
	EnvironmentID        string                    `json:"environment_id,omitempty"`
	ReferenceID          string                    `json:"reference_id,omitempty"`
	ParentWorkflowID     string                    `json:"parent_workflow_id"`
	ParentBaseVersion    string                    `json:"parent_base_version"`
	ReferencedWorkflowID string                    `json:"referenced_workflow_id,omitempty"`
	PinnedVersion        string                    `json:"pinned_version,omitempty"`
	ConstraintMode       VersionConstraintMode     `json:"constraint_mode,omitempty"`
	VersionConstraint    string                    `json:"version_constraint,omitempty"`
	StepNodeID           string                    `json:"step_node_id,omitempty"`
	MappingRefs          []string                  `json:"mapping_refs,omitempty"`
	CompatibilityState   SubworkflowReferenceState `json:"compatibility_state,omitempty"`
	RecursionHasCycle    bool                      `json:"recursion_has_cycle,omitempty"`
	DriftDetected        bool                      `json:"drift_detected,omitempty"`
	ActorPrincipalID     string                    `json:"actor_principal_id"`
	Reason               string                    `json:"reason,omitempty"`
	ReturnOrigin         string                    `json:"return_origin,omitempty"`
	CorrelationID        string                    `json:"correlation_id"`
	Timestamp            time.Time                 `json:"timestamp"`
}

// SubworkflowMetrics tracks CAP-STD-024 §23 metrics partitioned by (tenant_id, environment_id).
type SubworkflowMetrics struct {
	SubworkflowReuseCount       int     `json:"subworkflow_reuse_count"`
	ActiveReferenceCount        int     `json:"active_reference_count"`
	IncompatibleRefCount        int     `json:"incompatible_ref_count"`
	DeprecatedRefCount          int     `json:"deprecated_ref_count"`
	RecursionCandidateCount     int     `json:"recursion_candidate_count"`
	SilentCopyViolationCount    int     `json:"silent_copy_violation_count"`
	ExactVersionPinnedCount     int     `json:"exact_version_pinned_count"`
	ExactVersionProvenanceRatio float64 `json:"exact_version_provenance_ratio"`
	TotalValidations            int     `json:"total_validations"`
	MutationCount               int     `json:"mutation_count"`
	ProvenanceCompleteCount     int     `json:"provenance_complete_count"`
	ProvenanceCompletenessRatio float64 `json:"provenance_completeness_ratio"`
}

// SubworkflowCandidate represents one reusable Workflow version returned during AI-off manual Library selection.
type SubworkflowCandidate struct {
	WorkflowID             string                    `json:"workflow_id"`
	DisplayName            string                    `json:"display_name"`
	BaseVersion            string                    `json:"base_version"`
	GraphState             WorkflowGraphState        `json:"graph_state"`
	LifecycleState         LifecycleState            `json:"lifecycle_state"`
	OwnerDisplay           string                    `json:"owner_display"`
	OwnerRoute             string                    `json:"owner_route"`
	ContractRegistered     bool                      `json:"contract_registered"`
	InputCount             int                       `json:"input_count"`
	OutputCount            int                       `json:"output_count"`
	FailureModes           []string                  `json:"failure_modes,omitempty"`
	PreliminaryState       SubworkflowReferenceState `json:"preliminary_state"`
	RecursionBlocked       bool                      `json:"recursion_blocked"`
	Deprecated             bool                      `json:"deprecated"`
	ConstraintSatisfied    bool                      `json:"constraint_satisfied"`
	ReproducibilityNote    string                    `json:"reproducibility_note"`
	CopyPerformed          bool                      `json:"copy_performed"`
	SilentUpgradePerformed bool                      `json:"silent_upgrade_performed"`
}

// Request & Result DTOs

type InspectSubworkflowReferenceRequest struct {
	TenantRef     string `json:"tenant_ref,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	ReferenceID   string `json:"reference_id"`
	ReturnOrigin  string `json:"return_origin,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"skip_audit,omitempty"`
}

type SubworkflowInspectResult struct {
	Reference                     *SubworkflowReference              `json:"reference"`
	Assessment                    SubworkflowCompatibilityAssessment `json:"assessment"`
	AuditTrail                    []SubworkflowAuditEvent            `json:"audit_trail,omitempty"`
	Metrics                       SubworkflowMetrics                 `json:"metrics"`
	ReturnOrigin                  string                             `json:"return_origin,omitempty"`
	ReferenceOnly                 bool                               `json:"reference_only"`
	CopyPerformed                 bool                               `json:"copy_performed"`
	SilentUpgradePerformed        bool                               `json:"silent_upgrade_performed"`
	ExecutionPermissionsInherited bool                               `json:"execution_permissions_inherited"`
	RuntimeExecutionPerformed     bool                               `json:"runtime_execution_performed"`
	IsExecutable                  bool                               `json:"is_executable"`
	AIRequired                    bool                               `json:"ai_required"`
	CorePathFunctionalWithAIOff   bool                               `json:"core_path_functional_with_ai_off"`
}

func (r SubworkflowInspectResult) MarshalJSON() ([]byte, error) {
	type alias SubworkflowInspectResult
	safe := alias(r)
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.ExecutionPermissionsInherited = false
	safe.RuntimeExecutionPerformed = false
	safe.IsExecutable = false
	safe.AIRequired = false
	safe.CorePathFunctionalWithAIOff = true
	return json.Marshal(safe)
}

type ListSubworkflowReferencesRequest struct {
	TenantRef         string `json:"tenant_ref,omitempty"`
	EnvironmentID     string `json:"environment_id,omitempty"`
	ParentWorkflowID  string `json:"parent_workflow_id"`
	ParentBaseVersion string `json:"parent_base_version,omitempty"`
	ReturnOrigin      string `json:"return_origin,omitempty"`
	CorrelationID     string `json:"correlation_id,omitempty"`
	SkipAudit         bool   `json:"skip_audit,omitempty"`
}

type SubworkflowListResult struct {
	ParentWorkflowID              string                               `json:"parent_workflow_id"`
	ParentBaseVersion             string                               `json:"parent_base_version"`
	Contract                      *WorkflowIOContractRecord            `json:"contract,omitempty"`
	References                    []*SubworkflowReference              `json:"references"`
	Assessments                   []SubworkflowCompatibilityAssessment `json:"assessments"`
	InboundConsumers              []*SubworkflowReference              `json:"inbound_consumers"`
	PermissionFilteredConsumers   int                                  `json:"permission_filtered_consumers,omitempty"`
	Metrics                       SubworkflowMetrics                   `json:"metrics"`
	AuditTrail                    []SubworkflowAuditEvent              `json:"audit_trail,omitempty"`
	UIState                       string                               `json:"ui_state"`
	ReferenceOnly                 bool                                 `json:"reference_only"`
	CopyPerformed                 bool                                 `json:"copy_performed"`
	SilentUpgradePerformed        bool                                 `json:"silent_upgrade_performed"`
	ExecutionPermissionsInherited bool                                 `json:"execution_permissions_inherited"`
	IsExecutable                  bool                                 `json:"is_executable"`
}

func (r SubworkflowListResult) MarshalJSON() ([]byte, error) {
	type alias SubworkflowListResult
	safe := alias(r)
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.ExecutionPermissionsInherited = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

type SelectReusableSubworkflowsRequest struct {
	TenantRef         string `json:"tenant_ref,omitempty"`
	EnvironmentID     string `json:"environment_id,omitempty"`
	ParentWorkflowID  string `json:"parent_workflow_id"`
	ParentBaseVersion string `json:"parent_base_version,omitempty"`
	Query             string `json:"query,omitempty"`
	VersionConstraint string `json:"version_constraint,omitempty"`
	IncludeDeprecated bool   `json:"include_deprecated,omitempty"`
	AIEnabled         bool   `json:"ai_enabled,omitempty"`
	ReturnOrigin      string `json:"return_origin,omitempty"`
	CorrelationID     string `json:"correlation_id,omitempty"`
}

type SubworkflowCandidatesResult struct {
	ParentWorkflowID              string                 `json:"parent_workflow_id"`
	ParentBaseVersion             string                 `json:"parent_base_version"`
	Candidates                    []SubworkflowCandidate `json:"candidates"`
	TotalVisible                  int                    `json:"total_visible"`
	UIState                       string                 `json:"ui_state"`
	CorrelationID                 string                 `json:"correlation_id"`
	ReferenceOnly                 bool                   `json:"reference_only"`
	CopyPerformed                 bool                   `json:"copy_performed"`
	SilentUpgradePerformed        bool                   `json:"silent_upgrade_performed"`
	ExecutionPermissionsInherited bool                   `json:"execution_permissions_inherited"`
	DeterministicEvaluated        bool                   `json:"deterministic_evaluated"`
	AIRequired                    bool                   `json:"ai_required"`
	AIUsed                        bool                   `json:"ai_used"`
	CorePathFunctionalWithAIOff   bool                   `json:"core_path_functional_with_ai_off"`
	IsExecutable                  bool                   `json:"is_executable"`
}

func (r SubworkflowCandidatesResult) MarshalJSON() ([]byte, error) {
	type alias SubworkflowCandidatesResult
	safe := alias(r)
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.ExecutionPermissionsInherited = false
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	safe.IsExecutable = false
	return json.Marshal(safe)
}

type ValidateSubworkflowReferenceRequest struct {
	TenantRef             string                         `json:"tenant_ref,omitempty"`
	EnvironmentID         string                         `json:"environment_id,omitempty"`
	ReferenceID           string                         `json:"reference_id,omitempty"`
	ParentWorkflowID      string                         `json:"parent_workflow_id,omitempty"`
	ParentBaseVersion     string                         `json:"parent_base_version,omitempty"`
	StepNodeID            string                         `json:"step_node_id,omitempty"`
	ReferencedWorkflowID  string                         `json:"referenced_workflow_id,omitempty"`
	ConstraintMode        VersionConstraintMode          `json:"constraint_mode,omitempty"`
	PinnedVersion         string                         `json:"pinned_version,omitempty"`
	VersionConstraint     string                         `json:"version_constraint,omitempty"`
	InputMappings         []SubworkflowInputMapping      `json:"input_mappings,omitempty"`
	ReturnMappings        []SubworkflowReturnMapping     `json:"return_mappings,omitempty"`
	FailurePropagation    *SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
	AcknowledgeDeprecated bool                           `json:"acknowledge_deprecated,omitempty"`
	MarkedForReview       bool                           `json:"marked_for_review,omitempty"`
	AIEnabled             bool                           `json:"ai_enabled,omitempty"`
	ReturnOrigin          string                         `json:"return_origin,omitempty"`
	CorrelationID         string                         `json:"correlation_id,omitempty"`
}

type AddSubworkflowReferenceRequest struct {
	TenantRef             string                        `json:"tenant_ref,omitempty"`
	EnvironmentID         string                        `json:"environment_id,omitempty"`
	ReferenceID           string                        `json:"reference_id,omitempty"`
	ParentWorkflowID      string                        `json:"parent_workflow_id"`
	ParentBaseVersion     string                        `json:"parent_base_version,omitempty"`
	StepNodeID            string                        `json:"step_node_id,omitempty"`
	ReferencedWorkflowID  string                        `json:"referenced_workflow_id"`
	ConstraintMode        VersionConstraintMode         `json:"constraint_mode,omitempty"`
	PinnedVersion         string                        `json:"pinned_version"`
	VersionConstraint     string                        `json:"version_constraint,omitempty"`
	InputMappings         []SubworkflowInputMapping     `json:"input_mappings,omitempty"`
	ReturnMappings        []SubworkflowReturnMapping    `json:"return_mappings,omitempty"`
	FailurePropagation    SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
	AcknowledgeDeprecated bool                          `json:"acknowledge_deprecated,omitempty"`
	MarkedForReview       bool                          `json:"marked_for_review,omitempty"`
	CopySubworkflow       bool                          `json:"copy_subworkflow,omitempty"`
	AutoUpgrade           bool                          `json:"auto_upgrade,omitempty"`
	Reason                string                        `json:"reason"`
	ReturnOrigin          string                        `json:"return_origin,omitempty"`
	CorrelationID         string                        `json:"correlation_id,omitempty"`
}

type UpdateSubworkflowReferenceRequest struct {
	TenantRef               string                         `json:"tenant_ref,omitempty"`
	EnvironmentID           string                         `json:"environment_id,omitempty"`
	ReferenceID             string                         `json:"reference_id"`
	ExpectedRevision        uint64                         `json:"expected_revision"`
	StepNodeID              *string                        `json:"step_node_id,omitempty"`
	ReferencedWorkflowID    string                         `json:"referenced_workflow_id,omitempty"`
	ConstraintMode          VersionConstraintMode          `json:"constraint_mode,omitempty"`
	PinnedVersion           string                         `json:"pinned_version,omitempty"`
	VersionConstraint       *string                        `json:"version_constraint,omitempty"`
	InputMappings           []SubworkflowInputMapping      `json:"input_mappings,omitempty"`
	ClearInputMappings      bool                           `json:"clear_input_mappings,omitempty"`
	ReturnMappings          []SubworkflowReturnMapping     `json:"return_mappings,omitempty"`
	ClearReturnMappings     bool                           `json:"clear_return_mappings,omitempty"`
	FailurePropagation      *SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
	FailureMode             FailurePropagationMode         `json:"failure_mode,omitempty"`
	DefaultPropagate        *bool                          `json:"default_propagate,omitempty"`
	PropagatePartialFailure *bool                          `json:"propagate_partial_failure,omitempty"`
	EscalationNote          *string                        `json:"escalation_note,omitempty"`
	FailureMappings         []SubworkflowFailureMapping    `json:"failure_mappings,omitempty"`
	ClearFailureMappings    bool                           `json:"clear_failure_mappings,omitempty"`
	AcknowledgeDeprecated   *bool                          `json:"acknowledge_deprecated,omitempty"`
	MarkedForReview         *bool                          `json:"marked_for_review,omitempty"`
	CopySubworkflow         bool                           `json:"copy_subworkflow,omitempty"`
	AutoUpgrade             bool                           `json:"auto_upgrade,omitempty"`
	Reason                  string                         `json:"reason"`
	ReturnOrigin            string                         `json:"return_origin,omitempty"`
	CorrelationID           string                         `json:"correlation_id,omitempty"`
}

type RemoveSubworkflowReferenceRequest struct {
	TenantRef        string `json:"tenant_ref,omitempty"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	ReferenceID      string `json:"reference_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Reason           string `json:"reason"`
	ReturnOrigin     string `json:"return_origin,omitempty"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

type SubworkflowMutationResult struct {
	Reference                     *SubworkflowReference               `json:"reference,omitempty"`
	Assessment                    *SubworkflowCompatibilityAssessment `json:"assessment,omitempty"`
	AuditEvent                    SubworkflowAuditEvent               `json:"audit_event"`
	RemovedReferenceID            string                              `json:"removed_reference_id,omitempty"`
	ReferencedWorkflowMutated     bool                                `json:"referenced_workflow_mutated"`
	CopyPerformed                 bool                                `json:"copy_performed"`
	SilentUpgradePerformed        bool                                `json:"silent_upgrade_performed"`
	ExecutionPermissionsInherited bool                                `json:"execution_permissions_inherited"`
	RuntimeExecutionPerformed     bool                                `json:"runtime_execution_performed"`
	IsExecutable                  bool                                `json:"is_executable"`
}

func (r SubworkflowMutationResult) MarshalJSON() ([]byte, error) {
	type alias SubworkflowMutationResult
	safe := alias(r)
	safe.ReferencedWorkflowMutated = false
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.ExecutionPermissionsInherited = false
	safe.RuntimeExecutionPerformed = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

type RegisterWorkflowIOContractRequest struct {
	TenantRef        string                 `json:"tenant_ref,omitempty"`
	EnvironmentID    string                 `json:"environment_id,omitempty"`
	WorkflowID       string                 `json:"workflow_id"`
	BaseVersion      string                 `json:"base_version,omitempty"`
	ExpectedRevision uint64                 `json:"expected_revision,omitempty"`
	Inputs           []SubworkflowParamSpec `json:"inputs,omitempty"`
	Outputs          []SubworkflowParamSpec `json:"outputs,omitempty"`
	FailureModes     []string               `json:"failure_modes,omitempty"`
	Reason           string                 `json:"reason"`
	ReturnOrigin     string                 `json:"return_origin,omitempty"`
	CorrelationID    string                 `json:"correlation_id,omitempty"`
}

type DeprecateWorkflowIOContractRequest struct {
	TenantRef           string `json:"tenant_ref,omitempty"`
	EnvironmentID       string `json:"environment_id,omitempty"`
	WorkflowID          string `json:"workflow_id"`
	BaseVersion         string `json:"base_version"`
	ExpectedRevision    uint64 `json:"expected_revision,omitempty"`
	SupersededByVersion string `json:"superseded_by_version,omitempty"`
	DeprecationReason   string `json:"deprecation_reason"`
	ReturnOrigin        string `json:"return_origin,omitempty"`
	CorrelationID       string `json:"correlation_id,omitempty"`
}

type WorkflowIOContractResult struct {
	Contract                 *WorkflowIOContractRecord `json:"contract"`
	ImpactedParentReferences int                       `json:"impacted_parent_references"`
	SilentUpgradesPerformed  int                       `json:"silent_upgrades_performed"`
	AuditEvent               SubworkflowAuditEvent     `json:"audit_event"`
	IsExecutable             bool                      `json:"is_executable"`
}

func (r WorkflowIOContractResult) MarshalJSON() ([]byte, error) {
	type alias WorkflowIOContractResult
	safe := alias(r)
	safe.SilentUpgradesPerformed = 0
	safe.IsExecutable = false
	return json.Marshal(safe)
}

type OpenSubworkflowOwnerRequest struct {
	TenantRef     string `json:"tenant_ref,omitempty"`
	EnvironmentID string `json:"environment_id,omitempty"`
	ReferenceID   string `json:"reference_id"`
	ReturnOrigin  string `json:"return_origin,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

type OpenSubworkflowOwnerResult struct {
	ReferenceID                   string                  `json:"reference_id"`
	ParentWorkflowID              string                  `json:"parent_workflow_id"`
	ParentBaseVersion             string                  `json:"parent_base_version"`
	ReferencedWorkflowID          string                  `json:"referenced_workflow_id"`
	PinnedVersion                 string                  `json:"pinned_version"`
	OwnerProduct                  string                  `json:"owner_product"`
	OwnerSurfaceRoute             string                  `json:"owner_surface_route"`
	ReturnOrigin                  string                  `json:"return_origin"`
	ContextEnvelope               *contextenvelope.Result `json:"context_envelope,omitempty"`
	ReferenceOnly                 bool                    `json:"reference_only"`
	CopyPerformed                 bool                    `json:"copy_performed"`
	SilentUpgradePerformed        bool                    `json:"silent_upgrade_performed"`
	ExecutionPermissionsInherited bool                    `json:"execution_permissions_inherited"`
	RuntimeExecutionPerformed     bool                    `json:"runtime_execution_performed"`
	IsExecutable                  bool                    `json:"is_executable"`
}

func (r OpenSubworkflowOwnerResult) MarshalJSON() ([]byte, error) {
	type alias OpenSubworkflowOwnerResult
	safe := alias(r)
	safe.ReferenceOnly = true
	safe.CopyPerformed = false
	safe.SilentUpgradePerformed = false
	safe.ExecutionPermissionsInherited = false
	safe.RuntimeExecutionPerformed = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// -------------------------------------------------------------------------
// SemVer Constraint Evaluation (Zero wildcards, strict SemVer 2.0.0)
// -------------------------------------------------------------------------

type semverComparator struct {
	op  string
	ver parsedSemVer
}

func parseSubworkflowVersionConstraint(raw string) ([]semverComparator, error) {
	if hasControlRune(raw) || containsPotentialSecretLiteral(raw) || looksLikeRawSecret(raw) {
		return nil, errors.New("version_constraint contains forbidden control characters or secret material")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 128 {
		return nil, errors.New("version_constraint must be non-empty and <= 128 chars")
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(trimmed, "*") || strings.Contains(lower, "latest") || strings.Contains(lower, "any") || strings.Contains(trimmed, "x") || strings.Contains(trimmed, "X") {
		return nil, errors.New("version_constraint forbids wildcards (*, x, latest, any)")
	}
	norm := strings.ReplaceAll(trimmed, ",", " ")
	tokens := strings.Fields(norm)
	if len(tokens) == 0 || len(tokens) > 8 {
		return nil, errors.New("version_constraint must contain 1..8 comparator tokens")
	}
	out := make([]semverComparator, 0, len(tokens)*2)
	for _, tok := range tokens {
		switch {
		case strings.HasPrefix(tok, ">="):
			v, err := parseStrictSemVer(tok[2:])
			if err != nil {
				return nil, fmt.Errorf("invalid >= comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: ">=", ver: v})
		case strings.HasPrefix(tok, "<="):
			v, err := parseStrictSemVer(tok[2:])
			if err != nil {
				return nil, fmt.Errorf("invalid <= comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: "<=", ver: v})
		case strings.HasPrefix(tok, ">"):
			v, err := parseStrictSemVer(tok[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid > comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: ">", ver: v})
		case strings.HasPrefix(tok, "<"):
			v, err := parseStrictSemVer(tok[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid < comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: "<", ver: v})
		case strings.HasPrefix(tok, "="):
			v, err := parseStrictSemVer(tok[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid = comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: "=", ver: v})
		case strings.HasPrefix(tok, "^"):
			v, err := parseStrictSemVer(tok[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid ^ comparator %q: %w", tok, err)
			}
			upper := parsedSemVer{major: v.major + 1, minor: 0, patch: 0}
			if v.major == 0 {
				if v.minor > 0 {
					upper = parsedSemVer{major: 0, minor: v.minor + 1, patch: 0}
				} else {
					upper = parsedSemVer{major: 0, minor: 0, patch: v.patch + 1}
				}
			}
			out = append(out, semverComparator{op: ">=", ver: v}, semverComparator{op: "<", ver: upper})
		case strings.HasPrefix(tok, "~"):
			v, err := parseStrictSemVer(tok[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid ~ comparator %q: %w", tok, err)
			}
			upper := parsedSemVer{major: v.major, minor: v.minor + 1, patch: 0}
			out = append(out, semverComparator{op: ">=", ver: v}, semverComparator{op: "<", ver: upper})
		default:
			v, err := parseStrictSemVer(tok)
			if err != nil {
				return nil, fmt.Errorf("invalid SemVer comparator %q: %w", tok, err)
			}
			out = append(out, semverComparator{op: "=", ver: v})
		}
	}
	return out, nil
}

func satisfiesSubworkflowVersionConstraint(version, constraint string) (bool, error) {
	v, err := parseStrictSemVer(version)
	if err != nil {
		return false, err
	}
	comps, err := parseSubworkflowVersionConstraint(constraint)
	if err != nil {
		return false, err
	}
	for _, c := range comps {
		cmp := compareSemVer(v, c.ver)
		switch c.op {
		case "=":
			if cmp != 0 {
				return false, nil
			}
		case ">=":
			if cmp < 0 {
				return false, nil
			}
		case "<=":
			if cmp > 0 {
				return false, nil
			}
		case ">":
			if cmp <= 0 {
				return false, nil
			}
		case "<":
			if cmp >= 0 {
				return false, nil
			}
		}
	}
	return true, nil
}

// -------------------------------------------------------------------------
// Validation Helpers & Deterministic Reference Hash
// -------------------------------------------------------------------------

func validateSubworkflowCleanText(raw, field string, maxLen int) error {
	if hasControlRune(raw) {
		return fmt.Errorf("%s contains forbidden control characters", field)
	}
	if containsPotentialSecretLiteral(raw) || looksLikeRawSecret(raw) {
		return fmt.Errorf("%s contains prohibited raw secret material", field)
	}
	if maxLen > 0 && len(raw) > maxLen {
		return fmt.Errorf("%s exceeds max length %d", field, maxLen)
	}
	return nil
}

func normalizeAndValidateParamSpecs(in []SubworkflowParamSpec, kind string) ([]SubworkflowParamSpec, error) {
	if len(in) > 64 {
		return nil, fmt.Errorf("%s exceeds maximum of 64 parameters", kind)
	}
	seen := make(map[string]bool, len(in))
	out := make([]SubworkflowParamSpec, 0, len(in))
	for _, p := range in {
		if err := validateSubworkflowCleanText(p.Name, kind+".name", 128); err != nil {
			return nil, err
		}
		name := strings.TrimSpace(p.Name)
		if name == "" || validateStoreIdentifier(name, kind+".name") != nil {
			return nil, fmt.Errorf("invalid %s parameter name %q", kind, p.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate %s parameter name %q", kind, name)
		}
		seen[name] = true
		ft := NormalizeFunctionalType(string(p.FunctionalType))
		if !ft.IsValid() {
			return nil, fmt.Errorf("invalid functional_type %q for %s.%s", p.FunctionalType, kind, name)
		}
		if err := validateSubworkflowCleanText(p.Description, kind+".description", 512); err != nil {
			return nil, err
		}
		out = append(out, SubworkflowParamSpec{
			Name:               name,
			FunctionalType:     ft,
			Required:           p.Required,
			Sensitive:          p.Sensitive || ft == FunctionalTypeSecretRef,
			HasExplicitDefault: p.HasExplicitDefault,
			Description:        strings.TrimSpace(p.Description),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func normalizeAndValidateFailureModes(in []string) ([]string, error) {
	if len(in) > 32 {
		return nil, errors.New("failure_modes exceeds maximum of 32 entries")
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, m := range in {
		if err := validateSubworkflowCleanText(m, "failure_mode", 128); err != nil {
			return nil, err
		}
		tr := strings.TrimSpace(m)
		if tr == "" || validateStoreIdentifier(tr, "failure_mode") != nil {
			return nil, fmt.Errorf("invalid failure_mode %q", m)
		}
		if !seen[tr] {
			seen[tr] = true
			out = append(out, tr)
		}
	}
	sort.Strings(out)
	return out, nil
}

func normalizeAndValidateInputMappings(in []SubworkflowInputMapping) ([]SubworkflowInputMapping, error) {
	if len(in) > 64 {
		return nil, errors.New("input_mappings exceeds maximum of 64 entries")
	}
	seenTarget := make(map[string]bool, len(in))
	out := make([]SubworkflowInputMapping, 0, len(in))
	for _, m := range in {
		if !m.ParentSourceKind.IsValid() {
			return nil, fmt.Errorf("invalid parent_source_kind %q", m.ParentSourceKind)
		}
		if err := validateSubworkflowCleanText(m.ParentSourceRef, "parent_source_ref", 128); err != nil {
			return nil, err
		}
		if err := validateSubworkflowCleanText(m.TargetSubworkflowInput, "target_subworkflow_input", 128); err != nil {
			return nil, err
		}
		if err := validateSubworkflowCleanText(m.SecretRefID, "secret_ref_id", 128); err != nil {
			return nil, err
		}
		if err := validateSubworkflowCleanText(m.Description, "description", 512); err != nil {
			return nil, err
		}
		srcRef := strings.TrimSpace(m.ParentSourceRef)
		targetIn := strings.TrimSpace(m.TargetSubworkflowInput)
		secRef := strings.TrimSpace(m.SecretRefID)
		if targetIn == "" || validateStoreIdentifier(targetIn, "target_subworkflow_input") != nil {
			return nil, fmt.Errorf("invalid target_subworkflow_input %q", m.TargetSubworkflowInput)
		}
		if seenTarget[targetIn] {
			return nil, fmt.Errorf("duplicate input mapping for target %q", targetIn)
		}
		seenTarget[targetIn] = true
		if m.ParentSourceKind == SubworkflowSourceSecretRef {
			if secRef == "" {
				secRef = srcRef
			}
			if secRef == "" || validateStoreIdentifier(secRef, "secret_ref_id") != nil {
				return nil, fmt.Errorf("secret-ref input mapping %q requires opaque secret_ref_id", targetIn)
			}
			srcRef = secRef
		} else if srcRef == "" || validateStoreIdentifier(srcRef, "parent_source_ref") != nil {
			return nil, fmt.Errorf("invalid parent_source_ref %q for target %q", m.ParentSourceRef, targetIn)
		}
		ft := NormalizeFunctionalType(string(m.ParentFunctionalType))
		if !ft.IsValid() {
			return nil, fmt.Errorf("invalid parent_functional_type %q for target %q", m.ParentFunctionalType, targetIn)
		}
		if m.ParentSourceKind == SubworkflowSourceSecretRef {
			ft = FunctionalTypeSecretRef
		}
		out = append(out, SubworkflowInputMapping{
			ParentSourceKind:       m.ParentSourceKind,
			ParentSourceRef:        srcRef,
			ParentFunctionalType:   ft,
			TargetSubworkflowInput: targetIn,
			Required:               m.Required,
			Sensitive:              m.Sensitive || m.ParentSourceKind == SubworkflowSourceSecretRef || ft == FunctionalTypeSecretRef,
			SecretRefID:            secRef,
			Description:            strings.TrimSpace(m.Description),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TargetSubworkflowInput < out[j].TargetSubworkflowInput })
	return out, nil
}

func normalizeAndValidateReturnMappings(in []SubworkflowReturnMapping) ([]SubworkflowReturnMapping, error) {
	if len(in) > 64 {
		return nil, errors.New("return_mappings exceeds maximum of 64 entries")
	}
	seenPair := make(map[string]bool, len(in))
	out := make([]SubworkflowReturnMapping, 0, len(in))
	for _, m := range in {
		if err := validateSubworkflowCleanText(m.SubworkflowOutputName, "subworkflow_output_name", 128); err != nil {
			return nil, err
		}
		if err := validateSubworkflowCleanText(m.ParentTargetRef, "parent_target_ref", 128); err != nil {
			return nil, err
		}
		if err := validateSubworkflowCleanText(m.Description, "description", 512); err != nil {
			return nil, err
		}
		outName := strings.TrimSpace(m.SubworkflowOutputName)
		parentRef := strings.TrimSpace(m.ParentTargetRef)
		if outName == "" || validateStoreIdentifier(outName, "subworkflow_output_name") != nil {
			return nil, fmt.Errorf("invalid subworkflow_output_name %q", m.SubworkflowOutputName)
		}
		if parentRef == "" || validateStoreIdentifier(parentRef, "parent_target_ref") != nil {
			return nil, fmt.Errorf("invalid parent_target_ref %q", m.ParentTargetRef)
		}
		pk := outName + "->" + parentRef
		if seenPair[pk] {
			return nil, fmt.Errorf("duplicate return mapping %q", pk)
		}
		seenPair[pk] = true
		subFT := NormalizeFunctionalType(string(m.SubworkflowFunctionalType))
		parentFT := NormalizeFunctionalType(string(m.ParentTargetFunctionalType))
		if !subFT.IsValid() || !parentFT.IsValid() {
			return nil, fmt.Errorf("invalid functional type in return mapping %q", pk)
		}
		out = append(out, SubworkflowReturnMapping{
			SubworkflowOutputName:      outName,
			SubworkflowFunctionalType:  subFT,
			ParentTargetRef:            parentRef,
			ParentTargetFunctionalType: parentFT,
			Required:                   m.Required,
			Sensitive:                  m.Sensitive || subFT == FunctionalTypeSecretRef || parentFT == FunctionalTypeSecretRef,
			Description:                strings.TrimSpace(m.Description),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SubworkflowOutputName != out[j].SubworkflowOutputName {
			return out[i].SubworkflowOutputName < out[j].SubworkflowOutputName
		}
		return out[i].ParentTargetRef < out[j].ParentTargetRef
	})
	return out, nil
}

func normalizeAndValidateFailurePropagation(in SubworkflowFailurePropagation) (SubworkflowFailurePropagation, error) {
	mode := in.Mode
	if mode == "" {
		mode = FailurePropagationPropagate
		in.DefaultPropagate = true
	}
	if !mode.IsValid() {
		return SubworkflowFailurePropagation{}, fmt.Errorf("invalid failure_propagation.mode %q", in.Mode)
	}
	if err := validateSubworkflowCleanText(in.EscalationNote, "escalation_note", 512); err != nil {
		return SubworkflowFailurePropagation{}, err
	}
	if len(in.FailureMappings) > 32 {
		return SubworkflowFailurePropagation{}, errors.New("failure_mappings exceeds maximum of 32 entries")
	}
	seenMode := make(map[string]bool, len(in.FailureMappings))
	cleanMaps := make([]SubworkflowFailureMapping, 0, len(in.FailureMappings))
	for _, fm := range in.FailureMappings {
		if err := validateSubworkflowCleanText(fm.SubworkflowFailureMode, "subworkflow_failure_mode", 128); err != nil {
			return SubworkflowFailurePropagation{}, err
		}
		if err := validateSubworkflowCleanText(fm.ParentOutcomeCode, "parent_outcome_code", 128); err != nil {
			return SubworkflowFailurePropagation{}, err
		}
		if err := validateSubworkflowCleanText(fm.FallbackStepNodeID, "fallback_step_node_id", 128); err != nil {
			return SubworkflowFailurePropagation{}, err
		}
		if err := validateSubworkflowCleanText(fm.Note, "note", 512); err != nil {
			return SubworkflowFailurePropagation{}, err
		}
		sfm := strings.TrimSpace(fm.SubworkflowFailureMode)
		poc := strings.TrimSpace(fm.ParentOutcomeCode)
		fb := strings.TrimSpace(fm.FallbackStepNodeID)
		if sfm == "" || validateStoreIdentifier(sfm, "subworkflow_failure_mode") != nil {
			return SubworkflowFailurePropagation{}, fmt.Errorf("invalid subworkflow_failure_mode %q", fm.SubworkflowFailureMode)
		}
		if poc == "" || validateStoreIdentifier(poc, "parent_outcome_code") != nil {
			return SubworkflowFailurePropagation{}, fmt.Errorf("invalid parent_outcome_code %q", fm.ParentOutcomeCode)
		}
		if fb != "" && validateStoreIdentifier(fb, "fallback_step_node_id") != nil {
			return SubworkflowFailurePropagation{}, fmt.Errorf("invalid fallback_step_node_id %q", fm.FallbackStepNodeID)
		}
		if seenMode[sfm] {
			return SubworkflowFailurePropagation{}, fmt.Errorf("duplicate failure mapping for %q", sfm)
		}
		seenMode[sfm] = true
		cleanMaps = append(cleanMaps, SubworkflowFailureMapping{
			SubworkflowFailureMode: sfm,
			ParentOutcomeCode:      poc,
			PropagateToParent:      fm.PropagateToParent,
			FallbackStepNodeID:     fb,
			Note:                   strings.TrimSpace(fm.Note),
		})
	}
	sort.Slice(cleanMaps, func(i, j int) bool {
		return cleanMaps[i].SubworkflowFailureMode < cleanMaps[j].SubworkflowFailureMode
	})
	return SubworkflowFailurePropagation{
		Mode:                    mode,
		DefaultPropagate:        in.DefaultPropagate,
		PropagatePartialFailure: in.PropagatePartialFailure,
		FailureMappings:         cleanMaps,
		EscalationNote:          strings.TrimSpace(in.EscalationNote),
	}, nil
}

func computeSubworkflowReferenceHash(ref *SubworkflowReference) string {
	if ref == nil {
		return ""
	}
	type canonical struct {
		TenantID              string                        `json:"tenant_id"`
		EnvironmentID         string                        `json:"environment_id,omitempty"`
		ParentWorkflowID      string                        `json:"parent_workflow_id"`
		ParentBaseVersion     string                        `json:"parent_base_version"`
		StepNodeID            string                        `json:"step_node_id,omitempty"`
		ReferencedWorkflowID  string                        `json:"referenced_workflow_id"`
		ConstraintMode        VersionConstraintMode         `json:"constraint_mode"`
		PinnedVersion         string                        `json:"pinned_version"`
		VersionConstraint     string                        `json:"version_constraint,omitempty"`
		InputMappings         []SubworkflowInputMapping     `json:"input_mappings,omitempty"`
		ReturnMappings        []SubworkflowReturnMapping    `json:"return_mappings,omitempty"`
		FailurePropagation    SubworkflowFailurePropagation `json:"failure_propagation"`
		AcknowledgeDeprecated bool                          `json:"acknowledge_deprecated,omitempty"`
		MarkedForReview       bool                          `json:"marked_for_review,omitempty"`
	}
	b, _ := json.Marshal(canonical{
		TenantID:              ref.TenantID,
		EnvironmentID:         ref.EnvironmentID,
		ParentWorkflowID:      ref.ParentWorkflowID,
		ParentBaseVersion:     ref.ParentBaseVersion,
		StepNodeID:            ref.StepNodeID,
		ReferencedWorkflowID:  ref.ReferencedWorkflowID,
		ConstraintMode:        ref.ConstraintMode,
		PinnedVersion:         ref.PinnedVersion,
		VersionConstraint:     ref.VersionConstraint,
		InputMappings:         ref.InputMappings,
		ReturnMappings:        ref.ReturnMappings,
		FailurePropagation:    ref.FailurePropagation,
		AcknowledgeDeprecated: ref.AcknowledgeDeprecated,
		MarkedForReview:       ref.MarkedForReview,
	})
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func validateSubworkflowReferenceForStore(ref *SubworkflowReference) error {
	if ref == nil {
		return errors.New("nil subworkflow reference")
	}
	if err := validateStoreIdentifier(ref.ReferenceID, "reference_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(ref.TenantID, "tenant_id"); err != nil {
		return err
	}
	if ref.EnvironmentID != "" {
		if err := validateStoreIdentifier(ref.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	if err := validateStoreIdentifier(ref.ParentWorkflowID, "parent_workflow_id"); err != nil {
		return err
	}
	if !isStrictPinnedSkillSemVer(ref.ParentBaseVersion) {
		return fmt.Errorf("invalid parent_base_version %q", ref.ParentBaseVersion)
	}
	if ref.StepNodeID != "" {
		if err := validateStoreIdentifier(ref.StepNodeID, "step_node_id"); err != nil {
			return err
		}
	}
	if err := validateStoreIdentifier(ref.ReferencedWorkflowID, "referenced_workflow_id"); err != nil {
		return err
	}
	if !ref.ConstraintMode.IsValid() {
		return fmt.Errorf("invalid constraint_mode %q", ref.ConstraintMode)
	}
	if !isStrictPinnedSkillSemVer(ref.PinnedVersion) {
		return fmt.Errorf("invalid pinned_version %q", ref.PinnedVersion)
	}
	if ref.ConstraintMode == VersionConstraintModeExact {
		if ref.VersionConstraint != "" && ref.VersionConstraint != "="+ref.PinnedVersion {
			return fmt.Errorf("exact constraint_mode forbids mismatched version_constraint %q", ref.VersionConstraint)
		}
	} else {
		if _, err := parseSubworkflowVersionConstraint(ref.VersionConstraint); err != nil {
			return err
		}
	}
	if _, err := normalizeAndValidateInputMappings(ref.InputMappings); err != nil {
		return err
	}
	if _, err := normalizeAndValidateReturnMappings(ref.ReturnMappings); err != nil {
		return err
	}
	if _, err := normalizeAndValidateFailurePropagation(ref.FailurePropagation); err != nil {
		return err
	}
	if err := validateSubworkflowCleanText(ref.Reason, "reason", 512); err != nil {
		return err
	}
	if err := validateSubworkflowCleanText(ref.ReturnOrigin, "return_origin", 256); err != nil {
		return err
	}
	if ref.ReturnOrigin != "" && !isSyntacticallySafeStudioReturnPath(ref.ReturnOrigin) {
		return fmt.Errorf("unsafe return_origin %q", ref.ReturnOrigin)
	}
	if err := validateSubworkflowCleanText(ref.CreatedBy, "created_by", 128); err != nil {
		return err
	}
	if err := validateSubworkflowCleanText(ref.UpdatedBy, "updated_by", 128); err != nil {
		return err
	}
	if ref.Revision < 1 {
		return errors.New("subworkflow reference revision must be >= 1")
	}
	if ref.CopyPerformed || ref.SilentUpgradePerformed || ref.VersionSubstituted ||
		ref.ExecutionPermissionsInherited || ref.RuntimeExecutionPerformed || ref.IsExecutable {
		return errors.New("subworkflow reference violates immutable non-copy/non-execution invariants")
	}
	return nil
}

func isValidSubworkflowContractLifecycle(s LifecycleState) bool {
	switch s {
	case LifecycleStateDraft,
		LifecycleStateReview,
		LifecycleStateApproved,
		LifecycleStatePublished,
		LifecycleStateDeprecated,
		LifecycleStateArchived,
		LifecycleStateRetired,
		LifecycleStateSuperseded:
		return true
	default:
		return false
	}
}

func validateWorkflowIOContractForStore(c *WorkflowIOContractRecord) error {
	if c == nil {
		return errors.New("nil workflow io contract")
	}
	if err := validateStoreIdentifier(c.TenantID, "tenant_id"); err != nil {
		return err
	}
	if c.EnvironmentID != "" {
		if err := validateStoreIdentifier(c.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	if err := validateStoreIdentifier(c.WorkflowID, "workflow_id"); err != nil {
		return err
	}
	if !isStrictPinnedSkillSemVer(c.BaseVersion) {
		return fmt.Errorf("invalid base_version %q", c.BaseVersion)
	}
	if _, err := normalizeAndValidateParamSpecs(c.Inputs, "inputs"); err != nil {
		return err
	}
	if _, err := normalizeAndValidateParamSpecs(c.Outputs, "outputs"); err != nil {
		return err
	}
	if _, err := normalizeAndValidateFailureModes(c.FailureModes); err != nil {
		return err
	}
	if !isValidSubworkflowContractLifecycle(c.LifecycleState) {
		return fmt.Errorf("invalid lifecycle_state %q", c.LifecycleState)
	}
	if err := validateSubworkflowCleanText(c.DeprecationReason, "deprecation_reason", 512); err != nil {
		return err
	}
	if c.SupersededByVersion != "" && !isStrictPinnedSkillSemVer(c.SupersededByVersion) {
		return fmt.Errorf("invalid superseded_by_version %q", c.SupersededByVersion)
	}
	if err := validateSubworkflowCleanText(c.CreatedBy, "created_by", 128); err != nil {
		return err
	}
	if err := validateSubworkflowCleanText(c.UpdatedBy, "updated_by", 128); err != nil {
		return err
	}
	if c.Revision < 1 {
		return errors.New("workflow io contract revision must be >= 1")
	}
	return nil
}

// -------------------------------------------------------------------------
// Durable SubworkflowRefStore (InMemory + Multi-Instance Atomic File Store)
// -------------------------------------------------------------------------

type SubworkflowRefStore interface {
	CreateReference(ctx context.Context, ref *SubworkflowReference) error
	GetReference(ctx context.Context, tenantID, referenceID string) (*SubworkflowReference, error)
	ListReferencesByTenant(ctx context.Context, tenantID string) ([]*SubworkflowReference, error)
	ListReferencesByParent(ctx context.Context, tenantID, parentWorkflowID, parentBaseVersion string) ([]*SubworkflowReference, error)
	ListConsumersOfSubworkflow(ctx context.Context, tenantID, referencedWorkflowID, pinnedVersion string) ([]*SubworkflowReference, error)
	UpdateReference(ctx context.Context, ref *SubworkflowReference, expectedRevision uint64) error
	RemoveReference(ctx context.Context, tenantID, referenceID string, expectedRevision uint64) (*SubworkflowReference, error)

	UpsertContract(ctx context.Context, rec *WorkflowIOContractRecord, expectedRevision uint64) error
	GetContract(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowIOContractRecord, error)
	ListContractsByWorkflow(ctx context.Context, tenantID, workflowID string) ([]*WorkflowIOContractRecord, error)

	CarryOverParentVersion(ctx context.Context, tenantID, workflowID, newBaseVersion string, contract *WorkflowIOContractRecord, refs []*SubworkflowReference) error
	DeleteParentVersionComposition(ctx context.Context, tenantID, workflowID, baseVersion string) error
}

type subworkflowRefKey struct {
	tenantID    string
	referenceID string
}

type workflowIOContractKey struct {
	tenantID    string
	workflowID  string
	baseVersion string
}

type durableSubworkflowSnapshot struct {
	SchemaVersion int                         `json:"schema_version"`
	References    []*SubworkflowReference     `json:"references"`
	Contracts     []*WorkflowIOContractRecord `json:"contracts"`
}

func checkStepNodeUniqueness(refs map[subworkflowRefKey]*SubworkflowReference, candidate *SubworkflowReference) error {
	if candidate == nil || candidate.StepNodeID == "" {
		return nil
	}
	for _, existing := range refs {
		if existing.TenantID == candidate.TenantID &&
			existing.ParentWorkflowID == candidate.ParentWorkflowID &&
			existing.ParentBaseVersion == candidate.ParentBaseVersion &&
			existing.StepNodeID == candidate.StepNodeID &&
			existing.ReferenceID != candidate.ReferenceID {
			return ErrConcurrencyConflict
		}
	}
	return nil
}

// InMemorySubworkflowRefStore is a thread-safe in-memory SubworkflowRefStore.
type InMemorySubworkflowRefStore struct {
	mu        sync.RWMutex
	refs      map[subworkflowRefKey]*SubworkflowReference
	contracts map[workflowIOContractKey]*WorkflowIOContractRecord
}

func NewInMemorySubworkflowRefStore() *InMemorySubworkflowRefStore {
	return &InMemorySubworkflowRefStore{
		refs:      make(map[subworkflowRefKey]*SubworkflowReference),
		contracts: make(map[workflowIOContractKey]*WorkflowIOContractRecord),
	}
}

func (s *InMemorySubworkflowRefStore) CreateReference(ctx context.Context, ref *SubworkflowReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSubworkflowReferenceForStore(ref); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subworkflowRefKey{tenantID: ref.TenantID, referenceID: ref.ReferenceID}
	if _, exists := s.refs[k]; exists {
		return ErrConcurrencyConflict
	}
	if err := checkStepNodeUniqueness(s.refs, ref); err != nil {
		return err
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySubworkflowRefStore) GetReference(ctx context.Context, tenantID, referenceID string) (*SubworkflowReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[subworkflowRefKey{tenantID: tenantID, referenceID: referenceID}]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return ref.Clone(), nil
}

func (s *InMemorySubworkflowRefStore) ListReferencesByTenant(ctx context.Context, tenantID string) ([]*SubworkflowReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SubworkflowReference, 0)
	for _, r := range s.refs {
		if r.TenantID == tenantID {
			out = append(out, r.Clone())
		}
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *InMemorySubworkflowRefStore) ListReferencesByParent(ctx context.Context, tenantID, parentWorkflowID, parentBaseVersion string) ([]*SubworkflowReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SubworkflowReference, 0)
	for _, r := range s.refs {
		if r.TenantID == tenantID && r.ParentWorkflowID == parentWorkflowID &&
			(parentBaseVersion == "" || r.ParentBaseVersion == parentBaseVersion) {
			out = append(out, r.Clone())
		}
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *InMemorySubworkflowRefStore) ListConsumersOfSubworkflow(ctx context.Context, tenantID, referencedWorkflowID, pinnedVersion string) ([]*SubworkflowReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SubworkflowReference, 0)
	for _, r := range s.refs {
		if r.TenantID == tenantID && r.ReferencedWorkflowID == referencedWorkflowID &&
			(pinnedVersion == "" || r.PinnedVersion == pinnedVersion) {
			out = append(out, r.Clone())
		}
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *InMemorySubworkflowRefStore) UpdateReference(ctx context.Context, ref *SubworkflowReference, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if expectedRevision == 0 {
		return ErrConcurrencyConflict
	}
	if err := validateSubworkflowReferenceForStore(ref); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subworkflowRefKey{tenantID: ref.TenantID, referenceID: ref.ReferenceID}
	existing, ok := s.refs[k]
	if !ok {
		return ErrAssetNotFound
	}
	if existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	if err := checkStepNodeUniqueness(s.refs, ref); err != nil {
		return err
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySubworkflowRefStore) RemoveReference(ctx context.Context, tenantID, referenceID string, expectedRevision uint64) (*SubworkflowReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if expectedRevision == 0 {
		return nil, ErrConcurrencyConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := subworkflowRefKey{tenantID: tenantID, referenceID: referenceID}
	existing, ok := s.refs[k]
	if !ok {
		return nil, ErrAssetNotFound
	}
	if existing.Revision != expectedRevision {
		return nil, ErrConcurrencyConflict
	}
	cp := existing.Clone()
	delete(s.refs, k)
	return cp, nil
}

func (s *InMemorySubworkflowRefStore) UpsertContract(ctx context.Context, rec *WorkflowIOContractRecord, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateWorkflowIOContractForStore(rec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := workflowIOContractKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
	if existing, ok := s.contracts[k]; ok {
		if expectedRevision == 0 || existing.Revision != expectedRevision {
			return ErrConcurrencyConflict
		}
	} else if expectedRevision != 0 {
		return ErrConcurrencyConflict
	}
	s.contracts[k] = rec.Clone()
	return nil
}

func (s *InMemorySubworkflowRefStore) GetContract(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowIOContractRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.contracts[workflowIOContractKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion}]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return rec.Clone(), nil
}

func (s *InMemorySubworkflowRefStore) ListContractsByWorkflow(ctx context.Context, tenantID, workflowID string) ([]*WorkflowIOContractRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*WorkflowIOContractRecord, 0)
	for _, c := range s.contracts {
		if c.TenantID == tenantID && c.WorkflowID == workflowID {
			out = append(out, c.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return compareStrictSemVer(out[i].BaseVersion, out[j].BaseVersion) < 0
	})
	return out, nil
}

func (s *InMemorySubworkflowRefStore) CarryOverParentVersion(ctx context.Context, tenantID, workflowID, newBaseVersion string, contract *WorkflowIOContractRecord, refs []*SubworkflowReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if contract != nil {
		if err := validateWorkflowIOContractForStore(contract); err != nil {
			return err
		}
	}
	for _, r := range refs {
		if err := validateSubworkflowReferenceForStore(r); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nr := make(map[subworkflowRefKey]*SubworkflowReference, len(s.refs)+len(refs))
	for k, v := range s.refs {
		if v.TenantID == tenantID && v.ParentWorkflowID == workflowID && v.ParentBaseVersion == newBaseVersion {
			continue
		}
		nr[k] = v
	}
	nc := make(map[workflowIOContractKey]*WorkflowIOContractRecord, len(s.contracts)+1)
	for k, v := range s.contracts {
		if k.tenantID == tenantID && k.workflowID == workflowID && k.baseVersion == newBaseVersion {
			continue
		}
		nc[k] = v
	}
	if contract != nil {
		nc[workflowIOContractKey{tenantID: contract.TenantID, workflowID: contract.WorkflowID, baseVersion: contract.BaseVersion}] = contract.Clone()
	}
	for _, r := range refs {
		rk := subworkflowRefKey{tenantID: r.TenantID, referenceID: r.ReferenceID}
		if _, exists := nr[rk]; exists {
			return ErrConcurrencyConflict
		}
		if err := checkStepNodeUniqueness(nr, r); err != nil {
			return err
		}
		nr[rk] = r.Clone()
	}
	s.refs = nr
	s.contracts = nc
	return nil
}

func (s *InMemorySubworkflowRefStore) DeleteParentVersionComposition(ctx context.Context, tenantID, workflowID, baseVersion string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.refs {
		if v.TenantID == tenantID && v.ParentWorkflowID == workflowID && v.ParentBaseVersion == baseVersion {
			delete(s.refs, k)
		}
	}
	delete(s.contracts, workflowIOContractKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion})
	return nil
}

func sortSubworkflowRefs(refs []*SubworkflowReference) {
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].ParentWorkflowID != refs[j].ParentWorkflowID {
			return refs[i].ParentWorkflowID < refs[j].ParentWorkflowID
		}
		if refs[i].ParentBaseVersion != refs[j].ParentBaseVersion {
			return compareStrictSemVer(refs[i].ParentBaseVersion, refs[j].ParentBaseVersion) < 0
		}
		return refs[i].ReferenceID < refs[j].ReferenceID
	})
}

// FileSubworkflowRefStore persists SubworkflowReference and WorkflowIOContractRecord snapshots
// atomically under OS kernel exclusive file locks (studio/subworkflow-refs.json).
type FileSubworkflowRefStore struct {
	mu           sync.Mutex
	path         string
	maxSnapBytes int
	loaded       bool
	lastDigest   [32]byte
	hasDigest    bool
	refs         map[subworkflowRefKey]*SubworkflowReference
	contracts    map[workflowIOContractKey]*WorkflowIOContractRecord
}

func NewFileSubworkflowRefStore(path string) (*FileSubworkflowRefStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidInput
	}
	s := &FileSubworkflowRefStore{
		path:         path,
		maxSnapBytes: maxStudioSnapshotBytes,
		refs:         make(map[subworkflowRefKey]*SubworkflowReference),
		contracts:    make(map[workflowIOContractKey]*WorkflowIOContractRecord),
	}
	if err := s.withLockedReload(context.Background(), func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileSubworkflowRefStore) snapshotLimit() int {
	if s.maxSnapBytes > 0 {
		return s.maxSnapBytes
	}
	return maxStudioSnapshotBytes
}

func (s *FileSubworkflowRefStore) reloadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.refs = make(map[subworkflowRefKey]*SubworkflowReference)
		s.contracts = make(map[workflowIOContractKey]*WorkflowIOContractRecord)
		s.loaded = true
		s.hasDigest = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: empty subworkflow-refs snapshot", ErrStudioCorruptSnapshot)
	}
	digest := sha256.Sum256(data)
	if s.loaded && s.hasDigest && digest == s.lastDigest {
		return nil
	}
	var snap durableSubworkflowSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported subworkflow-refs schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextRefs := make(map[subworkflowRefKey]*SubworkflowReference, len(snap.References))
	for _, ref := range snap.References {
		if err := validateSubworkflowReferenceForStore(ref); err != nil {
			return fmt.Errorf("%w: invalid subworkflow reference: %v", ErrStudioCorruptSnapshot, err)
		}
		k := subworkflowRefKey{tenantID: ref.TenantID, referenceID: ref.ReferenceID}
		if _, dup := nextRefs[k]; dup {
			return fmt.Errorf("%w: duplicate subworkflow reference %s", ErrStudioCorruptSnapshot, ref.ReferenceID)
		}
		if err := checkStepNodeUniqueness(nextRefs, ref); err != nil {
			return fmt.Errorf("%w: duplicate subworkflow step_node_id %s on %s@%s", ErrStudioCorruptSnapshot, ref.StepNodeID, ref.ParentWorkflowID, ref.ParentBaseVersion)
		}
		nextRefs[k] = ref.Clone()
	}
	nextContracts := make(map[workflowIOContractKey]*WorkflowIOContractRecord, len(snap.Contracts))
	for _, c := range snap.Contracts {
		if err := validateWorkflowIOContractForStore(c); err != nil {
			return fmt.Errorf("%w: invalid workflow io contract: %v", ErrStudioCorruptSnapshot, err)
		}
		ck := workflowIOContractKey{tenantID: c.TenantID, workflowID: c.WorkflowID, baseVersion: c.BaseVersion}
		if _, dup := nextContracts[ck]; dup {
			return fmt.Errorf("%w: duplicate workflow io contract %s@%s", ErrStudioCorruptSnapshot, c.WorkflowID, c.BaseVersion)
		}
		nextContracts[ck] = c.Clone()
	}
	s.refs = nextRefs
	s.contracts = nextContracts
	s.loaded = true
	s.lastDigest = digest
	s.hasDigest = true
	return nil
}

func (s *FileSubworkflowRefStore) persistLocked(refs map[subworkflowRefKey]*SubworkflowReference, contracts map[workflowIOContractKey]*WorkflowIOContractRecord) error {
	refList := make([]*SubworkflowReference, 0, len(refs))
	for _, r := range refs {
		refList = append(refList, r.Clone())
	}
	sort.Slice(refList, func(i, j int) bool {
		if refList[i].TenantID != refList[j].TenantID {
			return refList[i].TenantID < refList[j].TenantID
		}
		return refList[i].ReferenceID < refList[j].ReferenceID
	})
	contractList := make([]*WorkflowIOContractRecord, 0, len(contracts))
	for _, c := range contracts {
		contractList = append(contractList, c.Clone())
	}
	sort.Slice(contractList, func(i, j int) bool {
		if contractList[i].TenantID != contractList[j].TenantID {
			return contractList[i].TenantID < contractList[j].TenantID
		}
		if contractList[i].WorkflowID != contractList[j].WorkflowID {
			return contractList[i].WorkflowID < contractList[j].WorkflowID
		}
		return compareStrictSemVer(contractList[i].BaseVersion, contractList[j].BaseVersion) < 0
	})
	payload, err := json.MarshalIndent(durableSubworkflowSnapshot{
		SchemaVersion: 1,
		References:    refList,
		Contracts:     contractList,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.refs = refs
	s.contracts = contracts
	s.loaded = true
	s.lastDigest = sha256.Sum256(payload)
	s.hasDigest = true
	return nil
}

func (s *FileSubworkflowRefStore) cloneMapsLocked() (map[subworkflowRefKey]*SubworkflowReference, map[workflowIOContractKey]*WorkflowIOContractRecord) {
	nr := make(map[subworkflowRefKey]*SubworkflowReference, len(s.refs))
	for k, v := range s.refs {
		nr[k] = v.Clone()
	}
	nc := make(map[workflowIOContractKey]*WorkflowIOContractRecord, len(s.contracts))
	for k, v := range s.contracts {
		nc[k] = v.Clone()
	}
	return nr, nc
}

func (s *FileSubworkflowRefStore) withLockedReload(ctx context.Context, fn func() error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileSubworkflowRefStore) CreateReference(ctx context.Context, ref *SubworkflowReference) error {
	if err := validateSubworkflowReferenceForStore(ref); err != nil {
		return err
	}
	return s.withLockedReload(ctx, func() error {
		k := subworkflowRefKey{tenantID: ref.TenantID, referenceID: ref.ReferenceID}
		if _, exists := s.refs[k]; exists {
			return ErrConcurrencyConflict
		}
		if err := checkStepNodeUniqueness(s.refs, ref); err != nil {
			return err
		}
		nr, nc := s.cloneMapsLocked()
		nr[k] = ref.Clone()
		return s.persistLocked(nr, nc)
	})
}

func (s *FileSubworkflowRefStore) GetReference(ctx context.Context, tenantID, referenceID string) (*SubworkflowReference, error) {
	var out *SubworkflowReference
	err := s.withLockedReload(ctx, func() error {
		r, ok := s.refs[subworkflowRefKey{tenantID: tenantID, referenceID: referenceID}]
		if !ok {
			return ErrAssetNotFound
		}
		out = r.Clone()
		return nil
	})
	return out, err
}

func (s *FileSubworkflowRefStore) ListReferencesByTenant(ctx context.Context, tenantID string) ([]*SubworkflowReference, error) {
	out := make([]*SubworkflowReference, 0)
	err := s.withLockedReload(ctx, func() error {
		for _, r := range s.refs {
			if r.TenantID == tenantID {
				out = append(out, r.Clone())
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *FileSubworkflowRefStore) ListReferencesByParent(ctx context.Context, tenantID, parentWorkflowID, parentBaseVersion string) ([]*SubworkflowReference, error) {
	out := make([]*SubworkflowReference, 0)
	err := s.withLockedReload(ctx, func() error {
		for _, r := range s.refs {
			if r.TenantID == tenantID && r.ParentWorkflowID == parentWorkflowID &&
				(parentBaseVersion == "" || r.ParentBaseVersion == parentBaseVersion) {
				out = append(out, r.Clone())
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *FileSubworkflowRefStore) ListConsumersOfSubworkflow(ctx context.Context, tenantID, referencedWorkflowID, pinnedVersion string) ([]*SubworkflowReference, error) {
	out := make([]*SubworkflowReference, 0)
	err := s.withLockedReload(ctx, func() error {
		for _, r := range s.refs {
			if r.TenantID == tenantID && r.ReferencedWorkflowID == referencedWorkflowID &&
				(pinnedVersion == "" || r.PinnedVersion == pinnedVersion) {
				out = append(out, r.Clone())
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortSubworkflowRefs(out)
	return out, nil
}

func (s *FileSubworkflowRefStore) UpdateReference(ctx context.Context, ref *SubworkflowReference, expectedRevision uint64) error {
	if expectedRevision == 0 {
		return ErrConcurrencyConflict
	}
	if err := validateSubworkflowReferenceForStore(ref); err != nil {
		return err
	}
	return s.withLockedReload(ctx, func() error {
		k := subworkflowRefKey{tenantID: ref.TenantID, referenceID: ref.ReferenceID}
		existing, ok := s.refs[k]
		if !ok {
			return ErrAssetNotFound
		}
		if existing.Revision != expectedRevision {
			return ErrConcurrencyConflict
		}
		if err := checkStepNodeUniqueness(s.refs, ref); err != nil {
			return err
		}
		nr, nc := s.cloneMapsLocked()
		nr[k] = ref.Clone()
		return s.persistLocked(nr, nc)
	})
}

func (s *FileSubworkflowRefStore) RemoveReference(ctx context.Context, tenantID, referenceID string, expectedRevision uint64) (*SubworkflowReference, error) {
	if expectedRevision == 0 {
		return nil, ErrConcurrencyConflict
	}
	var removed *SubworkflowReference
	err := s.withLockedReload(ctx, func() error {
		k := subworkflowRefKey{tenantID: tenantID, referenceID: referenceID}
		existing, ok := s.refs[k]
		if !ok {
			return ErrAssetNotFound
		}
		if existing.Revision != expectedRevision {
			return ErrConcurrencyConflict
		}
		removed = existing.Clone()
		nr, nc := s.cloneMapsLocked()
		delete(nr, k)
		return s.persistLocked(nr, nc)
	})
	return removed, err
}

func (s *FileSubworkflowRefStore) UpsertContract(ctx context.Context, rec *WorkflowIOContractRecord, expectedRevision uint64) error {
	if err := validateWorkflowIOContractForStore(rec); err != nil {
		return err
	}
	return s.withLockedReload(ctx, func() error {
		k := workflowIOContractKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
		if existing, ok := s.contracts[k]; ok {
			if expectedRevision == 0 || existing.Revision != expectedRevision {
				return ErrConcurrencyConflict
			}
		} else if expectedRevision != 0 {
			return ErrConcurrencyConflict
		}
		nr, nc := s.cloneMapsLocked()
		nc[k] = rec.Clone()
		return s.persistLocked(nr, nc)
	})
}

func (s *FileSubworkflowRefStore) GetContract(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowIOContractRecord, error) {
	var out *WorkflowIOContractRecord
	err := s.withLockedReload(ctx, func() error {
		c, ok := s.contracts[workflowIOContractKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion}]
		if !ok {
			return ErrAssetNotFound
		}
		out = c.Clone()
		return nil
	})
	return out, err
}

func (s *FileSubworkflowRefStore) ListContractsByWorkflow(ctx context.Context, tenantID, workflowID string) ([]*WorkflowIOContractRecord, error) {
	out := make([]*WorkflowIOContractRecord, 0)
	err := s.withLockedReload(ctx, func() error {
		for _, c := range s.contracts {
			if c.TenantID == tenantID && c.WorkflowID == workflowID {
				out = append(out, c.Clone())
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return compareStrictSemVer(out[i].BaseVersion, out[j].BaseVersion) < 0
	})
	return out, nil
}

func (s *FileSubworkflowRefStore) CarryOverParentVersion(ctx context.Context, tenantID, workflowID, newBaseVersion string, contract *WorkflowIOContractRecord, refs []*SubworkflowReference) error {
	if contract != nil {
		if err := validateWorkflowIOContractForStore(contract); err != nil {
			return err
		}
	}
	for _, r := range refs {
		if err := validateSubworkflowReferenceForStore(r); err != nil {
			return err
		}
	}
	return s.withLockedReload(ctx, func() error {
		nr, nc := s.cloneMapsLocked()
		for k, v := range nr {
			if v.TenantID == tenantID && v.ParentWorkflowID == workflowID && v.ParentBaseVersion == newBaseVersion {
				delete(nr, k)
			}
		}
		delete(nc, workflowIOContractKey{tenantID: tenantID, workflowID: workflowID, baseVersion: newBaseVersion})
		if contract != nil {
			nc[workflowIOContractKey{tenantID: contract.TenantID, workflowID: contract.WorkflowID, baseVersion: contract.BaseVersion}] = contract.Clone()
		}
		for _, r := range refs {
			rk := subworkflowRefKey{tenantID: r.TenantID, referenceID: r.ReferenceID}
			if _, exists := nr[rk]; exists {
				return ErrConcurrencyConflict
			}
			if err := checkStepNodeUniqueness(nr, r); err != nil {
				return err
			}
			nr[rk] = r.Clone()
		}
		return s.persistLocked(nr, nc)
	})
}

func (s *FileSubworkflowRefStore) DeleteParentVersionComposition(ctx context.Context, tenantID, workflowID, baseVersion string) error {
	return s.withLockedReload(ctx, func() error {
		nr, nc := s.cloneMapsLocked()
		changed := false
		for k, v := range nr {
			if v.TenantID == tenantID && v.ParentWorkflowID == workflowID && v.ParentBaseVersion == baseVersion {
				delete(nr, k)
				changed = true
			}
		}
		ck := workflowIOContractKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion}
		if _, ok := nc[ck]; ok {
			delete(nc, ck)
			changed = true
		}
		if !changed {
			return nil
		}
		return s.persistLocked(nr, nc)
	})
}

// -------------------------------------------------------------------------
// CAP-STD-024 SubworkflowCompositionService
// -------------------------------------------------------------------------

const (
	maxInMemorySubworkflowAudit   = 2048
	maxSubworkflowRecursionDepth  = 16
	maxSubworkflowRecursionVisits = 512
)

// SubworkflowCompositionService implements CAP-STD-024 (Subworkflow Composition and Reusable Workflow References).
type SubworkflowCompositionService struct {
	refStore            SubworkflowRefStore
	graphStore          WorkflowGraphStore
	catalogStore        Store
	toolStore           ToolStore
	outputContractStore ToolOutputContractStore
	skillStore          SkillStore
	toolCallStore       ToolCallStore
	returnResolver      SkillReturnAuthorizerResolver
	liveGraphEvalFn     func(context.Context, AuthContext, *WorkflowGraphRecord, string) (WorkflowGraphState, bool)
	now                 func() time.Time
	seq                 uint64

	mu      sync.RWMutex
	audit   []SubworkflowAuditEvent
	metrics map[workflowGraphMetricKey]*SubworkflowMetrics
}

// NewSubworkflowCompositionService constructs a CAP-STD-024 SubworkflowCompositionService.
func NewSubworkflowCompositionService(refStore SubworkflowRefStore, graphStore WorkflowGraphStore) *SubworkflowCompositionService {
	if refStore == nil {
		refStore = NewInMemorySubworkflowRefStore()
	}
	if graphStore == nil {
		graphStore = NewInMemoryWorkflowGraphStore()
	}
	return &SubworkflowCompositionService{
		refStore:   refStore,
		graphStore: graphStore,
		now:        func() time.Time { return time.Now().UTC() },
		metrics:    make(map[workflowGraphMetricKey]*SubworkflowMetrics),
	}
}

func (s *SubworkflowCompositionService) WithCatalogStore(st Store) *SubworkflowCompositionService {
	if s != nil {
		s.catalogStore = st
	}
	return s
}

func (s *SubworkflowCompositionService) WithToolStore(st ToolStore) *SubworkflowCompositionService {
	if s != nil {
		s.toolStore = st
	}
	return s
}

func (s *SubworkflowCompositionService) WithOutputContractStore(st ToolOutputContractStore) *SubworkflowCompositionService {
	if s != nil {
		s.outputContractStore = st
	}
	return s
}

func (s *SubworkflowCompositionService) WithSkillStore(st SkillStore) *SubworkflowCompositionService {
	if s != nil {
		s.skillStore = st
	}
	return s
}

func (s *SubworkflowCompositionService) WithToolCallStore(st ToolCallStore) *SubworkflowCompositionService {
	if s != nil {
		s.toolCallStore = st
	}
	return s
}

func (s *SubworkflowCompositionService) WithConsumerReturnAuthorizerResolver(fn SkillReturnAuthorizerResolver) *SubworkflowCompositionService {
	if s != nil {
		s.returnResolver = fn
	}
	return s
}

func (s *SubworkflowCompositionService) WithLiveStructuralGraphEvalFunc(fn func(context.Context, AuthContext, *WorkflowGraphRecord, string) (WorkflowGraphState, bool)) *SubworkflowCompositionService {
	if s != nil {
		s.liveGraphEvalFn = fn
	}
	return s
}

func (s *SubworkflowCompositionService) liveStructuralGraphEval(ctx context.Context, auth AuthContext, rec *WorkflowGraphRecord, corrID string) (WorkflowGraphState, bool) {
	if rec == nil {
		return "", true
	}
	if s != nil && s.liveGraphEvalFn != nil {
		return s.liveGraphEvalFn(ctx, auth, rec, corrID)
	}
	st := rec.GraphState
	blocked := st == WorkflowGraphStateEmpty ||
		st == WorkflowGraphStateCycleInvalid ||
		st == WorkflowGraphStateIncomplete ||
		st == WorkflowGraphStateUnreachableCandidate ||
		st == WorkflowGraphStateSuperseded
	return st, blocked
}

func (s *SubworkflowCompositionService) WithClock(fn func() time.Time) *SubworkflowCompositionService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

// Store returns the underlying SubworkflowRefStore.
func (s *SubworkflowCompositionService) Store() SubworkflowRefStore {
	if s == nil {
		return nil
	}
	return s.refStore
}

// Permanent nil-safe REQ-PROD-006 5-verb execution blocks.
func (s *SubworkflowCompositionService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}
func (s *SubworkflowCompositionService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}
func (s *SubworkflowCompositionService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}
func (s *SubworkflowCompositionService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}
func (s *SubworkflowCompositionService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

func (s *SubworkflowCompositionService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *SubworkflowCompositionService) nextID(prefix string) string {
	if s == nil {
		return GenerateCorrelationID()
	}
	return generateStudioUniqueID(prefix, &s.seq)
}

func (s *SubworkflowCompositionService) resolveCorr(raw string) (string, *ErrorEnvelope) {
	if strings.TrimSpace(raw) == "" {
		return s.nextID("corr-subwf"), nil
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "correlation_id contains forbidden control runes or secret material", s.nextID("corr-subwf"), http.StatusBadRequest, false)
	}
	tr := strings.TrimSpace(raw)
	if err := validateStoreIdentifier(tr, "correlation_id"); err != nil {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", s.nextID("corr-subwf"), http.StatusBadRequest, false)
	}
	return tr, nil
}

func (s *SubworkflowCompositionService) requireRead(ctx context.Context, auth AuthContext, tenantRef, envRef, corrID string) (string, string, *ErrorEnvelope) {
	if s == nil {
		return "", "", NewError(ErrorCodeInvalidInput, "subworkflow composition service unavailable", corrID, http.StatusServiceUnavailable, false)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", "", NewError(ErrorCodeInvalidInput, "request context cancelled", corrID, http.StatusRequestTimeout, true)
	}
	if envErr := ValidateEnvironmentContext(auth, corrID); envErr != nil {
		return "", "", envErr
	}
	targetTenant := strings.TrimSpace(tenantRef)
	if targetTenant == "" {
		targetTenant = strings.TrimSpace(auth.TenantID)
	}
	if scopeErr := ValidateTenantScope(auth, targetTenant, corrID); scopeErr != nil {
		return "", "", scopeErr
	}
	effEnv := strings.TrimSpace(envRef)
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	if effEnv != "" && !EnvironmentVisibleToCaller(auth, effEnv) {
		return "", "", NewError(ErrorCodePermissionDenied, "unauthorized environment scope", corrID, http.StatusForbidden, false)
	}
	if !auth.HasPermission(PermStudioLibraryRead) || !auth.HasPermission(PermStudioWorkflowRead) {
		return "", "", NewError(ErrorCodePermissionDenied, "missing required studio workflow read permission", corrID, http.StatusForbidden, false)
	}
	return targetTenant, effEnv, nil
}

func (s *SubworkflowCompositionService) requireManage(ctx context.Context, auth AuthContext, tenantRef, envRef, corrID string, requireVersionManage bool) (string, string, *ErrorEnvelope) {
	if s == nil {
		return "", "", NewError(ErrorCodeInvalidInput, "subworkflow composition service unavailable", corrID, http.StatusServiceUnavailable, false)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", "", NewError(ErrorCodeInvalidInput, "request context cancelled", corrID, http.StatusRequestTimeout, true)
	}
	if envErr := ValidateEnvironmentContext(auth, corrID); envErr != nil {
		return "", "", envErr
	}
	targetTenant := strings.TrimSpace(tenantRef)
	if targetTenant == "" {
		targetTenant = strings.TrimSpace(auth.TenantID)
	}
	if mutErr := RequireActiveTenantMutation(auth, targetTenant, corrID); mutErr != nil {
		return "", "", mutErr
	}
	effEnv, envErr := resolveMutationEnvironment(auth, envRef, corrID)
	if envErr != nil {
		return "", "", envErr
	}
	if !auth.HasPermission(PermStudioWorkflowManage) {
		return "", "", NewError(ErrorCodePermissionDenied, "missing required studio workflow manage permission", corrID, http.StatusForbidden, false)
	}
	if requireVersionManage && !auth.HasPermission(PermCmdrStudioVersionManage) {
		return "", "", NewError(ErrorCodePermissionDenied, "missing required studio version manage permission", corrID, http.StatusForbidden, false)
	}
	return targetTenant, effEnv, nil
}

func (s *SubworkflowCompositionService) authorizeReturnOrigin(ctx context.Context, auth AuthContext, envRef, rawReturn, corrID string) (string, *ErrorEnvelope) {
	ret := strings.TrimSpace(rawReturn)
	if ret == "" {
		return "", nil
	}
	if !isSyntacticallySafeStudioReturnPath(ret) || hasControlRune(ret) || containsPotentialSecretLiteral(ret) {
		return "", NewError(ErrorCodeInvalidInput, "unsafe return_origin path", corrID, http.StatusBadRequest, false)
	}
	stdAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).
		WithSkillStore(s.skillStore).
		WithWorkflowGraphStore(s.graphStore)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.returnResolver != nil {
		fAuth, fReg := s.returnResolver(ctx, auth, envRef)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	retAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  stdAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	env := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        "Studio",
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: auth.TenantID,
		EnvironmentRef:       envRef,
		EnvironmentTenantRef: auth.TenantID,
		ReturnOrigin:         ret,
	}, stdAuth, retAuth, reg)
	if env.Error != "" {
		return "", NewError(ErrorCodeInvalidInput, "invalid return_origin", corrID, http.StatusBadRequest, false)
	}
	if !env.ProtectedRefsVisible || env.State != contextenvelope.StateContextValid || env.ReturnOrigin != ret {
		return "", NewError(ErrorCodePermissionDenied, "unauthorized return_origin path", corrID, http.StatusForbidden, false)
	}
	return ret, nil
}

func (s *SubworkflowCompositionService) metricBucketLocked(tenantID, envID string) *SubworkflowMetrics {
	k := workflowGraphMetricKey{tenantID: strings.TrimSpace(tenantID), envID: strings.TrimSpace(envID)}
	b := s.metrics[k]
	if b == nil {
		b = &SubworkflowMetrics{}
		s.metrics[k] = b
	}
	return b
}

func (s *SubworkflowCompositionService) appendAudit(ev SubworkflowAuditEvent) {
	if s == nil {
		return
	}
	ev.ActorPrincipalID = sanitizeAuditActor(ev.ActorPrincipalID)
	ev.CorrelationID = sanitizeAuditCorrelationID(ev.CorrelationID)
	if ev.Reason != "" {
		ev.Reason = scrubAuditText(ev.Reason)
	}
	if ev.EventID == "" {
		ev.EventID = s.nextID("aud-subwf")
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.nowUTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audit = append(s.audit, ev)
	if len(s.audit) > maxInMemorySubworkflowAudit {
		s.audit = append([]SubworkflowAuditEvent(nil), s.audit[len(s.audit)-maxInMemorySubworkflowAudit:]...)
	}
}

func (s *SubworkflowCompositionService) recordValidationMetrics(tenantID, envID string, a *SubworkflowCompatibilityAssessment) {
	if s == nil || a == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.metricBucketLocked(tenantID, envID)
	b.TotalValidations++
	if a.State == SubworkflowStateIncompatible {
		b.IncompatibleRefCount++
	}
	if a.State == SubworkflowStateDeprecatedReference || a.UpdateDrift.DeprecatedReference {
		b.DeprecatedRefCount++
	}
	if a.State == SubworkflowStateRecursionInvalid || a.RecursionReport.HasCycle {
		b.RecursionCandidateCount++
	}
}

func (s *SubworkflowCompositionService) recordMutationMetrics(tenantID, envID string, provenanceComplete bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.metricBucketLocked(tenantID, envID)
	b.MutationCount++
	if provenanceComplete {
		b.ProvenanceCompleteCount++
	}
	if b.MutationCount > 0 {
		b.ProvenanceCompletenessRatio = float64(b.ProvenanceCompleteCount) / float64(b.MutationCount)
	}
}

func (s *SubworkflowCompositionService) snapshotMetrics(ctx context.Context, auth AuthContext, tenantID, envID string) SubworkflowMetrics {
	s.mu.RLock()
	var out SubworkflowMetrics
	if b := s.metrics[workflowGraphMetricKey{tenantID: tenantID, envID: envID}]; b != nil {
		out = *b
	}
	s.mu.RUnlock()
	refs, err := s.refStore.ListReferencesByTenant(ctx, tenantID)
	if err == nil {
		uniqueTargets := make(map[string]bool)
		active := 0
		exactPinned := 0
		for _, r := range refs {
			if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) {
				continue
			}
			if envID != "" && r.EnvironmentID != "" && r.EnvironmentID != envID {
				continue
			}
			active++
			uniqueTargets[r.ReferencedWorkflowID+"@"+r.PinnedVersion] = true
			if isStrictPinnedSkillSemVer(r.PinnedVersion) {
				exactPinned++
			}
		}
		out.ActiveReferenceCount = active
		out.SubworkflowReuseCount = len(uniqueTargets)
		out.ExactVersionPinnedCount = exactPinned
		if active > 0 {
			out.ExactVersionProvenanceRatio = float64(exactPinned) / float64(active)
		}
	}
	out.SilentCopyViolationCount = 0
	return out
}

func (s *SubworkflowCompositionService) filterAudit(auth AuthContext, tenantID, envID, parentWorkflowID, refID string) []SubworkflowAuditEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SubworkflowAuditEvent, 0)
	for _, ev := range s.audit {
		if ev.TenantID != tenantID {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, ev.EnvironmentID) {
			continue
		}
		if envID != "" && ev.EnvironmentID != "" && ev.EnvironmentID != envID {
			continue
		}
		if parentWorkflowID != "" && ev.ParentWorkflowID != parentWorkflowID {
			continue
		}
		if refID != "" && ev.ReferenceID != refID {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func (s *SubworkflowCompositionService) resolveWorkflowGraph(ctx context.Context, auth AuthContext, tenantID, wfID, baseVer string) (*WorkflowGraphRecord, bool) {
	if s.graphStore == nil || strings.TrimSpace(wfID) == "" {
		return nil, false
	}
	var rec *WorkflowGraphRecord
	var err error
	if strings.TrimSpace(baseVer) != "" {
		rec, err = s.graphStore.GetByVersion(ctx, tenantID, wfID, strings.TrimSpace(baseVer))
	} else {
		rec, err = s.graphStore.Get(ctx, tenantID, wfID)
	}
	if err != nil || rec == nil {
		return nil, false
	}
	if !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
		return nil, false
	}
	return rec, true
}

func envCompatibleForComposition(parentEnv, childEnv string) bool {
	if parentEnv == "" || childEnv == "" {
		return true
	}
	return parentEnv == childEnv
}

func (s *SubworkflowCompositionService) lookupPinnedToolForStep(ctx context.Context, tenantID, toolID, ver string) *ToolDefinition {
	if s.toolStore == nil || toolID == "" || ver == "" {
		return nil
	}
	if vt, ok := s.toolStore.(VersionedToolStore); ok {
		td, err := vt.GetByVersion(ctx, tenantID, toolID, ver)
		if err == nil {
			return td
		}
		return nil
	}
	td, err := s.toolStore.Get(ctx, tenantID, toolID)
	if err == nil && td != nil && td.Version.SemVer == ver {
		return td
	}
	return nil
}

func (s *SubworkflowCompositionService) lookupPinnedToolOutputContractForStep(ctx context.Context, tenantID, toolID, ver string) *ToolOutputContract {
	if s.outputContractStore == nil || toolID == "" || ver == "" {
		return nil
	}
	if vt, ok := s.outputContractStore.(VersionedToolOutputContractStore); ok {
		oc, err := vt.GetByVersion(ctx, tenantID, toolID, ver)
		if err == nil {
			return oc
		}
		return nil
	}
	oc, err := s.outputContractStore.Get(ctx, tenantID, toolID)
	if err == nil && oc != nil && oc.ToolVersion == ver {
		return oc
	}
	return nil
}

func parseStepOutputSourceRef(sourceRef string, parentGraph *WorkflowGraphRecord) (stepNodeID, outputName string, ok bool) {
	if parentGraph != nil {
		bestLen := -1
		for _, n := range parentGraph.Nodes {
			prefix := n.NodeID + "."
			if strings.HasPrefix(sourceRef, prefix) && len(n.NodeID) > bestLen {
				rest := strings.TrimSpace(sourceRef[len(prefix):])
				if rest != "" {
					stepNodeID = n.NodeID
					outputName = rest
					bestLen = len(n.NodeID)
				}
			}
		}
		if bestLen >= 0 {
			return stepNodeID, outputName, true
		}
	}
	left, right, hasDot := strings.Cut(sourceRef, ".")
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if !hasDot || left == "" || right == "" {
		return "", "", false
	}
	return left, right, true
}

func isUpstreamParentStep(parentGraph *WorkflowGraphRecord, srcNodeID, targetNodeID string) bool {
	if parentGraph == nil || srcNodeID == "" || targetNodeID == "" || srcNodeID == targetNodeID {
		return false
	}
	active := make(map[string]bool, len(parentGraph.Nodes))
	for _, n := range parentGraph.Nodes {
		if !n.Disabled {
			active[n.NodeID] = true
		}
	}
	if !active[srcNodeID] || !active[targetNodeID] {
		return false
	}
	revAdj := make(map[string][]string, len(parentGraph.Edges))
	for _, e := range parentGraph.Edges {
		if e.Disabled || !active[e.FromNodeID] || !active[e.ToNodeID] {
			continue
		}
		revAdj[e.ToNodeID] = append(revAdj[e.ToNodeID], e.FromNodeID)
	}
	visited := map[string]bool{targetNodeID: true}
	queue := []string{targetNodeID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, prev := range revAdj[cur] {
			if prev == srcNodeID {
				return true
			}
			if !visited[prev] {
				visited[prev] = true
				queue = append(queue, prev)
			}
		}
	}
	return false
}

// resolveParentStepOutput resolves a parent_source_kind="step-output" reference against the parent workflow graph
// and the upstream step's authoritative output contract (ToolOutputContract / ToolDefinition.OutputParameters,
// SkillDefinition.OutputSchema, or upstream Subworkflow WorkflowIOContractRecord.Outputs). Strictly fail-closed.
// Returns (functionalType, sensitive, guaranteedPresent, errCode, errMsg).
func (s *SubworkflowCompositionService) resolveParentStepOutput(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	parentGraph *WorkflowGraphRecord,
	ref *SubworkflowReference,
	sourceRef string,
) (FunctionalType, bool, bool, string, string) {
	if parentGraph == nil {
		return "", false, false, "missing-parent-workflow-graph", fmt.Sprintf("parent workflow graph is unavailable to resolve step-output %q", sourceRef)
	}
	stepNodeID, outputName, ok := parseStepOutputSourceRef(sourceRef, parentGraph)
	if !ok {
		return "", false, false, "invalid-step-output-ref", fmt.Sprintf("step-output source %q must use <step_node_id>.<output_name> format", sourceRef)
	}
	var srcNode *WorkflowStepNode
	for i := range parentGraph.Nodes {
		if parentGraph.Nodes[i].NodeID == stepNodeID {
			srcNode = &parentGraph.Nodes[i]
			break
		}
	}
	if srcNode == nil {
		return "", false, false, "unknown-parent-step-node", fmt.Sprintf("step-output source %q references nonexistent parent step node %q", sourceRef, stepNodeID)
	}
	if srcNode.Disabled {
		return "", false, false, "disabled-parent-step-node", fmt.Sprintf("step-output source %q references disabled parent step node %q", sourceRef, stepNodeID)
	}
	if ref.StepNodeID != "" {
		if srcNode.NodeID == ref.StepNodeID {
			return "", false, false, "self-step-output-source", fmt.Sprintf("step-output source %q cannot reference the target subworkflow step %q itself", sourceRef, ref.StepNodeID)
		}
		if !isUpstreamParentStep(parentGraph, srcNode.NodeID, ref.StepNodeID) {
			return "", false, false, "step-output-not-upstream", fmt.Sprintf("step-output source step %q is not an active upstream dependency of subworkflow step %q", srcNode.NodeID, ref.StepNodeID)
		}
	}
	if srcNode.Kind == WorkflowNodeKindCondition || srcNode.Kind == WorkflowNodeKindHumanGate {
		return "", false, false, "unsupported-step-output-source", fmt.Sprintf("parent step %q of kind %q does not declare a verifiable output contract", srcNode.NodeID, srcNode.Kind)
	}
	if srcNode.Reference == nil || strings.TrimSpace(srcNode.Reference.RefID) == "" || strings.TrimSpace(srcNode.Reference.PinnedVersion) == "" {
		return "", false, false, "unresolved-step-output-contract", fmt.Sprintf("parent step %q (%s) has no pinned canonical asset reference", srcNode.NodeID, srcNode.Kind)
	}
	refID := strings.TrimSpace(srcNode.Reference.RefID)
	pinnedVer := strings.TrimSpace(srcNode.Reference.PinnedVersion)

	switch srcNode.Kind {
	case WorkflowNodeKindTool:
		if !auth.HasPermission(PermStudioLibraryRead) {
			return "", false, false, "forbidden-step-output-source", fmt.Sprintf("caller lacks %s to verify tool step-output %q", PermStudioLibraryRead, sourceRef)
		}
		var td *ToolDefinition
		if s.toolStore != nil {
			td = s.lookupPinnedToolForStep(ctx, tenantID, refID, pinnedVer)
			if td == nil || !EnvironmentVisibleToCaller(auth, td.EnvironmentID) || !envCompatibleForComposition(parentEnv, td.EnvironmentID) {
				return "", false, false, "unresolved-step-output-contract", fmt.Sprintf("parent tool step %q (%s@%s) is unavailable in authorized scope", srcNode.NodeID, refID, pinnedVer)
			}
			if td.FunctionalState == ToolStateDisabled || td.FunctionalState == ToolStateRetiredReference {
				return "", false, false, "disabled-step-output-source", fmt.Sprintf("parent tool step %q (%s@%s) is %s", srcNode.NodeID, refID, pinnedVer, td.FunctionalState)
			}
		}
		if oc := s.lookupPinnedToolOutputContractForStep(ctx, tenantID, refID, pinnedVer); oc != nil {
			if !EnvironmentVisibleToCaller(auth, oc.EnvironmentID) || !envCompatibleForComposition(parentEnv, oc.EnvironmentID) {
				return "", false, false, "unresolved-step-output-contract", fmt.Sprintf("tool output contract for %s@%s is restricted in caller scope", refID, pinnedVer)
			}
			for _, f := range oc.Fields {
				if strings.TrimSpace(f.Name) == outputName {
					ft := NormalizeFunctionalType(f.FunctionalType)
					if !ft.IsValid() {
						return "", false, false, "invalid-step-output-type", fmt.Sprintf("tool output %q on %s@%s has invalid functional type %q", outputName, refID, pinnedVer, f.FunctionalType)
					}
					return ft, f.IsSensitive || f.Restricted || ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(f.Name), f.Required, "", ""
				}
			}
			return "", false, false, "unknown-step-output", fmt.Sprintf("tool %s@%s output contract does not declare field %q", refID, pinnedVer, outputName)
		}
		if td != nil && len(td.OutputParameters) > 0 {
			for _, op := range td.OutputParameters {
				if strings.TrimSpace(op.Name) == outputName {
					ft := NormalizeFunctionalType(op.Type)
					if !ft.IsValid() {
						return "", false, false, "invalid-step-output-type", fmt.Sprintf("tool output parameter %q on %s@%s has invalid functional type %q", outputName, refID, pinnedVer, op.Type)
					}
					return ft, ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(op.Name), op.Required || op.DefaultValue != nil, "", ""
				}
			}
			return "", false, false, "unknown-step-output", fmt.Sprintf("tool %s@%s does not declare output parameter %q", refID, pinnedVer, outputName)
		}
		return "", false, false, "missing-step-output-contract", fmt.Sprintf("parent tool step %q (%s@%s) has no registered output contract", srcNode.NodeID, refID, pinnedVer)

	case WorkflowNodeKindSkill:
		if !auth.HasPermission(PermStudioSkillRead) {
			return "", false, false, "forbidden-step-output-source", fmt.Sprintf("caller lacks %s to verify skill step-output %q", PermStudioSkillRead, sourceRef)
		}
		if s.skillStore == nil {
			return "", false, false, "missing-step-output-contract", fmt.Sprintf("skill store unavailable to verify step-output %q", sourceRef)
		}
		sk, err := s.skillStore.GetByVersion(ctx, tenantID, refID, pinnedVer)
		if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) || !envCompatibleForComposition(parentEnv, sk.EnvironmentID) {
			return "", false, false, "unresolved-step-output-contract", fmt.Sprintf("parent skill step %q (%s@%s) is unavailable in authorized scope", srcNode.NodeID, refID, pinnedVer)
		}
		if sk.FunctionalState == SkillStateDisabled || sk.FunctionalState == SkillStateRetiredReference {
			return "", false, false, "disabled-step-output-source", fmt.Sprintf("parent skill step %q (%s@%s) is %s", srcNode.NodeID, refID, pinnedVer, sk.FunctionalState)
		}
		if len(sk.OutputSchema) == 0 {
			return "", false, false, "missing-step-output-contract", fmt.Sprintf("parent skill step %q (%s@%s) declares no output schema", srcNode.NodeID, refID, pinnedVer)
		}
		for _, p := range sk.OutputSchema {
			if strings.TrimSpace(p.Name) == outputName {
				ft := NormalizeFunctionalType(p.Type)
				if !ft.IsValid() {
					return "", false, false, "invalid-step-output-type", fmt.Sprintf("skill output %q on %s@%s has invalid functional type %q", outputName, refID, pinnedVer, p.Type)
				}
				sens := ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name)
				for _, om := range sk.ConsumerOutputMappings {
					if strings.TrimSpace(om.SkillOutputName) == outputName && om.IsSensitive {
						sens = true
						break
					}
				}
				return ft, sens, p.Required || p.DefaultValue != nil, "", ""
			}
		}
		return "", false, false, "unknown-step-output", fmt.Sprintf("skill %s@%s does not declare output %q", refID, pinnedVer, outputName)

	case WorkflowNodeKindSubworkflow:
		if !auth.HasPermission(PermStudioWorkflowRead) {
			return "", false, false, "forbidden-step-output-source", fmt.Sprintf("caller lacks %s to verify subworkflow step-output %q", PermStudioWorkflowRead, sourceRef)
		}
		ug, uOK := s.resolveWorkflowGraph(ctx, auth, tenantID, refID, pinnedVer)
		if !uOK || !envCompatibleForComposition(parentEnv, ug.EnvironmentID) ||
			ug.LifecycleState == LifecycleStateRetired || ug.LifecycleState == LifecycleStateArchived {
			return "", false, false, "unresolved-step-output-contract", fmt.Sprintf("parent subworkflow step %q (%s@%s) is unavailable in authorized scope", srcNode.NodeID, refID, pinnedVer)
		}
		uc, err := s.refStore.GetContract(ctx, tenantID, refID, pinnedVer)
		if err != nil || uc == nil || !EnvironmentVisibleToCaller(auth, uc.EnvironmentID) || !envCompatibleForComposition(parentEnv, uc.EnvironmentID) ||
			uc.LifecycleState == LifecycleStateRetired || uc.LifecycleState == LifecycleStateArchived {
			return "", false, false, "missing-step-output-contract", fmt.Sprintf("parent subworkflow step %q (%s@%s) has no accessible I/O contract", srcNode.NodeID, refID, pinnedVer)
		}
		for _, p := range uc.Outputs {
			if strings.TrimSpace(p.Name) == outputName {
				ft := NormalizeFunctionalType(string(p.FunctionalType))
				if !ft.IsValid() {
					return "", false, false, "invalid-step-output-type", fmt.Sprintf("subworkflow output %q on %s@%s has invalid functional type %q", outputName, refID, pinnedVer, p.FunctionalType)
				}
				return ft, p.Sensitive || ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name), p.Required || p.HasExplicitDefault, "", ""
			}
		}
		return "", false, false, "unknown-step-output", fmt.Sprintf("subworkflow %s@%s contract does not declare output %q", refID, pinnedVer, outputName)
	}
	return "", false, false, "unsupported-step-output-source", fmt.Sprintf("parent step %q of kind %q cannot supply step-output %q", srcNode.NodeID, srcNode.Kind, sourceRef)
}

// -------------------------------------------------------------------------
// Transitive Recursion & Cycle Detection (WorkflowGraphStore + SubworkflowRefStore)
// -------------------------------------------------------------------------

type subworkflowEdge struct {
	targetWF  string
	targetVer string
	refID     string
	nodeID    string
}

type wfVerNode struct {
	wfID string
	ver  string
}

func (s *SubworkflowCompositionService) outgoingSubworkflowEdges(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	node wfVerNode,
	override *SubworkflowReference,
) ([]subworkflowEdge, []string) {
	edges := make([]subworkflowEdge, 0)
	unresolved := make([]string, 0)
	seen := make(map[string]bool)
	coveredStepTarget := make(map[string]bool)

	addEdge := func(e subworkflowEdge) {
		k := e.targetWF + "|" + e.targetVer + "|" + e.refID + "|" + e.nodeID
		if !seen[k] {
			seen[k] = true
			edges = append(edges, e)
		}
		if e.refID != "" && e.nodeID != "" {
			coveredStepTarget[e.targetWF+"|"+e.targetVer+"|"+e.nodeID] = true
		}
	}

	// 1. SubworkflowRefStore edges for node
	refs, err := s.refStore.ListReferencesByParent(ctx, tenantID, node.wfID, node.ver)
	if err == nil {
		for _, r := range refs {
			if override != nil && override.ReferenceID != "" && r.ReferenceID == override.ReferenceID {
				continue
			}
			if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) || !envCompatibleForComposition(parentEnv, r.EnvironmentID) {
				unresolved = append(unresolved, "unresolved-hop")
				continue
			}
			addEdge(subworkflowEdge{
				targetWF:  r.ReferencedWorkflowID,
				targetVer: r.PinnedVersion,
				refID:     r.ReferenceID,
				nodeID:    r.StepNodeID,
			})
		}
	}
	if override != nil && override.ParentWorkflowID == node.wfID && override.ParentBaseVersion == node.ver {
		addEdge(subworkflowEdge{
			targetWF:  override.ReferencedWorkflowID,
			targetVer: override.PinnedVersion,
			refID:     override.ReferenceID,
			nodeID:    override.StepNodeID,
		})
	}

	// 2. WorkflowGraphStore subworkflow step nodes for node (read-only)
	if g, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, node.wfID, node.ver); ok && envCompatibleForComposition(parentEnv, g.EnvironmentID) {
		for _, sn := range g.Nodes {
			if sn.Disabled || sn.Kind != WorkflowNodeKindSubworkflow || sn.Reference == nil {
				continue
			}
			tWF := strings.TrimSpace(sn.Reference.RefID)
			if tWF == "" {
				continue
			}
			tVer := strings.TrimSpace(sn.Reference.PinnedVersion)
			if tVer == "" {
				if tg, tok := s.resolveWorkflowGraph(ctx, auth, tenantID, tWF, ""); tok && envCompatibleForComposition(parentEnv, tg.EnvironmentID) {
					tVer = tg.BaseVersion
				}
			}
			if coveredStepTarget[tWF+"|"+tVer+"|"+sn.NodeID] {
				continue
			}
			addEdge(subworkflowEdge{
				targetWF:  tWF,
				targetVer: tVer,
				nodeID:    sn.NodeID,
			})
		}
	}

	sort.Slice(edges, func(i, j int) bool {
		if edges[i].targetWF != edges[j].targetWF {
			return edges[i].targetWF < edges[j].targetWF
		}
		if edges[i].targetVer != edges[j].targetVer {
			return edges[i].targetVer < edges[j].targetVer
		}
		if edges[i].refID != edges[j].refID {
			return edges[i].refID < edges[j].refID
		}
		return edges[i].nodeID < edges[j].nodeID
	})
	return edges, unresolved
}

type recursionNodeSummary struct {
	maxHeight    int
	reachableWFs map[string]bool
	hasUnres     bool
}

func (s *SubworkflowCompositionService) detectSubworkflowRecursion(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	candidate *SubworkflowReference,
) SubworkflowRecursionReport {
	report := SubworkflowRecursionReport{
		CycleKind:  "none",
		DepthLimit: maxSubworkflowRecursionDepth,
	}
	if candidate == nil {
		return report
	}

	start := wfVerNode{wfID: candidate.ParentWorkflowID, ver: candidate.ParentBaseVersion}
	target := wfVerNode{wfID: candidate.ReferencedWorkflowID, ver: candidate.PinnedVersion}
	startLabel := start.wfID + "@" + start.ver
	targetLabel := target.wfID + "@" + target.ver

	// Immediate direct self-recursion check (exact or cross-version)
	if candidate.ParentWorkflowID == candidate.ReferencedWorkflowID {
		kind := "self-recursion"
		if candidate.ParentBaseVersion != candidate.PinnedVersion {
			kind = "self-cross-version-recursion"
		}
		var offRefs, offNodes []string
		if candidate.ReferenceID != "" {
			offRefs = []string{candidate.ReferenceID}
		}
		if candidate.StepNodeID != "" {
			offNodes = []string{candidate.StepNodeID}
		}
		report.HasCycle = true
		report.CycleKind = kind
		report.MaxDepthObserved = 1
		report.Cycles = []SubworkflowRecursionCycle{{
			CycleID:               "cycle-1",
			CycleKind:             kind,
			WorkflowVersionChain:  []string{startLabel, targetLabel},
			OffendingReferenceIDs: offRefs,
			OffendingNodeIDs:      offNodes,
		}}
		return report
	}

	onStackVer := map[wfVerNode]int{start: 0}
	onStackWF := map[string]int{start.wfID: 0}
	memoSummary := map[wfVerNode]recursionNodeSummary{}
	chain := []string{startLabel}
	edgeRefs := []string{}
	edgeNodes := []string{}
	visits := 0

	appendNonEmpty := func(dst []string, v string) []string {
		if v != "" {
			return append(dst, v)
		}
		return dst
	}

	var dfs func(cur wfVerNode, depth int, viaRef, viaNode string) (bool, int, map[string]bool, bool)
	dfs = func(cur wfVerNode, depth int, viaRef, viaNode string) (bool, int, map[string]bool, bool) {
		if depth > report.MaxDepthObserved {
			report.MaxDepthObserved = depth
		}
		if depth > maxSubworkflowRecursionDepth {
			report.HasCycle = true
			if report.CycleKind == "none" {
				report.CycleKind = "depth-limit-exceeded"
			}
			report.TraversalTruncated = true
			return true, 0, nil, false
		}
		visits++
		if visits > maxSubworkflowRecursionVisits {
			report.HasCycle = true
			if report.CycleKind == "none" {
				report.CycleKind = "traversal-limit-exceeded"
			}
			report.TraversalTruncated = true
			return true, 0, nil, false
		}

		curLabel := cur.wfID
		if cur.ver != "" {
			curLabel += "@" + cur.ver
		}

		if idx, inVer := onStackVer[cur]; inVer {
			cycleKind := "transitive-exact-cycle"
			if len(chain)-idx <= 1 {
				cycleKind = "self-recursion"
			}
			cycChain := append([]string(nil), chain[idx:]...)
			cycChain = append(cycChain, curLabel)
			refs := appendNonEmpty(append([]string(nil), edgeRefs[idx:]...), viaRef)
			nodes := appendNonEmpty(append([]string(nil), edgeNodes[idx:]...), viaNode)
			report.HasCycle = true
			if report.CycleKind == "none" {
				report.CycleKind = cycleKind
			}
			report.Cycles = append(report.Cycles, SubworkflowRecursionCycle{
				CycleID:               fmt.Sprintf("cycle-%d", len(report.Cycles)+1),
				CycleKind:             cycleKind,
				WorkflowVersionChain:  cycChain,
				OffendingReferenceIDs: dedupeSortedStrings(refs),
				OffendingNodeIDs:      dedupeSortedStrings(nodes),
			})
			return true, 0, nil, false
		}
		if idx, inWF := onStackWF[cur.wfID]; inWF {
			cycleKind := "transitive-cross-version-cycle"
			if len(chain)-idx <= 1 {
				cycleKind = "self-cross-version-recursion"
			}
			cycChain := append([]string(nil), chain[idx:]...)
			cycChain = append(cycChain, curLabel)
			refs := appendNonEmpty(append([]string(nil), edgeRefs[idx:]...), viaRef)
			nodes := appendNonEmpty(append([]string(nil), edgeNodes[idx:]...), viaNode)
			report.HasCycle = true
			if report.CycleKind == "none" {
				report.CycleKind = cycleKind
			}
			report.Cycles = append(report.Cycles, SubworkflowRecursionCycle{
				CycleID:               fmt.Sprintf("cycle-%d", len(report.Cycles)+1),
				CycleKind:             cycleKind,
				WorkflowVersionChain:  cycChain,
				OffendingReferenceIDs: dedupeSortedStrings(refs),
				OffendingNodeIDs:      dedupeSortedStrings(nodes),
			})
			return true, 0, nil, false
		}
		if sum, cached := memoSummary[cur]; cached {
			canHitStack := false
			for wf := range sum.reachableWFs {
				if _, onS := onStackWF[wf]; onS {
					canHitStack = true
					break
				}
			}
			if !canHitStack {
				if depth+sum.maxHeight > report.MaxDepthObserved {
					report.MaxDepthObserved = depth + sum.maxHeight
				}
				if depth+sum.maxHeight > maxSubworkflowRecursionDepth {
					report.HasCycle = true
					if report.CycleKind == "none" {
						report.CycleKind = "depth-limit-exceeded"
					}
					report.TraversalTruncated = true
					return true, 0, nil, false
				}
				if sum.hasUnres {
					report.TransitiveUnresolvedRef = append(report.TransitiveUnresolvedRef, "unresolved-hop")
				}
				return false, sum.maxHeight, sum.reachableWFs, sum.hasUnres
			}
		}

		// Anti-oracle guard: verify target is visible and env-compatible BEFORE querying outgoing refs.
		childGraph, gOK := s.resolveWorkflowGraph(ctx, auth, tenantID, cur.wfID, cur.ver)
		if !gOK || !envCompatibleForComposition(parentEnv, childGraph.EnvironmentID) {
			reach := map[string]bool{cur.wfID: true}
			if depth > 1 {
				report.TransitiveUnresolvedRef = append(report.TransitiveUnresolvedRef, "unresolved-hop")
				memoSummary[cur] = recursionNodeSummary{maxHeight: 0, reachableWFs: reach, hasUnres: true}
				return false, 0, reach, true
			}
			return false, 0, reach, false
		}

		pos := len(chain)
		edgeRefPos := len(edgeRefs)
		edgeNodePos := len(edgeNodes)
		onStackVer[cur] = pos
		onStackWF[cur.wfID] = pos
		chain = append(chain, curLabel)
		edgeRefs = append(edgeRefs, viaRef)
		edgeNodes = append(edgeNodes, viaNode)

		edges, unres := s.outgoingSubworkflowEdges(ctx, auth, tenantID, parentEnv, cur, candidate)
		myHasUnres := len(unres) > 0
		if myHasUnres {
			report.TransitiveUnresolvedRef = append(report.TransitiveUnresolvedRef, unres...)
		}
		foundCycle := false
		myMaxHeight := 0
		myReach := map[string]bool{cur.wfID: true}
		for _, e := range edges {
			cCycle, cHeight, cReach, cUnres := dfs(wfVerNode{wfID: e.targetWF, ver: e.targetVer}, depth+1, e.refID, e.nodeID)
			if cCycle {
				foundCycle = true
			} else {
				if cHeight+1 > myMaxHeight {
					myMaxHeight = cHeight + 1
				}
				for wf := range cReach {
					myReach[wf] = true
				}
				if cUnres {
					myHasUnres = true
				}
			}
		}

		delete(onStackVer, cur)
		delete(onStackWF, cur.wfID)
		chain = chain[:pos]
		edgeRefs = edgeRefs[:edgeRefPos]
		edgeNodes = edgeNodes[:edgeNodePos]
		if !foundCycle && !report.TraversalTruncated {
			memoSummary[cur] = recursionNodeSummary{
				maxHeight:    myMaxHeight,
				reachableWFs: myReach,
				hasUnres:     myHasUnres,
			}
		}
		return foundCycle, myMaxHeight, myReach, myHasUnres
	}

	dfs(target, 1, candidate.ReferenceID, candidate.StepNodeID)
	if len(report.TransitiveUnresolvedRef) > 0 {
		report.TransitiveUnresolvedRef = dedupeSortedStrings(report.TransitiveUnresolvedRef)
	}
	return report
}

func dedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if tr := strings.TrimSpace(s); tr != "" && !seen[tr] {
			seen[tr] = true
			out = append(out, tr)
		}
	}
	sort.Strings(out)
	return out
}

// -------------------------------------------------------------------------
// Update Drift & Contract Diff (CAP-STD-024 §25 Given 2)
// -------------------------------------------------------------------------

func diffWorkflowContracts(
	pinnedGraph *WorkflowGraphRecord,
	pinnedContract *WorkflowIOContractRecord,
	newerGraph *WorkflowGraphRecord,
	newerContract *WorkflowIOContractRecord,
) ([]SubworkflowContractDiff, bool) {
	diffs := make([]SubworkflowContractDiff, 0)
	breaking := false

	if pinnedGraph != nil && newerGraph != nil && pinnedGraph.GraphHash != newerGraph.GraphHash {
		diffs = append(diffs, SubworkflowContractDiff{
			Dimension: "graph",
			Field:     "graph_hash",
			Kind:      "modified",
			Breaking:  false,
			Summary:   fmt.Sprintf("subworkflow graph structure changed between %s and %s", pinnedGraph.BaseVersion, newerGraph.BaseVersion),
		})
	}
	if pinnedContract != nil && newerContract != nil {
		oldIn := make(map[string]SubworkflowParamSpec, len(pinnedContract.Inputs))
		for _, p := range pinnedContract.Inputs {
			oldIn[p.Name] = p
		}
		newIn := make(map[string]SubworkflowParamSpec, len(newerContract.Inputs))
		for _, p := range newerContract.Inputs {
			newIn[p.Name] = p
		}
		for name, np := range newIn {
			op, existed := oldIn[name]
			if !existed {
				isBreak := np.Required && !np.HasExplicitDefault
				if isBreak {
					breaking = true
				}
				diffs = append(diffs, SubworkflowContractDiff{
					Dimension: "input",
					Field:     name,
					Kind:      "added",
					Breaking:  isBreak,
					Summary:   fmt.Sprintf("input %q added (required=%t)", name, np.Required),
				})
				continue
			}
			if op.FunctionalType != np.FunctionalType || (!op.Required && np.Required && !np.HasExplicitDefault) || (!op.Sensitive && np.Sensitive) {
				breaking = true
				diffs = append(diffs, SubworkflowContractDiff{
					Dimension: "input",
					Field:     name,
					Kind:      "changed",
					Breaking:  true,
					Summary:   fmt.Sprintf("input %q contract tightened (%s -> %s)", name, op.FunctionalType, np.FunctionalType),
				})
			}
		}
		for name := range oldIn {
			if _, ok := newIn[name]; !ok {
				breaking = true
				diffs = append(diffs, SubworkflowContractDiff{
					Dimension: "input",
					Field:     name,
					Kind:      "removed",
					Breaking:  true,
					Summary:   fmt.Sprintf("input %q removed in newer version", name),
				})
			}
		}

		oldOut := make(map[string]SubworkflowParamSpec, len(pinnedContract.Outputs))
		for _, p := range pinnedContract.Outputs {
			oldOut[p.Name] = p
		}
		newOut := make(map[string]SubworkflowParamSpec, len(newerContract.Outputs))
		for _, p := range newerContract.Outputs {
			newOut[p.Name] = p
		}
		for name, op := range oldOut {
			np, ok := newOut[name]
			if !ok {
				breaking = true
				diffs = append(diffs, SubworkflowContractDiff{
					Dimension: "output",
					Field:     name,
					Kind:      "removed",
					Breaking:  true,
					Summary:   fmt.Sprintf("output %q removed in newer version", name),
				})
				continue
			}
			if op.FunctionalType != np.FunctionalType || (op.Sensitive != np.Sensitive) {
				breaking = true
				diffs = append(diffs, SubworkflowContractDiff{
					Dimension: "output",
					Field:     name,
					Kind:      "changed",
					Breaking:  true,
					Summary:   fmt.Sprintf("output %q contract changed (%s -> %s)", name, op.FunctionalType, np.FunctionalType),
				})
			}
		}
	}
	sort.Slice(diffs, func(i, j int) bool {
		if diffs[i].Dimension != diffs[j].Dimension {
			return diffs[i].Dimension < diffs[j].Dimension
		}
		return diffs[i].Field < diffs[j].Field
	})
	return diffs, breaking
}

func (s *SubworkflowCompositionService) computeUpdateDrift(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	ref *SubworkflowReference,
	pinnedGraph *WorkflowGraphRecord,
	pinnedContract *WorkflowIOContractRecord,
	canReadVersionDetails bool,
) SubworkflowUpdateDrift {
	drift := SubworkflowUpdateDrift{
		PinnedVersion:            ref.PinnedVersion,
		ReproducibilityPreserved: pinnedGraph != nil,
		SilentUpgradePerformed:   false,
		NoSilentUpgrade:          true,
	}
	if pinnedGraph != nil {
		drift.PinnedLifecycleState = string(pinnedGraph.LifecycleState)
		if pinnedGraph.LifecycleState == LifecycleStateSuperseded || pinnedGraph.LifecycleState == LifecycleStateDeprecated || pinnedGraph.SupersededByVersion != "" {
			drift.DeprecatedReference = true
			if pinnedGraph.SupersededByVersion != "" {
				drift.SupersededByVersion = pinnedGraph.SupersededByVersion
			}
		}
	}
	if pinnedContract != nil {
		if pinnedContract.LifecycleState == LifecycleStateDeprecated || pinnedContract.LifecycleState == LifecycleStateSuperseded {
			drift.DeprecatedReference = true
			drift.PinnedLifecycleState = string(pinnedContract.LifecycleState)
			if pinnedContract.DeprecationReason != "" {
				drift.DeprecationReason = pinnedContract.DeprecationReason
			}
			if pinnedContract.SupersededByVersion != "" {
				drift.SupersededByVersion = pinnedContract.SupersededByVersion
			}
		}
	}
	if s.catalogStore != nil {
		if a, err := s.catalogStore.Get(ctx, tenantID, ref.ReferencedWorkflowID); err == nil && a != nil &&
			a.Type == AssetKindWorkflow && EnvironmentVisibleToCaller(auth, a.EnvironmentID) && envCompatibleForComposition(parentEnv, a.EnvironmentID) {
			if a.Version.SemVer == ref.PinnedVersion && (a.LifecycleState == LifecycleStateDeprecated || a.LifecycleState == LifecycleStateSuperseded) {
				drift.DeprecatedReference = true
			}
		}
	}

	// Collect all visible versions of ReferencedWorkflowID
	allVers := make(map[string]*WorkflowGraphRecord)
	if s.graphStore != nil {
		if vers, err := s.graphStore.ListVersions(ctx, tenantID, ref.ReferencedWorkflowID); err == nil {
			for _, v := range vers {
				if EnvironmentVisibleToCaller(auth, v.EnvironmentID) && envCompatibleForComposition(parentEnv, v.EnvironmentID) {
					allVers[v.BaseVersion] = v
				}
			}
		}
	}
	allContracts := make(map[string]*WorkflowIOContractRecord)
	if cs, err := s.refStore.ListContractsByWorkflow(ctx, tenantID, ref.ReferencedWorkflowID); err == nil {
		for _, c := range cs {
			if EnvironmentVisibleToCaller(auth, c.EnvironmentID) && envCompatibleForComposition(parentEnv, c.EnvironmentID) {
				allContracts[c.BaseVersion] = c
			}
		}
	}

	latestVer := ref.PinnedVersion
	latestSatisfying := ""
	for ver := range allVers {
		if compareStrictSemVer(ver, latestVer) > 0 {
			latestVer = ver
		}
		if ref.ConstraintMode == VersionConstraintModeConstraint && ref.VersionConstraint != "" {
			if ok, err := satisfiesSubworkflowVersionConstraint(ver, ref.VersionConstraint); err == nil && ok {
				if latestSatisfying == "" || compareStrictSemVer(ver, latestSatisfying) > 0 {
					latestSatisfying = ver
				}
			}
		}
	}
	if compareStrictSemVer(latestVer, ref.PinnedVersion) > 0 {
		drift.NewerVersionAvailable = true
	}

	if canReadVersionDetails {
		if drift.NewerVersionAvailable {
			drift.LatestAvailableVersion = latestVer
		}
		if latestSatisfying != "" {
			drift.LatestSatisfyingVersion = latestSatisfying
		}
		compareVer := drift.SupersededByVersion
		if compareVer == "" && drift.NewerVersionAvailable {
			compareVer = latestVer
		}
		if compareVer != "" && compareVer != ref.PinnedVersion {
			diffs, brk := diffWorkflowContracts(pinnedGraph, pinnedContract, allVers[compareVer], allContracts[compareVer])
			drift.CompatibilityDelta = diffs
			drift.BreakingDriftDetected = brk
			drift.ReplacementOwnerRoute = workflowDetailReturnPath(ref.ReferencedWorkflowID, compareVer)
		}
	} else {
		// Mask replacement version specifics when caller lacks PermCmdrStudioVersionRead
		drift.SupersededByVersion = ""
		drift.DeprecationReason = ""
	}
	return drift
}

// -------------------------------------------------------------------------
// Core Deterministic Compatibility Engine (6 Canonical §14 States)
// -------------------------------------------------------------------------

func (s *SubworkflowCompositionService) evaluateCompatibility(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	ref *SubworkflowReference,
	corrID string,
) SubworkflowCompatibilityAssessment {
	return s.evaluateCompatibilityInternal(ctx, auth, tenantID, parentEnv, ref, nil, corrID, true)
}

func (s *SubworkflowCompositionService) evaluateCompatibilityWithParentOverride(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	ref *SubworkflowReference,
	parentOverride *WorkflowGraphRecord,
	corrID string,
) SubworkflowCompatibilityAssessment {
	return s.evaluateCompatibilityInternal(ctx, auth, tenantID, parentEnv, ref, parentOverride, corrID, true)
}

func (s *SubworkflowCompositionService) evaluateCompatibilityInternal(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	ref *SubworkflowReference,
	parentOverride *WorkflowGraphRecord,
	corrID string,
	includeTransitive bool,
) SubworkflowCompatibilityAssessment {
	startTime := time.Now()
	a := SubworkflowCompatibilityAssessment{
		AssessmentID:                s.nextID("asm-subwf"),
		ReferenceID:                 ref.ReferenceID,
		TenantID:                    tenantID,
		EnvironmentID:               parentEnv,
		ParentWorkflowID:            ref.ParentWorkflowID,
		ParentBaseVersion:           ref.ParentBaseVersion,
		StepNodeID:                  ref.StepNodeID,
		ReferencedWorkflowID:        ref.ReferencedWorkflowID,
		PinnedVersion:               ref.PinnedVersion,
		ConstraintMode:              ref.ConstraintMode,
		VersionConstraint:           ref.VersionConstraint,
		CorrelationID:               corrID,
		AssessedAt:                  s.nowUTC(),
		ReferenceOnly:               true,
		NoSilentUpgrade:             true,
		DeploymentDeferredSTD4:      true,
		DeterministicEvaluated:      true,
		CorePathFunctionalWithAIOff: true,
	}

	canReadVersionDetails := auth.HasPermission(PermCmdrStudioVersionRead)
	var parentGraph *WorkflowGraphRecord
	var parentOK bool
	if parentOverride != nil && parentOverride.WorkflowID == ref.ParentWorkflowID && parentOverride.BaseVersion == ref.ParentBaseVersion {
		parentGraph = parentOverride
		parentOK = true
	} else {
		parentGraph, parentOK = s.resolveWorkflowGraph(ctx, auth, tenantID, ref.ParentWorkflowID, ref.ParentBaseVersion)
	}
	var parentContract *WorkflowIOContractRecord
	if parentOK {
		if pc, err := s.refStore.GetContract(ctx, tenantID, ref.ParentWorkflowID, ref.ParentBaseVersion); err == nil && pc != nil {
			if EnvironmentVisibleToCaller(auth, pc.EnvironmentID) && envCompatibleForComposition(parentEnv, pc.EnvironmentID) {
				parentContract = pc
				a.ParentContractRegistered = true
			}
		}
	}
	childGraph, childOK := s.resolveWorkflowGraph(ctx, auth, tenantID, ref.ReferencedWorkflowID, ref.PinnedVersion)
	if childOK && !envCompatibleForComposition(parentEnv, childGraph.EnvironmentID) {
		childGraph = nil
		childOK = false
	}

	var childContract *WorkflowIOContractRecord
	var liveParentState WorkflowGraphState
	if parentOK {
		liveParentState, _ = s.liveStructuralGraphEval(ctx, auth, parentGraph, corrID)
	}
	var liveChildState WorkflowGraphState
	var liveChildBlocked bool
	if childOK {
		if c, err := s.refStore.GetContract(ctx, tenantID, ref.ReferencedWorkflowID, ref.PinnedVersion); err == nil && c != nil {
			if EnvironmentVisibleToCaller(auth, c.EnvironmentID) && envCompatibleForComposition(parentEnv, c.EnvironmentID) {
				childContract = c
				a.TargetContractRegistered = true
			}
		}
		liveChildState, liveChildBlocked = s.liveStructuralGraphEval(ctx, auth, childGraph, corrID)
		a.ReferencedGraphState = liveChildState
		a.ReferencedOwnerDisplay = childGraph.Owner.DisplayName
		a.ReferencedOwnerRoute = workflowDetailReturnPath(childGraph.WorkflowID, childGraph.BaseVersion)
		if !canReadVersionDetails {
			a.RestrictedRead = true
			a.Masked = true
		}
	}

	// 1. Transitive Recursion Detection (highest precedence; run at top level)
	var recRep SubworkflowRecursionReport
	if includeTransitive {
		recRep = s.detectSubworkflowRecursion(ctx, auth, tenantID, parentEnv, ref)
	} else {
		recRep = SubworkflowRecursionReport{CycleKind: "none", DepthLimit: maxSubworkflowRecursionDepth}
	}
	a.RecursionReport = recRep

	// 2. Update Drift (always computed if target resolved so deprecation is never hidden)
	a.UpdateDrift = s.computeUpdateDrift(ctx, auth, tenantID, parentEnv, ref, childGraph, childContract, canReadVersionDetails)

	// 3. Resolution & Step Node Binding Checks
	unresolved := false
	if !parentOK {
		unresolved = true
		a.BlockReasons = append(a.BlockReasons, "parent workflow version not found in authorized scope")
	}
	if !childOK {
		unresolved = true
		a.BlockReasons = append(a.BlockReasons, "referenced subworkflow version not found or restricted in authorized scope")
		a.RestrictedRead = true
		a.Masked = true
	}
	if parentOK && ref.StepNodeID != "" {
		foundNode := false
		for _, n := range parentGraph.Nodes {
			if n.NodeID == ref.StepNodeID {
				foundNode = true
				if n.Kind != WorkflowNodeKindSubworkflow {
					unresolved = true
					a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("bound step_node_id %q has kind %q instead of subworkflow", ref.StepNodeID, n.Kind))
				} else if n.Reference != nil {
					if n.Reference.RefID != "" && n.Reference.RefID != ref.ReferencedWorkflowID {
						unresolved = true
						a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("step_node_id %q references %q which mismatches %q", ref.StepNodeID, n.Reference.RefID, ref.ReferencedWorkflowID))
					}
					if n.Reference.PinnedVersion != "" && n.Reference.PinnedVersion != ref.PinnedVersion {
						unresolved = true
						a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("step_node_id %q pins %q which mismatches %q", ref.StepNodeID, n.Reference.PinnedVersion, ref.PinnedVersion))
					}
				}
				break
			}
		}
		if !foundNode {
			unresolved = true
			a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("bound step_node_id %q does not exist in parent workflow graph", ref.StepNodeID))
		}
	}

	// 4. Version Constraint & Incompatibility Checks (CAP-STD-024 §25 Given 1 — ZERO version substitution!)
	incompatible := false
	if ref.ConstraintMode == VersionConstraintModeExact {
		a.ConstraintSatisfied = isStrictPinnedSkillSemVer(ref.PinnedVersion)
		if !a.ConstraintSatisfied {
			incompatible = true
			a.BlockReasons = append(a.BlockReasons, "pinned_version is not a valid strict SemVer")
		}
	} else {
		sat, cErr := satisfiesSubworkflowVersionConstraint(ref.PinnedVersion, ref.VersionConstraint)
		if cErr != nil || !sat {
			incompatible = true
			a.ConstraintSatisfied = false
			a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("pinned_version %s does not satisfy explicit constraint %q (no alternate version substituted)", ref.PinnedVersion, ref.VersionConstraint))
		} else {
			a.ConstraintSatisfied = true
		}
	}

	if childOK {
		// Propagate any live child structural readiness failure (empty, cycle-invalid, incomplete,
		// unreachable-candidate, all-disabled disabled-path), while retaining explicit CAP-STD-024
		// deprecated-reference handling for superseded versions.
		if liveChildBlocked && liveChildState != WorkflowGraphStateSuperseded {
			incompatible = true
			a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("referenced subworkflow graph state %q blocks readiness", liveChildState))
		}
		if childContract != nil && (childContract.LifecycleState == LifecycleStateRetired || childContract.LifecycleState == LifecycleStateArchived) {
			incompatible = true
			a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("referenced subworkflow lifecycle state %q cannot be composed", childContract.LifecycleState))
		}
		if childGraph.LifecycleState == LifecycleStateRetired || childGraph.LifecycleState == LifecycleStateArchived {
			incompatible = true
			a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("referenced subworkflow graph lifecycle state %q cannot be composed", childGraph.LifecycleState))
		}
	}

	// 5. Input / Return / Failure Mapping Contract Compatibility Checks (CAP-STD-024 §8 & §12)
	if parentOK && parentContract == nil {
		// CAP-STD-024 §8 requires the parent/subworkflow binding contract (if absent: mapping incomplete);
		// §12 requires both contracts accessible for validation. Fail closed even when no mapping uses
		// workflow-input or when a contract is intentionally empty (empty contract must still be registered).
		incompatible = true
		a.InputFindings = append(a.InputFindings, ValidationIssue{
			Field:    "parent_io_contract",
			Message:  fmt.Sprintf("parent workflow %s@%s has no registered I/O contract (CAP-STD-024 §8/§12 requires both parent and subworkflow I/O contracts to be accessible)", ref.ParentWorkflowID, ref.ParentBaseVersion),
			Severity: SeverityError,
			Code:     "missing-parent-io-contract",
		})
		a.BlockReasons = append(a.BlockReasons, "parent workflow I/O contract is unavailable; mapping incomplete")
	}
	if parentOK && parentContract != nil && (parentContract.LifecycleState == LifecycleStateRetired || parentContract.LifecycleState == LifecycleStateArchived) {
		incompatible = true
		a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("parent workflow I/O contract lifecycle state %q cannot be composed", parentContract.LifecycleState))
	}
	if childOK && childContract == nil {
		// CAP-STD-024 §8 requires the referenced I/O contract (if absent: mapping incomplete);
		// §12 requires both contracts accessible for validation. Fail closed rather than approving unverified bindings.
		incompatible = true
		a.InputFindings = append(a.InputFindings, ValidationIssue{
			Field:    "io_contract",
			Message:  fmt.Sprintf("referenced subworkflow %s@%s has no registered I/O contract (CAP-STD-024 §8/§12 requires accessible I/O contract to verify bindings)", ref.ReferencedWorkflowID, ref.PinnedVersion),
			Severity: SeverityError,
			Code:     "missing-subworkflow-io-contract",
		})
		a.BlockReasons = append(a.BlockReasons, "referenced subworkflow I/O contract is unavailable; mapping incomplete")
	}
	if childOK && childContract != nil {
		parentInSpecByName := make(map[string]SubworkflowParamSpec)
		parentOutSpecByName := make(map[string]SubworkflowParamSpec)
		if parentContract != nil {
			for _, p := range parentContract.Inputs {
				parentInSpecByName[p.Name] = p
			}
			for _, p := range parentContract.Outputs {
				parentOutSpecByName[p.Name] = p
			}
		}

		// 5a. Inputs
		inSpecByName := make(map[string]SubworkflowParamSpec, len(childContract.Inputs))
		for _, p := range childContract.Inputs {
			inSpecByName[p.Name] = p
		}
		mappedInputs := make(map[string]SubworkflowInputMapping, len(ref.InputMappings))
		for _, m := range ref.InputMappings {
			spec, exists := inSpecByName[m.TargetSubworkflowInput]
			if !exists {
				incompatible = true
				a.InputFindings = append(a.InputFindings, ValidationIssue{
					Field:    "input_mappings." + m.TargetSubworkflowInput,
					Message:  fmt.Sprintf("unknown subworkflow input %q on %s@%s", m.TargetSubworkflowInput, ref.ReferencedWorkflowID, ref.PinnedVersion),
					Severity: SeverityError,
					Code:     "unknown-subworkflow-input",
				})
				continue
			}

			effectiveParentType := m.ParentFunctionalType
			effectiveParentSensitive := m.Sensitive || m.ParentSourceKind == SubworkflowSourceSecretRef
			sourceGuaranteed := true
			switch m.ParentSourceKind {
			case SubworkflowSourceWorkflowInput:
				if parentContract == nil {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("parent workflow %s@%s has no registered I/O contract to validate workflow-input %q", ref.ParentWorkflowID, ref.ParentBaseVersion, m.ParentSourceRef),
						Severity: SeverityError,
						Code:     "missing-parent-io-contract",
					})
					continue
				}
				pSpec, pExists := parentInSpecByName[m.ParentSourceRef]
				if !pExists {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("unknown parent workflow input %q on %s@%s contract", m.ParentSourceRef, ref.ParentWorkflowID, ref.ParentBaseVersion),
						Severity: SeverityError,
						Code:     "unknown-parent-workflow-input",
					})
					continue
				}
				effectiveParentType = pSpec.FunctionalType
				effectiveParentSensitive = pSpec.Sensitive || pSpec.FunctionalType == FunctionalTypeSecretRef
				sourceGuaranteed = pSpec.Required || pSpec.HasExplicitDefault
				if NormalizeFunctionalType(string(m.ParentFunctionalType)) != NormalizeFunctionalType(string(pSpec.FunctionalType)) {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("workflow-input %q declares type %q on parent contract, mismatching claimed mapping type %q", pSpec.Name, pSpec.FunctionalType, m.ParentFunctionalType),
						Severity: SeverityError,
						Code:     "parent-input-type-mismatch",
					})
				}
				if pSpec.Sensitive && !m.Sensitive {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("sensitive parent workflow input %q cannot be bound with sensitive=false", pSpec.Name),
						Severity: SeverityError,
						Code:     "sensitive-parent-input-downgrade",
					})
				}

			case SubworkflowSourceStepOutput:
				stepFT, stepSensitive, stepGuaranteed, errCode, errMsg := s.resolveParentStepOutput(ctx, auth, tenantID, parentEnv, parentGraph, ref, m.ParentSourceRef)
				if errCode != "" {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  errMsg,
						Severity: SeverityError,
						Code:     errCode,
					})
					continue
				}
				effectiveParentType = stepFT
				effectiveParentSensitive = stepSensitive || stepFT == FunctionalTypeSecretRef
				sourceGuaranteed = stepGuaranteed
				if NormalizeFunctionalType(string(m.ParentFunctionalType)) != NormalizeFunctionalType(string(stepFT)) {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("step-output %q declares type %q, mismatching claimed mapping type %q", m.ParentSourceRef, stepFT, m.ParentFunctionalType),
						Severity: SeverityError,
						Code:     "step-output-type-mismatch",
					})
				}
				if stepSensitive && !m.Sensitive {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + m.TargetSubworkflowInput,
						Message:  fmt.Sprintf("sensitive step-output %q cannot be bound with sensitive=false", m.ParentSourceRef),
						Severity: SeverityError,
						Code:     "sensitive-step-output-downgrade",
					})
				}
			}

			if !areFunctionalTypesCompatible(effectiveParentType, spec.FunctionalType) {
				incompatible = true
				a.InputFindings = append(a.InputFindings, ValidationIssue{
					Field:    "input_mappings." + m.TargetSubworkflowInput,
					Message:  fmt.Sprintf("functional type mismatch: parent %q cannot bind to subworkflow input %q (%s)", effectiveParentType, spec.Name, spec.FunctionalType),
					Severity: SeverityError,
					Code:     "input-type-mismatch",
				})
			}
			if spec.Sensitive && !effectiveParentSensitive {
				incompatible = true
				a.InputFindings = append(a.InputFindings, ValidationIssue{
					Field:    "input_mappings." + m.TargetSubworkflowInput,
					Message:  fmt.Sprintf("sensitive subworkflow input %q requires sensitive or secret-ref parent binding", spec.Name),
					Severity: SeverityError,
					Code:     "sensitive-input-downgrade",
				})
			}
			if spec.Required && !spec.HasExplicitDefault && !sourceGuaranteed {
				incompatible = true
				a.InputFindings = append(a.InputFindings, ValidationIssue{
					Field:    "input_mappings." + m.TargetSubworkflowInput,
					Message:  fmt.Sprintf("required subworkflow input %q without explicit default cannot be bound from optional %s source %q without a guaranteed value or default", spec.Name, m.ParentSourceKind, m.ParentSourceRef),
					Severity: SeverityError,
					Code:     "optional-source-for-required-input",
				})
				continue
			}
			mappedInputs[m.TargetSubworkflowInput] = m
		}
		for _, spec := range childContract.Inputs {
			if spec.Required && !spec.HasExplicitDefault {
				if _, bound := mappedInputs[spec.Name]; !bound {
					incompatible = true
					a.InputFindings = append(a.InputFindings, ValidationIssue{
						Field:    "input_mappings." + spec.Name,
						Message:  fmt.Sprintf("required subworkflow input %q is unmapped (zero invented defaults)", spec.Name),
						Severity: SeverityError,
						Code:     "missing-required-subworkflow-input",
					})
				}
			}
		}

		// 5b. Return outputs
		outSpecByName := make(map[string]SubworkflowParamSpec, len(childContract.Outputs))
		for _, p := range childContract.Outputs {
			outSpecByName[p.Name] = p
		}
		for _, rm := range ref.ReturnMappings {
			spec, exists := outSpecByName[rm.SubworkflowOutputName]
			if !exists {
				incompatible = true
				a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
					Field:    "return_mappings." + rm.SubworkflowOutputName,
					Message:  fmt.Sprintf("unknown subworkflow output %q on %s@%s", rm.SubworkflowOutputName, ref.ReferencedWorkflowID, ref.PinnedVersion),
					Severity: SeverityError,
					Code:     "unknown-subworkflow-output",
				})
				continue
			}
			if !areFunctionalTypesCompatible(spec.FunctionalType, rm.ParentTargetFunctionalType) {
				incompatible = true
				a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
					Field:    "return_mappings." + rm.SubworkflowOutputName,
					Message:  fmt.Sprintf("return functional type mismatch: subworkflow output %q (%s) incompatible with parent target %q (%s)", spec.Name, spec.FunctionalType, rm.ParentTargetRef, rm.ParentTargetFunctionalType),
					Severity: SeverityError,
					Code:     "return-type-mismatch",
				})
			}
			if spec.Sensitive && !rm.Sensitive {
				incompatible = true
				a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
					Field:    "return_mappings." + rm.SubworkflowOutputName,
					Message:  fmt.Sprintf("sensitive subworkflow output %q cannot be mapped to non-sensitive parent target %q", spec.Name, rm.ParentTargetRef),
					Severity: SeverityError,
					Code:     "sensitive-output-downgrade",
				})
			}
			if pOut, pOutExists := parentOutSpecByName[rm.ParentTargetRef]; pOutExists {
				if NormalizeFunctionalType(string(rm.ParentTargetFunctionalType)) != NormalizeFunctionalType(string(pOut.FunctionalType)) {
					incompatible = true
					a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
						Field:    "return_mappings." + rm.SubworkflowOutputName,
						Message:  fmt.Sprintf("parent contract output %q declares type %q, mismatching claimed target type %q", pOut.Name, pOut.FunctionalType, rm.ParentTargetFunctionalType),
						Severity: SeverityError,
						Code:     "parent-output-type-mismatch",
					})
				}
				if !areFunctionalTypesCompatible(spec.FunctionalType, pOut.FunctionalType) {
					incompatible = true
					a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
						Field:    "return_mappings." + rm.SubworkflowOutputName,
						Message:  fmt.Sprintf("subworkflow output %q (%s) incompatible with parent contract output %q (%s)", spec.Name, spec.FunctionalType, pOut.Name, pOut.FunctionalType),
						Severity: SeverityError,
						Code:     "return-type-mismatch",
					})
				}
				if spec.Sensitive && !pOut.Sensitive {
					incompatible = true
					a.ReturnFindings = append(a.ReturnFindings, ValidationIssue{
						Field:    "return_mappings." + rm.SubworkflowOutputName,
						Message:  fmt.Sprintf("sensitive subworkflow output %q cannot map to non-sensitive parent contract output %q", spec.Name, pOut.Name),
						Severity: SeverityError,
						Code:     "sensitive-output-downgrade",
					})
				}
			}
		}

		// 5c. Failure propagation
		declaredFailures := make(map[string]bool, len(childContract.FailureModes))
		for _, fm := range childContract.FailureModes {
			declaredFailures[fm] = true
		}
		parentNodeSet := make(map[string]bool)
		if parentOK {
			for _, n := range parentGraph.Nodes {
				parentNodeSet[n.NodeID] = true
			}
		}
		mappedFailures := make(map[string]bool, len(ref.FailurePropagation.FailureMappings))
		for _, fm := range ref.FailurePropagation.FailureMappings {
			mappedFailures[fm.SubworkflowFailureMode] = true
			if len(declaredFailures) > 0 && !declaredFailures[fm.SubworkflowFailureMode] {
				incompatible = true
				a.FailureFindings = append(a.FailureFindings, ValidationIssue{
					Field:    "failure_propagation." + fm.SubworkflowFailureMode,
					Message:  fmt.Sprintf("unknown subworkflow failure mode %q", fm.SubworkflowFailureMode),
					Severity: SeverityError,
					Code:     "unknown-failure-mode",
				})
			}
			if fm.FallbackStepNodeID != "" && parentOK && !parentNodeSet[fm.FallbackStepNodeID] {
				incompatible = true
				a.FailureFindings = append(a.FailureFindings, ValidationIssue{
					Field:    "failure_propagation." + fm.SubworkflowFailureMode,
					Message:  fmt.Sprintf("fallback_step_node_id %q does not exist in parent workflow graph", fm.FallbackStepNodeID),
					Severity: SeverityError,
					Code:     "missing-fallback-step-node",
				})
			}
			if ref.FailurePropagation.Mode == FailurePropagationContainWithFallback && !fm.PropagateToParent && fm.FallbackStepNodeID == "" {
				incompatible = true
				a.FailureFindings = append(a.FailureFindings, ValidationIssue{
					Field:    "failure_propagation." + fm.SubworkflowFailureMode,
					Message:  fmt.Sprintf("contain-with-fallback mode requires fallback_step_node_id for contained failure %q", fm.SubworkflowFailureMode),
					Severity: SeverityError,
					Code:     "missing-fallback-step-node",
				})
			}
		}
		if !ref.FailurePropagation.DefaultPropagate {
			for _, df := range childContract.FailureModes {
				if !mappedFailures[df] {
					incompatible = true
					a.FailureFindings = append(a.FailureFindings, ValidationIssue{
						Field:    "failure_propagation." + df,
						Message:  fmt.Sprintf("declared subworkflow failure mode %q has no explicit mapping or fallback and default_propagate is false", df),
						Severity: SeverityError,
						Code:     "unmapped-failure-mode",
					})
				}
			}
		}
	}

	if len(a.InputFindings) > 0 || len(a.ReturnFindings) > 0 || len(a.FailureFindings) > 0 {
		a.BlockReasons = append(a.BlockReasons, "subworkflow I/O, return, or failure propagation contract mismatch (no alternate version substituted)")
	}

	if len(recRep.TransitiveUnresolvedRef) > 0 {
		unresolved = true
		a.BlockReasons = append(a.BlockReasons, "transitive subworkflow reference target is unresolved or restricted in authorized scope")
	}

	// 5d. Live Transitive Child Composition Evaluation (bounded O(V+E), never trusts stale stored child GraphState alone)
	if includeTransitive && childOK && !recRep.HasCycle && !recRep.TraversalTruncated {
		nestedUnres, nestedIncompat, nestedReasons := s.evaluateTransitiveChildComposition(ctx, auth, tenantID, parentEnv, childGraph, corrID)
		if nestedUnres {
			unresolved = true
		}
		if nestedIncompat {
			incompatible = true
		}
		a.BlockReasons = append(a.BlockReasons, nestedReasons...)
	}

	// 6. Canonical 6-State Strict Precedence Derivation (CAP-STD-024 §14)
	switch {
	case recRep.HasCycle || recRep.TraversalTruncated:
		a.State = SubworkflowStateRecursionInvalid
		a.Compatible = false
		a.ReadinessBlocked = true
		a.ValidForReview = false
		a.UIState = "partial"
		cycleKind := recRep.CycleKind
		if cycleKind == "" || cycleKind == "none" {
			cycleKind = "traversal-limit-exceeded"
		}
		a.BlockReasons = append(a.BlockReasons, fmt.Sprintf("invalid subworkflow recursion detected (%s)", cycleKind))
	case unresolved:
		a.State = SubworkflowStateUnresolved
		a.Compatible = false
		a.ReadinessBlocked = true
		a.ValidForReview = false
		a.UIState = "partial"
	case incompatible:
		a.State = SubworkflowStateIncompatible
		a.Compatible = false
		a.ReadinessBlocked = true
		a.ValidForReview = false
		a.UIState = "partial"
	case a.UpdateDrift.DeprecatedReference:
		a.State = SubworkflowStateDeprecatedReference
		a.Compatible = true
		a.ReadinessBlocked = !ref.AcknowledgeDeprecated
		a.ValidForReview = false
		a.UIState = "stale"
		if !ref.AcknowledgeDeprecated {
			a.BlockReasons = append(a.BlockReasons, "referenced subworkflow version is deprecated or superseded; acknowledge explicitly or migrate manually (no silent upgrade)")
		} else {
			a.Warnings = append(a.Warnings, "referenced subworkflow version is deprecated/superseded (explicitly acknowledged; pinned version preserved)")
		}
	default:
		a.Compatible = true
		a.ReadinessBlocked = false
		reviewReady := parentOK && liveParentState == WorkflowGraphStateStructurallyValid &&
			childOK && liveChildState == WorkflowGraphStateStructurallyValid &&
			!a.RestrictedRead &&
			a.ParentContractRegistered && a.TargetContractRegistered && ref.MarkedForReview &&
			strings.TrimSpace(childGraph.Owner.DisplayName) != "" &&
			!strings.EqualFold(strings.TrimSpace(childGraph.Owner.DisplayName), "unknown")
		if reviewReady {
			a.State = SubworkflowStateValidForReview
			a.ValidForReview = true
			a.UIState = "ready"
		} else {
			a.State = SubworkflowStateCompatible
			a.ValidForReview = false
			a.UIState = "ready"
			if !a.TargetContractRegistered {
				a.Warnings = append(a.Warnings, "subworkflow I/O contract not yet registered; register contract and mark for review to reach valid-for-review")
			} else if a.RestrictedRead {
				a.Warnings = append(a.Warnings, "version metadata is restricted (missing perm.cmdr-studio.version.read); cannot promote to valid-for-review")
			} else if parentOK && liveParentState != WorkflowGraphStateStructurallyValid {
				a.Warnings = append(a.Warnings, fmt.Sprintf("parent workflow graph state is %q (must be structurally-valid for review)", liveParentState))
			} else if childOK && liveChildState != WorkflowGraphStateStructurallyValid {
				a.Warnings = append(a.Warnings, fmt.Sprintf("referenced subworkflow graph state is %q (must be structurally-valid for review)", liveChildState))
			} else if !ref.MarkedForReview {
				a.Warnings = append(a.Warnings, "reference is compatible; set marked_for_review=true when ready for review handoff")
			}
		}
	}

	if a.UpdateDrift.NewerVersionAvailable {
		a.Warnings = append(a.Warnings, "newer version of referenced subworkflow is available; exact pinned version remains preserved with zero silent upgrade")
	}

	a.ValidationDurationMs = time.Since(startTime).Milliseconds()
	return a
}

// evaluateParentCompositionForGraph evaluates CAP-STD-024 composition readiness across both
// stored SubworkflowReference records and unlinked active WorkflowNodeKindSubworkflow step nodes
// so WorkflowGraphService parent validation fails closed whenever composition blocks readiness.
func (s *SubworkflowCompositionService) evaluateParentCompositionForGraph(
	ctx context.Context,
	auth AuthContext,
	rec *WorkflowGraphRecord,
	alreadyFlaggedNodes map[string]bool,
	corrID string,
) ([]SubworkflowCompatibilityAssessment, error) {
	if s == nil || rec == nil {
		return nil, nil
	}
	effEnv := strings.TrimSpace(rec.EnvironmentID)
	if effEnv == "" {
		effEnv = strings.TrimSpace(auth.EnvironmentID)
	}
	refs, err := s.refStore.ListReferencesByParent(ctx, rec.TenantID, rec.WorkflowID, rec.BaseVersion)
	if err != nil {
		return nil, err
	}
	assessments := make([]SubworkflowCompatibilityAssessment, 0, len(refs))
	coveredNodes := make(map[string]bool)
	for _, r := range refs {
		if r == nil {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) || !envCompatibleForComposition(effEnv, r.EnvironmentID) {
			continue
		}
		if r.StepNodeID != "" {
			coveredNodes[r.StepNodeID] = true
		}
		assessments = append(assessments, s.evaluateCompatibilityWithParentOverride(ctx, auth, rec.TenantID, effEnv, r, rec, corrID))
	}
	for _, n := range rec.Nodes {
		if n.Disabled || n.Kind != WorkflowNodeKindSubworkflow || n.Reference == nil {
			continue
		}
		if alreadyFlaggedNodes[n.NodeID] || coveredNodes[n.NodeID] {
			continue
		}
		tWF := strings.TrimSpace(n.Reference.RefID)
		tVer := strings.TrimSpace(n.Reference.PinnedVersion)
		if tWF == "" || tVer == "" || tWF == rec.WorkflowID {
			continue
		}
		synth := &SubworkflowReference{
			TenantID:             rec.TenantID,
			EnvironmentID:        effEnv,
			ParentWorkflowID:     rec.WorkflowID,
			ParentBaseVersion:    rec.BaseVersion,
			StepNodeID:           n.NodeID,
			ReferencedWorkflowID: tWF,
			ConstraintMode:       VersionConstraintModeExact,
			PinnedVersion:        tVer,
			FailurePropagation: SubworkflowFailurePropagation{
				Mode:             FailurePropagationPropagate,
				DefaultPropagate: true,
			},
		}
		assessments = append(assessments, s.evaluateCompatibilityWithParentOverride(ctx, auth, rec.TenantID, effEnv, synth, rec, corrID))
	}
	return assessments, nil
}

type nestedCompositionSummary struct {
	unresolved   bool
	incompatible bool
	reasons      []string
}

// evaluateTransitiveChildComposition assesses the live nested subworkflow composition rooted at
// childGraph (e.g., A->B->C) using bounded memoized traversal (O(V+E), max depth 16, max visits 512)
// so incompatible, unresolved, or unacknowledged-deprecated nested edits on B->C immediately block A
// even when B's cached GraphState was previously saved as structurally-valid.
func (s *SubworkflowCompositionService) evaluateTransitiveChildComposition(
	ctx context.Context,
	auth AuthContext,
	tenantID, parentEnv string,
	rootChild *WorkflowGraphRecord,
	corrID string,
) (bool, bool, []string) {
	if s == nil || rootChild == nil {
		return false, false, nil
	}
	memo := make(map[wfVerNode]nestedCompositionSummary)
	onStack := make(map[wfVerNode]bool)
	visits := 0

	var walk func(cur *WorkflowGraphRecord, depth int) nestedCompositionSummary
	walk = func(cur *WorkflowGraphRecord, depth int) nestedCompositionSummary {
		if cur == nil {
			return nestedCompositionSummary{}
		}
		node := wfVerNode{wfID: cur.WorkflowID, ver: cur.BaseVersion}
		if cached, ok := memo[node]; ok {
			return cached
		}
		if onStack[node] {
			return nestedCompositionSummary{}
		}
		if depth > maxSubworkflowRecursionDepth {
			return nestedCompositionSummary{
				incompatible: true,
				reasons:      []string{"nested subworkflow composition exceeds maximum nesting depth"},
			}
		}
		visits++
		if visits > maxSubworkflowRecursionVisits {
			return nestedCompositionSummary{
				incompatible: true,
				reasons:      []string{"nested subworkflow composition exceeded bounded traversal budget"},
			}
		}
		onStack[node] = true
		defer delete(onStack, node)

		var out nestedCompositionSummary
		seenReason := make(map[string]bool)
		addReason := func(r string) {
			if r != "" && !seenReason[r] {
				seenReason[r] = true
				out.reasons = append(out.reasons, r)
			}
		}

		refs, err := s.refStore.ListReferencesByParent(ctx, tenantID, cur.WorkflowID, cur.BaseVersion)
		if err != nil {
			out.incompatible = true
			addReason(fmt.Sprintf("failed to inspect nested subworkflow references on %s@%s", cur.WorkflowID, cur.BaseVersion))
			memo[node] = out
			return out
		}

		coveredNodes := make(map[string]bool)
		evalHop := func(r *SubworkflowReference) {
			if r.StepNodeID != "" {
				coveredNodes[r.StepNodeID] = true
			}

			hopAsm := s.evaluateCompatibilityInternal(ctx, auth, tenantID, parentEnv, r, cur, corrID, false)
			if hopAsm.ReadinessBlocked {
				if hopAsm.State == SubworkflowStateUnresolved {
					out.unresolved = true
				} else {
					out.incompatible = true
				}
				detail := strings.Join(hopAsm.BlockReasons, "; ")
				if detail == "" {
					detail = string(hopAsm.State)
				}
				addReason(fmt.Sprintf("nested subworkflow %s@%s -> %s@%s is %s: %s",
					cur.WorkflowID, cur.BaseVersion, r.ReferencedWorkflowID, r.PinnedVersion, hopAsm.State, detail))
			}

			nextGraph, gOK := s.resolveWorkflowGraph(ctx, auth, tenantID, r.ReferencedWorkflowID, r.PinnedVersion)
			if !gOK || !envCompatibleForComposition(parentEnv, nextGraph.EnvironmentID) {
				out.unresolved = true
				addReason("nested subworkflow target is unresolved or restricted in authorized scope")
				return
			}
			subRes := walk(nextGraph, depth+1)
			if subRes.unresolved {
				out.unresolved = true
			}
			if subRes.incompatible {
				out.incompatible = true
			}
			for _, sr := range subRes.reasons {
				addReason(sr)
			}
		}

		for _, r := range refs {
			if r == nil {
				continue
			}
			if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) || !envCompatibleForComposition(parentEnv, r.EnvironmentID) {
				out.unresolved = true
				addReason("nested subworkflow reference is outside authorized environment scope")
				continue
			}
			evalHop(r)
		}

		for _, n := range cur.Nodes {
			if n.Disabled || n.Kind != WorkflowNodeKindSubworkflow || n.Reference == nil {
				continue
			}
			if coveredNodes[n.NodeID] {
				continue
			}
			tWF := strings.TrimSpace(n.Reference.RefID)
			tVer := strings.TrimSpace(n.Reference.PinnedVersion)
			if tWF == "" || tVer == "" {
				continue
			}
			synth := &SubworkflowReference{
				TenantID:             tenantID,
				EnvironmentID:        parentEnv,
				ParentWorkflowID:     cur.WorkflowID,
				ParentBaseVersion:    cur.BaseVersion,
				StepNodeID:           n.NodeID,
				ReferencedWorkflowID: tWF,
				ConstraintMode:       VersionConstraintModeExact,
				PinnedVersion:        tVer,
				FailurePropagation: SubworkflowFailurePropagation{
					Mode:             FailurePropagationPropagate,
					DefaultPropagate: true,
				},
			}
			evalHop(synth)
		}

		memo[node] = out
		return out
	}

	res := walk(rootChild, 1)
	return res.unresolved, res.incompatible, res.reasons
}

// carryOverCompositionOnSupersede atomically stages parent-owned SubworkflowReference records and
// the workflow's I/O contract for newVer BEFORE graph supersession commits, while preserving oldVer
// intact (CAP-STD-024 §19). Returns staged=true if any composition record was staged.
func (s *SubworkflowCompositionService) carryOverCompositionOnSupersede(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, workflowID, oldVer, newVer string,
	now time.Time,
) (bool, error) {
	if s == nil || s.refStore == nil {
		return false, nil
	}
	actor := sanitizeAuditActor(auth.PrincipalID)

	var newCon *WorkflowIOContractRecord
	oldCon, conErr := s.refStore.GetContract(ctx, tenantID, workflowID, oldVer)
	if conErr != nil && !errors.Is(conErr, ErrAssetNotFound) {
		return false, conErr
	}
	if conErr == nil && oldCon != nil {
		cloned := oldCon.Clone()
		cloned.BaseVersion = newVer
		cloned.LifecycleState = LifecycleStateDraft
		cloned.SupersededByVersion = ""
		cloned.DeprecationReason = ""
		cloned.Revision = 1
		cloned.CreatedBy = actor
		cloned.CreatedAt = now
		cloned.UpdatedBy = actor
		cloned.UpdatedAt = now
		if envID != "" && cloned.EnvironmentID == "" {
			cloned.EnvironmentID = envID
		}
		newCon = cloned
	}

	oldRefs, err := s.refStore.ListReferencesByParent(ctx, tenantID, workflowID, oldVer)
	if err != nil {
		return false, err
	}
	newRefs := make([]*SubworkflowReference, 0, len(oldRefs))
	for _, r := range oldRefs {
		if r == nil {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) || !envCompatibleForComposition(envID, r.EnvironmentID) {
			continue
		}
		cp := r.Clone()
		cp.ReferenceID = s.nextID("subref")
		cp.ParentBaseVersion = newVer
		cp.Revision = 1
		cp.CreatedBy = actor
		cp.CreatedAt = now
		cp.UpdatedBy = actor
		cp.UpdatedAt = now
		cp.ReferenceHash = computeSubworkflowReferenceHash(cp)
		newRefs = append(newRefs, cp)
	}
	if newCon == nil && len(newRefs) == 0 {
		return false, nil
	}
	if err := s.refStore.CarryOverParentVersion(ctx, tenantID, workflowID, newVer, newCon, newRefs); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SubworkflowCompositionService) rollbackCompositionForVersion(
	ctx context.Context,
	tenantID, workflowID, baseVersion string,
) error {
	if s == nil || s.refStore == nil {
		return nil
	}
	return s.refStore.DeleteParentVersionComposition(ctx, tenantID, workflowID, baseVersion)
}

func areFunctionalTypesCompatible(source, target FunctionalType) bool {
	s := NormalizeFunctionalType(string(source))
	t := NormalizeFunctionalType(string(target))
	if !s.IsValid() || !t.IsValid() {
		return false
	}
	if s == t {
		return true
	}
	// Integer widens deterministically to Number; all other cross-type bindings fail closed.
	return s == FunctionalTypeInteger && t == FunctionalTypeNumber
}

// -------------------------------------------------------------------------
// Public Service Operations (Class 0, Class 1, Class 2)
// -------------------------------------------------------------------------

func (s *SubworkflowCompositionService) InspectSubworkflowReference(
	ctx context.Context,
	auth AuthContext,
	req InspectSubworkflowReferenceRequest,
) (*SubworkflowInspectResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireRead(ctx, auth, req.TenantRef, req.EnvironmentID, corrID)
	if authErr != nil {
		return nil, authErr
	}
	if err := validateStoreIdentifier(strings.TrimSpace(req.ReferenceID), "reference_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid reference_id", corrID, http.StatusBadRequest, false)
	}
	ref, err := s.refStore.GetReference(ctx, tenantID, strings.TrimSpace(req.ReferenceID))
	if err != nil {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	if !EnvironmentVisibleToCaller(auth, ref.EnvironmentID) || (reqEnv != "" && ref.EnvironmentID != "" && ref.EnvironmentID != reqEnv) {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	effEnv := ref.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	assessment := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, ref, corrID)
	if !req.SkipAudit {
		s.recordValidationMetrics(tenantID, effEnv, &assessment)
		s.appendAudit(SubworkflowAuditEvent{
			Action:               "inspect-subworkflow-reference",
			TenantID:             tenantID,
			EnvironmentID:        effEnv,
			ReferenceID:          ref.ReferenceID,
			ParentWorkflowID:     ref.ParentWorkflowID,
			ParentBaseVersion:    ref.ParentBaseVersion,
			ReferencedWorkflowID: ref.ReferencedWorkflowID,
			PinnedVersion:        ref.PinnedVersion,
			ConstraintMode:       ref.ConstraintMode,
			VersionConstraint:    ref.VersionConstraint,
			StepNodeID:           ref.StepNodeID,
			MappingRefs:          collectMappingRefs(ref),
			CompatibilityState:   assessment.State,
			RecursionHasCycle:    assessment.RecursionReport.HasCycle,
			DriftDetected:        assessment.UpdateDrift.NewerVersionAvailable || assessment.UpdateDrift.DeprecatedReference,
			ActorPrincipalID:     auth.PrincipalID,
			ReturnOrigin:         retOrigin,
			CorrelationID:        corrID,
		})
	}
	return &SubworkflowInspectResult{
		Reference:                   ref,
		Assessment:                  assessment,
		AuditTrail:                  s.filterAudit(auth, tenantID, effEnv, ref.ParentWorkflowID, ref.ReferenceID),
		Metrics:                     s.snapshotMetrics(ctx, auth, tenantID, effEnv),
		ReturnOrigin:                retOrigin,
		ReferenceOnly:               true,
		CorePathFunctionalWithAIOff: true,
	}, nil
}

func (s *SubworkflowCompositionService) ListSubworkflowReferences(
	ctx context.Context,
	auth AuthContext,
	req ListSubworkflowReferencesRequest,
) (*SubworkflowListResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireRead(ctx, auth, req.TenantRef, req.EnvironmentID, corrID)
	if authErr != nil {
		return nil, authErr
	}
	parentID := strings.TrimSpace(req.ParentWorkflowID)
	if err := validateStoreIdentifier(parentID, "parent_workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid parent_workflow_id", corrID, http.StatusBadRequest, false)
	}
	parentVer := strings.TrimSpace(req.ParentBaseVersion)
	parentGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, parentID, parentVer)
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	if reqEnv != "" && parentGraph.EnvironmentID != "" && parentGraph.EnvironmentID != reqEnv {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	effEnv := parentGraph.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	if _, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID); retErr != nil {
		return nil, retErr
	}
	parentVer = parentGraph.BaseVersion

	refs, err := s.refStore.ListReferencesByParent(ctx, tenantID, parentID, parentVer)
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	visibleRefs := make([]*SubworkflowReference, 0, len(refs))
	assessments := make([]SubworkflowCompatibilityAssessment, 0, len(refs))
	for _, r := range refs {
		if !EnvironmentVisibleToCaller(auth, r.EnvironmentID) || !envCompatibleForComposition(effEnv, r.EnvironmentID) {
			continue
		}
		visibleRefs = append(visibleRefs, r)
		asm := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, r, corrID)
		assessments = append(assessments, asm)
		if !req.SkipAudit {
			s.recordValidationMetrics(tenantID, effEnv, &asm)
		}
	}

	consumers, _ := s.refStore.ListConsumersOfSubworkflow(ctx, tenantID, parentID, "")
	visibleConsumers := make([]*SubworkflowReference, 0)
	filteredConsumers := 0
	for _, c := range consumers {
		if !EnvironmentVisibleToCaller(auth, c.EnvironmentID) || !envCompatibleForComposition(effEnv, c.EnvironmentID) {
			filteredConsumers++
			continue
		}
		visibleConsumers = append(visibleConsumers, c)
	}

	var ownContract *WorkflowIOContractRecord
	if c, cErr := s.refStore.GetContract(ctx, tenantID, parentID, parentVer); cErr == nil && c != nil {
		if EnvironmentVisibleToCaller(auth, c.EnvironmentID) && envCompatibleForComposition(effEnv, c.EnvironmentID) {
			ownContract = c
		}
	}

	uiState := "empty"
	if len(visibleRefs) > 0 {
		uiState = "ready"
		for _, asm := range assessments {
			if asm.UIState == "partial" {
				uiState = "partial"
				break
			}
			if asm.UIState == "stale" && uiState != "partial" {
				uiState = "stale"
			}
		}
	}
	return &SubworkflowListResult{
		ParentWorkflowID:            parentID,
		ParentBaseVersion:           parentVer,
		Contract:                    ownContract,
		References:                  visibleRefs,
		Assessments:                 assessments,
		InboundConsumers:            visibleConsumers,
		PermissionFilteredConsumers: filteredConsumers,
		Metrics:                     s.snapshotMetrics(ctx, auth, tenantID, effEnv),
		AuditTrail:                  s.filterAudit(auth, tenantID, effEnv, parentID, ""),
		UIState:                     uiState,
		ReferenceOnly:               true,
	}, nil
}

// SelectReusableSubworkflows implements CAP-STD-024 §25 Given 3 (deterministic AI-off manual Library
// selection plus compatibility/recursion pre-checks without copying or auto-upgrading).
func (s *SubworkflowCompositionService) SelectReusableSubworkflows(
	ctx context.Context,
	auth AuthContext,
	req SelectReusableSubworkflowsRequest,
) (*SubworkflowCandidatesResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireRead(ctx, auth, req.TenantRef, req.EnvironmentID, corrID)
	if authErr != nil {
		return nil, authErr
	}
	parentID := strings.TrimSpace(req.ParentWorkflowID)
	if err := validateStoreIdentifier(parentID, "parent_workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid parent_workflow_id", corrID, http.StatusBadRequest, false)
	}
	parentGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, parentID, strings.TrimSpace(req.ParentBaseVersion))
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	if reqEnv != "" && parentGraph.EnvironmentID != "" && parentGraph.EnvironmentID != reqEnv {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	effEnv := parentGraph.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	if _, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID); retErr != nil {
		return nil, retErr
	}
	if err := validateSubworkflowCleanText(req.Query, "query", 128); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	constraint := strings.TrimSpace(req.VersionConstraint)
	if constraint != "" {
		if _, err := parseSubworkflowVersionConstraint(constraint); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
	}

	graphs, err := s.graphStore.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	qLower := strings.ToLower(strings.TrimSpace(req.Query))
	candidates := make([]SubworkflowCandidate, 0)
	for _, latest := range graphs {
		vers, vErr := s.graphStore.ListVersions(ctx, tenantID, latest.WorkflowID)
		if vErr != nil {
			continue
		}
		for _, g := range vers {
			if !EnvironmentVisibleToCaller(auth, g.EnvironmentID) || !envCompatibleForComposition(effEnv, g.EnvironmentID) {
				continue
			}
			if qLower != "" && !strings.Contains(strings.ToLower(g.WorkflowID), qLower) && !strings.Contains(strings.ToLower(g.DisplayName), qLower) {
				continue
			}
			var contract *WorkflowIOContractRecord
			if c, err := s.refStore.GetContract(ctx, tenantID, g.WorkflowID, g.BaseVersion); err == nil && c != nil {
				if EnvironmentVisibleToCaller(auth, c.EnvironmentID) && envCompatibleForComposition(effEnv, c.EnvironmentID) {
					contract = c
				}
			}
			effLifecycle := g.LifecycleState
			if contract != nil && (contract.LifecycleState == LifecycleStateDeprecated || contract.LifecycleState == LifecycleStateSuperseded || contract.LifecycleState == LifecycleStateRetired || contract.LifecycleState == LifecycleStateArchived) {
				effLifecycle = contract.LifecycleState
			}
			isDeprecated := effLifecycle == LifecycleStateDeprecated || effLifecycle == LifecycleStateSuperseded
			if isDeprecated && !req.IncludeDeprecated {
				continue
			}
			constraintOK := true
			if constraint != "" {
				sat, sErr := satisfiesSubworkflowVersionConstraint(g.BaseVersion, constraint)
				constraintOK = sErr == nil && sat
			}
			probeRef := &SubworkflowReference{
				TenantID:             tenantID,
				EnvironmentID:        effEnv,
				ParentWorkflowID:     parentGraph.WorkflowID,
				ParentBaseVersion:    parentGraph.BaseVersion,
				ReferencedWorkflowID: g.WorkflowID,
				ConstraintMode:       VersionConstraintModeExact,
				PinnedVersion:        g.BaseVersion,
				FailurePropagation:   SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, DefaultPropagate: true},
			}
			if constraint != "" {
				probeRef.ConstraintMode = VersionConstraintModeConstraint
				probeRef.VersionConstraint = constraint
			}
			asm := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, probeRef, corrID)
			cand := SubworkflowCandidate{
				WorkflowID:          g.WorkflowID,
				DisplayName:         g.DisplayName,
				BaseVersion:         g.BaseVersion,
				GraphState:          g.GraphState,
				LifecycleState:      effLifecycle,
				OwnerDisplay:        g.Owner.DisplayName,
				OwnerRoute:          workflowDetailReturnPath(g.WorkflowID, g.BaseVersion),
				ContractRegistered:  contract != nil,
				PreliminaryState:    asm.State,
				RecursionBlocked:    asm.RecursionReport.HasCycle,
				Deprecated:          isDeprecated,
				ConstraintSatisfied: constraintOK,
				ReproducibilityNote: "Pinned by exact version reference only; zero copy and zero silent upgrade",
			}
			if contract != nil {
				cand.InputCount = len(contract.Inputs)
				cand.OutputCount = len(contract.Outputs)
				cand.FailureModes = append([]string(nil), contract.FailureModes...)
			}
			candidates = append(candidates, cand)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].WorkflowID != candidates[j].WorkflowID {
			return candidates[i].WorkflowID < candidates[j].WorkflowID
		}
		return compareStrictSemVer(candidates[i].BaseVersion, candidates[j].BaseVersion) > 0
	})
	uiState := "ready"
	if len(candidates) == 0 {
		uiState = "empty"
	}
	return &SubworkflowCandidatesResult{
		ParentWorkflowID:            parentGraph.WorkflowID,
		ParentBaseVersion:           parentGraph.BaseVersion,
		Candidates:                  candidates,
		TotalVisible:                len(candidates),
		UIState:                     uiState,
		CorrelationID:               corrID,
		ReferenceOnly:               true,
		DeterministicEvaluated:      true,
		CorePathFunctionalWithAIOff: true,
	}, nil
}

// ValidateSubworkflowReference performs Class 1 deterministic compatibility, recursion, and drift validation.
func (s *SubworkflowCompositionService) ValidateSubworkflowReference(
	ctx context.Context,
	auth AuthContext,
	req ValidateSubworkflowReferenceRequest,
) (*SubworkflowCompatibilityAssessment, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireRead(ctx, auth, req.TenantRef, req.EnvironmentID, corrID)
	if authErr != nil {
		return nil, authErr
	}
	var candidate *SubworkflowReference
	effEnv := reqEnv
	if strings.TrimSpace(req.ReferenceID) != "" && strings.TrimSpace(req.ReferencedWorkflowID) == "" {
		if err := validateStoreIdentifier(strings.TrimSpace(req.ReferenceID), "reference_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid reference_id", corrID, http.StatusBadRequest, false)
		}
		existing, err := s.refStore.GetReference(ctx, tenantID, strings.TrimSpace(req.ReferenceID))
		if err != nil {
			return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
		}
		if !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) || (reqEnv != "" && existing.EnvironmentID != "" && existing.EnvironmentID != reqEnv) {
			return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
		}
		candidate = existing
		if existing.EnvironmentID != "" {
			effEnv = existing.EnvironmentID
		}
	} else {
		parentID := strings.TrimSpace(req.ParentWorkflowID)
		refID := strings.TrimSpace(req.ReferencedWorkflowID)
		if err := validateStoreIdentifier(parentID, "parent_workflow_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid parent_workflow_id", corrID, http.StatusBadRequest, false)
		}
		if err := validateStoreIdentifier(refID, "referenced_workflow_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid referenced_workflow_id", corrID, http.StatusBadRequest, false)
		}
		parentVer := strings.TrimSpace(req.ParentBaseVersion)
		if pg, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, parentID, parentVer); ok {
			parentVer = pg.BaseVersion
			if pg.EnvironmentID != "" {
				effEnv = pg.EnvironmentID
			}
		} else if !isStrictPinnedSkillSemVer(parentVer) {
			return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
		}
		pinned := strings.TrimSpace(req.PinnedVersion)
		if !isStrictPinnedSkillSemVer(pinned) {
			return nil, NewError(ErrorCodeInvalidInput, "pinned_version must be strict SemVer", corrID, http.StatusBadRequest, false)
		}
		mode := req.ConstraintMode
		if mode == "" {
			if strings.TrimSpace(req.VersionConstraint) != "" {
				mode = VersionConstraintModeConstraint
			} else {
				mode = VersionConstraintModeExact
			}
		}
		if !mode.IsValid() {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraint_mode", corrID, http.StatusBadRequest, false)
		}
		vCons := strings.TrimSpace(req.VersionConstraint)
		if mode == VersionConstraintModeConstraint {
			if _, err := parseSubworkflowVersionConstraint(vCons); err != nil {
				return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
			}
		} else if vCons != "" && vCons != "="+pinned {
			return nil, NewError(ErrorCodeInvalidInput, "exact constraint_mode forbids non-matching version_constraint", corrID, http.StatusBadRequest, false)
		}
		inMaps, err := normalizeAndValidateInputMappings(req.InputMappings)
		if err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		retMaps, err := normalizeAndValidateReturnMappings(req.ReturnMappings)
		if err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		var fpIn SubworkflowFailurePropagation
		if req.FailurePropagation != nil {
			fpIn = *req.FailurePropagation
		}
		fp, err := normalizeAndValidateFailurePropagation(fpIn)
		if err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		stepID := strings.TrimSpace(req.StepNodeID)
		if stepID != "" {
			if err := validateStoreIdentifier(stepID, "step_node_id"); err != nil {
				return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
			}
		}
		candidate = &SubworkflowReference{
			ReferenceID:           strings.TrimSpace(req.ReferenceID),
			TenantID:              tenantID,
			EnvironmentID:         effEnv,
			ParentWorkflowID:      parentID,
			ParentBaseVersion:     parentVer,
			StepNodeID:            stepID,
			ReferencedWorkflowID:  refID,
			ConstraintMode:        mode,
			PinnedVersion:         pinned,
			VersionConstraint:     vCons,
			InputMappings:         inMaps,
			ReturnMappings:        retMaps,
			FailurePropagation:    fp,
			AcknowledgeDeprecated: req.AcknowledgeDeprecated,
			MarkedForReview:       req.MarkedForReview,
		}
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	asm := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, candidate, corrID)
	s.recordValidationMetrics(tenantID, effEnv, &asm)
	s.appendAudit(SubworkflowAuditEvent{
		Action:               "validate-subworkflow-reference",
		TenantID:             tenantID,
		EnvironmentID:        effEnv,
		ReferenceID:          candidate.ReferenceID,
		ParentWorkflowID:     candidate.ParentWorkflowID,
		ParentBaseVersion:    candidate.ParentBaseVersion,
		ReferencedWorkflowID: candidate.ReferencedWorkflowID,
		PinnedVersion:        candidate.PinnedVersion,
		ConstraintMode:       candidate.ConstraintMode,
		VersionConstraint:    candidate.VersionConstraint,
		StepNodeID:           candidate.StepNodeID,
		MappingRefs:          collectMappingRefs(candidate),
		CompatibilityState:   asm.State,
		RecursionHasCycle:    asm.RecursionReport.HasCycle,
		DriftDetected:        asm.UpdateDrift.NewerVersionAvailable || asm.UpdateDrift.DeprecatedReference,
		ActorPrincipalID:     auth.PrincipalID,
		ReturnOrigin:         retOrigin,
		CorrelationID:        corrID,
	})
	return &asm, nil
}

// AddSubworkflowReference creates a new Class 2 Subworkflow Reference owned strictly by the parent Workflow.
func (s *SubworkflowCompositionService) AddSubworkflowReference(
	ctx context.Context,
	auth AuthContext,
	req AddSubworkflowReferenceRequest,
) (*SubworkflowMutationResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if req.CopySubworkflow {
		return nil, NewError(ErrorCodeInvalidInput, "silent or automatic copying of referenced subworkflows is forbidden (CAP-STD-024 §1/§4)", corrID, http.StatusBadRequest, false)
	}
	if req.AutoUpgrade {
		return nil, NewError(ErrorCodeInvalidInput, "automatic silent version upgrade of referenced subworkflows is forbidden (CAP-STD-024 §2/§25)", corrID, http.StatusBadRequest, false)
	}
	tenantID, reqEnv, authErr := s.requireManage(ctx, auth, req.TenantRef, req.EnvironmentID, corrID, false)
	if authErr != nil {
		return nil, authErr
	}
	parentID := strings.TrimSpace(req.ParentWorkflowID)
	refWF := strings.TrimSpace(req.ReferencedWorkflowID)
	if err := validateStoreIdentifier(parentID, "parent_workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	if err := validateStoreIdentifier(refWF, "referenced_workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	parentGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, parentID, strings.TrimSpace(req.ParentBaseVersion))
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	if reqEnv != "" && parentGraph.EnvironmentID != "" && parentGraph.EnvironmentID != reqEnv {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	if parentGraph.LifecycleState == LifecycleStateSuperseded {
		return nil, NewImmutableAssetMutationError(parentGraph.WorkflowID, "add-subworkflow-reference", corrID)
	}
	effEnv := parentGraph.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required for subworkflow reference mutation", corrID, http.StatusBadRequest, false)
	}
	if err := validateSubworkflowCleanText(reason, "reason", 512); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	pinned := strings.TrimSpace(req.PinnedVersion)
	if !isStrictPinnedSkillSemVer(pinned) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned_version must be strict SemVer", corrID, http.StatusBadRequest, false)
	}
	mode := req.ConstraintMode
	if mode == "" {
		if strings.TrimSpace(req.VersionConstraint) != "" {
			mode = VersionConstraintModeConstraint
		} else {
			mode = VersionConstraintModeExact
		}
	}
	if !mode.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid constraint_mode", corrID, http.StatusBadRequest, false)
	}
	vCons := strings.TrimSpace(req.VersionConstraint)
	if mode == VersionConstraintModeConstraint {
		if _, err := parseSubworkflowVersionConstraint(vCons); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
	} else if vCons != "" && vCons != "="+pinned {
		return nil, NewError(ErrorCodeInvalidInput, "exact constraint_mode forbids non-matching version_constraint", corrID, http.StatusBadRequest, false)
	}
	stepNodeID := strings.TrimSpace(req.StepNodeID)
	if stepNodeID != "" {
		if err := validateStoreIdentifier(stepNodeID, "step_node_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
	}
	inMaps, err := normalizeAndValidateInputMappings(req.InputMappings)
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	retMaps, err := normalizeAndValidateReturnMappings(req.ReturnMappings)
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	fp, err := normalizeAndValidateFailurePropagation(req.FailurePropagation)
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	refID := strings.TrimSpace(req.ReferenceID)
	if refID == "" {
		refID = s.nextID("subref")
	} else if err := validateStoreIdentifier(refID, "reference_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}

	now := s.nowUTC()
	ref := &SubworkflowReference{
		ReferenceID:            refID,
		TenantID:               tenantID,
		EnvironmentID:          effEnv,
		ParentWorkflowID:       parentGraph.WorkflowID,
		ParentBaseVersion:      parentGraph.BaseVersion,
		StepNodeID:             stepNodeID,
		ReferencedWorkflowID:   refWF,
		ConstraintMode:         mode,
		PinnedVersion:          pinned,
		VersionConstraint:      vCons,
		ReferencedOwnerProduct: "CMDR Studio",
		InputMappings:          inMaps,
		ReturnMappings:         retMaps,
		FailurePropagation:     fp,
		AcknowledgeDeprecated:  req.AcknowledgeDeprecated,
		MarkedForReview:        req.MarkedForReview,
		Reason:                 reason,
		ReturnOrigin:           retOrigin,
		Revision:               1,
		CreatedBy:              sanitizeAuditActor(auth.PrincipalID),
		CreatedAt:              now,
		UpdatedBy:              sanitizeAuditActor(auth.PrincipalID),
		UpdatedAt:              now,
		CorrelationID:          corrID,
		ReferenceOnly:          true,
		NoSilentUpgrade:        true,
		DeploymentDeferredSTD4: true,
	}
	ref.ReferenceHash = computeSubworkflowReferenceHash(ref)
	if err := s.refStore.CreateReference(ctx, ref); err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	asm := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, ref, corrID)
	s.recordValidationMetrics(tenantID, effEnv, &asm)
	s.recordMutationMetrics(tenantID, effEnv, reason != "" && corrID != "")
	ev := SubworkflowAuditEvent{
		EventID:              s.nextID("aud-subwf"),
		Action:               "add-subworkflow-reference",
		TenantID:             tenantID,
		EnvironmentID:        effEnv,
		ReferenceID:          ref.ReferenceID,
		ParentWorkflowID:     ref.ParentWorkflowID,
		ParentBaseVersion:    ref.ParentBaseVersion,
		ReferencedWorkflowID: ref.ReferencedWorkflowID,
		PinnedVersion:        ref.PinnedVersion,
		ConstraintMode:       ref.ConstraintMode,
		VersionConstraint:    ref.VersionConstraint,
		StepNodeID:           ref.StepNodeID,
		MappingRefs:          collectMappingRefs(ref),
		CompatibilityState:   asm.State,
		RecursionHasCycle:    asm.RecursionReport.HasCycle,
		DriftDetected:        asm.UpdateDrift.NewerVersionAvailable || asm.UpdateDrift.DeprecatedReference,
		ActorPrincipalID:     auth.PrincipalID,
		Reason:               reason,
		ReturnOrigin:         retOrigin,
		CorrelationID:        corrID,
		Timestamp:            now,
	}
	s.appendAudit(ev)
	return &SubworkflowMutationResult{
		Reference:  ref,
		Assessment: &asm,
		AuditEvent: ev,
	}, nil
}

// UpdateSubworkflowReference updates an existing Class 2 Subworkflow Reference with CAS protection.
func (s *SubworkflowCompositionService) UpdateSubworkflowReference(
	ctx context.Context,
	auth AuthContext,
	req UpdateSubworkflowReferenceRequest,
) (*SubworkflowMutationResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if req.CopySubworkflow {
		return nil, NewError(ErrorCodeInvalidInput, "silent or automatic copying of referenced subworkflows is forbidden (CAP-STD-024 §1/§4)", corrID, http.StatusBadRequest, false)
	}
	if req.AutoUpgrade {
		return nil, NewError(ErrorCodeInvalidInput, "automatic silent version upgrade of referenced subworkflows is forbidden (CAP-STD-024 §2/§25)", corrID, http.StatusBadRequest, false)
	}
	tenantID, reqEnv, authErr := s.requireManage(ctx, auth, req.TenantRef, req.EnvironmentID, corrID, false)
	if authErr != nil {
		return nil, authErr
	}
	refID := strings.TrimSpace(req.ReferenceID)
	if err := validateStoreIdentifier(refID, "reference_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeConcurrencyConflict, "expected_revision > 0 is required", corrID, http.StatusConflict, false)
	}
	existing, err := s.refStore.GetReference(ctx, tenantID, refID)
	if err != nil {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	if !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) || (reqEnv != "" && existing.EnvironmentID != "" && existing.EnvironmentID != reqEnv) {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	parentGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, existing.ParentWorkflowID, existing.ParentBaseVersion)
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "parent workflow not found", corrID, http.StatusNotFound, false)
	}
	if parentGraph.LifecycleState == LifecycleStateSuperseded {
		return nil, NewImmutableAssetMutationError(parentGraph.WorkflowID, "update-subworkflow-reference", corrID)
	}
	effEnv := existing.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required for subworkflow reference update", corrID, http.StatusBadRequest, false)
	}
	if err := validateSubworkflowCleanText(reason, "reason", 512); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}

	next := existing.Clone()
	if req.StepNodeID != nil {
		sn := strings.TrimSpace(*req.StepNodeID)
		if sn != "" {
			if err := validateStoreIdentifier(sn, "step_node_id"); err != nil {
				return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
			}
		}
		next.StepNodeID = sn
	}
	if strings.TrimSpace(req.ReferencedWorkflowID) != "" {
		rw := strings.TrimSpace(req.ReferencedWorkflowID)
		if err := validateStoreIdentifier(rw, "referenced_workflow_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		next.ReferencedWorkflowID = rw
	}
	if strings.TrimSpace(req.PinnedVersion) != "" {
		pv := strings.TrimSpace(req.PinnedVersion)
		if !isStrictPinnedSkillSemVer(pv) {
			return nil, NewError(ErrorCodeInvalidInput, "pinned_version must be strict SemVer", corrID, http.StatusBadRequest, false)
		}
		next.PinnedVersion = pv
	}
	if req.ConstraintMode != "" {
		if !req.ConstraintMode.IsValid() {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraint_mode", corrID, http.StatusBadRequest, false)
		}
		next.ConstraintMode = req.ConstraintMode
	}
	if req.VersionConstraint != nil {
		next.VersionConstraint = strings.TrimSpace(*req.VersionConstraint)
	}
	if next.ConstraintMode == VersionConstraintModeExact {
		if next.VersionConstraint != "" && next.VersionConstraint != "="+next.PinnedVersion {
			next.VersionConstraint = ""
		}
	} else {
		if _, err := parseSubworkflowVersionConstraint(next.VersionConstraint); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
	}
	if req.ClearInputMappings {
		next.InputMappings = nil
	} else if req.InputMappings != nil {
		if len(req.InputMappings) == 0 {
			next.InputMappings = nil
		} else {
			inMaps, err := normalizeAndValidateInputMappings(req.InputMappings)
			if err != nil {
				return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
			}
			next.InputMappings = inMaps
		}
	}
	if req.ClearReturnMappings {
		next.ReturnMappings = nil
	} else if req.ReturnMappings != nil {
		if len(req.ReturnMappings) == 0 {
			next.ReturnMappings = nil
		} else {
			retMaps, err := normalizeAndValidateReturnMappings(req.ReturnMappings)
			if err != nil {
				return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
			}
			next.ReturnMappings = retMaps
		}
	}
	if req.FailurePropagation != nil {
		fp, err := normalizeAndValidateFailurePropagation(*req.FailurePropagation)
		if err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		next.FailurePropagation = fp
	} else if req.FailureMode != "" || req.DefaultPropagate != nil || req.PropagatePartialFailure != nil ||
		req.EscalationNote != nil || req.FailureMappings != nil || req.ClearFailureMappings {
		merged := next.FailurePropagation
		if req.FailureMode != "" {
			merged.Mode = req.FailureMode
		}
		if req.DefaultPropagate != nil {
			merged.DefaultPropagate = *req.DefaultPropagate
		}
		if req.PropagatePartialFailure != nil {
			merged.PropagatePartialFailure = *req.PropagatePartialFailure
		}
		if req.EscalationNote != nil {
			merged.EscalationNote = *req.EscalationNote
		}
		if req.ClearFailureMappings {
			merged.FailureMappings = nil
		} else if req.FailureMappings != nil {
			if len(req.FailureMappings) == 0 {
				merged.FailureMappings = nil
			} else {
				merged.FailureMappings = req.FailureMappings
			}
		}
		fp, err := normalizeAndValidateFailurePropagation(merged)
		if err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
		}
		next.FailurePropagation = fp
	}
	if req.AcknowledgeDeprecated != nil {
		next.AcknowledgeDeprecated = *req.AcknowledgeDeprecated
	}
	if req.MarkedForReview != nil {
		next.MarkedForReview = *req.MarkedForReview
	}
	now := s.nowUTC()
	next.Reason = reason
	if retOrigin != "" {
		next.ReturnOrigin = retOrigin
	}
	next.Revision = existing.Revision + 1
	next.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	next.UpdatedAt = now
	next.CorrelationID = corrID
	next.ReferenceHash = computeSubworkflowReferenceHash(next)

	if err := s.refStore.UpdateReference(ctx, next, req.ExpectedRevision); err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	asm := s.evaluateCompatibility(ctx, auth, tenantID, effEnv, next, corrID)
	s.recordValidationMetrics(tenantID, effEnv, &asm)
	s.recordMutationMetrics(tenantID, effEnv, reason != "" && corrID != "")
	ev := SubworkflowAuditEvent{
		EventID:              s.nextID("aud-subwf"),
		Action:               "update-subworkflow-reference",
		TenantID:             tenantID,
		EnvironmentID:        effEnv,
		ReferenceID:          next.ReferenceID,
		ParentWorkflowID:     next.ParentWorkflowID,
		ParentBaseVersion:    next.ParentBaseVersion,
		ReferencedWorkflowID: next.ReferencedWorkflowID,
		PinnedVersion:        next.PinnedVersion,
		ConstraintMode:       next.ConstraintMode,
		VersionConstraint:    next.VersionConstraint,
		StepNodeID:           next.StepNodeID,
		MappingRefs:          collectMappingRefs(next),
		CompatibilityState:   asm.State,
		RecursionHasCycle:    asm.RecursionReport.HasCycle,
		DriftDetected:        asm.UpdateDrift.NewerVersionAvailable || asm.UpdateDrift.DeprecatedReference,
		ActorPrincipalID:     auth.PrincipalID,
		Reason:               reason,
		ReturnOrigin:         retOrigin,
		CorrelationID:        corrID,
		Timestamp:            now,
	}
	s.appendAudit(ev)
	return &SubworkflowMutationResult{
		Reference:  next,
		Assessment: &asm,
		AuditEvent: ev,
	}, nil
}

// RemoveSubworkflowReference removes a Class 2 Subworkflow Reference without mutating the referenced Workflow.
func (s *SubworkflowCompositionService) RemoveSubworkflowReference(
	ctx context.Context,
	auth AuthContext,
	req RemoveSubworkflowReferenceRequest,
) (*SubworkflowMutationResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireManage(ctx, auth, req.TenantRef, req.EnvironmentID, corrID, false)
	if authErr != nil {
		return nil, authErr
	}
	refID := strings.TrimSpace(req.ReferenceID)
	if err := validateStoreIdentifier(refID, "reference_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeConcurrencyConflict, "expected_revision > 0 is required", corrID, http.StatusConflict, false)
	}
	existing, err := s.refStore.GetReference(ctx, tenantID, refID)
	if err != nil {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	if !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) || (reqEnv != "" && existing.EnvironmentID != "" && existing.EnvironmentID != reqEnv) {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	if parentGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, existing.ParentWorkflowID, existing.ParentBaseVersion); ok && parentGraph.LifecycleState == LifecycleStateSuperseded {
		return nil, NewImmutableAssetMutationError(parentGraph.WorkflowID, "remove-subworkflow-reference", corrID)
	}
	effEnv := existing.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required for subworkflow reference removal", corrID, http.StatusBadRequest, false)
	}
	if err := validateSubworkflowCleanText(reason, "reason", 512); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	removed, err := s.refStore.RemoveReference(ctx, tenantID, refID, req.ExpectedRevision)
	if err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	now := s.nowUTC()
	s.recordMutationMetrics(tenantID, effEnv, reason != "" && corrID != "")
	ev := SubworkflowAuditEvent{
		EventID:              s.nextID("aud-subwf"),
		Action:               "remove-subworkflow-reference",
		TenantID:             tenantID,
		EnvironmentID:        effEnv,
		ReferenceID:          removed.ReferenceID,
		ParentWorkflowID:     removed.ParentWorkflowID,
		ParentBaseVersion:    removed.ParentBaseVersion,
		ReferencedWorkflowID: removed.ReferencedWorkflowID,
		PinnedVersion:        removed.PinnedVersion,
		StepNodeID:           removed.StepNodeID,
		ActorPrincipalID:     auth.PrincipalID,
		Reason:               reason,
		ReturnOrigin:         retOrigin,
		CorrelationID:        corrID,
		Timestamp:            now,
	}
	s.appendAudit(ev)
	return &SubworkflowMutationResult{
		RemovedReferenceID: removed.ReferenceID,
		AuditEvent:         ev,
	}, nil
}

// RegisterWorkflowIOContract declares a Workflow version's functional inputs, outputs, and failure modes.
func (s *SubworkflowCompositionService) RegisterWorkflowIOContract(
	ctx context.Context,
	auth AuthContext,
	req RegisterWorkflowIOContractRequest,
) (*WorkflowIOContractResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireManage(ctx, auth, req.TenantRef, req.EnvironmentID, corrID, false)
	if authErr != nil {
		return nil, authErr
	}
	wfID := strings.TrimSpace(req.WorkflowID)
	if err := validateStoreIdentifier(wfID, "workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	wfGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, wfID, strings.TrimSpace(req.BaseVersion))
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "workflow not found", corrID, http.StatusNotFound, false)
	}
	if reqEnv != "" && wfGraph.EnvironmentID != "" && wfGraph.EnvironmentID != reqEnv {
		return nil, NewError(ErrorCodeAssetNotFound, "workflow not found", corrID, http.StatusNotFound, false)
	}
	if wfGraph.LifecycleState == LifecycleStateSuperseded {
		return nil, NewImmutableAssetMutationError(wfGraph.WorkflowID, "register-workflow-io-contract", corrID)
	}
	effEnv := wfGraph.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required", corrID, http.StatusBadRequest, false)
	}
	if err := validateSubworkflowCleanText(reason, "reason", 512); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	inputs, err := normalizeAndValidateParamSpecs(req.Inputs, "inputs")
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	outputs, err := normalizeAndValidateParamSpecs(req.Outputs, "outputs")
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	fModes, err := normalizeAndValidateFailureModes(req.FailureModes)
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}

	now := s.nowUTC()
	existing, existErr := s.refStore.GetContract(ctx, tenantID, wfGraph.WorkflowID, wfGraph.BaseVersion)
	var rec *WorkflowIOContractRecord
	var expectedRev uint64
	if existErr == nil && existing != nil {
		if existing.LifecycleState == LifecycleStateSuperseded || existing.LifecycleState == LifecycleStateDeprecated {
			return nil, NewImmutableAssetMutationError(wfGraph.WorkflowID, "register-workflow-io-contract", corrID)
		}
		expectedRev = req.ExpectedRevision
		if expectedRev == 0 {
			return nil, NewError(ErrorCodeConcurrencyConflict, "expected_revision > 0 is required to update existing contract", corrID, http.StatusConflict, false)
		}
		rec = existing.Clone()
		rec.Inputs = inputs
		rec.Outputs = outputs
		rec.FailureModes = fModes
		rec.Revision = existing.Revision + 1
		rec.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
		rec.UpdatedAt = now
	} else {
		if req.ExpectedRevision != 0 {
			return nil, NewError(ErrorCodeConcurrencyConflict, "unexpected expected_revision for new contract", corrID, http.StatusConflict, false)
		}
		rec = &WorkflowIOContractRecord{
			TenantID:       tenantID,
			EnvironmentID:  effEnv,
			WorkflowID:     wfGraph.WorkflowID,
			BaseVersion:    wfGraph.BaseVersion,
			Inputs:         inputs,
			Outputs:        outputs,
			FailureModes:   fModes,
			LifecycleState: wfGraph.LifecycleState,
			Revision:       1,
			CreatedBy:      sanitizeAuditActor(auth.PrincipalID),
			CreatedAt:      now,
			UpdatedBy:      sanitizeAuditActor(auth.PrincipalID),
			UpdatedAt:      now,
		}
	}
	if err := s.refStore.UpsertContract(ctx, rec, expectedRev); err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	impactedCount, listErr := s.countVisibleImpactedConsumers(ctx, auth, tenantID, effEnv, wfGraph.WorkflowID, wfGraph.BaseVersion)
	if listErr != nil {
		return nil, mapStudioErrToEnvelope(listErr)
	}
	s.recordMutationMetrics(tenantID, effEnv, reason != "" && corrID != "")
	ev := SubworkflowAuditEvent{
		EventID:           s.nextID("aud-subwf"),
		Action:            "register-workflow-io-contract",
		TenantID:          tenantID,
		EnvironmentID:     effEnv,
		ParentWorkflowID:  wfGraph.WorkflowID,
		ParentBaseVersion: wfGraph.BaseVersion,
		ActorPrincipalID:  auth.PrincipalID,
		Reason:            reason,
		ReturnOrigin:      retOrigin,
		CorrelationID:     corrID,
		Timestamp:         now,
	}
	s.appendAudit(ev)
	return &WorkflowIOContractResult{
		Contract:                 rec,
		ImpactedParentReferences: impactedCount,
		SilentUpgradesPerformed:  0,
		AuditEvent:               ev,
	}, nil
}

func (s *SubworkflowCompositionService) countVisibleImpactedConsumers(
	ctx context.Context,
	auth AuthContext,
	tenantID, effEnv, wfID, baseVer string,
) (int, error) {
	consumers, err := s.refStore.ListConsumersOfSubworkflow(ctx, tenantID, wfID, baseVer)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, c := range consumers {
		if EnvironmentVisibleToCaller(auth, c.EnvironmentID) && envCompatibleForComposition(effEnv, c.EnvironmentID) {
			count++
		}
	}
	return count, nil
}

// DeprecateWorkflowIOContract marks a Workflow version's contract deprecated or superseded,
// surfacing drift visibility to parent references with zero silent upgrades (CAP-STD-024 §25 Given 2).
func (s *SubworkflowCompositionService) DeprecateWorkflowIOContract(
	ctx context.Context,
	auth AuthContext,
	req DeprecateWorkflowIOContractRequest,
) (*WorkflowIOContractResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireManage(ctx, auth, req.TenantRef, req.EnvironmentID, corrID, true)
	if authErr != nil {
		return nil, authErr
	}
	wfID := strings.TrimSpace(req.WorkflowID)
	ver := strings.TrimSpace(req.BaseVersion)
	if err := validateStoreIdentifier(wfID, "workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	if !isStrictPinnedSkillSemVer(ver) {
		return nil, NewError(ErrorCodeInvalidInput, "base_version must be strict SemVer", corrID, http.StatusBadRequest, false)
	}
	wfGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, wfID, ver)
	if !ok {
		return nil, NewError(ErrorCodeAssetNotFound, "workflow version not found", corrID, http.StatusNotFound, false)
	}
	if reqEnv != "" && wfGraph.EnvironmentID != "" && wfGraph.EnvironmentID != reqEnv {
		return nil, NewError(ErrorCodeAssetNotFound, "workflow version not found", corrID, http.StatusNotFound, false)
	}
	effEnv := wfGraph.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corrID)
	if retErr != nil {
		return nil, retErr
	}
	reason := strings.TrimSpace(req.DeprecationReason)
	if reason == "" {
		return nil, NewError(ErrorCodeInvalidInput, "deprecation_reason is required", corrID, http.StatusBadRequest, false)
	}
	if err := validateSubworkflowCleanText(reason, "deprecation_reason", 512); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	supVer := strings.TrimSpace(req.SupersededByVersion)
	if supVer != "" {
		if !isStrictPinnedSkillSemVer(supVer) {
			return nil, NewError(ErrorCodeInvalidInput, "superseded_by_version must be strict SemVer", corrID, http.StatusBadRequest, false)
		}
		if compareStrictSemVer(supVer, ver) <= 0 {
			return nil, NewError(ErrorCodeInvalidInput, "superseded_by_version must be strictly higher than base_version", corrID, http.StatusBadRequest, false)
		}
	}

	now := s.nowUTC()
	existing, existErr := s.refStore.GetContract(ctx, tenantID, wfID, ver)
	var rec *WorkflowIOContractRecord
	var expectedRev uint64
	if existErr == nil && existing != nil {
		if req.ExpectedRevision == 0 {
			return nil, NewError(ErrorCodeConcurrencyConflict, "expected_revision > 0 is required", corrID, http.StatusConflict, false)
		}
		expectedRev = req.ExpectedRevision
		rec = existing.Clone()
		rec.Revision = existing.Revision + 1
		rec.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
		rec.UpdatedAt = now
	} else {
		if req.ExpectedRevision != 0 {
			return nil, NewError(ErrorCodeConcurrencyConflict, "unexpected expected_revision for new contract record", corrID, http.StatusConflict, false)
		}
		rec = &WorkflowIOContractRecord{
			TenantID:      tenantID,
			EnvironmentID: effEnv,
			WorkflowID:    wfID,
			BaseVersion:   ver,
			Revision:      1,
			CreatedBy:     sanitizeAuditActor(auth.PrincipalID),
			CreatedAt:     now,
			UpdatedBy:     sanitizeAuditActor(auth.PrincipalID),
			UpdatedAt:     now,
		}
	}
	if supVer != "" {
		rec.LifecycleState = LifecycleStateSuperseded
		rec.SupersededByVersion = supVer
	} else {
		rec.LifecycleState = LifecycleStateDeprecated
	}
	rec.DeprecationReason = reason

	if err := s.refStore.UpsertContract(ctx, rec, expectedRev); err != nil {
		return nil, mapStudioErrToEnvelope(err)
	}
	impactedCount, listErr := s.countVisibleImpactedConsumers(ctx, auth, tenantID, effEnv, wfID, ver)
	if listErr != nil {
		return nil, mapStudioErrToEnvelope(listErr)
	}
	s.recordMutationMetrics(tenantID, effEnv, reason != "" && corrID != "")
	ev := SubworkflowAuditEvent{
		EventID:           s.nextID("aud-subwf"),
		Action:            "deprecate-workflow-io-contract",
		TenantID:          tenantID,
		EnvironmentID:     effEnv,
		ParentWorkflowID:  wfID,
		ParentBaseVersion: ver,
		DriftDetected:     true,
		ActorPrincipalID:  auth.PrincipalID,
		Reason:            reason,
		ReturnOrigin:      retOrigin,
		CorrelationID:     corrID,
		Timestamp:         now,
	}
	s.appendAudit(ev)
	return &WorkflowIOContractResult{
		Contract:                 rec,
		ImpactedParentReferences: impactedCount,
		SilentUpgradesPerformed:  0,
		AuditEvent:               ev,
	}, nil
}

// OpenSubworkflowOwner navigates from a parent Workflow's Subworkflow Reference to the referenced
// Workflow's canonical owner surface carrying a live server-verified CAP-SET-004 ContextEnvelope.
func (s *SubworkflowCompositionService) OpenSubworkflowOwner(
	ctx context.Context,
	auth AuthContext,
	req OpenSubworkflowOwnerRequest,
) (*OpenSubworkflowOwnerResult, *ErrorEnvelope) {
	corrID, cErr := s.resolveCorr(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, reqEnv, authErr := s.requireRead(ctx, auth, req.TenantRef, req.EnvironmentID, corrID)
	if authErr != nil {
		return nil, authErr
	}
	refID := strings.TrimSpace(req.ReferenceID)
	if err := validateStoreIdentifier(refID, "reference_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corrID, http.StatusBadRequest, false)
	}
	ref, err := s.refStore.GetReference(ctx, tenantID, refID)
	if err != nil {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	if !EnvironmentVisibleToCaller(auth, ref.EnvironmentID) || (reqEnv != "" && ref.EnvironmentID != "" && ref.EnvironmentID != reqEnv) {
		return nil, NewError(ErrorCodeAssetNotFound, "subworkflow reference not found", corrID, http.StatusNotFound, false)
	}
	effEnv := ref.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	childGraph, ok := s.resolveWorkflowGraph(ctx, auth, tenantID, ref.ReferencedWorkflowID, ref.PinnedVersion)
	if !ok || !envCompatibleForComposition(effEnv, childGraph.EnvironmentID) {
		return nil, NewError(ErrorCodeAssetNotFound, "referenced subworkflow version not found", corrID, http.StatusNotFound, false)
	}
	rawReturn := strings.TrimSpace(req.ReturnOrigin)
	if rawReturn == "" {
		rawReturn = workflowDetailReturnPath(ref.ParentWorkflowID, ref.ParentBaseVersion)
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, rawReturn, corrID)
	if retErr != nil {
		return nil, retErr
	}
	ownerRoute := workflowDetailReturnPath(childGraph.WorkflowID, childGraph.BaseVersion)
	stdAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).
		WithSkillStore(s.skillStore).
		WithWorkflowGraphStore(s.graphStore)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.returnResolver != nil {
		fAuth, fReg := s.returnResolver(ctx, auth, effEnv)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	retAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  stdAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	env := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        "Studio",
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: childGraph.TenantID,
		EnvironmentRef:       effEnv,
		EnvironmentTenantRef: childGraph.TenantID,
		ReturnOrigin:         retOrigin,
	}, stdAuth, retAuth, reg)
	if env.Error != "" {
		return nil, NewError(ErrorCodeInvalidInput, "context envelope rejected subworkflow owner navigation", corrID, http.StatusBadRequest, false)
	}
	if !env.ProtectedRefsVisible {
		return nil, NewError(ErrorCodePermissionDenied, "subworkflow owner navigation context not authorized", corrID, http.StatusForbidden, false)
	}
	s.appendAudit(SubworkflowAuditEvent{
		Action:               "open-subworkflow-owner",
		TenantID:             tenantID,
		EnvironmentID:        effEnv,
		ReferenceID:          ref.ReferenceID,
		ParentWorkflowID:     ref.ParentWorkflowID,
		ParentBaseVersion:    ref.ParentBaseVersion,
		ReferencedWorkflowID: ref.ReferencedWorkflowID,
		PinnedVersion:        ref.PinnedVersion,
		ActorPrincipalID:     auth.PrincipalID,
		ReturnOrigin:         env.ReturnOrigin,
		CorrelationID:        corrID,
	})
	return &OpenSubworkflowOwnerResult{
		ReferenceID:          ref.ReferenceID,
		ParentWorkflowID:     ref.ParentWorkflowID,
		ParentBaseVersion:    ref.ParentBaseVersion,
		ReferencedWorkflowID: ref.ReferencedWorkflowID,
		PinnedVersion:        ref.PinnedVersion,
		OwnerProduct:         "CMDR Studio",
		OwnerSurfaceRoute:    ownerRoute,
		ReturnOrigin:         env.ReturnOrigin,
		ContextEnvelope:      &env,
		ReferenceOnly:        true,
	}, nil
}

// GetAuditTrail returns tenant/env-scoped scrubbed CAP-STD-024 §20 audit events.
func (s *SubworkflowCompositionService) GetAuditTrail(
	ctx context.Context,
	auth AuthContext,
	tenantRef, parentWorkflowID, corrID string,
) ([]SubworkflowAuditEvent, *ErrorEnvelope) {
	resolvedCorr, cErr := s.resolveCorr(corrID)
	if cErr != nil {
		return nil, cErr
	}
	tenantID, effEnv, authErr := s.requireRead(ctx, auth, tenantRef, auth.EnvironmentID, resolvedCorr)
	if authErr != nil {
		return nil, authErr
	}
	return s.filterAudit(auth, tenantID, effEnv, strings.TrimSpace(parentWorkflowID), ""), nil
}

// GetMetrics returns tenant/env-partitioned CAP-STD-024 §23 metrics.
func (s *SubworkflowCompositionService) GetMetrics(
	ctx context.Context,
	auth AuthContext,
	tenantRef, corrID string,
) (SubworkflowMetrics, *ErrorEnvelope) {
	resolvedCorr, cErr := s.resolveCorr(corrID)
	if cErr != nil {
		return SubworkflowMetrics{}, cErr
	}
	tenantID, effEnv, authErr := s.requireRead(ctx, auth, tenantRef, auth.EnvironmentID, resolvedCorr)
	if authErr != nil {
		return SubworkflowMetrics{}, authErr
	}
	return s.snapshotMetrics(ctx, auth, tenantID, effEnv), nil
}

func collectMappingRefs(ref *SubworkflowReference) []string {
	if ref == nil {
		return nil
	}
	out := make([]string, 0, len(ref.InputMappings)+len(ref.ReturnMappings)+len(ref.FailurePropagation.FailureMappings))
	for _, im := range ref.InputMappings {
		out = append(out, "in:"+im.TargetSubworkflowInput+"<-"+im.ParentSourceRef)
	}
	for _, rm := range ref.ReturnMappings {
		out = append(out, "out:"+rm.SubworkflowOutputName+"->"+rm.ParentTargetRef)
	}
	for _, fm := range ref.FailurePropagation.FailureMappings {
		out = append(out, "fail:"+fm.SubworkflowFailureMode+"->"+fm.ParentOutcomeCode)
	}
	sort.Strings(out)
	return out
}
