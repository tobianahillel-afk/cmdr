package investigationtimeline

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	PermTimelineManage = "perm.shared-capabilities.timeline-entry.manage"
	PermReportManage   = "perm.investigate.report.manage"

	maxTimelineStoreBytes = 4 << 20
)

var (
	ErrTimelineUnauthorized = errors.New("timeline: unauthorized")
	ErrTimelinePolicyReq    = errors.New("timeline: OPEN-013 Class-2 policy required")
	ErrTimelineInvalidInput = errors.New("timeline: invalid input")
	ErrTimelineNotFound     = errors.New("timeline: not found")
	ErrTimelineConflict     = errors.New("timeline: conflict")
	ErrTimelineInvariant    = errors.New("timeline: canonical invariant violation")
	ErrTimelineStoreInvalid = errors.New("timeline: invalid durable store")
)

var (
	tlIDSeq         uint64
	tlSecretTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	tlSecretKVRe    = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	tlPEMRe         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

func tlContainsSecret(v string) bool {
	return tlPEMRe.MatchString(v) || tlSecretTokenRe.MatchString(v) || tlSecretKVRe.MatchString(v)
}

func newTimelineID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	seq := atomic.AddUint64(&tlIDSeq, 1)
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), seq)
}

// -------------------------------------------------------------------------
// Pluggable Owner Ports (Zero External Module Dependencies in go.mod)
// -------------------------------------------------------------------------

type PrincipalIdentity struct {
	ActorRef               string
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	Permissions            []string
	CorrelationID          string
}

type TimelineClass2Request struct {
	Capability    string
	Action        string
	TenantRef     string
	EnvironmentID string
	ActorRef      string
	TargetRef     string
	CorrelationID string
}

type TimelineClass2PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req TimelineClass2Request) (bool, string, error)
}

// CaseAuthorityPort connects Investigation Timeline to the authoritative Case owner (CAP-INV-102).
type CaseAuthorityPort interface {
	ListCasesForScope(ctx context.Context, tenantRef, environmentRef string) ([]string, error)
	AuthorizeCaseRead(ctx context.Context, principal PrincipalIdentity, caseID string) (string, error)
}

// SourceAuthorityPort resolves and authorizes canonical linked sources (Event, Artifact, Evidence, Finding, Hypothesis, Incident, Decision, Result).
type SourceAuthorityPort interface {
	ResolveSourceIdentity(ctx context.Context, tenantRef, environmentRef, caseID, sourceRef string) (SourceOwnerIdentity, error)
	AuthorizeSourceRead(ctx context.Context, principal PrincipalIdentity, identity SourceOwnerIdentity, permission string) (string, error)
}

// -------------------------------------------------------------------------
// Persisted Durable Timeline Entry Records & Store
// -------------------------------------------------------------------------

type TimelineAuditEntry struct {
	AuditID       string    `json:"audit_id"`
	Timestamp     time.Time `json:"timestamp"`
	ActorRef      string    `json:"actor_ref"`
	Action        string    `json:"action"`
	EntryID       string    `json:"entry_id"`
	Rationale     string    `json:"rationale,omitempty"`
	CorrelationID string    `json:"correlation_id,omitempty"`
}

type TimelineDispute struct {
	DisputeID  string    `json:"dispute_id"`
	DisputedBy string    `json:"disputed_by"`
	Reason     string    `json:"reason"`
	DisputedAt time.Time `json:"disputed_at"`
}

type StoredTimelineEntry struct {
	CaseID                 string               `json:"case_id"`
	EnvironmentRef         string               `json:"environment_ref"`
	Entry                  Entry                `json:"entry"`
	Description            string               `json:"description,omitempty"`
	AuthorRef              string               `json:"author_ref"`
	SyntheticImport        bool                 `json:"synthetic_import,omitempty"`
	AutoPromotedToEvidence bool                 `json:"auto_promoted_to_evidence"`
	SupersededByID         string               `json:"superseded_by_id,omitempty"`
	CorrectionReason       string               `json:"correction_reason,omitempty"`
	Disputes               []TimelineDispute    `json:"disputes,omitempty"`
	Revision               uint64               `json:"revision"`
	CreatedAt              time.Time            `json:"created_at"`
	UpdatedAt              time.Time            `json:"updated_at"`
	AuditTrail             []TimelineAuditEntry `json:"audit_trail,omitempty"`
}

type timelineStoreKey struct {
	tenant  string
	entryID string
}

type timelineStoreSnapshot struct {
	SchemaVersion int                   `json:"schema_version"`
	Entries       []StoredTimelineEntry `json:"entries"`
}

type FileTimelineEntryStore struct {
	mu            sync.RWMutex
	path          string
	entries       map[timelineStoreKey]StoredTimelineEntry
	maxWriteBytes int
}

func NewInMemoryTimelineEntryStore() *FileTimelineEntryStore {
	return &FileTimelineEntryStore{entries: make(map[timelineStoreKey]StoredTimelineEntry)}
}

func NewFileTimelineEntryStore(path string) (*FileTimelineEntryStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("%w: absolute path required", ErrTimelineStoreInvalid)
	}
	s := &FileTimelineEntryStore{path: cleaned, entries: make(map[timelineStoreKey]StoredTimelineEntry)}
	if _, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil {
		unlock, err := acquireTimelineFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, fmt.Errorf("%w: acquire lock: %v", ErrTimelineStoreInvalid, err)
		}
		defer unlock()
		if err := s.reloadLocked(); err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat dir: %v", ErrTimelineStoreInvalid, statErr)
	}
	return s, nil
}

