package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type e2eOpAuthorizer struct {
	deny map[string]bool
}

func (a *e2eOpAuthorizer) AuthorizeOperation(ctx context.Context, req search.OperationAuthRequest) error {
	if ctx == nil || ctx.Err() != nil {
		return context.Canceled
	}
	if a.deny[req.ActorRef] {
		return errors.New("operation denied")
	}
	return nil
}

type e2eSchemaCatalog struct {
	fields map[string][]string
}

func (c e2eSchemaCatalog) ResolveSourceSchema(_ context.Context, tenantRef, sourceID string, fieldNames []string) (savedquery.ResolvedSource, error) {
	known, ok := c.fields[sourceID]
	if !ok {
		return savedquery.ResolvedSource{Exists: false, Allowed: false}, nil
	}
	set := map[string]bool{}
	for _, f := range known {
		set[f] = true
	}
	outFields := make([]savedquery.ResolvedField, 0, len(fieldNames))
	for _, fn := range fieldNames {
		st := savedquery.FieldMissing
		if set[fn] {
			st = savedquery.FieldAvailable
		}
		outFields = append(outFields, savedquery.ResolvedField{Name: fn, State: st, Allowed: true})
	}
	return savedquery.ResolvedSource{
		Exists: true, Allowed: true, TenantRef: tenantRef, EnvironmentRef: "prod",
		State: savedquery.SourceAvailable, Fields: outFields,
	}, nil
}

type e2eIncidentPort struct {
	incidents map[string]casequeue.ResolvedIncident
}

func (p e2eIncidentPort) ResolveIncidentReadOnly(_ context.Context, tenantRef, envRef, incidentID string) (casequeue.ResolvedIncident, error) {
	inc, ok := p.incidents[incidentID]
	if !ok || inc.TenantRef != tenantRef || (inc.EnvironmentRef != "" && inc.EnvironmentRef != envRef) {
		return casequeue.ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	return inc, nil
}

type e2eInspectionAccess struct {
	session inspectionhost.Session
	denied  bool
}

func (a *e2eInspectionAccess) ResolveInspectionSession(r *http.Request) (context.Context, inspectionhost.Session, error) {
	if a.denied {
		return nil, inspectionhost.Session{}, errors.New("session denied")
	}
	return r.Context(), a.session, nil
}

func (a *e2eInspectionAccess) CanReadSearchJobSource(_ context.Context, _ inspectionhost.Session, _, _ string) (bool, error) {
	return !a.denied, nil
}

func (a *e2eInspectionAccess) EvaluateTelemetryAccess(_ context.Context, _ inspectionhost.Session, _, _ string) (inspectionhost.TelemetryAccessDecision, error) {
	if a.denied {
		return inspectionhost.TelemetryAccessDecision{Allowed: false}, nil
	}
	return inspectionhost.TelemetryAccessDecision{
		Allowed:        true,
		RawDecision:    inspection.AccessAllow,
		RenderDecision: inspection.AccessAllow,
	}, nil
}

func seedTelemetry(t *testing.T, ws *InvestigateWorkspace, now time.Time) {
	t.Helper()
	ctx := context.Background()
	records := []search.TelemetryRecord{
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-edr", DataSourceRef: "ds-edr",
			EventRef: "ev-edr-1", OccurredAt: now.Add(-15 * time.Minute), IngestedAt: now,
			SourceFields:     map[string]string{"host": "ws-01", "action": "process_start", "user": "svc-deploy"},
			NormalizedFields: map[string]string{"host.name": "ws-01", "event.action": "process_start"},
			RawPayload:       []byte("raw: host=ws-01 action=process_start"), RenderedPayload: []byte("rendered: ws-01 process_start"),
			ParserRef: "parser-edr-v1", ParserVersion: "1.0.0", ParserStatus: "ok",
		},
		{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", DataSourceRef: "ds-dns",
			EventRef: "ev-dns-1", OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now,
			SourceFields:     map[string]string{"host": "ws-01", "domain": "c2.invalid", "action": "dns_query"},
			NormalizedFields: map[string]string{"host.name": "ws-01", "dns.question": "c2.invalid"},
			RawPayload:       []byte("raw: host=ws-01 domain=c2.invalid"), RenderedPayload: []byte("rendered: ws-01 dns c2.invalid"),
			ParserRef: "parser-dns-v1", ParserVersion: "1.0.0", ParserStatus: "ok",
		},
	}
	for _, r := range records {
		if err := ws.TelemetryStore.PutEvent(ctx, r); err != nil {
			t.Fatalf("PutEvent %s: %v", r.EventRef, err)
		}
	}
	for _, src := range []string{"src-edr", "src-dns"} {
		if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Source: src, Available: true, Stale: false, CheckedAt: now,
		}); err != nil {
			t.Fatalf("SetSourceFreshness %s: %v", src, err)
		}
	}
}

func makeAllPerms() []string {
	return []string{
		search.PermissionSearchExecute, search.PermissionQueryRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionSearchJobRead,
		savedquery.PermissionQueryRead, savedquery.PermissionQueryManage,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		casequeue.PermEntityRead, casequeue.PermInvestigateEntityManage, casequeue.PermSharedEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermEvidenceRead, casequeue.PermEvidenceManage, casequeue.PermEvidenceVerify, casequeue.PermCollectionRequestManage,
		casequeue.PermFindingRead, casequeue.PermFindingAuthor, casequeue.PermFindingApprove, casequeue.PermFindingManage,
		casequeue.PermSavedViewRead, casequeue.PermSavedViewManage,
		casequeue.PermIncidentRead, casequeue.PermActionRequestCreate,
		"perm.shared-capabilities.timeline-entry.read", timeline.PermTimelineManage, timeline.PermReportManage,
	}
}

