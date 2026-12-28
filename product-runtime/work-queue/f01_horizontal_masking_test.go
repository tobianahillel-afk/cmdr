package workqueue

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubFailingNotifPort struct {
	delivered bool
}

func (p *stubFailingNotifPort) DeliverNotification(_ context.Context, _ CommandCallerContext, req NotificationDeliveryRequest) (NotificationDeliveryReceipt, error) {
	if !p.delivered {
		return NotificationDeliveryReceipt{Status: "failed"}, errors.New("delivery failed")
	}
	return NotificationDeliveryReceipt{
		DeliveryReceiptID:           "rcpt-" + req.NotificationID,
		Status:                      "delivered",
		DeliveredAt:                 time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		AuthoritativeOwnerConfirmed: true,
	}, nil
}

// TestF01_HorizontalCommandMasking_PerCaseValidationTaskAndEscalations verifies the
// Lot 4 §8 horizontal F01 remediations in product-runtime/work-queue:
//   - P1-1: Per-Case revocation on LinkedCaseIDs (maskIncidentRecordLiveWithCasePort,
//     GET /command/incidents[/{id}], IncidentService mutations) and GET /command/escalations,
//     plus fail-closed scrubbing when casePort == nil.
//   - P1-2: Revoked ValidationTask scrubbed from StalenessAcks on BOTH Incident and Task
//     projections (maskIncidentRecordLive, maskTaskRecordLive, HTTP GET & mutations).
//   - P1-3: Escalation mutation responses (Create/Send/Accept/DeclineOrReturn/Handoff/Govern
//     and POST /command/escalations/{send,accept,decline-return}) mask LinkedCaseID,
//     GovernActionReqID, and AuditTrail per live caller permissions and per-Case revocation.
func TestF01_HorizontalCommandMasking_PerCaseValidationTaskAndEscalations(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	storePath := filepath.Join(t.TempDir(), "cmd-f01-horiz.json")
	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	auth := newStubCmdAuth()
	allPerms := []string{
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage,
		PermTaskManage, PermAlertRead, PermAlertManage, PermSignalRead, PermSignalManage,
		PermSettingsTenantRead, PermSettingsTenantManage, PermInvestigateCaseRead,
		PermInvestigateCaseCreate, PermGovernActionRequestCreate, PermGovernResultRead,
	}
	auth.Grant("alice", "tenant-a", "prod", allPerms...)
	auth.GrantOwnerService("alice", "tenant-a", "prod",
		OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner,
	)
	// Bob can coordinate and read/manage incidents & tasks, but has NO Case read and NO Govern read/request!
	auth.Grant("bob", "tenant-a", "prod", PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage)

	pol := &stubCmdPolicy{}
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	casePort := &stubCasePort{cases: map[string]*LinkedCaseSummary{
		"case-vis-1": {CaseID: "case-vis-1", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"},
		"case-rev-2": {CaseID: "case-rev-2", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"},
	}}
	govPort := &stubGovernPort{}
	notifPort := &stubFailingNotifPort{delivered: true}

	owner, err := NewCanonicalCommandOwner(store, auth, casePort)
	if err != nil {
		t.Fatalf("NewCanonicalCommandOwner: %v", err)
	}
	qSvc, _ := NewCommandQueueService(store, owner, pol)
	qSvc.WithAuthorizer(owner)
	qSvc.now = nowFn

	asgnSvc, _ := NewAssignmentService(store, pol)
	asgnSvc.WithAuthorizer(owner).WithIdentityResolver(idRes)
	asgnSvc.now = nowFn

	ownSvc, _ := NewOwnershipService(store, pol)
	ownSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	ownSvc.now = nowFn

	prioSvc, _ := NewPriorityService(store, pol)
	prioSvc.WithAuthorizer(owner)
	prioSvc.now = nowFn

	slaSvc, _ := NewSLAService(store, pol)
	slaSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	slaSvc.now = nowFn

	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	incSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithCaseReadPort(casePort)
	incSvc.now = nowFn

	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	tskSvc.now = nowFn

	bulkSvc, _ := NewBulkService(store, owner, pol, nil)
	bulkSvc.now = nowFn

	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)
	escSvc.WithAuthorizer(owner).WithIdentityResolver(idRes).WithCaseReadPort(casePort).WithNotificationPort(notifPort)
	escSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: allPerms, CorrelationID: "corr-f01-alice",
	}
	bob := CommandCallerContext{
		ActorRef: "bob", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage},
		CorrelationID: "corr-f01-bob",
	}
	sessions := &stubCmdSessionResolver{byToken: map[string]CommandCallerContext{
		"tok-alice": alice, "tok-bob": bob,
	}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")
	h, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{
		Sessions:      sessions,
		Store:         store,
		Owner:         owner,
		Auth:          owner,
		QueueSvc:      qSvc,
		AssignmentSvc: asgnSvc,
		OwnershipSvc:  ownSvc,
		PrioritySvc:   prioSvc,
		SLASvc:        slaSvc,
		IncidentSvc:   incSvc,
		TaskSvc:       tskSvc,
		BulkSvc:       bulkSvc,
		EscalationSvc: escSvc,
		CSRFSecret:    csrfSecret,
		Now:           nowFn,
	})
	if err != nil {
		t.Fatalf("NewCommandMutationsHTTPHandler: %v", err)
	}
	fresh := &SourceFreshness{
		Source: "edr", SourceVersion: "v1", PolicyVersion: "pol-1",
		ObservedAt:        now.Add(-5 * time.Minute).Format(time.RFC3339),
		AgingAfterSeconds: 3600, StaleAfterSeconds: 7200,
	}
	staleFresh := &SourceFreshness{
		Source: "edr", SourceVersion: "v1", PolicyVersion: "pol-1",
		ObservedAt:        now.Add(-3 * time.Hour).Format(time.RFC3339),
		AgingAfterSeconds: 600, StaleAfterSeconds: 1200,
	}

	// Seed Incident with two linked cases + stale source -> AcknowledgeStaleness(createValidationTask=true).
	incRes, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-f01-1", DedupKey: "dk-f01-1", Title: "F01 Horiz Incident",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("CreateOrDeduplicateIncident: %v", err)
	}
	if _, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, incRes.Incident.IncidentID, "case-vis-1", "", "", "link vis"); err != nil {
		t.Fatalf("link case-vis-1: %v", err)
	}
	if _, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, incRes.Incident.IncidentID, "case-rev-2", "", "", "link rev"); err != nil {
		t.Fatalf("link case-rev-2: %v", err)
	}

	// Mark Incident stale so AcknowledgeStaleness creates a validation Task recorded in StalenessAcks[0].ValidationTask!
	incCur, _ := store.GetIncident("tenant-a", "prod", incRes.Incident.IncidentID)
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, incCur.IncidentID, incCur.Revision, *staleFresh, "mark stale"); err != nil {
		t.Fatalf("UpdateSourceFreshness stale inc: %v", err)
	}
	incCur, _ = store.GetIncident("tenant-a", "prod", incCur.IncidentID)
	ackInc, err := qSvc.AcknowledgeStaleness(ctx, alice, Incident, incCur.IncidentID, incCur.Revision, "ack stale inc", true)
	if err != nil || ackInc.ValidationTaskID == "" {
		t.Fatalf("AcknowledgeStaleness inc: %+v err=%v", ackInc, err)
	}
	incValTaskID := ackInc.ValidationTaskID

	// Also seed a Task, mark stale, AcknowledgeStaleness(createValidationTask=true), and restore freshness!
	tsk, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-f01-1", Title: "F01 Horiz Task", ExpectedResult: "verify task staleness", IncidentID: incCur.IncidentID,
		SourceKind: "incident", SourceID: incCur.IncidentID, SourceFreshness: fresh, Rationale: "seed task",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Task, tsk.TaskID, tsk.Revision, *staleFresh, "mark stale task"); err != nil {
		t.Fatalf("UpdateSourceFreshness stale task: %v", err)
	}
	tskCur, _ := store.GetTask("tenant-a", "prod", tsk.TaskID)
	ackTsk, err := qSvc.AcknowledgeStaleness(ctx, alice, Task, tskCur.TaskID, tskCur.Revision, "ack stale task", true)
	if err != nil || ackTsk.ValidationTaskID == "" {
		t.Fatalf("AcknowledgeStaleness task: %+v err=%v", ackTsk, err)
	}
	tskValTaskID := ackTsk.ValidationTaskID

	// Refresh both targets back to fresh so mutations succeed.
	incCur, _ = store.GetIncident("tenant-a", "prod", incCur.IncidentID)
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, incCur.IncidentID, incCur.Revision, *fresh, "refresh inc"); err != nil {
		t.Fatalf("refresh inc: %v", err)
	}
	tskCur, _ = store.GetTask("tenant-a", "prod", tskCur.TaskID)
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Task, tskCur.TaskID, tskCur.Revision, *fresh, "refresh task"); err != nil {
		t.Fatalf("refresh task: %v", err)
	}

	// 1. P1-1 & P1-2: Before revocation, alice sees BOTH linked cases AND BOTH validation tasks!
	getJSON := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rIncBefore := getJSON("/command/incidents/"+incCur.IncidentID, "tok-alice")
	if rIncBefore.Code != http.StatusOK ||
		!strings.Contains(rIncBefore.Body.String(), "case-vis-1") ||
		!strings.Contains(rIncBefore.Body.String(), "case-rev-2") ||
		!strings.Contains(rIncBefore.Body.String(), incValTaskID) {
		t.Fatalf("pre-revocation incident expected both cases & validation task, got %d %s", rIncBefore.Code, rIncBefore.Body.String())
	}
	rTskBefore := getJSON("/command/tasks/"+tskCur.TaskID, "tok-alice")
	if rTskBefore.Code != http.StatusOK || !strings.Contains(rTskBefore.Body.String(), tskValTaskID) {
		t.Fatalf("pre-revocation task expected validation task %q, got %d %s", tskValTaskID, rTskBefore.Code, rTskBefore.Body.String())
	}

	// Revoke case-rev-2 per-Case (alice STILL holds PermInvestigateCaseRead!) AND revoke BOTH validation Tasks!
	casePort.mu.Lock()
	delete(casePort.cases, "case-rev-2")
	casePort.mu.Unlock()
	owner.RevokeObject("tenant-a", "prod", string(Task), incValTaskID)
	owner.RevokeObject("tenant-a", "prod", string(Task), tskValTaskID)

	// Verify GET /command/incidents, GET /command/incidents/{id}, TransitionIncident, and dedup CreateOrDeduplicateIncident
	// ALL strip case-rev-2 AND incValTaskID (including from StalenessAcks) while retaining case-vis-1!
	for _, path := range []string{"/command/incidents", "/command/incidents/" + incCur.IncidentID} {
		rec := getJSON(path, "tok-alice")
		if rec.Code != http.StatusOK ||
			!strings.Contains(rec.Body.String(), "case-vis-1") ||
			strings.Contains(rec.Body.String(), "case-rev-2") ||
			strings.Contains(rec.Body.String(), incValTaskID) {
			t.Fatalf("F01 P1-1/P1-2 %s leaked revoked case or validation task: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	incCur, _ = store.GetIncident("tenant-a", "prod", incCur.IncidentID)
	trInc, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incCur.IncidentID, ExpectedRevision: incCur.Revision,
		TargetState: IncidentTriaged, Rationale: "triage check",
	})
	if err != nil {
		t.Fatalf("TransitionIncident: %v", err)
	}
	if len(trInc.LinkedCaseIDs) != 1 || trInc.LinkedCaseIDs[0] != "case-vis-1" {
		t.Fatalf("F01 P1-1 TransitionIncident must filter revoked case-rev-2: %+v", trInc.LinkedCaseIDs)
	}
	if len(trInc.StalenessAcks) != 1 || trInc.StalenessAcks[0].ValidationTask != "" {
		t.Fatalf("F01 P1-2 TransitionIncident must scrub revoked StalenessAcks.ValidationTask: %+v", trInc.StalenessAcks)
	}
	dedupRes, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		DedupKey: "dk-f01-1", Title: "Dedup hit", SourceRef: "edr", SourceVersion: "v1", Rationale: "dedup",
	})
	if err != nil || !dedupRes.Deduplicated || len(dedupRes.Incident.LinkedCaseIDs) != 1 || dedupRes.Incident.LinkedCaseIDs[0] != "case-vis-1" ||
		dedupRes.Incident.StalenessAcks[0].ValidationTask != "" {
		t.Fatalf("F01 P1-1/P1-2 dedup Incident leaked revoked case or validation task: %+v err=%v", dedupRes.Incident, err)
	}

	// Verify GET /command/tasks, GET /command/tasks/{id}, and TransitionTask scrub tskValTaskID from StalenessAcks!
	for _, path := range []string{"/command/tasks", "/command/tasks/" + tskCur.TaskID} {
		rec := getJSON(path, "tok-alice")
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), tskValTaskID) {
			t.Fatalf("F01 P1-2 %s leaked revoked ValidationTask in StalenessAcks: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	tskCur, _ = store.GetTask("tenant-a", "prod", tskCur.TaskID)
	trTsk, err := tskSvc.TransitionTask(ctx, alice, tskCur.TaskID, tskCur.Revision, TaskInProgress, "", "start task")
	if err != nil {
		t.Fatalf("TransitionTask: %v", err)
	}
	if len(trTsk.StalenessAcks) != 1 || trTsk.StalenessAcks[0].ValidationTask != "" {
		t.Fatalf("F01 P1-2 TransitionTask must scrub revoked StalenessAcks.ValidationTask: %+v", trTsk.StalenessAcks)
	}

	// Fail-closed check: maskIncidentRecordLiveWithCasePort & maskEscalationRecordLive with nil casePort strip linked cases even with PermInvestigateCaseRead!
	incRaw, _ := store.GetIncident("tenant-a", "prod", incCur.IncidentID)
	nilPortInc, err := maskIncidentRecordLiveWithCasePort(ctx, auth, store, nil, alice, incRaw)
	if err != nil || len(nilPortInc.LinkedCaseIDs) != 0 {
		t.Fatalf("F01 P1-1 nil casePort must fail closed on LinkedCaseIDs: %+v err=%v", nilPortInc.LinkedCaseIDs, err)
	}

	// 2. P1-3: Escalation mutation responses (Send, Accept, DeclineOrReturn) MUST mask LinkedCaseID, GovernActionReqID, AuditTrail!
	escDraft, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incCur.IncidentID, Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: now.Add(2 * time.Hour), Rationale: "draft esc", Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateEscalation draft: %v", err)
	}
	// Inject linked Case + Govern ActionRequest ID on persisted Escalation (as produced by prior handoffs).
	unlock, lErr := store.lockAndReload(ctx)
	if lErr != nil {
		t.Fatalf("lockAndReload: %v", lErr)
	}
	ek := cmdScopedKey{"tenant-a", "prod", escDraft.EscalationID}
	storedEsc := store.escalations[ek]
	storedEsc.LinkedCaseID = "case-vis-1"
	storedEsc.GovernActionReqID = "gov-ar-secret-42"
	store.escalations[ek] = storedEsc
	if pErr := store.persistLocked(); pErr != nil {
		unlock()
		t.Fatalf("persistLocked: %v", pErr)
	}
	unlock()

	// Helper for POST JSON to HTTP handler.
	postJSON := func(path, tok string, caller CommandCallerContext, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.Host = "cmdr.local"
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-CSRF-Token", ComputeCommandCSRFTokenForRequest(csrfSecret, caller, req))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// SendEscalation by alice AFTER revoking case-vis-1 -> LinkedCaseID & AuditTrail scrubbed, GovernActionReqID preserved!
	casePort.mu.Lock()
	delete(casePort.cases, "case-vis-1")
	casePort.mu.Unlock()
	rSend := postJSON("/command/escalations/send", "tok-alice", alice, map[string]any{
		"escalation_id": escDraft.EscalationID,
		"expected_rev":  escDraft.Revision,
		"note":          "sending escalation",
	})
	if rSend.Code != http.StatusOK || strings.Contains(rSend.Body.String(), "case-vis-1") ||
		strings.Contains(rSend.Body.String(), "audit_trail") || !strings.Contains(rSend.Body.String(), "gov-ar-secret-42") {
		t.Fatalf("F01 P1-3 POST /command/escalations/send leaked revoked case or audit_trail: %d %s", rSend.Code, rSend.Body.String())
	}

	// Restore case-vis-1 so it is valid for alice, then Bob (NO Case read, NO Govern read) calls Accept & DeclineOrReturn!
	casePort.mu.Lock()
	casePort.cases["case-vis-1"] = &LinkedCaseSummary{CaseID: "case-vis-1", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"}
	casePort.mu.Unlock()
	curEsc, _ := store.GetEscalation("tenant-a", "prod", escDraft.EscalationID)
	rAccept := postJSON("/command/escalations/accept", "tok-bob", bob, map[string]any{
		"escalation_id": escDraft.EscalationID,
		"expected_rev":  curEsc.Revision,
		"note":          "bob accepts",
	})
	if rAccept.Code != http.StatusOK || strings.Contains(rAccept.Body.String(), "case-vis-1") ||
		strings.Contains(rAccept.Body.String(), "gov-ar-secret-42") || strings.Contains(rAccept.Body.String(), "audit_trail") {
		t.Fatalf("F01 P1-3 POST /command/escalations/accept leaked Case/Govern/AuditTrail to unauthorized bob: %d %s", rAccept.Code, rAccept.Body.String())
	}
	curEsc, _ = store.GetEscalation("tenant-a", "prod", escDraft.EscalationID)
	rReturn := postJSON("/command/escalations/decline-return", "tok-bob", bob, map[string]any{
		"escalation_id": escDraft.EscalationID,
		"expected_rev":  curEsc.Revision,
		"target_state":  string(EscalationReturnedForInfo),
		"note":          "bob returns",
	})
	if rReturn.Code != http.StatusOK || strings.Contains(rReturn.Body.String(), "case-vis-1") ||
		strings.Contains(rReturn.Body.String(), "gov-ar-secret-42") || strings.Contains(rReturn.Body.String(), "audit_trail") {
		t.Fatalf("F01 P1-3 POST /command/escalations/decline-return leaked Case/Govern/AuditTrail to unauthorized bob: %d %s", rReturn.Code, rReturn.Body.String())
	}

	// Also verify HandoffToInvestigate & SubmitGovernActionRequest mask responses cleanly and respect resolveCaseReadPort fallbacks!
	escInv, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incCur.IncidentID, Type: EscalationInvestigate,
		TargetRecipientRef: "alice", DeadlineAt: now.Add(2 * time.Hour), Rationale: "handoff inv",
	})
	if err != nil {
		t.Fatalf("CreateEscalation inv: %v", err)
	}
	escInvDone, _, err := escSvc.HandoffToInvestigate(ctx, alice, escInv.EscalationID, "case-vis-1", "", "", "link vis")
	if err != nil || escInvDone.LinkedCaseID != "case-vis-1" {
		t.Fatalf("HandoffToInvestigate expected authorized LinkedCaseID: %+v err=%v", escInvDone, err)
	}
	escGov, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incCur.IncidentID, Type: EscalationGovern,
		TargetRecipientRef: "alice", DeadlineAt: now.Add(2 * time.Hour), Rationale: "handoff gov",
	})
	if err != nil {
		t.Fatalf("CreateEscalation gov: %v", err)
	}
	escGovDone, _, err := escSvc.SubmitGovernActionRequest(ctx, alice, escGov.EscalationID, "isolate-host", "host-1", "contain")
	if err != nil || escGovDone.GovernActionReqID == "" {
		t.Fatalf("SubmitGovernActionRequest expected GovernActionReqID: %+v err=%v", escGovDone, err)
	}

	// Exercise nil-receiver, casePort-fallback, and error-propagation helpers for full branch coverage.
	if (*IncidentService)(nil).effectiveCaseReadPort() != nil || (*EscalationService)(nil).effectiveCaseReadPort() != nil ||
		(*commandMutationsHTTPHandler)(nil).effectiveCaseReadPort() != nil {
		t.Fatal("nil receivers must return nil caseReadPort")
	}
	if resolveCaseReadPort(nil, casePort, nil) == nil || resolveCaseReadPort(nil, nil, owner) == nil || resolveCaseReadPort(nil, nil, auth) != nil {
		t.Fatal("resolveCaseReadPort precedence check failed")
	}
	hOnlyInc := &commandMutationsHTTPHandler{cfg: CommandMutationsHTTPConfig{IncidentSvc: incSvc}}
	if hOnlyInc.effectiveCaseReadPort() == nil {
		t.Fatal("handler fallback to IncidentSvc caseReadPort failed")
	}
	hOnlyEsc := &commandMutationsHTTPHandler{cfg: CommandMutationsHTTPConfig{EscalationSvc: escSvc}}
	if hOnlyEsc.effectiveCaseReadPort() == nil {
		t.Fatal("handler fallback to EscalationSvc caseReadPort failed")
	}
	hOnlyAuth := &commandMutationsHTTPHandler{cfg: CommandMutationsHTTPConfig{Auth: owner}}
	if hOnlyAuth.effectiveCaseReadPort() == nil {
		t.Fatal("handler fallback to Auth owner caseReadPort failed")
	}
	if _, err := maskEscalationRecordLive(ctx, nil, casePort, alice, storedEsc); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("maskEscalationRecordLive nil auth expected ErrCommandUnauthorized, got %v", err)
	}
	if _, err := maskEscalationRecordLive(ctx, auth, nil, alice, storedEsc); err != nil {
		t.Fatalf("maskEscalationRecordLive nil casePort unexpected err: %v", err)
	} else {
		maskedNilCase, _ := maskEscalationRecordLive(ctx, auth, nil, alice, storedEsc)
		if maskedNilCase.LinkedCaseID != "" || len(maskedNilCase.AuditTrail) != 0 {
			t.Fatalf("maskEscalationRecordLive nil casePort must fail closed: %+v", maskedNilCase)
		}
	}
	failAuth := newStubCmdAuth()
	failAuth.failErr = errors.New("auth down")
	if _, err := maskStalenessAcksLive(ctx, nil, alice, []StalenessAck{{ValidationTask: "tsk-1"}}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("maskStalenessAcksLive nil auth expected ErrCommandUnauthorized, got %v", err)
	}
	if maskedFailAcks, err := maskStalenessAcksLive(ctx, failAuth, alice, []StalenessAck{{ValidationTask: "tsk-1"}}); err == nil && (len(maskedFailAcks) != 1 || maskedFailAcks[0].ValidationTask != "") {
		t.Fatalf("maskStalenessAcksLive failing auth must fail closed stripping ValidationTask, got %+v", maskedFailAcks)
	}
	if _, err := maskStalenessAcksLive(ctx, owner, alice, []StalenessAck{{ValidationTask: ""}}); err != nil {
		t.Fatalf("maskStalenessAcksLive empty ValidationTask unexpected err: %v", err)
	}
	if _, err := maskEscalationRecordLive(ctx, failAuth, casePort, alice, storedEsc); err == nil {
		t.Fatal("maskEscalationRecordLive expected error propagation when auth fails")
	}
	if _, err := maskIncidentRecordLiveWithCasePort(ctx, owner, store, casePort, alice, incRaw); err != nil {
		t.Fatalf("maskIncidentRecordLiveWithCasePort unexpected err: %v", err)
	}
	// Trigger error path when auth fails specifically on StalenessAcks in maskTaskRecordLive / maskIncidentRecordLiveWithCasePort.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := maskIncidentRecordLiveWithCasePort(cancelCtx, owner, store, casePort, alice, incRaw); err == nil {
		t.Fatal("cancelled context must fail maskIncidentRecordLiveWithCasePort")
	}
	if _, err := maskTaskRecordLive(cancelCtx, owner, store, alice, tskCur); err == nil {
		t.Fatal("cancelled context must fail maskTaskRecordLive")
	}
}