func (s *FileTimelineEntryStore) reloadLocked() error {
	if s.path == "" {
		return nil
	}
	raw, exists, err := readBoundedTimelineFile(s.path, maxTimelineStoreBytes)
	if err != nil {
		return err
	}
	if !exists {
		s.entries = make(map[timelineStoreKey]StoredTimelineEntry)
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated snapshot file", ErrTimelineStoreInvalid)
	}
	var snap timelineStoreSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode: %v", ErrTimelineStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrTimelineStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrTimelineStoreInvalid, snap.SchemaVersion)
	}
	loaded := make(map[timelineStoreKey]StoredTimelineEntry, len(snap.Entries))
	for _, rec := range snap.Entries {
		k := timelineStoreKey{rec.Entry.Tenant, rec.Entry.ID}
		if !tlValidStrictID(rec.Entry.Tenant) || !tlValidStrictID(rec.Entry.ID) || !tlValidStrictID(rec.CaseID) ||
			!tlValidStrictID(rec.EnvironmentRef) || !validTimelineEntryBeforeSourceLookup(rec.Entry) ||
			rec.Revision == 0 || rec.AutoPromotedToEvidence {
			return fmt.Errorf("%w: invalid persisted timeline entry", ErrTimelineStoreInvalid)
		}
		if !rec.CreatedAt.IsZero() && !rec.UpdatedAt.IsZero() && rec.UpdatedAt.Before(rec.CreatedAt) {
			return fmt.Errorf("%w: persisted timeline entry updated_at precedes created_at", ErrTimelineStoreInvalid)
		}
		seenAudit := make(map[string]bool, len(rec.AuditTrail))
		for _, ev := range rec.AuditTrail {
			if !tlValidStrictID(ev.AuditID) || seenAudit[ev.AuditID] {
				return fmt.Errorf("%w: invalid or duplicate timeline audit id", ErrTimelineStoreInvalid)
			}
			seenAudit[ev.AuditID] = true
		}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate timeline entry id", ErrTimelineStoreInvalid)
		}
		loaded[k] = cloneStoredEntry(rec)
	}
	// INV-C10: Validate full supersession graph integrity (existence, scope match, reciprocity, monotonic Version, acyclicity).
	for k, rec := range loaded {
		if rec.Entry.Supersedes != "" {
			if rec.Entry.Supersedes == rec.Entry.ID {
				return fmt.Errorf("%w: self-superseding timeline entry %s", ErrTimelineStoreInvalid, rec.Entry.ID)
			}
			pred, ok := loaded[timelineStoreKey{k.tenant, rec.Entry.Supersedes}]
			if !ok || pred.EnvironmentRef != rec.EnvironmentRef || pred.CaseID != rec.CaseID ||
				pred.SupersededByID != rec.Entry.ID || rec.Entry.Version <= pred.Entry.Version {
				return fmt.Errorf("%w: inconsistent timeline supersedes link %s -> %s", ErrTimelineStoreInvalid, rec.Entry.ID, rec.Entry.Supersedes)
			}
		}
		if rec.SupersededByID != "" {
			if rec.SupersededByID == rec.Entry.ID {
				return fmt.Errorf("%w: self-superseded timeline entry %s", ErrTimelineStoreInvalid, rec.Entry.ID)
			}
			succ, ok := loaded[timelineStoreKey{k.tenant, rec.SupersededByID}]
			if !ok || succ.EnvironmentRef != rec.EnvironmentRef || succ.CaseID != rec.CaseID ||
				succ.Entry.Supersedes != rec.Entry.ID || succ.Entry.Version <= rec.Entry.Version {
				return fmt.Errorf("%w: inconsistent timeline superseded_by link %s -> %s", ErrTimelineStoreInvalid, rec.Entry.ID, rec.SupersededByID)
			}
		}
		visited := map[string]bool{rec.Entry.ID: true}
		for cur := rec.SupersededByID; cur != ""; {
			if visited[cur] {
				return fmt.Errorf("%w: cyclic timeline supersession chain involving %s", ErrTimelineStoreInvalid, rec.Entry.ID)
			}
			visited[cur] = true
			next, ok := loaded[timelineStoreKey{k.tenant, cur}]
			if !ok {
				break
			}
			cur = next.SupersededByID
		}
	}
	s.entries = loaded
	return nil
}

func (s *FileTimelineEntryStore) lockAndReload(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.path == "" {
		return func() { s.mu.Unlock() }, nil
	}
	unlockFile, err := acquireTimelineFileLock(ctx, s.path)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.reloadLocked(); err != nil {
		unlockFile()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		s.mu.Unlock()
	}, nil
}

func (s *FileTimelineEntryStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	list := make([]StoredTimelineEntry, 0, len(s.entries))
	for _, rec := range s.entries {
		list = append(list, cloneStoredEntry(rec))
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Entry.Tenant != list[j].Entry.Tenant {
			return list[i].Entry.Tenant < list[j].Entry.Tenant
		}
		return list[i].Entry.ID < list[j].Entry.ID
	})
	limit := maxTimelineStoreBytes
	if s.maxWriteBytes > 0 {
		limit = s.maxWriteBytes
	}
	return writeBoundedTimelineFile(s.path, ".cmdr-timeline-*.tmp", timelineStoreSnapshot{SchemaVersion: 1, Entries: list}, limit)
}

func (s *FileTimelineEntryStore) Get(tenantRef, entryID string) (StoredTimelineEntry, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return StoredTimelineEntry{}, false
	}
	defer unlock()
	rec, ok := s.entries[timelineStoreKey{tenantRef, entryID}]
	if !ok {
		return StoredTimelineEntry{}, false
	}
	return cloneStoredEntry(rec), true
}

func (s *FileTimelineEntryStore) ListCaseEntries(tenantRef, envRef, caseID string) []StoredTimelineEntry {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]StoredTimelineEntry, 0)
	for _, rec := range s.entries {
		if rec.Entry.Tenant == tenantRef && rec.EnvironmentRef == envRef && rec.CaseID == caseID {
			out = append(out, cloneStoredEntry(rec))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry.ID < out[j].Entry.ID })
	return out
}

func cloneStoredEntry(r StoredTimelineEntry) StoredTimelineEntry {
	cp := r
	cp.Disputes = append([]TimelineDispute(nil), r.Disputes...)
	cp.AuditTrail = append([]TimelineAuditEntry(nil), r.AuditTrail...)
	return cp
}

// -------------------------------------------------------------------------
// CAP-INV-110 TimelineMutationService (Create, Correct, Dispute, Compare, Gaps, Replay, Report)
// -------------------------------------------------------------------------

type TimelineMutationService struct {
	store   *FileTimelineEntryStore
	policy  TimelineClass2PolicyPort
	cases   CaseAuthorityPort
	sources SourceAuthorityPort
	now     func() time.Time
}

func NewTimelineMutationService(store *FileTimelineEntryStore, policy TimelineClass2PolicyPort, cases CaseAuthorityPort, sources SourceAuthorityPort) (*TimelineMutationService, error) {
	if store == nil || missingAuthority(cases) || missingAuthority(sources) {
		return nil, ErrTimelineStoreInvalid
	}
	return &TimelineMutationService{
		store:   store,
		policy:  policy,
		cases:   cases,
		sources: sources,
		now:     func() time.Time { return time.Now().UTC() },
	}, nil
}

type CreateTimelineEntryRequest struct {
	EntryID            string // optional caller-supplied canonical ID; auto-generated when empty
	CaseID             string
	Kind               string // "observed", "inferred", "user-action" ("decision"/"response" blocked locally)
	SourceTime         string
	Timezone           string
	SourceRef          string
	Provenance         string
	ClockUncertaintyMS int64
	Description        string
	SyntheticImport    bool
	Rationale          string
}

func (s *TimelineMutationService) authorizeLinkedSource(ctx context.Context, principal PrincipalIdentity, caseID, sourceRef string) error {
	caseDec, err := s.cases.AuthorizeCaseRead(ctx, principal, caseID)
	if err != nil || caseDec != "allow" {
		return ErrTimelineUnauthorized
	}
	srcIdent, err := s.sources.ResolveSourceIdentity(ctx, principal.TenantRef, principal.EnvironmentRef, caseID, sourceRef)
	if err != nil || srcIdent.Reference != sourceRef || srcIdent.Tenant != principal.TenantRef ||
		srcIdent.Environment != principal.EnvironmentRef || srcIdent.CaseID != caseID {
		return ErrTimelineUnauthorized
	}
	srcPerm, supported := canonicalSourceReadPermission(srcIdent.Kind)
	if !supported {
		return ErrTimelineInvalidInput
	}
	srcDec, err := s.sources.AuthorizeSourceRead(ctx, principal, srcIdent, srcPerm)
	if err != nil || srcDec != "allow" {
		return ErrTimelineUnauthorized
	}
	return nil
}

