package eventsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxSnapshotBytes = 16 << 20

var (
	ErrJobNotFound        = errors.New("search job not found")
	ErrJobAlreadyExists   = errors.New("search job already exists")
	ErrVersionConflict    = errors.New("search job version conflict")
	ErrDuplicateExecution = errors.New("search job is already executing")
	ErrInvalidStore       = errors.New("invalid search job store")
)

type jobStoreKey struct {
	tenantRef string
	jobID     string
}

// SearchJobStore defines the authoritative atomic storage contract for Search Jobs (AUDIT-I).
// Implementations MUST isolate jobs by composite (tenantRef, jobID), return deep clones,
// enforce optimistic concurrency via CompareAndSwap, and reject mutations of terminal jobs
// or immutable job provenance.
type SearchJobStore interface {
	Create(ctx context.Context, job SearchJob) error
	Get(ctx context.Context, tenantRef, jobID string) (SearchJob, error)
	CompareAndSwap(ctx context.Context, expectedVersion uint64, job SearchJob) (SearchJob, error)
	ListByTenant(ctx context.Context, tenantRef string) ([]SearchJob, error)
	ListAll(ctx context.Context) ([]SearchJob, error)
}

type activeCancelKey struct {
	tenantRef string
	jobID     string
	runID     string
	ownerID   string
}

type activeCancelBroker interface {
	registerActiveCancel(key activeCancelKey, cancel context.CancelFunc)
	unregisterActiveCancel(key activeCancelKey)
	cancelActiveRun(tenantRef, jobID, runID string)
	hasActiveRun(tenantRef, jobID, runID string) bool
}

// InMemorySearchJobStore is a thread-safe in-memory SearchJobStore with composite tenant
// isolation, optimistic CAS, immutable provenance enforcement, and append-only audit trails.
type InMemorySearchJobStore struct {
	mu       sync.RWMutex
	jobs     map[jobStoreKey]SearchJob
	onCommit func([]SearchJob) error

	cancelMu      sync.Mutex
	activeCancels map[activeCancelKey]context.CancelFunc
}

func (s *InMemorySearchJobStore) registerActiveCancel(key activeCancelKey, cancel context.CancelFunc) {
	if s == nil || cancel == nil {
		return
	}
	s.cancelMu.Lock()
	if s.activeCancels == nil {
		s.activeCancels = make(map[activeCancelKey]context.CancelFunc)
	}
	s.activeCancels[key] = cancel
	s.cancelMu.Unlock()
}

func (s *InMemorySearchJobStore) unregisterActiveCancel(key activeCancelKey) {
	if s == nil {
		return
	}
	s.cancelMu.Lock()
	delete(s.activeCancels, key)
	s.cancelMu.Unlock()
}

