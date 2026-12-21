package platformsettings

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DependencyKind classifies Platform Settings-owned dependencies consumed by CMDR Studio (CAP-STD-015).
type DependencyKind string

const (
	DependencyKindProvider    DependencyKind = "provider"
	DependencyKindRuntime     DependencyKind = "runtime"
	DependencyKindIntegration DependencyKind = "integration"
)

// IsValid reports whether k is a supported Settings dependency projection kind.
func (k DependencyKind) IsValid() bool {
	switch k {
	case DependencyKindProvider, DependencyKindRuntime, DependencyKindIntegration:
		return true
	default:
		return false
	}
}

// DependencyHealthState represents the 6 canonical CAP-STD-015 functional dependency states.
type DependencyHealthState string

const (
	DependencyStateAvailable    DependencyHealthState = "available"
	DependencyStateDegraded     DependencyHealthState = "degraded"
	DependencyStateUnavailable  DependencyHealthState = "unavailable"
	DependencyStateStale        DependencyHealthState = "stale"
	DependencyStateUnauthorized DependencyHealthState = "unauthorized"
	DependencyStateIncompatible DependencyHealthState = "incompatible"
)

// IsValid reports whether st is one of the 6 canonical CAP-STD-015 states.
func (st DependencyHealthState) IsValid() bool {
	switch st {
	case DependencyStateAvailable, DependencyStateDegraded, DependencyStateUnavailable,
		DependencyStateStale, DependencyStateUnauthorized, DependencyStateIncompatible:
		return true
	default:
		return false
	}
}

// DependencyProjection is the Settings-owned administrative identity and health projection
// for a configured Model Provider (CAP-SET-010), Integration (CAP-SET-008), or Runtime
// consumed read-only by CMDR Studio (CAP-STD-015). It never contains raw credentials.
type DependencyProjection struct {
	RefID                string                `json:"ref_id"`
	Kind                 DependencyKind        `json:"kind"`
	Owner                string                `json:"owner"` // Always "Settings"
	TenantID             string                `json:"tenant_id"`
	EnvironmentID        string                `json:"environment_id,omitempty"`
	DisplayName          string                `json:"display_name"`
	HealthState          DependencyHealthState `json:"health_state"`
	CompatibleAssetKinds []string              `json:"compatible_asset_kinds,omitempty"`
	AllowedConsumers     []string              `json:"allowed_consumers,omitempty"`
	CheckedAt            time.Time             `json:"checked_at"`
	ExpiresAt            time.Time             `json:"expires_at"`
	AuthoritativeSource  string                `json:"authoritative_source"`
	EvidenceRef          string                `json:"evidence_ref"`
	Revoked              bool                  `json:"revoked,omitempty"`
	Message              string                `json:"message,omitempty"`
	Version              uint64                `json:"version"`
	UpdatedAt            time.Time             `json:"updated_at"`
}

// Clone returns a deep copy of DependencyProjection.
func (p *DependencyProjection) Clone() *DependencyProjection {
	if p == nil {
		return nil
	}
	cp := *p
	if p.CompatibleAssetKinds != nil {
		cp.CompatibleAssetKinds = append([]string(nil), p.CompatibleAssetKinds...)
	}
	if p.AllowedConsumers != nil {
		cp.AllowedConsumers = append([]string(nil), p.AllowedConsumers...)
	}
	return &cp
}

// DependencyProjectionStore defines thread-safe, atomic persistence for Settings dependency projections.
type DependencyProjectionStore interface {
	Put(ctx context.Context, proj *DependencyProjection) error
	UpsertAtomic(ctx context.Context, tenantID, refID string, build func(existing *DependencyProjection) (*DependencyProjection, error)) (*DependencyProjection, error)
	Get(ctx context.Context, tenantID, refID string) (*DependencyProjection, error)
	List(ctx context.Context, tenantID string) ([]*DependencyProjection, error)
}

// InMemoryDependencyProjectionStore is an in-memory, deep-copy-isolated store for Settings projections.
type InMemoryDependencyProjectionStore struct {
	mu    sync.RWMutex
	items map[tenantRefKey]*DependencyProjection
}

// NewInMemoryDependencyProjectionStore creates an empty in-memory dependency projection store.
func NewInMemoryDependencyProjectionStore() *InMemoryDependencyProjectionStore {
	return &InMemoryDependencyProjectionStore{
		items: make(map[tenantRefKey]*DependencyProjection),
	}
}

func (s *InMemoryDependencyProjectionStore) Put(ctx context.Context, proj *DependencyProjection) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if proj == nil || !validIdentifier(proj.TenantID) || !validIdentifier(proj.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[tenantRefKey{tenantID: proj.TenantID, refID: proj.RefID}] = proj.Clone()
	return nil
}

func (s *InMemoryDependencyProjectionStore) UpsertAtomic(
	ctx context.Context,
	tenantID, refID string,
	build func(existing *DependencyProjection) (*DependencyProjection, error),
) (*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !validIdentifier(tenantID) || !validIdentifier(refID) {
		return nil, ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: tenantID, refID: refID}
	var cur *DependencyProjection
	if existing, ok := s.items[k]; ok {
		cur = existing.Clone()
	}
	next, err := build(cur)
	if err != nil {
		return nil, err
	}
	s.items[k] = next.Clone()
	return next.Clone(), nil
}

