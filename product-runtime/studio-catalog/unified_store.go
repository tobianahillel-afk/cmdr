package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxStudioSnapshotBytes = 16 << 20 // 16 MiB atomic snapshot cap

var (
	ErrStudioSnapshotTooLarge = errors.New("studio-snapshot-too-large")
	ErrStudioCorruptSnapshot  = errors.New("studio-corrupt-snapshot")
)

func readBoundedStudioSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	f, err := os.Open(path) // #nosec G304 -- caller-configured local durable store path
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > maxBytes {
		return nil, true, fmt.Errorf("%w: size exceeds limit %d", ErrStudioSnapshotTooLarge, maxBytes)
	}
	return data, true, nil
}

func writeStudioSnapshotAtomic(path string, payload []byte, maxBytes int) error {
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: encoded size %d exceeds limit %d", ErrStudioSnapshotTooLarge, len(payload), maxBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".studio-store-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// -------------------------------------------------------------------------
// Durable Atomic FileCatalogStore (CAP-STD-001 / CAP-STD-002)
// -------------------------------------------------------------------------

type catalogFileSnapshot struct {
	SchemaVersion int      `json:"schema_version"`
	Assets        []*Asset `json:"assets"`
	Versions      []*Asset `json:"versions"`
}

// FileCatalogStore provides durable atomic JSON file persistence for Studio Library Assets
// with 0o600 permissions, 16 MiB bounded snapshots, and full AtomicAssetStore + VersionedAssetStore support.
type FileCatalogStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemoryStore
}

// NewFileCatalogStore opens or initializes a durable FileCatalogStore at path.
func NewFileCatalogStore(path string) (*FileCatalogStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	store := &FileCatalogStore{
		path:             filepath.Clean(path),
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryStore(),
	}
	if err := store.loadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileCatalogStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileCatalogStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil || !exists {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty catalog snapshot", ErrStudioCorruptSnapshot)
	}
	var snap catalogFileSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemoryStore()
	seenAssets := make(map[assetStoreKey]bool, len(snap.Assets))
	for _, a := range snap.Assets {
		if err := validateAssetStoreRecord(a); err != nil {
			return fmt.Errorf("%w: invalid asset entry: %v", ErrStudioCorruptSnapshot, err)
		}
		k := assetStoreKey{tenantID: a.TenantID, assetID: a.ID}
		if seenAssets[k] {
			return fmt.Errorf("%w: duplicate asset key (%s,%s)", ErrStudioCorruptSnapshot, a.TenantID, a.ID)
		}
		seenAssets[k] = true
		cp := a.Clone()
		nextMem.assets[k] = cp
		if vk := canonicalAssetVersionKey(cp); vk != "" {
			nextMem.versions[assetVersionKey{tenantID: cp.TenantID, assetID: cp.ID, version: vk}] = cp.Clone()
		}
	}
	seenVersions := make(map[assetVersionKey]bool, len(snap.Versions))
	for _, v := range snap.Versions {
		if err := validateAssetStoreRecord(v); err != nil {
			return fmt.Errorf("%w: invalid asset version entry: %v", ErrStudioCorruptSnapshot, err)
		}
		vk := canonicalAssetVersionKey(v)
		if vk == "" {
			return fmt.Errorf("%w: asset version entry missing version key", ErrStudioCorruptSnapshot)
		}
		key := assetVersionKey{tenantID: v.TenantID, assetID: v.ID, version: vk}
		if seenVersions[key] {
			return fmt.Errorf("%w: duplicate asset version (%s,%s,%s)", ErrStudioCorruptSnapshot, v.TenantID, v.ID, vk)
		}
		seenVersions[key] = true
		nextMem.versions[key] = v.Clone()
	}
	s.mem = nextMem
	return nil
}

func (s *FileCatalogStore) cloneMemLocked() *InMemoryStore {
	cp := NewInMemoryStore()
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for k, a := range s.mem.assets {
		cp.assets[k] = a.Clone()
	}
	for k, v := range s.mem.versions {
		cp.versions[k] = v.Clone()
	}
	return cp
}

