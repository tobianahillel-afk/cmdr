// Package studiocatalog implements CAP-STD-014 — Skill Discovery, Reuse and Consumer Linking
// conforming strictly to cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-014-skill-discovery-reuse-and-consumer-linking.md,
// STD-LIB-001 (cmdr-product-spec/09-cmdr-studio/library/screens/library.md),
// STD-SKL-001 (cmdr-product-spec/09-cmdr-studio/skills/screens/skill-detail.md),
// REQ-PROD-006, REQ-PROD-016, REQ-OBJ-009, and REQ-SEC-001.
//
// Core invariants:
//   - Skill visibility NEVER grants or implies Tool invocation permission (tool_invoke_permissions_inherited=false).
//   - Missing or unavailable dependencies surface explicit partial/blocked state without silent substitution.
//   - Search/filter, Shared Search degradation fallback, compatibility suggestions, and explicit consumer linking
//     operate 100% deterministically with AI off (REQ-PROD-016).
//   - Explicit consumer reuse links pin exact immutable SemVer versions with explicit confirmation;
//     silent auto-binding, Workflow/Agent auto-binding (STD-2/3), silent upgrades, and deployment (STD-4) are forbidden.
//   - Studio owns Skill metadata and Studio-side link reference semantics; consuming products (Command, Investigate)
//     retain sole ownership of their objects — Studio NEVER mutates external consumer stores.
//   - All 5 execution verbs remain permanently blocked with HTTP 400 execution-blocked (REQ-PROD-006).
package studiocatalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// -------------------------------------------------------------------------
// CAP-STD-014 §14 Canonical States & Consumer Link Statuses
// -------------------------------------------------------------------------

// SkillDiscoveryState enumerates the exact 6 canonical CAP-STD-014 §14 functional states.
type SkillDiscoveryState string

const (
	SkillDiscoveryVisible      SkillDiscoveryState = "visible"
	SkillDiscoveryCompatible   SkillDiscoveryState = "compatible"
	SkillDiscoveryIncompatible SkillDiscoveryState = "incompatible"
	SkillDiscoveryPartial      SkillDiscoveryState = "partial"
	SkillDiscoveryRestricted   SkillDiscoveryState = "restricted"
	SkillDiscoveryDeprecated   SkillDiscoveryState = "deprecated"
)

// IsValid reports whether s is one of the 6 canonical CAP-STD-014 §14 discovery states.
func (s SkillDiscoveryState) IsValid() bool {
	switch s {
	case SkillDiscoveryVisible,
		SkillDiscoveryCompatible,
		SkillDiscoveryIncompatible,
		SkillDiscoveryPartial,
		SkillDiscoveryRestricted,
		SkillDiscoveryDeprecated:
		return true
	default:
		return false
	}
}

// ConsumerSkillLinkStatus enumerates the non-destructive lifecycle of an explicit consumer reuse link.
type ConsumerSkillLinkStatus string

const (
	ConsumerSkillLinkActive  ConsumerSkillLinkStatus = "active"
	ConsumerSkillLinkRevoked ConsumerSkillLinkStatus = "revoked"
)

// IsValid reports whether st is a valid ConsumerSkillLinkStatus.
func (st ConsumerSkillLinkStatus) IsValid() bool {
	return st == ConsumerSkillLinkActive || st == ConsumerSkillLinkRevoked
}

const maxInMemoryDiscoveryAudit = 2048

// -------------------------------------------------------------------------
// CAP-STD-014 Data Contracts & Durable Consumer Link Store
// -------------------------------------------------------------------------

// SkillCompatibilitySnapshot records point-in-time compatibility & independent Tool auth evidence (§20).
type SkillCompatibilitySnapshot struct {
	DiscoveryState                 SkillDiscoveryState `json:"discovery_state"`
	OverallCompatible              bool                `json:"overall_compatible"`
	MissingDependencies            []string            `json:"missing_dependencies,omitempty"`
	AllToolDependenciesAuthorized  bool                `json:"all_tool_dependencies_authorized"`
	MissingToolPermissions         []string            `json:"missing_tool_permissions,omitempty"`
	ToolInvokePermissionsInherited bool                `json:"tool_invoke_permissions_inherited"` // Always false
	AssessedAt                     time.Time           `json:"assessed_at"`
}

func cloneDiscoveryStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// Clone returns a deep copy of SkillCompatibilitySnapshot.
func (s SkillCompatibilitySnapshot) Clone() SkillCompatibilitySnapshot {
	cp := s
	cp.ToolInvokePermissionsInherited = false
	cp.MissingDependencies = cloneDiscoveryStrings(s.MissingDependencies)
	cp.MissingToolPermissions = cloneDiscoveryStrings(s.MissingToolPermissions)
	return cp
}

// ConsumerSkillLink persists an explicit, version-pinned, non-auto-bound Skill reuse link (§10, §16, §19, §20).
// Studio owns this reference record and NEVER mutates external consumer objects.
type ConsumerSkillLink struct {
	LinkID                         string                     `json:"link_id"`
	TenantID                       string                     `json:"tenant_id"`
	EnvironmentID                  string                     `json:"environment_id,omitempty"`
	SkillID                        string                     `json:"skill_id"`
	PinnedVersion                  string                     `json:"pinned_version"`
	SkillVersionID                 string                     `json:"skill_version_id"`
	SkillStateAtLink               SkillFunctionalState       `json:"skill_state_at_link"`
	DeprecatedAtLinkTime           bool                       `json:"deprecated_at_link_time"`
	ConsumerProduct                string                     `json:"consumer_product"`
	ConsumerObjectRef              string                     `json:"consumer_object_ref"`
	ConsumerOwner                  string                     `json:"consumer_owner"`
	Status                         ConsumerSkillLinkStatus    `json:"status"`
	ExplicitConfirmation           bool                       `json:"explicit_confirmation"`             // Always true
	AutoBound                      bool                       `json:"auto_bound"`                        // Always false
	NoSilentUpgrade                bool                       `json:"no_silent_upgrade"`                 // Always true
	ToolInvokePermissionsInherited bool                       `json:"tool_invoke_permissions_inherited"` // Always false
	ExecutionAuthorized            bool                       `json:"execution_authorized"`              // Always false
	IsExecutable                   bool                       `json:"is_executable"`                     // Always false
	DeploymentDeferredSTD4         bool                       `json:"deployment_deferred_std4"`          // Always true
	ReturnOrigin                   string                     `json:"return_origin,omitempty"`
	CompatibilitySnapshot          SkillCompatibilitySnapshot `json:"compatibility_snapshot"`
	CreatedBy                      string                     `json:"created_by"`
	CreatedAt                      time.Time                  `json:"created_at"`
	RevokedBy                      string                     `json:"revoked_by,omitempty"`
	RevokedAt                      *time.Time                 `json:"revoked_at,omitempty"`
	RevocationReason               string                     `json:"revocation_reason,omitempty"`
	Reason                         string                     `json:"reason"`
	CorrelationID                  string                     `json:"correlation_id"`
	Revision                       uint64                     `json:"revision"`

	// Live read-only drift hints hydrated on List/Inspect without ever mutating PinnedVersion.
	LiveSkillState     SkillFunctionalState `json:"live_skill_state,omitempty"`
	LiveDriftNotice    string               `json:"live_drift_notice,omitempty"`
	ReplacementRefPath string               `json:"replacement_ref_path,omitempty"`
}

// Clone returns a deep copy of ConsumerSkillLink.
func (l *ConsumerSkillLink) Clone() *ConsumerSkillLink {
	if l == nil {
		return nil
	}
	cp := *l
	cp.ExplicitConfirmation = true
	cp.AutoBound = false
	cp.NoSilentUpgrade = true
	cp.ToolInvokePermissionsInherited = false
	cp.ExecutionAuthorized = false
	cp.IsExecutable = false
	cp.DeploymentDeferredSTD4 = true
	cp.CompatibilitySnapshot = l.CompatibilitySnapshot.Clone()
	if l.RevokedAt != nil {
		t := l.RevokedAt.UTC()
		cp.RevokedAt = &t
	}
	return &cp
}

// MarshalJSON enforces permanent CAP-STD-014 non-auto-binding, non-inheritance, and non-execution invariants.
func (l ConsumerSkillLink) MarshalJSON() ([]byte, error) {
	type alias ConsumerSkillLink
	safe := alias(l)
	safe.ExplicitConfirmation = true
	safe.AutoBound = false
	safe.NoSilentUpgrade = true
	safe.ToolInvokePermissionsInherited = false
	safe.ExecutionAuthorized = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	safe.CompatibilitySnapshot.ToolInvokePermissionsInherited = false
	return json.Marshal(safe)
}

// SkillLinkStore defines durable persistence for explicit CAP-STD-014 consumer reuse links.
type SkillLinkStore interface {
	Create(ctx context.Context, link *ConsumerSkillLink) error
	Get(ctx context.Context, tenantID, linkID string) (*ConsumerSkillLink, error)
	ListByTenant(ctx context.Context, tenantID string) ([]*ConsumerSkillLink, error)
	ListBySkill(ctx context.Context, tenantID, skillID string) ([]*ConsumerSkillLink, error)
	Update(ctx context.Context, link *ConsumerSkillLink, expectedRevision uint64) error
}

type skillLinkKey struct {
	tenantID string
	linkID   string
}

type activeSkillLinkTuple struct {
	tenantID          string
	envID             string
	skillID           string
	pinnedVersion     string
	consumerProduct   string
	consumerObjectRef string
}

func makeActiveSkillLinkTuple(l *ConsumerSkillLink) activeSkillLinkTuple {
	return activeSkillLinkTuple{
		tenantID:          strings.TrimSpace(l.TenantID),
		envID:             strings.TrimSpace(l.EnvironmentID),
		skillID:           strings.TrimSpace(l.SkillID),
		pinnedVersion:     strings.TrimSpace(l.PinnedVersion),
		consumerProduct:   strings.ToLower(strings.TrimSpace(l.ConsumerProduct)),
		consumerObjectRef: strings.TrimSpace(l.ConsumerObjectRef),
	}
}

func validateConsumerObjectRef(raw string) error {
	tr := strings.TrimSpace(raw)
	if tr == "" || raw != tr || len(tr) > 128 {
		return ErrInvalidIdentifier
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(raw) || isWildcardScopeSelector(tr) || strings.Contains(tr, "..") {
		return ErrInvalidIdentifier
	}
	for _, r := range tr {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' || r == ':' || r == '/' || r == '@') {
			return ErrInvalidIdentifier
		}
	}
	return nil
}

func validateSkillLinkRecord(l *ConsumerSkillLink) error {
	if l == nil {
		return ErrInvalidInput
	}
	if err := validateStoreIdentifier(l.TenantID, "tenant_id"); err != nil || isWildcardScopeSelector(l.TenantID) {
		return ErrInvalidIdentifier
	}
	if err := validateStoreIdentifier(l.LinkID, "link_id"); err != nil || isWildcardScopeSelector(l.LinkID) {
		return ErrInvalidIdentifier
	}
	if err := validateStoreIdentifier(l.SkillID, "skill_id"); err != nil || isWildcardScopeSelector(l.SkillID) {
		return ErrInvalidIdentifier
	}
	if l.EnvironmentID != "" {
		if err := validateStoreIdentifier(l.EnvironmentID, "environment_id"); err != nil || isWildcardScopeSelector(l.EnvironmentID) {
			return ErrInvalidIdentifier
		}
	}
	if !isStrictPinnedSkillSemVer(l.PinnedVersion) {
		return ErrInvalidInput
	}
	if _, ok := normalizeSkillConsumerProduct(l.ConsumerProduct); !ok {
		return ErrInvalidInput
	}
	if err := validateConsumerObjectRef(l.ConsumerObjectRef); err != nil {
		return err
	}
	if !l.Status.IsValid() || l.Revision == 0 {
		return ErrInvalidInput
	}
	if !l.ExplicitConfirmation || l.AutoBound || !l.NoSilentUpgrade ||
		l.ToolInvokePermissionsInherited || l.ExecutionAuthorized || l.IsExecutable || !l.DeploymentDeferredSTD4 {
		return ErrInvalidInput
	}
	if hasControlRune(l.Reason) || containsPotentialSecretLiteral(l.Reason) ||
		hasControlRune(l.RevocationReason) || containsPotentialSecretLiteral(l.RevocationReason) ||
		hasControlRune(l.ReturnOrigin) || containsPotentialSecretLiteral(l.ReturnOrigin) {
		return ErrRestrictedInput
	}
	return nil
}

// InMemorySkillLinkStore is a thread-safe in-memory SkillLinkStore.
type InMemorySkillLinkStore struct {
	mu     sync.RWMutex
	links  map[skillLinkKey]*ConsumerSkillLink
	active map[activeSkillLinkTuple]string
}

// NewInMemorySkillLinkStore constructs an empty InMemorySkillLinkStore.
func NewInMemorySkillLinkStore() *InMemorySkillLinkStore {
	return &InMemorySkillLinkStore{
		links:  make(map[skillLinkKey]*ConsumerSkillLink),
		active: make(map[activeSkillLinkTuple]string),
	}
}

func (s *InMemorySkillLinkStore) Create(ctx context.Context, link *ConsumerSkillLink) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillLinkRecord(link); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := skillLinkKey{tenantID: link.TenantID, linkID: link.LinkID}
	if _, exists := s.links[k]; exists {
		return ErrAssetAlreadyExists
	}
	if link.Status == ConsumerSkillLinkActive {
		tup := makeActiveSkillLinkTuple(link)
		if _, dup := s.active[tup]; dup {
			return ErrAssetAlreadyExists
		}
		s.active[tup] = link.LinkID
	}
	cp := link.Clone()
	cp.LiveSkillState = ""
	cp.LiveDriftNotice = ""
	cp.ReplacementRefPath = ""
	s.links[k] = cp
	return nil
}

func (s *InMemorySkillLinkStore) Get(ctx context.Context, tenantID, linkID string) (*ConsumerSkillLink, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	l, ok := s.links[skillLinkKey{tenantID: tenantID, linkID: linkID}]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return l.Clone(), nil
}

func (s *InMemorySkillLinkStore) ListByTenant(ctx context.Context, tenantID string) ([]*ConsumerSkillLink, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*ConsumerSkillLink
	for _, l := range s.links {
		if l.TenantID == tenantID {
			out = append(out, l.Clone())
		}
	}
	sortConsumerSkillLinks(out)
	return out, nil
}

func (s *InMemorySkillLinkStore) ListBySkill(ctx context.Context, tenantID, skillID string) ([]*ConsumerSkillLink, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*ConsumerSkillLink
	for _, l := range s.links {
		if l.TenantID == tenantID && l.SkillID == skillID {
			out = append(out, l.Clone())
		}
	}
	sortConsumerSkillLinks(out)
	return out, nil
}

func (s *InMemorySkillLinkStore) Update(ctx context.Context, link *ConsumerSkillLink, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSkillLinkRecord(link); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := skillLinkKey{tenantID: link.TenantID, linkID: link.LinkID}
	existing, ok := s.links[k]
	if !ok {
		return ErrAssetNotFound
	}
	if existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	// Preserve immutable identity & pinned version fields.
	if existing.SkillID != link.SkillID || existing.PinnedVersion != link.PinnedVersion ||
		existing.ConsumerProduct != link.ConsumerProduct || existing.ConsumerObjectRef != link.ConsumerObjectRef ||
		existing.EnvironmentID != link.EnvironmentID {
		return ErrImmutableAssetMutation
	}
	oldTup := makeActiveSkillLinkTuple(existing)
	if existing.Status == ConsumerSkillLinkActive && link.Status == ConsumerSkillLinkRevoked {
		delete(s.active, oldTup)
	} else if existing.Status == ConsumerSkillLinkRevoked && link.Status == ConsumerSkillLinkActive {
		// Revoked links remain permanently non-destructively revoked; create a new explicit link instead.
		return ErrImmutableAssetMutation
	}
	cp := link.Clone()
	cp.LiveSkillState = ""
	cp.LiveDriftNotice = ""
	cp.ReplacementRefPath = ""
	s.links[k] = cp
	return nil
}

func sortConsumerSkillLinks(list []*ConsumerSkillLink) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].TenantID != list[j].TenantID {
			return list[i].TenantID < list[j].TenantID
		}
		if list[i].SkillID != list[j].SkillID {
			return list[i].SkillID < list[j].SkillID
		}
		if list[i].PinnedVersion != list[j].PinnedVersion {
			return list[i].PinnedVersion < list[j].PinnedVersion
		}
		return list[i].LinkID < list[j].LinkID
	})
}

type skillLinkFileSnapshot struct {
	SchemaVersion int                  `json:"schema_version"`
	Links         []*ConsumerSkillLink `json:"links"`
}

// FileSkillLinkStore provides multi-instance durable atomic JSON persistence for CAP-STD-014
// explicit consumer reuse links (0o600 permissions, 16 MiB cap, cross-instance file locking).
type FileSkillLinkStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemorySkillLinkStore
	loaded           bool
	lastDigest       [32]byte
}