func (s *InMemorySearchJobStore) cancelActiveRun(tenantRef, jobID, runID string) {
	if s == nil {
		return
	}
	var cancels []context.CancelFunc
	s.cancelMu.Lock()
	for k, fn := range s.activeCancels {
		if k.tenantRef == tenantRef && k.jobID == jobID && k.runID == runID && fn != nil {
			cancels = append(cancels, fn)
		}
	}
	s.cancelMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (s *InMemorySearchJobStore) hasActiveRun(tenantRef, jobID, runID string) bool {
	if s == nil {
		return false
	}
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	for k := range s.activeCancels {
		if k.tenantRef == tenantRef && k.jobID == jobID && k.runID == runID {
			return true
		}
	}
	return false
}

// NewInMemorySearchJobStore constructs an empty thread-safe SearchJobStore.
func NewInMemorySearchJobStore() *InMemorySearchJobStore {
	return &InMemorySearchJobStore{jobs: make(map[jobStoreKey]SearchJob)}
}

func (s *InMemorySearchJobStore) snapshotLocked() []SearchJob {
	out := make([]SearchJob, 0, len(s.jobs))
	for _, job := range s.jobs {
		out = append(out, cloneJob(job))
	}
	sortJobsDeterministic(out)
	return out
}

func (s *InMemorySearchJobStore) Create(ctx context.Context, job SearchJob) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateJobIdentity(job); err != nil {
		return err
	}
	if job.Version != 1 || job.State != JobQueued {
		return ErrIllegalTransition
	}
	if err := validateJobStateInvariants(job); err != nil {
		return err
	}
	key := jobStoreKey{tenantRef: job.Provenance.TenantRef, jobID: job.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil {
		s.jobs = make(map[jobStoreKey]SearchJob)
	}
	if _, exists := s.jobs[key]; exists {
		return ErrJobAlreadyExists
	}
	s.jobs[key] = cloneJob(job)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.jobs, key)
			return fmt.Errorf("%w: persist create: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

func (s *InMemorySearchJobStore) Get(ctx context.Context, tenantRef, jobID string) (SearchJob, error) {
	if s == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, context.Canceled
	}
	if ctx.Err() != nil {
		return SearchJob{}, ctx.Err()
	}
	if strings.TrimSpace(tenantRef) == "" || isWildcardScope(tenantRef) || !validOpaqueReference(jobID) {
		return SearchJob{}, ErrJobNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	job, ok := s.jobs[jobStoreKey{tenantRef: tenantRef, jobID: jobID}]
	if !ok || job.Provenance.TenantRef != tenantRef || job.ID != jobID {
		return SearchJob{}, ErrJobNotFound
	}
	return cloneJob(job), nil
}

func (s *InMemorySearchJobStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, job SearchJob) (SearchJob, error) {
	if s == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, context.Canceled
	}
	if ctx.Err() != nil {
		return SearchJob{}, ctx.Err()
	}
	if expectedVersion == 0 {
		return SearchJob{}, ErrVersionConflict
	}
	if err := validateJobIdentity(job); err != nil {
		return SearchJob{}, err
	}
	key := jobStoreKey{tenantRef: job.Provenance.TenantRef, jobID: job.ID}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.jobs[key]
	if !ok {
		return SearchJob{}, ErrJobNotFound
	}
	if existing.Version != expectedVersion {
		return cloneJob(existing), ErrVersionConflict
	}
	if terminalState(existing.State) {
		return cloneJob(existing), ErrIllegalTransition
	}
	if err := validateStoreTransition(existing, job); err != nil {
		return cloneJob(existing), err
	}
	stored := cloneJob(job)
	s.jobs[key] = stored
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			s.jobs[key] = existing
			return cloneJob(existing), fmt.Errorf("%w: persist transition: %v", ErrInvalidStore, err)
		}
	}
	return cloneJob(stored), nil
}

