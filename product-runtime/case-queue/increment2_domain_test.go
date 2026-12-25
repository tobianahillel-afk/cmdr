package casequeue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type inc2AllowPolicy struct {
	deny bool
}

func (p *inc2AllowPolicy) CheckClass2Authority(_ context.Context, _ Class2PolicyRequest) (bool, string, error) {
	if p.deny {
		return false, "denied", nil
	}
	return true, "allowed", nil
}

type inc2SourceResolver struct {
	available bool
	denied    bool
}

func (r *inc2SourceResolver) ResolveEvidenceSource(_ context.Context, caller CallerContext, caseID, _, _, _ string) (ResolvedEvidenceSource, error) {
	if r.denied {
		return ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
	}
	return ResolvedEvidenceSource{
		Exists:         true,
		Allowed:        true,
		Available:      r.available,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		CaseID:         caseID,
	}, nil
}

func inc2Caller(actor string, perms ...string) CallerContext {
	return CallerContext{
		ActorRef:               actor,
		TenantRef:              "tenant-a",
		EnvironmentRef:         "prod",
		AuthorizedTenants:      []string{"tenant-a"},
		AuthorizedEnvironments: []string{"prod"},
		Permissions:            perms,
		CorrelationID:          "corr-" + actor,
	}
}

func inc2FullPerms() []string {
	return []string{
		PermCaseRead, PermCaseCreate, PermCaseManage,
		PermHypothesisRead, PermHypothesisManage,
		PermEntityRead, PermSharedEntityManage, PermInvestigateEntityManage,
		PermArtifactRead, PermArtifactManage,
		PermEvidenceRead, PermEvidenceManage, PermEvidenceVerify, PermEvidenceExport,
		PermCollectionRequestManage,
		PermFindingRead, PermFindingAuthor, PermFindingApprove, PermFindingManage,
		PermSearchExecute, PermTimelineEntryRead, PermSharedReportExport,
		PermSavedViewRead, PermSavedViewManage,
		PermIncidentRead, PermActionRequestCreate,
	}
}

func inc2SeedCaseAndEvidence(t *testing.T, dir string) (*InvestigateCaseStore, *CaseService, *HypothesisService, *ObjectLinkService, *ArtifactService, *EvidenceService, *FindingService, *inc2AllowPolicy, *inc2SourceResolver, CaseRecord, ArtifactRecord, EvidenceRecord, EvidenceRecord) {
	t.Helper()
	storePath := filepath.Join(dir, "investigate-inc2.json")
	store, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("NewFileInvestigateCaseStore: %v", err)
	}
	pol := &inc2AllowPolicy{}
	srcRes := &inc2SourceResolver{available: true}
	now := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	caseSvc, _ := NewCaseService(store, pol, nil)
	caseSvc.now = nowFn
	hypSvc, _ := NewHypothesisService(store, pol)
	hypSvc.now = nowFn
	objSvc, _ := NewObjectLinkService(store, pol)
	objSvc.now = nowFn
	artSvc, _ := NewArtifactService(store, pol)
	artSvc.now = nowFn
	evSvc, _ := NewEvidenceService(store, pol)
	evSvc.WithSourceResolver(srcRes)
	evSvc.now = nowFn
	findSvc, _ := NewFindingService(store, pol)
	findSvc.WithSourceResolver(srcRes)
	findSvc.now = nowFn

	ctx := context.Background()
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)

	c, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{
		HumanID: "CASE-INC2-1", Title: "Increment 2 Domain Case", Objective: "Investigate domain gaps", Scope: "tenant-a prod", OwnerRef: "alice", NextAction: "investigate",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	art, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "sensor-edr-1", AcquisitionMethod: "live-capture",
		SourceRef: "edr-01", DigestRef: "sha256:aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff66667777888899990000",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact: %v", err)
	}
	ev1, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "sensor-edr-1", AcquisitionMethod: "live-capture", QualificationNote: "primary capture",
		Transformations: []string{"pcap-flow-extract"},
	})
	if err != nil {
		t.Fatalf("CreateEvidence ev1: %v", err)
	}
	q1, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: QualQualified,
		Integrity:   DimensionAssessment{Rating: "high", Rationale: "hash matched"},
		Relevance:   DimensionAssessment{Rating: "high", Rationale: "direct match"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "trusted sensor"},
		Confidence:  DimensionAssessment{Rating: "high", Rationale: "corroborated"},
	})
	if err != nil {
		t.Fatalf("ReviewAndQualify ev1: %v", err)
	}
	ev2, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "telemetry-event", SourceID: "evt-9001",
		Origin: "siem-prod", AcquisitionMethod: "api-query", QualificationNote: "secondary log",
		ContentDigest: "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
	})
	if err != nil {
		t.Fatalf("CreateEvidence ev2: %v", err)
	}
	q2, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev2.EvidenceID, TargetQualification: QualQualified,
		Integrity:   DimensionAssessment{Rating: "medium", Rationale: "signed"},
		Relevance:   DimensionAssessment{Rating: "medium", Rationale: "contextual"},
		Reliability: DimensionAssessment{Rating: "medium", Rationale: "siem"},
		Confidence:  DimensionAssessment{Rating: "medium", Rationale: "partial"},
	})
	if err != nil {
		t.Fatalf("ReviewAndQualify ev2: %v", err)
	}
	return store, caseSvc, hypSvc, objSvc, artSvc, evSvc, findSvc, pol, srcRes, c, art, q1.Evidence, q2.Evidence
}

func TestCAP_INV_103_CompareHypotheses(t *testing.T) {
	ctx := context.Background()
	store, caseSvc, hypSvc, _, _, evSvc, _, _, _, c, _, ev1, ev2 := inc2SeedCaseAndEvidence(t, t.TempDir())
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)

	// Create 3 hypotheses: H1 supported by ev1, H2 contradicted by ev1 + supported by ev2 + unreviewed AI, H3 superseded + contested evidence.
	h1, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Credential stuffing via VPN", ConfirmationCriteria: "Auth logs", RefutationCriteria: "MFA proof",
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis h1: %v", err)
	}
	h2, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Insider lateral movement", ConfirmationCriteria: "SMB trace", RefutationCriteria: "No SMB",
		AIProposed: true, AgentRef: "agent-inv", AgentVersion: "v1", ToolCallRefs: []string{"tc-1"},
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis h2: %v", err)
	}
	ev3, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "telemetry-event", SourceID: "evt-9002",
		Origin: "edr", AcquisitionMethod: "pull", QualificationNote: "unreviewed draft",
	})
	if err != nil {
		t.Fatalf("CreateEvidence ev3: %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, h1.HypothesisID, ev1.EvidenceID, "support", "matches VPN IP"); err != nil {
		t.Fatalf("LinkEvidence h1 support: %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, h1.HypothesisID, ev3.EvidenceID, "insufficient", "incomplete log"); err != nil {
		t.Fatalf("LinkEvidence h1 insufficient: %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, h2.HypothesisID, ev1.EvidenceID, "contradiction", "VPN log refutes insider"); err != nil {
		t.Fatalf("LinkEvidence h2 contradiction: %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, h2.HypothesisID, ev2.EvidenceID, "support", "lateral telemetry"); err != nil {
		t.Fatalf("LinkEvidence h2 support: %v", err)
	}
	// Contest ev2 to trigger contested-backing-evidence tension!
	if _, _, err := evSvc.ContestEvidence(ctx, bob, ev2.EvidenceID, "timestamp skew"); err != nil {
		t.Fatalf("ContestEvidence ev2: %v", err)
	}
	h3, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "Superseded initial guess", ConfirmationCriteria: "c", RefutationCriteria: "r",
	})
	if err != nil {
		t.Fatalf("ProposeHypothesis h3: %v", err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, alice, h3.HypothesisID, "Updated statement", "c2", "r2", "refined"); err != nil {
		t.Fatalf("SupersedeHypothesis h3: %v", err)
	}

	h1Before, _ := store.GetHypothesis("tenant-a", h1.HypothesisID)
	comp, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID, h3.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses: %v", err)
	}
	if comp.MutatedAnyState || comp.ConfirmedFinding || len(comp.Hypotheses) != 3 || len(comp.ConfidenceDeltas) != 3 {
		t.Fatalf("unexpected comparison envelope: %+v", comp)
	}
	if len(comp.SharedEvidenceIDs) != 1 || comp.SharedEvidenceIDs[0] != ev1.EvidenceID {
		t.Fatalf("expected shared evidence %s, got %v", ev1.EvidenceID, comp.SharedEvidenceIDs)
	}
	if comp.Hypotheses[0].ConfidenceScore <= comp.Hypotheses[1].ConfidenceScore {
		t.Fatalf("expected h1 score > h2 score, got %d vs %d", comp.Hypotheses[0].ConfidenceScore, comp.Hypotheses[1].ConfidenceScore)
	}
	foundKinds := map[string]bool{}
	for _, ten := range comp.UnresolvedTensions {
		foundKinds[ten.Kind] = true
	}
	for _, want := range []string{"shared-evidence-opposite-stance", "unresolved-contradiction", "contested-backing-evidence", "ai-proposal-unreviewed", "superseded-in-comparison"} {
		if !foundKinds[want] {
			t.Fatalf("missing expected tension kind %q in %+v", want, comp.UnresolvedTensions)
		}
	}
	// Read-only Class 0: revisions MUST NOT change.
	h1After, _ := store.GetHypothesis("tenant-a", h1.HypothesisID)
	if h1After.Revision != h1Before.Revision {
		t.Fatalf("CompareHypotheses mutated hypothesis revision: %d -> %d", h1Before.Revision, h1After.Revision)
	}

	// Negative tests: <2 IDs, duplicate IDs, missing permissions, cross-case & cross-tenant uniform ErrNotFound.
	if _, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("<2 IDs expected ErrInvalidInput, got %v", err)
	}
	if _, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID, h1.HypothesisID}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate IDs expected ErrInvalidInput, got %v", err)
	}
	noEvPerm := inc2Caller("alice", PermCaseRead, PermHypothesisRead)
	if _, err := hypSvc.CompareHypotheses(ctx, noEvPerm, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEvidenceRead expected ErrUnauthorized, got %v", err)
	}
	c2, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{
		HumanID: "CASE-INC2-2", Title: "Other Case", Objective: "Separate scope", Scope: "tenant-a prod", OwnerRef: "alice", NextAction: "triage",
	})
	if err != nil {
		t.Fatalf("CreateCase c2: %v", err)
	}
	if _, err := hypSvc.CompareHypotheses(ctx, alice, c2.CaseID, []string{h1.HypothesisID, h2.HypothesisID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-case hypothesis expected ErrNotFound, got %v", err)
	}
	otherTenant := CallerContext{
		ActorRef: "eve", TenantRef: "tenant-b", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-b"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: inc2FullPerms(),
	}
	if _, err := hypSvc.CompareHypotheses(ctx, otherTenant, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant compare expected ErrNotFound, got %v", err)
	}
}

