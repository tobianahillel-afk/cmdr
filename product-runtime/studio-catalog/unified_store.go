package studiocatalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxStudioSnapshotBytes = 16 << 20 // 16 MiB atomic snapshot cap

var (
	ErrStudioSnapshotTooLarge = errors.New("studio-snapshot-too-large")
	ErrStudioCorruptSnapshot  = errors.New("studio-corrupt-snapshot")
)

// -------------------------------------------------------------------------
// Durable Atomic FileCatalogStore (CAP-STD-001 / CAP-STD-002; STD-02 / R-07)
// -------------------------------------------------------------------------

type catalogFileSnapshot struct {
	SchemaVersion int      `json:"schema_version"`
	Assets        []*Asset `json:"assets"`
	Versions      []*Asset `json:"versions"`
}

// FileCatalogStore provides multi-instance durable atomic JSON file persistence for Studio Library Assets
// with cross-instance file locking (Option A: reload-before-read, reload-before-write), 0o600 permissions,
// 16 MiB bounded snapshots, parent-directory fsync, and full AtomicAssetStore + VersionedAssetStore support.
type FileCatalogStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemoryStore
	loaded           bool
	lastDigest       [32]byte
}

// NewFileCatalogStore opens or initializes a durable FileCatalogStore at path.
func NewFileCatalogStore(path string) (*FileCatalogStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	store := &FileCatalogStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryStore(),
	}
	unlock, err := acquireStudioFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	if err != nil {
		return err
	}
	if !exists {
		s.mem = NewInMemoryStore()
		s.loaded = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty catalog snapshot", ErrStudioCorruptSnapshot)
	}
	sum := sha256.Sum256(data)
	if s.loaded && sum == s.lastDigest {
		return nil
	}
	var snap catalogFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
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
		if !seenAssets[assetStoreKey{tenantID: v.TenantID, assetID: v.ID}] {
			return fmt.Errorf("%w: orphan asset version (%s,%s) without parent asset", ErrStudioCorruptSnapshot, v.TenantID, v.ID)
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
		vClone := v.Clone()
		// Reject latest-vs-versions disagreement in snapshot (P2-2).
		if existing, exists := nextMem.versions[key]; exists && !reflect.DeepEqual(existing, vClone) {
			return fmt.Errorf("%w: conflicting latest and version record for (%s,%s,%s)", ErrStudioCorruptSnapshot, v.TenantID, v.ID, vk)
		}
		nextMem.versions[key] = vClone
	}
	s.mem = nextMem
	s.lastDigest = sum
	s.loaded = true
	return nil
}

func cloneInMemoryCatalogStore(src *InMemoryStore) *InMemoryStore {
	cp := NewInMemoryStore()
	if src == nil {
		return cp
	}
	src.mu.RLock()
	defer src.mu.RUnlock()
	for k, a := range src.assets {
		cp.assets[k] = a.Clone()
	}
	for k, v := range src.versions {
		cp.versions[k] = v.Clone()
	}
	return cp
}

func (s *FileCatalogStore) cloneMemLocked() *InMemoryStore {
	return cloneInMemoryCatalogStore(s.mem)
}

func serializeCatalogCandidate(candidate *InMemoryStore) ([]byte, error) {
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
		return nil, err
	}
	return append(payload, '\n'), nil
}

func (s *FileCatalogStore) persistCandidateLocked(candidate *InMemoryStore) error {
	payload, err := serializeCatalogCandidate(candidate)
	if err != nil {
		return err
	}
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.lastDigest = sha256.Sum256(payload)
	s.loaded = true
	return nil
}

func (s *FileCatalogStore) withReadReload(ctx context.Context, fn func(mem *InMemoryStore) error) error {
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
	return fn(s.mem)
}

