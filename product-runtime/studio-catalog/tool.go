// Package studiocatalog implements the genuine Go runtime for CMDR Studio Tool Definition
// and Functional Capability Contract conforming strictly to all 27 sections of CAP-STD-003,
// tenant-scope-contract.md, error-contract.md, permission-catalog.md, and REQ-PROD-006,
// REQ-PROD-016, REQ-OBJ-009, REQ-AI-002.
package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// TenantRef represents a tenant identifier string under tenant-scope-contract.md.
type TenantRef = string

// -------------------------------------------------------------------------
// CAP-STD-003 §11: Domain Models, Enums, and Value Types
// -------------------------------------------------------------------------

// ExecutionNature defines the operational nature of a Tool under CAP-STD-003 §3, §11, §25.
// Tri-modal execution classification: deterministic, ai-capable, manual.
// An ai-capable tool NEVER morphs into an Agent (REQ-AI-002).
type ExecutionNature string

const (
	ExecutionNatureDeterministic ExecutionNature = "deterministic"
	ExecutionNatureAICapable     ExecutionNature = "ai-capable"
	ExecutionNatureManual        ExecutionNature = "manual"
)

// IsValid checks if an ExecutionNature is valid.
func (en ExecutionNature) IsValid() bool {
	switch en {
	case ExecutionNatureDeterministic, ExecutionNatureAICapable, ExecutionNatureManual:
		return true
	default:
		return false
	}
}

// ToolFunctionalState represents the 6 strict functional states under CAP-STD-003 §14.
// Critical rule: States 'published' and 'deployed' must NEVER be inferred or claimed in STD-1.
type ToolFunctionalState string

const (
	ToolStateDraft              ToolFunctionalState = "draft"
	ToolStateReviewReady        ToolFunctionalState = "review-ready"
	ToolStateAvailableReference ToolFunctionalState = "available-reference"
	ToolStateDeprecated         ToolFunctionalState = "deprecated"
	ToolStateDisabled           ToolFunctionalState = "disabled"
	ToolStateSuperseded         ToolFunctionalState = "superseded"
	ToolStateRetiredReference   ToolFunctionalState = "retired-reference"
)

// IsValid checks if a ToolFunctionalState is one of the 7 canonical states (CAP-STD-003 §14 + CAP-STD-006 §14).
func (tfs ToolFunctionalState) IsValid() bool {
	switch tfs {
	case ToolStateDraft, ToolStateReviewReady, ToolStateAvailableReference,
		ToolStateDeprecated, ToolStateDisabled, ToolStateSuperseded, ToolStateRetiredReference:
		return true
	default:
		return false
	}
}

// ActionClass represents the action classification (Class 0, 1, 2, 3, 4) under action-classification.md.
type ActionClass int

const (
	ActionClass0Observation ActionClass = 0 // Read-only discovery and deep inspection
	ActionClass1Assessment  ActionClass = 1 // Deterministic no-effect contract validation
	ActionClass2Preparation ActionClass = 2 // Reversible draft authoring and mutation
	ActionClass3Effect      ActionClass = 3 // External authority required
	ActionClass4Destructive ActionClass = 4 // Heightened governance required
)

// SideEffectContext defines whether a tool causes external side-effects under CAP-STD-003 §11.
type SideEffectContext struct {
	HasSideEffects bool   `json:"has_side_effects"`
	MutationScope  string `json:"mutation_scope,omitempty"` // "read-only", "local-session", "remote-target"
	IsReversible   bool   `json:"is_reversible"`
	Description    string `json:"description,omitempty"`
}

// RuntimeAvailabilityStatus represents the decoupled availability projection under CAP-STD-003 §8, §22, §25.
// Invariant: Tool definition validity is decoupled from runtime daemon/provider availability.
// Availability starts as unverified until reported by an authoritative owner-runtime update bound strictly
// to (ToolVersion, RuntimeID, DependenciesDigest, authoritative CheckedAt/ExpiresAt) (STD-09).
type RuntimeAvailabilityStatus struct {
	IsAvailable         bool      `json:"is_available"`
	HealthStatus        string    `json:"health_status"` // "unverified", "unknown", "available", "unavailable", "partial", "stale", "degraded"
	CheckedAt           time.Time `json:"checked_at"`
	ExpiresAt           time.Time `json:"expires_at,omitempty"`
	Message             string    `json:"message,omitempty"`
	AuthoritativeSource string    `json:"authoritative_source,omitempty"`
	EvidenceRef         string    `json:"evidence_ref,omitempty"`
	ToolVersion         string    `json:"tool_version,omitempty"`
	RuntimeID           string    `json:"runtime_id,omitempty"`
	DependenciesDigest  string    `json:"dependencies_digest,omitempty"`
	ProofVersion        uint64    `json:"proof_version,omitempty"`
}

// ToolContractBoundary captures structural anti-agent boundary declarations (REQ-AI-002, CAP-STD-003 §1, §25).
// A Tool contract must stay a discrete, bounded functional capability and may never assume Agent semantics.
type ToolContractBoundary struct {
	ObjectKind             string `json:"object_kind,omitempty"` // Must be empty or "tool"
	AutonomousPlanningLoop bool   `json:"autonomous_planning_loop,omitempty"`
	SelfDirectedGoalPrompt bool   `json:"self_directed_goal_prompt,omitempty"`
	SpawnsSubagents        bool   `json:"spawns_subagents,omitempty"`
	MultiAgentTeamRole     bool   `json:"multi_agent_team_role,omitempty"`
	UnboundedRetryLoop     bool   `json:"unbounded_retry_loop,omitempty"`
}

func validateToolContractBoundary(boundary ToolContractBoundary) []ValidationIssue {
	var issues []ValidationIssue
	kind := strings.ToLower(strings.TrimSpace(boundary.ObjectKind))
	if kind != "" && kind != string(AssetKindTool) {
		issues = append(issues, ValidationIssue{
			Field:    "boundary.object_kind",
			Code:     "anti-agent-boundary-violation",
			Severity: "error",
			Message:  fmt.Sprintf("Tool contract boundary object_kind %q is invalid; must be 'tool' (REQ-AI-002).", boundary.ObjectKind),
		})
	}
	flagChecks := []struct {
		set   bool
		field string
		label string
	}{
		{boundary.AutonomousPlanningLoop, "boundary.autonomous_planning_loop", "autonomous planning loop"},
		{boundary.SelfDirectedGoalPrompt, "boundary.self_directed_goal_prompt", "self-directed goal prompt"},
		{boundary.SpawnsSubagents, "boundary.spawns_subagents", "subagent spawning"},
		{boundary.MultiAgentTeamRole, "boundary.multi_agent_team_role", "multi-agent team role"},
		{boundary.UnboundedRetryLoop, "boundary.unbounded_retry_loop", "unbounded retry loop"},
	}
	for _, fc := range flagChecks {
		if fc.set {
			issues = append(issues, ValidationIssue{
				Field:    fc.field,
				Code:     "anti-agent-boundary-violation",
				Severity: "error",
				Message:  fmt.Sprintf("Tool contract forbids structural agent capability %q (REQ-AI-002).", fc.label),
			})
		}
	}
	return issues
}

func validateRuntimeAvailabilityStatus(status RuntimeAvailabilityStatus) (RuntimeAvailabilityStatus, error) {
	normalized := status
	normalized.HealthStatus = strings.ToLower(strings.TrimSpace(status.HealthStatus))
	normalized.AuthoritativeSource = strings.TrimSpace(status.AuthoritativeSource)
	normalized.EvidenceRef = strings.TrimSpace(status.EvidenceRef)
	normalized.ToolVersion = strings.TrimSpace(status.ToolVersion)
	normalized.RuntimeID = strings.TrimSpace(status.RuntimeID)
	normalized.DependenciesDigest = strings.TrimSpace(status.DependenciesDigest)
	if !normalized.CheckedAt.IsZero() {
		normalized.CheckedAt = normalized.CheckedAt.UTC()
	}
	if !normalized.ExpiresAt.IsZero() {
		normalized.ExpiresAt = normalized.ExpiresAt.UTC()
	}
	switch normalized.HealthStatus {
	case "available", "unavailable", "partial", "stale", "degraded", "unverified", "unknown":
	default:
		return RuntimeAvailabilityStatus{}, fmt.Errorf("invalid runtime availability health_status %q", status.HealthStatus)
	}
	if normalized.IsAvailable && normalized.HealthStatus != "available" {
		return RuntimeAvailabilityStatus{}, fmt.Errorf("runtime availability cannot set is_available=true when health_status is %q", normalized.HealthStatus)
	}
	if normalized.HealthStatus == "available" && (!normalized.IsAvailable || normalized.CheckedAt.IsZero()) {
		return RuntimeAvailabilityStatus{}, fmt.Errorf("runtime availability with health_status='available' requires is_available=true and a non-zero checked_at timestamp")
	}
	return normalized, nil
}

func normalizeProviderRefs(refs []ProviderReference) ([]ProviderReference, error) {
	cloned := cloneProviderRefs(refs)
	for i := range cloned {
		av := cloned[i].Availability
		if !av.IsAvailable && strings.TrimSpace(av.HealthStatus) == "" && av.CheckedAt.IsZero() && av.ExpiresAt.IsZero() &&
			strings.TrimSpace(av.Message) == "" && strings.TrimSpace(av.AuthoritativeSource) == "" && strings.TrimSpace(av.EvidenceRef) == "" &&
			strings.TrimSpace(av.ToolVersion) == "" && strings.TrimSpace(av.RuntimeID) == "" && strings.TrimSpace(av.DependenciesDigest) == "" && av.ProofVersion == 0 {
			cloned[i].Availability = unverifiedRuntimeAvailability()
			continue
		}
		norm, err := validateRuntimeAvailabilityStatus(av)
		if err != nil {
			return nil, fmt.Errorf("provider_refs[%d].availability: %w", i, err)
		}
		// AUDIT-E / STD-09: Draft authoring must never self-attest any operational runtime health state,
		// timestamp, expiration, proof binding, or authority provenance.
		if norm.IsAvailable || (norm.HealthStatus != "unverified" && norm.HealthStatus != "unknown") {
			return nil, fmt.Errorf("provider_refs[%d].availability: draft authoring cannot self-attest operational runtime status %q without CAP-STD-015 runtime health authority", i, norm.HealthStatus)
		}
		if norm.AuthoritativeSource != "" || norm.EvidenceRef != "" || !norm.CheckedAt.IsZero() || !norm.ExpiresAt.IsZero() ||
			norm.ToolVersion != "" || norm.RuntimeID != "" || norm.DependenciesDigest != "" || norm.ProofVersion != 0 {
			return nil, fmt.Errorf("provider_refs[%d].availability: draft authoring cannot supply runtime health authority provenance, proof bindings, checked_at, or expires_at", i)
		}
		cloned[i].Availability = norm
	}
	return cloned, nil
}

func normalizeAgentScanField(part string, splitCamel bool) string {
	var b strings.Builder
	var prev rune
	lastUnderscore := true
	writeSep := func() {
		if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	for _, r := range part {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		if splitCamel && unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			writeSep()
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
			lastUnderscore = false
		} else {
			writeSep()
		}
		prev = r
	}
	return b.String()
}

func unverifiedRuntimeAvailability() RuntimeAvailabilityStatus {
	return RuntimeAvailabilityStatus{
		IsAvailable:  false,
		HealthStatus: "unverified",
		Message:      "Runtime availability unverified; awaiting authoritative owner-runtime report",
	}
}

func cloneParameters(params []Parameter) []Parameter {
	if params == nil {
		return nil
	}
	cp := make([]Parameter, len(params))
	for i, p := range params {
		p.DefaultValue = deepCopyValue(p.DefaultValue)
		cp[i] = p
	}
	return cp
}

func cloneStrings(src []string) []string {
	if src == nil {
		return nil
	}
	cp := make([]string, len(src))
	copy(cp, src)
	return cp
}

func cloneToolOperations(ops []ToolOperation) []ToolOperation {
	if ops == nil {
		return nil
	}
	cp := make([]ToolOperation, len(ops))
	for i, op := range ops {
		opCp := op
		opCp.Parameters = cloneParameters(op.Parameters)
		opCp.OutputParameters = cloneParameters(op.OutputParameters)
		cp[i] = opCp
	}
	return cp
}

func cloneDependencies(deps []Dependency) []Dependency {
	if deps == nil {
		return nil
	}
	cp := make([]Dependency, len(deps))
	copy(cp, deps)
	return cp
}

func cloneProviderRefs(refs []ProviderReference) []ProviderReference {
	if refs == nil {
		return nil
	}
	cp := make([]ProviderReference, len(refs))
	copy(cp, refs)
	return cp
}

func cloneConsumers(consumers []Consumer) []Consumer {
	if consumers == nil {
		return nil
	}
	cp := make([]Consumer, len(consumers))
	copy(cp, consumers)
	return cp
}

func isAllowedDraftTransition(target ToolFunctionalState) bool {
	switch target {
	case ToolStateDraft, ToolStateReviewReady, ToolStateAvailableReference, ToolStateDisabled:
		return true
	default:
		return false
	}
}

func stateRequiresValidatedContract(target ToolFunctionalState) bool {
	return target == ToolStateReviewReady || target == ToolStateAvailableReference
}

// ProviderReference defines an external integration, model provider, or runtime host dependency under CAP-STD-003 §8, §18.
type ProviderReference struct {
	ProviderID   string                    `json:"provider_id"`
	ProviderType string                    `json:"provider_type"` // e.g. "model-provider", "integration", "runtime-host"
	Freshness    string                    `json:"freshness,omitempty"`
	Availability RuntimeAvailabilityStatus `json:"availability"`
}

// ToolOperation represents a discrete, bounded operation supported by the Tool under CAP-STD-003 §4, §11.
type ToolOperation struct {
	OperationID       string            `json:"operation_id"`
	Name              string            `json:"name"`
	Description       string            `json:"description"`
	Parameters        []Parameter       `json:"parameters"`
	OutputParameters  []Parameter       `json:"output_parameters,omitempty"`
	IsIdempotent      bool              `json:"is_idempotent"`
	SideEffectContext SideEffectContext `json:"side_effect_context"`
}