// NewFileSkillLinkStore opens or initializes a durable FileSkillLinkStore at path.
func NewFileSkillLinkStore(path string) (*FileSkillLinkStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	s := &FileSkillLinkStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemorySkillLinkStore(),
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

func (s *FileSkillLinkStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileSkillLinkStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.mem = NewInMemorySkillLinkStore()
		s.loaded = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty skill link snapshot", ErrStudioCorruptSnapshot)
	}
	sum := sha256.Sum256(data)
	if s.loaded && sum == s.lastDigest {
		return nil
	}
	var snap skillLinkFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported skill link schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemorySkillLinkStore()
	for _, l := range snap.Links {
		if err := nextMem.Create(context.Background(), l); err != nil {
			return fmt.Errorf("%w: invalid or duplicate skill link entry: %v", ErrStudioCorruptSnapshot, err)
		}
	}
	s.mem = nextMem
	s.loaded = true
	s.lastDigest = sum
	return nil
}

func (s *FileSkillLinkStore) cloneMemLocked() *InMemorySkillLinkStore {
	cp := NewInMemorySkillLinkStore()
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for k, l := range s.mem.links {
		cp.links[k] = l.Clone()
	}
	for k, id := range s.mem.active {
		cp.active[k] = id
	}
	return cp
}

func (s *FileSkillLinkStore) persistCandidateLocked(cand *InMemorySkillLinkStore) error {
	cand.mu.RLock()
	list := make([]*ConsumerSkillLink, 0, len(cand.links))
	for _, l := range cand.links {
		list = append(list, l.Clone())
	}
	cand.mu.RUnlock()
	sortConsumerSkillLinks(list)
	snap := skillLinkFileSnapshot{SchemaVersion: 1, Links: list}
	payload, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.lastDigest = sha256.Sum256(payload)
	s.loaded = true
	return nil
}