func TestCAP_INV_104_AnnotateEntityAndPrepareEntityPivot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, caseSvc, _, objSvc, _, _, _, pol, _, c, _, ev1, _ := inc2SeedCaseAndEvidence(t, dir)
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)

	ent, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.42", EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity: %v", err)
	}
	obsAt := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{
		CaseID: c.CaseID, FromKind: "entity", FromID: ent.EntityID, ToKind: "evidence", ToID: ev1.EvidenceID,
		RelationType: "observed-in", SourceRef: "edr-01", ObservedAt: obsAt,
	}); err != nil {
		t.Fatalf("LinkObjects: %v", err)
	}

	// Positive versioned annotations + aliases (without mutating canonical EntityID/EntityType/Value/State).
	ann1, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision,
		Body: "Observed contacting C2 beacon", Aliases: []string{"edge-gw-42.example", "198.51.100.42"}, Rationale: "initial triage",
	})
	if err != nil {
		t.Fatalf("AnnotateEntity v1: %v", err)
	}
	if len(ann1.Annotations) != 1 || ann1.Annotations[0].Version != 1 || ann1.Value != "198.51.100.42" || ann1.EntityType != "ip" || len(ann1.Aliases) != 1 || ann1.Aliases[0] != "edge-gw-42.example" {
		t.Fatalf("unexpected annotation v1: %+v", ann1)
	}
	ann2, err := objSvc.AnnotateEntity(ctx, bob, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ann1.Revision,
		Body: "Confirmed proxy egress", Aliases: []string{"proxy-42.internal"}, Rationale: "corroboration",
	})
	if err != nil {
		t.Fatalf("AnnotateEntity v2: %v", err)
	}
	if len(ann2.Annotations) != 2 || ann2.Annotations[1].Version != 2 || len(ann2.Aliases) != 2 {
		t.Fatalf("unexpected annotation v2: %+v", ann2)
	}

	// Concurrent -race optimistic revision conflict check.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	for i := 0; i < 2; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
				EntityID: ent.EntityID, ExpectedRevision: ann2.Revision,
				Body: "concurrent note", Rationale: "race check",
			})
		}()
	}
	close(start)
	wg.Wait()
	wins, conflicts := 0, 0
	for _, e := range errs {
		if e == nil {
			wins++
		} else if errors.Is(e, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent annotate error: %v", e)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 win + 1 ErrConflict, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Durable reload check across fresh store instance.
	reloaded, err := NewFileInvestigateCaseStore(filepath.Join(dir, "investigate-inc2.json"))
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	gotEnt, ok := reloaded.GetEntity("tenant-a", ent.EntityID)
	if !ok || len(gotEnt.Annotations) != 3 || len(gotEnt.Aliases) != 2 {
		t.Fatalf("reloaded entity mismatch: ok=%v ent=%+v", ok, gotEnt)
	}

	// Negative annotation checks: rev=0, stale rev, secret in body, wildcard alias, missing perm, policy deny.
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: 0, Body: "x", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("rev=0 expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: 1, Body: "x", Rationale: "r",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale rev expected ErrConflict, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: gotEnt.Revision, Body: "api_key=sk-secret12345678", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("secret body expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: gotEnt.Revision, Body: "ok", Aliases: []string{"*.wild"}, Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard alias expected ErrInvalidInput, got %v", err)
	}
	pol.deny = true
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: gotEnt.Revision, Body: "ok", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("policy deny expected ErrUnauthorized, got %v", err)
	}
	pol.deny = false

	// Positive PrepareEntityPivot to Event Search (auto-derived ObjectLink time window + aliases), Timeline, and Case!
	pivSearch, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: PivotTargetEventSearch, IncludeAliases: true, ReturnOrigin: "entity-graph",
	})
	if err != nil {
		t.Fatalf("PrepareEntityPivot event-search: %v", err)
	}
	if pivSearch.TargetCapability != "CAP-INV-002" || !pivSearch.PermissionTransferDenied || pivSearch.EntityMutated ||
		len(pivSearch.Identifiers) != 3 || !strings.Contains(pivSearch.QueryDraft, `entity_type = "ip"`) ||
		strings.Contains(pivSearch.QueryDraft, "==") ||
		pivSearch.TimeStart == "" || pivSearch.TimeEnd == "" || pivSearch.ReturnContext["origin"] != "entity-graph" {
		t.Fatalf("unexpected search pivot: %+v", pivSearch)
	}
	pivTL, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: PivotTargetTimeline,
		TimeStart: obsAt.Add(-time.Hour), TimeEnd: obsAt.Add(time.Hour),
	})
	if err != nil || pivTL.TargetCapability != "CAP-INV-110" || pivTL.QueryDraft != "" {
		t.Fatalf("PrepareEntityPivot timeline: %+v err=%v", pivTL, err)
	}
	pivCase, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: PivotTargetCase,
	})
	if err != nil || pivCase.TargetCapability != "CAP-INV-102" || len(pivCase.LinkedCaseIDs) != 1 || pivCase.LinkedCaseIDs[0] != c.CaseID {
		t.Fatalf("PrepareEntityPivot case: %+v err=%v", pivCase, err)
	}

	// Negative pivot checks: missing target permissions, inverted time window, merged entity annotation blocked, closed Case blocked.
	noSearch := inc2Caller("alice", PermEntityRead, PermCaseRead)
	if _, err := objSvc.PrepareEntityPivot(ctx, noSearch, PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetEventSearch}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermSearchExecute expected ErrUnauthorized, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, noSearch, PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetTimeline}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermTimelineEntryRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: PivotTargetCase, TimeStart: obsAt, TimeEnd: obsAt.Add(-time.Minute),
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("inverted time window expected ErrInvalidInput, got %v", err)
	}

	// Merged entity cannot be annotated; pivot carries merged_into_id note.
	ent2, _ := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "198.51.100.99", EntityResolved)
	mp, err := objSvc.ProposeMerge(ctx, alice, ent.EntityID, ent2.EntityID, "duplicate host")
	if err != nil {
		t.Fatalf("ProposeMerge: %v", err)
	}
	if _, err := objSvc.ApproveMergeBySharedOwner(ctx, bob, mp.ProposalID, "approved"); err != nil {
		t.Fatalf("ApproveMergeBySharedOwner: %v", err)
	}
	mergedEnt, _ := store.GetEntity("tenant-a", ent.EntityID)
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: mergedEnt.Revision, Body: "post-merge", Rationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("annotating merged entity expected ErrForbiddenInvariant, got %v", err)
	}
	pivMerged, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetCase})
	if err != nil || pivMerged.ReturnContext["merged_into_id"] != ent2.EntityID {
		t.Fatalf("merged entity pivot expected merged_into_id, got %+v err=%v", pivMerged, err)
	}

	// Closed Case rejects entity annotation.
	cLive, _ := store.GetCase("tenant-a", c.CaseID)
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{
		CaseID: c.CaseID, ExpectedRevision: cLive.Revision, TargetState: CaseClosed, Rationale: "closing",
	}); err != nil {
		t.Fatalf("close case: %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent2.EntityID, ExpectedRevision: ent2.Revision, Body: "closed case", Rationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("closed case annotate expected ErrForbiddenInvariant, got %v", err)
	}
}