func (s *TimelineMutationService) CreateEntry(ctx context.Context, principal PrincipalIdentity, req CreateTimelineEntryRequest) (StoredTimelineEntry, error) {
	if req.Kind == "decision" || req.Kind == "response" {
		return StoredTimelineEntry{}, fmt.Errorf("%w: decision/response entries are owned by Govern/Command, not Investigate Timeline", ErrTimelineInvariant)
	}
	if (req.Kind != "observed" && req.Kind != "inferred" && req.Kind != "user-action") ||
		!tlValidStrictID(req.CaseID) || !tlValidStrictID(req.SourceRef) ||
		!tlValidText(req.Provenance, 300) || !tlValidOptionalText(req.Description, 1000) ||
		!tlValidText(req.Rationale, 500) || req.ClockUncertaintyMS < 0 ||
		!tlValidTimeField(req.SourceTime) || !tlValidTimeField(req.Timezone) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	if err := authorizeTimelineMutation(ctx, s.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.create", req.CaseID); err != nil {
		return StoredTimelineEntry{}, err
	}
	if err := s.authorizeLinkedSource(ctx, principal, req.CaseID, req.SourceRef); err != nil {
		return StoredTimelineEntry{}, err
	}
	now := s.now()
	id := strings.TrimSpace(req.EntryID)
	if id == "" {
		id = newTimelineID("tle")
	} else if !tlValidStrictID(id) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	entry := Entry{
		ID:                 id,
		Kind:               req.Kind,
		Tenant:             principal.TenantRef,
		SourcePermission:   "allow",
		Timezone:           req.Timezone,
		SourceTime:         req.SourceTime,
		SourceRef:          req.SourceRef,
		Provenance:         strings.TrimSpace(req.Provenance),
		Version:            1,
		ClockUncertaintyMS: req.ClockUncertaintyMS,
	}
	if !validTimelineEntryBeforeSourceLookup(entry) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	rec := StoredTimelineEntry{
		CaseID:                 req.CaseID,
		EnvironmentRef:         principal.EnvironmentRef,
		Entry:                  entry,
		Description:            strings.TrimSpace(req.Description),
		AuthorRef:              principal.ActorRef,
		SyntheticImport:        req.SyntheticImport,
		AutoPromotedToEvidence: false,
		Revision:               1,
		CreatedAt:              now,
		UpdatedAt:              now,
		AuditTrail: []TimelineAuditEntry{{
			AuditID: newTimelineID("tla"), Timestamp: now, ActorRef: principal.ActorRef,
			Action: "timeline-entry.create", EntryID: id, Rationale: strings.TrimSpace(req.Rationale),
			CorrelationID: principal.CorrelationID,
		}},
	}
	k := timelineStoreKey{principal.TenantRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return StoredTimelineEntry{}, err
	}
	defer unlock()
	if _, exists := s.store.entries[k]; exists {
		return StoredTimelineEntry{}, ErrTimelineConflict
	}
	s.store.entries[k] = cloneStoredEntry(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.entries, k)
		return StoredTimelineEntry{}, err
	}
	return cloneStoredEntry(rec), nil
}

type CorrectTimelineEntryRequest struct {
	EntryID            string // optional caller-supplied canonical ID; auto-generated when empty
	PredecessorID      string
	ExpectedRevision   uint64 // optional for legacy direct callers; when > 0 enforced atomically under store lock (A07)
	Kind               string
	SourceTime         string
	Timezone           string
	SourceRef          string // optional replacement source ref (independently re-authorized when non-empty)
	Provenance         string
	ClockUncertaintyMS int64
	Description        string
	Reason             string
}