func (s *FileCatalogStore) withWriteReload(ctx context.Context, fn func(cand *InMemoryStore) error) error {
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
	if err := fn(cand); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileCatalogStore) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	var out *Asset
	err := s.withReadReload(ctx, func(mem *InMemoryStore) error {
		var e error
		out, e = mem.Get(ctx, tenantID, assetID)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	var out []*Asset
	err := s.withReadReload(ctx, func(mem *InMemoryStore) error {
		var e error
		out, e = mem.List(ctx, tenantID)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	var out []*Asset
	err := s.withReadReload(ctx, func(mem *InMemoryStore) error {
		var e error
		out, e = mem.GetAllAssetsAcrossTenants(ctx)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) GetByVersion(ctx context.Context, tenantID, assetID, versionRef string) (*Asset, error) {
	var out *Asset
	err := s.withReadReload(ctx, func(mem *InMemoryStore) error {
		var e error
		out, e = mem.GetByVersion(ctx, tenantID, assetID, versionRef)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) ListVersions(ctx context.Context, tenantID, assetID string) ([]*Asset, error) {
	var out []*Asset
	err := s.withReadReload(ctx, func(mem *InMemoryStore) error {
		var e error
		out, e = mem.ListVersions(ctx, tenantID, assetID)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) Put(ctx context.Context, asset *Asset) error {
	return s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		return cand.Put(ctx, asset)
	})
}

func (s *FileCatalogStore) Delete(ctx context.Context, tenantID, assetID string) error {
	return s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		return cand.Delete(ctx, tenantID, assetID)
	})
}

func (s *FileCatalogStore) Create(ctx context.Context, asset *Asset) (*Asset, error) {
	var out *Asset
	err := s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		var e error
		out, e = cand.Create(ctx, asset)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) Update(ctx context.Context, tenantID, assetID string, expectedRevision uint64, allowImmutableGovernance bool, mutate func(*Asset) error) (*Asset, error) {
	var out *Asset
	err := s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		var e error
		out, e = cand.Update(ctx, tenantID, assetID, expectedRevision, allowImmutableGovernance, mutate)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, asset *Asset) (*Asset, error) {
	var out *Asset
	err := s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		var e error
		out, e = cand.CompareAndSwap(ctx, expectedRevision, asset)
		return e
	})
	return out, err
}

func (s *FileCatalogStore) RecordSupersessionAtomic(ctx context.Context, tenantID, olderID, newerID string, validateAndMutate func(older, newer *Asset, allTenantAssets []*Asset) error) (*Asset, *Asset, error) {
	var o, n *Asset
	err := s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		var e error
		o, n, e = cand.RecordSupersessionAtomic(ctx, tenantID, olderID, newerID, validateAndMutate)
		return e
	})
	return o, n, err
}

func (s *FileCatalogStore) RegisterVersion(ctx context.Context, asset *Asset) (*Asset, error) {
	var out *Asset
	err := s.withWriteReload(ctx, func(cand *InMemoryStore) error {
		var e error
		out, e = cand.RegisterVersion(ctx, asset)
		return e
	})
	return out, err
}

// -------------------------------------------------------------------------
// Durable Atomic FileToolStore (CAP-STD-003; STD-02 / R-07)
// -------------------------------------------------------------------------

func validateToolStoreRecord(t *ToolDefinition) error {
	if t == nil {
		return errors.New("nil tool definition")
	}
	if err := validateStoreIdentifier(t.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(t.ID, "tool_id"); err != nil {
		return err
	}
	if t.EnvironmentID != "" {
		if err := validateStoreIdentifier(t.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	if t.FunctionalState != "" {
		switch t.FunctionalState {
		case ToolStateDraft, ToolStateReviewReady, ToolStateAvailableReference,
			ToolStateDeprecated, ToolStateDisabled, ToolStateSuperseded, ToolStateRetiredReference:
		default:
			return fmt.Errorf("invalid tool functional_state %q", t.FunctionalState)
		}
	}
	return nil
}

type toolFileSnapshot struct {
	SchemaVersion int               `json:"schema_version"`
	Tools         []*ToolDefinition `json:"tools"`
	Versions      []*ToolDefinition `json:"versions"`
}

// FileToolStore provides multi-instance durable atomic JSON file persistence for ToolDefinitions
// with cross-instance file locking (Option A: reload-before-read, reload-before-write), 0o600 permissions,
// 16 MiB bounded snapshots, parent-directory fsync, and full VersionedToolStore support.
type FileToolStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	mem              *InMemoryToolStore
	loaded           bool
	lastDigest       [32]byte
}

// NewFileToolStore opens or initializes a durable FileToolStore at path.
func NewFileToolStore(path string) (*FileToolStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	store := &FileToolStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryToolStore(),
	}
	unlock, err := acquireStudioFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	if err != nil {
		return err
	}
	if !exists {
		s.mem = NewInMemoryToolStore()
		s.loaded = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty tool snapshot", ErrStudioCorruptSnapshot)
	}
	sum := sha256.Sum256(data)
	if s.loaded && sum == s.lastDigest {
		return nil
	}
	var snap toolFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextMem := NewInMemoryToolStore()
	seenTools := make(map[toolStoreKey]bool, len(snap.Tools))
	for _, t := range snap.Tools {
		if err := validateToolStoreRecord(t); err != nil {
			return fmt.Errorf("%w: invalid tool entry in snapshot: %v", ErrStudioCorruptSnapshot, err)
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
		if err := validateToolStoreRecord(v); err != nil {
			return fmt.Errorf("%w: invalid tool version entry in snapshot: %v", ErrStudioCorruptSnapshot, err)
		}
		if !seenTools[toolStoreKey{tenantID: v.TenantID, toolID: v.ID}] {
			return fmt.Errorf("%w: orphan tool version (%s,%s) without parent tool", ErrStudioCorruptSnapshot, v.TenantID, v.ID)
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
		vClone := v.Clone()
		// Reject latest-vs-versions disagreement in snapshot (P2-2).
		if existing, exists := nextMem.versions[key]; exists && !reflect.DeepEqual(existing, vClone) {
			return fmt.Errorf("%w: conflicting latest and version tool record for (%s,%s,%s)", ErrStudioCorruptSnapshot, v.TenantID, v.ID, vk)
		}
		nextMem.versions[key] = vClone
	}
	s.mem = nextMem
	s.lastDigest = sum
	s.loaded = true
	return nil
}

func cloneInMemoryToolStore(src *InMemoryToolStore) *InMemoryToolStore {
	cp := NewInMemoryToolStore()
	if src == nil {
		return cp
	}
	src.mu.RLock()
	defer src.mu.RUnlock()
	for k, t := range src.tools {
		cp.tools[k] = t.Clone()
	}
	for k, v := range src.versions {
		cp.versions[k] = v.Clone()
	}
	return cp
}

func (s *FileToolStore) cloneMemLocked() *InMemoryToolStore {
	return cloneInMemoryToolStore(s.mem)
}

func serializeToolCandidate(candidate *InMemoryToolStore) ([]byte, error) {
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
		return nil, err
	}
	return append(payload, '\n'), nil
}

func (s *FileToolStore) persistCandidateLocked(candidate *InMemoryToolStore) error {
	payload, err := serializeToolCandidate(candidate)
	if err != nil {
		return err
	}
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.lastDigest = sha256.Sum256(payload)
	s.loaded = true
	return nil
}

func (s *FileToolStore) withReadReload(ctx context.Context, fn func(mem *InMemoryToolStore) error) error {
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
	return fn(s.mem)
}

func (s *FileToolStore) withWriteReload(ctx context.Context, fn func(cand *InMemoryToolStore) error) error {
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
	if err := fn(cand); err != nil {
		return err
	}
	if err := s.persistCandidateLocked(cand); err != nil {
		return err
	}
	s.mem = cand
	return nil
}

func (s *FileToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := s.withReadReload(ctx, func(mem *InMemoryToolStore) error {
		var e error
		out, e = mem.Get(ctx, tenantID, toolID)
		return e
	})
	return out, err
}

func (s *FileToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	var out []*ToolDefinition
	err := s.withReadReload(ctx, func(mem *InMemoryToolStore) error {
		var e error
		out, e = mem.List(ctx, tenantID)
		return e
	})
	return out, err
}

func (s *FileToolStore) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := s.withReadReload(ctx, func(mem *InMemoryToolStore) error {
		var e error
		out, e = mem.GetByVersion(ctx, tenantID, toolID, version)
		return e
	})
	return out, err
}

func (s *FileToolStore) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	var out []*ToolDefinition
	err := s.withReadReload(ctx, func(mem *InMemoryToolStore) error {
		var e error
		out, e = mem.ListVersions(ctx, tenantID, toolID)
		return e
	})
	return out, err
}

func (s *FileToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.Create(ctx, tool)
	})
}

