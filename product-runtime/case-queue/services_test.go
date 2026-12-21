package casequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
)

type stubPassHandoffVerifier struct{}

func (stubPassHandoffVerifier) VerifyHuntPromotion(_ context.Context, _ CallerContext, pkg *hunt.CasePromotionPackage) (*hunt.CasePromotionPackage, error) {
	return pkg, nil
}
func (stubPassHandoffVerifier) VerifyEventSearchLink(_ context.Context, _ CallerContext, draft *search.CaseResultLinkDraft) (*search.CaseResultLinkDraft, error) {
	return draft, nil
}
func (stubPassHandoffVerifier) VerifyEventInspectionLink(_ context.Context, _ CallerContext, draft *inspection.CaseEventLinkDraft) (*inspection.CaseEventLinkDraft, error) {
	return draft, nil
}
func (stubPassHandoffVerifier) VerifyArtifactProposal(_ context.Context, _ CallerContext, draft *inspection.ArtifactProposalDraft) (*inspection.ArtifactProposalDraft, error) {
	return draft, nil
}
func (stubPassHandoffVerifier) VerifyEvidenceCandidate(_ context.Context, _ CallerContext, draft *inspection.EvidenceCandidateDraft) (*inspection.EvidenceCandidateDraft, error) {
	return draft, nil
}

type allowAllClass2 struct{ deny bool }

func (a allowAllClass2) CheckClass2Authority(_ context.Context, _ Class2PolicyRequest) (bool, string, error) {
	if a.deny {
		return false, "policy-denied", nil
	}
	return true, "ok", nil
}

type stubEvidenceSourceResolver struct {
	sources map[string]ResolvedEvidenceSource
}

func (r *stubEvidenceSourceResolver) ResolveEvidenceSource(_ context.Context, caller CallerContext, caseID, sourceKind, sourceID, _ string) (ResolvedEvidenceSource, error) {
	if r == nil {
		return ResolvedEvidenceSource{}, nil
	}
	res, ok := r.sources[caller.TenantRef+"|"+caller.EnvironmentRef+"|"+sourceKind+"|"+sourceID]
	if !ok {
		return ResolvedEvidenceSource{}, nil
	}
	if res.CaseID == "" {
		res.CaseID = caseID
	}
	return res, nil
}

type stubIncidentPort struct {
	incidents map[string]ResolvedIncident
	mutated   bool
}

func (s *stubIncidentPort) ResolveIncidentReadOnly(_ context.Context, tenantRef, envRef, incidentID string) (ResolvedIncident, error) {
	inc, ok := s.incidents[incidentID]
	if !ok || inc.TenantRef != tenantRef || (inc.EnvironmentRef != "" && inc.EnvironmentRef != envRef) {
		return ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	return inc, nil
}

func fullCaller(actor string) CallerContext {
	return CallerContext{
		ActorRef:               actor,
		TenantRef:              "tenant-a",
		AuthorizedTenants:      []string{"tenant-a"},
		EnvironmentRef:         "prod",
		AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{
			PermCaseRead, PermCaseCreate, PermCaseManage,
			PermHypothesisRead, PermHypothesisManage,
			PermEntityRead, PermInvestigateEntityManage,
			PermArtifactRead, PermArtifactManage,
			PermEvidenceRead, PermEvidenceManage, PermEvidenceVerify, PermCollectionRequestManage,
			PermFindingRead, PermFindingAuthor, PermFindingApprove, PermFindingManage,
			PermSavedViewRead, PermSavedViewManage,
			PermIncidentRead, PermActionRequestCreate,
		},
		CorrelationID: "corr-1",
	}
}

func TestInvestigateCaseLifecycleSavedViewsResolverAndPersistence(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "investigate-store.json")
	store, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("NewFileInvestigateCaseStore: %v", err)
	}
	incPort := &stubIncidentPort{
		incidents: map[string]ResolvedIncident{
			"inc-1": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "high", Impact: "medium", Owner: "cmd-lead", UpdatedAt: "2026-12-10T10:00:00Z"},
			"inc-2": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "critical", Impact: "high", Owner: "cmd-lead", UpdatedAt: "2026-12-10T10:05:00Z"},
		},
	}
	caseSvc, err := NewCaseService(store, allowAllClass2{}, incPort)
	if err != nil {
		t.Fatalf("NewCaseService: %v", err)
	}
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	viewSvc, err := NewSavedViewService(store, allowAllClass2{})
	if err != nil {
		t.Fatalf("NewSavedViewService: %v", err)
	}
	alice := fullCaller("alice")
	bob := fullCaller("bob")

	// OPEN-013 nil policy fails closed.
	noPolicySvc, _ := NewCaseService(store, nil, incPort)
	if _, err := noPolicySvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); !errors.Is(err, ErrPolicyRequired) {
		t.Fatalf("expected ErrPolicyRequired, got %v", err)
	}

	// Create Case.
	c, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{
		HumanID: "CASE-100", Title: "Suspicious lateral movement", Objective: "Determine scope", Scope: "workstations",
		NextAction: "triage", ContributorRefs: []string{"bob", "alice", "bob"}, Rationale: "initial intake",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	if c.State != CaseOpen || c.OwnerRef != "alice" || len(c.ContributorRefs) != 1 || c.ContributorRefs[0] != "bob" {
		t.Fatalf("unexpected case record: %+v", c)
	}

	// Update metadata + CAS conflict check.
	if _, err := caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{
		CaseID: c.CaseID, ExpectedRevision: 99, Objective: "New", Scope: "New", Rationale: "conflict",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
	c, err = caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{
		CaseID: c.CaseID, ExpectedRevision: c.Revision, Objective: "Updated objective", Scope: "workstations+dc", NextAction: "collect", Rationale: "expanded scope",
	})
	if err != nil || c.MetadataVersion != 2 {
		t.Fatalf("UpdateMetadata: %v rev=%d", err, c.MetadataVersion)
	}

	// Assign via Case Queue delegation.
	c, err = caseSvc.AssignCase(ctx, alice, AssignCaseRequest{
		CaseID: c.CaseID, ExpectedRevision: c.Revision, OwnerRef: "bob", ContributorRefs: []string{"alice"}, Rationale: "handoff", FromCaseQueue: true,
	})
	if err != nil || c.OwnerRef != "bob" {
		t.Fatalf("AssignCase: %v", err)
	}

	// Link multiple Command Incidents read-only (Command Incident never mutated).
	lr1, err := caseSvc.LinkIncident(ctx, alice, c.CaseID, c.Revision, "inc-1", "primary incident")
	if err != nil || lr1.IncidentMutated || incPort.mutated {
		t.Fatalf("LinkIncident 1: %v", err)
	}
	lr2, err := caseSvc.LinkIncident(ctx, alice, c.CaseID, lr1.Case.Revision, "inc-2", "related incident")
	if err != nil || len(lr2.Case.LinkedIncidentIDs) != 2 {
		t.Fatalf("LinkIncident 2: %v links=%v", err, lr2.Case.LinkedIncidentIDs)
	}
	// Idempotent duplicate link.
	lrDup, err := caseSvc.LinkIncident(ctx, alice, c.CaseID, lr2.Case.Revision, "inc-1", "duplicate")
	if err != nil || len(lrDup.Case.LinkedIncidentIDs) != 2 {
		t.Fatalf("LinkIncident dup: %v", err)
	}
	c = lrDup.Case

	// Unauthorized incident fails closed.
	if _, err := caseSvc.LinkIncident(ctx, alice, c.CaseID, c.Revision, "inc-missing", "bad"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for missing incident, got %v", err)
	}

	// Transition close -> reject direct active -> reopen -> active.
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c.CaseID, TargetState: CaseReopened, Rationale: "not closed"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected ErrForbiddenInvariant reopening open case, got %v", err)
	}
	c, err = caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c.CaseID, ExpectedRevision: c.Revision, TargetState: CaseClosed, Rationale: "done"})
	if err != nil || c.PriorState != CaseOpen || c.CloseReason != "done" {
		t.Fatalf("Close: %v", err)
	}
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c.CaseID, ExpectedRevision: c.Revision, TargetState: CaseActive, Rationale: "skip reopen"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected ErrForbiddenInvariant skipping reopen, got %v", err)
	}
	c, err = caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c.CaseID, ExpectedRevision: c.Revision, TargetState: CaseReopened, Rationale: "new telemetry"})
	if err != nil || c.PriorState != CaseClosed || c.ReopenReason != "new telemetry" {
		t.Fatalf("Reopen: %v", err)
	}

	// Accept Event Search link + Event Inspection link.
	c, err = caseSvc.AcceptEventSearchLink(ctx, alice, c.Revision, &search.CaseResultLinkDraft{
		DraftID: "d1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: c.CaseID,
		JobID: "job-1", RunID: "run-1", QueryVersion: "v1", Rationale: "matching dns query",
		SelectedResults: []search.ResultReference{{Source: "src-dns", Ref: "ev-1"}},
	})
	if err != nil || len(c.EventLinks) != 1 {
		t.Fatalf("AcceptEventSearchLink: %v", err)
	}
	c, err = caseSvc.AcceptEventInspectionLink(ctx, alice, c.Revision, &inspection.CaseEventLinkDraft{
		DraftID: "d2", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: c.CaseID,
		EventRef: "ev-2", SourceRef: "src-auth", DataSourceRef: "ds-1", Rationale: "inspected login",
		Open014RefOnly: true,
	})
	if err != nil || len(c.EventLinks) != 2 {
		t.Fatalf("AcceptEventInspectionLink: %v", err)
	}

	// Accept selective Hunt promotion without mutating Hunt or confirming Findings,
	// preserving typed SelectedReferences and real telemetry SourceRef/Job provenance (Codex P2-1 & P2-2).
	promotedCase, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-1", SourceHuntState: hunt.HuntStateCompleted,
		Question: "Did host beacon?", Scope: "egress", Summary: "2 anomalous beacons observed",
		SelectedReferences: []hunt.Reference{{
			Kind: hunt.ReferenceSearchJob, ID: "job-1", QueryRef: "q-beacon",
			State: hunt.ReferenceAvailable, Version: "v2", ProvenanceRef: "run-1",
		}},
		SelectedEventRefs: []string{"ev-99"},
		SelectedEvents: []hunt.PromotedEventRef{{
			EventRef: "ev-99", SourceRef: "src-dns", JobID: "job-1", RunID: "run-1", QueryVersion: "v2",
		}},
		Limitations: []string{"proxy logs partial"},
	}, "Promoted Beaconing Case")
	if err != nil || len(promotedCase.HuntLinks) != 1 || len(promotedCase.HuntLinks[0].SelectedReferences) != 1 ||
		promotedCase.HuntLinks[0].SelectedReferences[0].ID != "job-1" ||
		promotedCase.HuntLinks[0].SelectedReferences[0].Version != "v2" ||
		len(promotedCase.EventLinks) != 1 || promotedCase.EventLinks[0].SourceRef != "src-dns" ||
		promotedCase.EventLinks[0].JobID != "job-1" || promotedCase.EventLinks[0].QueryVersion != "v2" {
		t.Fatalf("AcceptHuntPromotion: %+v err=%v", promotedCase, err)
	}
	// Reject bare unattributed SelectedEventRefs & secret/wildcard in AcceptHuntPromotion (P1-8 & Codex P2-1).
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-2", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-1", SourceHuntState: hunt.HuntStateCompleted,
		Question: "Valid?", Scope: "egress", Summary: "summary",
		SelectedReferences: []hunt.Reference{{Kind: "search-job", ID: "job-1"}},
		SelectedEventRefs:  []string{"ev-unattributed"},
	}, "Bad Event"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected unattributed event in hunt promotion rejected, got %v", err)
	}
	// Canonical "event:<source>@<ref>" fallback preserves real telemetry source without substituting SourceHuntID.
	canonProm, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-3", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-1", SourceHuntState: hunt.HuntStateCompleted,
		Question: "Canonical?", Scope: "egress", Summary: "summary",
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q-1", Version: "v1"}},
		SelectedEventRefs:  []string{"event:src-edr@ev-101"},
	}, "Canonical Fallback Case")
	if err != nil || len(canonProm.EventLinks) != 1 || canonProm.EventLinks[0].SourceRef != "src-edr" || canonProm.EventLinks[0].EventRef != "ev-101" {
		t.Fatalf("canonical fallback AcceptHuntPromotion: %+v err=%v", canonProm, err)
	}

	// Persistent Saved Views + author ownership + CanonicalCaseQueueResolver + Export prep.
	sv, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "view-active", Name: "Active Cases", Version: "v1", SharedWith: []string{"bob"},
		Fields:  []SavedViewField{{Name: "title", AccessDecision: "allow"}, {Name: "status", AccessDecision: "allow"}},
		Filters: []SavedViewFilter{{Field: "status", Values: []string{"reopened", "open"}, AccessDecision: "allow"}},
		Sort:    []SavedViewSort{{Field: "updated_at", Direction: "desc", AccessDecision: "allow"}},
	})
	if err != nil || sv.Revision != 1 {
		t.Fatalf("SaveView: %v", err)
	}
	// Non-author cannot overwrite or revoke Alice's view.
	if _, err := viewSvc.SaveView(ctx, bob, SaveViewRequest{
		ViewID: "view-active", Name: "Hijack", Version: "v2",
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected non-author SaveView ErrUnauthorized, got %v", err)
	}
	if _, err := viewSvc.RevokeView(ctx, bob, "view-active", "hijack"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected non-author RevokeView ErrUnauthorized, got %v", err)
	}
	// Update own view.
	sv, err = viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "view-active", Name: "Active Cases v2", Version: "v2", SharedWith: []string{"bob"},
		Fields:  []SavedViewField{{Name: "title", AccessDecision: "allow"}},
		Filters: []SavedViewFilter{{Field: "status", Values: []string{"reopened", "open"}, AccessDecision: "allow"}},
		Sort:    []SavedViewSort{{Field: "updated_at", Direction: "desc", AccessDecision: "allow"}},
	})
	if err != nil || sv.Revision != 2 {
		t.Fatalf("SaveView update: %v", err)
	}

	resolver := &CanonicalCaseQueueResolver{Store: store, Incidents: incPort, Caller: bob}
	queueIn := Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		SavedView: &SavedView{ID: sv.ViewID, TenantRef: "tenant-a", Version: "v2"},
		Cases: []CaseSnapshot{
			{ID: c.CaseID, TenantRef: "tenant-a", Incident: &IncidentContext{ID: "inc-1"}},
			{ID: promotedCase.CaseID, TenantRef: "tenant-a"},
		},
	}
	proj := ProjectAuthorized(ctx, queueIn, resolver)
	if !proj.Allowed || !proj.Projection.Authoritative || len(proj.Projection.Rows) != 2 {
		t.Fatalf("ProjectAuthorized failed: %+v", proj)
	}
	// Export preparation succeeds with real resolver and does not own an export engine.
	exp, err := caseSvc.PrepareExport(ctx, bob, queueIn, resolver, "weekly case review")
	if err != nil || exp.ExportEngineOwned || len(exp.Rows) != 2 {
		t.Fatalf("PrepareExport: %v rows=%d", err, len(exp.Rows))
	}

	// Revoke saved view -> resolver denies it (fallback on next projection).
	if _, err := viewSvc.RevokeView(ctx, alice, sv.ViewID, "retired view"); err != nil {
		t.Fatalf("RevokeView: %v", err)
	}
	rvRevoked, err := resolver.ResolveSavedView(ctx, "tenant-a", sv.ViewID, "v2")
	if err != nil || rvRevoked.Allowed {
		t.Fatalf("expected revoked saved view denied, got %+v err=%v", rvRevoked, err)
	}

	// Reopen from disk to prove durable persistence.
	reloaded, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if len(reloaded.ListCases("tenant-a", "prod")) != 3 {
		t.Fatalf("expected 3 cases after reload")
	}
}