// CorrectEntry creates a non-destructive superseding version with monotonic Version, retaining the predecessor intact,
// re-authorizing Case & linked source outside the store lock, and forbidding silent promotion to "observed" (P1-2).
func (s *TimelineMutationService) CorrectEntry(ctx context.Context, principal PrincipalIdentity, req CorrectTimelineEntryRequest) (StoredTimelineEntry, error) {
	if !tlValidStrictID(req.PredecessorID) || !tlValidText(req.Reason, 500) ||
		!tlValidText(req.Provenance, 300) || !tlValidOptionalText(req.Description, 1000) ||
		!tlValidTimeField(req.SourceTime) || !tlValidTimeField(req.Timezone) ||
		req.ClockUncertaintyMS < 0 {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	if err := authorizeTimelineMutation(ctx, s.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.correct", req.PredecessorID); err != nil {
		return StoredTimelineEntry{}, err
	}
	snap, ok := s.store.Get(principal.TenantRef, req.PredecessorID)
	if !ok || snap.EnvironmentRef != principal.EnvironmentRef {
		return StoredTimelineEntry{}, ErrTimelineNotFound
	}
	if err := s.authorizeLinkedSource(ctx, principal, snap.CaseID, snap.Entry.SourceRef); err != nil {
		return StoredTimelineEntry{}, err
	}
	targetSourceRef := snap.Entry.SourceRef
	if strings.TrimSpace(req.SourceRef) != "" {
		if !tlValidStrictID(req.SourceRef) {
			return StoredTimelineEntry{}, ErrTimelineInvalidInput
		}
		if err := s.authorizeLinkedSource(ctx, principal, snap.CaseID, req.SourceRef); err != nil {
			return StoredTimelineEntry{}, err
		}
		targetSourceRef = req.SourceRef
	}
	newID := strings.TrimSpace(req.EntryID)
	if newID != "" && !tlValidStrictID(newID) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	oldKey := timelineStoreKey{principal.TenantRef, req.PredecessorID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return StoredTimelineEntry{}, err
	}
	defer unlock()
	orig, ok := s.store.entries[oldKey]
	if !ok || orig.EnvironmentRef != principal.EnvironmentRef {
		return StoredTimelineEntry{}, ErrTimelineNotFound
	}
	if orig.SupersededByID != "" || orig.Revision != snap.Revision || (req.ExpectedRevision > 0 && orig.Revision != req.ExpectedRevision) {
		return StoredTimelineEntry{}, ErrTimelineConflict
	}
	kind := req.Kind
	if kind == "" {
		kind = orig.Entry.Kind
	}
	if kind == "decision" || kind == "response" || (orig.Entry.Kind != "observed" && kind == "observed") {
		return StoredTimelineEntry{}, fmt.Errorf("%w: cannot promote non-observed entry to observed or forge decision/response", ErrTimelineInvariant)
	}
	if kind != "observed" && kind != "inferred" && kind != "user-action" {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	now := s.now()
	if newID == "" {
		newID = newTimelineID("tle")
	}
	newKey := timelineStoreKey{principal.TenantRef, newID}
	if _, exists := s.store.entries[newKey]; exists {
		return StoredTimelineEntry{}, ErrTimelineConflict
	}
	newEntry := Entry{
		ID:                 newID,
		Kind:               kind,
		Tenant:             principal.TenantRef,
		SourcePermission:   "allow",
		Timezone:           req.Timezone,
		SourceTime:         req.SourceTime,
		SourceRef:          targetSourceRef,
		Provenance:         strings.TrimSpace(req.Provenance),
		Version:            orig.Entry.Version + 1,
		Supersedes:         orig.Entry.ID,
		ClockUncertaintyMS: req.ClockUncertaintyMS,
	}
	if !validTimelineEntryBeforeSourceLookup(newEntry) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	newer := StoredTimelineEntry{
		CaseID:                 orig.CaseID,
		EnvironmentRef:         orig.EnvironmentRef,
		Entry:                  newEntry,
		Description:            strings.TrimSpace(req.Description),
		AuthorRef:              principal.ActorRef,
		SyntheticImport:        orig.SyntheticImport,
		AutoPromotedToEvidence: false,
		CorrectionReason:       strings.TrimSpace(req.Reason),
		Revision:               1,
		CreatedAt:              now,
		UpdatedAt:              now,
		AuditTrail: []TimelineAuditEntry{{
			AuditID: newTimelineID("tla"), Timestamp: now, ActorRef: principal.ActorRef,
			Action: "timeline-entry.correct", EntryID: newID, Rationale: strings.TrimSpace(req.Reason),
			CorrelationID: principal.CorrelationID,
		}},
	}
	updatedOld := cloneStoredEntry(orig)
	updatedOld.SupersededByID = newID
	updatedOld.Revision++
	updatedOld.UpdatedAt = now
	updatedOld.AuditTrail = append(updatedOld.AuditTrail, TimelineAuditEntry{
		AuditID: newTimelineID("tla"), Timestamp: now, ActorRef: principal.ActorRef,
		Action: "timeline-entry.superseded", EntryID: orig.Entry.ID, Rationale: strings.TrimSpace(req.Reason),
		CorrelationID: principal.CorrelationID,
	})
	s.store.entries[oldKey] = cloneStoredEntry(updatedOld)
	s.store.entries[newKey] = cloneStoredEntry(newer)
	if err := s.store.persistLocked(); err != nil {
		s.store.entries[oldKey] = orig
		delete(s.store.entries, newKey)
		return StoredTimelineEntry{}, err
	}
	return cloneStoredEntry(newer), nil
}

// DisputeEntry attaches a non-destructive dispute record while preserving the original entry unchanged
// and re-authorizing Case & linked source outside the store lock (P1-2).
func (s *TimelineMutationService) DisputeEntry(ctx context.Context, principal PrincipalIdentity, entryID, reason string) (StoredTimelineEntry, error) {
	return s.disputeEntry(ctx, principal, entryID, 0, reason)
}

// DisputeEntryWithRevision enforces mandatory optimistic concurrency (expectedRev > 0) atomically
// under the durable store lock before appending a non-destructive dispute record (A07).
func (s *TimelineMutationService) DisputeEntryWithRevision(ctx context.Context, principal PrincipalIdentity, entryID string, expectedRev uint64, reason string) (StoredTimelineEntry, error) {
	if expectedRev == 0 {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	return s.disputeEntry(ctx, principal, entryID, expectedRev, reason)
}

func (s *TimelineMutationService) disputeEntry(ctx context.Context, principal PrincipalIdentity, entryID string, expectedRev uint64, reason string) (StoredTimelineEntry, error) {
	if !tlValidStrictID(entryID) || !tlValidText(reason, 500) {
		return StoredTimelineEntry{}, ErrTimelineInvalidInput
	}
	if err := authorizeTimelineMutation(ctx, s.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.dispute", entryID); err != nil {
		return StoredTimelineEntry{}, err
	}
	snap, ok := s.store.Get(principal.TenantRef, entryID)
	if !ok || snap.EnvironmentRef != principal.EnvironmentRef {
		return StoredTimelineEntry{}, ErrTimelineNotFound
	}
	if err := s.authorizeLinkedSource(ctx, principal, snap.CaseID, snap.Entry.SourceRef); err != nil {
		return StoredTimelineEntry{}, err
	}
	k := timelineStoreKey{principal.TenantRef, entryID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return StoredTimelineEntry{}, err
	}
	orig, ok := s.store.entries[k]
	if !ok || orig.EnvironmentRef != principal.EnvironmentRef {
		unlock()
		return StoredTimelineEntry{}, ErrTimelineNotFound
	}
	if orig.Revision != snap.Revision || (expectedRev > 0 && orig.Revision != expectedRev) {
		unlock()
		return StoredTimelineEntry{}, ErrTimelineConflict
	}
	now := s.now()
	updated := cloneStoredEntry(orig)
	updated.Disputes = append(updated.Disputes, TimelineDispute{
		DisputeID: newTimelineID("dsp"), DisputedBy: principal.ActorRef,
		Reason: strings.TrimSpace(reason), DisputedAt: now,
	})
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, TimelineAuditEntry{
		AuditID: newTimelineID("tla"), Timestamp: now, ActorRef: principal.ActorRef,
		Action: "timeline-entry.dispute", EntryID: entryID, Rationale: strings.TrimSpace(reason),
		CorrelationID: principal.CorrelationID,
	})
	s.store.entries[k] = cloneStoredEntry(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.entries[k] = orig
		unlock()
		return StoredTimelineEntry{}, err
	}
	res := cloneStoredEntry(updated)
	// P1-5: Copy successor & predecessor source metadata under lock, then release the Timeline
	// store/file lock BEFORE calling external authorizeLinkedSource (avoiding nested file locks).
	var succMeta, predMeta *StoredTimelineEntry
	if res.SupersededByID != "" {
		if succ, exists := s.store.entries[timelineStoreKey{principal.TenantRef, res.SupersededByID}]; exists {
			cp := cloneStoredEntry(succ)
			succMeta = &cp
		}
	}
	if res.Entry.Supersedes != "" {
		if pred, exists := s.store.entries[timelineStoreKey{principal.TenantRef, res.Entry.Supersedes}]; exists {
			cp := cloneStoredEntry(pred)
			predMeta = &cp
		}
	}
	unlock()

	// F01 / P1-5: Scrub BOTH SupersededByID and Entry.Supersedes outside lock if backing sources are unauthorized/revoked.
	if res.SupersededByID != "" {
		if succMeta == nil || succMeta.EnvironmentRef != principal.EnvironmentRef ||
			s.authorizeLinkedSource(ctx, principal, succMeta.CaseID, succMeta.Entry.SourceRef) != nil {
			res.SupersededByID = ""
		}
	}
	if res.Entry.Supersedes != "" {
		if predMeta == nil || predMeta.EnvironmentRef != principal.EnvironmentRef ||
			s.authorizeLinkedSource(ctx, principal, predMeta.CaseID, predMeta.Entry.SourceRef) != nil {
			res.Entry.Supersedes = ""
		}
	}
	return res, nil
}

type timelineCompletenessDiagnostics struct {
	ObservedCount          int
	InferredCount          int
	UserActionCount        int
	UnauthorizedCount      int
	UnavailableCount       int
	UncertainEntryIDs      []string
	UncertainObservedCount int
	UncertainInferredCount int
	OmittedCount           int
	LimitationMarkers      []string
	Complete               bool
}

func (s *TimelineMutationService) projectDetailedForPrincipal(ctx context.Context, principal PrincipalIdentity, caseID string) (Result, timelineCompletenessDiagnostics, error) {
	res, err := s.projectAuthorizedForPrincipal(ctx, principal, caseID)
	if err != nil {
		return Result{}, timelineCompletenessDiagnostics{}, err
	}
	diag := timelineCompletenessDiagnostics{
		UncertainEntryIDs: []string{},
		LimitationMarkers: []string{},
	}
	visibleByID := make(map[string]ProjectedEntry, len(res.Entries))
	for _, e := range res.Entries {
		visibleByID[e.ID] = e
		if e.Superseded {
			diag.OmittedCount++
			continue
		}
		_, parseErr := time.Parse(time.RFC3339Nano, e.SourceTime)
		if e.TimeUncertain || parseErr != nil {
			diag.UncertainEntryIDs = append(diag.UncertainEntryIDs, e.ID)
			switch e.Kind {
			case "observed":
				diag.UncertainObservedCount++
			case "inferred":
				diag.UncertainInferredCount++
			}
			continue
		}
		switch e.Kind {
		case "observed":
			diag.ObservedCount++
		case "inferred":
			diag.InferredCount++
		case "user-action":
			diag.UserActionCount++
		}
	}
	// Inspect stored Case entries strictly for aggregate unauthorized/unavailable diagnostics
	// without ever disclosing protected entry IDs or payloads (INV-C09).
	stored := s.store.ListCaseEntries(principal.TenantRef, principal.EnvironmentRef, caseID)
	for _, rec := range stored {
		if _, shown := visibleByID[rec.Entry.ID]; shown {
			continue
		}
		ident, rErr := s.sources.ResolveSourceIdentity(ctx, principal.TenantRef, principal.EnvironmentRef, caseID, rec.Entry.SourceRef)
		if rErr != nil || ident.Reference != rec.Entry.SourceRef ||
			ident.Tenant != principal.TenantRef || ident.Environment != principal.EnvironmentRef || ident.CaseID != caseID {
			diag.UnavailableCount++
			continue
		}
		perm, supported := canonicalSourceReadPermission(ident.Kind)
		if !supported {
			diag.UnavailableCount++
			continue
		}
		dec, aErr := s.sources.AuthorizeSourceRead(ctx, principal, ident, perm)
		if aErr != nil {
			diag.UnavailableCount++
			continue
		}
		switch dec {
		case "missing", "unknown":
			diag.UnavailableCount++
		case "allow":
			diag.OmittedCount++
		default:
			diag.UnauthorizedCount++
		}
	}
	markerSet := make(map[string]bool)
	if diag.UnavailableCount > 0 {
		markerSet["unavailable"] = true
	}
	if diag.UnauthorizedCount > 0 {
		markerSet["unauthorized"] = true
	}
	if len(diag.UncertainEntryIDs) > 0 {
		markerSet["uncertain-temporality"] = true
	}
	if diag.OmittedCount > 0 {
		markerSet["omitted"] = true
	}
	if res.Status == "partial" || res.Status == "filtered" || res.Status == "uncertain" ||
		diag.UnavailableCount > 0 || diag.UnauthorizedCount > 0 || len(diag.UncertainEntryIDs) > 0 {
		markerSet["partial"] = true
	}
	for m := range markerSet {
		diag.LimitationMarkers = append(diag.LimitationMarkers, m)
	}
	sort.Strings(diag.LimitationMarkers)
	diag.Complete = res.Status == "allow" && diag.UnavailableCount == 0 && diag.UnauthorizedCount == 0 && len(diag.UncertainEntryIDs) == 0
	return res, diag, nil
}

type PeriodComparison struct {
	CaseID               string   `json:"case_id"`
	PeriodAEntryIDs      []string `json:"period_a_entry_ids"`
	PeriodBEntryIDs      []string `json:"period_b_entry_ids"`
	PeriodACount         int      `json:"period_a_count"`
	PeriodBCount         int      `json:"period_b_count"`
	PeriodAObservedCount int      `json:"period_a_observed_count"`
	PeriodAInferredCount int      `json:"period_a_inferred_count"`
	PeriodBObservedCount int      `json:"period_b_observed_count"`
	PeriodBInferredCount int      `json:"period_b_inferred_count"`
	Delta                int      `json:"delta"`
	Complete             bool     `json:"complete"`
	AnalysisStatus       string   `json:"analysis_status"` // "complete", "partial", "incomplete"
	UnauthorizedCount    int      `json:"unauthorized_count"`
	UnavailableCount     int      `json:"unavailable_count"`
	UncertainCount       int      `json:"uncertain_count"`
	OmittedCount         int      `json:"omitted_count"`
	LimitationMarkers    []string `json:"limitation_markers,omitempty"`
}

func (s *TimelineMutationService) ComparePeriods(ctx context.Context, principal PrincipalIdentity, caseID string, aStart, aEnd, bStart, bEnd time.Time) (PeriodComparison, error) {
	if !aStart.Before(aEnd) || !bStart.Before(bEnd) {
		return PeriodComparison{}, ErrTimelineInvalidInput
	}
	res, diag, err := s.projectDetailedForPrincipal(ctx, principal, caseID)
	if err != nil {
		return PeriodComparison{}, err
	}
	comp := PeriodComparison{
		CaseID:            caseID,
		PeriodAEntryIDs:   []string{},
		PeriodBEntryIDs:   []string{},
		Complete:          diag.Complete,
		AnalysisStatus:    "complete",
		UnauthorizedCount: diag.UnauthorizedCount,
		UnavailableCount:  diag.UnavailableCount,
		UncertainCount:    len(diag.UncertainEntryIDs),
		OmittedCount:      diag.OmittedCount,
		LimitationMarkers: append([]string(nil), diag.LimitationMarkers...),
	}
	if !diag.Complete {
		if diag.UnauthorizedCount > 0 || diag.UnavailableCount > 0 {
			comp.AnalysisStatus = "incomplete"
		} else {
			comp.AnalysisStatus = "partial"
		}
	}
	for _, e := range res.Entries {
		if e.TimeUncertain || e.Superseded {
			continue
		}
		ts, parseErr := time.Parse(time.RFC3339Nano, e.SourceTime)
		if parseErr != nil {
			continue
		}
		if !ts.Before(aStart) && ts.Before(aEnd) {
			comp.PeriodAEntryIDs = append(comp.PeriodAEntryIDs, e.ID)
			if e.Kind == "observed" {
				comp.PeriodAObservedCount++
			} else if e.Kind == "inferred" {
				comp.PeriodAInferredCount++
			}
		}
		if !ts.Before(bStart) && ts.Before(bEnd) {
			comp.PeriodBEntryIDs = append(comp.PeriodBEntryIDs, e.ID)
			if e.Kind == "observed" {
				comp.PeriodBObservedCount++
			} else if e.Kind == "inferred" {
				comp.PeriodBInferredCount++
			}
		}
	}
	comp.PeriodACount = len(comp.PeriodAEntryIDs)
	comp.PeriodBCount = len(comp.PeriodBEntryIDs)
	comp.Delta = comp.PeriodBCount - comp.PeriodACount
	return comp, nil
}

type TemporalGap struct {
	FromEntryID       string        `json:"from_entry_id"`
	ToEntryID         string        `json:"to_entry_id"`
	FromKind          string        `json:"from_kind,omitempty"`
	ToKind            string        `json:"to_kind,omitempty"`
	FromTime          time.Time     `json:"from_time"`
	ToTime            time.Time     `json:"to_time"`
	Duration          time.Duration `json:"duration"`
	Classification    string        `json:"classification"` // "true-temporal-gap", "inferred-bounded-gap", "incomplete-window-gap"
	TrueTemporalGap   bool          `json:"true_temporal_gap"`
	LimitationMarkers []string      `json:"limitation_markers,omitempty"`
}

// GapAnalysisReport explicitly distinguishes true temporal gaps from incomplete/unauthorized/
// unavailable/uncertain/omitted data and observed vs inferred entries (INV-C09).
type GapAnalysisReport struct {
	CaseID                 string        `json:"case_id"`
	Complete               bool          `json:"complete"`
	AnalysisStatus         string        `json:"analysis_status"` // "complete", "partial", "incomplete"
	Gaps                   []TemporalGap `json:"gaps"`
	ObservedCount          int           `json:"observed_count"`
	InferredCount          int           `json:"inferred_count"`
	UserActionCount        int           `json:"user_action_count"`
	UnauthorizedCount      int           `json:"unauthorized_count"`
	UnavailableCount       int           `json:"unavailable_count"`
	UncertainCount         int           `json:"uncertain_count"`
	UncertainObservedCount int           `json:"uncertain_observed_count"`
	UncertainInferredCount int           `json:"uncertain_inferred_count"`
	OmittedCount           int           `json:"omitted_count"`
	LimitationMarkers      []string      `json:"limitation_markers,omitempty"`
}

func (s *TimelineMutationService) AnalyzeTemporalGaps(ctx context.Context, principal PrincipalIdentity, caseID string, minGap time.Duration) (GapAnalysisReport, error) {
	if minGap <= 0 {
		return GapAnalysisReport{}, ErrTimelineInvalidInput
	}
	res, diag, err := s.projectDetailedForPrincipal(ctx, principal, caseID)
	if err != nil {
		return GapAnalysisReport{}, err
	}
	gaps := make([]TemporalGap, 0)
	var prevID, prevKind string
	var prevTime time.Time
	for _, e := range res.Entries {
		if e.TimeUncertain || e.Superseded {
			continue
		}
		ts, parseErr := time.Parse(time.RFC3339Nano, e.SourceTime)
		if parseErr != nil {
			continue
		}
		if !prevTime.IsZero() && ts.Sub(prevTime) >= minGap {
			classification := "true-temporal-gap"
			isTrueGap := diag.Complete && prevKind == "observed" && e.Kind == "observed"
			markers := append([]string(nil), diag.LimitationMarkers...)
			if !diag.Complete {
				classification = "incomplete-window-gap"
			} else if prevKind != "observed" || e.Kind != "observed" {
				classification = "inferred-bounded-gap"
			} else {
				markers = append(markers, "true-temporal-gap")
				sort.Strings(markers)
			}
			gaps = append(gaps, TemporalGap{
				FromEntryID:       prevID,
				ToEntryID:         e.ID,
				FromKind:          prevKind,
				ToKind:            e.Kind,
				FromTime:          prevTime,
				ToTime:            ts,
				Duration:          ts.Sub(prevTime),
				Classification:    classification,
				TrueTemporalGap:   isTrueGap,
				LimitationMarkers: markers,
			})
		}
		prevID = e.ID
		prevKind = e.Kind
		prevTime = ts
	}
	status := "complete"
	if !diag.Complete {
		if diag.UnauthorizedCount > 0 || diag.UnavailableCount > 0 {
			status = "incomplete"
		} else {
			status = "partial"
		}
	}
	return GapAnalysisReport{
		CaseID:                 caseID,
		Complete:               diag.Complete,
		AnalysisStatus:         status,
		Gaps:                   gaps,
		ObservedCount:          diag.ObservedCount,
		InferredCount:          diag.InferredCount,
		UserActionCount:        diag.UserActionCount,
		UnauthorizedCount:      diag.UnauthorizedCount,
		UnavailableCount:       diag.UnavailableCount,
		UncertainCount:         len(diag.UncertainEntryIDs),
		UncertainObservedCount: diag.UncertainObservedCount,
		UncertainInferredCount: diag.UncertainInferredCount,
		OmittedCount:           diag.OmittedCount,
		LimitationMarkers:      append([]string(nil), diag.LimitationMarkers...),
	}, nil
}

func (s *TimelineMutationService) DetectTemporalGaps(ctx context.Context, principal PrincipalIdentity, caseID string, minGap time.Duration) ([]TemporalGap, error) {
	rep, err := s.AnalyzeTemporalGaps(ctx, principal, caseID, minGap)
	if err != nil {
		return nil, err
	}
	return rep.Gaps, nil
}

type ReplayContext struct {
	ReplayID          string           `json:"replay_id"`
	CaseID            string           `json:"case_id"`
	TenantRef         string           `json:"tenant_ref"`
	EnvironmentRef    string           `json:"environment_ref"`
	State             string           `json:"state"` // "ready-for-review", "partial"
	OrderedEntries    []ProjectedEntry `json:"ordered_entries"`
	UnauthorizedCount int              `json:"unauthorized_count,omitempty"`
	UnavailableCount  int              `json:"unavailable_count,omitempty"`
	UncertainCount    int              `json:"uncertain_count,omitempty"`
	LimitationMarkers []string         `json:"limitation_markers,omitempty"`
	EntriesMutated    bool             `json:"entries_mutated"`
	PreparedAt        time.Time        `json:"prepared_at"`
}

// PrepareReplayContext builds a CAP-INV-112 non-mutating Case Replay snapshot sequence from authorized Timeline entries.
func (s *TimelineMutationService) PrepareReplayContext(ctx context.Context, principal PrincipalIdentity, caseID string) (ReplayContext, error) {
	res, diag, err := s.projectDetailedForPrincipal(ctx, principal, caseID)
	if err != nil {
		return ReplayContext{}, err
	}
	state := "ready-for-review"
	if !diag.Complete || res.Status == "partial" || res.Status == "filtered" || res.Status == "uncertain" || len(res.Entries) == 0 {
		state = "partial"
	}
	return ReplayContext{
		ReplayID:          newTimelineID("rpl"),
		CaseID:            caseID,
		TenantRef:         principal.TenantRef,
		EnvironmentRef:    principal.EnvironmentRef,
		State:             state,
		OrderedEntries:    append([]ProjectedEntry(nil), res.Entries...),
		UnauthorizedCount: diag.UnauthorizedCount,
		UnavailableCount:  diag.UnavailableCount,
		UncertainCount:    len(diag.UncertainEntryIDs),
		LimitationMarkers: append([]string(nil), diag.LimitationMarkers...),
		EntriesMutated:    false,
		PreparedAt:        s.now(),
	}, nil
}

type ReportCitation struct {
	EntryID      string `json:"entry_id"`
	EntryVersion int    `json:"entry_version"`
	Kind         string `json:"kind"`
	SourceTime   string `json:"source_time"`
	SourceRef    string `json:"source_ref"`
	Superseded   bool   `json:"superseded,omitempty"`
}

type ReportExportContext struct {
	PrepID            string           `json:"prep_id"`
	CaseID            string           `json:"case_id"`
	TenantRef         string           `json:"tenant_ref"`
	EnvironmentRef    string           `json:"environment_ref"`
	State             string           `json:"state"` // "ready-for-review", "incomplete"
	Citations         []ReportCitation `json:"citations"`
	FilteredOmissions int              `json:"filtered_omissions"`
	UnauthorizedCount int              `json:"unauthorized_count,omitempty"`
	UnavailableCount  int              `json:"unavailable_count,omitempty"`
	UncertainCount    int              `json:"uncertain_count,omitempty"`
	LimitationMarkers []string         `json:"limitation_markers,omitempty"`
	ReportEngineOwned bool             `json:"report_engine_owned"`
	PreparedBy        string           `json:"prepared_by"`
	PreparedAt        time.Time        `json:"prepared_at"`
}

// PrepareReportExportContext builds a CAP-INV-114 editorial report preparation block with versioned citations
// and explicit redaction/omission counts without owning a Reporting Engine or export format.
func (s *TimelineMutationService) PrepareReportExportContext(ctx context.Context, principal PrincipalIdentity, caseID string) (ReportExportContext, error) {
	if err := validateTimelinePrincipal(ctx, principal, PermReportManage); err != nil {
		return ReportExportContext{}, err
	}
	res, diag, err := s.projectDetailedForPrincipal(ctx, principal, caseID)
	if err != nil {
		return ReportExportContext{}, err
	}
	omissions := diag.UnauthorizedCount + diag.UnavailableCount
	cites := make([]ReportCitation, 0, len(res.Entries))
	for _, e := range res.Entries {
		cites = append(cites, ReportCitation{
			EntryID: e.ID, EntryVersion: e.Version, Kind: e.Kind,
			SourceTime: e.SourceTime, SourceRef: e.SourceRef, Superseded: e.Superseded,
		})
	}
	state := "ready-for-review"
	if len(cites) == 0 || omissions > 0 || !diag.Complete || res.Status == "partial" {
		state = "incomplete"
	}
	return ReportExportContext{
		PrepID:            newTimelineID("rpt"),
		CaseID:            caseID,
		TenantRef:         principal.TenantRef,
		EnvironmentRef:    principal.EnvironmentRef,
		State:             state,
		Citations:         cites,
		FilteredOmissions: omissions,
		UnauthorizedCount: diag.UnauthorizedCount,
		UnavailableCount:  diag.UnavailableCount,
		UncertainCount:    len(diag.UncertainEntryIDs),
		LimitationMarkers: append([]string(nil), diag.LimitationMarkers...),
		ReportEngineOwned: false,
		PreparedBy:        principal.ActorRef,
		PreparedAt:        s.now(),
	}, nil
}

func (s *TimelineMutationService) projectAuthorizedForPrincipal(ctx context.Context, principal PrincipalIdentity, caseID string) (Result, error) {
	if err := validateTimelinePrincipal(ctx, principal, timelineReadPermission); err != nil {
		return Result{}, err
	}
	if !tlValidStrictID(caseID) {
		return Result{}, ErrTimelineInvalidInput
	}
	prov, err := NewCanonicalTimelineProvider(func(*http.Request) (PrincipalIdentity, error) {
		return principal, nil
	}, s.store, s.cases, s.sources)
	if err != nil {
		return Result{}, err
	}
	pCtx := context.WithValue(ctx, canonicalPrincipalCtxKey{}, principal)
	res := OpenCaseTimeline(pCtx, Scope{Tenant: principal.TenantRef, Environment: principal.EnvironmentRef}, caseID, prov, prov, prov, prov)
	if res.Status == "deny" {
		return Result{}, ErrTimelineUnauthorized
	}
	return res, nil
}

// -------------------------------------------------------------------------
// CanonicalTimelineProvider — Real Production Implementation of All 6 HTTP Interfaces
// -------------------------------------------------------------------------

type canonicalPrincipalCtxKey struct{}

// CanonicalTimelineProvider implements CaseTimelineSessionResolver, AccessChecker, CaseListCatalog,
// CaseTimelineCatalog, EntryResolver, and SourceOwnerResolver over durable FileTimelineEntryStore + real owner ports.
type CanonicalTimelineProvider struct {
	authenticate func(*http.Request) (PrincipalIdentity, error)
	store        *FileTimelineEntryStore
	cases        CaseAuthorityPort
	sources      SourceAuthorityPort
}

func NewCanonicalTimelineProvider(
	authenticate func(*http.Request) (PrincipalIdentity, error),
	store *FileTimelineEntryStore,
	cases CaseAuthorityPort,
	sources SourceAuthorityPort,
) (*CanonicalTimelineProvider, error) {
	if authenticate == nil || store == nil || missingAuthority(cases) || missingAuthority(sources) {
		return nil, ErrTimelineStoreInvalid
	}
	return &CanonicalTimelineProvider{
		authenticate: authenticate,
		store:        store,
		cases:        cases,
		sources:      sources,
	}, nil
}

func (p *CanonicalTimelineProvider) ResolveCaseTimelineSession(r *http.Request) (context.Context, Scope, error) {
	ctx, principal, err := p.ResolveTimelinePrincipal(r)
	if err != nil {
		return nil, Scope{}, err
	}
	return ctx, Scope{Tenant: principal.TenantRef, Environment: principal.EnvironmentRef}, nil
}

// ResolveTimelinePrincipal implements TimelinePrincipalSessionResolver over the canonical authenticator.
func (p *CanonicalTimelineProvider) ResolveTimelinePrincipal(r *http.Request) (context.Context, PrincipalIdentity, error) {
	if p == nil || p.authenticate == nil || r == nil {
		return nil, PrincipalIdentity{}, ErrTimelineUnauthorized
	}
	principal, err := p.authenticate(r)
	if err != nil || validateTimelinePrincipal(r.Context(), principal, "") != nil {
		return nil, PrincipalIdentity{}, ErrTimelineUnauthorized
	}
	ctx := context.WithValue(r.Context(), canonicalPrincipalCtxKey{}, principal)
	return ctx, principal, nil
}

func (p *CanonicalTimelineProvider) CheckAccess(ctx context.Context, req AccessRequest) (string, error) {
	principal, ok := ctx.Value(canonicalPrincipalCtxKey{}).(PrincipalIdentity)
	if !ok || validateTimelinePrincipal(ctx, principal, "") != nil {
		return "deny", nil
	}
	if req.Tenant != principal.TenantRef || req.Environment != principal.EnvironmentRef {
		return "deny", nil
	}
	switch req.Resource {
	case "case":
		if req.Permission != caseReadPermission || req.ObjectID != req.CaseID {
			return "deny", nil
		}
		return p.cases.AuthorizeCaseRead(ctx, principal, req.CaseID)
	case "timeline-entry":
		if req.Permission != timelineReadPermission || !tlHasPerm(principal.Permissions, timelineReadPermission) {
			return "deny", nil
		}
		rec, exists := p.store.Get(req.Tenant, req.ObjectID)
		if !exists || rec.EnvironmentRef != req.Environment || rec.CaseID != req.CaseID {
			return "deny", nil
		}
		return "allow", nil
	default:
		expectedPerm, supported := canonicalSourceReadPermission(req.Resource)
		if !supported || req.Permission != expectedPerm {
			return "deny", nil
		}
		ident := SourceOwnerIdentity{
			Kind: req.Resource, ObjectID: req.ObjectID,
			Tenant: req.Tenant, Environment: req.Environment, CaseID: req.CaseID,
		}
		return p.sources.AuthorizeSourceRead(ctx, principal, ident, req.Permission)
	}
}

func (p *CanonicalTimelineProvider) ListCandidateCaseIDs(ctx context.Context, scope Scope) ([]string, error) {
	principal, ok := ctx.Value(canonicalPrincipalCtxKey{}).(PrincipalIdentity)
	if !ok || validateTimelinePrincipal(ctx, principal, "") != nil || scope.Tenant != principal.TenantRef || scope.Environment != principal.EnvironmentRef {
		return nil, ErrTimelineUnauthorized
	}
	return p.cases.ListCasesForScope(ctx, scope.Tenant, scope.Environment)
}

func (p *CanonicalTimelineProvider) ListCaseEntryIDs(ctx context.Context, req AccessRequest) ([]string, error) {
	principal, ok := ctx.Value(canonicalPrincipalCtxKey{}).(PrincipalIdentity)
	if !ok || validateTimelinePrincipal(ctx, principal, timelineReadPermission) != nil || req.Tenant != principal.TenantRef || req.Environment != principal.EnvironmentRef {
		return nil, ErrTimelineUnauthorized
	}
	if dec, err := p.cases.AuthorizeCaseRead(ctx, principal, req.CaseID); err != nil || dec != "allow" {
		return nil, ErrTimelineUnauthorized
	}
	entries := p.store.ListCaseEntries(req.Tenant, req.Environment, req.CaseID)
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.Entry.ID)
	}
	return ids, nil
}

