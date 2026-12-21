package eventinspection

import (
	"context"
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
	"time"
)

const (
	maxHandoffSnapshotBytes = 8 << 20
	handoffLockTimeout      = 5 * time.Second
	handoffLockStaleAge     = 30 * time.Second
)

var (
	ErrInvalidHandoffStore = errors.New("invalid inspection handoff store")
	ErrHandoffNotFound     = errors.New("inspection handoff draft not found")
	ErrHandoffExists       = errors.New("inspection handoff draft already exists")
	ErrHandoffInvalid      = errors.New("invalid inspection handoff draft")
	ErrHandoffLockTimeout  = errors.New("inspection handoff file lock timeout")
)

func writeDigestField(h io.Writer, s string) {
	_, _ = fmt.Fprintf(h, "%d:%s|", len(s), s)
}

func formatDigestTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// ComputeCaseEventLinkDigest produces a canonical SHA-256 integrity digest over CaseEventLinkDraft.
func ComputeCaseEventLinkDigest(d CaseEventLinkDraft) string {
	h := sha256.New()
	writeDigestField(h, "case-event-link-v1")
	writeDigestField(h, d.DraftID)
	writeDigestField(h, d.TenantRef)
	writeDigestField(h, d.EnvironmentRef)
	writeDigestField(h, d.CaseRef)
	writeDigestField(h, d.EventRef)
	writeDigestField(h, d.SourceRef)
	writeDigestField(h, d.DataSourceRef)
	writeDigestField(h, d.JobID)
	writeDigestField(h, d.RunID)
	writeDigestField(h, d.QueryRef)
	writeDigestField(h, d.QueryVersion)
	writeDigestField(h, d.ActorRef)
	writeDigestField(h, d.Rationale)
	writeDigestField(h, d.CorrelationID)
	writeDigestField(h, formatDigestTime(d.PreparedAt))
	writeDigestField(h, formatDigestTime(d.ExpiresAt))
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeArtifactProposalDigest produces a canonical SHA-256 integrity digest over ArtifactProposalDraft.
func ComputeArtifactProposalDigest(d ArtifactProposalDraft) string {
	h := sha256.New()
	writeDigestField(h, "artifact-proposal-v1")
	writeDigestField(h, d.DraftID)
	writeDigestField(h, d.TenantRef)
	writeDigestField(h, d.EnvironmentRef)
	writeDigestField(h, d.CaseRef)
	writeDigestField(h, d.EventRef)
	writeDigestField(h, d.SourceRef)
	writeDigestField(h, d.DataSourceRef)
	writeDigestField(h, d.JobID)
	writeDigestField(h, d.RunID)
	writeDigestField(h, d.QueryRef)
	writeDigestField(h, d.QueryVersion)
	writeDigestField(h, d.ActorRef)
	writeDigestField(h, d.Rationale)
	writeDigestField(h, d.CorrelationID)
	writeDigestField(h, formatDigestTime(d.PreparedAt))
	writeDigestField(h, formatDigestTime(d.ExpiresAt))
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeEvidenceCandidateDigest produces a canonical SHA-256 integrity digest over EvidenceCandidateDraft.
func ComputeEvidenceCandidateDigest(d EvidenceCandidateDraft) string {
	h := sha256.New()
	writeDigestField(h, "evidence-candidate-v1")
	writeDigestField(h, d.DraftID)
	writeDigestField(h, d.TenantRef)
	writeDigestField(h, d.EnvironmentRef)
	writeDigestField(h, d.CaseRef)
	writeDigestField(h, d.EventRef)
	writeDigestField(h, d.SourceRef)
	writeDigestField(h, d.DataSourceRef)
	writeDigestField(h, d.JobID)
	writeDigestField(h, d.RunID)
	writeDigestField(h, d.QueryRef)
	writeDigestField(h, d.QueryVersion)
	writeDigestField(h, d.ActorRef)
	writeDigestField(h, d.Rationale)
	writeDigestField(h, d.CorrelationID)
	writeDigestField(h, formatDigestTime(d.PreparedAt))
	writeDigestField(h, formatDigestTime(d.ExpiresAt))
	for _, item := range d.ProvenanceChecklist {
		writeDigestField(h, item)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// InspectionHandoffStore durably records server-issued Event Inspection handoff drafts
// (Case links, Artifact proposals, Evidence candidates) so downstream Case acceptance can
// independently verify authenticity, expiry, and immutability (INV-C03 / INV-S12).
type InspectionHandoffStore interface {
	SaveCaseLinkDraft(ctx context.Context, draft CaseEventLinkDraft) error
	GetCaseLinkDraft(ctx context.Context, tenantRef, draftID string) (CaseEventLinkDraft, error)
	SaveArtifactProposalDraft(ctx context.Context, draft ArtifactProposalDraft) error
	GetArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) (ArtifactProposalDraft, error)
	SaveEvidenceCandidateDraft(ctx context.Context, draft EvidenceCandidateDraft) error
	GetEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) (EvidenceCandidateDraft, error)
}

type handoffDraftKey struct {
	tenantRef string
	draftID   string
}

type inspectionHandoffSnapshot struct {
	SchemaVersion      int                      `json:"schema_version"`
	CaseLinks          []CaseEventLinkDraft     `json:"case_links"`
	ArtifactProposals  []ArtifactProposalDraft  `json:"artifact_proposals"`
	EvidenceCandidates []EvidenceCandidateDraft `json:"evidence_candidates"`
}

// InMemoryInspectionHandoffStore is a thread-safe in-memory InspectionHandoffStore.
type InMemoryInspectionHandoffStore struct {
	mu                 sync.RWMutex
	caseLinks          map[handoffDraftKey]CaseEventLinkDraft
	artifactProposals  map[handoffDraftKey]ArtifactProposalDraft
	evidenceCandidates map[handoffDraftKey]EvidenceCandidateDraft
	onCommit           func(inspectionHandoffSnapshot) error
}

// NewInMemoryInspectionHandoffStore constructs an empty InMemoryInspectionHandoffStore.
func NewInMemoryInspectionHandoffStore() *InMemoryInspectionHandoffStore {
	return &InMemoryInspectionHandoffStore{
		caseLinks:          make(map[handoffDraftKey]CaseEventLinkDraft),
		artifactProposals:  make(map[handoffDraftKey]ArtifactProposalDraft),
		evidenceCandidates: make(map[handoffDraftKey]EvidenceCandidateDraft),
	}
}

func validateCommonDraftFields(draftID, tenantRef, envRef, caseRef, eventRef, sourceRef, actorRef, corrID, rationale string, preparedAt, expiresAt time.Time) error {
	if !validOpaqueReference(draftID) ||
		!validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) ||
		!validOpaqueReference(envRef) || isWildcardScope(envRef) ||
		!validOpaqueReference(caseRef) || isWildcardScope(caseRef) ||
		!validOpaqueReference(eventRef) || !validOpaqueReference(sourceRef) || isWildcardScope(sourceRef) ||
		!validOpaqueReference(actorRef) || isWildcardScope(actorRef) ||
		!validOpaqueReference(corrID) || !validProposalRationale(rationale) ||
		preparedAt.IsZero() || !expiresAt.After(preparedAt) {
		return ErrHandoffInvalid
	}
	return nil
}

func validateCaseEventLinkDraft(d CaseEventLinkDraft) error {
	if err := validateCommonDraftFields(d.DraftID, d.TenantRef, d.EnvironmentRef, d.CaseRef, d.EventRef, d.SourceRef, d.ActorRef, d.CorrelationID, d.Rationale, d.PreparedAt, d.ExpiresAt); err != nil {
		return err
	}
	if d.EventMutated || d.AutoPromoted || !d.Open014RefOnly || d.PayloadDigest != ComputeCaseEventLinkDigest(d) {
		return ErrHandoffInvalid
	}
	return nil
}

func validateArtifactProposalDraft(d ArtifactProposalDraft) error {
	if err := validateCommonDraftFields(d.DraftID, d.TenantRef, d.EnvironmentRef, d.CaseRef, d.EventRef, d.SourceRef, d.ActorRef, d.CorrelationID, d.Rationale, d.PreparedAt, d.ExpiresAt); err != nil {
		return err
	}
	if d.EventMutated || d.ArtifactAutoCreated || !d.Open014ReferenceOnly || d.PayloadDigest != ComputeArtifactProposalDigest(d) {
		return ErrHandoffInvalid
	}
	return nil
}

func validateEvidenceCandidateDraft(d EvidenceCandidateDraft) error {
	if err := validateCommonDraftFields(d.DraftID, d.TenantRef, d.EnvironmentRef, d.CaseRef, d.EventRef, d.SourceRef, d.ActorRef, d.CorrelationID, d.Rationale, d.PreparedAt, d.ExpiresAt); err != nil {
		return err
	}
	if d.EventMutated || d.Qualified || d.AutoPromotedToEvidence || !d.RequiresCAPINV107 || len(d.ProvenanceChecklist) == 0 || d.PayloadDigest != ComputeEvidenceCandidateDigest(d) {
		return ErrHandoffInvalid
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) snapshotLocked() inspectionHandoffSnapshot {
	snap := inspectionHandoffSnapshot{
		SchemaVersion:      1,
		CaseLinks:          make([]CaseEventLinkDraft, 0, len(s.caseLinks)),
		ArtifactProposals:  make([]ArtifactProposalDraft, 0, len(s.artifactProposals)),
		EvidenceCandidates: make([]EvidenceCandidateDraft, 0, len(s.evidenceCandidates)),
	}
	for _, d := range s.caseLinks {
		snap.CaseLinks = append(snap.CaseLinks, d)
	}
	for _, d := range s.artifactProposals {
		snap.ArtifactProposals = append(snap.ArtifactProposals, d)
	}
	for _, d := range s.evidenceCandidates {
		cp := d
		cp.ProvenanceChecklist = append([]string(nil), d.ProvenanceChecklist...)
		snap.EvidenceCandidates = append(snap.EvidenceCandidates, cp)
	}
	sort.Slice(snap.CaseLinks, func(i, j int) bool {
		if snap.CaseLinks[i].TenantRef != snap.CaseLinks[j].TenantRef {
			return snap.CaseLinks[i].TenantRef < snap.CaseLinks[j].TenantRef
		}
		return snap.CaseLinks[i].DraftID < snap.CaseLinks[j].DraftID
	})
	sort.Slice(snap.ArtifactProposals, func(i, j int) bool {
		if snap.ArtifactProposals[i].TenantRef != snap.ArtifactProposals[j].TenantRef {
			return snap.ArtifactProposals[i].TenantRef < snap.ArtifactProposals[j].TenantRef
		}
		return snap.ArtifactProposals[i].DraftID < snap.ArtifactProposals[j].DraftID
	})
	sort.Slice(snap.EvidenceCandidates, func(i, j int) bool {
		if snap.EvidenceCandidates[i].TenantRef != snap.EvidenceCandidates[j].TenantRef {
			return snap.EvidenceCandidates[i].TenantRef < snap.EvidenceCandidates[j].TenantRef
		}
		return snap.EvidenceCandidates[i].DraftID < snap.EvidenceCandidates[j].DraftID
	})
	return snap
}

func (s *InMemoryInspectionHandoffStore) SaveCaseLinkDraft(ctx context.Context, draft CaseEventLinkDraft) error {
	if s == nil {
		return ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return context.Canceled
		}
		return ctx.Err()
	}
	if err := validateCaseEventLinkDraft(draft); err != nil {
		return err
	}
	key := handoffDraftKey{tenantRef: draft.TenantRef, draftID: draft.DraftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caseLinks == nil {
		s.caseLinks = make(map[handoffDraftKey]CaseEventLinkDraft)
	}
	if _, exists := s.caseLinks[key]; exists {
		return ErrHandoffExists
	}
	s.caseLinks[key] = draft
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.caseLinks, key)
			return fmt.Errorf("%w: %v", ErrInvalidHandoffStore, err)
		}
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) GetCaseLinkDraft(ctx context.Context, tenantRef, draftID string) (CaseEventLinkDraft, error) {
	if s == nil {
		return CaseEventLinkDraft{}, ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return CaseEventLinkDraft{}, context.Canceled
		}
		return CaseEventLinkDraft{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(draftID) {
		return CaseEventLinkDraft{}, ErrHandoffNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.caseLinks[handoffDraftKey{tenantRef: tenantRef, draftID: draftID}]
	if !ok {
		return CaseEventLinkDraft{}, ErrHandoffNotFound
	}
	return d, nil
}

func (s *InMemoryInspectionHandoffStore) SaveArtifactProposalDraft(ctx context.Context, draft ArtifactProposalDraft) error {
	if s == nil {
		return ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return context.Canceled
		}
		return ctx.Err()
	}
	if err := validateArtifactProposalDraft(draft); err != nil {
		return err
	}
	key := handoffDraftKey{tenantRef: draft.TenantRef, draftID: draft.DraftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.artifactProposals == nil {
		s.artifactProposals = make(map[handoffDraftKey]ArtifactProposalDraft)
	}
	if _, exists := s.artifactProposals[key]; exists {
		return ErrHandoffExists
	}
	s.artifactProposals[key] = draft
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.artifactProposals, key)
			return fmt.Errorf("%w: %v", ErrInvalidHandoffStore, err)
		}
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) GetArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) (ArtifactProposalDraft, error) {
	if s == nil {
		return ArtifactProposalDraft{}, ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return ArtifactProposalDraft{}, context.Canceled
		}
		return ArtifactProposalDraft{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(draftID) {
		return ArtifactProposalDraft{}, ErrHandoffNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.artifactProposals[handoffDraftKey{tenantRef: tenantRef, draftID: draftID}]
	if !ok {
		return ArtifactProposalDraft{}, ErrHandoffNotFound
	}
	return d, nil
}

func (s *InMemoryInspectionHandoffStore) SaveEvidenceCandidateDraft(ctx context.Context, draft EvidenceCandidateDraft) error {
	if s == nil {
		return ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return context.Canceled
		}
		return ctx.Err()
	}
	if err := validateEvidenceCandidateDraft(draft); err != nil {
		return err
	}
	key := handoffDraftKey{tenantRef: draft.TenantRef, draftID: draft.DraftID}
	cp := draft
	cp.ProvenanceChecklist = append([]string(nil), draft.ProvenanceChecklist...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.evidenceCandidates == nil {
		s.evidenceCandidates = make(map[handoffDraftKey]EvidenceCandidateDraft)
	}
	if _, exists := s.evidenceCandidates[key]; exists {
		return ErrHandoffExists
	}
	s.evidenceCandidates[key] = cp
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			delete(s.evidenceCandidates, key)
			return fmt.Errorf("%w: %v", ErrInvalidHandoffStore, err)
		}
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) GetEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) (EvidenceCandidateDraft, error) {
	if s == nil {
		return EvidenceCandidateDraft{}, ErrInvalidHandoffStore
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return EvidenceCandidateDraft{}, context.Canceled
		}
		return EvidenceCandidateDraft{}, ctx.Err()
	}
	if !validOpaqueReference(tenantRef) || isWildcardScope(tenantRef) || !validOpaqueReference(draftID) {
		return EvidenceCandidateDraft{}, ErrHandoffNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.evidenceCandidates[handoffDraftKey{tenantRef: tenantRef, draftID: draftID}]
	if !ok {
		return EvidenceCandidateDraft{}, ErrHandoffNotFound
	}
	cp := d
	cp.ProvenanceChecklist = append([]string(nil), d.ProvenanceChecklist...)
	return cp, nil
}