func (s *FileToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		var e error
		out, e = cand.UpdateDraft(ctx, tenantID, toolID, func(td *ToolDefinition) error {
			if err := mutate(td); err != nil {
				return err
			}
			if err := validateToolStoreRecord(td); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
			}
			return nil
		})
		return e
	})
	return out, err
}

func (s *FileToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.UpdateRuntimeAvailability(ctx, tenantID, toolID, status)
	})
}

func (s *FileToolStore) UpdateVersionRuntimeAvailability(ctx context.Context, tenantID, toolID, version string, status RuntimeAvailabilityStatus) error {
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.UpdateVersionRuntimeAvailability(ctx, tenantID, toolID, version, status)
	})
}

func (s *FileToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.Put(ctx, tool)
	})
}

func (s *FileToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.Delete(ctx, tenantID, toolID)
	})
}

func (s *FileToolStore) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		return cand.RegisterVersion(ctx, tool)
	})
}

func (s *FileToolStore) UpdateVersionLifecycle(ctx context.Context, tenantID, toolID, version string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		var e error
		out, e = cand.UpdateVersionLifecycle(ctx, tenantID, toolID, version, mutate)
		return e
	})
	return out, err
}

func (s *FileToolStore) RecordVersionSupersessionAtomic(
	ctx context.Context,
	tenantID, toolID, olderVersion, newerVersion string,
	mutate func(older, newer *ToolDefinition, allVersions []*ToolDefinition) error,
) (*ToolDefinition, *ToolDefinition, error) {
	var outOld, outNew *ToolDefinition
	err := s.withWriteReload(ctx, func(cand *InMemoryToolStore) error {
		var e error
		outOld, outNew, e = cand.RecordVersionSupersessionAtomic(ctx, tenantID, toolID, olderVersion, newerVersion, mutate)
		return e
	})
	return outOld, outNew, err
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
	case ToolStateRetiredReference:
		lifecycle = LifecycleStateRetired
		funcState = FunctionalStateStale
	}

	execClass := fmt.Sprintf("class-%d", cp.ActionClass)
	isAI := cp.ExecutionNature == ExecutionNatureAICapable
	hasNonAI := !isAI

	displayName := strings.TrimSpace(cp.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(cp.Name)
	}
	if displayName == "" {
		displayName = cp.ID
	}
	description := strings.TrimSpace(cp.Description)
	if description == "" {
		description = cp.Purpose
	}

	return &Asset{
		ID:                 cp.ID,
		TenantID:           cp.TenantID,
		EnvironmentID:      cp.EnvironmentID,
		Type:               AssetKindTool,
		Name:               cp.Name,
		DisplayName:        displayName,
		Description:        description,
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
		Supersession:       cp.Supersession,
		Provenance:         cp.Provenance,
		AuditTrail:         append([]AuditRecord(nil), cp.AuditTrail...),
		CreatedAt:          cp.CreatedAt,
		UpdatedAt:          cp.UpdatedAt,
	}
}

type unifiedStudioWAL struct {
	SchemaVersion int             `json:"schema_version"`
	TxnID         string          `json:"txn_id"`
	CatalogPath   string          `json:"catalog_path"`
	ToolPath      string          `json:"tool_path"`
	CatalogSHA256 string          `json:"catalog_sha256"`
	ToolSHA256    string          `json:"tool_sha256"`
	CatalogJSON   json.RawMessage `json:"catalog_json"`
	ToolJSON      json.RawMessage `json:"tool_json"`
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// UnifiedStudioStore provides a single transactional truth across ToolDefinition storage
// (canonical ToolDefinition owner) and Studio Library Catalog storage (derived Tool mirror +
// Library governance metadata) using a SHA-256 checksummed commit WAL and deterministic
// crash recovery on reopen/reload (STD-03 / R-02).
type UnifiedStudioStore struct {
	mu                  sync.Mutex
	catalog             AtomicAssetStore
	catVer              VersionedAssetStore
	tools               VersionedToolStore
	fileCatalog         *FileCatalogStore
	fileTools           *FileToolStore
	walSeq              uint64
	afterToolCommitHook func() error // test-only crash injection hook between tool and catalog commits
}

// NewInMemoryUnifiedStudioStore creates a synchronized transactional in-memory UnifiedStudioStore.
func NewInMemoryUnifiedStudioStore() *UnifiedStudioStore {
	cat := NewInMemoryStore()
	return &UnifiedStudioStore{
		catalog: cat,
		catVer:  cat,
		tools:   NewInMemoryToolStore(),
	}
}

// NewFileUnifiedStudioStore creates or opens a durable file-backed transactional UnifiedStudioStore,
// automatically replaying any uncommitted SHA-256 WAL journal before returning (STD-03).
func NewFileUnifiedStudioStore(catalogPath, toolPath string) (*UnifiedStudioStore, error) {
	if strings.TrimSpace(catalogPath) == "" || strings.TrimSpace(toolPath) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleanCat := filepath.Clean(catalogPath)
	cleanTool := filepath.Clean(toolPath)
	if cleanCat == cleanTool {
		return nil, fmt.Errorf("%w: catalog and tool snapshot paths must be distinct", ErrInvalidIdentifier)
	}
	cat := &FileCatalogStore{
		path:             cleanCat,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryStore(),
	}
	ts := &FileToolStore{
		path:             cleanTool,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		mem:              NewInMemoryToolStore(),
	}
	u := &UnifiedStudioStore{
		catalog:     cat,
		catVer:      cat,
		tools:       ts,
		fileCatalog: cat,
		fileTools:   ts,
	}
	unlock, err := acquireStudioFileLocks(context.Background(), cleanCat, cleanTool)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := u.recoverWALLocked(); err != nil {
		return nil, err
	}
	if err := cat.loadLocked(); err != nil {
		return nil, err
	}
	if err := ts.loadLocked(); err != nil {
		return nil, err
	}
	return u, nil
}

func (u *UnifiedStudioStore) isFileBacked() bool {
	return u.fileCatalog != nil && u.fileTools != nil
}

func (u *UnifiedStudioStore) walPath() string {
	if !u.isFileBacked() {
		return ""
	}
	return u.fileCatalog.path + ".unified.txn.wal"
}

func (u *UnifiedStudioStore) walMaxBytes() int {
	return u.fileCatalog.snapshotLimit() + u.fileTools.snapshotLimit() + (1 << 20)
}

// recoverWALLocked replays a valid SHA-256 committed WAL journal if a previous crash occurred
// between writing toolPath and catalogPath, restoring cross-file consistency deterministically (STD-03).
func (u *UnifiedStudioStore) recoverWALLocked() error {
	if !u.isFileBacked() {
		return nil
	}
	wp := u.walPath()
	data, exists, err := readBoundedStudioSnapshot(wp, u.walMaxBytes())
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty unified transaction WAL", ErrStudioCorruptSnapshot)
	}
	var wal unifiedStudioWAL
	if err := unmarshalStrictStudioJSON(data, &wal); err != nil {
		return fmt.Errorf("%w: corrupt unified transaction WAL: %v", ErrStudioCorruptSnapshot, err)
	}
	if wal.SchemaVersion != 1 || wal.TxnID == "" {
		return fmt.Errorf("%w: invalid unified transaction WAL header", ErrStudioCorruptSnapshot)
	}
	if filepath.Clean(wal.CatalogPath) != u.fileCatalog.path || filepath.Clean(wal.ToolPath) != u.fileTools.path {
		return fmt.Errorf("%w: unified transaction WAL target path mismatch", ErrStudioCorruptSnapshot)
	}
	var catCompactBuf, toolCompactBuf bytes.Buffer
	if err := json.Compact(&catCompactBuf, wal.CatalogJSON); err != nil {
		return fmt.Errorf("%w: invalid catalog payload in unified transaction WAL", ErrStudioCorruptSnapshot)
	}
	if err := json.Compact(&toolCompactBuf, wal.ToolJSON); err != nil {
		return fmt.Errorf("%w: invalid tool payload in unified transaction WAL", ErrStudioCorruptSnapshot)
	}
	catCompact := catCompactBuf.Bytes()
	toolCompact := toolCompactBuf.Bytes()
	if sha256Hex(catCompact) != wal.CatalogSHA256 || sha256Hex(toolCompact) != wal.ToolSHA256 {
		return fmt.Errorf("%w: unified transaction WAL digest mismatch", ErrStudioCorruptSnapshot)
	}
	toolBytes := append(append([]byte(nil), toolCompact...), '\n')
	catBytes := append(append([]byte(nil), catCompact...), '\n')
	if err := writeStudioSnapshotAtomic(u.fileTools.path, toolBytes, u.fileTools.snapshotLimit()); err != nil {
		return err
	}
	if err := writeStudioSnapshotAtomic(u.fileCatalog.path, catBytes, u.fileCatalog.snapshotLimit()); err != nil {
		return err
	}
	if err := os.Remove(wp); err != nil && !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- wp is derived strictly from constructor-validated local WAL path u.fileCatalog.path
		return err
	}
	return syncStudioDirectory(filepath.Dir(wp))
}