// ToolParameter aliases Parameter from model.go for consistent API ergonomics.
type ToolParameter = Parameter

// ToolDependency aliases Dependency from model.go.
type ToolDependency = Dependency

// ToolConsumer aliases Consumer from model.go.
type ToolConsumer = Consumer

// ToolDeprecationNotice records non-destructive deprecation & migration metadata (CAP-STD-006 §11, §16, §25).
// Invariant: NoSilentUpgrade is always true; deprecated versions stay resolvable and never silently upgrade consumers.
type ToolDeprecationNotice struct {
	DeprecatedAt       time.Time  `json:"deprecated_at"`
	DeprecatedBy       string     `json:"deprecated_by"`
	Reason             string     `json:"reason"`
	MigrationNotice    string     `json:"migration_notice,omitempty"`
	ReplacementToolID  string     `json:"replacement_tool_id,omitempty"`
	ReplacementVersion string     `json:"replacement_version,omitempty"`
	TargetRetirementAt *time.Time `json:"target_retirement_at,omitempty"`
	NoSilentUpgrade    bool       `json:"no_silent_upgrade"`
}

// ToolLifecycleActionNotice captures distinct disable or retired-reference metadata (CAP-STD-006 §1, §14).
type ToolLifecycleActionNotice struct {
	ActionAt                time.Time `json:"action_at"`
	ActionBy                string    `json:"action_by"`
	Reason                  string    `json:"reason"`
	HistoricalRefResolvable bool      `json:"historical_ref_resolvable"`
}

// ToolVersionMetadata captures immutable version-creation provenance & breaking-change indicators (CAP-STD-006 §11, §20).
type ToolVersionMetadata struct {
	SourceVersion        string    `json:"source_version,omitempty"`
	CompatibilitySummary string    `json:"compatibility_summary,omitempty"`
	BreakingChangeCount  int       `json:"breaking_change_count,omitempty"`
	BreakingChanges      []string  `json:"breaking_changes,omitempty"`
	ChangeSummary        string    `json:"change_summary,omitempty"`
	CreatedBy            string    `json:"created_by,omitempty"`
	CreatedAt            time.Time `json:"created_at,omitempty"`
	CorrelationID        string    `json:"correlation_id,omitempty"`
}

// ToolDefinition represents the complete canonical Tool contract under CAP-STD-003 and CAP-STD-006.
type ToolDefinition struct {
	ID                  string                     `json:"id"`
	TenantID            string                     `json:"tenant_id"`
	EnvironmentID       string                     `json:"environment_id,omitempty"`
	Name                string                     `json:"name"`
	DisplayName         string                     `json:"display_name"`
	Description         string                     `json:"description"`
	Purpose             string                     `json:"purpose"`
	Owner               Owner                      `json:"owner"`
	Version             VersionInfo                `json:"version"`
	FunctionalState     ToolFunctionalState        `json:"functional_state"`
	ExecutionNature     ExecutionNature            `json:"execution_nature"`
	Boundary            ToolContractBoundary       `json:"boundary,omitempty"`
	SupportedOperations []string                   `json:"supported_operations"`
	Operations          []ToolOperation            `json:"operations"`
	InputContract       *ToolInputContract         `json:"input_contract,omitempty"`
	Parameters          []Parameter                `json:"parameters"`
	OutputParameters    []Parameter                `json:"output_parameters,omitempty"`
	Dependencies        []Dependency               `json:"dependencies"`
	ProviderRefs        []ProviderReference        `json:"provider_refs"`
	Consumers           []Consumer                 `json:"consumers"`
	ActionClass         ActionClass                `json:"action_class"`
	RiskClassification  RiskClassification         `json:"risk_classification"`
	SideEffects         SideEffectContext          `json:"side_effects"`
	Limitations         []string                   `json:"limitations"`
	RuntimeAvailability RuntimeAvailabilityStatus  `json:"runtime_availability"`
	Supersession        Supersession               `json:"supersession,omitempty"`
	Deprecation         *ToolDeprecationNotice     `json:"deprecation,omitempty"`
	DisabledNotice      *ToolLifecycleActionNotice `json:"disabled_notice,omitempty"`
	RetiredNotice       *ToolLifecycleActionNotice `json:"retired_notice,omitempty"`
	VersionProvenance   *ToolVersionMetadata       `json:"version_provenance,omitempty"`
	Provenance          Provenance                 `json:"provenance"`
	AuditTrail          []AuditRecord              `json:"audit_trail,omitempty"`
	CreatedAt           time.Time                  `json:"created_at"`
	UpdatedAt           time.Time                  `json:"updated_at"`
}

// Clone creates an immutable deep copy of a ToolDefinition.
func (t *ToolDefinition) Clone() *ToolDefinition {
	if t == nil {
		return nil
	}
	cp := *t
	cp.Owner.Normalize()

	cp.SupportedOperations = cloneStrings(t.SupportedOperations)
	cp.Operations = cloneToolOperations(t.Operations)
	cp.Parameters = cloneParameters(t.Parameters)
	cp.OutputParameters = cloneParameters(t.OutputParameters)
	cp.Dependencies = cloneDependencies(t.Dependencies)
	cp.ProviderRefs = cloneProviderRefs(t.ProviderRefs)
	cp.Consumers = cloneConsumers(t.Consumers)
	cp.Limitations = cloneStrings(t.Limitations)
	cp.Provenance.ProvenanceChain = cloneStrings(t.Provenance.ProvenanceChain)
	if t.AuditTrail != nil {
		cp.AuditTrail = make([]AuditRecord, len(t.AuditTrail))
		copy(cp.AuditTrail, t.AuditTrail)
	}
	if t.InputContract != nil {
		cp.InputContract = t.InputContract.Clone()
	}
	if t.Deprecation != nil {
		d := *t.Deprecation
		if t.Deprecation.TargetRetirementAt != nil {
			tr := t.Deprecation.TargetRetirementAt.UTC()
			d.TargetRetirementAt = &tr
		}
		cp.Deprecation = &d
	}
	if t.DisabledNotice != nil {
		dn := *t.DisabledNotice
		cp.DisabledNotice = &dn
	}
	if t.RetiredNotice != nil {
		rn := *t.RetiredNotice
		cp.RetiredNotice = &rn
	}
	if t.VersionProvenance != nil {
		vp := *t.VersionProvenance
		vp.BreakingChanges = cloneStrings(t.VersionProvenance.BreakingChanges)
		cp.VersionProvenance = &vp
	}
	return &cp
}

// ToAsset projects a ToolDefinition into a canonical unified catalog Asset using deep copies.
func (t *ToolDefinition) ToAsset() *Asset {
	if t == nil {
		return nil
	}
	cp := t.Clone()

	tags := []string{"tool", string(cp.ExecutionNature), string(cp.FunctionalState)}
	for _, op := range cp.SupportedOperations {
		tags = append(tags, "op:"+op)
	}

	return &Asset{
		ID:                 cp.ID,
		TenantID:           cp.TenantID,
		EnvironmentID:      cp.EnvironmentID,
		Type:               AssetKindTool,
		Name:               cp.Name,
		DisplayName:        cp.DisplayName,
		Description:        cp.Description,
		Tags:               tags,
		Owner:              cp.Owner,
		Version:            cp.Version,
		LifecycleState:     LifecycleState(cp.FunctionalState),
		FunctionalState:    FunctionalState(cp.FunctionalState),
		DeliveryMode:       DeliveryModePlanned,
		ExecutionClass:     fmt.Sprintf("class-%d", cp.ActionClass),
		RiskClassification: cp.RiskClassification,
		IsAIPowered:        cp.ExecutionNature == ExecutionNatureAICapable,
		HasNonAIFallback:   cp.ExecutionNature == ExecutionNatureDeterministic,
		Parameters:         cp.Parameters,
		Dependencies:       cp.Dependencies,
		Consumers:          cp.Consumers,
		Supersession:       cp.Supersession,
		Provenance:         cp.Provenance,
		AuditTrail:         cp.AuditTrail,
		CreatedAt:          cp.CreatedAt,
		UpdatedAt:          cp.UpdatedAt,
	}
}

// -------------------------------------------------------------------------
// Additional Error Codes for Tool Contract (error-contract.md)
// -------------------------------------------------------------------------

const (
	ErrorCodeInvalidContract        ErrorCode = "invalid-contract"
	ErrorCodeUnsupportedOperation   ErrorCode = "unsupported-operation"
	ErrorCodeIncompatibleDependency ErrorCode = "incompatible-dependency"
	ErrorCodeUnavailableRuntime     ErrorCode = "unavailable-runtime"
)

// -------------------------------------------------------------------------
// Request / Response Structs for Tool Operations
// -------------------------------------------------------------------------

// InspectToolRequest parameters for deep tool contract inspection (Class 0).
type InspectToolRequest struct {
	TenantRef string `json:"tenant_ref"`
	ToolID    string `json:"tool_id"`
}

// InspectToolResponse represents the result of Class 0 inspection under CAP-STD-003 §12, §16.
type InspectToolResponse struct {
	Tool                *ToolDefinition           `json:"tool"`
	RuntimeAvailability RuntimeAvailabilityStatus `json:"runtime_availability"`
	IsExecutable        bool                      `json:"is_executable"` // Strictly false under REQ-PROD-006
	CorrelationID       string                    `json:"correlation_id"`
	InspectedAt         time.Time                 `json:"inspected_at"`
}

// ValidateToolContractRequest parameters for deterministic contract validation (Class 1).
type ValidateToolContractRequest struct {
	TenantRef TenantRef       `json:"tenant_ref"`
	ToolID    string          `json:"tool_id,omitempty"`
	Tool      *ToolDefinition `json:"tool,omitempty"`
}

// ValidationResult represents the output of Class 1 deterministic validation under CAP-STD-003 §12, §13, §25.
type ValidationResult struct {
	Valid                  bool              `json:"valid"`
	Issues                 []ValidationIssue `json:"issues"`
	CompletenessScore      float64           `json:"completeness_score"` // 0.0 to 1.0
	CheckedRules           []string          `json:"checked_rules"`
	IsAICapable            bool              `json:"is_ai_capable"`
	NonAgentConfirmed      bool              `json:"non_agent_confirmed"`
	DeterministicValidated bool              `json:"deterministic_validated"`
	DecoupledRuntimeStatus string            `json:"decoupled_runtime_status"`
	CorrelationID          string            `json:"correlation_id"`
	ValidatedAt            time.Time         `json:"validated_at"`
}

// ValidateToolContractResponse is an alias for ValidationResult for consistent naming.
type ValidateToolContractResponse = ValidationResult

// CreateDraftToolRequest parameters for creating a new draft tool definition (Class 2).
type CreateDraftToolRequest struct {
	TenantRef           TenantRef            `json:"tenant_ref"`
	EnvironmentID       string               `json:"environment_id,omitempty"`
	ID                  string               `json:"id,omitempty"`
	Name                string               `json:"name"`
	DisplayName         string               `json:"display_name,omitempty"`
	Description         string               `json:"description,omitempty"`
	Purpose             string               `json:"purpose"`
	Owner               Owner                `json:"owner"`
	ExecutionNature     ExecutionNature      `json:"execution_nature"`
	Boundary            ToolContractBoundary `json:"boundary,omitempty"`
	SupportedOperations []string             `json:"supported_operations"`
	Operations          []ToolOperation      `json:"operations,omitempty"`
	Parameters          []Parameter          `json:"parameters,omitempty"`
	OutputParameters    []Parameter          `json:"output_parameters,omitempty"`
	Dependencies        []Dependency         `json:"dependencies,omitempty"`
	ProviderRefs        []ProviderReference  `json:"provider_refs,omitempty"`
	Consumers           []Consumer           `json:"consumers,omitempty"`
	ActionClass         ActionClass          `json:"action_class"`
	RiskClassification  RiskClassification   `json:"risk_classification"`
	SideEffects         SideEffectContext    `json:"side_effects"`
	Limitations         []string             `json:"limitations,omitempty"`
	Reason              string               `json:"reason,omitempty"`
}

// UpdateDraftToolRequest parameters for updating an existing draft tool definition (Class 2).
type UpdateDraftToolRequest struct {
	TenantRef           TenantRef             `json:"tenant_ref"`
	ToolID              string                `json:"tool_id"`
	Name                string                `json:"name,omitempty"`
	DisplayName         string                `json:"display_name,omitempty"`
	Description         string                `json:"description,omitempty"`
	Purpose             string                `json:"purpose,omitempty"`
	Owner               *Owner                `json:"owner,omitempty"`
	ExecutionNature     ExecutionNature       `json:"execution_nature,omitempty"`
	Boundary            *ToolContractBoundary `json:"boundary,omitempty"`
	FunctionalState     ToolFunctionalState   `json:"functional_state,omitempty"`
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
	Reason              string                `json:"reason,omitempty"`
}

// -------------------------------------------------------------------------
// Tool Store Interface & In-Memory Implementation
// -------------------------------------------------------------------------

// ToolStore defines thread-safe storage operations for ToolDefinitions with atomic create and draft-only updates.
type ToolStore interface {
	Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error)
	Create(ctx context.Context, tool *ToolDefinition) error
	UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error)
	UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error
	Put(ctx context.Context, tool *ToolDefinition) error
	Delete(ctx context.Context, tenantID, toolID string) error
	List(ctx context.Context, tenantID string) ([]*ToolDefinition, error)
}

// VersionedToolStore extends ToolStore with explicit historical version resolution and
// non-destructive immutable version registration (AUDIT-G).
type VersionedToolStore interface {
	ToolStore
	GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error)
	ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error)
	RegisterVersion(ctx context.Context, tool *ToolDefinition) error
}

// VersionLifecycleStore extends VersionedToolStore with atomic CAP-STD-006 lifecycle
// transitions (deprecate, supersede, disable, retire-reference) on exact pinned versions
// while enforcing strict immutability of all contract fields.
type VersionLifecycleStore interface {
	VersionedToolStore
	UpdateVersionLifecycle(ctx context.Context, tenantID, toolID, version string, mutate func(*ToolDefinition) error) (*ToolDefinition, error)
	RecordVersionSupersessionAtomic(ctx context.Context, tenantID, toolID, olderVersion, newerVersion string, mutate func(older, newer *ToolDefinition, allVersions []*ToolDefinition) error) (*ToolDefinition, *ToolDefinition, error)
}

