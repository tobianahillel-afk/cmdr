package eventsearch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------
// Canonical Telemetry Read / Redaction / Raw / Aggregation Policy (INV-S01)
// -------------------------------------------------------------------------

// TelemetryReadRequest carries immutable server-side scope, actor, job, source,
// event, and optional aggregation attributes for unified read authorization across
// Event Search, Event Inspection, aggregations, and business consumers.
type TelemetryReadRequest struct {
	ActorRef       string
	TenantRef      string
	EnvironmentRef string
	JobID          string
	RunID          string
	Source         string
	EventRef       string
	AggregateField string
}

// TelemetryReadDecision represents the canonical server-side read/redaction/raw/
// rendered/aggregation authority verdict for a single telemetry scope or event.
type TelemetryReadDecision struct {
	Allowed              bool
	SearchJobReadAllowed bool
	TelemetryReadAllowed bool
	RawAllowed           bool
	RenderedAllowed      bool
	RawGranted           bool
	RenderedGranted      bool
	AggregateAllowed     bool
	RedactedFields       map[string]bool
}

// Clone returns a deep copy of d.
func (d TelemetryReadDecision) Clone() TelemetryReadDecision {
	if len(d.RedactedFields) == 0 {
		d.RedactedFields = nil
		return d
	}
	cp := make(map[string]bool, len(d.RedactedFields))
	for k, v := range d.RedactedFields {
		if v {
			cp[k] = true
		}
	}
	d.RedactedFields = cp
	return d
}

// TelemetryReadPolicy is the single canonical authority contract shared across
// Event Search results, aggregations, Event Inspector projections, and business consumers.
// Caller-supplied AuthorizedSources / Permissions / RawAccessAllowed flags MUST NEVER
// be trusted as authority without evaluating TelemetryReadPolicy.
type TelemetryReadPolicy interface {
	EvaluateTelemetryRead(ctx context.Context, req TelemetryReadRequest) (TelemetryReadDecision, error)
}

type readPolicyActorScopeKey struct {
	actorRef string
	tenant   string
	env      string
}

type readPolicyActorSourceKey struct {
	actorRef string
	tenant   string
	env      string
	source   string
}

type readPolicyScopeGrant struct {
	searchJobRead bool
	telemetryRead bool
	rawAllowed    bool
	renderedAllow bool
	aggregate     bool
	redacted      map[string]bool
}

// CanonicalTelemetryReadPolicy is a fail-closed, thread-safe, live-revocable first-party
// implementation of TelemetryReadPolicy using typed struct keys (zero delimiter collisions).
type CanonicalTelemetryReadPolicy struct {
	mu           sync.RWMutex
	scopeGrants  map[readPolicyActorScopeKey]readPolicyScopeGrant
	sourceGrants map[readPolicyActorSourceKey]bool
	sourceRedact map[readPolicyActorSourceKey]map[string]bool
	globalRedact map[freshnessKey]map[string]bool
}

// NewCanonicalTelemetryReadPolicy constructs an empty fail-closed CanonicalTelemetryReadPolicy.
func NewCanonicalTelemetryReadPolicy() *CanonicalTelemetryReadPolicy {
	return &CanonicalTelemetryReadPolicy{
		scopeGrants:  make(map[readPolicyActorScopeKey]readPolicyScopeGrant),
		sourceGrants: make(map[readPolicyActorSourceKey]bool),
		sourceRedact: make(map[readPolicyActorSourceKey]map[string]bool),
		globalRedact: make(map[freshnessKey]map[string]bool),
	}
}