func (u *UnifiedStudioStore) withDualRead(ctx context.Context, fn func(tools *InMemoryToolStore, cat *InMemoryStore) error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.isFileBacked() {
		return fn(u.tools.(*InMemoryToolStore), u.catalog.(*InMemoryStore))
	}
	unlock, err := acquireStudioFileLocks(ctx, u.fileCatalog.path, u.fileTools.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := u.recoverWALLocked(); err != nil {
		return err
	}
	if err := u.fileTools.loadLocked(); err != nil {
		return err
	}
	if err := u.fileCatalog.loadLocked(); err != nil {
		return err
	}
	return fn(u.fileTools.mem, u.fileCatalog.mem)
}

func (u *UnifiedStudioStore) withUnifiedTxn(ctx context.Context, mutate func(candTools *InMemoryToolStore, candCat *InMemoryStore) error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.isFileBacked() {
		memTools := u.tools.(*InMemoryToolStore)
		memCat := u.catalog.(*InMemoryStore)
		candTools := cloneInMemoryToolStore(memTools)
		candCat := cloneInMemoryCatalogStore(memCat)
		if err := mutate(candTools, candCat); err != nil {
			return err
		}
		memTools.mu.Lock()
		memTools.tools = candTools.tools
		memTools.versions = candTools.versions
		memTools.mu.Unlock()
		memCat.mu.Lock()
		memCat.assets = candCat.assets
		memCat.versions = candCat.versions
		memCat.mu.Unlock()
		return nil
	}
	unlock, err := acquireStudioFileLocks(ctx, u.fileCatalog.path, u.fileTools.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := u.recoverWALLocked(); err != nil {
		return err
	}
	if err := u.fileTools.loadLocked(); err != nil {
		return err
	}
	if err := u.fileCatalog.loadLocked(); err != nil {
		return err
	}
	candTools := u.fileTools.cloneMemLocked()
	candCat := u.fileCatalog.cloneMemLocked()
	if err := mutate(candTools, candCat); err != nil {
		return err
	}
	toolPayload, err := serializeToolCandidate(candTools)
	if err != nil {
		return err
	}
	if len(toolPayload) > u.fileTools.snapshotLimit() {
		return fmt.Errorf("%w: tool snapshot size %d exceeds limit %d", ErrStudioSnapshotTooLarge, len(toolPayload), u.fileTools.snapshotLimit())
	}
	catPayload, err := serializeCatalogCandidate(candCat)
	if err != nil {
		return err
	}
	if len(catPayload) > u.fileCatalog.snapshotLimit() {
		return fmt.Errorf("%w: catalog snapshot size %d exceeds limit %d", ErrStudioSnapshotTooLarge, len(catPayload), u.fileCatalog.snapshotLimit())
	}
	var catCompactBuf, toolCompactBuf bytes.Buffer
	if err := json.Compact(&catCompactBuf, catPayload); err != nil {
		return err
	}
	if err := json.Compact(&toolCompactBuf, toolPayload); err != nil {
		return err
	}
	catCompact := catCompactBuf.Bytes()
	toolCompact := toolCompactBuf.Bytes()
	catPayloadCanonical := append(append([]byte(nil), catCompact...), '\n')
	toolPayloadCanonical := append(append([]byte(nil), toolCompact...), '\n')
	wal := unifiedStudioWAL{
		SchemaVersion: 1,
		TxnID:         generateStudioUniqueID("wal-studio", &u.walSeq),
		CatalogPath:   u.fileCatalog.path,
		ToolPath:      u.fileTools.path,
		CatalogSHA256: sha256Hex(catCompact),
		ToolSHA256:    sha256Hex(toolCompact),
		CatalogJSON:   json.RawMessage(catCompact),
		ToolJSON:      json.RawMessage(toolCompact),
	}
	walBytes, err := json.Marshal(wal)
	if err != nil {
		return err
	}
	walBytes = append(walBytes, '\n')
	wp := u.walPath()
	// Step 1: Write & fsync WAL atomically before touching either target file.
	if err := writeStudioSnapshotAtomic(wp, walBytes, u.walMaxBytes()); err != nil {
		return err
	}
	// Step 2: Commit tool snapshot atomically. If Step 2 fails BEFORE os.Rename mutates toolPath,
	// remove the WAL cleanly so subsequent reads cannot silently commit an aborted transaction (Lot 3 P2-3).
	toolRenamed, err := writeStudioSnapshotAtomicWithPhase(u.fileTools.path, toolPayloadCanonical, u.fileTools.snapshotLimit())
	if err != nil {
		if !toolRenamed {
			_ = os.Remove(wp) // #nosec G703 -- wp is derived strictly from constructor-validated local WAL path u.fileCatalog.path
			_ = syncStudioDirectory(filepath.Dir(wp))
		}
		return err
	}
	// Optional deterministic crash injection hook between toolPath and catalogPath commits.
	if u.afterToolCommitHook != nil {
		if err := u.afterToolCommitHook(); err != nil {
			return err
		}
	}
	// Step 3: Commit catalog snapshot atomically.
	if err := writeStudioSnapshotAtomic(u.fileCatalog.path, catPayloadCanonical, u.fileCatalog.snapshotLimit()); err != nil {
		return err
	}
	// Step 4: Remove WAL and fsync parent directory once both files are durably committed.
	if err := os.Remove(wp); err != nil && !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- wp is derived strictly from constructor-validated local WAL path u.fileCatalog.path
		return err
	}
	if err := syncStudioDirectory(filepath.Dir(wp)); err != nil {
		return err
	}
	u.fileTools.mem = candTools
	u.fileTools.lastDigest = sha256.Sum256(toolPayloadCanonical)
	u.fileTools.loaded = true
	u.fileCatalog.mem = candCat
	u.fileCatalog.lastDigest = sha256.Sum256(catPayloadCanonical)
	u.fileCatalog.loaded = true
	return nil
}

// CatalogStore returns a synchronized AtomicAssetStore/VersionedAssetStore view that enforces
// canonical ToolDefinition ownership (STD-03): direct mutations of Tool-owned fields are refused.
func (u *UnifiedStudioStore) CatalogStore() AtomicAssetStore {
	return &unifiedCatalogStoreView{parent: u}
}

// ToolStore returns the unified transactional VersionedToolStore view that atomically mirrors
// every Tool mutation into Studio Library Catalog storage via WAL (STD-03 / R-02).
func (u *UnifiedStudioStore) ToolStore() VersionedToolStore {
	return &unifiedToolStoreView{parent: u}
}

func mergeAuditTrailPreservingExisting(existing, incoming []AuditRecord) []AuditRecord {
	merged := append([]AuditRecord(nil), existing...)
	for _, rec := range incoming {
		dup := false
		for _, ex := range merged {
			if reflect.DeepEqual(ex, rec) {
				dup = true
				break
			}
		}
		if !dup {
			merged = append(merged, rec)
		}
	}
	return merged
}

func checkNonToolCollision(ctx context.Context, cat *InMemoryStore, tool *ToolDefinition) error {
	if tool == nil {
		return nil
	}
	if existingCat, _ := cat.Get(ctx, tool.TenantID, tool.ID); existingCat != nil && existingCat.Type != AssetKindTool {
		return ErrAssetAlreadyExists
	}
	return nil
}

func mirrorToolIntoCatalog(ctx context.Context, cat *InMemoryStore, tool *ToolDefinition, isNewVersion bool) error {
	if tool == nil {
		return nil
	}
	projected := ToolToCatalogAsset(tool)
	if isNewVersion {
		if existing, getErr := cat.Get(ctx, projected.TenantID, projected.ID); getErr == nil && existing != nil {
			if existing.Type != AssetKindTool {
				return ErrAssetAlreadyExists
			}
			projected.AuditTrail = mergeAuditTrailPreservingExisting(existing.AuditTrail, projected.AuditTrail)
		}
		if _, err := cat.RegisterVersion(ctx, projected); err != nil {
			return err
		}
		return nil
	}
	existing, err := cat.Get(ctx, projected.TenantID, projected.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		_, err := cat.Create(ctx, projected)
		return err
	}
	if existing.Type != AssetKindTool {
		return ErrAssetAlreadyExists
	}
	if !isAssetImmutable(existing) {
		projected.AuditTrail = mergeAuditTrailPreservingExisting(existing.AuditTrail, projected.AuditTrail)
		_, err := cat.CompareAndSwap(ctx, existing.Revision, projected)
		return err
	}
	// Existing catalog asset is immutable: preserve CAP-STD-002 Supersession/Superseded state, Owner, and append-only AuditTrail (P1-5).
	_, err = cat.Update(ctx, projected.TenantID, projected.ID, existing.Revision, true, func(cur *Asset) error {
		if cur.LifecycleState != LifecycleStateSuperseded && !cur.Supersession.IsSuperseded {
			cur.LifecycleState = projected.LifecycleState
			cur.FunctionalState = projected.FunctionalState
		}
		if projected.Supersession.IsSuperseded && !cur.Supersession.IsSuperseded {
			cur.Supersession.IsSuperseded = true
			cur.Supersession.SupersededBy = projected.Supersession.SupersededBy
			cur.LifecycleState = LifecycleStateSuperseded
			cur.FunctionalState = FunctionalStateSuperseded
		}
		if projected.Supersession.Supersedes != "" && cur.Supersession.Supersedes == "" {
			cur.Supersession.Supersedes = projected.Supersession.Supersedes
		}
		if len(projected.Consumers) > 0 {
			cur.Consumers = append([]Consumer(nil), projected.Consumers...)
		}
		cur.AuditTrail = mergeAuditTrailPreservingExisting(cur.AuditTrail, projected.AuditTrail)
		cur.UpdatedAt = projected.UpdatedAt
		return nil
	})
	return err
}

// toolOwnedFieldsEqual verifies that Library governance metadata updates on a mirrored AssetKindTool
// NEVER mutate fields canonically owned by ToolDefinition (STD-03).
func toolOwnedFieldsEqual(before, after *Asset) bool {
	if before == nil || after == nil {
		return false
	}
	return before.ID == after.ID &&
		before.TenantID == after.TenantID &&
		before.EnvironmentID == after.EnvironmentID &&
		before.Type == after.Type &&
		before.Name == after.Name &&
		before.DisplayName == after.DisplayName &&
		before.Description == after.Description &&
		before.ExecutionClass == after.ExecutionClass &&
		before.RiskClassification == after.RiskClassification &&
		before.IsAIPowered == after.IsAIPowered &&
		before.HasNonAIFallback == after.HasNonAIFallback &&
		reflect.DeepEqual(before.Version, after.Version) &&
		reflect.DeepEqual(before.Parameters, after.Parameters) &&
		reflect.DeepEqual(before.Dependencies, after.Dependencies)
}

// unifiedCatalogStoreView serializes CatalogStore access across UnifiedStudioStore locks,
// ensures WAL recovery before reads/writes, and blocks direct ToolDefinition bypass mutations (STD-03).
type unifiedCatalogStoreView struct {
	parent *UnifiedStudioStore
}

func (v *unifiedCatalogStoreView) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	var out *Asset
	err := v.parent.withDualRead(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		out, e = cat.Get(ctx, tenantID, assetID)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	var out []*Asset
	err := v.parent.withDualRead(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		out, e = cat.List(ctx, tenantID)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	var out []*Asset
	err := v.parent.withDualRead(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		out, e = cat.GetAllAssetsAcrossTenants(ctx)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) GetByVersion(ctx context.Context, tenantID, assetID, versionRef string) (*Asset, error) {
	var out *Asset
	err := v.parent.withDualRead(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		out, e = cat.GetByVersion(ctx, tenantID, assetID, versionRef)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) ListVersions(ctx context.Context, tenantID, assetID string) ([]*Asset, error) {
	var out []*Asset
	err := v.parent.withDualRead(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		out, e = cat.ListVersions(ctx, tenantID, assetID)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) Put(ctx context.Context, asset *Asset) error {
	if asset != nil && asset.Type == AssetKindTool {
		return fmt.Errorf("%w: direct CatalogStore.Put on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
	}
	return v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		if asset != nil {
			if existing, _ := cat.Get(ctx, asset.TenantID, asset.ID); existing != nil && existing.Type == AssetKindTool {
				return fmt.Errorf("%w: cannot overwrite ToolDefinition-owned catalog entry via CatalogStore.Put", ErrToolOwnershipViolation)
			}
		}
		return cat.Put(ctx, asset)
	})
}

func (v *unifiedCatalogStoreView) Delete(ctx context.Context, tenantID, assetID string) error {
	return v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		if existing, _ := cat.Get(ctx, tenantID, assetID); existing != nil && existing.Type == AssetKindTool {
			return fmt.Errorf("%w: direct CatalogStore.Delete on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
		}
		return cat.Delete(ctx, tenantID, assetID)
	})
}

func (v *unifiedCatalogStoreView) Create(ctx context.Context, asset *Asset) (*Asset, error) {
	if asset != nil && asset.Type == AssetKindTool {
		return nil, fmt.Errorf("%w: direct CatalogStore.Create on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
	}
	var out *Asset
	err := v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		if asset != nil {
			if existing, _ := cat.Get(ctx, asset.TenantID, asset.ID); existing != nil && existing.Type == AssetKindTool {
				return fmt.Errorf("%w: cannot create over ToolDefinition-owned entry via CatalogStore", ErrToolOwnershipViolation)
			}
		}
		var e error
		out, e = cat.Create(ctx, asset)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) Update(ctx context.Context, tenantID, assetID string, expectedRevision uint64, allowImmutableGovernance bool, mutate func(*Asset) error) (*Asset, error) {
	var out *Asset
	err := v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		existing, getErr := cat.Get(ctx, tenantID, assetID)
		if getErr != nil {
			return getErr
		}
		if existing != nil && existing.Type == AssetKindTool {
			if !allowImmutableGovernance {
				return fmt.Errorf("%w: direct non-governance CatalogStore.Update on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
			}
			before := existing.Clone()
			var e error
			out, e = cat.Update(ctx, tenantID, assetID, expectedRevision, allowImmutableGovernance, func(cur *Asset) error {
				if err := mutate(cur); err != nil {
					return err
				}
				if !toolOwnedFieldsEqual(before, cur) {
					return fmt.Errorf("%w: CatalogStore.Update cannot modify ToolDefinition-owned fields", ErrToolOwnershipViolation)
				}
				return nil
			})
			return e
		}
		var e error
		out, e = cat.Update(ctx, tenantID, assetID, expectedRevision, allowImmutableGovernance, mutate)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) CompareAndSwap(ctx context.Context, expectedRevision uint64, asset *Asset) (*Asset, error) {
	if asset != nil && asset.Type == AssetKindTool {
		return nil, fmt.Errorf("%w: direct CatalogStore.CompareAndSwap on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
	}
	var out *Asset
	err := v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		if asset != nil {
			if existing, _ := cat.Get(ctx, asset.TenantID, asset.ID); existing != nil && existing.Type == AssetKindTool {
				return fmt.Errorf("%w: cannot replace ToolDefinition-owned entry via CatalogStore.CompareAndSwap", ErrToolOwnershipViolation)
			}
		}
		var e error
		out, e = cat.CompareAndSwap(ctx, expectedRevision, asset)
		return e
	})
	return out, err
}

func (v *unifiedCatalogStoreView) RecordSupersessionAtomic(ctx context.Context, tenantID, olderID, newerID string, validateAndMutate func(older, newer *Asset, allTenantAssets []*Asset) error) (*Asset, *Asset, error) {
	var o, n *Asset
	err := v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		var e error
		o, n, e = cat.RecordSupersessionAtomic(ctx, tenantID, olderID, newerID, func(older, newer *Asset, all []*Asset) error {
			var beforeOlder, beforeNewer *Asset
			if older != nil && older.Type == AssetKindTool {
				beforeOlder = older.Clone()
			}
			if newer != nil && newer.Type == AssetKindTool {
				beforeNewer = newer.Clone()
			}
			if err := validateAndMutate(older, newer, all); err != nil {
				return err
			}
			if beforeOlder != nil && !toolOwnedFieldsEqual(beforeOlder, older) {
				return fmt.Errorf("%w: supersession cannot alter ToolDefinition-owned fields on older asset", ErrToolOwnershipViolation)
			}
			if beforeNewer != nil && !toolOwnedFieldsEqual(beforeNewer, newer) {
				return fmt.Errorf("%w: supersession cannot alter ToolDefinition-owned fields on newer asset", ErrToolOwnershipViolation)
			}
			return nil
		})
		return e
	})
	return o, n, err
}

func (v *unifiedCatalogStoreView) RegisterVersion(ctx context.Context, asset *Asset) (*Asset, error) {
	if asset != nil && asset.Type == AssetKindTool {
		return nil, fmt.Errorf("%w: direct CatalogStore.RegisterVersion on AssetKindTool is forbidden; use ToolStore", ErrToolOwnershipViolation)
	}
	var out *Asset
	err := v.parent.withUnifiedTxn(ctx, func(_ *InMemoryToolStore, cat *InMemoryStore) error {
		if asset != nil {
			if existing, _ := cat.Get(ctx, asset.TenantID, asset.ID); existing != nil && existing.Type == AssetKindTool {
				return fmt.Errorf("%w: cannot register version over ToolDefinition-owned entry via CatalogStore", ErrToolOwnershipViolation)
			}
		}
		var e error
		out, e = cat.RegisterVersion(ctx, asset)
		return e
	})
	return out, err
}

type unifiedToolStoreView struct {
	parent *UnifiedStudioStore
}

func (v *unifiedToolStoreView) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := v.parent.withDualRead(ctx, func(tools *InMemoryToolStore, _ *InMemoryStore) error {
		var e error
		out, e = tools.Get(ctx, tenantID, toolID)
		return e
	})
	return out, err
}

func (v *unifiedToolStoreView) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	var out []*ToolDefinition
	err := v.parent.withDualRead(ctx, func(tools *InMemoryToolStore, _ *InMemoryStore) error {
		var e error
		out, e = tools.List(ctx, tenantID)
		return e
	})
	return out, err
}