func (s *InMemorySearchJobStore) ListByTenant(ctx context.Context, tenantRef string) ([]SearchJob, error) {
	if s == nil {
		return nil, ErrInvalidStore
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(tenantRef) == "" || isWildcardScope(tenantRef) {
		return nil, ErrInvalidIdentity
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SearchJob, 0)
	for k, job := range s.jobs {
		if k.tenantRef == tenantRef && job.Provenance.TenantRef == tenantRef {
			out = append(out, cloneJob(job))
		}
	}
	sortJobsDeterministic(out)
	return out, nil
}

func (s *InMemorySearchJobStore) ListAll(ctx context.Context) ([]SearchJob, error) {
	if s == nil {
		return nil, ErrInvalidStore
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked(), nil
}

func validateJobStateInvariants(job SearchJob) error {
	if !validJobState(job.State) {
		return fmt.Errorf("%w: unsupported job state %q", ErrIllegalTransition, job.State)
	}
	if job.UpdatedAt.Before(job.CreatedAt) {
		return ErrIllegalTransition
	}
	allowedSources := stringSet(job.Provenance.Sources)
	failedSources := make(map[string]bool, len(job.FailedSources))
	for _, f := range job.FailedSources {
		if !allowedSources[f.Source] || failedSources[f.Source] || !validOpaqueReference(f.Code) {
			return ErrIllegalTransition
		}
		failedSources[f.Source] = true
	}
	for _, ref := range job.ResultRefs {
		if !allowedSources[ref.Source] || failedSources[ref.Source] || !validOpaqueReference(ref.Ref) {
			return ErrIllegalTransition
		}
	}
	switch job.State {
	case JobQueued, JobCancelled:
		if job.ExecutionOwner != "" || len(job.ResultRefs) != 0 || len(job.FailedSources) != 0 {
			return ErrIllegalTransition
		}
	case JobRunning:
		if len(job.ResultRefs) != 0 || len(job.FailedSources) != 0 {
			return ErrIllegalTransition
		}
		if job.ExecutionOwner != "" && !validOpaqueReference(job.ExecutionOwner) {
			return ErrIllegalTransition
		}
	case JobCompleted:
		if job.ExecutionOwner != "" || len(job.FailedSources) != 0 {
			return ErrIllegalTransition
		}
	case JobPartial:
		if job.ExecutionOwner != "" || len(job.FailedSources) == 0 {
			return ErrIllegalTransition
		}
	case JobFailed:
		if job.ExecutionOwner != "" || len(job.ResultRefs) != 0 {
			return ErrIllegalTransition
		}
	}
	return nil
}

func validateStoreTransition(existing, candidate SearchJob) error {
	if candidate.ID != existing.ID || candidate.RunID != existing.RunID ||
		!candidate.CreatedAt.Equal(existing.CreatedAt) ||
		candidate.Version != existing.Version+1 ||
		candidate.UpdatedAt.Before(existing.UpdatedAt) {
		return ErrIllegalTransition
	}
	if !provenanceEqual(existing.Provenance, candidate.Provenance) {
		return ErrInvalidIdentity
	}
	if err := validateJobStateInvariants(candidate); err != nil {
		return err
	}
	if len(candidate.AuditTrail) < len(existing.AuditTrail) {
		return ErrIllegalTransition
	}
	for i := range existing.AuditTrail {
		if !auditEventEqual(existing.AuditTrail[i], candidate.AuditTrail[i]) {
			return ErrIllegalTransition
		}
	}
	switch existing.State {
	case JobQueued:
		if candidate.State != JobRunning && candidate.State != JobCancelled {
			return ErrIllegalTransition
		}
	case JobRunning:
		if candidate.State == JobRunning {
			// Only an atomic exclusive execution claim on an unclaimed pre-started job is permitted.
			if existing.ExecutionOwner != "" || candidate.ExecutionOwner == "" {
				return ErrIllegalTransition
			}
		} else if candidate.State != JobCompleted && candidate.State != JobPartial &&
			candidate.State != JobFailed && candidate.State != JobCancelled {
			return ErrIllegalTransition
		}
	default:
		return ErrIllegalTransition
	}
	return nil
}

func provenanceEqual(a, b JobProvenance) bool {
	return a.TenantRef == b.TenantRef &&
		a.EnvironmentRef == b.EnvironmentRef &&
		a.TimeStart.Equal(b.TimeStart) &&
		a.TimeEnd.Equal(b.TimeEnd) &&
		reflect.DeepEqual(a.Sources, b.Sources) &&
		a.QueryText == b.QueryText &&
		a.CorrelationID == b.CorrelationID &&
		a.QueryVersion == b.QueryVersion &&
		a.ParentRunID == b.ParentRunID
}

func auditEventEqual(a, b AuditEvent) bool {
	return a.At.Equal(b.At) &&
		a.ActorRef == b.ActorRef &&
		a.TenantRef == b.TenantRef &&
		a.Action == b.Action &&
		a.TargetRef == b.TargetRef &&
		a.Outcome == b.Outcome &&
		a.Rationale == b.Rationale &&
		a.CorrelationID == b.CorrelationID &&
		a.QueryVersion == b.QueryVersion &&
		a.RunID == b.RunID &&
		reflect.DeepEqual(a.ErrorCodes, b.ErrorCodes)
}

func sortJobsDeterministic(jobs []SearchJob) {
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].Provenance.TenantRef != jobs[j].Provenance.TenantRef {
			return jobs[i].Provenance.TenantRef < jobs[j].Provenance.TenantRef
		}
		if !jobs[i].CreatedAt.Equal(jobs[j].CreatedAt) {
			return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
		}
		return jobs[i].ID < jobs[j].ID
	})
}

// FileSearchJobStore persists authoritative SearchJob snapshots durably to a local JSON
// file with cross-instance file locking (Option A: reload-before-read, reload-before-write,
// atomic 0600 temp-file sync + rename + parent-dir fsync).
type FileSearchJobStore struct {
	*InMemorySearchJobStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

func (s *FileSearchJobStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxSnapshotBytes
}

type searchJobSnapshot struct {
	SchemaVersion int         `json:"schema_version"`
	Jobs          []SearchJob `json:"jobs"`
}

// NewFileSearchJobStore opens or initializes a multi-instance durable JSON-backed SearchJobStore
// at an absolute file path, validating every persisted record on load.
func NewFileSearchJobStore(path string) (*FileSearchJobStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute snapshot path required", ErrInvalidStore)
	}
	mem := NewInMemorySearchJobStore()
	store := &FileSearchJobStore{
		InMemorySearchJobStore: mem,
		path:                   clean,
	}
	mem.onCommit = store.writeSnapshotAtomic
	if _, statErr := os.Lstat(filepath.Dir(clean)); statErr == nil {
		unlock, err := acquireEventSearchFileLock(context.Background(), clean)
		if err != nil {
			return nil, fmt.Errorf("%w: acquire lock: %v", ErrInvalidStore, err)
		}
		defer unlock()
		if err := store.reloadLocked(); err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat snapshot dir: %v", ErrInvalidStore, statErr)
	}
	return store, nil
}

