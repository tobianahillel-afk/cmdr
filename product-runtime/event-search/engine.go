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
	ErrTelemetryEventNotFound  = errors.New("telemetry event not found")
	ErrTelemetryImmutable      = errors.New("telemetry event is immutable")
	ErrExecutionNotFound       = errors.New("query execution record not found")
	ErrResultsExpired          = errors.New("search job results expired")
	ErrPolicyRequired          = errors.New("open-013 class-2 policy authority required")
	ErrInvalidPredicate        = errors.New("invalid telemetry query predicate")
	ErrSecretMaterialDetected  = errors.New("raw secret material forbidden")
	ErrTelemetryStorageFailure = errors.New("telemetry storage failure")
	ErrTelemetryInfrastructure = errors.New("telemetry infrastructure failure")
	ErrTelemetryInvalidData    = errors.New("telemetry invalid data")
	ErrIncompleteResults       = errors.New("search results incomplete")
	ErrAmbiguousEventRef       = errors.New("ambiguous event reference across multiple sources")
)

// SourceFreshnessStatus represents explicit CAP-INV-002 per-source availability & freshness states (INV-S02).
type SourceFreshnessStatus string

const (
	FreshnessAvailable    SourceFreshnessStatus = "available"
	FreshnessFresh        SourceFreshnessStatus = "fresh"
	FreshnessStale        SourceFreshnessStatus = "stale"
	FreshnessUnknown      SourceFreshnessStatus = "unknown-freshness"
	FreshnessUnavailable  SourceFreshnessStatus = "unavailable"
	FreshnessReadFailed   SourceFreshnessStatus = "read-failed"
	FreshnessUnauthorized SourceFreshnessStatus = "unauthorized"
)

func validFreshnessStatus(s SourceFreshnessStatus) bool {
	switch s {
	case "", FreshnessAvailable, FreshnessFresh, FreshnessStale, FreshnessUnknown,
		FreshnessUnavailable, FreshnessReadFailed, FreshnessUnauthorized:
		return true
	default:
		return false
	}
}

// EventReadErrorKind classifies GetEvent / storage / auth failures distinctly without swallowing them (INV-S03).
type EventReadErrorKind string

const (
	EventReadNotFound         EventReadErrorKind = "not-found"
	EventReadPermissionDenied EventReadErrorKind = "permission-denied"
	EventReadExpired          EventReadErrorKind = "expired"
	EventReadCancelled        EventReadErrorKind = "cancelled"
	EventReadInfrastructure   EventReadErrorKind = "infrastructure"
	EventReadStorage          EventReadErrorKind = "storage"
	EventReadInvalidData      EventReadErrorKind = "invalid-data"
)

// ResultReadFailure records a typed, secret-safe per-event retrieval failure diagnostic (INV-S03).
type ResultReadFailure struct {
	Source   string             `json:"source"`
	EventRef string             `json:"event_ref,omitempty"`
	Kind     EventReadErrorKind `json:"kind"`
	Code     string             `json:"code"`
}

func classifyEventReadError(err error) EventReadErrorKind {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return EventReadCancelled
	case errors.Is(err, ErrOperationUnauthorized):
		return EventReadPermissionDenied
	case errors.Is(err, ErrResultsExpired):
		return EventReadExpired
	case errors.Is(err, ErrTelemetryEventNotFound):
		return EventReadNotFound
	case errors.Is(err, ErrInvalidStore), errors.Is(err, ErrTelemetryStorageFailure):
		return EventReadStorage
	case errors.Is(err, ErrInvalidIdentity), errors.Is(err, ErrTelemetryInvalidData):
		return EventReadInvalidData
	default:
		return EventReadInfrastructure
	}
}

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

// SourceFreshness models per-source operational availability and freshness for CAP-INV-002 (INV-S02).
type SourceFreshness struct {
	TenantRef      string                `json:"tenant_ref"`
	EnvironmentRef string                `json:"environment_ref,omitempty"`
	Source         string                `json:"source"`
	Status         SourceFreshnessStatus `json:"status,omitempty"`
	Available      bool                  `json:"available"`
	Stale          bool                  `json:"stale"`
	CheckedAt      time.Time             `json:"checked_at,omitempty"`
	ExpiresAt      time.Time             `json:"expires_at,omitempty"`
	FailureCode    string                `json:"failure_code,omitempty"`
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
	return validateSourceFreshnessMode(st, true)
}