func toolContractFieldsEqual(a, b *ToolDefinition) bool {
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID &&
		a.TenantID == b.TenantID &&
		a.EnvironmentID == b.EnvironmentID &&
		a.Name == b.Name &&
		a.DisplayName == b.DisplayName &&
		a.Description == b.Description &&
		a.Purpose == b.Purpose &&
		a.ExecutionNature == b.ExecutionNature &&
		a.ActionClass == b.ActionClass &&
		a.RiskClassification == b.RiskClassification &&
		a.SideEffects == b.SideEffects &&
		a.Boundary == b.Boundary &&
		reflect.DeepEqual(a.Owner, b.Owner) &&
		reflect.DeepEqual(a.Version, b.Version) &&
		reflect.DeepEqual(a.SupportedOperations, b.SupportedOperations) &&
		reflect.DeepEqual(a.Operations, b.Operations) &&
		reflect.DeepEqual(a.InputContract, b.InputContract) &&
		reflect.DeepEqual(a.Parameters, b.Parameters) &&
		reflect.DeepEqual(a.OutputParameters, b.OutputParameters) &&
		reflect.DeepEqual(a.Dependencies, b.Dependencies) &&
		reflect.DeepEqual(a.ProviderRefs, b.ProviderRefs) &&
		reflect.DeepEqual(a.Limitations, b.Limitations)
}

type toolStoreKey struct {
	tenantID string
	toolID   string
}

type toolVersionKey struct {
	tenantID string
	toolID   string
	version  string
}

func canonicalToolVersionKey(t *ToolDefinition) string {
	if t == nil {
		return ""
	}
	if v := strings.TrimSpace(t.Version.SemVer); v != "" {
		return v
	}
	return strings.TrimSpace(t.Version.VersionID)
}

func isToolImmutable(t *ToolDefinition) bool {
	if t == nil {
		return false
	}
	return t.FunctionalState != ToolStateDraft || t.Version.IsImmutable
}

// InMemoryToolStore implements thread-safe in-memory storage for ToolDefinitions with
// historical version retention and strict retroactive-mutation protection (AUDIT-G).
type InMemoryToolStore struct {
	mu       sync.RWMutex
	tools    map[toolStoreKey]*ToolDefinition
	versions map[toolVersionKey]*ToolDefinition
}

// NewInMemoryToolStore initializes an empty InMemoryToolStore.
func NewInMemoryToolStore() *InMemoryToolStore {
	return &InMemoryToolStore{
		tools:    make(map[toolStoreKey]*ToolDefinition),
		versions: make(map[toolVersionKey]*ToolDefinition),
	}
}

func (s *InMemoryToolStore) ensureMapsLocked() {
	if s.tools == nil {
		s.tools = make(map[toolStoreKey]*ToolDefinition)
	}
	if s.versions == nil {
		s.versions = make(map[toolVersionKey]*ToolDefinition)
	}
}

func (s *InMemoryToolStore) syncVersionLocked(existing, stored *ToolDefinition) {
	s.ensureMapsLocked()
	if existing != nil && !isToolImmutable(existing) {
		oldVer := canonicalToolVersionKey(existing)
		newVer := canonicalToolVersionKey(stored)
		if oldVer != "" && oldVer != newVer {
			delete(s.versions, toolVersionKey{tenantID: existing.TenantID, toolID: existing.ID, version: oldVer})
		}
	}
	if ver := canonicalToolVersionKey(stored); ver != "" {
		s.versions[toolVersionKey{tenantID: stored.TenantID, toolID: stored.ID, version: ver}] = stored
	}
}

func (s *InMemoryToolStore) collidesWithOtherVersionLocked(existing, candidate *ToolDefinition) bool {
	if candidate == nil {
		return false
	}
	oldKey := ""
	if existing != nil {
		oldKey = canonicalToolVersionKey(existing)
	}
	for k, prior := range s.versions {
		if k.tenantID != candidate.TenantID || k.toolID != candidate.ID || prior == nil {
			continue
		}
		if existing != nil && oldKey != "" && k.version == oldKey {
			continue
		}
		if versionRefsOverlap(candidate.Version.SemVer, candidate.Version.VersionID, prior.Version.SemVer, prior.Version.VersionID) {
			return true
		}
	}
	return false
}

func toolKey(tenantID, toolID string) toolStoreKey {
	return toolStoreKey{tenantID: tenantID, toolID: toolID}
}

// Get retrieves the latest tool definition by tenant and tool ID.
func (s *InMemoryToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tools[toolKey(tenantID, toolID)]
	if !ok {
		return nil, nil
	}
	return t.Clone(), nil
}

// GetByVersion retrieves an exact historical or current version of a tool by SemVer or VersionID (AUDIT-G).
func (s *InMemoryToolStore) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	v := strings.TrimSpace(version)
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(toolID, "tool_id") != nil || !isPinnedToolVersion(v) {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t, ok := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: v}]; ok && t != nil {
		return t.Clone(), nil
	}
	for k, t := range s.versions {
		if k.tenantID == tenantID && k.toolID == toolID && t != nil {
			if strings.TrimSpace(t.Version.SemVer) == v || strings.TrimSpace(t.Version.VersionID) == v {
				return t.Clone(), nil
			}
		}
	}
	return nil, nil
}

// ListVersions returns all stored historical and current versions for (tenantID, toolID) in deterministic order (AUDIT-G).
func (s *InMemoryToolStore) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []*ToolDefinition
	for k, t := range s.versions {
		if k.tenantID == tenantID && k.toolID == toolID && t != nil {
			list = append(list, t.Clone())
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if cmp := compareVersionStrings(list[i].Version.SemVer, list[j].Version.SemVer); cmp != 0 {
			return cmp < 0
		}
		return list[i].Version.VersionID < list[j].Version.VersionID
	})
	return list, nil
}

// RegisterVersion appends a new distinct version for (tenantID, toolID) while preserving all
// historical versions immutably and rejecting retroactive edits or environment rebinding (AUDIT-G).
func (s *InMemoryToolStore) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	if tool == nil {
		return fmt.Errorf("tool cannot be nil")
	}
	if err := validateStoreIdentifier(tool.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(tool.ID, "tool_id"); err != nil {
		return err
	}
	if tool.EnvironmentID != "" {
		if err := validateStoreIdentifier(tool.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	semVer := strings.TrimSpace(tool.Version.SemVer)
	if !isPinnedToolVersion(semVer) {
		return fmt.Errorf("%w: pinned tool_version is required", ErrInvalidIdentifier)
	}
	verID := strings.TrimSpace(tool.Version.VersionID)
	if verID != "" {
		if err := validateStoreIdentifier(verID, "version_id"); err != nil {
			return err
		}
	}
	key := toolKey(tool.TenantID, tool.ID)
	vKey := toolVersionKey{tenantID: tool.TenantID, toolID: tool.ID, version: semVer}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	if _, exists := s.versions[vKey]; exists {
		return ErrImmutableAssetMutation
	}
	cp := tool.Clone()
	cp.Version.SemVer = semVer
	if verID != "" {
		cp.Version.VersionID = verID
	}
	if s.collidesWithOtherVersionLocked(nil, cp) {
		return ErrImmutableAssetMutation
	}
	existing, exists := s.tools[key]
	if exists {
		if cp.EnvironmentID != existing.EnvironmentID {
			return fmt.Errorf("cannot rebind tool environment from %q to %q", existing.EnvironmentID, cp.EnvironmentID)
		}
	}
	if cp.FunctionalState != ToolStateDraft {
		cp.Version.IsImmutable = true
	}
	s.versions[vKey] = cp
	if !exists || shouldAdvanceLatestVersion(existing.Version.SemVer, cp.Version.SemVer) {
		s.tools[key] = cp
	}
	return nil
}

func (s *InMemoryToolStore) lookupVersionKeyLocked(tenantID, toolID, version string) (toolVersionKey, *ToolDefinition, bool) {
	v := strings.TrimSpace(version)
	if direct, ok := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: v}]; ok && direct != nil {
		return toolVersionKey{tenantID: tenantID, toolID: toolID, version: v}, direct, true
	}
	for k, t := range s.versions {
		if k.tenantID == tenantID && k.toolID == toolID && t != nil {
			if strings.TrimSpace(t.Version.SemVer) == v || strings.TrimSpace(t.Version.VersionID) == v {
				return k, t, true
			}
		}
	}
	return toolVersionKey{}, nil, false
}

// UpdateVersionLifecycle atomically updates ONLY lifecycle/deprecation/supersession/disable/retire
// metadata and append-only audit records on an exact pinned version while rejecting any mutation
// to immutable contract fields (CAP-STD-006 §10, §14).
func (s *InMemoryToolStore) UpdateVersionLifecycle(ctx context.Context, tenantID, toolID, version string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return nil, err
	}
	v := strings.TrimSpace(version)
	if !isPinnedToolVersion(v) {
		return nil, fmt.Errorf("%w: pinned tool_version is required", ErrInvalidIdentifier)
	}
	if mutate == nil {
		return nil, fmt.Errorf("mutate callback cannot be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	vKey, existing, ok := s.lookupVersionKeyLocked(tenantID, toolID, v)
	if !ok || existing == nil {
		return nil, ErrAssetNotFound
	}
	candidate := existing.Clone()
	if err := mutate(candidate); err != nil {
		return nil, err
	}
	if !toolContractFieldsEqual(existing, candidate) {
		return nil, ErrImmutableAssetMutation
	}
	if err := validateToolStoreRecord(candidate); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	if candidate.FunctionalState != ToolStateDraft {
		candidate.Version.IsImmutable = true
	}
	stored := candidate.Clone()
	s.versions[vKey] = stored
	if latest, hasLatest := s.tools[toolKey(tenantID, toolID)]; hasLatest && latest != nil &&
		canonicalToolVersionKey(latest) == canonicalToolVersionKey(stored) {
		s.tools[toolKey(tenantID, toolID)] = stored.Clone()
	}
	return stored.Clone(), nil
}

// RecordVersionSupersessionAtomic atomically updates both older and newer pinned versions of a Tool
// under a single lock with full version-lineage visibility so cycles and contract edits fail closed (CAP-STD-006 §10, §11, §22).
func (s *InMemoryToolStore) RecordVersionSupersessionAtomic(
	ctx context.Context,
	tenantID, toolID, olderVersion, newerVersion string,
	mutate func(older, newer *ToolDefinition, allVersions []*ToolDefinition) error,
) (*ToolDefinition, *ToolDefinition, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, nil, err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return nil, nil, err
	}
	ov := strings.TrimSpace(olderVersion)
	nv := strings.TrimSpace(newerVersion)
	if !isPinnedToolVersion(ov) || !isPinnedToolVersion(nv) {
		return nil, nil, fmt.Errorf("%w: pinned older_version and newer_version are required", ErrInvalidIdentifier)
	}
	if mutate == nil {
		return nil, nil, fmt.Errorf("mutate callback cannot be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	oldKey, oldRec, okOld := s.lookupVersionKeyLocked(tenantID, toolID, ov)
	newKey, newRec, okNew := s.lookupVersionKeyLocked(tenantID, toolID, nv)
	if !okOld || !okNew || oldRec == nil || newRec == nil {
		return nil, nil, ErrAssetNotFound
	}
	if oldKey == newKey {
		return nil, nil, fmt.Errorf("%w: cannot supersede a version with itself", ErrInvalidIdentifier)
	}
	allVersions := make([]*ToolDefinition, 0)
	for k, t := range s.versions {
		if k.tenantID == tenantID && k.toolID == toolID && t != nil {
			allVersions = append(allVersions, t.Clone())
		}
	}
	oldCand := oldRec.Clone()
	newCand := newRec.Clone()
	if err := mutate(oldCand, newCand, allVersions); err != nil {
		return nil, nil, err
	}
	if !toolContractFieldsEqual(oldRec, oldCand) || !toolContractFieldsEqual(newRec, newCand) {
		return nil, nil, ErrImmutableAssetMutation
	}
	if err := validateToolStoreRecord(oldCand); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	if err := validateToolStoreRecord(newCand); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	if oldCand.FunctionalState != ToolStateDraft {
		oldCand.Version.IsImmutable = true
	}
	if newCand.FunctionalState != ToolStateDraft {
		newCand.Version.IsImmutable = true
	}
	storedOld := oldCand.Clone()
	storedNew := newCand.Clone()
	s.versions[oldKey] = storedOld
	s.versions[newKey] = storedNew
	if latest, hasLatest := s.tools[toolKey(tenantID, toolID)]; hasLatest && latest != nil {
		lk := canonicalToolVersionKey(latest)
		if lk == canonicalToolVersionKey(storedOld) {
			s.tools[toolKey(tenantID, toolID)] = storedOld.Clone()
		} else if lk == canonicalToolVersionKey(storedNew) {
			s.tools[toolKey(tenantID, toolID)] = storedNew.Clone()
		}
	}
	return storedOld.Clone(), storedNew.Clone(), nil
}

// Create atomically inserts a new tool definition, rejecting invalid keys or overwrites of any existing tool in the tenant.
func (s *InMemoryToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	if tool == nil {
		return fmt.Errorf("tool cannot be nil")
	}
	if err := validateStoreIdentifier(tool.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(tool.ID, "tool_id"); err != nil {
		return err
	}
	if tool.EnvironmentID != "" {
		if err := validateStoreIdentifier(tool.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	key := toolKey(tool.TenantID, tool.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	if _, exists := s.tools[key]; exists {
		return ErrToolAlreadyExists
	}
	cp := tool.Clone()
	if cp.FunctionalState != ToolStateDraft {
		cp.Version.IsImmutable = true
	}
	s.tools[key] = cp
	s.syncVersionLocked(nil, cp)
	return nil
}

// UpdateDraft atomically loads a mutable draft tool, applies mutate on a deep clone, and commits on success.
// Non-draft or immutable tools fail closed with ErrImmutableAssetMutation, and callbacks cannot rebind TenantID, EnvironmentID, or ID.
func (s *InMemoryToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return nil, err
	}
	if mutate == nil {
		return nil, fmt.Errorf("mutate callback cannot be nil")
	}
	key := toolKey(tenantID, toolID)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.tools[key]
	if !ok {
		return nil, ErrAssetNotFound
	}
	if existing.FunctionalState != ToolStateDraft || existing.Version.IsImmutable {
		return nil, ErrImmutableAssetMutation
	}
	candidate := existing.Clone()
	if err := mutate(candidate); err != nil {
		return nil, err
	}
	if candidate.TenantID != existing.TenantID || candidate.ID != existing.ID {
		return nil, fmt.Errorf("cannot rebind tool identity from (%q,%q) to (%q,%q)", existing.TenantID, existing.ID, candidate.TenantID, candidate.ID)
	}
	if candidate.EnvironmentID != "" {
		if err := validateStoreIdentifier(candidate.EnvironmentID, "environment_id"); err != nil {
			return nil, err
		}
	}
	if candidate.EnvironmentID != existing.EnvironmentID {
		return nil, fmt.Errorf("cannot rebind tool environment from %q to %q", existing.EnvironmentID, candidate.EnvironmentID)
	}
	if err := validateToolStoreRecord(candidate); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	if s.collidesWithOtherVersionLocked(existing, candidate) {
		return nil, ErrImmutableAssetMutation
	}
	if candidate.FunctionalState != ToolStateDraft {
		candidate.Version.IsImmutable = true
	}
	stored := candidate.Clone()
	s.tools[key] = stored
	s.syncVersionLocked(existing, stored)
	return stored.Clone(), nil
}

// VersionedRuntimeAvailabilityStore updates decoupled runtime health proofs strictly for a single
// pinned (tenantID, toolID, version) without propagating across other versions (STD-09).
type VersionedRuntimeAvailabilityStore interface {
	UpdateVersionRuntimeAvailability(ctx context.Context, tenantID, toolID, version string, status RuntimeAvailabilityStatus) error
}

// UpdateRuntimeAvailability atomically updates ONLY the latest tool version's decoupled runtime
// availability projection without mutating contract fields or propagating across other versions (STD-09).
func (s *InMemoryToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return err
	}
	normalized, err := validateRuntimeAvailabilityStatus(status)
	if err != nil {
		return err
	}
	key := toolKey(tenantID, toolID)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.tools[key]
	if !ok {
		return ErrAssetNotFound
	}
	if !existing.RuntimeAvailability.CheckedAt.IsZero() {
		if normalized.CheckedAt.IsZero() || normalized.CheckedAt.Before(existing.RuntimeAvailability.CheckedAt) {
			return ErrStaleReference
		}
	}
	existing.RuntimeAvailability = normalized
	// STD-09: Update ONLY the exact matching pinned version record — NEVER broadcast across other versions!
	if sv := strings.TrimSpace(existing.Version.SemVer); sv != "" {
		if vRec, ok := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: sv}]; ok && vRec != nil {
			vRec.RuntimeAvailability = normalized
		}
	}
	if vid := strings.TrimSpace(existing.Version.VersionID); vid != "" && vid != strings.TrimSpace(existing.Version.SemVer) {
		if vRec, ok := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: vid}]; ok && vRec != nil {
			vRec.RuntimeAvailability = normalized
		}
	}
	return nil
}

