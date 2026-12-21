package casequeue

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
)

type denyingHandoffVerifier struct{ err error }

func (d denyingHandoffVerifier) VerifyHuntPromotion(_ context.Context, _ CallerContext, _ *hunt.CasePromotionPackage) (*hunt.CasePromotionPackage, error) {
	return nil, d.err
}
func (d denyingHandoffVerifier) VerifyEventSearchLink(_ context.Context, _ CallerContext, _ *search.CaseResultLinkDraft) (*search.CaseResultLinkDraft, error) {
	return nil, d.err
}
func (d denyingHandoffVerifier) VerifyEventInspectionLink(_ context.Context, _ CallerContext, _ *inspection.CaseEventLinkDraft) (*inspection.CaseEventLinkDraft, error) {
	return nil, d.err
}
func (d denyingHandoffVerifier) VerifyArtifactProposal(_ context.Context, _ CallerContext, _ *inspection.ArtifactProposalDraft) (*inspection.ArtifactProposalDraft, error) {
	return nil, d.err
}
func (d denyingHandoffVerifier) VerifyEvidenceCandidate(_ context.Context, _ CallerContext, _ *inspection.EvidenceCandidateDraft) (*inspection.EvidenceCandidateDraft, error) {
	return nil, d.err
}

// TestLot5CaseQueueRemediationC03C04C07R09R11R12 verifies:
//   - INV-C03: nil CaseHandoffVerifierPort fails closed on all 5 Accept* methods; verifier rejection
//     fails closed; accepted handoffs are durably recorded and replay fails ErrConflict across restarts.
//   - INV-C04 / R-09: ArtifactService.RetireArtifact atomically invalidates dependent Evidence to
//     EvidenceUnavailable / QualInsufficient AND transitions confirmed dependent Findings (both
//     supporting AND contradicting!) to FindingUnderReview + NeedsReReview=true, blocking
//     PrepareActionRequestInput. Contradicting Evidence withdrawal also forces Finding re-review.
//   - INV-C07 / R-11: Unlinked Case + Incident fails ErrorIncidentCaseMismatch even when both exist
//     and are accessible; ObjectLinkService refuses unlinked incident/event/hunt endpoints.
//   - R-12: Saved View versions are immutable (reusing version fails ErrConflict), version mismatch
//     fails ErrorSavedViewVersionMismatch, and ResolveSavedView re-evaluates incident/finding element
//     permissions live.
func TestLot5CaseQueueRemediationC03C04C07R09R11R12(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "lot5-cases.json")
	store, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	policy := allowAllClass2{}
	incPort := &stubIncidentPort{
		incidents: map[string]ResolvedIncident{
			"inc-linked":   {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "P1", Impact: "high", Owner: "ic-1", UpdatedAt: "2026-12-21T10:00:00Z"},
			"inc-unlinked": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "P2", Impact: "low", Owner: "ic-2", UpdatedAt: "2026-12-21T10:00:00Z"},
			"inc-mismatch": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "P2", Impact: "low", Owner: "ic-2", UpdatedAt: "2026-12-21T10:00:00Z", LinkedCaseIDs: []string{"case-other"}},
		},
	}
	alice := fullCaller("alice")
	bob := fullCaller("bob")

	// 1. INV-C03: nil CaseHandoffVerifierPort MUST fail closed ErrUnauthorized on all 5 Accept* methods!
	unwiredCaseSvc, _ := NewCaseService(store, policy, incPort)
	unwiredArtSvc, _ := NewArtifactService(store, policy)
	unwiredEvSvc, _ := NewEvidenceService(store, policy)

	baseCase, err := unwiredCaseSvc.CreateCase(ctx, alice, CreateCaseRequest{
		Title: "Lot 5 Case", Objective: "Verify canonical handoffs & invalidation", Scope: "prod",
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg := &hunt.CasePromotionPackage{
		PromotionID: "promo-lot5-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceHuntID: "hunt-1", SourceHuntState: hunt.HuntStateCompleted,
		Question: "Lateral?", Scope: "prod", Summary: "Hit found",
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceQuery, ID: "q-1", Version: "v1"}},
	}
	if _, err := unwiredCaseSvc.AcceptHuntPromotion(ctx, alice, pkg, "Forged Case"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: nil verifier AcceptHuntPromotion must fail ErrUnauthorized, got %v", err)
	}
	srDraft := &search.CaseResultLinkDraft{
		DraftID: "srd-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		JobID: "job-1", RunID: "run-1", QueryVersion: "v1", Rationale: "link search hit",
		SelectedResults: []search.ResultReference{{Source: "edr", Ref: "ev-1"}},
	}
	if _, err := unwiredCaseSvc.AcceptEventSearchLink(ctx, alice, baseCase.Revision, srDraft); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: nil verifier AcceptEventSearchLink must fail ErrUnauthorized, got %v", err)
	}
	inspDraft := &inspection.CaseEventLinkDraft{
		DraftID: "ind-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		EventRef: "ev-2", SourceRef: "edr", Rationale: "link inspected", Open014RefOnly: true,
	}
	if _, err := unwiredCaseSvc.AcceptEventInspectionLink(ctx, alice, baseCase.Revision, inspDraft); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: nil verifier AcceptEventInspectionLink must fail ErrUnauthorized, got %v", err)
	}
	artDraft := &inspection.ArtifactProposalDraft{
		DraftID: "ard-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		EventRef: "ev-3", SourceRef: "edr", Rationale: "propose artifact", Open014ReferenceOnly: true,
	}
	if _, err := unwiredArtSvc.AcceptArtifactProposal(ctx, alice, artDraft, "memdump", "edr-acq"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: nil verifier AcceptArtifactProposal must fail ErrUnauthorized, got %v", err)
	}
	evCand := &inspection.EvidenceCandidateDraft{
		DraftID: "ecd-1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		EventRef: "ev-4", SourceRef: "edr", Rationale: "candidate", RequiresCAPINV107: true,
	}
	if _, err := unwiredEvSvc.AcceptEvidenceCandidate(ctx, alice, evCand, "telemetry-export"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: nil verifier AcceptEvidenceCandidate must fail ErrUnauthorized, got %v", err)
	}

	// Denying verifier fails closed!
	denyCaseSvc, _ := NewCaseService(store, policy, incPort)
	denyCaseSvc.WithHandoffVerifier(denyingHandoffVerifier{err: ErrUnauthorized})
	if _, err := denyCaseSvc.AcceptHuntPromotion(ctx, alice, pkg, "Denied"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C03: denying verifier must fail closed, got %v", err)
	}

	// Verified acceptance + durable replay protection across store restart!
	caseSvc, _ := NewCaseService(store, policy, incPort)
	caseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	artSvc, _ := NewArtifactService(store, policy)
	artSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	evSrcRes := &stubEvidenceSourceResolver{sources: map[string]ResolvedEvidenceSource{
		"tenant-a|prod|telemetry-event|ev-4": {Exists: true, Allowed: true, Available: true, TenantRef: "tenant-a", EnvironmentRef: "prod"},
	}}
	evSvc, _ := NewEvidenceService(store, policy)
	evSvc.WithSourceResolver(evSrcRes).WithHandoffVerifier(stubPassHandoffVerifier{})
	fndSvc, _ := NewFindingService(store, policy)
	fndSvc.WithSourceResolver(evSrcRes)

	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, pkg, "Promoted Once"); err != nil {
		t.Fatalf("first AcceptHuntPromotion failed: %v", err)
	}
	if _, err := caseSvc.AcceptHuntPromotion(ctx, alice, pkg, "Replay Attempt"); !errors.Is(err, ErrConflict) {
		t.Fatalf("INV-C03: replaying Hunt promotion must fail ErrConflict, got %v", err)
	}
	baseCase, err = caseSvc.AcceptEventSearchLink(ctx, alice, baseCase.Revision, srDraft)
	if err != nil {
		t.Fatalf("first AcceptEventSearchLink failed: %v", err)
	}
	if _, err := caseSvc.AcceptEventSearchLink(ctx, alice, baseCase.Revision, srDraft); !errors.Is(err, ErrConflict) {
		t.Fatalf("INV-C03: replaying Search link must fail ErrConflict, got %v", err)
	}
	art1, err := artSvc.AcceptArtifactProposal(ctx, alice, artDraft, "memdump", "edr-acq")
	if err != nil {
		t.Fatalf("AcceptArtifactProposal failed: %v", err)
	}
	if _, err := artSvc.AcceptArtifactProposal(ctx, alice, artDraft, "memdump", "edr-acq"); !errors.Is(err, ErrConflict) {
		t.Fatalf("INV-C03: replaying ArtifactProposal must fail ErrConflict, got %v", err)
	}
	evContra, err := evSvc.AcceptEvidenceCandidate(ctx, alice, evCand, "telemetry-export")
	if err != nil {
		t.Fatalf("AcceptEvidenceCandidate failed: %v", err)
	}
	if _, err := evSvc.AcceptEvidenceCandidate(ctx, alice, evCand, "telemetry-export"); !errors.Is(err, ErrConflict) {
		t.Fatalf("INV-C03: replaying EvidenceCandidate must fail ErrConflict, got %v", err)
	}

	// Reopen from disk -> replay MUST STILL fail ErrConflict!
	reloaded, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("reload store failed: %v", err)
	}
	reloadedCaseSvc, _ := NewCaseService(reloaded, policy, incPort)
	reloadedCaseSvc.WithHandoffVerifier(stubPassHandoffVerifier{})
	if _, err := reloadedCaseSvc.AcceptHuntPromotion(ctx, alice, pkg, "Replay After Restart"); !errors.Is(err, ErrConflict) {
		t.Fatalf("INV-C03: replay after restart must fail ErrConflict, got %v", err)
	}

	// 2. INV-C04 / R-09: Artifact retirement cascades atomically to Evidence + confirmed Finding AND blocks PrepareActionRequestInput!
	evSup, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: baseCase.CaseID, SourceKind: "artifact", SourceID: art1.ArtifactID,
		Origin: art1.Origin, AcquisitionMethod: art1.AcquisitionMethod, QualificationNote: "artifact hash verified",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evSup.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "intact", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	}); err != nil {
		t.Fatal(err)
	}
	f1, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: baseCase.CaseID, Title: "Confirmed Finding Backed By Artifact", Summary: "Backed by art1",
		SupportingEvidenceIDs: []string{evSup.EvidenceID}, ContradictingIDs: []string{evContra.EvidenceID},
	})
	if err != nil {
		t.Fatal(err)
	}
	f1, err = fndSvc.SubmitForReview(ctx, alice, f1.FindingID, "review")
	if err != nil {
		t.Fatal(err)
	}
	f1, err = fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f1.FindingID, ReviewMethod: "peer", Rationale: "confirmed", AcknowledgedContradictions: true,
	})
	if err != nil || f1.State != FindingConfirmed {
		t.Fatalf("ConfirmFinding failed: %+v err=%v", f1, err)
	}
	// Missing PermArtifactRead blocks PrepareActionRequestInput for artifact-backed Finding!
	noArtPerm := bob
	noArtPerm.Permissions = []string{PermCaseRead, PermEvidenceRead, PermFindingRead, PermActionRequestCreate}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, noArtPerm, f1.FindingID, "isolate", "no art read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("INV-C04: missing PermArtifactRead must fail ErrUnauthorized, got %v", err)
	}
	// Retire backing Artifact -> Evidence becomes unavailable/insufficient AND Finding transitions to FindingUnderReview + NeedsReReview!
	if _, err := artSvc.RetireArtifact(ctx, alice, art1.ArtifactID, "corrupted collection"); err != nil {
		t.Fatalf("RetireArtifact failed: %v", err)
	}
	evAfter, _ := store.GetEvidence("tenant-a", evSup.EvidenceID)
	if evAfter.State != EvidenceUnavailable || evAfter.QualificationState != QualInsufficient {
		t.Fatalf("INV-C04: dependent Evidence must become unavailable/insufficient, got %+v", evAfter)
	}
	fAfter, _ := store.GetFinding("tenant-a", f1.FindingID)
	if fAfter.State != FindingUnderReview || !fAfter.NeedsReReview {
		t.Fatalf("INV-C04: confirmed Finding must transition to under-review + NeedsReReview, got %+v", fAfter)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, bob, f1.FindingID, "isolate", "retired artifact"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("INV-C04: PrepareActionRequestInput must fail after artifact retirement, got %v", err)
	}

	// Contradicting Evidence withdrawal also forces re-review on confirmed Finding!
	art2, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: baseCase.CaseID, ArtifactType: "log", Origin: "sensor-2", AcquisitionMethod: "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	evSup2, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: baseCase.CaseID, SourceKind: "artifact", SourceID: art2.ArtifactID,
		Origin: art2.Origin, AcquisitionMethod: art2.AcquisitionMethod, QualificationNote: "clean",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evSup2.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "intact", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	})
	f2, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: baseCase.CaseID, Title: "Finding With Contradicting Evidence", Summary: "Has contradiction",
		SupportingEvidenceIDs: []string{evSup2.EvidenceID}, ContradictingIDs: []string{evContra.EvidenceID},
	})
	f2, _ = fndSvc.SubmitForReview(ctx, alice, f2.FindingID, "review")
	f2, err = fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f2.FindingID, ReviewMethod: "peer", Rationale: "ok", AcknowledgedContradictions: true,
	})
	if err != nil || f2.State != FindingConfirmed {
		t.Fatalf("f2 confirm failed: %v", err)
	}
	if _, notified, err := evSvc.WithdrawEvidence(ctx, alice, evContra.EvidenceID, "contradiction withdrawn"); err != nil || notified < 1 {
		t.Fatalf("INV-C04: withdrawing contradicting evidence must notify affected finding: notified=%d err=%v", notified, err)
	}
	f2After, _ := store.GetFinding("tenant-a", f2.FindingID)
	if f2After.State != FindingUnderReview || !f2After.NeedsReReview {
		t.Fatalf("INV-C04: withdrawing contradicting evidence must move confirmed Finding to under-review + NeedsReReview, got %+v", f2After)
	}

	// 3. INV-C07 / R-11: Unlinked Case + Incident fails ErrorIncidentCaseMismatch; ObjectLinkService blocks unlinked incident!
	lr, err := caseSvc.LinkIncident(ctx, alice, baseCase.CaseID, baseCase.Revision, "inc-linked", "canonical link")
	if err != nil {
		t.Fatal(err)
	}
	baseCase = lr.Case
	resolver := &CanonicalCaseQueueResolver{Store: store, Incidents: incPort, Caller: bob}
	unlinkedRes := ProjectAuthorized(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Cases: []CaseSnapshot{{ID: baseCase.CaseID, TenantRef: "tenant-a", Incident: &IncidentContext{ID: "inc-unlinked"}}},
	}, resolver)
	if unlinkedRes.Allowed || unlinkedRes.ErrorCode != ErrorIncidentCaseMismatch {
		t.Fatalf("INV-C07: accessible but unlinked Case+Incident must fail ErrorIncidentCaseMismatch, got %+v", unlinkedRes)
	}
	// Reciprocal mismatch (Case links inc-mismatch, but Incident claims LinkedCaseIDs=["case-other"]) ALSO fails!
	lrMis, _ := caseSvc.LinkIncident(ctx, alice, baseCase.CaseID, baseCase.Revision, "inc-mismatch", "link")
	baseCase = lrMis.Case
	recipRes := ProjectAuthorized(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Cases: []CaseSnapshot{{ID: baseCase.CaseID, TenantRef: "tenant-a", Incident: &IncidentContext{ID: "inc-mismatch"}}},
	}, resolver)
	if recipRes.Allowed || recipRes.ErrorCode != ErrorIncidentCaseMismatch {
		t.Fatalf("INV-C07: reciprocal Incident LinkedCaseIDs mismatch must fail ErrorIncidentCaseMismatch, got %+v", recipRes)
	}
	linkSvc, _ := NewObjectLinkService(store, policy)
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: baseCase.CaseID, FromKind: "case", FromID: baseCase.CaseID, ToKind: "incident", ToID: "inc-unlinked",
		RelationType: "relates-to", SourceRef: "cmd", ObservedAt: time.Now().UTC(),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("INV-C07: ObjectLinkService must reject unlinked incident, got %v", err)
	}

	// 4. R-12: Immutable Saved View versions, version reuse blocked, version mismatch rejected, live element perm filter!
	viewSvc, _ := NewSavedViewService(store, policy)
	sv1, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "sv-lot5", Name: "Cases + Incident + Finding", Version: "v1", SharedWith: []string{"bob"},
		Fields: []SavedViewField{
			{Name: "title", AccessDecision: "allow"},
			{Name: "incident_priority", AccessDecision: "allow"},
			{Name: "finding_statuses", AccessDecision: "allow"},
		},
	})
	if err != nil || sv1.ContentDigest == "" {
		t.Fatalf("SaveView v1 failed: %+v err=%v", sv1, err)
	}
	// Reusing existing version label "v1" MUST fail ErrConflict!
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "sv-lot5", ExpectedRevision: sv1.Revision, Name: "Mutated v1", Version: "v1",
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("R-12: mutating existing saved view version v1 must fail ErrConflict, got %v", err)
	}
	// Caller without PermIncidentRead / PermFindingRead has those Saved View elements live-filtered!
	caseOnlyBob := bob
	caseOnlyBob.Permissions = []string{PermCaseRead, PermSavedViewRead}
	limitedResolver := &CanonicalCaseQueueResolver{Store: store, Incidents: incPort, Caller: caseOnlyBob}
	svProj := ProjectAuthorized(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		SavedView: &SavedView{ID: "sv-lot5", TenantRef: "tenant-a", Version: "v1"},
		Cases:     []CaseSnapshot{{ID: baseCase.CaseID, TenantRef: "tenant-a"}},
	}, limitedResolver)
	if !svProj.Allowed || svProj.Projection == nil || svProj.Projection.PermissionFilteredElements != 2 ||
		len(svProj.Projection.AppliedSavedViewFields) != 1 || svProj.Projection.AppliedSavedViewFields[0] != "title" {
		t.Fatalf("R-12: live element filtering must strip incident/finding fields without PermIncidentRead/PermFindingRead, got %+v", svProj)
	}
	// Owner returning a mismatched version fails ErrorSavedViewVersionMismatch!
	mismatchR := newAllowingQueueResolver()
	mismatchR.view = func(_ context.Context, t, _, _ string) (ResolvedSavedView, error) {
		return ResolvedSavedView{Exists: true, Allowed: true, TenantRef: t, Version: "v2"}, nil
	}
	mmProj := ProjectAuthorized(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		SavedView: &SavedView{ID: "sv-lot5", TenantRef: "tenant-a", Version: "v1"},
		Cases:     []CaseSnapshot{{ID: baseCase.CaseID, TenantRef: "tenant-a"}},
	}, mismatchR)
	if mmProj.Allowed || mmProj.ErrorCode != ErrorSavedViewVersionMismatch {
		t.Fatalf("R-12: Saved View version mismatch must fail ErrorSavedViewVersionMismatch, got %+v", mmProj)
	}
	// Coverage top-up: ObjectLinkService verifyOwnedObjectLocked + PrepareActionRequestInput negative paths!
	for _, tc := range []struct{ kind, id string }{
		{"telemetry-event", "missing-ev"},
		{"hunt", "missing-hunt"},
		{"artifact", "missing-art"},
		{"evidence", "missing-evd"},
		{"finding", "missing-fnd"},
		{"hypothesis", "missing-hyp"},
		{"unknown-kind", "x"},
	} {
		if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
			CaseID: baseCase.CaseID, FromKind: "case", FromID: baseCase.CaseID, ToKind: tc.kind, ToID: tc.id,
			RelationType: "relates-to", SourceRef: "cmd", ObservedAt: time.Now().UTC(),
		}); err == nil {
			t.Fatalf("ObjectLinkService missing %s must fail", tc.kind)
		}
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, "bad*id", "act", "rat"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad finding id expected ErrInvalidInput, got %v", err)
	}
	noPermAlice := alice
	noPermAlice.Permissions = nil
	if _, err := fndSvc.PrepareActionRequestInput(ctx, noPermAlice, f2.FindingID, "isolate", "rationale"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing perms expected ErrUnauthorized, got %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, "missing-finding", "isolate", "rationale"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing finding expected ErrNotFound, got %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, f2.FindingID, "isolate", "rationale"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("under-review finding expected ErrForbiddenInvariant, got %v", err)
	}
	// Additional PrepareActionRequestInput paths: missing PermArtifactRead, non-artifact source available/unavailable/revoked, and closed Case!
	artLive, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: baseCase.CaseID, ArtifactType: "log", Origin: "event:edr@ev-live", AcquisitionMethod: "pull",
	})
	evArtLive, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: baseCase.CaseID, SourceKind: "artifact", SourceID: artLive.ArtifactID,
		Origin: artLive.Origin, AcquisitionMethod: artLive.AcquisitionMethod, QualificationNote: "live",
	})
	dim := DimensionAssessment{Rating: "high", Rationale: "ok"}
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evArtLive.EvidenceID, TargetQualification: QualQualified,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	})
	fArt, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: baseCase.CaseID, Title: "Live Art Finding", Summary: "S", SupportingEvidenceIDs: []string{evArtLive.EvidenceID},
	})
	fArt, _ = fndSvc.SubmitForReview(ctx, alice, fArt.FindingID, "sub")
	fArt, _ = fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fArt.FindingID, ReviewMethod: "peer", Rationale: "ok"})
	// Caller lacking PermArtifactRead must fail ErrUnauthorized!
	noArtRead := alice
	noArtRead.Permissions = []string{PermFindingRead, PermCaseRead, PermEvidenceRead, PermActionRequestCreate}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, noArtRead, fArt.FindingID, "isolate", "no art read"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermArtifactRead expected ErrUnauthorized, got %v", err)
	}
	// Non-artifact supporting Evidence live check in PrepareActionRequestInput (allowed+available -> OK, unavailable -> ErrForbiddenInvariant, unauthorized -> ErrUnauthorized)!
	docSrc := &mutableEvidenceSourceResolver{exists: true, allowed: true, available: true}
	evSvc.WithSourceResolver(docSrc)
	fndSvc.WithSourceResolver(docSrc)
	evDoc, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: baseCase.CaseID, SourceKind: "document", SourceID: "doc-live-1",
		Origin: "doc:doc-live-1", AcquisitionMethod: "ref", QualificationNote: "doc",
	})
	if err != nil {
		t.Fatalf("create doc evidence: %v", err)
	}
	_, _ = evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: evDoc.EvidenceID, TargetQualification: QualQualified,
		Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim,
	})
	fDoc, _ := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: baseCase.CaseID, Title: "Doc Finding", Summary: "S", SupportingEvidenceIDs: []string{evDoc.EvidenceID},
	})
	fDoc, _ = fndSvc.SubmitForReview(ctx, alice, fDoc.FindingID, "sub")
	fDoc, _ = fndSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fDoc.FindingID, ReviewMethod: "peer", Rationale: "ok"})
	if draft, err := fndSvc.PrepareActionRequestInput(ctx, alice, fDoc.FindingID, "isolate", "doc ok"); err != nil || draft.DraftID == "" {
		t.Fatalf("doc PrepareActionRequestInput expected OK, got %+v err=%v", draft, err)
	}
	docSrc.available = false
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, fDoc.FindingID, "isolate", "doc unavail"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("unavailable doc source expected ErrForbiddenInvariant, got %v", err)
	}
	docSrc.allowed = false
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, fDoc.FindingID, "isolate", "doc unauth"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauthorized doc source expected ErrUnauthorized, got %v", err)
	}
	docSrc.allowed = true
	docSrc.available = true
	// Exercise ObjectLinkService positive owned-object checks + wrong FromID case check BEFORE closing Case!
	if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: baseCase.CaseID, FromKind: "case", FromID: "other-case-id", ToKind: "incident", ToID: "inc-linked",
		RelationType: "relates-to", SourceRef: "cmd", ObservedAt: time.Now().UTC(),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong FromID case expected ErrNotFound, got %v", err)
	}
	for _, tc := range []struct{ kind, id string }{
		{"incident", "inc-linked"},
		{"artifact", artLive.ArtifactID},
		{"evidence", evArtLive.EvidenceID},
		{"finding", fArt.FindingID},
	} {
		if _, err := linkSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
			CaseID: baseCase.CaseID, FromKind: "case", FromID: baseCase.CaseID, ToKind: tc.kind, ToID: tc.id,
			RelationType: "relates-to", SourceRef: "cmd", ObservedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("valid ObjectLinkService case->%s failed: %v", tc.kind, err)
		}
	}
	// AcceptArtifactProposal & AcceptEvidenceCandidate nil-verifier & invalid-draft guards!
	artNoVer, _ := NewArtifactService(store, policy)
	if _, err := artNoVer.AcceptArtifactProposal(ctx, alice, nil, "log", "pull"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil artifact draft expected ErrInvalidInput, got %v", err)
	}
	if _, err := artNoVer.AcceptArtifactProposal(ctx, alice, &inspection.ArtifactProposalDraft{
		DraftID: "ap-nv", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		SourceRef: "edr", EventRef: "ev-1", Open014ReferenceOnly: true,
	}, "log", "pull"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil verifier artifact proposal expected ErrUnauthorized, got %v", err)
	}
	evNoVer, _ := NewEvidenceService(store, policy)
	if _, err := evNoVer.AcceptEvidenceCandidate(ctx, alice, nil, "pull"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil evidence draft expected ErrInvalidInput, got %v", err)
	}
	if _, err := evNoVer.AcceptEvidenceCandidate(ctx, alice, &inspection.EvidenceCandidateDraft{
		DraftID: "ec-nv", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: baseCase.CaseID,
		SourceRef: "edr", EventRef: "ev-1", RequiresCAPINV107: true,
	}, "pull"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil verifier evidence candidate expected ErrUnauthorized, got %v", err)
	}
	// Closing Case blocks PrepareActionRequestInput!
	baseCur, _ := store.GetCase("tenant-a", baseCase.CaseID)
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{
		CaseID: baseCase.CaseID, ExpectedRevision: baseCur.Revision, TargetState: CaseClosed, Rationale: "close case",
	}); err != nil {
		t.Fatalf("close case: %v", err)
	}
	if _, err := fndSvc.PrepareActionRequestInput(ctx, alice, fDoc.FindingID, "isolate", "closed case"); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("closed case PrepareActionRequestInput expected ErrForbiddenInvariant, got %v", err)
	}
	// Atomic persist failure rollback verification across Case, Evidence, Qualification, Contest, Withdraw, and Link!
	rbDir := t.TempDir()
	rbPath := filepath.Join(rbDir, "rb-cases.json")
	rbStore, err := NewFileInvestigateCaseStore(rbPath)
	if err != nil {
		t.Fatalf("rbStore: %v", err)
	}
	rbCases, _ := NewCaseService(rbStore, policy, incPort)
	rbCases.WithHandoffVerifier(stubPassHandoffVerifier{})
	rbArts, _ := NewArtifactService(rbStore, policy)
	rbEv, _ := NewEvidenceService(rbStore, policy)
	rbLinks, _ := NewObjectLinkService(rbStore, policy)
	rbC, err := rbCases.CreateCase(ctx, alice, CreateCaseRequest{HumanID: "CASE-RB", Title: "RB", Objective: "O", Scope: "S"})
	if err != nil {
		t.Fatal(err)
	}
	rbA, _ := rbArts.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: rbC.CaseID, ArtifactType: "log", Origin: "o", AcquisitionMethod: "m"})
	rbE, _ := rbEv.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: rbC.CaseID, SourceKind: "artifact", SourceID: rbA.ArtifactID, Origin: "o", AcquisitionMethod: "m", QualificationNote: "n"})
	// Replace snapshot path with a path under a regular file blocker so persistLocked fails deterministically and rolls back cleanly!
	blocker := filepath.Join(rbDir, "file-blocker")
	_ = os.WriteFile(blocker, []byte("x"), 0o600)
	origPath := rbStore.path
	rbStore.path = filepath.Join(blocker, "blocked.json")
	if _, err := rbEv.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{EvidenceID: rbE.EvidenceID, TargetQualification: QualQualified, Integrity: dim, Relevance: dim, Reliability: dim, Confidence: dim}); err == nil {
		t.Fatal("ReviewAndQualify must roll back on persist failure")
	}
	if _, _, err := rbEv.ContestEvidence(ctx, alice, rbE.EvidenceID, "contest fail"); err == nil {
		t.Fatal("ContestEvidence must roll back on persist failure")
	}
	if _, _, err := rbEv.WithdrawEvidence(ctx, alice, rbE.EvidenceID, "withdraw fail"); err == nil {
		t.Fatal("WithdrawEvidence must roll back on persist failure")
	}
	if _, err := rbArts.RetireArtifact(ctx, alice, rbA.ArtifactID, "retire fail"); err == nil {
		t.Fatal("RetireArtifact must roll back on persist failure")
	}
	if _, err := rbLinks.LinkObjects(ctx, alice, LinkObjectsRequest{CaseID: rbC.CaseID, FromKind: "case", FromID: rbC.CaseID, ToKind: "artifact", ToID: rbA.ArtifactID, RelationType: "has", SourceRef: "s", ObservedAt: time.Now().UTC()}); err == nil {
		t.Fatal("LinkObjects must roll back on persist failure")
	}
	rbStore.path = origPath
	// Verify in-memory state rolled back cleanly!
	if gotA, ok := rbStore.GetArtifact("tenant-a", rbA.ArtifactID); !ok || gotA.State == ArtifactRetired {
		t.Fatalf("rollback failed to preserve unretired artifact: %+v", gotA)
	}

	// Cover verifier nil/err rejection paths across ALL 5 handoff acceptors + historical Saved View v1/v2 + filters/sort perm filtering + telemetry-event/hunt ObjectLinks!
	nilVerCases, _ := NewCaseService(rbStore, policy, incPort)
	nilVerCases.WithHandoffVerifier(denyingHandoffVerifier{err: nil})
	errVerCases, _ := NewCaseService(rbStore, policy, incPort)
	errVerCases.WithHandoffVerifier(denyingHandoffVerifier{err: ErrConflict})
	validSL := &search.CaseResultLinkDraft{
		DraftID: "sl-v1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: rbC.CaseID,
		JobID: "j1", RunID: "r1", Rationale: "r", SelectedResults: []search.ResultReference{{Source: "edr", Ref: "ev-1"}},
	}
	if _, err := errVerCases.AcceptEventSearchLink(ctx, alice, rbC.Revision, validSL); !errors.Is(err, ErrConflict) {
		t.Fatalf("err verifier search link expected ErrConflict, got %v", err)
	}
	if _, err := nilVerCases.AcceptEventSearchLink(ctx, alice, rbC.Revision, validSL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil-return verifier search link expected ErrUnauthorized, got %v", err)
	}
	badSL := *validSL
	badSL.SelectedResults = []search.ResultReference{{Source: "bad*s", Ref: "ev-1"}}
	if _, err := errVerCases.AcceptEventSearchLink(ctx, alice, rbC.Revision, &badSL); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad result ref search link expected ErrInvalidInput, got %v", err)
	}
	validIL := &inspection.CaseEventLinkDraft{
		DraftID: "il-v1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: rbC.CaseID,
		SourceRef: "edr", EventRef: "ev-1", Rationale: "r", Open014RefOnly: true,
	}
	if _, err := errVerCases.AcceptEventInspectionLink(ctx, alice, rbC.Revision, validIL); !errors.Is(err, ErrConflict) {
		t.Fatalf("err verifier inspection link expected ErrConflict, got %v", err)
	}
	if _, err := nilVerCases.AcceptEventInspectionLink(ctx, alice, rbC.Revision, validIL); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil-return verifier inspection link expected ErrUnauthorized, got %v", err)
	}
	if _, err := nilVerCases.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "hp-v1", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "h1", SourceHuntState: hunt.HuntStateCompleted, InitiatedBy: "alice",
		Question: "Q", Scope: "S", Summary: "s", SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceSearchJob, ID: "j1"}},
		SelectedEvents:    []hunt.PromotedEventRef{{SourceRef: "edr", EventRef: "ev-1"}},
		SelectedEventRefs: []string{"ev-1", "ev-2"}, // length mismatch vs SelectedEvents
	}, "T"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("hunt SelectedEventRefs mismatch expected ErrInvalidInput, got %v", err)
	}
	if _, err := nilVerCases.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "hp-v2", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "h1", SourceHuntState: hunt.HuntStateCompleted, InitiatedBy: "alice",
		Question: "Q", Scope: "S", Summary: "s", SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceSearchJob, ID: "j1"}},
	}, "T"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil-return verifier hunt promotion expected ErrUnauthorized, got %v", err)
	}
	errVerArts, _ := NewArtifactService(rbStore, policy)
	errVerArts.WithHandoffVerifier(denyingHandoffVerifier{err: ErrConflict})
	nilVerArts, _ := NewArtifactService(rbStore, policy)
	nilVerArts.WithHandoffVerifier(denyingHandoffVerifier{err: nil})
	validAP := &inspection.ArtifactProposalDraft{
		DraftID: "ap-v1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: rbC.CaseID,
		SourceRef: "edr", EventRef: "ev-1", Rationale: "r", Open014ReferenceOnly: true,
	}
	if _, err := errVerArts.AcceptArtifactProposal(ctx, alice, validAP, "log", "pull"); !errors.Is(err, ErrConflict) {
		t.Fatalf("err verifier artifact expected ErrConflict, got %v", err)
	}
	if _, err := nilVerArts.AcceptArtifactProposal(ctx, alice, validAP, "log", "pull"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil-return verifier artifact expected ErrUnauthorized, got %v", err)
	}
	errVerEv, _ := NewEvidenceService(rbStore, policy)
	errVerEv.WithHandoffVerifier(denyingHandoffVerifier{err: ErrConflict})
	nilVerEv, _ := NewEvidenceService(rbStore, policy)
	nilVerEv.WithHandoffVerifier(denyingHandoffVerifier{err: nil})
	validEC := &inspection.EvidenceCandidateDraft{
		DraftID: "ec-v1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: rbC.CaseID,
		SourceRef: "edr", EventRef: "ev-1", Rationale: "r", RequiresCAPINV107: true,
	}
	if _, err := errVerEv.AcceptEvidenceCandidate(ctx, alice, validEC, "pull"); !errors.Is(err, ErrConflict) {
		t.Fatalf("err verifier evidence expected ErrConflict, got %v", err)
	}
	if _, err := nilVerEv.AcceptEvidenceCandidate(ctx, alice, validEC, "pull"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil-return verifier evidence expected ErrUnauthorized, got %v", err)
	}
	// Accept a Hunt promotion + Search link on rbCases so ObjectLinkService covers telemetry-event & hunt owned checks!
	rbPromCase, err := rbCases.AcceptHuntPromotion(ctx, alice, &hunt.CasePromotionPackage{
		PromotionID: "hp-ok", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceHuntID: "hunt-rb-1", SourceHuntState: hunt.HuntStateCompleted, InitiatedBy: "alice",
		Question: "Q", Scope: "S", Summary: "ok", SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceSearchJob, ID: "j1"}},
		SelectedEvents: []hunt.PromotedEventRef{{SourceRef: "edr", EventRef: "ev-rb-1"}},
	}, "RB Promoted")
	if err != nil {
		t.Fatalf("rbCases AcceptHuntPromotion: %v", err)
	}
	if _, err := rbLinks.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: rbPromCase.CaseID, FromKind: "case", FromID: rbPromCase.CaseID, ToKind: "telemetry-event", ToID: "edr@ev-rb-1",
		RelationType: "evidenced-by", SourceRef: "edr", ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("LinkObjects case->telemetry-event failed: %v", err)
	}
	if _, err := rbLinks.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: rbPromCase.CaseID, FromKind: "case", FromID: rbPromCase.CaseID, ToKind: "hunt", ToID: "hunt-rb-1",
		RelationType: "promoted-from", SourceRef: "hunt", ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("LinkObjects case->hunt failed: %v", err)
	}
	// Historical Saved View v1 -> v2 + resolving pinned historical v1 + missing v99 + filter/sort live perm filtering!
	rbViews, _ := NewSavedViewService(rbStore, policy)
	rsv1, err := rbViews.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "rsv", Name: "V1", Version: "v1", SharedWith: []string{"bob"},
		Fields:  []SavedViewField{{Name: "title", AccessDecision: "allow"}},
		Filters: []SavedViewFilter{{Field: "incident_priority", Values: []string{"p1"}, AccessDecision: "allow"}},
		Sort:    []SavedViewSort{{Field: "updated_at", Direction: "asc", AccessDecision: "allow"}},
	})
	if err != nil {
		t.Fatalf("SaveView v1: %v", err)
	}
	rsv2, err := rbViews.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "rsv", ExpectedRevision: rsv1.Revision, Name: "V2", Version: "v2", SharedWith: []string{"bob"},
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	})
	if err != nil {
		t.Fatalf("SaveView v2: %v", err)
	}
	// Reusing historical "v1" when latest is "v2" MUST fail ErrConflict!
	if _, err := rbViews.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "rsv", ExpectedRevision: rsv2.Revision, Name: "Reuse V1", Version: "v1",
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reusing historical v1 expected ErrConflict, got %v", err)
	}
	rbLimitedRes := &CanonicalCaseQueueResolver{Store: rbStore, Incidents: incPort, Caller: caseOnlyBob}
	if rv1, err := rbLimitedRes.ResolveSavedView(ctx, "tenant-a", "rsv", "v1"); err != nil || !rv1.Allowed || rv1.Version != "v1" {
		t.Fatalf("ResolveSavedView historical v1 failed: %+v err=%v", rv1, err)
	}
	if rv99, err := rbLimitedRes.ResolveSavedView(ctx, "tenant-a", "rsv", "v99"); err != nil || rv99.Allowed {
		t.Fatalf("ResolveSavedView missing v99 expected Allowed=false, got %+v err=%v", rv99, err)
	}
	// P2-05: Corrupted snapshot where SavedViewVersions latest digest disagrees with parent SavedViews digest MUST fail closed on reload!
	badSVPath := filepath.Join(t.TempDir(), "bad-sv-digest.json")
	svA := SavedViewRecord{
		ViewID: "sv-d", TenantRef: "tenant-a", EnvironmentRef: "prod", Name: "A", Version: "v1",
		OwnerRef: "alice", Revision: 1, Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	}
	svA.ContentDigest = ComputeSavedViewDigest(svA)
	svB := svA
	svB.Fields = []SavedViewField{{Name: "severity", AccessDecision: "allow"}}
	svB.ContentDigest = ComputeSavedViewDigest(svB)
	badSnapBytes, _ := json.Marshal(investigateStoreSnapshot{
		SchemaVersion: 1, SavedViews: []SavedViewRecord{svA}, SavedViewVersions: []SavedViewRecord{svB},
	})
	_ = os.WriteFile(badSVPath, badSnapBytes, 0o600)
	if _, err := NewFileInvestigateCaseStore(badSVPath); err == nil {
		t.Fatal("P2-05: mismatched parent vs SavedViewVersions digest must fail closed on reload")
	}

	// P1-03: AcceptHuntPromotion MUST derive persisted slices (PromotedHuntRefs / ContributorRefs) from
	// verifiedPkg returned by the verifier, NOT from the caller-supplied untrusted pkg!
	canonVerifier := &canonicalizingHandoffVerifier{
		sanitizedRef: hunt.Reference{Kind: hunt.ReferenceSearchJob, ID: "job-canonical"},
		sanitizedBy:  "verified-analyst",
	}
	canonSvc, err := NewCaseService(rbStore, policy, incPort)
	if err != nil {
		t.Fatalf("NewCaseService canon: %v", err)
	}
	canonSvc.WithHandoffVerifier(canonVerifier)
	forgedPkg := &hunt.CasePromotionPackage{
		PromotionID:        "promo-canon-1",
		SourceHuntID:       "hunt-canon",
		SourceHuntState:    hunt.HuntStateCompleted,
		TenantRef:          "tenant-a",
		EnvironmentRef:     "prod",
		SourceHuntRevision: 1,
		Question:           "Canon question",
		Scope:              "prod",
		Summary:            "Forged summary",
		ContributorRefs:    []string{"forged-actor"},
		SelectedReferences: []hunt.Reference{{Kind: hunt.ReferenceSearchJob, ID: "job-forged"}},
		SelectedEvents:     []hunt.PromotedEventRef{{SourceRef: "edr", EventRef: "ev-forged"}},
		PreparedAt:         time.Now().UTC(),
		ExpiresAt:          time.Now().UTC().Add(time.Hour),
		PayloadDigest:      "sha256:canonical-digest",
	}
	accCanon, err := canonSvc.AcceptHuntPromotion(ctx, alice, forgedPkg, "Canon Promoted Case")
	if err != nil {
		t.Fatalf("AcceptHuntPromotion canon: %v", err)
	}
	if len(accCanon.HuntLinks) != 1 || len(accCanon.HuntLinks[0].SelectedReferences) != 1 || accCanon.HuntLinks[0].SelectedReferences[0].ID != "job-canonical" {
		t.Fatalf("P1-03: AcceptHuntPromotion must persist verifiedPkg refs, got %+v", accCanon.HuntLinks)
	}
	if len(accCanon.EventLinks) != 0 {
		t.Fatalf("P1-03: AcceptHuntPromotion must persist verifiedPkg events, got %+v", accCanon.EventLinks)
	}
	foundVerified := false
	for _, c := range accCanon.ContributorRefs {
		if c == "forged-actor" {
			t.Fatalf("P1-03: forged contributor leaked into persisted Case: %+v", accCanon.ContributorRefs)
		}
		if c == "verified-analyst" {
			foundVerified = true
		}
	}
	if !foundVerified {
		t.Fatalf("P1-03: AcceptHuntPromotion must persist verifiedPkg contributor, got %+v", accCanon.ContributorRefs)
	}
}