func TestCAP_INV_105_PrepareArtifactExport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	_, _, _, _, artSvc, _, _, pol, _, c, art, _, _ := inc2SeedCaseAndEvidence(t, dir)
	alice := inc2Caller("alice", inc2FullPerms()...)

	// Create derivative + retired derivative + restricted artifact + pending artifact.
	deriv, err := artSvc.CreateDerivative(ctx, alice, art.ArtifactID, "json-flow", "zeek-parse", "zeek-v1", "derived flows")
	if err != nil {
		t.Fatalf("CreateDerivative: %v", err)
	}
	derivRet, err := artSvc.CreateDerivative(ctx, alice, art.ArtifactID, "tmp-dump", "dump", "tool-v1", "temp")
	if err != nil {
		t.Fatalf("CreateDerivative retired: %v", err)
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, derivRet.ArtifactID, "obsolete"); err != nil {
		t.Fatalf("RetireArtifact deriv: %v", err)
	}
	restrArt, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "memory-dump", Origin: "edr", AcquisitionMethod: "mem", Restricted: true,
	})
	if err != nil {
		t.Fatalf("RegisterArtifact restricted: %v", err)
	}
	pendArt, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "raw-blob",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact pending: %v", err)
	}

	pkg, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "manifest", Classification: "confidential",
		RecipientRef: "soc-lead", IncludeDerivatives: true, Rationale: "handoff to shared export",
	})
	if err != nil {
		t.Fatalf("PrepareArtifactExport: %v", err)
	}
	if !pkg.ReferenceOnly || !pkg.Open014Compliant || pkg.IsEvidence || pkg.ExportEngineOwned ||
		pkg.ExternalEngineStatus != "pending-shared-export-engine" || !strings.HasPrefix(pkg.ManifestDigest, "sha256:") {
		t.Fatalf("unexpected artifact export package: %+v", pkg)
	}
	if len(pkg.Derivatives) != 1 || pkg.Derivatives[0].ArtifactID != deriv.ArtifactID {
		t.Fatalf("expected 1 active derivative %s, got %+v", deriv.ArtifactID, pkg.Derivatives)
	}
	if len(pkg.RedactionsApplied) != 1 || pkg.RedactionsApplied[0] != "excluded-inactive-or-incomplete-derivatives" {
		t.Fatalf("expected inactive derivative redaction note, got %v", pkg.RedactionsApplied)
	}

	// Restricted artifact: fails without AllowRestricted/restricted/PermArtifactManage; succeeds with all three.
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: restrArt.ArtifactID, Format: "json", Classification: "confidential", RecipientRef: "lead", Rationale: "try",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("restricted export without AllowRestricted expected ErrUnauthorized, got %v", err)
	}
	noArtMgr := inc2Caller("bob", PermCaseRead, PermArtifactRead, PermSharedReportExport)
	if _, err := artSvc.PrepareArtifactExport(ctx, noArtMgr, PrepareArtifactExportRequest{
		ArtifactID: restrArt.ArtifactID, Format: "json", Classification: "restricted", RecipientRef: "lead", AllowRestricted: true, Rationale: "try",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("restricted export without PermArtifactManage expected ErrUnauthorized, got %v", err)
	}
	rPkg, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: restrArt.ArtifactID, Format: "json", Classification: "restricted", RecipientRef: "lead", AllowRestricted: true, Rationale: "authorized",
	})
	if err != nil || len(rPkg.RedactionsApplied) == 0 {
		t.Fatalf("authorized restricted export failed: %+v err=%v", rPkg, err)
	}

	// Pending/Retired artifacts rejected; missing PermSharedReportExport or OPEN-013 denial rejected; durable audit persisted!
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: pendArt.ArtifactID, Format: "json", Classification: "internal", RecipientRef: "lead", Rationale: "pending",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("pending artifact export expected ErrForbiddenInvariant, got %v", err)
	}
	noExpPerm := inc2Caller("bob", PermCaseRead, PermArtifactRead)
	if _, err := artSvc.PrepareArtifactExport(ctx, noExpPerm, PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "json", Classification: "internal", RecipientRef: "lead", Rationale: "no exp",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermSharedReportExport expected ErrUnauthorized, got %v", err)
	}
	pol.deny = true
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "json", Classification: "internal", RecipientRef: "lead", Rationale: "denied",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("policy deny expected ErrUnauthorized, got %v", err)
	}
	pol.deny = false

	reloaded, err := NewFileInvestigateCaseStore(filepath.Join(dir, "investigate-inc2.json"))
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	gotArt, ok := reloaded.GetArtifact("tenant-a", art.ArtifactID)
	if !ok || len(gotArt.AuditTrail) < 2 {
		t.Fatalf("expected persisted export audit on artifact, got %+v", gotArt)
	}
}