func validateSourceFreshnessMode(st SourceFreshness, requireCheckedAt bool) error {
	if strings.TrimSpace(st.TenantRef) == "" || isWildcardScope(st.TenantRef) || !validOpaqueReference(st.TenantRef) {
		return fmt.Errorf("%w: invalid freshness tenant_ref", ErrInvalidIdentity)
	}
	if st.EnvironmentRef != "" && (isWildcardScope(st.EnvironmentRef) || !validOpaqueReference(st.EnvironmentRef)) {
		return fmt.Errorf("%w: invalid freshness environment_ref", ErrInvalidIdentity)
	}
	if strings.TrimSpace(st.Source) == "" || isWildcardScope(st.Source) || !validOpaqueReference(st.Source) {
		return fmt.Errorf("%w: invalid freshness source", ErrInvalidIdentity)
	}
	if !validFreshnessStatus(st.Status) {
		return fmt.Errorf("%w: invalid freshness status %q", ErrInvalidIdentity, st.Status)
	}
	if requireCheckedAt && st.CheckedAt.IsZero() {
		return fmt.Errorf("%w: freshness checked_at required", ErrInvalidIdentity)
	}
	if !requireCheckedAt && st.CheckedAt.IsZero() &&
		st.Status != FreshnessUnknown && st.Status != FreshnessReadFailed && st.Status != FreshnessUnauthorized {
		return fmt.Errorf("%w: freshness checked_at required for status %q", ErrInvalidIdentity, st.Status)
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
	TenantRef       string            `json:"tenant_ref,omitempty"`
	EnvironmentRef  string            `json:"environment_ref,omitempty"`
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
// and expiry metadata strictly bound to an executed Search Job run (INV-S10).
type QueryExecutionRecord struct {
	JobID            string            `json:"job_id,omitempty"`
	RunID            string            `json:"run_id"`
	TenantRef        string            `json:"tenant_ref"`
	EnvironmentRef   string            `json:"environment_ref"`
	QueryRef         string            `json:"query_ref,omitempty"`
	SavedAssetID     string            `json:"saved_asset_id,omitempty"`
	ActorRef         string            `json:"actor_ref,omitempty"`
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

// QueryExecutionStore stores execution records keyed by (TenantRef, RunID) with orphan cleanup support (INV-S10).
type QueryExecutionStore interface {
	SaveExecution(ctx context.Context, rec QueryExecutionRecord) error
	GetExecution(ctx context.Context, tenantRef, runID string) (QueryExecutionRecord, error)
	ListExecutions(ctx context.Context, tenantRef string) ([]QueryExecutionRecord, error)
	DeleteExecution(ctx context.Context, tenantRef, runID string) error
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
		!validOpaqueReference(rec.JobID) || isWildcardScope(rec.JobID) ||
		!validOpaqueReference(rec.RunID) || !validOpaqueReference(rec.QueryVersion) ||
		!validOpaqueReference(rec.CorrelationID) || len(rec.RequestedSources) == 0 ||
		!rec.TimeStart.Before(rec.TimeEnd) || rec.ExecutedAt.IsZero() || rec.ExpiresAt.IsZero() {
		return ErrInvalidIdentity
	}
	if !rec.ExpiresAt.After(rec.ExecutedAt) || rec.ExpiresAt.Sub(rec.ExecutedAt) > maxExecutionResultTTL {
		return ErrInvalidIdentity
	}
	if strings.TrimSpace(rec.QueryText) == "" || strings.TrimSpace(rec.QueryText) != rec.QueryText ||
		ContainsRawSecret(rec.QueryText) || !ValidateQueryStructure(rec.QueryText) {
		return ErrInvalidIdentity
	}
	if rec.QueryRef != "" && (!validOpaqueReference(rec.QueryRef) || isWildcardScope(rec.QueryRef)) {
		return ErrInvalidIdentity
	}
	if rec.SavedAssetID != "" && (!validOpaqueReference(rec.SavedAssetID) || isWildcardScope(rec.SavedAssetID)) {
		return ErrInvalidIdentity
	}
	if rec.ActorRef != "" && (!validOpaqueReference(rec.ActorRef) || isWildcardScope(rec.ActorRef)) {
		return ErrInvalidIdentity
	}
	reqSet := make(map[string]bool, len(rec.RequestedSources))
	for _, s := range rec.RequestedSources {
		if !validOpaqueReference(s) || isWildcardScope(s) || reqSet[s] {
			return ErrInvalidIdentity
		}
		reqSet[s] = true
	}
	compSet := make(map[string]bool, len(rec.CompletedSources))
	for _, s := range rec.CompletedSources {
		if !reqSet[s] || compSet[s] {
			return ErrInvalidIdentity
		}
		compSet[s] = true
	}
	failSet := make(map[string]bool, len(rec.FailedSources))
	for _, f := range rec.FailedSources {
		if !reqSet[f.Source] || compSet[f.Source] || failSet[f.Source] || !validOpaqueReference(f.Code) {
			return ErrInvalidIdentity
		}
		failSet[f.Source] = true
	}
	if len(compSet)+len(failSet) != len(reqSet) {
		return ErrInvalidIdentity
	}
	seenRefs := make(map[ResultReference]bool, len(rec.ResultRefs))
	for _, r := range rec.ResultRefs {
		if !compSet[r.Source] || !validOpaqueReference(r.Ref) || seenRefs[r] {
			return ErrInvalidIdentity
		}
		seenRefs[r] = true
	}
	seenFresh := make(map[string]bool, len(rec.SourceFreshness))
	for _, fr := range rec.SourceFreshness {
		if err := validateSourceFreshnessMode(fr, false); err != nil {
			return ErrInvalidIdentity
		}
		if fr.TenantRef != rec.TenantRef || (fr.EnvironmentRef != "" && fr.EnvironmentRef != rec.EnvironmentRef) ||
			!reqSet[fr.Source] || seenFresh[fr.Source] {
			return ErrInvalidIdentity
		}
		seenFresh[fr.Source] = true
	}
	return nil
}

// ValidateExecutionBinding verifies full cryptographic/structural alignment between a canonical
// SearchJob and its QueryExecutionRecord (INV-S10 / INV-S06). Fails closed on any mismatch.
func ValidateExecutionBinding(job SearchJob, rec QueryExecutionRecord) error {
	if err := validateJobIdentity(job); err != nil {
		return err
	}
	if err := validateExecutionRecord(rec); err != nil {
		return err
	}
	if rec.JobID != job.ID ||
		rec.RunID != job.RunID ||
		rec.TenantRef != job.Provenance.TenantRef ||
		rec.EnvironmentRef != job.Provenance.EnvironmentRef ||
		rec.QueryText != job.Provenance.QueryText ||
		rec.QueryVersion != job.Provenance.QueryVersion ||
		rec.CorrelationID != job.Provenance.CorrelationID ||
		!rec.TimeStart.Equal(job.Provenance.TimeStart) ||
		!rec.TimeEnd.Equal(job.Provenance.TimeEnd) {
		return ErrInvalidIdentity
	}
	if rec.QueryRef != job.Provenance.QueryRef {
		return ErrInvalidIdentity
	}
	if rec.SavedAssetID != job.Provenance.SavedAssetID {
		return ErrInvalidIdentity
	}
	if job.Provenance.ActorRef != "" && rec.ActorRef != job.Provenance.ActorRef {
		return ErrInvalidIdentity
	}
	jobReq := uniqueSortedStrings(job.Provenance.Sources)
	recReq := uniqueSortedStrings(rec.RequestedSources)
	if !equalStringSlices(jobReq, recReq) {
		return ErrInvalidIdentity
	}
	if !equalSourceFailures(job.FailedSources, rec.FailedSources) {
		return ErrInvalidIdentity
	}
	if !equalResultReferences(job.ResultRefs, rec.ResultRefs) {
		return ErrInvalidIdentity
	}
	switch job.State {
	case JobCompleted:
		if len(rec.FailedSources) != 0 || len(rec.CompletedSources) != len(rec.RequestedSources) {
			return ErrInvalidIdentity
		}
	case JobPartial:
		if len(rec.FailedSources) == 0 || len(rec.CompletedSources) == 0 {
			return ErrInvalidIdentity
		}
	default:
		return ErrIllegalTransition
	}
	return nil
}

func uniqueSortedStrings(in []string) []string {
	set := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !set[s] {
			set[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalSourceFailures(a, b []SourceFailure) bool {
	if len(a) != len(b) {
		return false
	}
	ca := append([]SourceFailure(nil), a...)
	cb := append([]SourceFailure(nil), b...)
	sort.Slice(ca, func(i, j int) bool {
		if ca[i].Source != ca[j].Source {
			return ca[i].Source < ca[j].Source
		}
		return ca[i].Code < ca[j].Code
	})
	sort.Slice(cb, func(i, j int) bool {
		if cb[i].Source != cb[j].Source {
			return cb[i].Source < cb[j].Source
		}
		return cb[i].Code < cb[j].Code
	})
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
}

func equalResultReferences(a, b []ResultReference) bool {
	if len(a) != len(b) {
		return false
	}
	ca := append([]ResultReference(nil), a...)
	cb := append([]ResultReference(nil), b...)
	sort.Slice(ca, func(i, j int) bool {
		if ca[i].Source != ca[j].Source {
			return ca[i].Source < ca[j].Source
		}
		return ca[i].Ref < ca[j].Ref
	})
	sort.Slice(cb, func(i, j int) bool {
		if cb[i].Source != cb[j].Source {
			return cb[i].Source < cb[j].Source
		}
		return cb[i].Ref < cb[j].Ref
	})
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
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

// DeleteExecution removes an uncommitted/orphaned execution record cleanly (INV-S10).
func (s *InMemoryQueryExecutionStore) DeleteExecution(ctx context.Context, tenantRef, runID string) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(runID) {
		return nil
	}
	key := execKey{tenantRef: tenantRef, runID: runID}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, exists := s.records[key]
	if !exists {
		return nil
	}
	delete(s.records, key)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			s.records[key] = prev
			return fmt.Errorf("%w: delete execution record: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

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

func (s *FileQueryExecutionStore) DeleteExecution(ctx context.Context, tenantRef, runID string) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryQueryExecutionStore.DeleteExecution(ctx, tenantRef, runID) })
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
	mu         sync.RWMutex
	events     TelemetryEventStore
	execs      QueryExecutionStore
	readPolicy TelemetryReadPolicy
	now        func() time.Time
	resultTTL  time.Duration
}

// WithReadPolicy attaches a canonical TelemetryReadPolicy so search predicate matching
// enforces identical field-redaction and per-source read boundaries as result projection (INV-S01).
func (b *DeterministicQueryBackend) WithReadPolicy(policy TelemetryReadPolicy) *DeterministicQueryBackend {
	if b != nil && !isNilInterface(policy) {
		b.mu.Lock()
		b.readPolicy = policy
		b.mu.Unlock()
	}
	return b
}

func (b *DeterministicQueryBackend) currentReadPolicy() TelemetryReadPolicy {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	rp := b.readPolicy
	b.mu.RUnlock()
	return rp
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
	refs := make([]ResultReference, 0)

	// INV-S02: Query freshness and telemetry events per source so a single source error never
	// discards healthy source results, and missing freshness metadata is reported explicitly as
	// FreshnessUnknown (zero CheckedAt) instead of fabricated Fresh/Available.
	for _, src := range uniqueSources {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return BackendResult{}, ctx.Err()
			}
			// Preserve already-completed sources on partial deadline expiry.
			failedSources = append(failedSources, SourceFailure{Source: src, Code: "context-deadline"})
			freshnessList = append(freshnessList, SourceFreshness{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
				Status: FreshnessReadFailed, Available: false, FailureCode: "context-deadline",
			})
			continue
		}
		var readDec TelemetryReadDecision
		if rp := b.currentReadPolicy(); rp != nil && !isNilInterface(rp) {
			if !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) {
				failedSources = append(failedSources, SourceFailure{Source: src, Code: "source-unauthorized"})
				freshnessList = append(freshnessList, SourceFreshness{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
					Status: FreshnessUnauthorized, Available: false, FailureCode: "source-unauthorized",
				})
				continue
			}
			dec, pErr := rp.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
				ActorRef: req.ActorRef, TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
				JobID: req.JobID, RunID: req.RunID, Source: src,
			})
			if pErr != nil {
				if errors.Is(pErr, context.Canceled) {
					return BackendResult{}, pErr
				}
				failedSources = append(failedSources, SourceFailure{Source: src, Code: "source-unauthorized"})
				freshnessList = append(freshnessList, SourceFreshness{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
					Status: FreshnessUnauthorized, Available: false, FailureCode: "source-unauthorized",
				})
				continue
			}
			if !dec.Allowed || !dec.TelemetryReadAllowed {
				failedSources = append(failedSources, SourceFailure{Source: src, Code: "source-unauthorized"})
				freshnessList = append(freshnessList, SourceFreshness{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
					Status: FreshnessUnauthorized, Available: false, FailureCode: "source-unauthorized",
				})
				continue
			}
			readDec = dec
		}

		fr, ok, fErr := b.events.GetSourceFreshness(ctx, req.TenantRef, req.EnvironmentRef, src)
		if fErr != nil {
			if errors.Is(fErr, context.Canceled) {
				return BackendResult{}, fErr
			}
			code := "freshness-read-failed"
			status := FreshnessReadFailed
			if errors.Is(fErr, ErrOperationUnauthorized) {
				code = "source-unauthorized"
				status = FreshnessUnauthorized
			}
			freshnessList = append(freshnessList, SourceFreshness{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
				Status: status, Available: false, FailureCode: code,
			})
			failedSources = append(failedSources, SourceFailure{Source: src, Code: code})
			continue
		}
		if !ok {
			fr = SourceFreshness{
				TenantRef:      req.TenantRef,
				EnvironmentRef: req.EnvironmentRef,
				Source:         src,
				Status:         FreshnessUnknown,
				Available:      true,
				Stale:          false,
			}
		} else {
			if !fr.Available {
				fr.Status = FreshnessUnavailable
			} else if fr.Stale || (!fr.ExpiresAt.IsZero() && !now.Before(fr.ExpiresAt)) {
				fr.Stale = true
				fr.Status = FreshnessStale
			} else if !fr.ExpiresAt.IsZero() {
				fr.Status = FreshnessFresh
			} else if fr.Status == "" {
				fr.Status = FreshnessAvailable
			}
		}
		if !fr.Available {
			code := fr.FailureCode
			if !validOpaqueReference(code) {
				code = "source-unavailable"
			}
			fr.FailureCode = code
			freshnessList = append(freshnessList, fr)
			failedSources = append(failedSources, SourceFailure{Source: src, Code: code})
			continue
		}

		records, qErr := b.events.QueryEvents(ctx, req.TenantRef, req.EnvironmentRef, []string{src}, req.TimeStart, req.TimeEnd)
		if qErr != nil {
			if errors.Is(qErr, context.Canceled) {
				return BackendResult{}, qErr
			}
			code := "source-read-failed"
			status := FreshnessReadFailed
			if errors.Is(qErr, ErrOperationUnauthorized) {
				code = "source-unauthorized"
				status = FreshnessUnauthorized
			} else if errors.Is(qErr, context.DeadlineExceeded) {
				code = "context-deadline"
			}
			freshnessList = append(freshnessList, SourceFreshness{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, Source: src,
				Status: status, Available: false, FailureCode: code,
			})
			failedSources = append(failedSources, SourceFailure{Source: src, Code: code})
			continue
		}

		freshnessList = append(freshnessList, fr)
		completedSources = append(completedSources, src)
		for _, rec := range records {
			if ctx.Err() != nil {
				return BackendResult{}, ctx.Err()
			}
			evalRec := rec
			if len(readDec.RedactedFields) > 0 {
				evalRec = RedactTelemetryRecord(rec, readDec)
			}
			if matchDialectNeutralExpr(evalRec, predExpr) {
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
	if b.execs != nil && validOpaqueReference(req.RunID) && validOpaqueReference(req.JobID) {
		execRec := QueryExecutionRecord{
			JobID:            req.JobID,
			RunID:            req.RunID,
			TenantRef:        req.TenantRef,
			EnvironmentRef:   req.EnvironmentRef,
			QueryRef:         req.QueryRef,
			SavedAssetID:     req.SavedAssetID,
			ActorRef:         req.ActorRef,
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

// ResultQueryRequest retrieves canonical policy-enforced tabular and aggregated results for an executed Search Job.
// INV-S01: Policy (TelemetryReadPolicy) and ActorRef are MANDATORY; caller-supplied AuthorizedSources,
// Permissions, RawAccessAllowed, and RenderedAccessAllowed are NEVER trusted as standalone authority.
type ResultQueryRequest struct {
	ActorRef               string
	Policy                 TelemetryReadPolicy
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
// explicit retrieval failure diagnostics (INV-S03), and expired-result signaling without fabricating results.
type SearchResultsPage struct {
	JobID              string              `json:"job_id"`
	RunID              string              `json:"run_id"`
	JobState           JobState            `json:"job_state"`
	FunctionalState    string              `json:"functional_state"`
	Expired            bool                `json:"expired"`
	Incomplete         bool                `json:"incomplete,omitempty"`
	MissingResultCount int                 `json:"missing_result_count,omitempty"`
	ReadFailures       []ResultReadFailure `json:"read_failures,omitempty"`
	TotalMatches       int                 `json:"total_matches"`
	Offset             int                 `json:"offset"`
	Limit              int                 `json:"limit"`
	Rows               []TabularRow        `json:"rows"`
	Aggregations       []AggregateBucket   `json:"aggregations,omitempty"`
	FailedSources      []SourceFailure     `json:"failed_sources"`
	SourceFreshness    []SourceFreshness   `json:"source_freshness"`
}

// QueryAuthorizedResults loads paginated tabular results & deterministic aggregations for a SearchJob
// while strictly enforcing canonical TelemetryReadPolicy (INV-S01), full QueryExecutionRecord binding (INV-S10),
// expiry TTL, field redaction before projection/aggregation, and typed GetEvent error handling (INV-S03).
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
	if isNilInterface(req.Policy) || !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if !validOpaqueReference(req.TenantRef) || isWildcardScope(req.TenantRef) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if len(req.AuthorizedTenants) > 0 && (containsWildcardScope(req.AuthorizedTenants) || !contains(req.AuthorizedTenants, req.TenantRef)) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if !validOpaqueReference(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if len(req.AuthorizedEnvironments) > 0 && (containsWildcardScope(req.AuthorizedEnvironments) || !contains(req.AuthorizedEnvironments, req.EnvironmentRef)) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	if containsWildcardScope(req.AuthorizedSources) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}

	// Enforce live scope-level policy BEFORE reading job/events (never trust req.Permissions alone, INV-S01).
	scopeDec, scopeErr := req.Policy.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
		ActorRef:       req.ActorRef,
		TenantRef:      req.TenantRef,
		EnvironmentRef: req.EnvironmentRef,
		JobID:          req.JobID,
		AggregateField: strings.TrimSpace(req.AggregateByField),
	})
	if scopeErr != nil {
		return SearchResultsPage{}, scopeErr
	}
	if !scopeDec.Allowed || !scopeDec.SearchJobReadAllowed || !scopeDec.TelemetryReadAllowed {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}
	aggField := strings.TrimSpace(req.AggregateByField)
	if aggField != "" && (!scopeDec.AggregateAllowed || isFieldRedacted(scopeDec.RedactedFields, aggField)) {
		return SearchResultsPage{}, ErrOperationUnauthorized
	}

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
	// INV-S10: Strictly validate execution record integrity and exact canonical SearchJob binding.
	if err := ValidateExecutionBinding(job, execRec); err != nil {
		return SearchResultsPage{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Evaluate per-source live authorization strictly from req.Policy (never trusting req.AuthorizedSources).
	sourceDecisions := make(map[string]TelemetryReadDecision, len(execRec.RequestedSources))
	authorizedSources := make(map[string]bool, len(execRec.RequestedSources))
	readFailures := make([]ResultReadFailure, 0)
	missingCount := 0
	var fatalReadErr error
	for _, src := range execRec.RequestedSources {
		dec, dErr := req.Policy.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
			ActorRef:       req.ActorRef,
			TenantRef:      req.TenantRef,
			EnvironmentRef: req.EnvironmentRef,
			JobID:          job.ID,
			RunID:          job.RunID,
			Source:         src,
			AggregateField: aggField,
		})
		if dErr != nil {
			if errors.Is(dErr, context.Canceled) || errors.Is(dErr, context.DeadlineExceeded) {
				return SearchResultsPage{}, dErr
			}
			// P1-04 / INV-S03: Never silently drop a source on transient PDP/RPC error!
			readFailures = append(readFailures, ResultReadFailure{Source: src, Kind: EventReadInfrastructure, Code: "policy-evaluation-failed"})
			srcMissing := 0
			for _, ref := range execRec.ResultRefs {
				if ref.Source == src {
					srcMissing++
				}
			}
			if srcMissing == 0 {
				srcMissing = 1
			}
			missingCount += srcMissing
			if fatalReadErr == nil {
				fatalReadErr = fmt.Errorf("%w: telemetry source read policy evaluation failed", ErrTelemetryInfrastructure)
			}
			continue
		}
		if dec.Allowed && dec.SearchJobReadAllowed && dec.TelemetryReadAllowed {
			if aggField != "" && (!dec.AggregateAllowed || isFieldRedacted(dec.RedactedFields, aggField)) {
				return SearchResultsPage{}, ErrOperationUnauthorized
			}
			sourceDecisions[src] = dec
			authorizedSources[src] = true
		}
	}

	if !now.UTC().Before(execRec.ExpiresAt.UTC()) {
		return SearchResultsPage{
			JobID:           job.ID,
			RunID:           job.RunID,
			JobState:        job.State,
			FunctionalState: FunctionalJobStateExpired,
			Expired:         true,
			Rows:            make([]TabularRow, 0),
			FailedSources:   filterFailuresByAuthorized(execRec.FailedSources, authorizedSources),
			SourceFreshness: filterFreshnessByAuthorized(execRec.SourceFreshness, authorizedSources),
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

	type authorizedRowRecord struct {
		rec TelemetryRecord
		dec TelemetryReadDecision
	}

	authorizedRecords := make([]authorizedRowRecord, 0, len(execRec.ResultRefs))

	// INV-S01 & INV-S03: Re-authorize EVERY matched event via canonical TelemetryReadPolicy,
	// classify EVERY GetEvent error distinctly, validate returned record integrity, and
	// redact BEFORE projection or aggregation!
	for _, ref := range execRec.ResultRefs {
		if !authorizedSources[ref.Source] {
			continue
		}
		evDec, pErr := req.Policy.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
			ActorRef:       req.ActorRef,
			TenantRef:      req.TenantRef,
			EnvironmentRef: req.EnvironmentRef,
			JobID:          job.ID,
			RunID:          job.RunID,
			Source:         ref.Source,
			EventRef:       ref.Ref,
			AggregateField: aggField,
		})
		if pErr != nil {
			if errors.Is(pErr, context.Canceled) || errors.Is(pErr, context.DeadlineExceeded) {
				return SearchResultsPage{}, pErr
			}
			readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, Kind: EventReadInfrastructure, Code: "policy-evaluation-failed"})
			missingCount++
			if fatalReadErr == nil {
				fatalReadErr = fmt.Errorf("%w: telemetry read policy evaluation failed", ErrTelemetryInfrastructure)
			}
			continue
		}
		if !evDec.Allowed || !evDec.SearchJobReadAllowed || !evDec.TelemetryReadAllowed {
			readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, Kind: EventReadPermissionDenied, Code: "event-permission-denied"})
			missingCount++
			continue
		}
		if aggField != "" && (!evDec.AggregateAllowed || isFieldRedacted(evDec.RedactedFields, aggField)) {
			return SearchResultsPage{}, ErrOperationUnauthorized
		}

		ev, gErr := events.GetEvent(ctx, req.TenantRef, req.EnvironmentRef, ref.Source, ref.Ref)
		if gErr != nil {
			kind := classifyEventReadError(gErr)
			switch kind {
			case EventReadCancelled:
				return SearchResultsPage{}, gErr
			case EventReadExpired:
				return SearchResultsPage{
					JobID:           job.ID,
					RunID:           job.RunID,
					JobState:        job.State,
					FunctionalState: FunctionalJobStateExpired,
					Expired:         true,
					Rows:            make([]TabularRow, 0),
					FailedSources:   filterFailuresByAuthorized(execRec.FailedSources, authorizedSources),
					SourceFreshness: filterFreshnessByAuthorized(execRec.SourceFreshness, authorizedSources),
				}, ErrResultsExpired
			case EventReadPermissionDenied:
				readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, Kind: kind, Code: "event-permission-denied"})
				missingCount++
			case EventReadNotFound:
				readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, EventRef: ref.Ref, Kind: kind, Code: "event-not-found"})
				missingCount++
			case EventReadStorage:
				readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, EventRef: ref.Ref, Kind: kind, Code: "telemetry-storage-error"})
				missingCount++
				if fatalReadErr == nil {
					fatalReadErr = fmt.Errorf("%w: %v", ErrTelemetryStorageFailure, gErr)
				}
			case EventReadInvalidData:
				readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, EventRef: ref.Ref, Kind: kind, Code: "telemetry-invalid-data"})
				missingCount++
				if fatalReadErr == nil {
					fatalReadErr = fmt.Errorf("%w: %v", ErrTelemetryInvalidData, gErr)
				}
			default:
				readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, EventRef: ref.Ref, Kind: EventReadInfrastructure, Code: "telemetry-infrastructure-error"})
				missingCount++
				if fatalReadErr == nil {
					fatalReadErr = fmt.Errorf("%w: %v", ErrTelemetryInfrastructure, gErr)
				}
			}
			continue
		}
		if ev.TenantRef != req.TenantRef || ev.EnvironmentRef != req.EnvironmentRef ||
			ev.Source != ref.Source || ev.EventRef != ref.Ref || validateTelemetryRecord(ev) != nil {
			readFailures = append(readFailures, ResultReadFailure{Source: ref.Source, EventRef: ref.Ref, Kind: EventReadInvalidData, Code: "telemetry-record-corrupt"})
			missingCount++
			if fatalReadErr == nil {
				fatalReadErr = ErrTelemetryInvalidData
			}
			continue
		}
		// Redact BEFORE any aggregation or row projection (INV-S01).
		redacted := RedactTelemetryRecord(ev, evDec)
		authorizedRecords = append(authorizedRecords, authorizedRowRecord{rec: redacted, dec: evDec})
	}

	aggCounts := make(map[string]int)
	if aggField != "" {
		for _, item := range authorizedRecords {
			val := extractSafeFieldValue(item.rec, aggField)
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
		for _, item := range authorizedRecords[offset:endIdx] {
			rec := item.rec
			fields := make(map[string]string, len(rec.SourceFields)+len(rec.NormalizedFields))
			for k, v := range rec.SourceFields {
				fields[k] = v
			}
			for k, v := range rec.NormalizedFields {
				fields[k] = v
			}
			row := TabularRow{
				TenantRef:      rec.TenantRef,
				EnvironmentRef: rec.EnvironmentRef,
				EventRef:       rec.EventRef,
				Source:         rec.Source,
				OccurredAt:     rec.OccurredAt,
				IngestedAt:     rec.IngestedAt,
				Fields:         fields,
			}
			// Intersect server-side TelemetryReadPolicy with client display opt-in (never elevate beyond policy).
			allowRendered := item.dec.RenderedAllowed && len(item.dec.RedactedFields) == 0 && req.RenderedAccessAllowed
			allowRaw := item.dec.RawAllowed && len(item.dec.RedactedFields) == 0 && req.RawAccessAllowed
			if allowRendered && len(rec.RenderedPayload) > 0 && utf8.Valid(rec.RenderedPayload) {
				row.RenderedSummary = string(rec.RenderedPayload)
			}
			if allowRaw && len(rec.RawPayload) > 0 && utf8.Valid(rec.RawPayload) {
				row.RawPayload = string(rec.RawPayload)
			}
			rows = append(rows, row)
		}
	}

	incomplete := len(readFailures) > 0 || missingCount > 0
	functionalState := string(job.State)
	if incomplete && functionalState == string(JobCompleted) {
		functionalState = string(JobPartial)
	}
	page := SearchResultsPage{
		JobID:              job.ID,
		RunID:              job.RunID,
		JobState:           job.State,
		FunctionalState:    functionalState,
		Expired:            false,
		Incomplete:         incomplete,
		MissingResultCount: missingCount,
		ReadFailures:       readFailures,
		TotalMatches:       len(authorizedRecords),
		Offset:             offset,
		Limit:              limit,
		Rows:               rows,
		Aggregations:       aggBuckets,
		FailedSources:      filterFailuresByAuthorized(execRec.FailedSources, authorizedSources),
		SourceFreshness:    filterFreshnessByAuthorized(execRec.SourceFreshness, authorizedSources),
	}
	if fatalReadErr != nil {
		return page, fatalReadErr
	}
	return page, nil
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
	Policy                 TelemetryReadPolicy
	ExecutionStore         QueryExecutionStore
	HandoffStore           CaseLinkHandoffStore
	Now                    func() time.Time
	TTL                    time.Duration
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	AuthorizedSources      []string
	Permissions            []string
	ActorRef               string
	JobID                  string
	CaseRef                string
	SelectedResults        []ResultReference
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
	QueryRef            string            `json:"query_ref,omitempty"`
	QueryVersion        string            `json:"query_version"`
	QueryText           string            `json:"query_text"`
	ActorRef            string            `json:"actor_ref"`
	Rationale           string            `json:"rationale"`
	CorrelationID       string            `json:"correlation_id"`
	SelectedResults     []ResultReference `json:"selected_results"`
	PreparedAt          time.Time         `json:"prepared_at"`
	ExpiresAt           time.Time         `json:"expires_at"`
	PayloadDigest       string            `json:"payload_digest"`
	EventMutated        bool              `json:"event_mutated"`
	AutoCreatedArtifact bool              `json:"auto_created_artifact"`
	AutoCreatedEvidence bool              `json:"auto_created_evidence"`
}

