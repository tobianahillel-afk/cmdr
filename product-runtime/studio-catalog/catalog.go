package studiocatalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// CatalogService defines the 8 Class 0 operations and permanently blocked execution verbs.
type CatalogService interface {
	// The 8 Class 0 Operations (REQ-PROD-006, CAP-STD-001, CAP-STD-002)
	Browse(ctx context.Context, auth AuthContext, req BrowseRequest) (*BrowseResponse, error)
	Search(ctx context.Context, auth AuthContext, req SearchRequest) (*SearchResponse, error)
	Filter(ctx context.Context, auth AuthContext, req FilterRequest) (*FilterResponse, error)
	Group(ctx context.Context, auth AuthContext, req GroupRequest) (*GroupResponse, error)
	Open(ctx context.Context, auth AuthContext, req OpenRequest) (*OpenResponse, error)
	Inspect(ctx context.Context, auth AuthContext, req InspectRequest) (*InspectResponse, error)
	Compare(ctx context.Context, auth AuthContext, req CompareRequest) (*CompareResponse, error)
	ClonePreparation(ctx context.Context, auth AuthContext, req ClonePreparationRequest) (*ClonePreparationResponse, error)

	// Permanently blocked execution triggers under REQ-PROD-006
	Invoke(ctx context.Context, auth AuthContext, req any) error
	Execute(ctx context.Context, auth AuthContext, req any) error
	Run(ctx context.Context, auth AuthContext, req any) error
	Call(ctx context.Context, auth AuthContext, req any) error
	Trigger(ctx context.Context, auth AuthContext, req any) error
}

// Store defines persistence methods for Studio catalog assets.
type Store interface {
	Get(ctx context.Context, tenantID, assetID string) (*Asset, error)
	List(ctx context.Context, tenantID string) ([]*Asset, error)
	Put(ctx context.Context, asset *Asset) error
	Delete(ctx context.Context, tenantID, assetID string) error
	GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) // For internal oracle checking
}

// AtomicAssetStore extends Store with unambiguous create/update separation,
// optimistic concurrency control (CAS), immutability preservation, and
// single-lock atomic supersession commits (AUDIT-B, AUDIT-C).
type AtomicAssetStore interface {
	Store
	Create(ctx context.Context, asset *Asset) (*Asset, error)
	Update(ctx context.Context, tenantID, assetID string, expectedRevision uint64, allowImmutableGovernance bool, mutate func(*Asset) error) (*Asset, error)
	CompareAndSwap(ctx context.Context, expectedRevision uint64, asset *Asset) (*Asset, error)
	RecordSupersessionAtomic(ctx context.Context, tenantID, olderID, newerID string, validateAndMutate func(older, newer *Asset, allTenantAssets []*Asset) error) (*Asset, *Asset, error)
}

// VersionedAssetStore extends Store with explicit historical version resolution and
// non-destructive immutable version registration (AUDIT-G).
type VersionedAssetStore interface {
	Store
	GetByVersion(ctx context.Context, tenantID, assetID, versionRef string) (*Asset, error)
	ListVersions(ctx context.Context, tenantID, assetID string) ([]*Asset, error)
	RegisterVersion(ctx context.Context, asset *Asset) (*Asset, error)
}

type assetStoreKey struct {
	tenantID string
	assetID  string
}

type assetVersionKey struct {
	tenantID string
	assetID  string
	version  string
}

func canonicalAssetVersionKey(a *Asset) string {
	if a == nil {
		return ""
	}
	if v := strings.TrimSpace(a.Version.SemVer); v != "" {
		return v
	}
	return strings.TrimSpace(a.Version.VersionID)
}

const maxStoreIdentifierLen = 256

// validateStoreIdentifier enforces strict non-ambiguous identifiers across Studio stores
// (rejecting blanks, surrounding whitespace, control characters, path separators, wildcards, and traversal).
func validateStoreIdentifier(value, field string) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: %s cannot be blank", ErrInvalidIdentifier, field)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("%w: %s must not contain leading or trailing whitespace", ErrInvalidIdentifier, field)
	}
	if len(value) > maxStoreIdentifierLen {
		return fmt.Errorf("%w: %s exceeds maximum length %d", ErrInvalidIdentifier, field, maxStoreIdentifierLen)
	}
	if strings.Contains(value, "..") {
		return fmt.Errorf("%w: %s must not contain traversal sequence '..'", ErrInvalidIdentifier, field)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '*' {
			return fmt.Errorf("%w: %s contains forbidden character or control rune", ErrInvalidIdentifier, field)
		}
	}
	return nil
}

