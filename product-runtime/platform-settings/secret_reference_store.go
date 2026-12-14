package platformsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// SecretReferenceStore defines atomic persistence for CAP-SET-009 Secret References and audit trails.
type SecretReferenceStore interface {
	Create(ctx context.Context, ref *SecretReference) error
	CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error
	Get(ctx context.Context, tenantID, refID string) (*SecretReference, error)
	List(ctx context.Context, tenantID string) ([]*SecretReference, error)
	CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error
	CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error
	AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error
	ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error)
}

type tenantRefKey struct {
	tenantID string
	refID    string
}

// InMemorySecretReferenceStore is a thread-safe, deep-copy-isolated store for Secret References.
type InMemorySecretReferenceStore struct {
	mu    sync.RWMutex
	refs  map[tenantRefKey]*SecretReference
	audit []AdministrativeAuditEvent
}

// NewInMemorySecretReferenceStore constructs an empty in-memory Secret Reference store.
func NewInMemorySecretReferenceStore() *InMemorySecretReferenceStore {
	return &InMemorySecretReferenceStore{
		refs: make(map[tenantRefKey]*SecretReference),
	}
}

func (s *InMemorySecretReferenceStore) Create(ctx context.Context, ref *SecretReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySecretReferenceStore) CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	s.refs[k] = ref.Clone()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) Get(ctx context.Context, tenantID, refID string) (*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return ref.Clone(), nil
}

func (s *InMemorySecretReferenceStore) List(ctx context.Context, tenantID string) ([]*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SecretReference, 0)
	for k, ref := range s.refs {
		if k.tenantID == tenantID {
			out = append(out, ref.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

func (s *InMemorySecretReferenceStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySecretReferenceStore) CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	s.refs[k] = ref.Clone()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AdministrativeAuditEvent, 0)
	for _, ev := range s.audit {
		if ev.TenantID != tenantID {
			continue
		}
		if refID != "" && ev.RefID != refID {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

type secretRefSnapshot struct {
	SchemaVersion int                        `json:"schema_version"`
	References    []*SecretReference         `json:"references"`
	Audit         []AdministrativeAuditEvent `json:"audit"`
}

// FileSecretReferenceStore persists Secret References and immutable audit events atomically
// to a local JSON snapshot file (0600, fsync + atomic rename, bounded size).
type FileSecretReferenceStore struct {
	mu               sync.RWMutex
	path             string
	maxSnapshotBytes int
	refs             map[tenantRefKey]*SecretReference
	audit            []AdministrativeAuditEvent
}

// NewFileSecretReferenceStore opens or initializes a durable atomic Secret Reference store.
func NewFileSecretReferenceStore(path string) (*FileSecretReferenceStore, error) {
	if path == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	store := &FileSecretReferenceStore{
		path:             cleaned,
		maxSnapshotBytes: maxSnapshotBytes,
		refs:             make(map[tenantRefKey]*SecretReference),
	}
	if err := store.loadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileSecretReferenceStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func readBoundedSnapshotFile(path string, maxBytes int) ([]byte, bool, error) {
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
		return nil, true, fmt.Errorf("%w: size exceeds limit %d", ErrSnapshotTooLarge, maxBytes)
	}
	return data, true, nil
}

func (s *FileSecretReferenceStore) loadLocked() error {
	data, exists, err := readBoundedSnapshotFile(s.path, s.snapshotLimit())
	if err != nil || !exists {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty secret reference snapshot", ErrCorruptSnapshot)
	}
	var snap secretRefSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[tenantRefKey]*SecretReference, len(snap.References))
	for _, ref := range snap.References {
		if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) || !ref.State.IsValid() {
			return fmt.Errorf("%w: invalid secret reference entry in snapshot", ErrCorruptSnapshot)
		}
		k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate secret reference key (%s,%s)", ErrCorruptSnapshot, ref.TenantID, ref.RefID)
		}
		loaded[k] = ref.Clone()
	}
	s.refs = loaded
	s.audit = append([]AdministrativeAuditEvent(nil), snap.Audit...)
	return nil
}

func writeSnapshotFileAtomic(path string, payload []byte, maxBytes int) error {
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: encoded size %d exceeds limit %d", ErrSnapshotTooLarge, len(payload), maxBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-store-*.tmp")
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

func (s *FileSecretReferenceStore) writeAtomicLocked(refs map[tenantRefKey]*SecretReference, audit []AdministrativeAuditEvent) error {
	list := make([]*SecretReference, 0, len(refs))
	for _, ref := range refs {
		list = append(list, ref.Clone())
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].TenantID != list[j].TenantID {
			return list[i].TenantID < list[j].TenantID
		}
		return list[i].RefID < list[j].RefID
	})
	snap := secretRefSnapshot{
		SchemaVersion: 1,
		References:    list,
		Audit:         audit,
	}
	payload, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeSnapshotFileAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileSecretReferenceStore) Create(ctx context.Context, ref *SecretReference) error {
	return s.createInternal(ctx, ref, nil)
}

func (s *FileSecretReferenceStore) CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error {
	return s.createInternal(ctx, ref, &event)
}

func (s *FileSecretReferenceStore) createInternal(ctx context.Context, ref *SecretReference, event *AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	nextRefs := make(map[tenantRefKey]*SecretReference, len(s.refs)+1)
	for ek, ev := range s.refs {
		nextRefs[ek] = ev
	}
	nextRefs[k] = ref.Clone()
	nextAudit := s.audit
	if event != nil {
		nextAudit = append(append([]AdministrativeAuditEvent(nil), s.audit...), *event)
	}
	if err := s.writeAtomicLocked(nextRefs, nextAudit); err != nil {
		return err
	}
	s.refs = nextRefs
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) Get(ctx context.Context, tenantID, refID string) (*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return ref.Clone(), nil
}

func (s *FileSecretReferenceStore) List(ctx context.Context, tenantID string) ([]*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SecretReference, 0)
	for k, ref := range s.refs {
		if k.tenantID == tenantID {
			out = append(out, ref.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

func (s *FileSecretReferenceStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error {
	return s.casInternal(ctx, expectedVersion, ref, nil)
}

func (s *FileSecretReferenceStore) CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error {
	return s.casInternal(ctx, expectedVersion, ref, &event)
}

func (s *FileSecretReferenceStore) casInternal(ctx context.Context, expectedVersion uint64, ref *SecretReference, event *AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref == nil || !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	nextRefs := make(map[tenantRefKey]*SecretReference, len(s.refs))
	for ek, ev := range s.refs {
		nextRefs[ek] = ev
	}
	nextRefs[k] = ref.Clone()
	nextAudit := s.audit
	if event != nil {
		nextAudit = append(append([]AdministrativeAuditEvent(nil), s.audit...), *event)
	}
	if err := s.writeAtomicLocked(nextRefs, nextAudit); err != nil {
		return err
	}
	s.refs = nextRefs
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nextAudit := append(append([]AdministrativeAuditEvent(nil), s.audit...), event)
	if err := s.writeAtomicLocked(s.refs, nextAudit); err != nil {
		return err
	}
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AdministrativeAuditEvent, 0)
	for _, ev := range s.audit {
		if ev.TenantID != tenantID {
			continue
		}
		if refID != "" && ev.RefID != refID {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}
