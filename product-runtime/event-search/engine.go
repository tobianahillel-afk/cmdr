package eventsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Canonical permissions and additional CAP-INV-002 operational constants.
const (
	PermissionSearchJobRead = "perm.shared-capabilities.search-job.read"
	PermissionCaseManage    = "perm.investigate.case.manage"

	// FunctionalJobStateExpired represents CAP-INV-002 §14 expired result state without
	// mutating the 6 canonical OBJ-SEARCH_JOB lifecycle states.
	FunctionalJobStateExpired = "expired"

	defaultExecutionResultTTL = 30 * time.Minute
	maxExecutionResultTTL     = 24 * time.Hour
	maxResultPageLimit        = 500
	defaultResultPageLimit    = 100
)

var (
	ErrTelemetryEventNotFound = errors.New("telemetry event not found")
	ErrTelemetryImmutable     = errors.New("telemetry event is immutable")
	ErrExecutionNotFound      = errors.New("query execution record not found")
	ErrResultsExpired         = errors.New("search job results expired")
	ErrPolicyRequired         = errors.New("open-013 class-2 policy authority required")
	ErrInvalidPredicate       = errors.New("invalid telemetry query predicate")
	ErrSecretMaterialDetected = errors.New("raw secret material forbidden")
)

var (
	searchSecretTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	searchSecretKVRe    = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	searchPEMRe         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

// ContainsRawSecret checks whether text carries raw secret patterns that must never be
// persisted in queries, rationales, or audit records.
func ContainsRawSecret(v string) bool {
	return searchPEMRe.MatchString(v) || searchSecretTokenRe.MatchString(v) || searchSecretKVRe.MatchString(v)
}

// Class2PolicyRequest carries explicit authorization context for OPEN-013 gated Class-2 mutations.
type Class2PolicyRequest struct {
	Capability    string
	Action        string
	TenantRef     string
	EnvironmentID string
	ActorRef      string
	TargetRef     string
	CorrelationID string
}

// Class2PolicyPort is an explicit fail-closed OPEN-013 governance boundary. When nil or typed-nil,
// every Class-2 mutation (such as Case Result Linking) MUST fail closed.
type Class2PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req Class2PolicyRequest) (bool, string, error)
}

// TelemetryEnrichment stores versioned, provenance-attributed enrichment fields on a telemetry event.
type TelemetryEnrichment struct {
	Producer  string            `json:"producer"`
	Version   string            `json:"version"`
	Freshness string            `json:"freshness"`
	Values    map[string]string `json:"values,omitempty"`
}

// TelemetryRecord is an immutable canonical telemetry record scoped strictly by
// (TenantRef, EnvironmentRef, Source, EventRef).
type TelemetryRecord struct {
	EventRef            string                `json:"event_ref"`
	TenantRef           string                `json:"tenant_ref"`
	EnvironmentRef      string                `json:"environment_ref"`
	Source              string                `json:"source"`
	DataSourceRef       string                `json:"data_source_ref,omitempty"`
	SourceKind          string                `json:"source_kind,omitempty"`
	ParserRef           string                `json:"parser_ref,omitempty"`
	ParserVersion       string                `json:"parser_version,omitempty"`
	ParserStatus        string                `json:"parser_status,omitempty"`
	OccurredAt          time.Time             `json:"occurred_at"`
	IngestedAt          time.Time             `json:"ingested_at"`
	SourceFields        map[string]string     `json:"source_fields,omitempty"`
	NormalizedFields    map[string]string     `json:"normalized_fields,omitempty"`
	MissingFields       []string              `json:"missing_fields,omitempty"`
	RawPayload          []byte                `json:"raw_payload,omitempty"`
	RenderedPayload     []byte                `json:"rendered_payload,omitempty"`
	RawDerivedSensitive map[string]string     `json:"raw_derived_sensitive,omitempty"`
	Enrichments         []TelemetryEnrichment `json:"enrichments,omitempty"`
}

// Clone returns an isolated deep copy of r.
func (r TelemetryRecord) Clone() TelemetryRecord {
	r.SourceFields = cloneStringMapLocal(r.SourceFields)
	r.NormalizedFields = cloneStringMapLocal(r.NormalizedFields)
	r.MissingFields = append([]string(nil), r.MissingFields...)
	r.RawPayload = append([]byte(nil), r.RawPayload...)
	r.RenderedPayload = append([]byte(nil), r.RenderedPayload...)
	r.RawDerivedSensitive = cloneStringMapLocal(r.RawDerivedSensitive)
	if len(r.Enrichments) > 0 {
		out := make([]TelemetryEnrichment, len(r.Enrichments))
		for i, e := range r.Enrichments {
			e.Values = cloneStringMapLocal(e.Values)
			out[i] = e
		}
		r.Enrichments = out
	}
	return r
}