func (s *FileSkillLinkStore) Create(ctx context.Context, link *ConsumerSkillLink) error {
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
	if err := cand.Create(ctx, link); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileSkillLinkStore) Get(ctx context.Context, tenantID, linkID string) (*ConsumerSkillLink, error) {
	if s == nil {
		return nil, ErrAssetNotFound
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
	return s.mem.Get(ctx, tenantID, linkID)
}

func (s *FileSkillLinkStore) ListByTenant(ctx context.Context, tenantID string) ([]*ConsumerSkillLink, error) {
	if s == nil {
		return nil, nil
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
	return s.mem.ListByTenant(ctx, tenantID)
}

func (s *FileSkillLinkStore) ListBySkill(ctx context.Context, tenantID, skillID string) ([]*ConsumerSkillLink, error) {
	if s == nil {
		return nil, nil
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
	return s.mem.ListBySkill(ctx, tenantID, skillID)
}

func (s *FileSkillLinkStore) Update(ctx context.Context, link *ConsumerSkillLink, expectedRevision uint64) error {
	if s == nil {
		return ErrAssetNotFound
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
	if err := cand.Update(ctx, link, expectedRevision); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

// -------------------------------------------------------------------------
// CAP-STD-014 Request & Response Types
// -------------------------------------------------------------------------

// SkillDiscoveryDependencyPreview surfaces a Skill's dependency status alongside independent
// Tool invocation authorization status (CAP-STD-014 §3, §14, §21, §25 Given 1 & Given 2).
type SkillDiscoveryDependencyPreview struct {
	Kind                   string   `json:"kind"` // "tool" | "skill"
	RefID                  string   `json:"ref_id"`
	PinnedVersion          string   `json:"pinned_version"`
	Required               bool     `json:"required"`
	Transitive             bool     `json:"transitive"`
	Depth                  int      `json:"depth"`
	Status                 string   `json:"status"` // "resolved" | "missing" | "unavailable" | "deprecated" | "superseded" | "cycle-detected" | "incompatible-version"
	LifecycleState         string   `json:"lifecycle_state,omitempty"`
	ToolAuthStatus         string   `json:"tool_auth_status"` // "eligible" | "permission-absent" | "governance-required" | "unavailable" | "missing" | "unknown" | "not-applicable"
	MissingToolPermissions []string `json:"missing_tool_permissions,omitempty"`
	ToolInvokeInherited    bool     `json:"tool_invoke_inherited"` // Always false
	Substituted            bool     `json:"substituted"`           // Always false
	Reason                 string   `json:"reason"`
}

// SkillCompatibilitySuggestion provides deterministic AI-off compatibility guidance (§13, §25 Given 3).
type SkillCompatibilitySuggestion struct {
	Code        string `json:"code"`
	Category    string `json:"category"` // "consumer-alignment" | "tool-permission" | "dependency-gap" | "deprecation-review" | "ai-off-fallback"
	Summary     string `json:"summary"`
	ActionHint  string `json:"action_hint"`
	AIRequired  bool   `json:"ai_required"`  // Always false
	AutoApplied bool   `json:"auto_applied"` // Always false
}

// SkillDiscoveryMetrics reports the 5 canonical CAP-STD-014 §23 metrics.
type SkillDiscoveryMetrics struct {
	DiscoveryResultCount        int `json:"discovery_result_count"`
	CompatibilityFailureCount   int `json:"compatibility_failure_count"`
	ExplicitReuseLinkCount      int `json:"explicit_reuse_link_count"`
	DeprecatedReuseCount        int `json:"deprecated_reuse_count"`
	SilentBindingViolationCount int `json:"silent_binding_violation_count"`
}

// SkillDiscoveryAuditRecord captures sanitized CAP-STD-014 §20 provenance and audit history.
type SkillDiscoveryAuditRecord struct {
	EventID           string              `json:"event_id"`
	Action            string              `json:"action"` // discover-skills, inspect-skill-reuse, assess-consumer-compatibility, create-consumer-link, revoke-consumer-link, blocked-silent-binding
	TenantID          string              `json:"tenant_id"`
	EnvironmentID     string              `json:"environment_id,omitempty"`
	ActorPrincipalID  string              `json:"actor_principal_id"`
	SkillID           string              `json:"skill_id,omitempty"`
	PinnedVersion     string              `json:"pinned_version,omitempty"`
	ConsumerProduct   string              `json:"consumer_product,omitempty"`
	ConsumerObjectRef string              `json:"consumer_object_ref,omitempty"`
	LinkID            string              `json:"link_id,omitempty"`
	DiscoveryState    SkillDiscoveryState `json:"discovery_state,omitempty"`
	ReturnOrigin      string              `json:"return_origin,omitempty"`
	Reason            string              `json:"reason,omitempty"`
	CorrelationID     string              `json:"correlation_id"`
	Timestamp         time.Time           `json:"timestamp"`
}

// DiscoverSkillsRequest carries Class 0 permission-aware Skill search and filter parameters (§8, §11, §12).
type DiscoverSkillsRequest struct {
	TenantRef            string                 `json:"tenant_ref"`
	EnvironmentID        string                 `json:"environment_id,omitempty"`
	Query                string                 `json:"query,omitempty"`
	OwnerID              string                 `json:"owner_id,omitempty"`
	States               []SkillFunctionalState `json:"states,omitempty"`
	DiscoveryStates      []SkillDiscoveryState  `json:"discovery_states,omitempty"`
	PinnedVersion        string                 `json:"pinned_version,omitempty"`
	RiskLevels           []RiskClassification   `json:"risk_levels,omitempty"`
	Availability         string                 `json:"availability,omitempty"` // "available" | "partial" | "unavailable" | "deprecated" | "restricted"
	ConsumerProduct      string                 `json:"consumer_product,omitempty"`
	HasNonAIFallbackOnly bool                   `json:"has_non_ai_fallback_only,omitempty"`
	IncludeDeprecated    bool                   `json:"include_deprecated,omitempty"`
	ReturnOrigin         string                 `json:"return_origin,omitempty"`
	AIEnabled            bool                   `json:"ai_enabled,omitempty"`
	CorrelationID        string                 `json:"correlation_id,omitempty"`
	SkipAudit            bool                   `json:"-"`
}

// SkillDiscoveryItem is one authorized (or restricted-masked) Skill discovery result row (§14, §15, §16).
type SkillDiscoveryItem struct {
	SkillID                        string                            `json:"skill_id"`
	DisplayName                    string                            `json:"display_name"`
	Purpose                        string                            `json:"purpose,omitempty"`
	Owner                          Owner                             `json:"owner"`
	TenantID                       string                            `json:"tenant_id"`
	EnvironmentID                  string                            `json:"environment_id,omitempty"`
	PinnedVersion                  string                            `json:"pinned_version"`
	LifecycleState                 SkillFunctionalState              `json:"lifecycle_state"`
	DiscoveryState                 SkillDiscoveryState               `json:"discovery_state"`
	RiskClassification             RiskClassification                `json:"risk_classification"`
	AvailabilityStatus             string                            `json:"availability_status"`
	IntendedConsumers              []string                          `json:"intended_consumers,omitempty"`
	IsAIPowered                    bool                              `json:"is_ai_powered"`
	HasNonAIFallback               bool                              `json:"has_non_ai_fallback"`
	DependencyCount                int                               `json:"dependency_count"`
	MissingDependencyCount         int                               `json:"missing_dependency_count"`
	MissingDependencies            []string                          `json:"missing_dependencies,omitempty"`
	DependencyPreviews             []SkillDiscoveryDependencyPreview `json:"dependency_previews,omitempty"`
	AllToolDepsAuthorized          bool                              `json:"all_tool_deps_authorized"`
	MissingToolPermissions         []string                          `json:"missing_tool_permissions,omitempty"`
	VisibilityDistinctFromToolAuth bool                              `json:"visibility_distinct_from_tool_auth"` // Always true
	ToolInvokePermissionsInherited bool                              `json:"tool_invoke_permissions_inherited"`  // Always false
	RestrictedFieldsMasked         bool                              `json:"restricted_fields_masked"`
	ActiveConsumerLinkCount        int                               `json:"active_consumer_link_count"`
	DeprecationWarning             string                            `json:"deprecation_warning,omitempty"`
	ReplacementInspectPath         string                            `json:"replacement_inspect_path,omitempty"`
	InspectPath                    string                            `json:"inspect_path"`
	LinkAllowed                    bool                              `json:"link_allowed"`
}

// DiscoverSkillsResult is the Class 0 CAP-STD-014 discovery response (§16, §22, §23).
type DiscoverSkillsResult struct {
	TenantID                       string                  `json:"tenant_id"`
	EnvironmentID                  string                  `json:"environment_id,omitempty"`
	Items                          []SkillDiscoveryItem    `json:"items"`
	TotalVisible                   int                     `json:"total_visible"`
	UIState                        string                  `json:"ui_state"` // "ready" | "empty" | "partial" | "stale"
	SharedSearchUsed               bool                    `json:"shared_search_used"`
	SharedSearchDegraded           bool                    `json:"shared_search_degraded"`
	PartialReason                  string                  `json:"partial_reason,omitempty"`
	ReturnOrigin                   string                  `json:"return_origin,omitempty"`
	ContextEnvelope                *contextenvelope.Result `json:"context_envelope,omitempty"`
	Metrics                        SkillDiscoveryMetrics   `json:"metrics"`
	DeterministicEvaluated         bool                    `json:"deterministic_evaluated"`           // Always true
	AIRequired                     bool                    `json:"ai_required"`                       // Always false
	ToolInvokePermissionsInherited bool                    `json:"tool_invoke_permissions_inherited"` // Always false
	IsExecutable                   bool                    `json:"is_executable"`                     // Always false
	DeploymentDeferredSTD4         bool                    `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                  `json:"correlation_id"`
	AssessedAt                     time.Time               `json:"assessed_at"`
}

// MarshalJSON enforces permanent CAP-STD-014 discovery boundary invariants.
func (r DiscoverSkillsResult) MarshalJSON() ([]byte, error) {
	type alias DiscoverSkillsResult
	safe := alias(r)
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	if safe.Items == nil {
		safe.Items = []SkillDiscoveryItem{}
	}
	for i := range safe.Items {
		safe.Items[i].VisibilityDistinctFromToolAuth = true
		safe.Items[i].ToolInvokePermissionsInherited = false
	}
	return json.Marshal(safe)
}

// InspectSkillReuseRequest requests Class 0/1 reuse inspection for one exact Skill version.
type InspectSkillReuseRequest struct {
	TenantRef         string `json:"tenant_ref"`
	EnvironmentID     string `json:"environment_id,omitempty"`
	SkillID           string `json:"skill_id"`
	Version           string `json:"version,omitempty"`
	ConsumerProduct   string `json:"consumer_product,omitempty"`
	ConsumerObjectRef string `json:"consumer_object_ref,omitempty"`
	ReturnOrigin      string `json:"return_origin,omitempty"`
	AIEnabled         bool   `json:"ai_enabled,omitempty"`
	CorrelationID     string `json:"correlation_id,omitempty"`
	SkipAudit         bool   `json:"-"`
}

// AssessSkillConsumerCompatibilityRequest requests Class 1 deterministic compatibility evaluation (§12, §13).
type AssessSkillConsumerCompatibilityRequest struct {
	TenantRef             string `json:"tenant_ref"`
	EnvironmentID         string `json:"environment_id,omitempty"`
	SkillID               string `json:"skill_id"`
	Version               string `json:"version,omitempty"`
	ConsumerProduct       string `json:"consumer_product"`
	ConsumerObjectRef     string `json:"consumer_object_ref,omitempty"`
	AcknowledgeDeprecated bool   `json:"acknowledge_deprecated,omitempty"`
	AIEnabled             bool   `json:"ai_enabled,omitempty"`
	CorrelationID         string `json:"correlation_id,omitempty"`
	SkipAudit             bool   `json:"-"`
}

// SkillConsumerCompatibilityResult returns deterministic consumer compatibility, Tool auth separation, and AI-off suggestions.
type SkillConsumerCompatibilityResult struct {
	SkillID                        string                            `json:"skill_id"`
	PinnedVersion                  string                            `json:"pinned_version"`
	TenantID                       string                            `json:"tenant_id"`
	EnvironmentID                  string                            `json:"environment_id,omitempty"`
	LifecycleState                 SkillFunctionalState              `json:"lifecycle_state"`
	DiscoveryState                 SkillDiscoveryState               `json:"discovery_state"`
	CompatibleForLinking           bool                              `json:"compatible_for_linking"`
	SkillVisible                   bool                              `json:"skill_visible"`
	RestrictedFieldsMasked         bool                              `json:"restricted_fields_masked"`
	ConsumerProduct                string                            `json:"consumer_product"`
	ConsumerObjectRef              string                            `json:"consumer_object_ref,omitempty"`
	ConsumerOwner                  string                            `json:"consumer_owner"`
	BlockingReasons                []string                          `json:"blocking_reasons,omitempty"`
	Warnings                       []string                          `json:"warnings,omitempty"`
	MissingDependencies            []string                          `json:"missing_dependencies,omitempty"`
	DependencyPreviews             []SkillDiscoveryDependencyPreview `json:"dependency_previews,omitempty"`
	AllToolDependenciesAuthorized  bool                              `json:"all_tool_dependencies_authorized"`
	MissingToolPermissions         []string                          `json:"missing_tool_permissions,omitempty"`
	Suggestions                    []SkillCompatibilitySuggestion    `json:"suggestions,omitempty"`
	ReplacementRef                 *SkillVersionReplacementRef       `json:"replacement_ref,omitempty"`
	VisibilityDistinctFromToolAuth bool                              `json:"visibility_distinct_from_tool_auth"` // Always true
	ToolInvokePermissionsInherited bool                              `json:"tool_invoke_permissions_inherited"`  // Always false
	SilentUpgradeBlocked           bool                              `json:"silent_upgrade_blocked"`             // Always true
	NoAutoBinding                  bool                              `json:"no_auto_binding"`                    // Always true
	DeterministicEvaluated         bool                              `json:"deterministic_evaluated"`            // Always true
	AIRequired                     bool                              `json:"ai_required"`                        // Always false
	IsExecutable                   bool                              `json:"is_executable"`                      // Always false
	DeploymentDeferredSTD4         bool                              `json:"deployment_deferred_std4"`           // Always true
	CorrelationID                  string                            `json:"correlation_id"`
	AssessedAt                     time.Time                         `json:"assessed_at"`
}

// MarshalJSON enforces permanent CAP-STD-014 compatibility invariants.
func (r SkillConsumerCompatibilityResult) MarshalJSON() ([]byte, error) {
	type alias SkillConsumerCompatibilityResult
	safe := alias(r)
	safe.VisibilityDistinctFromToolAuth = true
	safe.ToolInvokePermissionsInherited = false
	safe.SilentUpgradeBlocked = true
	safe.NoAutoBinding = true
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	for i := range safe.Suggestions {
		safe.Suggestions[i].AIRequired = false
		safe.Suggestions[i].AutoApplied = false
	}
	return json.Marshal(safe)
}

// SkillReuseInspectionResult is the comprehensive Class 0/1 reuse inspection output for STD-SKL-001 (§14, §15, §25).
type SkillReuseInspectionResult struct {
	SkillID                        string                            `json:"skill_id"`
	DisplayName                    string                            `json:"display_name"`
	TenantID                       string                            `json:"tenant_id"`
	EnvironmentID                  string                            `json:"environment_id,omitempty"`
	PinnedVersion                  string                            `json:"pinned_version"`
	LifecycleState                 SkillFunctionalState              `json:"lifecycle_state"`
	DiscoveryState                 SkillDiscoveryState               `json:"discovery_state"`
	UIState                        string                            `json:"ui_state"` // "ready" | "partial" | "stale" | "restricted"
	SkillVisible                   bool                              `json:"skill_visible"`
	RestrictedFieldsMasked         bool                              `json:"restricted_fields_masked"`
	Owner                          Owner                             `json:"owner"`
	RiskClassification             RiskClassification                `json:"risk_classification"`
	AvailabilityStatus             string                            `json:"availability_status"`
	IntendedConsumers              []string                          `json:"intended_consumers,omitempty"`
	DependencyPreviews             []SkillDiscoveryDependencyPreview `json:"dependency_previews,omitempty"`
	MissingDependencies            []string                          `json:"missing_dependencies,omitempty"`
	AllToolDependenciesAuthorized  bool                              `json:"all_tool_dependencies_authorized"`
	MissingToolPermissions         []string                          `json:"missing_tool_permissions,omitempty"`
	Compatibility                  *SkillConsumerCompatibilityResult `json:"compatibility,omitempty"`
	Suggestions                    []SkillCompatibilitySuggestion    `json:"suggestions,omitempty"`
	ActiveLinks                    []*ConsumerSkillLink              `json:"active_links"`
	PermissionFilteredLinksCount   int                               `json:"permission_filtered_links_count,omitempty"`
	ReplacementRef                 *SkillVersionReplacementRef       `json:"replacement_ref,omitempty"`
	ReturnOrigin                   string                            `json:"return_origin,omitempty"`
	ContextEnvelope                *contextenvelope.Result           `json:"context_envelope,omitempty"`
	Metrics                        SkillDiscoveryMetrics             `json:"metrics"`
	VisibilityDistinctFromToolAuth bool                              `json:"visibility_distinct_from_tool_auth"` // Always true
	ToolInvokePermissionsInherited bool                              `json:"tool_invoke_permissions_inherited"`  // Always false
	AutoBound                      bool                              `json:"auto_bound"`                         // Always false
	NoSilentUpgrade                bool                              `json:"no_silent_upgrade"`                  // Always true
	DeterministicEvaluated         bool                              `json:"deterministic_evaluated"`            // Always true
	AIRequired                     bool                              `json:"ai_required"`                        // Always false
	IsExecutable                   bool                              `json:"is_executable"`                      // Always false
	DeploymentDeferredSTD4         bool                              `json:"deployment_deferred_std4"`           // Always true
	CorrelationID                  string                            `json:"correlation_id"`
	InspectedAt                    time.Time                         `json:"inspected_at"`
}

// MarshalJSON enforces permanent CAP-STD-014 reuse inspection invariants.
func (r SkillReuseInspectionResult) MarshalJSON() ([]byte, error) {
	type alias SkillReuseInspectionResult
	safe := alias(r)
	safe.VisibilityDistinctFromToolAuth = true
	safe.ToolInvokePermissionsInherited = false
	safe.AutoBound = false
	safe.NoSilentUpgrade = true
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	if safe.ActiveLinks == nil {
		safe.ActiveLinks = []*ConsumerSkillLink{}
	}
	return json.Marshal(safe)
}

// CreateConsumerSkillLinkRequest creates an explicit, version-pinned consumer reuse link (Class 2).
type CreateConsumerSkillLinkRequest struct {
	TenantRef             string `json:"tenant_ref"`
	EnvironmentID         string `json:"environment_id,omitempty"`
	SkillID               string `json:"skill_id"`
	PinnedVersion         string `json:"pinned_version"`
	ConsumerProduct       string `json:"consumer_product"`
	ConsumerObjectRef     string `json:"consumer_object_ref"`
	ExplicitConfirmation  bool   `json:"explicit_confirmation"`
	AcknowledgeDeprecated bool   `json:"acknowledge_deprecated,omitempty"`
	ReturnOrigin          string `json:"return_origin,omitempty"`
	Reason                string `json:"reason"`
	CorrelationID         string `json:"correlation_id,omitempty"`

	// Explicit anti-bypass traps (CAP-STD-014 §4, §10, §23, §24, §26): rejected fail-closed if set.
	AutoBind         bool   `json:"auto_bind,omitempty"`
	AutoBindWorkflow bool   `json:"auto_bind_workflow,omitempty"`
	AutoBindAgent    bool   `json:"auto_bind_agent,omitempty"`
	DeployOnLink     bool   `json:"deploy_on_link,omitempty"`
	RawSecret        string `json:"raw_secret,omitempty"`
}

// CreateConsumerSkillLinkResult is the Class 2 response confirming explicit version-pinned linking.
type CreateConsumerSkillLinkResult struct {
	Link                           *ConsumerSkillLink                `json:"link"`
	Compatibility                  *SkillConsumerCompatibilityResult `json:"compatibility"`
	ContextEnvelope                *contextenvelope.Result           `json:"context_envelope,omitempty"`
	AutoBound                      bool                              `json:"auto_bound"`                        // Always false
	NoSilentUpgrade                bool                              `json:"no_silent_upgrade"`                 // Always true
	ToolInvokePermissionsInherited bool                              `json:"tool_invoke_permissions_inherited"` // Always false
	ExecutionAuthorized            bool                              `json:"execution_authorized"`              // Always false
	IsExecutable                   bool                              `json:"is_executable"`                     // Always false
	DeploymentDeferredSTD4         bool                              `json:"deployment_deferred_std4"`          // Always true
	CorrelationID                  string                            `json:"correlation_id"`
	CreatedAt                      time.Time                         `json:"created_at"`
}

// MarshalJSON enforces permanent CAP-STD-014 link creation invariants.
func (r CreateConsumerSkillLinkResult) MarshalJSON() ([]byte, error) {
	type alias CreateConsumerSkillLinkResult
	safe := alias(r)
	safe.AutoBound = false
	safe.NoSilentUpgrade = true
	safe.ToolInvokePermissionsInherited = false
	safe.ExecutionAuthorized = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	return json.Marshal(safe)
}

// ListConsumerSkillLinksRequest queries visible consumer reuse links with optional filters (Class 0).
type ListConsumerSkillLinksRequest struct {
	TenantRef         string `json:"tenant_ref"`
	EnvironmentID     string `json:"environment_id,omitempty"`
	SkillID           string `json:"skill_id,omitempty"`
	PinnedVersion     string `json:"pinned_version,omitempty"`
	ConsumerProduct   string `json:"consumer_product,omitempty"`
	ConsumerObjectRef string `json:"consumer_object_ref,omitempty"`
	IncludeRevoked    bool   `json:"include_revoked,omitempty"`
	CorrelationID     string `json:"correlation_id,omitempty"`
}

// ListConsumerSkillLinksResult lists visible links annotated with live drift hints + opaque hidden count.
type ListConsumerSkillLinksResult struct {
	TenantID                       string               `json:"tenant_id"`
	EnvironmentID                  string               `json:"environment_id,omitempty"`
	Links                          []*ConsumerSkillLink `json:"links"`
	PermissionFilteredCount        int                  `json:"permission_filtered_count,omitempty"`
	NoSilentUpgrade                bool                 `json:"no_silent_upgrade"`                 // Always true
	ToolInvokePermissionsInherited bool                 `json:"tool_invoke_permissions_inherited"` // Always false
	IsExecutable                   bool                 `json:"is_executable"`                     // Always false
	CorrelationID                  string               `json:"correlation_id"`
}

// MarshalJSON enforces permanent CAP-STD-014 list invariants.
func (r ListConsumerSkillLinksResult) MarshalJSON() ([]byte, error) {
	type alias ListConsumerSkillLinksResult
	safe := alias(r)
	safe.NoSilentUpgrade = true
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	if safe.Links == nil {
		safe.Links = []*ConsumerSkillLink{}
	}
	return json.Marshal(safe)
}

// RevokeConsumerSkillLinkRequest non-destructively revokes an active explicit consumer reuse link (Class 2).
type RevokeConsumerSkillLinkRequest struct {
	TenantRef        string `json:"tenant_ref"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	LinkID           string `json:"link_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Reason           string `json:"reason"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

// -------------------------------------------------------------------------
// CAP-STD-014 SkillDiscoveryService
// -------------------------------------------------------------------------

type discoveryMetricKey struct {
	tenantID string
	envID    string
}

// SkillDiscoveryService implements CAP-STD-014 (Skill Discovery, Reuse and Consumer Linking).
type SkillDiscoveryService struct {
	skillStore             SkillStore
	linkStore              SkillLinkStore
	toolStore              ToolStore
	catalogStore           Store
	toolCallStore          ToolCallStore
	eligibilitySvc         *EligibilityService
	compositionSvc         *SkillCompositionService
	versionSvc             *SkillVersionService
	boundaries             *DependencyBoundaryService
	sharedSearch           SharedSearchPort
	consumerReturnResolver SkillReturnAuthorizerResolver
	now                    func() time.Time

	mu           sync.RWMutex
	seq          uint64
	audits       []SkillDiscoveryAuditRecord
	tenantMetric map[discoveryMetricKey]*SkillDiscoveryMetrics
}

// NewSkillDiscoveryService constructs a fail-closed CAP-STD-014 SkillDiscoveryService.
func NewSkillDiscoveryService(skillStore SkillStore, linkStore SkillLinkStore, toolStore ToolStore) *SkillDiscoveryService {
	if linkStore == nil {
		linkStore = NewInMemorySkillLinkStore()
	}
	return &SkillDiscoveryService{
		skillStore:   skillStore,
		linkStore:    linkStore,
		toolStore:    toolStore,
		now:          func() time.Time { return time.Now().UTC() },
		tenantMetric: make(map[discoveryMetricKey]*SkillDiscoveryMetrics),
	}
}

// WithEligibilityService attaches live EligibilityService for independent Tool authorization checks (Given 1).
func (s *SkillDiscoveryService) WithEligibilityService(elig *EligibilityService) *SkillDiscoveryService {
	if s != nil {
		s.eligibilitySvc = elig
	}
	return s
}

// WithSkillCompositionService attaches SkillCompositionService for shared dependency graph visibility.
func (s *SkillDiscoveryService) WithSkillCompositionService(comp *SkillCompositionService) *SkillDiscoveryService {
	if s != nil {
		s.compositionSvc = comp
	}
	return s
}

// WithSkillVersionService attaches SkillVersionService for replacement pointers without silent upgrade.
func (s *SkillDiscoveryService) WithSkillVersionService(ver *SkillVersionService) *SkillDiscoveryService {
	if s != nil {
		s.versionSvc = ver
	}
	return s
}

// WithDependencyBoundaryService attaches Platform Settings DependencyBoundaryService for freshness checks.
func (s *SkillDiscoveryService) WithDependencyBoundaryService(dep *DependencyBoundaryService) *SkillDiscoveryService {
	if s != nil {
		s.boundaries = dep
	}
	return s
}

// WithSharedSearch attaches an optional Shared Search port (CAP-STD-014 §4, §9, §18, §22).
// If absent or failing at runtime, discovery degrades deterministically to local filtering with partial state.
func (s *SkillDiscoveryService) WithSharedSearch(port SharedSearchPort) *SkillDiscoveryService {
	if s != nil {
		s.sharedSearch = port
	}
	return s
}

// WithCatalogStore attaches the Studio Library Catalog store for return-route verification & risk lookup.
func (s *SkillDiscoveryService) WithCatalogStore(cat Store) *SkillDiscoveryService {
	if s != nil {
		s.catalogStore = cat
	}
	return s
}

// WithToolCallStore attaches ToolCallStore for Studio return-route verification.
func (s *SkillDiscoveryService) WithToolCallStore(calls ToolCallStore) *SkillDiscoveryService {
	if s != nil {
		s.toolCallStore = calls
	}
	return s
}

// WithConsumerReturnAuthorizerResolver binds live cross-product return-route verification (CAP-SET-004).
func (s *SkillDiscoveryService) WithConsumerReturnAuthorizerResolver(fn SkillReturnAuthorizerResolver) *SkillDiscoveryService {
	if s != nil {
		s.consumerReturnResolver = fn
	}
	return s
}

// WithClock overrides the clock for deterministic testing.
func (s *SkillDiscoveryService) WithClock(fn func() time.Time) *SkillDiscoveryService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

func (s *SkillDiscoveryService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *SkillDiscoveryService) nextID(prefix string) string {
	return generateUniqueStudioID(prefix, &s.seq)
}

func (s *SkillDiscoveryService) metricBucketLocked(tenantID, envID string) *SkillDiscoveryMetrics {
	if s.tenantMetric == nil {
		s.tenantMetric = make(map[discoveryMetricKey]*SkillDiscoveryMetrics)
	}
	k := discoveryMetricKey{tenantID: tenantID, envID: strings.TrimSpace(envID)}
	m := s.tenantMetric[k]
	if m == nil {
		m = &SkillDiscoveryMetrics{}
		s.tenantMetric[k] = m
	}
	return m
}

func (s *SkillDiscoveryService) incDiscoveryResults(tenantID, envID string, delta int) {
	if s == nil || delta <= 0 {
		return
	}
	s.mu.Lock()
	s.metricBucketLocked(tenantID, envID).DiscoveryResultCount += delta
	s.mu.Unlock()
}

func (s *SkillDiscoveryService) incCompatibilityFailure(tenantID, envID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.metricBucketLocked(tenantID, envID).CompatibilityFailureCount++
	s.mu.Unlock()
}

func (s *SkillDiscoveryService) incSilentBindingViolation(tenantID, envID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.metricBucketLocked(tenantID, envID).SilentBindingViolationCount++
	s.mu.Unlock()
}

func (s *SkillDiscoveryService) appendAudit(rec SkillDiscoveryAuditRecord) {
	if s == nil {
		return
	}
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	if containsPotentialSecretLiteral(rec.Reason) || hasControlRune(rec.Reason) {
		rec.Reason = "[REDACTED]"
	}
	if containsPotentialSecretLiteral(rec.ReturnOrigin) || hasControlRune(rec.ReturnOrigin) {
		rec.ReturnOrigin = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audits) >= maxInMemoryDiscoveryAudit {
		copy(s.audits, s.audits[1:])
		s.audits[len(s.audits)-1] = rec
		return
	}
	s.audits = append(s.audits, rec)
}

// Permanent REQ-PROD-006 nil-safe execution guards across all 5 verbs.
func (s *SkillDiscoveryService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}
func (s *SkillDiscoveryService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}
func (s *SkillDiscoveryService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}
func (s *SkillDiscoveryService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}
func (s *SkillDiscoveryService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

// -------------------------------------------------------------------------
// Internal Scope, Consumer, Context, Risk & Dependency Helpers
// -------------------------------------------------------------------------

func checkSkillDiscoveryBaseAuth(auth AuthContext, tenantRef, corrID string) *ErrorEnvelope {
	if errEnv := ValidateTenantScope(auth, tenantRef, corrID); errEnv != nil {
		return errEnv
	}
	if errEnv := ValidateEnvironmentContext(auth, corrID); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}
	return nil
}

func isFutureDeferredConsumerProduct(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "workflow", "workflows", "automation-agent", "automation_agent", "agent", "agents", "agent-team", "agent_team", "orchestrator":
		return true
	default:
		return false
	}
}

func consumerOwnerLabel(consumerProd string) string {
	switch consumerProd {
	case "command":
		return "Command"
	case "investigate":
		return "Investigate"
	case "studio":
		return "CMDR Studio"
	default:
		return "Unknown"
	}
}

func skillIntendedConsumerMatches(intended []string, consumerProd string) bool {
	cp := strings.ToLower(strings.TrimSpace(consumerProd))
	if cp == "" {
		return true
	}
	for _, raw := range intended {
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == cp {
			return true
		}
		if cp == "studio" && (norm == "studio-library" || norm == "cmdr-studio" || norm == "cmdr studio") {
			return true
		}
		if cp == "command" && (norm == "cmdr-command" || norm == "command-work-queue") {
			return true
		}
		if cp == "investigate" && (norm == "cmdr-investigate" || norm == "investigate-cases" || norm == "investigate-search") {
			return true
		}
	}
	return false
}

func discoveryRiskRank(r RiskClassification) int {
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

func isValidRiskLevel(r RiskClassification) bool {
	return discoveryRiskRank(r) > 0
}

func (s *SkillDiscoveryService) projectConsumerContext(
	ctx context.Context,
	auth AuthContext,
	sourceProduct, tenantID, envRef, retOrigin, requiredPerm, corrID string,
) (contextenvelope.Result, *ErrorEnvelope) {
	if sourceProduct == "" {
		sourceProduct = "Studio"
	}
	retAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).WithSkillStore(s.skillStore)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.consumerReturnResolver != nil {
		fAuth, fReg := s.consumerReturnResolver(ctx, auth, envRef)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	// Support unified front-door /cmdr return path when a foreign unified authorizer is wired (parity with http_host.go:177).
	if strings.TrimSpace(retOrigin) == "/cmdr" && foreignAuth != nil && authorizeStudioCallerScope(auth, tenantID, envRef) {
		proj := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
			SourceProduct:        sourceProduct,
			DestinationProduct:   "Studio",
			SourceTenantRef:      auth.TenantID,
			DestinationTenantRef: tenantID,
			EnvironmentRef:       envRef,
			EnvironmentTenantRef: tenantID,
			ReturnOrigin:         "",
		}, retAuth, retAuth, reg)
		if proj.Error != "" {
			return proj, NewError(ErrorCodeInvalidInput, "context envelope rejected consumer projection parameters", corrID, 400, false)
		}
		if !proj.ProtectedRefsVisible {
			return proj, NewPermissionDeniedError(requiredPerm, corrID)
		}
		proj.ReturnOrigin = "/cmdr"
		return proj, nil
	}
	consumerRetAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  retAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	proj := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        sourceProduct,
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: tenantID,
		EnvironmentRef:       envRef,
		EnvironmentTenantRef: tenantID,
		ReturnOrigin:         retOrigin,
	}, retAuth, consumerRetAuth, reg)
	if proj.Error != "" {
		return proj, NewError(ErrorCodeInvalidInput, "context envelope rejected consumer projection parameters", corrID, 400, false)
	}
	if !proj.ProtectedRefsVisible {
		return proj, NewPermissionDeniedError(requiredPerm, corrID)
	}
	return proj, nil
}

func (s *SkillDiscoveryService) lookupPinnedToolForDiscovery(ctx context.Context, tenantID, toolID, pinnedVer string) (*ToolDefinition, error) {
	if s.toolStore == nil {
		return nil, ErrAssetNotFound
	}
	if vt, ok := s.toolStore.(VersionedToolStore); ok {
		if t, err := vt.GetByVersion(ctx, tenantID, toolID, pinnedVer); err == nil && t != nil {
			return t, nil
		}
	}
	latest, err := s.toolStore.Get(ctx, tenantID, toolID)
	if err != nil || latest == nil {
		return nil, ErrAssetNotFound
	}
	if latest.Version.SemVer == pinnedVer {
		return latest, nil
	}
	return nil, ErrAssetNotFound
}

func (s *SkillDiscoveryService) lookupPinnedSkillForDiscovery(ctx context.Context, tenantID, skillID, pinnedVer string) (*SkillDefinition, error) {
	if s.skillStore == nil {
		return nil, ErrAssetNotFound
	}
	if pinnedVer != "" {
		if sk, err := s.skillStore.GetByVersion(ctx, tenantID, skillID, pinnedVer); err == nil && sk != nil {
			return sk, nil
		}
		return nil, ErrAssetNotFound
	}
	return s.skillStore.Get(ctx, tenantID, skillID)
}

func (s *SkillDiscoveryService) evaluateToolAuthIndependently(
	ctx context.Context,
	auth AuthContext,
	tenantID, effEnv string,
	toolDef *ToolDefinition,
	corrID string,
) (string, []string, RiskClassification) {
	if toolDef == nil {
		return "missing", nil, RiskClassificationLow
	}
	risk := toolDef.RiskClassification
	if !isValidRiskLevel(risk) {
		risk = RiskClassificationLow
	}
	if s.eligibilitySvc != nil {
		toolEnv := effEnv
		if strings.TrimSpace(toolDef.EnvironmentID) != "" {
			toolEnv = strings.TrimSpace(toolDef.EnvironmentID)
		}
		elig, errEnv := s.eligibilitySvc.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
			TenantRef:     tenantID,
			EnvironmentID: toolEnv,
			ToolID:        toolDef.ID,
			ToolVersion:   toolDef.Version.SemVer,
			CorrelationID: corrID,
		})
		if errEnv == nil && elig != nil {
			if isValidRiskLevel(elig.RiskClassification) && discoveryRiskRank(elig.RiskClassification) > discoveryRiskRank(risk) {
				risk = elig.RiskClassification
			}
			switch elig.State {
			case EligibilityStateEligible:
				return "eligible", nil, risk
			case EligibilityStatePermissionBlocked:
				return "permission-absent", cloneDiscoveryStrings(elig.MissingPermissions), risk
			case EligibilityStateGovernanceRequired:
				return "governance-required", cloneDiscoveryStrings(elig.MissingPermissions), risk
			case EligibilityStateRuntimeUnavailable, EligibilityStateIncompatible:
				return "unavailable", cloneDiscoveryStrings(elig.MissingPermissions), risk
			default:
				return "unknown", cloneDiscoveryStrings(elig.MissingPermissions), risk
			}
		}
	}
	// Fallback deterministic check when EligibilityService is not wired:
	// Cross-tenant invocation is forbidden (ADR-0008), and Tool invocation requires
	// PermStudioDeploymentManage independently of PermStudioSkillRead/Manage.
	if strings.TrimSpace(auth.TenantID) != strings.TrimSpace(toolDef.TenantID) {
		return "permission-absent", []string{"active-tenant-invocation-scope"}, risk
	}
	if !auth.HasPermission(PermStudioDeploymentManage) {
		return "permission-absent", []string{PermStudioDeploymentManage}, risk
	}
	if toolDef.FunctionalState != ToolStateAvailableReference && toolDef.FunctionalState != ToolStateDeprecated {
		return "unavailable", nil, risk
	}
	return "eligible", nil, risk
}

