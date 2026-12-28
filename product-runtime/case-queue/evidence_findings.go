package casequeue

import (
	"context"
	"fmt"
	"strings"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
)

// -------------------------------------------------------------------------
// CAP-INV-105: ArtifactService (OPEN-014 Attachment != Artifact != Evidence)
// -------------------------------------------------------------------------

type ArtifactService struct {
	store           *InvestigateCaseStore
	policy          Class2PolicyPort
	handoffVerifier CaseHandoffVerifierPort
	objAuth         ObjectAuthorizerPort
	now             func() time.Time
}

func NewArtifactService(store *InvestigateCaseStore, policy Class2PolicyPort) (*ArtifactService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &ArtifactService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// WithHandoffVerifier attaches the mandatory canonical verifier required by AcceptArtifactProposal (INV-C03).
func (s *ArtifactService) WithHandoffVerifier(v CaseHandoffVerifierPort) *ArtifactService {
	if s != nil {
		s.handoffVerifier = v
	}
	return s
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *ArtifactService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *ArtifactService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

type RegisterArtifactRequest struct {
	CaseID            string
	ArtifactType      string
	Origin            string
	AcquisitionMethod string
	SourceRef         string
	DigestRef         string
	Restricted        bool
}

func (s *ArtifactService) RegisterArtifact(ctx context.Context, caller CallerContext, req RegisterArtifactRequest) (ArtifactRecord, error) {
	if !validStrictID(req.CaseID) || !validStrictID(req.ArtifactType) ||
		!validOptionalText(req.Origin, 500) || !validOptionalText(req.AcquisitionMethod, 500) ||
		!validOptionalText(req.DigestRef, 200) || (req.SourceRef != "" && !validStrictID(req.SourceRef)) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.register", req.CaseID); err != nil {
		return ArtifactRecord{}, err
	}
	state := ArtifactAvailable
	if strings.TrimSpace(req.Origin) == "" || strings.TrimSpace(req.AcquisitionMethod) == "" {
		state = ArtifactMetadataPending
	} else if req.Restricted {
		state = ArtifactRestricted
	}
	return s.createArtifact(ctx, caller, ArtifactRecord{
		CaseID:            req.CaseID,
		ArtifactType:      req.ArtifactType,
		Origin:            strings.TrimSpace(req.Origin),
		AcquisitionMethod: strings.TrimSpace(req.AcquisitionMethod),
		SourceRef:         req.SourceRef,
		DigestRef:         strings.TrimSpace(req.DigestRef),
		Version:           1,
		State:             state,
		IsEvidence:        false,
		IsAttachment:      false,
	}, "artifact.register", "")
}

// AcceptArtifactProposal materializes an Artifact from a canonically verified CAP-INV-004
// ArtifactProposalDraft without mutating the source Event, with durable replay protection (INV-C03).
func (s *ArtifactService) AcceptArtifactProposal(ctx context.Context, caller CallerContext, draft *inspection.ArtifactProposalDraft, artifactType, acquisitionMethod string) (ArtifactRecord, error) {
	if draft == nil || !validStrictID(draft.DraftID) || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(draft.CaseRef) || !validStrictID(draft.EventRef) || !validStrictID(draft.SourceRef) ||
		draft.ArtifactAutoCreated || draft.EventMutated || !draft.Open014ReferenceOnly ||
		!validStrictID(artifactType) || !validFreeText(acquisitionMethod, 500) || !validOptionalText(draft.Rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.accept-proposal", draft.CaseRef); err != nil {
		return ArtifactRecord{}, err
	}
	if isNilInterface(s.handoffVerifier) {
		return ArtifactRecord{}, ErrUnauthorized
	}
	verified, vErr := s.handoffVerifier.VerifyArtifactProposal(ctx, caller, draft)
	if vErr != nil || verified == nil {
		if vErr != nil {
			return ArtifactRecord{}, vErr
		}
		return ArtifactRecord{}, ErrUnauthorized
	}
	draft = verified
	hk := consumedHandoffKey{tenant: caller.TenantRef, kind: "artifact-proposal", handoffID: draft.DraftID}
	return s.createArtifactWithHandoff(ctx, caller, ArtifactRecord{
		CaseID:            draft.CaseRef,
		ArtifactType:      artifactType,
		Origin:            "event:" + draft.SourceRef + "@" + draft.EventRef,
		AcquisitionMethod: strings.TrimSpace(acquisitionMethod),
		SourceRef:         draft.EventRef,
		Version:           1,
		State:             ArtifactAvailable,
		IsEvidence:        false,
		IsAttachment:      false,
	}, "artifact.accept-proposal", draft.Rationale, hk, draft.PayloadDigest)
}

// PromoteAttachmentToArtifact performs an explicit OPEN-014 Attachment -> Artifact promotion preserving Note/Comment provenance.
func (s *ArtifactService) PromoteAttachmentToArtifact(ctx context.Context, caller CallerContext, caseID, attachmentID, originNoteRef, artifactType, acquisitionMethod, rationale string) (ArtifactRecord, error) {
	if !validStrictID(caseID) || !validStrictID(attachmentID) || !validStrictID(originNoteRef) ||
		!validStrictID(artifactType) || !validFreeText(acquisitionMethod, 500) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.promote-attachment", caseID); err != nil {
		return ArtifactRecord{}, err
	}
	return s.createArtifact(ctx, caller, ArtifactRecord{
		CaseID:             caseID,
		ArtifactType:       artifactType,
		Origin:             "attachment:" + attachmentID,
		AcquisitionMethod:  strings.TrimSpace(acquisitionMethod),
		PromotedAttachment: attachmentID,
		OriginNoteRef:      originNoteRef,
		Version:            1,
		State:              ArtifactAvailable,
		IsEvidence:         false,
		IsAttachment:       false,
	}, "artifact.promote-attachment", rationale)
}

// CreateDerivative atomically produces a derived Artifact preserving parent lineage without mutating the parent Artifact (P1-7 TOCTOU-free).
func (s *ArtifactService) CreateDerivative(ctx context.Context, caller CallerContext, parentID, artifactType, transformation, producer, rationale string) (ArtifactRecord, error) {
	if !validStrictID(parentID) || !validStrictID(artifactType) ||
		!validFreeText(transformation, 500) || !validStrictID(producer) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.create-derivative", parentID); err != nil {
		return ArtifactRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("art")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ArtifactRecord{}, err
	}
	defer unlock()
	parent, ok := s.store.artifacts[scopedKey{caller.TenantRef, parentID}]
	if !ok || parent.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
	}
	if !s.store.isArtifactLineageAuthorizedLocked(ctx, s.objAuth, caller, parent.CaseID, parent) {
		return ArtifactRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, parent.CaseID); err != nil {
		return ArtifactRecord{}, err
	}
	if parent.State == ArtifactRetired || parent.State == ArtifactUnavailable || parent.State == ArtifactSuperseded || parent.State == ArtifactMetadataPending {
		return ArtifactRecord{}, ErrForbiddenInvariant
	}
	rec := ArtifactRecord{
		ArtifactID:        id,
		CaseID:            parent.CaseID,
		TenantRef:         caller.TenantRef,
		EnvironmentRef:    caller.EnvironmentRef,
		ArtifactType:      artifactType,
		Origin:            parent.Origin,
		AcquisitionMethod: parent.AcquisitionMethod,
		SourceRef:         parent.SourceRef,
		ParentArtifactID:  parent.ArtifactID,
		Transformation:    strings.TrimSpace(transformation),
		Producer:          producer,
		Version:           parent.Version + 1,
		State:             ArtifactDerivative,
		IsEvidence:        false,
		IsAttachment:      false,
		OwnerRef:          caller.ActorRef,
		Revision:          1,
		CreatedAt:         now,
		UpdatedAt:         now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "artifact.create-derivative", Capability: "CAP-INV-105", TargetKind: "artifact", TargetID: id,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.artifacts[k] = cloneArtifactRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.artifacts, k)
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(rec), nil
}