func (s *FileCatalogStore) persistCandidateLocked(candidate *InMemoryStore) error {
	candidate.mu.RLock()
	assets := make([]*Asset, 0, len(candidate.assets))
	for _, a := range candidate.assets {
		assets = append(assets, a.Clone())
	}
	versions := make([]*Asset, 0, len(candidate.versions))
	for _, v := range candidate.versions {
		versions = append(versions, v.Clone())
	}
	candidate.mu.RUnlock()

	sort.Slice(assets, func(i, j int) bool {
		if assets[i].TenantID != assets[j].TenantID {
			return assets[i].TenantID < assets[j].TenantID
		}
		return assets[i].ID < assets[j].ID
	})
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].TenantID != versions[j].TenantID {
			return versions[i].TenantID < versions[j].TenantID
		}
		if versions[i].ID != versions[j].ID {
			return versions[i].ID < versions[j].ID
		}
		return canonicalAssetVersionKey(versions[i]) < canonicalAssetVersionKey(versions[j])
	})
	payload, err := json.MarshalIndent(catalogFileSnapshot{
		SchemaVersion: 1,
		Assets:        assets,
		Versions:      versions,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileCatalogStore) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.Get(ctx, tenantID, assetID)
}

func (s *FileCatalogStore) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.List(ctx, tenantID)
}

func (s *FileCatalogStore) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.GetAllAssetsAcrossTenants(ctx)
}

func (s *FileCatalogStore) GetByVersion(ctx context.Context, tenantID, assetID, versionRef string) (*Asset, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.GetByVersion(ctx, tenantID, assetID, versionRef)
}

func (s *FileCatalogStore) ListVersions(ctx context.Context, tenantID, assetID string) ([]*Asset, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.ListVersions(ctx, tenantID, assetID)
}

func (s *FileCatalogStore) Put(ctx context.Context, asset *Asset) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.Put(ctx, asset); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileCatalogStore) Delete(ctx context.Context, tenantID, assetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.Delete(ctx, tenantID, assetID); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileCatalogStore) Create(ctx context.Context, asset *Asset) (*Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	out, err := cand.Create(ctx, asset)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	s.mem = cand
	return out, nil
}

func (s *FileCatalogStore) Update(ctx context.Context, tenantID, assetID string, expectedRevision uint64, allowImmutableGovernance bool, mutate func(*Asset) error) (*Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	out, err := cand.Update(ctx, tenantID, assetID, expectedRevision, allowImmutableGovernance, mutate)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	s.mem = cand
	return out, nil
}

func (s *FileCatalogStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, asset *Asset) (*Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	out, err := cand.CompareAndSwap(ctx, expectedRevision, asset)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	s.mem = cand
	return out, nil
}

func (s *FileCatalogStore) RecordSupersessionAtomic(ctx context.Context, tenantID, olderID, newerID string, validateAndMutate func(older, newer *Asset, allTenantAssets []*Asset) error) (*Asset, *Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	o, n, err := cand.RecordSupersessionAtomic(ctx, tenantID, olderID, newerID, validateAndMutate)
	if err != nil {
		return nil, nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, nil, err
	}
	s.mem = cand
	return o, n, nil
}

func (s *FileCatalogStore) RegisterVersion(ctx context.Context, asset *Asset) (*Asset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	out, err := cand.RegisterVersion(ctx, asset)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	s.mem = cand
	return out, nil
}

// -------------------------------------------------------------------------
// Durable Atomic FileToolStore (CAP-STD-003)
// -------------------------------------------------------------------------

type toolFileSnapshot struct {
	SchemaVersion int               `json:"schema_version"`
	Tools         []*ToolDefinition `json:"tools"`
	Versions      []*ToolDefinition `json:"versions"`
}

// FileToolStore provides durable atomic JSON file persistence for ToolDefinitions
// with 0o600 permissions, 16 MiB bounded snapshots, and full VersionedToolStore support.
type FileToolStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemoryToolStore
}