// GrantScope grants or updates an actor's live read/raw/rendered/aggregation privileges
// strictly for (actorRef, tenantRef, envRef). Rejects wildcards and invalid identifiers.
func (p *CanonicalTelemetryReadPolicy) GrantScope(
	actorRef, tenantRef, envRef string,
	searchJobRead, telemetryRead, rawAllowed, renderedAllowed, aggregateAllowed bool,
	redactedFields ...string,
) {
	if p == nil ||
		!validOpaqueReference(actorRef) || isWildcardScope(actorRef) ||
		!validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) {
		return
	}
	red := make(map[string]bool, len(redactedFields))
	for _, f := range redactedFields {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			red[trimmed] = true
		}
	}
	p.mu.Lock()
	p.scopeGrants[readPolicyActorScopeKey{actorRef: actorRef, tenant: tenantRef, env: envRef}] = readPolicyScopeGrant{
		searchJobRead: searchJobRead,
		telemetryRead: telemetryRead,
		rawAllowed:    rawAllowed,
		renderedAllow: renderedAllowed,
		aggregate:     aggregateAllowed,
		redacted:      red,
	}
	p.mu.Unlock()
}

// RevokeScope immediately revokes all read privileges for (actorRef, tenantRef, envRef).
func (p *CanonicalTelemetryReadPolicy) RevokeScope(actorRef, tenantRef, envRef string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.scopeGrants, readPolicyActorScopeKey{actorRef: actorRef, tenant: tenantRef, env: envRef})
	p.mu.Unlock()
}

// GrantSource authorizes actorRef to read a specific source within (tenantRef, envRef).
func (p *CanonicalTelemetryReadPolicy) GrantSource(actorRef, tenantRef, envRef, source string, redactedFields ...string) {
	if p == nil ||
		!validOpaqueReference(actorRef) || isWildcardScope(actorRef) ||
		!validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) ||
		!validOpaqueReference(source) || isWildcardScope(source) {
		return
	}
	key := readPolicyActorSourceKey{actorRef: actorRef, tenant: tenantRef, env: envRef, source: source}
	p.mu.Lock()
	p.sourceGrants[key] = true
	if len(redactedFields) > 0 {
		red := make(map[string]bool, len(redactedFields))
		for _, f := range redactedFields {
			if trimmed := strings.TrimSpace(f); trimmed != "" {
				red[trimmed] = true
			}
		}
		p.sourceRedact[key] = red
	} else {
		delete(p.sourceRedact, key)
	}
	p.mu.Unlock()
}

// RevokeSource immediately revokes actorRef's read access to a single source.
func (p *CanonicalTelemetryReadPolicy) RevokeSource(actorRef, tenantRef, envRef, source string) {
	if p == nil {
		return
	}
	key := readPolicyActorSourceKey{actorRef: actorRef, tenant: tenantRef, env: envRef, source: source}
	p.mu.Lock()
	delete(p.sourceGrants, key)
	delete(p.sourceRedact, key)
	p.mu.Unlock()
}

// SetSourceRedactedFields marks classified fields as redacted for ALL actors reading
// (tenantRef, envRef, source) across Search, Inspector, and aggregations.
func (p *CanonicalTelemetryReadPolicy) SetSourceRedactedFields(tenantRef, envRef, source string, fields ...string) {
	if p == nil ||
		!validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) ||
		!validOpaqueReference(source) || isWildcardScope(source) {
		return
	}
	red := make(map[string]bool, len(fields))
	for _, f := range fields {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			red[trimmed] = true
		}
	}
	p.mu.Lock()
	if len(red) == 0 {
		delete(p.globalRedact, freshnessKey{tenantRef: tenantRef, envRef: envRef, source: source})
	} else {
		p.globalRedact[freshnessKey{tenantRef: tenantRef, envRef: envRef, source: source}] = red
	}
	p.mu.Unlock()
}

// AuthorizeSource implements per-actor source authorization checks cleanly.
func (p *CanonicalTelemetryReadPolicy) AuthorizeSource(ctx context.Context, actorRef, tenantRef, envRef, source string) bool {
	if p == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	dec, err := p.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
		ActorRef:       actorRef,
		TenantRef:      tenantRef,
		EnvironmentRef: envRef,
		Source:         source,
	})
	return err == nil && dec.Allowed && dec.TelemetryReadAllowed
}