func (p *CanonicalTimelineProvider) ResolveEntry(ctx context.Context, req AccessRequest) (Entry, error) {
	principal, ok := ctx.Value(canonicalPrincipalCtxKey{}).(PrincipalIdentity)
	if !ok || validateTimelinePrincipal(ctx, principal, timelineReadPermission) != nil || req.Tenant != principal.TenantRef || req.Environment != principal.EnvironmentRef {
		return Entry{}, ErrTimelineUnauthorized
	}
	if dec, err := p.cases.AuthorizeCaseRead(ctx, principal, req.CaseID); err != nil || dec != "allow" {
		return Entry{}, ErrTimelineUnauthorized
	}
	rec, exists := p.store.Get(req.Tenant, req.ObjectID)
	if !exists || rec.EnvironmentRef != req.Environment || rec.CaseID != req.CaseID {
		return Entry{}, ErrTimelineNotFound
	}
	return rec.Entry, nil
}

func (p *CanonicalTimelineProvider) ResolveSource(ctx context.Context, req AccessRequest) (SourceOwnerIdentity, error) {
	principal, ok := ctx.Value(canonicalPrincipalCtxKey{}).(PrincipalIdentity)
	if !ok || validateTimelinePrincipal(ctx, principal, timelineReadPermission) != nil || req.Tenant != principal.TenantRef || req.Environment != principal.EnvironmentRef {
		return SourceOwnerIdentity{}, ErrTimelineUnauthorized
	}
	if dec, err := p.cases.AuthorizeCaseRead(ctx, principal, req.CaseID); err != nil || dec != "allow" {
		return SourceOwnerIdentity{}, ErrTimelineUnauthorized
	}
	return p.sources.ResolveSourceIdentity(ctx, req.Tenant, req.Environment, req.CaseID, req.ObjectID)
}