func (s *FileSearchJobStore) reloadLocked() error {
	limit := s.snapshotLimit()
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.InMemorySearchJobStore.mu.Lock()
			s.InMemorySearchJobStore.jobs = make(map[jobStoreKey]SearchJob)
			s.InMemorySearchJobStore.mu.Unlock()
			return nil
		}
		return fmt.Errorf("%w: stat snapshot: %v", ErrInvalidStore, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: snapshot path must be a regular file", ErrInvalidStore)
	}
	if info.Size() > int64(limit) {
		return fmt.Errorf("%w: snapshot exceeds maximum size", ErrInvalidStore)
	}
	f, err := os.Open(s.path) // #nosec G304 -- validated absolute regular-file snapshot path checked via Lstat + SameFile.
	if err != nil {
		return fmt.Errorf("%w: open snapshot: %v", ErrInvalidStore, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return fmt.Errorf("%w: snapshot file identity mismatch", ErrInvalidStore)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("%w: read snapshot: %v", ErrInvalidStore, err)
	}
	if len(raw) > limit {
		return fmt.Errorf("%w: snapshot exceeds maximum size", ErrInvalidStore)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		s.InMemorySearchJobStore.mu.Lock()
		s.InMemorySearchJobStore.jobs = make(map[jobStoreKey]SearchJob)
		s.InMemorySearchJobStore.mu.Unlock()
		return nil
	}
	var snap searchJobSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode snapshot: %v", ErrInvalidStore, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrInvalidStore)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrInvalidStore, snap.SchemaVersion)
	}
	loaded := make(map[jobStoreKey]SearchJob, len(snap.Jobs))
	for _, job := range snap.Jobs {
		if err := validateJobIdentity(job); err != nil {
			return fmt.Errorf("%w: invalid persisted job: %v", ErrInvalidStore, err)
		}
		if err := validateJobStateInvariants(job); err != nil {
			return fmt.Errorf("%w: invalid persisted job invariants: %v", ErrInvalidStore, err)
		}
		key := jobStoreKey{tenantRef: job.Provenance.TenantRef, jobID: job.ID}
		if _, dup := loaded[key]; dup {
			return fmt.Errorf("%w: duplicate persisted job %s", ErrInvalidStore, job.ID)
		}
		loaded[key] = cloneJob(job)
	}
	s.InMemorySearchJobStore.mu.Lock()
	s.InMemorySearchJobStore.jobs = loaded
	s.InMemorySearchJobStore.mu.Unlock()
	return nil
}

func (s *FileSearchJobStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemorySearchJobStore == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	unlock, err := acquireEventSearchFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileSearchJobStore) Create(ctx context.Context, job SearchJob) error {
	return s.withFileLock(ctx, func() error {
		return s.InMemorySearchJobStore.Create(ctx, job)
	})
}

func (s *FileSearchJobStore) Get(ctx context.Context, tenantRef, jobID string) (SearchJob, error) {
	var out SearchJob
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySearchJobStore.Get(ctx, tenantRef, jobID)
		return e
	})
	return out, err
}

func (s *FileSearchJobStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, job SearchJob) (SearchJob, error) {
	var out SearchJob
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySearchJobStore.CompareAndSwap(ctx, expectedVersion, job)
		return e
	})
	return out, err
}

func (s *FileSearchJobStore) ListByTenant(ctx context.Context, tenantRef string) ([]SearchJob, error) {
	var out []SearchJob
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySearchJobStore.ListByTenant(ctx, tenantRef)
		return e
	})
	return out, err
}

func (s *FileSearchJobStore) ListAll(ctx context.Context) ([]SearchJob, error) {
	var out []SearchJob
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemorySearchJobStore.ListAll(ctx)
		return e
	})
	return out, err
}