// NewFileToolStore opens or initializes a durable FileToolStore at path.
func NewFileToolStore(path string) (*FileToolStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	store := &FileToolStore{
		path:             filepath.Clean(path),
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryToolStore(),
	}
	if err := store.loadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileToolStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileToolStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil || !exists {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty tool snapshot", ErrStudioCorruptSnapshot)
	}
	var snap toolFileSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemoryToolStore()
	seenTools := make(map[toolStoreKey]bool, len(snap.Tools))
	for _, t := range snap.Tools {
		if t == nil || validateStoreIdentifier(t.TenantID, "tenant_id") != nil || validateStoreIdentifier(t.ID, "tool_id") != nil ||
			(t.EnvironmentID != "" && validateStoreIdentifier(t.EnvironmentID, "environment_id") != nil) {
			return fmt.Errorf("%w: invalid tool entry in snapshot", ErrStudioCorruptSnapshot)
		}
		k := toolStoreKey{tenantID: t.TenantID, toolID: t.ID}
		if seenTools[k] {
			return fmt.Errorf("%w: duplicate tool key (%s,%s)", ErrStudioCorruptSnapshot, t.TenantID, t.ID)
		}
		seenTools[k] = true
		cp := t.Clone()
		nextMem.tools[k] = cp
		if vk := canonicalToolVersionKey(cp); vk != "" {
			nextMem.versions[toolVersionKey{tenantID: cp.TenantID, toolID: cp.ID, version: vk}] = cp.Clone()
		}
	}
	seenVersions := make(map[toolVersionKey]bool, len(snap.Versions))
	for _, v := range snap.Versions {
		if v == nil || validateStoreIdentifier(v.TenantID, "tenant_id") != nil || validateStoreIdentifier(v.ID, "tool_id") != nil ||
			(v.EnvironmentID != "" && validateStoreIdentifier(v.EnvironmentID, "environment_id") != nil) {
			return fmt.Errorf("%w: invalid tool version entry in snapshot", ErrStudioCorruptSnapshot)
		}
		vk := canonicalToolVersionKey(v)
		if vk == "" {
			return fmt.Errorf("%w: tool version entry missing version key", ErrStudioCorruptSnapshot)
		}
		key := toolVersionKey{tenantID: v.TenantID, toolID: v.ID, version: vk}
		if seenVersions[key] {
			return fmt.Errorf("%w: duplicate tool version (%s,%s,%s)", ErrStudioCorruptSnapshot, v.TenantID, v.ID, vk)
		}
		seenVersions[key] = true
		nextMem.versions[key] = v.Clone()
	}
	s.mem = nextMem
	return nil
}

func (s *FileToolStore) cloneMemLocked() *InMemoryToolStore {
	cp := NewInMemoryToolStore()
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	for k, t := range s.mem.tools {
		cp.tools[k] = t.Clone()
	}
	for k, v := range s.mem.versions {
		cp.versions[k] = v.Clone()
	}
	return cp
}

func (s *FileToolStore) persistCandidateLocked(candidate *InMemoryToolStore) error {
	candidate.mu.RLock()
	tools := make([]*ToolDefinition, 0, len(candidate.tools))
	for _, t := range candidate.tools {
		tools = append(tools, t.Clone())
	}
	versions := make([]*ToolDefinition, 0, len(candidate.versions))
	for _, v := range candidate.versions {
		versions = append(versions, v.Clone())
	}
	candidate.mu.RUnlock()

	sort.Slice(tools, func(i, j int) bool {
		if tools[i].TenantID != tools[j].TenantID {
			return tools[i].TenantID < tools[j].TenantID
		}
		return tools[i].ID < tools[j].ID
	})
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].TenantID != versions[j].TenantID {
			return versions[i].TenantID < versions[j].TenantID
		}
		if versions[i].ID != versions[j].ID {
			return versions[i].ID < versions[j].ID
		}
		return canonicalToolVersionKey(versions[i]) < canonicalToolVersionKey(versions[j])
	})
	payload, err := json.MarshalIndent(toolFileSnapshot{
		SchemaVersion: 1,
		Tools:         tools,
		Versions:      versions,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.Get(ctx, tenantID, toolID)
}

func (s *FileToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.List(ctx, tenantID)
}

func (s *FileToolStore) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.GetByVersion(ctx, tenantID, toolID, version)
}

func (s *FileToolStore) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	s.mu.Lock()
	mem := s.mem
	s.mu.Unlock()
	return mem.ListVersions(ctx, tenantID, toolID)
}

func (s *FileToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.Create(ctx, tool); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	out, err := cand.UpdateDraft(ctx, tenantID, toolID, mutate)
	if err != nil {
		return nil, err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return nil, err
	}
	s.mem = cand
	return out, nil
}