func TestCAP_INV_107_108_109_SupersedeExportContestWithdraw(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, _, _, _, _, evSvc, findSvc, _, srcRes, c, _, ev1, ev2 := inc2SeedCaseAndEvidence(t, dir)
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)
	carol := inc2Caller("carol", inc2FullPerms()...)

	// Author & confirm a Finding backed by ev1 + ev2 so invalidation cascades are verified end-to-end.
	f1, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Confirmed exfiltration", Summary: "Backed by ev1 and ev2",
		SupportingEvidenceIDs: []string{ev1.EvidenceID, ev2.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}
	if _, err := findSvc.SubmitForReview(ctx, alice, f1.FindingID, "ready"); err != nil {
		t.Fatalf("SubmitForReview: %v", err)
	}
	if _, err := findSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f1.FindingID, ReviewMethod: "peer-review", Rationale: "verified",
	}); err != nil {
		t.Fatalf("ConfirmFinding: %v", err)
	}

	// --- CAP-INV-108: Contest + ResolveContest (multi-contest + SoD + dispositions + race) ---
	ev2c1, notified, err := evSvc.ContestEvidence(ctx, alice, ev2.EvidenceID, "clock drift suspected")
	if err != nil || notified != 1 {
		t.Fatalf("ContestEvidence 1: err=%v notified=%d", err, notified)
	}
	ev2c2, _, err := evSvc.ContestEvidence(ctx, bob, ev2.EvidenceID, "missing checksum")
	if err != nil || len(ev2c2.Contests) != 2 {
		t.Fatalf("ContestEvidence 2: err=%v contests=%d", err, len(ev2c2.Contests))
	}
	// SoD: alice cannot self-resolve her own contest; alice (evidence author) cannot self-dismiss bob's contest!
	if _, err := evSvc.ResolveContest(ctx, alice, ResolveContestRequest{
		EvidenceID: ev2.EvidenceID, ContestID: ev2c1.Contests[0].ContestID, ExpectedRevision: ev2c2.Revision,
		Disposition: ContestUpheld, ResolutionRationale: "self resolve",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("self-resolve contest expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, alice, ResolveContestRequest{
		EvidenceID: ev2.EvidenceID, ContestID: ev2c2.Contests[1].ContestID, ExpectedRevision: ev2c2.Revision,
		Disposition: ContestDismissed, ResolutionRationale: "author self dismiss",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("author self-dismiss expected ErrUnauthorized, got %v", err)
	}
	// Carol resolves contest 1 (dismissed), contest 2 still open -> Evidence stays EvidenceContested!
	res1, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: ev2.EvidenceID, ContestID: ev2c1.Contests[0].ContestID, ExpectedRevision: ev2c2.Revision,
		Disposition: ContestDismissed, ResolutionRationale: "NTP verified",
	})
	if err != nil || res1.Evidence.State != EvidenceContested || !res1.ResolvedContest.Resolved {
		t.Fatalf("resolving 1 of 2 contests expected EvidenceContested, got %+v err=%v", res1, err)
	}
	// Concurrent -race resolution of contest 2 by carol & alice (upheld -> allowed for alice since bob filed contest 2!): strictly 1 win + 1 conflict!
	var wg sync.WaitGroup
	cErrs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, cErrs[0] = evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
			EvidenceID: ev2.EvidenceID, ContestID: ev2c2.Contests[1].ContestID, ExpectedRevision: res1.Evidence.Revision,
			Disposition: ContestNeedsCollection, ResolutionRationale: "need raw checksum", CollectionRationale: "collect sha256 from SIEM",
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		_, cErrs[1] = evSvc.ResolveContest(ctx, alice, ResolveContestRequest{
			EvidenceID: ev2.EvidenceID, ContestID: ev2c2.Contests[1].ContestID, ExpectedRevision: res1.Evidence.Revision,
			Disposition: ContestUpheld, ResolutionRationale: "upheld missing checksum",
		})
	}()
	close(start)
	wg.Wait()
	cWins, cConf := 0, 0
	for _, e := range cErrs {
		if e == nil {
			cWins++
		} else if errors.Is(e, ErrConflict) {
			cConf++
		} else {
			t.Fatalf("ResolveContest race unexpected error: %v", e)
		}
	}
	if cWins != 1 || cConf != 1 {
		t.Fatalf("ResolveContest race expected 1 win + 1 ErrConflict, got wins=%d conf=%d", cWins, cConf)
	}
	// Already resolved contest returns ErrConflict.
	ev2Latest, _ := store.GetEvidence("tenant-a", ev2.EvidenceID)
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: ev2.EvidenceID, ContestID: ev2c1.Contests[0].ContestID, ExpectedRevision: ev2Latest.Revision,
		Disposition: ContestUpheld, ResolutionRationale: "double resolve",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("double-resolve expected ErrConflict, got %v", err)
	}
	// Test single-contest dismissed -> conservative QualReviewing / EvidenceDraft (never auto-qualifies!).
	ev1Contested, _, err := evSvc.ContestEvidence(ctx, bob, ev1.EvidenceID, "verify packet slice")
	if err != nil {
		t.Fatalf("ContestEvidence ev1: %v", err)
	}
	resDis, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: ev1.EvidenceID, ContestID: ev1Contested.Contests[0].ContestID, ExpectedRevision: ev1Contested.Revision,
		Disposition: ContestDismissed, ResolutionRationale: "packet slice intact",
	})
	if err != nil || resDis.Evidence.State != EvidenceDraft || resDis.Evidence.QualificationState != QualReviewing {
		t.Fatalf("dismissed sole contest expected EvidenceDraft/QualReviewing, got %+v err=%v", resDis, err)
	}

	// --- CAP-INV-107: SupersedeEvidence (immutable predecessor, inherited custody chain, Finding cascade) ---
	// Zero/stale rev & unavailable non-artifact source rejected.
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev2.EvidenceID, ExpectedRevision: 0, QualificationNote: "v2", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("SupersedeEvidence rev=0 expected ErrInvalidInput, got %v", err)
	}
	srcRes.denied = true
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev2.EvidenceID, ExpectedRevision: ev2Latest.Revision, QualificationNote: "v2", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SupersedeEvidence denied source expected ErrUnauthorized, got %v", err)
	}
	srcRes.denied = false

	supRes, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev2.EvidenceID, ExpectedRevision: ev2Latest.Revision,
		QualificationNote: "Re-collected with verified SHA-256", Transformations: []string{"canonical-normalize"},
		ContentDigest: "sha256:9999888877776666555544443333222211110000aaaabbbbccccddddeeeeffff", Rationale: "remediated missing checksum",
	})
	if err != nil {
		t.Fatalf("SupersedeEvidence: %v", err)
	}
	if supRes.Predecessor.State != EvidenceSuperseded || supRes.Predecessor.SupersededByID != supRes.Successor.EvidenceID ||
		supRes.Successor.SupersedesID != ev2.EvidenceID || supRes.Successor.Version != 2 ||
		supRes.Successor.State != EvidenceDraft || supRes.Successor.QualificationState != QualUnreviewed ||
		len(supRes.Successor.CustodyChain) < 2 || supRes.NotifiedCount != 1 {
		t.Fatalf("unexpected SupersedeEvidence result: %+v", supRes)
	}
	// Predecessor cannot be superseded twice.
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev2.EvidenceID, ExpectedRevision: supRes.Predecessor.Revision, QualificationNote: "v3", Rationale: "dup",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("double supersede expected ErrConflict, got %v", err)
	}

	// --- CAP-INV-107: PrepareEvidenceExportPackage (custody manifest, integrity hashes, durable audit, honest boundary) ---
	ePkg, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev1.EvidenceID, supRes.Successor.EvidenceID},
		Format: "manifest", Classification: "confidential", RecipientRef: "legal-counsel", Rationale: "litigation hold package",
	})
	if err != nil {
		t.Fatalf("PrepareEvidenceExportPackage: %v", err)
	}
	if !ePkg.ReferenceOnly || ePkg.ExportEngineOwned || ePkg.ExternalEngineStatus != "pending-shared-export-engine" ||
		len(ePkg.Entries) != 2 || !strings.HasPrefix(ePkg.ManifestDigest, "sha256:") {
		t.Fatalf("unexpected evidence export package: %+v", ePkg)
	}
	for _, entry := range ePkg.Entries {
		if len(entry.CustodyChain) == 0 || !strings.HasPrefix(entry.IntegrityHash, "sha256:") {
			t.Fatalf("entry missing custody chain or integrity hash: %+v", entry)
		}
	}
	// Missing PermEvidenceExport rejected.
	noEvExp := inc2Caller("bob", PermCaseRead, PermEvidenceRead, PermArtifactRead)
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, noEvExp, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev1.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "no perm",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEvidenceExport expected ErrUnauthorized, got %v", err)
	}

	// --- CAP-INV-109: WithdrawFinding (confirmed SoD + PermFindingApprove, immutable history, blocks supersede) ---
	// Re-qualify ev1 & re-confirm f1 so we test Confirmed Finding withdrawal SoD!
	if _, err := evSvc.ReviewAndQualify(ctx, bob, QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "ok"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "ok"},
	}); err != nil {
		t.Fatalf("re-qualify ev1: %v", err)
	}
	// Author a second clean finding backed solely by live ev1 and confirm it.
	f2, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Confirmed lateral movement", Summary: "Backed by ev1",
		SupportingEvidenceIDs: []string{ev1.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding f2: %v", err)
	}
	if _, err := findSvc.SubmitForReview(ctx, alice, f2.FindingID, "review"); err != nil {
		t.Fatalf("SubmitForReview f2: %v", err)
	}
	f2Conf, err := findSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{
		FindingID: f2.FindingID, ReviewMethod: "peer", Rationale: "confirmed",
	})
	if err != nil {
		t.Fatalf("ConfirmFinding f2: %v", err)
	}
	// Original author alice CANNOT unilaterally withdraw confirmed finding f2 (SoD)!
	if _, err := findSvc.WithdrawFinding(ctx, alice, WithdrawFindingRequest{
		FindingID: f2Conf.FindingID, ExpectedRevision: f2Conf.Revision, Rationale: "author self-withdraw",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("author withdrawing confirmed finding expected ErrUnauthorized, got %v", err)
	}
	// Carol without PermFindingApprove CANNOT withdraw confirmed finding f2!
	carolNoApp := inc2Caller("carol", PermFindingRead, PermFindingManage)
	if _, err := findSvc.WithdrawFinding(ctx, carolNoApp, WithdrawFindingRequest{
		FindingID: f2Conf.FindingID, ExpectedRevision: f2Conf.Revision, Rationale: "missing approve perm",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("confirmed withdraw without PermFindingApprove expected ErrUnauthorized, got %v", err)
	}
	// Carol with PermFindingApprove + PermFindingManage succeeds!
	f2With, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{
		FindingID: f2Conf.FindingID, ExpectedRevision: f2Conf.Revision, Rationale: "false positive after re-analysis",
	})
	if err != nil {
		t.Fatalf("WithdrawFinding f2: %v", err)
	}
	if f2With.State != FindingWithdrawn || f2With.WithdrawnBy != "carol" || f2With.WithdrawnAt == nil ||
		f2With.WithdrawReason != "false positive after re-analysis" || f2With.Title != f2Conf.Title || f2With.ReviewerRef != "bob" {
		t.Fatalf("unexpected withdrawn finding: %+v", f2With)
	}
	// Withdrawn finding CANNOT be superseded, withdrawn again, or used for action requests!
	if _, err := findSvc.SupersedeFinding(ctx, alice, f2With.FindingID, "t", "s", "r", []string{ev1.EvidenceID}); !errors.Is(err, ErrConflict) {
		t.Fatalf("SupersedeFinding on withdrawn finding expected ErrConflict, got %v", err)
	}
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{
		FindingID: f2With.FindingID, ExpectedRevision: f2With.Revision, Rationale: "again",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("double WithdrawFinding expected ErrConflict, got %v", err)
	}
	// AI agent cannot withdraw its own AI-proposed finding.
	fAI, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "AI draft", Summary: "AI summary", SupportingEvidenceIDs: []string{ev1.EvidenceID},
		AIProposed: true, AgentRef: "agent-f", AgentVersion: "v1",
	})
	if err != nil {
		t.Fatalf("AuthorFinding AI: %v", err)
	}
	agentCaller := inc2Caller("agent-f", inc2FullPerms()...)
	if _, err := findSvc.WithdrawFinding(ctx, agentCaller, WithdrawFindingRequest{
		FindingID: fAI.FindingID, ExpectedRevision: fAI.Revision, Rationale: "self erase",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("AI agent self-withdraw expected ErrUnauthorized, got %v", err)
	}

	// Verify durable reload & all 7 new store listers + tamper rejection!
	reloaded, err := NewFileInvestigateCaseStore(filepath.Join(dir, "investigate-inc2.json"))
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if len(reloaded.ListArtifactsForCase("tenant-a", c.CaseID)) != 1 ||
		len(reloaded.ListEvidenceForCase("tenant-a", c.CaseID)) != 3 ||
		len(reloaded.ListFindingsForCase("tenant-a", c.CaseID)) != 3 {
		t.Fatalf("reloaded lister counts mismatch")
	}
	_ = reloaded.ListHypothesesForCase("tenant-a", c.CaseID)
	_ = reloaded.ListEntitiesForCase("tenant-a", c.CaseID)
	_ = reloaded.ListObjectLinksForCase("tenant-a", c.CaseID)
	_ = reloaded.ListSavedViews("tenant-a", "prod")

	// Tamper test: corrupt resolved contest SoD (ResolvedBy == ContestedBy) MUST fail reload!
	raw, err := os.ReadFile(filepath.Join(dir, "investigate-inc2.json"))
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	var snap investigateStoreSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	for i := range snap.Evidence {
		for j := range snap.Evidence[i].Contests {
			if snap.Evidence[i].Contests[j].Resolved {
				snap.Evidence[i].Contests[j].ResolvedBy = snap.Evidence[i].Contests[j].ContestedBy
			}
		}
	}
	badPath := filepath.Join(dir, "bad-sod.json")
	badRaw, _ := json.Marshal(snap)
	_ = os.WriteFile(badPath, badRaw, 0o600)
	if _, err := NewFileInvestigateCaseStore(badPath); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("tampered contest SoD expected ErrStoreInvalid, got %v", err)
	}
}

