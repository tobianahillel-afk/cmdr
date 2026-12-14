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

// FileDependencyProjectionStore persists Settings dependency projections atomically (0600, 16 MiB cap).
type FileDependencyProjectionStore struct {
	mu               sync.RWMutex
	path             string
	maxSnapshotBytes int
	items            map[tenantRefKey]*DependencyProjection
}

// NewFileDependencyProjectionStore opens or initializes a durable Settings dependency projection store.
func NewFileDependencyProjectionStore(path string) (*FileDependencyProjectionStore, error) {
	if path == "" {
		return nil, ErrInvalidIdentifier
	}
	store := &FileDependencyProjectionStore{
		path:             filepath.Clean(path),
		maxSnapshotBytes: maxSnapshotBytes,
		items:            make(map[tenantRefKey]*DependencyProjection),
	}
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
	if err != nil || !exists {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty dependency projection snapshot", ErrCorruptSnapshot)
	}
	var snap dependencySnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[tenantRefKey]*DependencyProjection, len(snap.Projections))
	for _, p := range snap.Projections {
		if p == nil || !validIdentifier(p.TenantID) || !validIdentifier(p.RefID) || !p.Kind.IsValid() || !p.HealthState.IsValid() {
			return fmt.Errorf("%w: invalid dependency projection in snapshot", ErrCorruptSnapshot)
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
	if proj == nil || !validIdentifier(proj.TenantID) || !validIdentifier(proj.RefID) {
		return ErrInvalidIdentifier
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
	k := tenantRefKey{tenantID: tenantID, refID: refID}
	var cur *DependencyProjection
	if existing, ok := s.items[k]; ok {
		cur = existing.Clone()
	}
	nextProj, err := build(cur)
	if err != nil {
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
	s.mu.RLock()
	defer s.mu.RUnlock()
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
	Reason              string
}

// DependencyProjectionService owns Settings Provider/Runtime/Integration projections for CAP-STD-015.
type DependencyProjectionService struct {
	store DependencyProjectionStore
	now   func() time.Time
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

// WithClock overrides the service clock for deterministic freshness testing.
func (s *DependencyProjectionService) WithClock(fn func() time.Time) *DependencyProjectionService {
	if fn != nil {
		s.now = fn
	}
	return s
}

// UpsertProjection atomically records an authoritative Settings provider/runtime/integration health projection (P2-1).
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
	if !auth.HasPermission(PermPlatformSettingsDependencyManage) && !auth.HasPermission(PermPlatformSettingsHealthReport) {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	if !req.Kind.IsValid() {
		return nil, ErrInvalidDependencyKind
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
					return nil, ErrCrossEnvironment
				}
			}
			if existing.EnvironmentID != req.EnvironmentID {
				return nil, ErrCrossEnvironment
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
func (s *DependencyProjectionService) InspectProjection(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, refID, consumerProduct string,
) (*DependencyProjection, error) {
	if err := validateCallerScope(auth, tenantID, envID); err != nil {
		return nil, err
	}
	if !auth.HasPermission(PermPlatformSettingsDependencyRead) &&
		!auth.HasPermission(PermPlatformSettingsDependencyManage) &&
		!auth.HasPermission(PermPlatformSettingsHealthReport) {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(refID, "ref_id"); err != nil {
		return nil, err
	}
	proj, err := s.store.Get(ctx, tenantID, refID)
	if err != nil {
		return nil, err
	}
	if proj.EnvironmentID != "" {
		if err := validateCallerScope(auth, proj.TenantID, proj.EnvironmentID); err != nil {
			return nil, ErrCrossEnvironment
		}
		if envID != "" && envID != proj.EnvironmentID {
			return nil, ErrCrossEnvironment
		}
	}
	fresh := s.evaluateFreshness(proj, s.now().UTC())
	if consumerProduct != "" && len(fresh.AllowedConsumers) > 0 && !containsExact(fresh.AllowedConsumers, consumerProduct) {
		fresh.HealthState = DependencyStateUnauthorized
		fresh.DisplayName = "[RESTRICTED]"
		fresh.Message = "consumer is not authorized for this dependency"
	}
	return fresh, nil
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
	if !auth.HasPermission(PermPlatformSettingsDependencyRead) &&
		!auth.HasPermission(PermPlatformSettingsDependencyManage) &&
		!auth.HasPermission(PermPlatformSettingsHealthReport) {
		return nil, ErrPermissionDenied
	}
	if kind != "" && !kind.IsValid() {
		return nil, ErrInvalidDependencyKind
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
		if p.EnvironmentID != "" {
			if err := validateCallerScope(auth, p.TenantID, p.EnvironmentID); err != nil {
				continue
			}
			if envID != "" && envID != p.EnvironmentID {
				continue
			}
		}
		fresh := s.evaluateFreshness(p, now)
		if consumerProduct != "" && len(fresh.AllowedConsumers) > 0 && !containsExact(fresh.AllowedConsumers, consumerProduct) {
			fresh.HealthState = DependencyStateUnauthorized
			fresh.DisplayName = "[RESTRICTED]"
			fresh.Message = "consumer is not authorized for this dependency"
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
		if req.ConsumerProduct != "" && len(proj.AllowedConsumers) > 0 && !containsExact(proj.AllowedConsumers, req.ConsumerProduct) {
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
	}, nil
}