func (s *FileToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.UpdateRuntimeAvailability(ctx, tenantID, toolID, status); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.Put(ctx, tool); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.Delete(ctx, tenantID, toolID); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileToolStore) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneMemLocked()
	if err := cand.RegisterVersion(ctx, tool); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

// -------------------------------------------------------------------------
// UnifiedStudioStore — Eliminates ToolDefinition <-> Library Catalog Divergence
// -------------------------------------------------------------------------

// ToolToCatalogAsset deterministically projects a canonical ToolDefinition into a Studio Library Asset
// without inventing ownership, altering immutability, or claiming executability (CAP-STD-001/002/003).
func ToolToCatalogAsset(tool *ToolDefinition) *Asset {
	if tool == nil {
		return nil
	}
	cp := tool.Clone()
	owner := cp.Owner
	owner.Normalize()

	lifecycle := LifecycleStateDraft
	funcState := FunctionalStateDraft
	switch cp.FunctionalState {
	case ToolStateReviewReady:
		lifecycle = LifecycleStateReview
		funcState = FunctionalStateReady
	case ToolStateAvailableReference:
		lifecycle = LifecycleStateApproved
		funcState = FunctionalStateReady
	case ToolStateDeprecated:
		lifecycle = LifecycleStateDeprecated
		funcState = FunctionalStateDeprecated
	case ToolStateDisabled:
		lifecycle = LifecycleStateArchived
		funcState = FunctionalStateStale
	case ToolStateSuperseded:
		lifecycle = LifecycleStateSuperseded
		funcState = FunctionalStateSuperseded
	}

	execClass := fmt.Sprintf("class-%d", cp.ActionClass)
	isAI := cp.ExecutionNature == ExecutionNatureAICapable
	hasNonAI := !isAI

	asset := &Asset{
		ID:                 cp.ID,
		TenantID:           cp.TenantID,
		EnvironmentID:      cp.EnvironmentID,
		Type:               AssetKindTool,
		Name:               cp.Name,
		DisplayName:        cp.Name,
		Description:        cp.Purpose,
		Tags:               append([]string{"tool", string(cp.ExecutionNature)}, cp.SupportedOperations...),
		Owner:              owner,
		Version:            cp.Version,
		LifecycleState:     lifecycle,
		FunctionalState:    funcState,
		DeliveryMode:       DeliveryModePlanned,
		ExecutionClass:     execClass,
		RiskClassification: cp.RiskClassification,
		IsAIPowered:        isAI,
		HasNonAIFallback:   hasNonAI,
		Parameters:         cloneParameters(cp.Parameters),
		Dependencies:       append([]Dependency(nil), cp.Dependencies...),
		Consumers:          append([]Consumer(nil), cp.Consumers...),
		Provenance:         cp.Provenance,
		AuditTrail:         append([]AuditRecord(nil), cp.AuditTrail...),
		CreatedAt:          cp.CreatedAt,
		UpdatedAt:          cp.UpdatedAt,
	}
	if strings.TrimSpace(asset.DisplayName) == "" {
		asset.DisplayName = asset.ID
	}
	return asset
}

// UnifiedStudioStore synchronizes ToolDefinition writes directly into Studio Library Catalog storage
// so Tools authored in CAP-STD-003 immediately appear in CAP-STD-001 Browse/Search/Filter/Inspect/Open.
type UnifiedStudioStore struct {
	mu      sync.Mutex
	catalog AtomicAssetStore
	catVer  VersionedAssetStore
	tools   VersionedToolStore
}

// NewInMemoryUnifiedStudioStore creates a synchronized in-memory UnifiedStudioStore.
func NewInMemoryUnifiedStudioStore() *UnifiedStudioStore {
	cat := NewInMemoryStore()
	return &UnifiedStudioStore{
		catalog: cat,
		catVer:  cat,
		tools:   NewInMemoryToolStore(),
	}
}

// NewFileUnifiedStudioStore creates a durable file-backed UnifiedStudioStore.
func NewFileUnifiedStudioStore(catalogPath, toolPath string) (*UnifiedStudioStore, error) {
	cat, err := NewFileCatalogStore(catalogPath)
	if err != nil {
		return nil, err
	}
	ts, err := NewFileToolStore(toolPath)
	if err != nil {
		return nil, err
	}
	u := &UnifiedStudioStore{
		catalog: cat,
		catVer:  cat,
		tools:   ts,
	}
	return u, nil
}