// UpdateVersionRuntimeAvailability atomically updates the decoupled runtime availability projection
// for a single exact pinned (tenantID, toolID, version) without affecting any other version (STD-09).
func (s *InMemoryToolStore) UpdateVersionRuntimeAvailability(ctx context.Context, tenantID, toolID, version string, status RuntimeAvailabilityStatus) error {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return err
	}
	trimmedVer := strings.TrimSpace(version)
	if trimmedVer == "" || hasControlRune(version) {
		return ErrInvalidIdentifier
	}
	normalized, err := validateRuntimeAvailabilityStatus(status)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	vRec, ok := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: trimmedVer}]
	if !ok || vRec == nil {
		// P2-3: Scan s.versions by SemVer || VersionID consistently with GetByVersion!
		for vk, cand := range s.versions {
			if vk.tenantID == tenantID && vk.toolID == toolID && cand != nil &&
				(strings.TrimSpace(cand.Version.SemVer) == trimmedVer || strings.TrimSpace(cand.Version.VersionID) == trimmedVer) {
				vRec = cand
				ok = true
				break
			}
		}
	}
	if !ok || vRec == nil {
		latest, hasLatest := s.tools[toolKey(tenantID, toolID)]
		if !hasLatest || (strings.TrimSpace(latest.Version.SemVer) != trimmedVer && strings.TrimSpace(latest.Version.VersionID) != trimmedVer) {
			return ErrAssetNotFound
		}
		vRec = latest
	}
	if !vRec.RuntimeAvailability.CheckedAt.IsZero() {
		if normalized.CheckedAt.IsZero() || normalized.CheckedAt.Before(vRec.RuntimeAvailability.CheckedAt) {
			return ErrStaleReference
		}
	}
	vRec.RuntimeAvailability = normalized
	sv := strings.TrimSpace(vRec.Version.SemVer)
	vid := strings.TrimSpace(vRec.Version.VersionID)
	if sv != "" {
		if alias, exists := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: sv}]; exists && alias != nil {
			alias.RuntimeAvailability = normalized
		}
	}
	if vid != "" {
		if alias, exists := s.versions[toolVersionKey{tenantID: tenantID, toolID: toolID, version: vid}]; exists && alias != nil {
			alias.RuntimeAvailability = normalized
		}
	}
	if latest, hasLatest := s.tools[toolKey(tenantID, toolID)]; hasLatest && latest != nil &&
		((sv != "" && strings.TrimSpace(latest.Version.SemVer) == sv) ||
			(vid != "" && strings.TrimSpace(latest.Version.VersionID) == vid) ||
			strings.TrimSpace(latest.Version.SemVer) == trimmedVer ||
			strings.TrimSpace(latest.Version.VersionID) == trimmedVer) {
		latest.RuntimeAvailability = normalized
	}
	return nil
}