func (s *InMemoryInspectionHandoffStore) DeleteCaseLinkDraft(ctx context.Context, tenantRef, draftID string) error {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return ErrInvalidHandoffStore
	}
	key := handoffDraftKey{tenantRef: tenantRef, draftID: draftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.caseLinks[key]
	if !ok {
		return nil
	}
	delete(s.caseLinks, key)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			s.caseLinks[key] = prev
			return err
		}
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) DeleteArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) error {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return ErrInvalidHandoffStore
	}
	key := handoffDraftKey{tenantRef: tenantRef, draftID: draftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.artifactProposals[key]
	if !ok {
		return nil
	}
	delete(s.artifactProposals, key)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			s.artifactProposals[key] = prev
			return err
		}
	}
	return nil
}

func (s *InMemoryInspectionHandoffStore) DeleteEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) error {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return ErrInvalidHandoffStore
	}
	key := handoffDraftKey{tenantRef: tenantRef, draftID: draftID}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.evidenceCandidates[key]
	if !ok {
		return nil
	}
	delete(s.evidenceCandidates, key)
	if s.onCommit != nil {
		if err := s.onCommit(s.snapshotLocked()); err != nil {
			s.evidenceCandidates[key] = prev
			return err
		}
	}
	return nil
}

// FileInspectionHandoffStore persists Event Inspection handoff drafts durably with Option-A
// cross-instance locking (reload-before-read, reload-before-write, atomic 0600 temp-file + fsync).
type FileInspectionHandoffStore struct {
	*InMemoryInspectionHandoffStore
	fileMu   sync.Mutex
	path     string
	maxBytes int
}