// CatalogStore returns the unified Studio Library AtomicAssetStore/VersionedAssetStore view.
func (u *UnifiedStudioStore) CatalogStore() AtomicAssetStore {
	return u.catalog
}

// ToolStore returns the unified VersionedToolStore view that mirrors every Tool write to the Catalog.
func (u *UnifiedStudioStore) ToolStore() VersionedToolStore {
	return &unifiedToolStoreView{parent: u}
}

func (u *UnifiedStudioStore) mirrorToolLocked(ctx context.Context, tool *ToolDefinition, isNewVersion bool) error {
	if tool == nil {
		return nil
	}
	projected := ToolToCatalogAsset(tool)
	if isNewVersion && u.catVer != nil {
		if _, err := u.catVer.RegisterVersion(ctx, projected); err != nil {
			// If version already exists in catalog, fall through to sync latest projection if mutable.
			if !errors.Is(err, ErrImmutableAssetMutation) {
				return err
			}
		}
		return nil
	}
	existing, _ := u.catalog.Get(ctx, projected.TenantID, projected.ID)
	if existing == nil {
		_, err := u.catalog.Create(ctx, projected)
		return err
	}
	if !isAssetImmutable(existing) {
		_, err := u.catalog.CompareAndSwap(ctx, existing.Revision, projected)
		return err
	}
	// Existing catalog asset is immutable; only update mutable projection state via governance-allowed update.
	_, err := u.catalog.Update(ctx, projected.TenantID, projected.ID, existing.Revision, true, func(cur *Asset) error {
		cur.LifecycleState = projected.LifecycleState
		cur.FunctionalState = projected.FunctionalState
		cur.Consumers = append([]Consumer(nil), projected.Consumers...)
		cur.AuditTrail = append([]AuditRecord(nil), projected.AuditTrail...)
		cur.UpdatedAt = projected.UpdatedAt
		return nil
	})
	return err
}

type unifiedToolStoreView struct {
	parent *UnifiedStudioStore
}

func (v *unifiedToolStoreView) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	return v.parent.tools.Get(ctx, tenantID, toolID)
}

func (v *unifiedToolStoreView) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	return v.parent.tools.List(ctx, tenantID)
}

func (v *unifiedToolStoreView) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	return v.parent.tools.GetByVersion(ctx, tenantID, toolID, version)
}

func (v *unifiedToolStoreView) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	return v.parent.tools.ListVersions(ctx, tenantID, toolID)
}

func (v *unifiedToolStoreView) Create(ctx context.Context, tool *ToolDefinition) error {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	if tool != nil {
		if existingCat, _ := v.parent.catalog.Get(ctx, tool.TenantID, tool.ID); existingCat != nil && existingCat.Type != AssetKindTool {
			return ErrAssetAlreadyExists
		}
	}
	if err := v.parent.tools.Create(ctx, tool); err != nil {
		return err
	}
	stored, _ := v.parent.tools.Get(ctx, tool.TenantID, tool.ID)
	if stored != nil {
		if err := v.parent.mirrorToolLocked(ctx, stored, false); err != nil {
			_ = v.parent.tools.Delete(ctx, tool.TenantID, tool.ID)
			return err
		}
	}
	return nil
}

func (v *unifiedToolStoreView) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	updated, err := v.parent.tools.UpdateDraft(ctx, tenantID, toolID, mutate)
	if err != nil {
		return nil, err
	}
	if err := v.parent.mirrorToolLocked(ctx, updated, false); err != nil {
		return nil, err
	}
	return updated, nil
}

func (v *unifiedToolStoreView) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	if err := v.parent.tools.UpdateRuntimeAvailability(ctx, tenantID, toolID, status); err != nil {
		return err
	}
	stored, _ := v.parent.tools.Get(ctx, tenantID, toolID)
	if stored != nil {
		return v.parent.mirrorToolLocked(ctx, stored, false)
	}
	return nil
}

func (v *unifiedToolStoreView) Put(ctx context.Context, tool *ToolDefinition) error {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	if err := v.parent.tools.Put(ctx, tool); err != nil {
		return err
	}
	stored, _ := v.parent.tools.Get(ctx, tool.TenantID, tool.ID)
	if stored != nil {
		return v.parent.mirrorToolLocked(ctx, stored, false)
	}
	return nil
}