// MarkCandidateEvidence marks an Artifact as candidate-evidence; missing origin/acquisition blocks promotion.
func (s *ArtifactService) MarkCandidateEvidence(ctx context.Context, caller CallerContext, artifactID, rationale string) (ArtifactRecord, error) {
	if !validStrictID(artifactID) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.mark-candidate-evidence", artifactID); err != nil {
		return ArtifactRecord{}, err
	}
	k := scopedKey{caller.TenantRef, artifactID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ArtifactRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.artifacts[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
	}
	if !s.store.isArtifactLineageAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return ArtifactRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return ArtifactRecord{}, err
	}
	if strings.TrimSpace(orig.Origin) == "" || strings.TrimSpace(orig.AcquisitionMethod) == "" ||
		orig.State == ArtifactMetadataPending || orig.State == ArtifactRetired || orig.State == ArtifactUnavailable || orig.State == ArtifactSuperseded {
		return ArtifactRecord{}, fmt.Errorf("%w: artifact missing origin/acquisition or retired cannot become candidate evidence", ErrForbiddenInvariant)
	}
	now := s.now()
	updated := cloneArtifactRecord(orig)
	updated.State = ArtifactCandidateEvidence
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "artifact.mark-candidate-evidence", Capability: "CAP-INV-105",
		TargetKind: "artifact", TargetID: artifactID, Rationale: strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	s.store.artifacts[k] = cloneArtifactRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.artifacts[k] = orig
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(updated), nil
}

// RetireArtifact atomically retires an Artifact, invalidates all dependent artifact-backed Evidence
// records to EvidenceUnavailable / QualInsufficient, and propagates mandatory re-review to all
// dependent Findings (supporting AND contradicting) in one durable commit (INV-C04 / R-09).
func (s *ArtifactService) RetireArtifact(ctx context.Context, caller CallerContext, artifactID, rationale string) (ArtifactRecord, error) {
	if !validStrictID(artifactID) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.retire", artifactID); err != nil {
		return ArtifactRecord{}, err
	}
	k := scopedKey{caller.TenantRef, artifactID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ArtifactRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.artifacts[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
	}
	if !s.store.isArtifactLineageAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return ArtifactRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return ArtifactRecord{}, err
	}
	if orig.State == ArtifactRetired {
		return ArtifactRecord{}, ErrConflict
	}
	now := s.now()
	updated := cloneArtifactRecord(orig)
	updated.State = ArtifactRetired
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "artifact.retire", Capability: "CAP-INV-105",
		TargetKind: "artifact", TargetID: artifactID, Rationale: strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	// INV-C04 / R-09: Cascade artifact retirement to all dependent Evidence and dependent Findings atomically!
	rollbackEvidence := make(map[scopedKey]EvidenceRecord)
	rollbackFindings := make(map[scopedKey]FindingRecord)
	origNotifLen := len(s.store.notifications)
	for ek, ev := range s.store.evidence {
		if ek.tenant != caller.TenantRef || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != orig.CaseID {
			continue
		}
		if ev.SourceKind != "artifact" || ev.SourceID != artifactID ||
			ev.State == EvidenceWithdrawn || ev.State == EvidenceSuperseded {
			continue
		}
		rollbackEvidence[ek] = cloneEvidenceRecord(ev)
		evUpd := cloneEvidenceRecord(ev)
		evUpd.State = EvidenceUnavailable
		evUpd.QualificationState = QualInsufficient
		evUpd.Revision++
		evUpd.UpdatedAt = now
		evUpd.AuditTrail = append(evUpd.AuditTrail, AuditEntry{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "evidence.backing-artifact-retired:" + artifactID, Capability: "CAP-INV-107",
			TargetKind: "evidence", TargetID: ev.EvidenceID, Rationale: strings.TrimSpace(rationale),
			CorrelationID: caller.CorrelationID,
		})
		s.store.evidence[ek] = evUpd
		_, fRollbacks := invalidateFindingsForEvidenceLocked(s.store, caller, ev.EvidenceID, "backing-artifact-retired:"+artifactID, now)
		for fk, fv := range fRollbacks {
			if _, alreadySaved := rollbackFindings[fk]; !alreadySaved {
				rollbackFindings[fk] = fv
			}
		}
	}
	s.store.artifacts[k] = cloneArtifactRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.artifacts[k] = orig
		for ek, evOrig := range rollbackEvidence {
			s.store.evidence[ek] = evOrig
		}
		for fk, fOrig := range rollbackFindings {
			s.store.findings[fk] = fOrig
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(updated), nil
}

func (s *ArtifactService) createArtifact(ctx context.Context, caller CallerContext, rec ArtifactRecord, action, rationale string) (ArtifactRecord, error) {
	return s.createArtifactWithHandoff(ctx, caller, rec, action, rationale, consumedHandoffKey{}, "")
}

func (s *ArtifactService) createArtifactWithHandoff(ctx context.Context, caller CallerContext, rec ArtifactRecord, action, rationale string, hk consumedHandoffKey, digest string) (ArtifactRecord, error) {
	now := s.now()
	id := newOpaqueID("art")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ArtifactRecord{}, err
	}
	defer unlock()
	if hk.handoffID != "" {
		if _, replayed := s.store.consumedHandoffs[hk]; replayed {
			return ArtifactRecord{}, ErrConflict
		}
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", rec.CaseID) ||
		!isArtifactSourceAuthorized(ctx, s.objAuth, caller, rec) {
		return ArtifactRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, rec.CaseID); err != nil {
		return ArtifactRecord{}, err
	}
	rec.ArtifactID = id
	rec.TenantRef = caller.TenantRef
	rec.EnvironmentRef = caller.EnvironmentRef
	rec.OwnerRef = caller.ActorRef
	rec.Revision = 1
	rec.CreatedAt = now
	rec.UpdatedAt = now
	rec.AuditTrail = []AuditEntry{{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: action, Capability: "CAP-INV-105", TargetKind: "artifact", TargetID: id,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	}}
	k := scopedKey{caller.TenantRef, id}
	s.store.artifacts[k] = cloneArtifactRecord(rec)
	if hk.handoffID != "" {
		s.store.consumedHandoffs[hk] = ConsumedHandoffRecord{
			HandoffKind:    hk.kind,
			HandoffID:      hk.handoffID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			TargetCaseID:   rec.CaseID,
			ResultObjectID: id,
			PayloadDigest:  digest,
			ConsumedBy:     caller.ActorRef,
			ConsumedAt:     now,
		}
	}
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.artifacts, k)
		if hk.handoffID != "" {
			delete(s.store.consumedHandoffs, hk)
		}
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(rec), nil
}

// -------------------------------------------------------------------------
// CAP-INV-107 & CAP-INV-108: EvidenceService (4-Dim Qualification & Contests)
// -------------------------------------------------------------------------

// ResolvedEvidenceSource describes the live owner-verified status of a non-artifact Evidence source (CAP-INV-107).
type ResolvedEvidenceSource struct {
	Exists         bool
	Allowed        bool
	Available      bool
	TenantRef      string
	EnvironmentRef string
	CaseID         string
}

