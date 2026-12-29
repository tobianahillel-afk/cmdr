package workqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type stubCmdSessionResolver struct {
	byToken map[string]CommandCallerContext
}

func (s *stubCmdSessionResolver) ResolveCommandCaller(r *http.Request) (context.Context, CommandCallerContext, error) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c, ok := s.byToken[tok]
	if !ok {
		return nil, CommandCallerContext{}, errors.New("unauthorized")
	}
	return r.Context(), c, nil
}

func TestCommandMutationsHTTP_InteractiveHTMLAllServiceGroupsAndSecurity(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	fresh := freshOwnerSource(now, "siem")

	store, err := NewFileCommandStore(filepath.Join(dir, "cmd-http.json"))
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	auth := newStubCmdAuth()
	allPerms := []string{
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage,
		PermTaskManage, PermAlertRead, PermAlertManage, PermSignalRead, PermSignalManage,
		PermSharedEntityManage, PermSharedSavedViewRead, PermSharedSavedViewManage, PermSharedReportExport,
		PermSettingsTenantRead, PermSettingsTenantManage, PermInvestigateCaseRead,
		PermInvestigateCaseCreate, PermGovernActionRequestCreate, PermGovernResultRead,
	}
	auth.Grant("alice", "tenant-a", "prod", allPerms...)
	auth.GrantOwnerService("alice", "tenant-a", "prod",
		OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner,
	)
	auth.Grant("bob", "tenant-a", "prod", PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermGovernActionRequestCreate)
	auth.Grant("eve", "tenant-b", "prod", allPerms...)

	pol := &stubCmdPolicy{}
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	casePort := &stubCasePort{cases: map[string]*LinkedCaseSummary{
		"case-secret-99": {CaseID: "case-secret-99", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"},
	}}
	owner, err := NewCanonicalCommandOwner(store, auth, casePort)
	if err != nil {
		t.Fatalf("NewCanonicalCommandOwner: %v", err)
	}
	qSvc, _ := NewCommandQueueService(store, owner, pol)
	qSvc.WithAuthorizer(owner)
	qSvc.now = nowFn

	asgnSvc, _ := NewAssignmentService(store, pol)
	asgnSvc.WithAuthorizer(auth).WithIdentityResolver(idRes)
	asgnSvc.now = nowFn

	ownSvc, _ := NewOwnershipService(store, pol)
	ownSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	ownSvc.now = nowFn

	prioSvc, _ := NewPriorityService(store, pol)
	prioSvc.WithAuthorizer(auth)
	prioSvc.now = nowFn

	slaSvc, _ := NewSLAService(store, pol)
	slaSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	slaSvc.now = nowFn

	incSvc, _ := NewIncidentService(store, pol, nil, nil)
	incSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithCaseReadPort(casePort)
	incSvc.now = nowFn

	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	tskSvc.now = nowFn

	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	bulkSvc.now = nowFn

	escSvc, _ := NewEscalationService(store, pol, nil, nil)
	escSvc.WithAuthorizer(auth).WithIdentityResolver(idRes).WithCaseReadPort(casePort)
	escSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: allPerms, CorrelationID: "corr-cmd-http",
	}
	bob := CommandCallerContext{
		ActorRef: "bob", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermGovernActionRequestCreate},
	}
	zero := CommandCallerContext{
		ActorRef: "zero", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
	}
	eve := CommandCallerContext{
		ActorRef: "eve", TenantRef: "tenant-b", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-b"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: allPerms,
	}
	sessions := &stubCmdSessionResolver{byToken: map[string]CommandCallerContext{
		"tok-alice": alice, "tok-bob": bob, "tok-zero": zero, "tok-eve": eve,
	}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef")

	if _, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{}); err == nil {
		t.Fatal("expected nil config rejected")
	}
	if _, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{
		Sessions: sessions, Store: store, Owner: owner, Auth: auth,
		QueueSvc: qSvc, AssignmentSvc: asgnSvc, OwnershipSvc: ownSvc, PrioritySvc: prioSvc,
		SLASvc: slaSvc, IncidentSvc: incSvc, TaskSvc: tskSvc, BulkSvc: bulkSvc, EscalationSvc: escSvc,
		CSRFSecret: []byte("short"),
	}); err == nil {
		t.Fatal("expected short CSRF secret rejected")
	}

	h, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{
		Sessions: sessions, Store: store, Owner: owner, Auth: auth,
		QueueSvc: qSvc, AssignmentSvc: asgnSvc, OwnershipSvc: ownSvc, PrioritySvc: prioSvc,
		SLASvc: slaSvc, IncidentSvc: incSvc, TaskSvc: tskSvc, BulkSvc: bulkSvc, EscalationSvc: escSvc,
		CSRFSecret: csrfSecret, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("NewCommandMutationsHTTPHandler: %v", err)
	}
	bearerReq := func(tok string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/command/incidents/create", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}
	aliceCSRF := ComputeCommandCSRFTokenForRequest(csrfSecret, alice, bearerReq("tok-alice"))
	bobCSRF := ComputeCommandCSRFTokenForRequest(csrfSecret, bob, bearerReq("tok-bob"))
	if !VerifyCommandCSRFTokenForRequest(csrfSecret, alice, bearerReq("tok-alice"), aliceCSRF) ||
		VerifyCommandCSRFTokenForRequest(csrfSecret, alice, bearerReq("tok-alice-rotated"), aliceCSRF) ||
		!VerifyCommandCSRFToken(csrfSecret, alice, ComputeCommandCSRFToken(csrfSecret, alice)) ||
		VerifyCommandCSRFToken(csrfSecret, alice, "bad") {
		t.Fatal("CSRF helper verification failed")
	}

	postJSON := func(path, tok, csrf, origin, sfs string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Host = "cmdr.local"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	getReq := func(target, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Ingest alert + Create Incident (JSON) + Create Task (form-urlencoded with _csrf)!
	if r := postJSON("/command/incidents/ingest-alert", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"alert_id": "alrt-h1", "kind": "alert", "dedup_key": "dk-h1", "severity": "high",
		"confidence": "high", "status": "open", "source_ref": "siem", "source_version": "v1", "observed_at": now,
	}); r.Code != http.StatusCreated {
		t.Fatalf("ingest-alert expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/create", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "title": "HTTP Incident 1", "priority": "p1",
		"alert_ids": []string{"alrt-h1"}, "source_ref": "siem", "source_version": "v1",
		"source_freshness": fresh, "rationale": "create via http",
	}); r.Code != http.StatusCreated {
		t.Fatalf("create incident expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/tasks/create", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"task_id": "tsk-h1", "title": "HTTP Task 1", "expected_result": "verified", "source_kind": "incident",
		"source_id": "inc-h1", "incident_id": "inc-h1", "priority": "p1", "source_freshness": fresh, "rationale": "seed task",
	}); r.Code != http.StatusCreated {
		t.Fatalf("create task expected 201, got %d %s", r.Code, r.Body.String())
	}
	// Create second task via application/x-www-form-urlencoded with _csrf!
	fTsk := url.Values{
		"_csrf": {aliceCSRF}, "task_id": {"tsk-h2"}, "title": {"Form Task 2"},
		"expected_result": {"done"}, "source_kind": {"standalone"}, "rationale": {"from html form"},
	}
	reqFT := httptest.NewRequest(http.MethodPost, "/command/tasks/create", strings.NewReader(fTsk.Encode()))
	reqFT.Host = "cmdr.local"
	reqFT.Header.Set("Authorization", "Bearer tok-alice")
	reqFT.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFT.Header.Set("Origin", "https://cmdr.local")
	reqFT.Header.Set("Sec-Fetch-Site", "same-origin")
	recFT := httptest.NewRecorder()
	h.ServeHTTP(recFT, reqFT)
	if recFT.Code != http.StatusCreated {
		t.Fatalf("form task create expected 201, got %d %s", recFT.Code, recFT.Body.String())
	}

	incRev := func() uint64 {
		rec, _ := store.GetIncident("tenant-a", "prod", "inc-h1")
		return rec.Revision
	}
	tskRev := func(id string) uint64 {
		rec, _ := store.GetTask("tenant-a", "prod", id)
		return rec.Revision
	}

	// 2. Assignment + Ownership + Priority + SLA + Incident/Task transitions + Bulk + Freshness + Escalations + Saved Views!
	// First verify A07 stale expected_rev -> 409 Conflict!
	if rStale := postJSON("/command/assignment/propose", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev() + 99, "proposed_owner": "bob", "rationale": "stale",
	}); rStale.Code != http.StatusConflict {
		t.Fatalf("stale expected_rev expected 409, got %d %s", rStale.Code, rStale.Body.String())
	}
	// Propose -> Decline, Propose -> Accept, Release, Assign!
	rProp := postJSON("/command/assignment/propose", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "proposed_owner": "bob", "rationale": "propose bob",
	})
	if rProp.Code != http.StatusCreated {
		t.Fatalf("assignment propose expected 201, got %d %s", rProp.Code, rProp.Body.String())
	}
	var propOut struct {
		Proposal AssignmentProposal `json:"proposal"`
	}
	_ = json.Unmarshal(rProp.Body.Bytes(), &propOut)
	if r := postJSON("/command/assignment/decline", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "proposal_id": propOut.Proposal.ProposalID, "rationale": "busy",
	}); r.Code != http.StatusOK {
		t.Fatalf("assignment decline expected 200, got %d %s", r.Code, r.Body.String())
	}
	rProp2 := postJSON("/command/assignment/propose", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "proposed_owner": "alice", "rationale": "propose alice",
	})
	var prop2Out struct {
		Proposal AssignmentProposal `json:"proposal"`
	}
	_ = json.Unmarshal(rProp2.Body.Bytes(), &prop2Out)
	if r := postJSON("/command/assignment/accept", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "proposal_id": prop2Out.Proposal.ProposalID, "rationale": "accept",
	}); r.Code != http.StatusOK {
		t.Fatalf("assignment accept expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/assignment/release", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "rationale": "handoff",
	}); r.Code != http.StatusOK {
		t.Fatalf("assignment release expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/assignment/assign", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "new_owner": "alice", "rationale": "assign",
	}); r.Code != http.StatusOK {
		t.Fatalf("assignment assign expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Ownership operational + canonical
	if r := postJSON("/command/ownership/operational", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "object_id": "inc-h1", "expected_rev": incRev(), "operational_owner": "alice",
		"contributors": []string{"bob"}, "provenance": "soc-ops", "rationale": "ops owner",
	}); r.Code != http.StatusOK {
		t.Fatalf("ownership operational expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/ownership/canonical", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "object_id": "inc-h1", "product_owner": "owner-1", "register_source": "cmdb",
		"register_version": "v1", "identity_status": "resolved", "govern_approver_ref": "gov-1",
	}); r.Code != http.StatusOK {
		t.Fatalf("ownership canonical expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Priority update + divergence + suggest + contest
	if r := postJSON("/command/priority/update", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "object_id": "inc-h1", "expected_rev": incRev(), "priority": "p0", "urgency": "critical", "rationale": "escalated",
	}); r.Code != http.StatusOK {
		t.Fatalf("priority update expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/priority/divergence", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "expected_rev": incRev(), "dimensions": []string{"priority", "severity"}, "explanation": "business critical host",
	}); r.Code != http.StatusOK {
		t.Fatalf("priority divergence expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/priority/suggest", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "expected_rev": incRev(), "dimension": "impact", "value": "high", "rationale": "wide blast radius",
	}); r.Code != http.StatusCreated {
		t.Fatalf("priority suggest expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/priority/contest", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "expected_rev": incRev(), "dimension": "severity", "target_source": "siem", "rationale": "noisy rule",
	}); r.Code != http.StatusOK {
		t.Fatalf("priority contest expected 200, got %d %s", r.Code, r.Body.String())
	}

	// SLA register + attach + pause + resume + breach-followup (not breached -> 422 invariant, proving real service wiring!)
	if r := postJSON("/command/sla/register-policy", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"policy_id": "pol-h1", "version": "v1", "policy_source": "sla-owner", "calendar_source": "24x7",
		"timezone": "UTC", "target_seconds": 3600,
		"at_risk_threshold_seconds": 600, "approaching_seconds": 1800, "pause_allowed": true, "applicable": true,
	}); r.Code != http.StatusCreated {
		t.Fatalf("sla register expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/sla/attach", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "policy_id": "pol-h1", "policy_version": "v1", "rationale": "attach",
	}); r.Code != http.StatusOK {
		t.Fatalf("sla attach expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/sla/pause", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "timezone": "UTC", "reason": "awaiting customer",
	}); r.Code != http.StatusOK {
		t.Fatalf("sla pause expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/sla/resume", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "reason": "customer replied",
	}); r.Code != http.StatusOK {
		t.Fatalf("sla resume expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/sla/breach-followup", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incRev(), "recipient_ref": "bob", "rationale": "not yet breached",
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sla breach-followup on healthy SLA expected 422, got %d %s", r.Code, r.Body.String())
	}

	// Incident transition + link-case (no case bridge -> 503 honest external) + link-govern-result (no govern owner -> 503) + action-request + reconcile-outbox!
	if r := postJSON("/command/incidents/transition", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "expected_rev": incRev(), "target_state": "in-progress", "rationale": "triaged",
	}); r.Code != http.StatusOK {
		t.Fatalf("incident transition expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/link-case", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "title": "Case", "objective": "Obj", "rationale": "investigate",
	}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("incident link-case without case bridge expected 503, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/link-govern-result", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "expected_rev": incRev(), "result_id": "res-1", "rationale": "link",
	}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("link-govern-result without govern owner expected 503, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/action-request", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"incident_id": "inc-h1", "proposed_action": "isolate-host", "target_scope": "host-1", "rationale": "contain",
	}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("incident action-request without govern port expected 503, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/incidents/reconcile-outbox", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"outbox_id": "outbox-missing",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("reconcile-outbox missing expected 404, got %d %s", r.Code, r.Body.String())
	}

	// Task dependency + stale-mutation guard -> freshness update -> transition + close + invalidate-relation!
	if r := postJSON("/command/tasks/dependency", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"task_id": "tsk-h1", "expected_rev": tskRev("tsk-h1"), "depends_on_task_id": "tsk-h2", "rationale": "depends",
	}); r.Code != http.StatusOK {
		t.Fatalf("task dependency expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/tasks/transition", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"task_id": "tsk-h2", "expected_rev": tskRev("tsk-h2"), "target_state": "in-progress", "rationale": "stale blocked",
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("task transition without freshness expected 422, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/freshness/update", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Task", "target_id": "tsk-h2", "expected_rev": tskRev("tsk-h2"), "source_freshness": fresh, "rationale": "publish freshness",
	}); r.Code != http.StatusOK {
		t.Fatalf("task freshness update expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/tasks/transition", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"task_id": "tsk-h2", "expected_rev": tskRev("tsk-h2"), "target_state": "in-progress", "rationale": "work",
	}); r.Code != http.StatusOK {
		t.Fatalf("task transition expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/tasks/close", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"task_id": "tsk-h2", "expected_rev": tskRev("tsk-h2"), "terminal_state": "done", "outcome": "ok", "close_reason": "done",
	}); r.Code != http.StatusOK {
		t.Fatalf("task close expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/tasks/invalidate-relation", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"relation_id": "rel-missing", "reason": "stale",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("invalidate-relation missing expected 404, got %d", r.Code)
	}

	// Bulk preview + execute (AddLabel from Increment 2!) + retry-preview + recover + export-prep!
	rPrev := postJSON("/command/bulk/preview", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"action": "add-label", "value": "http-bulk-tag",
		"targets": []map[string]string{{"kind": "Incident", "id": "inc-h1"}, {"kind": "Task", "id": "tsk-h1"}},
	})
	if rPrev.Code != http.StatusOK {
		t.Fatalf("bulk preview expected 200, got %d %s", rPrev.Code, rPrev.Body.String())
	}
	var prevOut struct {
		Preview BulkPreview `json:"preview"`
	}
	_ = json.Unmarshal(rPrev.Body.Bytes(), &prevOut)
	if r := postJSON("/command/bulk/execute", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"preview_id": prevOut.Preview.PreviewID, "rationale": "tag via http",
	}); r.Code != http.StatusOK {
		t.Fatalf("bulk execute expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/bulk/retry-preview", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"prior_job_id": "bjob-missing", "action": "add-label", "value": "tag",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("bulk retry-preview missing expected 404, got %d", r.Code)
	}
	if r := postJSON("/command/bulk/recover", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"job_id": "bjob-missing", "reason": "restart",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("bulk recover missing expected 404, got %d", r.Code)
	}
	if r := postJSON("/command/bulk/export-prep", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"format": "json", "targets": []map[string]string{{"kind": "Task", "id": "tsk-h1"}}, "rationale": "export",
	}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("bulk export-prep without export owner expected 503, got %d", r.Code)
	}

	// Freshness update + acknowledge!
	incNow, _ := store.GetIncident("tenant-a", "prod", "inc-h1")
	if r := postJSON("/command/freshness/update", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "target_id": "inc-h1", "expected_rev": incNow.Revision, "source_freshness": fresh, "rationale": "refresh",
	}); r.Code != http.StatusOK {
		t.Fatalf("freshness update expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/freshness/acknowledge", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"kind": "Incident", "id": "inc-h1", "expected_rev": incNow.Revision + 1, "rationale": "ack",
	}); r.Code != http.StatusOK {
		t.Fatalf("freshness acknowledge expected 200, got %d %s", r.Code, r.Body.String())
	}

	// Escalations create (draft) -> send -> accept -> decline-return (already accepted -> 409/422) -> handoff -> action-request!
	rEsc := postJSON("/command/escalations/create", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"target_kind": "Incident", "target_id": "inc-h1", "type": "hierarchical",
		"target_recipient_ref": "bob", "deadline_at": now.Add(time.Hour), "rationale": "esc", "draft": true,
	})
	if rEsc.Code != http.StatusCreated {
		t.Fatalf("escalation create expected 201, got %d %s", rEsc.Code, rEsc.Body.String())
	}
	var escOut struct {
		Escalation EscalationRecord `json:"escalation"`
	}
	_ = json.Unmarshal(rEsc.Body.Bytes(), &escOut)
	if r := postJSON("/command/escalations/send", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "expected_rev": 1, "note": "send now",
	}); r.Code != http.StatusOK {
		t.Fatalf("escalation send expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/escalations/accept", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "expected_rev": 2, "take_ownership": false, "note": "accepted",
	}); r.Code != http.StatusOK {
		t.Fatalf("escalation accept expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/escalations/decline-return", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "expected_rev": 3, "target_state": "declined", "note": "too late",
	}); r.Code != http.StatusConflict {
		t.Fatalf("decline-return on accepted escalation expected 409, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/escalations/handoff-investigate", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "title": "Handoff Case", "objective": "Obj", "rationale": "handoff",
	}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("escalation handoff without case bridge expected 503, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/escalations/action-request", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "proposed_action": "block-ip", "target_scope": "fw-1", "rationale": "block",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("non-recipient escalation action-request expected 403, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/escalations/action-request", "tok-bob", bobCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"escalation_id": escOut.Escalation.EscalationID, "proposed_action": "block-ip", "target_scope": "fw-1", "rationale": "block",
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("hierarchical escalation action-request expected 422 invariant, got %d %s", r.Code, r.Body.String())
	}

	// Saved Views save + revoke!
	if r := postJSON("/command/views/save", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-h1", "name": "HTTP View", "base_view": "all", "version": "v1",
	}); r.Code != http.StatusCreated {
		t.Fatalf("save view expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/command/views/revoke", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"view_id": "sv-h1", "expected_rev": 1, "rationale": "retire",
	}); r.Code != http.StatusOK {
		t.Fatalf("revoke view expected 200, got %d %s", r.Code, r.Body.String())
	}

	// 3. All 6 Interactive GET Pages (HTML + JSON + all 7 UI states + anti-oracle + permission-denied)!
	for _, path := range []string{"/command/incidents", "/command/incidents/inc-h1", "/command/tasks", "/command/tasks/tsk-h1", "/command/bulk", "/command/escalations"} {
		rHTML := getReq(path+"?return=%2Fcommand%2Fwork-queue", "tok-alice", "text/html")
		if rHTML.Code != http.StatusOK || !strings.Contains(rHTML.Body.String(), `aria-label="Context bar"`) ||
			!strings.Contains(rHTML.Header().Get("Content-Security-Policy"), "form-action 'self'") {
			t.Fatalf("GET %s HTML failed: %d %s", path, rHTML.Code, rHTML.Body.String())
		}
		rJSON := getReq(path, "tok-alice", "application/json")
		if rJSON.Code != http.StatusOK {
			t.Fatalf("GET %s JSON failed: %d", path, rJSON.Code)
		}
	}
	// F08: Synthetic ?ui_state= must be rejected with 400 Bad Request across all values!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		r := getReq("/command/incidents/inc-h1?ui_state="+st, "tok-alice", "text/html")
		if r.Code != http.StatusBadRequest {
			t.Fatalf("F08 synthetic ui_state=%s expected 400, got %d", st, r.Code)
		}
	}
	// Cross-tenant anti-oracle -> uniform 404!
	if r := getReq("/command/incidents/inc-h1", "tok-eve", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant incident expected 404, got %d", r.Code)
	}
	if r := getReq("/command/tasks/tsk-h1", "tok-eve", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant task expected 404, got %d", r.Code)
	}
	// Zero-perm user -> 403 permission-denied on collections!
	for _, col := range []string{"/command/incidents", "/command/tasks", "/command/bulk", "/command/escalations"} {
		if r := getReq(col, "tok-zero", "text/html"); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `data-ui-state="permission-denied"`) {
			t.Fatalf("zero-perm %s HTML expected 403, got %d", col, r.Code)
		}
		if r := getReq(col, "tok-zero", "application/json"); r.Code != http.StatusForbidden {
			t.Fatalf("zero-perm %s JSON expected 403, got %d", col, r.Code)
		}
	}
	// 4. Adversarial POST guards (CSRF, Origin, Sec-Fetch-Site, unknown field, trailing JSON, bad method, bad CT, unauth, Govern boundary)!
	if r := postJSON("/command/incidents/create", "tok-alice", "", "https://cmdr.local", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", r.Code)
	}
	if r := postJSON("/command/incidents/create", "tok-alice", aliceCSRF, "https://evil.example", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("mismatched Origin expected 403, got %d", r.Code)
	}
	if r := postJSON("/command/incidents/create", "tok-alice", aliceCSRF, "https://cmdr.local", "cross-site", map[string]any{"title": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", r.Code)
	}
	if r := postJSON("/command/incidents/create", "", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{"title": "x"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST expected 401, got %d", r.Code)
	}
	if r := postJSON("/command/incidents/create", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{"unknown_field": 1}); r.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field expected 400, got %d", r.Code)
	}
	if r := postJSON("/command/bulk/preview", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{
		"action": "transition-state", "value": "pending-decision", "targets": []map[string]string{{"kind": "Incident", "id": "inc-h1"}},
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Govern boundary bulk state expected 422, got %d", r.Code)
	}
	if r := getReq("/command/incidents/create", "tok-alice", "application/json"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on POST route expected 405, got %d", r.Code)
	}
	if r := getReq("/command/unknown-route", "tok-alice", "application/json"); r.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", r.Code)
	}
	if r := getReq("/command/incidents?tenant=tenant-b", "tok-alice", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("client tenant query param expected 400, got %d", r.Code)
	}
	if r := getReq("/command/incidents?ui_state=bogus", "tok-alice", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid ui_state expected 400, got %d", r.Code)
	}
	if r := getReq("/command/incidents/bad*id", "tok-alice", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid object id expected 400, got %d", r.Code)
	}
	if r := getReq("/command/incidents?return=https://evil.example", "tok-alice", "text/html"); r.Code != http.StatusOK || strings.Contains(r.Body.String(), "evil.example") {
		t.Fatalf("unsafe return URL must be stripped, got %d", r.Code)
	}
	if r := getReq("/command/incidents", "", "text/html"); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET expected 401, got %d", r.Code)
	}
	if r := getReq("/command/tasks/tsk-missing", "tok-alice", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("missing task expected 404, got %d", r.Code)
	}
	// Edge cases for form decoding (ints, bools, lists, duplicates, bad content-type, trailing JSON, JSON _csrf, empty/partial/stale states).
	postRaw := func(path, ct, body, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Host = "cmdr.local"
		req.Header.Set("Authorization", "Bearer tok-alice")
		req.Header.Set("Content-Type", ct)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := postRaw("/command/incidents/create", "text/plain", "hi", aliceCSRF); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain expected 415, got %d", r.Code)
	}
	if r := postRaw("/command/incidents/create", "application/json", `{"title":"a"}{"extra":1}`, aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/incidents/create", "application/json", `null`, aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("null JSON expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/incidents/create", "application/json", `{"_csrf":123}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("non-string _csrf expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/tasks/create", "application/x-www-form-urlencoded", "title=a&title=b", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("duplicate form key expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/tasks/transition", "application/x-www-form-urlencoded", "expected_rev=notnum", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid expected_rev expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/sla/register-policy", "application/x-www-form-urlencoded", "pause_allowed=notbool", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid bool expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/sla/register-policy", "application/x-www-form-urlencoded", "target_seconds=notint", aliceCSRF); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid int expected 400, got %d", r.Code)
	}
	if r := postRaw("/command/sla/register-policy", "application/x-www-form-urlencoded",
		"_csrf="+url.QueryEscape(aliceCSRF)+"&policy_id=pol-h2&version=v1&policy_source=sla-owner&calendar_source=24x7&timezone=UTC&target_seconds=3600&at_risk_threshold_seconds=600&approaching_seconds=1800&pause_allowed=true&applicable=true", ""); r.Code != http.StatusCreated {
		t.Fatalf("form SLA register expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postRaw("/command/ownership/operational", "application/x-www-form-urlencoded",
		"_csrf="+url.QueryEscape(aliceCSRF)+"&kind=Incident&object_id=inc-h1&expected_rev="+strconv.FormatUint(incRev(), 10)+"&operational_owner=alice&contributors=bob,carol&provenance=soc&rationale=form-list", ""); r.Code != http.StatusOK {
		t.Fatalf("form list field expected 200, got %d %s", r.Code, r.Body.String())
	}
	// Empty tenant view exercises resolveCmdPageUIState empty path!
	if r := getReq("/command/incidents", "tok-eve", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("empty tenant incidents expected 200 empty, got %d", r.Code)
	}
	if r := getReq("/command/tasks", "tok-eve", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("empty tenant tasks expected 200 empty, got %d", r.Code)
	}
	// F08: Real server offline context disables forms across bulk, escalations, and task detail, and blocks POST with 409!
	getOffline := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(WithCommandOffline(context.Background(), true))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := getOffline("/command/bulk", "tok-alice"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="offline"`) || !strings.Contains(r.Body.String(), " disabled") {
		t.Fatalf("real offline bulk page expected disabled forms, got %d", r.Code)
	}
	if r := getOffline("/command/escalations", "tok-alice"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="offline"`) || !strings.Contains(r.Body.String(), " disabled") {
		t.Fatalf("real offline escalations page expected disabled forms, got %d", r.Code)
	}
	if r := getOffline("/command/tasks/tsk-h1", "tok-alice"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="offline"`) || !strings.Contains(r.Body.String(), " disabled") {
		t.Fatalf("real offline task detail expected disabled forms, got %d", r.Code)
	}
	reqOffPost := httptest.NewRequest(http.MethodPost, "https://cmdr.local/command/incidents/create", strings.NewReader(`{"title":"blocked"}`)).WithContext(WithCommandOffline(context.Background(), true))
	reqOffPost.Header.Set("Authorization", "Bearer tok-alice")
	reqOffPost.Header.Set("Content-Type", "application/json")
	reqOffPost.Header.Set("X-CSRF-Token", aliceCSRF)
	reqOffPost.Header.Set("Origin", "https://cmdr.local")
	reqOffPost.Header.Set("Sec-Fetch-Site", "same-origin")
	recOffPost := httptest.NewRecorder()
	h.ServeHTTP(recOffPost, reqOffPost)
	if recOffPost.Code != http.StatusConflict {
		t.Fatalf("offline command POST expected 409, got %d", recOffPost.Code)
	}
	// Method not allowed on GET collection route
	reqPostCol := httptest.NewRequest(http.MethodPost, "/command/incidents", nil)
	recPostCol := httptest.NewRecorder()
	h.ServeHTTP(recPostCol, reqPostCol)
	if recPostCol.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /command/incidents expected 405, got %d", recPostCol.Code)
	}
	// Default clock constructor check
	if _, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{
		Sessions: sessions, Store: store, Owner: owner, Auth: auth,
		QueueSvc: qSvc, AssignmentSvc: asgnSvc, OwnershipSvc: ownSvc, PrioritySvc: prioSvc,
		SLASvc: slaSvc, IncidentSvc: incSvc, TaskSvc: tskSvc, BulkSvc: bulkSvc, EscalationSvc: escSvc,
		CSRFSecret: csrfSecret,
	}); err != nil {
		t.Fatalf("default clock constructor failed: %v", err)
	}

	// L2 Round 1 Regression Tests (P1-1 Bulk ACL, P1-2 Escalation cross-product masking, P1-7 empty vs partial anti-oracle, P2-1 SLA DTO spoofing, P3-1/P3-2):
	// P2-1: Client-supplied deployment_mode or tenant_ref on /command/sla/register-policy MUST fail closed with 400!
	for _, spoof := range []map[string]any{
		{"policy_id": "pol-bad1", "version": "v1", "policy_source": "s", "calendar_source": "c", "timezone": "UTC", "deployment_mode": "mssp", "target_seconds": 3600},
		{"policy_id": "pol-bad2", "version": "v1", "policy_source": "s", "calendar_source": "c", "timezone": "UTC", "tenant_ref": "tenant-b", "target_seconds": 3600},
	} {
		if r := postJSON("/command/sla/register-policy", "tok-alice", aliceCSRF, "https://cmdr.local", "same-origin", spoof); r.Code != http.StatusBadRequest {
			t.Fatalf("P2-1: spoofed SLA policy field expected 400, got %d %s", r.Code, r.Body.String())
		}
	}

	// P1-1: PermCommandRead-only caller (without PermIncidentRead) MUST see ZERO traces of Incident targets on GET /command/bulk!
	auth.Grant("cmdreader", "tenant-a", "prod", PermCommandRead)
	sessions.byToken["tok-cmdreader"] = CommandCallerContext{
		ActorRef: "cmdreader", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead},
	}
	rBulkCmdOnly := getReq("/command/bulk", "tok-cmdreader", "application/json")
	if rBulkCmdOnly.Code != http.StatusOK || strings.Contains(rBulkCmdOnly.Body.String(), "inc-h1") {
		t.Fatalf("P1-1: PermCommandRead-only caller must not see Incident targets in GET /command/bulk, got %d %s", rBulkCmdOnly.Code, rBulkCmdOnly.Body.String())
	}

	// P1-2: Escalations MUST mask LinkedCaseID & GovernActionReqID when caller lacks Case/Govern permissions!
	escMaskRec, escErr := escSvc.CreateEscalation(context.Background(), alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: "tsk-h1", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "need govern",
	})
	if escErr != nil {
		t.Fatalf("create escalation for P1-2 test: %v", escErr)
	}
	unlockEsc, lErr := store.lockAndReload(context.Background())
	if lErr != nil {
		t.Fatalf("lockAndReload: %v", lErr)
	}
	escStored := store.escalations[cmdScopedKey{"tenant-a", "prod", escMaskRec.EscalationID}]
	escStored.LinkedCaseID = "case-secret-99"
	escStored.GovernActionReqID = "gov-secret-99"
	store.escalations[cmdScopedKey{"tenant-a", "prod", escMaskRec.EscalationID}] = escStored
	if pErr := store.persistLocked(); pErr != nil {
		unlockEsc()
		t.Fatalf("persistLocked escalation: %v", pErr)
	}
	unlockEsc()
	rEscMask := getReq("/command/escalations", "tok-cmdreader", "application/json")
	if rEscMask.Code != http.StatusOK || strings.Contains(rEscMask.Body.String(), "case-secret-99") || strings.Contains(rEscMask.Body.String(), "gov-secret-99") {
		t.Fatalf("P1-2: GET /command/escalations leaked LinkedCaseID/GovernActionReqID without permissions: %d %s", rEscMask.Code, rEscMask.Body.String())
	}
	// Authorized alice DOES see them when case-secret-99 is authorized!
	rEscAlice := getReq("/command/escalations", "tok-alice", "application/json")
	if rEscAlice.Code != http.StatusOK || !strings.Contains(rEscAlice.Body.String(), "case-secret-99") || !strings.Contains(rEscAlice.Body.String(), "gov-secret-99") {
		t.Fatalf("P1-2: authorized alice expected LinkedCaseID/GovernActionReqID, got %d %s", rEscAlice.Code, rEscAlice.Body.String())
	}
	// F01 P1-1: Revoking case-secret-99 per-Case scrubs LinkedCaseID even while alice retains PermInvestigateCaseRead!
	casePort.mu.Lock()
	delete(casePort.cases, "case-secret-99")
	casePort.mu.Unlock()
	rEscRevoked := getReq("/command/escalations", "tok-alice", "application/json")
	if rEscRevoked.Code != http.StatusOK || strings.Contains(rEscRevoked.Body.String(), "case-secret-99") || !strings.Contains(rEscRevoked.Body.String(), "gov-secret-99") {
		t.Fatalf("F01 P1-1: per-Case revocation must strip LinkedCaseID while preserving authorized GovernActionReqID, got %d %s", rEscRevoked.Code, rEscRevoked.Body.String())
	}

	// P1-7: Revoking all Incidents for a user must yield ui_state="empty" (NOT "partial" existence oracle)!
	auth.Grant("incviewer", "tenant-a", "prod", PermCommandRead, PermIncidentRead)
	owner.RevokeObject("tenant-a", "prod", string(Incident), "inc-h1")
	sessions.byToken["tok-incviewer"] = CommandCallerContext{
		ActorRef: "incviewer", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead, PermIncidentRead},
	}
	rOracle := getReq("/command/incidents", "tok-incviewer", "application/json")
	if rOracle.Code != http.StatusOK || !strings.Contains(rOracle.Body.String(), `"ui_state":"empty"`) {
		t.Fatalf("P1-7: revoked incidents must yield ui_state=empty (not partial oracle), got %d %s", rOracle.Code, rOracle.Body.String())
	}

	// P3-1 & P3-2: Rotated session invalidates prior CSRF, and duplicate Origin rejected 403!
	sessions.byToken["tok-alice-rot"] = alice
	if r := postJSON("/command/incidents/create", "tok-alice-rot", aliceCSRF, "https://cmdr.local", "same-origin", map[string]any{"title": "rot"}); r.Code != http.StatusForbidden {
		t.Fatalf("P3-1: rotated session must reject old CSRF token, got %d", r.Code)
	}
	reqDup := httptest.NewRequest(http.MethodPost, "/command/incidents/create", strings.NewReader(`{}`))
	reqDup.Host = "cmdr.local"
	reqDup.Header.Set("Authorization", "Bearer tok-alice")
	reqDup.Header.Set("Content-Type", "application/json")
	reqDup.Header.Add("Origin", "https://cmdr.local")
	reqDup.Header.Add("Origin", "https://evil.example")
	reqDup.Header.Set("X-CSRF-Token", aliceCSRF)
	recDup := httptest.NewRecorder()
	h.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusForbidden {
		t.Fatalf("P3-2: duplicate Origin must return 403, got %d", recDup.Code)
	}
}