// SourceFreshness models per-source operational availability and freshness for CAP-INV-002.
type SourceFreshness struct {
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref,omitempty"`
	Source         string    `json:"source"`
	Available      bool      `json:"available"`
	Stale          bool      `json:"stale"`
	CheckedAt      time.Time `json:"checked_at"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	FailureCode    string    `json:"failure_code,omitempty"`
}

// TelemetryEventStore is the dialect-neutral durable storage contract for immutable telemetry records
// and per-source freshness status.
type TelemetryEventStore interface {
	PutEvent(ctx context.Context, rec TelemetryRecord) error
	GetEvent(ctx context.Context, tenantRef, envRef, source, eventRef string) (TelemetryRecord, error)
	QueryEvents(ctx context.Context, tenantRef, envRef string, sources []string, start, end time.Time) ([]TelemetryRecord, error)
	SetSourceFreshness(ctx context.Context, status SourceFreshness) error
	GetSourceFreshness(ctx context.Context, tenantRef, envRef, source string) (SourceFreshness, bool, error)
}

type telemetryKey struct {
	tenantRef string
	envRef    string
	source    string
	eventRef  string
}

type freshnessKey struct {
	tenantRef string
	envRef    string
	source    string
}

// InMemoryTelemetryEventStore is a thread-safe in-memory TelemetryEventStore with strict
// composite tenant/environment/source isolation and immutability guarantees.
type InMemoryTelemetryEventStore struct {
	mu        sync.RWMutex
	events    map[telemetryKey]TelemetryRecord
	freshness map[freshnessKey]SourceFreshness
	onCommit  func([]TelemetryRecord, []SourceFreshness) error
}

// NewInMemoryTelemetryEventStore constructs an empty InMemoryTelemetryEventStore.
func NewInMemoryTelemetryEventStore() *InMemoryTelemetryEventStore {
	return &InMemoryTelemetryEventStore{
		events:    make(map[telemetryKey]TelemetryRecord),
		freshness: make(map[freshnessKey]SourceFreshness),
	}
}

func validateTelemetryRecord(rec TelemetryRecord) error {
	if strings.TrimSpace(rec.TenantRef) == "" || rec.TenantRef != strings.TrimSpace(rec.TenantRef) || isWildcardScope(rec.TenantRef) || !validOpaqueReference(rec.TenantRef) {
		return fmt.Errorf("%w: invalid tenant_ref", ErrInvalidIdentity)
	}
	if strings.TrimSpace(rec.EnvironmentRef) == "" || rec.EnvironmentRef != strings.TrimSpace(rec.EnvironmentRef) || isWildcardScope(rec.EnvironmentRef) || !validOpaqueReference(rec.EnvironmentRef) {
		return fmt.Errorf("%w: invalid environment_ref", ErrInvalidIdentity)
	}
	if strings.TrimSpace(rec.Source) == "" || isWildcardScope(rec.Source) || !validOpaqueReference(rec.Source) {
		return fmt.Errorf("%w: invalid source", ErrInvalidIdentity)
	}
	if !validOpaqueReference(rec.EventRef) || isWildcardScope(rec.EventRef) {
		return fmt.Errorf("%w: invalid event_ref", ErrInvalidIdentity)
	}
	if rec.OccurredAt.IsZero() || rec.IngestedAt.IsZero() {
		return fmt.Errorf("%w: occurred_at and ingested_at are required", ErrInvalidIdentity)
	}
	for _, e := range rec.Enrichments {
		if strings.TrimSpace(e.Producer) == "" || strings.TrimSpace(e.Version) == "" || strings.TrimSpace(e.Freshness) == "" {
			return fmt.Errorf("%w: invalid enrichment provenance", ErrInvalidIdentity)
		}
	}
	return nil
}

func validateSourceFreshness(st SourceFreshness) error {
	if strings.TrimSpace(st.TenantRef) == "" || isWildcardScope(st.TenantRef) || !validOpaqueReference(st.TenantRef) {
		return fmt.Errorf("%w: invalid freshness tenant_ref", ErrInvalidIdentity)
	}
	if st.EnvironmentRef != "" && (isWildcardScope(st.EnvironmentRef) || !validOpaqueReference(st.EnvironmentRef)) {
		return fmt.Errorf("%w: invalid freshness environment_ref", ErrInvalidIdentity)
	}
	if strings.TrimSpace(st.Source) == "" || isWildcardScope(st.Source) || !validOpaqueReference(st.Source) {
		return fmt.Errorf("%w: invalid freshness source", ErrInvalidIdentity)
	}
	if st.CheckedAt.IsZero() {
		return fmt.Errorf("%w: freshness checked_at required", ErrInvalidIdentity)
	}
	if !st.Available && !validOpaqueReference(st.FailureCode) {
		return fmt.Errorf("%w: unavailable source requires valid failure_code", ErrInvalidIdentity)
	}
	return nil
}

func (s *InMemoryTelemetryEventStore) snapshotLocked() ([]TelemetryRecord, []SourceFreshness) {
	evs := make([]TelemetryRecord, 0, len(s.events))
	for _, r := range s.events {
		evs = append(evs, r.Clone())
	}
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].TenantRef != evs[j].TenantRef {
			return evs[i].TenantRef < evs[j].TenantRef
		}
		if evs[i].EnvironmentRef != evs[j].EnvironmentRef {
			return evs[i].EnvironmentRef < evs[j].EnvironmentRef
		}
		if evs[i].Source != evs[j].Source {
			return evs[i].Source < evs[j].Source
		}
		return evs[i].EventRef < evs[j].EventRef
	})
	frs := make([]SourceFreshness, 0, len(s.freshness))
	for _, f := range s.freshness {
		frs = append(frs, f)
	}
	sort.Slice(frs, func(i, j int) bool {
		if frs[i].TenantRef != frs[j].TenantRef {
			return frs[i].TenantRef < frs[j].TenantRef
		}
		if frs[i].EnvironmentRef != frs[j].EnvironmentRef {
			return frs[i].EnvironmentRef < frs[j].EnvironmentRef
		}
		return frs[i].Source < frs[j].Source
	})
	return evs, frs
}

func (s *InMemoryTelemetryEventStore) PutEvent(ctx context.Context, rec TelemetryRecord) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateTelemetryRecord(rec); err != nil {
		return err
	}
	key := telemetryKey{tenantRef: rec.TenantRef, envRef: rec.EnvironmentRef, source: rec.Source, eventRef: rec.EventRef}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		s.events = make(map[telemetryKey]TelemetryRecord)
	}
	if _, exists := s.events[key]; exists {
		return ErrTelemetryImmutable
	}
	stored := rec.Clone()
	stored.OccurredAt = stored.OccurredAt.UTC()
	stored.IngestedAt = stored.IngestedAt.UTC()
	s.events[key] = stored
	if s.onCommit != nil {
		evs, frs := s.snapshotLocked()
		if err := s.onCommit(evs, frs); err != nil {
			delete(s.events, key)
			return fmt.Errorf("%w: persist telemetry event: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

func (s *InMemoryTelemetryEventStore) GetEvent(ctx context.Context, tenantRef, envRef, source, eventRef string) (TelemetryRecord, error) {
	if s == nil {
		return TelemetryRecord{}, ErrInvalidStore
	}
	if ctx == nil {
		return TelemetryRecord{}, context.Canceled
	}
	if ctx.Err() != nil {
		return TelemetryRecord{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) ||
		!validOpaqueReference(source) || isWildcardScope(source) ||
		!validOpaqueReference(eventRef) {
		return TelemetryRecord{}, ErrTelemetryEventNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.events[telemetryKey{tenantRef: tenantRef, envRef: envRef, source: source, eventRef: eventRef}]
	if !ok {
		return TelemetryRecord{}, ErrTelemetryEventNotFound
	}
	return rec.Clone(), nil
}

func (s *InMemoryTelemetryEventStore) QueryEvents(ctx context.Context, tenantRef, envRef string, sources []string, start, end time.Time) ([]TelemetryRecord, error) {
	if s == nil {
		return nil, ErrInvalidStore
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) ||
		len(sources) == 0 || !start.Before(end) {
		return nil, ErrInvalidIdentity
	}
	srcSet := make(map[string]bool, len(sources))
	for _, src := range sources {
		if !validOpaqueReference(src) || isWildcardScope(src) {
			return nil, ErrInvalidIdentity
		}
		srcSet[src] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]TelemetryRecord, 0)
	for _, rec := range s.events {
		if rec.TenantRef != tenantRef || rec.EnvironmentRef != envRef || !srcSet[rec.Source] {
			continue
		}
		if rec.OccurredAt.Before(start) || !rec.OccurredAt.Before(end) {
			continue
		}
		out = append(out, rec.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].OccurredAt.Before(out[j].OccurredAt)
		}
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].EventRef < out[j].EventRef
	})
	return out, nil
}

func (s *InMemoryTelemetryEventStore) SetSourceFreshness(ctx context.Context, status SourceFreshness) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSourceFreshness(status); err != nil {
		return err
	}
	status.CheckedAt = status.CheckedAt.UTC()
	if !status.ExpiresAt.IsZero() {
		status.ExpiresAt = status.ExpiresAt.UTC()
	}
	key := freshnessKey{tenantRef: status.TenantRef, envRef: status.EnvironmentRef, source: status.Source}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.freshness == nil {
		s.freshness = make(map[freshnessKey]SourceFreshness)
	}
	prev, hadPrev := s.freshness[key]
	s.freshness[key] = status
	if s.onCommit != nil {
		evs, frs := s.snapshotLocked()
		if err := s.onCommit(evs, frs); err != nil {
			if hadPrev {
				s.freshness[key] = prev
			} else {
				delete(s.freshness, key)
			}
			return fmt.Errorf("%w: persist source freshness: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

func (s *InMemoryTelemetryEventStore) GetSourceFreshness(ctx context.Context, tenantRef, envRef, source string) (SourceFreshness, bool, error) {
	if s == nil {
		return SourceFreshness{}, false, ErrInvalidStore
	}
	if ctx == nil {
		return SourceFreshness{}, false, context.Canceled
	}
	if ctx.Err() != nil {
		return SourceFreshness{}, false, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if st, ok := s.freshness[freshnessKey{tenantRef: tenantRef, envRef: envRef, source: source}]; ok {
		return st, true, nil
	}
	if st, ok := s.freshness[freshnessKey{tenantRef: tenantRef, envRef: "", source: source}]; ok {
		return st, true, nil
	}
	return SourceFreshness{}, false, nil
}

// FileTelemetryEventStore persists TelemetryEventStore state durably with cross-instance
// file locking (Option A: reload-before-read, reload-before-write, 0600 + dir fsync).
type FileTelemetryEventStore struct {
	*InMemoryTelemetryEventStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

type telemetrySnapshot struct {
	SchemaVersion int               `json:"schema_version"`
	Events        []TelemetryRecord `json:"events"`
	Freshness     []SourceFreshness `json:"freshness,omitempty"`
}

func (s *FileTelemetryEventStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxSnapshotBytes
}

// NewFileTelemetryEventStore opens or initializes a multi-instance durable JSON telemetry event store.
func NewFileTelemetryEventStore(path string) (*FileTelemetryEventStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute telemetry snapshot path required", ErrInvalidStore)
	}
	mem := NewInMemoryTelemetryEventStore()
	store := &FileTelemetryEventStore{InMemoryTelemetryEventStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireEventSearchFileLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: acquire telemetry lock: %v", ErrInvalidStore, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileTelemetryEventStore) reloadLocked() error {
	raw, exists, err := readBoundedRegularSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.InMemoryTelemetryEventStore.mu.Lock()
		s.InMemoryTelemetryEventStore.events = make(map[telemetryKey]TelemetryRecord)
		s.InMemoryTelemetryEventStore.freshness = make(map[freshnessKey]SourceFreshness)
		s.InMemoryTelemetryEventStore.mu.Unlock()
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated telemetry snapshot", ErrInvalidStore)
	}
	var snap telemetrySnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode telemetry snapshot: %v", ErrInvalidStore, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing telemetry snapshot data", ErrInvalidStore)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported telemetry schema version %d", ErrInvalidStore, snap.SchemaVersion)
	}
	loadedEvents := make(map[telemetryKey]TelemetryRecord, len(snap.Events))
	for _, ev := range snap.Events {
		if err := validateTelemetryRecord(ev); err != nil {
			return fmt.Errorf("%w: invalid persisted telemetry event: %v", ErrInvalidStore, err)
		}
		k := telemetryKey{tenantRef: ev.TenantRef, envRef: ev.EnvironmentRef, source: ev.Source, eventRef: ev.EventRef}
		if _, dup := loadedEvents[k]; dup {
			return fmt.Errorf("%w: duplicate persisted telemetry event %s", ErrInvalidStore, ev.EventRef)
		}
		loadedEvents[k] = ev.Clone()
	}
	loadedFresh := make(map[freshnessKey]SourceFreshness, len(snap.Freshness))
	for _, fr := range snap.Freshness {
		if err := validateSourceFreshness(fr); err != nil {
			return fmt.Errorf("%w: invalid persisted freshness: %v", ErrInvalidStore, err)
		}
		k := freshnessKey{tenantRef: fr.TenantRef, envRef: fr.EnvironmentRef, source: fr.Source}
		if _, dup := loadedFresh[k]; dup {
			return fmt.Errorf("%w: duplicate persisted freshness %s", ErrInvalidStore, fr.Source)
		}
		loadedFresh[k] = fr
	}
	s.InMemoryTelemetryEventStore.mu.Lock()
	s.InMemoryTelemetryEventStore.events = loadedEvents
	s.InMemoryTelemetryEventStore.freshness = loadedFresh
	s.InMemoryTelemetryEventStore.mu.Unlock()
	return nil
}

func (s *FileTelemetryEventStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemoryTelemetryEventStore == nil {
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

func (s *FileTelemetryEventStore) PutEvent(ctx context.Context, rec TelemetryRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryTelemetryEventStore.PutEvent(ctx, rec) })
}

func (s *FileTelemetryEventStore) GetEvent(ctx context.Context, tenantRef, envRef, source, eventRef string) (TelemetryRecord, error) {
	var out TelemetryRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryTelemetryEventStore.GetEvent(ctx, tenantRef, envRef, source, eventRef)
		return e
	})
	return out, err
}

func (s *FileTelemetryEventStore) QueryEvents(ctx context.Context, tenantRef, envRef string, sources []string, start, end time.Time) ([]TelemetryRecord, error) {
	var out []TelemetryRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryTelemetryEventStore.QueryEvents(ctx, tenantRef, envRef, sources, start, end)
		return e
	})
	return out, err
}

func (s *FileTelemetryEventStore) SetSourceFreshness(ctx context.Context, status SourceFreshness) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryTelemetryEventStore.SetSourceFreshness(ctx, status) })
}

func (s *FileTelemetryEventStore) GetSourceFreshness(ctx context.Context, tenantRef, envRef, source string) (SourceFreshness, bool, error) {
	var out SourceFreshness
	var ok bool
	err := s.withFileLock(ctx, func() error {
		var e error
		out, ok, e = s.InMemoryTelemetryEventStore.GetSourceFreshness(ctx, tenantRef, envRef, source)
		return e
	})
	return out, ok, err
}

func (s *FileTelemetryEventStore) writeSnapshotAtomic(events []TelemetryRecord, freshness []SourceFreshness) error {
	return writeBoundedRegularSnapshot(s.path, ".telemetry-*.tmp", telemetrySnapshot{
		SchemaVersion: 1,
		Events:        events,
		Freshness:     freshness,
	}, s.snapshotLimit())
}

// -------------------------------------------------------------------------
// Append-Only Query Execution Record & Result Store (CAP-INV-002)
// -------------------------------------------------------------------------

// TabularRow is a permission-filtered row returned from a completed or partial Search Job.
type TabularRow struct {
	EventRef        string            `json:"event_ref"`
	Source          string            `json:"source"`
	OccurredAt      time.Time         `json:"occurred_at"`
	IngestedAt      time.Time         `json:"ingested_at"`
	Fields          map[string]string `json:"fields,omitempty"`
	RenderedSummary string            `json:"rendered_summary,omitempty"`
	RawPayload      string            `json:"raw_payload,omitempty"`
}

// AggregateBucket represents a deterministic group-by count across authorized query hits.
type AggregateBucket struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

// QueryExecutionRecord preserves append-only provenance, per-source freshness, matched refs,
// and expiry metadata for an executed Search Job run.
type QueryExecutionRecord struct {
	RunID            string            `json:"run_id"`
	TenantRef        string            `json:"tenant_ref"`
	EnvironmentRef   string            `json:"environment_ref"`
	QueryText        string            `json:"query_text"`
	QueryVersion     string            `json:"query_version"`
	CorrelationID    string            `json:"correlation_id"`
	TimeStart        time.Time         `json:"time_start"`
	TimeEnd          time.Time         `json:"time_end"`
	RequestedSources []string          `json:"requested_sources"`
	CompletedSources []string          `json:"completed_sources,omitempty"`
	FailedSources    []SourceFailure   `json:"failed_sources,omitempty"`
	SourceFreshness  []SourceFreshness `json:"source_freshness,omitempty"`
	ResultRefs       []ResultReference `json:"result_refs,omitempty"`
	ExecutedAt       time.Time         `json:"executed_at"`
	ExpiresAt        time.Time         `json:"expires_at"`
}

func (r QueryExecutionRecord) Clone() QueryExecutionRecord {
	r.RequestedSources = append([]string(nil), r.RequestedSources...)
	r.CompletedSources = append([]string(nil), r.CompletedSources...)
	r.FailedSources = append([]SourceFailure(nil), r.FailedSources...)
	r.SourceFreshness = append([]SourceFreshness(nil), r.SourceFreshness...)
	r.ResultRefs = append([]ResultReference(nil), r.ResultRefs...)
	return r
}

// QueryExecutionStore stores append-only execution records keyed by (TenantRef, RunID).
type QueryExecutionStore interface {
	SaveExecution(ctx context.Context, rec QueryExecutionRecord) error
	GetExecution(ctx context.Context, tenantRef, runID string) (QueryExecutionRecord, error)
	ListExecutions(ctx context.Context, tenantRef string) ([]QueryExecutionRecord, error)
}

type execKey struct {
	tenantRef string
	runID     string
}

type InMemoryQueryExecutionStore struct {
	mu       sync.RWMutex
	records  map[execKey]QueryExecutionRecord
	onCommit func([]QueryExecutionRecord) error
}

func NewInMemoryQueryExecutionStore() *InMemoryQueryExecutionStore {
	return &InMemoryQueryExecutionStore{records: make(map[execKey]QueryExecutionRecord)}
}

func validateExecutionRecord(rec QueryExecutionRecord) error {
	if !validOpaqueReference(rec.TenantRef) || isWildcardScope(rec.TenantRef) ||
		!validOpaqueReference(rec.EnvironmentRef) || isWildcardScope(rec.EnvironmentRef) ||
		!validOpaqueReference(rec.RunID) || !validOpaqueReference(rec.QueryVersion) ||
		!validOpaqueReference(rec.CorrelationID) || len(rec.RequestedSources) == 0 ||
		!rec.TimeStart.Before(rec.TimeEnd) || rec.ExecutedAt.IsZero() || rec.ExpiresAt.IsZero() {
		return ErrInvalidIdentity
	}
	return nil
}

func (s *InMemoryQueryExecutionStore) snapshotLocked() []QueryExecutionRecord {
	out := make([]QueryExecutionRecord, 0, len(s.records))
	for _, r := range s.records {
		out = append(out, r.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantRef != out[j].TenantRef {
			return out[i].TenantRef < out[j].TenantRef
		}
		if !out[i].ExecutedAt.Equal(out[j].ExecutedAt) {
			return out[i].ExecutedAt.Before(out[j].ExecutedAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return out
}

func (s *InMemoryQueryExecutionStore) SaveExecution(ctx context.Context, rec QueryExecutionRecord) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateExecutionRecord(rec); err != nil {
		return err
	}
	key := execKey{tenantRef: rec.TenantRef, runID: rec.RunID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[execKey]QueryExecutionRecord)
	}
	if _, dup := s.records[key]; dup {
		return ErrJobAlreadyExists
	}
	s.records[key] = rec.Clone()
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.records, key)
			return fmt.Errorf("%w: persist execution record: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

func (s *InMemoryQueryExecutionStore) GetExecution(ctx context.Context, tenantRef, runID string) (QueryExecutionRecord, error) {
	if s == nil {
		return QueryExecutionRecord{}, ErrInvalidStore
	}
	if ctx == nil {
		return QueryExecutionRecord{}, context.Canceled
	}
	if ctx.Err() != nil {
		return QueryExecutionRecord{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(runID) {
		return QueryExecutionRecord{}, ErrExecutionNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[execKey{tenantRef: tenantRef, runID: runID}]
	if !ok {
		return QueryExecutionRecord{}, ErrExecutionNotFound
	}
	return rec.Clone(), nil
}

func (s *InMemoryQueryExecutionStore) ListExecutions(ctx context.Context, tenantRef string) ([]QueryExecutionRecord, error) {
	if s == nil {
		return nil, ErrInvalidStore
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) {
		return nil, ErrInvalidIdentity
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]QueryExecutionRecord, 0)
	for _, r := range s.records {
		if r.TenantRef == tenantRef {
			out = append(out, r.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ExecutedAt.Equal(out[j].ExecutedAt) {
			return out[i].ExecutedAt.Before(out[j].ExecutedAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return out, nil
}

// FileQueryExecutionStore persists QueryExecutionRecord snapshots durably with cross-instance
// file locking (Option A: reload-before-read, reload-before-write, 0600 + dir fsync).
type FileQueryExecutionStore struct {
	*InMemoryQueryExecutionStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

type execSnapshot struct {
	SchemaVersion int                    `json:"schema_version"`
	Records       []QueryExecutionRecord `json:"records"`
}

func (s *FileQueryExecutionStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxSnapshotBytes
}

func NewFileQueryExecutionStore(path string) (*FileQueryExecutionStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute execution snapshot path required", ErrInvalidStore)
	}
	mem := NewInMemoryQueryExecutionStore()
	store := &FileQueryExecutionStore{InMemoryQueryExecutionStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireEventSearchFileLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: acquire execution lock: %v", ErrInvalidStore, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileQueryExecutionStore) reloadLocked() error {
	raw, exists, err := readBoundedRegularSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.InMemoryQueryExecutionStore.mu.Lock()
		s.InMemoryQueryExecutionStore.records = make(map[execKey]QueryExecutionRecord)
		s.InMemoryQueryExecutionStore.mu.Unlock()
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated execution snapshot", ErrInvalidStore)
	}
	var snap execSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode execution snapshot: %v", ErrInvalidStore, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing execution snapshot data", ErrInvalidStore)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported execution schema version %d", ErrInvalidStore, snap.SchemaVersion)
	}
	loaded := make(map[execKey]QueryExecutionRecord, len(snap.Records))
	for _, r := range snap.Records {
		if err := validateExecutionRecord(r); err != nil {
			return fmt.Errorf("%w: invalid persisted execution record: %v", ErrInvalidStore, err)
		}
		k := execKey{tenantRef: r.TenantRef, runID: r.RunID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate persisted execution record %s", ErrInvalidStore, r.RunID)
		}
		loaded[k] = r.Clone()
	}
	s.InMemoryQueryExecutionStore.mu.Lock()
	s.InMemoryQueryExecutionStore.records = loaded
	s.InMemoryQueryExecutionStore.mu.Unlock()
	return nil
}

func (s *FileQueryExecutionStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemoryQueryExecutionStore == nil {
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

func (s *FileQueryExecutionStore) SaveExecution(ctx context.Context, rec QueryExecutionRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryQueryExecutionStore.SaveExecution(ctx, rec) })
}

func (s *FileQueryExecutionStore) GetExecution(ctx context.Context, tenantRef, runID string) (QueryExecutionRecord, error) {
	var out QueryExecutionRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryQueryExecutionStore.GetExecution(ctx, tenantRef, runID)
		return e
	})
	return out, err
}

func (s *FileQueryExecutionStore) ListExecutions(ctx context.Context, tenantRef string) ([]QueryExecutionRecord, error) {
	var out []QueryExecutionRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryQueryExecutionStore.ListExecutions(ctx, tenantRef)
		return e
	})
	return out, err
}

func (s *FileQueryExecutionStore) writeSnapshotAtomic(records []QueryExecutionRecord) error {
	return writeBoundedRegularSnapshot(s.path, ".query-exec-*.tmp", execSnapshot{
		SchemaVersion: 1,
		Records:       records,
	}, s.snapshotLimit())
}

// -------------------------------------------------------------------------
// Dialect-Neutral DeterministicQueryBackend (implements Backend)
// -------------------------------------------------------------------------

// DeterministicQueryBackend implements Backend over a durable TelemetryEventStore without
// binding CMDR to a proprietary query dialect or third-party search engine. It enforces
// tenant/environment/source/time scoping, per-source partial failure & freshness reporting,
// and append-only execution record persistence.
type DeterministicQueryBackend struct {
	events    TelemetryEventStore
	execs     QueryExecutionStore
	now       func() time.Time
	resultTTL time.Duration
}

// NewDeterministicQueryBackend constructs a dialect-neutral query backend.
func NewDeterministicQueryBackend(events TelemetryEventStore, execs QueryExecutionStore) (*DeterministicQueryBackend, error) {
	if isNilInterface(events) {
		return nil, fmt.Errorf("%w: telemetry event store required", ErrInvalidStore)
	}
	if isNilInterface(execs) {
		execs = NewInMemoryQueryExecutionStore()
	}
	return &DeterministicQueryBackend{
		events:    events,
		execs:     execs,
		now:       func() time.Time { return time.Now().UTC() },
		resultTTL: defaultExecutionResultTTL,
	}, nil
}

// WithClock overrides the clock for deterministic testing.
func (b *DeterministicQueryBackend) WithClock(fn func() time.Time) *DeterministicQueryBackend {
	if fn != nil {
		b.now = fn
	}
	return b
}

// WithResultTTL configures the bounded result expiration TTL (capped at 24h).
func (b *DeterministicQueryBackend) WithResultTTL(ttl time.Duration) *DeterministicQueryBackend {
	if ttl > 0 && ttl <= maxExecutionResultTTL {
		b.resultTTL = ttl
	}
	return b
}

// ExecutionStore exposes the backing QueryExecutionStore for result retrieval and provenance audits.
func (b *DeterministicQueryBackend) ExecutionStore() QueryExecutionStore {
	if b == nil {
		return nil
	}
	return b.execs
}

// Execute implements Backend with strict tenant/env/source scoping, partial source failure
// preservation, per-source freshness evaluation, and dialect-neutral predicate matching.
func (b *DeterministicQueryBackend) Execute(ctx context.Context, req BackendRequest) (BackendResult, error) {
	if b == nil || isNilInterface(b.events) {
		return BackendResult{}, ErrInvalidStore
	}
	if ctx == nil {
		return BackendResult{}, context.Canceled
	}
	if ctx.Err() != nil {
		return BackendResult{}, ctx.Err()
	}
	if !validOpaqueReference(req.TenantRef) || isWildcardScope(req.TenantRef) ||
		!validOpaqueReference(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) ||
		len(req.Sources) == 0 || !req.TimeStart.Before(req.TimeEnd) {
		return BackendResult{}, ErrInvalidIdentity
	}
	if ContainsRawSecret(req.QueryText) {
		return BackendResult{}, ErrSecretMaterialDetected
	}
	predExpr, err := parseDialectNeutralExpr(req.QueryText)
	if err != nil {
		return BackendResult{}, err
	}

	// Deduplicate requested sources deterministically (P2-1) so repeated input sources
	// never produce duplicate CompletedSources/SourceFreshness entries.
	uniqueSources := make([]string, 0, len(req.Sources))
	seenSources := make(map[string]bool, len(req.Sources))
	for _, src := range req.Sources {
		if !seenSources[src] {
			seenSources[src] = true
			uniqueSources = append(uniqueSources, src)
		}
	}

	now := b.now().UTC()
	completedSources := make([]string, 0, len(uniqueSources))
	failedSources := make([]SourceFailure, 0)
	freshnessList := make([]SourceFreshness, 0, len(uniqueSources))

	for _, src := range uniqueSources {
		if ctx.Err() != nil {
			return BackendResult{}, ctx.Err()
		}
		fr, ok, fErr := b.events.GetSourceFreshness(ctx, req.TenantRef, req.EnvironmentRef, src)
		if fErr != nil {
			return BackendResult{}, fErr
		}
		if !ok {
			fr = SourceFreshness{
				TenantRef:      req.TenantRef,
				EnvironmentRef: req.EnvironmentRef,
				Source:         src,
				Available:      true,
				Stale:          false,
				CheckedAt:      now,
			}
		} else if !fr.ExpiresAt.IsZero() && !now.Before(fr.ExpiresAt) {
			fr.Stale = true
		}
		freshnessList = append(freshnessList, fr)
		if !fr.Available {
			code := fr.FailureCode
			if !validOpaqueReference(code) {
				code = "source-unavailable"
			}
			failedSources = append(failedSources, SourceFailure{Source: src, Code: code})
			continue
		}
		completedSources = append(completedSources, src)
	}

	refs := make([]ResultReference, 0)
	if len(completedSources) > 0 {
		records, qErr := b.events.QueryEvents(ctx, req.TenantRef, req.EnvironmentRef, completedSources, req.TimeStart, req.TimeEnd)
		if qErr != nil {
			return BackendResult{}, qErr
		}
		for _, rec := range records {
			if ctx.Err() != nil {
				return BackendResult{}, ctx.Err()
			}
			if matchDialectNeutralExpr(rec, predExpr) {
				refs = append(refs, ResultReference{Source: rec.Source, Ref: rec.EventRef})
			}
		}
	}

	sort.Strings(completedSources)
	sort.Slice(failedSources, func(i, j int) bool { return failedSources[i].Source < failedSources[j].Source })
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Source != refs[j].Source {
			return refs[i].Source < refs[j].Source
		}
		return refs[i].Ref < refs[j].Ref
	})

	ttl := b.resultTTL
	if ttl <= 0 || ttl > maxExecutionResultTTL {
		ttl = defaultExecutionResultTTL
	}
	if b.execs != nil && validOpaqueReference(req.RunID) {
		execRec := QueryExecutionRecord{
			RunID:            req.RunID,
			TenantRef:        req.TenantRef,
			EnvironmentRef:   req.EnvironmentRef,
			QueryText:        strings.TrimSpace(req.QueryText),
			QueryVersion:     req.QueryVersion,
			CorrelationID:    req.CorrelationID,
			TimeStart:        req.TimeStart.UTC(),
			TimeEnd:          req.TimeEnd.UTC(),
			RequestedSources: append([]string(nil), uniqueSources...),
			CompletedSources: append([]string(nil), completedSources...),
			FailedSources:    append([]SourceFailure(nil), failedSources...),
			SourceFreshness:  freshnessList,
			ResultRefs:       append([]ResultReference(nil), refs...),
			ExecutedAt:       now,
			ExpiresAt:        now.Add(ttl),
		}
		if err := b.execs.SaveExecution(ctx, execRec); err != nil {
			return BackendResult{}, err
		}
	}

	return BackendResult{
		TenantRef:        req.TenantRef,
		EnvironmentRef:   req.EnvironmentRef,
		CompletedSources: completedSources,
		ResultRefs:       refs,
		FailedSources:    failedSources,
	}, nil
}

// ResultQueryRequest retrieves permission-filtered tabular and aggregated results for an executed Search Job.
type ResultQueryRequest struct {
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	AuthorizedSources      []string
	Permissions            []string
	JobID                  string
	RawAccessAllowed       bool
	RenderedAccessAllowed  bool
	Offset                 int
	Limit                  int
	AggregateByField       string
}

// SearchResultsPage carries bounded tabular rows, aggregations, partial/freshness diagnostics,
// and explicit expired-result signaling without fabricating results.
type SearchResultsPage struct {
	JobID           string            `json:"job_id"`
	RunID           string            `json:"run_id"`
	JobState        JobState          `json:"job_state"`
	FunctionalState string            `json:"functional_state"`
	Expired         bool              `json:"expired"`
	TotalMatches    int               `json:"total_matches"`
	Offset          int               `json:"offset"`
	Limit           int               `json:"limit"`
	Rows            []TabularRow      `json:"rows"`
	Aggregations    []AggregateBucket `json:"aggregations,omitempty"`
	FailedSources   []SourceFailure   `json:"failed_sources,omitempty"`
	SourceFreshness []SourceFreshness `json:"source_freshness,omitempty"`
}

// QueryAuthorizedResults loads paginated tabular results & deterministic aggregations for a SearchJob
// while re-evaluating tenant, environment, source, permission, raw/rendered separation, and expiry TTL.
func QueryAuthorizedResults(
	ctx context.Context,
	jobs SearchJobStore,
	execs QueryExecutionStore,
	events TelemetryEventStore,
	now time.Time,
	req ResultQueryRequest,
) (SearchResultsPage, error) {
	if ctx == nil {
		return SearchResultsPage{}, context.Canceled
	}
	if ctx.Err() != nil {
		return SearchResultsPage{}, ctx.Err()
	}
	if isNilInterface(jobs) || isNilInterface(execs) || isNilInterface(events) {
		return SearchResultsPage{}, ErrInvalidStore
	}
	if !validOpaqueReference(req.TenantRef) || isWildcardScope(req.TenantRef) || containsWildcardScope(req.AuthorizedTenants) || !contains(req.AuthorizedTenants, req.TenantRef) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if !validOpaqueReference(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) || len(req.AuthorizedEnvironments) == 0 || containsWildcardScope(req.AuthorizedEnvironments) || !contains(req.AuthorizedEnvironments, req.EnvironmentRef) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	perms := stringSet(req.Permissions)
	if !perms[PermissionSearchJobRead] || !perms[PermissionTelemetryRead] {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if containsWildcardScope(req.AuthorizedSources) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	authSources := stringSet(req.AuthorizedSources)

	job, err := jobs.Get(ctx, req.TenantRef, req.JobID)
	if err != nil {
		return SearchResultsPage{}, err
	}
	if job.Provenance.EnvironmentRef != req.EnvironmentRef {
		return SearchResultsPage{}, ErrJobNotFound
	}
	if job.State != JobCompleted && job.State != JobPartial {
		return SearchResultsPage{}, ErrIllegalTransition
	}
	execRec, err := execs.GetExecution(ctx, req.TenantRef, job.RunID)
	if err != nil {
		return SearchResultsPage{}, err
	}
	if execRec.EnvironmentRef != req.EnvironmentRef {
		return SearchResultsPage{}, ErrExecutionNotFound
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !now.UTC().Before(execRec.ExpiresAt.UTC()) {
		return SearchResultsPage{
			JobID:           job.ID,
			RunID:           job.RunID,
			JobState:        job.State,
			FunctionalState: FunctionalJobStateExpired,
			Expired:         true,
			FailedSources:   filterFailuresByAuthorized(execRec.FailedSources, authSources),
			SourceFreshness: filterFreshnessByAuthorized(execRec.SourceFreshness, authSources),
		}, ErrResultsExpired
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultResultPageLimit
	}
	if limit > maxResultPageLimit {
		limit = maxResultPageLimit
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}

	// Re-authorize every matched source and load only permitted records (never leak revoked sources!).
	authorizedRecords := make([]TelemetryRecord, 0, len(execRec.ResultRefs))
	for _, ref := range execRec.ResultRefs {
		if !authSources[ref.Source] {
			continue
		}
		ev, gErr := events.GetEvent(ctx, req.TenantRef, req.EnvironmentRef, ref.Source, ref.Ref)
		if gErr != nil {
			continue
		}
		authorizedRecords = append(authorizedRecords, ev)
	}

	aggCounts := make(map[string]int)
	aggField := strings.TrimSpace(req.AggregateByField)
	if aggField != "" {
		for _, rec := range authorizedRecords {
			val := extractSafeFieldValue(rec, aggField)
			if val == "" {
				val = "(missing)"
			}
			aggCounts[val]++
		}
	}
	aggBuckets := make([]AggregateBucket, 0, len(aggCounts))
	for k, cnt := range aggCounts {
		aggBuckets = append(aggBuckets, AggregateBucket{Key: k, Count: cnt})
	}
	sort.Slice(aggBuckets, func(i, j int) bool {
		if aggBuckets[i].Count != aggBuckets[j].Count {
			return aggBuckets[i].Count > aggBuckets[j].Count
		}
		return aggBuckets[i].Key < aggBuckets[j].Key
	})

	rows := make([]TabularRow, 0)
	if offset < len(authorizedRecords) {
		endIdx := offset + limit
		if endIdx > len(authorizedRecords) {
			endIdx = len(authorizedRecords)
		}
		for _, rec := range authorizedRecords[offset:endIdx] {
			fields := make(map[string]string, len(rec.SourceFields)+len(rec.NormalizedFields))
			for k, v := range rec.SourceFields {
				fields[k] = v
			}
			for k, v := range rec.NormalizedFields {
				fields[k] = v
			}
			row := TabularRow{
				EventRef:   rec.EventRef,
				Source:     rec.Source,
				OccurredAt: rec.OccurredAt,
				IngestedAt: rec.IngestedAt,
				Fields:     fields,
			}
			if req.RenderedAccessAllowed && len(rec.RenderedPayload) > 0 && utf8.Valid(rec.RenderedPayload) {
				row.RenderedSummary = string(rec.RenderedPayload)
			}
			if req.RawAccessAllowed && len(rec.RawPayload) > 0 && utf8.Valid(rec.RawPayload) {
				row.RawPayload = string(rec.RawPayload)
			}
			rows = append(rows, row)
		}
	}

	return SearchResultsPage{
		JobID:           job.ID,
		RunID:           job.RunID,
		JobState:        job.State,
		FunctionalState: string(job.State),
		Expired:         false,
		TotalMatches:    len(authorizedRecords),
		Offset:          offset,
		Limit:           limit,
		Rows:            rows,
		Aggregations:    aggBuckets,
		FailedSources:   filterFailuresByAuthorized(execRec.FailedSources, authSources),
		SourceFreshness: filterFreshnessByAuthorized(execRec.SourceFreshness, authSources),
	}, nil
}

func filterFailuresByAuthorized(in []SourceFailure, auth map[string]bool) []SourceFailure {
	out := make([]SourceFailure, 0, len(in))
	for _, f := range in {
		if auth[f.Source] {
			out = append(out, f)
		}
	}
	return out
}

func filterFreshnessByAuthorized(in []SourceFreshness, auth map[string]bool) []SourceFreshness {
	out := make([]SourceFreshness, 0, len(in))
	for _, fr := range in {
		if auth[fr.Source] {
			out = append(out, fr)
		}
	}
	return out
}

// -------------------------------------------------------------------------
// Case Result Link Candidate Preparation (CAP-INV-002 + OPEN-013 + OPEN-014)
// -------------------------------------------------------------------------

// CaseResultLinkRequest prepares an audited link between selected Search Job results and a Case.
type CaseResultLinkRequest struct {
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	AuthorizedSources      []string
	Permissions            []string
	ActorRef               string
	JobID                  string
	CaseRef                string
	SelectedEventRefs      []string
	Rationale              string
	CorrelationID          string
}

// CaseResultLinkDraft is a provenance-preserving Case result link candidate.
// It NEVER modifies the source Telemetry Event and NEVER auto-creates an Artifact or Evidence (OPEN-014).
type CaseResultLinkDraft struct {
	DraftID             string            `json:"draft_id"`
	TenantRef           string            `json:"tenant_ref"`
	EnvironmentRef      string            `json:"environment_ref"`
	CaseRef             string            `json:"case_ref"`
	JobID               string            `json:"job_id"`
	RunID               string            `json:"run_id"`
	QueryVersion        string            `json:"query_version"`
	QueryText           string            `json:"query_text"`
	ActorRef            string            `json:"actor_ref"`
	Rationale           string            `json:"rationale"`
	CorrelationID       string            `json:"correlation_id"`
	SelectedResults     []ResultReference `json:"selected_results"`
	EventMutated        bool              `json:"event_mutated"`
	AutoCreatedArtifact bool              `json:"auto_created_artifact"`
	AutoCreatedEvidence bool              `json:"auto_created_evidence"`
}

// PrepareCaseResultLink validates authorization, OPEN-013 policy, job membership, and scope before
// producing a CaseResultLinkDraft. Fails closed when policy is nil (OPEN-013).
func PrepareCaseResultLink(
	ctx context.Context,
	jobs SearchJobStore,
	policy Class2PolicyPort,
	req CaseResultLinkRequest,
) (CaseResultLinkDraft, error) {
	if ctx == nil {
		return CaseResultLinkDraft{}, context.Canceled
	}
	if ctx.Err() != nil {
		return CaseResultLinkDraft{}, ctx.Err()
	}
	if isNilInterface(policy) {
		return CaseResultLinkDraft{}, fmt.Errorf("%w: %s", ErrPolicyRequired, ErrorCaseLinkOpenDecision)
	}
	if isNilInterface(jobs) {
		return CaseResultLinkDraft{}, ErrInvalidStore
	}
	if !validOpaqueReference(req.TenantRef) || isWildcardScope(req.TenantRef) || containsWildcardScope(req.AuthorizedTenants) || !contains(req.AuthorizedTenants, req.TenantRef) {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	if !validOpaqueReference(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) || len(req.AuthorizedEnvironments) == 0 || containsWildcardScope(req.AuthorizedEnvironments) || !contains(req.AuthorizedEnvironments, req.EnvironmentRef) {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	perms := stringSet(req.Permissions)
	if !perms[PermissionSearchJobRead] || !perms[PermissionTelemetryRead] || !perms[PermissionCaseManage] {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	if len(req.AuthorizedSources) == 0 || containsWildcardScope(req.AuthorizedSources) {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	authSources := stringSet(req.AuthorizedSources)
	if !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) || !validOpaqueReference(req.CaseRef) || isWildcardScope(req.CaseRef) || !validOpaqueReference(req.CorrelationID) {
		return CaseResultLinkDraft{}, ErrInvalidIdentity
	}
	if !validAuditContext(AuditContext{ActorRef: req.ActorRef, Rationale: req.Rationale}) || ContainsRawSecret(req.Rationale) {
		return CaseResultLinkDraft{}, ErrInvalidAuditContext
	}
	if len(req.SelectedEventRefs) == 0 {
		return CaseResultLinkDraft{}, ErrInvalidIdentity
	}

	allowed, _, pErr := policy.CheckClass2Authority(ctx, Class2PolicyRequest{
		Capability:    "CAP-INV-002",
		Action:        "search-result.case-link",
		TenantRef:     req.TenantRef,
		EnvironmentID: req.EnvironmentRef,
		ActorRef:      req.ActorRef,
		TargetRef:     req.CaseRef,
		CorrelationID: req.CorrelationID,
	})
	if pErr != nil || !allowed {
		return CaseResultLinkDraft{}, fmt.Errorf("%w: %s", ErrPolicyRequired, ErrorCaseLinkOpenDecision)
	}

	job, err := jobs.Get(ctx, req.TenantRef, req.JobID)
	if err != nil {
		return CaseResultLinkDraft{}, err
	}
	if job.Provenance.EnvironmentRef != req.EnvironmentRef {
		return CaseResultLinkDraft{}, ErrJobNotFound
	}
	if job.State != JobCompleted && job.State != JobPartial {
		return CaseResultLinkDraft{}, ErrIllegalTransition
	}
	refsByID := make(map[string][]ResultReference, len(job.ResultRefs))
	for _, r := range job.ResultRefs {
		refsByID[r.Ref] = append(refsByID[r.Ref], r)
	}
	selected := make([]ResultReference, 0, len(req.SelectedEventRefs))
	seen := make(map[string]bool, len(req.SelectedEventRefs))
	seenPairs := make(map[string]bool, len(req.SelectedEventRefs))
	for _, evID := range req.SelectedEventRefs {
		if !validOpaqueReference(evID) || seen[evID] {
			return CaseResultLinkDraft{}, ErrInvalidIdentity
		}
		candidates, ok := refsByID[evID]
		if !ok || len(candidates) == 0 {
			return CaseResultLinkDraft{}, ErrTelemetryEventNotFound
		}
		matchedAuthorized := false
		for _, ref := range candidates {
			if !authSources[ref.Source] {
				continue
			}
			pairKey := ref.Source + "\x00" + ref.Ref
			if !seenPairs[pairKey] {
				seenPairs[pairKey] = true
				selected = append(selected, ref)
			}
			matchedAuthorized = true
		}
		if !matchedAuthorized {
			return CaseResultLinkDraft{}, ErrOperationUnauthorized
		}
		seen[evID] = true
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Source != selected[j].Source {
			return selected[i].Source < selected[j].Source
		}
		return selected[i].Ref < selected[j].Ref
	})
	draftID, err := randomOpaqueID("caselink")
	if err != nil {
		return CaseResultLinkDraft{}, err
	}
	return CaseResultLinkDraft{
		DraftID:             draftID,
		TenantRef:           req.TenantRef,
		EnvironmentRef:      req.EnvironmentRef,
		CaseRef:             req.CaseRef,
		JobID:               job.ID,
		RunID:               job.RunID,
		QueryVersion:        job.Provenance.QueryVersion,
		QueryText:           job.Provenance.QueryText,
		ActorRef:            req.ActorRef,
		Rationale:           req.Rationale,
		CorrelationID:       req.CorrelationID,
		SelectedResults:     selected,
		EventMutated:        false,
		AutoCreatedArtifact: false,
		AutoCreatedEvidence: false,
	}, nil
}

// -------------------------------------------------------------------------
// Dialect-Neutral Predicate Evaluator & Bounded Snapshot Helpers
// -------------------------------------------------------------------------

type simplePredicate struct {
	field string
	op    string // "=", "!=", "~", "text"
	value string
}

// parseDialectNeutralClauses parses simple AND/OR separated predicates (e.g. "host=wkst-1 AND action=login")
type queryExprKind int

const (
	exprKindPred queryExprKind = iota
	exprKindAnd
	exprKindOr
)

type queryExpr struct {
	kind     queryExprKind
	children []queryExpr
	pred     simplePredicate
}

// parseDialectNeutralExpr parses dialect-neutral boolean expressions recursively (P1-6):
// OR -> AND -> parenthesized subexpression -> single predicate, strictly after ValidateQueryStructure passes.
func parseDialectNeutralExpr(query string) (queryExpr, error) {
	trimmed := strings.TrimSpace(query)
	if !ValidateQueryStructure(trimmed) {
		return queryExpr{}, ErrInvalidPredicate
	}
	return parseDialectNeutralExprInner(trimmed, 0)
}

func parseDialectNeutralExprInner(expr string, depth int) (queryExpr, error) {
	if depth > 32 {
		return queryExpr{}, ErrInvalidPredicate
	}
	s := stripOuterParens(strings.TrimSpace(expr))
	if s == "" {
		return queryExpr{}, ErrInvalidPredicate
	}
	orParts := splitTopLevelKeyword(s, "OR")
	if len(orParts) > 1 {
		children := make([]queryExpr, 0, len(orParts))
		for _, part := range orParts {
			child, err := parseDialectNeutralExprInner(part, depth+1)
			if err != nil {
				return queryExpr{}, err
			}
			children = append(children, child)
		}
		return queryExpr{kind: exprKindOr, children: children}, nil
	}
	andParts := splitTopLevelKeyword(s, "AND")
	if len(andParts) > 1 {
		children := make([]queryExpr, 0, len(andParts))
		for _, part := range andParts {
			child, err := parseDialectNeutralExprInner(part, depth+1)
			if err != nil {
				return queryExpr{}, err
			}
			children = append(children, child)
		}
		return queryExpr{kind: exprKindAnd, children: children}, nil
	}
	return queryExpr{kind: exprKindPred, pred: parseSinglePredicate(s)}, nil
}

func parseSinglePredicate(term string) simplePredicate {
	for _, op := range []string{"!=", "=", "~"} {
		if idx := indexOutsideQuotes(term, op); idx > 0 {
			field := strings.TrimSpace(term[:idx])
			val := unquoteSimple(strings.TrimSpace(term[idx+len(op):]))
			if field != "" {
				return simplePredicate{field: field, op: op, value: val}
			}
		}
	}
	return simplePredicate{op: "text", value: unquoteSimple(term)}
}

func matchDialectNeutralExpr(rec TelemetryRecord, expr queryExpr) bool {
	switch expr.kind {
	case exprKindOr:
		for _, child := range expr.children {
			if matchDialectNeutralExpr(rec, child) {
				return true
			}
		}
		return false
	case exprKindAnd:
		for _, child := range expr.children {
			if !matchDialectNeutralExpr(rec, child) {
				return false
			}
		}
		return len(expr.children) > 0
	default:
		return matchSinglePredicate(rec, expr.pred)
	}
}

func matchSinglePredicate(rec TelemetryRecord, p simplePredicate) bool {
	if p.op == "text" {
		needle := strings.ToLower(p.value)
		if strings.Contains(strings.ToLower(rec.EventRef), needle) || strings.Contains(strings.ToLower(rec.Source), needle) {
			return true
		}
		for _, m := range []map[string]string{rec.SourceFields, rec.NormalizedFields} {
			for k, v := range m {
				if strings.Contains(strings.ToLower(k), needle) || strings.Contains(strings.ToLower(v), needle) {
					return true
				}
			}
		}
		for _, e := range rec.Enrichments {
			for k, v := range e.Values {
				if strings.Contains(strings.ToLower(k), needle) || strings.Contains(strings.ToLower(v), needle) {
					return true
				}
			}
		}
		return false
	}
	actual := extractSafeFieldValue(rec, p.field)
	switch p.op {
	case "=":
		return strings.EqualFold(actual, p.value)
	case "!=":
		return !strings.EqualFold(actual, p.value)
	case "~":
		return strings.Contains(strings.ToLower(actual), strings.ToLower(p.value))
	default:
		return false
	}
}

// extractSafeFieldValue reads ONLY non-raw metadata, source/normalized, and enrichment fields.
// RawPayload and RawDerivedSensitive are never matched by unprivileged search predicates.
func extractSafeFieldValue(rec TelemetryRecord, field string) string {
	switch strings.ToLower(strings.TrimSpace(field)) {
	case "source":
		return rec.Source
	case "event_ref", "event.ref":
		return rec.EventRef
	case "data_source", "data_source_ref":
		return rec.DataSourceRef
	case "parser", "parser_ref":
		return rec.ParserRef
	}
	if v, ok := rec.NormalizedFields[field]; ok {
		return v
	}
	if v, ok := rec.SourceFields[field]; ok {
		return v
	}
	for _, e := range rec.Enrichments {
		if v, ok := e.Values[field]; ok {
			return v
		}
	}
	return ""
}

func splitTopLevelKeyword(s, kw string) []string {
	var parts []string
	var quote rune
	escaped := false
	depth := 0
	start := 0
	n := len(s)
	kLen := len(kw)
	for i := 0; i < n; i++ {
		c := rune(s[i])
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
		if depth == 0 && i+kLen <= n && strings.EqualFold(s[i:i+kLen], kw) {
			prevOK := i > 0 && unicode.IsSpace(rune(s[i-1]))
			nextOK := i+kLen < n && unicode.IsSpace(rune(s[i+kLen]))
			if prevOK && nextOK {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				i += kLen - 1
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func stripOuterParens(s string) string {
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		depth := 0
		wraps := true
		var quote byte
		escaped := false
		for i := 0; i < len(s)-1; i++ {
			c := s[i]
			if quote != 0 {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == quote {
					quote = 0
				}
				continue
			}
			if c == '\'' || c == '"' {
				quote = c
				continue
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
				if depth == 0 {
					wraps = false
					break
				}
			}
		}
		if !wraps || quote != 0 {
			break
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func indexOutsideQuotes(s, sub string) int {
	var quote rune
	escaped := false
	for i := 0; i <= len(s)-len(sub); i++ {
		c := rune(s[i])
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func unquoteSimple(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		quote := s[0]
		inner := s[1 : len(s)-1]
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) && (inner[i+1] == quote || inner[i+1] == '\\') {
				i++
				b.WriteByte(inner[i])
				continue
			}
			b.WriteByte(inner[i])
		}
		return b.String()
	}
	return s
}

func cloneStringMapLocal(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func readBoundedRegularSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: stat snapshot: %v", ErrInvalidStore, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: snapshot path must be a regular file", ErrInvalidStore)
	}
	f, err := os.Open(path) // #nosec G304 -- validated absolute regular-file snapshot path checked via Lstat + SameFile.
	if err != nil {
		return nil, false, fmt.Errorf("%w: open snapshot: %v", ErrInvalidStore, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, false, fmt.Errorf("%w: snapshot file identity mismatch", ErrInvalidStore)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w: read snapshot: %v", ErrInvalidStore, err)
	}
	if len(raw) > maxBytes {
		return nil, false, fmt.Errorf("%w: snapshot exceeds maximum size", ErrInvalidStore)
	}
	return raw, true, nil
}

func writeBoundedRegularSnapshot(path, tmpPattern string, v any, maxBytes int) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("snapshot target is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxBytes {
		return fmt.Errorf("serialized snapshot size %d exceeds maximum %d bytes", len(payload), maxBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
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
	return syncEventSearchDir(dir)
}