func (s *InMemoryDependencyProjectionStore) Get(ctx context.Context, tenantID, refID string) (*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.items[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return item.Clone(), nil
}

func (s *InMemoryDependencyProjectionStore) List(ctx context.Context, tenantID string) ([]*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*DependencyProjection, 0)
	for k, item := range s.items {
		if k.tenantID == tenantID {
			out = append(out, item.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

type dependencySnapshot struct {
	SchemaVersion int                     `json:"schema_version"`
	Projections   []*DependencyProjection `json:"projections"`
}

func validateDependencyProjectionForStore(p *DependencyProjection) error {
	if p == nil {
		return fmt.Errorf("%w: nil dependency projection", ErrInvalidIdentifier)
	}
	if !validIdentifier(p.TenantID) || !validIdentifier(p.RefID) {
		return fmt.Errorf("%w: invalid dependency projection identifiers", ErrInvalidIdentifier)
	}
	if p.EnvironmentID != "" && !validIdentifier(p.EnvironmentID) {
		return fmt.Errorf("%w: invalid dependency projection environment_id", ErrInvalidIdentifier)
	}
	if !p.Kind.IsValid() {
		return fmt.Errorf("%w: invalid dependency kind %q", ErrInvalidDependencyKind, p.Kind)
	}
	if !p.HealthState.IsValid() {
		return fmt.Errorf("%w: invalid dependency health_state %q", ErrInvalidState, p.HealthState)
	}
	if p.Owner != "" && p.Owner != CanonicalOwnerSettings {
		return fmt.Errorf("%w: unexpected dependency projection owner %q", ErrCorruptSnapshot, p.Owner)
	}
	if !p.CheckedAt.IsZero() && !p.ExpiresAt.IsZero() && !p.ExpiresAt.After(p.CheckedAt) {
		return fmt.Errorf("%w: dependency projection expires_at must follow checked_at", ErrCorruptSnapshot)
	}
	if containsRawSecretMaterial(p.DisplayName) || containsRawSecretMaterial(p.AuthoritativeSource) ||
		containsRawSecretMaterial(p.EvidenceRef) || containsRawSecretMaterial(p.Message) {
		return ErrRawSecretRejected
	}
	for _, k := range p.CompatibleAssetKinds {
		if !validIdentifier(k) {
			return fmt.Errorf("%w: invalid compatible_asset_kind", ErrInvalidIdentifier)
		}
	}
	for _, c := range p.AllowedConsumers {
		if !validIdentifier(c) {
			return fmt.Errorf("%w: invalid allowed_consumer", ErrInvalidIdentifier)
		}
	}
	return nil
}

// FileDependencyProjectionStore persists Settings dependency projections atomically with
// cross-instance file locking (Option A: reload-before-read, reload-before-write, 0600,
// 16 MiB cap, atomic temp write + fsync + rename + parent-dir fsync).
type FileDependencyProjectionStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	items            map[tenantRefKey]*DependencyProjection
}

// NewFileDependencyProjectionStore opens or initializes a durable Settings dependency projection store.
func NewFileDependencyProjectionStore(path string) (*FileDependencyProjectionStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	store := &FileDependencyProjectionStore{
		path:             cleaned,
		maxSnapshotBytes: maxSnapshotBytes,
		items:            make(map[tenantRefKey]*DependencyProjection),
	}
	unlock, err := acquireFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := store.loadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileDependencyProjectionStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileDependencyProjectionStore) loadLocked() error {
	data, exists, err := readBoundedSnapshotFile(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.items = make(map[tenantRefKey]*DependencyProjection)
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty dependency projection snapshot", ErrCorruptSnapshot)
	}
	var snap dependencySnapshot
	if err := unmarshalStrictJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[tenantRefKey]*DependencyProjection, len(snap.Projections))
	for _, p := range snap.Projections {
		if err := validateDependencyProjectionForStore(p); err != nil {
			return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
		}
		k := tenantRefKey{tenantID: p.TenantID, refID: p.RefID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate dependency projection key (%s,%s)", ErrCorruptSnapshot, p.TenantID, p.RefID)
		}
		loaded[k] = p.Clone()
	}
	s.items = loaded
	return nil
}

func (s *FileDependencyProjectionStore) writeAtomicLocked(items map[tenantRefKey]*DependencyProjection) error {
	list := make([]*DependencyProjection, 0, len(items))
	for _, p := range items {
		list = append(list, p.Clone())
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].TenantID != list[j].TenantID {
			return list[i].TenantID < list[j].TenantID
		}
		return list[i].RefID < list[j].RefID
	})
	payload, err := json.MarshalIndent(dependencySnapshot{SchemaVersion: 1, Projections: list}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeSnapshotFileAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileDependencyProjectionStore) Put(ctx context.Context, proj *DependencyProjection) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateDependencyProjectionForStore(proj); err != nil {
		return err
	}
	_, err := s.UpsertAtomic(ctx, proj.TenantID, proj.RefID, func(_ *DependencyProjection) (*DependencyProjection, error) {
		return proj.Clone(), nil
	})
	return err
}