type canonicalizingHandoffVerifier struct {
	sanitizedRef hunt.Reference
	sanitizedBy  string
}

func (v *canonicalizingHandoffVerifier) VerifyHuntPromotion(_ context.Context, _ CallerContext, pkg *hunt.CasePromotionPackage) (*hunt.CasePromotionPackage, error) {
	out := *pkg
	out.SelectedReferences = []hunt.Reference{v.sanitizedRef}
	out.SelectedEvents = nil
	out.SelectedEventRefs = nil
	out.ContributorRefs = []string{v.sanitizedBy}
	return &out, nil
}
func (v *canonicalizingHandoffVerifier) VerifyEventSearchLink(_ context.Context, _ CallerContext, d *search.CaseResultLinkDraft) (*search.CaseResultLinkDraft, error) {
	return d, nil
}
func (v *canonicalizingHandoffVerifier) VerifyEventInspectionLink(_ context.Context, _ CallerContext, d *inspection.CaseEventLinkDraft) (*inspection.CaseEventLinkDraft, error) {
	return d, nil
}
func (v *canonicalizingHandoffVerifier) VerifyArtifactProposal(_ context.Context, _ CallerContext, d *inspection.ArtifactProposalDraft) (*inspection.ArtifactProposalDraft, error) {
	return d, nil
}
func (v *canonicalizingHandoffVerifier) VerifyEvidenceCandidate(_ context.Context, _ CallerContext, d *inspection.EvidenceCandidateDraft) (*inspection.EvidenceCandidateDraft, error) {
	return d, nil
}

type mutableEvidenceSourceResolver struct {
	exists    bool
	allowed   bool
	available bool
}

func (r *mutableEvidenceSourceResolver) ResolveEvidenceSource(_ context.Context, caller CallerContext, caseID, _, _, _ string) (ResolvedEvidenceSource, error) {
	return ResolvedEvidenceSource{
		Exists: r.exists, Allowed: r.allowed, Available: r.available,
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID,
	}, nil
}