type evaluatedSkillReuse struct {
	previews                  []SkillDiscoveryDependencyPreview
	missingDeps               []string
	missingToolPerms          []string
	allToolDepsAuth           bool
	hasRequiredDepGap         bool
	hasCycle                  bool
	hasStaleOrDegraded        bool
	hasMissingChildAIFallback bool
	derivedRisk               RiskClassification
	replacementRef            *SkillVersionReplacementRef
	visibleActiveLinks        []*ConsumerSkillLink
	hiddenLinksCount          int
}

func (s *SkillDiscoveryService) evaluateSkillReuseDetails(
	ctx context.Context,
	auth AuthContext,
	tenantID, reqEnv, effEnv string,
	sk *SkillDefinition,
	corrID string,
) evaluatedSkillReuse {
	res := evaluatedSkillReuse{
		allToolDepsAuth: true,
		derivedRisk:     RiskClassificationLow,
	}
	if sk == nil {
		return res
	}
	if sk.Constraints.IsAIPowered {
		res.derivedRisk = RiskClassificationMedium
	}
	if s.catalogStore != nil {
		if asset, err := s.catalogStore.Get(ctx, tenantID, sk.ID); err == nil && asset != nil &&
			EnvironmentVisibleToCaller(auth, asset.EnvironmentID) &&
			discoveryRiskRank(asset.RiskClassification) > discoveryRiskRank(res.derivedRisk) {
			res.derivedRisk = asset.RiskClassification
		}
	}

	seenMissing := make(map[string]bool)
	addMissing := func(ref string) {
		if !seenMissing[ref] {
			seenMissing[ref] = true
			res.missingDeps = append(res.missingDeps, ref)
		}
	}
	seenPerm := make(map[string]bool)
	addMissingPerm := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seenPerm[p] {
			seenPerm[p] = true
			res.missingToolPerms = append(res.missingToolPerms, p)
		}
	}

	now := s.nowUTC()
	rootKey := skillVersionNodeKey(sk.ID, sk.Version.SemVer)
	inStack := map[string]bool{rootKey: true}
	visited := map[string]int{rootKey: 2}
	nodesVisited := 0

	var walk func(cur *SkillDefinition, depth int, parentReq bool)
	walk = func(cur *SkillDefinition, depth int, parentReq bool) {
		if cur == nil || depth > maxSkillDepGraphDepth || nodesVisited >= maxSkillDepGraphNodes {
			res.hasRequiredDepGap = true
			addMissing("dependency-graph-bound-exceeded")
			return
		}
		nodesVisited++

		for _, td := range cur.ToolDependencies {
			effReq := parentReq && td.Required
			tID := strings.TrimSpace(td.ToolID)
			tVer := strings.TrimSpace(td.PinnedVersion)
			refKey := fmt.Sprintf("tool:%s@%s", tID, tVer)
			toolDef, tErr := s.lookupPinnedToolForDiscovery(ctx, tenantID, tID, tVer)
			if tErr != nil || toolDef == nil || !EnvironmentVisibleToCaller(auth, toolDef.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, toolDef.EnvironmentID) ||
				!dependencyEnvCompatible(sk.EnvironmentID, toolDef.EnvironmentID) ||
				(effEnv != "" && !dependencyEnvCompatible(effEnv, toolDef.EnvironmentID)) {
				status := "missing"
				reason := fmt.Sprintf("Pinned Tool %s@%s is missing, version-mismatched, or outside authorized scope (no silent substitution)", tID, tVer)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
				res.allToolDepsAuth = false
				res.previews = append(res.previews, SkillDiscoveryDependencyPreview{
					Kind:                "tool",
					RefID:               tID,
					PinnedVersion:       tVer,
					Required:            effReq,
					Transitive:          depth > 1,
					Depth:               depth,
					Status:              status,
					ToolAuthStatus:      "missing",
					ToolInvokeInherited: false,
					Substituted:         false,
					Reason:              reason,
				})
				continue
			}

			// Independent Tool invocation authorization evaluation (Given 1).
			toolAuthStatus, missingPerms, toolRisk := s.evaluateToolAuthIndependently(ctx, auth, tenantID, effEnv, toolDef, corrID)
			if discoveryRiskRank(toolRisk) > discoveryRiskRank(res.derivedRisk) {
				res.derivedRisk = toolRisk
			}
			if toolAuthStatus != "eligible" {
				res.allToolDepsAuth = false
				for _, mp := range missingPerms {
					addMissingPerm(mp)
				}
			}

			status := "resolved"
			reason := "Pinned Tool dependency resolved; Tool invoke authorization remains strictly independent."
			switch toolDef.FunctionalState {
			case ToolStateDraft, ToolStateReviewReady, ToolStateDisabled, ToolStateRetiredReference:
				status = "unavailable"
				reason = fmt.Sprintf("Pinned Tool %s@%s is in state %q (no silent substitution)", tID, tVer, toolDef.FunctionalState)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
			case ToolStateSuperseded:
				status = "superseded"
				reason = fmt.Sprintf("Pinned Tool %s@%s is superseded; exact pin preserved without silent upgrade", tID, tVer)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
			case ToolStateDeprecated:
				status = "deprecated"
				reason = fmt.Sprintf("Pinned Tool %s@%s is deprecated; exact pin preserved without silent upgrade", tID, tVer)
			}

			// Validate pinned Tool runtime health proof via the single shared strict evaluator (STD-09 / CAP-STD-014 §15, §22).
			// Default unverifiedRuntimeAvailability(), stale/expired projections, degraded/unavailable runtimes, and
			// version/dependency-digest mismatches MUST fail closed for required Tool dependencies rather than staying "resolved".
			maxAge := DefaultRuntimeHealthMaxAge
			if s.eligibilitySvc != nil {
				maxAge = s.eligibilitySvc.effectiveRuntimeHealthMaxAge()
			}
			rtStatus, rtOK := evaluateToolRuntimeHealthProof(toolDef, toolDef.RuntimeAvailability, now, maxAge)
			if !rtOK {
				rtHealth := strings.ToLower(strings.TrimSpace(rtStatus.HealthStatus))
				rtMsg := strings.TrimSpace(rtStatus.Message)
				switch rtHealth {
				case "unavailable":
					status = "unavailable"
					if rtMsg != "" {
						reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is unavailable: %s", tID, tVer, rtMsg)
					} else {
						reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is unavailable", tID, tVer)
					}
					if effReq {
						res.hasRequiredDepGap = true
						addMissing("runtime:" + refKey)
					}
				case "degraded", "partial":
					if status == "resolved" {
						status = "degraded"
						if rtMsg != "" {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is %s: %s", tID, tVer, rtHealth, rtMsg)
						} else {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability is %s", tID, tVer, rtHealth)
						}
					}
					if effReq {
						res.hasStaleOrDegraded = true
					}
				case "stale":
					if status == "resolved" {
						status = "degraded"
						if rtMsg != "" {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability projection is stale: %s", tID, tVer, rtMsg)
						} else {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability projection is stale/expired", tID, tVer)
						}
					}
					if effReq {
						res.hasStaleOrDegraded = true
						addMissing("runtime-stale:" + refKey)
					}
				default:
					if status == "resolved" {
						status = "unavailable"
						if rtMsg != "" {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability proof is unverified: %s", tID, tVer, rtMsg)
						} else {
							reason = fmt.Sprintf("Pinned Tool %s@%s runtime availability proof is unverified", tID, tVer)
						}
					}
					if effReq {
						res.hasRequiredDepGap = true
						addMissing("runtime-unverified:" + refKey)
					}
				}
			}

			// Check ALL 3 live Platform Settings dependency sources (ProviderRefs, Dependencies, and CAP-STD-015 Bindings).
			if s.boundaries != nil {
				toolEnv := strings.TrimSpace(toolDef.EnvironmentID)
				if toolEnv == "" {
					toolEnv = effEnv
				}
				type depProbe struct {
					refID              string
					kind               StudioDependencyKind
					optional           bool
					expectedSecretType string
					requiredScope      string
				}
				var probes []depProbe
				seenProbe := make(map[string]int)
				addProbe := func(p depProbe) {
					if p.kind == "" || p.refID == "" {
						return
					}
					pk := string(p.kind) + "|" + p.refID + "|" + p.expectedSecretType + "|" + p.requiredScope
					if idx, exists := seenProbe[pk]; exists {
						// Mandatory dependency unconditionally dominates optional regardless of source order (L2 R2 P3-1).
						probes[idx].optional = probes[idx].optional && p.optional
						return
					}
					seenProbe[pk] = len(probes)
					probes = append(probes, p)
				}
				for _, pr := range toolDef.ProviderRefs {
					addProbe(depProbe{
						refID:    strings.TrimSpace(pr.ProviderID),
						kind:     mapToolDepKindToStudioKind(pr.ProviderType),
						optional: !effReq,
					})
				}
				for _, d := range toolDef.Dependencies {
					addProbe(depProbe{
						refID:    strings.TrimSpace(d.RefID),
						kind:     mapToolDepKindToStudioKind(d.Kind),
						optional: !effReq || d.IsOptional,
					})
				}
				for _, b := range s.boundaries.listBindingsForAssetVersion(tenantID, toolDef.ID, AssetKindTool, toolDef.Version.SemVer, toolDef.Version.VersionID, toolEnv) {
					if b == nil {
						continue
					}
					addProbe(depProbe{
						refID:              strings.TrimSpace(b.RefID),
						kind:               b.Kind,
						optional:           !effReq,
						expectedSecretType: strings.TrimSpace(b.ExpectedSecretType),
						requiredScope:      strings.TrimSpace(b.RequiredScope),
					})
				}
				for _, p := range probes {
					depRes, depErr := s.boundaries.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
						TenantRef:          tenantID,
						EnvironmentID:      toolEnv,
						RefID:              p.refID,
						Kind:               p.kind,
						TargetAssetKind:    AssetKindTool,
						ExpectedSecretType: p.expectedSecretType,
						RequiredScope:      p.requiredScope,
						CorrelationID:      corrID,
					})
					if depErr != nil || depRes == nil {
						if status == "resolved" {
							status = "unavailable"
							reason = fmt.Sprintf("Platform Settings dependency %s (%s) could not be verified", p.refID, p.kind)
						}
						if !p.optional {
							res.hasStaleOrDegraded = true
							res.hasRequiredDepGap = true
							addMissing("provider:" + p.refID)
						}
						continue
					}
					switch depRes.State {
					case StudioDepStateAvailable:
						// Healthy
					case StudioDepStateDegraded, StudioDepStateStale:
						if status == "resolved" {
							status = "degraded"
							reason = fmt.Sprintf("Platform Settings dependency %s (%s) is %s", p.refID, p.kind, depRes.State)
						}
						if !p.optional {
							res.hasStaleOrDegraded = true
							addMissing("provider:" + p.refID)
						}
					default:
						if status == "resolved" || status == "degraded" {
							status = "unavailable"
							reason = fmt.Sprintf("Platform Settings dependency %s (%s) is %s", p.refID, p.kind, depRes.State)
						}
						if !p.optional {
							res.hasRequiredDepGap = true
							addMissing("provider:" + p.refID)
						}
					}
				}
			}

			res.previews = append(res.previews, SkillDiscoveryDependencyPreview{
				Kind:                   "tool",
				RefID:                  tID,
				PinnedVersion:          tVer,
				Required:               effReq,
				Transitive:             depth > 1,
				Depth:                  depth,
				Status:                 status,
				LifecycleState:         string(toolDef.FunctionalState),
				ToolAuthStatus:         toolAuthStatus,
				MissingToolPermissions: missingPerms,
				ToolInvokeInherited:    false,
				Substituted:            false,
				Reason:                 reason,
			})
		}

		for _, sd := range cur.SkillDependencies {
			effReq := parentReq && sd.Required
			sID := strings.TrimSpace(sd.SkillID)
			sVer := strings.TrimSpace(sd.PinnedVersion)
			depKey := skillVersionNodeKey(sID, sVer)
			refKey := "skill:" + depKey

			if inStack[depKey] {
				res.hasCycle = true
				res.hasRequiredDepGap = true
				addMissing(refKey)
				res.previews = append(res.previews, SkillDiscoveryDependencyPreview{
					Kind:                "skill",
					RefID:               sID,
					PinnedVersion:       sVer,
					Required:            effReq,
					Transitive:          depth > 1,
					Depth:               depth,
					Status:              "cycle-detected",
					ToolAuthStatus:      "not-applicable",
					ToolInvokeInherited: false,
					Substituted:         false,
					Reason:              fmt.Sprintf("Cyclic Skill dependency detected at %s", depKey),
				})
				continue
			}

			depSkill, sErr := s.lookupPinnedSkillForDiscovery(ctx, tenantID, sID, sVer)
			if sErr != nil || depSkill == nil || !EnvironmentVisibleToCaller(auth, depSkill.EnvironmentID) ||
				!dependencyEnvCompatible(cur.EnvironmentID, depSkill.EnvironmentID) ||
				!dependencyEnvCompatible(sk.EnvironmentID, depSkill.EnvironmentID) ||
				(effEnv != "" && !dependencyEnvCompatible(effEnv, depSkill.EnvironmentID)) {
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
				res.previews = append(res.previews, SkillDiscoveryDependencyPreview{
					Kind:                "skill",
					RefID:               sID,
					PinnedVersion:       sVer,
					Required:            effReq,
					Transitive:          depth > 1,
					Depth:               depth,
					Status:              "missing",
					ToolAuthStatus:      "not-applicable",
					ToolInvokeInherited: false,
					Substituted:         false,
					Reason:              fmt.Sprintf("Pinned Skill dependency %s is missing or outside authorized scope (no silent substitution)", depKey),
				})
				continue
			}

			status := "resolved"
			reason := "Pinned Skill dependency resolved."
			switch depSkill.FunctionalState {
			case SkillStateDraft, SkillStateReviewReady, SkillStateDisabled, SkillStateRetiredReference:
				status = "unavailable"
				reason = fmt.Sprintf("Pinned Skill dependency %s is in state %q (no silent substitution)", depKey, depSkill.FunctionalState)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
			case SkillStateSuperseded:
				status = "superseded"
				reason = fmt.Sprintf("Pinned Skill dependency %s is superseded (no silent upgrade)", depKey)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
			case SkillStatePartial:
				status = "unavailable"
				reason = fmt.Sprintf("Pinned Skill dependency %s is currently partial", depKey)
				if effReq {
					res.hasRequiredDepGap = true
					addMissing(refKey)
				}
			case SkillStateDeprecated:
				status = "deprecated"
				reason = fmt.Sprintf("Pinned Skill dependency %s is deprecated; exact version retained", depKey)
			}
			// Enforce REQ-PROD-016 non-AI fallback parity across required transitive child Skills (L2 P2-1).
			if effReq && depSkill.Constraints.IsAIPowered && (!depSkill.Constraints.HasNonAIFallback || strings.TrimSpace(depSkill.Constraints.NonAIFallbackDescription) == "") {
				res.hasMissingChildAIFallback = true
				if status == "resolved" {
					status = "unavailable"
					reason = fmt.Sprintf("Required child AI-powered Skill %s lacks documented deterministic non-AI fallback (REQ-PROD-016)", depKey)
				}
			}

			res.previews = append(res.previews, SkillDiscoveryDependencyPreview{
				Kind:                "skill",
				RefID:               sID,
				PinnedVersion:       sVer,
				Required:            effReq,
				Transitive:          depth > 1,
				Depth:               depth,
				Status:              status,
				LifecycleState:      string(depSkill.FunctionalState),
				ToolAuthStatus:      "not-applicable",
				ToolInvokeInherited: false,
				Substituted:         false,
				Reason:              reason,
			})

			strength := 1
			if effReq {
				strength = 2
			}
			if visited[depKey] < strength {
				visited[depKey] = strength
				inStack[depKey] = true
				walk(depSkill, depth+1, effReq)
				delete(inStack, depKey)
			}
		}
	}

	walk(sk, 1, true)
	sort.Strings(res.missingDeps)
	sort.Strings(res.missingToolPerms)

	// Optional replacement ref pointer (read-only, strictly gated on PermCmdrStudioVersionRead, L2 P2-2).
	if auth.HasPermission(PermCmdrStudioVersionRead) {
		if s.versionSvc != nil {
			repRef, _ := s.versionSvc.resolveVisibleReplacementRef(ctx, auth, tenantID, sk)
			res.replacementRef = repRef
		} else if repRef := s.resolveFallbackReplacementRef(ctx, auth, tenantID, sk); repRef != nil {
			res.replacementRef = repRef
		}
	}

	// Visible active links + opaque permission-filtered count for same-tenant out-of-env links.
	if s.linkStore != nil {
		if links, err := s.linkStore.ListBySkill(ctx, tenantID, sk.ID); err == nil {
			for _, l := range links {
				if l == nil || l.Status != ConsumerSkillLinkActive || l.PinnedVersion != sk.Version.SemVer {
					continue
				}
				if !EnvironmentVisibleToCaller(auth, l.EnvironmentID) {
					res.hiddenLinksCount++
					continue
				}
				if reqEnv != "" && l.EnvironmentID != "" && l.EnvironmentID != reqEnv {
					continue
				}
				cp := l.Clone()
				s.hydrateLinkDriftHint(ctx, auth, tenantID, cp)
				res.visibleActiveLinks = append(res.visibleActiveLinks, cp)
			}
		}
	}
	return res
}

