package workbench

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

// TestIncrement2_InvestigateWorkspaceEndToEndDomainGaps exercises all 6 Increment 2 Investigate
// domain capabilities wired through the real first-party durable InvestigateWorkspace
// (UnifiedClass2Policy, StoreSourceAuthority, FileInvestigateCaseStore reload).
func TestIncrement2_InvestigateWorkspaceEndToEndDomainGaps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	opAuth := NewWorkspaceOperationAuthorizer()
	for _, actor := range []string{"alice", "bob", "carol"} {
		opAuth.GrantOperation(actor, "tenant-a", "prod", search.OpJobRead)
		opAuth.AllowSource(actor, "tenant-a", "prod", "src-edr")
	}
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("NewFileSourceSchemaCatalog: %v", err)
	}
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, nil)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}

	fullPerms := []string{
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		casequeue.PermEntityRead, casequeue.PermInvestigateEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermEvidenceRead, casequeue.PermEvidenceManage, casequeue.PermEvidenceVerify, casequeue.PermEvidenceExport,
		casequeue.PermFindingRead, casequeue.PermFindingAuthor, casequeue.PermFindingApprove, casequeue.PermFindingManage,
		casequeue.PermSearchExecute, casequeue.PermTimelineEntryRead, casequeue.PermSharedReportExport,
	}
	mkCaller := func(actor string) casequeue.CallerContext {
		return casequeue.CallerContext{
			ActorRef: actor, TenantRef: "tenant-a", EnvironmentRef: "prod",
			AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
			Permissions: fullPerms, CorrelationID: "corr-ws-" + actor,
		}
	}
	alice, bob, carol := mkCaller("alice"), mkCaller("bob"), mkCaller("carol")

	c, err := ws.Cases.CreateCase(ctx, alice, casequeue.CreateCaseRequest{
		HumanID: "CASE-WS-INC2", Title: "Workspace Inc2 E2E", Objective: "Verify all 6 Investigate gaps", Scope: "prod", OwnerRef: "alice",
	})
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	art, err := ws.Artifacts.RegisterArtifact(ctx, alice, casequeue.RegisterArtifactRequest{
		CaseID: c.CaseID, ArtifactType: "pcap", Origin: "edr", AcquisitionMethod: "capture", DigestRef: "sha256:abcd",
	})
	if err != nil {
		t.Fatalf("RegisterArtifact: %v", err)
	}
	// CAP-INV-105 PrepareArtifactExport wired through InvestigateWorkspace + UnifiedClass2Policy.
	ws.Policy.SetDenied(true)
	if _, err := ws.Artifacts.PrepareArtifactExport(ctx, alice, casequeue.PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "lead", Rationale: "denied",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("UnifiedClass2Policy deny expected ErrUnauthorized, got %v", err)
	}
	ws.Policy.SetDenied(false)
	aPkg, err := ws.Artifacts.PrepareArtifactExport(ctx, alice, casequeue.PrepareArtifactExportRequest{
		ArtifactID: art.ArtifactID, Format: "manifest", Classification: "internal", RecipientRef: "lead", Rationale: "export prep",
	})
	if err != nil || !aPkg.ReferenceOnly || !aPkg.Open014Compliant || aPkg.ExportEngineOwned {
		t.Fatalf("PrepareArtifactExport: %+v err=%v", aPkg, err)
	}

	// CAP-INV-104 AnnotateEntity + PrepareEntityPivot (verified against CMDR's own event-search parser & executor!).
	ent, err := ws.ObjectLinks.RegisterEntity(ctx, alice, c.CaseID, "hostname", `srv-"db"\01 alpha`, casequeue.EntityResolved)
	if err != nil {
		t.Fatalf("RegisterEntity: %v", err)
	}
	entAnn, err := ws.ObjectLinks.AnnotateEntity(ctx, alice, casequeue.AnnotateEntityRequest{
		EntityID: ent.EntityID, ExpectedRevision: ent.Revision, Body: "Primary DB node", Aliases: []string{"db01.prod"}, Rationale: "context",
	})
	if err != nil || len(entAnn.Annotations) != 1 {
		t.Fatalf("AnnotateEntity: %+v err=%v", entAnn, err)
	}
	pivStart := time.Now().UTC().Add(-time.Hour)
	pivEnd := time.Now().UTC()
	piv, err := ws.ObjectLinks.PrepareEntityPivot(ctx, alice, casequeue.PrepareEntityPivotRequest{
		EntityID: ent.EntityID, Target: casequeue.PivotTargetEventSearch, IncludeAliases: true,
		TimeStart: pivStart, TimeEnd: pivEnd,
	})
	if err != nil || !strings.Contains(piv.QueryDraft, `db01.prod`) || strings.Contains(piv.QueryDraft, "==") || !piv.PermissionTransferDenied {
		t.Fatalf("PrepareEntityPivot: %+v err=%v", piv, err)
	}
	if !search.ValidateQueryStructure(piv.QueryDraft) {
		t.Fatalf("PrepareEntityPivot QueryDraft failed canonical event-search ValidateQueryStructure (%q)", piv.QueryDraft)
	}
	if _, err := search.ParseQuery(piv.QueryDraft); err != nil {
		t.Fatalf("PrepareEntityPivot QueryDraft failed canonical event-search ParseQuery (%q): %v", piv.QueryDraft, err)
	}
	// Verify real search Create + Execute through InvestigateWorkspace.SearchCoordinator using the exact pivot QueryDraft!
	nowSearch := time.Now().UTC().Truncate(time.Second)
	if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr", DataSourceRef: "ds-edr",
		EventRef: "ev-piv-escaped-1", OccurredAt: nowSearch.Add(-15 * time.Minute), IngestedAt: nowSearch,
		SourceFields:     map[string]string{"entity_type": "hostname", "entity_value": `srv-"db"\01 alpha`},
		NormalizedFields: map[string]string{"entity_type": "hostname", "entity_value": `srv-"db"\01 alpha`},
		RawPayload:       []byte("raw"), RenderedPayload: []byte("rendered"),
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
	}); err != nil {
		t.Fatalf("TelemetryStore.PutEvent: %v", err)
	}
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr", Available: true, Stale: false, CheckedAt: nowSearch,
	}); err != nil {
		t.Fatalf("SetSourceFreshness: %v", err)
	}
	opAuth.GrantOperation("alice", "tenant-a", "prod", search.OpJobCreate)
	opAuth.GrantOperation("alice", "tenant-a", "prod", search.OpJobExecute)
	auditSearch := search.AuditContext{ActorRef: "alice", Rationale: "entity-pivot-roundtrip"}
	jobPiv, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: nowSearch.Add(-time.Hour).Format(time.RFC3339), TimeEnd: nowSearch.Add(time.Minute).Format(time.RFC3339),
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Permissions: makeAllPerms(), QueryPresent: true, QueryValid: true,
		QueryText: piv.QueryDraft, RequireQueryText: true, CorrelationID: "corr-piv", QueryVersion: "v1",
	}, auditSearch)
	if err != nil {
		t.Fatalf("SearchCoordinator.Create rejected PrepareEntityPivot QueryDraft (%q): %v", piv.QueryDraft, err)
	}
	jobPiv, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobPiv.ID, auditSearch)
	if err != nil || jobPiv.State != search.JobCompleted || len(jobPiv.ResultRefs) != 1 || jobPiv.ResultRefs[0].Ref != "ev-piv-escaped-1" {
		t.Fatalf("SearchCoordinator.Execute on escaped pivot draft expected 1 match ev-piv-escaped-1, got state=%s refs=%+v err=%v", jobPiv.State, jobPiv.ResultRefs, err)
	}

	// CAP-INV-107 + CAP-INV-108 + CAP-INV-103 + CAP-INV-109 wired through InvestigateWorkspace.
	ev1, err := ws.Evidence.CreateEvidence(ctx, alice, casequeue.CreateEvidenceRequest{
		CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID,
		Origin: "edr", AcquisitionMethod: "capture", QualificationNote: "v1",
	})
	if err != nil {
		t.Fatalf("CreateEvidence: %v", err)
	}
	q1, err := ws.Evidence.ReviewAndQualify(ctx, bob, casequeue.QualifyEvidenceRequest{
		EvidenceID: ev1.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity:   casequeue.DimensionAssessment{Rating: "high", Rationale: "ok"},
		Relevance:   casequeue.DimensionAssessment{Rating: "high", Rationale: "ok"},
		Reliability: casequeue.DimensionAssessment{Rating: "high", Rationale: "ok"},
		Confidence:  casequeue.DimensionAssessment{Rating: "high", Rationale: "ok"},
	})
	if err != nil {
		t.Fatalf("ReviewAndQualify: %v", err)
	}
	h1, _ := ws.Hypotheses.ProposeHypothesis(ctx, alice, casequeue.ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "H1", ConfirmationCriteria: "c1", RefutationCriteria: "r1",
	})
	h2, _ := ws.Hypotheses.ProposeHypothesis(ctx, alice, casequeue.ProposeHypothesisRequest{
		CaseID: c.CaseID, Statement: "H2", ConfirmationCriteria: "c2", RefutationCriteria: "r2",
	})
	_, _ = ws.Hypotheses.LinkEvidence(ctx, alice, h1.HypothesisID, ev1.EvidenceID, "support", "pro")
	_, _ = ws.Hypotheses.LinkEvidence(ctx, alice, h2.HypothesisID, ev1.EvidenceID, "contradiction", "con")
	comp, err := ws.Hypotheses.CompareHypotheses(ctx, alice, c.CaseID, []string{h1.HypothesisID, h2.HypothesisID})
	if err != nil || len(comp.SharedEvidenceIDs) != 1 || len(comp.UnresolvedTensions) == 0 {
		t.Fatalf("CompareHypotheses: %+v err=%v", comp, err)
	}

	evCont, _, err := ws.Evidence.ContestEvidence(ctx, bob, q1.Evidence.EvidenceID, "verify hash")
	if err != nil {
		t.Fatalf("ContestEvidence: %v", err)
	}
	resCont, err := ws.Evidence.ResolveContest(ctx, carol, casequeue.ResolveContestRequest{
		EvidenceID: ev1.EvidenceID, ContestID: evCont.Contests[0].ContestID, ExpectedRevision: evCont.Revision,
		Disposition: casequeue.ContestUpheld, ResolutionRationale: "re-acquire required",
	})
	if err != nil || !resCont.ResolvedContest.Resolved {
		t.Fatalf("ResolveContest: %+v err=%v", resCont, err)
	}
	sup, err := ws.Evidence.SupersedeEvidence(ctx, alice, casequeue.SupersedeEvidenceRequest{
		OlderEvidenceID: ev1.EvidenceID, ExpectedRevision: resCont.Evidence.Revision,
		QualificationNote: "re-acquired v2", Rationale: "replaced after contest",
	})
	if err != nil || sup.Successor.Version != 2 || len(sup.Successor.CustodyChain) < 2 {
		t.Fatalf("SupersedeEvidence: %+v err=%v", sup, err)
	}
	ePkg, err := ws.Evidence.PrepareEvidenceExportPackage(ctx, alice, casequeue.PrepareEvidenceExportRequest{
		CaseID: c.CaseID, EvidenceIDs: []string{sup.Successor.EvidenceID}, Format: "json", Classification: "internal", RecipientRef: "counsel", Rationale: "export",
	})
	if err != nil || len(ePkg.Entries) != 1 || ePkg.ExportEngineOwned {
		t.Fatalf("PrepareEvidenceExportPackage: %+v err=%v", ePkg, err)
	}
	f1, err := ws.Findings.AuthorFinding(ctx, alice, casequeue.AuthorFindingRequest{
		CaseID: c.CaseID, Title: "Draft finding", Summary: "Initial summary", SupportingEvidenceIDs: []string{sup.Successor.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding: %v", err)
	}
	fWith, err := ws.Findings.WithdrawFinding(ctx, carol, casequeue.WithdrawFindingRequest{
		FindingID: f1.FindingID, ExpectedRevision: f1.Revision, Rationale: "superseded by new intel",
	})
	if err != nil || fWith.State != casequeue.FindingWithdrawn {
		t.Fatalf("WithdrawFinding: %+v err=%v", fWith, err)
	}

	// Re-open entire workspace from disk and verify zero data loss!
	ws2, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, nil)
	if err != nil {
		t.Fatalf("reload InvestigateWorkspace: %v", err)
	}
	if len(ws2.CaseStore.ListEntitiesForCase("tenant-a", c.CaseID)) != 1 ||
		len(ws2.CaseStore.ListEvidenceForCase("tenant-a", c.CaseID)) != 2 ||
		len(ws2.CaseStore.ListFindingsForCase("tenant-a", c.CaseID)) != 1 {
		t.Fatalf("reloaded workspace counts mismatch")
	}
}