func (v *unifiedToolStoreView) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := v.parent.withDualRead(ctx, func(tools *InMemoryToolStore, _ *InMemoryStore) error {
		var e error
		out, e = tools.GetByVersion(ctx, tenantID, toolID, version)
		return e
	})
	return out, err
}

func (v *unifiedToolStoreView) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	var out []*ToolDefinition
	err := v.parent.withDualRead(ctx, func(tools *InMemoryToolStore, _ *InMemoryStore) error {
		var e error
		out, e = tools.ListVersions(ctx, tenantID, toolID)
		return e
	})
	return out, err
}

func (v *unifiedToolStoreView) Create(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := checkNonToolCollision(ctx, candCat, tool); err != nil {
			return err
		}
		if err := candTools.Create(ctx, tool); err != nil {
			return err
		}
		stored, err := candTools.Get(ctx, tool.TenantID, tool.ID)
		if err != nil {
			return err
		}
		return mirrorToolIntoCatalog(ctx, candCat, stored, false)
	})
}

func (v *unifiedToolStoreView) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	var updated *ToolDefinition
	err := v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		var e error
		updated, e = candTools.UpdateDraft(ctx, tenantID, toolID, func(td *ToolDefinition) error {
			if err := mutate(td); err != nil {
				return err
			}
			if err := validateToolStoreRecord(td); err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
			}
			return nil
		})
		if e != nil {
			return e
		}
		return mirrorToolIntoCatalog(ctx, candCat, updated, false)
	})
	return updated, err
}