func (s *FileSearchJobStore) writeSnapshotAtomic(list []SearchJob) error {
	if info, err := os.Lstat(s.path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("snapshot target is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(searchJobSnapshot{
		SchemaVersion: 1,
		Jobs:          list,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if limit := s.snapshotLimit(); len(payload) > limit {
		return fmt.Errorf("serialized snapshot size %d exceeds maximum %d bytes", len(payload), limit)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".search-jobs-*.tmp")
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
	if err := os.Rename(tmpPath, s.path); err != nil {
		cleanup()
		return err
	}
	return syncEventSearchDir(dir)
}

type activeRun struct {
	runID  string
	cancel context.CancelFunc
}

// CoordinatorOption configures optional bounded policies on SearchJobCoordinator.
type CoordinatorOption func(*SearchJobCoordinator)

// WithExecutionTimeout configures a per-execution deadline enforced by SearchJobCoordinator.
func WithExecutionTimeout(d time.Duration) CoordinatorOption {
	return func(c *SearchJobCoordinator) {
		if d > 0 {
			c.executionTimeout = d
		}
	}
}

// SearchJobCoordinator is the authoritative concurrent owner of Search Job lifecycles
// (AUDIT-H + AUDIT-I). It binds every transition to an authoritative SearchJobStore via
// atomic CompareAndSwap, enforces fail-closed server-side authorization on Create, Start,
// Execute, Cancel, and Retry, wires Cancel directly to the live in-flight backend context,
// prevents duplicate execution, preserves partial results under contract rules, and supports
// restart recovery from durable storage.
type SearchJobCoordinator struct {
	orchestrator     *Orchestrator
	store            SearchJobStore
	coordinatorID    string
	executionTimeout time.Duration

	mu     sync.Mutex
	active map[jobStoreKey]*activeRun
}

// NewSearchJobCoordinator creates an authoritative SearchJobCoordinator. It fails closed
// unless orchestrator has both a valid backend and a non-nil OperationAuthorizer and store
// is non-nil.
func NewSearchJobCoordinator(orchestrator *Orchestrator, store SearchJobStore, opts ...CoordinatorOption) (*SearchJobCoordinator, error) {
	if orchestrator == nil || orchestrator.checkReady() != nil {
		return nil, fmt.Errorf("search job coordinator requires a ready orchestrator")
	}
	if isNilInterface(orchestrator.authorizer) {
		return nil, fmt.Errorf("%w: coordinator requires an OperationAuthorizer", ErrOperationUnauthorized)
	}
	if isNilInterface(store) {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidStore)
	}
	coordID, err := randomOpaqueID("coord")
	if err != nil {
		return nil, fmt.Errorf("%w: generate coordinator identity: %v", ErrInvalidIdentity, err)
	}
	c := &SearchJobCoordinator{
		orchestrator:  orchestrator,
		store:         store,
		coordinatorID: coordID,
		active:        make(map[jobStoreKey]*activeRun),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// Create validates strictly (ValidateStrict), authorizes OpJobCreate via ctx, and persists
// the authoritative queued SearchJob in the store.
func (c *SearchJobCoordinator) Create(ctx context.Context, in Input, audit AuditContext) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	job, err := c.orchestrator.CreateAuthorized(ctx, in, audit)
	if err != nil {
		return SearchJob{}, err
	}
	if err := c.store.Create(ctx, job); err != nil {
		return SearchJob{}, err
	}
	return cloneJob(job), nil
}

// Get retrieves the authoritative SearchJob snapshot strictly within tenantRef.
func (c *SearchJobCoordinator) Get(ctx context.Context, tenantRef, jobID string) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	return c.store.Get(ctx, tenantRef, jobID)
}

// Start atomically transitions a queued SearchJob to running in the authoritative store
// after enforcing OpJobStart authorization and optional optimistic expectedVersion matching.
func (c *SearchJobCoordinator) Start(ctx context.Context, tenantRef, jobID string, expectedVersion uint64, audit AuditContext) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, fmt.Errorf("%w: %s", ErrOperationUnauthorized, OpJobStart)
	}
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	current, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		return SearchJob{}, err
	}
	if err := c.orchestrator.authorize(ctx, OpJobStart, current, audit, true); err != nil {
		return SearchJob{}, err
	}
	if expectedVersion > 0 && current.Version != expectedVersion {
		return current, ErrVersionConflict
	}
	if current.State != JobQueued {
		return current, ErrIllegalTransition
	}
	next, err := c.orchestrator.transitionToRunning(current, audit)
	if err != nil {
		return current, err
	}
	return c.store.CompareAndSwap(ctx, current.Version, next)
}