func (s *FileDependencyProjectionStore) UpsertAtomic(
	ctx context.Context,
	tenantID, refID string,
	build func(existing *DependencyProjection) (*DependencyProjection, error),
) (*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !validIdentifier(tenantID) || !validIdentifier(refID) {
		return nil, ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	k := tenantRefKey{tenantID: tenantID, refID: refID}
	var cur *DependencyProjection
	if existing, ok := s.items[k]; ok {
		cur = existing.Clone()
	}
	nextProj, err := build(cur)
	if err != nil {
		return nil, err
	}
	if err := validateDependencyProjectionForStore(nextProj); err != nil {
		return nil, err
	}
	next := make(map[tenantRefKey]*DependencyProjection, len(s.items)+1)
	for ek, ev := range s.items {
		next[ek] = ev
	}
	next[k] = nextProj.Clone()
	if err := s.writeAtomicLocked(next); err != nil {
		return nil, err
	}
	s.items = next
	return nextProj.Clone(), nil
}

func (s *FileDependencyProjectionStore) Get(ctx context.Context, tenantID, refID string) (*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	item, ok := s.items[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return item.Clone(), nil
}

func (s *FileDependencyProjectionStore) List(ctx context.Context, tenantID string) ([]*DependencyProjection, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]*DependencyProjection, 0)
	for k, item := range s.items {
		if k.tenantID == tenantID {
			out = append(out, item.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

// UpsertDependencyProjectionRequest updates Settings' authoritative provider/runtime/integration projection.
type UpsertDependencyProjectionRequest struct {
	TenantID             string                `json:"tenant_id"`
	EnvironmentID        string                `json:"environment_id,omitempty"`
	RefID                string                `json:"ref_id"`
	Kind                 DependencyKind        `json:"kind"`
	DisplayName          string                `json:"display_name"`
	HealthState          DependencyHealthState `json:"health_state"`
	CompatibleAssetKinds []string              `json:"compatible_asset_kinds,omitempty"`
	AllowedConsumers     []string              `json:"allowed_consumers,omitempty"`
	CheckedAt            time.Time             `json:"checked_at"`
	ExpiresAt            time.Time             `json:"expires_at"`
	AuthoritativeSource  string                `json:"authoritative_source"`
	EvidenceRef          string                `json:"evidence_ref"`
	Revoked              bool                  `json:"revoked,omitempty"`
	Message              string                `json:"message,omitempty"`
}

// RuntimeHealthCheckRequest verifies a reported runtime health status against Settings' projections.
type RuntimeHealthCheckRequest struct {
	TenantID           string
	EnvironmentID      string
	DependencyRefIDs   []string
	ExpectedKindsByRef map[string]DependencyKind
	TargetAssetKind    string
	ConsumerProduct    string
	RequestedState     DependencyHealthState
	EvidenceRef        string
}

// RuntimeHealthCheckResult carries Settings' authoritative runtime health verification result.
type RuntimeHealthCheckResult struct {
	Authorized          bool
	EffectiveState      DependencyHealthState
	AuthoritativeSource string
	EvidenceRef         string
	FreshnessTTL        time.Duration
	CheckedAt           time.Time
	ExpiresAt           time.Time
	ProofVersion        uint64
	Reason              string
}

// AuthenticatedHealthProducer carries server-verified technical producer identity for
// operational dependency health reporting (SET-04 / SET-05). It is NOT a user permission.
type AuthenticatedHealthProducer struct {
	ProducerID    string           `json:"producer_id"`
	TenantID      string           `json:"tenant_id"`
	EnvironmentID string           `json:"environment_id,omitempty"`
	AllowedKinds  []DependencyKind `json:"allowed_kinds,omitempty"`
}

// HealthProducerAuthorizer verifies server-side that a technical health producer is authorized
// to report operational health for an existing Settings dependency (SET-05).
type HealthProducerAuthorizer interface {
	AuthorizeHealthProducer(ctx context.Context, producer AuthenticatedHealthProducer, existing *DependencyProjection) (bool, string, error)
}

type healthProducerScopeKey struct {
	producerID string
	tenantID   string
	envID      string
	refID      string
}

// DefaultHealthProducerAuthorizer is a first-party, fail-closed server-side registry of
// authorized operational health producers (SET-04 / SET-05).
type DefaultHealthProducerAuthorizer struct {
	mu      sync.RWMutex
	allowed map[healthProducerScopeKey]bool
}

// NewDefaultHealthProducerAuthorizer creates a fail-closed DefaultHealthProducerAuthorizer.
func NewDefaultHealthProducerAuthorizer() *DefaultHealthProducerAuthorizer {
	return &DefaultHealthProducerAuthorizer{allowed: make(map[healthProducerScopeKey]bool)}
}

// AuthorizeProducer grants a non-wildcard technical health producer authority to report health
// for an exact (tenant, env, refID) dependency.
func (a *DefaultHealthProducerAuthorizer) AuthorizeProducer(producerID, tenantID, envID, refID string) {
	if a == nil || !validIdentifier(producerID) || isWildcardScope(producerID) ||
		!validIdentifier(tenantID) || isWildcardScope(tenantID) ||
		!validIdentifier(refID) || isWildcardScope(refID) {
		return
	}
	if envID != "" && (!validIdentifier(envID) || isWildcardScope(envID)) {
		return
	}
	a.mu.Lock()
	a.allowed[healthProducerScopeKey{producerID: producerID, tenantID: tenantID, envID: envID, refID: refID}] = true
	a.mu.Unlock()
}

// RevokeProducer immediately revokes a health producer's authority for (tenant, env, refID).
func (a *DefaultHealthProducerAuthorizer) RevokeProducer(producerID, tenantID, envID, refID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.allowed, healthProducerScopeKey{producerID: producerID, tenantID: tenantID, envID: envID, refID: refID})
	a.mu.Unlock()
}

// AuthorizeHealthProducer implements HealthProducerAuthorizer fail-closed.
func (a *DefaultHealthProducerAuthorizer) AuthorizeHealthProducer(
	ctx context.Context,
	producer AuthenticatedHealthProducer,
	existing *DependencyProjection,
) (bool, string, error) {
	if a == nil || ctx == nil || ctx.Err() != nil || existing == nil {
		return false, "health producer authorization unavailable", ErrUnauthorizedHealthReport
	}
	if !validIdentifier(producer.ProducerID) || isWildcardScope(producer.ProducerID) ||
		!validIdentifier(producer.TenantID) || isWildcardScope(producer.TenantID) {
		return false, "invalid health producer identity", nil
	}
	if producer.TenantID != existing.TenantID {
		return false, "cross-tenant health producer denied", nil
	}
	if existing.EnvironmentID != "" && producer.EnvironmentID != existing.EnvironmentID {
		return false, "cross-environment health producer denied", nil
	}
	if len(producer.AllowedKinds) > 0 {
		matched := false
		for _, k := range producer.AllowedKinds {
			if k == existing.Kind {
				matched = true
				break
			}
		}
		if !matched {
			return false, "health producer not authorized for dependency kind", nil
		}
	}
	a.mu.RLock()
	ok := a.allowed[healthProducerScopeKey{
		producerID: producer.ProducerID,
		tenantID:   existing.TenantID,
		envID:      existing.EnvironmentID,
		refID:      existing.RefID,
	}]
	a.mu.RUnlock()
	if !ok {
		return false, "health producer is not registered for this dependency", nil
	}
	return true, "health-producer-authorized", nil
}

// ReportDependencyHealthRequest updates ONLY operational health evidence on an existing dependency (SET-05).
// It CANNOT create dependencies, alter AllowedConsumers, change Revoked, or mutate administrative identity/compatibility.
type ReportDependencyHealthRequest struct {
	TenantID            string                `json:"tenant_id"`
	EnvironmentID       string                `json:"environment_id,omitempty"`
	RefID               string                `json:"ref_id"`
	ExpectedVersion     uint64                `json:"expected_version"`
	HealthState         DependencyHealthState `json:"health_state"`
	CheckedAt           time.Time             `json:"checked_at"`
	ExpiresAt           time.Time             `json:"expires_at"`
	AuthoritativeSource string                `json:"authoritative_source"`
	EvidenceRef         string                `json:"evidence_ref"`
	Message             string                `json:"message,omitempty"`
}

// UpdateDependencyConsumersRequest updates the AllowedConsumers ACL of an existing dependency (admin only, SET-05).
type UpdateDependencyConsumersRequest struct {
	TenantID         string   `json:"tenant_id"`
	EnvironmentID    string   `json:"environment_id,omitempty"`
	RefID            string   `json:"ref_id"`
	ExpectedVersion  uint64   `json:"expected_version"`
	AllowedConsumers []string `json:"allowed_consumers"`
	Reason           string   `json:"reason"`
}

// SetDependencyRevocationRequest revokes or restores an existing dependency (admin only, SET-05).
type SetDependencyRevocationRequest struct {
	TenantID        string `json:"tenant_id"`
	EnvironmentID   string `json:"environment_id,omitempty"`
	RefID           string `json:"ref_id"`
	ExpectedVersion uint64 `json:"expected_version"`
	Revoked         bool   `json:"revoked"`
	Reason          string `json:"reason"`
}

// DependencyProjectionService owns Settings Provider/Runtime/Integration projections for CAP-STD-015.
type DependencyProjectionService struct {
	store              DependencyProjectionStore
	healthProducerAuth HealthProducerAuthorizer
	now                func() time.Time
}

// NewDependencyProjectionService creates a new Settings dependency projection service.
func NewDependencyProjectionService(store DependencyProjectionStore) *DependencyProjectionService {
	if store == nil {
		store = NewInMemoryDependencyProjectionStore()
	}
	return &DependencyProjectionService{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// WithHealthProducerAuthorizer attaches a server-side technical health producer authorizer (SET-04 / SET-05).
func (s *DependencyProjectionService) WithHealthProducerAuthorizer(authz HealthProducerAuthorizer) *DependencyProjectionService {
	s.healthProducerAuth = authz
	return s
}

// WithClock overrides the service clock for deterministic freshness testing.
func (s *DependencyProjectionService) WithClock(fn func() time.Time) *DependencyProjectionService {
	if fn != nil {
		s.now = fn
	}
	return s
}

// UpsertProjection atomically registers or updates an administrative Settings provider/runtime/integration
// projection. Strictly requires canonical Settings admin permission for req.Kind (SET-04 / SET-05);
// operational health producers MUST use ReportDependencyHealth and cannot call UpsertProjection.
func (s *DependencyProjectionService) UpsertProjection(
	ctx context.Context,
	auth AuthContext,
	req UpsertDependencyProjectionRequest,
) (*DependencyProjection, error) {
	now := s.now().UTC()
	if auth.Offline {
		return nil, ErrOfflineMutationForbidden
	}
	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return nil, err
	}
	if !req.Kind.IsValid() {
		return nil, ErrInvalidDependencyKind
	}
	if !auth.CanManageDependencyKind(req.Kind) {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	if !req.HealthState.IsValid() {
		return nil, ErrInvalidState
	}
	if strings.TrimSpace(req.DisplayName) == "" || !validSafeText(req.DisplayName) {
		if containsRawSecretMaterial(req.DisplayName) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: display_name", ErrInvalidIdentifier)
	}
	if strings.TrimSpace(req.AuthoritativeSource) == "" || !validSafeText(req.AuthoritativeSource) {
		if containsRawSecretMaterial(req.AuthoritativeSource) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: authoritative_source", ErrInvalidIdentifier)
	}
	if strings.TrimSpace(req.EvidenceRef) == "" || !validSafeText(req.EvidenceRef) {
		if containsRawSecretMaterial(req.EvidenceRef) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: evidence_ref", ErrInvalidIdentifier)
	}
	if req.Message != "" && !validSafeText(req.Message) {
		if containsRawSecretMaterial(req.Message) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: message", ErrInvalidIdentifier)
	}
	if req.CheckedAt.IsZero() || req.ExpiresAt.IsZero() || !req.ExpiresAt.After(req.CheckedAt) {
		return nil, ErrInvalidTimestamp
	}
	if req.CheckedAt.After(now.Add(1 * time.Minute)) {
		return nil, ErrInvalidTimestamp
	}
	for _, k := range req.CompatibleAssetKinds {
		if err := validateIdentifierOrSecret(k, "compatible_asset_kinds"); err != nil {
			return nil, err
		}
	}
	for _, c := range req.AllowedConsumers {
		if err := validateIdentifierOrSecret(c, "allowed_consumers"); err != nil {
			return nil, err
		}
	}

	return s.store.UpsertAtomic(ctx, req.TenantID, req.RefID, func(existing *DependencyProjection) (*DependencyProjection, error) {
		var nextVer uint64 = 1
		if existing != nil {
			if existing.EnvironmentID != "" {
				if scopeErr := validateCallerScope(auth, existing.TenantID, existing.EnvironmentID); scopeErr != nil {
					return nil, ErrNotFound
				}
			}
			if existing.EnvironmentID != req.EnvironmentID {
				return nil, ErrNotFound
			}
			if existing.Kind != req.Kind {
				return nil, ErrInvalidDependencyKind
			}
			if req.CheckedAt.Before(existing.CheckedAt) {
				return nil, ErrStaleHealthEvidence
			}
			nextVer = existing.Version + 1
		}
		return &DependencyProjection{
			RefID:                req.RefID,
			Kind:                 req.Kind,
			Owner:                CanonicalOwnerSettings,
			TenantID:             req.TenantID,
			EnvironmentID:        req.EnvironmentID,
			DisplayName:          strings.TrimSpace(req.DisplayName),
			HealthState:          req.HealthState,
			CompatibleAssetKinds: append([]string(nil), req.CompatibleAssetKinds...),
			AllowedConsumers:     append([]string(nil), req.AllowedConsumers...),
			CheckedAt:            req.CheckedAt.UTC(),
			ExpiresAt:            req.ExpiresAt.UTC(),
			AuthoritativeSource:  strings.TrimSpace(req.AuthoritativeSource),
			EvidenceRef:          strings.TrimSpace(req.EvidenceRef),
			Revoked:              req.Revoked,
			Message:              strings.TrimSpace(req.Message),
			Version:              nextVer,
			UpdatedAt:            now,
		}, nil
	})
}

// ReportDependencyHealth updates ONLY operational health state/freshness/evidence on an existing dependency
// from a server-authenticated technical health producer (SET-04 / SET-05).
// It CANNOT create a dependency, modify AllowedConsumers, alter Revoked status, or mutate identity/compatibility.
func (s *DependencyProjectionService) ReportDependencyHealth(
	ctx context.Context,
	producer AuthenticatedHealthProducer,
	req ReportDependencyHealthRequest,
) (*DependencyProjection, error) {
	now := s.now().UTC()
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.healthProducerAuth == nil {
		return nil, ErrUnauthorizedHealthReport
	}
	if !validIdentifier(producer.ProducerID) || isWildcardScope(producer.ProducerID) ||
		!validIdentifier(producer.TenantID) || isWildcardScope(producer.TenantID) {
		return nil, ErrUnauthorizedHealthReport
	}
	if producer.EnvironmentID != "" && (!validIdentifier(producer.EnvironmentID) || isWildcardScope(producer.EnvironmentID)) {
		return nil, ErrUnauthorizedHealthReport
	}
	if !validIdentifier(req.TenantID) || isWildcardScope(req.TenantID) {
		return nil, ErrInvalidIdentifier
	}
	if req.TenantID != producer.TenantID {
		return nil, ErrCrossTenant
	}
	if req.EnvironmentID != "" && (!validIdentifier(req.EnvironmentID) || isWildcardScope(req.EnvironmentID)) {
		return nil, ErrInvalidIdentifier
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	if req.ExpectedVersion == 0 {
		return nil, ErrVersionConflict
	}
	if !req.HealthState.IsValid() {
		return nil, ErrInvalidState
	}
	if strings.TrimSpace(req.AuthoritativeSource) == "" || !validSafeText(req.AuthoritativeSource) {
		if containsRawSecretMaterial(req.AuthoritativeSource) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: authoritative_source", ErrInvalidIdentifier)
	}
	if strings.TrimSpace(req.EvidenceRef) == "" || !validSafeText(req.EvidenceRef) {
		if containsRawSecretMaterial(req.EvidenceRef) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: evidence_ref", ErrInvalidIdentifier)
	}
	if req.Message != "" && !validSafeText(req.Message) {
		if containsRawSecretMaterial(req.Message) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: message", ErrInvalidIdentifier)
	}
	if req.CheckedAt.IsZero() || req.ExpiresAt.IsZero() || !req.ExpiresAt.After(req.CheckedAt) {
		return nil, ErrInvalidTimestamp
	}
	if req.CheckedAt.After(now.Add(1 * time.Minute)) {
		return nil, ErrInvalidTimestamp
	}

	return s.store.UpsertAtomic(ctx, req.TenantID, req.RefID, func(existing *DependencyProjection) (*DependencyProjection, error) {
		// SET-07 (P2-1): Uniform ErrUnauthorizedHealthReport across missing, cross-env, and unauthorized targets
		// so health producers cannot probe dependency existence across environments or unauthorized kinds.
		if existing == nil {
			return nil, ErrUnauthorizedHealthReport
		}
		if req.EnvironmentID != "" && existing.EnvironmentID != req.EnvironmentID {
			return nil, ErrUnauthorizedHealthReport
		}
		allowed, _, err := s.healthProducerAuth.AuthorizeHealthProducer(ctx, producer, existing)
		if err != nil || !allowed {
			return nil, ErrUnauthorizedHealthReport
		}
		if existing.Version != req.ExpectedVersion {
			return nil, ErrVersionConflict
		}
		if req.CheckedAt.Before(existing.CheckedAt) {
			return nil, ErrStaleHealthEvidence
		}
		// Strictly preserve administrative fields: Owner, Kind, DisplayName, AllowedConsumers, CompatibleAssetKinds, Revoked, TenantID, EnvironmentID.
		next := existing.Clone()
		next.HealthState = req.HealthState
		next.CheckedAt = req.CheckedAt.UTC()
		next.ExpiresAt = req.ExpiresAt.UTC()
		next.AuthoritativeSource = strings.TrimSpace(req.AuthoritativeSource)
		next.EvidenceRef = strings.TrimSpace(req.EvidenceRef)
		next.Message = strings.TrimSpace(req.Message)
		next.Version = existing.Version + 1
		next.UpdatedAt = now
		return next, nil
	})
}

// UpdateDependencyConsumers replaces the AllowedConsumers ACL of an existing dependency (admin only, SET-05).
func (s *DependencyProjectionService) UpdateDependencyConsumers(
	ctx context.Context,
	auth AuthContext,
	req UpdateDependencyConsumersRequest,
) (*DependencyProjection, error) {
	now := s.now().UTC()
	if auth.Offline {
		return nil, ErrOfflineMutationForbidden
	}
	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return nil, err
	}
	// SET-07 (P1-3): Pre-lookup permission gate prevents zero-permission/read-only existence oracles.
	if !auth.CanManageAnyDependency() {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	if req.ExpectedVersion == 0 {
		return nil, ErrVersionConflict
	}
	if strings.TrimSpace(req.Reason) == "" || !validSafeText(req.Reason) {
		if containsRawSecretMaterial(req.Reason) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: reason", ErrInvalidIdentifier)
	}
	consumers := make([]string, 0, len(req.AllowedConsumers))
	seen := make(map[string]bool, len(req.AllowedConsumers))
	for _, c := range req.AllowedConsumers {
		if err := validateIdentifierOrSecret(c, "allowed_consumers"); err != nil {
			return nil, err
		}
		if !seen[c] {
			seen[c] = true
			consumers = append(consumers, c)
		}
	}
	return s.store.UpsertAtomic(ctx, req.TenantID, req.RefID, func(existing *DependencyProjection) (*DependencyProjection, error) {
		if existing == nil {
			return nil, ErrNotFound
		}
		if existing.EnvironmentID != "" {
			if scopeErr := validateCallerScope(auth, existing.TenantID, existing.EnvironmentID); scopeErr != nil {
				return nil, ErrNotFound
			}
			if req.EnvironmentID != "" && req.EnvironmentID != existing.EnvironmentID {
				return nil, ErrNotFound
			}
		}
		if !auth.CanManageDependencyKind(existing.Kind) {
			return nil, ErrNotFound
		}
		if existing.Version != req.ExpectedVersion {
			return nil, ErrVersionConflict
		}
		next := existing.Clone()
		next.AllowedConsumers = consumers
		next.Version = existing.Version + 1
		next.UpdatedAt = now
		return next, nil
	})
}

// SetDependencyRevocation revokes or restores an existing dependency (admin only, SET-05).
func (s *DependencyProjectionService) SetDependencyRevocation(
	ctx context.Context,
	auth AuthContext,
	req SetDependencyRevocationRequest,
) (*DependencyProjection, error) {
	now := s.now().UTC()
	if auth.Offline {
		return nil, ErrOfflineMutationForbidden
	}
	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return nil, err
	}
	// SET-07 (P1-3): Pre-lookup permission gate prevents zero-permission/read-only existence oracles.
	if !auth.CanManageAnyDependency() {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	if req.ExpectedVersion == 0 {
		return nil, ErrVersionConflict
	}
	if strings.TrimSpace(req.Reason) == "" || !validSafeText(req.Reason) {
		if containsRawSecretMaterial(req.Reason) {
			return nil, ErrRawSecretRejected
		}
		return nil, fmt.Errorf("%w: reason", ErrInvalidIdentifier)
	}
	return s.store.UpsertAtomic(ctx, req.TenantID, req.RefID, func(existing *DependencyProjection) (*DependencyProjection, error) {
		if existing == nil {
			return nil, ErrNotFound
		}
		if existing.EnvironmentID != "" {
			if scopeErr := validateCallerScope(auth, existing.TenantID, existing.EnvironmentID); scopeErr != nil {
				return nil, ErrNotFound
			}
			if req.EnvironmentID != "" && req.EnvironmentID != existing.EnvironmentID {
				return nil, ErrNotFound
			}
		}
		if !auth.CanManageDependencyKind(existing.Kind) {
			return nil, ErrNotFound
		}
		if existing.Version != req.ExpectedVersion {
			return nil, ErrVersionConflict
		}
		next := existing.Clone()
		next.Revoked = req.Revoked
		next.Message = strings.TrimSpace(req.Reason)
		next.Version = existing.Version + 1
		next.UpdatedAt = now
		return next, nil
	})
}

func (s *DependencyProjectionService) evaluateFreshness(proj *DependencyProjection, now time.Time) *DependencyProjection {
	cp := proj.Clone()
	if cp.Revoked {
		cp.HealthState = DependencyStateUnavailable
		if cp.Message == "" {
			cp.Message = "dependency is revoked in Platform Settings"
		}
		return cp
	}
	if cp.ExpiresAt.IsZero() || !now.Before(cp.ExpiresAt) {
		cp.HealthState = DependencyStateStale
		cp.Message = "dependency health snapshot has expired"
	}
	return cp
}

// InspectProjection returns a freshness-evaluated Settings projection for an authorized reader.
// Cross-environment or unauthorized-kind lookups return uniform ErrNotFound (SET-07 anti-oracle).
func (s *DependencyProjectionService) InspectProjection(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, refID, consumerProduct string,
) (*DependencyProjection, error) {
	if err := validateCallerScope(auth, tenantID, envID); err != nil {
		return nil, err
	}
	if !auth.CanReadAnyDependency() {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(refID, "ref_id"); err != nil {
		return nil, err
	}
	proj, err := s.store.Get(ctx, tenantID, refID)
	if err != nil {
		return nil, err
	}
	if !auth.CanReadDependencyKind(proj.Kind) {
		return nil, ErrNotFound
	}
	if proj.EnvironmentID != "" {
		if err := validateCallerScope(auth, proj.TenantID, proj.EnvironmentID); err != nil {
			return nil, ErrNotFound
		}
		if envID != "" && envID != proj.EnvironmentID {
			return nil, ErrNotFound
		}
	}
	fresh := s.evaluateFreshness(proj, s.now().UTC())
	if consumerProduct != "" && (len(fresh.AllowedConsumers) == 0 || !containsExact(fresh.AllowedConsumers, consumerProduct)) {
		redactUnauthorizedProjection(fresh)
	}
	return fresh, nil
}

// redactUnauthorizedProjection clears protected metadata when consumerProduct is unauthorized (CAP-STD-015 §15 / SET-07 P2-2).
func redactUnauthorizedProjection(fresh *DependencyProjection) {
	fresh.HealthState = DependencyStateUnauthorized
	fresh.DisplayName = "[RESTRICTED]"
	fresh.Message = "consumer is not authorized for this dependency"
	fresh.AllowedConsumers = nil
	fresh.CompatibleAssetKinds = nil
	fresh.AuthoritativeSource = ""
	fresh.EvidenceRef = ""
	fresh.Revoked = false
	fresh.CheckedAt = time.Time{}
	fresh.ExpiresAt = time.Time{}
	fresh.Version = 0
	fresh.UpdatedAt = time.Time{}
}

// ListProjections discovers Settings projections visible in the caller's tenant and environment scope.
func (s *DependencyProjectionService) ListProjections(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, consumerProduct string,
	kind DependencyKind,
) ([]*DependencyProjection, error) {
	if err := validateCallerScope(auth, tenantID, envID); err != nil {
		return nil, err
	}
	if kind != "" {
		if !kind.IsValid() {
			return nil, ErrInvalidDependencyKind
		}
		if !auth.CanReadDependencyKind(kind) {
			return nil, ErrPermissionDenied
		}
	} else if !auth.CanReadAnyDependency() {
		return nil, ErrPermissionDenied
	}
	items, err := s.store.List(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	out := make([]*DependencyProjection, 0, len(items))
	for _, p := range items {
		if kind != "" && p.Kind != kind {
			continue
		}
		if !auth.CanReadDependencyKind(p.Kind) {
			continue
		}
		if p.EnvironmentID != "" {
			if err := validateCallerScope(auth, p.TenantID, p.EnvironmentID); err != nil {
				continue
			}
			if envID != "" && envID != p.EnvironmentID {
				continue
			}
		}
		fresh := s.evaluateFreshness(p, now)
		if consumerProduct != "" && (len(fresh.AllowedConsumers) == 0 || !containsExact(fresh.AllowedConsumers, consumerProduct)) {
			redactUnauthorizedProjection(fresh)
		}
		out = append(out, fresh)
	}
	return out, nil
}

func dependencySeverityRank(st DependencyHealthState) int {
	switch st {
	case DependencyStateAvailable:
		return 0
	case DependencyStateDegraded:
		return 1
	case DependencyStateStale:
		return 2
	case DependencyStateUnavailable:
		return 3
	case DependencyStateIncompatible:
		return 4
	case DependencyStateUnauthorized:
		return 5
	default:
		return 6
	}
}

// VerifyRuntimeHealthEvidence verifies a reported Tool/Studio runtime health update against
// real Platform Settings projections (used by Studio's RuntimeHealthAuthority adapter, P1-7).
func (s *DependencyProjectionService) VerifyRuntimeHealthEvidence(
	ctx context.Context,
	req RuntimeHealthCheckRequest,
) (RuntimeHealthCheckResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return RuntimeHealthCheckResult{Authorized: false, Reason: "context cancelled"}, ctx.Err()
	}
	if strings.TrimSpace(req.TenantID) == "" || isWildcardScope(req.TenantID) || !validIdentifier(req.TenantID) {
		return RuntimeHealthCheckResult{Authorized: false, Reason: "invalid tenant scope"}, nil
	}
	if req.EnvironmentID != "" && (isWildcardScope(req.EnvironmentID) || !validIdentifier(req.EnvironmentID)) {
		return RuntimeHealthCheckResult{Authorized: false, Reason: "invalid environment scope"}, nil
	}
	if len(req.DependencyRefIDs) == 0 {
		return RuntimeHealthCheckResult{Authorized: false, Reason: "no Settings dependency references provided for runtime health verification"}, nil
	}
	now := s.now().UTC()
	var minTTL time.Duration
	var oldestCheckedAt time.Time
	var earliestExpiresAt time.Time
	var proofVersion uint64
	sourceSet := make(map[string]bool)
	evidenceSet := make(map[string]bool)
	worstState := DependencyStateAvailable

	for _, refID := range req.DependencyRefIDs {
		if !validIdentifier(refID) {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateUnavailable, Reason: "invalid dependency reference identifier"}, nil
		}
		proj, err := s.store.Get(ctx, req.TenantID, refID)
		if err != nil {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateUnavailable, Reason: fmt.Sprintf("dependency reference %q not found in Platform Settings", refID)}, nil
		}
		if proj.TenantID != req.TenantID {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateUnauthorized, Reason: "cross-tenant dependency reference"}, nil
		}
		if proj.EnvironmentID != "" && proj.EnvironmentID != req.EnvironmentID {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateUnauthorized, Reason: "dependency environment mismatch"}, nil
		}
		if req.ConsumerProduct == "" || len(proj.AllowedConsumers) == 0 || !containsExact(proj.AllowedConsumers, req.ConsumerProduct) {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateUnauthorized, Reason: "consumer not authorized for dependency"}, nil
		}
		if expectedKind, ok := req.ExpectedKindsByRef[refID]; ok && expectedKind != "" && proj.Kind != expectedKind {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateIncompatible, Reason: fmt.Sprintf("dependency %q kind %s does not match expected %s", refID, proj.Kind, expectedKind)}, nil
		}
		if req.TargetAssetKind != "" && len(proj.CompatibleAssetKinds) > 0 && !containsExact(proj.CompatibleAssetKinds, req.TargetAssetKind) {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateIncompatible, Reason: fmt.Sprintf("dependency %q is incompatible with asset kind %q", refID, req.TargetAssetKind)}, nil
		}
		fresh := s.evaluateFreshness(proj, now)
		if fresh.HealthState == DependencyStateStale {
			return RuntimeHealthCheckResult{Authorized: false, EffectiveState: DependencyStateStale, Reason: fmt.Sprintf("dependency %q health snapshot is stale", refID)}, nil
		}
		if dependencySeverityRank(fresh.HealthState) > dependencySeverityRank(worstState) {
			worstState = fresh.HealthState
		}
		ttl := fresh.ExpiresAt.Sub(now)
		if minTTL == 0 || ttl < minTTL {
			minTTL = ttl
		}
		if oldestCheckedAt.IsZero() || fresh.CheckedAt.Before(oldestCheckedAt) {
			oldestCheckedAt = fresh.CheckedAt.UTC()
		}
		if earliestExpiresAt.IsZero() || fresh.ExpiresAt.Before(earliestExpiresAt) {
			earliestExpiresAt = fresh.ExpiresAt.UTC()
		}
		if fresh.Version > 0 {
			proofVersion += fresh.Version
		} else {
			proofVersion++
		}
		sourceSet[fresh.AuthoritativeSource] = true
		evidenceSet[fresh.EvidenceRef] = true
	}

	// Never allow claiming a healthier state than Settings' authoritative worst dependency state (P1-7).
	if dependencySeverityRank(req.RequestedState) < dependencySeverityRank(worstState) {
		return RuntimeHealthCheckResult{
			Authorized:     false,
			EffectiveState: worstState,
			Reason:         fmt.Sprintf("cannot report %s when Settings dependency health is %s", req.RequestedState, worstState),
		}, nil
	}

	sources := make([]string, 0, len(sourceSet))
	for src := range sourceSet {
		sources = append(sources, src)
	}
	sort.Strings(sources)

	evidences := make([]string, 0, len(evidenceSet))
	for ev := range evidenceSet {
		evidences = append(evidences, ev)
	}
	sort.Strings(evidences)
	canonicalEvidence := strings.Join(evidences, ",")

	if req.EvidenceRef != "" && req.EvidenceRef != canonicalEvidence {
		return RuntimeHealthCheckResult{
			Authorized:     false,
			EffectiveState: worstState,
			Reason:         "evidence_ref does not match Platform Settings canonical evidence",
		}, nil
	}

	return RuntimeHealthCheckResult{
		Authorized:          true,
		EffectiveState:      worstState,
		AuthoritativeSource: "platform-settings:" + strings.Join(sources, ","),
		EvidenceRef:         canonicalEvidence,
		FreshnessTTL:        minTTL,
		CheckedAt:           oldestCheckedAt,
		ExpiresAt:           earliestExpiresAt,
		ProofVersion:        proofVersion,
	}, nil
}