// Put inserts a new tool definition or replaces an existing mutable draft.
// Attempting to store invalid keys or overwrite an existing non-draft or immutable tool definition fails closed.
func (s *InMemoryToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	if tool == nil {
		return fmt.Errorf("tool cannot be nil")
	}
	if err := validateStoreIdentifier(tool.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(tool.ID, "tool_id"); err != nil {
		return err
	}
	if tool.EnvironmentID != "" {
		if err := validateStoreIdentifier(tool.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	key := toolKey(tool.TenantID, tool.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	existing, exists := s.tools[key]
	if exists {
		if isToolImmutable(existing) {
			return ErrImmutableAssetMutation
		}
		if tool.EnvironmentID != existing.EnvironmentID {
			return fmt.Errorf("cannot rebind tool environment from %q to %q", existing.EnvironmentID, tool.EnvironmentID)
		}
	}
	cp := tool.Clone()
	if s.collidesWithOtherVersionLocked(existing, cp) {
		return ErrImmutableAssetMutation
	}
	if cp.FunctionalState != ToolStateDraft {
		cp.Version.IsImmutable = true
	}
	s.tools[key] = cp
	s.syncVersionLocked(existing, cp)
	return nil
}

// Delete removes a mutable draft tool by tenant and tool ID.
// Non-draft or immutable tools fail closed with ErrImmutableAssetMutation so immutability cannot be bypassed via delete-and-recreate.
func (s *InMemoryToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(toolID, "tool_id"); err != nil {
		return err
	}
	key := toolKey(tenantID, toolID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, exists := s.tools[key]; exists && isToolImmutable(existing) {
		return ErrImmutableAssetMutation
	}
	for vk, prior := range s.versions {
		if vk.tenantID == tenantID && vk.toolID == toolID && isToolImmutable(prior) {
			return ErrImmutableAssetMutation
		}
	}
	delete(s.tools, key)
	for vk := range s.versions {
		if vk.tenantID == tenantID && vk.toolID == toolID {
			delete(s.versions, vk)
		}
	}
	return nil
}

// List returns all tools for a tenant, requiring valid tenantID and exact struct-key match.
func (s *InMemoryToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var list []*ToolDefinition
	for k, t := range s.tools {
		if k.tenantID == tenantID && t.TenantID == tenantID {
			list = append(list, t.Clone())
		}
	}
	return list, nil
}

// -------------------------------------------------------------------------
// ToolService Interface
// -------------------------------------------------------------------------

// ToolService defines the canonical functional contract service for CMDR Studio Tools under CAP-STD-003.
type ToolService interface {
	// Class 0: Inspect Tool Contract
	InspectTool(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string) (*InspectToolResponse, error)

	// Class 1: Deterministic Contract Validation (REQ-PROD-016)
	ValidateToolContract(ctx context.Context, auth *AuthContext, req *ValidateToolContractRequest) (*ValidationResult, error)

	// Class 2: Draft Creation and Mutation
	CreateDraftTool(ctx context.Context, auth *AuthContext, req *CreateDraftToolRequest) (*ToolDefinition, error)
	UpdateDraftTool(ctx context.Context, auth *AuthContext, req *UpdateDraftToolRequest) (*ToolDefinition, error)

	// Operational Decoupled Runtime Health Updates
	SetRuntimeAvailability(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string, status RuntimeAvailabilityStatus) error

	// REQ-PROD-006: Permanent Execution Blocking (all return 400 execution-blocked)
	Invoke(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Execute(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Run(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Call(ctx context.Context, auth *AuthContext, toolID string, payload any) error
	Trigger(ctx context.Context, auth *AuthContext, toolID string, payload any) error
}

const (
	// DefaultRuntimeHealthMaxAge defines the default freshness TTL for authoritative runtime availability reports (AUDIT-E / CAP-STD-015).
	DefaultRuntimeHealthMaxAge = 5 * time.Minute
	maxRuntimeHealthFutureSkew = 1 * time.Minute
)

// RuntimeHealthVerificationRequest carries the scope, pinned version, runtime/dependency proof bindings,
// and reported availability payload to an authoritative runtime-health owner (CAP-STD-003 §8, §19; CAP-STD-015; STD-09).
type RuntimeHealthVerificationRequest struct {
	TenantID            string                    `json:"tenant_id"`
	EnvironmentID       string                    `json:"environment_id,omitempty"`
	ToolID              string                    `json:"tool_id"`
	ToolVersion         string                    `json:"tool_version,omitempty"`
	RuntimeID           string                    `json:"runtime_id,omitempty"`
	DependenciesDigest  string                    `json:"dependencies_digest,omitempty"`
	ReporterPrincipalID string                    `json:"reporter_principal_id"`
	Status              RuntimeAvailabilityStatus `json:"status"`
	ReportedAt          time.Time                 `json:"reported_at"`
}

// RuntimeHealthVerificationResult carries the authoritative verification verdict, provenance,
// and authoritative timestamps/bindings returned by a RuntimeHealthAuthority (STD-09).
type RuntimeHealthVerificationResult struct {
	Authorized          bool          `json:"authorized"`
	AuthoritativeSource string        `json:"authoritative_source,omitempty"`
	EvidenceRef         string        `json:"evidence_ref,omitempty"`
	FreshnessTTL        time.Duration `json:"freshness_ttl,omitempty"`
	CheckedAt           time.Time     `json:"checked_at,omitempty"`
	ExpiresAt           time.Time     `json:"expires_at,omitempty"`
	RuntimeID           string        `json:"runtime_id,omitempty"`
	DependenciesDigest  string        `json:"dependencies_digest,omitempty"`
	ProofVersion        uint64        `json:"proof_version,omitempty"`
	Reason              string        `json:"reason,omitempty"`
}

// RuntimeHealthAuthority is the owner-service port for verifying runtime operational health
// reports independently from Studio authoring permissions (AUDIT-E, preparing CAP-STD-015).
type RuntimeHealthAuthority interface {
	VerifyRuntimeHealthReport(ctx context.Context, req RuntimeHealthVerificationRequest) (RuntimeHealthVerificationResult, error)
}

// DefaultToolService implements ToolService.
type DefaultToolService struct {
	store                  ToolStore
	runtimeHealthAuthority RuntimeHealthAuthority
	runtimeHealthMaxAge    time.Duration
	now                    func() time.Time
}

// NewDefaultToolService constructs a new DefaultToolService with the provided store.
func NewDefaultToolService(store ToolStore) *DefaultToolService {
	if store == nil {
		store = NewInMemoryToolStore()
	}
	return &DefaultToolService{
		store:               store,
		runtimeHealthMaxAge: DefaultRuntimeHealthMaxAge,
		now:                 func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the service clock for deterministic freshness & audit testing (STD-09).
func (s *DefaultToolService) WithClock(fn func() time.Time) *DefaultToolService {
	if fn != nil {
		s.now = fn
	}
	return s
}

func (s *DefaultToolService) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// WithRuntimeHealthAuthority attaches an authoritative runtime health verifier (CAP-STD-015).
func (s *DefaultToolService) WithRuntimeHealthAuthority(authority RuntimeHealthAuthority) *DefaultToolService {
	s.runtimeHealthAuthority = authority
	return s
}

// WithRuntimeHealthMaxAge configures the maximum freshness TTL for runtime availability projections.
func (s *DefaultToolService) WithRuntimeHealthMaxAge(maxAge time.Duration) *DefaultToolService {
	if maxAge > 0 {
		s.runtimeHealthMaxAge = maxAge
	}
	return s
}

func (s *DefaultToolService) effectiveRuntimeHealthMaxAge() time.Duration {
	if s.runtimeHealthMaxAge > 0 {
		return s.runtimeHealthMaxAge
	}
	return DefaultRuntimeHealthMaxAge
}

// evaluateToolRuntimeHealthProof is the SINGLE shared strict runtime availability & proof-binding
// evaluator used across ToolService reads, contract validation, and EligibilityService (STD-09 / R-04).
func evaluateToolRuntimeHealthProof(
	tool *ToolDefinition,
	status RuntimeAvailabilityStatus,
	now time.Time,
	maxAge time.Duration,
) (RuntimeAvailabilityStatus, bool) {
	normHealth := strings.ToLower(strings.TrimSpace(status.HealthStatus))
	if !status.IsAvailable || normHealth != "available" {
		if status.IsAvailable || normHealth == "available" {
			status.IsAvailable = false
			status.HealthStatus = "unverified"
			status.Message = "Runtime availability flags are inconsistent and treated as unverified"
		}
		if strings.TrimSpace(status.Message) == "" {
			st := normHealth
			if st == "" {
				st = "unverified"
			}
			status.Message = fmt.Sprintf("tool runtime is %q (not available)", st)
		}
		return status, false
	}
	if status.CheckedAt.IsZero() {
		status.IsAvailable = false
		status.HealthStatus = "unverified"
		status.Message = "Runtime availability report is missing checked_at and is unverified"
		return status, false
	}
	if status.CheckedAt.After(now.Add(maxRuntimeHealthFutureSkew)) {
		status.IsAvailable = false
		status.HealthStatus = "stale"
		status.Message = "Runtime availability report carries a future timestamp beyond allowed clock skew and is stale"
		return status, false
	}
	if status.ExpiresAt.IsZero() {
		status.IsAvailable = false
		if maxAge > 0 && now.Sub(status.CheckedAt) > maxAge {
			status.HealthStatus = "stale"
			status.Message = "Runtime availability report exceeded freshness TTL and is stale"
		} else {
			status.HealthStatus = "unverified"
			status.Message = "Runtime availability proof is missing authoritative expires_at and is unverified"
		}
		return status, false
	}
	if !now.Before(status.ExpiresAt) || (maxAge > 0 && now.Sub(status.CheckedAt) > maxAge) {
		status.IsAvailable = false
		status.HealthStatus = "stale"
		status.Message = "Runtime availability report exceeded freshness TTL and is stale"
		return status, false
	}
	if tool != nil {
		if sv := strings.TrimSpace(tool.Version.SemVer); sv != "" && strings.TrimSpace(status.ToolVersion) != "" && strings.TrimSpace(status.ToolVersion) != sv {
			status.IsAvailable = false
			status.HealthStatus = "unverified"
			status.Message = fmt.Sprintf("Runtime health proof bound to tool version %q does not match pinned version %q (STD-09)", status.ToolVersion, sv)
			return status, false
		}
		if digest := strings.TrimSpace(status.DependenciesDigest); digest != "" {
			if actual := computeToolDependenciesDigest(tool); actual != "" && digest != actual {
				status.IsAvailable = false
				status.HealthStatus = "unverified"
				status.Message = "Runtime health proof dependencies_digest no longer matches tool dependencies (STD-09)"
				return status, false
			}
		}
		// P3-3 / STD-09: When status.RuntimeID is present and tool declares Settings refs, verify exact RuntimeID binding.
		if rtID := strings.TrimSpace(status.RuntimeID); rtID != "" {
			if refIDs, kinds := collectToolSettingsDependencyRefs(tool); len(refIDs) > 0 {
				if _, ok := kinds[rtID]; !ok {
					status.IsAvailable = false
					status.HealthStatus = "unverified"
					status.Message = fmt.Sprintf("Runtime health proof runtime_id %q is not bound to tool %q version %q (STD-09)", rtID, tool.ID, tool.Version.SemVer)
					return status, false
				}
			}
		}
	}
	return status, true
}

// projectFreshRuntimeAvailability projects an expired, untimestamped, or future-skewed 'available'
// runtime status safely as 'stale'/'unverified' on read without mutating the immutable ToolDefinition contract (AUDIT-E / STD-09).
func (s *DefaultToolService) projectFreshRuntimeAvailability(status RuntimeAvailabilityStatus, now time.Time) RuntimeAvailabilityStatus {
	projected, _ := evaluateToolRuntimeHealthProof(nil, status, now, s.effectiveRuntimeHealthMaxAge())
	return projected
}

func (s *DefaultToolService) projectToolRuntimeAvailability(tool *ToolDefinition, now time.Time) RuntimeAvailabilityStatus {
	if tool == nil {
		return unverifiedRuntimeAvailability()
	}
	projected, _ := evaluateToolRuntimeHealthProof(tool, tool.RuntimeAvailability, now, s.effectiveRuntimeHealthMaxAge())
	return projected
}

// ensureAuth safely extracts an AuthContext even if nil was passed.
func ensureAuth(auth *AuthContext) AuthContext {
	if auth == nil {
		return AuthContext{
			PrincipalID: "anonymous",
			Permissions: make(map[string]bool),
		}
	}
	return *auth
}

// getScopedTool resolves a tool definition strictly inside the validated tenant and caller environment scope.
func (s *DefaultToolService) getScopedTool(ctx context.Context, ac AuthContext, tenantRef TenantRef, toolID string) (*ToolDefinition, error) {
	return s.getScopedToolVersion(ctx, ac, tenantRef, toolID, "")
}

// getScopedToolVersion resolves either the latest tool (when version is blank) or an exact
// historical version (when version is non-blank) strictly inside the validated tenant and
// caller environment scope (AUDIT-G).
func (s *DefaultToolService) getScopedToolVersion(ctx context.Context, ac AuthContext, tenantRef TenantRef, toolID, version string) (*ToolDefinition, error) {
	tenant := strings.TrimSpace(tenantRef)
	id := strings.TrimSpace(toolID)
	ver := strings.TrimSpace(version)
	if tenant == "" || id == "" {
		return nil, nil
	}
	var tool *ToolDefinition
	var err error
	if ver != "" {
		if !isPinnedToolVersion(ver) {
			return nil, nil
		}
		if vs, ok := s.store.(VersionedToolStore); ok {
			tool, err = vs.GetByVersion(ctx, tenant, id, ver)
		} else {
			tool, err = s.store.Get(ctx, tenant, id)
			if err == nil && tool != nil && strings.TrimSpace(tool.Version.SemVer) != ver && strings.TrimSpace(tool.Version.VersionID) != ver {
				tool = nil
			}
		}
	} else {
		tool, err = s.store.Get(ctx, tenant, id)
	}
	if err != nil || tool == nil {
		return nil, err
	}
	if strings.TrimSpace(tool.TenantID) != tenant || strings.TrimSpace(tool.ID) != id || !EnvironmentVisibleToCaller(ac, tool.EnvironmentID) {
		return nil, nil
	}
	return tool, nil
}

// -------------------------------------------------------------------------
// Class 0: Inspect Tool Implementation (CAP-STD-003 §12, §16)
// -------------------------------------------------------------------------

// InspectTool performs deep inspection of the Tool functional contract.
// - Enforces tenant isolation and anti-oracle uniform 404 (never leaks existence).
// - Enforces perm.studio.library.read.
// - Enforces REQ-OBJ-009 owner unknown normalization.
// - Decouples runtime availability: offline provider still returns 200 with complete valid definition.
func (s *DefaultToolService) InspectTool(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string) (*InspectToolResponse, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	// 1. Validate tenant scoping
	if errEnv := ValidateTenantScope(ac, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Validate read permission (governed strictly by perm.studio.library.read)
	if !ac.CanReadAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Validate tool ID parameter
	trimmedToolID := strings.TrimSpace(toolID)
	if trimmedToolID == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Tool ID is required for inspection", corrID, 400, false)
	}

	// 4. Retrieve tool from store within validated tenant and caller environment scope
	trimmedTenant := strings.TrimSpace(tenantRef)
	tool, err := s.getScopedTool(ctx, ac, trimmedTenant, trimmedToolID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve tool: %v", err), corrID, 500, true)
	}

	// 5. Anti-oracle uniform 404: if not found in this tenant or environment scope, return 404
	if tool == nil {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}

	// 6. REQ-OBJ-009: Normalize owner and apply unified proof-bound freshness projection on read (AUDIT-E / STD-09)
	tool.Owner.Normalize()
	now := s.nowTime()
	projectedAvail := s.projectToolRuntimeAvailability(tool, now)
	tool.RuntimeAvailability = projectedAvail

	// 7. Assemble Class 0 inspection response
	resp := &InspectToolResponse{
		Tool:                tool,
		RuntimeAvailability: projectedAvail,
		IsExecutable:        false, // REQ-PROD-006: definition inspection never confers execution rights
		CorrelationID:       corrID,
		InspectedAt:         now,
	}

	return resp, nil
}

// InspectToolVersion performs deep Class 0 inspection of a specific pinned historical or current
// version of a Tool contract without falling back to latest (AUDIT-G).
func (s *DefaultToolService) InspectToolVersion(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, version string) (*InspectToolResponse, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	if errEnv := ValidateTenantScope(ac, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if !ac.CanReadAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	trimmedToolID := strings.TrimSpace(toolID)
	if trimmedToolID == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Tool ID is required for version inspection", corrID, 400, false)
	}
	trimmedVer := strings.TrimSpace(version)
	if hasControlRune(version) || !isPinnedToolVersion(trimmedVer) {
		return nil, NewInvalidMetadataError("Explicit pinned tool version is required", corrID)
	}
	trimmedTenant := strings.TrimSpace(tenantRef)
	tool, err := s.getScopedToolVersion(ctx, ac, trimmedTenant, trimmedToolID, trimmedVer)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to retrieve tool version: %v", err), corrID, 500, true)
	}
	if tool == nil {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}
	tool.Owner.Normalize()
	now := s.nowTime()
	projectedAvail := s.projectToolRuntimeAvailability(tool, now)
	tool.RuntimeAvailability = projectedAvail
	return &InspectToolResponse{
		Tool:                tool,
		RuntimeAvailability: projectedAvail,
		IsExecutable:        false, // REQ-PROD-006
		CorrelationID:       corrID,
		InspectedAt:         now,
	}, nil
}

// ListToolVersions lists all authorized historical and current versions for a Tool (AUDIT-G).
func (s *DefaultToolService) ListToolVersions(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string) ([]*ToolDefinition, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	if errEnv := ValidateTenantScope(ac, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if !ac.CanReadAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	trimmedToolID := strings.TrimSpace(toolID)
	if trimmedToolID == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Tool ID is required to list versions", corrID, 400, false)
	}
	trimmedTenant := strings.TrimSpace(tenantRef)
	var raw []*ToolDefinition
	var err error
	if vs, ok := s.store.(VersionedToolStore); ok {
		raw, err = vs.ListVersions(ctx, trimmedTenant, trimmedToolID)
	} else {
		var single *ToolDefinition
		single, err = s.store.Get(ctx, trimmedTenant, trimmedToolID)
		if single != nil {
			raw = []*ToolDefinition{single}
		}
	}
	if err != nil {
		if errors.Is(err, ErrInvalidIdentifier) {
			return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to list tool versions: %v", err), corrID, 500, true)
	}
	now := s.nowTime()
	visible := make([]*ToolDefinition, 0, len(raw))
	for _, t := range raw {
		if t == nil || strings.TrimSpace(t.TenantID) != trimmedTenant || strings.TrimSpace(t.ID) != trimmedToolID || !EnvironmentVisibleToCaller(ac, t.EnvironmentID) {
			continue
		}
		t.Owner.Normalize()
		t.RuntimeAvailability = s.projectToolRuntimeAvailability(t, now)
		visible = append(visible, t)
	}
	if len(visible) == 0 {
		return nil, NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}
	return visible, nil
}

// -------------------------------------------------------------------------

// ValidateToolContract evaluates a Tool definition against the 100% deterministic local rule checklist.
// Operates without AI models, network, or external daemons (REQ-PROD-016, REQ-AI-001).
// Strictly enforces anti-agent boundary defense (REQ-AI-002).
func (s *DefaultToolService) ValidateToolContract(ctx context.Context, auth *AuthContext, req *ValidateToolContractRequest) (*ValidationResult, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	if req == nil {
		return nil, NewError(ErrorCodeInvalidContract, "Validation request cannot be nil", corrID, 400, false)
	}

	// 1. Validate tenant scoping
	if errEnv := ValidateTenantScope(ac, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Validate read permission
	if !ac.CanReadAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Resolve target tool definition
	tenantRef := strings.TrimSpace(req.TenantRef)
	var target *ToolDefinition
	if req.Tool != nil {
		target = req.Tool.Clone()
		if strings.TrimSpace(target.TenantID) == "" {
			target.TenantID = tenantRef
		} else if strings.TrimSpace(target.TenantID) != tenantRef {
			return nil, NewAssetNotFoundError(target.ID, tenantRef, corrID)
		}
		if !EnvironmentVisibleToCaller(ac, target.EnvironmentID) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "Tool environment violates caller authorized scope (cross-scope-blocked)", corrID, 403, false)
		}
	} else if strings.TrimSpace(req.ToolID) != "" {
		existing, err := s.getScopedTool(ctx, ac, tenantRef, strings.TrimSpace(req.ToolID))
		if err != nil {
			return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to lookup tool: %v", err), corrID, 500, true)
		}
		if existing == nil {
			return nil, NewAssetNotFoundError(req.ToolID, tenantRef, corrID)
		}
		target = existing
	} else {
		return nil, NewError(ErrorCodeInvalidContract, "Either Tool object or ToolID must be provided for contract validation", corrID, 400, false)
	}

	// 4. Project unified proof-bound freshness TTL on decoupled runtime availability and execute deterministic checklist
	target.RuntimeAvailability = s.projectToolRuntimeAvailability(target, s.nowTime())
	result := DeterministicValidateToolContract(target, corrID)
	return result, nil
}

// DeterministicValidateToolContract executes the 100% local rule checklist without any AI models (REQ-PROD-016).
func DeterministicValidateToolContract(tool *ToolDefinition, correlationID string) *ValidationResult {
	if correlationID == "" {
		correlationID = GenerateCorrelationID()
	}

	var issues []ValidationIssue
	checkedRules := []string{
		"CHK-TOOL-IDENTITY",
		"CHK-EXECUTION-NATURE",
		"CHK-OPERATIONS-SCOPE",
		"CHK-PARAMETERS-TYPING",
		"CHK-ANTI-AGENT-BOUNDARY",
		"CHK-OWNER-NORMALIZATION",
		"CHK-ACTION-RISK-CLASS",
		"CHK-SIDE-EFFECTS-PROFILE",
		"CHK-DEPENDENCY-INTEGRITY",
		"CHK-DECOUPLED-RUNTIME",
	}

	if tool == nil {
		return &ValidationResult{
			Valid: false,
			Issues: []ValidationIssue{{
				Field:    "tool",
				Code:     "nil-tool",
				Severity: "error",
				Message:  "Tool definition cannot be nil",
			}},
			CompletenessScore:      0,
			CheckedRules:           checkedRules,
			NonAgentConfirmed:      false,
			DeterministicValidated: true,
			DecoupledRuntimeStatus: "unverified",
			CorrelationID:          correlationID,
			ValidatedAt:            time.Now().UTC(),
		}
	}

	if tool.FunctionalState != "" && !tool.FunctionalState.IsValid() {
		issues = append(issues, ValidationIssue{
			Field:    "functional_state",
			Code:     "invalid-functional-state",
			Severity: "error",
			Message:  fmt.Sprintf("Invalid functional state %q under CAP-STD-003 §14", tool.FunctionalState),
		})
	}

	totalChecks := 10
	passedChecks := 0

	// 1. CHK-TOOL-IDENTITY
	identityPass := true
	if strings.TrimSpace(tool.ID) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "id",
			Code:     "missing-tool-id",
			Severity: "error",
			Message:  "Tool ID is mandatory and cannot be blank",
		})
		identityPass = false
	}
	if strings.TrimSpace(tool.Name) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "name",
			Code:     "missing-tool-name",
			Severity: "error",
			Message:  "Tool name is mandatory and cannot be blank",
		})
		identityPass = false
	}
	if strings.TrimSpace(tool.Purpose) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "purpose",
			Code:     "missing-tool-purpose",
			Severity: "error",
			Message:  "Tool functional purpose statement is mandatory under CAP-STD-003 §3",
		})
		identityPass = false
	}
	if identityPass {
		passedChecks++
	}

	// 2. CHK-EXECUTION-NATURE
	if tool.ExecutionNature.IsValid() {
		passedChecks++
	} else {
		issues = append(issues, ValidationIssue{
			Field:    "execution_nature",
			Code:     "invalid-execution-nature",
			Severity: "error",
			Message:  fmt.Sprintf("Invalid execution nature %q; must be 'deterministic', 'ai-capable', or 'manual'", tool.ExecutionNature),
		})
	}

	// 3. CHK-OPERATIONS-SCOPE
	opsValid := true
	validOpCount := 0
	for i, opName := range tool.SupportedOperations {
		if strings.TrimSpace(opName) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("supported_operations[%d]", i),
				Code:     "unsupported-operation",
				Severity: "error",
				Message:  "Supported operation name cannot be blank or whitespace",
			})
			opsValid = false
			continue
		}
		validOpCount++
	}
	for i, op := range tool.Operations {
		if strings.TrimSpace(op.OperationID) == "" || strings.TrimSpace(op.Name) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("operations[%d]", i),
				Code:     "unsupported-operation",
				Severity: "error",
				Message:  "Operation must declare non-blank operation_id and name",
			})
			opsValid = false
			continue
		}
		validOpCount++
	}
	if validOpCount == 0 {
		issues = append(issues, ValidationIssue{
			Field:    "supported_operations",
			Code:     "unsupported-operation",
			Severity: "error",
			Message:  "Tool must declare at least one non-blank supported operation",
		})
		opsValid = false
	}
	if opsValid {
		passedChecks++
	}

	// 4. CHK-PARAMETERS-TYPING
	paramPass := true
	for i, param := range tool.Parameters {
		if strings.TrimSpace(param.Name) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("parameters[%d].name", i),
				Code:     "missing-parameter-name",
				Severity: "error",
				Message:  "Parameter name cannot be blank",
			})
			paramPass = false
		}
		if strings.TrimSpace(param.Type) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("parameters[%d].type", i),
				Code:     "missing-parameter-type",
				Severity: "error",
				Message:  "Parameter type cannot be blank",
			})
			paramPass = false
		}
	}
	for i, op := range tool.Operations {
		for j, param := range op.Parameters {
			if strings.TrimSpace(param.Name) == "" || strings.TrimSpace(param.Type) == "" {
				issues = append(issues, ValidationIssue{
					Field:    fmt.Sprintf("operations[%d].parameters[%d]", i, j),
					Code:     "invalid-operation-parameter",
					Severity: "error",
					Message:  "Operation parameter must declare name and type",
				})
				paramPass = false
			}
		}
	}
	if paramPass {
		passedChecks++
	}

	// 5. CHK-ANTI-AGENT-BOUNDARY (REQ-AI-002, CAP-STD-003 §1, §25)
	// AI-capable tools must NEVER morph into an Agent (no planning loops, prompt goals, agent team roles).
	// Enforces both structural ToolContractBoundary invariants and defense-in-depth keyword scanning across metadata and operations.
	nonAgentConfirmed := true
	if boundaryIssues := validateToolContractBoundary(tool.Boundary); len(boundaryIssues) > 0 {
		issues = append(issues, boundaryIssues...)
		nonAgentConfirmed = false
	}
	forbiddenAgentKeywords := []string{
		"planning_loop", "autonomous_loop", "agent_team", "goal_prompt",
		"agent_role", "loop_autonomy", "subagent_spawn", "sub_agent_spawn", "self_direct",
	}

	var textParts []string
	textParts = append(textParts, tool.ID, tool.Name, tool.DisplayName, tool.Description, tool.Purpose, tool.SideEffects.Description)
	textParts = append(textParts, tool.Limitations...)
	textParts = append(textParts, tool.SupportedOperations...)
	appendParams := func(params []Parameter) {
		for _, param := range params {
			textParts = append(textParts, param.Name, param.Description)
			if param.DefaultValue != nil {
				textParts = append(textParts, fmt.Sprint(param.DefaultValue))
			}
		}
	}
	appendParams(tool.Parameters)
	appendParams(tool.OutputParameters)
	for _, op := range tool.Operations {
		textParts = append(textParts, op.OperationID, op.Name, op.Description, op.SideEffectContext.Description)
		appendParams(op.Parameters)
		appendParams(op.OutputParameters)
	}
	if tool.InputContract != nil {
		for _, param := range tool.InputContract.Parameters {
			textParts = append(textParts, param.Name, param.Description)
		}
	}
	// Scan each metadata field independently so adjacent fields (e.g. ID "agent" + Name "Team Metrics") cannot synthesize false-positive phrases across boundaries.
	matchedKeyword := ""
	for _, part := range textParts {
		if strings.TrimSpace(part) == "" {
			continue
		}
		fieldFolded := normalizeAgentScanField(part, false)
		fieldCamel := normalizeAgentScanField(part, true)
		for _, kw := range forbiddenAgentKeywords {
			if strings.Contains(fieldFolded, kw) || strings.Contains(fieldCamel, kw) {
				matchedKeyword = kw
				break
			}
		}
		if matchedKeyword != "" {
			break
		}
	}
	if matchedKeyword != "" {
		issues = append(issues, ValidationIssue{
			Field:    "anti_agent_boundary",
			Code:     "anti-agent-boundary-violation",
			Severity: "error",
			Message:  fmt.Sprintf("Tool definition contains agent-exclusive keyword %q. AI-capable tools must remain bounded capability contracts and cannot assume Agent roles (REQ-AI-002).", matchedKeyword),
		})
		nonAgentConfirmed = false
	}
	if nonAgentConfirmed {
		passedChecks++
	}

	// 6. CHK-OWNER-NORMALIZATION (REQ-OBJ-009)
	// Missing or unresolvable owner normalizes to "owner unknown", is_unknown: true
	if tool.Owner.IsUnknown || tool.Owner.OwnerName == "owner unknown" || strings.TrimSpace(tool.Owner.OwnerID) == "" {
		issues = append(issues, ValidationIssue{
			Field:    "owner",
			Code:     "owner-normalized",
			Severity: "info",
			Message:  "Owner normalized to 'owner unknown' under REQ-OBJ-009",
		})
	}
	passedChecks++

	// 7. CHK-ACTION-RISK-CLASS
	validActionClass := tool.ActionClass >= ActionClass0Observation && tool.ActionClass <= ActionClass4Destructive
	if validActionClass {
		passedChecks++
	} else {
		issues = append(issues, ValidationIssue{
			Field:    "action_class",
			Code:     "invalid-action-class",
			Severity: "error",
			Message:  fmt.Sprintf("Invalid ActionClass %d; must be 0 (Observation), 1 (Assessment), 2 (Preparation), 3 (Effect), or 4 (Destructive)", tool.ActionClass),
		})
	}

	// 8. CHK-SIDE-EFFECTS-PROFILE
	sideEffectsPass := true
	if tool.RiskClassification == RiskClassificationHigh || tool.RiskClassification == RiskClassificationCritical {
		if !tool.SideEffects.HasSideEffects && strings.TrimSpace(tool.SideEffects.Description) == "" {
			issues = append(issues, ValidationIssue{
				Field:    "side_effects",
				Code:     "undeclared-high-risk-side-effects",
				Severity: "warning",
				Message:  "High or critical risk tools should explicitly declare side effect context and reversibility",
			})
			sideEffectsPass = false
		}
	}
	if sideEffectsPass {
		passedChecks++
	}

	// 9. CHK-DEPENDENCY-INTEGRITY
	depPass := true
	for i, dep := range tool.Dependencies {
		if strings.TrimSpace(dep.RefID) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("dependencies[%d].ref_id", i),
				Code:     "missing-dependency-ref",
				Severity: "error",
				Message:  "Dependency ref_id cannot be blank",
			})
			depPass = false
		}
		if strings.TrimSpace(dep.Kind) == "" {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("dependencies[%d].kind", i),
				Code:     "missing-dependency-kind",
				Severity: "error",
				Message:  "Dependency kind cannot be blank",
			})
			depPass = false
		}
	}
	if depPass {
		passedChecks++
	}

	// 10. CHK-DECOUPLED-RUNTIME (CAP-STD-003 §8, §25 Given 1)
	// Tool definition validity is strictly decoupled from runtime availability.
	// Only an explicitly timestamped available report from an owner runtime maps to "available".
	normHealth := strings.ToLower(strings.TrimSpace(tool.RuntimeAvailability.HealthStatus))
	var decoupledStatus string
	if tool.RuntimeAvailability.IsAvailable && normHealth == "available" && !tool.RuntimeAvailability.CheckedAt.IsZero() {
		decoupledStatus = "available"
	} else {
		switch normHealth {
		case "unavailable":
			decoupledStatus = "unavailable"
			issues = append(issues, ValidationIssue{
				Field:    "runtime_availability",
				Code:     "runtime-provider-offline",
				Severity: "info",
				Message:  "Runtime daemon is offline; tool contract specification remains valid under decoupled availability model (CAP-STD-003 §25)",
			})
		case "partial", "stale", "degraded":
			decoupledStatus = normHealth
			issues = append(issues, ValidationIssue{
				Field:    "runtime_availability",
				Code:     "runtime-availability-" + normHealth,
				Severity: "info",
				Message:  fmt.Sprintf("Runtime availability is %q; contract validation remains decoupled from owner-runtime health (CAP-STD-003 §25)", normHealth),
			})
		case "", "unverified", "available":
			decoupledStatus = "unverified"
			issues = append(issues, ValidationIssue{
				Field:    "runtime_availability",
				Code:     "runtime-availability-unverified",
				Severity: "info",
				Message:  "Runtime availability is unverified; awaiting a timestamped authoritative owner-runtime report (CAP-STD-003 §8, §25)",
			})
		default:
			decoupledStatus = "unknown"
			issues = append(issues, ValidationIssue{
				Field:    "runtime_availability",
				Code:     "runtime-availability-unknown",
				Severity: "info",
				Message:  "Runtime availability health status is unrecognized and treated as unknown (CAP-STD-003 §8, §25)",
			})
		}
	}
	passedChecks++

	// Determine overall validity: valid if there are zero errors (warnings and infos are acceptable)
	isValid := true
	for _, issue := range issues {
		if issue.Severity == "error" {
			isValid = false
			break
		}
	}

	score := float64(passedChecks) / float64(totalChecks)

	return &ValidationResult{
		Valid:                  isValid,
		Issues:                 issues,
		CompletenessScore:      score,
		CheckedRules:           checkedRules,
		IsAICapable:            tool.ExecutionNature == ExecutionNatureAICapable,
		NonAgentConfirmed:      nonAgentConfirmed,
		DeterministicValidated: true,
		DecoupledRuntimeStatus: decoupledStatus,
		CorrelationID:          correlationID,
		ValidatedAt:            time.Now().UTC(),
	}
}