// Cancel enforces OpJobCancel authorization, atomically transitions a queued or running
// job to cancelled in the authoritative store, and cancels the live in-flight backend
// execution context if one is currently running.
func (c *SearchJobCoordinator) Cancel(ctx context.Context, tenantRef, jobID string, audit AuditContext) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, fmt.Errorf("%w: %s", ErrOperationUnauthorized, OpJobCancel)
	}
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	current, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		return SearchJob{}, err
	}
	if err := c.orchestrator.authorize(ctx, OpJobCancel, current, audit, true); err != nil {
		return SearchJob{}, err
	}
	key := jobStoreKey{tenantRef: current.Provenance.TenantRef, jobID: current.ID}

	c.mu.Lock()
	// Re-read authoritative state under coordinator mutex to serialize against concurrent Finish.
	latest, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		c.mu.Unlock()
		return SearchJob{}, err
	}
	if latest.State != JobQueued && latest.State != JobRunning {
		c.mu.Unlock()
		return latest, ErrIllegalTransition
	}
	now, err := c.orchestrator.currentTime()
	if err != nil {
		c.mu.Unlock()
		return latest, err
	}
	now = monotonicNextTime(now, latest.UpdatedAt)
	cancelled := cloneJob(latest)
	cancelled.State = JobCancelled
	cancelled.ExecutionOwner = ""
	cancelled.ResultRefs = nil
	cancelled.FailedSources = nil
	cancelled.Version++
	cancelled.UpdatedAt = now
	cancelled.AuditTrail = append(cancelled.AuditTrail, cancelled.auditEvent(now, audit, "search-job.cancel", "cancelled"))
	committed, casErr := c.store.CompareAndSwap(ctx, latest.Version, cancelled)
	if casErr != nil {
		c.mu.Unlock()
		return committed, casErr
	}
	var cancelFn context.CancelFunc
	if run, ok := c.active[key]; ok && run != nil {
		cancelFn = run.cancel
	}
	c.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	if broker, ok := c.store.(activeCancelBroker); ok {
		broker.cancelActiveRun(current.Provenance.TenantRef, current.ID, latest.RunID)
	}
	return committed, nil
}

// Execute claims exclusive execution ownership of a queued or pre-started SearchJob in
// the authoritative store, enforces OpJobExecute authorization, binds a live cancellable
// (and optionally timeout-bounded) context to the backend run, validates strict scoped
// backend results, and commits the final state atomically without overwriting a concurrent
// Cancel. Duplicate concurrent executions fail closed with ErrDuplicateExecution.
func (c *SearchJobCoordinator) Execute(ctx context.Context, tenantRef, jobID string, audit AuditContext) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, fmt.Errorf("%w: nil context", ErrBackendExecution)
	}
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	initial, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		return SearchJob{}, err
	}
	if err := c.orchestrator.authorize(ctx, OpJobExecute, initial, audit, true); err != nil {
		return SearchJob{}, err
	}

	key := jobStoreKey{tenantRef: initial.Provenance.TenantRef, jobID: initial.ID}
	c.mu.Lock()
	if _, running := c.active[key]; running {
		current, _ := c.store.Get(ctx, tenantRef, jobID)
		c.mu.Unlock()
		return current, ErrDuplicateExecution
	}
	current, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		c.mu.Unlock()
		return SearchJob{}, err
	}
	var runningJob SearchJob
	switch current.State {
	case JobQueued:
		next, tErr := c.orchestrator.transitionToRunning(current, audit)
		if tErr != nil {
			c.mu.Unlock()
			return current, tErr
		}
		next.ExecutionOwner = c.coordinatorID
		committed, casErr := c.store.CompareAndSwap(ctx, current.Version, next)
		if casErr != nil {
			c.mu.Unlock()
			if errors.Is(casErr, ErrVersionConflict) && committed.State == JobRunning && committed.ExecutionOwner != "" {
				return committed, ErrDuplicateExecution
			}
			return committed, casErr
		}
		runningJob = committed
	case JobRunning:
		if current.ExecutionOwner != "" {
			c.mu.Unlock()
			return current, ErrDuplicateExecution
		}
		now, tErr := c.orchestrator.currentTime()
		if tErr != nil {
			c.mu.Unlock()
			return current, tErr
		}
		now = monotonicNextTime(now, current.UpdatedAt)
		claim := cloneJob(current)
		claim.ExecutionOwner = c.coordinatorID
		claim.Version++
		claim.UpdatedAt = now
		claim.AuditTrail = append(claim.AuditTrail, claim.auditEvent(now, audit, "search-job.claim-execution", "running"))
		committed, casErr := c.store.CompareAndSwap(ctx, current.Version, claim)
		if casErr != nil {
			c.mu.Unlock()
			if errors.Is(casErr, ErrVersionConflict) && committed.State == JobRunning && committed.ExecutionOwner != "" {
				return committed, ErrDuplicateExecution
			}
			return committed, casErr
		}
		runningJob = committed
	default:
		c.mu.Unlock()
		return current, ErrIllegalTransition
	}

	execCtx, cancelExec := context.WithCancel(ctx)
	var cancelTimeout context.CancelFunc
	if c.executionTimeout > 0 {
		execCtx, cancelTimeout = context.WithTimeout(execCtx, c.executionTimeout)
	}
	run := &activeRun{runID: runningJob.RunID, cancel: cancelExec}
	c.active[key] = run
	cancelKey := activeCancelKey{
		tenantRef: runningJob.Provenance.TenantRef,
		jobID:     runningJob.ID,
		runID:     runningJob.RunID,
		ownerID:   c.coordinatorID,
	}
	if broker, ok := c.store.(activeCancelBroker); ok {
		broker.registerActiveCancel(cancelKey, cancelExec)
	}
	c.mu.Unlock()

	defer func() {
		if broker, ok := c.store.(activeCancelBroker); ok {
			broker.unregisterActiveCancel(cancelKey)
		}
		if cancelTimeout != nil {
			cancelTimeout()
		}
		cancelExec()
		c.mu.Lock()
		if c.active[key] == run {
			delete(c.active, key)
		}
		c.mu.Unlock()
	}()

	// Re-check authoritative store after registering cancel hook so a cross-coordinator
	// Cancel committed right between our CAS claim and hook registration aborts before backend invocation.
	if latest, getErr := c.store.Get(context.Background(), runningJob.Provenance.TenantRef, runningJob.ID); getErr == nil {
		if latest.State == JobCancelled {
			return latest, nil
		}
		if latest.State != JobRunning || latest.ExecutionOwner != runningJob.ExecutionOwner {
			return latest, ErrIllegalTransition
		}
	}

	if errors.Is(execCtx.Err(), context.Canceled) {
		return c.commitCancelIfStillRunning(runningJob, audit)
	}
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return c.commitFailureIfStillRunning(runningJob, audit, "context-deadline", fmt.Errorf("%w: context deadline", ErrBackendExecution))
	}

	result, backendErr := c.orchestrator.backend.Execute(execCtx, backendRequest(runningJob))

	if errors.Is(backendErr, context.Canceled) || errors.Is(execCtx.Err(), context.Canceled) {
		return c.commitCancelIfStillRunning(runningJob, audit)
	}
	if errors.Is(backendErr, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		// Preserve valid partial results returned by backend on partial source timeout.
		if state, refs, failures, valErr := validateBackendResultWithPolicy(runningJob, result, true); valErr == nil && state == JobPartial {
			return c.commitResultIfStillRunning(runningJob, state, refs, failures, []string{"context-deadline"}, audit)
		}
		return c.commitFailureIfStillRunning(runningJob, audit, "context-deadline", fmt.Errorf("%w: context deadline", ErrBackendExecution))
	}
	if backendErr != nil {
		return c.commitFailureIfStillRunning(runningJob, audit, "backend-execution", ErrBackendExecution)
	}

	state, refs, failures, valErr := validateBackendResultWithPolicy(runningJob, result, true)
	if valErr != nil {
		return c.commitFailureIfStillRunning(runningJob, audit, "backend-result-invalid", valErr)
	}
	return c.commitResultIfStillRunning(runningJob, state, refs, failures, nil, audit)
}