func tlValidStrictID(v string) bool {
	if len(v) == 0 || len(v) > 128 || invalidScope(v) {
		return false
	}
	trimmed := strings.TrimSpace(v)
	if trimmed != v || trimmed == "%" || strings.EqualFold(trimmed, "all") ||
		strings.ContainsAny(v, "*%") {
		return false
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func tlHasUnsafeRunes(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return true
		}
	}
	return false
}

func tlValidTimeField(s string) bool {
	return len(s) > 0 && len(s) <= 64 && utf8.ValidString(s) && !tlHasUnsafeRunes(s) && !tlContainsSecret(s)
}

func validateTimelinePrincipal(ctx context.Context, p PrincipalIdentity, requiredPerm string) error {
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !tlValidStrictID(p.ActorRef) || !tlValidStrictID(p.TenantRef) || !tlValidStrictID(p.EnvironmentRef) {
		return ErrTimelineUnauthorized
	}
	if p.CorrelationID != "" && (!tlValidStrictID(p.CorrelationID) || tlContainsSecret(p.CorrelationID)) {
		return ErrTimelineInvalidInput
	}
	if !tlContainsScope(p.AuthorizedTenants, p.TenantRef) || !tlContainsScope(p.AuthorizedEnvironments, p.EnvironmentRef) {
		return ErrTimelineUnauthorized
	}
	if requiredPerm != "" && !tlHasPerm(p.Permissions, requiredPerm) {
		return ErrTimelineUnauthorized
	}
	return nil
}