func TestIncrement2_AdversarialEdgeGuardsAndTamperRejection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, caseSvc, hypSvc, objSvc, artSvc, evSvc, findSvc, pol, _, c, art, ev1, ev2 := inc2SeedCaseAndEvidence(t, dir)
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)
	carol := inc2Caller("carol", inc2FullPerms()...)

	// 1. CompareHypotheses extra branches: low/unknown rating bonus, unreviewed draft support, withdrawn contradiction, invalid caller/case.
	if evidenceRatingBonus("low") != -5 || evidenceRatingBonus("unknown") != 0 || evidenceRatingBonus("medium") != 5 {
		t.Fatalf("unexpected evidenceRatingBonus calibration")
	}
	evDraft, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "edr", AcquisitionMethod: "cap", QualificationNote: "draft",
	})
	evW, _ := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "edr", AcquisitionMethod: "cap", QualificationNote: "to-withdraw",
	})
	hA, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c.CaseID, Statement: "HA", ConfirmationCriteria: "c", RefutationCriteria: "r"})
	hB, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c.CaseID, Statement: "HB", ConfirmationCriteria: "c", RefutationCriteria: "r"})
	_, _ = hypSvc.LinkEvidence(ctx, alice, hA.HypothesisID, evDraft.EvidenceID, "support", "draft support")
	_, _ = hypSvc.LinkEvidence(ctx, alice, hB.HypothesisID, evW.EvidenceID, "contradiction", "later withdrawn")
	_, _, _ = evSvc.WithdrawEvidence(ctx, alice, evW.EvidenceID, "withdrawn")
	_, _ = hypSvc.LinkEvidence(ctx, alice, hA.HypothesisID, ev1.EvidenceID, "support", "live support")
	if comp, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{hA.HypothesisID, hB.HypothesisID}); err != nil || len(comp.Hypotheses) != 2 {
		t.Fatalf("CompareHypotheses draft/withdrawn: %+v err=%v", comp, err)
	}
	if _, err := hypSvc.CompareHypotheses(ctx, inc2Caller("alice", PermCaseRead), c.CaseID, []string{hA.HypothesisID, hB.HypothesisID}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermHypothesisRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := hypSvc.CompareHypotheses(ctx, alice, "case-missing", []string{hA.HypothesisID, hB.HypothesisID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing case expected ErrNotFound, got %v", err)
	}

	// 2. AnnotateEntity & PrepareEntityPivot edge guards.
	ent, _ := objSvc.RegisterEntity(ctx, alice, c.CaseID, "domain", "evil.example", EntityResolved)
	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = "a" + string(rune('a'+i)) + ".example"
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision, Body: "ok", Aliases: tooMany, Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf(">20 aliases expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, inc2Caller("alice", PermInvestigateEntityManage), AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision, Body: "ok", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEntityRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: "ent-missing", ExpectedRevision: 1, Body: "ok", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entity expected ErrNotFound, got %v", err)
	}
	// Cumulative alias cap >32.
	batch1 := make([]string, 20)
	batch2 := make([]string, 15)
	for i := 0; i < 20; i++ {
		batch1[i] = "alias-a-" + string(rune('a'+i))
	}
	for i := 0; i < 15; i++ {
		batch2[i] = "alias-b-" + string(rune('a'+i))
	}
	entA1, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision, Body: "b1", Aliases: batch1, Rationale: "r1",
	})
	if err != nil {
		t.Fatalf("batch1 aliases: %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: entA1.Revision, Body: "b2", Aliases: batch2, Rationale: "r2",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf(">32 cumulative aliases expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: "bad-target"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad pivot target expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetCase, ReturnOrigin: "bad*origin"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad return origin expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, inc2Caller("alice", PermEntityRead), PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetCase}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermCaseRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, inc2Caller("alice", PermCaseRead), PrepareEntityPivotRequest{EntityID: ent.EntityID, Target: PivotTargetCase}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEntityRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{EntityID: "ent-missing", Target: PivotTargetCase}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing entity pivot expected ErrNotFound, got %v", err)
	}

	// 3. PrepareArtifactExport edge guards (restricted derivative excluded, invalid inputs, missing artifact).
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "xml", Classification: "internal", RecipientRef: "lead", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid export format expected ErrInvalidInput, got %v", err)
	}
	if _, err := artSvc.PrepareArtifactExport(ctx, inc2Caller("alice", PermCaseRead, PermSharedReportExport), PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "json", Classification: "internal", RecipientRef: "lead", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermArtifactRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: "art-missing", Format: "json", Classification: "internal", RecipientRef: "lead", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing artifact expected ErrNotFound, got %v", err)
	}
	// Mark a derivative restricted in store and verify unauthorized caller gets redaction without leak!
	derivR, _ := artSvc.CreateDerivative(ctx, alice, art.ArtifactID, "dump", "x", "p", "r")
	unlock, _ := store.lockAndReload(ctx)
	dRec := store.artifacts[scopedKey{"tenant-a", derivR.ArtifactID}]
	dRec.State = ArtifactRestricted
	store.artifacts[scopedKey{"tenant-a", derivR.ArtifactID}] = dRec
	_ = store.persistLocked()
	unlock()
	pkgRed, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "lead", IncludeDerivatives: true, Rationale: "r",
	})
	if err != nil || len(pkgRed.RedactionsApplied) == 0 || pkgRed.RedactionsApplied[0] != "excluded-unauthorized-restricted-derivatives" {
		t.Fatalf("expected restricted derivative redaction, got %+v err=%v", pkgRed, err)
	}

	// 4. SupersedeEvidence artifact-backed + error branches (invalid inputs, withdrawn, missing art, retired art, missing perms).
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, SourceKind: "bogus", QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid SourceKind expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, SourceID: "bad*id", QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid SourceID expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, inc2Caller("alice", PermEvidenceManage), SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEvidenceRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, inc2Caller("alice", PermEvidenceRead, PermEvidenceManage), SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("artifact supersede without PermArtifactRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: "evd-missing", ExpectedRevision: 1, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing predecessor expected ErrNotFound, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: 999, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale rev supersede expected ErrConflict, got %v", err)
	}
	evWLive, _ := store.GetEvidence("tenant-a", evW.EvidenceID)
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: evW.EvidenceID, ExpectedRevision: evWLive.Revision, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("withdrawn predecessor expected ErrForbiddenInvariant, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, SourceKind: "artifact", SourceID: "art-missing", QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing target artifact expected ErrNotFound, got %v", err)
	}
	pendArt, _ := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "raw"})
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, SourceKind: "artifact", SourceID: pendArt.ArtifactID, QualificationNote: "n", Rationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("pending target artifact expected ErrForbiddenInvariant, got %v", err)
	}
	// Successful artifact-backed supersession + legacy empty CustodyChain genesis synthesis!
	unlock, _ = store.lockAndReload(ctx)
	e1Mut := store.evidence[scopedKey{"tenant-a", ev1.EvidenceID}]
	e1Mut.CustodyChain = nil
	store.evidence[scopedKey{"tenant-a", ev1.EvidenceID}] = e1Mut
	_ = store.persistLocked()
	unlock()
	supArt, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: ev1.Revision, QualificationNote: "v2 artifact", Rationale: "re-indexed",
	})
	if err != nil || supArt.Successor.ContentDigest != art.DigestRef || len(supArt.Successor.CustodyChain) < 2 {
		t.Fatalf("artifact SupersedeEvidence: %+v err=%v", supArt, err)
	}

	// 5. PrepareEvidenceExportPackage edge guards: invalid input, missing perms, missing case/ev, unavailable, restricted, legacy empty custody chain.
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{CaseID: c.CaseID}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty EvidenceIDs expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, inc2Caller("alice", PermEvidenceExport), PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev2.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEvidenceRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: "case-missing", EvidenceIDs: []string{ev2.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing case export expected ErrNotFound, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{"evd-missing"}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing evidence export expected ErrNotFound, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, inc2Caller("alice", PermCaseRead, PermEvidenceRead, PermEvidenceExport), PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{supArt.Successor.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("artifact-backed evidence export without PermArtifactRead expected ErrUnauthorized, got %v", err)
	}
	// Mark ev2 restricted -> fails without AllowRestricted/PermEvidenceVerify, succeeds with both + genesis synthesis!
	unlock, _ = store.lockAndReload(ctx)
	e2Mut := store.evidence[scopedKey{"tenant-a", ev2.EvidenceID}]
	e2Mut.State = EvidenceRestricted
	e2Mut.CustodyChain = nil
	store.evidence[scopedKey{"tenant-a", ev2.EvidenceID}] = e2Mut
	eDraftMut := store.evidence[scopedKey{"tenant-a", evDraft.EvidenceID}]
	eDraftMut.State = EvidenceUnavailable
	store.evidence[scopedKey{"tenant-a", evDraft.EvidenceID}] = eDraftMut
	_ = store.persistLocked()
	unlock()
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evDraft.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("unavailable evidence export expected ErrForbiddenInvariant, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev2.EvidenceID}, Format: "json", Classification: "confidential", RecipientRef: "soc", Rationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("restricted evidence export without AllowRestricted expected ErrUnauthorized, got %v", err)
	}
	if pkgR, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{ev2.EvidenceID}, Format: "manifest", Classification: "restricted", RecipientRef: "soc", AllowRestricted: true, Rationale: "r",
	}); err != nil || len(pkgR.RedactionsApplied) != 1 || len(pkgR.Entries[0].CustodyChain) != 1 {
		t.Fatalf("authorized restricted evidence export failed: %+v err=%v", pkgR, err)
	}

	// 6. ResolveContest deterministic ContestNeedsCollection + ContestSuperseded + error branches!
	evNC, _, err := evSvc.ContestEvidence(ctx, bob, supArt.Successor.EvidenceID, "needs raw pcap")
	if err != nil {
		t.Fatalf("ContestEvidence supArt: %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: evNC.Contests[0].ContestID, ExpectedRevision: 0,
		Disposition: ContestNeedsCollection, ResolutionRationale: "r", CollectionRationale: "c",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("rev=0 ResolveContest expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: evNC.Contests[0].ContestID, ExpectedRevision: evNC.Revision,
		Disposition: ContestNeedsCollection, ResolutionRationale: "r", CollectionRationale: "",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("missing CollectionRationale expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, inc2Caller("carol", PermEvidenceRead, PermEvidenceVerify), ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: evNC.Contests[0].ContestID, ExpectedRevision: evNC.Revision,
		Disposition: ContestNeedsCollection, ResolutionRationale: "r", CollectionRationale: "collect",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermCollectionRequestManage expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, inc2Caller("carol", PermEvidenceVerify), ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: evNC.Contests[0].ContestID, ExpectedRevision: evNC.Revision,
		Disposition: ContestUpheld, ResolutionRationale: "r",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermEvidenceRead expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: "evd-missing", ContestID: "cnt-1", ExpectedRevision: 1, Disposition: ContestUpheld, ResolutionRationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing evidence expected ErrNotFound, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: "cnt-missing", ExpectedRevision: evNC.Revision, Disposition: ContestUpheld, ResolutionRationale: "r",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing contest expected ErrNotFound, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evW.EvidenceID, ContestID: "cnt-1", ExpectedRevision: evWLive.Revision, Disposition: ContestUpheld, ResolutionRationale: "r",
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("withdrawn evidence ResolveContest expected ErrForbiddenInvariant, got %v", err)
	}
	resNC, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evNC.EvidenceID, ContestID: evNC.Contests[0].ContestID, ExpectedRevision: evNC.Revision,
		Disposition: ContestNeedsCollection, ResolutionRationale: "need raw", CollectionRationale: "pull raw pcap",
	})
	if err != nil || resNC.CollectionDraft == nil || resNC.CollectionDraft.Executed || resNC.Evidence.QualificationState != QualNeedsCollection {
		t.Fatalf("ContestNeedsCollection failed: %+v err=%v", resNC, err)
	}

	// 7. WithdrawFinding error branches + closed Case + tamper tests on store.go!
	fTmp, _ := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Tmp", Summary: "Tmp sum", SupportingEvidenceIDs: []string{supArt.Successor.EvidenceID},
	})
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{FindingID: fTmp.FindingID, ExpectedRevision: 0, Rationale: "r"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("rev=0 WithdrawFinding expected ErrInvalidInput, got %v", err)
	}
	if _, err := findSvc.WithdrawFinding(ctx, inc2Caller("carol", PermFindingManage), WithdrawFindingRequest{FindingID: fTmp.FindingID, ExpectedRevision: fTmp.Revision, Rationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing PermFindingRead expected ErrUnauthorized, got %v", err)
	}
	pol.deny = true
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{FindingID: fTmp.FindingID, ExpectedRevision: fTmp.Revision, Rationale: "r"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("policy deny WithdrawFinding expected ErrUnauthorized, got %v", err)
	}
	pol.deny = false
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{FindingID: "fnd-missing", ExpectedRevision: 1, Rationale: "r"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Finding expected ErrNotFound, got %v", err)
	}
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{FindingID: fTmp.FindingID, ExpectedRevision: 999, Rationale: "r"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale rev WithdrawFinding expected ErrConflict, got %v", err)
	}
	// Close case -> WithdrawFinding, ResolveContest, SupersedeEvidence all reject closed Case!
	cLive, _ := store.GetCase("tenant-a", c.CaseID)
	_, _ = caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{CaseID: c.CaseID, ExpectedRevision: cLive.Revision, TargetState: CaseClosed, Rationale: "done"})
	if _, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{FindingID: fTmp.FindingID, ExpectedRevision: fTmp.Revision, Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("closed case WithdrawFinding expected ErrForbiddenInvariant, got %v", err)
	}
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{EvidenceID: resNC.Evidence.EvidenceID, ContestID: "cnt-1", ExpectedRevision: resNC.Evidence.Revision, Disposition: ContestUpheld, ResolutionRationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("closed case ResolveContest expected ErrForbiddenInvariant, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{OlderEvidenceID: resNC.Evidence.EvidenceID, ExpectedRevision: resNC.Evidence.Revision, QualificationNote: "n", Rationale: "r"}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("closed case SupersedeEvidence expected ErrForbiddenInvariant, got %v", err)
	}

	// 8. Store snapshot tamper validation tests covering new store.go guards!
	snapPath := filepath.Join(dir, "investigate-inc2.json")
	raw, _ := os.ReadFile(snapPath)
	mustFailTamper := func(label string, mutate func(*investigateStoreSnapshot)) {
		t.Helper()
		var s investigateStoreSnapshot
		_ = json.Unmarshal(raw, &s)
		mutate(&s)
		p := filepath.Join(dir, "tamper-"+label+".json")
		b, _ := json.Marshal(s)
		_ = os.WriteFile(p, b, 0o600)
		if _, err := NewFileInvestigateCaseStore(p); !errors.Is(err, ErrStoreInvalid) {
			t.Fatalf("tamper %s expected ErrStoreInvalid, got %v", label, err)
		}
	}
	mustFailTamper("bad-ent-alias", func(s *investigateStoreSnapshot) { s.Entities[0].Aliases = []string{"*bad"} })
	mustFailTamper("bad-ent-ann-ver", func(s *investigateStoreSnapshot) { s.Entities[0].Annotations[0].Version = 99 })
	mustFailTamper("bad-ent-ann-alias", func(s *investigateStoreSnapshot) { s.Entities[0].Annotations[0].Aliases = []string{"*bad"} })
	mustFailTamper("bad-ev-digest", func(s *investigateStoreSnapshot) { s.Evidence[0].ContentDigest = "api_key=sk-1234567890" })
	mustFailTamper("bad-ev-transform", func(s *investigateStoreSnapshot) { s.Evidence[0].Transformations = []string{"api_key=sk-1234567890"} })
	mustFailTamper("bad-ev-custody", func(s *investigateStoreSnapshot) { s.Evidence[0].CustodyChain = []CustodyEvent{{EventID: "bad*id"}} })
	mustFailTamper("bad-cnt-disp", func(s *investigateStoreSnapshot) {
		for i := range s.Evidence {
			for j := range s.Evidence[i].Contests {
				if s.Evidence[i].Contests[j].Resolved {
					s.Evidence[i].Contests[j].Disposition = "bogus"
				}
			}
		}
	})
	mustFailTamper("bad-find-withdrawn", func(s *investigateStoreSnapshot) { s.Findings[0].WithdrawnBy = "carol" })
	if _, err := sanitizeTransformations(make([]string, 33)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf(">32 transformations expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "edr", AcquisitionMethod: "cap", QualificationNote: "n", Transformations: []string{"api_key=sk-1234567890"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateEvidence secret transformation expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "edr", AcquisitionMethod: "cap", QualificationNote: "n", ContentDigest: "api_key=sk-1234567890",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateEvidence secret digest expected ErrInvalidInput, got %v", err)
	}
	// Reopen case to exercise ContestSuperseded + concurrent WithdrawFinding race + read-only store listers on non-empty saved view!
	cClosed, _ := store.GetCase("tenant-a", c.CaseID)
	if _, err := caseSvc.TransitionState(ctx, alice, TransitionCaseRequest{
		CaseID: c.CaseID, ExpectedRevision: cClosed.Revision, TargetState: CaseReopened, Rationale: "reopen",
	}); err != nil {
		t.Fatalf("reopen case: %v", err)
	}
	evSupC, _, err := evSvc.ContestEvidence(ctx, bob, supArt.Successor.EvidenceID, "superseded contest")
	if err != nil {
		t.Fatalf("ContestEvidence superseded: %v", err)
	}
	if rSup, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evSupC.EvidenceID, ContestID: evSupC.Contests[len(evSupC.Contests)-1].ContestID,
		ExpectedRevision: evSupC.Revision, Disposition: ContestSuperseded, ResolutionRationale: "resolved via supersession",
	}); err != nil || rSup.Evidence.QualificationState != QualInsufficient {
		t.Fatalf("ContestSuperseded failed: %+v err=%v", rSup, err)
	}
	fTmpLive, _ := store.GetFinding("tenant-a", fTmp.FindingID)
	var wg sync.WaitGroup
	wErrs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	for i := 0; i < 2; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			_, wErrs[i] = findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{
				FindingID: fTmp.FindingID, ExpectedRevision: fTmpLive.Revision, Rationale: "concurrent withdraw",
			})
		}()
	}
	close(start)
	wg.Wait()
	wWins, wConf := 0, 0
	for _, e := range wErrs {
		if e == nil {
			wWins++
		} else if errors.Is(e, ErrConflict) {
			wConf++
		} else {
			t.Fatalf("WithdrawFinding race unexpected error: %v", e)
		}
	}
	if wWins != 1 || wConf != 1 {
		t.Fatalf("WithdrawFinding race expected 1 win + 1 ErrConflict, got %d/%d", wWins, wConf)
	}
	// Also test PrepareArtifactExport with missing case (tamper/cross-tenant) & PrepareEntityPivot with IncludeAliases=false.
	if pNoAlias, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: PivotTargetEventSearch, IncludeAliases: false,
	}); err != nil || len(pNoAlias.Identifiers) != 1 {
		t.Fatalf("PrepareEntityPivot IncludeAliases=false expected 1 identifier, got %+v err=%v", pNoAlias, err)
	}
}