// PrepareCaseResultLink validates authorization, OPEN-013 policy, composite (source, eventRef) job membership,
// and scope before producing an integrity-digested (and optionally durably persisted) CaseResultLinkDraft.
// Fails closed when policy is nil (OPEN-013) or when bare SelectedEventRefs are ambiguous across sources (INV-S05).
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
	if isNilInterface(req.Policy) {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	if containsWildcardScope(req.AuthorizedSources) {
		return CaseResultLinkDraft{}, ErrOperationUnauthorized
	}
	if !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) || !validOpaqueReference(req.CaseRef) || isWildcardScope(req.CaseRef) || !validOpaqueReference(req.CorrelationID) {
		return CaseResultLinkDraft{}, ErrInvalidIdentity
	}
	if !validAuditContext(AuditContext{ActorRef: req.ActorRef, Rationale: req.Rationale}) || ContainsRawSecret(req.Rationale) {
		return CaseResultLinkDraft{}, ErrInvalidAuditContext
	}
	if len(req.SelectedResults) == 0 && len(req.SelectedEventRefs) == 0 {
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
	nowFn := req.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()
	// R2-P2-02 / INV-S06: Unconditionally require QueryExecutionStore and enforce canonical
	// QueryExecutionRecord binding + TTL expiry before minting a Case link draft (fail closed when nil).
	if isNilInterface(req.ExecutionStore) {
		return CaseResultLinkDraft{}, ErrInvalidStore
	}
	execRec, eErr := req.ExecutionStore.GetExecution(ctx, req.TenantRef, job.RunID)
	if eErr != nil {
		if errors.Is(eErr, context.Canceled) || errors.Is(eErr, context.DeadlineExceeded) {
			return CaseResultLinkDraft{}, eErr
		}
		return CaseResultLinkDraft{}, ErrResultsExpired
	}
	if err := ValidateExecutionBinding(job, execRec); err != nil {
		return CaseResultLinkDraft{}, ErrInvalidIdentity
	}
	if execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
		return CaseResultLinkDraft{}, ErrResultsExpired
	}

	canReadRef := func(ref ResultReference) (bool, error) {
		dec, err := req.Policy.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
			ActorRef: req.ActorRef, TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
			JobID: job.ID, RunID: job.RunID, Source: ref.Source, EventRef: ref.Ref,
		})
		if err != nil {
			return false, err
		}
		return dec.Allowed && dec.SearchJobReadAllowed && dec.TelemetryReadAllowed, nil
	}

	jobRefSet := make(map[ResultReference]bool, len(job.ResultRefs))
	refsByID := make(map[string][]ResultReference, len(job.ResultRefs))
	for _, r := range job.ResultRefs {
		jobRefSet[r] = true
		refsByID[r.Ref] = append(refsByID[r.Ref], r)
	}
	selected := make([]ResultReference, 0, len(req.SelectedResults)+len(req.SelectedEventRefs))
	seenPairs := make(map[ResultReference]bool, len(req.SelectedResults)+len(req.SelectedEventRefs))

	// INV-S05: Prefer explicit composite (Source, Ref) selection; never silently attach multiple sources.
	for _, ref := range req.SelectedResults {
		if !validOpaqueReference(ref.Source) || isWildcardScope(ref.Source) || !validOpaqueReference(ref.Ref) || seenPairs[ref] {
			return CaseResultLinkDraft{}, ErrInvalidIdentity
		}
		if !jobRefSet[ref] {
			return CaseResultLinkDraft{}, ErrTelemetryEventNotFound
		}
		ok, err := canReadRef(ref)
		if err != nil {
			return CaseResultLinkDraft{}, err
		}
		if !ok {
			return CaseResultLinkDraft{}, ErrOperationUnauthorized
		}
		seenPairs[ref] = true
		selected = append(selected, ref)
	}
	seenBare := make(map[string]bool, len(req.SelectedEventRefs))
	for _, evID := range req.SelectedEventRefs {
		if !validOpaqueReference(evID) || seenBare[evID] {
			return CaseResultLinkDraft{}, ErrInvalidIdentity
		}
		candidates, ok := refsByID[evID]
		if !ok || len(candidates) == 0 {
			return CaseResultLinkDraft{}, ErrTelemetryEventNotFound
		}
		authMatches := make([]ResultReference, 0, len(candidates))
		for _, ref := range candidates {
			canRead, rErr := canReadRef(ref)
			if rErr != nil {
				return CaseResultLinkDraft{}, rErr
			}
			if canRead {
				authMatches = append(authMatches, ref)
			}
		}
		if len(authMatches) == 0 {
			return CaseResultLinkDraft{}, ErrOperationUnauthorized
		}
		if len(authMatches) > 1 {
			return CaseResultLinkDraft{}, ErrAmbiguousEventRef
		}
		ref := authMatches[0]
		if !seenPairs[ref] {
			seenPairs[ref] = true
			selected = append(selected, ref)
		}
		seenBare[evID] = true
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
	preparedAt := now
	ttl := req.TTL
	if ttl <= 0 || ttl > maxExecutionResultTTL {
		ttl = defaultCaseLinkHandoffTTL
	}
	draft := CaseResultLinkDraft{
		DraftID:             draftID,
		TenantRef:           req.TenantRef,
		EnvironmentRef:      req.EnvironmentRef,
		CaseRef:             req.CaseRef,
		JobID:               job.ID,
		RunID:               job.RunID,
		QueryRef:            job.Provenance.QueryRef,
		QueryVersion:        job.Provenance.QueryVersion,
		QueryText:           job.Provenance.QueryText,
		ActorRef:            req.ActorRef,
		Rationale:           req.Rationale,
		CorrelationID:       req.CorrelationID,
		SelectedResults:     selected,
		PreparedAt:          preparedAt,
		ExpiresAt:           preparedAt.Add(ttl),
		EventMutated:        false,
		AutoCreatedArtifact: false,
		AutoCreatedEvidence: false,
	}
	draft.PayloadDigest = ComputeCaseResultLinkDigest(draft)
	if !isNilInterface(req.HandoffStore) {
		if err := req.HandoffStore.SaveDraft(ctx, draft); err != nil {
			return CaseResultLinkDraft{}, err
		}
	}
	return draft, nil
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

// parseDialectNeutralExpr delegates directly to the unified ParseQuery recursive-descent parser (INV-S04).
func parseDialectNeutralExpr(query string) (queryExpr, error) {
	return ParseQuery(query)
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
	case "=", ":":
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