// NewFileInspectionHandoffStore opens or initializes a file-backed InspectionHandoffStore.
func NewFileInspectionHandoffStore(path string) (*FileInspectionHandoffStore, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%w: absolute snapshot path required", ErrInvalidHandoffStore)
	}
	mem := NewInMemoryInspectionHandoffStore()
	store := &FileInspectionHandoffStore{InMemoryInspectionHandoffStore: mem, path: clean}
	mem.onCommit = store.writeSnapshotAtomic
	unlock, err := acquireInspectionHandoffLock(context.Background(), clean)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidHandoffStore, err)
	}
	defer unlock()
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileInspectionHandoffStore) snapshotLimit() int {
	if s != nil && s.maxBytes > 0 {
		return s.maxBytes
	}
	return maxHandoffSnapshotBytes
}

func (s *FileInspectionHandoffStore) reloadLocked() error {
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.InMemoryInspectionHandoffStore.mu.Lock()
			s.caseLinks = make(map[handoffDraftKey]CaseEventLinkDraft)
			s.artifactProposals = make(map[handoffDraftKey]ArtifactProposalDraft)
			s.evidenceCandidates = make(map[handoffDraftKey]EvidenceCandidateDraft)
			s.InMemoryInspectionHandoffStore.mu.Unlock()
			return nil
		}
		return fmt.Errorf("%w: stat snapshot: %v", ErrInvalidHandoffStore, err)
	}
	if !info.Mode().IsRegular() || info.Size() > int64(s.snapshotLimit()) {
		return fmt.Errorf("%w: snapshot must be a bounded regular file", ErrInvalidHandoffStore)
	}
	f, err := os.Open(s.path) // #nosec G304 -- validated absolute regular file path.
	if err != nil {
		return fmt.Errorf("%w: open snapshot: %v", ErrInvalidHandoffStore, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(s.snapshotLimit())+1))
	if err != nil || len(raw) == 0 || len(raw) > s.snapshotLimit() {
		return fmt.Errorf("%w: invalid snapshot size", ErrInvalidHandoffStore)
	}
	var snap inspectionHandoffSnapshot
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode snapshot: %v", ErrInvalidHandoffStore, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrInvalidHandoffStore)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrInvalidHandoffStore, snap.SchemaVersion)
	}
	cl := make(map[handoffDraftKey]CaseEventLinkDraft, len(snap.CaseLinks))
	for _, d := range snap.CaseLinks {
		if err := validateCaseEventLinkDraft(d); err != nil {
			return fmt.Errorf("%w: invalid case link draft: %v", ErrInvalidHandoffStore, err)
		}
		k := handoffDraftKey{tenantRef: d.TenantRef, draftID: d.DraftID}
		if _, dup := cl[k]; dup {
			return fmt.Errorf("%w: duplicate case link draft %s", ErrInvalidHandoffStore, d.DraftID)
		}
		cl[k] = d
	}
	ap := make(map[handoffDraftKey]ArtifactProposalDraft, len(snap.ArtifactProposals))
	for _, d := range snap.ArtifactProposals {
		if err := validateArtifactProposalDraft(d); err != nil {
			return fmt.Errorf("%w: invalid artifact proposal draft: %v", ErrInvalidHandoffStore, err)
		}
		k := handoffDraftKey{tenantRef: d.TenantRef, draftID: d.DraftID}
		if _, dup := ap[k]; dup {
			return fmt.Errorf("%w: duplicate artifact proposal draft %s", ErrInvalidHandoffStore, d.DraftID)
		}
		ap[k] = d
	}
	ec := make(map[handoffDraftKey]EvidenceCandidateDraft, len(snap.EvidenceCandidates))
	for _, d := range snap.EvidenceCandidates {
		if err := validateEvidenceCandidateDraft(d); err != nil {
			return fmt.Errorf("%w: invalid evidence candidate draft: %v", ErrInvalidHandoffStore, err)
		}
		k := handoffDraftKey{tenantRef: d.TenantRef, draftID: d.DraftID}
		if _, dup := ec[k]; dup {
			return fmt.Errorf("%w: duplicate evidence candidate draft %s", ErrInvalidHandoffStore, d.DraftID)
		}
		ec[k] = d
	}
	s.InMemoryInspectionHandoffStore.mu.Lock()
	s.caseLinks = cl
	s.artifactProposals = ap
	s.evidenceCandidates = ec
	s.InMemoryInspectionHandoffStore.mu.Unlock()
	return nil
}