func TestHypothesesEntitiesArtifactsEvidenceFindingsAndSoD(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "full-chain.json")
	store, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	policy := allowAllClass2{}
	caseSvc, _ := NewCaseService(store, policy, nil)
	hypSvc, _ := NewHypothesisService(store, policy)
	linkSvc, _ := NewObjectLinkService(store, policy)
	artSvc, _ := NewArtifactService(store, policy)
	artSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	evSrcRes := &stubEvidenceSourceResolver{sources: map[string]ResolvedEvidenceSource{
		"tenant-a|prod|telemetry-event|ev-99": {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
	}}
	evSvc, _ := NewEvidenceService(store, policy)
	evSvc.WithSourceResolver(evSrcRes).WithHandoffVerifier(stubPassHandoffVerifier{})
	fndSvc, _ := NewFindingService(store, policy)
	fndSvc.WithSourceResolver(evSrcRes)

	alice := fullCaller("alice")
	bob := fullCaller("bob")
	sharedOwner := fullCaller("shared-admin")
	sharedOwner.Permissions = append(sharedOwner.Permissions, PermSharedEntityManage)

	c, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{
		Title: "Credential theft investigation", Objective: "Verify exfiltration", Scope: "corp-ad",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}

	// --- CAP-INV-105 Artifacts (OPEN-014 Attachment != Artifact != Evidence) ---
	artMissing, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "pcap"})
	if err != nil || artMissing.State != ArtifactMetadataPending || artMissing.IsEvidence {
		t.Fatalf("RegisterArtifact missing origin: %+v err=%v", artMissing, err)
	}
	if _, err := artSvc.MarkCandidateEvidence(ctx, alice, artMissing.ArtifactID, "try promote"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected missing-origin artifact blocked from candidate-evidence, got %v", err)
	}
	artProp, err := artSvc.AcceptArtifactProposal(ctx, alice, &inspection.ArtifactProposalDraft{
		DraftID: "ap-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: c.CaseID,
		EventRef: "ev-42", SourceRef: "src-edr", Rationale: "process dump event", Open014ReferenceOnly: true,
	}, "process-dump", "edr-collection")
	if err != nil || artProp.State != ArtifactAvailable || artProp.IsEvidence {
		t.Fatalf("AcceptArtifactProposal: %+v err=%v", artProp, err)
	}
	artAtt, err := artSvc.PromoteAttachmentToArtifact(ctx, alice, c.CaseID, "att-1", "note-7", "email-eml", "manual-upload", "explicit OPEN-014 promotion")
	if err != nil || artAtt.PromotedAttachment != "att-1" || artAtt.OriginNoteRef != "note-7" || artAtt.IsAttachment || artAtt.IsEvidence {
		t.Fatalf("PromoteAttachmentToArtifact: %+v err=%v", artAtt, err)
	}
	deriv, err := artSvc.CreateDerivative(ctx, alice, artProp.ArtifactID, "parsed-strings", "strings-extract", "parser-v1", "extract iocs")
	if err != nil || deriv.ParentArtifactID != artProp.ArtifactID || deriv.State != ArtifactDerivative {
		t.Fatalf("CreateDerivative: %+v err=%v", deriv, err)
	}
	artCand, err := artSvc.MarkCandidateEvidence(ctx, alice, artProp.ArtifactID, "ready for CAP-INV-107")
	if err != nil || artCand.State != ArtifactCandidateEvidence {
		t.Fatalf("MarkCandidateEvidence: %+v err=%v", artCand, err)
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, artMissing.ArtifactID, "incomplete dump"); err != nil {
		t.Fatalf("RetireArtifact: %v", err)
	}

	// --- CAP-INV-107 & CAP-INV-108 Evidence (4 separate dimensions + contests + notifications) ---
	ev1, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artCand.ArtifactID,
		Origin: artCand.Origin, AcquisitionMethod: artCand.AcquisitionMethod, QualificationNote: "hash verified",
	})
	if err != nil || ev1.State != EvidenceDraft || ev1.QualificationState != QualUnreviewed {
		t.Fatalf("CreateEvidence: %+v err=%v", ev1, err)
	}
	ev2, err := evSvc.AcceptEvidenceCandidate(ctx, alice, &inspection.EvidenceCandidateDraft{
		DraftID: "ec-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: c.CaseID,
		EventRef: "ev-99", SourceRef: "src-auth", Rationale: "contradicting kerberos ticket", RequiresCAPINV107: true,
	}, "telemetry-snapshot")
	if err != nil || ev2.State != EvidenceDraft {
		t.Fatalf("AcceptEvidenceCandidate: %+v err=%v", ev2, err)
	}
	// 4 separate dimensions: intact integrity + low relevance preserved distinctly, plus needs-collection draft (not executed).
	qColl, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: QualNeedsCollection,
		Integrity:           DimensionAssessment{Rating: "intact", Rationale: "sha256 matches acquisition log"},
		Relevance:           DimensionAssessment{Rating: "low", Rationale: "partial window only"},
		Reliability:         DimensionAssessment{Rating: "high", Rationale: "signed sensor"},
		Confidence:          DimensionAssessment{Rating: "medium", Rationale: "needs full pcap"},
		CollectionRationale: "collect full segment",
	})
	if err != nil || qColl.CollectionDraft == nil || qColl.CollectionDraft.Executed {
		t.Fatalf("ReviewAndQualify needs-collection: %+v err=%v", qColl, err)
	}
	qPass, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: QualQualified,
		Integrity:   DimensionAssessment{Rating: "intact", Rationale: "sha256 verified"},
		Relevance:   DimensionAssessment{Rating: "high", Rationale: "direct lsass access"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "signed edr sensor"},
		Confidence:  DimensionAssessment{Rating: "high", Rationale: "corroborated"},
	})
	if err != nil || qPass.Evidence.State != EvidenceQualified || len(qPass.Evidence.Assessments) != 2 || qPass.Evidence.Assessments[0].State != QualSupersededAssessment {
		t.Fatalf("ReviewAndQualify qualified: %+v err=%v", qPass, err)
	}

	// --- CAP-INV-103 Hypotheses (AI stays proposed, contradiction doesn't auto-mutate, acyclic supersession) ---
	h1, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Initial access via phishing",
		ConfirmationCriteria: "signed email + macro exec", RefutationCriteria: "no email delivery",
		AIProposed: true, AgentRef: "agent-triage", AgentVersion: "v1", ToolCallRefs: []string{"tc-1"},
	})
	if err != nil || h1.State != HypothesisProposed || h1.AutoConfirmedFinding || h1.CreatedDecision {
		t.Fatalf("ProposeHypothesis: %+v err=%v", h1, err)
	}
	// Cannot jump to supported without supporting evidence.
	if _, err := hypSvc.TransitionState(ctx, alice, h1.HypothesisID, HypothesisSupported, "no evidence yet"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected ErrForbiddenInvariant without supporting evidence, got %v", err)
	}
	// Adding contradicting evidence does NOT auto-change state.
	h1, err = hypSvc.LinkEvidence(ctx, alice, h1.HypothesisID, ev2.EvidenceID, "contradiction", "log disagrees")
	if err != nil || h1.State != HypothesisProposed {
		t.Fatalf("LinkEvidence contradiction altered state: %+v err=%v", h1, err)
	}
	h1, err = hypSvc.LinkEvidence(ctx, alice, h1.HypothesisID, ev1.EvidenceID, "support", "process dump matches")
	if err != nil {
		t.Fatalf("LinkEvidence support: %v", err)
	}
	h1, err = hypSvc.TransitionState(ctx, alice, h1.HypothesisID, HypothesisSupported, "criteria satisfied")
	if err != nil || h1.State != HypothesisSupported {
		t.Fatalf("TransitionState supported: %+v err=%v", h1, err)
	}
	h2, err := hypSvc.SupersedeHypothesis(ctx, alice, h1.HypothesisID, "Refined: spearphishing + OAuth", "OAuth grant + email", "no grant", "refined scope")
	if err != nil || h2.Version != 2 || h2.SupersedesID != h1.HypothesisID {
		t.Fatalf("SupersedeHypothesis: %+v err=%v", h2, err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, alice, h1.HypothesisID, "double", "c", "r", "dup"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected double supersession ErrConflict, got %v", err)
	}

	// --- CAP-INV-104 Entities & Object Linking (Zero silent merges) ---
	e1, err := linkSvc.RegisterEntity(ctx, alice, c.CaseID, "host", "ws-01.corp", EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity 1: %v", err)
	}
	e2, err := linkSvc.RegisterEntity(ctx, alice, c.CaseID, "host", "WS-01", EntityCandidate)
	if err != nil {
		t.Fatalf("RegisterEntity 2: %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: e1.EntityID, ToKind: "evidence", ToID: ev1.EvidenceID,
		RelationType: "observed-on", SourceRef: "src-edr", ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("LinkObjects: %v", err)
	}
	if _, err := linkSvc.FlagConflict(ctx, alice, e2.EntityID, "ambiguous netbios name"); err != nil {
		t.Fatalf("FlagConflict: %v", err)
	}
	prop, err := linkSvc.ProposeMerge(ctx, alice, e2.EntityID, e1.EntityID, "same endpoint MAC")
	if err != nil || !prop.SilentMergeDenied || prop.Status != "proposed" {
		t.Fatalf("ProposeMerge: %+v err=%v", prop, err)
	}
	// Investigate analyst CANNOT approve merge without Shared entity manage permission.
	if _, err := linkSvc.ApproveMergeBySharedOwner(ctx, alice, prop.ProposalID, "self-merge"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for non-shared merge approval, got %v", err)
	}
	approvedMerge, err := linkSvc.ApproveMergeBySharedOwner(ctx, sharedOwner, prop.ProposalID, "verified by shared owner")
	if err != nil || approvedMerge.Status != "approved" {
		t.Fatalf("ApproveMergeBySharedOwner: %+v err=%v", approvedMerge, err)
	}

	// --- CAP-INV-109 Findings (SoD author != reviewer, contradictions acknowledged, zero Decision/Result) ---
	f1, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "LSASS credential dump confirmed on ws-01",
		Summary:               "EDR capture shows unsigned process reading LSASS memory.",
		SupportingEvidenceIDs: []string{ev1.EvidenceID}, ContradictingIDs: []string{ev2.EvidenceID},
		HypothesisIDs: []string{h2.HypothesisID},
	})
	if err != nil || f1.State != FindingDraft || f1.CreatedDecision || f1.CreatedResult {
		t.Fatalf("AuthorFinding: %+v err=%v", f1, err)
	}
	f1, err = fndSvc.SubmitForReview(ctx, alice, f1.FindingID, "ready for peer review")
	if err != nil || f1.State != FindingUnderReview {
		t.Fatalf("SubmitForReview: %+v err=%v", f1, err)
	}
	// SoD: author alice CANNOT self-confirm!
	if _, err := fndSvc.ConfirmFinding(ctx, alice, ConfirmFindingRequest{
		FindingID: f1.FindingID, ReviewMethod: "peer-review", Rationale: "self", AcknowledgedContradictions: true,
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected SoD ErrUnauthorized for author self-approval, got %v", err)
	}
	// Contradictions must be explicitly acknowledged.
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f1.FindingID, ReviewMethod: "peer-review", Rationale: "forgot contradiction", AcknowledgedContradictions: false,
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected ErrForbiddenInvariant without contradiction acknowledgement, got %v", err)
	}
	f1, err = fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f1.FindingID, ReviewMethod: "independent-peer-review", Rationale: "evidence verified", AcknowledgedContradictions: true,
	})
	if err != nil || f1.State != FindingConfirmed || f1.ReviewerRef != "bob" || f1.CreatedDecision || f1.CreatedResult {
		t.Fatalf("ConfirmFinding: %+v err=%v", f1, err)
	}
	// Action Request preparation works on confirmed finding without creating Decision/Result.
	actDraft, err := fndSvc.PrepareActionRequestInput(ctx, bob, f1.FindingID, "isolate-host", "contain ws-01")
	if err != nil || actDraft.CreatedDecision || actDraft.CreatedResult {
		t.Fatalf("PrepareActionRequestInput: %+v err=%v", actDraft, err)
	}

	// Contesting supporting Evidence notifies affected Finding & blocks new Action Request until re-reviewed!
	_, notified, err := evSvc.ContestEvidence(ctx, alice, ev1.EvidenceID, "clock skew discovered")
	if err != nil || notified != 1 {
		t.Fatalf("ContestEvidence: notified=%d err=%v", notified, err)
	}
	if len(store.NotificationsForFinding("tenant-a", "prod", f1.FindingID)) != 1 {
		t.Fatalf("expected 1 finding notification")
	}
	if len(store.NotificationsForFinding("tenant-b", "prod", f1.FindingID)) != 0 {
		t.Fatalf("cross-tenant notification lookup must return 0")
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, bob, f1.FindingID, "isolate-host", "stale finding"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected action request blocked when finding NeedsReReview, got %v", err)
	}

	// Dispute + Supersede Finding + Withdraw Evidence.
	if _, err := fndSvc.DisputeFinding(ctx, bob, f1.FindingID, "contested evidence"); err != nil {
		t.Fatalf("DisputeFinding: %v", err)
	}
	if _, err := fndSvc.SupersedeFinding(ctx, alice, f1.FindingID, "Updated Finding", "Adjusted timestamps", "re-analyzed", []string{ev1.EvidenceID}); err != nil {
		t.Fatalf("SupersedeFinding: %v", err)
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, ev2.EvidenceID, "duplicate record"); err != nil {
		t.Fatalf("WithdrawEvidence: %v", err)
	}

	// Verify CanonicalCaseQueueResolver resolves Finding & survives disk reload.
	reloaded, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("reload full chain: %v", err)
	}
	if len(reloaded.ListFindingsForCase("tenant-a", c.CaseID)) != 2 {
		t.Fatalf("expected 2 findings after reload")
	}
	res := &CanonicalCaseQueueResolver{Store: reloaded, Caller: bob}
	rf, err := res.ResolveFinding(ctx, "tenant-a", c.CaseID, f1.FindingID)
	if err != nil || !rf.Allowed || rf.Status != string(FindingSuperseded) {
		t.Fatalf("ResolveFinding: %+v err=%v", rf, err)
	}
}