// EvaluateTelemetryRead evaluates canonical live read, raw, rendered, aggregation, and
// field-redaction authority fail-closed.
func (p *CanonicalTelemetryReadPolicy) EvaluateTelemetryRead(ctx context.Context, req TelemetryReadRequest) (TelemetryReadDecision, error) {
	if p == nil {
		return TelemetryReadDecision{}, ErrOperationUnauthorized
	}
	if ctx == nil {
		return TelemetryReadDecision{}, context.Canceled
	}
	if ctx.Err() != nil {
		return TelemetryReadDecision{}, ctx.Err()
	}
	if !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) ||
		!validOpaqueReference(req.TenantRef) || isWildcardScope(req.TenantRef) ||
		!validOpaqueReference(req.EnvironmentRef) || isWildcardScope(req.EnvironmentRef) {
		return TelemetryReadDecision{}, nil
	}
	if req.Source != "" && (!validOpaqueReference(req.Source) || isWildcardScope(req.Source)) {
		return TelemetryReadDecision{}, nil
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	grant, ok := p.scopeGrants[readPolicyActorScopeKey{actorRef: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef}]
	if !ok {
		return TelemetryReadDecision{}, nil
	}
	if req.Source != "" {
		if !p.sourceGrants[readPolicyActorSourceKey{actorRef: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, source: req.Source}] {
			return TelemetryReadDecision{
				Allowed:              false,
				SearchJobReadAllowed: grant.searchJobRead,
				TelemetryReadAllowed: false,
			}, nil
		}
	}

	redacted := make(map[string]bool)
	for f := range grant.redacted {
		redacted[f] = true
	}
	if req.Source != "" {
		for f := range p.sourceRedact[readPolicyActorSourceKey{actorRef: req.ActorRef, tenant: req.TenantRef, env: req.EnvironmentRef, source: req.Source}] {
			redacted[f] = true
		}
		for f := range p.globalRedact[freshnessKey{tenantRef: req.TenantRef, envRef: req.EnvironmentRef, source: req.Source}] {
			redacted[f] = true
		}
	}
	if len(redacted) == 0 {
		redacted = nil
	}

	aggAllowed := grant.aggregate && grant.telemetryRead && grant.searchJobRead
	if aggField := strings.TrimSpace(req.AggregateField); aggField != "" && isFieldRedacted(redacted, aggField) {
		aggAllowed = false
	}
	redactionsActive := len(redacted) > 0
	return TelemetryReadDecision{
		Allowed:              grant.telemetryRead,
		SearchJobReadAllowed: grant.searchJobRead,
		TelemetryReadAllowed: grant.telemetryRead,
		RawAllowed:           grant.rawAllowed && grant.telemetryRead && !redactionsActive,
		RenderedAllowed:      grant.renderedAllow && grant.telemetryRead && !redactionsActive,
		RawGranted:           grant.rawAllowed && grant.telemetryRead,
		RenderedGranted:      grant.renderedAllow && grant.telemetryRead,
		AggregateAllowed:     aggAllowed,
		RedactedFields:       redacted,
	}, nil
}

func isFieldRedacted(redacted map[string]bool, field string) bool {
	if len(redacted) == 0 {
		return false
	}
	if redacted[field] {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(field))
	for k, v := range redacted {
		if v && strings.ToLower(strings.TrimSpace(k)) == lower {
			return true
		}
	}
	return false
}