func (s *SkillDiscoveryService) resolveFallbackReplacementRef(ctx context.Context, auth AuthContext, tenantID string, sk *SkillDefinition) *SkillVersionReplacementRef {
	if sk == nil || s.skillStore == nil {
		return nil
	}
	var repSkillID, repVer string
	if sk.Deprecation != nil && strings.TrimSpace(sk.Deprecation.ReplacementVersion) != "" {
		repSkillID = strings.TrimSpace(sk.Deprecation.ReplacementSkillID)
		if repSkillID == "" {
			repSkillID = sk.ID
		}
		repVer = strings.TrimSpace(sk.Deprecation.ReplacementVersion)
	} else if supRef := strings.TrimSpace(sk.SupersededBy); supRef != "" {
		if idPart, verPart, ok := parseSkillVersionRef(supRef); ok {
			repSkillID, repVer = idPart, verPart
		}
	}
	if repSkillID == "" || repVer == "" {
		return nil
	}
	target, err := s.skillStore.GetByVersion(ctx, tenantID, repSkillID, repVer)
	if err != nil || target == nil || !EnvironmentVisibleToCaller(auth, target.EnvironmentID) || !dependencyEnvCompatible(sk.EnvironmentID, target.EnvironmentID) {
		return nil
	}
	return &SkillVersionReplacementRef{
		SkillID:         target.ID,
		Version:         target.Version.SemVer,
		InspectPath:     fmt.Sprintf("/studio/skills/%s?version=%s", url.PathEscape(target.ID), url.QueryEscape(target.Version.SemVer)),
		NoSilentUpgrade: true,
	}
}

func (s *SkillDiscoveryService) hydrateLinkDriftHint(ctx context.Context, auth AuthContext, tenantID string, link *ConsumerSkillLink) {
	if link == nil || s.skillStore == nil {
		return
	}
	sk, err := s.skillStore.GetByVersion(ctx, tenantID, link.SkillID, link.PinnedVersion)
	if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		link.LiveDriftNotice = fmt.Sprintf("Pinned Skill %s@%s is currently outside authorized scope or unavailable; pinned version preserved read-only.", link.SkillID, link.PinnedVersion)
		return
	}
	link.LiveSkillState = sk.FunctionalState
	switch sk.FunctionalState {
	case SkillStateDeprecated:
		link.LiveDriftNotice = fmt.Sprintf("Pinned version %s is deprecated; exact pin preserved without silent upgrade.", link.PinnedVersion)
	case SkillStateSuperseded:
		link.LiveDriftNotice = fmt.Sprintf("Pinned version %s is superseded by %s; exact pin preserved without silent upgrade.", link.PinnedVersion, sk.SupersededBy)
	case SkillStateDisabled:
		link.LiveDriftNotice = fmt.Sprintf("Pinned version %s is disabled; review explicit consumer link before reuse.", link.PinnedVersion)
	case SkillStateRetiredReference:
		link.LiveDriftNotice = fmt.Sprintf("Pinned version %s is retired-reference; historical link preserved read-only.", link.PinnedVersion)
	case SkillStatePartial:
		link.LiveDriftNotice = fmt.Sprintf("Pinned version %s currently has partial/missing dependencies.", link.PinnedVersion)
	}
	if auth.HasPermission(PermCmdrStudioVersionRead) {
		if rep := s.resolveFallbackReplacementRef(ctx, auth, tenantID, sk); rep != nil {
			link.ReplacementRefPath = rep.InspectPath
		}
	}
}

func skillMissingAIFallback(sk *SkillDefinition, eval evaluatedSkillReuse) bool {
	if sk == nil {
		return false
	}
	if sk.Constraints.IsAIPowered && (!sk.Constraints.HasNonAIFallback || strings.TrimSpace(sk.Constraints.NonAIFallbackDescription) == "") {
		return true
	}
	return eval.hasMissingChildAIFallback
}

func deriveDiscoveryAndAvailability(
	sk *SkillDefinition,
	eval evaluatedSkillReuse,
	consumerProd string,
	restricted bool,
) (SkillDiscoveryState, string, bool) {
	if restricted {
		return SkillDiscoveryRestricted, "restricted", false
	}
	switch sk.FunctionalState {
	case SkillStateDisabled, SkillStateSuperseded, SkillStateRetiredReference:
		return SkillDiscoveryIncompatible, "unavailable", false
	case SkillStatePartial:
		if eval.hasCycle {
			return SkillDiscoveryIncompatible, "unavailable", false
		}
		return SkillDiscoveryPartial, "partial", false
	case SkillStateDraft, SkillStateReviewReady:
		if eval.hasCycle || skillMissingAIFallback(sk, eval) {
			return SkillDiscoveryIncompatible, "unavailable", false
		}
		if eval.hasRequiredDepGap || eval.hasStaleOrDegraded {
			return SkillDiscoveryPartial, "partial", false
		}
		if consumerProd != "" {
			return SkillDiscoveryIncompatible, "unavailable", false
		}
		return SkillDiscoveryVisible, "unavailable", false
	case SkillStateDeprecated:
		if eval.hasCycle || skillMissingAIFallback(sk, eval) {
			return SkillDiscoveryIncompatible, "unavailable", false
		}
		if consumerProd != "" && !skillIntendedConsumerMatches(sk.IntendedConsumers, consumerProd) {
			return SkillDiscoveryIncompatible, "unavailable", false
		}
		if eval.hasRequiredDepGap || eval.hasStaleOrDegraded {
			return SkillDiscoveryPartial, "partial", false
		}
		return SkillDiscoveryDeprecated, "deprecated", true
	}

	// SkillStateAvailable:
	if eval.hasCycle || skillMissingAIFallback(sk, eval) {
		return SkillDiscoveryIncompatible, "unavailable", false
	}
	if consumerProd != "" && !skillIntendedConsumerMatches(sk.IntendedConsumers, consumerProd) {
		return SkillDiscoveryIncompatible, "unavailable", false
	}
	if eval.hasRequiredDepGap || eval.hasStaleOrDegraded {
		return SkillDiscoveryPartial, "partial", false
	}
	if consumerProd != "" {
		return SkillDiscoveryCompatible, "available", true
	}
	return SkillDiscoveryVisible, "available", true
}

func buildDeterministicCompatibilitySuggestions(
	sk *SkillDefinition,
	eval evaluatedSkillReuse,
	consumerProd string,
	discState SkillDiscoveryState,
) []SkillCompatibilitySuggestion {
	var out []SkillCompatibilitySuggestion
	if sk == nil {
		return out
	}
	if len(eval.missingDeps) > 0 {
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "resolve-missing-dependencies",
			Category:    "dependency-gap",
			Summary:     fmt.Sprintf("%d required dependency gap(s) detected: %s", len(eval.missingDeps), strings.Join(eval.missingDeps, ", ")),
			ActionHint:  "Ensure each pinned Tool/Skill dependency exists and is available in the authorized tenant/environment (no silent substitution).",
			AIRequired:  false,
			AutoApplied: false,
		})
	}
	if !eval.allToolDepsAuth && len(eval.missingToolPerms) > 0 {
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "request-independent-tool-permissions",
			Category:    "tool-permission",
			Summary:     fmt.Sprintf("Skill visibility does not grant Tool invocation permissions; missing: %s", strings.Join(eval.missingToolPerms, ", ")),
			ActionHint:  "Request independent Tool invocation authorization before downstream runtime execution; linking remains metadata-only.",
			AIRequired:  false,
			AutoApplied: false,
		})
	}
	if consumerProd != "" && !skillIntendedConsumerMatches(sk.IntendedConsumers, consumerProd) {
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "consumer-product-mismatch",
			Category:    "consumer-alignment",
			Summary:     fmt.Sprintf("Consumer %q is not among declared intended consumers (%s)", consumerProd, strings.Join(sk.IntendedConsumers, ", ")),
			ActionHint:  "Select a Skill declaring this consumer product or author a new Skill version explicitly supporting it.",
			AIRequired:  false,
			AutoApplied: false,
		})
	}
	if sk.FunctionalState == SkillStateDeprecated {
		hint := "Explicitly set acknowledge_deprecated=true to pin this deprecated version without silent upgrade."
		if eval.replacementRef != nil {
			hint = fmt.Sprintf("Inspect replacement %s@%s (%s) or explicitly acknowledge deprecation to retain pin %s.", eval.replacementRef.SkillID, eval.replacementRef.Version, eval.replacementRef.InspectPath, sk.Version.SemVer)
		}
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "review-deprecation-replacement",
			Category:    "deprecation-review",
			Summary:     fmt.Sprintf("Skill version %s is deprecated (no silent upgrade performed)", sk.Version.SemVer),
			ActionHint:  hint,
			AIRequired:  false,
			AutoApplied: false,
		})
	}
	if sk.Constraints.IsAIPowered && sk.Constraints.HasNonAIFallback {
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "ai-off-fallback-documented",
			Category:    "ai-off-fallback",
			Summary:     "Deterministic non-AI fallback documented: " + sk.Constraints.NonAIFallbackDescription,
			ActionHint:  "Reuse remains fully deterministic when AI is disabled.",
			AIRequired:  false,
			AutoApplied: false,
		})
	} else if !sk.Constraints.IsAIPowered && discState == SkillDiscoveryCompatible {
		out = append(out, SkillCompatibilitySuggestion{
			Code:        "deterministic-reuse-ready",
			Category:    "consumer-alignment",
			Summary:     fmt.Sprintf("Skill %s@%s is deterministically compatible for explicit %s linking (AI off).", sk.ID, sk.Version.SemVer, consumerProd),
			ActionHint:  "Confirm explicit consumer link creation with explicit_confirmation=true and exact pinned SemVer.",
			AIRequired:  false,
			AutoApplied: false,
		})
	}
	return out
}

func makeRestrictedSkillDiscoveryStub(sk *SkillDefinition) SkillDiscoveryItem {
	return SkillDiscoveryItem{
		SkillID:     sk.ID,
		DisplayName: sk.DisplayName,
		Purpose:     "", // Masked (CAP-STD-014 §15)
		Owner: Owner{
			OwnerID:     "redacted",
			OwnerName:   "redacted",
			OwnerType:   "unknown",
			IsUnknown:   true,
			DisplayName: "owner unknown",
		},
		TenantID:                       sk.TenantID,
		EnvironmentID:                  sk.EnvironmentID,
		PinnedVersion:                  sk.Version.SemVer,
		LifecycleState:                 sk.FunctionalState,
		DiscoveryState:                 SkillDiscoveryRestricted,
		RiskClassification:             RiskClassificationLow,
		AvailabilityStatus:             "restricted",
		IntendedConsumers:              []string{},
		IsAIPowered:                    sk.Constraints.IsAIPowered,
		HasNonAIFallback:               sk.Constraints.HasNonAIFallback,
		DependencyCount:                0,
		MissingDependencyCount:         0,
		DependencyPreviews:             []SkillDiscoveryDependencyPreview{},
		AllToolDepsAuthorized:          false,
		VisibilityDistinctFromToolAuth: true,
		ToolInvokePermissionsInherited: false,
		RestrictedFieldsMasked:         true,
		ActiveConsumerLinkCount:        0,
		InspectPath:                    fmt.Sprintf("/studio/skills/%s?version=%s", url.PathEscape(sk.ID), url.QueryEscape(sk.Version.SemVer)),
		LinkAllowed:                    false,
	}
}

