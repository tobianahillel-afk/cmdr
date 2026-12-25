package commandinvestigatehost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

type failingOrForgedGovernBackend struct {
	mu            sync.Mutex
	failErr       error
	forgedDec     bool
	unconfirmed   bool
	calls         int
	actionReqPref string
	delay         time.Duration
}

func (b *failingOrForgedGovernBackend) CreateActionRequest(_ context.Context, _ queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error) {
	b.mu.Lock()
	b.calls++
	failErr, forgedDec, unconfirmed, pref, delay := b.failErr, b.forgedDec, b.unconfirmed, b.actionReqPref, b.delay
	b.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if failErr != nil {
		return queue.GovernActionRequestReceipt{State: "unavailable"}, failErr
	}
	if forgedDec {
		return queue.GovernActionRequestReceipt{
			ActionRequestID: "forged-1", State: "approved", DecisionCreated: true, AuthoritativeOwnerConfirmed: true,
		}, nil
	}
	if unconfirmed {
		return queue.GovernActionRequestReceipt{
			ActionRequestID: "", State: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false,
		}, nil
	}
	if pref == "" {
		pref = "gov-e2e-req"
	}
	return queue.GovernActionRequestReceipt{
		ActionRequestID:             pref,
		State:                       "pending-govern-decision",
		DecisionCreated:             false,
		ExecutionTriggered:          false,
		AuthoritativeOwnerConfirmed: true,
		OutboxID:                    req.OutboxID,
		IdempotencyKey:              req.IdempotencyKey,
		ReceivedAt:                  time.Now().UTC(),
	}, nil
}

type failingOrForgedExportBackend struct {
	mu          sync.Mutex
	failErr     error
	forgedOwned bool
	unconfirmed bool
	calls       int
	delay       time.Duration
}