func TestStoreValidationAndNegativeGuards(t *testing.T) {
	ctx := context.Background()
	if _, err := NewFileInvestigateCaseStore("relative/path.json"); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected relative path rejected, got %v", err)
	}
	badFile := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(badFile, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileInvestigateCaseStore(badFile); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected bad schema rejected, got %v", err)
	}
	if _, err := NewCaseService(nil, allowAllClass2{}, nil); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewSavedViewService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewHypothesisService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewObjectLinkService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewArtifactService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewEvidenceService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}
	if _, err := NewFindingService(nil, allowAllClass2{}); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected nil store rejected")
	}

	store := NewInMemoryInvestigateCaseStore()
	deniedSvc, _ := NewCaseService(store, allowAllClass2{deny: true}, nil)
	alice := fullCaller("alice")
	// Secret leak guard blocks raw secret in Case objective.
	rawSecret := "api_" + "key=" + "supersecretvalue1234"
	if _, err := deniedSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: rawSecret, Scope: "S"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected denied policy ErrUnauthorized, got %v", err)
	}
	okSvc, _ := NewCaseService(store, allowAllClass2{}, nil)
	if _, err := okSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: rawSecret, Scope: "S"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected secret leak ErrInvalidInput, got %v", err)
	}
	// Missing permission / wrong env / canceled ctx.
	unauth := alice
	unauth.AuthorizedEnvironments = []string{"staging"}
	if _, err := okSvc.CreateCase(ctx, unauth, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauthorized env rejected, got %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := okSvc.CreateCase(cctx, alice, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ctx rejected, got %v", err)
	}
	if !CaseOpen.IsValid() || CaseState("bad").IsValid() ||
		!HypothesisProposed.IsValid() || HypothesisState("bad").IsValid() ||
		!EntityResolved.IsValid() || EntityState("bad").IsValid() ||
		!ArtifactAvailable.IsValid() || ArtifactState("bad").IsValid() ||
		!EvidenceQualified.IsValid() || EvidenceState("bad").IsValid() ||
		!QualQualified.IsValid() || QualificationState("bad").IsValid() ||
		!FindingConfirmed.IsValid() || FindingState("bad").IsValid() {
		t.Fatalf("enum validation sanity check failed")
	}
}

