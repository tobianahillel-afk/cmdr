package huntmanagement

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	savedqueryassets "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

// Exact 7 canonical CAP-INV-005 §14 Hunt functional states.
type HuntState string

const (
	HuntStateDraft        HuntState = "draft"
	HuntStateActive       HuntState = "active"
	HuntStatePaused       HuntState = "paused"
	HuntStateBlocked      HuntState = "blocked"
	HuntStateCompleted    HuntState = "completed"
	HuntStateInconclusive HuntState = "inconclusive"
	HuntStateArchived     HuntState = "archived"
)

func (s HuntState) IsValid() bool {
	switch s {
	case HuntStateDraft, HuntStateActive, HuntStatePaused, HuntStateBlocked,
		HuntStateCompleted, HuntStateInconclusive, HuntStateArchived:
		return true
	default:
		return false
	}
}

const (
	PermissionQueryRead        = "perm.shared-capabilities.query.read"
	PermissionSearchJobRead    = "perm.shared-capabilities.search-job.read"
	PermissionHypothesisRead   = "perm.investigate.hypothesis.read"
	PermissionHypothesisManage = "perm.investigate.hypothesis.manage"
	PermissionCaseCreate       = "perm.investigate.case.create"
	PermissionCaseRead         = "perm.investigate.case.read"

	ErrorHuntNotFound            ErrorCode = "hunt-not-found"
	ErrorHuntAlreadyExists       ErrorCode = "hunt-already-exists"
	ErrorHuntArchivedReadOnly    ErrorCode = "hunt-archived-read-only"
	ErrorIllegalHuntTransition   ErrorCode = "illegal-hunt-transition"
	ErrorInconclusiveRequired    ErrorCode = "inconclusive-closure-required"
	ErrorMissingConclusion       ErrorCode = "missing-conclusion"
	ErrorMissingLimitations      ErrorCode = "missing-limitations"
	ErrorHuntPermissionDenied    ErrorCode = "hunt-permission-denied"
	ErrorHuntConcurrencyConflict ErrorCode = "hunt-concurrency-conflict"
	ErrorInvalidPromotionSelect  ErrorCode = "invalid-promotion-selection"
	ErrorSecretMaterialForbidden ErrorCode = "secret-material-forbidden"
	ErrorPromotionNotFound       ErrorCode = "promotion-not-found"
	ErrorPromotionExpired        ErrorCode = "promotion-expired"

	maxHuntSnapshotBytes = 16 << 20
	defaultPromotionTTL  = 30 * time.Minute
)

var (
	ErrHuntStoreInvalid  = errors.New("invalid hunt store")
	ErrHuntStoreNotFound = errors.New("hunt not found")
	ErrHuntStoreExists   = errors.New("hunt already exists")
	ErrHuntStoreConflict = errors.New("hunt revision conflict")
)

// CallerContext carries trusted caller identity, tenant/environment scope, and permissions.
type CallerContext struct {
	PrincipalID            string
	ActiveTenantRef        string
	AuthorizedTenants      []string
	ActiveEnvironmentRef   string
	AuthorizedEnvironments []string
	Teams                  []string
	Permissions            []string
}

func (c CallerContext) hasPerm(p string) bool {
	for _, perm := range c.Permissions {
		if perm == p {
			return true
		}
	}
	return false
}