func (v *unifiedToolStoreView) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := candTools.UpdateRuntimeAvailability(ctx, tenantID, toolID, status); err != nil {
			return err
		}
		stored, err := candTools.Get(ctx, tenantID, toolID)
		if err != nil {
			return err
		}
		return mirrorToolIntoCatalog(ctx, candCat, stored, false)
	})
}

func (v *unifiedToolStoreView) UpdateVersionRuntimeAvailability(ctx context.Context, tenantID, toolID, version string, status RuntimeAvailabilityStatus) error {
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := candTools.UpdateVersionRuntimeAvailability(ctx, tenantID, toolID, version, status); err != nil {
			return err
		}
		latest, err := candTools.Get(ctx, tenantID, toolID)
		if err != nil {
			return err
		}
		trimmedVer := strings.TrimSpace(version)
		if strings.TrimSpace(latest.Version.SemVer) == trimmedVer || strings.TrimSpace(latest.Version.VersionID) == trimmedVer {
			return mirrorToolIntoCatalog(ctx, candCat, latest, false)
		}
		return nil
	})
}

func (v *unifiedToolStoreView) Put(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := checkNonToolCollision(ctx, candCat, tool); err != nil {
			return err
		}
		if err := candTools.Put(ctx, tool); err != nil {
			return err
		}
		stored, err := candTools.Get(ctx, tool.TenantID, tool.ID)
		if err != nil {
			return err
		}
		return mirrorToolIntoCatalog(ctx, candCat, stored, false)
	})
}