// -------------------------------------------------------------------------
// Class 2: Create Draft Tool Implementation (CAP-STD-003 §10, §12)
// -------------------------------------------------------------------------

// CreateDraftTool creates a new mutable Tool functional definition in state 'draft'.
// - Governed by perm.studio.artifact.manage (via CanManageAssetKind).
// - Rejects cross-tenant mutation with 403 cross-tenant-mutation-forbidden.
// - Normalizes missing/blank owner to 'owner unknown' (REQ-OBJ-009).
// - Enforces initial functional state strictly as 'draft'.
func (s *DefaultToolService) CreateDraftTool(ctx context.Context, auth *AuthContext, req *CreateDraftToolRequest) (*ToolDefinition, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	if req == nil {
		return nil, NewError(ErrorCodeInvalidMetadata, "CreateDraftTool request cannot be nil", corrID, 400, false)
	}

	// 1. Validate tenant scoping
	tenantRef := strings.TrimSpace(req.TenantRef)
	if errEnv := ValidateTenantScope(ac, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// Cross-tenant mutation is strictly forbidden even in MSSP mode
	callerTenant := strings.TrimSpace(ac.TenantID)
	if callerTenant != "" && tenantRef != callerTenant {
		return nil, NewError(ErrorCodeCrossTenantMutationForbidden,
			fmt.Sprintf("Cross-tenant draft creation from %q to %q is strictly forbidden", callerTenant, tenantRef),
			corrID, 403, false)
	}

	// 2. Validate authoring permission and resolve authorized environment scope
	if !ac.CanManageAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corrID)
	}
	resolvedEnv, envErr := resolveMutationEnvironment(ac, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}

	// 3. Validate mandatory fields
	toolID := strings.TrimSpace(req.ID)
	if toolID == "" {
		toolID = fmt.Sprintf("tool-%s", GenerateCorrelationID()[5:17])
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, NewInvalidMetadataError("Tool name is required", corrID)
	}

	purpose := strings.TrimSpace(req.Purpose)
	if purpose == "" {
		return nil, NewInvalidMetadataError("Tool purpose statement is required under CAP-STD-003 §3", corrID)
	}

	execNature := req.ExecutionNature
	if execNature == "" {
		execNature = ExecutionNatureDeterministic
	}
	if !execNature.IsValid() {
		return nil, NewInvalidMetadataError(fmt.Sprintf("Invalid execution nature %q", execNature), corrID)
	}

	if boundaryIssues := validateToolContractBoundary(req.Boundary); len(boundaryIssues) > 0 {
		return nil, NewError(ErrorCodeInvalidContract, boundaryIssues[0].Message, corrID, 400, false)
	}
	boundary := req.Boundary
	if strings.TrimSpace(boundary.ObjectKind) == "" {
		boundary.ObjectKind = string(AssetKindTool)
	} else {
		boundary.ObjectKind = strings.ToLower(strings.TrimSpace(boundary.ObjectKind))
	}

	// 4. Normalize Owner (REQ-OBJ-009)
	owner := req.Owner
	owner.Normalize()

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = name
	}

	now := time.Now().UTC()
	actor := sanitizeAuditActor(ac.PrincipalID)

	reason := scrubAuditText(strings.TrimSpace(req.Reason))
	if reason == "" {
		reason = "Initial draft creation"
	}

	createMetaJSON, encErr := encodeCanonicalAuditJSON(map[string]any{
		"action":           "create_draft",
		"tool_id":          scrubAuditValue(toolID),
		"name":             scrubAuditValue(name),
		"display_name":     scrubAuditValue(displayName),
		"functional_state": string(ToolStateDraft),
		"owner":            ownerAuditMap(owner),
	})
	if encErr != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize draft creation audit record: %v", encErr), corrID, 500, false)
	}

	audit := []AuditRecord{
		{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			Version:       "0.1.0",
			TenantID:      tenantRef,
			EnvironmentID: resolvedEnv,
			CorrelationID: corrID,
			Action:        "create_draft",
			NewMetadata:   createMetaJSON,
		},
	}

	supportedOps := cloneStrings(req.SupportedOperations)
	if len(supportedOps) == 0 && len(req.Operations) > 0 {
		for _, op := range req.Operations {
			if strings.TrimSpace(op.Name) != "" {
				supportedOps = append(supportedOps, op.Name)
			}
		}
	}

	providerRefs, err := normalizeProviderRefs(req.ProviderRefs)
	if err != nil {
		return nil, NewInvalidMetadataError(err.Error(), corrID)
	}

	tool := &ToolDefinition{
		ID:                  toolID,
		TenantID:            tenantRef,
		EnvironmentID:       resolvedEnv,
		Name:                name,
		DisplayName:         displayName,
		Description:         req.Description,
		Purpose:             purpose,
		Owner:               owner,
		Version:             VersionInfo{VersionID: "v0.1.0", SemVer: "0.1.0", CreatedAt: now, IsImmutable: false},
		FunctionalState:     ToolStateDraft, // Strictly 'draft'
		ExecutionNature:     execNature,
		Boundary:            boundary,
		SupportedOperations: supportedOps,
		Operations:          cloneToolOperations(req.Operations),
		Parameters:          cloneParameters(req.Parameters),
		OutputParameters:    cloneParameters(req.OutputParameters),
		Dependencies:        cloneDependencies(req.Dependencies),
		ProviderRefs:        providerRefs,
		Consumers:           cloneConsumers(req.Consumers),
		ActionClass:         req.ActionClass,
		RiskClassification:  req.RiskClassification,
		SideEffects:         req.SideEffects,
		Limitations:         cloneStrings(req.Limitations),
		RuntimeAvailability: unverifiedRuntimeAvailability(),
		Provenance: Provenance{
			CreatedBy:       actor,
			CreatedAt:       now,
			UpdatedBy:       actor,
			UpdatedAt:       now,
			ProvenanceChain: []string{fmt.Sprintf("draft:%s:%s", tenantRef, toolID)},
		},
		AuditTrail: audit,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	// 5. Persist atomically without overwriting existing draft or immutable definitions.
	if err := s.store.Create(ctx, tool); err != nil {
		if errors.Is(err, ErrToolAlreadyExists) {
			return nil, NewError(ErrorCodeToolAlreadyExists,
				fmt.Sprintf("Tool %q already exists in tenant %q; create cannot overwrite existing definitions", toolID, req.TenantRef),
				corrID, 409, false)
		}
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to store tool: %v", err), corrID, 500, true)
	}

	return tool.Clone(), nil
}