func (c *SearchJobCoordinator) commitCancelIfStillRunning(runningJob SearchJob, audit AuditContext) (SearchJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	latest, err := c.store.Get(context.Background(), runningJob.Provenance.TenantRef, runningJob.ID)
	if err != nil {
		return runningJob, err
	}
	if latest.State == JobCancelled {
		return latest, nil
	}
	if latest.State != JobRunning || latest.ExecutionOwner != runningJob.ExecutionOwner {
		return latest, ErrIllegalTransition
	}
	cancelled, err := c.orchestrator.cancelFromExecution(latest, audit)
	if err != nil {
		return latest, err
	}
	return c.store.CompareAndSwap(context.Background(), latest.Version, cancelled)
}

func (c *SearchJobCoordinator) commitFailureIfStillRunning(runningJob SearchJob, audit AuditContext, code string, cause error) (SearchJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	latest, err := c.store.Get(context.Background(), runningJob.Provenance.TenantRef, runningJob.ID)
	if err != nil {
		return runningJob, err
	}
	// If Cancel already won the race, never overwrite JobCancelled with a late failure.
	if latest.State == JobCancelled {
		return latest, nil
	}
	if latest.State != JobRunning || latest.ExecutionOwner != runningJob.ExecutionOwner {
		return latest, ErrIllegalTransition
	}
	failed := c.orchestrator.failExecution(latest, audit, code)
	committed, casErr := c.store.CompareAndSwap(context.Background(), latest.Version, failed)
	if casErr != nil {
		return committed, casErr
	}
	return committed, cause
}