func TestExhaustiveNegativePathsAndCorruptSnapshots(t *testing.T) {
	ctx := context.Background()
	alice := fullCaller("alice")
	bob := fullCaller("bob")
	noPerm := alice
	noPerm.Permissions = nil

	// Corrupt snapshot variants on FileInvestigateCaseStore.
	dir := t.TempDir()
	for i, badJSON := range []string{
		`{not-json`,
		`{"schema_version":1,"cases":[{"case_id":"","tenant_ref":"t","state":"open","revision":1}]}`,
		`{"schema_version":1,"saved_views":[{"view_id":"","tenant_ref":"t","revision":1}]}`,
		`{"schema_version":1,"hypotheses":[{"hypothesis_id":"h1","tenant_ref":"t","state":"proposed","revision":1,"auto_confirmed_finding":true}]}`,
		`{"schema_version":1,"entities":[{"entity_id":"","tenant_ref":"t","state":"resolved","revision":1}]}`,
		`{"schema_version":1,"object_links":[{"link_id":"","tenant_ref":"t"}]}`,
		`{"schema_version":1,"merge_proposals":[{"proposal_id":"","tenant_ref":"t"}]}`,
		`{"schema_version":1,"artifacts":[{"artifact_id":"a1","tenant_ref":"t","state":"available","revision":1,"is_evidence":true}]}`,
		`{"schema_version":1,"evidence":[{"evidence_id":"e1","tenant_ref":"t","state":"bad","qualification_state":"unreviewed","revision":1}]}`,
		`{"schema_version":1,"findings":[{"finding_id":"f1","tenant_ref":"t","state":"draft","revision":1,"created_decision":true}]}`,
	} {
		p := filepath.Join(dir, "bad-"+string(rune('a'+i))+".json")
		_ = os.WriteFile(p, []byte(badJSON), 0o600)
		if _, err := NewFileInvestigateCaseStore(p); !errors.Is(err, ErrStoreInvalid) {
			t.Fatalf("case %d: expected ErrStoreInvalid, got %v", i, err)
		}
	}
	// Directory as snapshot path fails non-regular file check.
	if _, err := NewFileInvestigateCaseStore(dir); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected dir path rejected, got %v", err)
	}

	store := NewInMemoryInvestigateCaseStore()
	if _, ok := store.GetCase("tenant-a", "missing"); ok {
		t.Fatal("missing case must return false")
	}
	if _, ok := store.GetArtifact("tenant-a", "missing"); ok {
		t.Fatal("missing artifact must return false")
	}
	if _, ok := store.GetEvidence("tenant-a", "missing"); ok {
		t.Fatal("missing evidence must return false")
	}
	if _, ok := store.GetHypothesis("tenant-a", "missing"); ok {
		t.Fatal("missing hypothesis must return false")
	}
	if _, ok := store.GetFinding("tenant-a", "missing"); ok {
		t.Fatal("missing finding must return false")
	}

	caseSvc, _ := NewCaseService(store, allowAllClass2{}, nil)
	viewSvc, _ := NewSavedViewService(store, allowAllClass2{})
	hypSvc, _ := NewHypothesisService(store, allowAllClass2{})
	linkSvc, _ := NewObjectLinkService(store, allowAllClass2{})
	artSvc, _ := NewArtifactService(store, allowAllClass2{})
	evSvc, _ := NewEvidenceService(store, allowAllClass2{})
	fndSvc, _ := NewFindingService(store, allowAllClass2{})

	// Invalid input & unauthorized checks across every service method.
	if _, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S", InitialState: CaseClosed}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid initial state rejected, got %v", err)
	}
	if _, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S", HumanID: "bad id"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid humanID rejected, got %v", err)
	}
	if _, err := caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid UpdateMetadata rejected, got %v", err)
	}
	if _, err := caseSvc.UpdateMetadata(ctx, noPerm, UpdateCaseMetadataRequest{CaseID: "c1", Objective: "O", Scope: "S", Rationale: "R"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth UpdateMetadata rejected, got %v", err)
	}
	if _, err := caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{CaseID: "missing", Objective: "O", Scope: "S", Rationale: "R"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing UpdateMetadata rejected, got %v", err)
	}
	if _, err := caseSvc.AssignCase(ctx, alice, AssignCaseRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid AssignCase rejected, got %v", err)
	}
	if _, err := caseSvc.AssignCase(ctx, noPerm, AssignCaseRequest{CaseID: "c1", OwnerRef: "bob", Rationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth AssignCase rejected, got %v", err)
	}
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid TransitionState rejected, got %v", err)
	}
	if _, err := caseSvc.TransitionState(ctx, noPerm, TransitionCaseRequest{CaseID: "c1", TargetState: CaseActive, Rationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth TransitionState rejected, got %v", err)
	}
	if _, err := caseSvc.LinkIncident(ctx, alice, "", 0, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid LinkIncident rejected, got %v", err)
	}
	if _, err := caseSvc.LinkIncident(ctx, alice, "c1", 0, "inc-1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected nil incident port rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, nil, "T"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected nil hunt pkg rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptHuntPromotion(ctx, noPerm, &hunt.CasePromotionPackage{
		PromotionID: "p", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "h1",
		SourceHuntState: hunt.HuntStateCompleted, Question: "Q", Scope: "S", Summary: "s",
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q1"}},
	}, "T"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth hunt promotion rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptEventSearchLink(ctx, alice, 0, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected nil search link rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptEventSearchLink(ctx, noPerm, 0, &search.CaseResultLinkDraft{
		DraftID: "d-neg-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "c1", Rationale: "r",
		SelectedResults: []search.ResultReference{{Source: "s1", Ref: "e1"}},
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth search link rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptEventInspectionLink(ctx, alice, 0, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected nil inspection link rejected, got %v", err)
	}
	if _, err := caseSvc.AcceptEventInspectionLink(ctx, noPerm, 0, &inspection.CaseEventLinkDraft{
		DraftID: "d-neg-2", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "c1", EventRef: "e1", SourceRef: "s1",
		Rationale: "r", Open014RefOnly: true,
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth inspection link rejected, got %v", err)
	}
	if _, err := caseSvc.PrepareExport(ctx, alice, Input{}, nil, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid PrepareExport rejected, got %v", err)
	}
	if _, err := caseSvc.PrepareExport(ctx, noPerm, Input{TenantRef: "tenant-a", EnvironmentRef: "prod"}, nil, "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth PrepareExport rejected, got %v", err)
	}
	if _, err := caseSvc.PrepareExport(ctx, alice, Input{TenantRef: "other", EnvironmentRef: "prod"}, nil, "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected cross-tenant PrepareExport rejected, got %v", err)
	}
	if _, err := caseSvc.PrepareExport(ctx, alice, Input{TenantRef: "tenant-a", EnvironmentRef: "prod"}, nil, "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected nil resolver PrepareExport rejected, got %v", err)
	}

	// SavedView negative + resolver negative checks.
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid SaveView rejected, got %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{Name: "Bad", Version: "v1", Fields: []SavedViewField{{Name: "", AccessDecision: "allow"}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid field SaveView rejected, got %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, noPerm, SaveViewRequest{Name: "NoPerm", Version: "v1", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth SaveView rejected, got %v", err)
	}
	if _, err := viewSvc.RevokeView(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid RevokeView rejected, got %v", err)
	}
	if _, err := viewSvc.RevokeView(ctx, noPerm, "v1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth RevokeView rejected, got %v", err)
	}
	if _, err := viewSvc.RevokeView(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing RevokeView rejected, got %v", err)
	}
	// Resolver unauthorized / missing / nil checks.
	nilRes := &CanonicalCaseQueueResolver{Caller: noPerm}
	if _, err := nilRes.ResolveSavedView(ctx, "tenant-a", "v1", "v1"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected nil store ResolveSavedView ErrUnauthorized, got %v", err)
	}
	if _, err := nilRes.ResolveCase(ctx, "tenant-a", "c1"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected nil store ResolveCase ErrUnauthorized, got %v", err)
	}
	if _, err := nilRes.ResolveFinding(ctx, "tenant-a", "c1", "f1"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected nil store ResolveFinding ErrUnauthorized, got %v", err)
	}
	noPermRes := &CanonicalCaseQueueResolver{Store: store, Caller: noPerm}
	if rv, _ := noPermRes.ResolveSavedView(ctx, "tenant-a", "v1", "v1"); rv.Allowed {
		t.Fatal("no-perm saved view must deny")
	}
	if rc, _ := noPermRes.ResolveCase(ctx, "tenant-a", "c1"); rc.Allowed {
		t.Fatal("no-perm case must deny")
	}
	if ri, _ := noPermRes.ResolveIncident(ctx, "tenant-a", "i1"); ri.Allowed {
		t.Fatal("no-perm incident must deny")
	}
	if rf, _ := noPermRes.ResolveFinding(ctx, "tenant-a", "c1", "f1"); rf.Allowed {
		t.Fatal("no-perm finding must deny")
	}
	// Shared view visibility check (non-shared user denied).
	svPriv, _ := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "priv-view", Name: "Private", Version: "v1", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	})
	bobRes := &CanonicalCaseQueueResolver{Store: store, Caller: bob}
	if rv, _ := bobRes.ResolveSavedView(ctx, "tenant-a", svPriv.ViewID, "v1"); rv.Allowed {
		t.Fatal("private saved view must deny non-owner")
	}
	if rc, _ := bobRes.ResolveCase(ctx, "tenant-a", "missing"); rc.Allowed {
		t.Fatal("missing case must deny")
	}
	if rf, _ := bobRes.ResolveFinding(ctx, "tenant-a", "c1", "missing"); rf.Allowed {
		t.Fatal("missing finding must deny")
	}

	// Hypothesis, Entity, Artifact, Evidence, Finding invalid/unauth/not-found checks.
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid ProposeHypothesis, got %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, noPerm, ProposeHypothesisRequest{CaseID: "c1", Statement: "s", ConfirmationCriteria: "c", RefutationCriteria: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth ProposeHypothesis, got %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: "missing", Statement: "s", ConfirmationCriteria: "c", RefutationCriteria: "r"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing case ProposeHypothesis, got %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, "", "", "bad", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid LinkEvidence, got %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, noPerm, "h1", "e1", "support", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth LinkEvidence, got %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, "missing", "e1", "support", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing hyp LinkEvidence, got %v", err)
	}
	if _, err := hypSvc.TransitionState(ctx, alice, "", HypothesisSuperseded, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid hyp transition, got %v", err)
	}
	if _, err := hypSvc.TransitionState(ctx, noPerm, "h1", HypothesisTesting, "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth hyp transition, got %v", err)
	}
	if _, err := hypSvc.TransitionState(ctx, alice, "missing", HypothesisTesting, "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing hyp transition, got %v", err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, alice, "", "", "", "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid hyp supersede, got %v", err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, noPerm, "h1", "s", "c", "r", "why"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth hyp supersede, got %v", err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, alice, "missing", "s", "c", "r", "why"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing hyp supersede, got %v", err)
	}

	if _, err := linkSvc.RegisterEntity(ctx, alice, "", "", "", EntityMerged); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid RegisterEntity, got %v", err)
	}
	if _, err := linkSvc.RegisterEntity(ctx, noPerm, "c1", "host", "h", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth RegisterEntity, got %v", err)
	}
	if _, err := linkSvc.RegisterEntity(ctx, alice, "missing", "host", "h", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing RegisterEntity, got %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid LinkObjects, got %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, noPerm, LinkObjectsRequest{CaseID: "c1", FromKind: "entity", FromID: "1", ToKind: "telemetry-event", ToID: "2", RelationType: "r", SourceRef: "s", ObservedAt: time.Now()}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth LinkObjects, got %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{CaseID: "missing", FromKind: "entity", FromID: "1", ToKind: "telemetry-event", ToID: "2", RelationType: "r", SourceRef: "s", ObservedAt: time.Now()}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing LinkObjects, got %v", err)
	}
	if _, err := linkSvc.FlagConflict(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid FlagConflict, got %v", err)
	}
	if _, err := linkSvc.FlagConflict(ctx, noPerm, "e1", "n"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth FlagConflict, got %v", err)
	}
	if _, err := linkSvc.FlagConflict(ctx, alice, "missing", "n"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing FlagConflict, got %v", err)
	}
	if _, err := linkSvc.ProposeMerge(ctx, alice, "e1", "e1", "r"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected self merge rejected, got %v", err)
	}
	if _, err := linkSvc.ProposeMerge(ctx, noPerm, "e1", "e2", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth ProposeMerge, got %v", err)
	}
	if _, err := linkSvc.ProposeMerge(ctx, alice, "e1", "e2", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing ProposeMerge, got %v", err)
	}
	if _, err := linkSvc.ApproveMergeBySharedOwner(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid ApproveMerge, got %v", err)
	}
	shared := fullCaller("shared")
	shared.Permissions = append(shared.Permissions, PermSharedEntityManage)
	if _, err := linkSvc.ApproveMergeBySharedOwner(ctx, shared, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing ApproveMerge, got %v", err)
	}

	// Artifact, Evidence, Finding negative paths.
	if _, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid RegisterArtifact, got %v", err)
	}
	if _, err := artSvc.RegisterArtifact(ctx, noPerm, RegisterArtifactRequest{CaseID: "c1", ArtifactType: "log", Origin: "o", AcquisitionMethod: "m", Restricted: true}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth RegisterArtifact, got %v", err)
	}
	if _, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: "missing", ArtifactType: "log", Origin: "o", AcquisitionMethod: "m", Restricted: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing case RegisterArtifact, got %v", err)
	}
	if _, err := artSvc.AcceptArtifactProposal(ctx, alice, nil, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid AcceptArtifactProposal, got %v", err)
	}
	if _, err := artSvc.AcceptArtifactProposal(ctx, noPerm, &inspection.ArtifactProposalDraft{
		DraftID: "d-neg-3", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "c1", EventRef: "e1", SourceRef: "s1", Open014ReferenceOnly: true,
	}, "dump", "edr"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth AcceptArtifactProposal, got %v", err)
	}
	if _, err := artSvc.PromoteAttachmentToArtifact(ctx, alice, "", "", "", "", "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid PromoteAttachment, got %v", err)
	}
	if _, err := artSvc.PromoteAttachmentToArtifact(ctx, noPerm, "c1", "a1", "n1", "eml", "up", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth PromoteAttachment, got %v", err)
	}
	if _, err := artSvc.CreateDerivative(ctx, alice, "", "", "", "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid CreateDerivative, got %v", err)
	}
	if _, err := artSvc.CreateDerivative(ctx, noPerm, "a1", "t", "x", "p", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth CreateDerivative, got %v", err)
	}
	if _, err := artSvc.CreateDerivative(ctx, alice, "missing", "t", "x", "p", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing CreateDerivative, got %v", err)
	}
	if _, err := artSvc.MarkCandidateEvidence(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid MarkCandidateEvidence, got %v", err)
	}
	if _, err := artSvc.MarkCandidateEvidence(ctx, noPerm, "a1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth MarkCandidateEvidence, got %v", err)
	}
	if _, err := artSvc.MarkCandidateEvidence(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing MarkCandidateEvidence, got %v", err)
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid RetireArtifact, got %v", err)
	}
	if _, err := artSvc.RetireArtifact(ctx, noPerm, "a1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth RetireArtifact, got %v", err)
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing RetireArtifact, got %v", err)
	}

	dim := DimensionAssessment{Rating: "high", Rationale: "ok"}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid CreateEvidence, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, noPerm, CreateEvidenceRequest{CaseID: "c1", SourceKind: "document", SourceID: "d1", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth CreateEvidence, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: "missing", SourceKind: "document", SourceID: "d1", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing case CreateEvidence, got %v", err)
	}
	if _, err := evSvc.AcceptEvidenceCandidate(ctx, alice, nil, "m"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected nil evidence candidate rejected, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, alice, QualifyEvidenceRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid ReviewAndQualify, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, noPerm, QualifyEvidenceRequest{EvidenceID: "e1", TargetQualification: QualNeedsCollection, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim, CollectionRationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth needs-collection ReviewAndQualify, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, noPerm, QualifyEvidenceRequest{EvidenceID: "e1", TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth ReviewAndQualify, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, alice, QualifyEvidenceRequest{EvidenceID: "missing", TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing ReviewAndQualify, got %v", err)
	}
	if _, _, err := evSvc.ContestEvidence(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid ContestEvidence, got %v", err)
	}
	if _, _, err := evSvc.ContestEvidence(ctx, noPerm, "e1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth ContestEvidence, got %v", err)
	}
	if _, _, err := evSvc.ContestEvidence(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing ContestEvidence, got %v", err)
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid WithdrawEvidence, got %v", err)
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, noPerm, "e1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth WithdrawEvidence, got %v", err)
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing WithdrawEvidence, got %v", err)
	}

	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid AuthorFinding, got %v", err)
	}
	if _, err := fndSvc.AuthorFinding(ctx, noPerm, AuthorFindingRequest{CaseID: "c1", Title: "T", Summary: "S", SupportingEvidenceIDs: []string{"e1"}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth AuthorFinding, got %v", err)
	}
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: "missing", Title: "T", Summary: "S", SupportingEvidenceIDs: []string{"e1"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing AuthorFinding, got %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid SubmitForReview, got %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, noPerm, "f1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth SubmitForReview, got %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing SubmitForReview, got %v", err)
	}
	if _, err := fndSvc.ConfirmFinding(ctx, alice, ConfirmFindingRequest{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid ConfirmFinding, got %v", err)
	}
	if _, err := fndSvc.ConfirmFinding(ctx, noPerm, ConfirmFindingRequest{FindingID: "f1", ReviewMethod: "m", Rationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth ConfirmFinding, got %v", err)
	}
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: "missing", ReviewMethod: "m", Rationale: "r"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing ConfirmFinding, got %v", err)
	}
	if _, err := fndSvc.DisputeFinding(ctx, alice, "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid DisputeFinding, got %v", err)
	}
	if _, err := fndSvc.DisputeFinding(ctx, noPerm, "f1", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth DisputeFinding, got %v", err)
	}
	if _, err := fndSvc.DisputeFinding(ctx, alice, "missing", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing DisputeFinding, got %v", err)
	}
	if _, err := fndSvc.SupersedeFinding(ctx, alice, "", "", "", "", nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid SupersedeFinding, got %v", err)
	}
	if _, err := fndSvc.SupersedeFinding(ctx, noPerm, "f1", "T", "S", "R", []string{"e1"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth SupersedeFinding, got %v", err)
	}
	if _, err := fndSvc.SupersedeFinding(ctx, alice, "missing", "T", "S", "R", []string{"e1"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing SupersedeFinding, got %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, "", "", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid PrepareActionRequestInput, got %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, noPerm, "f1", "act", "r"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected unauth PrepareActionRequestInput, got %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, "missing", "act", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing PrepareActionRequestInput, got %v", err)
	}
}

func TestEvidenceFindingInvariantsAndPersistenceRollback(t *testing.T) {
	ctx := context.Background()
	alice := fullCaller("alice")
	bob := fullCaller("bob")
	store := NewInMemoryInvestigateCaseStore()
	pol := allowAllClass2{}
	caseSvc, _ := NewCaseService(store, pol, nil)
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	artSvc, _ := NewArtifactService(store, pol)
	evSrc := &stubEvidenceSourceResolver{sources: map[string]ResolvedEvidenceSource{
		"tenant-a|prod|document|doc-1": {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
	}}
	evSvc, _ := NewEvidenceService(store, pol)
	evSvc.WithSourceResolver(evSrc)
	fndSvc, _ := NewFindingService(store, pol)
	fndSvc.WithSourceResolver(evSrc)

	c, _ := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "Inv Test", Objective: "Obj", Scope: "Scope"})
	art, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "log", Origin: "edr", AcquisitionMethod: "pull", Restricted: true})
	if art.State != ArtifactRestricted {
		t.Fatalf("expected restricted artifact, got %s", art.State)
	}
	_, _ = artSvc.RetireArtifact(ctx, alice, art.ArtifactID, "retired")
	// Derivative and Evidence from retired/missing artifact fail closed.
	if _, err := artSvc.CreateDerivative(ctx, alice, art.ArtifactID, "parsed", "tr", "p", "r"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected retired parent derivative blocked, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: "missing-art", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing artifact evidence ErrNotFound, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID, Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected retired artifact evidence blocked, got %v", err)
	}

	evDraft, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "document", SourceID: "doc-1", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	})
	// AuthorFinding with AIProposed + bad refs.
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "BadRef", Summary: "S", SupportingEvidenceIDs: []string{"missing"},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing evidence ref rejected, got %v", err)
	}
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "BadHyp", Summary: "S", SupportingEvidenceIDs: []string{evDraft.EvidenceID}, HypothesisIDs: []string{"missing"},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing hyp ref rejected, got %v", err)
	}
	aiFnd, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "AI Proposal", Summary: "S", SupportingEvidenceIDs: []string{evDraft.EvidenceID},
		AIProposed: true, AgentRef: "agent-1", AgentVersion: "v1",
	})
	if err != nil || aiFnd.State != FindingProposed {
		t.Fatalf("expected AI finding proposed, got %+v err=%v", aiFnd, err)
	}
	// ConfirmFinding blocked when not under-review.
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: aiFnd.FindingID, ReviewMethod: "peer", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected confirm before review blocked, got %v", err)
	}
	_, _ = fndSvc.SubmitForReview(ctx, alice, aiFnd.FindingID, "submit")
	// ConfirmFinding blocked when supporting evidence is still draft (not qualified).
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: aiFnd.FindingID, ReviewMethod: "peer", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected unreviewed evidence confirm blocked, got %v", err)
	}
	// ReviewAndQualify with QualInsufficient triggers affected-Finding notification!
	dim := DimensionAssessment{Rating: "low", Rationale: "weak signal"}
	qInsuf, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evDraft.EvidenceID, TargetQualification: QualInsufficient,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	})
	if err != nil || qInsuf.NotifiedCount != 1 {
		t.Fatalf("expected QualInsufficient notify 1 finding, got %+v err=%v", qInsuf, err)
	}
	// ReviewAndQualify with QualContested sets EvidenceContested.
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evDraft.EvidenceID, TargetQualification: QualContested,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	}); err != nil {
		t.Fatalf("QualContested: %v", err)
	}
	// ConfirmFinding blocked on contested evidence.
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: aiFnd.FindingID, ReviewMethod: "peer", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected contested evidence confirm blocked, got %v", err)
	}
	// Withdraw evidence -> subsequent Qualify/Contest blocked!
	_, _, _ = evSvc.WithdrawEvidence(ctx, alice, evDraft.EvidenceID, "retracted")
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evDraft.EvidenceID, TargetQualification: QualQualified,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected qualify on withdrawn evidence blocked, got %v", err)
	}
	if _, _, err := evSvc.ContestEvidence(ctx, alice, evDraft.EvidenceID, "too late"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected contest on withdrawn evidence blocked, got %v", err)
	}
	// Supersede finding -> double supersede, SubmitForReview, Dispute blocked!
	if _, err := fndSvc.SupersedeFinding(ctx, alice, aiFnd.FindingID, "T2", "S2", "R2", []string{"missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected supersede missing ref ErrNotFound, got %v", err)
	}
	_, _ = fndSvc.SupersedeFinding(ctx, alice, aiFnd.FindingID, "T2", "S2", "R2", []string{evDraft.EvidenceID})
	if _, err := fndSvc.SupersedeFinding(ctx, alice, aiFnd.FindingID, "T3", "S3", "R3", []string{evDraft.EvidenceID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected double supersede ErrConflict, got %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, alice, aiFnd.FindingID, "r"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected submit on superseded finding blocked, got %v", err)
	}
	if _, err := fndSvc.DisputeFinding(ctx, bob, aiFnd.FindingID, "r"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("expected dispute on superseded finding blocked, got %v", err)
	}

	// Disk persistence rollback when store.path points to a directory!
	store.path = t.TempDir()
	if _, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "log", Origin: "o", AcquisitionMethod: "m"}); err == nil {
		t.Fatal("expected artifact persist rollback error")
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: c.CaseID, SourceKind: "document", SourceID: "d2", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q"}); err == nil {
		t.Fatal("expected evidence persist rollback error")
	}
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c.CaseID, Title: "T", Summary: "S", SupportingEvidenceIDs: []string{evDraft.EvidenceID}}); err == nil {
		t.Fatal("expected finding persist rollback error")
	}
	if _, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); err == nil {
		t.Fatal("expected case persist rollback error")
	}
}