func checkTimelineClass2(ctx context.Context, policy TimelineClass2PolicyPort, p PrincipalIdentity, capID, action, target string) error {
	if missingAuthority(policy) {
		return ErrTimelinePolicyReq
	}
	allowed, _, err := policy.CheckClass2Authority(ctx, TimelineClass2Request{
		Capability: capID, Action: action, TenantRef: p.TenantRef, EnvironmentID: p.EnvironmentRef,
		ActorRef: p.ActorRef, TargetRef: target, CorrelationID: p.CorrelationID,
	})
	if err != nil || !allowed {
		return ErrTimelineUnauthorized
	}
	return nil
}

func authorizeTimelineMutation(ctx context.Context, policy TimelineClass2PolicyPort, p PrincipalIdentity, requiredPerm, capID, action, target string) error {
	if err := validateTimelinePrincipal(ctx, p, requiredPerm); err != nil {
		return err
	}
	return checkTimelineClass2(ctx, policy, p, capID, action, target)
}

func tlContainsScope(list []string, want string) bool {
	if !tlValidStrictID(want) {
		return false
	}
	for _, v := range list {
		if v == want && tlValidStrictID(v) {
			return true
		}
	}
	return false
}

func tlHasPerm(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}

func tlValidText(s string, maxLen int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= maxLen && utf8.ValidString(s) && !tlHasUnsafeRunes(s) && !tlContainsSecret(s)
}