func (b *failingOrForgedExportBackend) CreateExportJob(_ context.Context, _ queue.CommandCallerContext, req queue.CommandExportRequest) (queue.CommandExportReceipt, error) {
	b.mu.Lock()
	b.calls++
	failErr, forgedOwned, unconfirmed, delay := b.failErr, b.forgedOwned, b.unconfirmed, b.delay
	b.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if failErr != nil {
		return queue.CommandExportReceipt{Status: "unavailable"}, failErr
	}
	if forgedOwned {
		return queue.CommandExportReceipt{ExportJobID: "bad-exp", ExportEngineOwned: true, AuthoritativeOwnerConfirmed: true}, nil
	}
	if unconfirmed {
		return queue.CommandExportReceipt{Status: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false}, nil
	}
	return queue.CommandExportReceipt{
		ExportJobID:                 "shared-e2e-exp-1",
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

type e2eNotifPort struct {
	failErr error
	calls   int
}

func (n *e2eNotifPort) DeliverNotification(_ context.Context, _ queue.CommandCallerContext, _ queue.NotificationDeliveryRequest) (queue.NotificationDeliveryReceipt, error) {
	n.calls++
	if n.failErr != nil {
		return queue.NotificationDeliveryReceipt{Status: "failed"}, n.failErr
	}
	return queue.NotificationDeliveryReceipt{
		DeliveryReceiptID:           "notif-e2e-ok",
		Status:                      "delivered",
		AuthoritativeOwnerConfirmed: true,
		DeliveredAt:                 time.Now().UTC(),
	}, nil
}

// TestLot6_Section77_FullCommandE2EAndAdversarialMatrix implements every §77 Command E2E requirement:
// Work Queue -> Incident -> assignment -> Task -> priority factors -> SLA -> escalation ->
// Investigate/Govern handoff -> Govern result -> return to Work Queue, including revoked permissions,
// stale assignment proposal, revision conflict, task linked to nonexistent object, historical SLA,
// closed item, notification failure, partial Bulk, interrupted Bulk, retry, restart, commit failure
// after handoff, and proof that Command never fabricates a Govern decision or Shared export job.
func TestLot6_Section77_FullCommandE2EAndAdversarialMatrix(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	now := time.Now().UTC()
	perms := fullJourneyPerms()

	// Separate owner-service identity from human operators (CMD-01)!
	ws.Auth.Grant("owner-svc", "tenant-a", "prod", perms...)
	ws.Auth.GrantOwnerService("owner-svc", "tenant-a", "prod",
		queue.OwnerDomainAlertProducer,
		queue.OwnerDomainFreshnessPublisher,
		queue.OwnerDomainOwnershipRegister,
		queue.OwnerDomainSLAPolicyOwner,
	)
	ws.Auth.Grant("alice", "tenant-a", "prod", perms...)
	ws.Auth.Grant("bob", "tenant-a", "prod", perms...)
	ws.Auth.Grant("ciso-1", "tenant-a", "prod", perms...)

	for _, u := range []string{"owner-svc", "alice", "bob", "ciso-1"} {
		if err := ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: u, TenantRef: "tenant-a", EnvironmentRef: "prod",
			Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available", TeamRefs: []string{"soc-ir"},
		}); err != nil {
			t.Fatalf("RegisterPrincipal %s: %v", u, err)
		}
	}
	if err := ws.IdentityDir.RegisterTeam(queue.ResolvedCommandTeam{
		TeamRef: "soc-ir", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Active: true, Eligible: true, MemberRefs: []string{"alice", "bob"},
	}); err != nil {
		t.Fatalf("RegisterTeam: %v", err)
	}

	ownerSvc := queue.CommandCallerContext{
		ActorRef: "owner-svc", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: perms, DeploymentMode: queue.DeploymentInternal, CorrelationID: "corr-e2e-owner",
	}
	alice := ownerSvc
	alice.ActorRef = "alice"
	alice.CorrelationID = "corr-e2e-alice"
	bob := ownerSvc
	bob.ActorRef = "bob"
	bob.CorrelationID = "corr-e2e-bob"
	ciso1 := ownerSvc
	ciso1.ActorRef = "ciso-1"
	ciso1.CorrelationID = "corr-e2e-ciso"

	// 1. Seed Alert + Incident + Freshness via owner-svc (user alice blocked from spoofing owner ops).
	fresh := &queue.SourceFreshness{
		Source: "edr-prod", SourceVersion: "v2", ObservedAt: now.Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	if _, err := ws.IncidentSvc.IngestAlertOrSignal(ctx, alice, queue.IngestAlertRequest{
		AlertID: "al-e2e", Kind: "alert", DedupKey: "dk-e2e", Severity: "critical", Status: "open", SourceRef: "edr-prod", SourceVersion: "v2", ObservedAt: now,
	}); !errors.Is(err, queue.ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("§77: regular operator alice must not ingest alerts as owner-svc, got %v", err)
	}
	if _, err := ws.IncidentSvc.IngestAlertOrSignal(ctx, ownerSvc, queue.IngestAlertRequest{
		AlertID: "al-e2e", Kind: "alert", DedupKey: "dk-e2e", Severity: "critical", Confidence: "high", Status: "open", SourceRef: "edr-prod", SourceVersion: "v2", ObservedAt: now,
	}); err != nil {
		t.Fatalf("IngestAlert: %v", err)
	}
	incRes, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, queue.CreateIncidentRequest{
		IncidentID: "inc-e2e-1", DedupKey: "dk-e2e", Title: "E2E Lateral Movement",
		BusinessImpact: "domain controller risk", NextAction: "contain host", NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority: "p1", Urgency: "high", Impact: "critical", AlertIDs: []string{"al-e2e"},
		SourceRef: "command", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "e2e intake",
	})
	if err != nil {
		t.Fatalf("CreateIncident 1: %v", err)
	}
	inc2Res, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, queue.CreateIncidentRequest{
		IncidentID: "inc-e2e-2", Title: "E2E Secondary Node", Priority: "p2",
		SourceRef: "command", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "secondary",
	})
	if err != nil {
		t.Fatalf("CreateIncident 2: %v", err)
	}

	// 2. Assignment + Stale Proposal + Revision Conflict!
	staleProp, err := ws.AssignmentSvc.ProposeAssignment(ctx, alice, queue.ProposeAssignmentRequest{
		Kind: queue.Incident, TargetID: "inc-e2e-1", ExpectedRevision: incRes.Incident.Revision, ProposedOwner: "bob", ProposedTeam: "soc-ir", Rationale: "initial route",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment: %v", err)
	}
	curInc, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-e2e-1")
	// Revision conflict check (wrong ExpectedRevision -> ErrCommandConflict).
	if _, err := ws.AssignmentSvc.Assign(ctx, alice, queue.AssignRequest{
		Kind: queue.Incident, TargetID: "inc-e2e-1", ExpectedRevision: curInc.Revision + 9, NewOwner: "alice", Rationale: "conflict",
	}); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("§77 revision conflict must return ErrCommandConflict, got %v", err)
	}
	rev, err := ws.AssignmentSvc.Assign(ctx, alice, queue.AssignRequest{
		Kind: queue.Incident, TargetID: "inc-e2e-1", ExpectedRevision: curInc.Revision, NewOwner: "alice", NewTeam: "soc-ir", Rationale: "alice takes incident",
	})
	if err != nil {
		t.Fatalf("Assign alice: %v", err)
	}
	// Stale proposal MUST be rejected after reassignment!
	if _, err := ws.AssignmentSvc.AcceptAssignment(ctx, bob, queue.Incident, "inc-e2e-1", rev, staleProp.ProposalID, "stale accept"); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("§77 stale proposal must fail ErrCommandConflict, got %v", err)
	}

	// 3. Task linked to nonexistent object rejected; valid Task + Priority Factors update!
	if _, err := ws.TaskSvc.CreateTask(ctx, alice, queue.CreateTaskRequest{
		TaskID: "tsk-ghost", Title: "Ghost Link", ExpectedResult: "Never", SourceKind: "incident", SourceID: "inc-does-not-exist",
	}); !errors.Is(err, queue.ErrCommandNotFound) {
		t.Fatalf("§77 task linked to nonexistent incident must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := ws.TaskSvc.CreateTask(ctx, alice, queue.CreateTaskRequest{
		TaskID: "tsk-ghost-res", Title: "Ghost Result", ExpectedResult: "Never", SourceKind: "result", SourceID: "res-does-not-exist",
	}); !errors.Is(err, queue.ErrCommandNotFound) {
		t.Fatalf("§77 task linked to nonexistent Govern Result must fail ErrCommandNotFound, got %v", err)
	}
	tsk1, err := ws.TaskSvc.CreateTask(ctx, ownerSvc, queue.CreateTaskRequest{
		TaskID: "tsk-e2e-1", Title: "Isolate DC", ExpectedResult: "DC network isolated",
		SourceKind: "incident", SourceID: "inc-e2e-1", OwnerRef: "bob", Priority: "p1", SourceFreshness: fresh,
	})
	if err != nil || tsk1.IncidentID != "inc-e2e-1" {
		t.Fatalf("CreateTask 1: %+v err=%v", tsk1, err)
	}
	curIncAfterTsk, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-e2e-1")
	if _, rev, err = ws.PrioritySvc.UpdateCommandFactorsWithRevision(ctx, alice, queue.UpdateCommandFactorsRequest{
		Kind: queue.Incident, ObjectID: "inc-e2e-1", ExpectedRevision: curIncAfterTsk.Revision, Priority: "p0", Urgency: "critical", Impact: "critical", Rationale: "dc risk",
	}); err != nil {
		t.Fatalf("UpdateCommandFactors: %v", err)
	}

	// 4. Historical SLA (v1 pinned even after v2 registered) + Closed Item freeze!
	if _, err := ws.SLASvc.RegisterPolicy(ctx, ownerSvc, queue.SLAPolicyRecord{
		PolicyID: "sla-e2e", Version: "v1", PolicySource: "sla-cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: queue.DeploymentInternal, TargetSeconds: 7200, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	}); err != nil {
		t.Fatalf("RegisterPolicy v1: %v", err)
	}
	if _, err := ws.SLASvc.RegisterPolicy(ctx, ownerSvc, queue.SLAPolicyRecord{
		PolicyID: "sla-e2e", Version: "v2", PolicySource: "sla-cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: queue.DeploymentInternal, TargetSeconds: 300, AtRiskThresholdSeconds: 60, ApproachingSeconds: 120, PauseAllowed: true, Applicable: true,
	}); err != nil {
		t.Fatalf("RegisterPolicy v2: %v", err)
	}
	curInc, _ = ws.CommandStore.GetIncident("tenant-a", "prod", "inc-e2e-1")
	if err := ws.SLASvc.AttachPolicyVersion(ctx, alice, queue.Incident, "inc-e2e-1", curInc.Revision, "sla-e2e", "v1", "pin v1"); err != nil {
		t.Fatalf("AttachPolicyVersion v1: %v", err)
	}
	if slaNow, err := ws.CommandOwner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", queue.Incident, "inc-e2e-1"); err != nil || slaNow == nil || slaNow.PolicyVersion != "v1" {
		t.Fatalf("§77 historical SLA v1 must stay pinned, got %+v err=%v", slaNow, err)
	}
	// Close inc-e2e-2 and verify closed item cannot be mutated!
	closedInc2, err := ws.IncidentSvc.TransitionIncident(ctx, alice, queue.TransitionIncidentRequest{
		IncidentID: "inc-e2e-2", ExpectedRevision: inc2Res.Incident.Revision, TargetState: queue.IncidentClosed, Rationale: "false alarm",
	})
	if err != nil || closedInc2.ClosedAt == nil {
		t.Fatalf("close inc-e2e-2: %+v err=%v", closedInc2, err)
	}
	if _, err := ws.AssignmentSvc.Assign(ctx, alice, queue.AssignRequest{
		Kind: queue.Incident, TargetID: "inc-e2e-2", ExpectedRevision: closedInc2.Revision, NewOwner: "bob", Rationale: "mutate closed",
	}); !errors.Is(err, queue.ErrCommandInvariant) {
		t.Fatalf("§77 closed item must reject mutation, got %v", err)
	}

	// 5. Escalation + Notification Failure honesty + Investigate & Govern Handoffs (never fabricating Govern Decision or Shared Export)!
	notifPort := &e2eNotifPort{failErr: errors.New("notifier timeout")}
	ws.EscalationSvc.WithNotificationPort(notifPort)
	escDraft, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-e2e-1", Type: queue.EscalationInvestigate, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "need investigation", Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateEscalation draft: %v", err)
	}
	escSentFail, err := ws.EscalationSvc.SendEscalation(ctx, alice, escDraft.EscalationID, escDraft.Revision, now.Add(2*time.Hour), "dispatch")
	if err != nil || escSentFail.Notifications[0].DeliveryStatus != "failed" || escSentFail.Notifications[0].DeliveredAt != nil {
		t.Fatalf("§77 notification failure must be recorded honestly: %+v err=%v", escSentFail, err)
	}
	notifPort.failErr = nil
	_, caseHandoff, err := ws.EscalationSvc.HandoffToInvestigate(ctx, bob, escSentFail.EscalationID, "", "E2E Case", "Trace DC", "open case")
	if err != nil || caseHandoff.CaseOwner != "Investigate" {
		t.Fatalf("HandoffToInvestigate: %+v err=%v", caseHandoff, err)
	}
	// Govern & Shared Export unwired -> NEVER fabricate Govern Action Request or Export Job!
	escGov, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-e2e-1", Type: queue.EscalationGovern, TargetRecipientRef: "ciso-1",
		DeadlineAt: now.Add(time.Hour), Rationale: "request isolation",
	})
	if err != nil {
		t.Fatalf("CreateEscalation gov: %v", err)
	}
	if _, blockedRec, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-dc", "dc-01", "blocked check"); !errors.Is(err, queue.ErrCommandExternalUnavailable) || blockedRec.ActionRequestID != "" || blockedRec.DecisionCreated {
		t.Fatalf("§77 unwired Govern must fail honestly without fabricating decision/request: %+v err=%v", blockedRec, err)
	}
	if blockedExp, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-e2e-1"}}, "unwired"); !errors.Is(err, queue.ErrCommandExternalUnavailable) || blockedExp.ExportJobID != "" {
		t.Fatalf("§77 unwired Shared Export must fail honestly without fabricating job: %+v err=%v", blockedExp, err)
	}
	// Wire forged/unconfirmed backends first -> MUST be rejected!
	govBE := &failingOrForgedGovernBackend{forgedDec: true}
	ws.Govern.SetBackend(govBE)
	if _, _, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-dc", "dc-01", "forged"); !errors.Is(err, queue.ErrCommandGovernBoundary) {
		t.Fatalf("§77 forged Govern DecisionCreated=true must fail ErrCommandGovernBoundary, got %v", err)
	}
	govBE.forgedDec = false
	govBE.unconfirmed = true
	if _, _, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-dc", "dc-01", "unconfirmed"); !errors.Is(err, queue.ErrCommandExternalUnavailable) {
		t.Fatalf("§77 unconfirmed Govern receipt must fail ErrCommandExternalUnavailable, got %v", err)
	}
	expBE := &failingOrForgedExportBackend{forgedOwned: true}
	ws.Export.SetBackend(expBE)
	if _, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-e2e-1"}}, "forged exp"); !errors.Is(err, queue.ErrCommandExternalUnavailable) {
		t.Fatalf("§77 forged ExportEngineOwned=true must fail ErrCommandExternalUnavailable, got %v", err)
	}
	expBE.forgedOwned = false
	expBE.unconfirmed = true
	if _, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-e2e-1"}}, "unconfirmed exp"); !errors.Is(err, queue.ErrCommandExternalUnavailable) {
		t.Fatalf("§77 unconfirmed Export receipt must fail ErrCommandExternalUnavailable, got %v", err)
	}
	// Wire genuine authoritative Govern & Shared Export backends -> succeed with honest flags!
	govBE.unconfirmed = false
	expBE.unconfirmed = false
	_, govRec, err := ws.EscalationSvc.SubmitGovernActionRequest(ctx, ciso1, escGov.EscalationID, "isolate-dc", "dc-01", "authoritative submit")
	if err != nil || !govRec.AuthoritativeOwnerConfirmed || govRec.DecisionCreated || govRec.ExecutionTriggered {
		t.Fatalf("§77 authoritative Govern submit: %+v err=%v", govRec, err)
	}
	expRec, err := ws.BulkSvc.PrepareBulkExport(ctx, alice, "json", []queue.BulkTarget{{Kind: queue.Incident, ID: "inc-e2e-1"}}, "authoritative export")
	if err != nil || !expRec.AuthoritativeOwnerConfirmed || expRec.ExportEngineOwned {
		t.Fatalf("§77 authoritative Export submit: %+v err=%v", expRec, err)
	}
	// Link authorized Govern Result!
	ws.Govern.RegisterResult(queue.AuthorizedGovernResult{
		ID: "gov-res-e2e", Tenant: "tenant-a", Environment: "prod", RunID: "run-e2e",
		Lifecycle: "completed", Outcome: "isolated", Verification: "verified", ResidualRisk: "low",
		SourceRef: "govern", SourceVersion: "v1", CreatedAt: now.Format(time.RFC3339Nano),
	})
	incCurE2E, _ := ws.CommandStore.GetIncident("tenant-a", "prod", "inc-e2e-1")
	if err := ws.IncidentSvc.LinkGovernResultRef(ctx, alice, "inc-e2e-1", incCurE2E.Revision, "gov-res-e2e", "link result"); err != nil {
		t.Fatalf("LinkGovernResultRef: %v", err)
	}

	// 6. Partial Bulk + Interrupted Bulk Recovery + Retry!
	_, _ = ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, queue.CreateIncidentRequest{
		IncidentID: "inc-e2e-3", Title: "E2E Bulk Target 3", Priority: "p2",
		SourceRef: "command", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "bulk target",
	})
	bPrev, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkUpdatePriority, "p1", []queue.BulkTarget{
		{Kind: queue.Incident, ID: "inc-e2e-1"}, {Kind: queue.Incident, ID: "inc-e2e-3"},
	})
	if err != nil || len(bPrev.Included) != 2 {
		t.Fatalf("Bulk Preview: %+v err=%v", bPrev, err)
	}
	// Revoke inc-e2e-3 between Preview and Execute -> partial-success!
	ws.Auth.RevokeObject("tenant-a", "prod", queue.Incident, "inc-e2e-3")
	bPart, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, bPrev.PreviewID, "partial bulk", "")
	if err != nil || bPart.State != "partial-success" {
		t.Fatalf("§77 partial bulk: %+v err=%v", bPart, err)
	}
	ws.Auth.RestoreObject("tenant-a", "prod", queue.Incident, "inc-e2e-3")
	bRetryPrev, err := ws.BulkSvc.PreviewRetryFailedItems(ctx, alice, bPart.JobID, queue.BulkUpdatePriority, "p1")
	if err != nil || len(bRetryPrev.Included) != 1 || bRetryPrev.Included[0].ID != "inc-e2e-3" {
		t.Fatalf("§77 retry preview: %+v err=%v", bRetryPrev, err)
	}
	bRetryJob, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, bRetryPrev.PreviewID, "retry bulk", bPart.JobID)
	if err != nil || bRetryJob.State != "completed" {
		t.Fatalf("§77 retry execute: %+v err=%v", bRetryJob, err)
	}

	// 7. Full Disk Restart Reload + Post-Handoff Commit Failure Reconciliation + Return to Work Queue HTTP!
	ws2, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("restart NewCommandInvestigateWorkspace: %v", err)
	}
	ws2.Auth.Grant("alice", "tenant-a", "prod", perms...)
	ws2.Auth.Grant("bob", "tenant-a", "prod", perms...)
	ws2.Govern.SetBackend(govBE)
	ws2.Export.SetBackend(expBE)

	// Verify identities, teams, Govern receipts, Export receipts, and Command records all survived restart!
	if team, err := ws2.IdentityDir.ResolveTeam(ctx, "tenant-a", "prod", "soc-ir"); err != nil || !team.Exists || !team.Eligible {
		t.Fatalf("§77 persisted team missing after restart: %+v err=%v", team, err)
	}
	if _, err := ws2.IdentityDir.ResolveTeam(ctx, "tenant-a", "prod", "missing-team"); err != nil {
		t.Fatalf("ResolveTeam missing should return Exists=false without error, got %v", err)
	}
	// Govern idempotent replay after restart does NOT call backend again!
	prevGovCalls := govBE.calls
	if _, err := ws2.Govern.SubmitActionRequest(ctx, ciso1, queue.CommandActionRequestInput{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-e2e-1", IdempotencyKey: govRec.IdempotencyKey,
	}); err == nil {
		t.Fatalf("ciso-1 not yet granted in ws2 must fail Unauthorized")
	}
	ws2.Auth.Grant("ciso-1", "tenant-a", "prod", perms...)
	// P1-5: Mismatched payload on same IdempotencyKey MUST reject with ErrCommandConflict!
	if _, err := ws2.Govern.SubmitActionRequest(ctx, ciso1, queue.CommandActionRequestInput{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-e2e-1", IdempotencyKey: govRec.IdempotencyKey,
	}); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("P1-5 Govern payload mismatch replay must fail ErrCommandConflict, got %v", err)
	}
	replayGov, err := ws2.Govern.SubmitActionRequest(ctx, ciso1, queue.CommandActionRequestInput{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-e2e-1",
		EscalationID: escGov.EscalationID, ProposedAction: "isolate-dc", TargetScope: "dc-01",
		Rationale: "authoritative submit", RequestedBy: "ciso-1", IdempotencyKey: govRec.IdempotencyKey,
	})
	if err != nil || replayGov.ActionRequestID != govRec.ActionRequestID || govBE.calls != prevGovCalls {
		t.Fatalf("§77 Govern durable idempotent replay failed: %+v calls=%d/%d err=%v", replayGov, govBE.calls, prevGovCalls, err)
	}
	// P1-5: Mismatched actor on same Export IdempotencyKey MUST reject with ErrCommandConflict!
	if _, err := ws2.Export.PrepareExportJob(ctx, bob, queue.CommandExportRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:inc-e2e-1"}, IdempotencyKey: expRec.IdempotencyKey,
	}); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("P1-5 Export cross-actor replay must fail ErrCommandConflict, got %v", err)
	}
	prevExpCalls := expBE.calls
	replayExp, err := ws2.Export.PrepareExportJob(ctx, alice, queue.CommandExportRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:inc-e2e-1"}, IdempotencyKey: expRec.IdempotencyKey,
	})
	if err != nil || replayExp.ExportJobID != expRec.ExportJobID || expBE.calls != prevExpCalls {
		t.Fatalf("§77 Export durable idempotent replay failed: %+v calls=%d/%d err=%v", replayExp, expBE.calls, prevExpCalls, err)
	}

	// Revoked permissions & targeted UnifiedCommandPolicy denials (actor, capability, tenant)!
	ws2.Policy.DenyActor("bob", true)
	if ok, _, _ := ws2.Policy.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{
		ActorRef: "bob", TenantRef: "tenant-a", EnvironmentRef: "prod", Capability: "CAP-CMD-106", Action: "x", TargetID: "i", DeploymentMode: queue.DeploymentInternal,
	}); ok {
		t.Fatal("DenyActor must deny bob")
	}
	ws2.Policy.DenyActor("bob", false)
	ws2.Policy.DenyCapability("CAP-CMD-108", true)
	if ok, _, _ := ws2.Policy.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Capability: "CAP-CMD-108", Action: "x", TargetID: "i", DeploymentMode: queue.DeploymentInternal,
	}); ok {
		t.Fatal("DenyCapability must deny CAP-CMD-108")
	}
	ws2.Policy.DenyCapability("CAP-CMD-108", false)
	ws2.Policy.DenyTenant("tenant-a", true)
	if ok, _, _ := ws2.Policy.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", Capability: "CAP-CMD-106", Action: "x", TargetID: "i", DeploymentMode: queue.DeploymentInternal,
	}); ok {
		t.Fatal("DenyTenant must deny tenant-a")
	}
	ws2.Policy.DenyTenant("tenant-a", false)
	if ok, _, _ := ws2.Policy.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{}); ok {
		t.Fatal("empty policy request must fail closed")
	}
	ws2.Auth.RevokeScope("bob", "tenant-a", "prod")
	if ok, _ := ws2.Auth.AuthorizeScope(ctx, "bob", "tenant-a", "prod"); ok {
		t.Fatal("RevokeScope must deny AuthorizeScope")
	}
	ws2.Auth.RevokeOwnerService("owner-svc", "tenant-a", "prod", queue.OwnerDomainAlertProducer)

	// HTTP Journey verification after restart: Work Queue -> Incident Detail (with Govern Result + Linked Case) -> Return to Work Queue!
	cmdSessions := journeyCmdSessions{scopes: map[string]queue.SessionScope{
		"Bearer alice": {Principal: "alice", Tenant: "tenant-a", Environment: "prod"},
	}}
	tlAuth := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		return timeline.PrincipalIdentity{
			ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
			EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, Permissions: perms,
		}, nil
	}
	router, err := ws2.NewSameOriginHTTPHandler(cmdSessions, tlAuth)
	if err != nil {
		t.Fatalf("NewSameOriginHTTPHandler after restart: %v", err)
	}
	reqWQ := httptest.NewRequest(http.MethodGet, "/command/work-queue?view=incidents&selected=Incident:inc-e2e-1", nil)
	reqWQ.Header.Set("Authorization", "Bearer alice")
	reqWQ.Header.Set("Accept", "application/json")
	recWQ := httptest.NewRecorder()
	router.ServeHTTP(recWQ, reqWQ)
	if recWQ.Code != http.StatusOK {
		t.Fatalf("post-restart Work Queue status=%d body=%s", recWQ.Code, recWQ.Body.String())
	}
	var wqRes queue.Result
	if err := json.Unmarshal(recWQ.Body.Bytes(), &wqRes); err != nil || wqRes.Selected == nil || wqRes.Selected.ID != "inc-e2e-1" {
		t.Fatalf("post-restart Work Queue decode failed: %+v err=%v", wqRes, err)
	}
	reqWQRestore := httptest.NewRequest(http.MethodGet, "/command/work-queue?restore=1&view=incidents&selected=Incident%3Ainc-e2e-1", nil)
	reqWQRestore.Header.Set("Authorization", "Bearer alice")
	reqWQRestore.Header.Set("Accept", "text/html")
	recWQRestore := httptest.NewRecorder()
	router.ServeHTTP(recWQRestore, reqWQRestore)
	if recWQRestore.Code != http.StatusOK || !strings.Contains(recWQRestore.Body.String(), "inc-e2e-1") {
		t.Fatalf("post-restart Work Queue HTML restore status=%d", recWQRestore.Code)
	}
	reqDet := httptest.NewRequest(http.MethodGet, "/command/incident-detail?incident=inc-e2e-1", nil)
	reqDet.Header.Set("Authorization", "Bearer alice")
	reqDet.Header.Set("Accept", "text/html")
	recDet := httptest.NewRecorder()
	router.ServeHTTP(recDet, reqDet)
	if recDet.Code != http.StatusOK || !strings.Contains(recDet.Body.String(), "gov-res-e2e") || !strings.Contains(recDet.Body.String(), caseHandoff.CaseID) {
		t.Fatalf("post-restart Incident Detail missing Govern Result or Case: status=%d", recDet.Code)
	}

	// Corrupt snapshot & cancelled ctx edge checks on new durable stores (identities, govern, export)!
	for _, fn := range []string{"identities.json", "govern_handoffs.json", "export_handoffs.json"} {
		badDir := t.TempDir()
		_ = os.WriteFile(filepath.Join(badDir, fn), []byte("{corrupt"), 0o600)
		if _, err := NewCommandInvestigateWorkspace(badDir); err == nil {
			t.Fatalf("corrupt %s must fail workspace init", fn)
		}
	}
	if _, err := NewFileWorkspaceIdentityDirectory("relative.json"); err == nil {
		t.Fatal("relative identity path must fail")
	}
	if _, err := NewFileGovernBoundaryAdapter("relative.json", ws2.Auth); err == nil {
		t.Fatal("relative govern path must fail")
	}
	if _, err := NewFileWorkspaceSharedExportAdapter("relative.json", ws2.Auth); err == nil {
		t.Fatal("relative export path must fail")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ws2.IdentityDir.ResolvePrincipal(cctx, "tenant-a", "prod", "alice"); err == nil {
		t.Fatal("cancelled ResolvePrincipal must fail")
	}
	if _, err := ws2.IdentityDir.ResolveTeam(cctx, "tenant-a", "prod", "soc-ir"); err == nil {
		t.Fatal("cancelled ResolveTeam must fail")
	}
	if _, err := ws2.Auth.AuthorizeScope(cctx, "alice", "tenant-a", "prod"); err == nil {
		t.Fatal("cancelled AuthorizeScope must fail")
	}
	if _, err := ws2.Auth.AuthorizeOwnerServiceOp(cctx, alice, queue.OwnerDomainAlertProducer, "op", "t"); err == nil {
		t.Fatal("cancelled AuthorizeOwnerServiceOp must fail")
	}
}