func TestL2Round1AdversarialRegressionsP1P2(t *testing.T) {
	ctx := context.Background()
	alice := fullCaller("alice")
	bob := fullCaller("bob")
	shared := fullCaller("shared-admin")
	shared.Permissions = append(shared.Permissions, PermSharedEntityManage)
	store := NewInMemoryInvestigateCaseStore()
	pol := allowAllClass2{}
	caseSvc, _ := NewCaseService(store, pol, nil)
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	viewSvc, _ := NewSavedViewService(store, pol)
	hypSvc, _ := NewHypothesisService(store, pol)
	linkSvc, _ := NewObjectLinkService(store, pol)
	artSvc, _ := NewArtifactService(store, pol)
	evSrc := &stubEvidenceSourceResolver{sources: map[string]ResolvedEvidenceSource{
		"tenant-a|prod|document|doc-1": {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
		"tenant-a|prod|document|doc-u": {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
	}}
	evSvc, _ := NewEvidenceService(store, pol)
	evSvc.WithSourceResolver(evSrc)
	fndSvc, _ := NewFindingService(store, pol)
	fndSvc.WithSourceResolver(evSrc)

	c1, _ := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "Case One", Objective: "O1", Scope: "S1"})
	c2, _ := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "Case Two", Objective: "O2", Scope: "S2"})

	// P1-3: Re-qualifying qualified evidence to QualInsufficient / QualNeedsCollection downgrades State & blocks ConfirmFinding!
	ev, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "document", SourceID: "doc-1", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	})
	dim := DimensionAssessment{Rating: "high", Rationale: "good"}
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	})
	// Invalid target qualifications QualUnreviewed / QualSupersededAssessment rejected.
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev.EvidenceID, TargetQualification: QualSupersededAssessment, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-3: expected QualSupersededAssessment target rejected, got %v", err)
	}
	fnd, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c1.CaseID, Title: "F1", Summary: "S1", SupportingEvidenceIDs: []string{ev.EvidenceID},
	})
	_, _ = fndSvc.SubmitForReview(ctx, alice, fnd.FindingID, "submit")
	qDown, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev.EvidenceID, TargetQualification: QualNeedsCollection,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim, CollectionRationale: "need full dump",
	})
	if err != nil || qDown.Evidence.State != EvidenceDraft || qDown.NotifiedCount != 1 {
		t.Fatalf("P1-3: expected downgrade to EvidenceDraft + notify, got %+v err=%v", qDown, err)
	}
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fnd.FindingID, ReviewMethod: "peer", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-3: downgraded evidence must block ConfirmFinding, got %v", err)
	}
	// AI-proposed finding cannot be confirmed by the same AI agent actor!
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	})
	aiFnd, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c1.CaseID, Title: "AI F", Summary: "S", SupportingEvidenceIDs: []string{ev.EvidenceID},
		AIProposed: true, AgentRef: "agent-x", AgentVersion: "v1",
	})
	_, _ = fndSvc.SubmitForReview(ctx, alice, aiFnd.FindingID, "submit")
	agentCaller := fullCaller("agent-x")
	if _, err := fndSvc.ConfirmFinding(ctx, agentCaller, ConfirmFindingRequest{FindingID: aiFnd.FindingID, ReviewMethod: "auto", Rationale: "self"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("P1-3: AI agent self-confirm must fail SoD, got %v", err)
	}
	// Supporting/contradicting overlap rejected.
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c1.CaseID, Title: "Overlap", Summary: "S", SupportingEvidenceIDs: []string{ev.EvidenceID}, ContradictingIDs: []string{ev.EvidenceID},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-3: overlapping support/contradict must fail, got %v", err)
	}

	// P1-4: Cyclic Entity merge, double merge, FlagConflict on merged, and cross-Case LinkObjects rejected!
	eA, _ := linkSvc.RegisterEntity(ctx, alice, c1.CaseID, "host", "a", EntityResolved)
	eB, _ := linkSvc.RegisterEntity(ctx, alice, c1.CaseID, "host", "b", EntityResolved)
	eC2, _ := linkSvc.RegisterEntity(ctx, alice, c2.CaseID, "host", "c2", EntityResolved)
	pAB, _ := linkSvc.ProposeMerge(ctx, alice, eA.EntityID, eB.EntityID, "dup")
	if _, err := linkSvc.ProposeMerge(ctx, alice, eA.EntityID, eB.EntityID, "double propose"); !errors.Is(err, ErrConflict) {
		t.Fatalf("P1-4: double ProposeMerge on merge-proposed source must fail, got %v", err)
	}
	pBA, _ := linkSvc.ProposeMerge(ctx, alice, eB.EntityID, eA.EntityID, "reverse")
	if _, err := linkSvc.ApproveMergeBySharedOwner(ctx, shared, pAB.ProposalID, "approve A->B"); err != nil {
		t.Fatalf("approve A->B: %v", err)
	}
	if _, err := linkSvc.ApproveMergeBySharedOwner(ctx, shared, pBA.ProposalID, "cyclic B->A"); !errors.Is(err, ErrConflict) {
		t.Fatalf("P1-4: cyclic merge B->A must fail, got %v", err)
	}
	if _, err := linkSvc.FlagConflict(ctx, alice, eA.EntityID, "post-merge conflict"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-4: FlagConflict on merged entity must fail, got %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c1.CaseID, FromKind: "entity", FromID: eB.EntityID, ToKind: "entity", ToID: eC2.EntityID,
		RelationType: "cross-case", SourceRef: "src-1", ObservedAt: time.Now().UTC(),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P1-4: cross-Case LinkObjects must fail, got %v", err)
	}
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c1.CaseID, FromKind: "invented-kind", FromID: "x", ToKind: "entity", ToID: eB.EntityID,
		RelationType: "bad", SourceRef: "src-1", ObservedAt: time.Now().UTC(),
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-4: invalid FromKind must fail, got %v", err)
	}

	// P1-5: Hypothesis supported requires LIVE qualified evidence, LinkEvidence requires PermEvidenceRead, secret ToolCallRefs rejected!
	evDraftOnly, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "document", SourceID: "doc-u", Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	})
	h, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c1.CaseID, Statement: "H", ConfirmationCriteria: "C", RefutationCriteria: "R",
	})
	noEvRead := alice
	noEvRead.Permissions = []string{PermHypothesisManage}
	if _, err := hypSvc.LinkEvidence(ctx, noEvRead, h.HypothesisID, evDraftOnly.EvidenceID, "support", "probe"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("P1-5: LinkEvidence without PermEvidenceRead must fail, got %v", err)
	}
	_, _ = hypSvc.LinkEvidence(ctx, alice, h.HypothesisID, evDraftOnly.EvidenceID, "support", "unreviewed")
	if _, err := hypSvc.TransitionState(ctx, alice, h.HypothesisID, HypothesisSupported, "try bypass"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-5: unreviewed evidence must block HypothesisSupported, got %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c1.CaseID, Statement: "H", ConfirmationCriteria: "C", RefutationCriteria: "R",
		ToolCallRefs: []string{"tc-*"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-5: wildcard ToolCallRefs must fail, got %v", err)
	}

	// P1-6: SavedView blocks resurrecting revoked view, blocks "deny" secret smuggling, checks CAS.
	sv, _ := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "v-rev", Name: "V", Version: "v1", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	})
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "v-rev", ExpectedRevision: 99, Name: "V", Version: "v2", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("P1-6: SavedView CAS mismatch must fail, got %v", err)
	}
	_, _ = viewSvc.RevokeView(ctx, alice, sv.ViewID, "done")
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "v-rev", Name: "Resurrect", Version: "v2", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-6: resurrecting revoked SavedView must fail, got %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		Name: "Smuggle", Version: "v1", Fields: []SavedViewField{{Name: "secret", AccessDecision: "deny"}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-6: deny element on SaveView must fail, got %v", err)
	}

	// P1-7 & P2-1: Closed Case blocks all mutations; ArtifactMetadataPending & missing PermArtifactRead block CreateEvidence; double retire/withdraw rejected!
	artPend, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c1.CaseID, ArtifactType: "log", Origin: "o"})
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "artifact", SourceID: artPend.ArtifactID, Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-7: ArtifactMetadataPending must block CreateEvidence, got %v", err)
	}
	noArtRead := alice
	noArtRead.Permissions = []string{PermEvidenceManage}
	if _, err := evSvc.CreateEvidence(ctx, noArtRead, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "artifact", SourceID: artPend.ArtifactID, Origin: "o", AcquisitionMethod: "m", QualificationNote: "q",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("P1-7: missing PermArtifactRead must block CreateEvidence, got %v", err)
	}
	_, _ = artSvc.RetireArtifact(ctx, alice, artPend.ArtifactID, "retire")
	if _, err := artSvc.RetireArtifact(ctx, alice, artPend.ArtifactID, "retire twice"); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-1: double RetireArtifact must fail, got %v", err)
	}
	_, _, _ = evSvc.WithdrawEvidence(ctx, alice, evDraftOnly.EvidenceID, "withdraw")
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, evDraftOnly.EvidenceID, "withdraw twice"); !errors.Is(err, ErrConflict) {
		t.Fatalf("P2-1: double WithdrawEvidence must fail, got %v", err)
	}
	// Close c1 -> every mutation fails until reopened!
	_, _ = caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c1.CaseID, TargetState: CaseClosed, Rationale: "close"})
	if _, err := caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{CaseID: c1.CaseID, Objective: "O", Scope: "S", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-7: closed Case UpdateMetadata must fail, got %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c1.CaseID, Statement: "S", ConfirmationCriteria: "C", RefutationCriteria: "R"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-7: closed Case ProposeHypothesis must fail, got %v", err)
	}
	if _, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c1.CaseID, ArtifactType: "log"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-7: closed Case RegisterArtifact must fail, got %v", err)
	}
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c1.CaseID, Title: "T", Summary: "S", SupportingEvidenceIDs: []string{ev.EvidenceID}}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("P1-7: closed Case AuthorFinding must fail, got %v", err)
	}

	// P1-8: CorrelationID secret/wildcard, bidi runes rejected.
	badCorr := alice
	badCorr.CorrelationID = "corr-*"
	if _, err := caseSvc.CreateCase(ctx, badCorr, CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-8: wildcard CorrelationID must fail, got %v", err)
	}
	if _, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "T\u202e", Objective: "O", Scope: "S"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("P1-8: bidi rune must fail, got %v", err)
	}

	// P1-9: Truncated empty file & unknown JSON field fail closed.
	emptySnap := filepath.Join(t.TempDir(), "truncated.json")
	_ = os.WriteFile(emptySnap, []byte("   "), 0o600)
	if _, err := NewFileInvestigateCaseStore(emptySnap); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("P1-9: truncated empty snapshot must fail closed, got %v", err)
	}
	unkSnap := filepath.Join(t.TempDir(), "unk.json")
	_ = os.WriteFile(unkSnap, []byte(`{"schema_version":1,"extra_field":true}`), 0o600)
	if _, err := NewFileInvestigateCaseStore(unkSnap); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("P1-9: unknown JSON field must fail closed, got %v", err)
	}

	// P2-1: Cross-environment CanonicalCaseQueueResolver returns Exists:false (zero existence oracle).
	stagingCaller := alice
	stagingCaller.EnvironmentRef = "staging"
	stagingCaller.AuthorizedEnvironments = []string{"staging"}
	crossEnvRes := &CanonicalCaseQueueResolver{Store: store, Caller: stagingCaller}
	if rc, _ := crossEnvRes.ResolveCase(ctx, "tenant-a", c1.CaseID); rc.Exists || rc.Allowed {
		t.Fatalf("P2-1: cross-env ResolveCase must not leak Exists=true: %+v", rc)
	}
	if rf, _ := crossEnvRes.ResolveFinding(ctx, "tenant-a", c1.CaseID, fnd.FindingID); rf.Exists || rf.Allowed {
		t.Fatalf("P2-1: cross-env ResolveFinding must not leak Exists=true: %+v", rf)
	}
	if rv, _ := crossEnvRes.ResolveSavedView(ctx, "tenant-a", sv.ViewID, "v1"); rv.Exists || rv.Allowed {
		t.Fatalf("P2-1: cross-env ResolveSavedView must not leak Exists=true: %+v", rv)
	}
}