func tlValidOptionalText(s string, maxLen int) bool {
	return len(s) <= maxLen && utf8.ValidString(s) && !tlHasUnsafeRunes(s) && !tlContainsSecret(s)
}

func readBoundedTimelineFile(path string, maxBytes int) ([]byte, bool, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, false, fmt.Errorf("%w: invalid snapshot path", ErrTimelineStoreInvalid)
	}
	info, err := os.Lstat(cleanPath) // #nosec G703 -- validated local durable timeline snapshot path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: stat: %v", ErrTimelineStoreInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: non-regular snapshot", ErrTimelineStoreInvalid)
	}
	f, err := os.Open(cleanPath) // #nosec G304,G703 -- validated local durable regular-file snapshot path checked via Lstat + SameFile
	if err != nil {
		return nil, false, fmt.Errorf("%w: open: %v", ErrTimelineStoreInvalid, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, false, fmt.Errorf("%w: file identity mismatch", ErrTimelineStoreInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w: read: %v", ErrTimelineStoreInvalid, err)
	}
	if len(raw) > maxBytes {
		return nil, false, fmt.Errorf("%w: snapshot exceeds size bound", ErrTimelineStoreInvalid)
	}
	return raw, true, nil
}

func writeBoundedTimelineFile(path, tmpPattern string, v any, maxBytes int) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: target not regular file", ErrTimelineStoreInvalid)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: serialized snapshot exceeds bound", ErrTimelineStoreInvalid)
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
	return syncTimelineDir(dir)
}