func (v *unifiedToolStoreView) Delete(ctx context.Context, tenantID, toolID string) error {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	if err := v.parent.tools.Delete(ctx, tenantID, toolID); err != nil {
		return err
	}
	_ = v.parent.catalog.Delete(ctx, tenantID, toolID)
	return nil
}

func (v *unifiedToolStoreView) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	v.parent.mu.Lock()
	defer v.parent.mu.Unlock()
	if err := v.parent.tools.RegisterVersion(ctx, tool); err != nil {
		return err
	}
	stored, _ := v.parent.tools.GetByVersion(ctx, tool.TenantID, tool.ID, canonicalToolVersionKey(tool))
	if stored != nil {
		return v.parent.mirrorToolLocked(ctx, stored, true)
	}
	return nil
}

// -------------------------------------------------------------------------
// CAP-STD-001 LibraryCatalogFacade (ready/partial/stale/permission-filtered & owner navigation)
// -------------------------------------------------------------------------

// SharedSearchPort models the optional Shared Search integration consumed by CAP-STD-001.
// When nil or returning an error, Studio Library degrades cleanly to deterministic local filtering
// and reports CatalogStatePartial without failing closed on safe read-only discovery (CAP-STD-001 §25).
type SharedSearchPort interface {
	SearchAssetIDs(ctx context.Context, tenantID, query string) ([]string, error)
}

// LibraryCatalogQuery defines a CAP-STD-001 Library browse/search request with preserved UX filters.
type LibraryCatalogQuery struct {
	TenantRef     string            `json:"tenant_ref"`
	Query         string            `json:"query,omitempty"`
	KindFilter    AssetKind         `json:"kind_filter,omitempty"`
	ReturnOrigin  string            `json:"return_origin,omitempty"`
	SelectedID    string            `json:"selected_id,omitempty"`
	CorrelationID string            `json:"correlation_id,omitempty"`
	Filters       map[string]string `json:"filters,omitempty"`
}

// LibraryCatalogView is a CAP-STD-001 §14–§17 permission-aware catalog projection.
type LibraryCatalogView struct {
	State              FunctionalState   `json:"state"` // ready, partial, stale, permission-filtered
	Items              []AssetSummary    `json:"items"`
	TotalVisible       int               `json:"total_visible"`
	PermissionFiltered bool              `json:"permission_filtered"`
	SharedSearchUsed   bool              `json:"shared_search_used"`
	PartialReason      string            `json:"partial_reason,omitempty"`
	PreservedFilters   map[string]string `json:"preserved_filters,omitempty"`
	ReturnOrigin       string            `json:"return_origin,omitempty"`
	IsExecutable       bool              `json:"is_executable"` // Always false: Library visibility never implies executability
	CorrelationID      string            `json:"correlation_id"`
	AssessedAt         time.Time         `json:"assessed_at"`
}

// OwnerSurfaceNavigationLink carries validated navigation context from Studio Library to an asset's owning surface.
type OwnerSurfaceNavigationLink struct {
	AssetID          string            `json:"asset_id"`
	AssetKind        AssetKind         `json:"asset_kind"`
	AssetVersion     string            `json:"asset_version"`
	OwningSurface    string            `json:"owning_surface"`
	TenantID         string            `json:"tenant_id"`
	EnvironmentID    string            `json:"environment_id,omitempty"`
	ReturnOrigin     string            `json:"return_origin"`
	PreservedFilters map[string]string `json:"preserved_filters,omitempty"`
	IsExecutable     bool              `json:"is_executable"` // Always false
	CorrelationID    string            `json:"correlation_id"`
}

// LibraryCatalogFacade completes CAP-STD-001 catalog states, Shared Search degradation, and return-origin navigation.
type LibraryCatalogFacade struct {
	catalog      CatalogService
	sharedSearch SharedSearchPort
	now          func() time.Time
}