// -------------------------------------------------------------------------
// Class 0 — DiscoverSkills (Search / Filter / Restricted Masking / Shared Search Fallback)
// -------------------------------------------------------------------------

// DiscoverSkills performs permission-aware CAP-STD-014 Skill search and deterministic filtering.
// Callers with PermStudioLibraryRead but without PermStudioSkillRead receive masked "restricted" stubs.
func (s *SkillDiscoveryService) DiscoverSkills(
	ctx context.Context,
	auth AuthContext,
	req DiscoverSkillsRequest,
) (*DiscoverSkillsResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillDiscoveryBaseAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}

	// Validate text inputs against control chars and raw secret literals.
	for _, pair := range [][2]string{
		{"query", req.Query},
		{"owner_id", req.OwnerID},
		{"pinned_version", req.PinnedVersion},
		{"availability", req.Availability},
		{"consumer_product", req.ConsumerProduct},
		{"return_origin", req.ReturnOrigin},
	} {
		if pair[1] == "" {
			continue
		}
		if hasControlRune(pair[1]) {
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("%s contains invalid control characters", pair[0]), corrID, 400, false)
		}
		if containsPotentialSecretLiteral(pair[1]) {
			return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("%s must not contain raw secret values", pair[0]), corrID, 400, false)
		}
	}

	if req.PinnedVersion != "" && !isStrictPinnedSkillSemVer(strings.TrimSpace(req.PinnedVersion)) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned_version must be an explicit SemVer", corrID, 400, false)
	}
	for _, st := range req.States {
		if !st.IsValid() {
			return nil, NewError(ErrorCodeInvalidFilterParameter, fmt.Sprintf("invalid lifecycle state filter %q", st), corrID, 400, false)
		}
	}
	for _, ds := range req.DiscoveryStates {
		if !ds.IsValid() {
			return nil, NewError(ErrorCodeInvalidFilterParameter, fmt.Sprintf("invalid discovery_state filter %q", ds), corrID, 400, false)
		}
	}
	for _, rl := range req.RiskLevels {
		if !isValidRiskLevel(rl) {
			return nil, NewError(ErrorCodeInvalidFilterParameter, fmt.Sprintf("invalid risk level filter %q", rl), corrID, 400, false)
		}
	}
	availFilter := strings.ToLower(strings.TrimSpace(req.Availability))
	if availFilter != "" && availFilter != "available" && availFilter != "partial" && availFilter != "unavailable" && availFilter != "deprecated" && availFilter != "restricted" {
		return nil, NewError(ErrorCodeInvalidFilterParameter, fmt.Sprintf("invalid availability filter %q", req.Availability), corrID, 400, false)
	}

	consumerProd := ""
	if strings.TrimSpace(req.ConsumerProduct) != "" {
		if isFutureDeferredConsumerProduct(req.ConsumerProduct) {
			return nil, NewError(ErrorCodeInvalidInput, "Workflow/Agent consumer binding remains deferred to STD-2/STD-3 (CAP-STD-014 §4, §26)", corrID, 400, false)
		}
		cp, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
		if !ok {
			return nil, NewError(ErrorCodeInvalidFilterParameter, "consumer_product must be studio, command, or investigate", corrID, 400, false)
		}
		consumerProd = cp
	}

	// Optional CAP-SET-004 return-origin verification.
	var ctxProj *contextenvelope.Result
	retOrigin := strings.TrimSpace(req.ReturnOrigin)
	if retOrigin != "" {
		if len(retOrigin) > 256 {
			return nil, NewError(ErrorCodeInvalidInput, "unsafe or oversized return_origin", corrID, 400, false)
		}
		envForCtx := reqEnv
		if envForCtx == "" {
			envForCtx = auth.EnvironmentID
		}
		proj, pErr := s.projectConsumerContext(ctx, auth, consumerProd, tenantID, envForCtx, retOrigin, PermStudioLibraryRead, corrID)
		if pErr != nil {
			return nil, pErr
		}
		ctxProj = &proj
		retOrigin = proj.ReturnOrigin
	}

	allSkills, err := s.skillStore.List(ctx, tenantID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to load tenant skills", corrID, 500, false)
	}

	// Optional Shared Search delegation (only AFTER auth/scope/input checks pass).
	queryTrim := strings.TrimSpace(req.Query)
	var sharedIDSet map[string]bool
	sharedUsed := false
	sharedDegraded := false
	partialReason := ""
	if queryTrim != "" && s.sharedSearch != nil {
		ids, sErr := s.sharedSearch.SearchAssetIDs(ctx, tenantID, queryTrim)
		if sErr != nil {
			sharedDegraded = true
			partialReason = "Shared Search is degraded or unavailable; deterministic local catalog filtering applied."
		} else {
			sharedUsed = true
			sharedIDSet = make(map[string]bool, len(ids))
			for _, id := range ids {
				sharedIDSet[strings.TrimSpace(id)] = true
			}
		}
	}

	hasFullSkillRead := auth.HasPermission(PermStudioSkillRead)
	stateSet := make(map[SkillFunctionalState]bool, len(req.States))
	for _, st := range req.States {
		stateSet[st] = true
	}
	discSet := make(map[SkillDiscoveryState]bool, len(req.DiscoveryStates))
	for _, ds := range req.DiscoveryStates {
		discSet[ds] = true
	}
	riskSet := make(map[RiskClassification]bool, len(req.RiskLevels))
	for _, rl := range req.RiskLevels {
		riskSet[rl] = true
	}
	ownerFilter := strings.ToLower(strings.TrimSpace(req.OwnerID))
	verFilter := strings.TrimSpace(req.PinnedVersion)
	qLower := strings.ToLower(queryTrim)

	items := make([]SkillDiscoveryItem, 0, len(allSkills))
	hasPartialItem := false
	hasStaleItem := false

	for _, sk := range allSkills {
		if sk == nil || sk.TenantID != tenantID || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
			continue
		}
		if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
			continue
		}
		// Resolve exact requested version if PinnedVersion filter is set.
		targetSkill := sk
		if verFilter != "" && sk.Version.SemVer != verFilter {
			verSk, vErr := s.skillStore.GetByVersion(ctx, tenantID, sk.ID, verFilter)
			if vErr != nil || verSk == nil || !EnvironmentVisibleToCaller(auth, verSk.EnvironmentID) {
				continue
			}
			if reqEnv != "" && verSk.EnvironmentID != "" && verSk.EnvironmentID != reqEnv {
				continue
			}
			targetSkill = verSk
		}

		// Exclude deprecated unless explicitly requested via IncludeDeprecated or explicit state/discovery filter.
		if targetSkill.FunctionalState == SkillStateDeprecated &&
			!req.IncludeDeprecated &&
			!stateSet[SkillStateDeprecated] &&
			!discSet[SkillDiscoveryDeprecated] &&
			availFilter != "deprecated" {
			continue
		}

		// Query match: Shared Search IDs when healthy, otherwise deterministic local match.
		if queryTrim != "" {
			if sharedUsed {
				if !sharedIDSet[targetSkill.ID] {
					continue
				}
				// Prevent Shared Search side-channel oracle on redacted fields when caller lacks PermStudioSkillRead.
				if !hasFullSkillRead &&
					!strings.Contains(strings.ToLower(targetSkill.ID), qLower) &&
					!strings.Contains(strings.ToLower(targetSkill.DisplayName), qLower) {
					continue
				}
			} else {
				// For restricted callers without PermStudioSkillRead, only match non-redacted public stub fields (ID, DisplayName)
				// so query probing cannot leak redacted Purpose/Owner/BehaviorSummary!
				matched := strings.Contains(strings.ToLower(targetSkill.ID), qLower) ||
					strings.Contains(strings.ToLower(targetSkill.DisplayName), qLower)
				if hasFullSkillRead && !matched {
					matched = strings.Contains(strings.ToLower(targetSkill.Name), qLower) ||
						strings.Contains(strings.ToLower(targetSkill.Purpose), qLower) ||
						strings.Contains(strings.ToLower(targetSkill.BehaviorSummary), qLower) ||
						strings.Contains(strings.ToLower(targetSkill.Owner.OwnerID), qLower) ||
						strings.Contains(strings.ToLower(targetSkill.Owner.DisplayName), qLower)
				}
				if !matched {
					continue
				}
			}
		}

		if len(stateSet) > 0 && !stateSet[targetSkill.FunctionalState] {
			continue
		}
		if req.HasNonAIFallbackOnly && targetSkill.Constraints.IsAIPowered && !targetSkill.Constraints.HasNonAIFallback {
			continue
		}

		var item SkillDiscoveryItem
		if !hasFullSkillRead {
			// Restricted masking: do not allow owner/consumer filtering to oracle redacted fields.
			if ownerFilter != "" {
				continue
			}
			item = makeRestrictedSkillDiscoveryStub(targetSkill)
		} else {
			if ownerFilter != "" {
				if !strings.EqualFold(targetSkill.Owner.OwnerID, ownerFilter) &&
					!strings.Contains(strings.ToLower(targetSkill.Owner.DisplayName), ownerFilter) {
					continue
				}
			}
			effEnv := targetSkill.EnvironmentID
			if effEnv == "" {
				effEnv = reqEnv
			}
			if effEnv == "" {
				effEnv = auth.EnvironmentID
			}
			eval := s.evaluateSkillReuseDetails(ctx, auth, tenantID, reqEnv, effEnv, targetSkill, corrID)
			discState, availStatus, linkAllowed := deriveDiscoveryAndAvailability(targetSkill, eval, consumerProd, false)
			if eval.hasStaleOrDegraded {
				hasStaleItem = true
			}
			if discState == SkillDiscoveryPartial {
				hasPartialItem = true
			}
			depWarn := ""
			if targetSkill.FunctionalState == SkillStateDeprecated {
				depWarn = fmt.Sprintf("Skill %s@%s is deprecated; exact pinned version preserved without silent upgrade.", targetSkill.ID, targetSkill.Version.SemVer)
			} else if targetSkill.FunctionalState == SkillStateSuperseded {
				depWarn = fmt.Sprintf("Skill %s@%s is superseded by %s; exact pinned version preserved without silent upgrade.", targetSkill.ID, targetSkill.Version.SemVer, targetSkill.SupersededBy)
			}
			repPath := ""
			if eval.replacementRef != nil {
				repPath = eval.replacementRef.InspectPath
			}
			ownerCopy := targetSkill.Owner
			ownerCopy.Normalize()
			inspectPath := fmt.Sprintf("/studio/skills/%s?version=%s", url.PathEscape(targetSkill.ID), url.QueryEscape(targetSkill.Version.SemVer))
			if consumerProd != "" {
				inspectPath += "&consumer=" + url.QueryEscape(consumerProd)
			}
			if retOrigin != "" {
				inspectPath += "&return=" + url.QueryEscape(retOrigin)
			}
			item = SkillDiscoveryItem{
				SkillID:                        targetSkill.ID,
				DisplayName:                    targetSkill.DisplayName,
				Purpose:                        targetSkill.Purpose,
				Owner:                          ownerCopy,
				TenantID:                       targetSkill.TenantID,
				EnvironmentID:                  targetSkill.EnvironmentID,
				PinnedVersion:                  targetSkill.Version.SemVer,
				LifecycleState:                 targetSkill.FunctionalState,
				DiscoveryState:                 discState,
				RiskClassification:             eval.derivedRisk,
				AvailabilityStatus:             availStatus,
				IntendedConsumers:              cloneDiscoveryStrings(targetSkill.IntendedConsumers),
				IsAIPowered:                    targetSkill.Constraints.IsAIPowered,
				HasNonAIFallback:               targetSkill.Constraints.HasNonAIFallback,
				DependencyCount:                len(eval.previews),
				MissingDependencyCount:         len(eval.missingDeps),
				MissingDependencies:            eval.missingDeps,
				DependencyPreviews:             eval.previews,
				AllToolDepsAuthorized:          eval.allToolDepsAuth,
				MissingToolPermissions:         eval.missingToolPerms,
				VisibilityDistinctFromToolAuth: true,
				ToolInvokePermissionsInherited: false,
				RestrictedFieldsMasked:         false,
				ActiveConsumerLinkCount:        len(eval.visibleActiveLinks),
				DeprecationWarning:             depWarn,
				ReplacementInspectPath:         repPath,
				InspectPath:                    inspectPath,
				LinkAllowed:                    linkAllowed,
			}
		}

		if len(discSet) > 0 && !discSet[item.DiscoveryState] {
			continue
		}
		if len(riskSet) > 0 && !riskSet[item.RiskClassification] {
			continue
		}
		if availFilter != "" && item.AvailabilityStatus != availFilter {
			continue
		}
		items = append(items, item)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].SkillID != items[j].SkillID {
			return items[i].SkillID < items[j].SkillID
		}
		return items[i].PinnedVersion < items[j].PinnedVersion
	})

	uiState := "ready"
	switch {
	case sharedDegraded || hasPartialItem:
		uiState = "partial"
		if partialReason == "" {
			partialReason = "One or more discovered Skills have missing, unavailable, or degraded dependencies."
		}
	case hasStaleItem:
		uiState = "stale"
	case len(items) == 0:
		uiState = "empty"
	}

	if !req.SkipAudit {
		metricEnv := reqEnv
		if metricEnv == "" {
			metricEnv = auth.EnvironmentID
		}
		s.incDiscoveryResults(tenantID, metricEnv, len(items))
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:          s.nextID("aud-std014"),
			Action:           "discover-skills",
			TenantID:         tenantID,
			EnvironmentID:    metricEnv,
			ActorPrincipalID: auth.PrincipalID,
			ConsumerProduct:  consumerProd,
			ReturnOrigin:     retOrigin,
			Reason:           fmt.Sprintf("query=%q results=%d shared_degraded=%t", queryTrim, len(items), sharedDegraded),
			CorrelationID:    corrID,
			Timestamp:        s.nowUTC(),
		})
	}

	metrics, _ := s.computeTenantMetrics(ctx, auth, tenantID)
	return &DiscoverSkillsResult{
		TenantID:                       tenantID,
		EnvironmentID:                  reqEnv,
		Items:                          items,
		TotalVisible:                   len(items),
		UIState:                        uiState,
		SharedSearchUsed:               sharedUsed,
		SharedSearchDegraded:           sharedDegraded,
		PartialReason:                  partialReason,
		ReturnOrigin:                   retOrigin,
		ContextEnvelope:                ctxProj,
		Metrics:                        metrics,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corrID,
		AssessedAt:                     s.nowUTC(),
	}, nil
}

// -------------------------------------------------------------------------
// Class 0/1 — InspectSkillReuse
// -------------------------------------------------------------------------

