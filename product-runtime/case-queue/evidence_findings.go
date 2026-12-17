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
	store  *InvestigateCaseStore
	policy Class2PolicyPort
	now    func() time.Time
}

func NewArtifactService(store *InvestigateCaseStore, policy Class2PolicyPort) (*ArtifactService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &ArtifactService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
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
	if !validScopeRef(req.CaseID) || !validScopeRef(req.ArtifactType) ||
		!validOptionalText(req.Origin, 500) || !validOptionalText(req.AcquisitionMethod, 500) ||
		!validOptionalText(req.DigestRef, 200) || (req.SourceRef != "" && !validScopeRef(req.SourceRef)) {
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
	return s.createArtifact(caller, ArtifactRecord{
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

// AcceptArtifactProposal materializes an Artifact from a CAP-INV-004 ArtifactProposalDraft without mutating the source Event.
func (s *ArtifactService) AcceptArtifactProposal(ctx context.Context, caller CallerContext, draft *inspection.ArtifactProposalDraft, artifactType, acquisitionMethod string) (ArtifactRecord, error) {
	if draft == nil || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		!validScopeRef(draft.CaseRef) || !validScopeRef(draft.EventRef) || !validScopeRef(draft.SourceRef) ||
		draft.ArtifactAutoCreated || draft.EventMutated || !draft.Open014ReferenceOnly ||
		!validScopeRef(artifactType) || !validFreeText(acquisitionMethod, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.accept-proposal", draft.CaseRef); err != nil {
		return ArtifactRecord{}, err
	}
	return s.createArtifact(caller, ArtifactRecord{
		CaseID:            draft.CaseRef,
		ArtifactType:      artifactType,
		Origin:            "event:" + draft.EventRef + "@" + draft.SourceRef,
		AcquisitionMethod: strings.TrimSpace(acquisitionMethod),
		SourceRef:         draft.EventRef,
		Version:           1,
		State:             ArtifactAvailable,
		IsEvidence:        false,
		IsAttachment:      false,
	}, "artifact.accept-proposal", draft.Rationale)
}

// PromoteAttachmentToArtifact performs an explicit OPEN-014 Attachment -> Artifact promotion preserving Note/Comment provenance.
func (s *ArtifactService) PromoteAttachmentToArtifact(ctx context.Context, caller CallerContext, caseID, attachmentID, originNoteRef, artifactType, acquisitionMethod, rationale string) (ArtifactRecord, error) {
	if !validScopeRef(caseID) || !validScopeRef(attachmentID) || !validScopeRef(originNoteRef) ||
		!validScopeRef(artifactType) || !validFreeText(acquisitionMethod, 500) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.promote-attachment", caseID); err != nil {
		return ArtifactRecord{}, err
	}
	return s.createArtifact(caller, ArtifactRecord{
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

// CreateDerivative produces a derived Artifact preserving parent lineage without mutating the parent Artifact.
func (s *ArtifactService) CreateDerivative(ctx context.Context, caller CallerContext, parentID, artifactType, transformation, producer, rationale string) (ArtifactRecord, error) {
	if !validScopeRef(parentID) || !validScopeRef(artifactType) ||
		!validFreeText(transformation, 500) || !validScopeRef(producer) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.create-derivative", parentID); err != nil {
		return ArtifactRecord{}, err
	}
	parent, ok := s.store.GetArtifact(caller.TenantRef, parentID)
	if !ok || parent.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
	}
	if parent.State == ArtifactRetired || parent.State == ArtifactUnavailable {
		return ArtifactRecord{}, ErrForbiddenInvariant
	}
	return s.createArtifact(caller, ArtifactRecord{
		CaseID:            parent.CaseID,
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
	}, "artifact.create-derivative", rationale)
}

// MarkCandidateEvidence marks an Artifact as candidate-evidence; missing origin/acquisition blocks promotion.
func (s *ArtifactService) MarkCandidateEvidence(ctx context.Context, caller CallerContext, artifactID, rationale string) (ArtifactRecord, error) {
	if !validScopeRef(artifactID) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.mark-candidate-evidence", artifactID); err != nil {
		return ArtifactRecord{}, err
	}
	k := scopedKey{caller.TenantRef, artifactID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.artifacts[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
	}
	if strings.TrimSpace(orig.Origin) == "" || strings.TrimSpace(orig.AcquisitionMethod) == "" ||
		orig.State == ArtifactMetadataPending || orig.State == ArtifactRetired || orig.State == ArtifactUnavailable {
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

func (s *ArtifactService) RetireArtifact(ctx context.Context, caller CallerContext, artifactID, rationale string) (ArtifactRecord, error) {
	if !validScopeRef(artifactID) || !validFreeText(rationale, 500) {
		return ArtifactRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermArtifactManage, "CAP-INV-105", "artifact.retire", artifactID); err != nil {
		return ArtifactRecord{}, err
	}
	k := scopedKey{caller.TenantRef, artifactID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.artifacts[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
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
	s.store.artifacts[k] = cloneArtifactRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.artifacts[k] = orig
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(updated), nil
}

func (s *ArtifactService) createArtifact(caller CallerContext, rec ArtifactRecord, action, rationale string) (ArtifactRecord, error) {
	now := s.now()
	id := newOpaqueID("art")
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	c, ok := s.store.cases[scopedKey{caller.TenantRef, rec.CaseID}]
	if !ok || c.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactRecord{}, ErrNotFound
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
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.artifacts, k)
		return ArtifactRecord{}, err
	}
	return cloneArtifactRecord(rec), nil
}

// -------------------------------------------------------------------------
// CAP-INV-107 & CAP-INV-108: EvidenceService (4-Dim Qualification & Contests)
// -------------------------------------------------------------------------

type EvidenceService struct {
	store  *InvestigateCaseStore
	policy Class2PolicyPort
	now    func() time.Time
}

func NewEvidenceService(store *InvestigateCaseStore, policy Class2PolicyPort) (*EvidenceService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &EvidenceService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type CreateEvidenceRequest struct {
	CaseID            string
	SourceKind        string // "artifact", "telemetry-event", "result", "document"
	SourceID          string
	Origin            string
	AcquisitionMethod string
	QualificationNote string
}

func (s *EvidenceService) CreateEvidence(ctx context.Context, caller CallerContext, req CreateEvidenceRequest) (EvidenceRecord, error) {
	if !validScopeRef(req.CaseID) || !validScopeRef(req.SourceID) ||
		!validFreeText(req.Origin, 500) || !validFreeText(req.AcquisitionMethod, 500) ||
		!validFreeText(req.QualificationNote, 1000) || !validEvidenceSourceKind(req.SourceKind) {
		return EvidenceRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-107", "evidence.create", req.CaseID); err != nil {
		return EvidenceRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("evd")
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	c, ok := s.store.cases[scopedKey{caller.TenantRef, req.CaseID}]
	if !ok || c.EnvironmentRef != caller.EnvironmentRef {
		return EvidenceRecord{}, ErrNotFound
	}
	if req.SourceKind == "artifact" {
		art, ok := s.store.artifacts[scopedKey{caller.TenantRef, req.SourceID}]
		if !ok || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != req.CaseID {
			return EvidenceRecord{}, ErrNotFound
		}
		if strings.TrimSpace(art.Origin) == "" || art.State == ArtifactRetired || art.State == ArtifactUnavailable {
			return EvidenceRecord{}, ErrForbiddenInvariant
		}
	}
	rec := EvidenceRecord{
		EvidenceID:         id,
		CaseID:             req.CaseID,
		TenantRef:          caller.TenantRef,
		EnvironmentRef:     caller.EnvironmentRef,
		SourceKind:         req.SourceKind,
		SourceID:           req.SourceID,
		Origin:             strings.TrimSpace(req.Origin),
		AcquisitionMethod:  strings.TrimSpace(req.AcquisitionMethod),
		QualificationNote:  strings.TrimSpace(req.QualificationNote),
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
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.evidence, k)
		return EvidenceRecord{}, err
	}
	return cloneEvidenceRecord(rec), nil
}

// AcceptEvidenceCandidate creates a draft unreviewed Evidence record from a CAP-INV-004 EvidenceCandidateDraft.
func (s *EvidenceService) AcceptEvidenceCandidate(ctx context.Context, caller CallerContext, draft *inspection.EvidenceCandidateDraft, acquisitionMethod string) (EvidenceRecord, error) {
	if draft == nil || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		draft.Qualified || draft.AutoPromotedToEvidence || !draft.RequiresCAPINV107 || draft.EventMutated {
		return EvidenceRecord{}, ErrInvalidInput
	}
	return s.CreateEvidence(ctx, caller, CreateEvidenceRequest{
		CaseID:            draft.CaseRef,
		SourceKind:        "telemetry-event",
		SourceID:          draft.EventRef,
		Origin:            "event:" + draft.EventRef + "@" + draft.SourceRef,
		AcquisitionMethod: acquisitionMethod,
		QualificationNote: draft.Rationale,
	})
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
	if !validScopeRef(req.EvidenceID) || !req.TargetQualification.IsValid() ||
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
	k := scopedKey{caller.TenantRef, req.EvidenceID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return QualifyEvidenceResult{}, ErrNotFound
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded {
		return QualifyEvidenceResult{}, ErrForbiddenInvariant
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
	}
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.qualify:" + string(req.TargetQualification), Capability: "CAP-INV-108",
		TargetKind: "evidence", TargetID: req.EvidenceID, CorrelationID: caller.CorrelationID,
	})
	notified := 0
	var rollbackFindings map[scopedKey]FindingRecord
	origNotifLen := len(s.store.notifications)
	if req.TargetQualification == QualInsufficient || req.TargetQualification == QualContested {
		notified, rollbackFindings = s.notifyAffectedFindingsLocked(caller.TenantRef, req.EvidenceID, "qualification:"+string(req.TargetQualification), now)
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
	if !validScopeRef(evidenceID) || !validFreeText(reason, 500) {
		return EvidenceRecord{}, 0, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-108", "evidence.contest", evidenceID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	k := scopedKey{caller.TenantRef, evidenceID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded {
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
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.contest", Capability: "CAP-INV-108", TargetKind: "evidence", TargetID: evidenceID,
		Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	origNotifLen := len(s.store.notifications)
	notified, rollbackFindings := s.notifyAffectedFindingsLocked(caller.TenantRef, evidenceID, "evidence-contested", now)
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
	if !validScopeRef(evidenceID) || !validFreeText(reason, 500) {
		return EvidenceRecord{}, 0, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-107", "evidence.withdraw", evidenceID); err != nil {
		return EvidenceRecord{}, 0, err
	}
	k := scopedKey{caller.TenantRef, evidenceID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return EvidenceRecord{}, 0, ErrNotFound
	}
	now := s.now()
	updated := cloneEvidenceRecord(orig)
	updated.State = EvidenceWithdrawn
	updated.WithdrawReason = strings.TrimSpace(reason)
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.withdraw", Capability: "CAP-INV-107", TargetKind: "evidence", TargetID: evidenceID,
		Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	origNotifLen := len(s.store.notifications)
	notified, rollbackFindings := s.notifyAffectedFindingsLocked(caller.TenantRef, evidenceID, "evidence-withdrawn", now)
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

func (s *EvidenceService) notifyAffectedFindingsLocked(tenantRef, evidenceID, reason string, now time.Time) (int, map[scopedKey]FindingRecord) {
	rollback := make(map[scopedKey]FindingRecord)
	count := 0
	for fk, f := range s.store.findings {
		if fk.tenant != tenantRef {
			continue
		}
		affected := false
		for _, sid := range f.SupportingEvidenceIDs {
			if sid == evidenceID {
				affected = true
				break
			}
		}
		if !affected {
			continue
		}
		rollback[fk] = cloneFindingRecord(f)
		f.NeedsReReview = true
		f.Revision++
		f.UpdatedAt = now
		s.store.findings[fk] = f
		s.store.notifications = append(s.store.notifications, FindingNotification{
			NotificationID: newOpaqueID("fntf"),
			FindingID:      f.FindingID,
			EvidenceID:     evidenceID,
			Reason:         reason,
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
	return validScopeRef(d.Rating) && validFreeText(d.Rationale, 500)
}

// -------------------------------------------------------------------------
// CAP-INV-109: FindingService (SoD author != reviewer, zero auto-Decision/Result)
// -------------------------------------------------------------------------

type FindingService struct {
	store  *InvestigateCaseStore
	policy Class2PolicyPort
	now    func() time.Time
}

func NewFindingService(store *InvestigateCaseStore, policy Class2PolicyPort) (*FindingService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &FindingService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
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

func (s *FindingService) AuthorFinding(ctx context.Context, caller CallerContext, req AuthorFindingRequest) (FindingRecord, error) {
	if !validScopeRef(req.CaseID) || !validFreeText(req.Title, 200) || !validFreeText(req.Summary, 2000) ||
		len(req.SupportingEvidenceIDs) == 0 || (req.AIProposed && (!validScopeRef(req.AgentRef) || !validScopeRef(req.AgentVersion))) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.author", req.CaseID); err != nil {
		return FindingRecord{}, err
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	c, ok := s.store.cases[scopedKey{caller.TenantRef, req.CaseID}]
	if !ok || c.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if err := s.validateFindingReferencesLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID, req.SupportingEvidenceIDs, req.ContradictingIDs, req.HypothesisIDs); err != nil {
		return FindingRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("fnd")
	initialState := FindingDraft
	if req.AIProposed {
		initialState = FindingProposed
	}
	rec := FindingRecord{
		FindingID:             id,
		CaseID:                req.CaseID,
		TenantRef:             caller.TenantRef,
		EnvironmentRef:        caller.EnvironmentRef,
		Title:                 strings.TrimSpace(req.Title),
		Summary:               strings.TrimSpace(req.Summary),
		State:                 initialState,
		SupportingEvidenceIDs: append([]string(nil), req.SupportingEvidenceIDs...),
		ContradictingIDs:      append([]string(nil), req.ContradictingIDs...),
		HypothesisIDs:         append([]string(nil), req.HypothesisIDs...),
		AuthorRef:             caller.ActorRef,
		AIProposed:            req.AIProposed,
		AgentRef:              req.AgentRef,
		AgentVersion:          req.AgentVersion,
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
	if !validScopeRef(findingID) || !validFreeText(rationale, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.submit-review", findingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, findingID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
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

// ConfirmFinding enforces CAP-INV-109 Separation of Duties (author != reviewer), perm.investigate.finding.approve,
// >=1 qualified supporting Evidence, explicit contradictory-Evidence review, and NEVER creates Decision/Result.
func (s *FindingService) ConfirmFinding(ctx context.Context, caller CallerContext, req ConfirmFindingRequest) (FindingRecord, error) {
	if !validScopeRef(req.FindingID) || !validFreeText(req.ReviewMethod, 200) || !validFreeText(req.Rationale, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingApprove, "CAP-INV-109", "finding.confirm", req.FindingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, req.FindingID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if orig.State != FindingUnderReview {
		return FindingRecord{}, fmt.Errorf("%w: finding must be under-review before confirmation", ErrForbiddenInvariant)
	}
	if caller.ActorRef == orig.AuthorRef {
		return FindingRecord{}, fmt.Errorf("%w: separation of duties requires distinct reviewer from author", ErrUnauthorized)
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
		if ev.State == EvidenceWithdrawn || ev.State == EvidenceContested || ev.State == EvidenceUnavailable {
			return FindingRecord{}, fmt.Errorf("%w: supporting evidence %s is %s", ErrForbiddenInvariant, evID, ev.State)
		}
		if ev.State == EvidenceQualified {
			qualifiedSupport++
		}
	}
	if qualifiedSupport == 0 {
		return FindingRecord{}, fmt.Errorf("%w: at least one qualified supporting evidence is required", ErrForbiddenInvariant)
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
	if !validScopeRef(findingID) || !validFreeText(reason, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingManage, "CAP-INV-109", "finding.dispute", findingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, findingID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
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
	if !validScopeRef(olderID) || !validFreeText(newTitle, 200) || !validFreeText(newSummary, 2000) || !validFreeText(rationale, 500) || len(newSupportIDs) == 0 {
		return FindingRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingAuthor, "CAP-INV-109", "finding.supersede", olderID); err != nil {
		return FindingRecord{}, err
	}
	oldKey := scopedKey{caller.TenantRef, olderID}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	orig, ok := s.store.findings[oldKey]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if orig.State == FindingSuperseded || orig.SupersededByID != "" {
		return FindingRecord{}, ErrConflict
	}
	if err := s.validateFindingReferencesLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID, newSupportIDs, nil, nil); err != nil {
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
		SupportingEvidenceIDs: append([]string(nil), newSupportIDs...),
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
// without ever creating a Decision or Result inside Investigate.
func (s *FindingService) PrepareActionRequestInput(ctx context.Context, caller CallerContext, findingID, proposedAction, rationale string) (ActionRequestInputDraft, error) {
	if !validScopeRef(findingID) || !validFreeText(proposedAction, 200) || !validFreeText(rationale, 500) {
		return ActionRequestInputDraft{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermFindingRead) {
		return ActionRequestInputDraft{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermActionRequestCreate, "CAP-INV-109", "finding.prepare-action-request", findingID); err != nil {
		return ActionRequestInputDraft{}, err
	}
	f, ok := s.store.GetFinding(caller.TenantRef, findingID)
	if !ok || f.EnvironmentRef != caller.EnvironmentRef {
		return ActionRequestInputDraft{}, ErrNotFound
	}
	if f.State != FindingConfirmed || f.NeedsReReview {
		return ActionRequestInputDraft{}, fmt.Errorf("%w: action request requires confirmed finding not needing re-review", ErrForbiddenInvariant)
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

func (s *FindingService) validateFindingReferencesLocked(tenantRef, envRef, caseID string, supportIDs, contraIDs, hypIDs []string) error {
	for _, evID := range append(append([]string(nil), supportIDs...), contraIDs...) {
		ev, ok := s.store.evidence[scopedKey{tenantRef, evID}]
		if !ok || ev.EnvironmentRef != envRef || ev.CaseID != caseID {
			return ErrNotFound
		}
	}
	for _, hID := range hypIDs {
		h, ok := s.store.hypotheses[scopedKey{tenantRef, hID}]
		if !ok || h.EnvironmentRef != envRef || h.CaseID != caseID {
			return ErrNotFound
		}
	}
	return nil
}