// TestAuthorizedInvestigateJourneysAtoEAndAdversarial certifies Parcours A, B, C, D, E end-to-end
// across all seven Investigate runtime modules without any AI provider, including durable reload and revocation.
func TestAuthorizedInvestigateJourneysAtoEAndAdversarial(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	opAuth := &e2eOpAuthorizer{deny: map[string]bool{}}
	schema := e2eSchemaCatalog{fields: map[string][]string{
		"src-edr": {"host", "action", "user"},
		"src-dns": {"host", "domain", "action"},
	}}
	incPort := e2eIncidentPort{incidents: map[string]casequeue.ResolvedIncident{
		"inc-42": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: "available", Priority: "high", Impact: "medium", Owner: "cmd-1", UpdatedAt: "2026-12-10T10:00:00Z"},
	}}
	ws, err := NewInvestigateWorkspace(dir, opAuth, schema, incPort)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	if _, err := NewInvestigateWorkspace("relative", opAuth, schema, incPort); err == nil {
		t.Fatalf("expected relative dir rejected")
	}

	now := time.Now().UTC().Truncate(time.Second)
	seedTelemetry(t, ws, now)
	fromStr := now.Add(-1 * time.Hour).Format(time.RFC3339)
	toStr := now.Add(1 * time.Hour).Format(time.RFC3339)
	allPerms := makeAllPerms()

	// =========================================================================
	// PARCOURS A: Event Search -> Results -> Event Inspector HTTP -> Pivot ->
	//             New Search -> Saved Query Asset -> Re-execution via Event Search
	// =========================================================================
	audit := search.AuditContext{ActorRef: "alice", Rationale: "parcours-a-initial-search"}
	jobA, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: fromStr, TimeEnd: toStr,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Permissions: allPerms, QueryPresent: true, QueryValid: true,
		QueryText: `host="ws-01"`, RequireQueryText: true,
		CorrelationID: "corr-a1", QueryVersion: "v1",
	}, audit)
	if err != nil {
		t.Fatalf("Parcours A Create job: %v", err)
	}
	jobA, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobA.ID, audit)
	if err != nil || jobA.State != search.JobCompleted || len(jobA.ResultRefs) != 1 {
		t.Fatalf("Parcours A Execute job: state=%s refs=%d err=%v", jobA.State, len(jobA.ResultRefs), err)
	}

	// Inspect event via real Event Inspection HTTP host (SearchJobStoreOwner + TelemetryStoreOwner).
	inspAccess := &e2eInspectionAccess{session: inspectionhost.Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}}
	inspHandler, err := ws.NewInspectionHTTPHandler(inspAccess, inspAccess, inspAccess)
	if err != nil {
		t.Fatalf("NewInspectionHTTPHandler: %v", err)
	}
	inspBody, _ := json.Marshal(inspectionhost.Request{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-edr-1",
		JobID: jobA.ID, RunID: jobA.RunID, CorrelationID: "corr-a1", SourceHint: "src-edr",
	})
	inspReq := httptest.NewRequest(http.MethodPost, "/investigate/event-inspection", bytes.NewReader(inspBody))
	inspReq.Header.Set("Content-Type", "application/json")
	recInsp := httptest.NewRecorder()
	inspHandler.ServeHTTP(recInsp, inspReq)
	if recInsp.Code != http.StatusOK {
		t.Fatalf("Parcours A Event Inspection HTTP status=%d body=%s", recInsp.Code, recInsp.Body.String())
	}

	// Pivot on host="ws-01" -> Save Query Asset -> Re-execute via Event Search!
	sqaCaller := savedquery.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms,
	}
	asset, sqaCode := ws.QueryAssets.CreateDraft(ctx, sqaCaller, savedquery.CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
		Name: "Host DNS Pivot", Description: "Pivot DNS activity for target host",
		QueryText:              `host="{{target_host}}" AND action="dns_query"`,
		Parameters:             []savedquery.ParameterSpec{{Name: "target_host", Kind: "string", Required: true}},
		RequiredSourceIDs:      []string{"src-dns"},
		RequiredFieldsBySource: map[string][]string{"src-dns": {"host", "action"}},
	})
	if sqaCode != savedquery.ErrorNone || asset == nil {
		t.Fatalf("Parcours A CreateDraft saved query: code=%s", sqaCode)
	}
	asset, sqaCode = ws.QueryAssets.ValidateCompatibility(ctx, sqaCaller, "tenant-a", asset.AssetID, "corr-a1b")
	if sqaCode != savedquery.ErrorNone || asset == nil {
		t.Fatalf("Parcours A ValidateCompatibility: code=%s", sqaCode)
	}
	execResp, execCode := ws.QueryAssets.ExecuteViaEventSearch(ctx, sqaCaller, savedquery.ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", AssetID: asset.AssetID,
		TimeStart: fromStr, TimeEnd: toStr, AuthorizedSources: []string{"src-dns"},
		ParameterValues: []savedquery.ParameterValue{{Name: "target_host", OpaqueValue: []byte("ws-01")}},
		Rationale:       "parcours-a-pivot-rerun", CorrelationID: "corr-a2",
	})
	if execCode != savedquery.ErrorNone || execResp.Job.State != search.JobCompleted || len(execResp.Job.ResultRefs) != 1 {
		t.Fatalf("Parcours A ExecuteViaEventSearch: code=%s state=%s refs=%d", execCode, execResp.Job.State, len(execResp.Job.ResultRefs))
	}
	hist, hCode := ws.QueryAssets.ListExecutionHistory(ctx, sqaCaller, "tenant-a", asset.AssetID)
	if hCode != savedquery.ErrorNone || len(hist) != 1 {
		t.Fatalf("Parcours A execution history: code=%s len=%d", hCode, len(hist))
	}

	// =========================================================================
	// PARCOURS B: Event Search -> Select -> Case Workspace -> Sourced Link ->
	//             Artifact/Evidence/Finding (SoD) -> Timeline (Observed/Inferred/Correct/Dispute) -> Exact Return
	// =========================================================================
	aliceCase := casequeue.CallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms, CorrelationID: "corr-b1",
	}
	bobCase := aliceCase
	bobCase.ActorRef = "bob"

	caseB, err := ws.Cases.CreateCase(ctx, aliceCase, casequeue.CreateCaseRequest{
		HumanID: "CASE-B1", Title: "WS-01 C2 Beaconing", Objective: "Verify C2 channel", Scope: "ws-01",
	})
	if err != nil {
		t.Fatalf("Parcours B CreateCase: %v", err)
	}
	if _, err := ws.Cases.LinkIncident(ctx, aliceCase, caseB.CaseID, caseB.Revision, "inc-42", "linked command incident"); err != nil {
		t.Fatalf("Parcours B LinkIncident: %v", err)
	}
	caseB, _ = ws.CaseStore.GetCase("tenant-a", caseB.CaseID)

	linkPolB := search.NewCanonicalTelemetryReadPolicy()
	linkPolB.GrantScope("alice", "tenant-a", "prod", true, true, false, true, true)
	linkPolB.GrantSource("alice", "tenant-a", "prod", "src-dns")
	linkDraft, err := search.PrepareCaseResultLink(ctx, ws.JobStore, ws.Policy, search.CaseResultLinkRequest{
		Policy: linkPolB, ExecutionStore: ws.ExecutionStore,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"src-dns"}, Permissions: allPerms,
		ActorRef: "alice", JobID: execResp.Job.ID, CaseRef: caseB.CaseID,
		SelectedEventRefs: []string{"ev-dns-1"}, Rationale: "c2 beacon event", CorrelationID: "corr-b2",
		HandoffStore: ws.SearchHandoffStore,
	})
	if err != nil || linkDraft.AutoCreatedEvidence || linkDraft.EventMutated {
		t.Fatalf("Parcours B PrepareCaseResultLink: %v", err)
	}
	caseB, err = ws.Cases.AcceptEventSearchLink(ctx, aliceCase, caseB.Revision, &linkDraft)
	if err != nil || len(caseB.EventLinks) != 1 {
		t.Fatalf("Parcours B AcceptEventSearchLink: %v", err)
	}
	// Artifact -> Evidence -> 4-dim Qualification -> Hypothesis -> Finding (SoD bob approves alice's finding).
	artB, err := ws.Artifacts.RegisterArtifact(ctx, aliceCase, casequeue.RegisterArtifactRequest{
		CaseID: caseB.CaseID, ArtifactType: "dns-capture", Origin: "event:src-dns@ev-dns-1", AcquisitionMethod: "sensor-export",
	})
	if err != nil {
		t.Fatalf("Parcours B RegisterArtifact: %v", err)
	}
	evB, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseB.CaseID, SourceKind: "artifact", SourceID: artB.ArtifactID,
		Origin: artB.Origin, AcquisitionMethod: artB.AcquisitionMethod, QualificationNote: "dns beacon log",
	})
	if err != nil {
		t.Fatalf("Parcours B CreateEvidence: %v", err)
	}
	if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
		EvidenceID: evB.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity:   casequeue.DimensionAssessment{Rating: "intact", Rationale: "hash verified"},
		Relevance:   casequeue.DimensionAssessment{Rating: "high", Rationale: "direct c2 lookup"},
		Reliability: casequeue.DimensionAssessment{Rating: "high", Rationale: "authoritative resolver"},
		Confidence:  casequeue.DimensionAssessment{Rating: "high", Rationale: "corroborated"},
	}); err != nil {
		t.Fatalf("Parcours B ReviewAndQualify: %v", err)
	}
	hypB, err := ws.Hypotheses.ProposeHypothesis(ctx, aliceCase, casequeue.ProposeHypothesisRequest{
		CaseID: caseB.CaseID, Statement: "ws-01 communicates with C2",
		ConfirmationCriteria: "verified DNS query", RefutationCriteria: "benign CDN",
	})
	if err != nil {
		t.Fatalf("Parcours B ProposeHypothesis: %v", err)
	}
	fndB, err := ws.Findings.AuthorFinding(ctx, aliceCase, casequeue.AuthorFindingRequest{
		CaseID: caseB.CaseID, Title: "Confirmed C2 DNS query", Summary: "ws-01 queried c2.invalid",
		SupportingEvidenceIDs: []string{evB.EvidenceID}, HypothesisIDs: []string{hypB.HypothesisID},
	})
	if err != nil {
		t.Fatalf("Parcours B AuthorFinding: %v", err)
	}
	fndB, err = ws.Findings.SubmitForReview(ctx, aliceCase, fndB.FindingID, "submit")
	if err != nil {
		t.Fatalf("Parcours B SubmitForReview: %v", err)
	}
	fndB, err = ws.Findings.ConfirmFinding(ctx, bobCase, casequeue.ConfirmFindingRequest{
		FindingID: fndB.FindingID, ReviewMethod: "peer-review", Rationale: "verified",
	})
	if err != nil || fndB.State != casequeue.FindingConfirmed || fndB.CreatedDecision {
		t.Fatalf("Parcours B ConfirmFinding: %v", err)
	}

	// Add Timeline entries across all canonical source kinds (event, artifact, evidence, hypothesis, finding).
	aliceTL := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms, CorrelationID: "corr-b3",
	}
	tlEv, err := ws.TimelineMutations.CreateEntry(ctx, aliceTL, timeline.CreateTimelineEntryRequest{
		CaseID: caseB.CaseID, Kind: "observed", SourceTime: now.Add(-10 * time.Minute).Format(time.RFC3339), Timezone: "Z",
		SourceRef: "event:src-dns@ev-dns-1", Provenance: "dns-sensor", Rationale: "c2 lookup",
	})
	if err != nil {
		t.Fatalf("Parcours B CreateEntry event: %v", err)
	}
	for _, item := range []struct{ kind, ref string }{
		{"user-action", "artifact:" + artB.ArtifactID},
		{"user-action", "evidence:" + evB.EvidenceID},
		{"inferred", "hypothesis:" + hypB.HypothesisID},
		{"user-action", "finding:" + fndB.FindingID},
	} {
		if _, err := ws.TimelineMutations.CreateEntry(ctx, aliceTL, timeline.CreateTimelineEntryRequest{
			CaseID: caseB.CaseID, Kind: item.kind, SourceTime: now.Add(-5 * time.Minute).Format(time.RFC3339), Timezone: "Z",
			SourceRef: item.ref, Provenance: "investigate-case", Rationale: "timeline link",
		}); err != nil {
			t.Fatalf("Parcours B CreateEntry %s: %v", item.ref, err)
		}
	}
	tlCorr, err := ws.TimelineMutations.CorrectEntry(ctx, aliceTL, timeline.CorrectTimelineEntryRequest{
		PredecessorID: tlEv.Entry.ID, SourceTime: now.Add(-9 * time.Minute).Format(time.RFC3339), Timezone: "Z",
		Provenance: "dns-sensor-ntp", Reason: "ntp drift adjustment",
	})
	if err != nil || tlCorr.Entry.Version != 2 {
		t.Fatalf("Parcours B CorrectEntry: %v", err)
	}

	// =========================================================================
	// PARCOURS C: Hunt -> Search -> Hypothesis -> Conclusion -> Selective Case Promotion
	// =========================================================================
	huntCaller := hunt.CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: allPerms,
	}
	hRec, hCodeC := ws.Hunts.CreateDraft(ctx, huntCaller, hunt.CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Question: "Are endpoints beaconing to c2.invalid?",
		Scope: "corp-endpoints", TimeStart: fromStr, TimeEnd: toStr, Objectives: []string{"check dns"},
	})
	if hCodeC != hunt.ErrorNone {
		t.Fatalf("Parcours C CreateDraft hunt: %s", hCodeC)
	}
	hRec, hCodeC = ws.Hunts.TransitionState(ctx, huntCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hRec.HuntID,
		ExpectedRevision: hRec.Revision, TargetState: hunt.HuntStateActive,
	})
	if hCodeC != hunt.ErrorNone {
		t.Fatalf("Parcours C Activate hunt: %s", hCodeC)
	}
	hRec, huntJob, hCodeC := ws.Hunts.LaunchSearch(ctx, huntCaller, hunt.LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hRec.HuntID, ExpectedRevision: hRec.Revision,
		SavedAssetID: asset.AssetID, AuthorizedSources: []string{"src-dns"},
		ParameterValues: []savedquery.ParameterValue{{Name: "target_host", OpaqueValue: []byte("ws-01")}},
		Rationale:       "parcours-c-hunt-search",
	})
	if hCodeC != hunt.ErrorNone || huntJob.State != search.JobCompleted {
		t.Fatalf("Parcours C LaunchSearch: code=%s state=%s", hCodeC, huntJob.State)
	}
	hRec, hCodeC = ws.Hunts.TransitionState(ctx, huntCaller, hunt.TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hRec.HuntID, ExpectedRevision: hRec.Revision,
		TargetState: hunt.HuntStateCompleted, Conclusion: "Beacon confirmed on ws-01",
	})
	if hCodeC != hunt.ErrorNone {
		t.Fatalf("Parcours C Complete hunt: %s", hCodeC)
	}
	promPkg, pCode := ws.Hunts.PrepareCasePromotion(ctx, huntCaller, hunt.PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hRec.HuntID,
		SelectedRefs:      []hunt.ReferenceSelector{{Kind: hunt.ReferenceSearchJob, ID: huntJob.ID}},
		SelectedEventRefs: []string{"ev-dns-1"}, AuthorizedSources: []string{"src-dns"},
		Summary: "Promote verified DNS beacon to Case",
	})
	if pCode != hunt.ErrorNone || promPkg == nil || promPkg.HuntMutatedIntoCase || promPkg.AutoConfirmedFinding {
		t.Fatalf("Parcours C PrepareCasePromotion: code=%s", pCode)
	}
	caseC, err := ws.Cases.AcceptHuntPromotion(ctx, aliceCase, promPkg, "Hunt Promoted Case")
	if err != nil || len(caseC.HuntLinks) != 1 || len(caseC.HuntLinks[0].SelectedReferences) != 1 ||
		caseC.HuntLinks[0].SelectedReferences[0].ID != huntJob.ID || caseC.HuntLinks[0].SelectedReferences[0].Version != "v1" ||
		caseC.HuntLinks[0].SelectedReferences[0].ProvenanceRef != huntJob.RunID ||
		len(caseC.EventLinks) != 1 || caseC.EventLinks[0].SourceRef != "src-dns" || caseC.EventLinks[0].EventRef != "ev-dns-1" {
		t.Fatalf("Parcours C AcceptHuntPromotion: %+v err=%v", caseC, err)
	}
	// Codex P2-1 + INV-C05: promoted Hunt event carries real telemetry source "src-dns" and preserves composite source@eventRef!
	if identC, err := ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", caseC.CaseID, "event:src-dns@ev-dns-1"); err != nil || identC.ObjectID != "src-dns@ev-dns-1" {
		t.Fatalf("Parcours C promoted event must resolve under real composite source@eventRef: %+v err=%v", identC, err)
	}
	if _, err := ws.TimelineMutations.CreateEntry(ctx, aliceTL, timeline.CreateTimelineEntryRequest{
		CaseID: caseC.CaseID, Kind: "observed", SourceTime: now.Format(time.RFC3339Nano), Timezone: "UTC",
		SourceRef: "event:src-dns@ev-dns-1", Provenance: "hunt-promoted-dns", Rationale: "promoted event on caseC timeline",
	}); err != nil {
		t.Fatalf("Parcours C timeline entry on promoted Hunt event failed: %v", err)
	}

	// =========================================================================
	// PARCOURS D: Case Queue -> Saved View -> OpenCaseWorkspace -> Timeline HTTP ->
	//             Navigate Authorized Source -> RestoreCaseQueue Exact Return
	// =========================================================================
	svD, err := ws.SavedViews.SaveView(ctx, aliceCase, casequeue.SaveViewRequest{
		ViewID: "view-d", Name: "Open Cases", Version: "v1", SharedWith: []string{"bob"},
		Fields:  []casequeue.SavedViewField{{Name: "title", AccessDecision: "allow"}, {Name: "status", AccessDecision: "allow"}},
		Filters: []casequeue.SavedViewFilter{{Field: "status", Values: []string{"open"}, AccessDecision: "allow"}},
		Sort:    []casequeue.SavedViewSort{{Field: "updated_at", Direction: "desc", AccessDecision: "allow"}},
	})
	if err != nil {
		t.Fatalf("Parcours D SaveView: %v", err)
	}
	cqResolver := &casequeue.CanonicalCaseQueueResolver{Store: ws.CaseStore, Incidents: incPort, Caller: aliceCase}
	cqIn := casequeue.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		SavedView: &casequeue.SavedView{ID: svD.ViewID, TenantRef: "tenant-a", Version: "v1"},
		Cases: []casequeue.CaseSnapshot{
			{ID: caseB.CaseID, TenantRef: "tenant-a", Incident: &casequeue.IncidentContext{ID: "inc-42"}, Findings: []casequeue.FindingContext{{ID: fndB.FindingID, CaseID: caseB.CaseID}}},
			{ID: caseC.CaseID, TenantRef: "tenant-a"},
		},
	}
	handoff := casequeue.OpenCaseWorkspaceAuthorized(ctx, cqIn, caseB.CaseID, 42, casequeue.OriginCaseQueue, cqResolver)
	if !handoff.Allowed || !handoff.Handoff.Authoritative {
		t.Fatalf("Parcours D OpenCaseWorkspaceAuthorized failed: %+v", handoff)
	}
	tlHTTP, err := ws.NewTimelineHTTPHandlers(func(*http.Request) (timeline.PrincipalIdentity, error) { return aliceTL, nil })
	if err != nil {
		t.Fatalf("Parcours D NewTimelineHTTPHandlers: %v", err)
	}
	recCases := httptest.NewRecorder()
	tlHTTP.Cases.ServeHTTP(recCases, httptest.NewRequest(http.MethodGet, "/cases", nil))
	if recCases.Code != http.StatusOK {
		t.Fatalf("Parcours D /cases HTTP=%d", recCases.Code)
	}
	recTL := httptest.NewRecorder()
	tlHTTP.Timeline.ServeHTTP(recTL, httptest.NewRequest(http.MethodGet, "/case-timeline?case_id="+caseB.CaseID, nil))
	if recTL.Code != http.StatusOK {
		t.Fatalf("Parcours D /case-timeline HTTP=%d body=%s", recTL.Code, recTL.Body.String())
	}
	recNav := httptest.NewRecorder()
	tlHTTP.Navigate.ServeHTTP(recNav, httptest.NewRequest(http.MethodGet, "/case-source?case_id="+caseB.CaseID+"&entry_id="+tlCorr.Entry.ID, nil))
	if recNav.Code != http.StatusOK {
		t.Fatalf("Parcours D /case-source HTTP=%d body=%s", recNav.Code, recNav.Body.String())
	}
	var navResp timeline.SourceNavigationDraft
	if err := json.Unmarshal(recNav.Body.Bytes(), &navResp); err != nil || navResp.Kind != "telemetry-event" || navResp.ObjectID != "src-dns@ev-dns-1" {
		t.Fatalf("Parcours D unexpected nav draft: %+v err=%v", navResp, err)
	}
	retState, retCode := casequeue.RestoreCaseQueueAuthorized(ctx, handoff.Handoff.ReturnToken, cqIn, cqResolver)
	if retCode != casequeue.ErrorNone || retState.SelectedCaseID != caseB.CaseID || retState.ScrollOffset != 42 {
		t.Fatalf("Parcours D RestoreCaseQueueAuthorized: code=%s state=%+v", retCode, retState)
	}

	// =========================================================================
	// PARCOURS E: Partial Sources -> Preserved Results + Explicit Failure ->
	//             Recovery -> Retry -> Traceability + Durable Disk Restart
	// =========================================================================
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Available: false, CheckedAt: now, FailureCode: "source-timeout",
	}); err != nil {
		t.Fatalf("Parcours E inject failure: %v", err)
	}
	auditE := search.AuditContext{ActorRef: "alice", Rationale: "parcours-e-partial-search"}
	jobE, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: fromStr, TimeEnd: toStr,
		Sources: []string{"src-edr", "src-dns"}, AuthorizedSources: []string{"src-edr", "src-dns"},
		Permissions: allPerms, QueryPresent: true, QueryValid: true,
		QueryText: `host="ws-01"`, RequireQueryText: true,
		CorrelationID: "corr-e1", QueryVersion: "v1",
	}, auditE)
	if err != nil {
		t.Fatalf("Parcours E Create: %v", err)
	}
	jobE, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobE.ID, auditE)
	if err != nil || jobE.State != search.JobPartial || len(jobE.ResultRefs) != 1 || len(jobE.FailedSources) != 1 {
		t.Fatalf("Parcours E partial execute: state=%s refs=%d failed=%v err=%v", jobE.State, len(jobE.ResultRefs), jobE.FailedSources, err)
	}
	// Restore src-dns -> Retry -> JobCompleted with both results!
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Available: true, Stale: false, CheckedAt: now,
	}); err != nil {
		t.Fatalf("Parcours E recover src-dns: %v", err)
	}
	jobE, err = ws.SearchCoordinator.Retry(ctx, "tenant-a", jobE.ID, search.AuditContext{ActorRef: "alice", Rationale: "parcours-e-retry"})
	if err != nil {
		t.Fatalf("Parcours E Retry: %v", err)
	}
	jobE, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobE.ID, search.AuditContext{ActorRef: "alice", Rationale: "parcours-e-retry-exec"})
	if err != nil || jobE.State != search.JobCompleted || len(jobE.ResultRefs) != 2 {
		t.Fatalf("Parcours E retry exec: state=%s refs=%d err=%v", jobE.State, len(jobE.ResultRefs), err)
	}

	// Codex P1 E2E (pre-revocation): unavailable telemetry source allows candidate draft ONLY, blocks qualification until recovered!
	if err := ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Available: false, CheckedAt: now, FailureCode: "offline",
	}); err != nil {
		t.Fatalf("SetSourceFreshness offline: %v", err)
	}
	evTelC, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "telemetry-event", SourceID: "ev-dns-1",
		Origin: "event:src-dns@ev-dns-1", AcquisitionMethod: "hunt-promotion", QualificationNote: "dns hit",
	})
	if err != nil {
		t.Fatalf("Codex P1 E2E: linked telemetry-event candidate create failed: %v", err)
	}
	dimPre := casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"}
	if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
		EvidenceID: evTelC.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity: dimPre, Relevance: dimPre, Reliability: dimPre, Confidence: dimPre,
	}); !errors.Is(err, casequeue.ErrForbiddenInvariant) {
		t.Fatalf("Codex P1 E2E: unavailable telemetry source must block qualification, got %v", err)
	}
	_ = ws.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "src-dns", Available: true, CheckedAt: now,
	})
	if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
		EvidenceID: evTelC.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity: dimPre, Relevance: dimPre, Reliability: dimPre, Confidence: dimPre,
	}); err != nil {
		t.Fatalf("Codex P1 E2E: recovered telemetry source must qualify: %v", err)
	}

	// 3d. Unified canonical Origin event:<source>@<eventRef> from server-issued AcceptArtifactProposal resolves via StoreSourceAuthority (P1-10 / INV-C03)!
	// Forged/unregistered client struct MUST fail closed!
	if _, forgedErr := ws.Artifacts.AcceptArtifactProposal(ctx, aliceCase, &inspection.ArtifactProposalDraft{
		DraftID: "ap-forged", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: caseB.CaseID,
		EventRef: "ev-dns-1", SourceRef: "src-dns", Rationale: "forged capture", Open014ReferenceOnly: true,
	}, "dns-cap", "edr-pull"); !errors.Is(forgedErr, casequeue.ErrUnauthorized) {
		t.Fatalf("INV-C03: forged unregistered ArtifactProposalDraft must fail closed, got %v", forgedErr)
	}
	artPropRes := inspection.PrepareArtifactProposal(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-dns-1", CorrelationID: "corr-ap-e2e", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-dns", DataSourceRef: "ds-dns"},
	}, inspection.ProposalContext{
		ActorRef: "alice", CaseRef: caseB.CaseID, Permissions: allPerms,
		JobID: execResp.Job.ID, RunID: execResp.Job.RunID,
		Rationale: "dns capture", CorrelationID: "corr-ap-e2e", HandoffStore: ws.InspectionHandoffStore,
	}, inspectionPolicyAdapter{base: ws.Policy})
	if !artPropRes.Allowed || artPropRes.Draft == nil {
		t.Fatalf("PrepareArtifactProposal failed: %+v", artPropRes)
	}
	artFromProp, err := ws.Artifacts.AcceptArtifactProposal(ctx, aliceCase, artPropRes.Draft, "dns-cap", "edr-pull")
	if err != nil {
		t.Fatalf("AcceptArtifactProposal: %v", err)
	}
	if ident, err := ws.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", caseB.CaseID, artFromProp.Origin); err != nil || ident.ObjectID != "src-dns@ev-dns-1" {
		t.Fatalf("P1-10: unified event Origin %q must resolve via StoreSourceAuthority: %+v err=%v", artFromProp.Origin, ident, err)
	}

	// =========================================================================
	// ADVERSARIAL: Live Revocation Between Actions + OPEN-013 Policy Denial +
	//              Incompatible Environment + Durable Disk Restart Reload
	// =========================================================================
	// 1. Revoke source object between Timeline read and Source navigation -> 404!
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-event", "ev-dns-1")
	recRevNav := httptest.NewRecorder()
	tlHTTP.Navigate.ServeHTTP(recRevNav, httptest.NewRequest(http.MethodGet, "/case-source?case_id="+caseB.CaseID+"&entry_id="+tlCorr.Entry.ID, nil))
	if recRevNav.Code != http.StatusNotFound {
		t.Fatalf("Adversarial: expected 404 after live source revocation, got %d", recRevNav.Code)
	}
	// 2. Revoke Case between discovery and timeline read -> 404!
	ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", caseB.CaseID)
	recRevTL := httptest.NewRecorder()
	tlHTTP.Timeline.ServeHTTP(recRevTL, httptest.NewRequest(http.MethodGet, "/case-timeline?case_id="+caseB.CaseID, nil))
	if recRevTL.Code != http.StatusNotFound {
		t.Fatalf("Adversarial: expected 404 after live case revocation, got %d", recRevTL.Code)
	}
	// 3. Revoke Hunt search-job reference before promotion -> promotion denied!
	ws.RefResolver.RevokeReference("tenant-a", "prod", hunt.ReferenceSearchJob, huntJob.ID)
	if _, pDenied := ws.Hunts.PrepareCasePromotion(ctx, huntCaller, hunt.PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: hRec.HuntID,
		SelectedRefs:      []hunt.ReferenceSelector{{Kind: hunt.ReferenceSearchJob, ID: huntJob.ID}},
		AuthorizedSources: []string{"src-dns"}, Summary: "revoked ref",
	}); pDenied == hunt.ErrorNone {
		t.Fatalf("Adversarial: expected promotion blocked when reference revoked")
	}
	// 3b. Incompatible Environment rejection across Case Queue & Timeline (P2-2)!
	stagingCase := aliceCase
	stagingCase.EnvironmentRef = "staging"
	stagingCase.AuthorizedEnvironments = []string{"staging"}
	if _, err := ws.Cases.UpdateMetadata(ctx, stagingCase, casequeue.UpdateCaseMetadataRequest{
		CaseID: caseB.CaseID, Objective: "Cross-env", Scope: "Cross-env", Rationale: "cross env",
	}); !errors.Is(err, casequeue.ErrNotFound) {
		t.Fatalf("Adversarial: cross-env Case mutation must fail, got %v", err)
	}
	// 3c. Cross-Case Source BOLA check on StoreSourceAuthority (P1-1)!
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "finding", ObjectID: fndB.FindingID, Tenant: "tenant-a", Environment: "prod", CaseID: caseC.CaseID,
	}, casequeue.PermFindingRead); dec != "deny" {
		t.Fatal("P1-1: cross-Case finding AuthorizeSourceRead must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "artifact", ObjectID: artB.ArtifactID, Tenant: "tenant-a", Environment: "prod", CaseID: caseC.CaseID,
	}, casequeue.PermArtifactRead); dec != "deny" {
		t.Fatal("P1-1: cross-Case artifact AuthorizeSourceRead must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "evidence", ObjectID: evB.EvidenceID, Tenant: "tenant-a", Environment: "prod", CaseID: caseC.CaseID,
	}, casequeue.PermEvidenceRead); dec != "deny" {
		t.Fatal("P1-1: cross-Case evidence AuthorizeSourceRead must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "hypothesis", ObjectID: hypB.HypothesisID, Tenant: "tenant-a", Environment: "prod", CaseID: caseC.CaseID,
	}, casequeue.PermHypothesisRead); dec != "deny" {
		t.Fatal("P1-1: cross-Case hypothesis AuthorizeSourceRead must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "telemetry-event", ObjectID: "ev-edr-1", Tenant: "tenant-a", Environment: "prod", CaseID: caseC.CaseID,
	}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatal("P1-1: unlinked telemetry-event on caseC must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "finding", ObjectID: fndB.FindingID, Tenant: "tenant-b", Environment: "prod", CaseID: caseB.CaseID,
	}, casequeue.PermFindingRead); dec != "deny" {
		t.Fatal("P1-1: cross-tenant AuthorizeSourceRead must deny")
	}
	if dec, _ := ws.SourceAuthority.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{
		Kind: "finding", ObjectID: fndB.FindingID, Tenant: "tenant-a", Environment: "prod", CaseID: caseB.CaseID,
	}, casequeue.PermArtifactRead); dec != "deny" {
		t.Fatal("P1-1: wrong permission for finding kind must deny")
	}
	// 3d (post-revocation F01/F02 check): AcceptArtifactProposal referencing revoked ev-dns-1 or revoked caseB MUST fail closed!
	artPropRevRes := inspection.PrepareArtifactProposal(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-dns-1", CorrelationID: "corr-ap-rev", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-dns", DataSourceRef: "ds-dns"},
	}, inspection.ProposalContext{
		ActorRef: "alice", CaseRef: caseB.CaseID, Permissions: allPerms,
		JobID: execResp.Job.ID, RunID: execResp.Job.RunID,
		Rationale: "revoked dns capture", CorrelationID: "corr-ap-rev", HandoffStore: ws.InspectionHandoffStore,
	}, inspectionPolicyAdapter{base: ws.Policy})
	if artPropRevRes.Allowed && artPropRevRes.Draft != nil {
		if _, revErr := ws.Artifacts.AcceptArtifactProposal(ctx, aliceCase, artPropRevRes.Draft, "dns-cap", "edr-pull"); revErr == nil {
			t.Fatal("F01/F02: AcceptArtifactProposal on revoked caseB/ev-dns-1 must fail closed")
		}
	}
	// 3e. Codex P1 E2E: non-artifact Evidence source validation in WorkspaceEvidenceSourceResolver (on non-revoked caseC)!
	if _, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "telemetry-event", SourceID: "ev-nonexistent",
		Origin: "event:src-dns@ev-nonexistent", AcquisitionMethod: "pull", QualificationNote: "forged",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Codex P1 E2E: fabricated telemetry-event must fail closed, got %v", err)
	}
	if _, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "document", SourceID: "doc-unregistered",
		Origin: "doc:doc-unregistered", AcquisitionMethod: "ref", QualificationNote: "unregistered",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Codex P1 E2E: unregistered document source must fail closed, got %v", err)
	}
	// Register an unavailable document -> draft candidate allowed, qualification BLOCKED!
	ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: caseC.CaseID, Kind: "document", ID: "doc-1", Available: false,
	})
	evDocC, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "document", SourceID: "doc-1",
		Origin: "doc:doc-1", AcquisitionMethod: "ref", QualificationNote: "external memo",
	})
	if err != nil || evDocC.State != casequeue.EvidenceDraft {
		t.Fatalf("Codex P1 E2E: unavailable document should create candidate draft: %+v err=%v", evDocC, err)
	}
	dimE2E := casequeue.DimensionAssessment{Rating: "high", Rationale: "verified"}
	if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
		EvidenceID: evDocC.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity: dimE2E, Relevance: dimE2E, Reliability: dimE2E, Confidence: dimE2E,
	}); !errors.Is(err, casequeue.ErrForbiddenInvariant) {
		t.Fatalf("Codex P1 E2E: unavailable document must not qualify, got %v", err)
	}
	// Mark document available -> qualify -> author Finding -> revoke before Confirm -> Confirm BLOCKED!
	ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: caseC.CaseID, Kind: "document", ID: "doc-1", Available: true,
	})
	if _, err := ws.Evidence.ReviewAndQualify(ctx, bobCase, casequeue.QualifyEvidenceRequest{
		EvidenceID: evDocC.EvidenceID, TargetQualification: casequeue.QualQualified,
		Integrity: dimE2E, Relevance: dimE2E, Reliability: dimE2E, Confidence: dimE2E,
	}); err != nil {
		t.Fatalf("Codex P1 E2E: available document should qualify: %v", err)
	}
	fDocC, err := ws.Findings.AuthorFinding(ctx, aliceCase, casequeue.AuthorFindingRequest{
		CaseID: caseC.CaseID, Title: "Doc Finding", Summary: "Backed by doc-1", SupportingEvidenceIDs: []string{evDocC.EvidenceID},
	})
	if err != nil {
		t.Fatalf("AuthorFinding doc-1: %v", err)
	}
	fDocC, _ = ws.Findings.SubmitForReview(ctx, aliceCase, fDocC.FindingID, "review")
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "document", "doc-1")
	if _, err := ws.Findings.ConfirmFinding(ctx, bobCase, casequeue.ConfirmFindingRequest{
		FindingID: fDocC.FindingID, ReviewMethod: "peer", Rationale: "revoked doc",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Codex P1 E2E: revoked document must block ConfirmFinding, got %v", err)
	}
	// Result source permission check + telemetry-event unavailable source check on caseC.
	ws.EvidenceSources.RegisterExternalSource(RegisteredExternalSource{
		TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: caseC.CaseID, Kind: "result", ID: "res-1", Available: true,
	})
	if _, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "result", SourceID: "res-1",
		Origin: "result:res-1", AcquisitionMethod: "govern-ref", QualificationNote: "missing result.read perm",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Codex P1 E2E: missing perm.govern.result.read must deny result source, got %v", err)
	}
	// Revoked telemetry-event ev-dns-1 must also fail closed on CreateEvidence!
	if _, err := ws.Evidence.CreateEvidence(ctx, aliceCase, casequeue.CreateEvidenceRequest{
		CaseID: caseC.CaseID, SourceKind: "telemetry-event", SourceID: "ev-dns-1",
		Origin: "event:src-dns@ev-dns-1", AcquisitionMethod: "hunt-promotion", QualificationNote: "revoked event",
	}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Codex P1 E2E: revoked telemetry-event must fail closed, got %v", err)
	}
	// 4. OPEN-013 policy denied blocks Class-2 mutation across all adapters!
	ws.Policy.SetDenied(true)
	if _, err := ws.Cases.CreateCase(ctx, aliceCase, casequeue.CreateCaseRequest{Title: "T", Objective: "O", Scope: "S"}); !errors.Is(err, casequeue.ErrUnauthorized) {
		t.Fatalf("Adversarial: expected policy-denied Case create rejected, got %v", err)
	}
	if inspRes := inspection.PrepareCaseLink(ctx, &inspection.Projection{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-1", State: inspection.StateAvailable,
		Source: inspection.SourceMetadata{SourceRef: "src-1"},
	}, inspection.ProposalContext{ActorRef: "alice", CaseRef: caseB.CaseID, Permissions: allPerms, Rationale: "test"}, inspectionPolicyAdapter{base: ws.Policy}); inspRes.Allowed {
		t.Fatalf("Adversarial: expected inspection policy denial")
	}
	ws.Policy.SetDenied(false)

	// 5. Durable Restart Reload: re-open entire workspace from disk and verify ALL state survived!
	wsReloaded, err := NewInvestigateWorkspace(dir, opAuth, schema, incPort)
	if err != nil {
		t.Fatalf("Durable reload NewInvestigateWorkspace: %v", err)
	}
	if len(wsReloaded.CaseStore.ListCases("tenant-a", "prod")) != 2 {
		t.Fatalf("expected 2 cases persisted across restart")
	}
	// Codex P2-1 & P2-2: promoted Hunt SelectedReferences & real telemetry SourceRef survived reload!
	reloadedC, okC := wsReloaded.CaseStore.GetCase("tenant-a", caseC.CaseID)
	if !okC || len(reloadedC.HuntLinks) != 1 || len(reloadedC.HuntLinks[0].SelectedReferences) != 1 ||
		reloadedC.HuntLinks[0].SelectedReferences[0].ID != huntJob.ID ||
		reloadedC.HuntLinks[0].SelectedReferences[0].Version != "v1" ||
		len(reloadedC.EventLinks) != 1 || reloadedC.EventLinks[0].SourceRef != "src-dns" {
		t.Fatalf("Codex P2-1/P2-2: reloaded caseC lost promoted Hunt refs/source: %+v", reloadedC)
	}
	if len(wsReloaded.TimelineStore.ListCaseEntries("tenant-a", "prod", caseB.CaseID)) != 6 {
		t.Fatalf("expected 6 timeline entries persisted across restart")
	}
	if _, err := wsReloaded.JobStore.Get(ctx, "tenant-a", jobE.ID); err != nil {
		t.Fatalf("expected jobE persisted across restart: %v", err)
	}

	// 6. Direct wiring negative/edge coverage for StoreSourceAuthority, StoreCaseAuthority,
	//    WorkspaceReferenceResolver, UnifiedClass2Policy, and NewInvestigateWorkspace corrupt store.
	if dec, _ := wsReloaded.CaseAuthority.AuthorizeCaseRead(ctx, aliceTL, "missing-case"); dec != "deny" {
		t.Fatal("missing case must deny")
	}
	for _, badRef := range []string{"badref", "event:noat", "event:src-edr@missing", "artifact:missing", "evidence:missing", "hypothesis:missing", "finding:missing", "unknown:1"} {
		if _, err := wsReloaded.SourceAuthority.ResolveSourceIdentity(ctx, "tenant-a", "prod", caseB.CaseID, badRef); err == nil {
			t.Fatalf("expected ResolveSourceIdentity error for %q", badRef)
		}
	}
	// INV-C01/C02: ResolveReference with Caller==nil MUST deny fail-closed!
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceHypothesis, ID: hypB.HypothesisID}); r.Allowed {
		t.Fatalf("INV-C01: missing Caller must deny ResolveReference, got %+v", r)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceHypothesis, ID: hypB.HypothesisID, Caller: &huntCaller}); !r.Allowed {
		t.Fatalf("expected hypothesis ref resolved: %+v", r)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: caseB.CaseID, Caller: &huntCaller}); !r.Allowed {
		t.Fatalf("P1-10: expected case ref resolved: %+v", r)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceCase, ID: "missing", Caller: &huntCaller}); r.Allowed {
		t.Fatal("missing case ref must deny")
	}
	// P1-10: Failed/Expired SearchJob & Deprecated/Archived SavedQueryAsset map to Unavailable/Stale!
	jobDraftOnly, _ := wsReloaded.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: fromStr, TimeEnd: toStr,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Permissions: allPerms, QueryPresent: true, QueryValid: true,
		QueryText: `host="ws-01"`, RequireQueryText: true,
		CorrelationID: "corr-p110", QueryVersion: "v1",
	}, audit)
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceSearchJob, ID: jobDraftOnly.ID, Caller: &huntCaller}); !r.Allowed || r.State != hunt.ReferenceUnavailable {
		t.Fatalf("P1-10: draft/uncompleted job must map to ReferenceUnavailable, got %+v", r)
	}
	wsReloaded.RefResolver.now = func() time.Time { return now.Add(365 * 24 * time.Hour) }
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceSearchJob, ID: jobA.ID, Caller: &huntCaller}); !r.Allowed || r.State != hunt.ReferenceStale {
		t.Fatalf("P1-10: expired job must map to ReferenceStale, got %+v", r)
	}
	wsReloaded.RefResolver.now = func() time.Time { return time.Now().UTC() }
	depRec, codeDep := wsReloaded.QueryAssets.Deprecate(ctx, sqaCaller, "tenant-a", asset.AssetID, asset.Revision, "superseded soon", "", "corr-dep")
	if codeDep != savedquery.ErrorNone {
		t.Fatalf("Deprecate asset: %s", codeDep)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceQuery, ID: asset.QueryRef, Caller: &huntCaller}); !r.Allowed || r.State != hunt.ReferenceStale {
		t.Fatalf("P1-10: deprecated query must map to ReferenceStale, got %+v", r)
	}
	if _, codeArc := wsReloaded.QueryAssets.Archive(ctx, sqaCaller, "tenant-a", asset.AssetID, depRec.Revision, "archived", "corr-arc"); codeArc != savedquery.ErrorNone {
		t.Fatalf("Archive asset: %s", codeArc)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceQuery, ID: asset.QueryRef, Caller: &huntCaller}); !r.Allowed || r.State != hunt.ReferenceUnavailable {
		t.Fatalf("P1-10: archived query must map to ReferenceUnavailable, got %+v", r)
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceHypothesis, ID: "missing", Caller: &huntCaller}); r.Allowed {
		t.Fatal("missing hypothesis ref must deny")
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", Kind: hunt.ReferenceSearchJob, ID: "missing", Caller: &huntCaller}); r.Allowed {
		t.Fatal("missing search-job ref must deny")
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", Kind: hunt.ReferenceQuery, ID: "missing", Caller: &huntCaller}); r.Allowed {
		t.Fatal("missing query ref must deny")
	}
	if r, _ := wsReloaded.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{TenantRef: "tenant-a", Kind: "other", ID: "x", Caller: &huntCaller}); r.Allowed {
		t.Fatal("unsupported ref kind must deny")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, _, err := wsReloaded.Policy.CheckClass2Authority(cctx, search.Class2PolicyRequest{Action: "test"}); ok || err == nil {
		t.Fatal("canceled ctx policy check must fail")
	}
	if _, err := wsReloaded.NewInspectionHTTPHandler(nil, nil, nil); err == nil {
		t.Fatal("nil inspection handler dependencies must fail")
	}
	if _, err := wsReloaded.NewTimelineHTTPHandlers(nil); err == nil {
		t.Fatal("nil timeline handler authenticator must fail")
	}
	// Corrupt telemetry store triggers firstErr propagation in NewInvestigateWorkspace.
	badDir := t.TempDir()
	_ = wsReloaded.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "s", EventRef: "e-extra", OccurredAt: now, IngestedAt: now})
	if err := writeCorruptFile(badDir + "/telemetry.json"); err == nil {
		if _, err := NewInvestigateWorkspace(badDir, opAuth, schema, incPort); err == nil {
			t.Fatal("expected corrupt telemetry file to fail workspace init")
		}
	}
}

func writeCorruptFile(path string) error {
	return os.WriteFile(path, []byte("{corrupt"), 0o600)
}