// InspectSkillReuse inspects one Skill version's reuse readiness, dependency previews,
// independent Tool invocation authorization (Given 1), missing dependencies (Given 2),
// deterministic AI-off compatibility suggestions (Given 3), and active explicit consumer links.
func (s *SkillDiscoveryService) InspectSkillReuse(
	ctx context.Context,
	auth AuthContext,
	req InspectSkillReuseRequest,
) (*SkillReuseInspectionResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillDiscoveryBaseAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	ver := strings.TrimSpace(req.Version)
	if ver != "" && !isStrictPinnedSkillSemVer(ver) {
		return nil, NewError(ErrorCodeInvalidInput, "version must be an explicit pinned SemVer", corrID, 400, false)
	}
	consumerProd := ""
	if strings.TrimSpace(req.ConsumerProduct) != "" {
		if isFutureDeferredConsumerProduct(req.ConsumerProduct) {
			return nil, NewError(ErrorCodeInvalidInput, "Workflow/Agent consumer binding remains deferred to STD-2/STD-3 (CAP-STD-014 §4, §26)", corrID, 400, false)
		}
		cp, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
		if !ok {
			return nil, NewError(ErrorCodeInvalidInput, "consumer_product must be studio, command, or investigate", corrID, 400, false)
		}
		consumerProd = cp
	}
	if req.ConsumerObjectRef != "" {
		if err := validateConsumerObjectRef(req.ConsumerObjectRef); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid consumer_object_ref", corrID, 400, false)
		}
	}
	retOrigin := strings.TrimSpace(req.ReturnOrigin)
	if retOrigin != "" && (hasControlRune(req.ReturnOrigin) || containsPotentialSecretLiteral(req.ReturnOrigin) || len(retOrigin) > 256) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid return_origin", corrID, 400, false)
	}

	sk, err := s.lookupPinnedSkillForDiscovery(ctx, tenantID, strings.TrimSpace(req.SkillID), ver)
	if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}
	if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}

	effEnv := sk.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = auth.EnvironmentID
	}

	var ctxProj *contextenvelope.Result
	if retOrigin != "" {
		proj, pErr := s.projectConsumerContext(ctx, auth, consumerProd, tenantID, effEnv, retOrigin, PermStudioLibraryRead, corrID)
		if pErr != nil {
			return nil, pErr
		}
		ctxProj = &proj
		retOrigin = proj.ReturnOrigin
	}

	now := s.nowUTC()
	if !auth.HasPermission(PermStudioSkillRead) {
		stub := makeRestrictedSkillDiscoveryStub(sk)
		if !req.SkipAudit {
			s.appendAudit(SkillDiscoveryAuditRecord{
				EventID:          s.nextID("aud-std014"),
				Action:           "inspect-skill-reuse",
				TenantID:         tenantID,
				EnvironmentID:    effEnv,
				ActorPrincipalID: auth.PrincipalID,
				SkillID:          sk.ID,
				PinnedVersion:    sk.Version.SemVer,
				DiscoveryState:   SkillDiscoveryRestricted,
				ReturnOrigin:     retOrigin,
				Reason:           "restricted-stub-masked",
				CorrelationID:    corrID,
				Timestamp:        now,
			})
		}
		metrics, _ := s.computeTenantMetrics(ctx, auth, tenantID)
		return &SkillReuseInspectionResult{
			SkillID:                        stub.SkillID,
			DisplayName:                    stub.DisplayName,
			TenantID:                       stub.TenantID,
			EnvironmentID:                  stub.EnvironmentID,
			PinnedVersion:                  stub.PinnedVersion,
			LifecycleState:                 stub.LifecycleState,
			DiscoveryState:                 SkillDiscoveryRestricted,
			UIState:                        "restricted",
			SkillVisible:                   true,
			RestrictedFieldsMasked:         true,
			Owner:                          stub.Owner,
			RiskClassification:             RiskClassificationLow,
			AvailabilityStatus:             "restricted",
			ActiveLinks:                    []*ConsumerSkillLink{},
			ReturnOrigin:                   retOrigin,
			ContextEnvelope:                ctxProj,
			Metrics:                        metrics,
			VisibilityDistinctFromToolAuth: true,
			ToolInvokePermissionsInherited: false,
			AutoBound:                      false,
			NoSilentUpgrade:                true,
			DeterministicEvaluated:         true,
			AIRequired:                     false,
			IsExecutable:                   false,
			DeploymentDeferredSTD4:         true,
			CorrelationID:                  corrID,
			InspectedAt:                    now,
		}, nil
	}

	eval := s.evaluateSkillReuseDetails(ctx, auth, tenantID, reqEnv, effEnv, sk, corrID)
	discState, availStatus, _ := deriveDiscoveryAndAvailability(sk, eval, consumerProd, false)
	suggestions := buildDeterministicCompatibilitySuggestions(sk, eval, consumerProd, discState)

	var compat *SkillConsumerCompatibilityResult
	if consumerProd != "" {
		var cErr *ErrorEnvelope
		compat, cErr = s.AssessSkillConsumerCompatibility(ctx, auth, AssessSkillConsumerCompatibilityRequest{
			TenantRef:         tenantID,
			EnvironmentID:     reqEnv,
			SkillID:           sk.ID,
			Version:           sk.Version.SemVer,
			ConsumerProduct:   consumerProd,
			ConsumerObjectRef: req.ConsumerObjectRef,
			AIEnabled:         req.AIEnabled,
			CorrelationID:     corrID,
			SkipAudit:         true,
		})
		if cErr == nil && compat != nil {
			discState = compat.DiscoveryState
			suggestions = compat.Suggestions
		}
	}

	uiState := "ready"
	if discState == SkillDiscoveryPartial {
		uiState = "partial"
	} else if eval.hasStaleOrDegraded {
		uiState = "stale"
	}

	if !req.SkipAudit {
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:           s.nextID("aud-std014"),
			Action:            "inspect-skill-reuse",
			TenantID:          tenantID,
			EnvironmentID:     effEnv,
			ActorPrincipalID:  auth.PrincipalID,
			SkillID:           sk.ID,
			PinnedVersion:     sk.Version.SemVer,
			ConsumerProduct:   consumerProd,
			ConsumerObjectRef: strings.TrimSpace(req.ConsumerObjectRef),
			DiscoveryState:    discState,
			ReturnOrigin:      retOrigin,
			Reason:            "reuse-inspected",
			CorrelationID:     corrID,
			Timestamp:         now,
		})
	}

	ownerCopy := sk.Owner
	ownerCopy.Normalize()
	metrics, _ := s.computeTenantMetrics(ctx, auth, tenantID)
	return &SkillReuseInspectionResult{
		SkillID:                        sk.ID,
		DisplayName:                    sk.DisplayName,
		TenantID:                       sk.TenantID,
		EnvironmentID:                  sk.EnvironmentID,
		PinnedVersion:                  sk.Version.SemVer,
		LifecycleState:                 sk.FunctionalState,
		DiscoveryState:                 discState,
		UIState:                        uiState,
		SkillVisible:                   true,
		RestrictedFieldsMasked:         false,
		Owner:                          ownerCopy,
		RiskClassification:             eval.derivedRisk,
		AvailabilityStatus:             availStatus,
		IntendedConsumers:              cloneDiscoveryStrings(sk.IntendedConsumers),
		DependencyPreviews:             eval.previews,
		MissingDependencies:            eval.missingDeps,
		AllToolDependenciesAuthorized:  eval.allToolDepsAuth,
		MissingToolPermissions:         eval.missingToolPerms,
		Compatibility:                  compat,
		Suggestions:                    suggestions,
		ActiveLinks:                    eval.visibleActiveLinks,
		PermissionFilteredLinksCount:   eval.hiddenLinksCount,
		ReplacementRef:                 eval.replacementRef,
		ReturnOrigin:                   retOrigin,
		ContextEnvelope:                ctxProj,
		Metrics:                        metrics,
		VisibilityDistinctFromToolAuth: true,
		ToolInvokePermissionsInherited: false,
		AutoBound:                      false,
		NoSilentUpgrade:                true,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corrID,
		InspectedAt:                    now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 1 — AssessSkillConsumerCompatibility (Deterministic AI-Off Check)
// -------------------------------------------------------------------------

// AssessSkillConsumerCompatibility evaluates deterministic consumer reuse compatibility without AI (§12, §13, §25).
func (s *SkillDiscoveryService) AssessSkillConsumerCompatibility(
	ctx context.Context,
	auth AuthContext,
	req AssessSkillConsumerCompatibilityRequest,
) (*SkillConsumerCompatibilityResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.skillStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}
	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	ver := strings.TrimSpace(req.Version)
	if ver != "" && !isStrictPinnedSkillSemVer(ver) {
		return nil, NewError(ErrorCodeInvalidInput, "version must be an explicit pinned SemVer", corrID, 400, false)
	}
	if isFutureDeferredConsumerProduct(req.ConsumerProduct) {
		return nil, NewError(ErrorCodeInvalidInput, "Workflow/Agent consumer binding remains deferred to STD-2/STD-3 (CAP-STD-014 §4, §26)", corrID, 400, false)
	}
	consumerProd, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
	if !ok {
		return nil, NewError(ErrorCodeInvalidInput, "consumer_product must be studio, command, or investigate", corrID, 400, false)
	}
	if req.ConsumerObjectRef != "" {
		if err := validateConsumerObjectRef(req.ConsumerObjectRef); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid consumer_object_ref", corrID, 400, false)
		}
	}

	sk, err := s.lookupPinnedSkillForDiscovery(ctx, tenantID, strings.TrimSpace(req.SkillID), ver)
	if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}
	if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}

	effEnv := sk.EnvironmentID
	if effEnv == "" {
		effEnv = reqEnv
	}
	if effEnv == "" {
		effEnv = auth.EnvironmentID
	}

	eval := s.evaluateSkillReuseDetails(ctx, auth, tenantID, reqEnv, effEnv, sk, corrID)
	var blocking []string
	var warnings []string

	if !skillIntendedConsumerMatches(sk.IntendedConsumers, consumerProd) {
		blocking = append(blocking, fmt.Sprintf("consumer_product %q is incompatible with Skill intended_consumers (%s)", consumerProd, strings.Join(sk.IntendedConsumers, ", ")))
	}
	switch sk.FunctionalState {
	case SkillStateDraft, SkillStateReviewReady:
		blocking = append(blocking, fmt.Sprintf("Skill version %s is in non-available state %q", sk.Version.SemVer, sk.FunctionalState))
	case SkillStateDisabled:
		blocking = append(blocking, fmt.Sprintf("Skill version %s is disabled and cannot accept new consumer links", sk.Version.SemVer))
	case SkillStateSuperseded:
		blocking = append(blocking, fmt.Sprintf("Skill version %s is superseded by %s; link the replacement explicitly instead of silent upgrade", sk.Version.SemVer, sk.SupersededBy))
	case SkillStateRetiredReference:
		blocking = append(blocking, fmt.Sprintf("Skill version %s is retired-reference (read-only historical reference)", sk.Version.SemVer))
	case SkillStatePartial:
		blocking = append(blocking, fmt.Sprintf("Skill version %s is in partial state due to unresolved dependencies", sk.Version.SemVer))
	case SkillStateDeprecated:
		warnings = append(warnings, fmt.Sprintf("Skill version %s is deprecated; explicit acknowledge_deprecated=true required to pin (no silent upgrade).", sk.Version.SemVer))
		if !req.AcknowledgeDeprecated {
			blocking = append(blocking, "deprecated Skill version requires explicit acknowledge_deprecated=true confirmation")
		}
	}
	if eval.hasCycle {
		blocking = append(blocking, "cyclic Skill dependency detected")
	}
	if eval.hasRequiredDepGap {
		blocking = append(blocking, fmt.Sprintf("missing or unavailable required dependencies: %s (no silent substitution)", strings.Join(eval.missingDeps, ", ")))
	}
	if eval.hasStaleOrDegraded {
		blocking = append(blocking, "one or more required pinned Tool/Settings dependencies are degraded or stale")
	}
	if skillMissingAIFallback(sk, eval) {
		blocking = append(blocking, "AI-powered Skill or required child Skill lacks a documented deterministic non-AI fallback (REQ-PROD-016)")
	}
	if !eval.allToolDepsAuth {
		warnings = append(warnings, fmt.Sprintf("Independent Tool invocation permissions are absent or not yet eligible (%s); Skill visibility and reuse linking NEVER inherit Tool invoke rights (CAP-STD-014 §14, §21, §25 Given 1).", strings.Join(eval.missingToolPerms, ", ")))
	}

	discState, _, _ := deriveDiscoveryAndAvailability(sk, eval, consumerProd, false)
	compatForLinking := len(blocking) == 0

	suggestions := buildDeterministicCompatibilitySuggestions(sk, eval, consumerProd, discState)
	now := s.nowUTC()

	if !req.SkipAudit {
		if !compatForLinking {
			s.incCompatibilityFailure(tenantID, effEnv)
		}
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:           s.nextID("aud-std014"),
			Action:            "assess-consumer-compatibility",
			TenantID:          tenantID,
			EnvironmentID:     effEnv,
			ActorPrincipalID:  auth.PrincipalID,
			SkillID:           sk.ID,
			PinnedVersion:     sk.Version.SemVer,
			ConsumerProduct:   consumerProd,
			ConsumerObjectRef: strings.TrimSpace(req.ConsumerObjectRef),
			DiscoveryState:    discState,
			Reason:            fmt.Sprintf("compatible=%t blocking=%d", compatForLinking, len(blocking)),
			CorrelationID:     corrID,
			Timestamp:         now,
		})
	}

	return &SkillConsumerCompatibilityResult{
		SkillID:                        sk.ID,
		PinnedVersion:                  sk.Version.SemVer,
		TenantID:                       sk.TenantID,
		EnvironmentID:                  sk.EnvironmentID,
		LifecycleState:                 sk.FunctionalState,
		DiscoveryState:                 discState,
		CompatibleForLinking:           compatForLinking,
		SkillVisible:                   true,
		RestrictedFieldsMasked:         false,
		ConsumerProduct:                consumerProd,
		ConsumerObjectRef:              strings.TrimSpace(req.ConsumerObjectRef),
		ConsumerOwner:                  consumerOwnerLabel(consumerProd),
		BlockingReasons:                blocking,
		Warnings:                       warnings,
		MissingDependencies:            eval.missingDeps,
		DependencyPreviews:             eval.previews,
		AllToolDependenciesAuthorized:  eval.allToolDepsAuth,
		MissingToolPermissions:         eval.missingToolPerms,
		Suggestions:                    suggestions,
		ReplacementRef:                 eval.replacementRef,
		VisibilityDistinctFromToolAuth: true,
		ToolInvokePermissionsInherited: false,
		SilentUpgradeBlocked:           true,
		NoAutoBinding:                  true,
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corrID,
		AssessedAt:                     now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 2 — CreateConsumerSkillLink (Explicit Version-Pinned Reference, Zero Auto-Binding)
// -------------------------------------------------------------------------

// CreateConsumerSkillLink persists an explicit, version-pinned consumer reuse link (CAP-STD-014 §10, §12, §16, §17, §20).
// Studio owns ONLY this Studio-side link reference and NEVER mutates external Command/Investigate consumer objects.
func (s *SkillDiscoveryService) CreateConsumerSkillLink(
	ctx context.Context,
	auth AuthContext,
	req CreateConsumerSkillLinkRequest,
) (*CreateConsumerSkillLinkResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.skillStore == nil || s.linkStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery link store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}

	now := s.nowUTC()
	auditEnv := reqEnv
	if auditEnv == "" {
		auditEnv = auth.EnvironmentID
	}
	// Anti-bypass trap checks (CAP-STD-014 §4, §10, §23, §24, §26).
	if strings.TrimSpace(req.RawSecret) != "" {
		return nil, NewError(ErrorCodeRestrictedInput, "raw secrets are strictly forbidden in consumer reuse links", corrID, 400, false)
	}
	if req.AutoBind || req.AutoBindWorkflow || req.AutoBindAgent || req.DeployOnLink {
		s.incSilentBindingViolation(tenantID, auditEnv)
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:           s.nextID("aud-std014"),
			Action:            "blocked-silent-binding",
			TenantID:          tenantID,
			EnvironmentID:     auditEnv,
			ActorPrincipalID:  auth.PrincipalID,
			SkillID:           strings.TrimSpace(req.SkillID),
			PinnedVersion:     strings.TrimSpace(req.PinnedVersion),
			ConsumerProduct:   strings.TrimSpace(req.ConsumerProduct),
			ConsumerObjectRef: strings.TrimSpace(req.ConsumerObjectRef),
			Reason:            "auto-binding or deploy-on-link flag rejected fail-closed",
			CorrelationID:     corrID,
			Timestamp:         now,
		})
		return nil, NewError(ErrorCodeInvalidInput, "silent auto-binding, Workflow/Agent auto-binding, and deployment on link are permanently forbidden (CAP-STD-014 §4, §24, §26)", corrID, 400, false)
	}
	if isFutureDeferredConsumerProduct(req.ConsumerProduct) {
		s.incSilentBindingViolation(tenantID, auditEnv)
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:           s.nextID("aud-std014"),
			Action:            "blocked-silent-binding",
			TenantID:          tenantID,
			EnvironmentID:     auditEnv,
			ActorPrincipalID:  auth.PrincipalID,
			SkillID:           strings.TrimSpace(req.SkillID),
			PinnedVersion:     strings.TrimSpace(req.PinnedVersion),
			ConsumerProduct:   strings.TrimSpace(req.ConsumerProduct),
			ConsumerObjectRef: strings.TrimSpace(req.ConsumerObjectRef),
			Reason:            "deferred workflow/agent consumer binding rejected fail-closed",
			CorrelationID:     corrID,
			Timestamp:         now,
		})
		return nil, NewError(ErrorCodeInvalidInput, "Workflow/Agent consumer binding remains deferred to STD-2/STD-3 (CAP-STD-014 §4, §26)", corrID, 400, false)
	}
	if !req.ExplicitConfirmation {
		s.incSilentBindingViolation(tenantID, auditEnv)
		s.appendAudit(SkillDiscoveryAuditRecord{
			EventID:           s.nextID("aud-std014"),
			Action:            "blocked-silent-binding",
			TenantID:          tenantID,
			EnvironmentID:     auditEnv,
			ActorPrincipalID:  auth.PrincipalID,
			SkillID:           strings.TrimSpace(req.SkillID),
			PinnedVersion:     strings.TrimSpace(req.PinnedVersion),
			ConsumerProduct:   strings.TrimSpace(req.ConsumerProduct),
			ConsumerObjectRef: strings.TrimSpace(req.ConsumerObjectRef),
			Reason:            "explicit_confirmation=false rejected (no silent binding)",
			CorrelationID:     corrID,
			Timestamp:         now,
		})
		return nil, NewError(ErrorCodeInvalidInput, "explicit_confirmation=true is required to create a consumer Skill link (no silent binding)", corrID, 400, false)
	}

	if validateStoreIdentifier(req.SkillID, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	pinnedVer := strings.TrimSpace(req.PinnedVersion)
	if !isStrictPinnedSkillSemVer(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned_version must be an explicit immutable SemVer (floating ranges/latest are forbidden)", corrID, 400, false)
	}
	consumerProd, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
	if !ok {
		return nil, NewError(ErrorCodeInvalidInput, "consumer_product must be studio, command, or investigate", corrID, 400, false)
	}
	if err := validateConsumerObjectRef(req.ConsumerObjectRef); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "consumer_object_ref is required and must be a valid safe identifier", corrID, 400, false)
	}
	reasonTrim := strings.TrimSpace(req.Reason)
	if reasonTrim == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required for Class 2 consumer Skill link creation", corrID, 400, false)
	}
	if hasControlRune(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "reason contains invalid control characters", corrID, 400, false)
	}
	if containsPotentialSecretLiteral(req.Reason) {
		return nil, NewError(ErrorCodeRestrictedInput, "reason must not contain raw secret values", corrID, 400, false)
	}
	retOrigin := strings.TrimSpace(req.ReturnOrigin)
	if retOrigin != "" && (hasControlRune(req.ReturnOrigin) || containsPotentialSecretLiteral(req.ReturnOrigin) || len(retOrigin) > 256) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid return_origin", corrID, 400, false)
	}

	sk, err := s.lookupPinnedSkillForDiscovery(ctx, tenantID, strings.TrimSpace(req.SkillID), pinnedVer)
	if err != nil || sk == nil || !EnvironmentVisibleToCaller(auth, sk.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}
	if reqEnv != "" && sk.EnvironmentID != "" && sk.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.SkillID, tenantID, corrID)
	}

	// Deterministic compatibility gate (AI off).
	compat, cErrEnv := s.AssessSkillConsumerCompatibility(ctx, auth, AssessSkillConsumerCompatibilityRequest{
		TenantRef:             tenantID,
		EnvironmentID:         reqEnv,
		SkillID:               sk.ID,
		Version:               sk.Version.SemVer,
		ConsumerProduct:       consumerProd,
		ConsumerObjectRef:     strings.TrimSpace(req.ConsumerObjectRef),
		AcknowledgeDeprecated: req.AcknowledgeDeprecated,
		AIEnabled:             false,
		CorrelationID:         corrID,
		SkipAudit:             true,
	})
	if cErrEnv != nil {
		return nil, cErrEnv
	}
	// Effective environment for link persistence & context envelope (L2 P1-1):
	// tenant-scoped Skills (sk.EnvironmentID == "") MUST bind links to caller's active/requested env, never "".
	envForCtx := sk.EnvironmentID
	if envForCtx == "" {
		envForCtx = reqEnv
	}
	if envForCtx == "" {
		envForCtx = auth.EnvironmentID
	}

	if !compat.CompatibleForLinking {
		s.incCompatibilityFailure(tenantID, envForCtx)
		return nil, NewError(
			ErrorCodeInvalidInput,
			fmt.Sprintf("consumer Skill link blocked (%s): %s", compat.DiscoveryState, strings.Join(compat.BlockingReasons, "; ")),
			corrID,
			400,
			false,
		)
	}

	// CAP-SET-004 server-authorized return-origin context envelope.
	proj, pErr := s.projectConsumerContext(ctx, auth, consumerProd, tenantID, envForCtx, retOrigin, PermStudioSkillManage, corrID)
	if pErr != nil {
		return nil, pErr
	}
	verifiedReturn := proj.ReturnOrigin

	link := &ConsumerSkillLink{
		LinkID:                         s.nextID("slink"),
		TenantID:                       tenantID,
		EnvironmentID:                  envForCtx,
		SkillID:                        sk.ID,
		PinnedVersion:                  sk.Version.SemVer,
		SkillVersionID:                 sk.Version.VersionID,
		SkillStateAtLink:               sk.FunctionalState,
		DeprecatedAtLinkTime:           sk.FunctionalState == SkillStateDeprecated,
		ConsumerProduct:                consumerProd,
		ConsumerObjectRef:              strings.TrimSpace(req.ConsumerObjectRef),
		ConsumerOwner:                  consumerOwnerLabel(consumerProd),
		Status:                         ConsumerSkillLinkActive,
		ExplicitConfirmation:           true,
		AutoBound:                      false,
		NoSilentUpgrade:                true,
		ToolInvokePermissionsInherited: false,
		ExecutionAuthorized:            false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		ReturnOrigin:                   verifiedReturn,
		CompatibilitySnapshot: SkillCompatibilitySnapshot{
			DiscoveryState:                 compat.DiscoveryState,
			OverallCompatible:              compat.CompatibleForLinking,
			MissingDependencies:            cloneDiscoveryStrings(compat.MissingDependencies),
			AllToolDependenciesAuthorized:  compat.AllToolDependenciesAuthorized,
			MissingToolPermissions:         cloneDiscoveryStrings(compat.MissingToolPermissions),
			ToolInvokePermissionsInherited: false,
			AssessedAt:                     now,
		},
		CreatedBy:     sanitizeAuditActor(auth.PrincipalID),
		CreatedAt:     now,
		Reason:        reasonTrim,
		CorrelationID: corrID,
		Revision:      1,
	}

	if err := s.linkStore.Create(ctx, link); err != nil {
		if err == ErrAssetAlreadyExists {
			return nil, NewAssetAlreadyExistsError(fmt.Sprintf("%s@%s->%s:%s", sk.ID, sk.Version.SemVer, consumerProd, link.ConsumerObjectRef), corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to persist consumer Skill link", corrID, 500, false)
	}

	s.appendAudit(SkillDiscoveryAuditRecord{
		EventID:           s.nextID("aud-std014"),
		Action:            "create-consumer-link",
		TenantID:          tenantID,
		EnvironmentID:     envForCtx,
		ActorPrincipalID:  auth.PrincipalID,
		SkillID:           sk.ID,
		PinnedVersion:     sk.Version.SemVer,
		ConsumerProduct:   consumerProd,
		ConsumerObjectRef: link.ConsumerObjectRef,
		LinkID:            link.LinkID,
		DiscoveryState:    compat.DiscoveryState,
		ReturnOrigin:      verifiedReturn,
		Reason:            reasonTrim,
		CorrelationID:     corrID,
		Timestamp:         now,
	})

	outLink := link.Clone()
	s.hydrateLinkDriftHint(ctx, auth, tenantID, outLink)
	return &CreateConsumerSkillLinkResult{
		Link:                           outLink,
		Compatibility:                  compat,
		ContextEnvelope:                &proj,
		AutoBound:                      false,
		NoSilentUpgrade:                true,
		ToolInvokePermissionsInherited: false,
		ExecutionAuthorized:            false,
		IsExecutable:                   false,
		DeploymentDeferredSTD4:         true,
		CorrelationID:                  corrID,
		CreatedAt:                      now,
	}, nil
}

// -------------------------------------------------------------------------
// Class 0 — ListConsumerSkillLinks (With Live Drift Hints & Anti-Disclosure Count)
// -------------------------------------------------------------------------

// ListConsumerSkillLinks returns authorized consumer reuse links annotated with live drift hints
// without ever mutating PinnedVersion, plus an opaque PermissionFilteredCount for same-tenant hidden links.
func (s *SkillDiscoveryService) ListConsumerSkillLinks(
	ctx context.Context,
	auth AuthContext,
	req ListConsumerSkillLinksRequest,
) (*ListConsumerSkillLinksResult, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.linkStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill link store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}
	skillFilter := strings.TrimSpace(req.SkillID)
	if skillFilter != "" && validateStoreIdentifier(skillFilter, "skill_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, 400, false)
	}
	verFilter := strings.TrimSpace(req.PinnedVersion)
	if verFilter != "" && !isStrictPinnedSkillSemVer(verFilter) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid pinned_version", corrID, 400, false)
	}
	consumerFilter := ""
	if strings.TrimSpace(req.ConsumerProduct) != "" {
		cp, ok := normalizeSkillConsumerProduct(req.ConsumerProduct)
		if !ok {
			return nil, NewError(ErrorCodeInvalidFilterParameter, "consumer_product must be studio, command, or investigate", corrID, 400, false)
		}
		consumerFilter = cp
	}
	objFilter := strings.TrimSpace(req.ConsumerObjectRef)
	if objFilter != "" {
		if err := validateConsumerObjectRef(objFilter); err != nil {
			return nil, NewError(ErrorCodeInvalidFilterParameter, "invalid consumer_object_ref", corrID, 400, false)
		}
	}

	var (
		rawLinks []*ConsumerSkillLink
		err      error
	)
	if skillFilter != "" {
		rawLinks, err = s.linkStore.ListBySkill(ctx, tenantID, skillFilter)
	} else {
		rawLinks, err = s.linkStore.ListByTenant(ctx, tenantID)
	}
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to list consumer Skill links", corrID, 500, false)
	}

	visible := make([]*ConsumerSkillLink, 0, len(rawLinks))
	filteredCount := 0
	for _, l := range rawLinks {
		if l == nil || l.TenantID != tenantID {
			continue
		}
		if !req.IncludeRevoked && l.Status != ConsumerSkillLinkActive {
			continue
		}
		if !EnvironmentVisibleToCaller(auth, l.EnvironmentID) {
			filteredCount++
			continue
		}
		if reqEnv != "" && l.EnvironmentID != "" && l.EnvironmentID != reqEnv {
			continue
		}
		if verFilter != "" && l.PinnedVersion != verFilter {
			continue
		}
		if consumerFilter != "" && l.ConsumerProduct != consumerFilter {
			continue
		}
		if objFilter != "" && l.ConsumerObjectRef != objFilter {
			continue
		}
		cp := l.Clone()
		s.hydrateLinkDriftHint(ctx, auth, tenantID, cp)
		visible = append(visible, cp)
	}

	return &ListConsumerSkillLinksResult{
		TenantID:                       tenantID,
		EnvironmentID:                  reqEnv,
		Links:                          visible,
		PermissionFilteredCount:        filteredCount,
		NoSilentUpgrade:                true,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		CorrelationID:                  corrID,
	}, nil
}