// EvidenceSourceResolverPort resolves and authorizes non-artifact Evidence sources ("telemetry-event", "result", "document")
// outside the store mutex so nonexistent, unauthorized, or unavailable sources cannot be qualified or confirm Findings.
type EvidenceSourceResolverPort interface {
	ResolveEvidenceSource(ctx context.Context, caller CallerContext, caseID, sourceKind, sourceID, origin string) (ResolvedEvidenceSource, error)
}

func verifyNonArtifactSource(ctx context.Context, resolver EvidenceSourceResolverPort, caller CallerContext, caseID, sourceKind, sourceID, origin string) (bool, error) {
	if resolver == nil {
		return false, ErrUnauthorized
	}
	res, err := resolver.ResolveEvidenceSource(ctx, caller, caseID, sourceKind, sourceID, origin)
	if err != nil || !res.Exists || !res.Allowed || res.TenantRef != caller.TenantRef ||
		(res.EnvironmentRef != "" && res.EnvironmentRef != caller.EnvironmentRef) ||
		(res.CaseID != "" && res.CaseID != caseID) {
		return false, ErrUnauthorized
	}
	return res.Available, nil
}

type EvidenceService struct {
	store           *InvestigateCaseStore
	policy          Class2PolicyPort
	sourceResolver  EvidenceSourceResolverPort
	handoffVerifier CaseHandoffVerifierPort
	objAuth         ObjectAuthorizerPort
	now             func() time.Time
}