func (c *SearchJobCoordinator) commitResultIfStillRunning(runningJob SearchJob, state JobState, refs []ResultReference, failures []SourceFailure, errCodes []string, audit AuditContext) (SearchJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	latest, err := c.store.Get(context.Background(), runningJob.Provenance.TenantRef, runningJob.ID)
	if err != nil {
		return runningJob, err
	}
	// If Cancel already committed while backend was completing, discard late results cleanly.
	if latest.State == JobCancelled {
		return latest, nil
	}
	if latest.State != JobRunning || latest.ExecutionOwner != runningJob.ExecutionOwner {
		return latest, ErrIllegalTransition
	}
	now, err := c.orchestrator.currentTime()
	if err != nil {
		return latest, err
	}
	now = monotonicNextTime(now, latest.UpdatedAt)
	finished := cloneJob(latest)
	finished.State = state
	finished.ExecutionOwner = ""
	finished.ResultRefs = refs
	finished.FailedSources = failures
	finished.Version++
	finished.UpdatedAt = now
	ev := finished.auditEvent(now, audit, "search-job.finish", string(state))
	if len(errCodes) > 0 {
		ev.ErrorCodes = append([]string(nil), errCodes...)
	}
	finished.AuditTrail = append(finished.AuditTrail, ev)
	return c.store.CompareAndSwap(context.Background(), latest.Version, finished)
}

// Retry enforces OpJobRetry authorization against the authoritative terminal job in the
// store and persists a new queued SearchJob with fresh unique ID and RunID referencing
// ParentRunID. Safe for concurrent calls on the same terminal job.
func (c *SearchJobCoordinator) Retry(ctx context.Context, tenantRef, jobID string, audit AuditContext) (SearchJob, error) {
	if c == nil {
		return SearchJob{}, ErrInvalidStore
	}
	if ctx == nil {
		return SearchJob{}, fmt.Errorf("%w: %s", ErrOperationUnauthorized, OpJobRetry)
	}
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	original, err := c.store.Get(ctx, tenantRef, jobID)
	if err != nil {
		return SearchJob{}, err
	}
	retryJob, err := c.orchestrator.RetryAuthorized(ctx, original, audit)
	if err != nil {
		return SearchJob{}, err
	}
	if err := c.store.Create(ctx, retryJob); err != nil {
		return SearchJob{}, err
	}
	return cloneJob(retryJob), nil
}

// RecoverInterruptedRuns reconciles durable store state after a coordinator restart by
// transitioning any orphaned JobRunning records (with no live local execution handle)
// atomically to JobFailed with error code "coordinator-restarted", while preserving
// queued and terminal jobs intact.
func (c *SearchJobCoordinator) RecoverInterruptedRuns(ctx context.Context, audit AuditContext) ([]SearchJob, error) {
	if c == nil {
		return nil, ErrInvalidStore
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if !validAuditContext(audit) {
		return nil, ErrInvalidAuditContext
	}
	all, err := c.store.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	var recovered []SearchJob
	for _, job := range all {
		if job.State != JobRunning {
			continue
		}
		key := jobStoreKey{tenantRef: job.Provenance.TenantRef, jobID: job.ID}
		c.mu.Lock()
		_, isActive := c.active[key]
		if !isActive {
			if broker, ok := c.store.(activeCancelBroker); ok {
				isActive = broker.hasActiveRun(job.Provenance.TenantRef, job.ID, job.RunID)
			}
		}
		if isActive {
			c.mu.Unlock()
			continue
		}
		latest, getErr := c.store.Get(ctx, job.Provenance.TenantRef, job.ID)
		if getErr != nil {
			c.mu.Unlock()
			if errors.Is(getErr, ErrJobNotFound) {
				continue
			}
			return recovered, getErr
		}
		if latest.State != JobRunning {
			c.mu.Unlock()
			continue
		}
		now, tErr := c.orchestrator.currentTime()
		if tErr != nil {
			c.mu.Unlock()
			return recovered, tErr
		}
		now = monotonicNextTime(now, latest.UpdatedAt)
		failed := cloneJob(latest)
		failed.State = JobFailed
		failed.ExecutionOwner = ""
		failed.ResultRefs = nil
		failed.FailedSources = nil
		failed.Version++
		failed.UpdatedAt = now
		ev := failed.auditEvent(now, audit, "search-job.recover", "failed")
		ev.ErrorCodes = []string{"coordinator-restarted"}
		failed.AuditTrail = append(failed.AuditTrail, ev)
		committed, casErr := c.store.CompareAndSwap(ctx, latest.Version, failed)
		c.mu.Unlock()
		if casErr != nil {
			return recovered, casErr
		}
		recovered = append(recovered, committed)
	}
	return recovered, nil
}

func validJobState(s JobState) bool {
	switch s {
	case JobQueued, JobRunning, JobCompleted, JobPartial, JobFailed, JobCancelled:
		return true
	default:
		return false
	}
}
