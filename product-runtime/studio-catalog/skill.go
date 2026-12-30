// Package studiocatalog implements CAP-STD-010 (Skill Definition and Reusable Capability Contract)
// conforming strictly to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-010-skill-definition-and-reusable-capability-contract.md,
// cmdr-product-spec/05-domain-model/objects/skill.md (OBJ-SKILL),
// cmdr-product-spec/09-cmdr-studio/skills/screens/skill-detail.md (STD-SKL-001),
// REQ-PROD-006, REQ-PROD-016, REQ-OBJ-009, REQ-AI-002, and REQ-SEC-001.
package studiocatalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// -------------------------------------------------------------------------
// CAP-STD-010 §14: Canonical Skill Functional States & Sentinels
// -------------------------------------------------------------------------

// SkillFunctionalState enumerates the canonical functional states of CAP-STD-010 §14 and CAP-STD-013 §14.
// Detailed publishing/deployment states remain strictly deferred to STD-4 (§4, §14, §24, §26).
type SkillFunctionalState string

const (
	SkillStateDraft            SkillFunctionalState = "draft"
	SkillStateReviewReady      SkillFunctionalState = "review-ready"
	SkillStateAvailable        SkillFunctionalState = "available"
	SkillStatePartial          SkillFunctionalState = "partial"
	SkillStateDeprecated       SkillFunctionalState = "deprecated"
	SkillStateDisabled         SkillFunctionalState = "disabled"
	SkillStateSuperseded       SkillFunctionalState = "superseded"
	SkillStateRetiredReference SkillFunctionalState = "retired-reference"
)

// IsValid reports whether s is one of the canonical CAP-STD-010 / CAP-STD-013 §14 states.
func (s SkillFunctionalState) IsValid() bool {
	switch s {
	case SkillStateDraft, SkillStateReviewReady, SkillStateAvailable,
		SkillStatePartial, SkillStateDeprecated, SkillStateDisabled,
		SkillStateSuperseded, SkillStateRetiredReference:
		return true
	default:
		return false
	}
}

// IsMutable reports whether draft authoring edits are permitted in state s.
func (s SkillFunctionalState) IsMutable() bool {
	return s == SkillStateDraft || s == SkillStatePartial
}

var (
	ErrSkillNotFound         = errors.New("skill-not-found")
	ErrSkillAlreadyExists    = errors.New("skill-already-exists")
	ErrSkillVersionExists    = errors.New("skill-version-already-exists")
	ErrSkillImmutable        = errors.New("skill-immutable")
	ErrInvalidSkillState     = errors.New("invalid-skill-state-transition")
	ErrSkillCycleDetected    = errors.New("skill-dependency-cycle")
	ErrSkillBoundaryViolated = errors.New("skill-boundary-violation")
)

// -------------------------------------------------------------------------
// CAP-STD-010 §1, §3, §4, §8–§11, §20: Canonical OBJ-SKILL Domain Model
// -------------------------------------------------------------------------

// SkillContractBoundary enforces CAP-STD-010 §1, §4, §10 & REQ-AI-002:
// Skill != Tool != Workflow != Agent.
type SkillContractBoundary struct {
	ObjectKind                    string `json:"object_kind,omitempty"` // Must be empty or "skill"
	DirectRuntimeExecution        bool   `json:"direct_runtime_execution,omitempty"`
	WorkflowOrchestrationGraph    bool   `json:"workflow_orchestration_graph,omitempty"`
	AutonomousAgentLoop           bool   `json:"autonomous_agent_loop,omitempty"`
	SpawnsSubagents               bool   `json:"spawns_subagents,omitempty"`
	InheritsToolInvokePermissions bool   `json:"inherits_tool_invoke_permissions,omitempty"`
}

// SkillToolDependencyRef declares a version-pinned reference to a CMDR Studio Tool contract.
// Referencing a Tool NEVER inherits Tool invocation permissions (CAP-STD-010 §2, §16, §21, §25 Given 1).
type SkillToolDependencyRef struct {
	ToolID               string `json:"tool_id"`
	PinnedVersion        string `json:"pinned_version"`
	Required             bool   `json:"required"`
	Purpose              string `json:"purpose,omitempty"`
	PermissionDisclosure string `json:"permission_disclosure"` // Always "tool-invoke-not-inherited"
}

// SkillDependencyRef declares a version-pinned reference to another CMDR Studio Skill contract.
type SkillDependencyRef struct {
	SkillID       string `json:"skill_id"`
	PinnedVersion string `json:"pinned_version"`
	Required      bool   `json:"required"`
	Purpose       string `json:"purpose,omitempty"`
}

// SkillConstraints declares mandatory permission limits, AI usage limits, and non-AI fallback parity (§8, §13, §25 Given 3).
type SkillConstraints struct {
	PermissionLimits         []string `json:"permission_limits"`
	AILimits                 []string `json:"ai_limits,omitempty"`
	IsAIPowered              bool     `json:"is_ai_powered"`
	HasNonAIFallback         bool     `json:"has_non_ai_fallback"`
	NonAIFallbackDescription string   `json:"non_ai_fallback_description,omitempty"`
	ExplicitLimitations      []string `json:"explicit_limitations,omitempty"`
}

// SkillDeprecationNotice captures CAP-STD-013 deprecation metadata without mutating contract fields
// or performing any silent replacement for consumers.
type SkillDeprecationNotice struct {
	DeprecatedAt         time.Time  `json:"deprecated_at"`
	DeprecatedBy         string     `json:"deprecated_by"`
	Reason               string     `json:"reason"`
	MigrationNotice      string     `json:"migration_notice,omitempty"`
	ReplacementSkillID   string     `json:"replacement_skill_id,omitempty"`
	ReplacementVersion   string     `json:"replacement_version,omitempty"`
	TargetRetirementAt   *time.Time `json:"target_retirement_at,omitempty"`
	NoSilentUpgrade      bool       `json:"no_silent_upgrade"`
	MigrationLinkMissing bool       `json:"migration_link_missing,omitempty"`
}

// SkillLifecycleActionNotice records non-destructive disabled or retired-reference metadata (CAP-STD-013 §14).
type SkillLifecycleActionNotice struct {
	ActionAt                time.Time `json:"action_at"`
	ActionBy                string    `json:"action_by"`
	Reason                  string    `json:"reason"`
	HistoricalRefResolvable bool      `json:"historical_ref_resolvable"`
}

// SkillVersionMetadata captures CAP-STD-013 §20 version creation provenance and breaking-change summary.
type SkillVersionMetadata struct {
	SourceVersion        string    `json:"source_version,omitempty"`
	CompatibilitySummary string    `json:"compatibility_summary,omitempty"`
	BreakingChangeCount  int       `json:"breaking_change_count,omitempty"`
	BreakingChanges      []string  `json:"breaking_changes,omitempty"`
	DependencySnapshot   []string  `json:"dependency_snapshot,omitempty"`
	ChangeSummary        string    `json:"change_summary,omitempty"`
	CreatedBy            string    `json:"created_by"`
	CreatedAt            time.Time `json:"created_at"`
	CorrelationID        string    `json:"correlation_id"`
}

// SkillDefinition represents the canonical OBJ-SKILL reusable capability contract (CAP-STD-010/011/012/013).
type SkillDefinition struct {
	ID                     string                       `json:"id"`
	TenantID               string                       `json:"tenant_id"`
	EnvironmentID          string                       `json:"environment_id,omitempty"`
	Name                   string                       `json:"name"`
	DisplayName            string                       `json:"display_name"`
	Purpose                string                       `json:"purpose"`
	BehaviorSummary        string                       `json:"behavior_summary"`
	Owner                  Owner                        `json:"owner"`
	IntendedConsumers      []string                     `json:"intended_consumers"`
	InputSchema            []Parameter                  `json:"input_schema,omitempty"`
	OutputSchema           []Parameter                  `json:"output_schema,omitempty"`
	ToolInputMappings      []SkillToolInputMapping      `json:"tool_input_mappings,omitempty"`
	ConsumerOutputMappings []SkillConsumerOutputMapping `json:"consumer_output_mappings,omitempty"`
	ToolDependencies       []SkillToolDependencyRef     `json:"tool_dependencies,omitempty"`
	SkillDependencies      []SkillDependencyRef         `json:"skill_dependencies,omitempty"`
	Preconditions          []string                     `json:"preconditions,omitempty"`
	Constraints            SkillConstraints             `json:"constraints"`
	Boundary               SkillContractBoundary        `json:"boundary"`
	FunctionalState        SkillFunctionalState         `json:"functional_state"`
	Version                VersionInfo                  `json:"version"`
	Supersedes             string                       `json:"supersedes,omitempty"`
	SupersededBy           string                       `json:"superseded_by,omitempty"`
	Supersession           Supersession                 `json:"supersession,omitempty"`
	Deprecation            *SkillDeprecationNotice      `json:"deprecation,omitempty"`
	DisabledNotice         *SkillLifecycleActionNotice  `json:"disabled_notice,omitempty"`
	RetiredNotice          *SkillLifecycleActionNotice  `json:"retired_notice,omitempty"`
	VersionProvenance      *SkillVersionMetadata        `json:"version_provenance,omitempty"`
	DeploymentDeferredSTD4 bool                         `json:"deployment_deferred_std4"`
	IsExecutable           bool                         `json:"is_executable"`
	Revision               uint64                       `json:"revision"`
	Provenance             Provenance                   `json:"provenance"`
	AuditTrail             []AuditRecord                `json:"audit_trail,omitempty"`
	CreatedAt              time.Time                    `json:"created_at"`
	UpdatedAt              time.Time                    `json:"updated_at"`
}

// Clone produces a complete deep copy of SkillDefinition with zero shared mutable slices or defaults.
func (s *SkillDefinition) Clone() *SkillDefinition {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Owner.Normalize()
	cp.IntendedConsumers = cloneStringsPreserveEmpty(s.IntendedConsumers)
	cp.InputSchema = cloneParameters(s.InputSchema)
	cp.OutputSchema = cloneParameters(s.OutputSchema)
	cp.ToolInputMappings = cloneSkillToolInputMappings(s.ToolInputMappings)
	cp.ConsumerOutputMappings = cloneSkillConsumerOutputMappings(s.ConsumerOutputMappings)
	if s.ToolDependencies != nil {
		cp.ToolDependencies = make([]SkillToolDependencyRef, len(s.ToolDependencies))
		copy(cp.ToolDependencies, s.ToolDependencies)
	}
	if s.SkillDependencies != nil {
		cp.SkillDependencies = make([]SkillDependencyRef, len(s.SkillDependencies))
		copy(cp.SkillDependencies, s.SkillDependencies)
	}
	cp.Preconditions = cloneStringsPreserveEmpty(s.Preconditions)
	cp.Constraints = SkillConstraints{
		PermissionLimits:         cloneStringsPreserveEmpty(s.Constraints.PermissionLimits),
		AILimits:                 cloneStringsPreserveEmpty(s.Constraints.AILimits),
		IsAIPowered:              s.Constraints.IsAIPowered,
		HasNonAIFallback:         s.Constraints.HasNonAIFallback,
		NonAIFallbackDescription: s.Constraints.NonAIFallbackDescription,
		ExplicitLimitations:      cloneStringsPreserveEmpty(s.Constraints.ExplicitLimitations),
	}
	cp.Provenance.ProvenanceChain = cloneStringsPreserveEmpty(s.Provenance.ProvenanceChain)
	if s.Deprecation != nil {
		dep := *s.Deprecation
		dep.NoSilentUpgrade = true
		if s.Deprecation.TargetRetirementAt != nil {
			t := *s.Deprecation.TargetRetirementAt
			dep.TargetRetirementAt = &t
		}
		cp.Deprecation = &dep
	}
	if s.DisabledNotice != nil {
		dn := *s.DisabledNotice
		dn.HistoricalRefResolvable = true
		cp.DisabledNotice = &dn
	}
	if s.RetiredNotice != nil {
		rn := *s.RetiredNotice
		rn.HistoricalRefResolvable = true
		cp.RetiredNotice = &rn
	}
	if s.VersionProvenance != nil {
		vp := *s.VersionProvenance
		vp.BreakingChanges = cloneStringsPreserveEmpty(s.VersionProvenance.BreakingChanges)
		vp.DependencySnapshot = cloneStringsPreserveEmpty(s.VersionProvenance.DependencySnapshot)
		cp.VersionProvenance = &vp
	}
	// Keep legacy Supersedes/SupersededBy synchronized with structured Supersession.
	if cp.Supersession.SupersededBy != "" && cp.SupersededBy == "" {
		cp.SupersededBy = cp.Supersession.SupersededBy
	} else if cp.SupersededBy != "" && cp.Supersession.SupersededBy == "" {
		cp.Supersession.SupersededBy = cp.SupersededBy
		cp.Supersession.IsSuperseded = true
	}
	if cp.Supersession.Supersedes != "" && cp.Supersedes == "" {
		cp.Supersedes = cp.Supersession.Supersedes
	} else if cp.Supersedes != "" && cp.Supersession.Supersedes == "" {
		cp.Supersession.Supersedes = cp.Supersedes
	}
	if s.AuditTrail != nil {
		cp.AuditTrail = make([]AuditRecord, len(s.AuditTrail))
		copy(cp.AuditTrail, s.AuditTrail)
	}
	cp.DeploymentDeferredSTD4 = true
	cp.IsExecutable = false
	for i := range cp.ToolDependencies {
		cp.ToolDependencies[i].PermissionDisclosure = "tool-invoke-not-inherited"
	}
	maskSensitiveParameters(cp.InputSchema)
	maskSensitiveParameters(cp.OutputSchema)
	sanitizeSkillToolInputMappingsInPlace(cp.ToolInputMappings)
	sanitizeSkillConsumerOutputMappingsInPlace(cp.ConsumerOutputMappings)
	return &cp
}

// MarshalJSON enforces permanent structural invariants on every JSON serialization of SkillDefinition.
func (s SkillDefinition) MarshalJSON() ([]byte, error) {
	type alias SkillDefinition
	safe := alias(*s.Clone())
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	for i := range safe.ToolDependencies {
		safe.ToolDependencies[i].PermissionDisclosure = "tool-invoke-not-inherited"
	}
	maskSensitiveParameters(safe.InputSchema)
	maskSensitiveParameters(safe.OutputSchema)
	sanitizeSkillToolInputMappingsInPlace(safe.ToolInputMappings)
	sanitizeSkillConsumerOutputMappingsInPlace(safe.ConsumerOutputMappings)
	return json.Marshal(safe)
}

// -------------------------------------------------------------------------
// Durable Atomic SkillStore (InMemorySkillStore + FileSkillStore)
// -------------------------------------------------------------------------