func (v *unifiedToolStoreView) Delete(ctx context.Context, tenantID, toolID string) error {
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := candTools.Delete(ctx, tenantID, toolID); err != nil {
			return err
		}
		if err := candCat.Delete(ctx, tenantID, toolID); err != nil && !errors.Is(err, ErrAssetNotFound) {
			return err
		}
		return nil
	})
}

func (v *unifiedToolStoreView) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	if err := validateToolStoreRecord(tool); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIdentifier, err)
	}
	return v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		if err := checkNonToolCollision(ctx, candCat, tool); err != nil {
			return err
		}
		if err := candTools.RegisterVersion(ctx, tool); err != nil {
			return err
		}
		stored, err := candTools.GetByVersion(ctx, tool.TenantID, tool.ID, canonicalToolVersionKey(tool))
		if err != nil {
			return err
		}
		return mirrorToolIntoCatalog(ctx, candCat, stored, true)
	})
}

func (v *unifiedToolStoreView) UpdateVersionLifecycle(ctx context.Context, tenantID, toolID, version string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	var out *ToolDefinition
	err := v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		var e error
		out, e = candTools.UpdateVersionLifecycle(ctx, tenantID, toolID, version, mutate)
		if e != nil {
			return e
		}
		latest, getErr := candTools.Get(ctx, tenantID, toolID)
		if getErr != nil || latest == nil {
			return getErr
		}
		if canonicalToolVersionKey(latest) == canonicalToolVersionKey(out) {
			return mirrorToolIntoCatalog(ctx, candCat, latest, false)
		}
		return nil
	})
	return out, err
}