// -------------------------------------------------------------------------
// Class 2 — RevokeConsumerSkillLink (Non-Destructive CAS Revocation)
// -------------------------------------------------------------------------

// RevokeConsumerSkillLink transitions an active explicit consumer link to "revoked" with CAS revision protection.
func (s *SkillDiscoveryService) RevokeConsumerSkillLink(
	ctx context.Context,
	auth AuthContext,
	req RevokeConsumerSkillLinkRequest,
) (*ConsumerSkillLink, *ErrorEnvelope) {
	corrID, cErr := validateSkillCorrelationID(req.CorrelationID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil || s.linkStore == nil {
		return nil, NewError(ErrorCodeInternalError, "skill link store unavailable", corrID, 500, false)
	}
	if errEnv := checkSkillManageAuth(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	reqEnv, envErr := validateCompositionReqEnv(auth, req.EnvironmentID, corrID)
	if envErr != nil {
		return nil, envErr
	}
	if validateStoreIdentifier(req.LinkID, "link_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid link_id", corrID, 400, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, NewError(ErrorCodeInvalidInput, "expected_revision is required", corrID, 400, false)
	}
	reasonTrim := strings.TrimSpace(req.Reason)
	if reasonTrim == "" {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required to revoke consumer Skill link", corrID, 400, false)
	}
	if hasControlRune(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "reason contains invalid control characters", corrID, 400, false)
	}
	if containsPotentialSecretLiteral(req.Reason) {
		return nil, NewError(ErrorCodeRestrictedInput, "reason must not contain raw secret values", corrID, 400, false)
	}

	existing, err := s.linkStore.Get(ctx, tenantID, strings.TrimSpace(req.LinkID))
	if err != nil || existing == nil || !EnvironmentVisibleToCaller(auth, existing.EnvironmentID) {
		return nil, NewAssetNotFoundError(req.LinkID, tenantID, corrID)
	}
	if reqEnv != "" && existing.EnvironmentID != "" && existing.EnvironmentID != reqEnv {
		return nil, NewAssetNotFoundError(req.LinkID, tenantID, corrID)
	}
	if existing.Status == ConsumerSkillLinkRevoked {
		return nil, NewError(ErrorCodeImmutableAssetMutation, fmt.Sprintf("consumer Skill link %q is already revoked", existing.LinkID), corrID, 400, false)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, NewConcurrencyConflictError(existing.LinkID, corrID)
	}

	now := s.nowUTC()
	updated := existing.Clone()
	updated.Status = ConsumerSkillLinkRevoked
	updated.RevokedBy = sanitizeAuditActor(auth.PrincipalID)
	updated.RevokedAt = &now
	updated.RevocationReason = reasonTrim
	updated.Revision = existing.Revision + 1

	if err := s.linkStore.Update(ctx, updated, req.ExpectedRevision); err != nil {
		if err == ErrConcurrencyConflict {
			return nil, NewConcurrencyConflictError(existing.LinkID, corrID)
		}
		return nil, NewError(ErrorCodeInternalError, "failed to revoke consumer Skill link", corrID, 500, false)
	}

	s.appendAudit(SkillDiscoveryAuditRecord{
		EventID:           s.nextID("aud-std014"),
		Action:            "revoke-consumer-link",
		TenantID:          tenantID,
		EnvironmentID:     updated.EnvironmentID,
		ActorPrincipalID:  auth.PrincipalID,
		SkillID:           updated.SkillID,
		PinnedVersion:     updated.PinnedVersion,
		ConsumerProduct:   updated.ConsumerProduct,
		ConsumerObjectRef: updated.ConsumerObjectRef,
		LinkID:            updated.LinkID,
		Reason:            reasonTrim,
		CorrelationID:     corrID,
		Timestamp:         now,
	})
	s.hydrateLinkDriftHint(ctx, auth, tenantID, updated)
	return updated, nil
}

// -------------------------------------------------------------------------
// CAP-STD-014 §23 Metrics & §20 Scrubbed Audit Trail
// -------------------------------------------------------------------------

func (s *SkillDiscoveryService) computeTenantMetrics(ctx context.Context, auth AuthContext, tenantID string) (SkillDiscoveryMetrics, error) {
	var m SkillDiscoveryMetrics
	hasSkillRead := auth.HasPermission(PermStudioSkillRead)
	s.mu.RLock()
	for k, bucket := range s.tenantMetric {
		if k.tenantID != tenantID || bucket == nil || !EnvironmentVisibleToCaller(auth, k.envID) {
			continue
		}
		m.DiscoveryResultCount += bucket.DiscoveryResultCount
		if hasSkillRead {
			m.CompatibilityFailureCount += bucket.CompatibilityFailureCount
			m.SilentBindingViolationCount += bucket.SilentBindingViolationCount
		}
	}
	s.mu.RUnlock()

	// Mask live link counts to 0 for PermStudioLibraryRead-only callers (L2 P3-2 anti-disclosure parity).
	if !hasSkillRead {
		return m, nil
	}

	if s.linkStore != nil {
		links, err := s.linkStore.ListByTenant(ctx, tenantID)
		if err != nil {
			return m, err
		}
		activeCount := 0
		deprecatedCount := 0
		for _, l := range links {
			if l == nil || l.Status != ConsumerSkillLinkActive || !EnvironmentVisibleToCaller(auth, l.EnvironmentID) {
				continue
			}
			activeCount++
			isDep := l.DeprecatedAtLinkTime
			if !isDep && s.skillStore != nil {
				if sk, sErr := s.skillStore.GetByVersion(ctx, tenantID, l.SkillID, l.PinnedVersion); sErr == nil && sk != nil && sk.FunctionalState == SkillStateDeprecated {
					isDep = true
				}
			}
			if isDep {
				deprecatedCount++
			}
		}
		m.ExplicitReuseLinkCount = activeCount
		m.DeprecatedReuseCount = deprecatedCount
	}
	return m, nil
}

// GetDiscoveryMetrics returns tenant-scoped CAP-STD-014 §23 metrics.
func (s *SkillDiscoveryService) GetDiscoveryMetrics(ctx context.Context, auth AuthContext, tenantRef, corrID string) (*SkillDiscoveryMetrics, *ErrorEnvelope) {
	corr, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery service unavailable", corr, 500, false)
	}
	if errEnv := checkSkillDiscoveryBaseAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	m, err := s.computeTenantMetrics(ctx, auth, strings.TrimSpace(tenantRef))
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to compute discovery metrics", corr, 500, false)
	}
	return &m, nil
}

// ListDiscoveryAudit returns tenant- and environment-filtered scrubbed CAP-STD-014 §20 audit records.
func (s *SkillDiscoveryService) ListDiscoveryAudit(ctx context.Context, auth AuthContext, tenantRef, corrID string) ([]SkillDiscoveryAuditRecord, *ErrorEnvelope) {
	corr, cErr := validateSkillCorrelationID(corrID)
	if cErr != nil {
		return nil, cErr
	}
	if s == nil {
		return nil, NewError(ErrorCodeInternalError, "skill discovery service unavailable", corr, 500, false)
	}
	if errEnv := checkSkillReadAuth(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SkillDiscoveryAuditRecord, 0)
	for _, rec := range s.audits {
		if rec.TenantID != tenantID || !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}