// NewLibraryCatalogFacade constructs a CAP-STD-001 facade around a CatalogService.
func NewLibraryCatalogFacade(catalog CatalogService, sharedSearch SharedSearchPort) *LibraryCatalogFacade {
	return &LibraryCatalogFacade{
		catalog:      catalog,
		sharedSearch: sharedSearch,
		now:          func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the clock for deterministic testing.
func (f *LibraryCatalogFacade) WithClock(fn func() time.Time) *LibraryCatalogFacade {
	if fn != nil {
		f.now = fn
	}
	return f
}

// DiscoverLibraryAssets performs Class 0 discovery with explicit ready/partial/stale/permission-filtered states.
func (f *LibraryCatalogFacade) DiscoverLibraryAssets(
	ctx context.Context,
	auth AuthContext,
	q LibraryCatalogQuery,
) (*LibraryCatalogView, *ErrorEnvelope) {
	corr := strings.TrimSpace(q.CorrelationID)
	if corr == "" {
		corr = GenerateCorrelationID()
	}
	if looksLikeRawSecret(corr) || hasControlRune(corr) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid correlation_id", GenerateCorrelationID(), 400, false)
	}
	if q.ReturnOrigin != "" {
		if err := validateCanonicalReturnOrigin(q.ReturnOrigin); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
		}
	}
	if q.KindFilter != "" && !IsValidAssetKind(q.KindFilter) {
		return nil, NewError(ErrorCodeInvalidAssetKind, "invalid asset kind filter", corr, 400, false)
	}
	for k, v := range q.Filters {
		if hasControlRune(k) || hasControlRune(v) || looksLikeRawSecret(k) || looksLikeRawSecret(v) {
			return nil, NewError(ErrorCodeInvalidInput, "filter contains forbidden control characters or secret material", corr, 400, false)
		}
	}
	if f == nil || f.catalog == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "Studio CatalogService is unavailable", corr, 503, true)
	}

	var matchedIDs map[string]bool
	sharedUsed := false
	partialReason := ""
	if strings.TrimSpace(q.Query) != "" && f.sharedSearch != nil {
		ids, err := f.sharedSearch.SearchAssetIDs(ctx, q.TenantRef, q.Query)
		if err != nil {
			partialReason = "Shared Search unavailable; fell back to deterministic local Studio Library filtering"
		} else {
			sharedUsed = true
			matchedIDs = make(map[string]bool, len(ids))
			for _, id := range ids {
				matchedIDs[strings.TrimSpace(id)] = true
			}
		}
	}

	resp, err := f.catalog.Browse(ctx, auth, BrowseRequest{
		TenantRef:     q.TenantRef,
		CorrelationID: corr,
		Limit:         100,
	})
	if err != nil {
		if env, ok := err.(*ErrorEnvelope); ok {
			return nil, env
		}
		return nil, NewError(ErrorCodeInternalError, err.Error(), corr, 500, false)
	}

	items := make([]AssetSummary, 0, len(resp.Items))
	hasStale := false
	qLower := strings.ToLower(strings.TrimSpace(q.Query))
	for _, item := range resp.Items {
		if q.KindFilter != "" && item.Type != q.KindFilter {
			continue
		}
		if matchedIDs != nil {
			if !matchedIDs[item.ID] {
				continue
			}
		} else if qLower != "" {
			if !strings.Contains(strings.ToLower(item.Name), qLower) &&
				!strings.Contains(strings.ToLower(item.DisplayName), qLower) &&
				!strings.Contains(strings.ToLower(item.ID), qLower) {
				continue
			}
		}
		if item.FunctionalState == FunctionalStateStale {
			hasStale = true
		}
		items = append(items, item)
	}

	permFiltered := false
	for _, k := range AllAssetKinds {
		if !auth.CanReadAssetKind(k) {
			permFiltered = true
			break
		}
	}

	state := FunctionalStateReady
	if partialReason != "" {
		state = FunctionalStatePartial
	} else if hasStale {
		state = FunctionalStateStale
	} else if permFiltered {
		state = FunctionalStatePermissionFiltered
	}

	preserved := make(map[string]string, len(q.Filters))
	for k, v := range q.Filters {
		if !hasControlRune(k) && !hasControlRune(v) && !looksLikeRawSecret(k) && !looksLikeRawSecret(v) {
			preserved[k] = v
		}
	}

	return &LibraryCatalogView{
		State:              state,
		Items:              items,
		TotalVisible:       len(items),
		PermissionFiltered: permFiltered,
		SharedSearchUsed:   sharedUsed,
		PartialReason:      partialReason,
		PreservedFilters:   preserved,
		ReturnOrigin:       strings.TrimSpace(q.ReturnOrigin),
		IsExecutable:       false,
		CorrelationID:      corr,
		AssessedAt:         f.now().UTC(),
	}, nil
}