func NewEvidenceService(store *InvestigateCaseStore, policy Class2PolicyPort) (*EvidenceService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &EvidenceService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// WithSourceResolver attaches the authoritative non-artifact source resolver required by CAP-INV-107.
func (s *EvidenceService) WithSourceResolver(resolver EvidenceSourceResolverPort) *EvidenceService {
	if s != nil {
		s.sourceResolver = resolver
	}
	return s
}

// WithHandoffVerifier attaches the mandatory canonical verifier required by AcceptEvidenceCandidate (INV-C03).
func (s *EvidenceService) WithHandoffVerifier(v CaseHandoffVerifierPort) *EvidenceService {
	if s != nil {
		s.handoffVerifier = v
	}
	return s
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *EvidenceService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *EvidenceService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

type CreateEvidenceRequest struct {
	CaseID            string
	SourceKind        string // "artifact", "telemetry-event", "result", "document"
	SourceID          string
	Origin            string
	AcquisitionMethod string
	QualificationNote string
	ContentDigest     string
	Transformations   []string
}

func (s *EvidenceService) CreateEvidence(ctx context.Context, caller CallerContext, req CreateEvidenceRequest) (EvidenceRecord, error) {
	return s.createEvidenceWithHandoff(ctx, caller, req, consumedHandoffKey{}, "")
}

func (s *EvidenceService) createEvidenceWithHandoff(ctx context.Context, caller CallerContext, req CreateEvidenceRequest, hk consumedHandoffKey, digest string) (EvidenceRecord, error) {
	if !validStrictID(req.CaseID) || !validStrictID(req.SourceID) ||
		!validFreeText(req.Origin, 500) || !validFreeText(req.AcquisitionMethod, 500) ||
		!validFreeText(req.QualificationNote, 1000) || !validEvidenceSourceKind(req.SourceKind) ||
		!validOptionalText(req.ContentDigest, 200) {
		return EvidenceRecord{}, ErrInvalidInput
	}
	cleanTransforms, tErr := sanitizeTransformations(req.Transformations)
	if tErr != nil {
		return EvidenceRecord{}, ErrInvalidInput
	}
	if req.SourceKind == "artifact" && !hasPermission(caller.Permissions, PermArtifactRead) {
		return EvidenceRecord{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-107", "evidence.create", req.CaseID); err != nil {
		return EvidenceRecord{}, err
	}
	if req.SourceKind != "artifact" {
		cSnap, ok := s.store.GetCase(caller.TenantRef, req.CaseID)
		if !ok || cSnap.EnvironmentRef != caller.EnvironmentRef {
			return EvidenceRecord{}, ErrNotFound
		}
		if cSnap.State == CaseClosed {
			return EvidenceRecord{}, fmt.Errorf("%w: closed Case cannot be mutated without reopening", ErrForbiddenInvariant)
		}
		// Resolve and authorize non-artifact source outside the store lock (CAP-INV-107).
		// An authorized but currently unavailable source may only remain in draft/candidate state.
		if _, err := verifyNonArtifactSource(ctx, s.sourceResolver, caller, req.CaseID, req.SourceKind, req.SourceID, strings.TrimSpace(req.Origin)); err != nil {
			return EvidenceRecord{}, err
		}
	}
	now := s.now()
	id := newOpaqueID("evd")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EvidenceRecord{}, err
	}
	defer unlock()
	if hk.handoffID != "" {
		if _, replayed := s.store.consumedHandoffs[hk]; replayed {
			return EvidenceRecord{}, ErrConflict
		}
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) {
		return EvidenceRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID); err != nil {
		return EvidenceRecord{}, err
	}
	contentDigest := strings.TrimSpace(req.ContentDigest)
	if req.SourceKind == "artifact" {
		art, ok := s.store.artifacts[scopedKey{caller.TenantRef, req.SourceID}]
		if !ok || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != req.CaseID {
			return EvidenceRecord{}, ErrNotFound
		}
		if !s.store.isArtifactLineageAuthorizedLocked(ctx, s.objAuth, caller, req.CaseID, art) {
			return EvidenceRecord{}, ErrNotFound
		}
		if strings.TrimSpace(art.Origin) == "" || strings.TrimSpace(art.AcquisitionMethod) == "" ||
			art.State == ArtifactMetadataPending || art.State == ArtifactRetired || art.State == ArtifactUnavailable || art.State == ArtifactSuperseded {
			return EvidenceRecord{}, ErrForbiddenInvariant
		}
		if contentDigest == "" {
			contentDigest = art.DigestRef
		}
	} else if !s.store.isEvidenceSourceAuthorizedLocked(ctx, s.objAuth, caller, req.CaseID, req.SourceKind, req.SourceID, strings.TrimSpace(req.Origin)) {
		return EvidenceRecord{}, ErrNotFound
	}
	rec := EvidenceRecord{
		EvidenceID:        id,
		CaseID:            req.CaseID,
		TenantRef:         caller.TenantRef,
		EnvironmentRef:    caller.EnvironmentRef,
		SourceKind:        req.SourceKind,
		SourceID:          req.SourceID,
		Origin:            strings.TrimSpace(req.Origin),
		AcquisitionMethod: strings.TrimSpace(req.AcquisitionMethod),
		QualificationNote: strings.TrimSpace(req.QualificationNote),
		ContentDigest:     contentDigest,
		Transformations:   cleanTransforms,
		CustodyChain: []CustodyEvent{{
			EventID:       newOpaqueID("cst"),
			Timestamp:     now,
			ActorRef:      caller.ActorRef,
			Action:        "created",
			SourceKind:    req.SourceKind,
			SourceID:      req.SourceID,
			ContentDigest: contentDigest,
			Rationale:     strings.TrimSpace(req.QualificationNote),
		}},
		State:              EvidenceDraft,
		QualificationState: QualUnreviewed,
		Version:            1,
		AuthorRef:          caller.ActorRef,
		Revision:           1,
		CreatedAt:          now,
		UpdatedAt:          now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "evidence.create", Capability: "CAP-INV-107", TargetKind: "evidence", TargetID: id,
			Rationale: strings.TrimSpace(req.QualificationNote), CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.evidence[k] = cloneEvidenceRecord(rec)
	if hk.handoffID != "" {
		s.store.consumedHandoffs[hk] = ConsumedHandoffRecord{
			HandoffKind:    hk.kind,
			HandoffID:      hk.handoffID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			TargetCaseID:   req.CaseID,
			ResultObjectID: id,
			PayloadDigest:  digest,
			ConsumedBy:     caller.ActorRef,
			ConsumedAt:     now,
		}
	}
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.evidence, k)
		if hk.handoffID != "" {
			delete(s.store.consumedHandoffs, hk)
		}
		return EvidenceRecord{}, err
	}
	return cloneEvidenceRecord(rec), nil
}

// AcceptEvidenceCandidate creates a draft unreviewed Evidence record from a canonically verified
// CAP-INV-004 EvidenceCandidateDraft with durable replay protection (INV-C03).
func (s *EvidenceService) AcceptEvidenceCandidate(ctx context.Context, caller CallerContext, draft *inspection.EvidenceCandidateDraft, acquisitionMethod string) (EvidenceRecord, error) {
	if draft == nil || !validStrictID(draft.DraftID) || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(draft.SourceRef) || !validStrictID(draft.EventRef) ||
		draft.Qualified || draft.AutoPromotedToEvidence || !draft.RequiresCAPINV107 || draft.EventMutated {
		return EvidenceRecord{}, ErrInvalidInput
	}
	if isNilInterface(s.handoffVerifier) {
		return EvidenceRecord{}, ErrUnauthorized
	}
	verified, vErr := s.handoffVerifier.VerifyEvidenceCandidate(ctx, caller, draft)
	if vErr != nil || verified == nil {
		if vErr != nil {
			return EvidenceRecord{}, vErr
		}
		return EvidenceRecord{}, ErrUnauthorized
	}
	draft = verified
	hk := consumedHandoffKey{tenant: caller.TenantRef, kind: "evidence-candidate", handoffID: draft.DraftID}
	return s.createEvidenceWithHandoff(ctx, caller, CreateEvidenceRequest{
		CaseID:            draft.CaseRef,
		SourceKind:        "telemetry-event",
		SourceID:          draft.EventRef,
		Origin:            "event:" + draft.SourceRef + "@" + draft.EventRef,
		AcquisitionMethod: acquisitionMethod,
		QualificationNote: draft.Rationale,
	}, hk, draft.PayloadDigest)
}

type CollectionRequestDraft struct {
	DraftID        string    `json:"draft_id"`
	CaseID         string    `json:"case_id"`
	EvidenceID     string    `json:"evidence_id"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	Rationale      string    `json:"rationale"`
	Executed       bool      `json:"executed"`
	PreparedBy     string    `json:"prepared_by"`
	PreparedAt     time.Time `json:"prepared_at"`
}

type QualifyEvidenceRequest struct {
	EvidenceID          string
	TargetQualification QualificationState
	Integrity           DimensionAssessment
	Relevance           DimensionAssessment
	Reliability         DimensionAssessment
	Confidence          DimensionAssessment
	CollectionRationale string
}

type QualifyEvidenceResult struct {
	Evidence        EvidenceRecord          `json:"evidence"`
	CollectionDraft *CollectionRequestDraft `json:"collection_draft,omitempty"`
	NotifiedCount   int                     `json:"notified_findings"`
}

// ReviewAndQualify executes CAP-INV-108 four-dimension Evidence qualification keeping integrity, relevance,
// reliability, and confidence strictly separate with independent rationales.
func (s *EvidenceService) ReviewAndQualify(ctx context.Context, caller CallerContext, req QualifyEvidenceRequest) (QualifyEvidenceResult, error) {
	if !validStrictID(req.EvidenceID) || !req.TargetQualification.IsValid() ||
		req.TargetQualification == QualUnreviewed || req.TargetQualification == QualSupersededAssessment ||
		!validDimension(req.Integrity) || !validDimension(req.Relevance) ||
		!validDimension(req.Reliability) || !validDimension(req.Confidence) ||
		(req.TargetQualification == QualNeedsCollection && !validFreeText(req.CollectionRationale, 500)) {
		return QualifyEvidenceResult{}, ErrInvalidInput
	}
	if req.TargetQualification == QualNeedsCollection && !hasPermission(caller.Permissions, PermCollectionRequestManage) {
		return QualifyEvidenceResult{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceVerify, "CAP-INV-108", "evidence.qualify", req.EvidenceID); err != nil {
		return QualifyEvidenceResult{}, err
	}
	snap, ok := s.store.GetEvidence(caller.TenantRef, req.EvidenceID)
	if !ok || snap.EnvironmentRef != caller.EnvironmentRef {
		return QualifyEvidenceResult{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", snap.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "evidence", snap.EvidenceID) {
		return QualifyEvidenceResult{}, ErrNotFound
	}
	qualifyingTarget := req.TargetQualification == QualQualified || req.TargetQualification == QualReviewComplete
	if qualifyingTarget {
		if snap.SourceKind == "artifact" {
			if !hasPermission(caller.Permissions, PermArtifactRead) {
				return QualifyEvidenceResult{}, ErrUnauthorized
			}
		} else {
			available, err := verifyNonArtifactSource(ctx, s.sourceResolver, caller, snap.CaseID, snap.SourceKind, snap.SourceID, snap.Origin)
			if err != nil {
				return QualifyEvidenceResult{}, err
			}
			if !available {
				return QualifyEvidenceResult{}, fmt.Errorf("%w: unavailable source is limited to candidate/draft status", ErrForbiddenInvariant)
			}
		}
	}
	k := scopedKey{caller.TenantRef, req.EvidenceID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return QualifyEvidenceResult{}, err
	}
	defer unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return QualifyEvidenceResult{}, ErrNotFound
	}
	if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return QualifyEvidenceResult{}, ErrNotFound
	}
	if orig.Revision != snap.Revision {
		return QualifyEvidenceResult{}, ErrConflict
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return QualifyEvidenceResult{}, err
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded || orig.State == EvidenceUnavailable {
		return QualifyEvidenceResult{}, ErrForbiddenInvariant
	}
	for _, c := range orig.Contests {
		if !c.Resolved {
			return QualifyEvidenceResult{}, fmt.Errorf("%w: open evidence contest %s must be resolved via ResolveContest before re-qualification", ErrForbiddenInvariant, c.ContestID)
		}
	}
	if qualifyingTarget && orig.SourceKind == "artifact" {
		art, ok := s.store.artifacts[scopedKey{caller.TenantRef, orig.SourceID}]
		if !ok || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != orig.CaseID ||
			art.State == ArtifactMetadataPending || art.State == ArtifactRetired || art.State == ArtifactUnavailable || art.State == ArtifactSuperseded {
			return QualifyEvidenceResult{}, fmt.Errorf("%w: backing artifact is unavailable for qualification", ErrForbiddenInvariant)
		}
	}
	now := s.now()
	updated := cloneEvidenceRecord(orig)
	for i := range updated.Assessments {
		if updated.Assessments[i].State != QualSupersededAssessment {
			updated.Assessments[i].State = QualSupersededAssessment
		}
	}
	var draft *CollectionRequestDraft
	draftID := ""
	if req.TargetQualification == QualNeedsCollection {
		draftID = newOpaqueID("collreq")
		draft = &CollectionRequestDraft{
			DraftID: draftID, CaseID: orig.CaseID, EvidenceID: orig.EvidenceID,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			Rationale: strings.TrimSpace(req.CollectionRationale), Executed: false,
			PreparedBy: caller.ActorRef, PreparedAt: now,
		}
	}
	updated.Assessments = append(updated.Assessments, EvidenceQualification{
		AssessmentID:      newOpaqueID("qual"),
		State:             req.TargetQualification,
		Integrity:         req.Integrity,
		Relevance:         req.Relevance,
		Reliability:       req.Reliability,
		Confidence:        req.Confidence,
		ReviewerRef:       caller.ActorRef,
		AssessedAt:        now,
		CollectionDraftID: draftID,
	})
	updated.QualificationState = req.TargetQualification
	switch req.TargetQualification {
	case QualQualified, QualReviewComplete:
		updated.State = EvidenceQualified
	case QualContested:
		updated.State = EvidenceContested
	default:
		// Downgrading previously qualified Evidence to insufficient/needs-collection/reviewing revokes EvidenceQualified (P1-3).
		updated.State = EvidenceDraft
	}
	updated.Revision++
	updated.UpdatedAt = now
	updated.CustodyChain = append(updated.CustodyChain, CustodyEvent{
		EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "qualified", SourceKind: updated.SourceKind, SourceID: updated.SourceID,
		ContentDigest: updated.ContentDigest, Rationale: string(req.TargetQualification),
	})
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.qualify:" + string(req.TargetQualification), Capability: "CAP-INV-108",
		TargetKind: "evidence", TargetID: req.EvidenceID, CorrelationID: caller.CorrelationID,
	})
	notified := 0
	var rollbackFindings map[scopedKey]FindingRecord
	origNotifLen := len(s.store.notifications)
	if req.TargetQualification == QualInsufficient || req.TargetQualification == QualContested ||
		req.TargetQualification == QualNeedsCollection || (orig.State == EvidenceQualified && updated.State != EvidenceQualified) {
		notified, rollbackFindings = s.notifyAffectedFindingsLocked(caller, req.EvidenceID, "qualification:"+string(req.TargetQualification), now)
	}
	s.store.evidence[k] = cloneEvidenceRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.evidence[k] = orig
		for fk, fv := range rollbackFindings {
			s.store.findings[fk] = fv
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return QualifyEvidenceResult{}, err
	}
	return QualifyEvidenceResult{
		Evidence:        cloneEvidenceRecord(updated),
		CollectionDraft: draft,
		NotifiedCount:   notified,
	}, nil
}

// ContestEvidence records a non-destructive contest and notifies all affected Findings.
func (s *EvidenceService) ContestEvidence(ctx context.Context, caller CallerContext, evidenceID, reason string) (EvidenceRecord, int, error) {
	if !validStrictID(evidenceID) || !validFreeText(reason, 500) {
		return EvidenceRecord{}, 0, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-108", "evidence.contest", evidenceID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	k := scopedKey{caller.TenantRef, evidenceID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EvidenceRecord{}, 0, err
	}
	defer unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded || orig.State == EvidenceUnavailable {
		return EvidenceRecord{}, 0, ErrForbiddenInvariant
	}
	now := s.now()
	updated := cloneEvidenceRecord(orig)
	updated.State = EvidenceContested
	updated.QualificationState = QualContested
	updated.Contests = append(updated.Contests, EvidenceContest{
		ContestID: newOpaqueID("cnt"), ContestedBy: caller.ActorRef,
		Reason: strings.TrimSpace(reason), ContestedAt: now,
	})
	updated.Revision++
	updated.UpdatedAt = now
	updated.CustodyChain = append(updated.CustodyChain, CustodyEvent{
		EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "contested", SourceKind: updated.SourceKind, SourceID: updated.SourceID,
		ContentDigest: updated.ContentDigest, Rationale: strings.TrimSpace(reason),
	})
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.contest", Capability: "CAP-INV-108", TargetKind: "evidence", TargetID: evidenceID,
		Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	origNotifLen := len(s.store.notifications)
	notified, rollbackFindings := s.notifyAffectedFindingsLocked(caller, evidenceID, "evidence-contested", now)
	s.store.evidence[k] = cloneEvidenceRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.evidence[k] = orig
		for fk, fv := range rollbackFindings {
			s.store.findings[fk] = fv
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return EvidenceRecord{}, 0, err
	}
	return cloneEvidenceRecord(updated), notified, nil
}

// WithdrawEvidence non-destructively withdraws Evidence, preserving history and notifying affected Findings.
func (s *EvidenceService) WithdrawEvidence(ctx context.Context, caller CallerContext, evidenceID, reason string) (EvidenceRecord, int, error) {
	if !validStrictID(evidenceID) || !validFreeText(reason, 500) {
		return EvidenceRecord{}, 0, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-107", "evidence.withdraw", evidenceID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	k := scopedKey{caller.TenantRef, evidenceID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EvidenceRecord{}, 0, err
	}
	defer unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded {
		return EvidenceRecord{}, 0, ErrConflict
	}
	now := s.now()
	updated := cloneEvidenceRecord(orig)
	updated.State = EvidenceWithdrawn
	updated.WithdrawReason = strings.TrimSpace(reason)
	updated.Revision++
	updated.UpdatedAt = now
	updated.CustodyChain = append(updated.CustodyChain, CustodyEvent{
		EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "withdrawn", SourceKind: updated.SourceKind, SourceID: updated.SourceID,
		ContentDigest: updated.ContentDigest, Rationale: strings.TrimSpace(reason),
	})
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.withdraw", Capability: "CAP-INV-107", TargetKind: "evidence", TargetID: evidenceID,
		Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	origNotifLen := len(s.store.notifications)
	notified, rollbackFindings := s.notifyAffectedFindingsLocked(caller, evidenceID, "evidence-withdrawn", now)
	s.store.evidence[k] = cloneEvidenceRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.evidence[k] = orig
		for fk, fv := range rollbackFindings {
			s.store.findings[fk] = fv
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return EvidenceRecord{}, 0, err
	}
	return cloneEvidenceRecord(updated), notified, nil
}

func (s *EvidenceService) notifyAffectedFindingsLocked(caller CallerContext, evidenceID, reason string, now time.Time) (int, map[scopedKey]FindingRecord) {
	return invalidateFindingsForEvidenceLocked(s.store, caller, evidenceID, reason, now)
}

// invalidateFindingsForEvidenceLocked propagates material Evidence changes (retirement, withdrawal,
// contest, downgrade) to ALL dependent Findings referencing evidenceID as EITHER supporting OR
// contradicting evidence, transitioning FindingConfirmed -> FindingUnderReview + NeedsReReview=true (INV-C04 / R-09).
func invalidateFindingsForEvidenceLocked(store *InvestigateCaseStore, caller CallerContext, evidenceID, reason string, now time.Time) (int, map[scopedKey]FindingRecord) {
	rollback := make(map[scopedKey]FindingRecord)
	count := 0
	for fk, f := range store.findings {
		if fk.tenant != caller.TenantRef || f.EnvironmentRef != caller.EnvironmentRef ||
			f.State == FindingWithdrawn || f.State == FindingSuperseded {
			continue
		}
		role := ""
		for _, sid := range f.SupportingEvidenceIDs {
			if sid == evidenceID {
				role = "supporting"
				break
			}
		}
		if role == "" {
			for _, cid := range f.ContradictingIDs {
				if cid == evidenceID {
					role = "contradicting"
					break
				}
			}
		}
		if role == "" {
			continue
		}
		rollback[fk] = cloneFindingRecord(f)
		updated := cloneFindingRecord(f)
		updated.NeedsReReview = true
		if updated.State == FindingConfirmed {
			updated.State = FindingUnderReview
		}
		updated.Revision++
		updated.UpdatedAt = now
		updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "finding.needs-re-review:" + role + ":" + reason, Capability: "CAP-INV-108",
			TargetKind: "finding", TargetID: f.FindingID, Rationale: role + " evidence " + evidenceID + " " + reason,
			CorrelationID: caller.CorrelationID,
		})
		store.findings[fk] = updated
		store.notifications = append(store.notifications, FindingNotification{
			NotificationID: newOpaqueID("fntf"),
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			FindingID:      f.FindingID,
			EvidenceID:     evidenceID,
			Reason:         role + ":" + reason,
			CreatedAt:      now,
		})
		count++
	}
	return count, rollback
}

func validEvidenceSourceKind(k string) bool {
	switch k {
	case "artifact", "telemetry-event", "result", "document":
		return true
	default:
		return false
	}
}

func validDimension(d DimensionAssessment) bool {
	return validStrictID(d.Rating) && validFreeText(d.Rationale, 500)
}

// -------------------------------------------------------------------------
// CAP-INV-109: FindingService (SoD author != reviewer, zero auto-Decision/Result)
// -------------------------------------------------------------------------

type FindingService struct {
	store          *InvestigateCaseStore
	policy         Class2PolicyPort
	sourceResolver EvidenceSourceResolverPort
	objAuth        ObjectAuthorizerPort
	now            func() time.Time
}

func NewFindingService(store *InvestigateCaseStore, policy Class2PolicyPort) (*FindingService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &FindingService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// WithSourceResolver attaches the authoritative non-artifact source resolver verified on ConfirmFinding (CAP-INV-107/109).
func (s *FindingService) WithSourceResolver(resolver EvidenceSourceResolverPort) *FindingService {
	if s != nil {
		s.sourceResolver = resolver
	}
	return s
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *FindingService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *FindingService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

type AuthorFindingRequest struct {
	CaseID                string
	Title                 string
	Summary               string
	SupportingEvidenceIDs []string
	ContradictingIDs      []string
	HypothesisIDs         []string
	AIProposed            bool
	AgentRef              string
	AgentVersion          string
}

func dedupeStrictIDs(in []string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, id := range in {
		if !validStrictID(id) {
			return nil, ErrInvalidInput
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *FindingService) AuthorFinding(ctx context.Context, caller CallerContext, req AuthorFindingRequest) (FindingRecord, error) {
	supportIDs, err1 := dedupeStrictIDs(req.SupportingEvidenceIDs)
	contraIDs, err2 := dedupeStrictIDs(req.ContradictingIDs)
	hypIDs, err3 := dedupeStrictIDs(req.HypothesisIDs)
	if !validStrictID(req.CaseID) || !validFreeText(req.Title, 200) || !validFreeText(req.Summary, 2000) ||
		err1 != nil || err2 != nil || err3 != nil || len(supportIDs) == 0 ||
		(req.AIProposed && (!validStrictID(req.AgentRef) || !validStrictID(req.AgentVersion))) {
		return FindingRecord{}, ErrInvalidInput
	}
	// Reject overlap between supporting and contradicting evidence (P1-3).
	supSet := make(map[string]bool, len(supportIDs))
	for _, id := range supportIDs {
		supSet[id] = true
	}
	for _, id := range contraIDs {
		if supSet[id] {
			return FindingRecord{}, ErrInvalidInput
		}
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		return FindingRecord{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.author", req.CaseID); err != nil {
		return FindingRecord{}, err
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) {
		return FindingRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if err := s.validateFindingReferencesLocked(ctx, caller, req.CaseID, supportIDs, contraIDs, hypIDs); err != nil {
		return FindingRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("fnd")
	initialState := FindingDraft
	agentRef, agentVer := "", ""
	if req.AIProposed {
		initialState = FindingProposed
		agentRef = req.AgentRef
		agentVer = req.AgentVersion
	}
	rec := FindingRecord{
		FindingID:             id,
		CaseID:                req.CaseID,
		TenantRef:             caller.TenantRef,
		EnvironmentRef:        caller.EnvironmentRef,
		Title:                 strings.TrimSpace(req.Title),
		Summary:               strings.TrimSpace(req.Summary),
		State:                 initialState,
		SupportingEvidenceIDs: supportIDs,
		ContradictingIDs:      contraIDs,
		HypothesisIDs:         hypIDs,
		AuthorRef:             caller.ActorRef,
		AIProposed:            req.AIProposed,
		AgentRef:              agentRef,
		AgentVersion:          agentVer,
		Version:               1,
		CreatedDecision:       false,
		CreatedResult:         false,
		Revision:              1,
		CreatedAt:             now,
		UpdatedAt:             now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "finding.author", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: id,
			CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.findings[k] = cloneFindingRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.findings, k)
		return FindingRecord{}, err
	}
	return cloneFindingRecord(rec), nil
}

func (s *FindingService) SubmitForReview(ctx context.Context, caller CallerContext, findingID, rationale string) (FindingRecord, error) {
	if !validStrictID(findingID) || !validFreeText(rationale, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.submit-review", findingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, findingID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", orig.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if orig.State != FindingDraft && orig.State != FindingProposed && orig.State != FindingDisputed {
		return FindingRecord{}, ErrForbiddenInvariant
	}
	now := s.now()
	updated := cloneFindingRecord(orig)
	updated.State = FindingUnderReview
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "finding.submit-review", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: findingID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.findings[k] = cloneFindingRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.findings[k] = orig
		return FindingRecord{}, err
	}
	return cloneFindingRecord(updated), nil
}

type ConfirmFindingRequest struct {
	FindingID                  string
	ReviewMethod               string
	Rationale                  string
	AcknowledgedContradictions bool
}

// ConfirmFinding enforces CAP-INV-109 Separation of Duties (author != reviewer, AI agent != reviewer),
// perm.investigate.finding.approve, >=1 live qualified supporting Evidence, explicit contradictory-Evidence review,
// and NEVER creates Decision/Result.
func (s *FindingService) ConfirmFinding(ctx context.Context, caller CallerContext, req ConfirmFindingRequest) (FindingRecord, error) {
	if !validStrictID(req.FindingID) || !validFreeText(req.ReviewMethod, 200) || !validFreeText(req.Rationale, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingApprove, "CAP-INV-109", "finding.confirm", req.FindingID); err != nil {
		return FindingRecord{}, err
	}
	snap, ok := s.store.GetFinding(caller.TenantRef, req.FindingID)
	if !ok || snap.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", snap.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", snap.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if snap.State != FindingUnderReview {
		return FindingRecord{}, fmt.Errorf("%w: finding must be under-review before confirmation", ErrForbiddenInvariant)
	}
	if caller.ActorRef == snap.AuthorRef || (snap.AIProposed && caller.ActorRef == snap.AgentRef) {
		return FindingRecord{}, fmt.Errorf("%w: separation of duties requires distinct reviewer from author/agent", ErrUnauthorized)
	}
	// Verify every non-artifact supporting Evidence source live outside the store lock (CAP-INV-107/109).
	nonArtifactRevs := make(map[string]uint64)
	for _, evID := range snap.SupportingEvidenceIDs {
		evSnap, exists := s.store.GetEvidence(caller.TenantRef, evID)
		if !exists || evSnap.EnvironmentRef != caller.EnvironmentRef || evSnap.CaseID != snap.CaseID {
			continue
		}
		if evSnap.SourceKind != "artifact" && evSnap.State == EvidenceQualified &&
			(evSnap.QualificationState == QualQualified || evSnap.QualificationState == QualReviewComplete) {
			available, err := verifyNonArtifactSource(ctx, s.sourceResolver, caller, evSnap.CaseID, evSnap.SourceKind, evSnap.SourceID, evSnap.Origin)
			if err != nil {
				return FindingRecord{}, err
			}
			if !available {
				return FindingRecord{}, fmt.Errorf("%w: supporting evidence %s source is unavailable", ErrForbiddenInvariant, evID)
			}
			nonArtifactRevs[evID] = evSnap.Revision
		}
	}
	k := scopedKey{caller.TenantRef, req.FindingID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", orig.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if orig.Revision != snap.Revision {
		return FindingRecord{}, ErrConflict
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if orig.State != FindingUnderReview {
		return FindingRecord{}, fmt.Errorf("%w: finding must be under-review before confirmation", ErrForbiddenInvariant)
	}
	if caller.ActorRef == orig.AuthorRef || (orig.AIProposed && caller.ActorRef == orig.AgentRef) {
		return FindingRecord{}, fmt.Errorf("%w: separation of duties requires distinct reviewer from author/agent", ErrUnauthorized)
	}
	if len(orig.ContradictingIDs) > 0 && !req.AcknowledgedContradictions {
		return FindingRecord{}, fmt.Errorf("%w: contradicting evidence must be explicitly acknowledged", ErrForbiddenInvariant)
	}
	qualifiedSupport := 0
	for _, evID := range orig.SupportingEvidenceIDs {
		ev, exists := s.store.evidence[scopedKey{caller.TenantRef, evID}]
		if !exists || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != orig.CaseID {
			return FindingRecord{}, ErrForbiddenInvariant
		}
		if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, ev) {
			return FindingRecord{}, ErrUnauthorized
		}
		if ev.State == EvidenceWithdrawn || ev.State == EvidenceContested || ev.State == EvidenceUnavailable || ev.State == EvidenceSuperseded {
			return FindingRecord{}, fmt.Errorf("%w: supporting evidence %s is %s", ErrForbiddenInvariant, evID, ev.State)
		}
		if ev.State == EvidenceQualified && (ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
			if ev.SourceKind == "artifact" {
				art, aOK := s.store.artifacts[scopedKey{caller.TenantRef, ev.SourceID}]
				if !aOK || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != orig.CaseID ||
					art.State == ArtifactMetadataPending || art.State == ArtifactRetired || art.State == ArtifactUnavailable || art.State == ArtifactSuperseded {
					return FindingRecord{}, fmt.Errorf("%w: supporting evidence %s artifact is unavailable", ErrForbiddenInvariant, evID)
				}
			} else if rev, verified := nonArtifactRevs[evID]; !verified || rev != ev.Revision {
				return FindingRecord{}, ErrConflict
			}
			qualifiedSupport++
		}
	}
	if qualifiedSupport == 0 {
		return FindingRecord{}, fmt.Errorf("%w: at least one live qualified supporting evidence is required", ErrForbiddenInvariant)
	}
	now := s.now()
	updated := cloneFindingRecord(orig)
	updated.State = FindingConfirmed
	updated.ReviewerRef = caller.ActorRef
	updated.ReviewMethod = strings.TrimSpace(req.ReviewMethod)
	updated.ReviewRationale = strings.TrimSpace(req.Rationale)
	updated.NeedsReReview = false
	updated.CreatedDecision = false
	updated.CreatedResult = false
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "finding.confirm", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: req.FindingID,
		Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.findings[k] = cloneFindingRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.findings[k] = orig
		return FindingRecord{}, err
	}
	return cloneFindingRecord(updated), nil
}

func (s *FindingService) DisputeFinding(ctx context.Context, caller CallerContext, findingID, reason string) (FindingRecord, error) {
	if !validStrictID(findingID) || !validFreeText(reason, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingManage, "CAP-INV-109", "finding.dispute", findingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, findingID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", orig.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if orig.State == FindingWithdrawn || orig.State == FindingSuperseded {
		return FindingRecord{}, ErrForbiddenInvariant
	}
	now := s.now()
	updated := cloneFindingRecord(orig)
	updated.State = FindingDisputed
	updated.DisputeReason = strings.TrimSpace(reason)
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "finding.dispute", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: findingID,
		Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	s.store.findings[k] = cloneFindingRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.findings[k] = orig
		return FindingRecord{}, err
	}
	return cloneFindingRecord(updated), nil
}

func (s *FindingService) SupersedeFinding(ctx context.Context, caller CallerContext, olderID, newTitle, newSummary, rationale string, newSupportIDs []string) (FindingRecord, error) {
	dedupSupport, err := dedupeStrictIDs(newSupportIDs)
	if !validStrictID(olderID) || !validFreeText(newTitle, 200) || !validFreeText(newSummary, 2000) || !validFreeText(rationale, 500) || err != nil || len(dedupSupport) == 0 {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.supersede", olderID); err != nil {
		return FindingRecord{}, err
	}
	oldKey := scopedKey{caller.TenantRef, olderID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.findings[oldKey]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", orig.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if orig.State == FindingSuperseded || orig.SupersededByID != "" || orig.State == FindingWithdrawn {
		return FindingRecord{}, ErrConflict
	}
	if err := s.validateFindingReferencesLocked(ctx, caller, orig.CaseID, dedupSupport, nil, nil); err != nil {
		return FindingRecord{}, err
	}
	now := s.now()
	newID := newOpaqueID("fnd")
	newer := FindingRecord{
		FindingID:             newID,
		CaseID:                orig.CaseID,
		TenantRef:             caller.TenantRef,
		EnvironmentRef:        caller.EnvironmentRef,
		Title:                 strings.TrimSpace(newTitle),
		Summary:               strings.TrimSpace(newSummary),
		State:                 FindingDraft,
		SupportingEvidenceIDs: dedupSupport,
		AuthorRef:             caller.ActorRef,
		Version:               orig.Version + 1,
		SupersedesID:          olderID,
		CreatedDecision:       false,
		CreatedResult:         false,
		Revision:              1,
		CreatedAt:             now,
		UpdatedAt:             now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "finding.supersede-create", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: newID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	updatedOld := cloneFindingRecord(orig)
	updatedOld.State = FindingSuperseded
	updatedOld.SupersededByID = newID
	updatedOld.Revision++
	updatedOld.UpdatedAt = now
	updatedOld.AuditTrail = append(updatedOld.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "finding.superseded", Capability: "CAP-INV-109", TargetKind: "finding", TargetID: olderID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	newKey := scopedKey{caller.TenantRef, newID}
	s.store.findings[oldKey] = cloneFindingRecord(updatedOld)
	s.store.findings[newKey] = cloneFindingRecord(newer)
	if err := s.store.persistLocked(); err != nil {
		s.store.findings[oldKey] = orig
		delete(s.store.findings, newKey)
		return FindingRecord{}, err
	}
	return cloneFindingRecord(newer), nil
}

type ActionRequestInputDraft struct {
	DraftID         string    `json:"draft_id"`
	TenantRef       string    `json:"tenant_ref"`
	EnvironmentRef  string    `json:"environment_ref"`
	CaseID          string    `json:"case_id"`
	FindingID       string    `json:"finding_id"`
	FindingVersion  int       `json:"finding_version"`
	ProposedAction  string    `json:"proposed_action"`
	Rationale       string    `json:"rationale"`
	PreparedBy      string    `json:"prepared_by"`
	PreparedAt      time.Time `json:"prepared_at"`
	CreatedDecision bool      `json:"created_decision"`
	CreatedResult   bool      `json:"created_result"`
}

// PrepareActionRequestInput prepares a Govern Action Request input draft from a confirmed Finding
// ONLY after re-verifying live permissions, open Case state, Finding confirmation, backing Artifacts,
// and live non-artifact supporting Evidence availability under revision lock (INV-C04 / R-09).
func (s *FindingService) PrepareActionRequestInput(ctx context.Context, caller CallerContext, findingID, proposedAction, rationale string) (ActionRequestInputDraft, error) {
	if !validStrictID(findingID) || !validFreeText(proposedAction, 200) || !validFreeText(rationale, 500) {
		return ActionRequestInputDraft{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermFindingRead) ||
		!hasPermission(caller.Permissions, PermCaseRead) ||
		!hasPermission(caller.Permissions, PermEvidenceRead) {
		return ActionRequestInputDraft{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermActionRequestCreate, "CAP-INV-109", "finding.prepare-action-request", findingID); err != nil {
		return ActionRequestInputDraft{}, err
	}
	snap, ok := s.store.GetFinding(caller.TenantRef, findingID)
	if !ok || snap.EnvironmentRef != caller.EnvironmentRef {
		return ActionRequestInputDraft{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", snap.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", snap.FindingID) {
		return ActionRequestInputDraft{}, ErrNotFound
	}
	if snap.State != FindingConfirmed || snap.NeedsReReview {
		return ActionRequestInputDraft{}, fmt.Errorf("%w: action request requires confirmed finding not needing re-review", ErrForbiddenInvariant)
	}
	// Re-verify non-artifact supporting Evidence live outside the store lock (INV-C04).
	nonArtifactRevs := make(map[string]uint64)
	for _, evID := range snap.SupportingEvidenceIDs {
		evSnap, exists := s.store.GetEvidence(caller.TenantRef, evID)
		if !exists || evSnap.EnvironmentRef != caller.EnvironmentRef || evSnap.CaseID != snap.CaseID {
			return ActionRequestInputDraft{}, ErrForbiddenInvariant
		}
		if evSnap.SourceKind == "artifact" {
			if !hasPermission(caller.Permissions, PermArtifactRead) {
				return ActionRequestInputDraft{}, ErrUnauthorized
			}
			continue
		}
		if evSnap.State == EvidenceQualified &&
			(evSnap.QualificationState == QualQualified || evSnap.QualificationState == QualReviewComplete) {
			available, err := verifyNonArtifactSource(ctx, s.sourceResolver, caller, evSnap.CaseID, evSnap.SourceKind, evSnap.SourceID, evSnap.Origin)
			if err != nil {
				return ActionRequestInputDraft{}, err
			}
			if !available {
				return ActionRequestInputDraft{}, fmt.Errorf("%w: supporting evidence %s source is unavailable", ErrForbiddenInvariant, evID)
			}
			nonArtifactRevs[evID] = evSnap.Revision
		}
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ActionRequestInputDraft{}, err
	}
	defer unlock()
	f, ok := s.store.findings[scopedKey{caller.TenantRef, findingID}]
	if !ok || f.EnvironmentRef != caller.EnvironmentRef {
		return ActionRequestInputDraft{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", f.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", f.FindingID) {
		return ActionRequestInputDraft{}, ErrNotFound
	}
	if f.Revision != snap.Revision {
		return ActionRequestInputDraft{}, ErrConflict
	}
	c, ok := s.store.cases[scopedKey{caller.TenantRef, f.CaseID}]
	if !ok || c.EnvironmentRef != caller.EnvironmentRef || c.State == CaseClosed {
		return ActionRequestInputDraft{}, ErrForbiddenInvariant
	}
	if f.State != FindingConfirmed || f.NeedsReReview {
		return ActionRequestInputDraft{}, fmt.Errorf("%w: action request requires confirmed finding not needing re-review", ErrForbiddenInvariant)
	}
	qualifiedSupport := 0
	for _, evID := range f.SupportingEvidenceIDs {
		ev, exists := s.store.evidence[scopedKey{caller.TenantRef, evID}]
		if !exists || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != f.CaseID {
			return ActionRequestInputDraft{}, ErrForbiddenInvariant
		}
		if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, f.CaseID, ev) {
			return ActionRequestInputDraft{}, ErrUnauthorized
		}
		if ev.State == EvidenceWithdrawn || ev.State == EvidenceContested || ev.State == EvidenceUnavailable || ev.State == EvidenceSuperseded {
			return ActionRequestInputDraft{}, fmt.Errorf("%w: supporting evidence %s is %s", ErrForbiddenInvariant, evID, ev.State)
		}
		if ev.State == EvidenceQualified && (ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
			if ev.SourceKind == "artifact" {
				art, aOK := s.store.artifacts[scopedKey{caller.TenantRef, ev.SourceID}]
				if !aOK || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != f.CaseID ||
					art.State == ArtifactMetadataPending || art.State == ArtifactRetired || art.State == ArtifactUnavailable || art.State == ArtifactSuperseded {
					return ActionRequestInputDraft{}, fmt.Errorf("%w: supporting evidence %s artifact is unavailable", ErrForbiddenInvariant, evID)
				}
			} else if rev, verified := nonArtifactRevs[evID]; !verified || rev != ev.Revision {
				return ActionRequestInputDraft{}, ErrConflict
			}
			qualifiedSupport++
		}
	}
	if qualifiedSupport == 0 {
		return ActionRequestInputDraft{}, fmt.Errorf("%w: confirmed finding no longer has live qualified supporting evidence", ErrForbiddenInvariant)
	}
	return ActionRequestInputDraft{
		DraftID:         newOpaqueID("actreq"),
		TenantRef:       caller.TenantRef,
		EnvironmentRef:  caller.EnvironmentRef,
		CaseID:          f.CaseID,
		FindingID:       f.FindingID,
		FindingVersion:  f.Version,
		ProposedAction:  strings.TrimSpace(proposedAction),
		Rationale:       strings.TrimSpace(rationale),
		PreparedBy:      caller.ActorRef,
		PreparedAt:      s.now(),
		CreatedDecision: false,
		CreatedResult:   false,
	}, nil
}

func (s *FindingService) validateFindingReferencesLocked(ctx context.Context, caller CallerContext, caseID string, supportIDs, contraIDs, hypIDs []string) error {
	for _, evID := range append(append([]string(nil), supportIDs...), contraIDs...) {
		ev, ok := s.store.evidence[scopedKey{caller.TenantRef, evID}]
		if !ok || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != caseID {
			return ErrNotFound
		}
		if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, caseID, ev) {
			return ErrNotFound
		}
	}
	for _, hID := range hypIDs {
		h, ok := s.store.hypotheses[scopedKey{caller.TenantRef, hID}]
		if !ok || h.EnvironmentRef != caller.EnvironmentRef || h.CaseID != caseID {
			return ErrNotFound
		}
		if !isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", hID) {
			return ErrNotFound
		}
	}
	return nil
}