// RedactTelemetryRecord produces an isolated copy of rec scrubbed according to decision
// before any Search projection, aggregation, or Inspection projection touches its fields.
// When any field redaction is active, opaque RawPayload, RenderedPayload, and
// RawDerivedSensitive are unconditionally suppressed to prevent side-channel leaks.
func RedactTelemetryRecord(rec TelemetryRecord, decision TelemetryReadDecision) TelemetryRecord {
	cp := rec.Clone()
	redactionsActive := len(decision.RedactedFields) > 0
	if redactionsActive {
		if len(cp.SourceFields) > 0 {
			filtered := make(map[string]string, len(cp.SourceFields))
			for k, v := range cp.SourceFields {
				if !isFieldRedacted(decision.RedactedFields, k) {
					filtered[k] = v
				}
			}
			cp.SourceFields = filtered
		}
		if len(cp.NormalizedFields) > 0 {
			filtered := make(map[string]string, len(cp.NormalizedFields))
			for k, v := range cp.NormalizedFields {
				if !isFieldRedacted(decision.RedactedFields, k) {
					filtered[k] = v
				}
			}
			cp.NormalizedFields = filtered
		}
		if len(cp.MissingFields) > 0 {
			filtered := make([]string, 0, len(cp.MissingFields))
			for _, f := range cp.MissingFields {
				if !isFieldRedacted(decision.RedactedFields, f) {
					filtered = append(filtered, f)
				}
			}
			cp.MissingFields = filtered
		}
		if len(cp.RawDerivedSensitive) > 0 {
			filtered := make(map[string]string, len(cp.RawDerivedSensitive))
			for k, v := range cp.RawDerivedSensitive {
				if !isFieldRedacted(decision.RedactedFields, k) {
					filtered[k] = v
				}
			}
			cp.RawDerivedSensitive = filtered
		}
		for i := range cp.Enrichments {
			if len(cp.Enrichments[i].Values) > 0 {
				filtered := make(map[string]string, len(cp.Enrichments[i].Values))
				for k, v := range cp.Enrichments[i].Values {
					if !isFieldRedacted(decision.RedactedFields, k) {
						filtered[k] = v
					}
				}
				cp.Enrichments[i].Values = filtered
			}
		}
		cp.RawPayload = nil
		cp.RenderedPayload = nil
	}
	if !decision.RawAllowed {
		cp.RawPayload = nil
		cp.RawDerivedSensitive = nil
	}
	if !decision.RenderedAllowed {
		cp.RenderedPayload = nil
	}
	return cp
}

// -------------------------------------------------------------------------
// Durable Server-Verified Case Result Link Handoff Store (INV-C03)
// -------------------------------------------------------------------------

const defaultCaseLinkHandoffTTL = 15 * time.Minute