func (s *FileInspectionHandoffStore) writeSnapshotAtomic(snap inspectionHandoffSnapshot) error {
	if info, err := os.Lstat(s.path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: target is not a regular file", ErrInvalidHandoffStore)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > s.snapshotLimit() {
		return fmt.Errorf("%w: snapshot exceeds limit", ErrInvalidHandoffStore)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-insp-handoff-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if df, err := os.Open(filepath.Clean(dir)); err == nil { // #nosec G304 -- parent directory of validated absolute local store path.
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

func (s *FileInspectionHandoffStore) withLock(ctx context.Context, fn func() error) error {
	if s == nil {
		return ErrInvalidHandoffStore
	}
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.fileMu.Lock()
	defer s.fileMu.Unlock()
	unlock, err := acquireInspectionHandoffLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileInspectionHandoffStore) SaveCaseLinkDraft(ctx context.Context, draft CaseEventLinkDraft) error {
	return s.withLock(ctx, func() error { return s.InMemoryInspectionHandoffStore.SaveCaseLinkDraft(ctx, draft) })
}

func (s *FileInspectionHandoffStore) GetCaseLinkDraft(ctx context.Context, tenantRef, draftID string) (CaseEventLinkDraft, error) {
	var out CaseEventLinkDraft
	err := s.withLock(ctx, func() error {
		var e error
		out, e = s.InMemoryInspectionHandoffStore.GetCaseLinkDraft(ctx, tenantRef, draftID)
		return e
	})
	return out, err
}

func (s *FileInspectionHandoffStore) SaveArtifactProposalDraft(ctx context.Context, draft ArtifactProposalDraft) error {
	return s.withLock(ctx, func() error { return s.InMemoryInspectionHandoffStore.SaveArtifactProposalDraft(ctx, draft) })
}

func (s *FileInspectionHandoffStore) GetArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) (ArtifactProposalDraft, error) {
	var out ArtifactProposalDraft
	err := s.withLock(ctx, func() error {
		var e error
		out, e = s.InMemoryInspectionHandoffStore.GetArtifactProposalDraft(ctx, tenantRef, draftID)
		return e
	})
	return out, err
}

func (s *FileInspectionHandoffStore) SaveEvidenceCandidateDraft(ctx context.Context, draft EvidenceCandidateDraft) error {
	return s.withLock(ctx, func() error { return s.InMemoryInspectionHandoffStore.SaveEvidenceCandidateDraft(ctx, draft) })
}

func (s *FileInspectionHandoffStore) GetEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) (EvidenceCandidateDraft, error) {
	var out EvidenceCandidateDraft
	err := s.withLock(ctx, func() error {
		var e error
		out, e = s.InMemoryInspectionHandoffStore.GetEvidenceCandidateDraft(ctx, tenantRef, draftID)
		return e
	})
	return out, err
}

func (s *FileInspectionHandoffStore) DeleteCaseLinkDraft(ctx context.Context, tenantRef, draftID string) error {
	return s.withLock(ctx, func() error { return s.InMemoryInspectionHandoffStore.DeleteCaseLinkDraft(ctx, tenantRef, draftID) })
}

func (s *FileInspectionHandoffStore) DeleteArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) error {
	return s.withLock(ctx, func() error {
		return s.InMemoryInspectionHandoffStore.DeleteArtifactProposalDraft(ctx, tenantRef, draftID)
	})
}

func (s *FileInspectionHandoffStore) DeleteEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) error {
	return s.withLock(ctx, func() error {
		return s.InMemoryInspectionHandoffStore.DeleteEvidenceCandidateDraft(ctx, tenantRef, draftID)
	})
}

func acquireInspectionHandoffLock(ctx context.Context, snapshotPath string) (func(), error) {
	lockPath := snapshotPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(handoffLockTimeout)
	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- sibling lock for validated absolute snapshot path.
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > handoffLockStaleAge {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, ErrHandoffLockTimeout
		}
		time.Sleep(5 * time.Millisecond)
	}
}