func validateAssetStoreRecord(asset *Asset) error {
	if asset == nil {
		return fmt.Errorf("cannot store nil asset")
	}
	if err := validateStoreIdentifier(asset.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(asset.ID, "asset_id"); err != nil {
		return err
	}
	if asset.EnvironmentID != "" {
		if err := validateStoreIdentifier(asset.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	return nil
}

func isAssetImmutable(a *Asset) bool {
	if a == nil {
		return false
	}
	return a.LifecycleState != LifecycleStateDraft || a.Version.IsImmutable
}

func assertNoIdentityRebinding(existing, candidate *Asset) error {
	if candidate.TenantID != existing.TenantID || candidate.ID != existing.ID {
		return fmt.Errorf("cannot rebind asset identity from (%q,%q) to (%q,%q)", existing.TenantID, existing.ID, candidate.TenantID, candidate.ID)
	}
	if candidate.EnvironmentID != existing.EnvironmentID {
		return fmt.Errorf("cannot rebind asset environment from %q to %q", existing.EnvironmentID, candidate.EnvironmentID)
	}
	if existing.Type != "" && candidate.Type != existing.Type {
		return fmt.Errorf("cannot rebind asset kind from %q to %q", existing.Type, candidate.Type)
	}
	return nil
}

func assertImmutableContractFieldsUnchanged(existing, candidate *Asset) error {
	if candidate.LifecycleState == LifecycleStateDraft ||
		candidate.EnvironmentID != existing.EnvironmentID ||
		candidate.Type != existing.Type ||
		candidate.Name != existing.Name ||
		candidate.DisplayName != existing.DisplayName ||
		candidate.Description != existing.Description ||
		candidate.ExecutionClass != existing.ExecutionClass ||
		candidate.RiskClassification != existing.RiskClassification ||
		candidate.DeliveryMode != existing.DeliveryMode ||
		candidate.IsAIPowered != existing.IsAIPowered ||
		candidate.HasNonAIFallback != existing.HasNonAIFallback ||
		candidate.Version.VersionID != existing.Version.VersionID ||
		candidate.Version.SemVer != existing.Version.SemVer ||
		!reflect.DeepEqual(candidate.Tags, existing.Tags) ||
		len(candidate.Parameters) != len(existing.Parameters) ||
		len(candidate.Dependencies) != len(existing.Dependencies) {
		return ErrImmutableAssetMutation
	}
	for i := range existing.Parameters {
		if candidate.Parameters[i].Name != existing.Parameters[i].Name ||
			candidate.Parameters[i].Type != existing.Parameters[i].Type ||
			candidate.Parameters[i].Required != existing.Parameters[i].Required ||
			candidate.Parameters[i].Description != existing.Parameters[i].Description ||
			!reflect.DeepEqual(candidate.Parameters[i].DefaultValue, existing.Parameters[i].DefaultValue) {
			return ErrImmutableAssetMutation
		}
	}
	for i := range existing.Dependencies {
		if candidate.Dependencies[i] != existing.Dependencies[i] {
			return ErrImmutableAssetMutation
		}
	}
	return nil
}

// InMemoryStore provides a thread-safe in-memory store for assets with composite struct keys,
// strict identifier validation, CAS optimistic concurrency control, and version immutability.
type InMemoryStore struct {
	mu       sync.RWMutex
	assets   map[assetStoreKey]*Asset
	versions map[assetVersionKey]*Asset
}

// NewInMemoryStore initializes an empty in-memory store.
func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{
		assets:   make(map[assetStoreKey]*Asset),
		versions: make(map[assetVersionKey]*Asset),
	}
}

func (s *InMemoryStore) ensureMapsLocked() {
	if s.assets == nil {
		s.assets = make(map[assetStoreKey]*Asset)
	}
	if s.versions == nil {
		s.versions = make(map[assetVersionKey]*Asset)
	}
}

func (s *InMemoryStore) syncVersionLocked(existing, stored *Asset) {
	s.ensureMapsLocked()
	if existing != nil && !isAssetImmutable(existing) {
		oldVer := canonicalAssetVersionKey(existing)
		newVer := canonicalAssetVersionKey(stored)
		if oldVer != "" && oldVer != newVer {
			delete(s.versions, assetVersionKey{tenantID: existing.TenantID, assetID: existing.ID, version: oldVer})
		}
	}
	if ver := canonicalAssetVersionKey(stored); ver != "" {
		s.versions[assetVersionKey{tenantID: stored.TenantID, assetID: stored.ID, version: ver}] = stored
	}
}

func versionRefsOverlap(aSemVer, aVerID, bSemVer, bVerID string) bool {
	as := strings.TrimSpace(aSemVer)
	av := strings.TrimSpace(aVerID)
	bs := strings.TrimSpace(bSemVer)
	bv := strings.TrimSpace(bVerID)
	if as != "" && (as == bs || as == bv) {
		return true
	}
	if av != "" && (av == bs || av == bv) {
		return true
	}
	return false
}

func (s *InMemoryStore) collidesWithOtherVersionLocked(existing, candidate *Asset) bool {
	if candidate == nil {
		return false
	}
	oldKey := ""
	if existing != nil {
		oldKey = canonicalAssetVersionKey(existing)
	}
	for k, prior := range s.versions {
		if k.tenantID != candidate.TenantID || k.assetID != candidate.ID || prior == nil {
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

// GetByVersion retrieves a specific historical or current version of an asset by exact SemVer or VersionID (AUDIT-G).
func (s *InMemoryStore) GetByVersion(ctx context.Context, tenantID, assetID, versionRef string) (*Asset, error) {
	v := strings.TrimSpace(versionRef)
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(assetID, "asset_id") != nil || v == "" || validateStoreIdentifier(v, "version_id") != nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if a, ok := s.versions[assetVersionKey{tenantID: tenantID, assetID: assetID, version: v}]; ok && a != nil {
		return a.Clone(), nil
	}
	for k, a := range s.versions {
		if k.tenantID == tenantID && k.assetID == assetID && a != nil {
			if strings.TrimSpace(a.Version.VersionID) == v || strings.TrimSpace(a.Version.SemVer) == v {
				return a.Clone(), nil
			}
		}
	}
	return nil, nil
}

// ListVersions returns all stored historical and current versions for (tenantID, assetID) in deterministic order (AUDIT-G).
func (s *InMemoryStore) ListVersions(ctx context.Context, tenantID, assetID string) ([]*Asset, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	if err := validateStoreIdentifier(assetID, "asset_id"); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var versions []*Asset
	for k, a := range s.versions {
		if k.tenantID == tenantID && k.assetID == assetID && a != nil {
			versions = append(versions, a.Clone())
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if cmp := compareVersionStrings(versions[i].Version.SemVer, versions[j].Version.SemVer); cmp != 0 {
			return cmp < 0
		}
		return versions[i].Version.VersionID < versions[j].Version.VersionID
	})
	return versions, nil
}

// RegisterVersion appends a new distinct immutable/draft version for (tenantID, assetID) while
// preserving all prior versions untouched and rejecting retroactive overwrites (AUDIT-G).
func (s *InMemoryStore) RegisterVersion(ctx context.Context, asset *Asset) (*Asset, error) {
	if err := validateAssetStoreRecord(asset); err != nil {
		return nil, err
	}
	semVer := strings.TrimSpace(asset.Version.SemVer)
	if !isPinnedToolVersion(semVer) {
		return nil, fmt.Errorf("%w: pinned semver version is required", ErrInvalidIdentifier)
	}
	verID := strings.TrimSpace(asset.Version.VersionID)
	if verID != "" {
		if err := validateStoreIdentifier(verID, "version_id"); err != nil {
			return nil, err
		}
	}
	key := assetStoreKey{tenantID: asset.TenantID, assetID: asset.ID}
	vKey := assetVersionKey{tenantID: asset.TenantID, assetID: asset.ID, version: semVer}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	if _, exists := s.versions[vKey]; exists {
		return nil, ErrImmutableAssetMutation
	}
	cp := asset.Clone()
	cp.Version.SemVer = semVer
	if verID != "" {
		cp.Version.VersionID = verID
	}
	if s.collidesWithOtherVersionLocked(nil, cp) {
		return nil, ErrImmutableAssetMutation
	}
	existing, exists := s.assets[key]
	if exists {
		if err := assertNoIdentityRebinding(existing, cp); err != nil {
			return nil, err
		}
		cp.Revision = existing.Revision + 1
	} else {
		cp.Revision = 1
	}
	if cp.LifecycleState != LifecycleStateDraft {
		cp.Version.IsImmutable = true
	}
	s.versions[vKey] = cp
	if !exists || shouldAdvanceLatestVersion(existing.Version.SemVer, cp.Version.SemVer) {
		s.assets[key] = cp
	}
	return cp.Clone(), nil
}

// Get retrieves an asset by exact composite (tenantID, assetID) key.
func (s *InMemoryStore) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(assetID, "asset_id") != nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.assets[assetStoreKey{tenantID: tenantID, assetID: assetID}]
	if !ok {
		return nil, nil
	}
	return a.Clone(), nil
}

// List returns all assets strictly belonging to tenantID using exact struct-key equality.
func (s *InMemoryStore) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []*Asset
	for k, a := range s.assets {
		if k.tenantID == tenantID && a != nil && a.TenantID == tenantID {
			result = append(result, a.Clone())
		}
	}
	return result, nil
}

// Create atomically inserts a new asset, rejecting duplicates with ErrAssetAlreadyExists.
func (s *InMemoryStore) Create(ctx context.Context, asset *Asset) (*Asset, error) {
	if err := validateAssetStoreRecord(asset); err != nil {
		return nil, err
	}
	key := assetStoreKey{tenantID: asset.TenantID, assetID: asset.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	if _, exists := s.assets[key]; exists {
		return nil, ErrAssetAlreadyExists
	}
	cp := asset.Clone()
	if cp.LifecycleState != LifecycleStateDraft {
		cp.Version.IsImmutable = true
	}
	cp.Revision = 1
	s.assets[key] = cp
	s.syncVersionLocked(nil, cp)
	return cp.Clone(), nil
}

// isImmutableSafeGovernancePut returns true ONLY when a Put over an existing immutable asset
// preserves identity, every immutable contract and provenance/creation field, preserves the
// exact existing audit trail prefix with strictly ONE newly appended governance entry, and
// scopes every permitted field change strictly to the declared governance action.
func isImmutableSafeGovernancePut(existing, candidate *Asset) bool {
	if existing == nil || candidate == nil {
		return false
	}
	if err := assertNoIdentityRebinding(existing, candidate); err != nil {
		return false
	}
	if err := assertImmutableContractFieldsUnchanged(existing, candidate); err != nil {
		return false
	}
	// Freeze immutable provenance origin, creation timestamps, contributors, and consumers on immutable assets
	// (UpdatedBy/UpdatedAt may advance strictly alongside a valid governance audit entry).
	if candidate.Provenance.CreatedBy != existing.Provenance.CreatedBy ||
		!candidate.Provenance.CreatedAt.Equal(existing.Provenance.CreatedAt) ||
		candidate.Provenance.ParentID != existing.Provenance.ParentID ||
		candidate.Provenance.ClonedFrom != existing.Provenance.ClonedFrom ||
		!reflect.DeepEqual(candidate.Provenance.ProvenanceChain, existing.Provenance.ProvenanceChain) ||
		!reflect.DeepEqual(candidate.Contributors, existing.Contributors) ||
		!reflect.DeepEqual(candidate.Consumers, existing.Consumers) ||
		!candidate.CreatedAt.Equal(existing.CreatedAt) ||
		!candidate.Version.CreatedAt.Equal(existing.Version.CreatedAt) {
		return false
	}
	// Strictly single append-only governance audit entry per Put.
	if len(candidate.AuditTrail) != len(existing.AuditTrail)+1 {
		return false
	}
	for i := range existing.AuditTrail {
		if candidate.AuditTrail[i] != existing.AuditTrail[i] {
			return false
		}
	}
	// Bind Provenance.UpdatedBy/UpdatedAt strictly to either unchanged values or the appended governance AuditRecord.
	lastEntry := candidate.AuditTrail[len(candidate.AuditTrail)-1]
	provUnchanged := candidate.Provenance.UpdatedBy == existing.Provenance.UpdatedBy &&
		candidate.Provenance.UpdatedAt.Equal(existing.Provenance.UpdatedAt)
	provMatchesAudit := strings.TrimSpace(lastEntry.Actor) != "" &&
		!lastEntry.Timestamp.IsZero() &&
		candidate.Provenance.UpdatedBy == lastEntry.Actor &&
		candidate.Provenance.UpdatedAt.Equal(lastEntry.Timestamp) &&
		!candidate.Provenance.UpdatedAt.Before(existing.Provenance.UpdatedAt)
	if !provUnchanged && !provMatchesAudit {
		return false
	}
	lastAction := lastEntry.Action
	switch lastAction {
	case "assign_owner":
		return candidate.LifecycleState == existing.LifecycleState &&
			candidate.FunctionalState == existing.FunctionalState &&
			candidate.Supersession == existing.Supersession
	case "superseded":
		return candidate.Owner == existing.Owner &&
			!existing.Supersession.IsSuperseded &&
			existing.Supersession.SupersededBy == "" &&
			candidate.LifecycleState == LifecycleStateSuperseded &&
			candidate.FunctionalState == FunctionalStateSuperseded &&
			candidate.Supersession.IsSuperseded &&
			candidate.Supersession.SupersededBy != "" &&
			candidate.Supersession.Supersedes == existing.Supersession.Supersedes
	case "supersedes":
		return candidate.Owner == existing.Owner &&
			candidate.LifecycleState == existing.LifecycleState &&
			candidate.FunctionalState == existing.FunctionalState &&
			candidate.Supersession.IsSuperseded == existing.Supersession.IsSuperseded &&
			candidate.Supersession.SupersededBy == existing.Supersession.SupersededBy &&
			existing.Supersession.Supersedes == "" &&
			candidate.Supersession.Supersedes != ""
	case "supersedes_rollback":
		return candidate.Owner == existing.Owner &&
			candidate.LifecycleState == existing.LifecycleState &&
			candidate.FunctionalState == existing.FunctionalState &&
			candidate.Supersession.IsSuperseded == existing.Supersession.IsSuperseded &&
			candidate.Supersession.SupersededBy == existing.Supersession.SupersededBy &&
			len(existing.AuditTrail) > 0 &&
			existing.AuditTrail[len(existing.AuditTrail)-1].Action == "supersedes" &&
			existing.Supersession.Supersedes != "" &&
			candidate.Supersession.Supersedes == ""
	default:
		return false
	}
}

// Put inserts a new asset or updates an existing mutable draft asset.
// Overwriting any existing non-draft or immutable asset fails closed with ErrImmutableAssetMutation
// unless the write is a strictly immutable-safe governance append (owner assignment or supersession
// linking preserving all contract fields and the append-only audit trail), and silent rebinding is rejected.
func (s *InMemoryStore) Put(ctx context.Context, asset *Asset) error {
	if err := validateAssetStoreRecord(asset); err != nil {
		return err
	}
	key := assetStoreKey{tenantID: asset.TenantID, assetID: asset.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	cp := asset.Clone()
	existing, exists := s.assets[key]
	if exists {
		if isAssetImmutable(existing) {
			if !isImmutableSafeGovernancePut(existing, cp) {
				return ErrImmutableAssetMutation
			}
		} else {
			if err := assertNoIdentityRebinding(existing, cp); err != nil {
				return err
			}
		}
		if s.collidesWithOtherVersionLocked(existing, cp) {
			return ErrImmutableAssetMutation
		}
		cp.Revision = existing.Revision + 1
	} else {
		if s.collidesWithOtherVersionLocked(nil, cp) {
			return ErrImmutableAssetMutation
		}
		if cp.Revision == 0 {
			cp.Revision = 1
		}
	}
	if cp.LifecycleState != LifecycleStateDraft {
		cp.Version.IsImmutable = true
	}
	s.assets[key] = cp
	s.syncVersionLocked(existing, cp)
	return nil
}

// CompareAndSwap atomically replaces an existing mutable draft asset only when its revision matches expectedRevision.
func (s *InMemoryStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, asset *Asset) (*Asset, error) {
	if expectedRevision == 0 {
		return nil, fmt.Errorf("%w: expected revision must be > 0", ErrConcurrencyConflict)
	}
	if err := validateAssetStoreRecord(asset); err != nil {
		return nil, err
	}
	key := assetStoreKey{tenantID: asset.TenantID, assetID: asset.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, exists := s.assets[key]
	if !exists {
		return nil, ErrAssetNotFound
	}
	if isAssetImmutable(existing) {
		return nil, ErrImmutableAssetMutation
	}
	if existing.Revision != expectedRevision {
		return nil, ErrConcurrencyConflict
	}
	cp := asset.Clone()
	if err := assertNoIdentityRebinding(existing, cp); err != nil {
		return nil, err
	}
	if s.collidesWithOtherVersionLocked(existing, cp) {
		return nil, ErrImmutableAssetMutation
	}
	if cp.LifecycleState != LifecycleStateDraft {
		cp.Version.IsImmutable = true
	}
	cp.Revision = existing.Revision + 1
	s.assets[key] = cp
	s.syncVersionLocked(existing, cp)
	return cp.Clone(), nil
}

// Update atomically loads an asset, verifies optional CAS revision and immutability rules,
// runs mutate on a deep clone, prevents identity rebinding, increments Revision, and commits.
func (s *InMemoryStore) Update(ctx context.Context, tenantID, assetID string, expectedRevision uint64, allowImmutableGovernance bool, mutate func(*Asset) error) (*Asset, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, err
	}
	if err := validateStoreIdentifier(assetID, "asset_id"); err != nil {
		return nil, err
	}
	if mutate == nil {
		return nil, fmt.Errorf("mutate callback cannot be nil")
	}
	key := assetStoreKey{tenantID: tenantID, assetID: assetID}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, exists := s.assets[key]
	if !exists {
		return nil, ErrAssetNotFound
	}
	wasImmutable := isAssetImmutable(existing)
	if wasImmutable && !allowImmutableGovernance {
		return nil, ErrImmutableAssetMutation
	}
	candidate := existing.Clone()
	if err := mutate(candidate); err != nil {
		return nil, err
	}
	// Check optimistic concurrency AFTER callback authorization/scope/state checks so
	// cross-environment or unauthorized callers never receive a 409 existence/revision oracle (L2 P1).
	if expectedRevision > 0 && existing.Revision != expectedRevision {
		return nil, ErrConcurrencyConflict
	}
	if err := validateAssetStoreRecord(candidate); err != nil {
		return nil, err
	}
	if err := assertNoIdentityRebinding(existing, candidate); err != nil {
		return nil, err
	}
	if wasImmutable && allowImmutableGovernance {
		if err := assertImmutableContractFieldsUnchanged(existing, candidate); err != nil {
			return nil, err
		}
		candidate.Version.IsImmutable = true
	} else if candidate.LifecycleState != LifecycleStateDraft {
		candidate.Version.IsImmutable = true
	}
	if s.collidesWithOtherVersionLocked(existing, candidate) {
		return nil, ErrImmutableAssetMutation
	}
	candidate.Revision = existing.Revision + 1
	stored := candidate.Clone()
	s.assets[key] = stored
	s.syncVersionLocked(existing, stored)
	return stored.Clone(), nil
}

// RecordSupersessionAtomic validates and commits a reciprocal supersession link between olderID
// and newerID inside a single store write lock over the full tenant graph.
func (s *InMemoryStore) RecordSupersessionAtomic(
	ctx context.Context,
	tenantID, olderID, newerID string,
	validateAndMutate func(older, newer *Asset, allTenantAssets []*Asset) error,
) (*Asset, *Asset, error) {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return nil, nil, err
	}
	if err := validateStoreIdentifier(olderID, "older_asset_id"); err != nil {
		return nil, nil, err
	}
	if err := validateStoreIdentifier(newerID, "newer_asset_id"); err != nil {
		return nil, nil, err
	}
	if olderID == newerID {
		return nil, nil, fmt.Errorf("older_asset_id and newer_asset_id must be distinct")
	}
	if validateAndMutate == nil {
		return nil, nil, fmt.Errorf("validateAndMutate callback cannot be nil")
	}

	olderKey := assetStoreKey{tenantID: tenantID, assetID: olderID}
	newerKey := assetStoreKey{tenantID: tenantID, assetID: newerID}

	s.mu.Lock()
	defer s.mu.Unlock()

	existingOlder, okOlder := s.assets[olderKey]
	if !okOlder {
		return nil, nil, ErrAssetNotFound
	}
	existingNewer, okNewer := s.assets[newerKey]
	if !okNewer {
		return nil, nil, ErrAssetNotFound
	}

	tenantSnapshot := make([]*Asset, 0, len(s.assets))
	for k, a := range s.assets {
		if k.tenantID == tenantID && a != nil && a.TenantID == tenantID {
			tenantSnapshot = append(tenantSnapshot, a.Clone())
		}
	}

	olderCand := existingOlder.Clone()
	newerCand := existingNewer.Clone()
	if err := validateAndMutate(olderCand, newerCand, tenantSnapshot); err != nil {
		return nil, nil, err
	}
	if err := assertNoIdentityRebinding(existingOlder, olderCand); err != nil {
		return nil, nil, err
	}
	if err := assertNoIdentityRebinding(existingNewer, newerCand); err != nil {
		return nil, nil, err
	}
	if isAssetImmutable(existingOlder) {
		if err := assertImmutableContractFieldsUnchanged(existingOlder, olderCand); err != nil {
			return nil, nil, err
		}
	}
	if isAssetImmutable(existingNewer) {
		if err := assertImmutableContractFieldsUnchanged(existingNewer, newerCand); err != nil {
			return nil, nil, err
		}
	}

	olderCand.Version.IsImmutable = true
	if newerCand.LifecycleState != LifecycleStateDraft {
		newerCand.Version.IsImmutable = true
	}
	olderCand.Revision = existingOlder.Revision + 1
	newerCand.Revision = existingNewer.Revision + 1

	storedOlder := olderCand.Clone()
	storedNewer := newerCand.Clone()
	s.assets[olderKey] = storedOlder
	s.assets[newerKey] = storedNewer
	s.syncVersionLocked(existingOlder, storedOlder)
	s.syncVersionLocked(existingNewer, storedNewer)
	return storedOlder.Clone(), storedNewer.Clone(), nil
}

// Delete removes a mutable draft asset by exact composite (tenantID, assetID) key.
// Non-draft or immutable assets fail closed with ErrImmutableAssetMutation so immutability
// cannot be bypassed via delete-and-recreate.
func (s *InMemoryStore) Delete(ctx context.Context, tenantID, assetID string) error {
	if err := validateStoreIdentifier(tenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(assetID, "asset_id"); err != nil {
		return err
	}
	key := assetStoreKey{tenantID: tenantID, assetID: assetID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, exists := s.assets[key]; exists && isAssetImmutable(existing) {
		return ErrImmutableAssetMutation
	}
	for vk, prior := range s.versions {
		if vk.tenantID == tenantID && vk.assetID == assetID && isAssetImmutable(prior) {
			return ErrImmutableAssetMutation
		}
	}
	delete(s.assets, key)
	for vk := range s.versions {
		if vk.tenantID == tenantID && vk.assetID == assetID {
			delete(s.versions, vk)
		}
	}
	return nil
}

// GetAllAssetsAcrossTenants returns all assets across all tenants.
func (s *InMemoryStore) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []*Asset
	for _, a := range s.assets {
		result = append(result, a.Clone())
	}
	return result, nil
}

// DefaultCatalogService implements the CatalogService interface.
type DefaultCatalogService struct {
	store          Store
	supersessionMu sync.Mutex // serializes fallback mutations on non-AtomicAssetStore implementations
}

// NewCatalogService creates a new CatalogService instance backed by the given store.
func NewCatalogService(store Store) *DefaultCatalogService {
	return &DefaultCatalogService{
		store: store,
	}
}

// getScopedAsset resolves an asset strictly inside the validated tenant and the caller's environment scope.
// It returns (nil, nil) when the asset is absent, bound to another tenant, or outside the caller's
// environment scope, so callers emit a uniform 404 before any kind-specific permission check (anti-oracle).
func (s *DefaultCatalogService) getScopedAsset(ctx context.Context, auth AuthContext, tenantRef, assetID string) (*Asset, error) {
	return s.getScopedAssetVersion(ctx, auth, tenantRef, assetID, "")
}

// getScopedAssetVersion resolves either the latest asset (when versionRef is blank) or an exact
// historical version (when versionRef is non-blank) strictly inside the validated tenant and
// caller environment scope, preserving uniform 404 anti-oracle behavior (AUDIT-G).
func (s *DefaultCatalogService) getScopedAssetVersion(ctx context.Context, auth AuthContext, tenantRef, assetID, versionRef string) (*Asset, error) {
	tenant := strings.TrimSpace(tenantRef)
	id := strings.TrimSpace(assetID)
	ver := strings.TrimSpace(versionRef)
	if tenant == "" || id == "" {
		return nil, nil
	}
	var a *Asset
	var err error
	if ver != "" {
		if vs, ok := s.store.(VersionedAssetStore); ok {
			a, err = vs.GetByVersion(ctx, tenant, id, ver)
		} else {
			a, err = s.store.Get(ctx, tenant, id)
			if err == nil && a != nil && strings.TrimSpace(a.Version.VersionID) != ver && strings.TrimSpace(a.Version.SemVer) != ver {
				a = nil
			}
		}
	} else {
		a, err = s.store.Get(ctx, tenant, id)
	}
	if err != nil || a == nil {
		return nil, err
	}
	if strings.TrimSpace(a.TenantID) != tenant || strings.TrimSpace(a.ID) != id || !EnvironmentVisibleToCaller(auth, a.EnvironmentID) {
		return nil, nil
	}
	return a, nil
}

// listScopedAssets lists assets bound to the validated tenant and visible in the caller's environment scope.
func (s *DefaultCatalogService) listScopedAssets(ctx context.Context, auth AuthContext, tenantRef string) ([]*Asset, error) {
	tenant := strings.TrimSpace(tenantRef)
	assets, err := s.store.List(ctx, tenant)
	if err != nil {
		return nil, err
	}
	scoped := make([]*Asset, 0, len(assets))
	for _, a := range assets {
		if a == nil || strings.TrimSpace(a.TenantID) != tenant || !EnvironmentVisibleToCaller(auth, a.EnvironmentID) {
			continue
		}
		scoped = append(scoped, a)
	}
	return scoped, nil
}

// canonicalAuthorizedEnvs returns a sorted, deduplicated slice of trimmed authorized environments.
func canonicalAuthorizedEnvs(envs []string) []string {
	if len(envs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(envs))
	out := make([]string, 0, len(envs))
	for _, e := range envs {
		t := strings.TrimSpace(e)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// cursorMatchesScope binds an opaque cursor to the tenant, caller environment, and authorized environment set that produced it.
func cursorMatchesScope(p *CursorPayload, auth AuthContext, tenantRef string) bool {
	if p == nil || p.TenantID != strings.TrimSpace(tenantRef) || p.EnvironmentID != strings.TrimSpace(auth.EnvironmentID) {
		return false
	}
	want := canonicalAuthorizedEnvs(auth.AuthorizedEnvironments)
	got := canonicalAuthorizedEnvs(p.AuthorizedEnvs)
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

// clampLimit validates and bounds page limit between 1 and 100 (default 25).
func clampLimit(limit int) int {
	if limit <= 0 {
		return 25
	}
	if limit > 100 {
		return 100
	}
	return limit
}

// Browse implements Class 0 Operation 1: Browse.
func (s *DefaultCatalogService) Browse(ctx context.Context, auth AuthContext, req BrowseRequest) (*BrowseResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	// 1. Tenant validation
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	// 2. Base library permission check
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// 3. Retrieve assets for tenant within caller environment scope
	assets, err := s.listScopedAssets(ctx, auth, req.TenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve catalog assets", corrID, 500, true)
	}

	// 4. Filter visible assets
	var visible []*Asset
	for _, a := range assets {
		// Silent omission if caller cannot read asset kind
		if !auth.CanReadAssetKind(a.Type) {
			continue
		}
		if req.Kind != "" && a.Type != req.Kind {
			continue
		}
		visible = append(visible, a)
	}

	// 5. Compound Sort: (sort_field, id ASC)
	sortField := req.SortField
	if sortField == "" {
		sortField = "updated_at"
	}
	sortDir := strings.ToLower(req.SortDirection)
	if sortDir != "asc" && sortDir != "desc" {
		sortDir = "desc"
	}
	sortAssets(visible, sortField, sortDir)

	// 6. Paginate using opaque cursor
	limit := clampLimit(req.Limit)
	startIndex := 0
	if req.Cursor != "" {
		payload, err := DecodeCursor(req.Cursor)
		if err != nil || !cursorMatchesScope(payload, auth, req.TenantRef) || payload.SortField != sortField || payload.SortDirection != sortDir {
			return nil, NewError(ErrorCodeInvalidCursor, "Invalid or expired cursor token", corrID, 400, false)
		}
		// Find index of tiebreaker
		found := false
		for i, a := range visible {
			if a.ID == payload.TiebreakerID {
				startIndex = i + 1
				found = true
				break
			}
		}
		if !found {
			// If cursor item disappeared, cursor is invalid
			return nil, NewError(ErrorCodeInvalidCursor, "Cursor anchor point not found", corrID, 400, false)
		}
	}

	endIndex := startIndex + limit
	hasMore := false
	if endIndex < len(visible) {
		hasMore = true
	} else {
		endIndex = len(visible)
	}

	var pageItems []AssetSummary
	if startIndex < len(visible) {
		for _, a := range visible[startIndex:endIndex] {
			pageItems = append(pageItems, a.ToSummary())
		}
	}

	var cursorNext string
	if hasMore && len(pageItems) > 0 {
		lastItem := pageItems[len(pageItems)-1]
		cursorNext = EncodeCursor(CursorPayload{
			Version:        1,
			TenantID:       strings.TrimSpace(req.TenantRef),
			EnvironmentID:  strings.TrimSpace(auth.EnvironmentID),
			AuthorizedEnvs: canonicalAuthorizedEnvs(auth.AuthorizedEnvironments),
			SortField:      sortField,
			SortDirection:  sortDir,
			LastValue:      getSortFieldValue(lastItem, sortField),
			TiebreakerID:   lastItem.ID,
			Fingerprint:    fmt.Sprintf("fp-%d", len(visible)),
		})
	}

	return &BrowseResponse{
		Items: pageItems,
		Pagination: PaginationInfo{
			Limit:        limit,
			HasMore:      hasMore,
			CursorNext:   cursorNext,
			TotalCount:   len(visible),
			IsTotalExact: true,
		},
	}, nil
}

// Search implements Class 0 Operation 2: Search.
func (s *DefaultCatalogService) Search(ctx context.Context, auth AuthContext, req SearchRequest) (*SearchResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	query := strings.TrimSpace(req.QueryText)
	if query == "" {
		return nil, NewError(ErrorCodeInvalidFilterParameter, "Search query text cannot be empty", corrID, 400, false)
	}

	assets, err := s.listScopedAssets(ctx, auth, req.TenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve search assets", corrID, 500, true)
	}

	queryLower := strings.ToLower(query)
	var matched []*Asset
	for _, a := range assets {
		if !auth.CanReadAssetKind(a.Type) {
			continue
		}
		if req.Kind != "" && a.Type != req.Kind {
			continue
		}

		// Deterministic token & substring matching
		nameMatch := strings.Contains(strings.ToLower(a.Name), queryLower)
		displayMatch := strings.Contains(strings.ToLower(a.DisplayName), queryLower)
		descMatch := strings.Contains(strings.ToLower(a.Description), queryLower)
		tagMatch := false
		for _, tag := range a.Tags {
			if strings.Contains(strings.ToLower(tag), queryLower) {
				tagMatch = true
				break
			}
		}

		if nameMatch || displayMatch || descMatch || tagMatch {
			matched = append(matched, a)
		}
	}

	// Sort matching items
	sortAssets(matched, "updated_at", "desc")

	limit := clampLimit(req.Limit)
	startIndex := 0
	if req.Cursor != "" {
		payload, err := DecodeCursor(req.Cursor)
		if err != nil || !cursorMatchesScope(payload, auth, req.TenantRef) {
			return nil, NewError(ErrorCodeInvalidCursor, "Invalid search cursor", corrID, 400, false)
		}
		found := false
		for i, a := range matched {
			if a.ID == payload.TiebreakerID {
				startIndex = i + 1
				found = true
				break
			}
		}
		if !found {
			return nil, NewError(ErrorCodeInvalidCursor, "Search cursor item not found", corrID, 400, false)
		}
	}

	endIndex := startIndex + limit
	hasMore := false
	if endIndex < len(matched) {
		hasMore = true
	} else {
		endIndex = len(matched)
	}

	var pageItems []AssetSummary
	if startIndex < len(matched) {
		for _, a := range matched[startIndex:endIndex] {
			summary := a.ToSummary()
			// If Shared Search is unavailable, mark functional state as partial degradation
			if !req.SharedSearchAvailable {
				summary.FunctionalState = FunctionalStatePartial
			}
			pageItems = append(pageItems, summary)
		}
	}

	var cursorNext string
	if hasMore && len(pageItems) > 0 {
		lastItem := pageItems[len(pageItems)-1]
		cursorNext = EncodeCursor(CursorPayload{
			Version:        1,
			TenantID:       strings.TrimSpace(req.TenantRef),
			EnvironmentID:  strings.TrimSpace(auth.EnvironmentID),
			AuthorizedEnvs: canonicalAuthorizedEnvs(auth.AuthorizedEnvironments),
			SortField:      "updated_at",
			SortDirection:  "desc",
			LastValue:      lastItem.UpdatedAt.Format(time.RFC3339Nano),
			TiebreakerID:   lastItem.ID,
			Fingerprint:    fmt.Sprintf("search-%d", len(matched)),
		})
	}

	return &SearchResponse{
		Items: pageItems,
		Pagination: PaginationInfo{
			Limit:        limit,
			HasMore:      hasMore,
			CursorNext:   cursorNext,
			TotalCount:   len(matched),
			IsTotalExact: true,
		},
	}, nil
}

// Filter implements Class 0 Operation 3: Filter.
func (s *DefaultCatalogService) Filter(ctx context.Context, auth AuthContext, req FilterRequest) (*FilterResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	assets, err := s.listScopedAssets(ctx, auth, req.TenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve filter assets", corrID, 500, true)
	}

	var filtered []*Asset
	for _, a := range assets {
		if !auth.CanReadAssetKind(a.Type) {
			continue
		}

		// Kinds filter
		if len(req.Criteria.Kinds) > 0 {
			match := false
			for _, k := range req.Criteria.Kinds {
				if a.Type == k {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}

		// Lifecycle states filter
		if len(req.Criteria.LifecycleStates) > 0 {
			match := false
			for _, ls := range req.Criteria.LifecycleStates {
				if a.LifecycleState == ls {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}

		// Functional states filter
		if len(req.Criteria.FunctionalStates) > 0 {
			match := false
			for _, fs := range req.Criteria.FunctionalStates {
				if a.FunctionalState == fs {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}

		// Owner filter (including "unknown")
		if req.Criteria.OwnerID != "" {
			if req.Criteria.OwnerID == "unknown" {
				if !a.Owner.IsUnknown {
					continue
				}
			} else {
				if a.Owner.OwnerID != req.Criteria.OwnerID {
					continue
				}
			}
		}

		// Risk levels filter
		if len(req.Criteria.RiskLevels) > 0 {
			match := false
			for _, r := range req.Criteria.RiskLevels {
				if a.RiskClassification == r {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}

		// AI powered flag filter
		if req.Criteria.IsAIPowered != nil {
			if a.IsAIPowered != *req.Criteria.IsAIPowered {
				continue
			}
		}

		// Tags filter (AND match: all requested tags must be present)
		if len(req.Criteria.Tags) > 0 {
			allTagsFound := true
			for _, reqTag := range req.Criteria.Tags {
				found := false
				for _, aTag := range a.Tags {
					if strings.EqualFold(aTag, reqTag) {
						found = true
						break
					}
				}
				if !found {
					allTagsFound = false
					break
				}
			}
			if !allTagsFound {
				continue
			}
		}

		filtered = append(filtered, a)
	}

	sortField := req.SortField
	if sortField == "" {
		sortField = "updated_at"
	}
	sortDir := strings.ToLower(req.SortDirection)
	if sortDir != "asc" && sortDir != "desc" {
		sortDir = "desc"
	}
	sortAssets(filtered, sortField, sortDir)

	limit := clampLimit(req.Limit)
	startIndex := 0
	if req.Cursor != "" {
		payload, err := DecodeCursor(req.Cursor)
		if err != nil || !cursorMatchesScope(payload, auth, req.TenantRef) {
			return nil, NewError(ErrorCodeInvalidCursor, "Invalid filter cursor", corrID, 400, false)
		}
		found := false
		for i, a := range filtered {
			if a.ID == payload.TiebreakerID {
				startIndex = i + 1
				found = true
				break
			}
		}
		if !found {
			return nil, NewError(ErrorCodeInvalidCursor, "Filter cursor item not found", corrID, 400, false)
		}
	}

	endIndex := startIndex + limit
	hasMore := false
	if endIndex < len(filtered) {
		hasMore = true
	} else {
		endIndex = len(filtered)
	}

	var pageItems []AssetSummary
	if startIndex < len(filtered) {
		for _, a := range filtered[startIndex:endIndex] {
			pageItems = append(pageItems, a.ToSummary())
		}
	}

	var cursorNext string
	if hasMore && len(pageItems) > 0 {
		lastItem := pageItems[len(pageItems)-1]
		cursorNext = EncodeCursor(CursorPayload{
			Version:        1,
			TenantID:       strings.TrimSpace(req.TenantRef),
			EnvironmentID:  strings.TrimSpace(auth.EnvironmentID),
			AuthorizedEnvs: canonicalAuthorizedEnvs(auth.AuthorizedEnvironments),
			SortField:      sortField,
			SortDirection:  sortDir,
			LastValue:      getSortFieldValue(lastItem, sortField),
			TiebreakerID:   lastItem.ID,
			Fingerprint:    fmt.Sprintf("filter-%d", len(filtered)),
		})
	}

	return &FilterResponse{
		Items: pageItems,
		Pagination: PaginationInfo{
			Limit:        limit,
			HasMore:      hasMore,
			CursorNext:   cursorNext,
			TotalCount:   len(filtered),
			IsTotalExact: true,
		},
	}, nil
}

// Group implements Class 0 Operation 4: Group.
func (s *DefaultCatalogService) Group(ctx context.Context, auth AuthContext, req GroupRequest) (*GroupResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	// Validate grouping facet
	switch req.GroupBy {
	case FacetKind, FacetLifecycleState, FacetOwner, FacetRiskClassification:
	default:
		return nil, NewError(
			ErrorCodeUnsupportedGroupingFacet,
			fmt.Sprintf("Facet %q is not supported. Must be by_kind, by_lifecycle_state, by_owner, or by_risk_classification", req.GroupBy),
			corrID,
			400,
			false,
		)
	}

	assets, err := s.listScopedAssets(ctx, auth, req.TenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve grouping assets", corrID, 500, true)
	}

	counts := make(map[string]int)
	total := 0

	for _, a := range assets {
		if !auth.CanReadAssetKind(a.Type) {
			continue
		}

		// Apply optional pre-filter if provided
		if req.Criteria != nil {
			if len(req.Criteria.Kinds) > 0 {
				match := false
				for _, k := range req.Criteria.Kinds {
					if a.Type == k {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
			if len(req.Criteria.LifecycleStates) > 0 {
				match := false
				for _, ls := range req.Criteria.LifecycleStates {
					if a.LifecycleState == ls {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
		}

		total++
		var key string
		switch req.GroupBy {
		case FacetKind:
			key = string(a.Type)
		case FacetLifecycleState:
			key = string(a.LifecycleState)
		case FacetOwner:
			a.Owner.Normalize()
			key = a.Owner.DisplayName
		case FacetRiskClassification:
			key = string(a.RiskClassification)
		}

		counts[key]++
	}

	// Sort buckets deterministically by key ASC
	var keys []string
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buckets []GroupBucket
	for _, k := range keys {
		buckets = append(buckets, GroupBucket{Key: k, Count: counts[k]})
	}

	return &GroupResponse{
		Facet:      req.GroupBy,
		Groups:     buckets,
		TotalItems: total,
	}, nil
}

// Open implements Class 0 Operation 5: Open.
func (s *DefaultCatalogService) Open(ctx context.Context, auth AuthContext, req OpenRequest) (*OpenResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required to open an asset", corrID, 400, false)
	}

	if strings.TrimSpace(req.ReturnOrigin) == "" {
		return nil, NewError(ErrorCodeMissingReturnOrigin, "Return origin is required to open an asset", corrID, 400, false)
	}

	// Existence Oracle Elimination: Look up exact requested version (or latest) in active tenant and caller environment scope
	asset, err := s.getScopedAssetVersion(ctx, auth, req.TenantRef, req.AssetID, req.VersionID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to inspect asset", corrID, 500, true)
	}

	if asset == nil {
		// Uniform 404 whether non-existent or foreign tenant
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}

	// Caller must have read permission for this kind
	if !auth.CanReadAssetKind(asset.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("perm.studio.%s.read", asset.Type), corrID)
	}

	targetSurface := "builder"
	surfaceRoute := fmt.Sprintf("/studio/builder/%s/%s", asset.Type, asset.ID)

	contextTokens := map[string]string{
		"tenant_id": strings.TrimSpace(req.TenantRef),
		"type":      string(asset.Type),
	}
	if env := strings.TrimSpace(asset.EnvironmentID); env != "" {
		contextTokens["environment_id"] = env
	}

	return &OpenResponse{
		TargetSurface: targetSurface,
		SurfaceRoute:  surfaceRoute,
		AssetID:       asset.ID,
		VersionID:     asset.Version.VersionID,
		ReturnOrigin:  req.ReturnOrigin,
		ContextTokens: contextTokens,
	}, nil
}

// Inspect implements Class 0 Operation 6: Inspect.
func (s *DefaultCatalogService) Inspect(ctx context.Context, auth AuthContext, req InspectRequest) (*InspectResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	if strings.TrimSpace(req.AssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Asset ID is required to inspect an asset", corrID, 400, false)
	}

	// Retrieve exact requested version (or latest) in tenant and caller environment scope
	asset, err := s.getScopedAssetVersion(ctx, auth, req.TenantRef, req.AssetID, req.VersionID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve asset", corrID, 500, true)
	}

	// Existence Oracle Elimination:
	// If asset not found in active tenant scope, check across all tenants to ensure uniform 404!
	if asset == nil {
		return nil, NewAssetNotFoundError(req.AssetID, req.TenantRef, corrID)
	}

	// Pre-authorization check: If caller lacks asset-specific read permission,
	// return HTTP 200 sanitized stub with functional_state: "permission-filtered" (Existence Oracle Elimination)
	if !auth.CanReadAssetKind(asset.Type) {
		stub := SanitizeAssetForInspect(asset)
		return &InspectResponse{Asset: stub}, nil
	}

	return &InspectResponse{Asset: asset.Clone()}, nil
}

// Compare implements Class 0 Operation 7: Compare.
func (s *DefaultCatalogService) Compare(ctx context.Context, auth AuthContext, req CompareRequest) (*CompareResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	if strings.TrimSpace(req.BaseAssetID) == "" || strings.TrimSpace(req.TargetAssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Both base_asset_id and target_asset_id are required for comparison", corrID, 400, false)
	}

	baseAsset, err := s.getScopedAssetVersion(ctx, auth, req.TenantRef, req.BaseAssetID, req.BaseVersionID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve base asset", corrID, 500, true)
	}
	if baseAsset == nil {
		return nil, NewAssetNotFoundError(req.BaseAssetID, req.TenantRef, corrID)
	}

	targetAsset, err := s.getScopedAssetVersion(ctx, auth, req.TenantRef, req.TargetAssetID, req.TargetVersionID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve target asset", corrID, 500, true)
	}
	if targetAsset == nil {
		return nil, NewAssetNotFoundError(req.TargetAssetID, req.TenantRef, corrID)
	}

	// Permissions check on both kinds
	if !auth.CanReadAssetKind(baseAsset.Type) || !auth.CanReadAssetKind(targetAsset.Type) {
		return nil, NewPermissionDeniedError("insufficient permissions to compare assets", corrID)
	}

	diff := computeStructuralDiff(baseAsset, targetAsset)

	return &CompareResponse{
		Base:   baseAsset.ToSummary(),
		Target: targetAsset.ToSummary(),
		Diff:   diff,
	}, nil
}

// computeStructuralDiff calculates parameter and dependency differences between two assets.
func computeStructuralDiff(base, target *Asset) StructuralDiff {
	diff := StructuralDiff{
		OldRisk:                   base.RiskClassification,
		NewRisk:                   target.RiskClassification,
		RiskClassificationChanged: base.RiskClassification != target.RiskClassification,
		AIFlagChanged:             base.IsAIPowered != target.IsAIPowered,
		OldLifecycle:              base.LifecycleState,
		NewLifecycle:              target.LifecycleState,
		LifecycleChanged:          base.LifecycleState != target.LifecycleState,
	}

	baseParams := make(map[string]Parameter)
	for _, p := range base.Parameters {
		baseParams[p.Name] = p
	}

	targetParams := make(map[string]Parameter)
	for _, p := range target.Parameters {
		targetParams[p.Name] = p
		bp, exists := baseParams[p.Name]
		if !exists {
			diff.ParametersAdded = append(diff.ParametersAdded, p)
		} else if bp.Type != p.Type || bp.Required != p.Required {
			diff.ParametersModified = append(diff.ParametersModified, p)
		}
	}

	for _, bp := range base.Parameters {
		if _, exists := targetParams[bp.Name]; !exists {
			diff.ParametersRemoved = append(diff.ParametersRemoved, bp)
		}
	}

	// Dependencies comparison
	baseDeps := make(map[string]Dependency)
	for _, d := range base.Dependencies {
		baseDeps[d.RefID] = d
	}

	for _, td := range target.Dependencies {
		bd, exists := baseDeps[td.RefID]
		if exists && bd.VersionConstraint != td.VersionConstraint {
			diff.DependenciesChanged = append(diff.DependenciesChanged, DependencyChange{
				RefID:         td.RefID,
				OldConstraint: bd.VersionConstraint,
				NewConstraint: td.VersionConstraint,
			})
		}
	}

	return diff
}

// ClonePreparation implements Class 0 Operation 8: Clone Preparation.
func (s *DefaultCatalogService) ClonePreparation(ctx context.Context, auth AuthContext, req ClonePreparationRequest) (*ClonePreparationResponse, error) {
	corrID := req.CorrelationID
	if corrID == "" {
		corrID = GenerateCorrelationID()
	}

	if errEnv := ValidateTenantScope(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corrID)
	}

	if strings.TrimSpace(req.SourceAssetID) == "" {
		return nil, NewError(ErrorCodeMissingAssetID, "Source asset ID is required for clone preparation", corrID, 400, false)
	}

	// Strictly prohibit cross-tenant cloning under ADR-0008, and clone preparation outside the active tenant.
	targetTenant := strings.TrimSpace(req.TargetTenantRef)
	if targetTenant != "" && targetTenant != strings.TrimSpace(req.TenantRef) {
		return nil, NewError(
			ErrorCodeCrossTenantMutationForbidden,
			"Cross-tenant cloning is strictly forbidden",
			corrID,
			403,
			false,
		)
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corrID); errEnv != nil {
		return nil, errEnv
	}

	source, err := s.getScopedAssetVersion(ctx, auth, req.TenantRef, req.SourceAssetID, req.SourceVersionID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "Failed to retrieve source asset", corrID, 500, true)
	}
	if source == nil {
		return nil, NewAssetNotFoundError(req.SourceAssetID, req.TenantRef, corrID)
	}

	if !auth.CanReadAssetKind(source.Type) {
		return nil, NewPermissionDeniedError(fmt.Sprintf("perm.studio.%s.read", source.Type), corrID)
	}

	now := time.Now().UTC()
	draftID := fmt.Sprintf("%s-clone-%s", source.Type, GenerateRandomSuffix())

	// Build deep copied clone
	clone := source.Clone()
	clone.ID = draftID
	clone.Name = source.Name + "-copy"
	clone.DisplayName = "Copy of " + source.DisplayName
	clone.LifecycleState = LifecycleStateDraft
	clone.FunctionalState = FunctionalStateReady
	clone.Version = VersionInfo{
		VersionID:   fmt.Sprintf("ver-%s-draft", draftID),
		SemVer:      "0.1.0-draft",
		CreatedAt:   now,
		IsImmutable: false,
	}

	// Strip credentials & secret values from dependencies
	var sanitizedDeps []Dependency
	for _, d := range clone.Dependencies {
		if d.Kind == "secret_reference" {
			// Mask or omit raw secret reference
			d.IsMasked = true
			d.Purpose = "Opaque secret reference preserved (unbound)"
		}
		sanitizedDeps = append(sanitizedDeps, d)
	}
	clone.Dependencies = sanitizedDeps

	// Record provenance
	chain := make([]string, len(source.Provenance.ProvenanceChain), len(source.Provenance.ProvenanceChain)+1)
	copy(chain, source.Provenance.ProvenanceChain)
	sourceRef := fmt.Sprintf("%s@%s", source.ID, source.Version.SemVer)
	chain = append(chain, sourceRef)

	clonedBy := strings.TrimSpace(auth.PrincipalID)
	if clonedBy == "" {
		clonedBy = "unknown"
	}

	clone.Provenance = Provenance{
		CreatedBy:       clonedBy,
		CreatedAt:       now,
		UpdatedBy:       clonedBy,
		UpdatedAt:       now,
		ParentID:        source.ID,
		ClonedFrom:      source.ID,
		ProvenanceChain: chain,
	}
	clone.CreatedAt = now
	clone.UpdatedAt = now

	tenant := strings.TrimSpace(req.TenantRef)
	return &ClonePreparationResponse{
		DraftClone: DraftCloneDescriptor{
			DraftAssetID:      draftID,
			ClonedFromID:      source.ID,
			SourceVersion:     source.Version.SemVer,
			SourceTenantID:    tenant,
			TargetTenantID:    tenant,
			ClonedBy:          clonedBy,
			ClonedAt:          now,
			ProvenanceChain:   cloneStrings(chain),
			PrefilledMetadata: clone,
		},
	}, nil
}

// Execution verbs permanently blocked under REQ-PROD-006:

func (s *DefaultCatalogService) Invoke(ctx context.Context, auth AuthContext, req any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}

func (s *DefaultCatalogService) Execute(ctx context.Context, auth AuthContext, req any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}

func (s *DefaultCatalogService) Run(ctx context.Context, auth AuthContext, req any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}

func (s *DefaultCatalogService) Call(ctx context.Context, auth AuthContext, req any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}

func (s *DefaultCatalogService) Trigger(ctx context.Context, auth AuthContext, req any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

// Helper sorting functions:

func sortAssets(assets []*Asset, sortField, sortDir string) {
	sort.Slice(assets, func(i, j int) bool {
		valI := getAssetSortValue(assets[i], sortField)
		valJ := getAssetSortValue(assets[j], sortField)

		if valI != valJ {
			if sortDir == "asc" {
				return valI < valJ
			}
			return valI > valJ
		}
		// Deterministic tiebreaker: id ASC
		return assets[i].ID < assets[j].ID
	})
}

func getAssetSortValue(a *Asset, field string) string {
	switch strings.ToLower(field) {
	case "name":
		return strings.ToLower(a.Name)
	case "id":
		return a.ID
	case "created_at":
		return a.CreatedAt.Format(time.RFC3339Nano)
	case "updated_at":
		return a.UpdatedAt.Format(time.RFC3339Nano)
	default:
		return a.UpdatedAt.Format(time.RFC3339Nano)
	}
}

func getSortFieldValue(s AssetSummary, field string) string {
	switch strings.ToLower(field) {
	case "name":
		return strings.ToLower(s.Name)
	case "id":
		return s.ID
	case "updated_at":
		return s.UpdatedAt.Format(time.RFC3339Nano)
	default:
		return s.UpdatedAt.Format(time.RFC3339Nano)
	}
}

// GenerateRandomSuffix returns a short hex string.
func GenerateRandomSuffix() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "abcd"
	}
	return hex.EncodeToString(b)
}
