package commandinvestigatehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

type journeyGovernBackend struct {
	mu  sync.Mutex
	seq int
}

func (b *journeyGovernBackend) CreateActionRequest(_ context.Context, _ queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	return queue.GovernActionRequestReceipt{
		ActionRequestID:             fmt.Sprintf("gov-auth-req-%d", b.seq),
		State:                       "pending-govern-decision",
		DecisionCreated:             false,
		ExecutionTriggered:          false,
		AuthoritativeOwnerConfirmed: true,
		OutboxID:                    req.OutboxID,
		IdempotencyKey:              req.IdempotencyKey,
		ReceivedAt:                  time.Now().UTC(),
	}, nil
}

type journeyExportBackend struct {
	mu  sync.Mutex
	seq int
}

func (b *journeyExportBackend) CreateExportJob(_ context.Context, _ queue.CommandCallerContext, req queue.CommandExportRequest) (queue.CommandExportReceipt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	return queue.CommandExportReceipt{
		ExportJobID:                 fmt.Sprintf("shared-auth-exp-%d", b.seq),
		OwnerModule:                 "Shared",
		Status:                      "queued",
		ExportEngineOwned:           false,
		AuthoritativeOwnerConfirmed: true,
		OutboxID:                    req.OutboxID,
		IdempotencyKey:              req.IdempotencyKey,
		ItemCount:                   len(req.ItemRefs),
		QueuedAt:                    time.Now().UTC(),
	}, nil
}

type journeyCmdSessions struct {
	scopes map[string]queue.SessionScope
}

func (s journeyCmdSessions) ResolveSession(_ context.Context, r *http.Request) (queue.SessionScope, error) {
	sc, ok := s.scopes[r.Header.Get("Authorization")]
	if !ok {
		return queue.SessionScope{}, errors.New("unauthenticated")
	}
	return sc, nil
}

func fullJourneyPerms() []string {
	return []string{
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage,
		queue.PermAlertRead, queue.PermAlertManage,
		queue.PermSignalRead, queue.PermSignalManage,
		queue.PermTaskManage, queue.PermCommandSavedViewShare,
		queue.PermSettingsTenantRead, queue.PermSettingsTenantManage,
		queue.PermSharedSavedViewRead, queue.PermSharedSavedViewManage,
		queue.PermSharedEntityRead, queue.PermSharedEntityManage,
		queue.PermSharedReportExport,
		queue.PermInvestigateCaseRead, queue.PermInvestigateCaseCreate,
		queue.PermGovernActionRequestCreate, queue.PermGovernResultRead,
		"perm.investigate.artifact.read", "perm.shared-capabilities.timeline-entry.read", timeline.PermTimelineManage,
	}
}