func (v *unifiedToolStoreView) RecordVersionSupersessionAtomic(
	ctx context.Context,
	tenantID, toolID, olderVersion, newerVersion string,
	mutate func(older, newer *ToolDefinition, allVersions []*ToolDefinition) error,
) (*ToolDefinition, *ToolDefinition, error) {
	var outOld, outNew *ToolDefinition
	err := v.parent.withUnifiedTxn(ctx, func(candTools *InMemoryToolStore, candCat *InMemoryStore) error {
		var e error
		outOld, outNew, e = candTools.RecordVersionSupersessionAtomic(ctx, tenantID, toolID, olderVersion, newerVersion, mutate)
		if e != nil {
			return e
		}
		latest, getErr := candTools.Get(ctx, tenantID, toolID)
		if getErr != nil || latest == nil {
			return getErr
		}
		return mirrorToolIntoCatalog(ctx, candCat, latest, false)
	})
	return outOld, outNew, err
}

// -------------------------------------------------------------------------
// CAP-STD-001 LibraryCatalogFacade (ready/partial/stale/permission-filtered & owner navigation)
// -------------------------------------------------------------------------

const maxCatalogFacadePages = 50

// SharedSearchPort models the optional Shared Search integration consumed by CAP-STD-001.
// When nil or returning an error, Studio Library degrades cleanly to deterministic local filtering
// and reports FunctionalStatePartial without failing closed on safe read-only discovery (CAP-STD-001 §25).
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
// Enforces tenant scope, PermStudioLibraryRead, and query sanitization BEFORE invoking SharedSearchPort,
// and paginates via CursorNext so >100 items are never silently truncated (P1-3).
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
	if errEnv := ValidateTenantScope(auth, q.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewPermissionDeniedError(PermStudioLibraryRead, corr)
	}
	if len(q.Query) > 512 || hasControlRune(q.Query) || looksLikeRawSecret(q.Query) {
		return nil, NewError(ErrorCodeInvalidInput, "query contains forbidden control characters or secret material", corr, 400, false)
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

	tenantID := strings.TrimSpace(q.TenantRef)
	var matchedIDs map[string]bool
	sharedUsed := false
	partialReason := ""
	if strings.TrimSpace(q.Query) != "" && f.sharedSearch != nil {
		ids, err := f.sharedSearch.SearchAssetIDs(ctx, tenantID, strings.TrimSpace(q.Query))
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

	// Paginate across all pages using CursorNext (passing KindFilter directly, P1-3).
	allItems := make([]AssetSummary, 0)
	cursor := ""
	for page := 0; page < maxCatalogFacadePages; page++ {
		resp, err := f.catalog.Browse(ctx, auth, BrowseRequest{
			TenantRef:     tenantID,
			Kind:          q.KindFilter,
			CorrelationID: corr,
			Limit:         100,
			Cursor:        cursor,
		})
		if err != nil {
			if env, ok := err.(*ErrorEnvelope); ok {
				return nil, env
			}
			return nil, NewError(ErrorCodeInternalError, err.Error(), corr, 500, false)
		}
		allItems = append(allItems, resp.Items...)
		if !resp.Pagination.HasMore || resp.Pagination.CursorNext == "" {
			break
		}
		if page == maxCatalogFacadePages-1 {
			if partialReason == "" {
				partialReason = "catalog result capped at maximum facade page budget"
			}
			break
		}
		cursor = resp.Pagination.CursorNext
	}

	items := make([]AssetSummary, 0, len(allItems))
	hasStale := false
	qLower := strings.ToLower(strings.TrimSpace(q.Query))
	for _, item := range allItems {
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
		preserved[k] = v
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
		TenantRef:     strings.TrimSpace(tenantRef),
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
		TenantRef:     strings.TrimSpace(tenantRef),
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
		preserved[k] = v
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

var canonicalCMDRRouteRoots = map[string]bool{
	"studio":      true,
	"investigate": true,
	"command":     true,
	"govern":      true,
	"settings":    true,
	"endpoint":    true,
	"respond":     true,
	"intel":       true,
	"collect":     true,
}

func isAllowedReturnOriginSegmentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		r == '.' || r == '_' || r == '~' || r == '-'
}

// validateCanonicalReturnOrigin strictly validates internal CMDR route paths in parity with
// context-envelope/envelope.go:validReturnOrigin (rejecting percent-encoding, Unicode Cf, whitespace,
// dot/empty segments, injection punctuation, URL schemes/hosts/queries/fragments, raw secrets,
// and non-canonical route roots, P1-4).
func validateCanonicalReturnOrigin(origin string) error {
	if origin == "" || origin != strings.TrimSpace(origin) || len(origin) > 512 || !utf8.ValidString(origin) {
		return fmt.Errorf("return_origin is required and must be valid UTF-8 without surrounding whitespace")
	}
	if hasControlRune(origin) || looksLikeRawSecret(origin) {
		return fmt.Errorf("return_origin contains forbidden characters or sensitive material")
	}
	for _, r := range origin {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || r == '%' || r == '\\' || r == '?' || r == '#' {
			return fmt.Errorf("return_origin contains forbidden encoding, whitespace, or control character")
		}
	}
	if !strings.HasPrefix(origin, "/") || strings.HasPrefix(origin, "//") {
		return fmt.Errorf("return_origin must be a single-leading-slash canonical internal route path")
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != origin {
		return fmt.Errorf("return_origin must not include URL scheme, host, query, or fragment")
	}
	segments := strings.Split(strings.TrimPrefix(origin, "/"), "/")
	if len(segments) == 0 || !canonicalCMDRRouteRoots[segments[0]] {
		return fmt.Errorf("return_origin root must belong to canonical CMDR product routes")
	}
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return fmt.Errorf("return_origin contains empty or traversal path segment")
		}
		for _, r := range seg {
			if !isAllowedReturnOriginSegmentRune(r) {
				return fmt.Errorf("return_origin segment contains disallowed character %q", r)
			}
		}
	}
	return nil
}