// TestIncrement2_L2Round1Remediations verifies every adversarial P1/P2/P3 finding caught in L2 Round 1.
func TestIncrement2_L2Round1Remediations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, _, hypSvc, objSvc, artSvc, evSvc, findSvc, _, _, c, artA, ev1, _ := inc2SeedCaseAndEvidence(t, dir)
	alice := inc2Caller("alice", inc2FullPerms()...)
	bob := inc2Caller("bob", inc2FullPerms()...)
	carol := inc2Caller("carol", inc2FullPerms()...)

	// P1-1 + P3-3: Canonical event-search `=` quoting/escaping, ?/control rejection, and >366d auto-derived clamp.
	entQ, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "hostname", `srv-"edge"\01 alpha`, EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity entQ: %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: entQ.EntityID, ExpectedRevision: entQ.Revision, Body: "bad tab", Aliases: []string{"bad\talias"}, Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("tab alias expected ErrInvalidInput, got %v", err)
	}
	if _, err := objSvc.AnnotateEntity(ctx, alice, AnnotateEntityRequest{
		EntityID: entQ.EntityID, ExpectedRevision: entQ.Revision, Body: "bad qmark", Aliases: []string{"???"}, Rationale: "r",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("wildcard ? alias expected ErrInvalidInput, got %v", err)
	}
	tOld := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	_, _ = objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{CaseID: c.CaseID, FromKind: "entity", FromID: entQ.EntityID, ToKind: "evidence", ToID: ev1.EvidenceID, RelationType: "observed", SourceRef: "s1", ObservedAt: tOld})
	_, _ = objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{CaseID: c.CaseID, FromKind: "entity", FromID: entQ.EntityID, ToKind: "evidence", ToID: ev1.EvidenceID, RelationType: "observed", SourceRef: "s2", ObservedAt: tNew})
	pivQ, err := objSvc.PrepareEntityPivot(ctx, alice, PrepareEntityPivotRequest{
		EntityID: entQ.EntityID, Target: PivotTargetEventSearch, IncludeAliases: true,
	})
	if err != nil {
		t.Fatalf("PrepareEntityPivot entQ: %v", err)
	}
	if strings.Contains(pivQ.QueryDraft, "==") || !strings.Contains(pivQ.QueryDraft, `entity_value = "srv-\"edge\"\\01 alpha"`) {
		t.Fatalf("unexpected escaped event-search draft: %s", pivQ.QueryDraft)
	}
	ps, _ := time.Parse(time.RFC3339, pivQ.TimeStart)
	pe, _ := time.Parse(time.RFC3339, pivQ.TimeEnd)
	if pe.Sub(ps) > 366*24*time.Hour {
		t.Fatalf("auto-derived time span exceeded 366d: %v", pe.Sub(ps))
	}

	// P1-2 + P2-3: ReviewAndQualify blocked while open contests exist + multi-contest ContestNeedsCollection returns draft & notifications!
	fBack, err := findSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Backed by ev1", Summary: "s", SupportingEvidenceIDs: []string{ev1.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding fBack: %v", err)
	}
	if _, err := findSvc.SubmitForReview(ctx, alice, fBack.FindingID, "review"); err != nil {
		t.Fatalf("SubmitForReview fBack: %v", err)
	}
	fBackConf, err := findSvc.ConfirmFinding(ctx, bob, ConfirmFindingRequest{FindingID: fBack.FindingID, ReviewMethod: "peer", Rationale: "ok"})
	if err != nil {
		t.Fatalf("ConfirmFinding fBack: %v", err)
	}
	evC1, _, err := evSvc.ContestEvidence(ctx, bob, ev1.EvidenceID, "contest 1")
	if err != nil {
		t.Fatalf("ContestEvidence 1: %v", err)
	}
	evC2, _, err := evSvc.ContestEvidence(ctx, carol, ev1.EvidenceID, "contest 2")
	if err != nil {
		t.Fatalf("ContestEvidence 2: %v", err)
	}
	// Bypass attempt via ReviewAndQualify MUST fail closed!
	if _, err := evSvc.ReviewAndQualify(ctx, alice, QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: QualQualified,
		Integrity: DimensionAssessment{Rating: "high", Rationale: "bypass"}, Relevance: DimensionAssessment{Rating: "high", Rationale: "bypass"},
		Reliability: DimensionAssessment{Rating: "high", Rationale: "bypass"}, Confidence: DimensionAssessment{Rating: "high", Rationale: "bypass"},
	}); !errors.Is(err, ErrForbiddenInvariant) {
		t.Fatalf("ReviewAndQualify with open contests expected ErrForbiddenInvariant, got %v", err)
	}
	// P2-3: Resolve contest 1 with ContestNeedsCollection while contest 2 remains open -> MUST still return CollectionDraft + NotifiedCount!
	resMulti, err := evSvc.ResolveContest(ctx, alice, ResolveContestRequest{
		EvidenceID: ev1.EvidenceID, ContestID: evC1.Contests[0].ContestID, ExpectedRevision: evC2.Revision,
		Disposition: ContestNeedsCollection, ResolutionRationale: "re-acquire raw", CollectionRationale: "collect signed copy",
	})
	if err != nil {
		t.Fatalf("ResolveContest multi needs-collection: %v", err)
	}
	if resMulti.Evidence.State != EvidenceContested || resMulti.CollectionDraft == nil || resMulti.NotifiedCount == 0 {
		t.Fatalf("multi-contest needs-collection expected contested + draft + notifications, got %+v", resMulti)
	}
	// Resolve contest 2 with ContestUpheld -> moves to EvidenceDraft / QualInsufficient.
	res2, err := evSvc.ResolveContest(ctx, bob, ResolveContestRequest{
		EvidenceID: ev1.EvidenceID, ContestID: evC2.Contests[1].ContestID, ExpectedRevision: resMulti.Evidence.Revision,
		Disposition: ContestUpheld, ResolutionRationale: "confirmed insufficient",
	})
	if err != nil || res2.Evidence.QualificationState != QualInsufficient {
		t.Fatalf("ResolveContest 2 expected QualInsufficient, got %+v err=%v", res2, err)
	}

	// P2-4: CompareHypotheses penalizes QualInsufficient backing evidence (never +5 unreviewed-support!).
	hIns, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c.CaseID, Statement: "H-insuff", ConfirmationCriteria: "c", RefutationCriteria: "r"})
	hBase, _ := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c.CaseID, Statement: "H-base", ConfirmationCriteria: "c", RefutationCriteria: "r"})
	_, _ = hypSvc.LinkEvidence(ctx, alice, hIns.HypothesisID, ev1.EvidenceID, "support", "weak link")
	compIns, err := hypSvc.CompareHypotheses(ctx, alice, c.CaseID, []string{hIns.HypothesisID, hBase.HypothesisID})
	if err != nil {
		t.Fatalf("CompareHypotheses insufficient: %v", err)
	}
	var insScore int
	for _, he := range compIns.Hypotheses {
		if he.HypothesisID == hIns.HypothesisID {
			insScore = he.ConfidenceScore
		}
	}
	if insScore >= 0 {
		t.Fatalf("QualInsufficient backing evidence must not award positive score, got %d", insScore)
	}
	foundInsTension := false
	for _, ten := range compIns.UnresolvedTensions {
		if ten.Kind == "insufficient-backing-evidence" {
			foundInsTension = true
		}
	}
	if !foundInsTension {
		t.Fatalf("expected insufficient-backing-evidence tension, got %+v", compIns.UnresolvedTensions)
	}

	// P1-4: 2-step DisputeFinding -> WithdrawFinding MUST STILL enforce PermFindingApprove + author SoD!
	fDisp, err := findSvc.DisputeFinding(ctx, alice, fBackConf.FindingID, "attempt downgrade")
	if err != nil || fDisp.State != FindingDisputed || fDisp.ReviewerRef != "bob" {
		t.Fatalf("DisputeFinding: %+v err=%v", fDisp, err)
	}
	// Original author alice CANNOT withdraw peer-confirmed-then-disputed finding (SoD)!
	if _, err := findSvc.WithdrawFinding(ctx, alice, WithdrawFindingRequest{
		FindingID: fDisp.FindingID, ExpectedRevision: fDisp.Revision, Rationale: "2-step author bypass",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("author 2-step withdraw expected ErrUnauthorized, got %v", err)
	}
	// Non-approver carol CANNOT withdraw peer-confirmed-then-disputed finding (missing PermFindingApprove)!
	carolNoApprove := inc2Caller("carol", PermFindingRead, PermFindingManage)
	if _, err := findSvc.WithdrawFinding(ctx, carolNoApprove, WithdrawFindingRequest{
		FindingID: fDisp.FindingID, ExpectedRevision: fDisp.Revision, Rationale: "missing approve",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("non-approver 2-step withdraw expected ErrUnauthorized, got %v", err)
	}
	// Independent approver carol WITH PermFindingApprove succeeds!
	if fW, err := findSvc.WithdrawFinding(ctx, carol, WithdrawFindingRequest{
		FindingID: fDisp.FindingID, ExpectedRevision: fDisp.Revision, Rationale: "independent approval",
	}); err != nil || fW.State != FindingWithdrawn {
		t.Fatalf("approver withdraw expected success, got %+v err=%v", fW, err)
	}

	// P1-3: Multi-hop restricted Artifact A -> B (restricted) -> C (derivative) & restricted Evidence preservation!
	artB, err := artSvc.CreateDerivative(ctx, alice, artA.ArtifactID, "decrypt", "tool", "pcap-plain", "sha256:b")
	if err != nil {
		t.Fatalf("CreateDerivative B: %v", err)
	}
	artC, err := artSvc.CreateDerivative(ctx, alice, artB.ArtifactID, "extract-strings", "tool", "txt", "sha256:c")
	if err != nil {
		t.Fatalf("CreateDerivative C: %v", err)
	}
	// Mark B as ArtifactRestricted.
	unlock, _ := store.lockAndReload(ctx)
	bRec := store.artifacts[scopedKey{"tenant-a", artB.ArtifactID}]
	bRec.State = ArtifactRestricted
	store.artifacts[scopedKey{"tenant-a", artB.ArtifactID}] = bRec
	_ = store.persistLocked()
	unlock()

	noManage := inc2Caller("bob", PermCaseRead, PermArtifactRead, PermSharedReportExport, PermEvidenceRead, PermEvidenceManage, PermEvidenceExport)
	// Exporting A with IncludeDerivatives=true MUST exclude BOTH B and C (no leak of C or B's ArtifactID!).
	pkgA, err := artSvc.PrepareArtifactExport(ctx, noManage, PrepareArtifactExportRequest{
		ArtifactID: artA.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "soc",
		IncludeDerivatives: true, AllowRestricted: false, Rationale: "check pruning",
	})
	if err != nil {
		t.Fatalf("PrepareArtifactExport A: %v", err)
	}
	for _, d := range pkgA.Derivatives {
		if d.ArtifactID == artB.ArtifactID || d.ArtifactID == artC.ArtifactID || d.ParentArtifactID == artB.ArtifactID {
			t.Fatalf("restricted subtree leaked through A -> B -> C: %+v", d)
		}
	}
	// Direct export of C MUST fail closed without restricted authorization!
	if _, err := artSvc.PrepareArtifactExport(ctx, noManage, PrepareArtifactExportRequest{
		ArtifactID: artC.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "soc", Rationale: "bypass C",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("direct export of derivative of restricted B expected ErrUnauthorized, got %v", err)
	}
	// Restricted-artifact-backed Evidence export & supersession enforcement!
	evRestrArt, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artC.ArtifactID,
		Origin: "edr", AcquisitionMethod: "extract", QualificationNote: "from C",
	})
	if err != nil {
		t.Fatalf("CreateEvidence from C: %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, noManage, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evRestrArt.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "soc", Rationale: "bypass",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("export of restricted-artifact-backed evidence expected ErrUnauthorized, got %v", err)
	}
	if _, err := evSvc.SupersedeEvidence(ctx, noManage, SupersedeEvidenceRequest{
		OlderEvidenceID: evRestrArt.EvidenceID, ExpectedRevision: evRestrArt.Revision, QualificationNote: "strip", Rationale: "bypass",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unprivileged supersede of restricted-artifact-backed evidence expected ErrUnauthorized, got %v", err)
	}
	supRestr, err := evSvc.SupersedeEvidence(ctx, alice, SupersedeEvidenceRequest{
		OlderEvidenceID: evRestrArt.EvidenceID, ExpectedRevision: evRestrArt.Revision, QualificationNote: "authorized v2", Rationale: "elevated",
	})
	if err != nil || supRestr.Successor.State != EvidenceRestricted {
		t.Fatalf("superseding restricted-lineage evidence must preserve EvidenceRestricted, got %+v err=%v", supRestr, err)
	}

	// P2-2: Legacy empty-CustodyChain Evidence keeps genesis "created" event across back-to-back exports!
	evLeg, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artA.ArtifactID,
		Origin: "edr", AcquisitionMethod: "capture", QualificationNote: "legacy",
	})
	if err != nil {
		t.Fatalf("CreateEvidence legacy: %v", err)
	}
	unlock, _ = store.lockAndReload(ctx)
	lRec := store.evidence[scopedKey{"tenant-a", evLeg.EvidenceID}]
	lRec.CustodyChain = nil
	store.evidence[scopedKey{"tenant-a", evLeg.EvidenceID}] = lRec
	_ = store.persistLocked()
	unlock()
	exp1, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evLeg.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "r1", Rationale: "first export",
	})
	if err != nil || len(exp1.Entries[0].CustodyChain) != 1 || exp1.Entries[0].CustodyChain[0].Action != "created" {
		t.Fatalf("first legacy export unexpected chain: %+v err=%v", exp1, err)
	}
	exp2, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evLeg.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "r2", Rationale: "second export",
	})
	if err != nil || len(exp2.Entries[0].CustodyChain) < 2 || exp2.Entries[0].CustodyChain[0].Action != "created" || exp2.Entries[0].CustodyChain[1].Action != "export-prepared" {
		t.Fatalf("second legacy export lost genesis created event: %+v err=%v", exp2, err)
	}

	// P1-2 + P1-4 + P3-1: Disk tamper tests for author self-dismissal, open contest on qualified evidence,
	// unresolved contest metadata, empty withdrawn finding fields, AI self-withdraw, >32 & duplicate aliases!
	snapPath := filepath.Join(dir, "investigate-inc2.json")
	raw, _ := os.ReadFile(snapPath)
	mustFail := func(label string, mutate func(*investigateStoreSnapshot)) {
		t.Helper()
		var s investigateStoreSnapshot
		_ = json.Unmarshal(raw, &s)
		mutate(&s)
		p := filepath.Join(dir, "l2-tamper-"+label+".json")
		b, _ := json.Marshal(s)
		_ = os.WriteFile(p, b, 0o600)
		if _, err := NewFileInvestigateCaseStore(p); !errors.Is(err, ErrStoreInvalid) {
			t.Fatalf("l2 tamper %s expected ErrStoreInvalid, got %v", label, err)
		}
	}
	mustFail("author-self-dismiss", func(s *investigateStoreSnapshot) {
		for i := range s.Evidence {
			if s.Evidence[i].EvidenceID == ev1.EvidenceID {
				s.Evidence[i].Contests = []EvidenceContest{{
					ContestID: "cnt-tamper", ContestedBy: "bob", Reason: "r", ContestedAt: tNew,
					Resolved: true, Disposition: string(ContestDismissed), ResolvedBy: s.Evidence[i].AuthorRef, Resolution: "self", ResolvedAt: tNew,
				}}
			}
		}
	})
	mustFail("empty-resolved-disposition", func(s *investigateStoreSnapshot) {
		for i := range s.Evidence {
			if s.Evidence[i].EvidenceID == ev1.EvidenceID {
				s.Evidence[i].Contests = []EvidenceContest{{
					ContestID: "cnt-tamper2", ContestedBy: "bob", Reason: "r", ContestedAt: tNew,
					Resolved: true, Disposition: "", ResolvedBy: "carol", Resolution: "ok", ResolvedAt: tNew,
				}}
			}
		}
	})
	mustFail("unresolved-with-metadata", func(s *investigateStoreSnapshot) {
		for i := range s.Evidence {
			if s.Evidence[i].EvidenceID == ev1.EvidenceID {
				s.Evidence[i].Contests = []EvidenceContest{{
					ContestID: "cnt-tamper3", ContestedBy: "bob", Reason: "r", ContestedAt: tNew,
					Resolved: false, ResolvedBy: "carol",
				}}
			}
		}
	})
	mustFail("qualified-with-open-contest", func(s *investigateStoreSnapshot) {
		for i := range s.Evidence {
			if s.Evidence[i].EvidenceID == ev1.EvidenceID {
				s.Evidence[i].State = EvidenceQualified
				s.Evidence[i].QualificationState = QualQualified
				s.Evidence[i].Contests = []EvidenceContest{{ContestID: "cnt-open", ContestedBy: "bob", Reason: "r", ContestedAt: tNew, Resolved: false}}
			}
		}
	})
	mustFail("withdrawn-empty-fields", func(s *investigateStoreSnapshot) {
		for i := range s.Findings {
			s.Findings[i].State = FindingWithdrawn
			s.Findings[i].WithdrawnBy = ""
			s.Findings[i].WithdrawReason = ""
			s.Findings[i].WithdrawnAt = nil
		}
	})
	mustFail("withdrawn-by-ai-agent", func(s *investigateStoreSnapshot) {
		now := tNew
		s.Findings[0].State = FindingWithdrawn
		s.Findings[0].AIProposed = true
		s.Findings[0].AgentRef = "agent-x"
		s.Findings[0].WithdrawnBy = "agent-x"
		s.Findings[0].WithdrawReason = "erase"
		s.Findings[0].WithdrawnAt = &now
	})
	mustFail("duplicate-entity-aliases", func(s *investigateStoreSnapshot) {
		s.Entities[0].Aliases = []string{"dup-a", "dup-a"}
	})
	mustFail("over32-entity-aliases", func(s *investigateStoreSnapshot) {
		many := make([]string, 33)
		for i := range many {
			many[i] = fmt.Sprintf("alias-%02d", i)
		}
		s.Entities[0].Aliases = many
	})
	mustFail("author-withdrew-peer-confirmed-finding", func(s *investigateStoreSnapshot) {
		now := tNew
		s.Findings[0].State = FindingWithdrawn
		s.Findings[0].ReviewerRef = "bob"
		s.Findings[0].AuthorRef = "alice"
		s.Findings[0].WithdrawnBy = "alice"
		s.Findings[0].WithdrawReason = "tampered self-withdraw"
		s.Findings[0].WithdrawnAt = &now
	})

	// P1-R2-1: Max-length QualificationNote (1000B) & ResolveContest ResolutionRationale (500B with needs-collection prefix = 517B)
	// MUST persist and reload cleanly without bricking FileInvestigateCaseStore, and raw-secret RecipientRef MUST be rejected!
	longNote := strings.Repeat("n", 1000)
	evLong, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: artA.ArtifactID,
		Origin: "edr", AcquisitionMethod: "capture", QualificationNote: longNote,
	})
	if err != nil {
		t.Fatalf("CreateEvidence 1000-byte QualificationNote: %v", err)
	}
	evLongC, _, err := evSvc.ContestEvidence(ctx, bob, evLong.EvidenceID, "contest long note evidence")
	if err != nil {
		t.Fatalf("ContestEvidence evLong: %v", err)
	}
	longRes := strings.Repeat("r", 500)
	if _, err := evSvc.ResolveContest(ctx, carol, ResolveContestRequest{
		EvidenceID: evLong.EvidenceID, ContestID: evLongC.Contests[0].ContestID, ExpectedRevision: evLongC.Revision,
		Disposition: ContestNeedsCollection, ResolutionRationale: longRes, CollectionRationale: "collect more",
	}); err != nil {
		t.Fatalf("ResolveContest 500-byte ResolutionRationale: %v", err)
	}
	if _, err := NewFileInvestigateCaseStore(snapPath); err != nil {
		t.Fatalf("FileInvestigateCaseStore reload after max-length custody rationales failed: %v", err)
	}
	synthSecretRef := "ghp_" + strings.Repeat("a", 36)
	if _, err := artSvc.PrepareArtifactExport(ctx, alice, PrepareArtifactExportRequest{
		ArtifactID: artA.ArtifactID, Format: "json", Classification: "internal",
		RecipientRef: synthSecretRef, Rationale: "secret recipient",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PrepareArtifactExport secret RecipientRef expected ErrInvalidInput, got %v", err)
	}
	if _, err := evSvc.PrepareEvidenceExportPackage(ctx, alice, PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{evLong.EvidenceID}, Format: "json", Classification: "internal",
		RecipientRef: synthSecretRef, Rationale: "secret recipient",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PrepareEvidenceExportPackage secret RecipientRef expected ErrInvalidInput, got %v", err)
	}
}