// OpenOwningSurface resolves an authorized Studio Library asset into a validated owner-surface link
// preserving exact version, scope, filters, and return-origin (CAP-STD-001 §17).
func (f *LibraryCatalogFacade) OpenOwningSurface(
	ctx context.Context,
	auth AuthContext,
	tenantRef, assetID, returnOrigin string,
	filters map[string]string,
	correlationID string,
) (*OwnerSurfaceNavigationLink, *ErrorEnvelope) {
	corr := strings.TrimSpace(correlationID)
	if corr == "" {
		corr = GenerateCorrelationID()
	}
	if looksLikeRawSecret(corr) || hasControlRune(corr) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid correlation_id", GenerateCorrelationID(), 400, false)
	}
	if err := validateCanonicalReturnOrigin(returnOrigin); err != nil {
		return nil, NewError(ErrorCodeMissingReturnOrigin, err.Error(), corr, 400, false)
	}
	for k, v := range filters {
		if hasControlRune(k) || hasControlRune(v) || looksLikeRawSecret(k) || looksLikeRawSecret(v) {
			return nil, NewError(ErrorCodeInvalidInput, "filter contains forbidden control characters or secret material", corr, 400, false)
		}
	}
	if f == nil || f.catalog == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "Studio CatalogService is unavailable", corr, 503, true)
	}
	openResp, err := f.catalog.Open(ctx, auth, OpenRequest{
		TenantRef:     tenantRef,
		AssetID:       assetID,
		ReturnOrigin:  strings.TrimSpace(returnOrigin),
		CorrelationID: corr,
	})
	if err != nil {
		if env, ok := err.(*ErrorEnvelope); ok {
			return nil, env
		}
		return nil, NewError(ErrorCodeInternalError, err.Error(), corr, 500, false)
	}
	inspResp, inspErr := f.catalog.Inspect(ctx, auth, InspectRequest{
		TenantRef:     tenantRef,
		AssetID:       assetID,
		CorrelationID: corr,
	})
	if inspErr != nil {
		if env, ok := inspErr.(*ErrorEnvelope); ok {
			return nil, env
		}
		return nil, NewError(ErrorCodeInternalError, inspErr.Error(), corr, 500, false)
	}
	surface := openResp.SurfaceRoute
	if strings.TrimSpace(surface) == "" {
		surface = "/studio/library/" + string(inspResp.Asset.Type) + "/" + inspResp.Asset.ID
	}
	preserved := make(map[string]string, len(filters))
	for k, v := range filters {
		if !hasControlRune(k) && !hasControlRune(v) && !looksLikeRawSecret(k) && !looksLikeRawSecret(v) {
			preserved[k] = v
		}
	}
	return &OwnerSurfaceNavigationLink{
		AssetID:          inspResp.Asset.ID,
		AssetKind:        inspResp.Asset.Type,
		AssetVersion:     canonicalAssetVersionKey(inspResp.Asset),
		OwningSurface:    surface,
		TenantID:         inspResp.Asset.TenantID,
		EnvironmentID:    inspResp.Asset.EnvironmentID,
		ReturnOrigin:     strings.TrimSpace(returnOrigin),
		PreservedFilters: preserved,
		IsExecutable:     false,
		CorrelationID:    corr,
	}, nil
}

// validateCanonicalReturnOrigin ensures return-origin is an internal CMDR route path without
// external URL schemes, query/fragment injection, traversal, control runes, or embedded secrets.
func validateCanonicalReturnOrigin(origin string) error {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return fmt.Errorf("return_origin is required")
	}
	if origin != trimmed || len(trimmed) > 512 || hasControlRune(origin) || looksLikeRawSecret(origin) {
		return fmt.Errorf("return_origin contains forbidden characters or sensitive material")
	}
	if !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") ||
		strings.Contains(trimmed, "://") || strings.Contains(trimmed, "?") ||
		strings.Contains(trimmed, "#") || strings.Contains(trimmed, "..") || strings.Contains(trimmed, "\\") {
		return fmt.Errorf("return_origin must be a canonical internal route path")
	}
	return nil
}