func TestL2Round1SnapshotIntegrityAndLinkKinds(t *testing.T) {
	ctx := context.Background()
	pol := allowAllClass2{}
	alice := fullCaller("alice")
	bob := fullCaller("bob")

	// 1. Snapshot integrity: trailing data, duplicate IDs across all 9 collections, invalid notification, directory target.
	dupPayloads := []string{
		`{"schema_version":1}{"extra":true}`,
		`{"schema_version":1,"cases":[{"case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"open","revision":1},{"case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"open","revision":1}]}`,
		`{"schema_version":1,"saved_views":[{"view_id":"v1","tenant_ref":"t","environment_ref":"prod","version":"v1","revision":1},{"view_id":"v1","tenant_ref":"t","environment_ref":"prod","version":"v1","revision":1}]}`,
		`{"schema_version":1,"hypotheses":[{"hypothesis_id":"h1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"proposed","revision":1},{"hypothesis_id":"h1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"proposed","revision":1}]}`,
		`{"schema_version":1,"entities":[{"entity_id":"e1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"candidate","revision":1},{"entity_id":"e1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"candidate","revision":1}]}`,
		`{"schema_version":1,"object_links":[{"link_id":"l1","case_id":"c1","tenant_ref":"t","environment_ref":"prod"},{"link_id":"l1","case_id":"c1","tenant_ref":"t","environment_ref":"prod"}]}`,
		`{"schema_version":1,"merge_proposals":[{"proposal_id":"m1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","silent_merge_denied":true},{"proposal_id":"m1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","silent_merge_denied":true}]}`,
		`{"schema_version":1,"artifacts":[{"artifact_id":"a1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"available","revision":1},{"artifact_id":"a1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"available","revision":1}]}`,
		`{"schema_version":1,"evidence":[{"evidence_id":"ev1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"draft","qualification_state":"unreviewed","revision":1},{"evidence_id":"ev1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"draft","qualification_state":"unreviewed","revision":1}]}`,
		`{"schema_version":1,"findings":[{"finding_id":"f1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"draft","revision":1},{"finding_id":"f1","case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"draft","revision":1}]}`,
		`{"schema_version":1,"notifications":[{"notification_id":"n1","tenant_ref":"","environment_ref":"prod","finding_id":"f1"}]}`,
	}
	for i, payload := range dupPayloads {
		p := filepath.Join(t.TempDir(), fmt.Sprintf("dup-%d.json", i))
		_ = os.WriteFile(p, []byte(payload), 0o600)
		if _, err := NewFileInvestigateCaseStore(p); !errors.Is(err, ErrStoreInvalid) {
			t.Fatalf("payload %d must fail closed, got %v", i, err)
		}
	}
	if _, err := NewFileInvestigateCaseStore(t.TempDir()); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("directory snapshot path must fail closed, got %v", err)
	}
	overPath := filepath.Join(t.TempDir(), "oversize.json")
	_ = os.WriteFile(overPath, make([]byte, maxCaseStoreBytes+16), 0o600)
	if _, err := NewFileInvestigateCaseStore(overPath); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("oversized snapshot must fail closed, got %v", err)
	}

	// 2. LinkObjects ownership across case, artifact, hypothesis, finding (same-Case allowed, cross-Case/missing denied).
	store, err := NewFileInvestigateCaseStore(filepath.Join(t.TempDir(), "cases.json"))
	if err != nil {
		t.Fatalf("NewFileInvestigateCaseStore: %v", err)
	}
	caseSvc, _ := NewCaseService(store, pol, nil)
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	viewSvc, _ := NewSavedViewService(store, pol)
	hypSvc, _ := NewHypothesisService(store, pol)
	linkSvc, _ := NewObjectLinkService(store, pol)
	artSvc, _ := NewArtifactService(store, pol)
	evSvc, _ := NewEvidenceService(store, pol)
	fndSvc, _ := NewFindingService(store, pol)

	c1, _ := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "C1", Objective: "O", Scope: "S"})
	c2, _ := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "C2", Objective: "O", Scope: "S"})
	hyp, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c1.CaseID, Statement: "S", ConfirmationCriteria: "C", RefutationCriteria: "R"})
	art, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c1.CaseID, ArtifactType: "log", Origin: "o", AcquisitionMethod: "m", Restricted: true})
	ev, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: c1.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID, Origin: "o", AcquisitionMethod: "m", QualificationNote: "q"})
	dim := DimensionAssessment{Rating: "high", Rationale: "verified"}
	qRes, _ := evSvc.ReviewAndQualify(ctx, alice, QualifyEvidenceRequest{EvidenceID: ev.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim})
	ev = qRes.Evidence
	fnd, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c1.CaseID, Title: "F", Summary: "S", SupportingEvidenceIDs: []string{ev.EvidenceID}})

	now := time.Now().UTC()
	for _, pair := range [][4]string{
		{"case", c1.CaseID, "artifact", art.ArtifactID},
		{"hypothesis", hyp.HypothesisID, "finding", fnd.FindingID},
	} {
		if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
			CaseID: c1.CaseID, FromKind: pair[0], FromID: pair[1], ToKind: pair[2], ToID: pair[3],
			RelationType: "relates", SourceRef: "src-1", ObservedAt: now,
		}); err != nil {
			t.Fatalf("same-Case LinkObjects %v failed: %v", pair, err)
		}
	}
	for _, bad := range [][4]string{
		{"case", c2.CaseID, "artifact", art.ArtifactID},
		{"artifact", "missing", "case", c1.CaseID},
		{"hypothesis", "missing", "case", c1.CaseID},
		{"finding", "missing", "case", c1.CaseID},
		{"evidence", "missing", "case", c1.CaseID},
	} {
		if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
			CaseID: c1.CaseID, FromKind: bad[0], FromID: bad[1], ToKind: bad[2], ToID: bad[3],
			RelationType: "relates", SourceRef: "src-1", ObservedAt: now,
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for bad LinkObjects %v, got %v", bad, err)
		}
	}

	// 3. SavedView negative filters/sort/CAS revision mismatch.
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{Name: "BadF", Version: "v1", Filters: []SavedViewFilter{{Field: "status", Values: []string{"open"}, AccessDecision: "deny"}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("deny filter must fail, got %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{Name: "BadV", Version: "v1", Filters: []SavedViewFilter{{Field: "status", Values: []string{"\u202e"}, AccessDecision: "allow"}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unsafe filter value must fail, got %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{Name: "BadS", Version: "v1", Sort: []SavedViewSort{{Field: "updated_at", Direction: "asc", AccessDecision: "deny"}}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("deny sort must fail, got %v", err)
	}
	sv, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{ViewID: "sv-cas", Name: "CAS", Version: "v1", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}}})
	if err != nil {
		t.Fatalf("SaveView CAS: %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{ViewID: sv.ViewID, ExpectedRevision: 99, Name: "CAS2", Version: "v2", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on CAS revision mismatch, got %v", err)
	}

	// 4. AcceptHuntPromotion limitations/contributors, AcceptEventSearchLink bad ref, Hypothesis negative edges, Findings AI-agent SoD.
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "p-lim", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "h1",
		SourceHuntState: hunt.HuntStateCompleted, Question: "Q", Scope: "S", Summary: "s",
		Limitations: []string{""}, SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q1"}},
	}, "T"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty limitation must fail, got %v", err)
	}
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "p-con", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "h1",
		SourceHuntState: hunt.HuntStateCompleted, Question: "Q", Scope: "S", Summary: "s",
		ContributorRefs: []string{"bad*actor"}, SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q1"}},
	}, "T"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard contributor must fail, got %v", err)
	}
	if _, err := caseSvc.AcceptEventSearchLink(ctx, alice, c1.Revision, &search.CaseResultLinkDraft{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: c1.CaseID, Rationale: "r",
		SelectedResults: []search.ResultReference{{Source: "src-*", Ref: "ev-1"}},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard source ref in search link must fail, got %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c1.CaseID, Statement: "S", ConfirmationCriteria: "C", RefutationCriteria: "R",
		ToolCallRefs: []string{"bad*tool"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard tool call ref must fail, got %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, hyp.HypothesisID, "missing-ev", "support", "r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing evidence in LinkEvidence must fail, got %v", err)
	}
	fndAI, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c1.CaseID, Title: "AI", Summary: "S", SupportingEvidenceIDs: []string{ev.EvidenceID},
		AIProposed: true, AgentRef: bob.ActorRef, AgentVersion: "v1",
	})
	if err != nil {
		t.Fatalf("AuthorFinding AI: %v", err)
	}
	fndAI, err = fndSvc.SubmitForReview(ctx, alice, fndAI.FindingID, "review")
	if err != nil {
		t.Fatalf("SubmitForReview AI: %v", err)
	}
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fndAI.FindingID, ReviewMethod: "peer-review", Rationale: "self-approve ai"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("P1-3: AI agent actor approving own AI finding must fail SoD, got %v", err)
	}
	// Verify NotificationForFinding tenant/env isolation.
	if len(store.NotificationsForFinding("tenant-b", "prod", fnd.FindingID)) != 0 {
		t.Fatal("cross-tenant notifications must be empty")
	}
}