// ComputeCaseResultLinkDigest computes a deterministic SHA-256 integrity digest over
// the canonical immutable fields of a CaseResultLinkDraft (excluding PayloadDigest itself).
func ComputeCaseResultLinkDigest(d CaseResultLinkDraft) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write("case-result-link-draft:v1")
	write(d.DraftID)
	write(d.TenantRef)
	write(d.EnvironmentRef)
	write(d.CaseRef)
	write(d.JobID)
	write(d.RunID)
	write(d.QueryRef)
	write(d.QueryVersion)
	write(d.QueryText)
	write(d.ActorRef)
	write(d.Rationale)
	write(d.CorrelationID)
	if !d.PreparedAt.IsZero() {
		write(d.PreparedAt.UTC().Format(time.RFC3339Nano))
	} else {
		write("")
	}
	if !d.ExpiresAt.IsZero() {
		write(d.ExpiresAt.UTC().Format(time.RFC3339Nano))
	} else {
		write("")
	}
	refs := append([]ResultReference(nil), d.SelectedResults...)
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Source != refs[j].Source {
			return refs[i].Source < refs[j].Source
		}
		return refs[i].Ref < refs[j].Ref
	})
	for _, r := range refs {
		write(r.Source)
		write(r.Ref)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// CaseLinkHandoffStore durably records server-issued CaseResultLinkDraft records so
// downstream Case acceptance can verify authenticity, expiry, and immutability (INV-C03).
type CaseLinkHandoffStore interface {
	SaveDraft(ctx context.Context, draft CaseResultLinkDraft) error
	GetDraft(ctx context.Context, tenantRef, draftID string) (CaseResultLinkDraft, error)
}

var ErrHandoffNotFound = errors.New("case link handoff draft not found")

type caseLinkDraftKey struct {
	tenantRef string
	draftID   string
}

// InMemoryCaseLinkHandoffStore is a thread-safe in-memory CaseLinkHandoffStore.
type InMemoryCaseLinkHandoffStore struct {
	mu       sync.RWMutex
	drafts   map[caseLinkDraftKey]CaseResultLinkDraft
	onCommit func([]CaseResultLinkDraft) error
}

// NewInMemoryCaseLinkHandoffStore constructs an empty InMemoryCaseLinkHandoffStore.
func NewInMemoryCaseLinkHandoffStore() *InMemoryCaseLinkHandoffStore {
	return &InMemoryCaseLinkHandoffStore{drafts: make(map[caseLinkDraftKey]CaseResultLinkDraft)}
}

func validateCaseLinkDraft(d CaseResultLinkDraft) error {
	if !validOpaqueReference(d.DraftID) ||
		!validOpaqueReference(d.TenantRef) || isWildcardScope(d.TenantRef) ||
		!validOpaqueReference(d.EnvironmentRef) || isWildcardScope(d.EnvironmentRef) ||
		!validOpaqueReference(d.CaseRef) || isWildcardScope(d.CaseRef) ||
		!validOpaqueReference(d.JobID) || !validOpaqueReference(d.RunID) ||
		!validOpaqueReference(d.QueryVersion) || !validOpaqueReference(d.ActorRef) ||
		!validOpaqueReference(d.CorrelationID) || len(d.SelectedResults) == 0 ||
		d.EventMutated || d.AutoCreatedArtifact || d.AutoCreatedEvidence {
		return ErrInvalidIdentity
	}
	if d.QueryRef != "" && (!validOpaqueReference(d.QueryRef) || isWildcardScope(d.QueryRef)) {
		return ErrInvalidIdentity
	}
	if d.PreparedAt.IsZero() || d.ExpiresAt.IsZero() || !d.ExpiresAt.After(d.PreparedAt) {
		return ErrInvalidIdentity
	}
	seen := make(map[ResultReference]bool, len(d.SelectedResults))
	for _, r := range d.SelectedResults {
		if !validOpaqueReference(r.Source) || isWildcardScope(r.Source) || !validOpaqueReference(r.Ref) || seen[r] {
			return ErrInvalidIdentity
		}
		seen[r] = true
	}
	if d.PayloadDigest == "" || d.PayloadDigest != ComputeCaseResultLinkDigest(d) {
		return ErrInvalidIdentity
	}
	return nil
}

func cloneCaseLinkDraft(d CaseResultLinkDraft) CaseResultLinkDraft {
	d.SelectedResults = append([]ResultReference(nil), d.SelectedResults...)
	return d
}

func (s *InMemoryCaseLinkHandoffStore) snapshotLocked() []CaseResultLinkDraft {
	out := make([]CaseResultLinkDraft, 0, len(s.drafts))
	for _, d := range s.drafts {
		out = append(out, cloneCaseLinkDraft(d))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantRef != out[j].TenantRef {
			return out[i].TenantRef < out[j].TenantRef
		}
		return out[i].DraftID < out[j].DraftID
	})
	return out
}

func (s *InMemoryCaseLinkHandoffStore) SaveDraft(ctx context.Context, draft CaseResultLinkDraft) error {
	if s == nil {
		return ErrInvalidStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateCaseLinkDraft(draft); err != nil {
		return err
	}
	key := caseLinkDraftKey{tenantRef: draft.TenantRef, draftID: draft.DraftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drafts == nil {
		s.drafts = make(map[caseLinkDraftKey]CaseResultLinkDraft)
	}
	if _, dup := s.drafts[key]; dup {
		return ErrJobAlreadyExists
	}
	s.drafts[key] = cloneCaseLinkDraft(draft)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.drafts, key)
			return fmt.Errorf("%w: persist case link handoff: %v", ErrInvalidStore, err)
		}
	}
	return nil
}