// HuntAuditEntry records immutable governance provenance on every Hunt mutation.
type HuntAuditEntry struct {
	EventID       string    `json:"event_id"`
	At            time.Time `json:"at"`
	ActorRef      string    `json:"actor_ref"`
	TenantRef     string    `json:"tenant_ref"`
	Environment   string    `json:"environment_ref"`
	Action        string    `json:"action"`
	HuntID        string    `json:"hunt_id"`
	FromState     HuntState `json:"from_state,omitempty"`
	ToState       HuntState `json:"to_state,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	CorrelationID string    `json:"correlation_id"`
}

// HuntRecord is the durable CAP-INV-005 Hunt workspace record owned by Investigate.
// It preserves strict non-equivalence: Hunt != Case != Work Queue != Detection Rule.
type HuntRecord struct {
	HuntID               string           `json:"hunt_id"`
	TenantRef            string           `json:"tenant_ref"`
	EnvironmentRef       string           `json:"environment_ref"`
	Question             string           `json:"question"`
	Scope                string           `json:"scope"`
	Objectives           []string         `json:"objectives,omitempty"`
	TimeStart            string           `json:"time_start"`
	TimeEnd              string           `json:"time_end"`
	OwnerRef             string           `json:"owner_ref"`
	ContributorRefs      []string         `json:"contributor_refs,omitempty"`
	State                HuntState        `json:"state"`
	References           []Reference      `json:"references,omitempty"`
	Conclusion           string           `json:"conclusion,omitempty"`
	Limitations          []string         `json:"limitations,omitempty"`
	DerivedFromHuntID    string           `json:"derived_from_hunt_id,omitempty"`
	PromotedCaseRefs     []string         `json:"promoted_case_refs,omitempty"`
	Revision             uint64           `json:"revision"`
	CreatedAt            time.Time        `json:"created_at"`
	UpdatedAt            time.Time        `json:"updated_at"`
	ClosedAt             time.Time        `json:"closed_at,omitempty"`
	ArchivedAt           time.Time        `json:"archived_at,omitempty"`
	AuditTrail           []HuntAuditEntry `json:"audit_trail,omitempty"`
	IsCase               bool             `json:"is_case"`
	IsWorkQueue          bool             `json:"is_work_queue"`
	IsDetectionRule      bool             `json:"is_detection_rule"`
	AutoConfirmedFinding bool             `json:"auto_confirmed_finding"`
}

func (h *HuntRecord) Clone() *HuntRecord {
	if h == nil {
		return nil
	}
	cp := *h
	cp.Objectives = append([]string(nil), h.Objectives...)
	cp.ContributorRefs = append([]string(nil), h.ContributorRefs...)
	cp.References = append([]Reference(nil), h.References...)
	cp.Limitations = append([]string(nil), h.Limitations...)
	cp.PromotedCaseRefs = append([]string(nil), h.PromotedCaseRefs...)
	cp.AuditTrail = append([]HuntAuditEntry(nil), h.AuditTrail...)
	return &cp
}

// PromotedEventRef preserves the verified telemetry source and Search Job provenance
// for an event selectively promoted from a Hunt into an Investigate Case (CAP-INV-005 -> CAP-INV-102).
type PromotedEventRef struct {
	EventRef     string `json:"event_ref"`
	SourceRef    string `json:"source_ref"`
	JobID        string `json:"job_id,omitempty"`
	RunID        string `json:"run_id,omitempty"`
	QueryVersion string `json:"query_version,omitempty"`
}

// CasePromotionPackage carries a selective, provenance-attributed, durably persisted handoff
// from Hunt Management to Investigate Case Lifecycle (CAP-INV-102) without mutating the Hunt
// into a Case or confirming Findings (INV-C03).
type CasePromotionPackage struct {
	PromotionID          string             `json:"promotion_id"`
	TenantRef            string             `json:"tenant_ref"`
	EnvironmentRef       string             `json:"environment_ref"`
	SourceHuntID         string             `json:"source_hunt_id"`
	SourceHuntRevision   uint64             `json:"source_hunt_revision,omitempty"`
	SourceHuntState      HuntState          `json:"source_hunt_state"`
	Question             string             `json:"question"`
	Scope                string             `json:"scope"`
	TimeRange            TimeRange          `json:"time_range"`
	HuntOwnerRef         string             `json:"hunt_owner_ref"`
	ContributorRefs      []string           `json:"contributor_refs,omitempty"`
	SelectedReferences   []Reference        `json:"selected_references"`
	SelectedEventRefs    []string           `json:"selected_event_refs,omitempty"`
	SelectedEvents       []PromotedEventRef `json:"selected_events,omitempty"`
	Summary              string             `json:"summary"`
	Limitations          []string           `json:"limitations,omitempty"`
	ReturnContext        string             `json:"return_context"`
	InitiatedBy          string             `json:"initiated_by"`
	CorrelationID        string             `json:"correlation_id"`
	PreparedAt           time.Time          `json:"prepared_at"`
	ExpiresAt            time.Time          `json:"expires_at,omitempty"`
	PayloadDigest        string             `json:"payload_digest,omitempty"`
	HuntMutatedIntoCase  bool               `json:"hunt_mutated_into_case"`
	AutoConfirmedFinding bool               `json:"auto_confirmed_finding"`
}

// Clone returns a deep isolated copy of p.
func (p *CasePromotionPackage) Clone() *CasePromotionPackage {
	if p == nil {
		return nil
	}
	cp := *p
	cp.ContributorRefs = append([]string(nil), p.ContributorRefs...)
	cp.SelectedReferences = append([]Reference(nil), p.SelectedReferences...)
	cp.SelectedEventRefs = append([]string(nil), p.SelectedEventRefs...)
	cp.SelectedEvents = append([]PromotedEventRef(nil), p.SelectedEvents...)
	cp.Limitations = append([]string(nil), p.Limitations...)
	return &cp
}

// ComputeCasePromotionDigest computes the deterministic SHA-256 digest over all canonical
// CasePromotionPackage fields excluding PayloadDigest itself (INV-C03).
func ComputeCasePromotionDigest(p *CasePromotionPackage) string {
	if p == nil {
		return ""
	}
	cp := p.Clone()
	cp.PayloadDigest = ""
	raw, err := json.Marshal(cp)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SourceReadAuthorizer evaluates live per-actor telemetry source read authorization (INV-C05).
type SourceReadAuthorizer interface {
	AuthorizeSource(ctx context.Context, actorRef, tenantRef, envRef, source string) bool
}

// HuntPromotionStore persists server-side CasePromotionPackages durably for canonical
// verification by Investigate Case Lifecycle (INV-C03).
type HuntPromotionStore interface {
	SavePromotion(ctx context.Context, pkg *CasePromotionPackage) error
	GetPromotion(ctx context.Context, tenantRef, promotionID string) (*CasePromotionPackage, error)
}

// -------------------------------------------------------------------------
// Durable Atomic HuntStore (InMemory & File)
// -------------------------------------------------------------------------

type HuntStore interface {
	Create(ctx context.Context, rec *HuntRecord) error
	Get(ctx context.Context, tenantRef, huntID string) (*HuntRecord, error)
	List(ctx context.Context, tenantRef string) ([]*HuntRecord, error)
	CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *HuntRecord) error
}

type huntKey struct {
	tenantRef string
	huntID    string
}

type promotionKey struct {
	tenantRef   string
	promotionID string
}

type InMemoryHuntStore struct {
	mu         sync.RWMutex
	hunts      map[huntKey]*HuntRecord
	promotions map[promotionKey]*CasePromotionPackage
	onCommit   func([]*HuntRecord, []*CasePromotionPackage) error
}

func NewInMemoryHuntStore() *InMemoryHuntStore {
	return &InMemoryHuntStore{
		hunts:      make(map[huntKey]*HuntRecord),
		promotions: make(map[promotionKey]*CasePromotionPackage),
	}
}

func validateHuntRecord(h *HuntRecord) error {
	if h == nil {
		return ErrHuntStoreInvalid
	}
	if !validScopeRef(h.TenantRef) || isWildcardScope(h.TenantRef) ||
		!validScopeRef(h.EnvironmentRef) || isWildcardScope(h.EnvironmentRef) ||
		!validScopeRef(h.HuntID) || isWildcardScope(h.HuntID) ||
		!validScopeRef(h.OwnerRef) || isWildcardScope(h.OwnerRef) ||
		strings.TrimSpace(h.Question) == "" || strings.TrimSpace(h.Scope) == "" ||
		!h.State.IsValid() || h.Revision == 0 || h.CreatedAt.IsZero() || h.UpdatedAt.IsZero() {
		return ErrHuntStoreInvalid
	}
	start, err1 := time.Parse(time.RFC3339, h.TimeStart)
	end, err2 := time.Parse(time.RFC3339, h.TimeEnd)
	if err1 != nil || err2 != nil || !start.Before(end) {
		return ErrHuntStoreInvalid
	}
	if h.UpdatedAt.Before(h.CreatedAt) {
		return fmt.Errorf("%w: updated_at precedes created_at", ErrHuntStoreInvalid)
	}
	if !h.ClosedAt.IsZero() && h.ClosedAt.Before(h.CreatedAt) {
		return fmt.Errorf("%w: closed_at precedes created_at", ErrHuntStoreInvalid)
	}
	if !h.ArchivedAt.IsZero() && h.ArchivedAt.Before(h.CreatedAt) {
		return fmt.Errorf("%w: archived_at precedes created_at", ErrHuntStoreInvalid)
	}
	if h.DerivedFromHuntID != "" {
		if !validScopeRef(h.DerivedFromHuntID) || isWildcardScope(h.DerivedFromHuntID) || h.DerivedFromHuntID == h.HuntID {
			return fmt.Errorf("%w: invalid or self-referential derived_from_hunt_id", ErrHuntStoreInvalid)
		}
	}
	for _, ref := range h.References {
		if !validScopeRef(ref.ID) || strings.TrimSpace(string(ref.Kind)) == "" {
			return fmt.Errorf("%w: invalid hunt reference entry", ErrHuntStoreInvalid)
		}
	}
	seenPromoted := make(map[string]bool, len(h.PromotedCaseRefs))
	for _, cid := range h.PromotedCaseRefs {
		if !validScopeRef(cid) || isWildcardScope(cid) || seenPromoted[cid] {
			return fmt.Errorf("%w: invalid or duplicate promoted_case_ref", ErrHuntStoreInvalid)
		}
		seenPromoted[cid] = true
	}
	seenAudit := make(map[string]bool, len(h.AuditTrail))
	for _, ev := range h.AuditTrail {
		if !validScopeRef(ev.EventID) || seenAudit[ev.EventID] || ev.At.IsZero() {
			return fmt.Errorf("%w: invalid or duplicate hunt audit entry", ErrHuntStoreInvalid)
		}
		seenAudit[ev.EventID] = true
	}
	if h.IsCase || h.IsWorkQueue || h.IsDetectionRule || h.AutoConfirmedFinding {
		return fmt.Errorf("%w: non-equivalence invariant violated", ErrHuntStoreInvalid)
	}
	return nil
}

func validatePromotionPackage(p *CasePromotionPackage) error {
	if p == nil {
		return ErrHuntStoreInvalid
	}
	if !validScopeRef(p.PromotionID) || isWildcardScope(p.PromotionID) ||
		!validScopeRef(p.TenantRef) || isWildcardScope(p.TenantRef) ||
		!validScopeRef(p.EnvironmentRef) || isWildcardScope(p.EnvironmentRef) ||
		!validScopeRef(p.SourceHuntID) || isWildcardScope(p.SourceHuntID) ||
		!validScopeRef(p.InitiatedBy) || isWildcardScope(p.InitiatedBy) ||
		!p.SourceHuntState.IsValid() || p.PreparedAt.IsZero() ||
		len(p.SelectedReferences) == 0 || strings.TrimSpace(p.Summary) == "" ||
		p.HuntMutatedIntoCase || p.AutoConfirmedFinding {
		return fmt.Errorf("%w: invalid case promotion package", ErrHuntStoreInvalid)
	}
	if p.ExpiresAt.IsZero() || !p.ExpiresAt.After(p.PreparedAt) {
		return fmt.Errorf("%w: promotion expires_at must be strictly after prepared_at", ErrHuntStoreInvalid)
	}
	if p.PayloadDigest == "" || p.PayloadDigest != ComputeCasePromotionDigest(p) {
		return fmt.Errorf("%w: promotion payload_digest missing or mismatch", ErrHuntStoreInvalid)
	}
	return nil
}

func (s *InMemoryHuntStore) snapshotLocked() ([]*HuntRecord, []*CasePromotionPackage) {
	out := make([]*HuntRecord, 0, len(s.hunts))
	for _, h := range s.hunts {
		out = append(out, h.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantRef != out[j].TenantRef {
			return out[i].TenantRef < out[j].TenantRef
		}
		return out[i].HuntID < out[j].HuntID
	})
	promos := make([]*CasePromotionPackage, 0, len(s.promotions))
	for _, p := range s.promotions {
		promos = append(promos, p.Clone())
	}
	sort.Slice(promos, func(i, j int) bool {
		if promos[i].TenantRef != promos[j].TenantRef {
			return promos[i].TenantRef < promos[j].TenantRef
		}
		return promos[i].PromotionID < promos[j].PromotionID
	})
	return out, promos
}

func (s *InMemoryHuntStore) validateDerivationGraphLocked(candidate *HuntRecord) error {
	if candidate == nil || candidate.DerivedFromHuntID == "" {
		return nil
	}
	if candidate.DerivedFromHuntID == candidate.HuntID {
		return fmt.Errorf("%w: hunt cannot derive from itself", ErrHuntStoreInvalid)
	}
	parent, ok := s.hunts[huntKey{tenantRef: candidate.TenantRef, huntID: candidate.DerivedFromHuntID}]
	if !ok || parent.EnvironmentRef != candidate.EnvironmentRef {
		return fmt.Errorf("%w: derived_from_hunt_id %s missing or environment mismatch", ErrHuntStoreInvalid, candidate.DerivedFromHuntID)
	}
	visited := map[string]bool{candidate.HuntID: true}
	for cur := candidate.DerivedFromHuntID; cur != ""; {
		if visited[cur] {
			return fmt.Errorf("%w: cyclic hunt derivation involving %s", ErrHuntStoreInvalid, candidate.HuntID)
		}
		visited[cur] = true
		node := s.hunts[huntKey{tenantRef: candidate.TenantRef, huntID: cur}]
		if node == nil {
			break
		}
		cur = node.DerivedFromHuntID
	}
	return nil
}

func (s *InMemoryHuntStore) Create(ctx context.Context, rec *HuntRecord) error {
	if s == nil {
		return ErrHuntStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateHuntRecord(rec); err != nil {
		return err
	}
	k := huntKey{tenantRef: rec.TenantRef, huntID: rec.HuntID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.hunts[k]; dup {
		return ErrHuntStoreExists
	}
	if err := s.validateDerivationGraphLocked(rec); err != nil {
		return err
	}
	s.hunts[k] = rec.Clone()
	if s.onCommit != nil {
		hSnap, pSnap := s.snapshotLocked()
		if err := s.onCommit(hSnap, pSnap); err != nil {
			delete(s.hunts, k)
			return fmt.Errorf("%w: persist create: %v", ErrHuntStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemoryHuntStore) Get(ctx context.Context, tenantRef, huntID string) (*HuntRecord, error) {
	if s == nil {
		return nil, ErrHuntStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.hunts[huntKey{tenantRef: tenantRef, huntID: huntID}]
	if !ok {
		return nil, ErrHuntStoreNotFound
	}
	return h.Clone(), nil
}

func (s *InMemoryHuntStore) List(ctx context.Context, tenantRef string) ([]*HuntRecord, error) {
	if s == nil {
		return nil, ErrHuntStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*HuntRecord, 0)
	for _, h := range s.hunts {
		if h.TenantRef == tenantRef {
			out = append(out, h.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HuntID < out[j].HuntID })
	return out, nil
}

func (s *InMemoryHuntStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *HuntRecord) error {
	if s == nil {
		return ErrHuntStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateHuntRecord(rec); err != nil {
		return err
	}
	k := huntKey{tenantRef: rec.TenantRef, huntID: rec.HuntID}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.hunts[k]
	if !ok {
		return ErrHuntStoreNotFound
	}
	if cur.Revision != expectedRevision || rec.Revision != expectedRevision+1 {
		return ErrHuntStoreConflict
	}
	if cur.State == HuntStateArchived {
		return ErrHuntStoreConflict
	}
	if rec.EnvironmentRef != cur.EnvironmentRef || !rec.CreatedAt.Equal(cur.CreatedAt) || len(rec.AuditTrail) < len(cur.AuditTrail) {
		return ErrHuntStoreInvalid
	}
	if err := s.validateDerivationGraphLocked(rec); err != nil {
		return err
	}
	prev := cur.Clone()
	s.hunts[k] = rec.Clone()
	if s.onCommit != nil {
		hSnap, pSnap := s.snapshotLocked()
		if err := s.onCommit(hSnap, pSnap); err != nil {
			s.hunts[k] = prev
			return fmt.Errorf("%w: persist cas: %v", ErrHuntStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemoryHuntStore) SavePromotion(ctx context.Context, pkg *CasePromotionPackage) error {
	if s == nil {
		return ErrHuntStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validatePromotionPackage(pkg); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.promotions == nil {
		s.promotions = make(map[promotionKey]*CasePromotionPackage)
	}
	parent, exists := s.hunts[huntKey{tenantRef: pkg.TenantRef, huntID: pkg.SourceHuntID}]
	if !exists || parent.EnvironmentRef != pkg.EnvironmentRef {
		return ErrHuntStoreNotFound
	}
	pk := promotionKey{tenantRef: pkg.TenantRef, promotionID: pkg.PromotionID}
	if _, dup := s.promotions[pk]; dup {
		return ErrHuntStoreExists
	}
	s.promotions[pk] = pkg.Clone()
	if s.onCommit != nil {
		hSnap, pSnap := s.snapshotLocked()
		if err := s.onCommit(hSnap, pSnap); err != nil {
			delete(s.promotions, pk)
			return fmt.Errorf("%w: persist promotion: %v", ErrHuntStoreInvalid, err)
		}
	}
	return nil
}

func (s *InMemoryHuntStore) GetPromotion(ctx context.Context, tenantRef, promotionID string) (*CasePromotionPackage, error) {
	if s == nil {
		return nil, ErrHuntStoreInvalid
	}
	if ctx == nil {
		return nil, context.Canceled
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.promotions[promotionKey{tenantRef: tenantRef, promotionID: promotionID}]
	if !ok {
		return nil, ErrHuntStoreNotFound
	}
	return p.Clone(), nil
}

type FileHuntStore struct {
	*InMemoryHuntStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

type huntSnapshot struct {
	SchemaVersion int                     `json:"schema_version"`
	Hunts         []*HuntRecord           `json:"hunts"`
	Promotions    []*CasePromotionPackage `json:"promotions,omitempty"`
}

func (s *FileHuntStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxHuntSnapshotBytes
}

func NewFileHuntStore(path string) (*FileHuntStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute hunt snapshot path required", ErrHuntStoreInvalid)
	}
	mem := NewInMemoryHuntStore()
	store := &FileHuntStore{InMemoryHuntStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireHuntFileLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: acquire hunt lock: %v", ErrHuntStoreInvalid, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileHuntStore) reloadLocked() error {
	limit := s.snapshotLimit()
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.InMemoryHuntStore.mu.Lock()
			s.InMemoryHuntStore.hunts = make(map[huntKey]*HuntRecord)
			s.InMemoryHuntStore.promotions = make(map[promotionKey]*CasePromotionPackage)
			s.InMemoryHuntStore.mu.Unlock()
			return nil
		}
		return fmt.Errorf("%w: stat snapshot: %v", ErrHuntStoreInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: snapshot must be regular file", ErrHuntStoreInvalid)
	}
	f, err := os.Open(s.path) // #nosec G304 -- validated absolute regular file path.
	if err != nil {
		return fmt.Errorf("%w: open snapshot: %v", ErrHuntStoreInvalid, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return fmt.Errorf("%w: snapshot identity mismatch", ErrHuntStoreInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("%w: read snapshot: %v", ErrHuntStoreInvalid, err)
	}
	if len(raw) > limit {
		return fmt.Errorf("%w: snapshot exceeds limit", ErrHuntStoreInvalid)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated hunt snapshot", ErrHuntStoreInvalid)
	}
	var snap huntSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode hunt snapshot: %v", ErrHuntStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing hunt snapshot data", ErrHuntStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported hunt schema version %d", ErrHuntStoreInvalid, snap.SchemaVersion)
	}
	loaded := make(map[huntKey]*HuntRecord, len(snap.Hunts))
	for _, h := range snap.Hunts {
		if err := validateHuntRecord(h); err != nil {
			return fmt.Errorf("%w: invalid persisted hunt: %v", ErrHuntStoreInvalid, err)
		}
		k := huntKey{tenantRef: h.TenantRef, huntID: h.HuntID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate persisted hunt %s", ErrHuntStoreInvalid, h.HuntID)
		}
		loaded[k] = h.Clone()
	}
	// INV-C10: Verify derivation graph integrity (no missing parent hunt, no environment mismatch, no cycles).
	for k, h := range loaded {
		if h.DerivedFromHuntID == "" {
			continue
		}
		visited := map[string]bool{h.HuntID: true}
		curID := h.DerivedFromHuntID
		for curID != "" {
			if visited[curID] {
				return fmt.Errorf("%w: cyclic hunt derivation chain involving %s", ErrHuntStoreInvalid, h.HuntID)
			}
			visited[curID] = true
			parent, exists := loaded[huntKey{tenantRef: k.tenantRef, huntID: curID}]
			if !exists {
				return fmt.Errorf("%w: orphan hunt %s references missing parent hunt %s", ErrHuntStoreInvalid, h.HuntID, curID)
			}
			if parent.EnvironmentRef != h.EnvironmentRef {
				return fmt.Errorf("%w: cross-environment hunt derivation %s -> %s", ErrHuntStoreInvalid, h.HuntID, curID)
			}
			curID = parent.DerivedFromHuntID
		}
	}
	loadedPromos := make(map[promotionKey]*CasePromotionPackage, len(snap.Promotions))
	for _, p := range snap.Promotions {
		if err := validatePromotionPackage(p); err != nil {
			return fmt.Errorf("%w: invalid persisted promotion: %v", ErrHuntStoreInvalid, err)
		}
		parent, hasParent := loaded[huntKey{tenantRef: p.TenantRef, huntID: p.SourceHuntID}]
		if !hasParent || parent.EnvironmentRef != p.EnvironmentRef {
			return fmt.Errorf("%w: orphan persisted promotion %s references missing or mismatched hunt %s", ErrHuntStoreInvalid, p.PromotionID, p.SourceHuntID)
		}
		pk := promotionKey{tenantRef: p.TenantRef, promotionID: p.PromotionID}
		if _, dup := loadedPromos[pk]; dup {
			return fmt.Errorf("%w: duplicate persisted promotion %s", ErrHuntStoreInvalid, p.PromotionID)
		}
		loadedPromos[pk] = p.Clone()
	}
	s.InMemoryHuntStore.mu.Lock()
	s.InMemoryHuntStore.hunts = loaded
	s.InMemoryHuntStore.promotions = loadedPromos
	s.InMemoryHuntStore.mu.Unlock()
	return nil
}

func (s *FileHuntStore) withFileLock(ctx context.Context, fn func() error) error {
	if s == nil || s.InMemoryHuntStore == nil {
		return ErrHuntStoreInvalid
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	unlock, err := acquireHuntFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileHuntStore) Create(ctx context.Context, rec *HuntRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryHuntStore.Create(ctx, rec) })
}

func (s *FileHuntStore) Get(ctx context.Context, tenantRef, huntID string) (*HuntRecord, error) {
	var out *HuntRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryHuntStore.Get(ctx, tenantRef, huntID)
		return e
	})
	return out, err
}

func (s *FileHuntStore) List(ctx context.Context, tenantRef string) ([]*HuntRecord, error) {
	var out []*HuntRecord
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryHuntStore.List(ctx, tenantRef)
		return e
	})
	return out, err
}

func (s *FileHuntStore) CompareAndSwap(ctx context.Context, expectedRevision uint64, rec *HuntRecord) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryHuntStore.CompareAndSwap(ctx, expectedRevision, rec) })
}

func (s *FileHuntStore) SavePromotion(ctx context.Context, pkg *CasePromotionPackage) error {
	return s.withFileLock(ctx, func() error { return s.InMemoryHuntStore.SavePromotion(ctx, pkg) })
}

func (s *FileHuntStore) GetPromotion(ctx context.Context, tenantRef, promotionID string) (*CasePromotionPackage, error) {
	var out *CasePromotionPackage
	err := s.withFileLock(ctx, func() error {
		var e error
		out, e = s.InMemoryHuntStore.GetPromotion(ctx, tenantRef, promotionID)
		return e
	})
	return out, err
}

func (s *FileHuntStore) writeSnapshotAtomic(hunts []*HuntRecord, promotions []*CasePromotionPackage) error {
	if info, err := os.Lstat(s.path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("hunt snapshot target is not regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	limit := s.snapshotLimit()
	raw, err := json.MarshalIndent(huntSnapshot{SchemaVersion: 1, Hunts: hunts, Promotions: promotions}, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > limit {
		return fmt.Errorf("serialized hunt snapshot exceeds %d bytes", limit)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hunts-*.tmp")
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
	return syncHuntDir(dir)
}

// -------------------------------------------------------------------------
// HuntService — Full CAP-INV-005 Lifecycle, Search Wiring & Selective Promotion
// -------------------------------------------------------------------------

type HuntService struct {
	store        HuntStore
	policy       eventsearch.Class2PolicyPort
	resolver     ReferenceOwnerResolver
	coordinator  *eventsearch.SearchJobCoordinator
	jobStore     eventsearch.SearchJobStore
	execStore    eventsearch.QueryExecutionStore
	queryAssets  *savedqueryassets.SavedQueryAssetService
	sourceAuth   SourceReadAuthorizer
	promotionTTL time.Duration
	now          func() time.Time
	seq          uint64
}

func NewHuntService(
	store HuntStore,
	policy eventsearch.Class2PolicyPort,
	resolver ReferenceOwnerResolver,
	coordinator *eventsearch.SearchJobCoordinator,
	jobStore eventsearch.SearchJobStore,
	queryAssets *savedqueryassets.SavedQueryAssetService,
) *HuntService {
	if isNilInterface(store) {
		store = NewInMemoryHuntStore()
	}
	return &HuntService{
		store:        store,
		policy:       policy,
		resolver:     resolver,
		coordinator:  coordinator,
		jobStore:     jobStore,
		queryAssets:  queryAssets,
		promotionTTL: defaultPromotionTTL,
		now:          func() time.Time { return time.Now().UTC() },
	}
}

func (s *HuntService) WithClock(fn func() time.Time) *HuntService {
	if fn != nil {
		s.now = fn
	}
	return s
}

// WithExecutionStore attaches the Event Search QueryExecutionStore so HuntService
// propagates per-source staleness from executed SearchJobs into Hunt reference state (P1-8).
func (s *HuntService) WithExecutionStore(es eventsearch.QueryExecutionStore) *HuntService {
	if s != nil {
		s.execStore = es
	}
	return s
}

// WithSourceAuthorizer wires the canonical live per-actor telemetry source authorizer (INV-C05).
func (s *HuntService) WithSourceAuthorizer(auth SourceReadAuthorizer) *HuntService {
	if s != nil && !isNilInterface(auth) {
		s.sourceAuth = auth
	}
	return s
}

// WithPromotionTTL configures the expiry window for durably persisted CasePromotionPackages (INV-C03).
func (s *HuntService) WithPromotionTTL(ttl time.Duration) *HuntService {
	if s != nil && ttl > 0 {
		s.promotionTTL = ttl
	}
	return s
}

// GetPromotion retrieves a durably persisted CasePromotionPackage for canonical verification (INV-C03).
func (s *HuntService) GetPromotion(ctx context.Context, tenantRef, promotionID string) (*CasePromotionPackage, error) {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrHuntStoreInvalid
	}
	ps, ok := s.store.(HuntPromotionStore)
	if !ok {
		return nil, ErrHuntStoreNotFound
	}
	return ps.GetPromotion(ctx, tenantRef, promotionID)
}

func (s *HuntService) nextID(prefix string) string {
	n := atomic.AddUint64(&s.seq, 1)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%x-%d", prefix, time.Now().UTC().UnixNano(), n)
	}
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), n)
}

func (s *HuntService) authorizeClass2(ctx context.Context, caller CallerContext, tenantRef, envRef, requiredPerm, action, targetRef, corr string) ErrorCode {
	if ctx == nil || ctx.Err() != nil {
		return ErrorMutationOpenDecision
	}
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) {
		return ErrorWildcardTenant
	}
	if !containsValidScope(caller.AuthorizedTenants, tenantRef) || caller.ActiveTenantRef != tenantRef {
		return ErrorCrossTenant
	}
	if !validScopeRef(envRef) || isWildcardScope(envRef) {
		return ErrorWildcardEnvironment
	}
	if !containsValidScope(caller.AuthorizedEnvironments, envRef) {
		return ErrorUnauthorizedEnvironment
	}
	if !validScopeRef(caller.PrincipalID) || !caller.hasPerm(requiredPerm) {
		return ErrorHuntPermissionDenied
	}
	if isNilInterface(s.policy) {
		return ErrorMutationOpenDecision
	}
	allowed, _, err := s.policy.CheckClass2Authority(ctx, eventsearch.Class2PolicyRequest{
		Capability:    "CAP-INV-005",
		Action:        action,
		TenantRef:     tenantRef,
		EnvironmentID: envRef,
		ActorRef:      caller.PrincipalID,
		TargetRef:     targetRef,
		CorrelationID: corr,
	})
	if err != nil || !allowed {
		return ErrorMutationOpenDecision
	}
	return ErrorNone
}

type CreateHuntRequest struct {
	TenantRef       string
	EnvironmentRef  string
	HuntID          string
	Question        string
	Scope           string
	Objectives      []string
	TimeStart       string
	TimeEnd         string
	OwnerRef        string
	ContributorRefs []string
	CorrelationID   string
}

func (s *HuntService) CreateDraft(ctx context.Context, caller CallerContext, req CreateHuntRequest) (*HuntRecord, ErrorCode) {
	corr := resolveHuntCorr(req.CorrelationID, s.nextID("corr-inv005"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, req.EnvironmentRef, PermissionHypothesisManage, "hunt.create", req.HuntID, corr); code != ErrorNone {
		return nil, code
	}
	huntID := strings.TrimSpace(req.HuntID)
	if huntID == "" {
		huntID = s.nextID("hunt")
	}
	if !validScopeRef(huntID) || isWildcardScope(huntID) {
		return nil, ErrorInvalidReference
	}
	if !validSafeText(req.Question) {
		return nil, ErrorMissingQuestion
	}
	if !validSafeText(req.Scope) {
		return nil, ErrorMissingScope
	}
	start, err1 := time.Parse(time.RFC3339, req.TimeStart)
	end, err2 := time.Parse(time.RFC3339, req.TimeEnd)
	if err1 != nil || err2 != nil || !start.Before(end) {
		return nil, ErrorInvalidTimeRange
	}
	ownerRef := strings.TrimSpace(req.OwnerRef)
	if ownerRef == "" {
		ownerRef = caller.PrincipalID
	}
	if !validScopeRef(ownerRef) || isWildcardScope(ownerRef) {
		return nil, ErrorMissingOwner
	}
	for _, obj := range req.Objectives {
		if !validSafeText(obj) {
			return nil, ErrorSecretMaterialForbidden
		}
	}
	contribs := make([]string, 0, len(req.ContributorRefs))
	seenC := make(map[string]bool)
	for _, c := range req.ContributorRefs {
		if !validScopeRef(c) || isWildcardScope(c) {
			return nil, ErrorInvalidContributor
		}
		if !seenC[c] {
			seenC[c] = true
			contribs = append(contribs, c)
		}
	}
	now := s.now().UTC()
	rec := &HuntRecord{
		HuntID:               huntID,
		TenantRef:            req.TenantRef,
		EnvironmentRef:       req.EnvironmentRef,
		Question:             strings.TrimSpace(req.Question),
		Scope:                strings.TrimSpace(req.Scope),
		Objectives:           append([]string(nil), req.Objectives...),
		TimeStart:            req.TimeStart,
		TimeEnd:              req.TimeEnd,
		OwnerRef:             ownerRef,
		ContributorRefs:      contribs,
		State:                HuntStateDraft,
		Revision:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
		IsCase:               false,
		IsWorkQueue:          false,
		IsDetectionRule:      false,
		AutoConfirmedFinding: false,
		AuditTrail: []HuntAuditEntry{{
			EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
			TenantRef: req.TenantRef, Environment: req.EnvironmentRef,
			Action: "create-draft", HuntID: huntID, ToState: HuntStateDraft, CorrelationID: corr,
		}},
	}
	if err := s.store.Create(ctx, rec); err != nil {
		if errors.Is(err, ErrHuntStoreExists) {
			return nil, ErrorHuntAlreadyExists
		}
		return nil, ErrorOwnerResolutionFailed
	}
	return rec.Clone(), ErrorNone
}

type TransitionHuntRequest struct {
	TenantRef        string
	EnvironmentRef   string
	HuntID           string
	ExpectedRevision uint64
	TargetState      HuntState
	Conclusion       string
	Limitations      []string
	Reason           string
	CorrelationID    string
}

func validHuntTransition(from, to HuntState) bool {
	switch from {
	case HuntStateDraft:
		return to == HuntStateActive || to == HuntStateBlocked || to == HuntStateArchived
	case HuntStateActive:
		return to == HuntStatePaused || to == HuntStateBlocked || to == HuntStateCompleted || to == HuntStateInconclusive
	case HuntStatePaused:
		return to == HuntStateActive || to == HuntStateBlocked || to == HuntStateCompleted || to == HuntStateInconclusive
	case HuntStateBlocked:
		return to == HuntStateActive || to == HuntStatePaused || to == HuntStateCompleted || to == HuntStateInconclusive
	case HuntStateCompleted, HuntStateInconclusive:
		return to == HuntStateArchived
	default:
		return false
	}
}

func (s *HuntService) TransitionState(ctx context.Context, caller CallerContext, req TransitionHuntRequest) (*HuntRecord, ErrorCode) {
	corr := resolveHuntCorr(req.CorrelationID, s.nextID("corr-inv005"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, req.EnvironmentRef, PermissionHypothesisManage, "hunt.transition:"+string(req.TargetState), req.HuntID, corr); code != ErrorNone {
		return nil, code
	}
	if !req.TargetState.IsValid() {
		return nil, ErrorIllegalHuntTransition
	}
	cur, err := s.store.Get(ctx, req.TenantRef, req.HuntID)
	if err != nil {
		return nil, ErrorHuntNotFound
	}
	if cur.EnvironmentRef != req.EnvironmentRef {
		return nil, ErrorHuntNotFound
	}
	if cur.State == HuntStateArchived {
		return nil, ErrorHuntArchivedReadOnly
	}
	if !validHuntTransition(cur.State, req.TargetState) {
		return nil, ErrorIllegalHuntTransition
	}
	if req.Reason != "" && !validSafeText(req.Reason) {
		return nil, ErrorSecretMaterialForbidden
	}

	now := s.now().UTC()
	next := cur.Clone()
	switch req.TargetState {
	case HuntStateCompleted, HuntStateInconclusive:
		if !validSafeText(req.Conclusion) {
			return nil, ErrorMissingConclusion
		}
		for _, lim := range req.Limitations {
			if !validSafeText(lim) {
				return nil, ErrorSecretMaterialForbidden
			}
		}
		hasHealthySearchRun := false
		hasDegradedEvidence := false
		for _, ref := range cur.References {
			effState := ref.State
			if !isNilInterface(s.resolver) {
				callerCopy := caller
				resolved, rErr := s.resolver.ResolveReference(ctx, ReferenceResolutionRequest{
					TenantRef:      req.TenantRef,
					EnvironmentRef: req.EnvironmentRef,
					Kind:           ref.Kind,
					ID:             ref.ID,
					Version:        ref.Version,
					CorrelationID:  corr,
					Caller:         &callerCopy,
				})
				if rErr != nil {
					return nil, ErrorOwnerResolutionFailed
				}
				if !resolved.Exists || !resolved.Allowed || resolved.TenantRef != req.TenantRef ||
					(resolved.EnvironmentRef != "" && resolved.EnvironmentRef != req.EnvironmentRef) {
					hasDegradedEvidence = true
					effState = ReferenceUnavailable
				} else if resolved.State != "" {
					effState = resolved.State
				}
			}
			if ref.Kind == ReferenceSearchJob && effState == ReferenceAvailable {
				hasHealthySearchRun = true
			}
			if effState == ReferencePartial || effState == ReferenceStale || effState == ReferenceUnavailable {
				hasDegradedEvidence = true
			}
		}
		if req.TargetState == HuntStateCompleted && (!hasHealthySearchRun || hasDegradedEvidence || len(cur.Limitations) > 0 || len(req.Limitations) > 0) {
			// CAP-INV-005 §32: insufficient/partial/stale/unavailable sources or declared limitations
			// forbid claiming completed; analyst must close explicitly as inconclusive without confirming any Finding (P1-8).
			return nil, ErrorInconclusiveRequired
		}
		// Merge and deduplicate existing system limitations with analyst-supplied limitations
		// so system-recorded partial/stale/unavailable diagnostics are never erased (P1-8).
		mergedLimitations := make([]string, 0, len(cur.Limitations)+len(req.Limitations))
		seenLim := make(map[string]bool, len(cur.Limitations)+len(req.Limitations))
		for _, lim := range cur.Limitations {
			trimmed := strings.TrimSpace(lim)
			if trimmed != "" && !seenLim[trimmed] {
				seenLim[trimmed] = true
				mergedLimitations = append(mergedLimitations, trimmed)
			}
		}
		for _, lim := range req.Limitations {
			trimmed := strings.TrimSpace(lim)
			if trimmed != "" && !seenLim[trimmed] {
				seenLim[trimmed] = true
				mergedLimitations = append(mergedLimitations, trimmed)
			}
		}
		if req.TargetState == HuntStateInconclusive && len(mergedLimitations) == 0 {
			return nil, ErrorMissingLimitations
		}
		next.Conclusion = strings.TrimSpace(req.Conclusion)
		next.Limitations = mergedLimitations
		next.ClosedAt = now
	case HuntStateArchived:
		next.ArchivedAt = now
	}

	next.State = req.TargetState
	next.Revision = req.ExpectedRevision + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, HuntAuditEntry{
		EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: req.TenantRef, Environment: req.EnvironmentRef,
		Action: "transition", HuntID: cur.HuntID, FromState: cur.State, ToState: req.TargetState,
		Reason: strings.TrimSpace(req.Reason), CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, req.ExpectedRevision, next); err != nil {
		return nil, ErrorHuntConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

func (s *HuntService) ManageContributors(ctx context.Context, caller CallerContext, tenantRef, envRef, huntID string, expectedRev uint64, add, remove []string, corr string) (*HuntRecord, ErrorCode) {
	corr = resolveHuntCorr(corr, s.nextID("corr-inv005"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, envRef, PermissionHypothesisManage, "hunt.contributors", huntID, corr); code != ErrorNone {
		return nil, code
	}
	cur, err := s.store.Get(ctx, tenantRef, huntID)
	if err != nil || cur.EnvironmentRef != envRef {
		return nil, ErrorHuntNotFound
	}
	if cur.State == HuntStateArchived {
		return nil, ErrorHuntArchivedReadOnly
	}
	rmSet := make(map[string]bool, len(remove))
	for _, r := range remove {
		if !validScopeRef(r) || isWildcardScope(r) {
			return nil, ErrorInvalidContributor
		}
		rmSet[r] = true
	}
	cSet := make(map[string]bool)
	for _, c := range cur.ContributorRefs {
		if !rmSet[c] {
			cSet[c] = true
		}
	}
	for _, a := range add {
		if !validScopeRef(a) || isWildcardScope(a) {
			return nil, ErrorInvalidContributor
		}
		cSet[a] = true
	}
	updated := make([]string, 0, len(cSet))
	for c := range cSet {
		updated = append(updated, c)
	}
	sort.Strings(updated)
	now := s.now().UTC()
	next := cur.Clone()
	next.ContributorRefs = updated
	next.Revision = expectedRev + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, HuntAuditEntry{
		EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Environment: envRef, Action: "manage-contributors",
		HuntID: cur.HuntID, CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, expectedRev, next); err != nil {
		return nil, ErrorHuntConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

// LinkReference verifies a linked Query, SearchJob, Hypothesis, Case, or Incident against its
// canonical owner resolver (AUDIT-J) and attaches it to the Hunt with provenance.
func (s *HuntService) LinkReference(ctx context.Context, caller CallerContext, tenantRef, envRef, huntID string, expectedRev uint64, ref Reference, corr string) (*HuntRecord, ErrorCode) {
	corr = resolveHuntCorr(corr, s.nextID("corr-inv005"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, envRef, PermissionHypothesisManage, "hunt.link-reference", huntID, corr); code != ErrorNone {
		return nil, code
	}
	if isNilInterface(s.resolver) {
		return nil, ErrorOwnerResolverRequired
	}
	cur, err := s.store.Get(ctx, tenantRef, huntID)
	if err != nil || cur.EnvironmentRef != envRef {
		return nil, ErrorHuntNotFound
	}
	if cur.State == HuntStateArchived {
		return nil, ErrorHuntArchivedReadOnly
	}
	if _, ok := canonicalOwner(ref.Kind); !ok || !validScopeRef(ref.ID) || isWildcardScope(ref.ID) {
		return nil, ErrorInvalidReference
	}
	callerCopy := caller
	resolved, rErr := s.resolver.ResolveReference(ctx, ReferenceResolutionRequest{
		Kind:           ref.Kind,
		ID:             ref.ID,
		Version:        ref.Version,
		TenantRef:      tenantRef,
		EnvironmentRef: envRef,
		CorrelationID:  corr,
		Caller:         &callerCopy,
	})
	if rErr != nil {
		return nil, ErrorOwnerResolutionFailed
	}
	if !resolved.Exists || !resolved.Allowed {
		return nil, ErrorReferenceAccessDenied
	}
	if resolved.TenantRef != tenantRef {
		return nil, ErrorCrossTenantReference
	}
	if ref.Version != "" && resolved.Version != "" && resolved.Version != ref.Version {
		return nil, ErrorInvalidReference
	}
	if ref.Kind == ReferenceSearchJob {
		if strings.TrimSpace(resolved.EnvironmentRef) == "" {
			return nil, ErrorMissingReferenceEnvironment
		}
		if resolved.EnvironmentRef != envRef {
			return nil, ErrorCrossEnvironmentReference
		}
		// Verify referenced Query is already visible in this Hunt!
		foundQ := false
		for _, ex := range cur.References {
			if ex.Kind == ReferenceQuery && ex.ID == resolved.QueryRef {
				foundQ = true
				break
			}
		}
		if strings.TrimSpace(resolved.QueryRef) == "" || !foundQ {
			return nil, ErrorSearchJobQueryNotVisible
		}
	} else if resolved.EnvironmentRef != "" && resolved.EnvironmentRef != envRef {
		return nil, ErrorCrossEnvironmentReference
	}

	switch resolved.State {
	case ReferenceAvailable, ReferenceStale, ReferencePartial, ReferenceUnavailable:
	default:
		return nil, ErrorInvalidReferenceState
	}
	now := s.now().UTC()
	next := cur.Clone()
	attached := Reference{
		Kind:           ref.Kind,
		ID:             ref.ID,
		TenantRef:      resolved.TenantRef,
		EnvironmentRef: resolved.EnvironmentRef,
		AccessDecision: AccessAllow,
		QueryRef:       resolved.QueryRef,
		State:          resolved.State,
		Version:        resolved.Version,
		ProvenanceRef:  resolved.ProvenanceRef,
	}
	replaced := false
	for i := range next.References {
		sameKey := next.References[i].Kind == attached.Kind && next.References[i].ID == attached.ID
		if sameKey && attached.Kind == ReferenceQuery && next.References[i].Version != "" && attached.Version != "" {
			sameKey = next.References[i].Version == attached.Version
		}
		if sameKey {
			next.References[i] = attached
			replaced = true
			break
		}
	}
	if !replaced {
		next.References = append(next.References, attached)
	}
	next.Revision = expectedRev + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, HuntAuditEntry{
		EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: tenantRef, Environment: envRef, Action: "link:" + string(ref.Kind) + ":" + ref.ID,
		HuntID: cur.HuntID, CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, expectedRev, next); err != nil {
		return nil, ErrorHuntConcurrencyConflict
	}
	return next.Clone(), ErrorNone
}

// LaunchSearch executes a Query (either ad-hoc or via a SavedQueryAsset) through real Event Search
// SearchJobCoordinator and attaches the resulting Query + SearchJob references onto the Hunt.
type LaunchHuntSearchRequest struct {
	TenantRef         string
	EnvironmentRef    string
	HuntID            string
	ExpectedRevision  uint64
	SavedAssetID      string // optional: execute via CAP-INV-006 SavedQueryAssetService
	QueryRef          string
	QueryVersion      string
	QueryText         string
	Sources           []string
	AuthorizedSources []string
	ParameterValues   []savedqueryassets.ParameterValue
	Rationale         string
	CorrelationID     string
}

func (s *HuntService) LaunchSearch(ctx context.Context, caller CallerContext, req LaunchHuntSearchRequest) (*HuntRecord, eventsearch.SearchJob, ErrorCode) {
	corr := resolveHuntCorr(req.CorrelationID, s.nextID("corr-inv005-search"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, req.EnvironmentRef, PermissionHypothesisManage, "hunt.launch-search", req.HuntID, corr); code != ErrorNone {
		return nil, eventsearch.SearchJob{}, code
	}
	cur, err := s.store.Get(ctx, req.TenantRef, req.HuntID)
	if err != nil || cur.EnvironmentRef != req.EnvironmentRef {
		return nil, eventsearch.SearchJob{}, ErrorHuntNotFound
	}
	if cur.State == HuntStateArchived {
		return nil, eventsearch.SearchJob{}, ErrorHuntArchivedReadOnly
	}
	if cur.State != HuntStateActive {
		return nil, eventsearch.SearchJob{}, ErrorIllegalHuntTransition
	}
	if cur.Revision != req.ExpectedRevision {
		return nil, eventsearch.SearchJob{}, ErrorHuntConcurrencyConflict
	}
	if req.Rationale != "" && !validSafeText(req.Rationale) {
		return nil, eventsearch.SearchJob{}, ErrorSecretMaterialForbidden
	}

	var doneJob eventsearch.SearchJob
	queryRef := req.QueryRef
	queryVer := req.QueryVersion

	if strings.TrimSpace(req.SavedAssetID) != "" {
		if s.queryAssets == nil {
			return nil, eventsearch.SearchJob{}, ErrorOwnerResolverRequired
		}
		sqaCaller := savedqueryassets.CallerContext{
			PrincipalID:            caller.PrincipalID,
			ActiveTenantRef:        caller.ActiveTenantRef,
			AuthorizedTenants:      caller.AuthorizedTenants,
			ActiveEnvironmentRef:   caller.ActiveEnvironmentRef,
			AuthorizedEnvironments: caller.AuthorizedEnvironments,
			Teams:                  caller.Teams,
			Permissions:            caller.Permissions,
		}
		if _, aCode := s.queryAssets.Get(ctx, sqaCaller, req.TenantRef, req.SavedAssetID); aCode != savedqueryassets.ErrorNone {
			return nil, eventsearch.SearchJob{}, ErrorReferenceAccessDenied
		}
		execResp, eCode := s.queryAssets.ExecuteViaEventSearch(ctx, sqaCaller, savedqueryassets.ExecuteAssetRequest{
			TenantRef:         req.TenantRef,
			EnvironmentRef:    req.EnvironmentRef,
			AssetID:           req.SavedAssetID,
			QueryVersion:      req.QueryVersion,
			TimeStart:         cur.TimeStart,
			TimeEnd:           cur.TimeEnd,
			AuthorizedSources: req.AuthorizedSources,
			ParameterValues:   req.ParameterValues,
			Rationale:         req.Rationale,
			CorrelationID:     corr,
		})
		if eCode != savedqueryassets.ErrorNone || execResp.Handoff.Draft == nil {
			return nil, eventsearch.SearchJob{}, ErrorOwnerResolutionFailed
		}
		doneJob = execResp.Job
		// Stamp exact executed QueryRef and QueryVersion from execution provenance (eliminates TOCTOU, P2-4).
		queryRef = execResp.Handoff.Draft.QueryRef
		queryVer = doneJob.Provenance.QueryVersion
	} else {
		if s.coordinator == nil {
			return nil, eventsearch.SearchJob{}, ErrorOwnerResolverRequired
		}
		if !validScopeRef(queryRef) || isWildcardScope(queryRef) || !validScopeRef(queryVer) || isWildcardScope(queryVer) || !eventsearch.ValidateQueryStructure(req.QueryText) || eventsearch.ContainsRawSecret(req.QueryText) {
			return nil, eventsearch.SearchJob{}, ErrorInvalidReference
		}
		rationale := strings.TrimSpace(req.Rationale)
		if rationale == "" {
			rationale = "Hunt " + cur.HuntID + " search execution"
		}
		audit := eventsearch.AuditContext{ActorRef: caller.PrincipalID, Rationale: rationale}
		job, cErr := s.coordinator.Create(ctx, eventsearch.Input{
			TenantRef:              req.TenantRef,
			AuthorizedTenants:      caller.AuthorizedTenants,
			EnvironmentRef:         req.EnvironmentRef,
			AuthorizedEnvironments: caller.AuthorizedEnvironments,
			TimeStart:              cur.TimeStart,
			TimeEnd:                cur.TimeEnd,
			Sources:                req.Sources,
			AuthorizedSources:      req.AuthorizedSources,
			Permissions:            caller.Permissions,
			QueryPresent:           true,
			QueryValid:             true,
			QueryText:              req.QueryText,
			RequireQueryText:       true,
			CorrelationID:          corr,
			QueryVersion:           queryVer,
			QueryRef:               queryRef,
		}, audit)
		if cErr != nil {
			return nil, eventsearch.SearchJob{}, ErrorOwnerResolutionFailed
		}
		var eErr error
		doneJob, eErr = s.coordinator.Execute(ctx, req.TenantRef, job.ID, audit)
		if eErr != nil {
			isTerminalBackendOutcome := (errors.Is(eErr, eventsearch.ErrBackendExecution) || errors.Is(eErr, eventsearch.ErrBackendResultInvalid)) &&
				doneJob.ID != "" && (doneJob.State == eventsearch.JobFailed || doneJob.State == eventsearch.JobPartial)
			if !isTerminalBackendOutcome {
				return nil, eventsearch.SearchJob{}, ErrorOwnerResolutionFailed
			}
		}
	}

	jobRefState := ReferenceAvailable
	switch doneJob.State {
	case eventsearch.JobCompleted:
		jobRefState = ReferenceAvailable
		if !isNilInterface(s.execStore) && validScopeRef(doneJob.RunID) {
			execRec, gErr := s.execStore.GetExecution(ctx, req.TenantRef, doneJob.RunID)
			if gErr != nil {
				jobRefState = ReferenceStale
			} else if !execRec.ExpiresAt.IsZero() && !s.now().UTC().Before(execRec.ExpiresAt.UTC()) {
				jobRefState = ReferenceStale
			} else {
				for _, fr := range execRec.SourceFreshness {
					if fr.Stale || !fr.Available ||
						fr.Status == eventsearch.FreshnessStale ||
						fr.Status == eventsearch.FreshnessUnknown ||
						fr.Status == eventsearch.FreshnessUnavailable ||
						fr.Status == eventsearch.FreshnessReadFailed ||
						fr.Status == eventsearch.FreshnessUnauthorized {
						jobRefState = ReferenceStale
						break
					}
				}
			}
		}
	case eventsearch.JobPartial:
		jobRefState = ReferencePartial
	default:
		jobRefState = ReferenceUnavailable
	}

	now := s.now().UTC()
	next := cur.Clone()
	upsertRef := func(r Reference) {
		for i := range next.References {
			sameKey := next.References[i].Kind == r.Kind && next.References[i].ID == r.ID
			if sameKey && r.Kind == ReferenceQuery && next.References[i].Version != "" && r.Version != "" {
				sameKey = next.References[i].Version == r.Version
			}
			if sameKey {
				next.References[i] = r
				return
			}
		}
		next.References = append(next.References, r)
	}
	upsertRef(Reference{
		Kind: ReferenceQuery, ID: queryRef, TenantRef: req.TenantRef,
		AccessDecision: AccessAllow, State: ReferenceAvailable, Version: queryVer, ProvenanceRef: corr,
	})
	upsertRef(Reference{
		Kind: ReferenceSearchJob, ID: doneJob.ID, TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
		AccessDecision: AccessAllow, QueryRef: queryRef, State: jobRefState, Version: queryVer, ProvenanceRef: doneJob.RunID,
	})
	if jobRefState != ReferenceAvailable {
		next.Limitations = append(next.Limitations, "search-job:"+doneJob.ID+":"+string(jobRefState))
	}
	next.Revision = req.ExpectedRevision + 1
	next.UpdatedAt = now
	next.AuditTrail = append(next.AuditTrail, HuntAuditEntry{
		EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
		TenantRef: req.TenantRef, Environment: req.EnvironmentRef,
		Action: "launch-search:" + doneJob.ID, HuntID: cur.HuntID, CorrelationID: corr,
	})
	if err := s.store.CompareAndSwap(ctx, req.ExpectedRevision, next); err != nil {
		return nil, doneJob, ErrorHuntConcurrencyConflict
	}
	return next.Clone(), doneJob, ErrorNone
}

// ReferenceSelector disambiguates a Hunt reference by exact (Kind, ID, optional Version) tuple (P1-7 / INV-C01).
type ReferenceSelector struct {
	Kind    ReferenceKind
	ID      string
	Version string
}

// PromotedEventSelector explicitly disambiguates a promoted telemetry event by composite
// (SourceRef, EventRef) identity (INV-C05).
type PromotedEventSelector struct {
	SourceRef string
	EventRef  string
}

// PrepareCasePromotionRequest selects an explicit subset of Hunt references and matched events
// for promotion to an Investigate Case (CAP-INV-102).
type PrepareCasePromotionRequest struct {
	TenantRef         string
	EnvironmentRef    string
	HuntID            string
	SelectedRefIDs    []string
	SelectedRefs      []ReferenceSelector
	SelectedEventRefs []string
	SelectedEvents    []PromotedEventSelector
	AuthorizedSources []string
	Summary           string
	CorrelationID     string
}

func (s *HuntService) PrepareCasePromotion(ctx context.Context, caller CallerContext, req PrepareCasePromotionRequest) (*CasePromotionPackage, ErrorCode) {
	corr := resolveHuntCorr(req.CorrelationID, s.nextID("corr-inv005-promote"))
	if code := s.authorizeClass2(ctx, caller, req.TenantRef, req.EnvironmentRef, PermissionCaseCreate, "hunt.promote-to-case", req.HuntID, corr); code != ErrorNone {
		return nil, code
	}
	if isNilInterface(s.resolver) {
		return nil, ErrorOwnerResolverRequired
	}
	cur, err := s.store.Get(ctx, req.TenantRef, req.HuntID)
	if err != nil || cur.EnvironmentRef != req.EnvironmentRef {
		return nil, ErrorHuntNotFound
	}
	if cur.State != HuntStateActive && cur.State != HuntStateCompleted && cur.State != HuntStateInconclusive {
		return nil, ErrorIllegalHuntTransition
	}
	if !validSafeText(req.Summary) || (len(req.SelectedRefIDs) == 0 && len(req.SelectedRefs) == 0) {
		return nil, ErrorInvalidPromotionSelect
	}
	type refPairKey struct {
		kind    ReferenceKind
		id      string
		version string
	}
	refsByPair := make(map[refPairKey]Reference, len(cur.References))
	refsByKindID := make(map[refPairKey][]Reference, len(cur.References))
	refsByID := make(map[string][]Reference, len(cur.References))
	for _, r := range cur.References {
		refsByPair[refPairKey{kind: r.Kind, id: r.ID, version: r.Version}] = r
		refsByKindID[refPairKey{kind: r.Kind, id: r.ID}] = append(refsByKindID[refPairKey{kind: r.Kind, id: r.ID}], r)
		refsByID[r.ID] = append(refsByID[r.ID], r)
	}
	selectedRefs := make([]Reference, 0, len(req.SelectedRefs)+len(req.SelectedRefIDs))
	selectedJobIDs := make([]string, 0)
	seenPairs := make(map[refPairKey]bool)
	callerCopy := caller
	addCandidate := func(ref Reference) ErrorCode {
		pk := refPairKey{kind: ref.Kind, id: ref.ID, version: ref.Version}
		if seenPairs[pk] {
			return ErrorNone
		}
		// Live server-side re-authorization via ReferenceOwnerResolver at promotion time (P1-7 / INV-C01 / INV-C02).
		resolved, rErr := s.resolver.ResolveReference(ctx, ReferenceResolutionRequest{
			TenantRef:      req.TenantRef,
			EnvironmentRef: req.EnvironmentRef,
			Kind:           ref.Kind,
			ID:             ref.ID,
			Version:        ref.Version,
			CorrelationID:  corr,
			Caller:         &callerCopy,
		})
		if rErr != nil {
			return ErrorOwnerResolutionFailed
		}
		if !resolved.Exists || !resolved.Allowed || resolved.TenantRef != req.TenantRef ||
			(resolved.EnvironmentRef != "" && resolved.EnvironmentRef != req.EnvironmentRef) {
			return ErrorReferenceAccessDenied
		}
		if ref.Version != "" && resolved.Version != "" && resolved.Version != ref.Version {
			return ErrorReferenceAccessDenied
		}
		liveRef := ref
		liveRef.State = resolved.State
		if resolved.QueryRef != "" {
			liveRef.QueryRef = resolved.QueryRef
		}
		if resolved.Version != "" {
			liveRef.Version = resolved.Version
		}
		if resolved.ProvenanceRef != "" {
			liveRef.ProvenanceRef = resolved.ProvenanceRef
		}
		seenPairs[pk] = true
		selectedRefs = append(selectedRefs, liveRef)
		if ref.Kind == ReferenceSearchJob {
			selectedJobIDs = append(selectedJobIDs, ref.ID)
		}
		return ErrorNone
	}
	if len(req.SelectedRefs) > 0 {
		for _, sel := range req.SelectedRefs {
			var ref Reference
			var ok bool
			if sel.Version != "" {
				ref, ok = refsByPair[refPairKey{kind: sel.Kind, id: sel.ID, version: sel.Version}]
			} else {
				matches := refsByKindID[refPairKey{kind: sel.Kind, id: sel.ID}]
				if len(matches) == 1 {
					ref, ok = matches[0], true
				}
			}
			if !ok {
				return nil, ErrorInvalidPromotionSelect
			}
			if code := addCandidate(ref); code != ErrorNone {
				return nil, code
			}
		}
	} else {
		for _, id := range req.SelectedRefIDs {
			matches := refsByID[id]
			if len(matches) != 1 {
				// 0 matches = unattached; >1 matches = ambiguous Kind/version collision requiring SelectedRefs (P1-7).
				return nil, ErrorInvalidPromotionSelect
			}
			if code := addCandidate(matches[0]); code != ErrorNone {
				return nil, code
			}
		}
	}
	hasEventSelection := len(req.SelectedEventRefs) > 0 || len(req.SelectedEvents) > 0
	// Promoting SearchJobs or matched events requires explicit SearchJob + Telemetry read permissions
	// and live per-actor source authorization (P1-7 / INV-C05).
	if len(selectedJobIDs) > 0 || hasEventSelection {
		if !caller.hasPerm(PermissionSearchJobRead) || !caller.hasPerm(eventsearch.PermissionTelemetryRead) {
			return nil, ErrorHuntPermissionDenied
		}
	}
	// Verify every promoted SearchJob against live canonical source authorization when wired (INV-C05).
	if len(selectedJobIDs) > 0 && !isNilInterface(s.jobStore) && !isNilInterface(s.sourceAuth) {
		for _, jid := range selectedJobIDs {
			job, jErr := s.jobStore.Get(ctx, req.TenantRef, jid)
			if jErr != nil || job.Provenance.TenantRef != req.TenantRef || job.Provenance.EnvironmentRef != req.EnvironmentRef {
				return nil, ErrorReferenceAccessDenied
			}
			if len(job.Provenance.Sources) == 0 {
				return nil, ErrorReferenceAccessDenied
			}
			for _, src := range job.Provenance.Sources {
				if !s.sourceAuth.AuthorizeSource(ctx, caller.PrincipalID, req.TenantRef, req.EnvironmentRef, src) {
					return nil, ErrorReferenceAccessDenied
				}
			}
		}
	}
	// If selected events are included, verify every event belongs to a completed/partial selected SearchJob
	// under an explicitly authorized source with composite (SourceRef, EventRef) disambiguation (INV-C05).
	var selectedEvents []PromotedEventRef
	var normalizedEventRefs []string
	if hasEventSelection {
		if isNilInterface(s.jobStore) || len(selectedJobIDs) == 0 {
			return nil, ErrorInvalidPromotionSelect
		}
		if isNilInterface(s.sourceAuth) && len(req.AuthorizedSources) == 0 {
			return nil, ErrorInvalidPromotionSelect
		}
		authSources := make(map[string]bool, len(req.AuthorizedSources))
		for _, src := range req.AuthorizedSources {
			if !validScopeRef(src) || isWildcardScope(src) {
				return nil, ErrorInvalidPromotionSelect
			}
			authSources[src] = true
		}
		isSourceAuthorized := func(src string) bool {
			if !validScopeRef(src) || isWildcardScope(src) {
				return false
			}
			if !isNilInterface(s.sourceAuth) {
				if !s.sourceAuth.AuthorizeSource(ctx, caller.PrincipalID, req.TenantRef, req.EnvironmentRef, src) {
					return false
				}
				if len(authSources) > 0 && !authSources[src] {
					return false
				}
				return true
			}
			return authSources[src]
		}
		type compositeEvKey struct {
			source   string
			eventRef string
		}
		validByComposite := make(map[compositeEvKey]PromotedEventRef)
		validByBare := make(map[string][]PromotedEventRef)
		for _, jid := range selectedJobIDs {
			job, jErr := s.jobStore.Get(ctx, req.TenantRef, jid)
			if jErr != nil || job.Provenance.EnvironmentRef != req.EnvironmentRef ||
				(job.State != eventsearch.JobCompleted && job.State != eventsearch.JobPartial) {
				return nil, ErrorInvalidPromotionSelect
			}
			for _, rr := range job.ResultRefs {
				if !isSourceAuthorized(rr.Source) {
					continue
				}
				ck := compositeEvKey{source: rr.Source, eventRef: rr.Ref}
				if _, exists := validByComposite[ck]; !exists {
					meta := PromotedEventRef{
						EventRef:     rr.Ref,
						SourceRef:    rr.Source,
						JobID:        job.ID,
						RunID:        job.RunID,
						QueryVersion: job.Provenance.QueryVersion,
					}
					validByComposite[ck] = meta
					validByBare[rr.Ref] = append(validByBare[rr.Ref], meta)
				}
			}
		}
		seenComp := make(map[compositeEvKey]bool, len(req.SelectedEvents)+len(req.SelectedEventRefs))
		selectedEvents = make([]PromotedEventRef, 0, len(req.SelectedEvents)+len(req.SelectedEventRefs))
		normalizedEventRefs = make([]string, 0, len(req.SelectedEvents)+len(req.SelectedEventRefs))
		appendEvent := func(meta PromotedEventRef) ErrorCode {
			ck := compositeEvKey{source: meta.SourceRef, eventRef: meta.EventRef}
			if seenComp[ck] {
				return ErrorInvalidPromotionSelect
			}
			seenComp[ck] = true
			selectedEvents = append(selectedEvents, meta)
			normalizedEventRefs = append(normalizedEventRefs, meta.EventRef)
			return ErrorNone
		}
		if len(req.SelectedEvents) > 0 {
			for _, sel := range req.SelectedEvents {
				if !validScopeRef(sel.SourceRef) || isWildcardScope(sel.SourceRef) ||
					!validScopeRef(sel.EventRef) || isWildcardScope(sel.EventRef) {
					return nil, ErrorInvalidPromotionSelect
				}
				meta, ok := validByComposite[compositeEvKey{source: sel.SourceRef, eventRef: sel.EventRef}]
				if !ok {
					return nil, ErrorInvalidPromotionSelect
				}
				if code := appendEvent(meta); code != ErrorNone {
					return nil, code
				}
			}
		} else {
			for _, rawRef := range req.SelectedEventRefs {
				trimmed := strings.TrimSpace(rawRef)
				if trimmed == "" || isWildcardScope(trimmed) {
					return nil, ErrorInvalidPromotionSelect
				}
				if srcPart, evPart, hasAt := strings.Cut(strings.TrimPrefix(trimmed, "event:"), "@"); hasAt {
					if !validScopeRef(srcPart) || !validScopeRef(evPart) {
						return nil, ErrorInvalidPromotionSelect
					}
					meta, ok := validByComposite[compositeEvKey{source: srcPart, eventRef: evPart}]
					if !ok {
						return nil, ErrorInvalidPromotionSelect
					}
					if code := appendEvent(meta); code != ErrorNone {
						return nil, code
					}
					continue
				}
				if !validScopeRef(trimmed) {
					return nil, ErrorInvalidPromotionSelect
				}
				matches := validByBare[trimmed]
				// Fail closed on 0 matches or >1 colliding sources for a bare eventRef (INV-C05).
				if len(matches) != 1 {
					return nil, ErrorInvalidPromotionSelect
				}
				if code := appendEvent(matches[0]); code != ErrorNone {
					return nil, code
				}
			}
		}
	}
	now := s.now().UTC()
	ttl := s.promotionTTL
	if ttl <= 0 {
		ttl = defaultPromotionTTL
	}
	// R2-P3-1: Exclude limitation markers referencing unauthorized/revoked SearchJobs before computing PayloadDigest.
	promoLimitations := make([]string, 0, len(cur.Limitations))
	for _, lim := range cur.Limitations {
		if strings.HasPrefix(lim, "search-job:") {
			jobID, _, _ := strings.Cut(strings.TrimPrefix(lim, "search-job:"), ":")
			if jobID != "" && !isNilInterface(s.resolver) {
				resolved, rErr := s.resolver.ResolveReference(ctx, ReferenceResolutionRequest{
					Kind: ReferenceSearchJob, ID: jobID, TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
					CorrelationID: corr, Caller: &caller,
				})
				if rErr != nil || !resolved.Exists || !resolved.Allowed || resolved.TenantRef != req.TenantRef ||
					(resolved.EnvironmentRef != "" && resolved.EnvironmentRef != req.EnvironmentRef) {
					continue
				}
			}
		}
		promoLimitations = append(promoLimitations, lim)
	}
	pkg := &CasePromotionPackage{
		PromotionID:          s.nextID("promo-inv005"),
		TenantRef:            cur.TenantRef,
		EnvironmentRef:       cur.EnvironmentRef,
		SourceHuntID:         cur.HuntID,
		SourceHuntRevision:   cur.Revision,
		SourceHuntState:      cur.State,
		Question:             cur.Question,
		Scope:                cur.Scope,
		TimeRange:            TimeRange{Start: cur.TimeStart, End: cur.TimeEnd},
		HuntOwnerRef:         cur.OwnerRef,
		ContributorRefs:      append([]string(nil), cur.ContributorRefs...),
		SelectedReferences:   selectedRefs,
		SelectedEventRefs:    normalizedEventRefs,
		SelectedEvents:       selectedEvents,
		Summary:              strings.TrimSpace(req.Summary),
		Limitations:          promoLimitations,
		ReturnContext:        "/investigate/hunts/" + cur.HuntID,
		InitiatedBy:          caller.PrincipalID,
		CorrelationID:        corr,
		PreparedAt:           now,
		ExpiresAt:            now.Add(ttl),
		HuntMutatedIntoCase:  false,
		AutoConfirmedFinding: false,
	}
	pkg.PayloadDigest = ComputeCasePromotionDigest(pkg)
	if ps, ok := s.store.(HuntPromotionStore); ok {
		if err := ps.SavePromotion(ctx, pkg); err != nil {
			return nil, ErrorOwnerResolutionFailed
		}
	}
	return pkg.Clone(), ErrorNone
}

// ReuseFromArchive creates a brand-new draft Hunt derived from an archived Hunt while keeping
// the archived Hunt byte-for-byte immutable.
func (s *HuntService) ReuseFromArchive(ctx context.Context, caller CallerContext, tenantRef, envRef, archivedHuntID, newHuntID, newTimeStart, newTimeEnd, corr string) (*HuntRecord, ErrorCode) {
	corr = resolveHuntCorr(corr, s.nextID("corr-inv005-reuse"))
	if code := s.authorizeClass2(ctx, caller, tenantRef, envRef, PermissionHypothesisManage, "hunt.reuse-from-archive", archivedHuntID, corr); code != ErrorNone {
		return nil, code
	}
	arch, err := s.store.Get(ctx, tenantRef, archivedHuntID)
	if err != nil || arch.EnvironmentRef != envRef {
		return nil, ErrorHuntNotFound
	}
	if arch.State != HuntStateArchived {
		return nil, ErrorIllegalHuntTransition
	}
	if newHuntID != "" && newHuntID == archivedHuntID {
		return nil, ErrorHuntAlreadyExists
	}
	if newTimeStart == "" {
		newTimeStart = arch.TimeStart
	}
	if newTimeEnd == "" {
		newTimeEnd = arch.TimeEnd
	}
	start, err1 := time.Parse(time.RFC3339, newTimeStart)
	end, err2 := time.Parse(time.RFC3339, newTimeEnd)
	if err1 != nil || err2 != nil || !start.Before(end) {
		return nil, ErrorInvalidTimeRange
	}
	if strings.TrimSpace(newHuntID) == "" {
		newHuntID = s.nextID("hunt-reuse")
	}
	if !validScopeRef(newHuntID) || isWildcardScope(newHuntID) {
		return nil, ErrorInvalidReference
	}
	now := s.now().UTC()
	// Copy only live-authorized reusable Query references (not stale historical SearchJob runs or revoked queries) (F01 / P2-3).
	reusableRefs := make([]Reference, 0)
	for _, r := range arch.References {
		if r.Kind != ReferenceQuery {
			continue
		}
		if isNilInterface(s.resolver) {
			continue
		}
		resolved, rErr := s.resolver.ResolveReference(ctx, ReferenceResolutionRequest{
			Kind:           r.Kind,
			ID:             r.ID,
			Version:        r.Version,
			TenantRef:      tenantRef,
			EnvironmentRef: envRef,
			CorrelationID:  corr,
			Caller:         &caller,
		})
		if rErr != nil || !resolved.Exists || !resolved.Allowed || resolved.TenantRef != tenantRef ||
			(resolved.EnvironmentRef != "" && resolved.EnvironmentRef != envRef) {
			continue
		}
		reusableRefs = append(reusableRefs, r)
	}
	rec := &HuntRecord{
		HuntID:               newHuntID,
		TenantRef:            arch.TenantRef,
		EnvironmentRef:       arch.EnvironmentRef,
		Question:             arch.Question,
		Scope:                arch.Scope,
		Objectives:           append([]string(nil), arch.Objectives...),
		TimeStart:            newTimeStart,
		TimeEnd:              newTimeEnd,
		OwnerRef:             caller.PrincipalID,
		ContributorRefs:      append([]string(nil), arch.ContributorRefs...),
		State:                HuntStateDraft,
		References:           reusableRefs,
		DerivedFromHuntID:    arch.HuntID,
		Revision:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
		IsCase:               false,
		IsWorkQueue:          false,
		IsDetectionRule:      false,
		AutoConfirmedFinding: false,
		AuditTrail: []HuntAuditEntry{{
			EventID: s.nextID("aud-inv005"), At: now, ActorRef: caller.PrincipalID,
			TenantRef: tenantRef, Environment: envRef, Action: "reuse-from-archive:" + arch.HuntID,
			HuntID: newHuntID, ToState: HuntStateDraft, CorrelationID: corr,
		}},
	}
	if err := s.store.Create(ctx, rec); err != nil {
		if errors.Is(err, ErrHuntStoreExists) {
			return nil, ErrorHuntAlreadyExists
		}
		return nil, ErrorOwnerResolutionFailed
	}
	return rec.Clone(), ErrorNone
}

func (s *HuntService) Get(ctx context.Context, caller CallerContext, tenantRef, envRef, huntID string) (*HuntRecord, ErrorCode) {
	if !validScopeRef(tenantRef) || isWildcardScope(tenantRef) || !containsValidScope(caller.AuthorizedTenants, tenantRef) {
		return nil, ErrorCrossTenant
	}
	if !validScopeRef(envRef) || isWildcardScope(envRef) || !containsValidScope(caller.AuthorizedEnvironments, envRef) {
		return nil, ErrorUnauthorizedEnvironment
	}
	if !caller.hasPerm(PermissionQueryRead) && !caller.hasPerm(PermissionHypothesisRead) && !caller.hasPerm(PermissionCaseRead) {
		return nil, ErrorHuntPermissionDenied
	}
	h, err := s.store.Get(ctx, tenantRef, huntID)
	if err != nil || h.EnvironmentRef != envRef {
		return nil, ErrorHuntNotFound
	}
	return h, ErrorNone
}

// ProjectAuthoritative projects a persisted Hunt through ProjectAuthorized (AUDIT-J).
func (s *HuntService) ProjectAuthoritative(ctx context.Context, caller CallerContext, tenantRef, envRef, huntID, corr string) Result {
	h, code := s.Get(ctx, caller, tenantRef, envRef, huntID)
	if code != ErrorNone {
		return Result{AuditRequired: true, ErrorCode: code}
	}
	callerCopy := caller
	return ProjectAuthorized(ctx, Input{
		TenantRef:              h.TenantRef,
		AuthorizedTenants:      caller.AuthorizedTenants,
		EnvironmentRef:         h.EnvironmentRef,
		AuthorizedEnvironments: caller.AuthorizedEnvironments,
		Question:               h.Question,
		Scope:                  h.Scope,
		TimeStart:              h.TimeStart,
		TimeEnd:                h.TimeEnd,
		OwnerRef:               h.OwnerRef,
		ContributorRefs:        h.ContributorRefs,
		References:             h.References,
		CorrelationID:          corr,
		Caller:                 &callerCopy,
	}, s.resolver)
}

func resolveHuntCorr(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" && validScopeRef(trimmed) && !eventsearch.ContainsRawSecret(trimmed) {
		return trimmed
	}
	return fallback
}

func validSafeText(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || len(trimmed) > 2048 || !utf8.ValidString(s) || eventsearch.ContainsRawSecret(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\t' && r != '\n' {
			return false
		}
	}
	return true
}