func TestCertifiedCommandJourneys1And2EndToEndWithAdversarialGuards(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	now := time.Now().UTC()
	perms := fullJourneyPerms()
	ws.Auth.Grant("alice", "tenant-a", "prod", perms...)
	ws.Auth.Grant("bob", "tenant-a", "prod", perms...)
	ws.Auth.Grant("ciso-1", "tenant-a", "prod", perms...)
	ws.Auth.Grant("cmd-only", "tenant-a", "prod", queue.PermCommandRead, queue.PermIncidentRead)
	ws.Auth.GrantOwnerService("alice", "tenant-a", "prod",
		queue.OwnerDomainAlertProducer,
		queue.OwnerDomainFreshnessPublisher,
		queue.OwnerDomainOwnershipRegister,
		queue.OwnerDomainSLAPolicyOwner,
	)
	for _, principal := range []string{"alice", "bob", "ciso-1"} {
		if err := ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: principal, TenantRef: "tenant-a", EnvironmentRef: "prod",
			Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
		}); err != nil {
			t.Fatalf("RegisterPrincipal %s: %v", principal, err)
		}
	}

	alice := queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: perms, DeploymentMode: queue.DeploymentInternal, CorrelationID: "corr-j1",
	}
	bob := alice
	bob.ActorRef = "bob"
	ciso1 := alice
	ciso1.ActorRef = "ciso-1"
	aliceTL := timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: perms, CorrelationID: "corr-j1",
	}

	// =========================================================================
	// JOURNEY 2 SETUP + COORDINATION CHAIN (AI-FREE):
	// Alert/Signal -> Dedup Incident -> Assign -> Ownership -> Priority/Severity ->
	// Task -> SLA Tracking -> Bulk -> Escalation -> Action Request -> Govern
	// =========================================================================
	if _, err := ws.IncidentSvc.IngestAlertOrSignal(ctx, alice, queue.IngestAlertRequest{
		AlertID: "alrt-j1", Kind: "alert", DedupKey: "ddk-j1", Severity: "critical", Confidence: "high",
		Status: "open", Disposition: "active-c2", SourceRef: "edr-prod", SourceVersion: "v2", ObservedAt: now,
	}); err != nil {
		t.Fatalf("IngestAlert: %v", err)
	}
	freshNow := &queue.SourceFreshness{
		Source: "edr-prod", SourceVersion: "v2", ObservedAt: now.Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	incRes, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, alice, queue.CreateIncidentRequest{
		IncidentID: "inc-j1", DedupKey: "ddk-j1", Title: "Critical Payment C2 Incident",
		BusinessImpact: "checkout disruption", NextAction: "investigate host ws-01",
		NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority:        "p1", Urgency: "high", Impact: "critical", AlertIDs: []string{"alrt-j1"},
		SourceRef: "command-intake", SourceVersion: "v1", SourceFreshness: freshNow, Rationale: "journey intake",
	})
	if err != nil || incRes.Deduplicated {
		t.Fatalf("CreateIncident: %v", err)
	}
	// Assignment (CAP-CMD-102): AI proposal non-effective -> manual Accept with explicit revision.
	prop, err := ws.AssignmentSvc.ProposeAssignment(ctx, alice, queue.ProposeAssignmentRequest{
		Kind: queue.Incident, TargetID: "inc-j1", ExpectedRevision: incRes.Incident.Revision, ProposedOwner: "alice", Rationale: "ai route",
		AIProposed: true, AgentRef: "agent-triage", AgentVersion: "v1",
	})
	if err != nil || prop.Effective {
		t.Fatalf("ProposeAssignment: %v", err)
	}
	curIncBeforeAccept, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-j1")
	rev, err := ws.AssignmentSvc.AcceptAssignment(ctx, alice, queue.Incident, "inc-j1", curIncBeforeAccept.Revision, prop.ProposalID, "accepted command")
	if err != nil {
		t.Fatalf("AcceptAssignment: %v", err)
	}
	// Operational & Canonical Ownership (CAP-CMD-103) + 6-dim Priority/Severity (CAP-CMD-104).
	if _, err := ws.OwnershipSvc.RegisterCanonicalOwnership(ctx, alice, queue.RegisterCanonicalOwnershipRequest{
		Kind: queue.Incident, ObjectID: "inc-j1", ProductOwner: "payments-owner",
		RegisterSource: "cmdb-core", RegisterVersion: "v3", IdentityStatus: "resolved", GovernApproverRef: "ciso-1",
	}); err != nil {
		t.Fatalf("RegisterCanonicalOwnership: %v", err)
	}
	if _, err := ws.PrioritySvc.UpdateCommandFactors(ctx, alice, queue.UpdateCommandFactorsRequest{
		Kind: queue.Incident, ObjectID: "inc-j1", ExpectedRevision: rev, Priority: "p0", Rationale: "critical payment impact",
	}); err != nil {
		t.Fatalf("UpdateCommandFactors: %v", err)
	}
	// SLA Policy (CAP-CMD-105) + Pause/Resume!
	if _, err := ws.SLASvc.RegisterPolicy(ctx, alice, queue.SLAPolicyRecord{
		PolicyID: "sla-p0", Version: "v1", PolicySource: "sla-engine", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: queue.DeploymentInternal, TargetSeconds: 3600,
		AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	}); err != nil {
		t.Fatalf("RegisterPolicy: %v", err)
	}
	incCur1, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-j1")
	if err := ws.SLASvc.AttachPolicy(ctx, alice, queue.Incident, "inc-j1", incCur1.Revision, "sla-p0", "attach p0"); err != nil {
		t.Fatalf("AttachPolicy: %v", err)
	}
	// Task Coordination (CAP-CMD-107) linked to Incident.
	if _, err := ws.TaskSvc.CreateTask(ctx, alice, queue.CreateTaskRequest{
		TaskID: "tsk-j1", Title: "Isolate staging proxy check", ExpectedResult: "Confirm proxy isolation readiness",
		SourceKind: "incident", SourceID: "inc-j1", IncidentID: "inc-j1", OwnerRef: "bob", Priority: "p1",
		SourceFreshness: freshNow,
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// Linked Govern Result (read-only consumption).
	ws.Govern.RegisterResult(queue.AuthorizedGovernResult{
		ID: "gov-res-1", Tenant: "tenant-a", Environment: "prod", RunID: "run-1",
		Lifecycle: "completed", Outcome: "verified-contained", Verification: "checksum-ok",
		ResidualRisk: "low", SourceRef: "govern-core", SourceVersion: "v1",
		CreatedAt: now.Format(time.RFC3339Nano),
	})
	incCur2, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-j1")
	if err := ws.IncidentSvc.LinkGovernResultRef(ctx, alice, "inc-j1", incCur2.Revision, "gov-res-1", "attach govern result"); err != nil {
		t.Fatalf("LinkGovernResultRef: %v", err)
	}
	// Escalation -> Investigate Case Handoff + Action Request -> Govern Boundary (CAP-CMD-110)!
	escInv, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-j1", Type: queue.EscalationInvestigate,
		TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "need forensic timeline",
	})
	if err != nil || escInv.PreservedOwnerRef != "alice" {
		t.Fatalf("CreateEscalation Investigate: %v", err)
	}
	// CMD-09: Non-recipient alice cannot force sent->accepted handoff; legitimate recipient bob accepts & hands off!
	if _, _, err := ws.EscalationSvc.HandoffToInvestigate(ctx, alice, escInv.EscalationID, "", "Payment C2 Case", "Trace C2", "unauthorized non-recipient"); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("CMD-09 non-recipient handoff from sent must fail, got %v", err)
	}
	_, caseHandoff, err := ws.EscalationSvc.HandoffToInvestigate(ctx, bob, escInv.EscalationID, "", "Payment C2 Case", "Trace C2", "handoff to investigate")
	if err != nil || caseHandoff.CaseOwner != "Investigate" {
		t.Fatalf("HandoffToInvestigate: %v", err)
	}
	// Populate Investigate Timeline on the linked Case!
	if _, err := ws.TimelineMutations.CreateEntry(ctx, aliceTL, timeline.CreateTimelineEntryRequest{
		CaseID: caseHandoff.CaseID, Kind: "observed", SourceTime: now.Format(time.RFC3339Nano), Timezone: "UTC",
		SourceRef: "art-c2-dump", Provenance: "edr-prod", Rationale: "observed C2 socket",
	}); err != nil {
		t.Fatalf("Timeline CreateEntry: %v", err)
	}
	escGov, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-j1", Type: queue.EscalationGovern,
		TargetRecipientRef: "ciso-1", DeadlineAt: now.Add(time.Hour), Rationale: "request host isolation",
	})
	if err != nil {
		t.Fatalf("CreateEscalation Govern: %v", err)
	}
	// CMD-03: Unwired Govern & Export adapters NEVER fabricate IDs — they fail honestly with blocked-no-canonical-owner!
	if _, blockedGov, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-host", "ws-01", "contain C2 host"); !errors.Is(err, queue.ErrCommandExternalUnavailable) || blockedGov.ActionRequestID != "" || blockedGov.State != "blocked-no-canonical-owner" {
		t.Fatalf("CMD-03 unwired Govern must fail honestly without fabricating ID: %+v err=%v", blockedGov, err)
	}
	if blockedExp, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-j1"}}, "unwired export"); !errors.Is(err, queue.ErrCommandExternalUnavailable) || blockedExp.ExportJobID != "" || blockedExp.Status != "blocked-no-canonical-owner" {
		t.Fatalf("CMD-03 unwired Export must fail honestly without fabricating ID: %+v err=%v", blockedExp, err)
	}
	// Now wire authoritative Govern & Shared Export backends for the certified end-to-end journey!
	ws.Govern.SetBackend(&journeyGovernBackend{})
	ws.Export.SetBackend(&journeyExportBackend{})
	_, govReceipt, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-host", "ws-01", "contain C2 host")
	if err != nil || govReceipt.DecisionCreated || govReceipt.ExecutionTriggered || !govReceipt.AuthoritativeOwnerConfirmed || govReceipt.State != "pending-govern-decision" {
		t.Fatalf("SubmitGovernActionRequest: %+v err=%v", govReceipt, err)
	}
	// Bulk Coordination Preview -> Execute -> Export (CAP-CMD-108).
	prev, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkUpdatePriority, "p0", []queue.BulkTarget{{Kind: queue.Task, ID: "tsk-j1"}})
	if err != nil || len(prev.Included) != 1 {
		t.Fatalf("Bulk Preview: %+v err=%v", prev, err)
	}
	if bJob, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, prev.PreviewID, "elevate task priority", ""); err != nil || bJob.State != "completed" {
		t.Fatalf("Bulk Execute: %+v err=%v", bJob, err)
	}
	if expRec, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-j1"}}, "briefing export"); err != nil || expRec.ExportEngineOwned || !expRec.AuthoritativeOwnerConfirmed {
		t.Fatalf("Bulk Export: %+v err=%v", expRec, err)
	}

	// =========================================================================
	// JOURNEY 1 HTTP END-TO-END:
	// Work Queue -> Selection (Factors+SLA+Ownership+LinkedCases) -> Incident Detail ->
	// Linked Case -> Investigate Timeline (independent re-auth) -> Return to Incident Detail!
	// =========================================================================
	cmdSessions := journeyCmdSessions{scopes: map[string]queue.SessionScope{
		"Bearer alice":    {Principal: "alice", Tenant: "tenant-a", Environment: "prod"},
		"Bearer cmd-only": {Principal: "cmd-only", Tenant: "tenant-a", Environment: "prod"},
	}}
	tlAuth := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		switch r.Header.Get("Authorization") {
		case "Bearer alice":
			return aliceTL, nil
		case "Bearer cmd-only":
			return timeline.PrincipalIdentity{
				ActorRef: "cmd-only", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
				EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
				Permissions: []string{queue.PermCommandRead, queue.PermIncidentRead},
			}, nil
		default:
			return timeline.PrincipalIdentity{}, errors.New("unauthenticated")
		}
	}
	router, err := ws.NewSameOriginHTTPHandler(cmdSessions, tlAuth)
	if err != nil {
		t.Fatalf("NewSameOriginHTTPHandler: %v", err)
	}

	// 1a. Work Queue JSON with selected Incident -> verifies FactorsOwner, SLAOwner, CanonicalOwnershipOwner, LinkedCasesOwner LIVE!
	reqWQ := httptest.NewRequest(http.MethodGet, "/command/work-queue?view=incidents&selected=Incident:inc-j1", nil)
	reqWQ.Header.Set("Authorization", "Bearer alice")
	reqWQ.Header.Set("Accept", "application/json")
	recWQ := httptest.NewRecorder()
	router.ServeHTTP(recWQ, reqWQ)
	if recWQ.Code != http.StatusOK {
		t.Fatalf("Journey 1 Work Queue status=%d body=%s", recWQ.Code, recWQ.Body.String())
	}
	var wqResult queue.Result
	if err := json.Unmarshal(recWQ.Body.Bytes(), &wqResult); err != nil {
		t.Fatalf("decode Work Queue JSON: %v", err)
	}
	if wqResult.Selected == nil || wqResult.SelectedFactors == nil || wqResult.SelectedFactors.Priority == nil ||
		wqResult.SelectedFactors.Severity == nil || wqResult.SelectedSLA == nil || wqResult.SelectedSLA.State != "healthy" ||
		wqResult.SelectedCanonicalOwnership == nil || wqResult.SelectedCanonicalOwnership.ProductOwner != "payments-owner" ||
		wqResult.SelectedLinkedCases == nil || len(wqResult.SelectedLinkedCases.Cases) != 1 ||
		wqResult.SelectedLinkedCases.Cases[0].CaseID != caseHandoff.CaseID {
		t.Fatalf("Journey 1 missing live owner enrichments: %+v", wqResult)
	}

	// 1b. Incident Detail HTML -> verifies Overview, Alert origin, Linked Task, Govern Result, Linked Case link, AND ReturnHref!
	reqDet := httptest.NewRequest(http.MethodGet, "/command/incident-detail?incident=inc-j1", nil)
	reqDet.Header.Set("Authorization", "Bearer alice")
	reqDet.Header.Set("Accept", "text/html")
	recDet := httptest.NewRecorder()
	router.ServeHTTP(recDet, reqDet)
	if recDet.Code != http.StatusOK {
		t.Fatalf("Journey 1 Incident Detail status=%d body=%s", recDet.Code, recDet.Body.String())
	}
	detHTML := recDet.Body.String()
	for _, want := range []string{
		"Critical Payment C2 Incident", "payments-owner", "alrt-j1", "tsk-j1", "gov-res-1",
		"/case-timeline?case_id=" + caseHandoff.CaseID + "&amp;origin_incident=inc-j1&amp;origin_view=detail",
		"/command/work-queue?restore=1&amp;selected=Incident%3Ainc-j1&amp;view=incidents",
	} {
		if !strings.Contains(detHTML, want) {
			t.Fatalf("Journey 1 Incident Detail HTML missing %q", want)
		}
	}

	// 1c. Follow Linked Case -> Investigate Case Timeline HTML -> verifies Timeline entry + exact Return link to Incident Detail!
	reqTL := httptest.NewRequest(http.MethodGet, "/case-timeline?case_id="+caseHandoff.CaseID+"&origin_incident=inc-j1&origin_view=detail", nil)
	reqTL.Header.Set("Authorization", "Bearer alice")
	reqTL.Header.Set("Accept", "text/html")
	recTL := httptest.NewRecorder()
	router.ServeHTTP(recTL, reqTL)
	if recTL.Code != http.StatusOK {
		t.Fatalf("Journey 1 Case Timeline status=%d body=%s", recTL.Code, recTL.Body.String())
	}
	if !strings.Contains(recTL.Body.String(), "art-c2-dump") {
		t.Fatalf("Journey 1 Case Timeline missing entry provenance: %s", recTL.Body.String())
	}

	// 1d. Exact Return to Incident Detail + Work Queue restore!
	reqRet := httptest.NewRequest(http.MethodGet, "/command/work-queue?restore=1&selected=Incident%3Ainc-j1&view=incidents", nil)
	reqRet.Header.Set("Authorization", "Bearer alice")
	reqRet.Header.Set("Accept", "text/html")
	recRet := httptest.NewRecorder()
	router.ServeHTTP(recRet, reqRet)
	if recRet.Code != http.StatusOK || !strings.Contains(recRet.Body.String(), "inc-j1") {
		t.Fatalf("Journey 1 Work Queue restore status=%d", recRet.Code)
	}

	// =========================================================================
	// ADVERSARIAL: Independent Re-Auth, Live Revocation, OPEN-013 Policy Deny,
	//              405 Class-0 Route Preservation, & Durable Disk Restart Reload!
	// =========================================================================
	// Command-only principal can read Incident Detail (without SLA/Alert/Govern/Case secrets) but CANNOT open Case Timeline!
	reqCmdDet := httptest.NewRequest(http.MethodGet, "/command/incident-detail?incident=inc-j1", nil)
	reqCmdDet.Header.Set("Authorization", "Bearer cmd-only")
	reqCmdDet.Header.Set("Accept", "text/html")
	recCmdDet := httptest.NewRecorder()
	router.ServeHTTP(recCmdDet, reqCmdDet)
	if recCmdDet.Code != http.StatusOK || strings.Contains(recCmdDet.Body.String(), "gov-res-1") || strings.Contains(recCmdDet.Body.String(), caseHandoff.CaseID) {
		t.Fatalf("Adversarial: cmd-only leaked Govern Result or Case ID: status=%d", recCmdDet.Code)
	}
	reqCmdTL := httptest.NewRequest(http.MethodGet, "/case-timeline?case_id="+caseHandoff.CaseID, nil)
	reqCmdTL.Header.Set("Authorization", "Bearer cmd-only")
	recCmdTL := httptest.NewRecorder()
	router.ServeHTTP(recCmdTL, reqCmdTL)
	if recCmdTL.Code != http.StatusNotFound {
		t.Fatalf("Adversarial: cmd-only without Case.read must get 404 on /case-timeline, got %d", recCmdTL.Code)
	}
	// Live Case revocation -> Alice gets 404 on /case-timeline!
	if err := ws.CaseBridge.RevokeCase("tenant-a", "prod", caseHandoff.CaseID); err != nil {
		t.Fatalf("RevokeCase: %v", err)
	}
	recRevTL := httptest.NewRecorder()
	router.ServeHTTP(recRevTL, reqTL)
	if recRevTL.Code != http.StatusNotFound {
		t.Fatalf("Adversarial: revoked Case must return 404, got %d", recRevTL.Code)
	}
	// Live Incident revocation -> Alice gets 404 on /command/incident-detail!
	ws.Auth.RevokeObject("tenant-a", "prod", queue.Incident, "inc-j1")
	recRevDet := httptest.NewRecorder()
	router.ServeHTTP(recRevDet, reqDet)
	if recRevDet.Code != http.StatusNotFound {
		t.Fatalf("Adversarial: revoked Incident must return 404, got %d", recRevDet.Code)
	}
	ws.Auth.RestoreObject("tenant-a", "prod", queue.Incident, "inc-j1")
	// Revoking PermGovernActionRequestCreate denies SubmitActionRequest!
	ws.Auth.RevokePermission("alice", "tenant-a", "prod", queue.PermGovernActionRequestCreate)
	if _, err := ws.Govern.SubmitActionRequest(ctx, alice, queue.CommandActionRequestInput{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", ProposedAction: "isolate",
	}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("Adversarial: revoked GovernActionRequestCreate must fail, got %v", err)
	}
	// OPEN-013 Policy deny blocks Command & Timeline mutations!
	ws.Policy.SetDenied(true)
	curJ1, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-j1")
	if _, err := ws.IncidentSvc.TransitionIncident(ctx, alice, queue.TransitionIncidentRequest{IncidentID: "inc-j1", ExpectedRevision: curJ1.Revision, TargetState: queue.IncidentInProgress, Rationale: "denied"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("OPEN-013 denied policy must block TransitionIncident, got %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, _, err := ws.Policy.CheckClass2Authority(cctx, queue.CommandClass2PolicyRequest{}); ok || err == nil {
		t.Fatal("cancelled ctx policy check must fail")
	}
	ws.Policy.SetDenied(false)
	// Class-0 routes MUST still return 405 on POST!
	recPost := httptest.NewRecorder()
	router.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/command/work-queue", nil))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /command/work-queue must remain 405, got %d", recPost.Code)
	}
	// Negative constructors & bridge edge checks.
	if _, err := NewCommandInvestigateWorkspace("relative-dir"); err == nil {
		t.Fatal("relative dir must fail")
	}
	if _, err := ws.NewSameOriginHTTPHandler(nil, nil); err == nil {
		t.Fatal("nil session resolvers must fail")
	}
	if ids, err := ws.CaseBridge.ListCasesForScope(ctx, "tenant-a", "prod"); err != nil || len(ids) != 0 {
		t.Fatalf("expected 0 active cases after revocation, got %v err=%v", ids, err)
	}
	// [P1-6] Linking a nonexistent or revoked ExistingCaseID MUST fail closed (never silently fabricate)!
	if _, err := ws.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", ExistingCaseID: "case-nonexistent",
	}); !errors.Is(err, queue.ErrCommandNotFound) {
		t.Fatalf("P1-6 nonexistent ExistingCaseID must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := ws.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", ExistingCaseID: caseHandoff.CaseID,
	}); !errors.Is(err, queue.ErrCommandNotFound) {
		t.Fatalf("P1-6 revoked ExistingCaseID must fail ErrCommandNotFound, got %v", err)
	}
	// Live PermInvestigateCaseCreate revocation blocks OpenOrLinkCaseFromCommand!
	ws.Auth.RevokePermission("alice", "tenant-a", "prod", queue.PermInvestigateCaseCreate)
	if _, err := ws.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", Title: "Denied", Objective: "Denied",
	}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-6 live revoked PermInvestigateCaseCreate must fail, got %v", err)
	}
	ws.Auth.Grant("alice", "tenant-a", "prod", queue.PermInvestigateCaseCreate)
	// Live PermSharedReportExport revocation blocks WorkspaceSharedExportAdapter!
	ws.Auth.RevokePermission("alice", "tenant-a", "prod", queue.PermSharedReportExport)
	if _, err := ws.Export.PrepareExportJob(ctx, alice, queue.CommandExportRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:inc-j1"},
	}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-6 live revoked PermSharedReportExport must fail WorkspaceSharedExportAdapter, got %v", err)
	}
	ws.Auth.Grant("alice", "tenant-a", "prod", queue.PermSharedReportExport)
	// Unified revocation: revoking on CommandOwner immediately excludes item in BulkSvc too!
	ws.CommandOwner.RevokeObject("tenant-a", "prod", string(queue.Task), "tsk-j1")
	if bPrev, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkUpdatePriority, "p2", []queue.BulkTarget{{Kind: queue.Task, ID: "tsk-j1"}}); err != nil || len(bPrev.Included) != 0 {
		t.Fatalf("P1-6 CommandOwner.RevokeObject must also block BulkSvc, got %+v err=%v", bPrev, err)
	}
	// Seed a real active case so OpenOrLinkCaseFromCommand links it and ListCasesForScope returns it!
	if err := ws.CaseBridge.SeedCase("tenant-a", "prod", "case-active-2", "investigating"); err != nil {
		t.Fatalf("SeedCase active-2: %v", err)
	}
	if _, err := ws.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", ExistingCaseID: "case-active-2",
	}); err != nil {
		t.Fatalf("OpenOrLinkCaseFromCommand active-2: %v", err)
	}
	// [P2-5] Pipe characters in IDs cannot collide across typed struct keys!
	if err := ws.CaseBridge.SeedCase("tenant-a", "prod|x", "case-pipe", "investigating"); err != nil {
		t.Fatalf("SeedCase pipe: %v", err)
	}
	if sum, err := ws.CaseBridge.ReadAuthorizedCaseSummary(ctx, "alice", "tenant-a", "prod", "x|case-pipe"); err != nil || sum != nil {
		t.Fatalf("P2-5 pipe delimiter key collision detected: %+v err=%v", sum, err)
	}
	if ids, err := ws.CaseBridge.ListCasesForScope(ctx, "tenant-a", "prod"); err != nil || len(ids) != 1 || ids[0] != "case-active-2" {
		t.Fatalf("expected active case-active-2, got %v err=%v", ids, err)
	}
	if res, err := ws.Govern.ReadAuthorizedGovernResult(ctx, "alice", "tenant-a", "prod", "missing-res"); err != nil || res != nil {
		t.Fatalf("missing govern result must return nil, got %+v err=%v", res, err)
	}
	srcBridge := &WorkspaceTimelineSourceBridge{auth: ws.Auth, cases: ws.CaseBridge}
	if _, err := srcBridge.ResolveSourceIdentity(ctx, "", "prod", "case-active-2", "art"); err == nil {
		t.Fatal("empty tenant ResolveSourceIdentity must fail")
	}
	if _, err := srcBridge.ResolveSourceIdentity(ctx, "tenant-a", "prod", caseHandoff.CaseID, "art"); err == nil {
		t.Fatal("revoked case ResolveSourceIdentity must fail")
	}
	if dec, _ := srcBridge.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{Tenant: "other", Environment: "prod"}, "perm.investigate.artifact.read"); dec != "deny" {
		t.Fatal("cross-tenant timeline source must deny")
	}
	if dec, _ := srcBridge.AuthorizeSourceRead(ctx, aliceTL, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod"}, "perm.unheld"); dec != "deny" {
		t.Fatal("missing perm timeline source must deny")
	}
	// Corrupt command.json, timeline.json & cases.json fail workspace init cleanly.
	badDir1 := t.TempDir()
	_ = writeBadSnapshot(badDir1 + "/command.json")
	if _, err := NewCommandInvestigateWorkspace(badDir1); err == nil {
		t.Fatal("corrupt command.json must fail workspace init")
	}
	badDir2 := t.TempDir()
	_ = writeBadSnapshot(badDir2 + "/timeline.json")
	if _, err := NewCommandInvestigateWorkspace(badDir2); err == nil {
		t.Fatal("corrupt timeline.json must fail workspace init")
	}
	badDir3 := t.TempDir()
	_ = writeBadSnapshot(badDir3 + "/cases.json")
	if _, err := NewCommandInvestigateWorkspace(badDir3); err == nil {
		t.Fatal("corrupt cases.json must fail workspace init")
	}
	// Case bridge snapshot validation negative cases (relative, empty, trailing, bad schema, duplicate, directory).
	if _, err := NewFileWorkspaceInvestigateCaseBridge("relative-cases.json", ws.Auth); err == nil {
		t.Fatal("relative cases path must fail")
	}
	if _, err := NewFileWorkspaceInvestigateCaseBridge(t.TempDir(), ws.Auth); err == nil {
		t.Fatal("directory cases path must fail")
	}
	for i, badCaseJSON := range []string{
		"   ",
		`{"schema_version":1,"next_seq":0}{"extra":1}`,
		`{"schema_version":99,"next_seq":0}`,
		`{"schema_version":1,"next_seq":1,"cases":[{"case_id":"","tenant":"t","environment":"prod","status":"open"}]}`,
		`{"schema_version":1,"next_seq":1,"cases":[{"case_id":"c1","tenant":"t","environment":"prod","status":"open"},{"case_id":"c1","tenant":"t","environment":"prod","status":"open"}]}`,
	} {
		bp := t.TempDir() + "/bad.json"
		_ = os.WriteFile(bp, []byte(badCaseJSON), 0o600)
		if _, err := NewFileWorkspaceInvestigateCaseBridge(bp, ws.Auth); err == nil {
			t.Fatalf("bad case bridge snapshot %d must fail", i)
		}
	}
	// Durable disk restart reload across Command, Timeline AND Case authority stores (Codex P1 PRRT_kwDOR7G4ec7GHebN)!
	reloaded, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("reload NewCommandInvestigateWorkspace: %v", err)
	}
	reloaded.Auth.Grant("alice", "tenant-a", "prod", perms...)
	if _, ok := reloaded.CommandStore.GetIncident("tenant-a", "prod", "inc-j1"); !ok {
		t.Fatal("expected inc-j1 persisted across restart")
	}
	if len(reloaded.TimelineStore.ListCaseEntries("tenant-a", "prod", caseHandoff.CaseID)) != 1 {
		t.Fatal("expected timeline entry persisted across restart")
	}
	// Previously active case-active-2 remains authorized after restart; previously revoked caseHandoff.CaseID stays denied!
	if dec, err := reloaded.CaseBridge.AuthorizeCaseRead(ctx, aliceTL, "case-active-2"); err != nil || dec != "allow" {
		t.Fatalf("Codex P1: active case-active-2 must remain authorized after restart, got dec=%q err=%v", dec, err)
	}
	if dec, err := reloaded.CaseBridge.AuthorizeCaseRead(ctx, aliceTL, caseHandoff.CaseID); err != nil || dec != "deny" {
		t.Fatalf("Codex P1: revoked case %s must remain denied after restart, got dec=%q err=%v", caseHandoff.CaseID, dec, err)
	}
	// Creating a new Case after restart MUST allocate case-cmd-2 and NEVER reuse case-cmd-1!
	newAfterRestart, err := reloaded.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", Title: "Post-restart Case", Objective: "Verify monotonic seq",
	})
	if err != nil || !newAfterRestart.CreatedNew || newAfterRestart.CaseID == caseHandoff.CaseID || newAfterRestart.CaseID != "case-cmd-2" {
		t.Fatalf("Codex P1: post-restart case allocation must be case-cmd-2 (never %s), got %+v err=%v", caseHandoff.CaseID, newAfterRestart, err)
	}
	// In-memory constructor & persist rollback / edge-case checks on CaseBridge, Auth, Govern & Export.
	if _, err := reloaded.Auth.HasPermission(cctx, "alice", "tenant-a", "prod", queue.PermIncidentRead); err == nil {
		t.Fatal("cancelled HasPermission must fail")
	}
	if _, err := reloaded.Auth.CanReadObject(cctx, "alice", "tenant-a", "prod", queue.Incident, "inc-j1"); err == nil {
		t.Fatal("cancelled CanReadObject must fail")
	}
	if _, err := reloaded.CaseBridge.OpenOrLinkCaseFromCommand(cctx, alice, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatal("cancelled OpenOrLinkCaseFromCommand must fail")
	}
	if _, err := reloaded.Govern.SubmitActionRequest(cctx, alice, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatal("cancelled SubmitActionRequest must fail")
	}
	if _, err := reloaded.Export.PrepareExportJob(cctx, alice, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatal("cancelled PrepareExportJob must fail")
	}
	// Oversized snapshot (>1 MiB) and NextSeq monotonic recovery from case-cmd-9 across tenants.
	overPath := t.TempDir() + "/over-cases.json"
	_ = os.WriteFile(overPath, make([]byte, maxCaseBridgeSnapshotBytes+32), 0o600)
	if _, err := NewFileWorkspaceInvestigateCaseBridge(overPath, reloaded.Auth); err == nil {
		t.Fatal("oversized cases.json must fail")
	}
	seqPath := t.TempDir() + "/seq-cases.json"
	_ = os.WriteFile(seqPath, []byte(`{"schema_version":1,"next_seq":1,"cases":[{"case_id":"case-cmd-9","tenant":"tenant-z","environment":"prod","status":"open"},{"case_id":"case-cmd-2","tenant":"tenant-a","environment":"prod","status":"open"}]}`), 0o600)
	seqBridge, err := NewFileWorkspaceInvestigateCaseBridge(seqPath, reloaded.Auth)
	if err != nil {
		t.Fatalf("load seq-cases.json: %v", err)
	}
	if err := seqBridge.RevokeCase("tenant-a", "prod", "missing-case"); err != nil {
		t.Fatalf("RevokeCase missing must be no-op: %v", err)
	}
	if err := seqBridge.SeedCase("tenant-b", "prod", "case-b-1", "open"); err != nil {
		t.Fatalf("multi-tenant SeedCase persist: %v", err)
	}
	memBridge := NewWorkspaceInvestigateCaseBridge(reloaded.Auth)
	if err := memBridge.SeedCase("tenant-a", "prod", "case-cmd-5", "open"); err != nil {
		t.Fatalf("in-memory SeedCase: %v", err)
	}
	reloaded.CaseBridge.path = t.TempDir()
	if err := reloaded.CaseBridge.SeedCase("tenant-a", "prod", "case-fail", "open"); err == nil {
		t.Fatal("expected SeedCase new persist failure")
	}
	if err := reloaded.CaseBridge.SeedCase("tenant-a", "prod", "case-active-2", "closed"); err == nil {
		t.Fatal("expected SeedCase overwrite persist failure")
	}
	if err := reloaded.CaseBridge.RevokeCase("tenant-a", "prod", "case-active-2"); err == nil {
		t.Fatal("expected RevokeCase persist failure")
	}
	if _, err := reloaded.CaseBridge.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-j1", Title: "Fail", Objective: "Fail",
	}); err == nil {
		t.Fatal("expected OpenOrLinkCaseFromCommand persist failure")
	}
}

func writeBadSnapshot(path string) error {
	return os.WriteFile(path, []byte("{corrupt"), 0o600)
}