func summarizeValidationErrors(issues []ValidationIssue) string {
	var parts []string
	for _, iss := range issues {
		if iss.Severity == "error" {
			parts = append(parts, fmt.Sprintf("%s: %s", iss.Code, iss.Message))
		}
	}
	return strings.Join(parts, "; ")
}

// -------------------------------------------------------------------------
// Class 2: Update Draft Tool Implementation (CAP-STD-003 §10, §12)
// -------------------------------------------------------------------------

// UpdateDraftTool updates an existing draft Tool functional definition.
//   - Immutability enforcement: Only tools in state 'draft' may be mutated.
//     Attempting to mutate a non-draft tool returns 400 immutable-asset-mutation.
//   - Rejects states 'published' and 'deployed' (forbidden under STD-1).
//   - Rejects cross-tenant mutation with 403 cross-tenant-mutation-forbidden.
func (s *DefaultToolService) UpdateDraftTool(ctx context.Context, auth *AuthContext, req *UpdateDraftToolRequest) (*ToolDefinition, error) {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	if req == nil {
		return nil, NewError(ErrorCodeInvalidMetadata, "UpdateDraftTool request cannot be nil", corrID, 400, false)
	}

	// 1. Validate tenant scoping
	tenantRef := strings.TrimSpace(req.TenantRef)
	if errEnv := ValidateTenantScope(ac, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// Cross-tenant mutation check
	callerTenant := strings.TrimSpace(ac.TenantID)
	if callerTenant != "" && tenantRef != callerTenant {
		return nil, NewError(ErrorCodeCrossTenantMutationForbidden,
			fmt.Sprintf("Cross-tenant draft update from %q to %q is strictly forbidden", callerTenant, tenantRef),
			corrID, 403, false)
	}

	// 2. Validate authoring permission
	if !ac.CanManageAssetKind(AssetKindTool) {
		return nil, NewPermissionDeniedError(PermStudioArtifactManage, corrID)
	}

	// 3. Apply validation, transition rules, and mutation atomically under the store lock.
	toolID := strings.TrimSpace(req.ToolID)
	if toolID == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Tool ID is required for update", corrID, 400, false)
	}
	// Anti-oracle environment pre-check before immutability check inside UpdateDraft.
	scopedTool, scopeErr := s.getScopedTool(ctx, ac, tenantRef, toolID)
	if scopeErr != nil {
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to lookup tool: %v", scopeErr), corrID, 500, true)
	}
	if scopedTool == nil {
		return nil, NewAssetNotFoundError(toolID, tenantRef, corrID)
	}

	updated, err := s.store.UpdateDraft(ctx, tenantRef, toolID, func(existing *ToolDefinition) error {
		if !EnvironmentVisibleToCaller(ac, existing.EnvironmentID) {
			return ErrAssetNotFound
		}
		// State transition check: 'published' and 'deployed' are forbidden under STD-1, and only canonical exits from draft are allowed.
		if req.FunctionalState != "" {
			normState := strings.ToLower(strings.TrimSpace(string(req.FunctionalState)))
			if normState == "published" || normState == "deployed" {
				return NewInvalidMetadataError(
					fmt.Sprintf("Functional state %q is forbidden in STD-1 (CAP-STD-003 §14). Use 'available-reference'.", string(req.FunctionalState)),
					corrID,
				)
			}
			if !req.FunctionalState.IsValid() {
				return NewInvalidMetadataError(fmt.Sprintf("Invalid functional state %q", req.FunctionalState), corrID)
			}
			if !isAllowedDraftTransition(req.FunctionalState) {
				return NewInvalidMetadataError(
					fmt.Sprintf("Direct functional state transition from %q to %q is not allowed under CAP-STD-003 §14", existing.FunctionalState, req.FunctionalState),
					corrID,
				)
			}
		}

		if req.ExecutionNature != "" && !req.ExecutionNature.IsValid() {
			return NewInvalidMetadataError(fmt.Sprintf("Invalid execution nature %q", req.ExecutionNature), corrID)
		}
		if req.Boundary != nil {
			if boundaryIssues := validateToolContractBoundary(*req.Boundary); len(boundaryIssues) > 0 {
				return NewError(ErrorCodeInvalidContract, boundaryIssues[0].Message, corrID, 400, false)
			}
		}

		now := time.Now().UTC()
		actor := sanitizeAuditActor(ac.PrincipalID)

		// Capture exact pre-mutation snapshot before applying any field edits (AUDIT-D).
		beforeSnapshot := existing.Clone()
		prevState := existing.FunctionalState

		if strings.TrimSpace(req.Name) != "" {
			existing.Name = strings.TrimSpace(req.Name)
		}
		if strings.TrimSpace(req.DisplayName) != "" {
			existing.DisplayName = strings.TrimSpace(req.DisplayName)
		}
		if req.Description != "" {
			existing.Description = req.Description
		}
		if strings.TrimSpace(req.Purpose) != "" {
			existing.Purpose = strings.TrimSpace(req.Purpose)
		}
		if req.Owner != nil {
			owner := *req.Owner
			owner.Normalize()
			existing.Owner = owner
		}
		if req.ExecutionNature != "" {
			existing.ExecutionNature = req.ExecutionNature
		}
		if req.Boundary != nil {
			b := *req.Boundary
			if strings.TrimSpace(b.ObjectKind) == "" {
				b.ObjectKind = string(AssetKindTool)
			} else {
				b.ObjectKind = strings.ToLower(strings.TrimSpace(b.ObjectKind))
			}
			existing.Boundary = b
		} else if strings.TrimSpace(existing.Boundary.ObjectKind) == "" {
			existing.Boundary.ObjectKind = string(AssetKindTool)
		}
		if req.FunctionalState != "" {
			existing.FunctionalState = req.FunctionalState
		}
		if req.SupportedOperations != nil {
			existing.SupportedOperations = cloneStrings(req.SupportedOperations)
		}
		if req.Operations != nil {
			existing.Operations = cloneToolOperations(req.Operations)
		}
		if req.Parameters != nil {
			existing.Parameters = cloneParameters(req.Parameters)
		}
		if req.OutputParameters != nil {
			existing.OutputParameters = cloneParameters(req.OutputParameters)
		}
		if req.Dependencies != nil {
			existing.Dependencies = cloneDependencies(req.Dependencies)
		}
		if req.ProviderRefs != nil {
			providerRefs, pErr := normalizeProviderRefs(req.ProviderRefs)
			if pErr != nil {
				return NewInvalidMetadataError(pErr.Error(), corrID)
			}
			existing.ProviderRefs = providerRefs
		}
		if req.Consumers != nil {
			existing.Consumers = cloneConsumers(req.Consumers)
		}
		if req.ActionClass != nil {
			existing.ActionClass = *req.ActionClass
		}
		if req.RiskClassification != "" {
			existing.RiskClassification = req.RiskClassification
		}
		if req.SideEffects != nil {
			existing.SideEffects = *req.SideEffects
		}
		if req.Limitations != nil {
			existing.Limitations = cloneStrings(req.Limitations)
		}

		// Require full deterministic contract validation before promoting a draft to review-ready or available-reference.
		if stateRequiresValidatedContract(existing.FunctionalState) {
			valRes := DeterministicValidateToolContract(existing, corrID)
			if !valRes.Valid {
				return NewError(ErrorCodeInvalidContract,
					fmt.Sprintf("Cannot transition tool %q from %q to %q: contract validation failed (%s)",
						toolID, prevState, existing.FunctionalState, summarizeValidationErrors(valRes.Issues)),
					corrID, 400, false)
			}
		}

		action := "update_draft"
		if existing.FunctionalState != ToolStateDraft {
			existing.Version.IsImmutable = true
			action = "transition_state"
			existing.Provenance.ProvenanceChain = append(existing.Provenance.ProvenanceChain,
				fmt.Sprintf("state:%s->%s:%s:%s", prevState, existing.FunctionalState, existing.Version.SemVer, corrID))
		}

		existing.UpdatedAt = now
		existing.Provenance.UpdatedBy = actor
		existing.Provenance.UpdatedAt = now

		reason := scrubAuditText(strings.TrimSpace(req.Reason))
		if reason == "" {
			reason = "Draft tool update"
		}

		oldMeta, newMeta, diffErr := buildDraftToolAuditDiff(beforeSnapshot, existing)
		if diffErr != nil {
			return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to serialize draft tool audit diff: %v", diffErr), corrID, 500, false)
		}
		existing.AuditTrail = append(existing.AuditTrail, AuditRecord{
			Timestamp:     now,
			Actor:         actor,
			Reason:        reason,
			OldMetadata:   oldMeta,
			NewMetadata:   newMeta,
			Version:       existing.Version.SemVer,
			TenantID:      tenantRef,
			EnvironmentID: existing.EnvironmentID,
			CorrelationID: corrID,
			Action:        action,
		})
		return nil
	})
	if err != nil {
		var env *ErrorEnvelope
		if errors.As(err, &env) {
			return nil, env
		}
		if errors.Is(err, ErrAssetNotFound) {
			return nil, NewAssetNotFoundError(toolID, req.TenantRef, corrID)
		}
		if errors.Is(err, ErrImmutableAssetMutation) {
			return nil, NewImmutableAssetMutationError(toolID, "non-draft", corrID)
		}
		return nil, NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update tool: %v", err), corrID, 500, true)
	}

	return updated, nil
}

func equalSliceIgnoreNil[T any](a, b []T) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// buildDraftToolAuditDiff computes exact, lossless structured JSON pre-mutation vs post-mutation diffs
// across all mutable ToolDefinition contract fields without silently swallowing serialization errors (§71 / R-03).
func buildDraftToolAuditDiff(before, after *ToolDefinition) (string, string, error) {
	return buildStructuredDraftToolAuditDiff(before, after)
}