// SkillStore persists canonical OBJ-SKILL definitions and immutable historical version snapshots.
type SkillStore interface {
	Create(ctx context.Context, skill *SkillDefinition) error
	Get(ctx context.Context, tenantID, skillID string) (*SkillDefinition, error)
	GetByVersion(ctx context.Context, tenantID, skillID, version string) (*SkillDefinition, error)
	List(ctx context.Context, tenantID string) ([]*SkillDefinition, error)
	ListVersions(ctx context.Context, tenantID, skillID string) ([]*SkillDefinition, error)
	Update(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error
	CreateVersion(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error
}

// SkillVersionLifecycleStore extends SkillStore with CAP-STD-013 immutable version registration,
// historical/latest lifecycle transitions enforcing strict contract-field immutability,
// atomic dual-commit supersession (same-Skill or cross-Skill), and tenant-wide version enumeration.
type SkillVersionLifecycleStore interface {
	SkillStore
	RegisterVersion(ctx context.Context, skill *SkillDefinition) error
	UpdateVersionLifecycle(ctx context.Context, tenantID, skillID, version string, mutate func(*SkillDefinition) error) (*SkillDefinition, error)
	RecordVersionSupersessionAtomic(ctx context.Context, tenantID, olderSkillID, olderVersion, newerSkillID, newerVersion string, mutate func(older, newer *SkillDefinition, allTenantVersions []*SkillDefinition) error) (*SkillDefinition, *SkillDefinition, error)
	ListAllVersions(ctx context.Context, tenantID string) ([]*SkillDefinition, error)
}

// skillContractFieldsEqual verifies that a lifecycle metadata update did NOT mutate any immutable
// Skill contract fields (purpose, behavior, schemas, mappings, deps, preconditions, constraints, boundary, version).
func skillContractFieldsEqual(a, b *SkillDefinition) bool {
	if a == nil || b == nil {
		return false
	}
	return a.ID == b.ID &&
		a.TenantID == b.TenantID &&
		a.EnvironmentID == b.EnvironmentID &&
		a.Name == b.Name &&
		a.DisplayName == b.DisplayName &&
		a.Purpose == b.Purpose &&
		a.BehaviorSummary == b.BehaviorSummary &&
		a.Version.SemVer == b.Version.SemVer &&
		a.Version.VersionID == b.Version.VersionID &&
		reflect.DeepEqual(a.Owner, b.Owner) &&
		reflect.DeepEqual(a.IntendedConsumers, b.IntendedConsumers) &&
		reflect.DeepEqual(a.InputSchema, b.InputSchema) &&
		reflect.DeepEqual(a.OutputSchema, b.OutputSchema) &&
		reflect.DeepEqual(a.ToolInputMappings, b.ToolInputMappings) &&
		reflect.DeepEqual(a.ConsumerOutputMappings, b.ConsumerOutputMappings) &&
		reflect.DeepEqual(a.ToolDependencies, b.ToolDependencies) &&
		reflect.DeepEqual(a.SkillDependencies, b.SkillDependencies) &&
		reflect.DeepEqual(a.Preconditions, b.Preconditions) &&
		reflect.DeepEqual(a.Constraints, b.Constraints) &&
		reflect.DeepEqual(a.Boundary, b.Boundary)
}

type skillStoreKey struct {
	tenantID string
	skillID  string
}

type skillVersionKey struct {
	tenantID string
	skillID  string
	version  string
}

func isStrictPinnedSkillSemVer(raw string) bool {
	if !isPinnedToolVersion(raw) {
		return false
	}
	_, err := parseStrictSemVer(strings.TrimSpace(raw))
	return err == nil
}

func validateSkillStoreRecord(s *SkillDefinition) error {
	if s == nil {
		return ErrInvalidInput
	}
	if err := validateStoreIdentifier(s.TenantID, "tenant_id"); err != nil || isWildcardScopeSelector(s.TenantID) {
		return ErrInvalidIdentifier
	}
	if err := validateStoreIdentifier(s.ID, "skill_id"); err != nil || isWildcardScopeSelector(s.ID) {
		return ErrInvalidIdentifier
	}
	if s.EnvironmentID != "" {
		if err := validateStoreIdentifier(s.EnvironmentID, "environment_id"); err != nil || isWildcardScopeSelector(s.EnvironmentID) {
			return ErrInvalidIdentifier
		}
	}
	if !s.FunctionalState.IsValid() {
		return ErrInvalidSkillState
	}
	if !isStrictPinnedSkillSemVer(strings.TrimSpace(s.Version.SemVer)) {
		return ErrInvalidInput
	}
	if s.Revision == 0 {
		return ErrInvalidInput
	}
	return nil
}

// InMemorySkillStore is a concurrency-safe in-memory SkillStore preserving immutable historical versions.
type InMemorySkillStore struct {
	mu       sync.RWMutex
	latest   map[skillStoreKey]*SkillDefinition
	versions map[skillVersionKey]*SkillDefinition
}

// NewInMemorySkillStore creates an empty InMemorySkillStore.
func NewInMemorySkillStore() *InMemorySkillStore {
	return &InMemorySkillStore{
		latest:   make(map[skillStoreKey]*SkillDefinition),
		versions: make(map[skillVersionKey]*SkillDefinition),
	}
}

func (m *InMemorySkillStore) Create(ctx context.Context, skill *SkillDefinition) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillStoreRecord(skill); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := skillStoreKey{tenantID: skill.TenantID, skillID: skill.ID}
	if _, exists := m.latest[k]; exists {
		return ErrSkillAlreadyExists
	}
	cp := skill.Clone()
	m.latest[k] = cp
	vk := skillVersionKey{tenantID: cp.TenantID, skillID: cp.ID, version: cp.Version.SemVer}
	m.versions[vk] = cp.Clone()
	return nil
}

func (m *InMemorySkillStore) Get(ctx context.Context, tenantID, skillID string) (*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.latest[skillStoreKey{tenantID: tenantID, skillID: skillID}]
	if !ok {
		return nil, ErrSkillNotFound
	}
	return s.Clone(), nil
}

func (m *InMemorySkillStore) GetByVersion(ctx context.Context, tenantID, skillID, version string) (*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.versions[skillVersionKey{tenantID: tenantID, skillID: skillID, version: strings.TrimSpace(version)}]
	if !ok {
		return nil, ErrSkillNotFound
	}
	return s.Clone(), nil
}

func (m *InMemorySkillStore) List(ctx context.Context, tenantID string) ([]*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*SkillDefinition, 0)
	for k, s := range m.latest {
		if k.tenantID == tenantID {
			out = append(out, s.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *InMemorySkillStore) ListVersions(ctx context.Context, tenantID, skillID string) ([]*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*SkillDefinition, 0)
	for k, s := range m.versions {
		if k.tenantID == tenantID && k.skillID == skillID {
			out = append(out, s.Clone())
		}
	}
	if len(out) == 0 {
		return nil, ErrSkillNotFound
	}
	sort.Slice(out, func(i, j int) bool {
		return compareVersionStrings(out[i].Version.SemVer, out[j].Version.SemVer) < 0
	})
	return out, nil
}

func (m *InMemorySkillStore) Update(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillStoreRecord(skill); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := skillStoreKey{tenantID: skill.TenantID, skillID: skill.ID}
	existing, ok := m.latest[k]
	if !ok {
		return ErrSkillNotFound
	}
	if expectedRevision == 0 || existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	if existing.Version.SemVer != skill.Version.SemVer {
		return ErrSkillImmutable
	}
	cp := skill.Clone()
	m.latest[k] = cp
	vk := skillVersionKey{tenantID: cp.TenantID, skillID: cp.ID, version: cp.Version.SemVer}
	m.versions[vk] = cp.Clone()
	return nil
}

func (m *InMemorySkillStore) CreateVersion(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillStoreRecord(skill); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := skillStoreKey{tenantID: skill.TenantID, skillID: skill.ID}
	existing, ok := m.latest[k]
	if !ok {
		return ErrSkillNotFound
	}
	if expectedRevision == 0 || existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	vk := skillVersionKey{tenantID: skill.TenantID, skillID: skill.ID, version: skill.Version.SemVer}
	if _, dup := m.versions[vk]; dup {
		return ErrSkillVersionExists
	}
	// Preserve previous version snapshot immutably before advancing latest.
	prevSnap := existing.Clone()
	prevSnap.Version.IsImmutable = true
	m.versions[skillVersionKey{tenantID: prevSnap.TenantID, skillID: prevSnap.ID, version: prevSnap.Version.SemVer}] = prevSnap

	cp := skill.Clone()
	m.latest[k] = cp
	m.versions[vk] = cp.Clone()
	return nil
}

func (m *InMemorySkillStore) RegisterVersion(ctx context.Context, skill *SkillDefinition) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillStoreRecord(skill); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := skillStoreKey{tenantID: skill.TenantID, skillID: skill.ID}
	existing, ok := m.latest[k]
	if !ok {
		return ErrSkillNotFound
	}
	if existing.EnvironmentID != skill.EnvironmentID {
		return ErrCrossScopeBlocked
	}
	ver := strings.TrimSpace(skill.Version.SemVer)
	vk := skillVersionKey{tenantID: skill.TenantID, skillID: skill.ID, version: ver}
	if _, dup := m.versions[vk]; dup {
		return ErrSkillVersionExists
	}
	cp := skill.Clone()
	m.versions[vk] = cp.Clone()
	if shouldAdvanceLatestVersion(existing.Version.SemVer, ver) {
		prevSnap := existing.Clone()
		prevSnap.Version.IsImmutable = true
		m.versions[skillVersionKey{tenantID: prevSnap.TenantID, skillID: prevSnap.ID, version: prevSnap.Version.SemVer}] = prevSnap
		m.latest[k] = cp
	}
	return nil
}

func (m *InMemorySkillStore) UpdateVersionLifecycle(
	ctx context.Context,
	tenantID, skillID, version string,
	mutate func(*SkillDefinition) error,
) (*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if mutate == nil {
		return nil, ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	vk := skillVersionKey{tenantID: strings.TrimSpace(tenantID), skillID: strings.TrimSpace(skillID), version: strings.TrimSpace(version)}
	existing, ok := m.versions[vk]
	if !ok {
		return nil, ErrSkillNotFound
	}
	cand := existing.Clone()
	if err := mutate(cand); err != nil {
		return nil, err
	}
	if !skillContractFieldsEqual(existing, cand) {
		return nil, ErrSkillImmutable
	}
	if err := validateSkillStoreRecord(cand); err != nil {
		return nil, err
	}
	saved := cand.Clone()
	m.versions[vk] = saved
	k := skillStoreKey{tenantID: vk.tenantID, skillID: vk.skillID}
	if lat, hasLat := m.latest[k]; hasLat && lat.Version.SemVer == vk.version {
		m.latest[k] = saved.Clone()
	}
	return saved.Clone(), nil
}

func (m *InMemorySkillStore) RecordVersionSupersessionAtomic(
	ctx context.Context,
	tenantID, olderSkillID, olderVersion, newerSkillID, newerVersion string,
	mutate func(older, newer *SkillDefinition, allTenantVersions []*SkillDefinition) error,
) (*SkillDefinition, *SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if mutate == nil {
		return nil, nil, ErrInvalidInput
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tID := strings.TrimSpace(tenantID)
	oldVK := skillVersionKey{tenantID: tID, skillID: strings.TrimSpace(olderSkillID), version: strings.TrimSpace(olderVersion)}
	newVK := skillVersionKey{tenantID: tID, skillID: strings.TrimSpace(newerSkillID), version: strings.TrimSpace(newerVersion)}
	if oldVK == newVK {
		return nil, nil, ErrInvalidInput
	}
	oldExisting, okOld := m.versions[oldVK]
	newExisting, okNew := m.versions[newVK]
	if !okOld || !okNew {
		return nil, nil, ErrSkillNotFound
	}
	allVers := make([]*SkillDefinition, 0)
	for k, v := range m.versions {
		if k.tenantID == tID {
			allVers = append(allVers, v.Clone())
		}
	}
	sort.Slice(allVers, func(i, j int) bool {
		if allVers[i].ID != allVers[j].ID {
			return allVers[i].ID < allVers[j].ID
		}
		return compareVersionStrings(allVers[i].Version.SemVer, allVers[j].Version.SemVer) < 0
	})
	oldCand := oldExisting.Clone()
	newCand := newExisting.Clone()
	if err := mutate(oldCand, newCand, allVers); err != nil {
		return nil, nil, err
	}
	if !skillContractFieldsEqual(oldExisting, oldCand) || !skillContractFieldsEqual(newExisting, newCand) {
		return nil, nil, ErrSkillImmutable
	}
	if err := validateSkillStoreRecord(oldCand); err != nil {
		return nil, nil, err
	}
	if err := validateSkillStoreRecord(newCand); err != nil {
		return nil, nil, err
	}
	savedOld := oldCand.Clone()
	savedNew := newCand.Clone()
	m.versions[oldVK] = savedOld
	m.versions[newVK] = savedNew
	if lat, hasLat := m.latest[skillStoreKey{tenantID: tID, skillID: oldVK.skillID}]; hasLat && lat.Version.SemVer == oldVK.version {
		m.latest[skillStoreKey{tenantID: tID, skillID: oldVK.skillID}] = savedOld.Clone()
	}
	if lat, hasLat := m.latest[skillStoreKey{tenantID: tID, skillID: newVK.skillID}]; hasLat && lat.Version.SemVer == newVK.version {
		m.latest[skillStoreKey{tenantID: tID, skillID: newVK.skillID}] = savedNew.Clone()
	}
	return savedOld.Clone(), savedNew.Clone(), nil
}

func (m *InMemorySkillStore) ListAllVersions(ctx context.Context, tenantID string) ([]*SkillDefinition, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	tID := strings.TrimSpace(tenantID)
	out := make([]*SkillDefinition, 0)
	for k, v := range m.versions {
		if k.tenantID == tID {
			out = append(out, v.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return compareVersionStrings(out[i].Version.SemVer, out[j].Version.SemVer) < 0
	})
	return out, nil
}

// skillFileSnapshot is the strict on-disk schema for FileSkillStore.
type skillFileSnapshot struct {
	SchemaVersion int                `json:"schema_version"`
	Skills        []*SkillDefinition `json:"skills"`
	Versions      []*SkillDefinition `json:"versions"`
}

// FileSkillStore provides multi-instance durable atomic JSON persistence for CAP-STD-010 Skills
// with cross-instance OS file locking (reload-before-read/write), 0600 permissions, 16 MiB cap,
// strict JSON validation, and immutable version snapshots.
type FileSkillStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemorySkillStore
	loaded           bool
	lastDigest       [32]byte
}

// NewFileSkillStore opens or initializes a durable FileSkillStore at path.
func NewFileSkillStore(path string) (*FileSkillStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	s := &FileSkillStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemorySkillStore(),
	}
	unlock, err := acquireStudioFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileSkillStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileSkillStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.mem = NewInMemorySkillStore()
		s.loaded = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty skill snapshot", ErrStudioCorruptSnapshot)
	}
	sum := sha256.Sum256(data)
	if s.loaded && sum == s.lastDigest {
		return nil
	}
	var snap skillFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported skill schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemorySkillStore()
	seenLatest := make(map[skillStoreKey]bool, len(snap.Skills))
	for _, sk := range snap.Skills {
		if err := validateSkillStoreRecord(sk); err != nil {
			return fmt.Errorf("%w: invalid skill entry: %v", ErrStudioCorruptSnapshot, err)
		}
		k := skillStoreKey{tenantID: sk.TenantID, skillID: sk.ID}
		if seenLatest[k] {
			return fmt.Errorf("%w: duplicate skill key (%s,%s)", ErrStudioCorruptSnapshot, sk.TenantID, sk.ID)
		}
		seenLatest[k] = true
		cp := sk.Clone()
		nextMem.latest[k] = cp
		nextMem.versions[skillVersionKey{tenantID: cp.TenantID, skillID: cp.ID, version: cp.Version.SemVer}] = cp.Clone()
	}
	seenVersions := make(map[skillVersionKey]bool, len(snap.Versions))
	for _, sv := range snap.Versions {
		if err := validateSkillStoreRecord(sv); err != nil {
			return fmt.Errorf("%w: invalid skill version entry: %v", ErrStudioCorruptSnapshot, err)
		}
		if !seenLatest[skillStoreKey{tenantID: sv.TenantID, skillID: sv.ID}] {
			return fmt.Errorf("%w: orphan skill version (%s,%s)", ErrStudioCorruptSnapshot, sv.TenantID, sv.ID)
		}
		vk := skillVersionKey{tenantID: sv.TenantID, skillID: sv.ID, version: sv.Version.SemVer}
		if seenVersions[vk] {
			return fmt.Errorf("%w: duplicate skill version (%s,%s,%s)", ErrStudioCorruptSnapshot, sv.TenantID, sv.ID, sv.Version.SemVer)
		}
		seenVersions[vk] = true
		cp := sv.Clone()
		if existing, exists := nextMem.versions[vk]; exists && !reflect.DeepEqual(existing, cp) {
			return fmt.Errorf("%w: conflicting latest and version snapshot for (%s,%s,%s)", ErrStudioCorruptSnapshot, sv.TenantID, sv.ID, sv.Version.SemVer)
		}
		nextMem.versions[vk] = cp
	}
	s.mem = nextMem
	s.lastDigest = sum
	s.loaded = true
	return nil
}

func (s *FileSkillStore) cloneMemLocked() *InMemorySkillStore {
	cp := NewInMemorySkillStore()
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for k, v := range s.mem.latest {
		cp.latest[k] = v.Clone()
	}
	for k, v := range s.mem.versions {
		cp.versions[k] = v.Clone()
	}
	return cp
}

func (s *FileSkillStore) persistCandidateLocked(candidate *InMemorySkillStore) error {
	candidate.mu.RLock()
	skills := make([]*SkillDefinition, 0, len(candidate.latest))
	for _, sk := range candidate.latest {
		skills = append(skills, sk.Clone())
	}
	versions := make([]*SkillDefinition, 0, len(candidate.versions))
	for _, sv := range candidate.versions {
		versions = append(versions, sv.Clone())
	}
	candidate.mu.RUnlock()

	sort.Slice(skills, func(i, j int) bool {
		if skills[i].TenantID != skills[j].TenantID {
			return skills[i].TenantID < skills[j].TenantID
		}
		return skills[i].ID < skills[j].ID
	})
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].TenantID != versions[j].TenantID {
			return versions[i].TenantID < versions[j].TenantID
		}
		if versions[i].ID != versions[j].ID {
			return versions[i].ID < versions[j].ID
		}
		return compareVersionStrings(versions[i].Version.SemVer, versions[j].Version.SemVer) < 0
	})
	payload, err := json.MarshalIndent(skillFileSnapshot{
		SchemaVersion: 1,
		Skills:        skills,
		Versions:      versions,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.mem = candidate
	s.lastDigest = sha256.Sum256(payload)
	s.loaded = true
	return nil
}

func (s *FileSkillStore) Create(ctx context.Context, skill *SkillDefinition) error {
	if s == nil {
		return ErrInvalidInput
	}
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
	if err := s.loadLocked(); err != nil {
		return err
	}
	cand := s.cloneMemLocked()
	if err := cand.Create(ctx, skill); err != nil {
		return err
	}
	return s.persistCandidateLocked(cand)
}

func (s *FileSkillStore) Get(ctx context.Context, tenantID, skillID string) (*SkillDefinition, error) {
	if s == nil {
		return nil, ErrSkillNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.Get(ctx, tenantID, skillID)
}

func (s *FileSkillStore) GetByVersion(ctx context.Context, tenantID, skillID, version string) (*SkillDefinition, error) {
	if s == nil {
		return nil, ErrSkillNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.GetByVersion(ctx, tenantID, skillID, version)
}

func (s *FileSkillStore) List(ctx context.Context, tenantID string) ([]*SkillDefinition, error) {
	if s == nil {
		return nil, ErrSkillNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.List(ctx, tenantID)
}

func (s *FileSkillStore) ListVersions(ctx context.Context, tenantID, skillID string) ([]*SkillDefinition, error) {
	if s == nil {
		return nil, ErrSkillNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.ListVersions(ctx, tenantID, skillID)
}

func (s *FileSkillStore) Update(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error {
	if s == nil {
		return ErrInvalidInput
	}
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
	if err := s.loadLocked(); err != nil {
		return err
	}
	cand := s.cloneMemLocked()
	if err := cand.Update(ctx, skill, expectedRevision); err != nil {
		return err
	}
	return s.persistCandidateLocked(cand)
}

func (s *FileSkillStore) CreateVersion(ctx context.Context, skill *SkillDefinition, expectedRevision uint64) error {
	if s == nil {
		return ErrInvalidInput
	}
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
	if err := s.loadLocked(); err != nil {
		return err
	}
	cand := s.cloneMemLocked()
	if err := cand.CreateVersion(ctx, skill, expectedRevision); err != nil {
		return err
	}
	return s.persistCandidateLocked(cand)
}

func (s *FileSkillStore) RegisterVersion(ctx context.Context, skill *SkillDefinition) error {
	if s == nil {
		return ErrInvalidInput
	}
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
	if err := s.loadLocked(); err != nil {
		return err
	}
	cand := s.cloneMemLocked()
	if err := cand.RegisterVersion(ctx, skill); err != nil {
		return err
	}
	return s.persistCandidateLocked(cand)
}

func (s *FileSkillStore) UpdateVersionLifecycle(
	ctx context.Context,
	tenantID, skillID, version string,
	mutate func(*SkillDefinition) error,
) (*SkillDefinition, error) {
	if s == nil {
		return nil, ErrInvalidInput
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	cand := s.cloneMemLocked()
	updated, err := cand.UpdateVersionLifecycle(ctx, tenantID, skillID, version, mutate)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *FileSkillStore) RecordVersionSupersessionAtomic(
	ctx context.Context,
	tenantID, olderSkillID, olderVersion, newerSkillID, newerVersion string,
	mutate func(older, newer *SkillDefinition, allTenantVersions []*SkillDefinition) error,
) (*SkillDefinition, *SkillDefinition, error) {
	if s == nil {
		return nil, nil, ErrInvalidInput
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, nil, err
	}
	cand := s.cloneMemLocked()
	older, newer, err := cand.RecordVersionSupersessionAtomic(ctx, tenantID, olderSkillID, olderVersion, newerSkillID, newerVersion, mutate)
	if err != nil {
		return nil, nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, nil, err
	}
	return older, newer, nil
}

func (s *FileSkillStore) ListAllVersions(ctx context.Context, tenantID string) ([]*SkillDefinition, error) {
	if s == nil {
		return nil, ErrSkillNotFound
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s.mem.ListAllVersions(ctx, tenantID)
}

// -------------------------------------------------------------------------
// CAP-STD-010 Service Requests, Responses & Validation Structures
// -------------------------------------------------------------------------

// CreateDraftSkillRequest creates a new tenant/env-scoped draft OBJ-SKILL contract (Class 2).
type CreateDraftSkillRequest struct {
	TenantRef         string                   `json:"tenant_ref"`
	EnvironmentID     string                   `json:"environment_id,omitempty"`
	ID                string                   `json:"id"`
	Name              string                   `json:"name"`
	DisplayName       string                   `json:"display_name,omitempty"`
	Purpose           string                   `json:"purpose"`
	BehaviorSummary   string                   `json:"behavior_summary"`
	Owner             Owner                    `json:"owner"`
	IntendedConsumers []string                 `json:"intended_consumers"`
	InputSchema       []Parameter              `json:"input_schema,omitempty"`
	OutputSchema      []Parameter              `json:"output_schema,omitempty"`
	ToolDependencies  []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
	SkillDependencies []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
	Preconditions     []string                 `json:"preconditions,omitempty"`
	Constraints       SkillConstraints         `json:"constraints"`
	Boundary          SkillContractBoundary    `json:"boundary,omitempty"`
	SemVer            string                   `json:"semver,omitempty"`
	Reason            string                   `json:"reason"`
	CorrelationID     string                   `json:"correlation_id,omitempty"`
}

// UpdateDraftSkillRequest mutates a draft/partial Skill contract with optimistic CAS (Class 2).
type UpdateDraftSkillRequest struct {
	TenantRef         string                   `json:"tenant_ref"`
	SkillID           string                   `json:"skill_id"`
	ExpectedRevision  uint64                   `json:"expected_revision"`
	Name              string                   `json:"name,omitempty"`
	DisplayName       string                   `json:"display_name,omitempty"`
	Purpose           string                   `json:"purpose,omitempty"`
	BehaviorSummary   string                   `json:"behavior_summary,omitempty"`
	Owner             *Owner                   `json:"owner,omitempty"`
	IntendedConsumers []string                 `json:"intended_consumers,omitempty"`
	InputSchema       []Parameter              `json:"input_schema,omitempty"`
	OutputSchema      []Parameter              `json:"output_schema,omitempty"`
	ToolDependencies  []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
	SkillDependencies []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
	Preconditions     []string                 `json:"preconditions,omitempty"`
	Constraints       *SkillConstraints        `json:"constraints,omitempty"`
	Boundary          *SkillContractBoundary   `json:"boundary,omitempty"`
	Reason            string                   `json:"reason"`
	CorrelationID     string                   `json:"correlation_id,omitempty"`
}

// CreateSkillVersionRequest creates a new mutable draft version while freezing the previous snapshot immutably (STD-SKL-001 §8).
type CreateSkillVersionRequest struct {
	TenantRef        string `json:"tenant_ref"`
	SkillID          string `json:"skill_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	NewSemVer        string `json:"new_semver"`
	Reason           string `json:"reason"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

// TransitionSkillStateRequest performs a server-enforced transition across the 7 CAP-STD-010 §14 functional states (Class 2).
type TransitionSkillStateRequest struct {
	TenantRef           string               `json:"tenant_ref"`
	SkillID             string               `json:"skill_id"`
	ExpectedRevision    uint64               `json:"expected_revision"`
	TargetState         SkillFunctionalState `json:"target_state"`
	SupersededBySkillID string               `json:"superseded_by_skill_id,omitempty"`
	Reason              string               `json:"reason"`
	CorrelationID       string               `json:"correlation_id,omitempty"`
}

// ValidateSkillContractRequest executes deterministic AI-free contract & dependency validation (Class 1, §12, §13, §25).
type ValidateSkillContractRequest struct {
	TenantRef     string `json:"tenant_ref"`
	SkillID       string `json:"skill_id"`
	Version       string `json:"version,omitempty"`
	AIEnabled     bool   `json:"ai_enabled"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// SkillDependencyCheckStatus records the exact live resolution result for one direct or transitive Tool or Skill dependency.
type SkillDependencyCheckStatus struct {
	Kind                string   `json:"kind"` // "tool" or "skill"
	RefID               string   `json:"ref_id"`
	PinnedVersion       string   `json:"pinned_version"`
	Required            bool     `json:"required"`
	EffectiveRequired   bool     `json:"effective_required"`
	Transitive          bool     `json:"transitive,omitempty"`
	Depth               int      `json:"depth,omitempty"` // 1 = direct, >= 2 = transitive
	ViaPath             []string `json:"via_path,omitempty"`
	LifecycleState      string   `json:"lifecycle_state,omitempty"`
	Status              string   `json:"status"` // "resolved", "deprecated", "superseded", "missing", "incompatible-version", "unavailable", "cycle-detected"
	Substituted         bool     `json:"substituted"`
	ToolInvokeInherited bool     `json:"tool_invoke_inherited"`
	Reason              string   `json:"reason,omitempty"`
}

// SkillValidationResult captures deterministic CAP-STD-010 §13/§22/§25 validation outcomes.
type SkillValidationResult struct {
	SkillID                        string                       `json:"skill_id"`
	Version                        string                       `json:"version"`
	Valid                          bool                         `json:"valid"`
	ResolvedState                  SkillFunctionalState         `json:"resolved_state"`
	Substituted                    bool                         `json:"substituted"`
	DeterministicValidationUsed    bool                         `json:"deterministic_validation_used"`
	AIUsed                         bool                         `json:"ai_used"`
	CorePathFunctionalWithAIOff    bool                         `json:"core_path_functional_with_ai_off"`
	ToolInvokePermissionsInherited bool                         `json:"tool_invoke_permissions_inherited"`
	DeploymentDeferredSTD4         bool                         `json:"deployment_deferred_std4"`
	IsExecutable                   bool                         `json:"is_executable"`
	Dependencies                   []SkillDependencyCheckStatus `json:"dependencies,omitempty"`
	MissingDependencies            []string                     `json:"missing_dependencies,omitempty"`
	CyclePath                      []string                     `json:"cycle_path,omitempty"`
	Issues                         []ValidationIssue            `json:"issues,omitempty"`
	CorrelationID                  string                       `json:"correlation_id"`
}

// SkillConsumerProjectionRequest requests an authorized read-only reusable reference for a Command, Investigate, or Studio consumer (§16, §17).
type SkillConsumerProjectionRequest struct {
	TenantRef         string `json:"tenant_ref"`
	EnvironmentID     string `json:"environment_id,omitempty"`
	SkillID           string `json:"skill_id"`
	Version           string `json:"version,omitempty"`
	ConsumerProduct   string `json:"consumer_product"`
	ConsumerObjectRef string `json:"consumer_object_ref,omitempty"`
	ReturnOrigin      string `json:"return_origin,omitempty"`
	AIEnabled         bool   `json:"ai_enabled"`
	CorrelationID     string `json:"correlation_id,omitempty"`
}

// SkillConsumerReference is the reusable read-only reference projected to authorized consumers (§16, §25 Given 1).
// Invariant: ToolInvokePermissionsInherited is ALWAYS false, InheritedToolInvokePermissions is ALWAYS empty, and IsExecutable is ALWAYS false.
type SkillConsumerReference struct {
	SkillID                        string                       `json:"skill_id"`
	TenantID                       string                       `json:"tenant_id"`
	EnvironmentID                  string                       `json:"environment_id,omitempty"`
	DisplayName                    string                       `json:"display_name"`
	Purpose                        string                       `json:"purpose"`
	PinnedVersion                  string                       `json:"pinned_version"`
	FunctionalState                SkillFunctionalState         `json:"functional_state"`
	DependencyStatus               string                       `json:"dependency_status"` // "resolved", "partial", "unavailable"
	Dependencies                   []SkillDependencyCheckStatus `json:"dependencies,omitempty"`
	ToolInvokePermissionsInherited bool                         `json:"tool_invoke_permissions_inherited"`
	InheritedToolInvokePermissions []string                     `json:"inherited_tool_invoke_permissions"`
	IsExecutable                   bool                         `json:"is_executable"`
	DeploymentDeferredSTD4         bool                         `json:"deployment_deferred_std4"`
	AIRequired                     bool                         `json:"ai_required"`
	NonAIFallbackAvailable         bool                         `json:"non_ai_fallback_available"`
	ConsumerProduct                string                       `json:"consumer_product"`
	ConsumerObjectRef              string                       `json:"consumer_object_ref,omitempty"`
	ReturnOrigin                   string                       `json:"return_origin,omitempty"`
	DeprecationWarning             string                       `json:"deprecation_warning,omitempty"`
	SupersededBy                   string                       `json:"superseded_by,omitempty"`
	AutoUpgraded                   bool                         `json:"auto_upgraded"`
	ContextEnvelope                *contextenvelope.Result      `json:"context_envelope,omitempty"`
	CorrelationID                  string                       `json:"correlation_id"`
}

// MarshalJSON locks permanent non-inheritance and non-execution invariants on every consumer projection.
func (r SkillConsumerReference) MarshalJSON() ([]byte, error) {
	type alias SkillConsumerReference
	safe := alias(r)
	safe.ToolInvokePermissionsInherited = false
	safe.InheritedToolInvokePermissions = []string{}
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	safe.AutoUpgraded = false
	return json.Marshal(safe)
}

// -------------------------------------------------------------------------
// CAP-STD-010 SkillService
// -------------------------------------------------------------------------

// SkillReturnAuthorizerResolver resolves an owner-authority-backed ReturnRouteAuthorizer
// and RouteRegistry for cross-product Skill consumer projections (F06).
type SkillReturnAuthorizerResolver func(ctx context.Context, auth AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry)

// SkillService implements canonical CAP-STD-010 Skill definition, deterministic validation,
// versioned lifecycle management, and non-inheriting consumer reference projection.
type SkillService struct {
	store                  SkillStore
	toolStore              ToolStore
	catalogStore           Store
	toolCallStore          ToolCallStore
	consumerReturnResolver SkillReturnAuthorizerResolver
	now                    func() time.Time
}

// NewSkillService constructs a fail-closed SkillService backed by durable SkillStore and live ToolStore.
func NewSkillService(store SkillStore, toolStore ToolStore) *SkillService {
	return &SkillService{
		store:     store,
		toolStore: toolStore,
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// WithCatalogStore wires the live Studio catalog store for server-side /studio/library return authorization (F06).
func (s *SkillService) WithCatalogStore(store Store) *SkillService {
	if s != nil {
		s.catalogStore = store
	}
	return s
}

// WithToolCallStore wires the live Studio tool-call store for server-side /studio/tool-calls return authorization (F06).
func (s *SkillService) WithToolCallStore(store ToolCallStore) *SkillService {
	if s != nil {
		s.toolCallStore = store
	}
	return s
}

// WithConsumerReturnAuthorizerResolver wires the owner-authority-backed cross-product return authorizer and registry (F06).
func (s *SkillService) WithConsumerReturnAuthorizerResolver(fn SkillReturnAuthorizerResolver) *SkillService {
	if s != nil {
		s.consumerReturnResolver = fn
	}
	return s
}

// WithClock overrides the service clock for deterministic testing.
func (s *SkillService) WithClock(fn func() time.Time) *SkillService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

func (s *SkillService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// Permanent REQ-PROD-006 execution guards across all 5 verbs.
func (s *SkillService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}
func (s *SkillService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}
func (s *SkillService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}
func (s *SkillService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}
func (s *SkillService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

func checkSkillReadAuth(auth AuthContext, tenantRef, corrID string) *ErrorEnvelope {
	if errEnv := ValidateTenantScope(auth, tenantRef, corrID); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	if !auth.HasPermission(PermStudioSkillRead) {
		return NewPermissionDeniedError(PermStudioSkillRead, corrID)
	}
	return nil
}

func checkSkillManageAuth(auth AuthContext, tenantRef, corrID string) *ErrorEnvelope {
	if errEnv := ValidateTenantScope(auth, tenantRef, corrID); errEnv != nil {
		return errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, tenantRef, corrID); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermStudioSkillManage) {
		return NewPermissionDeniedError(PermStudioSkillManage, corrID)
	}
	return nil
}

func validateSkillBoundary(boundary SkillContractBoundary) []ValidationIssue {
	var issues []ValidationIssue
	kind := strings.ToLower(strings.TrimSpace(boundary.ObjectKind))
	if kind != "" && kind != string(AssetKindSkill) {
		issues = append(issues, ValidationIssue{
			Field:    "boundary.object_kind",
			Code:     "skill-boundary-violation",
			Severity: "error",
			Message:  fmt.Sprintf("Skill boundary object_kind %q violates Skill != Tool != Workflow != Agent (CAP-STD-010 §1)", boundary.ObjectKind),
		})
	}
	checks := []struct {
		flag  bool
		field string
		msg   string
	}{
		{boundary.DirectRuntimeExecution, "boundary.direct_runtime_execution", "Skill contract forbids direct runtime execution (REQ-PROD-006 / CAP-STD-010 §1)"},
		{boundary.WorkflowOrchestrationGraph, "boundary.workflow_orchestration_graph", "Skill contract forbids Workflow orchestration graph semantics (CAP-STD-010 §4)"},
		{boundary.AutonomousAgentLoop, "boundary.autonomous_agent_loop", "Skill contract forbids autonomous Agent loop semantics (REQ-AI-002 / CAP-STD-010 §1)"},
		{boundary.SpawnsSubagents, "boundary.spawns_subagents", "Skill contract forbids spawning subagents (REQ-AI-002)"},
		{boundary.InheritsToolInvokePermissions, "boundary.inherits_tool_invoke_permissions", "Skill contract forbids inheriting Tool invocation permissions (CAP-STD-010 §25 Given 1)"},
	}
	for _, c := range checks {
		if c.flag {
			issues = append(issues, ValidationIssue{
				Field:    c.field,
				Code:     "skill-boundary-violation",
				Severity: "error",
				Message:  c.msg,
			})
		}
	}
	return issues
}

func containsPotentialSecretLiteral(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	if looksLikeRawSecret(raw) {
		return true
	}
	lower := strings.ToLower(raw)
	for _, marker := range []string{
		"-----begin ", "private key", "sk-live-", "sk_live_", "sk_test_", "bearer ", "password=", "password:", "api_key=", "apikey=", "secret=", "token=",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// Detect compact JWT-like strings (three base64url segments starting with eyJ).
	if strings.Contains(raw, "eyJ") && strings.Count(raw, ".") >= 2 {
		for _, tok := range strings.Fields(raw) {
			if strings.HasPrefix(tok, "eyJ") && strings.Count(tok, ".") == 2 && len(tok) >= 24 {
				return true
			}
		}
	}
	return false
}

func containsSecretInAny(val any) bool {
	if val == nil {
		return false
	}
	switch v := val.(type) {
	case string:
		return hasControlRune(v) || containsPotentialSecretLiteral(v)
	case []string:
		for _, item := range v {
			if hasControlRune(item) || containsPotentialSecretLiteral(item) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range v {
			if containsSecretInAny(item) {
				return true
			}
		}
		return false
	case map[string]string:
		for k, item := range v {
			if hasControlRune(k) || containsPotentialSecretLiteral(k) || hasControlRune(item) || containsPotentialSecretLiteral(item) {
				return true
			}
		}
		return false
	case map[string]any:
		for k, item := range v {
			if hasControlRune(k) || containsPotentialSecretLiteral(k) || containsSecretInAny(item) {
				return true
			}
		}
		return false
	default:
		rv := reflect.ValueOf(val)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < rv.Len(); i++ {
				if containsSecretInAny(rv.Index(i).Interface()) {
					return true
				}
			}
		case reflect.Map:
			iter := rv.MapRange()
			for iter.Next() {
				if containsSecretInAny(iter.Key().Interface()) || containsSecretInAny(iter.Value().Interface()) {
					return true
				}
			}
		}
		return false
	}
}

func validateSkillCorrelationID(raw string) (string, *ErrorEnvelope) {
	if raw == "" {
		return GenerateCorrelationID(), nil
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(raw) || len(raw) > 128 {
		return "", NewError(ErrorCodeInvalidInput, "correlation_id contains forbidden control characters or secret material", GenerateCorrelationID(), 400, false)
	}
	cleaned := sanitizeAuditCorrelationID(raw)
	if cleaned == "" {
		return GenerateCorrelationID(), nil
	}
	return cleaned, nil
}

func validateSkillOwnerInput(o Owner, corrID string) *ErrorEnvelope {
	for _, field := range []string{o.OwnerID, o.OwnerName, o.OwnerType, o.DisplayName} {
		if hasControlRune(field) || containsPotentialSecretLiteral(field) {
			return NewError(ErrorCodeRestrictedInput, "owner metadata contains forbidden control characters or secret literals", corrID, 400, false)
		}
	}
	return nil
}

func dependencyEnvCompatible(skillEnv, depEnv string) bool {
	sEnv := strings.TrimSpace(skillEnv)
	dEnv := strings.TrimSpace(depEnv)
	if sEnv != "" && dEnv != "" && sEnv != dEnv {
		return false
	}
	return true
}

func validateSkillParameters(fieldPrefix string, params []Parameter) []ValidationIssue {
	var issues []ValidationIssue
	seen := make(map[string]bool, len(params))
	for i, p := range params {
		name := strings.TrimSpace(p.Name)
		if name == "" || hasControlRune(p.Name) || containsPotentialSecretLiteral(p.Name) {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("%s[%d].name", fieldPrefix, i),
				Code:     "invalid-skill-parameter",
				Severity: "error",
				Message:  "Skill schema parameter requires a clean non-empty name",
			})
			continue
		}
		if seen[name] {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("%s[%d].name", fieldPrefix, i),
				Code:     "duplicate-skill-parameter",
				Severity: "error",
				Message:  fmt.Sprintf("Duplicate parameter %q in %s", name, fieldPrefix),
			})
		}
		seen[name] = true
		if strings.TrimSpace(p.Type) == "" || hasControlRune(p.Type) || containsPotentialSecretLiteral(p.Type) {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("%s[%d].type", fieldPrefix, i),
				Code:     "invalid-skill-parameter-type",
				Severity: "error",
				Message:  fmt.Sprintf("Parameter %q requires a valid functional type", name),
			})
		}
		if hasControlRune(p.Description) || containsPotentialSecretLiteral(p.Description) {
			issues = append(issues, ValidationIssue{
				Field:    fmt.Sprintf("%s[%d].description", fieldPrefix, i),
				Code:     "secret-literal-forbidden",
				Severity: "error",
				Message:  fmt.Sprintf("Parameter %q description contains forbidden control characters or secret literals", name),
			})
		}
		if p.DefaultValue != nil {
			isSensitive := NormalizeFunctionalType(p.Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(name)
			if isSensitive {
				s, isStr := p.DefaultValue.(string)
				if !isStr || (strings.TrimSpace(s) != "" && strings.TrimSpace(s) != "***") {
					issues = append(issues, ValidationIssue{
						Field:    fmt.Sprintf("%s[%d].default_value", fieldPrefix, i),
						Code:     "secret-default-forbidden",
						Severity: "error",
						Message:  fmt.Sprintf("Sensitive parameter %q cannot embed a non-empty or non-masked default value", name),
					})
				}
			} else if containsSecretInAny(p.DefaultValue) {
				issues = append(issues, ValidationIssue{
					Field:    fmt.Sprintf("%s[%d].default_value", fieldPrefix, i),
					Code:     "secret-literal-forbidden",
					Severity: "error",
					Message:  fmt.Sprintf("Parameter %q default value contains forbidden secret-like literal or control character", name),
				})
			}
		}
	}
	return issues
}

func normalizeSkillTextList(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		if hasControlRune(raw) {
			return nil, ErrInvalidInput
		}
		tr := strings.TrimSpace(raw)
		if tr == "" {
			continue
		}
		if containsPotentialSecretLiteral(tr) {
			return nil, ErrRestrictedInput
		}
		if !seen[tr] {
			seen[tr] = true
			out = append(out, tr)
		}
	}
	return out, nil
}

func normalizeSkillToolDeps(in []SkillToolDependencyRef) ([]SkillToolDependencyRef, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]SkillToolDependencyRef, 0, len(in))
	seenIdx := make(map[string]int, len(in))
	for _, dep := range in {
		if validateStoreIdentifier(dep.ToolID, "tool_id") != nil || isWildcardScopeSelector(dep.ToolID) {
			return nil, ErrInvalidIdentifier
		}
		ver := strings.TrimSpace(dep.PinnedVersion)
		if !isPinnedToolVersion(ver) {
			return nil, ErrInvalidInput
		}
		if hasControlRune(dep.Purpose) || containsPotentialSecretLiteral(dep.Purpose) {
			return nil, ErrInvalidInput
		}
		key := dep.ToolID + "@" + ver
		if idx, exists := seenIdx[key]; exists {
			out[idx].Required = out[idx].Required || dep.Required
			if out[idx].Purpose == "" && strings.TrimSpace(dep.Purpose) != "" {
				out[idx].Purpose = strings.TrimSpace(dep.Purpose)
			}
			continue
		}
		seenIdx[key] = len(out)
		out = append(out, SkillToolDependencyRef{
			ToolID:               strings.TrimSpace(dep.ToolID),
			PinnedVersion:        ver,
			Required:             dep.Required,
			Purpose:              strings.TrimSpace(dep.Purpose),
			PermissionDisclosure: "tool-invoke-not-inherited",
		})
	}
	return out, nil
}

func normalizeSkillSkillDeps(in []SkillDependencyRef) ([]SkillDependencyRef, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]SkillDependencyRef, 0, len(in))
	seenIdx := make(map[string]int, len(in))
	for _, dep := range in {
		if validateStoreIdentifier(dep.SkillID, "skill_id") != nil || isWildcardScopeSelector(dep.SkillID) {
			return nil, ErrInvalidIdentifier
		}
		ver := strings.TrimSpace(dep.PinnedVersion)
		if !isStrictPinnedSkillSemVer(ver) {
			return nil, ErrInvalidInput
		}
		if hasControlRune(dep.Purpose) || containsPotentialSecretLiteral(dep.Purpose) {
			return nil, ErrInvalidInput
		}
		key := dep.SkillID + "@" + ver
		if idx, exists := seenIdx[key]; exists {
			out[idx].Required = out[idx].Required || dep.Required
			if out[idx].Purpose == "" && strings.TrimSpace(dep.Purpose) != "" {
				out[idx].Purpose = strings.TrimSpace(dep.Purpose)
			}
			continue
		}
		seenIdx[key] = len(out)
		out = append(out, SkillDependencyRef{
			SkillID:       strings.TrimSpace(dep.SkillID),
			PinnedVersion: ver,
			Required:      dep.Required,
			Purpose:       strings.TrimSpace(dep.Purpose),
		})
	}
	return out, nil
}

// CreateDraftSkill creates a new tenant/env-scoped Skill draft (Class 2, CAP-STD-010 §10, §12).
func (s *SkillService) CreateDraftSkill(ctx context.Context, auth AuthContext, req CreateDraftSkillRequest) (*SkillDefinition, *ErrorEnvelope) {
	corrID, corrErr := validateSkillCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	envID, envErr := resolveMutationEnvironment(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}
	if err := validateStoreIdentifier(req.ID, "skill_id"); err != nil || isWildcardScopeSelector(req.ID) {
		return nil, NewError(ErrorCodeInvalidInput, "valid non-wildcard skill_id is required", corrID, 400, false)
	}
	name := strings.TrimSpace(req.Name)
	purpose := strings.TrimSpace(req.Purpose)
	behavior := strings.TrimSpace(req.BehaviorSummary)
	reason := strings.TrimSpace(req.Reason)
	if name == "" || hasControlRune(req.Name) || purpose == "" || hasControlRune(req.Purpose) ||
		behavior == "" || hasControlRune(req.BehaviorSummary) || reason == "" || hasControlRune(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "name, purpose, behavior_summary, and reason are required without control characters", corrID, 400, false)
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = name
	}
	if hasControlRune(displayName) {
		return nil, NewError(ErrorCodeInvalidInput, "display_name contains forbidden control characters", corrID, 400, false)
	}
	if containsPotentialSecretLiteral(name) || containsPotentialSecretLiteral(displayName) ||
		containsPotentialSecretLiteral(purpose) || containsPotentialSecretLiteral(behavior) || containsPotentialSecretLiteral(reason) {
		return nil, NewError(ErrorCodeRestrictedInput, "plaintext secret literals are forbidden in Skill definitions", corrID, 400, false)
	}
	if ownerErr := validateSkillOwnerInput(req.Owner, corrID); ownerErr != nil {
		return nil, ownerErr
	}
	if boundaryIssues := validateSkillBoundary(req.Boundary); len(boundaryIssues) > 0 {
		return nil, NewError(ErrorCodeInvalidInput, boundaryIssues[0].Message, corrID, 400, false)
	}
	consumers, cErr := normalizeSkillTextList(req.IntendedConsumers)
	if cErr != nil || len(consumers) == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "at least one clean intended_consumer is required (CAP-STD-010 §8)", corrID, 400, false)
	}
	permLimits, pErr := normalizeSkillTextList(req.Constraints.PermissionLimits)
	if pErr != nil || len(permLimits) == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "constraints.permission_limits is required (CAP-STD-010 §8)", corrID, 400, false)
	}
	aiLimits, aErr := normalizeSkillTextList(req.Constraints.AILimits)
	if aErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.ai_limits", corrID, 400, false)
	}
	explicitLimits, eErr := normalizeSkillTextList(req.Constraints.ExplicitLimitations)
	if eErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.explicit_limitations", corrID, 400, false)
	}
	preconds, prErr := normalizeSkillTextList(req.Preconditions)
	if prErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid preconditions", corrID, 400, false)
	}
	if hasControlRune(req.Constraints.NonAIFallbackDescription) || containsPotentialSecretLiteral(req.Constraints.NonAIFallbackDescription) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid non_ai_fallback_description", corrID, 400, false)
	}
	if paramIssues := append(validateSkillParameters("input_schema", req.InputSchema), validateSkillParameters("output_schema", req.OutputSchema)...); len(paramIssues) > 0 {
		return nil, NewError(ErrorCodeInvalidInput, paramIssues[0].Message, corrID, 400, false)
	}
	toolDeps, tdErr := normalizeSkillToolDeps(req.ToolDependencies)
	if tdErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid tool_dependencies (require valid tool_id and pinned semver)", corrID, 400, false)
	}
	skillDeps, sdErr := normalizeSkillSkillDeps(req.SkillDependencies)
	if sdErr != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_dependencies (require valid skill_id and pinned semver)", corrID, 400, false)
	}
	for _, sd := range skillDeps {
		if sd.SkillID == req.ID {
			return nil, NewError(ErrorCodeInvalidInput, "direct self-dependency cycle is forbidden (CAP-STD-010 §22)", corrID, 400, false)
		}
	}
	semVer := strings.TrimSpace(req.SemVer)
	if semVer == "" {
		semVer = "1.0.0"
	}
	if !isStrictPinnedSkillSemVer(semVer) {
		return nil, NewError(ErrorCodeInvalidInput, "semver must be a valid pinned semantic version (e.g. 1.0.0)", corrID, 400, false)
	}

	now := s.nowUTC()
	owner := req.Owner
	owner.Normalize()
	boundary := req.Boundary
	boundary.ObjectKind = string(AssetKindSkill)

	skill := &SkillDefinition{
		ID:                strings.TrimSpace(req.ID),
		TenantID:          strings.TrimSpace(req.TenantRef),
		EnvironmentID:     envID,
		Name:              name,
		DisplayName:       displayName,
		Purpose:           purpose,
		BehaviorSummary:   behavior,
		Owner:             owner,
		IntendedConsumers: consumers,
		InputSchema:       cloneParameters(req.InputSchema),
		OutputSchema:      cloneParameters(req.OutputSchema),
		ToolDependencies:  toolDeps,
		SkillDependencies: skillDeps,
		Preconditions:     preconds,
		Constraints: SkillConstraints{
			PermissionLimits:         permLimits,
			AILimits:                 aiLimits,
			IsAIPowered:              req.Constraints.IsAIPowered,
			HasNonAIFallback:         req.Constraints.HasNonAIFallback,
			NonAIFallbackDescription: strings.TrimSpace(req.Constraints.NonAIFallbackDescription),
			ExplicitLimitations:      explicitLimits,
		},
		Boundary:               boundary,
		FunctionalState:        SkillStateDraft,
		Version:                VersionInfo{VersionID: fmt.Sprintf("%s@%s", strings.TrimSpace(req.ID), semVer), SemVer: semVer, CreatedAt: now, IsImmutable: false},
		DeploymentDeferredSTD4: true,
		IsExecutable:           false,
		Revision:               1,
		Provenance: Provenance{
			CreatedBy:       auth.PrincipalID,
			CreatedAt:       now,
			UpdatedBy:       auth.PrincipalID,
			UpdatedAt:       now,
			ProvenanceChain: []string{fmt.Sprintf("created:%s@%s", strings.TrimSpace(req.ID), semVer)},
		},
		AuditTrail: []AuditRecord{
			{
				Timestamp:     now,
				Actor:         auth.PrincipalID,
				Reason:        reason,
				NewMetadata:   fmt.Sprintf("state=draft;version=%s;consumers=%d;tool_deps=%d;skill_deps=%d", semVer, len(consumers), len(toolDeps), len(skillDeps)),
				Version:       semVer,
				TenantID:      strings.TrimSpace(req.TenantRef),
				EnvironmentID: envID,
				CorrelationID: corrID,
				Action:        "create-draft-skill",
			},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.store.Create(ctx, skill); err != nil {
		if errors.Is(err, ErrSkillAlreadyExists) {
			return nil, NewAssetAlreadyExistsError(skill.ID, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to persist draft skill", corrID, 500, true)
	}
	return skill.Clone(), nil
}

// InspectSkill returns the latest tenant+env visible SkillDefinition (Class 0, uniform 404 anti-oracle).
func (s *SkillService) InspectSkill(ctx context.Context, auth AuthContext, tenantRef, skillID, corrID string) (*SkillDefinition, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(skillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	sk, err := s.store.Get(ctx, strings.TrimSpace(tenantRef), strings.TrimSpace(skillID))
	if err != nil {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	if !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	return sk.Clone(), nil
}

// InspectSkillVersion returns a specific immutable historical or active Skill version (Class 0, uniform 404 anti-oracle).
func (s *SkillService) InspectSkillVersion(ctx context.Context, auth AuthContext, tenantRef, skillID, version, corrID string) (*SkillDefinition, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(skillID, "skill_id") != nil || !isStrictPinnedSkillSemVer(strings.TrimSpace(version)) {
		return nil, NewError(ErrorCodeInvalidInput, "valid skill_id and pinned version are required", corrID, 400, false)
	}
	sk, err := s.store.GetByVersion(ctx, strings.TrimSpace(tenantRef), strings.TrimSpace(skillID), strings.TrimSpace(version))
	if err != nil {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	if !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	return sk.Clone(), nil
}

// ListSkills lists all tenant+env visible Skills, optionally filtered by FunctionalState (Class 0, AI-free).
func (s *SkillService) ListSkills(ctx context.Context, auth AuthContext, tenantRef string, stateFilter SkillFunctionalState, corrID string) ([]*SkillDefinition, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if stateFilter != "" && !stateFilter.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill functional_state filter", corrID, 400, false)
	}
	all, err := s.store.List(ctx, strings.TrimSpace(tenantRef))
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to list skills", corrID, 500, true)
	}
	visible := make([]*SkillDefinition, 0, len(all))
	for _, sk := range all {
		if !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
			continue
		}
		if stateFilter != "" && sk.FunctionalState != stateFilter {
			continue
		}
		visible = append(visible, sk.Clone())
	}
	return visible, nil
}

// ListSkillVersions lists all visible versions of a Skill in deterministic semantic order (Class 0).
func (s *SkillService) ListSkillVersions(ctx context.Context, auth AuthContext, tenantRef, skillID, corrID string) ([]*SkillDefinition, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(skillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	vers, err := s.store.ListVersions(ctx, strings.TrimSpace(tenantRef), strings.TrimSpace(skillID))
	if err != nil {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	visible := make([]*SkillDefinition, 0, len(vers))
	for _, v := range vers {
		if EnvironmentVisibleToCaller(auth, v.EnvironmentID) {
			visible = append(visible, v.Clone())
		}
	}
	if len(visible) == 0 {
		return nil, NewAssetNotFoundError(skillID, tenantRef, corrID)
	}
	return visible, nil
}

// UpdateDraftSkill edits a draft or partial Skill contract under mandatory optimistic concurrency (Class 2).
func (s *SkillService) UpdateDraftSkill(ctx context.Context, auth AuthContext, req UpdateDraftSkillRequest) (*SkillDefinition, *ErrorEnvelope) {
	corrID, corrErr := validateSkillCorrelationID(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required for optimistic concurrency", corrID, 400, false)
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(req.Reason) || containsPotentialSecretLiteral(reason) {
		return nil, NewError(ErrorCodeInvalidInput, "clean non-empty reason is required", corrID, 400, false)
	}
	existing, err := s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID))
	if err != nil || !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, NewConcurrencyConflictError(existing.ID, corrID)
	}
	if !existing.FunctionalState.IsMutable() || existing.Version.IsImmutable {
		return nil, NewImmutableAssetMutationError(existing.ID, string(existing.FunctionalState), corrID)
	}

	updated := existing.Clone()
	oldSummary := fmt.Sprintf("name=%s;state=%s;consumers=%d;tool_deps=%d;skill_deps=%d",
		existing.Name, existing.FunctionalState, len(existing.IntendedConsumers), len(existing.ToolDependencies), len(existing.SkillDependencies))

	if strings.TrimSpace(req.Name) != "" {
		if hasControlRune(req.Name) || containsPotentialSecretLiteral(req.Name) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid name", corrID, 400, false)
		}
		updated.Name = strings.TrimSpace(req.Name)
	}
	if strings.TrimSpace(req.DisplayName) != "" {
		if hasControlRune(req.DisplayName) || containsPotentialSecretLiteral(req.DisplayName) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid display_name", corrID, 400, false)
		}
		updated.DisplayName = strings.TrimSpace(req.DisplayName)
	}
	if strings.TrimSpace(req.Purpose) != "" {
		if hasControlRune(req.Purpose) || containsPotentialSecretLiteral(req.Purpose) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid purpose", corrID, 400, false)
		}
		updated.Purpose = strings.TrimSpace(req.Purpose)
	}
	if strings.TrimSpace(req.BehaviorSummary) != "" {
		if hasControlRune(req.BehaviorSummary) || containsPotentialSecretLiteral(req.BehaviorSummary) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid behavior_summary", corrID, 400, false)
		}
		updated.BehaviorSummary = strings.TrimSpace(req.BehaviorSummary)
	}
	if req.Owner != nil {
		if ownerErr := validateSkillOwnerInput(*req.Owner, corrID); ownerErr != nil {
			return nil, ownerErr
		}
		o := *req.Owner
		o.Normalize()
		updated.Owner = o
	}
	if req.IntendedConsumers != nil {
		consumers, cErr := normalizeSkillTextList(req.IntendedConsumers)
		if cErr != nil || len(consumers) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "at least one clean intended_consumer is required", corrID, 400, false)
		}
		updated.IntendedConsumers = consumers
	}
	if req.InputSchema != nil {
		if issues := validateSkillParameters("input_schema", req.InputSchema); len(issues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, issues[0].Message, corrID, 400, false)
		}
		updated.InputSchema = cloneParameters(req.InputSchema)
	}
	if req.OutputSchema != nil {
		if issues := validateSkillParameters("output_schema", req.OutputSchema); len(issues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, issues[0].Message, corrID, 400, false)
		}
		updated.OutputSchema = cloneParameters(req.OutputSchema)
	}
	if req.ToolDependencies != nil {
		td, tdErr := normalizeSkillToolDeps(req.ToolDependencies)
		if tdErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid tool_dependencies", corrID, 400, false)
		}
		updated.ToolDependencies = td
	}
	if req.SkillDependencies != nil {
		sd, sdErr := normalizeSkillSkillDeps(req.SkillDependencies)
		if sdErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid skill_dependencies", corrID, 400, false)
		}
		for _, d := range sd {
			if d.SkillID == updated.ID && d.PinnedVersion == updated.Version.SemVer {
				return nil, NewError(ErrorCodeInvalidInput, "direct self-dependency cycle is forbidden", corrID, 400, false)
			}
		}
		updated.SkillDependencies = sd
	}
	if req.Preconditions != nil {
		pre, prErr := normalizeSkillTextList(req.Preconditions)
		if prErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid preconditions", corrID, 400, false)
		}
		updated.Preconditions = pre
	}
	if req.Constraints != nil {
		permLimits, pErr := normalizeSkillTextList(req.Constraints.PermissionLimits)
		if pErr != nil || len(permLimits) == 0 {
			return nil, NewError(ErrorCodeInvalidInput, "constraints.permission_limits is required", corrID, 400, false)
		}
		aiLimits, aErr := normalizeSkillTextList(req.Constraints.AILimits)
		if aErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.ai_limits", corrID, 400, false)
		}
		expLimits, eErr := normalizeSkillTextList(req.Constraints.ExplicitLimitations)
		if eErr != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid constraints.explicit_limitations", corrID, 400, false)
		}
		if hasControlRune(req.Constraints.NonAIFallbackDescription) || containsPotentialSecretLiteral(req.Constraints.NonAIFallbackDescription) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid non_ai_fallback_description", corrID, 400, false)
		}
		updated.Constraints = SkillConstraints{
			PermissionLimits:         permLimits,
			AILimits:                 aiLimits,
			IsAIPowered:              req.Constraints.IsAIPowered,
			HasNonAIFallback:         req.Constraints.HasNonAIFallback,
			NonAIFallbackDescription: strings.TrimSpace(req.Constraints.NonAIFallbackDescription),
			ExplicitLimitations:      expLimits,
		}
	}
	if req.Boundary != nil {
		if issues := validateSkillBoundary(*req.Boundary); len(issues) > 0 {
			return nil, NewError(ErrorCodeInvalidInput, issues[0].Message, corrID, 400, false)
		}
		b := *req.Boundary
		b.ObjectKind = string(AssetKindSkill)
		updated.Boundary = b
	}

	now := s.nowUTC()
	updated.Revision = existing.Revision + 1
	updated.UpdatedAt = now
	updated.Provenance.UpdatedBy = auth.PrincipalID
	updated.Provenance.UpdatedAt = now
	newSummary := fmt.Sprintf("name=%s;state=%s;consumers=%d;tool_deps=%d;skill_deps=%d",
		updated.Name, updated.FunctionalState, len(updated.IntendedConsumers), len(updated.ToolDependencies), len(updated.SkillDependencies))
	updated.AuditTrail = append(updated.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         auth.PrincipalID,
		Reason:        reason,
		OldMetadata:   oldSummary,
		NewMetadata:   newSummary,
		Version:       updated.Version.SemVer,
		TenantID:      updated.TenantID,
		EnvironmentID: updated.EnvironmentID,
		CorrelationID: corrID,
		Action:        "update-draft-skill",
	})

	if err := s.store.Update(ctx, updated, req.ExpectedRevision); err != nil {
		if errors.Is(err, ErrConcurrencyConflict) {
			return nil, NewConcurrencyConflictError(updated.ID, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to update draft skill", corrID, 500, true)
	}
	return updated.Clone(), nil
}

// CreateSkillVersion creates a new mutable draft version while freezing prior version snapshots immutably (OBJ-SKILL / STD-SKL-001 §8).
func (s *SkillService) CreateSkillVersion(ctx context.Context, auth AuthContext, req CreateSkillVersionRequest) (*SkillDefinition, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required", corrID, 400, false)
	}
	newVer := strings.TrimSpace(req.NewSemVer)
	if !isStrictPinnedSkillSemVer(newVer) {
		return nil, NewError(ErrorCodeInvalidInput, "new_semver must be a valid pinned semantic version", corrID, 400, false)
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(req.Reason) || containsPotentialSecretLiteral(reason) {
		return nil, NewError(ErrorCodeInvalidInput, "clean non-empty reason is required", corrID, 400, false)
	}
	existing, err := s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID))
	if err != nil || !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, NewConcurrencyConflictError(existing.ID, corrID)
	}
	if existing.FunctionalState == SkillStateSuperseded || existing.FunctionalState == SkillStateRetiredReference {
		return nil, NewImmutableAssetMutationError(existing.ID, string(existing.FunctionalState), corrID)
	}
	if compareVersionStrings(newVer, existing.Version.SemVer) <= 0 {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("new_semver %q must be strictly higher than current version %q", newVer, existing.Version.SemVer), corrID, 400, false)
	}

	now := s.nowUTC()
	next := existing.Clone()
	next.FunctionalState = SkillStateDraft
	next.Version = VersionInfo{
		VersionID:   fmt.Sprintf("%s@%s", existing.ID, newVer),
		SemVer:      newVer,
		CreatedAt:   now,
		IsImmutable: false,
	}
	// Clear prior version's CAP-STD-013 lifecycle notices, supersession links, and provenance on new draft (L2 P2-3).
	next.Supersedes = ""
	next.SupersededBy = ""
	next.Supersession = Supersession{}
	next.Deprecation = nil
	next.DisabledNotice = nil
	next.RetiredNotice = nil
	next.VersionProvenance = nil
	next.Revision = existing.Revision + 1
	next.UpdatedAt = now
	next.Provenance.UpdatedBy = auth.PrincipalID
	next.Provenance.UpdatedAt = now
	next.Provenance.ProvenanceChain = append(next.Provenance.ProvenanceChain, fmt.Sprintf("version:%s@%s", existing.ID, newVer))
	next.AuditTrail = append(next.AuditTrail, AuditRecord{
		Timestamp:     now,
		Actor:         auth.PrincipalID,
		Reason:        reason,
		OldMetadata:   fmt.Sprintf("version=%s;state=%s", existing.Version.SemVer, existing.FunctionalState),
		NewMetadata:   fmt.Sprintf("version=%s;state=draft", newVer),
		Version:       newVer,
		TenantID:      next.TenantID,
		EnvironmentID: next.EnvironmentID,
		CorrelationID: corrID,
		Action:        "create-skill-version",
	})

	if err := s.store.CreateVersion(ctx, next, req.ExpectedRevision); err != nil {
		if errors.Is(err, ErrSkillVersionExists) {
			return nil, NewAssetAlreadyExistsError(next.Version.VersionID, corrID)
		}
		if errors.Is(err, ErrConcurrencyConflict) {
			return nil, NewConcurrencyConflictError(next.ID, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to persist new skill version", corrID, 500, true)
	}
	return next.Clone(), nil
}

// ValidateSkillContract executes deterministic AI-free Skill validation including live Tool/Skill dependency
// checks and transitive cycle detection (CAP-STD-010 §12, §13, §22, §25 Given 1/2/3).
func (s *SkillService) ValidateSkillContract(ctx context.Context, auth AuthContext, req ValidateSkillContractRequest) (*SkillValidationResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	var (
		skill *SkillDefinition
		err   error
	)
	if strings.TrimSpace(req.Version) != "" {
		if !isStrictPinnedSkillSemVer(strings.TrimSpace(req.Version)) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid pinned version", corrID, 400, false)
		}
		skill, err = s.store.GetByVersion(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID), strings.TrimSpace(req.Version))
	} else {
		skill, err = s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID))
	}
	if err != nil || !EnvironmentVisibleToCaller(auth, skill.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}

	return s.evaluateSkillContract(ctx, auth, skill, req.AIEnabled, corrID), nil
}

const (
	maxSkillDepGraphDepth = 32
	maxSkillDepGraphNodes = 256
)

func skillDepStatusSeverity(st string) int {
	switch st {
	case "cycle-detected":
		return 7
	case "missing":
		return 6
	case "incompatible-version":
		return 5
	case "unavailable":
		return 4
	case "superseded":
		return 3
	case "deprecated":
		return 2
	case "resolved":
		return 1
	default:
		return 0
	}
}

func (s *SkillService) evaluateSkillContract(ctx context.Context, auth AuthContext, skill *SkillDefinition, aiEnabled bool, corrID string) *SkillValidationResult {
	res := &SkillValidationResult{
		SkillID:                        skill.ID,
		Version:                        skill.Version.SemVer,
		Valid:                          true,
		ResolvedState:                  skill.FunctionalState,
		Substituted:                    false,
		DeterministicValidationUsed:    true,
		AIUsed:                         false,
		CorePathFunctionalWithAIOff:    true,
		ToolInvokePermissionsInherited: false,
		DeploymentDeferredSTD4:         true,
		IsExecutable:                   false,
		CorrelationID:                  corrID,
	}

	hasStructuralErr := false
	hasDependencyGap := false

	depIndex := make(map[string]int)
	missingSeen := make(map[string]bool)
	issueSeen := make(map[string]bool)

	addIssue := func(iss ValidationIssue) {
		k := iss.Field + "|" + iss.Code + "|" + string(iss.Severity) + "|" + iss.Message
		if !issueSeen[k] {
			issueSeen[k] = true
			res.Issues = append(res.Issues, iss)
		}
	}
	addMissing := func(ref string) {
		if !missingSeen[ref] {
			missingSeen[ref] = true
			res.MissingDependencies = append(res.MissingDependencies, ref)
		}
	}
	recordDep := func(chk SkillDependencyCheckStatus) {
		chk.Substituted = false
		chk.ToolInvokeInherited = false
		key := chk.Kind + ":" + chk.RefID + "@" + chk.PinnedVersion
		if idx, exists := depIndex[key]; exists {
			prev := res.Dependencies[idx]
			prev.Required = prev.Required || chk.Required
			prev.EffectiveRequired = prev.EffectiveRequired || chk.EffectiveRequired
			if chk.Depth > 0 && (prev.Depth == 0 || chk.Depth < prev.Depth) {
				prev.Depth = chk.Depth
				prev.Transitive = chk.Depth > 1
				prev.ViaPath = append([]string(nil), chk.ViaPath...)
			}
			if skillDepStatusSeverity(chk.Status) > skillDepStatusSeverity(prev.Status) {
				prev.Status = chk.Status
				prev.Reason = chk.Reason
				if chk.LifecycleState != "" {
					prev.LifecycleState = chk.LifecycleState
				}
			}
			res.Dependencies[idx] = prev
			return
		}
		depIndex[key] = len(res.Dependencies)
		res.Dependencies = append(res.Dependencies, chk)
	}

	// 1. Structural contract & boundary checks (Skill != Tool != Workflow != Agent).
	if bIssues := validateSkillBoundary(skill.Boundary); len(bIssues) > 0 {
		for _, bi := range bIssues {
			addIssue(bi)
		}
		hasStructuralErr = true
	}
	if strings.TrimSpace(skill.Purpose) == "" {
		addIssue(ValidationIssue{Field: "purpose", Code: "missing-purpose", Severity: "error", Message: "Skill purpose is required (CAP-STD-010 §8)"})
		hasStructuralErr = true
	}
	if strings.TrimSpace(skill.BehaviorSummary) == "" {
		addIssue(ValidationIssue{Field: "behavior_summary", Code: "missing-behavior", Severity: "error", Message: "Reusable behavior contract is required"})
		hasStructuralErr = true
	}
	if len(skill.IntendedConsumers) == 0 {
		addIssue(ValidationIssue{Field: "intended_consumers", Code: "missing-consumers", Severity: "error", Message: "Intended consumers are required (CAP-STD-010 §8)"})
		hasStructuralErr = true
	}
	if len(skill.Constraints.PermissionLimits) == 0 {
		addIssue(ValidationIssue{Field: "constraints.permission_limits", Code: "missing-constraints", Severity: "error", Message: "Permission constraints are required before availability claim (CAP-STD-010 §8)"})
		hasStructuralErr = true
	}
	if skill.Owner.IsUnknown || strings.TrimSpace(skill.Owner.OwnerID) == "" || skill.Owner.OwnerID == "unknown" {
		addIssue(ValidationIssue{Field: "owner", Code: "owner-unknown", Severity: "error", Message: "Explicit Skill owner is required before availability claim (REQ-OBJ-009 / CAP-STD-010 §7)"})
		hasStructuralErr = true
	}
	if skill.Constraints.IsAIPowered && (!skill.Constraints.HasNonAIFallback || strings.TrimSpace(skill.Constraints.NonAIFallbackDescription) == "") {
		addIssue(ValidationIssue{Field: "constraints.non_ai_fallback", Code: "missing-non-ai-fallback", Severity: "error", Message: "AI-powered Skill must document an explicit non-AI fallback path (REQ-AI-002 / CAP-STD-010 §3, §25 Given 3)"})
		hasStructuralErr = true
	}
	if pIssues := append(validateSkillParameters("input_schema", skill.InputSchema), validateSkillParameters("output_schema", skill.OutputSchema)...); len(pIssues) > 0 {
		for _, pi := range pIssues {
			addIssue(pi)
		}
		hasStructuralErr = true
	}

	// 2. Recursive versioned dependency validation over id@version (F05):
	// handles direct + transitive chains, diamonds (upgrading optional->required),
	// multi-deps, optional/required propagation, cycles at any depth, historical versions,
	// live revocation, deprecated warnings, superseded gaps, and AI-off fallback checks.
	evalToolDep := func(cur *SkillDefinition, td SkillToolDependencyRef, depth int, via []string, effReq bool) {
		chk := SkillDependencyCheckStatus{
			Kind:                "tool",
			RefID:               td.ToolID,
			PinnedVersion:       td.PinnedVersion,
			Required:            td.Required,
			EffectiveRequired:   effReq,
			Transitive:          depth > 1,
			Depth:               depth,
			ViaPath:             append([]string(nil), via...),
			Substituted:         false,
			ToolInvokeInherited: false,
		}
		refKey := fmt.Sprintf("tool:%s@%s", td.ToolID, td.PinnedVersion)
		recordGap := func(code string) {
			if effReq {
				hasDependencyGap = true
				addMissing(refKey)
				addIssue(ValidationIssue{Field: "tool_dependencies", Code: code, Severity: "error", Message: chk.Reason})
			} else {
				addIssue(ValidationIssue{Field: "tool_dependencies", Code: code, Severity: "warning", Message: chk.Reason})
			}
		}
		if s.toolStore == nil {
			chk.Status = "missing"
			chk.Reason = "tool dependency registry unavailable; no silent substitution performed"
			recordGap("missing-dependency")
			recordDep(chk)
			return
		}
		var (
			toolDef *ToolDefinition
			tErr    error
		)
		if vt, ok := s.toolStore.(VersionedToolStore); ok {
			toolDef, tErr = vt.GetByVersion(ctx, skill.TenantID, td.ToolID, td.PinnedVersion)
		}
		if toolDef == nil {
			latestTool, lErr := s.toolStore.Get(ctx, skill.TenantID, td.ToolID)
			if lErr == nil && latestTool != nil &&
				EnvironmentVisibleToCaller(auth, latestTool.EnvironmentID) &&
				dependencyEnvCompatible(cur.EnvironmentID, latestTool.EnvironmentID) &&
				dependencyEnvCompatible(skill.EnvironmentID, latestTool.EnvironmentID) {
				if latestTool.Version.SemVer == td.PinnedVersion {
					toolDef = latestTool
					tErr = nil
				} else {
					chk.Status = "incompatible-version"
					chk.LifecycleState = string(latestTool.FunctionalState)
					chk.Reason = fmt.Sprintf("pinned tool version %s does not match active version %s; no silent upgrade or substitution", td.PinnedVersion, latestTool.Version.SemVer)
					recordGap("incompatible-dependency-version")
					recordDep(chk)
					return
				}
			}
		}
		if tErr != nil || toolDef == nil ||
			!EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
			!dependencyEnvCompatible(cur.EnvironmentID, toolDef.EnvironmentID) ||
			!dependencyEnvCompatible(skill.EnvironmentID, toolDef.EnvironmentID) {
			chk.Status = "missing"
			chk.Reason = fmt.Sprintf("referenced tool %s@%s is missing in active tenant/environment; no silent substitution", td.ToolID, td.PinnedVersion)
			recordGap("missing-dependency")
			recordDep(chk)
			return
		}
		chk.LifecycleState = string(toolDef.FunctionalState)
		switch toolDef.FunctionalState {
		case ToolStateDraft, ToolStateReviewReady, ToolStateDisabled, ToolStateRetiredReference:
			chk.Status = "unavailable"
			chk.Reason = fmt.Sprintf("referenced tool %s@%s is in state %q and not available for Skill reuse", td.ToolID, td.PinnedVersion, toolDef.FunctionalState)
			recordGap("unavailable-dependency")
		case ToolStateSuperseded:
			chk.Status = "superseded"
			chk.Reason = fmt.Sprintf("referenced tool %s@%s is superseded; no silent upgrade or substitution", td.ToolID, td.PinnedVersion)
			recordGap("superseded-dependency")
		case ToolStateDeprecated:
			chk.Status = "deprecated"
			chk.Reason = fmt.Sprintf("referenced tool %s@%s is deprecated; pinned version retained without silent upgrade", td.ToolID, td.PinnedVersion)
			addIssue(ValidationIssue{Field: "tool_dependencies", Code: "deprecated-dependency", Severity: "warning", Message: chk.Reason})
		default:
			chk.Status = "resolved"
			chk.Reason = "tool contract verified; Tool invoke permission is NOT inherited by Skill"
		}
		recordDep(chk)
	}

	rootKey := skillVersionNodeKey(skill.ID, skill.Version.SemVer)
	cycleMembers := make(map[string]bool)
	if cyclePath := s.detectSkillCycle(ctx, auth, skill); len(cyclePath) > 0 {
		res.CyclePath = cyclePath
		for _, k := range cyclePath {
			cycleMembers[k] = true
		}
		hasStructuralErr = true
		addIssue(ValidationIssue{
			Field:    "skill_dependencies",
			Code:     "skill-dependency-cycle",
			Severity: "error",
			Message:  fmt.Sprintf("Skill dependency cycle detected: %s (CAP-STD-010 §22)", strings.Join(cyclePath, " -> ")),
		})
	}
	inStack := map[string]bool{rootKey: true}
	stack := []string{rootKey}
	visitedStrength := map[string]int{rootKey: 2} // 0=unvisited, 1=optional-only, 2=required
	walkedSteps := 0

	var walkNode func(cur *SkillDefinition, depth int, parentReq bool)
	walkNode = func(cur *SkillDefinition, depth int, parentReq bool) {
		if cur == nil {
			return
		}
		if depth > maxSkillDepGraphDepth || walkedSteps >= maxSkillDepGraphNodes {
			hasStructuralErr = true
			addIssue(ValidationIssue{
				Field:    "skill_dependencies",
				Code:     "dependency-graph-limit-exceeded",
				Severity: "error",
				Message:  "Skill dependency graph exceeded safe bounded traversal limit",
			})
			return
		}
		walkedSteps++

		via := append([]string(nil), stack...)
		for _, td := range cur.ToolDependencies {
			evalToolDep(cur, td, depth, via, parentReq && td.Required)
		}

		for _, sd := range cur.SkillDependencies {
			effReq := parentReq && sd.Required
			depKey := skillVersionNodeKey(sd.SkillID, sd.PinnedVersion)
			refKey := "skill:" + depKey
			chk := SkillDependencyCheckStatus{
				Kind:                "skill",
				RefID:               sd.SkillID,
				PinnedVersion:       sd.PinnedVersion,
				Required:            sd.Required,
				EffectiveRequired:   effReq,
				Transitive:          depth > 1,
				Depth:               depth,
				ViaPath:             append([]string(nil), via...),
				Substituted:         false,
				ToolInvokeInherited: false,
			}
			recordGap := func(code string) {
				if effReq {
					hasDependencyGap = true
					addMissing(refKey)
					addIssue(ValidationIssue{Field: "skill_dependencies", Code: code, Severity: "error", Message: chk.Reason})
				} else {
					addIssue(ValidationIssue{Field: "skill_dependencies", Code: code, Severity: "warning", Message: chk.Reason})
				}
			}

			if inStack[depKey] || cycleMembers[depKey] {
				cyc := res.CyclePath
				if inStack[depKey] {
					for idx, k := range stack {
						if k == depKey {
							cyc = append([]string(nil), stack[idx:]...)
							cyc = append(cyc, depKey)
							break
						}
					}
					if len(res.CyclePath) == 0 {
						res.CyclePath = cyc
					}
				}
				hasStructuralErr = true
				chk.Status = "cycle-detected"
				chk.Reason = fmt.Sprintf("referenced skill %s participates in dependency cycle (%s)", depKey, strings.Join(cyc, " -> "))
				addIssue(ValidationIssue{
					Field:    "skill_dependencies",
					Code:     "skill-dependency-cycle",
					Severity: "error",
					Message:  fmt.Sprintf("Skill dependency cycle detected: %s (CAP-STD-010 §22)", strings.Join(cyc, " -> ")),
				})
				recordDep(chk)
				continue
			}

			depSkill, dErr := s.store.GetByVersion(ctx, skill.TenantID, sd.SkillID, sd.PinnedVersion)
			if dErr != nil || depSkill == nil ||
				!EnvironmentVisibleToCaller(auth, depSkill.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, depSkill.EnvironmentID) ||
				!dependencyEnvCompatible(skill.EnvironmentID, depSkill.EnvironmentID) {
				latestDep, lErr := s.store.Get(ctx, skill.TenantID, sd.SkillID)
				if lErr == nil && latestDep != nil &&
					EnvironmentVisibleToCaller(auth, latestDep.EnvironmentID) &&
					dependencyEnvCompatible(cur.EnvironmentID, latestDep.EnvironmentID) &&
					dependencyEnvCompatible(skill.EnvironmentID, latestDep.EnvironmentID) {
					chk.Status = "incompatible-version"
					chk.LifecycleState = string(latestDep.FunctionalState)
					chk.Reason = fmt.Sprintf("pinned skill version %s does not exist (active version %s); no silent upgrade", sd.PinnedVersion, latestDep.Version.SemVer)
					recordGap("incompatible-dependency-version")
				} else {
					chk.Status = "missing"
					chk.Reason = fmt.Sprintf("referenced skill %s is missing in active tenant/environment; no silent substitution", depKey)
					recordGap("missing-dependency")
				}
				recordDep(chk)
				continue
			}

			chk.LifecycleState = string(depSkill.FunctionalState)
			switch depSkill.FunctionalState {
			case SkillStateDraft, SkillStateReviewReady, SkillStatePartial, SkillStateDisabled, SkillStateRetiredReference:
				chk.Status = "unavailable"
				chk.Reason = fmt.Sprintf("referenced skill %s is in state %q and cannot satisfy required dependency", depKey, depSkill.FunctionalState)
				recordGap("unavailable-dependency")
				recordDep(chk)
				continue
			case SkillStateSuperseded:
				chk.Status = "superseded"
				chk.Reason = fmt.Sprintf("referenced skill %s is superseded by %q; no silent upgrade or substitution", depKey, depSkill.SupersededBy)
				recordGap("superseded-dependency")
				recordDep(chk)
				continue
			case SkillStateDeprecated:
				chk.Status = "deprecated"
				chk.Reason = fmt.Sprintf("referenced skill %s is deprecated; pinned version retained without silent upgrade", depKey)
				addIssue(ValidationIssue{Field: "skill_dependencies", Code: "deprecated-dependency", Severity: "warning", Message: chk.Reason})
			default:
				chk.Status = "resolved"
				chk.Reason = "skill dependency verified"
			}

			// Transitive AI-off fallback enforcement (REQ-AI-002 / CAP-STD-010 §25 Given 3 / F05).
			if depSkill.Constraints.IsAIPowered && (!depSkill.Constraints.HasNonAIFallback || strings.TrimSpace(depSkill.Constraints.NonAIFallbackDescription) == "") {
				if effReq {
					if !aiEnabled {
						chk.Status = "unavailable"
						chk.Reason = fmt.Sprintf("referenced AI-powered skill %s lacks non-AI fallback with ai_enabled=false; no silent substitution", depKey)
						hasDependencyGap = true
						addMissing(refKey)
						addIssue(ValidationIssue{Field: "constraints.non_ai_fallback", Code: "missing-non-ai-fallback", Severity: "error", Message: chk.Reason})
					} else {
						addIssue(ValidationIssue{Field: "constraints.non_ai_fallback", Code: "missing-non-ai-fallback", Severity: "warning", Message: fmt.Sprintf("referenced AI-powered skill %s lacks documented non-AI fallback", depKey)})
					}
				} else {
					addIssue(ValidationIssue{Field: "constraints.non_ai_fallback", Code: "missing-non-ai-fallback", Severity: "warning", Message: fmt.Sprintf("optional AI-powered skill %s lacks documented non-AI fallback", depKey)})
				}
			}

			recordDep(chk)

			reqStrength := 1
			if effReq {
				reqStrength = 2
			}
			if visitedStrength[depKey] >= reqStrength {
				continue
			}
			visitedStrength[depKey] = reqStrength
			inStack[depKey] = true
			stack = append(stack, depKey)
			walkNode(depSkill, depth+1, effReq)
			stack = stack[:len(stack)-1]
			delete(inStack, depKey)
		}
	}

	walkNode(skill, 1, true)

	// CAP-STD-010 §25 Given 2: missing or unavailable required direct/transitive dependency yields explicit Partial without substitution!
	if hasDependencyGap {
		res.Valid = false
		res.ResolvedState = SkillStatePartial
	} else if hasStructuralErr {
		res.Valid = false
		res.ResolvedState = skill.FunctionalState
	} else {
		res.Valid = true
		if skill.FunctionalState == SkillStateDraft || skill.FunctionalState == SkillStatePartial {
			res.ResolvedState = SkillStateReviewReady
		} else {
			res.ResolvedState = skill.FunctionalState
		}
	}
	return res
}

func skillVersionNodeKey(skillID, version string) string {
	return strings.TrimSpace(skillID) + "@" + strings.TrimSpace(version)
}

func (s *SkillService) detectSkillCycle(ctx context.Context, auth AuthContext, root *SkillDefinition) []string {
	var cycle []string
	visited := make(map[string]int) // 0=unvisited, 1=visiting, 2=done keyed by (skillID@version)
	stack := make([]string, 0, 8)
	nodes := 0

	var dfs func(cur *SkillDefinition, depth int) bool
	dfs = func(cur *SkillDefinition, depth int) bool {
		if cur == nil || depth > maxSkillDepGraphDepth || nodes >= maxSkillDepGraphNodes {
			return false
		}
		nodes++
		curKey := skillVersionNodeKey(cur.ID, cur.Version.SemVer)
		visited[curKey] = 1
		stack = append(stack, curKey)
		for _, dep := range cur.SkillDependencies {
			depKey := skillVersionNodeKey(dep.SkillID, dep.PinnedVersion)
			if visited[depKey] == 1 {
				for idx, key := range stack {
					if key == depKey {
						cycle = append([]string(nil), stack[idx:]...)
						cycle = append(cycle, depKey)
						return true
					}
				}
			}
			if visited[depKey] == 2 {
				continue
			}
			next, err := s.store.GetByVersion(ctx, cur.TenantID, dep.SkillID, dep.PinnedVersion)
			if err != nil || next == nil || !EnvironmentVisibleToCaller(auth, next.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, next.EnvironmentID) ||
				!dependencyEnvCompatible(root.EnvironmentID, next.EnvironmentID) {
				continue
			}
			if dfs(next, depth+1) {
				return true
			}
		}
		stack = stack[:len(stack)-1]
		visited[curKey] = 2
		return false
	}

	dfs(root, 0)
	return cycle
}

func isAllowedSkillTransition(from, to SkillFunctionalState) bool {
	if !from.IsValid() || !to.IsValid() || from == to {
		return false
	}
	switch from {
	case SkillStateDraft:
		return to == SkillStateReviewReady || to == SkillStatePartial || to == SkillStateDisabled
	case SkillStatePartial:
		return to == SkillStateDraft || to == SkillStateReviewReady || to == SkillStateDisabled
	case SkillStateReviewReady:
		return to == SkillStateAvailable || to == SkillStatePartial || to == SkillStateDraft || to == SkillStateDisabled
	case SkillStateAvailable:
		return to == SkillStatePartial || to == SkillStateDeprecated || to == SkillStateDisabled || to == SkillStateSuperseded
	case SkillStateDeprecated:
		return to == SkillStateDisabled || to == SkillStateSuperseded
	case SkillStateDisabled:
		return to == SkillStateDraft
	case SkillStateSuperseded, SkillStateRetiredReference:
		return false
	default:
		return false
	}
}

// wouldCreateSkillSupersessionCycle traverses the full transitive SupersededBy graph
// (both bare skill IDs and CAP-STD-013 pinned id@version refs) to reject arbitrary N-node cycles (P2-1 / L2 P2-6).
func (s *SkillService) wouldCreateSkillSupersessionCycle(ctx context.Context, tenantID, olderID, newerID string) bool {
	olderBase := strings.TrimSpace(olderID)
	if idPart, _, ok := parseSkillVersionRef(olderBase); ok {
		olderBase = idPart
	}
	newerCur := strings.TrimSpace(newerID)
	if olderBase == "" || newerCur == "" {
		return false
	}
	visited := map[string]bool{olderBase: true, strings.TrimSpace(olderID): true}
	cur := newerCur
	for cur != "" {
		curID := cur
		var (
			sk  *SkillDefinition
			err error
		)
		if idPart, verPart, ok := parseSkillVersionRef(cur); ok {
			curID = idPart
			if visited[cur] || visited[curID] {
				return true
			}
			visited[cur] = true
			visited[curID] = true
			sk, err = s.store.GetByVersion(ctx, tenantID, idPart, verPart)
		} else {
			if visited[cur] {
				return true
			}
			visited[cur] = true
			sk, err = s.store.Get(ctx, tenantID, cur)
		}
		if err != nil || sk == nil {
			return false
		}
		nextRef := strings.TrimSpace(sk.SupersededBy)
		if nextRef == "" {
			nextRef = strings.TrimSpace(sk.Supersession.SupersededBy)
		}
		cur = nextRef
	}
	return false
}

// TransitionSkillState enforces the canonical 7-state CAP-STD-010 §14 lifecycle server-side (Class 2).
// Promotion to review-ready or available requires passing deterministic validation; missing dependencies
// block promotion and force explicit partial handling rather than silent substitution.
func (s *SkillService) TransitionSkillState(ctx context.Context, auth AuthContext, req TransitionSkillStateRequest) (*SkillDefinition, *SkillValidationResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, nil, errEnv
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, nil, NewError(ErrorCodeInvalidInput, "expected_revision > 0 is required", corrID, 400, false)
	}
	if !req.TargetState.IsValid() {
		return nil, nil, NewError(ErrorCodeInvalidInput, "invalid target_state (must be one of the 7 canonical CAP-STD-010 states)", corrID, 400, false)
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(req.Reason) || containsPotentialSecretLiteral(reason) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "clean non-empty reason is required", corrID, 400, false)
	}
	existing, err := s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID))
	if err != nil || !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) {
		return nil, nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, nil, NewConcurrencyConflictError(existing.ID, corrID)
	}
	if !isAllowedSkillTransition(existing.FunctionalState, req.TargetState) {
		return nil, nil, NewError(ErrorCodeInvalidInput,
			fmt.Sprintf("invalid Skill state transition %q -> %q (CAP-STD-010 §14 / OBJ-SKILL)", existing.FunctionalState, req.TargetState),
			corrID, 400, false)
	}
	// P2-2: A previously published/immutable version cannot regress in-place from disabled back to draft;
	// callers must use CreateSkillVersion to author a new mutable draft version while keeping historical snapshots immutable.
	if existing.FunctionalState == SkillStateDisabled && req.TargetState == SkillStateDraft && existing.Version.IsImmutable {
		return nil, nil, NewImmutableAssetMutationError(existing.ID, string(existing.FunctionalState), corrID)
	}

	var valRes *SkillValidationResult
	if req.TargetState == SkillStateReviewReady || req.TargetState == SkillStateAvailable {
		valRes = s.evaluateSkillContract(ctx, auth, existing, false, corrID)
		if !valRes.Valid {
			return nil, valRes, NewError(ErrorCodeInvalidInput,
				fmt.Sprintf("cannot transition Skill %q to %q: contract validation failed (resolved_state=%s, missing_deps=%d)",
					existing.ID, req.TargetState, valRes.ResolvedState, len(valRes.MissingDependencies)),
				corrID, 400, false)
		}
	}

	supersededBy := strings.TrimSpace(req.SupersededBySkillID)
	if req.TargetState == SkillStateSuperseded {
		if validateStoreIdentifier(supersededBy, "superseded_by_skill_id") != nil || supersededBy == existing.ID {
			return nil, nil, NewError(ErrorCodeInvalidInput, "valid distinct superseded_by_skill_id is required when superseding a Skill", corrID, 400, false)
		}
		repl, rErr := s.store.Get(ctx, existing.TenantID, supersededBy)
		if rErr != nil || repl == nil || !EnvironmentVisibleToCaller(auth, repl.EnvironmentID) || !dependencyEnvCompatible(existing.EnvironmentID, repl.EnvironmentID) {
			return nil, nil, NewAssetNotFoundError(supersededBy, existing.TenantID, corrID)
		}
		if s.wouldCreateSkillSupersessionCycle(ctx, existing.TenantID, existing.ID, repl.ID) {
			return nil, nil, NewCircularSupersessionError(existing.ID, corrID)
		}
		if repl.FunctionalState == SkillStateDisabled || repl.FunctionalState == SkillStateSuperseded || repl.FunctionalState == SkillStateRetiredReference {
			return nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("superseding Skill %q in state %q cannot replace %q", repl.ID, repl.FunctionalState, existing.ID), corrID, 400, false)
		}
	}

	now := s.nowUTC()
	updated := existing.Clone()
	prevState := existing.FunctionalState
	updated.FunctionalState = req.TargetState
	if req.TargetState == SkillStateSuperseded {
		updated.SupersededBy = supersededBy
	}
	// P2-2: Freeze version immutability upon entering available, deprecated, or superseded
	// (review-ready remains non-editable via !IsMutable() while still allowing review-ready -> draft/partial edits).
	if req.TargetState == SkillStateAvailable ||
		req.TargetState == SkillStateDeprecated || req.TargetState == SkillStateSuperseded || req.TargetState == SkillStateRetiredReference {
		updated.Version.IsImmutable = true
	}
	updated.Revision = existing.Revision + 1
	updated.UpdatedAt = now
	updated.Provenance.UpdatedBy = auth.PrincipalID
	updated.Provenance.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditRecord{
		Timestamp:       now,
		Actor:           auth.PrincipalID,
		Reason:          reason,
		OldMetadata:     fmt.Sprintf("state=%s", prevState),
		NewMetadata:     fmt.Sprintf("state=%s", req.TargetState),
		Version:         updated.Version.SemVer,
		TenantID:        updated.TenantID,
		EnvironmentID:   updated.EnvironmentID,
		CorrelationID:   corrID,
		Action:          "transition-skill-state",
		SupersessionRef: supersededBy,
	})

	if err := s.store.Update(ctx, updated, req.ExpectedRevision); err != nil {
		if errors.Is(err, ErrConcurrencyConflict) {
			return nil, nil, NewConcurrencyConflictError(updated.ID, corrID)
		}
		return nil, nil, NewError(ErrorCodeInternalError, "failed to persist skill state transition", corrID, 500, true)
	}
	return updated.Clone(), valRes, nil
}

func normalizeSkillConsumerProduct(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "studio", "cmdr-studio", "cmdr studio":
		return "studio", true
	case "command":
		return "command", true
	case "investigate":
		return "investigate", true
	default:
		return "", false
	}
}

// skillConsumerReturnAuthorizer delegates Studio return routes to live StudioReturnRouteAuthorizer
// (backed by catalog, tool, tool-call, and skill stores) and delegates foreign-product routes strictly
// to the wired owner-authority-backed ReturnRouteAuthorizer, failing closed whenever absent or denied (F06).
type skillConsumerReturnAuthorizer struct {
	studioAuth  *StudioReturnRouteAuthorizer
	foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg         *contextenvelope.RouteRegistry
	auth        AuthContext
}

func (a *skillConsumerReturnAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	if a != nil && a.reg != nil {
		return a.reg
	}
	return studioRegistry
}

func (a *skillConsumerReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || a.studioAuth == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !authorizeStudioCallerScope(a.auth, req.TenantRef, req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot == "studio" {
		return a.studioAuth.AuthorizeReturnRoute(ctx, req)
	}
	// F06: Never rubber-stamp foreign Command/Investigate/Settings routes by syntax; require owner authority!
	if a.foreignAuth == nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	return a.foreignAuth.AuthorizeReturnRoute(ctx, req)
}

// ProjectSkillForConsumer builds an explicit read-only reusable reference for authorized Studio, Command,
// or Investigate consumers (CAP-STD-010 §16, §17, §25 Given 1/3) with server-verified CAP-SET-004 context
// preservation and permanent non-inheritance of Tool invoke permissions.
func (s *SkillService) ProjectSkillForConsumer(ctx context.Context, auth AuthContext, req SkillConsumerProjectionRequest) (*SkillConsumerReference, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.store == nil {
		return nil, NewError(ErrorCodeInternalError, "skill store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	// P1-1: Validate req.EnvironmentID explicitly fail-closed inside ProjectSkillForConsumer!
	reqEnv := strings.TrimSpace(req.EnvironmentID)
	if req.EnvironmentID != "" {
		if hasControlRune(req.EnvironmentID) || validateStoreIdentifier(reqEnv, "environment_id") != nil || isWildcardScopeSelector(reqEnv) || !EnvironmentVisibleToCaller(auth, reqEnv) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is not authorized for caller (cross-scope-blocked)", corrID, 403, false)
		}
	}
	consumerProd, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
	if !ok {
		return nil, NewError(ErrorCodeInvalidInput, "consumer_product must be studio, command, or investigate", corrID, 400, false)
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	if req.ConsumerObjectRef != "" && (hasControlRune(req.ConsumerObjectRef) || containsPotentialSecretLiteral(req.ConsumerObjectRef) || len(req.ConsumerObjectRef) > 128) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid consumer_object_ref", corrID, 400, false)
	}
	retOrigin := strings.TrimSpace(req.ReturnOrigin)
	if retOrigin != "" && (hasControlRune(req.ReturnOrigin) || len(retOrigin) > 256) {
		return nil, NewError(ErrorCodeInvalidInput, "unsafe or unregistered return_origin", corrID, 400, false)
	}

	var (
		skill *SkillDefinition
		err   error
	)
	if strings.TrimSpace(req.Version) != "" {
		if !isStrictPinnedSkillSemVer(strings.TrimSpace(req.Version)) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid pinned version", corrID, 400, false)
		}
		skill, err = s.store.GetByVersion(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID), strings.TrimSpace(req.Version))
	} else {
		skill, err = s.store.Get(ctx, strings.TrimSpace(req.TenantRef), strings.TrimSpace(req.SkillID))
	}
	if err != nil || !EnvironmentVisibleToCaller(auth, skill.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}
	if reqEnv != "" && skill.EnvironmentID != "" && skill.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}
	if skill.FunctionalState == SkillStateDisabled {
		return nil, NewAssetNotFoundError(req.SkillID, req.TenantRef, corrID)
	}

	val := s.evaluateSkillContract(ctx, auth, skill, req.AIEnabled, corrID)
	depStatus := "resolved"
	if len(val.MissingDependencies) > 0 || val.ResolvedState == SkillStatePartial {
		depStatus = "partial"
	} else if !val.Valid {
		depStatus = "unavailable"
	}

	envRef := skill.EnvironmentID
	if envRef == "" {
		envRef = reqEnv
	}
	if envRef == "" {
		envRef = auth.EnvironmentID
	}
	retAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).WithSkillStore(s.store)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.consumerReturnResolver != nil {
		fAuth, fReg := s.consumerReturnResolver(ctx, auth, envRef)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	consumerRetAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  retAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	ctxProj := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        consumerProd,
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: skill.TenantID,
		EnvironmentRef:       envRef,
		EnvironmentTenantRef: skill.TenantID,
		ReturnOrigin:         retOrigin,
	}, retAuth, consumerRetAuth, reg)
	if ctxProj.Error != "" {
		return nil, NewError(ErrorCodeInvalidInput, "context envelope rejected consumer projection parameters", corrID, 400, false)
	}
	if !ctxProj.ProtectedRefsVisible {
		return nil, NewPermissionDeniedError(PermStudioSkillRead, corrID)
	}

	depWarn := ""
	switch skill.FunctionalState {
	case SkillStateDeprecated:
		depWarn = "Skill is deprecated; pinned version preserved without silent upgrade"
	case SkillStateSuperseded:
		depWarn = fmt.Sprintf("Skill is superseded by %q; pinned version preserved without silent upgrade", skill.SupersededBy)
	case SkillStateRetiredReference:
		depWarn = "Skill version is retired-reference; historical reference preserved read-only without silent upgrade"
	}

	aiRequired := skill.Constraints.IsAIPowered && !skill.Constraints.HasNonAIFallback
	if !aiRequired && val != nil {
		for _, iss := range val.Issues {
			if iss.Code == "missing-non-ai-fallback" && strings.HasPrefix(iss.Message, "referenced AI-powered skill ") {
				aiRequired = true
				break
			}
		}
	}

	ref := &SkillConsumerReference{
		SkillID:                        skill.ID,
		TenantID:                       skill.TenantID,
		EnvironmentID:                  skill.EnvironmentID,
		DisplayName:                    skill.DisplayName,
		Purpose:                        skill.Purpose,
		PinnedVersion:                  skill.Version.SemVer,
		FunctionalState:                skill.FunctionalState,
		DependencyStatus:               depStatus,
		Dependencies:                   val.Dependencies,
		ToolInvokePermissionsInherited: false,
		InheritedToolInvokePermissions: []string{},
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		AIRequired:                     aiRequired,
		NonAIFallbackAvailable:         !aiRequired,
		ConsumerProduct:                consumerProd,
		ConsumerObjectRef:              strings.TrimSpace(req.ConsumerObjectRef),
		ReturnOrigin:                   ctxProj.ReturnOrigin,
		DeprecationWarning:             depWarn,
		SupersededBy:                   skill.SupersededBy,
		AutoUpgraded:                   false,
		ContextEnvelope:                &ctxProj,
		CorrelationID:                  corrID,
	}
	return ref, nil
}