func (s *InMemoryCaseLinkHandoffStore) GetDraft(ctx context.Context, tenantRef, draftID string) (CaseResultLinkDraft, error) {
	if s == nil {
		return CaseResultLinkDraft{}, ErrInvalidStore
	}
	if ctx == nil {
		return CaseResultLinkDraft{}, context.Canceled
	}
	if ctx.Err() != nil {
		return CaseResultLinkDraft{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(draftID) {
		return CaseResultLinkDraft{}, ErrHandoffNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.drafts[caseLinkDraftKey{tenantRef: tenantRef, draftID: draftID}]
	if !ok {
		return CaseResultLinkDraft{}, ErrHandoffNotFound
	}
	return cloneCaseLinkDraft(d), nil
}

type caseLinkHandoffSnapshot struct {
	SchemaVersion int                   `json:"schema_version"`
	Drafts        []CaseResultLinkDraft `json:"drafts"`
}

// FileCaseLinkHandoffStore persists CaseResultLinkDraft records with Option-A cross-instance
// OS file locking, reload-before-read/write, atomic 0600 write, and parent-dir fsync.
type FileCaseLinkHandoffStore struct {
	*InMemoryCaseLinkHandoffStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

func (s *FileCaseLinkHandoffStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxSnapshotBytes
}

// NewFileCaseLinkHandoffStore opens or initializes a durable FileCaseLinkHandoffStore.
func NewFileCaseLinkHandoffStore(path string) (*FileCaseLinkHandoffStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute case link handoff snapshot path required", ErrInvalidStore)
	}
	mem := NewInMemoryCaseLinkHandoffStore()
	store := &FileCaseLinkHandoffStore{InMemoryCaseLinkHandoffStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireEventSearchFileLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: acquire case link handoff lock: %v", ErrInvalidStore, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileCaseLinkHandoffStore) reloadLocked() error {
	raw, exists, err := readBoundedRegularSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.InMemoryCaseLinkHandoffStore.mu.Lock()
		s.InMemoryCaseLinkHandoffStore.drafts = make(map[caseLinkDraftKey]CaseResultLinkDraft)
		s.InMemoryCaseLinkHandoffStore.mu.Unlock()
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated case link handoff snapshot", ErrInvalidStore)
	}
	var snap caseLinkHandoffSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode case link handoff snapshot: %v", ErrInvalidStore, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing case link handoff snapshot data", ErrInvalidStore)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported case link handoff schema version %d", ErrInvalidStore, snap.SchemaVersion)
	}
	loaded := make(map[caseLinkDraftKey]CaseResultLinkDraft, len(snap.Drafts))
	for _, d := range snap.Drafts {
		if err := validateCaseLinkDraft(d); err != nil {
			return fmt.Errorf("%w: invalid persisted case link draft: %v", ErrInvalidStore, err)
		}
		k := caseLinkDraftKey{tenantRef: d.TenantRef, draftID: d.DraftID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate persisted case link draft %s", ErrInvalidStore, d.DraftID)
		}
		loaded[k] = cloneCaseLinkDraft(d)
	}
	s.InMemoryCaseLinkHandoffStore.mu.Lock()
	s.InMemoryCaseLinkHandoffStore.drafts = loaded
	s.InMemoryCaseLinkHandoffStore.mu.Unlock()
	return nil
}

func (s *FileCaseLinkHandoffStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemoryCaseLinkHandoffStore == nil {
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

func (s *FileCaseLinkHandoffStore) SaveDraft(ctx context.Context, draft CaseResultLinkDraft) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryCaseLinkHandoffStore.SaveDraft(ctx, draft) })
}

func (s *FileCaseLinkHandoffStore) GetDraft(ctx context.Context, tenantRef, draftID string) (CaseResultLinkDraft, error) {
	var out CaseResultLinkDraft
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryCaseLinkHandoffStore.GetDraft(ctx, tenantRef, draftID)
		return e
	})
	return out, err
}

func (s *FileCaseLinkHandoffStore) writeSnapshotAtomic(drafts []CaseResultLinkDraft) error {
	return writeBoundedRegularSnapshot(s.path, ".caselink-handoff-*.tmp", caseLinkHandoffSnapshot{
		SchemaVersion: 1,
		Drafts:        drafts,
	}, s.snapshotLimit())
}