// -------------------------------------------------------------------------
// Operational Decoupled Runtime Health Updates
// -------------------------------------------------------------------------

// AuthenticatedRuntimeHealthReporter carries server-verified technical service identity
// for operational Tool runtime health reporting (SET-04 / SET-05 / NEW-01). It is NOT a user permission.
type AuthenticatedRuntimeHealthReporter struct {
	ReporterID          string
	TenantID            string
	EnvironmentID       string
	AuthoritativeSource string
}

type runtimeHealthReporterCtxKey struct{}

// WithAuthenticatedRuntimeHealthReporter attaches a server-verified runtime health reporter identity to ctx.
func WithAuthenticatedRuntimeHealthReporter(ctx context.Context, reporter AuthenticatedRuntimeHealthReporter) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, runtimeHealthReporterCtxKey{}, reporter)
}

// RuntimeHealthReporterFromContext extracts the server-verified runtime health reporter identity from ctx.
func RuntimeHealthReporterFromContext(ctx context.Context) (AuthenticatedRuntimeHealthReporter, bool) {
	if ctx == nil {
		return AuthenticatedRuntimeHealthReporter{}, false
	}
	v, ok := ctx.Value(runtimeHealthReporterCtxKey{}).(AuthenticatedRuntimeHealthReporter)
	return v, ok
}

// SetRuntimeAvailability atomically updates runtime availability status for the latest version of a Tool
// without modifying immutable contract definitions or propagating across other versions (STD-09).
func (s *DefaultToolService) SetRuntimeAvailability(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID string, status RuntimeAvailabilityStatus) error {
	return s.setToolRuntimeAvailability(ctx, auth, tenantRef, toolID, "", status)
}

// SetVersionRuntimeAvailability atomically updates runtime availability status strictly for a single
// exact pinned (tenantRef, toolID, version) bound to its version, runtime_id, dependencies_digest,
// and authoritative timestamps/expiry without affecting any other version (STD-09).
func (s *DefaultToolService) SetVersionRuntimeAvailability(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, version string, status RuntimeAvailabilityStatus) error {
	if !isPinnedToolVersion(strings.TrimSpace(version)) || hasControlRune(version) {
		return NewInvalidMetadataError("Explicit pinned tool version is required for versioned runtime availability update", GenerateCorrelationID())
	}
	return s.setToolRuntimeAvailability(ctx, auth, tenantRef, toolID, strings.TrimSpace(version), status)
}

func (s *DefaultToolService) setToolRuntimeAvailability(ctx context.Context, auth *AuthContext, tenantRef TenantRef, toolID, targetVersion string, status RuntimeAvailabilityStatus) error {
	corrID := GenerateCorrelationID()
	ac := ensureAuth(auth)

	trimmedTenant := strings.TrimSpace(tenantRef)
	if errEnv := ValidateTenantScope(ac, trimmedTenant, corrID); errEnv != nil {
		return errEnv
	}
	callerTenant := strings.TrimSpace(ac.TenantID)
	if callerTenant != "" && trimmedTenant != callerTenant {
		return NewError(ErrorCodeCrossTenantMutationForbidden,
			fmt.Sprintf("Cross-tenant runtime availability update from %q to %q is strictly forbidden", callerTenant, trimmedTenant),
			corrID, 403, false)
	}
	reporter, hasReporter := RuntimeHealthReporterFromContext(ctx)
	if !hasReporter ||
		validateStoreIdentifier(reporter.ReporterID, "reporter_id") != nil || isWildcardScopeSelector(reporter.ReporterID) ||
		validateStoreIdentifier(reporter.TenantID, "reporter_tenant_id") != nil || isWildcardScopeSelector(reporter.TenantID) {
		return NewError(ErrorCodePermissionDenied, "authenticated runtime health reporter service identity is required to report runtime availability", corrID, 403, false)
	}
	if strings.TrimSpace(reporter.TenantID) != trimmedTenant {
		return NewError(ErrorCodeCrossTenantMutationForbidden, "runtime health reporter tenant does not match target tenant", corrID, 403, false)
	}
	if reporter.EnvironmentID != "" && (validateStoreIdentifier(reporter.EnvironmentID, "reporter_environment_id") != nil || isWildcardScopeSelector(reporter.EnvironmentID)) {
		return NewError(ErrorCodeCrossScopeBlocked, "runtime health reporter environment is invalid", corrID, 403, false)
	}
	trimmedToolID := strings.TrimSpace(toolID)
	if trimmedToolID == "" {
		return NewError(ErrorCodeMissingAssetID, "Tool ID is required for runtime availability update", corrID, 400, false)
	}
	normalized, err := validateRuntimeAvailabilityStatus(status)
	if err != nil {
		return NewInvalidMetadataError(err.Error(), corrID)
	}
	if repSrc := strings.TrimSpace(reporter.AuthoritativeSource); repSrc != "" {
		if normalized.AuthoritativeSource != "" && normalized.AuthoritativeSource != repSrc {
			return NewError(ErrorCodePermissionDenied, "reported authoritative_source does not match authenticated runtime health reporter", corrID, 403, false)
		}
		if normalized.AuthoritativeSource == "" {
			normalized.AuthoritativeSource = repSrc
		}
	}
	now := s.nowTime()
	if !normalized.CheckedAt.IsZero() && normalized.CheckedAt.After(now.Add(maxRuntimeHealthFutureSkew)) {
		return NewInvalidMetadataError("runtime availability checked_at cannot be in the future beyond allowed clock skew", corrID)
	}

	var scopedTool *ToolDefinition
	var scopeErr error
	if targetVersion != "" {
		scopedTool, scopeErr = s.getScopedToolVersion(ctx, ac, trimmedTenant, trimmedToolID, targetVersion)
	} else {
		scopedTool, scopeErr = s.getScopedTool(ctx, ac, trimmedTenant, trimmedToolID)
	}
	if scopeErr != nil {
		return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to lookup tool: %v", scopeErr), corrID, 500, true)
	}
	if scopedTool == nil {
		return NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
	}
	if scopedTool.EnvironmentID != "" && strings.TrimSpace(reporter.EnvironmentID) != strings.TrimSpace(scopedTool.EnvironmentID) {
		return NewError(ErrorCodePermissionDenied, "runtime health reporter environment does not match tool environment", corrID, 403, false)
	}
	pinnedVer := strings.TrimSpace(scopedTool.Version.SemVer)
	if normalized.ToolVersion != "" && pinnedVer != "" && normalized.ToolVersion != pinnedVer {
		return NewInvalidMetadataError("reported tool_version does not match target pinned tool version (STD-09)", corrID)
	}
	depsDigest := computeToolDependenciesDigest(scopedTool)
	if normalized.DependenciesDigest != "" && normalized.DependenciesDigest != depsDigest {
		return NewInvalidMetadataError("reported dependencies_digest does not match canonical pinned tool dependencies (STD-09)", corrID)
	}

	// Never trust caller-supplied ExpiresAt; it is computed strictly from authoritative authority bounds below (STD-09).
	normalized.ExpiresAt = time.Time{}

	isOperationalStatus := normalized.HealthStatus != "unverified" && normalized.HealthStatus != "unknown"
	if isOperationalStatus && normalized.CheckedAt.IsZero() {
		return NewInvalidMetadataError(
			fmt.Sprintf("runtime availability status %q requires a non-zero checked_at timestamp", normalized.HealthStatus),
			corrID,
		)
	}

	maxAge := s.effectiveRuntimeHealthMaxAge()
	var authorityExpiresAt time.Time
	if s.runtimeHealthAuthority != nil {
		verRes, verErr := s.runtimeHealthAuthority.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{
			TenantID:            trimmedTenant,
			EnvironmentID:       scopedTool.EnvironmentID,
			ToolID:              trimmedToolID,
			ToolVersion:         pinnedVer,
			RuntimeID:           normalized.RuntimeID,
			DependenciesDigest:  depsDigest,
			ReporterPrincipalID: sanitizeAuditActor(ac.PrincipalID),
			Status:              normalized,
			ReportedAt:          now,
		})
		if verErr != nil || !verRes.Authorized {
			reason := "runtime health authority rejected availability report"
			if scrubbed := scrubAuditText(verRes.Reason); scrubbed != "" {
				reason = scrubbed
			}
			return NewError(ErrorCodePermissionDenied, reason, corrID, 403, false)
		}
		if strings.TrimSpace(verRes.AuthoritativeSource) != "" {
			normalized.AuthoritativeSource = strings.TrimSpace(verRes.AuthoritativeSource)
		}
		if strings.TrimSpace(verRes.EvidenceRef) != "" {
			normalized.EvidenceRef = strings.TrimSpace(verRes.EvidenceRef)
		}
		if strings.TrimSpace(verRes.RuntimeID) != "" {
			normalized.RuntimeID = strings.TrimSpace(verRes.RuntimeID)
		}
		if verRes.ProofVersion > 0 {
			normalized.ProofVersion = verRes.ProofVersion
		}
		if !verRes.CheckedAt.IsZero() {
			normalized.CheckedAt = verRes.CheckedAt.UTC()
		}
		// P2-3: Re-check future clock skew AFTER authoritative CheckedAt is applied!
		if !normalized.CheckedAt.IsZero() && normalized.CheckedAt.After(now.Add(maxRuntimeHealthFutureSkew)) {
			return NewInvalidMetadataError("authoritative runtime availability checked_at cannot be in the future beyond allowed clock skew (STD-09)", corrID)
		}
		if !verRes.ExpiresAt.IsZero() {
			authorityExpiresAt = verRes.ExpiresAt.UTC()
		}
		if verRes.FreshnessTTL > 0 && verRes.FreshnessTTL < maxAge {
			maxAge = verRes.FreshnessTTL
		}
	} else {
		if normalized.IsAvailable || normalized.HealthStatus == "available" {
			return NewError(
				ErrorCodePermissionDenied,
				"Unverified 'available' runtime declarations are forbidden without a wired CAP-STD-015 RuntimeHealthAuthority",
				corrID,
				403,
				false,
			)
		}
	}

	// Service-level monotonic watermark check AFTER resolving authoritative CheckedAt.
	if !scopedTool.RuntimeAvailability.CheckedAt.IsZero() {
		if normalized.CheckedAt.IsZero() || normalized.CheckedAt.Before(scopedTool.RuntimeAvailability.CheckedAt) {
			return NewStaleReferenceError(trimmedToolID, corrID)
		}
	}

	if isOperationalStatus {
		if normalized.AuthoritativeSource == "" || normalized.EvidenceRef == "" {
			return NewInvalidMetadataError(
				fmt.Sprintf("runtime availability status %q requires non-empty authoritative_source and evidence_ref provenance", normalized.HealthStatus),
				corrID,
			)
		}
	}

	normalized.ToolVersion = pinnedVer
	normalized.DependenciesDigest = depsDigest

	if normalized.HealthStatus == "available" {
		serviceCap := now.Add(maxAge)
		var expiresAt time.Time
		if !authorityExpiresAt.IsZero() {
			expiresAt = authorityExpiresAt
			if expiresAt.After(serviceCap) {
				expiresAt = serviceCap
			}
		} else {
			expiresAt = normalized.CheckedAt.Add(maxAge)
			if expiresAt.After(serviceCap) {
				expiresAt = serviceCap
			}
		}
		if !now.Before(expiresAt) {
			return NewStaleReferenceError(trimmedToolID, corrID)
		}
		normalized.ExpiresAt = expiresAt
	}

	var updateErr error
	if targetVersion != "" {
		verToUpdate := pinnedVer
		if verToUpdate == "" {
			verToUpdate = targetVersion
		}
		if vStore, ok := s.store.(VersionedRuntimeAvailabilityStore); ok {
			updateErr = vStore.UpdateVersionRuntimeAvailability(ctx, trimmedTenant, trimmedToolID, verToUpdate, normalized)
		} else {
			// P2-3: Never overwrite latest version with a historical version's health proof on stores lacking versioned availability!
			latest, latestErr := s.store.Get(ctx, trimmedTenant, trimmedToolID)
			if latestErr != nil || latest == nil ||
				(strings.TrimSpace(latest.Version.SemVer) != verToUpdate && strings.TrimSpace(latest.Version.VersionID) != targetVersion) {
				return NewError(ErrorCodeUnavailableRuntime, "ToolStore does not support version-scoped runtime availability updates for non-latest versions (STD-09)", corrID, 503, false)
			}
			updateErr = s.store.UpdateRuntimeAvailability(ctx, trimmedTenant, trimmedToolID, normalized)
		}
	} else {
		updateErr = s.store.UpdateRuntimeAvailability(ctx, trimmedTenant, trimmedToolID, normalized)
	}
	if updateErr != nil {
		if errors.Is(updateErr, ErrAssetNotFound) {
			return NewAssetNotFoundError(trimmedToolID, trimmedTenant, corrID)
		}
		if errors.Is(updateErr, ErrStaleReference) {
			return NewStaleReferenceError(trimmedToolID, corrID)
		}
		return NewError(ErrorCodeInternalError, fmt.Sprintf("Failed to update runtime availability: %v", updateErr), corrID, 500, true)
	}
	return nil
}

// -------------------------------------------------------------------------
// REQ-PROD-006: Permanent Execution Blocking Implementation
// -------------------------------------------------------------------------

// Invoke is permanently blocked under REQ-PROD-006.
func (s *DefaultToolService) Invoke(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Invoke", GenerateCorrelationID())
}

// Execute is permanently blocked under REQ-PROD-006.
func (s *DefaultToolService) Execute(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Execute", GenerateCorrelationID())
}

// Run is permanently blocked under REQ-PROD-006.
func (s *DefaultToolService) Run(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Run", GenerateCorrelationID())
}

// Call is permanently blocked under REQ-PROD-006.
func (s *DefaultToolService) Call(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Call", GenerateCorrelationID())
}

// Trigger is permanently blocked under REQ-PROD-006.
func (s *DefaultToolService) Trigger(ctx context.Context, auth *AuthContext, toolID string, payload any) error {
	return NewExecutionBlockedError("Trigger", GenerateCorrelationID())
}