func TestCodexPR257Regressions_EvidenceSourceAndHuntPromotion(t *testing.T) {
	ctx := context.Background()
	pol := allowAllClass2{}
	alice := fullCaller("alice")
	bob := fullCaller("bob")
	dim := DimensionAssessment{Rating: "high", Rationale: "verified"}

	storePath := filepath.Join(t.TempDir(), "codex-reg.json")
	store, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	caseSvc, _ := NewCaseService(store, pol, nil)
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	artSvc, _ := NewArtifactService(store, pol)
	evSvcNoRes, _ := NewEvidenceService(store, pol)
	srcRes := &stubEvidenceSourceResolver{sources: map[string]ResolvedEvidenceSource{
		"tenant-a|prod|document|doc-avail":   {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
		"tenant-a|prod|document|doc-unavail": {Exists: true, Allowed: true, Available: false, TenantRef: "tenant-a", EnvironmentRef: "prod"},
		"tenant-a|prod|result|res-denied":    {Exists: true, Allowed: false, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
	}}
	evSvc, _ := NewEvidenceService(store, pol)
	evSvc.WithSourceResolver(srcRes)
	fndSvc, _ := NewFindingService(store, pol)
	fndSvc.WithSourceResolver(srcRes)

	c1, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "C1", Objective: "O", Scope: "S"})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}

	// Codex P1: Nil resolver fails closed for non-artifact Evidence.
	if _, err := evSvcNoRes.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "document", SourceID: "doc-avail", Origin: "doc:doc-avail", AcquisitionMethod: "upload", QualificationNote: "n",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Codex P1: nil source resolver must reject non-artifact CreateEvidence, got %v", err)
	}
	// Codex P1: Nonexistent or unauthorized non-artifact source fails closed on CreateEvidence.
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "telemetry-event", SourceID: "ev-fabricated", Origin: "event:src-edr@ev-fabricated", AcquisitionMethod: "pull", QualificationNote: "n",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Codex P1: nonexistent non-artifact source must fail closed, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "result", SourceID: "res-denied", Origin: "result:res-denied", AcquisitionMethod: "pull", QualificationNote: "n",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Codex P1: unauthorized non-artifact source must fail closed, got %v", err)
	}
	// Codex P1: Unavailable source may ONLY remain candidate/draft and CANNOT be qualified!
	evUnavail, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "document", SourceID: "doc-unavail", Origin: "doc:doc-unavail", AcquisitionMethod: "ref", QualificationNote: "pending source",
	})
	if err != nil || evUnavail.State != EvidenceDraft || evUnavail.QualificationState != QualUnreviewed {
		t.Fatalf("Codex P1: authorized unavailable source should create draft candidate: %+v err=%v", evUnavail, err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evUnavail.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("Codex P1: unavailable source must be blocked from QualQualified, got %v", err)
	}
	// Codex P1: Non-artifact source that becomes unavailable OR revoked AFTER qualification blocks ConfirmFinding!
	evDoc, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c1.CaseID, SourceKind: "document", SourceID: "doc-avail", Origin: "doc:doc-avail", AcquisitionMethod: "ref", QualificationNote: "ok",
	})
	if err != nil {
		t.Fatalf("CreateEvidence doc-avail: %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evDoc.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	}); err != nil {
		t.Fatalf("ReviewAndQualify doc-avail: %v", err)
	}
	fDoc, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c1.CaseID, Title: "Doc Finding", Summary: "S", SupportingEvidenceIDs: []string{evDoc.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}
	fDoc, _ = fndSvc.SubmitForReview(ctx, alice, fDoc.FindingID, "review")
	// Mark source unavailable -> ConfirmFinding must fail!
	srcRes.sources["tenant-a|prod|document|doc-avail"] = ResolvedEvidenceSource{Exists: true, Allowed: true, Available: false, TenantRef: "tenant-a", EnvironmentRef: "prod"}
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fDoc.FindingID, ReviewMethod: "peer", Rationale: "check"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("Codex P1: unavailable supporting source must block ConfirmFinding, got %v", err)
	}
	// Mark source unauthorized -> ConfirmFinding must fail with ErrUnauthorized!
	srcRes.sources["tenant-a|prod|document|doc-avail"] = ResolvedEvidenceSource{Exists: true, Allowed: false, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"}
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fDoc.FindingID, ReviewMethod: "peer", Rationale: "check"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Codex P1: revoked supporting source must block ConfirmFinding, got %v", err)
	}
	// Restore source availability -> ConfirmFinding succeeds!
	srcRes.sources["tenant-a|prod|document|doc-avail"] = ResolvedEvidenceSource{Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"}
	if fConf, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fDoc.FindingID, ReviewMethod: "peer", Rationale: "verified"}); err != nil || fConf.State != FindingConfirmed {
		t.Fatalf("ConfirmFinding after restore: %+v err=%v", fConf, err)
	}
	// Artifact retired AFTER qualification also blocks ConfirmFinding & re-qualification!
	art, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c1.CaseID, ArtifactType: "log", Origin: "edr", AcquisitionMethod: "pull", Restricted: true})
	evArt, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: c1.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID, Origin: "edr", AcquisitionMethod: "pull", QualificationNote: "ok"})
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{EvidenceID: evArt.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim})
	fArt, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c1.CaseID, Title: "Art Finding", Summary: "S", SupportingEvidenceIDs: []string{evArt.EvidenceID}})
	fArt, _ = fndSvc.SubmitForReview(ctx, alice, fArt.FindingID, "review")
	_, _ = artSvc.RetireArtifact(ctx, alice, art.ArtifactID, "retired")
	if _, err := fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fArt.FindingID, ReviewMethod: "peer", Rationale: "retired art"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("retired backing artifact must block ConfirmFinding, got %v", err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{EvidenceID: evArt.EvidenceID, TargetQualification: QualReviewComplete, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("retired backing artifact must block ReviewAndQualify, got %v", err)
	}

	// Codex P2-1 & P2-2: Hunt promotion persists SelectedReferences & verified telemetry SourceRef across disk reload!
	promCase, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-persist", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-9", SourceHuntState: hunt.HuntStateCompleted,
		Question: "Lateral?", Scope: "net", Summary: "confirmed dns+query",
		SelectedReferences: []hunt.Reference{
			{Kind: hunt.ReferenceQuery, ID: "q-dns", QueryRef: "q-dns", State: hunt.ReferenceAvailable, Version: "v3", ProvenanceRef: "ast-1"},
			{Kind: hunt.ReferenceSearchJob, ID: "job-dns", State: hunt.ReferenceAvailable, Version: "v3"},
		},
		SelectedEventRefs: []string{"ev-dns-9"},
		SelectedEvents:    []hunt.PromotedEventRef{{EventRef: "ev-dns-9", SourceRef: "src-dns", JobID: "job-dns", RunID: "run-9", QueryVersion: "v3"}},
	}, "Persisted Hunt Case")
	if err != nil {
		t.Fatalf("AcceptHuntPromotion persist: %v", err)
	}
	reloaded, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	got, ok := reloaded.GetCase("tenant-a", promCase.CaseID)
	if !ok || len(got.HuntLinks) != 1 || len(got.HuntLinks[0].SelectedReferences) != 2 ||
		got.HuntLinks[0].SelectedReferences[0].Kind != string(hunt.ReferenceQuery) ||
		got.HuntLinks[0].SelectedReferences[0].Version != "v3" ||
		len(got.EventLinks) != 1 || got.EventLinks[0].SourceRef != "src-dns" || got.EventLinks[0].RunID != "run-9" {
		t.Fatalf("Codex P2-1/P2-2 reload lost hunt promotion provenance: %+v", got)
	}
	// Reject mismatched SelectedEvents vs SelectedEventRefs and invalid SelectedReferences.
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-mismatch", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-9", SourceHuntState: hunt.HuntStateCompleted, Question: "Q", Scope: "S", Summary: "s",
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q-1"}},
		SelectedEventRefs:  []string{"ev-a"}, SelectedEvents: []hunt.PromotedEventRef{{EventRef: "ev-b", SourceRef: "src-dns"}},
	}, "Mismatch"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("mismatched SelectedEvents must fail, got %v", err)
	}
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "prom-badref", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-9", SourceHuntState: hunt.HuntStateCompleted, Question: "Q", Scope: "S", Summary: "s",
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q-*"}},
	}, "BadRef"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard SelectedReference ID must fail, got %v", err)
	}
	// Corrupt promoted hunt reference on snapshot fails closed on load.
	badSnap := filepath.Join(t.TempDir(), "bad-huntref.json")
	_ = os.WriteFile(badSnap, []byte(`{"schema_version":1,"cases":[{"case_id":"c1","tenant_ref":"t","environment_ref":"prod","state":"open","revision":1,"hunt_links":[{"promotion_id":"p1","hunt_id":"h1","selected_references":[{"kind":"query","id":"bad*id"}]}]}]}`), 0o600)
	if _, err := NewFileInvestigateCaseStore(badSnap); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("corrupt promoted hunt ref must fail closed, got %v", err)
	}
}