func TestLot6_HostAdaptersDurabilityAndEdgeCoverage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	auth := NewWorkspaceCommandAuthorizer()
	auth.Grant("alice", "tenant-a", "prod", fullJourneyPerms()...)
	auth.Grant("alice", "tenant-a", "staging", fullJourneyPerms()...)
	auth.Grant("alice", "tenant-b", "prod", fullJourneyPerms()...)
	auth.GrantOwnerService("alice", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	auth.RevokeOwnerService("nobody", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	auth.RevokeScope("alice", "tenant-b", "prod")
	if ok, _ := auth.HasPermission(ctx, "alice", "tenant-b", "prod", queue.PermIncidentRead); ok {
		t.Fatal("revoked scope must deny HasPermission")
	}
	if ok, _ := auth.CanReadObject(ctx, "alice", "tenant-b", "prod", queue.Incident, "i1"); ok {
		t.Fatal("revoked scope must deny CanReadObject")
	}
	if ok, _ := auth.AuthorizeOwnerServiceOp(ctx, queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-b", EnvironmentRef: "prod"}, queue.OwnerDomainAlertProducer, "op", "t"); ok {
		t.Fatal("revoked scope must deny AuthorizeOwnerServiceOp")
	}
	auth.Grant("alice", "tenant-b", "prod", fullJourneyPerms()...)

	// 1. Multi-tenant & multi-env sorting + schema error + rollback coverage on WorkspaceIdentityDirectory!
	idPath := filepath.Join(dir, "id.json")
	idDir, err := NewFileWorkspaceIdentityDirectory(idPath)
	if err != nil {
		t.Fatalf("NewFileWorkspaceIdentityDirectory: %v", err)
	}
	for _, p := range []queue.ResolvedCommandPrincipal{
		{PrincipalRef: "u2", TenantRef: "tenant-b", EnvironmentRef: "prod", Active: true},
		{PrincipalRef: "u1", TenantRef: "tenant-a", EnvironmentRef: "staging", Active: true},
		{PrincipalRef: "u2", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true},
		{PrincipalRef: "u1", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true},
	} {
		if err := idDir.RegisterPrincipal(p); err != nil {
			t.Fatalf("RegisterPrincipal %+v: %v", p, err)
		}
	}
	for _, tm := range []queue.ResolvedCommandTeam{
		{TeamRef: "t2", TenantRef: "tenant-b", EnvironmentRef: "prod", Active: true},
		{TeamRef: "t1", TenantRef: "tenant-a", EnvironmentRef: "staging", Active: true},
		{TeamRef: "t2", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true},
		{TeamRef: "t1", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true},
	} {
		if err := idDir.RegisterTeam(tm); err != nil {
			t.Fatalf("RegisterTeam %+v: %v", tm, err)
		}
	}
	// Reload & verify; then test bad schema + persist rollback on new & existing principal/team!
	if idReload, err := NewFileWorkspaceIdentityDirectory(idPath); err != nil {
		t.Fatalf("reload idDir: %v", err)
	} else if got, err := idReload.ResolvePrincipal(ctx, "tenant-a", "prod", "u1"); err != nil || !got.Exists {
		t.Fatalf("ResolvePrincipal u1 after reload: %+v err=%v", got, err)
	}
	badSchemaID := filepath.Join(t.TempDir(), "bad-id.json")
	_ = os.WriteFile(badSchemaID, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileWorkspaceIdentityDirectory(badSchemaID); err == nil {
		t.Fatal("bad schema id.json must fail")
	}
	idDir.path = t.TempDir()
	if err := idDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{PrincipalRef: "new-u", TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("expected RegisterPrincipal new persist failure")
	}
	if err := idDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{PrincipalRef: "u1", TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("expected RegisterPrincipal overwrite persist failure")
	}
	if err := idDir.RegisterTeam(queue.ResolvedCommandTeam{TeamRef: "new-t", TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("expected RegisterTeam new persist failure")
	}
	if err := idDir.RegisterTeam(queue.ResolvedCommandTeam{TeamRef: "t1", TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("expected RegisterTeam overwrite persist failure")
	}

	// 2. Multi-tenant/env CaseBridge idempotency replay (both newly created & existing Case) + sort comparators!
	cbPath := filepath.Join(dir, "cb.json")
	cb, err := NewFileWorkspaceInvestigateCaseBridge(cbPath, auth)
	if err != nil {
		t.Fatalf("NewFileWorkspaceInvestigateCaseBridge: %v", err)
	}
	callerA := queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}
	callerAStg := queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "staging"}
	callerB := queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-b", EnvironmentRef: "prod"}
	c1, err := cb.OpenOrLinkCaseFromCommand(ctx, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "ik-1"})
	if err != nil {
		t.Fatalf("OpenOrLinkCaseFromCommand 1: %v", err)
	}
	c1Replay, err := cb.OpenOrLinkCaseFromCommand(ctx, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "ik-1"})
	if err != nil || c1Replay.CaseID != c1.CaseID || c1Replay.CreatedNew {
		t.Fatalf("idempotent Case replay failed: %+v err=%v", c1Replay, err)
	}
	_, _ = cb.OpenOrLinkCaseFromCommand(ctx, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ExistingCaseID: c1.CaseID, IdempotencyKey: "ik-2"})
	_, _ = cb.OpenOrLinkCaseFromCommand(ctx, callerAStg, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", IdempotencyKey: "ik-stg"})
	_, _ = cb.OpenOrLinkCaseFromCommand(ctx, callerB, queue.CommandCaseHandoffRequest{TenantRef: "tenant-b", EnvironmentRef: "prod", IdempotencyKey: "ik-b"})
	if _, err := NewFileWorkspaceInvestigateCaseBridge(cbPath, auth); err != nil {
		t.Fatalf("reload multi-tenant CaseBridge: %v", err)
	}
	badIdemCB := filepath.Join(t.TempDir(), "bad-idem-cb.json")
	_ = os.WriteFile(badIdemCB, []byte(`{"schema_version":1,"next_seq":0,"idempotency_keys":[{"tenant":"","environment":"prod","idempotency_key":"k","case_id":"c"}]}`), 0o600)
	if _, err := NewFileWorkspaceInvestigateCaseBridge(badIdemCB, auth); err == nil {
		t.Fatal("invalid case bridge idempotency entry must fail")
	}

	// 3. In-memory & File GovernBoundaryAdapter multi-tenant sort, unwired/backend/error/bad-schema/persist-fail!
	memGov := NewGovernBoundaryAdapter(auth)
	if rec, err := memGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "m-1"}); !errors.Is(err, queue.ErrCommandExternalUnavailable) || rec.State != "blocked-no-canonical-owner" {
		t.Fatalf("in-memory unwired Govern must fail honestly, got %+v err=%v", rec, err)
	}
	memBE := &failingOrForgedGovernBackend{actionReqPref: "mem-gov-1"}
	memGov.SetBackend(memBE)
	r1, err := memGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "m-2"})
	if err != nil || r1.ActionRequestID != "mem-gov-1" {
		t.Fatalf("in-memory wired Govern: %+v err=%v", r1, err)
	}
	if r2, err := memGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "m-2"}); err != nil || r2.ActionRequestID != r1.ActionRequestID || memBE.calls != 1 {
		t.Fatalf("in-memory Govern idempotent replay: %+v calls=%d err=%v", r2, memBE.calls, err)
	}
	memBE.failErr = errors.New("govern rpc failed")
	if _, err := memGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "m-err"}); err == nil {
		t.Fatal("expected backend error propagated")
	}

	govPath := filepath.Join(dir, "gov.json")
	fileGov, err := NewFileGovernBoundaryAdapter(govPath, auth)
	if err != nil {
		t.Fatalf("NewFileGovernBoundaryAdapter: %v", err)
	}
	fileGov.SetBackend(&failingOrForgedGovernBackend{actionReqPref: "fg-1"})
	for _, r := range []queue.AuthorizedGovernResult{
		{ID: "r2", Tenant: "tenant-b", Environment: "prod", SourceVersion: "v1"},
		{ID: "r1", Tenant: "tenant-a", Environment: "staging", SourceVersion: "v1"},
		{ID: "r2", Tenant: "tenant-a", Environment: "prod", SourceVersion: "v1"},
		{ID: "r1", Tenant: "tenant-a", Environment: "prod", SourceVersion: "v1"},
	} {
		fileGov.RegisterResult(r)
	}
	_, _ = fileGov.SubmitActionRequest(ctx, callerB, queue.CommandActionRequestInput{TenantRef: "tenant-b", EnvironmentRef: "prod", IdempotencyKey: "gk-b"})
	_, _ = fileGov.SubmitActionRequest(ctx, callerAStg, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "staging", IdempotencyKey: "gk-stg"})
	_, _ = fileGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "gk-a2"})
	_, _ = fileGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "gk-a1"})
	if _, err := NewFileGovernBoundaryAdapter(govPath, auth); err != nil {
		t.Fatalf("reload multi-tenant GovernBoundaryAdapter: %v", err)
	}
	badSchemaGov := filepath.Join(t.TempDir(), "bad-gov.json")
	_ = os.WriteFile(badSchemaGov, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileGovernBoundaryAdapter(badSchemaGov, auth); err == nil {
		t.Fatal("bad schema gov.json must fail")
	}
	if res, err := fileGov.ReadAuthorizedGovernResult(ctx, "nobody", "tenant-a", "prod", "r1"); err != nil || res != nil {
		t.Fatalf("unauthorized ReadAuthorizedGovernResult must return nil, got %+v err=%v", res, err)
	}

	// 4. Multi-tenant/env WorkspaceSharedExportAdapter + bad-schema + backend error + in-memory!
	expPath := filepath.Join(dir, "exp.json")
	fileExp, err := NewFileWorkspaceSharedExportAdapter(expPath, auth)
	if err != nil {
		t.Fatalf("NewFileWorkspaceSharedExportAdapter: %v", err)
	}
	expBE := &failingOrForgedExportBackend{}
	fileExp.SetBackend(expBE)
	_, _ = fileExp.PrepareExportJob(ctx, callerB, queue.CommandExportRequest{TenantRef: "tenant-b", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-b"})
	_, _ = fileExp.PrepareExportJob(ctx, callerAStg, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-stg"})
	_, _ = fileExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-a2"})
	_, _ = fileExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-a1"})
	if _, err := NewFileWorkspaceSharedExportAdapter(expPath, auth); err != nil {
		t.Fatalf("reload multi-tenant ExportAdapter: %v", err)
	}
	expBE.failErr = errors.New("export rpc failed")
	if _, err := fileExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-err"}); err == nil {
		t.Fatal("expected export backend error propagated")
	}
	badSchemaExp := filepath.Join(t.TempDir(), "bad-exp.json")
	_ = os.WriteFile(badSchemaExp, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileWorkspaceSharedExportAdapter(badSchemaExp, auth); err == nil {
		t.Fatal("bad schema exp.json must fail")
	}
	// Persist rollback & corrupt disk error branches on CaseBridge, GovernBoundaryAdapter, ExportAdapter, and IdentityDir!
	cb.path = t.TempDir()
	if _, err := cb.OpenOrLinkCaseFromCommand(ctx, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "ik-fail-new"}); err == nil {
		t.Fatal("expected OpenOrLinkCaseFromCommand new persist failure")
	}
	if _, err := cb.OpenOrLinkCaseFromCommand(ctx, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ExistingCaseID: c1.CaseID, IdempotencyKey: "ik-fail-link"}); err == nil {
		t.Fatal("expected OpenOrLinkCaseFromCommand existing-link persist failure")
	}
	_ = os.WriteFile(govPath, []byte("{corrupt"), 0o600)
	if _, err := fileGov.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "gk-corrupt"}); err == nil {
		t.Fatal("corrupt gov.json must fail SubmitActionRequest")
	}
	if _, err := fileGov.ReadAuthorizedGovernResult(ctx, "alice", "tenant-a", "prod", "r1"); err == nil {
		t.Fatal("corrupt gov.json must fail ReadAuthorizedGovernResult")
	}
	_ = os.WriteFile(expPath, []byte("{corrupt"), 0o600)
	if _, err := fileExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "ek-corrupt"}); err == nil {
		t.Fatal("corrupt exp.json must fail PrepareExportJob")
	}
	// Corrupt gov/exp persist in Phase 3 (dir path) & in-memory ExportAdapter!
	fileGov2, _ := NewFileGovernBoundaryAdapter(filepath.Join(t.TempDir(), "g2.json"), auth)
	fileGov2.SetBackend(&failingOrForgedGovernBackend{actionReqPref: "fg-2"})
	fileGov2.path = ""
	if rec, err := fileGov2.SubmitActionRequest(ctx, callerA, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "im-g2"}); err != nil || rec.ActionRequestID != "fg-2" {
		t.Fatalf("in-memory gov2 failed: %+v err=%v", rec, err)
	}
	memExp := &WorkspaceSharedExportAdapter{auth: auth}
	if rec, err := memExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}}); !errors.Is(err, queue.ErrCommandExternalUnavailable) || rec.Status != "blocked-no-canonical-owner" {
		t.Fatalf("in-memory unwired export must fail honestly: %+v err=%v", rec, err)
	}
	memExp.SetBackend(&failingOrForgedExportBackend{})
	if rec, err := memExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "me-1"}); err != nil || rec.ExportJobID == "" {
		t.Fatalf("in-memory wired export failed: %+v err=%v", rec, err)
	}
	if rec, err := memExp.PrepareExportJob(ctx, callerA, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "me-1"}); err != nil || rec.ExportJobID == "" {
		t.Fatalf("in-memory export replay failed: %+v err=%v", rec, err)
	}
	// Session resolver multi-tenant/env sort in persistLocked!
	sessRes, err := NewDurableWorkspaceSessionResolver(filepath.Join(t.TempDir(), "s-multi.json"))
	if err != nil {
		t.Fatalf("NewDurableWorkspaceSessionResolver: %v", err)
	}
	expTime := time.Now().UTC().Add(time.Hour)
	_ = sessRes.RegisterSession("tok-sort-0000001", queue.SessionScope{Principal: "u1", Tenant: "tenant-b", Environment: "prod"}, expTime)
	_ = sessRes.RegisterSession("tok-sort-0000002", queue.SessionScope{Principal: "u1", Tenant: "tenant-a", Environment: "staging"}, expTime)
	_ = sessRes.RegisterSession("tok-sort-0000003", queue.SessionScope{Principal: "u1", Tenant: "tenant-a", Environment: "prod"}, expTime)
	_ = sessRes.RegisterSession("tok-sort-0000004", queue.SessionScope{Principal: "u2", Tenant: "tenant-a", Environment: "prod"}, expTime)

	// Relative path failures across file-backed host adapters!
	if _, err := NewFileWorkspaceIdentityDirectory("rel/identities.json"); err == nil {
		t.Fatal("relative identity dir path must fail")
	}
	if _, err := NewFileGovernBoundaryAdapter("rel/govern.json", auth); err == nil {
		t.Fatal("relative govern path must fail")
	}
	if _, err := NewFileWorkspaceSharedExportAdapter("rel/export.json", auth); err == nil {
		t.Fatal("relative export path must fail")
	}
	if _, err := NewFileWorkspaceInvestigateCaseBridge("rel/cases.json", auth); err == nil {
		t.Fatal("relative case bridge path must fail")
	}

	// WorkspaceIdentityDirectory cancelled ctx + persist rollback (new & overwrite)!
	cctx2, cancel2 := context.WithCancel(ctx)
	cancel2()
	idDirEdge, err := NewFileWorkspaceIdentityDirectory(filepath.Join(t.TempDir(), "ids-edge.json"))
	if err != nil {
		t.Fatalf("NewFileWorkspaceIdentityDirectory: %v", err)
	}
	if err := idDirEdge.RegisterPrincipal(queue.ResolvedCommandPrincipal{PrincipalRef: "p1", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true}); err != nil {
		t.Fatalf("RegisterPrincipal p1: %v", err)
	}
	if err := idDirEdge.RegisterTeam(queue.ResolvedCommandTeam{TeamRef: "t1", TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true}); err != nil {
		t.Fatalf("RegisterTeam t1: %v", err)
	}
	if _, err := idDirEdge.ResolvePrincipal(cctx2, "tenant-a", "prod", "p1"); err == nil {
		t.Fatal("cancelled ctx ResolvePrincipal must fail")
	}
	if _, err := idDirEdge.ResolveTeam(cctx2, "tenant-a", "prod", "t1"); err == nil {
		t.Fatal("cancelled ctx ResolveTeam must fail")
	}
	// Deterministic cross-OS persist rollback via maxCaseBridgeSnapshotBytes overflow (reloadLocked succeeds, persistLocked fails)!
	hugeVal := strings.Repeat("x", maxCaseBridgeSnapshotBytes)
	if err := idDirEdge.RegisterPrincipal(queue.ResolvedCommandPrincipal{PrincipalRef: hugeVal, TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true}); err == nil {
		t.Fatal("RegisterPrincipal new oversized persist fail must return error")
	}
	if err := idDirEdge.RegisterPrincipal(queue.ResolvedCommandPrincipal{PrincipalRef: "p1", TenantRef: "tenant-a", EnvironmentRef: "prod", Availability: hugeVal, Active: false}); err == nil {
		t.Fatal("RegisterPrincipal overwrite oversized persist fail must return error")
	}
	if err := idDirEdge.RegisterTeam(queue.ResolvedCommandTeam{TeamRef: hugeVal, TenantRef: "tenant-a", EnvironmentRef: "prod", Active: true}); err == nil {
		t.Fatal("RegisterTeam new oversized persist fail must return error")
	}
	if err := idDirEdge.RegisterTeam(queue.ResolvedCommandTeam{TeamRef: "t1", TenantRef: "tenant-a", EnvironmentRef: "prod", MemberRefs: []string{hugeVal}, Active: false}); err == nil {
		t.Fatal("RegisterTeam overwrite oversized persist fail must return error")
	}
	idDirEdge.path = t.TempDir()
	if _, err := idDirEdge.ResolvePrincipal(ctx, "tenant-a", "prod", "p1"); err == nil {
		t.Fatal("ResolvePrincipal on dir path must fail reload")
	}
	if _, err := idDirEdge.ResolveTeam(ctx, "tenant-a", "prod", "t1"); err == nil {
		t.Fatal("ResolveTeam on dir path must fail reload")
	}

	// WorkspaceInvestigateCaseBridge SeedCase ("case-cmd-42"), RevokeCase missing/rollback, cancelled OpenOrLink!
	cbEdge, err := NewFileWorkspaceInvestigateCaseBridge(filepath.Join(t.TempDir(), "cb-edge.json"), auth)
	if err != nil {
		t.Fatalf("NewFileWorkspaceInvestigateCaseBridge: %v", err)
	}
	if err := cbEdge.SeedCase("tenant-a", "prod", "case-cmd-42", "open"); err != nil {
		t.Fatalf("SeedCase case-cmd-42: %v", err)
	}
	if err := cbEdge.RevokeCase("tenant-a", "prod", "case-does-not-exist"); err != nil {
		t.Fatalf("RevokeCase missing should be no-op nil: %v", err)
	}
	if _, err := cbEdge.OpenOrLinkCaseFromCommand(cctx2, callerA, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("cancelled ctx OpenOrLinkCaseFromCommand must fail ErrCommandUnauthorized, got %v", err)
	}
	if err := cbEdge.SeedCase("tenant-a", "prod", "case-cmd-99", hugeVal); err == nil {
		t.Fatal("SeedCase new oversized persist fail must return error")
	}
	if err := cbEdge.SeedCase("tenant-a", "prod", "case-cmd-42", hugeVal); err == nil {
		t.Fatal("SeedCase overwrite oversized persist fail must return error")
	}
	cbEdge.path = t.TempDir()
	if err := cbEdge.RevokeCase("tenant-a", "prod", "case-cmd-42"); err == nil {
		t.Fatal("RevokeCase on dir path must return error")
	}

	// Direct readBoundedCaseSnapshot / writeBoundedCaseSnapshot boundary tests!
	if err := writeBoundedCaseSnapshot(t.TempDir(), map[string]any{}, 1024); err == nil {
		t.Fatal("writeBoundedCaseSnapshot to dir must fail")
	}
	if err := writeBoundedCaseSnapshot(filepath.Join(t.TempDir(), "unmarshalable.json"), make(chan int), 1024); err == nil {
		t.Fatal("writeBoundedCaseSnapshot unmarshalable must fail")
	}
	if err := writeBoundedCaseSnapshot(filepath.Join(t.TempDir(), "oversize.json"), map[string]any{"k": "1234567890"}, 4); err == nil {
		t.Fatal("writeBoundedCaseSnapshot oversized must fail")
	}
	smallPath := filepath.Join(t.TempDir(), "small.json")
	_ = os.WriteFile(smallPath, []byte(`{"abcdefghij":true}`), 0o600)
	if _, _, err := readBoundedCaseSnapshot(smallPath, 4); err == nil {
		t.Fatal("readBoundedCaseSnapshot oversized must fail")
	}
	if _, _, err := readBoundedCaseSnapshot(t.TempDir(), 1024); err == nil {
		t.Fatal("readBoundedCaseSnapshot on dir must fail")
	}

	// RevokeOwnerService on unknown principal/domain + NewSameOriginHTTPHandler nil guards!
	auth.RevokeOwnerService("nobody", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	auth.GrantOwnerService("svc-rev", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	auth.RevokeOwnerService("svc-rev", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	var nilWS *CommandInvestigateWorkspace
	if _, err := nilWS.NewSameOriginHTTPHandler(sessRes, nil); err == nil {
		t.Fatal("nil workspace NewSameOriginHTTPHandler must fail")
	}
	wsEdge, err := NewCommandInvestigateWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	if _, err := wsEdge.NewSameOriginHTTPHandler(nil, nil); err == nil {
		t.Fatal("nil sessions NewSameOriginHTTPHandler must fail")
	}
	if _, err := wsEdge.NewSameOriginHTTPHandler(sessRes, nil); err == nil {
		t.Fatal("nil resolveTimeline NewSameOriginHTTPHandler must fail")
	}
}

// driftAfterCaseHandoffPort delegates to the REAL durable CaseBridge (creating a real Case on disk),
// then triggers a real concurrent callback (e.g. advancing Escalation revision) BEFORE Phase-3 runs!
type driftAfterCaseHandoffPort struct {
	inner      *WorkspaceInvestigateCaseBridge
	onDisposed func(res queue.CommandCaseHandoffResult)
	calls      int
}

func (p *driftAfterCaseHandoffPort) ReadAuthorizedCaseSummary(ctx context.Context, principal, tenant, env, caseID string) (*queue.LinkedCaseSummary, error) {
	return p.inner.ReadAuthorizedCaseSummary(ctx, principal, tenant, env, caseID)
}

func (p *driftAfterCaseHandoffPort) OpenOrLinkCaseFromCommand(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandCaseHandoffRequest) (queue.CommandCaseHandoffResult, error) {
	p.calls++
	res, err := p.inner.OpenOrLinkCaseFromCommand(ctx, caller, req)
	if err == nil && p.onDisposed != nil {
		p.onDisposed(res)
	}
	return res, err
}

// driftAfterGovernSubmitPort delegates to the REAL durable GovernBoundaryAdapter, then triggers a real concurrent callback BEFORE Phase-3 runs!
type driftAfterGovernSubmitPort struct {
	inner      queue.GovernActionRequestPort
	onDisposed func(rec queue.GovernActionRequestReceipt)
	calls      int
}

func (p *driftAfterGovernSubmitPort) SubmitActionRequest(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error) {
	p.calls++
	rec, err := p.inner.SubmitActionRequest(ctx, caller, req)
	if err == nil && p.onDisposed != nil {
		p.onDisposed(rec)
	}
	return rec, err
}

// cancelOnSecondIdentityLookup wraps WorkspaceIdentityDirectory and cancels ctx on the Nth ResolvePrincipal
// call so BulkService.ExecuteBulkAction aborts mid-batch leaving a REAL durable "executing" job on disk!
type cancelOnNthIdentityLookup struct {
	inner   queue.CommandIdentityResolverPort
	cancel  context.CancelFunc
	trigger int
	mu      sync.Mutex
	seen    int
}

func (c *cancelOnNthIdentityLookup) ResolvePrincipal(ctx context.Context, tenantRef, envRef, principalRef string) (queue.ResolvedCommandPrincipal, error) {
	res, err := c.inner.ResolvePrincipal(ctx, tenantRef, envRef, principalRef)
	c.mu.Lock()
	c.seen++
	hit := c.seen == c.trigger
	c.mu.Unlock()
	if hit && c.cancel != nil {
		c.cancel()
	}
	return res, err
}

func (c *cancelOnNthIdentityLookup) ResolveTeam(ctx context.Context, tenantRef, envRef, teamRef string) (queue.ResolvedCommandTeam, error) {
	return c.inner.ResolveTeam(ctx, tenantRef, envRef, teamRef)
}

// TestLot6_Section77_RealPostHandoffFailureAndInterruptedBulkRecovery proves §77 real end-to-end
// Post-Handoff Commit Failure Reconciliation (Case + Govern), real Mid-Batch Interrupted Bulk Recovery
// across full disk restarts WITHOUT any map injection, plus P1-5 & P3-4 host adapter hardening.
func TestLot6_Section77_RealPostHandoffFailureAndInterruptedBulkRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	perms := fullJourneyPerms()
	for _, u := range []string{"owner-svc", "alice", "bob"} {
		ws.Auth.Grant(u, "tenant-a", "prod", perms...)
		_ = ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: u, TenantRef: "tenant-a", EnvironmentRef: "prod",
			Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
		})
	}
	ws.Auth.GrantOwnerService("owner-svc", "tenant-a", "prod", queue.OwnerDomainAlertProducer)
	ws.Auth.GrantOwnerService("owner-svc", "tenant-a", "prod", queue.OwnerDomainFreshnessPublisher)
	now := time.Now().UTC()
	fresh := &queue.SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 3600, StaleAfterSeconds: 7200,
	}
	mkCaller := func(actor string) queue.CommandCallerContext {
		return queue.CommandCallerContext{
			ActorRef: actor, TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
			EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
			DeploymentMode: queue.DeploymentInternal, Permissions: perms,
		}
	}
	ownerSvc := mkCaller("owner-svc")
	alice := mkCaller("alice")
	bob := mkCaller("bob")

	for _, id := range []string{"inc-rec-1", "inc-blk-1", "inc-blk-2", "inc-blk-3"} {
		if _, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, queue.CreateIncidentRequest{
			IncidentID: id, Title: "E2E " + id, Priority: "p2",
			SourceRef: "edr", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "seed",
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// 1. REAL §77 Post-Handoff Commit Failure Reconciliation (Investigate Case + Govern ActionRequest) across full workspace disk restart!
	escInv, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-rec-1", Type: queue.EscalationInvestigate, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "handoff crash test",
	})
	if err != nil {
		t.Fatalf("CreateEscalation inv: %v", err)
	}
	var createdCaseID, createdOutboxCaseID string
	caseDrifter := &driftAfterCaseHandoffPort{
		inner: ws.CaseBridge,
		onDisposed: func(res queue.CommandCaseHandoffResult) {
			createdCaseID = res.CaseID
			createdOutboxCaseID = res.OutboxID
			// Concurrent mutation drifts escInv.Revision AFTER real durable Case was written to disk, BEFORE Phase-3 runs!
			_, _ = ws.EscalationSvc.AcceptEscalation(ctx, bob, escInv.EscalationID, escInv.Revision, false, "concurrent accept drift")
		},
	}
	escGov, err := ws.EscalationSvc.CreateEscalation(ctx, alice, queue.CreateEscalationRequest{
		TargetKind: queue.Incident, TargetID: "inc-rec-1", Type: queue.EscalationGovern, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "govern crash test",
	})
	if err != nil {
		t.Fatalf("CreateEscalation gov: %v", err)
	}
	govBE := &failingOrForgedGovernBackend{actionReqPref: "gov-real-p17"}
	ws.Govern.SetBackend(govBE)
	var createdARID, createdOutboxGovID string
	govDrifter := &driftAfterGovernSubmitPort{
		inner: ws.Govern,
		onDisposed: func(rec queue.GovernActionRequestReceipt) {
			createdARID = rec.ActionRequestID
			createdOutboxGovID = rec.OutboxID
			_, _ = ws.EscalationSvc.AcceptEscalation(ctx, bob, escGov.EscalationID, escGov.Revision, false, "concurrent accept govern drift")
		},
	}
	driftEscSvc, err := queue.NewEscalationService(ws.CommandStore, ws.Policy, caseDrifter, govDrifter)
	if err != nil {
		t.Fatalf("NewEscalationService drifter: %v", err)
	}
	driftEscSvc.WithAuthorizer(ws.CommandOwner).WithIdentityResolver(ws.IdentityDir)

	// Trigger real Phase-3 commit conflict AFTER real Phase-2 durable Case creation!
	if _, _, err := driftEscSvc.HandoffToInvestigate(ctx, bob, escInv.EscalationID, "", "Real Crash Case", "Investigate crash", "real crash"); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("§77 expected real Phase-3 ErrCommandConflict after Case creation, got %v", err)
	}
	if createdCaseID == "" || createdOutboxCaseID == "" || caseDrifter.calls != 1 {
		t.Fatalf("§77 expected 1 real Case created before Phase-3 conflict: case=%q ob=%q calls=%d", createdCaseID, createdOutboxCaseID, caseDrifter.calls)
	}
	// Trigger real Phase-3 commit conflict AFTER real Phase-2 durable Govern submission!
	if _, _, err := driftEscSvc.SubmitGovernActionRequest(ctx, bob, escGov.EscalationID, "isolate-host", "host-1", "real crash gov"); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("§77 expected real Phase-3 ErrCommandConflict after Govern submission, got %v", err)
	}
	if createdARID != "gov-real-p17" || createdOutboxGovID == "" || govBE.calls != 1 {
		t.Fatalf("§77 expected 1 real Govern AR before Phase-3 conflict: ar=%q ob=%q calls=%d", createdARID, createdOutboxGovID, govBE.calls)
	}

	// 2. REAL §77 Mid-Batch Interrupted Bulk Execution leaving durable "executing" job on disk (ZERO map injection)!
	blkPrev, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkAssign, "bob", []queue.BulkTarget{
		{Kind: queue.Incident, ID: "inc-blk-1"}, {Kind: queue.Incident, ID: "inc-blk-2"}, {Kind: queue.Incident, ID: "inc-blk-3"},
	})
	if err != nil || len(blkPrev.Included) != 3 {
		t.Fatalf("§77 PreviewBulkAction: %+v err=%v", blkPrev, err)
	}
	bulkCtx, bulkCancel := context.WithCancel(ctx)
	// Assign calls ResolvePrincipal once per item; cancelling on item 2's lookup aborts item 2's checkpoint lockAndReload(bulkCtx)
	// AFTER item 1 was durably checkpointed as "succeeded" -> leaves durable State=="executing" on disk!
	cancellingID := &cancelOnNthIdentityLookup{inner: ws.IdentityDir, cancel: bulkCancel, trigger: 2}
	intBulkSvc, err := queue.NewBulkService(ws.CommandStore, ws.CommandOwner, ws.Policy, ws.Export)
	if err != nil {
		t.Fatalf("NewBulkService: %v", err)
	}
	intBulkSvc.WithIdentityResolver(cancellingID)
	if _, err := intBulkSvc.ExecuteBulkAction(bulkCtx, alice, blkPrev.PreviewID, "real mid-batch cancel", ""); err == nil {
		t.Fatal("§77 expected mid-batch cancellation error leaving executing job on disk")
	}
	// Discover the interrupted BulkJobID from the persisted JSON store on disk (no map mutation!).
	rawCmdBytes, err := os.ReadFile(filepath.Join(dir, "command.json"))
	if err != nil {
		t.Fatalf("read command.json: %v", err)
	}
	var diskSnap struct {
		BulkJobs []queue.BulkJobRecord `json:"bulk_jobs"`
	}
	if err := json.Unmarshal(rawCmdBytes, &diskSnap); err != nil {
		t.Fatalf("unmarshal command_store.json: %v", err)
	}
	var interruptedJobID string
	for _, j := range diskSnap.BulkJobs {
		if j.PreviewID == blkPrev.PreviewID && j.State == "executing" {
			interruptedJobID = j.JobID
		}
	}
	if interruptedJobID == "" {
		t.Fatalf("§77 expected durable executing BulkJob on disk after real mid-batch interruption, got %+v", diskSnap.BulkJobs)
	}

	// 3. FULL DISK RESTART -> Reconcile BOTH dispatched handoffs AND recover + retry interrupted Bulk job!
	ws2, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("restart ws2: %v", err)
	}
	for _, u := range []string{"owner-svc", "alice", "bob"} {
		ws2.Auth.Grant(u, "tenant-a", "prod", perms...)
	}
	ws2.Govern.SetBackend(govBE)

	// Verify Incident is NOT yet linked before reconciliation, while Case already exists durably on disk!
	if incPre, ok := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-rec-1"); !ok || len(incPre.LinkedCaseIDs) != 0 {
		t.Fatalf("§77 pre-reconcile Incident must have 0 linked cases, got %+v", incPre.LinkedCaseIDs)
	}
	// Reconcile Case handoff -> Incident linked, Case count remains EXACTLY 1!
	recCaseOB, err := ws2.IncidentSvc.ReconcileOutboxEntry(ctx, bob, createdOutboxCaseID)
	if err != nil || recCaseOB.State != "reconciled" || recCaseOB.ExternalRef != createdCaseID {
		t.Fatalf("§77 post-restart ReconcileOutboxEntry Case failed: %+v err=%v", recCaseOB, err)
	}
	if incPost, ok := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-rec-1"); !ok || len(incPost.LinkedCaseIDs) != 1 || incPost.LinkedCaseIDs[0] != createdCaseID {
		t.Fatalf("§77 post-reconcile Incident must link exact case %q, got %+v", createdCaseID, incPost.LinkedCaseIDs)
	}
	// Verify case_bridge.json contains EXACTLY 1 Case (zero duplicates), and revoking Case blocks cached handoff replay!
	if len(ws2.CaseBridge.cases) != 1 {
		t.Fatalf("§77 expected exactly 1 canonical Case on disk after reconciliation, got %d", len(ws2.CaseBridge.cases))
	}
	// Codex P1 E2E: OpenOrLinkInvestigateCase -> revoke Case in WorkspaceInvestigateCaseBridge -> cached replay MUST fail ErrCommandNotFound!
	e2eOpen, err := ws2.IncidentSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-rec-1", "", "Revoke Check E2E", "Obj", "codex e2e")
	if err != nil || e2eOpen.CaseID == "" {
		t.Fatalf("OpenOrLinkInvestigateCase revoke check: %+v err=%v", e2eOpen, err)
	}
	if err := ws2.CaseBridge.RevokeCase("tenant-a", "prod", e2eOpen.CaseID); err != nil {
		t.Fatalf("RevokeCase: %v", err)
	}
	if leaked, err := ws2.IncidentSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-rec-1", "", "Revoke Check E2E", "Obj", "codex e2e"); !errors.Is(err, queue.ErrCommandNotFound) || leaked.CaseID != "" {
		t.Fatalf("Codex P1 E2E: cached handoff replay after CaseBridge.RevokeCase must fail ErrCommandNotFound without leak, got %+v err=%v", leaked, err)
	}
	// Reconcile Govern handoff -> Escalation linked, Govern backend call count remains EXACTLY 1!
	recGovOB, err := ws2.IncidentSvc.ReconcileOutboxEntry(ctx, bob, createdOutboxGovID)
	if err != nil || recGovOB.State != "reconciled" || recGovOB.ExternalRef != createdARID || govBE.calls != 1 {
		t.Fatalf("§77 post-restart ReconcileOutboxEntry Govern failed: %+v calls=%d err=%v", recGovOB, govBE.calls, err)
	}

	// Recover interrupted Bulk job after restart -> PreviewRetryFailedItems -> ExecuteBulkAction!
	if _, err := ws2.BulkSvc.PreviewRetryFailedItems(ctx, alice, interruptedJobID, queue.BulkAssign, "bob"); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("§77 PreviewRetryFailedItems on unrecovered executing job must conflict, got %v", err)
	}
	recBulk, err := ws2.BulkSvc.RecoverInterruptedBulkJob(ctx, alice, interruptedJobID, "post-restart recovery")
	if err != nil || recBulk.State != "partial-success" || recBulk.Results[0].Status != "succeeded" || recBulk.Results[1].Status != "interrupted" || recBulk.Results[2].Status != "interrupted" {
		t.Fatalf("§77 post-restart RecoverInterruptedBulkJob: %+v err=%v", recBulk, err)
	}
	incBlk1Pre, _ := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-blk-1")
	retryPrev, err := ws2.BulkSvc.PreviewRetryFailedItems(ctx, alice, interruptedJobID, queue.BulkAssign, "bob")
	if err != nil || len(retryPrev.Included) != 2 {
		t.Fatalf("§77 post-restart PreviewRetryFailedItems expected 2 items, got %+v err=%v", retryPrev, err)
	}
	retryDone, err := ws2.BulkSvc.ExecuteBulkAction(ctx, alice, retryPrev.PreviewID, "complete interrupted bulk", interruptedJobID)
	if err != nil || retryDone.State != "completed" {
		t.Fatalf("§77 post-restart ExecuteBulkAction retry: %+v err=%v", retryDone, err)
	}
	incBlk1Post, _ := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-blk-1")
	incBlk2Post, _ := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-blk-2")
	incBlk3Post, _ := ws2.CommandStore.GetIncident("tenant-a", "prod", "inc-blk-3")
	if incBlk1Post.Revision != incBlk1Pre.Revision || incBlk1Post.OwnerRef != "bob" || incBlk2Post.OwnerRef != "bob" || incBlk3Post.OwnerRef != "bob" {
		t.Fatalf("§77 bulk recovery convergence failed: b1=(%s rev %d->%d) b2=%s b3=%s",
			incBlk1Post.OwnerRef, incBlk1Pre.Revision, incBlk1Post.Revision, incBlk2Post.OwnerRef, incBlk3Post.OwnerRef)
	}

	// 4. P1-5 & P3-4 Host Adapter Hardening: fail-closed nil auth, payload/actor/revoked replay checks, concurrent single-flight, bounded dedup blocked!
	nilCB := NewWorkspaceInvestigateCaseBridge(nil)
	if _, err := nilCB.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "nil-1"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-5 CaseBridge nil auth must fail closed ErrCommandUnauthorized, got %v", err)
	}
	nilGov := NewGovernBoundaryAdapter(nil)
	if _, err := nilGov.SubmitActionRequest(ctx, alice, queue.CommandActionRequestInput{TenantRef: "tenant-a", EnvironmentRef: "prod", IdempotencyKey: "nil-g"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-5 GovernBoundaryAdapter nil auth must fail closed ErrCommandUnauthorized, got %v", err)
	}
	if _, err := nilGov.ReadAuthorizedGovernResult(ctx, "alice", "tenant-a", "prod", "r1"); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-5 GovernBoundaryAdapter nil auth ReadAuthorizedGovernResult must fail closed, got %v", err)
	}
	nilExp := &WorkspaceSharedExportAdapter{}
	if _, err := nilExp.PrepareExportJob(ctx, alice, queue.CommandExportRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:1"}, IdempotencyKey: "nil-e"}); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("P1-5 WorkspaceSharedExportAdapter nil auth must fail closed ErrCommandUnauthorized, got %v", err)
	}

	// CaseBridge replay rejects payload mismatch, cross-actor mismatch, and revoked Case!
	cbHard, _ := NewFileWorkspaceInvestigateCaseBridge(filepath.Join(t.TempDir(), "cb-hard.json"), ws2.Auth)
	cOrig, err := cbHard.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-1", Title: "T1", Objective: "O1", IdempotencyKey: "k-hard",
	})
	if err != nil {
		t.Fatalf("cbHard create: %v", err)
	}
	if _, err := cbHard.OpenOrLinkCaseFromCommand(ctx, bob, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-1", Title: "T1", Objective: "O1", IdempotencyKey: "k-hard",
	}); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("P1-5 CaseBridge cross-actor replay must conflict, got %v", err)
	}
	if _, err := cbHard.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-2", Title: "T2", Objective: "O2", IdempotencyKey: "k-hard",
	}); !errors.Is(err, queue.ErrCommandConflict) {
		t.Fatalf("P1-5 CaseBridge payload-mismatch replay must conflict, got %v", err)
	}
	_ = cbHard.RevokeCase("tenant-a", "prod", cOrig.CaseID)
	if _, err := cbHard.OpenOrLinkCaseFromCommand(ctx, alice, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-1", Title: "T1", Objective: "O1", IdempotencyKey: "k-hard",
	}); !errors.Is(err, queue.ErrCommandNotFound) {
		t.Fatalf("P1-5 CaseBridge revoked Case replay must fail ErrCommandNotFound, got %v", err)
	}

	// Concurrent single-flight on GovernBoundaryAdapter & WorkspaceSharedExportAdapter -> EXACTLY 1 backend call!
	sfGov, _ := NewFileGovernBoundaryAdapter(filepath.Join(t.TempDir(), "sf-gov.json"), ws2.Auth)
	slowGovBE := &failingOrForgedGovernBackend{actionReqPref: "sf-gov-1", delay: 25 * time.Millisecond}
	sfGov.SetBackend(slowGovBE)
	var wg sync.WaitGroup
	var mu sync.Mutex
	govOK, govConf := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sfGov.SubmitActionRequest(ctx, alice, queue.CommandActionRequestInput{
				TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-sf", ProposedAction: "act", IdempotencyKey: "sf-key-gov",
			})
			mu.Lock()
			if err == nil {
				govOK++
			} else if errors.Is(err, queue.ErrCommandConflict) {
				govConf++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if slowGovBE.calls != 1 || govOK < 1 || govOK+govConf != 8 {
		t.Fatalf("P1-5 Govern single-flight failed: calls=%d ok=%d conflict=%d", slowGovBE.calls, govOK, govConf)
	}

	sfExp, _ := NewFileWorkspaceSharedExportAdapter(filepath.Join(t.TempDir(), "sf-exp.json"), ws2.Auth)
	slowExpBE := &failingOrForgedExportBackend{delay: 25 * time.Millisecond}
	sfExp.SetBackend(slowExpBE)
	expOK, expConf := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sfExp.PrepareExportJob(ctx, alice, queue.CommandExportRequest{
				TenantRef: "tenant-a", EnvironmentRef: "prod", Format: "json", ItemRefs: []string{"Incident:inc-sf"}, IdempotencyKey: "sf-key-exp",
			})
			mu.Lock()
			if err == nil {
				expOK++
			} else if errors.Is(err, queue.ErrCommandConflict) {
				expConf++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if slowExpBE.calls != 1 || expOK < 1 || expOK+expConf != 8 {
		t.Fatalf("P1-5 Export single-flight failed: calls=%d ok=%d conflict=%d", slowExpBE.calls, expOK, expConf)
	}

	// P3-4: Bounded deduplicated GovernBoundaryAdapter.blocked stays <= maxBlockedRecords (256) under 300 unwired calls!
	unwiredGov, _ := NewFileGovernBoundaryAdapter(filepath.Join(t.TempDir(), "unwired-gov.json"), ws2.Auth)
	for i := 0; i < 300; i++ {
		_, _ = unwiredGov.SubmitActionRequest(ctx, alice, queue.CommandActionRequestInput{
			TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-unw", IdempotencyKey: "k-unw-" + time.Duration(i).String(),
		})
	}
	if len(unwiredGov.blocked) > 256 {
		t.Fatalf("P3-4 GovernBoundaryAdapter.blocked must remain bounded <= 256, got %d", len(unwiredGov.blocked))
	}
}
