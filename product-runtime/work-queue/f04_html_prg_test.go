package workqueue

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestF04_CommandHTMLPRGWorkflowErrorsDoubleSubmitAndJSONCompat(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	store, err := NewFileCommandStore(filepath.Join(dir, "cmd-prg.json"))
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	auth := newStubCmdAuth()
	allPerms := []string{
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage,
		PermTaskManage, PermAlertRead, PermAlertManage, PermSignalRead, PermSignalManage,
		PermSharedEntityManage, PermSharedSavedViewRead, PermSharedSavedViewManage, PermSharedReportExport,
	}
	auth.Grant("alice", "tenant-a", "prod", allPerms...)
	auth.GrantOwnerService("alice", "tenant-a", "prod",
		OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner,
	)
	auth.Grant("viewer", "tenant-a", "prod", PermCommandRead, PermIncidentRead)

	pol := &stubCmdPolicy{}
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	owner, _ := NewCanonicalCommandOwner(store, auth, nil)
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
	incSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	incSvc.now = nowFn
	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	tskSvc.now = nowFn
	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	bulkSvc.now = nowFn
	escSvc, _ := NewEscalationService(store, pol, nil, nil)
	escSvc.WithAuthorizer(auth).WithIdentityResolver(idRes)
	escSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: allPerms, DeploymentMode: DeploymentInternal, CorrelationID: "corr-cmd-prg",
	}
	viewer := CommandCallerContext{
		ActorRef: "viewer", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead, PermIncidentRead}, DeploymentMode: DeploymentInternal, CorrelationID: "corr-cmd-view",
	}
	sessions := &stubCmdSessionResolver{byToken: map[string]CommandCallerContext{"tok-alice": alice, "tok-viewer": viewer}}
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-cmd-prg-test")
	h, err := NewCommandMutationsHTTPHandler(CommandMutationsHTTPConfig{
		Sessions: sessions, Store: store, Owner: owner, Auth: auth,
		QueueSvc: qSvc, AssignmentSvc: asgnSvc, OwnershipSvc: ownSvc, PrioritySvc: prioSvc,
		SLASvc: slaSvc, IncidentSvc: incSvc, TaskSvc: tskSvc, BulkSvc: bulkSvc, EscalationSvc: escSvc,
		CSRFSecret: csrfSecret, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("NewCommandMutationsHTTPHandler: %v", err)
	}

	csrfFor := func(tok string, c CommandCallerContext) string {
		r := httptest.NewRequest(http.MethodGet, "https://cmdr.local/command/incidents", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return ComputeCommandCSRFTokenForRequest(csrfSecret, c, r)
	}
	csrfAlice := csrfFor("tok-alice", alice)
	csrfViewer := csrfFor("tok-viewer", viewer)

	postForm := func(path, tok, accept string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	getPage := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Rendered incidents page embeds _ui_flow=prg & _return on form.
	rList := getPage("/command/incidents?return=/investigate/cases", "tok-alice")
	if rList.Code != http.StatusOK || !strings.Contains(rList.Body.String(), `name="_ui_flow" value="prg"`) ||
		!strings.Contains(rList.Body.String(), `name="_return" value="/investigate/cases"`) {
		t.Fatalf("expected _ui_flow=prg and _return on incident form: %d", rList.Code)
	}

	// 2. Incident create -> 303 See Other to /command/incidents/inc-prg-1?notice=incident-created&return=...
	rInc := postForm("/command/incidents/create", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_return": {"/investigate/cases"},
		"incident_id": {"inc-prg-1"}, "title": {"Browser Created Incident"}, "priority": {"p1"},
		"source_ref": {"siem"}, "source_version": {"v1"}, "rationale": {"triage"},
	})
	if rInc.Code != http.StatusSeeOther || !strings.HasPrefix(rInc.Header().Get("Location"), "/command/incidents/inc-prg-1?") ||
		!strings.Contains(rInc.Header().Get("Location"), "notice=incident-created") ||
		!strings.Contains(rInc.Header().Get("Location"), "return=%2Finvestigate%2Fcases") {
		t.Fatalf("incident create PRG failed: %d loc=%q body=%s", rInc.Code, rInc.Header().Get("Location"), rInc.Body.String())
	}
	if fInc := getPage(rInc.Header().Get("Location"), "tok-alice"); fInc.Code != http.StatusOK ||
		!strings.Contains(fInc.Body.String(), `data-ui-notice="incident-created"`) ||
		!strings.Contains(fInc.Body.String(), "Browser Created Incident") ||
		!strings.Contains(fInc.Body.String(), `data-context="return-link"`) {
		t.Fatalf("followed incident detail missing notice/title: %d", fInc.Code)
	}

	// 3. Publish authoritative freshness, acknowledge freshness via PRG -> 303, then incident transition -> 303, then double-submit stale rev -> 409 HTML conflict banner!
	freshPayload := `{"kind":"Incident","target_id":"inc-prg-1","expected_rev":1,"rationale":"publish freshness","source_freshness":{"Source":"siem","SourceVersion":"v1","ObservedAt":"` + now.Add(-time.Minute).Format(time.RFC3339) + `","Health":"available","AgingAfterSeconds":300,"StaleAfterSeconds":600,"PolicyVersion":"pol-1"}}`
	reqFresh := httptest.NewRequest(http.MethodPost, "https://cmdr.local/command/freshness/update", strings.NewReader(freshPayload))
	reqFresh.Header.Set("Authorization", "Bearer tok-alice")
	reqFresh.Header.Set("Content-Type", "application/json")
	reqFresh.Header.Set("Accept", "application/json")
	reqFresh.Header.Set("X-CSRF-Token", csrfAlice)
	reqFresh.Header.Set("Origin", "https://cmdr.local")
	reqFresh.Header.Set("Sec-Fetch-Site", "same-origin")
	recFresh := httptest.NewRecorder()
	h.ServeHTTP(recFresh, reqFresh)
	if recFresh.Code != http.StatusOK {
		t.Fatalf("incident freshness update failed: %d %s", recFresh.Code, recFresh.Body.String())
	}
	rAck := postForm("/command/freshness/acknowledge", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_return": {"/investigate/cases"},
		"kind": {"Incident"}, "id": {"inc-prg-1"}, "expected_rev": {"2"}, "rationale": {"freshness verified"},
	})
	if rAck.Code != http.StatusSeeOther || !strings.Contains(rAck.Header().Get("Location"), "notice=freshness-updated") {
		t.Fatalf("incident freshness ack PRG failed: %d loc=%q body=%s", rAck.Code, rAck.Header().Get("Location"), rAck.Body.String())
	}
	transVals := url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "_return": {"/investigate/cases"},
		"incident_id": {"inc-prg-1"}, "expected_rev": {"3"}, "target_state": {"triaged"}, "rationale": {"initial triage"},
	}
	rTrans := postForm("/command/incidents/transition", "tok-alice", "text/html", transVals)
	if rTrans.Code != http.StatusSeeOther || !strings.Contains(rTrans.Header().Get("Location"), "notice=incident-transitioned") {
		t.Fatalf("incident transition PRG failed: %d loc=%q body=%s", rTrans.Code, rTrans.Header().Get("Location"), rTrans.Body.String())
	}
	rDouble := postForm("/command/incidents/transition", "tok-alice", "text/html", transVals)
	if rDouble.Code != http.StatusConflict || !strings.Contains(rDouble.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(rDouble.Body.String(), `data-ui-state="error"`) || !strings.Contains(rDouble.Body.String(), `data-action="back-to-surface"`) {
		t.Fatalf("double-submit expected 409 HTML error, got %d ct=%s", rDouble.Code, rDouble.Header().Get("Content-Type"))
	}

	// 4. Incident assign + priority update PRG -> 303 to detail!
	rAssign := postForm("/command/assignment/assign", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "kind": {"Incident"}, "target_id": {"inc-prg-1"},
		"expected_rev": {"4"}, "new_owner": {"alice"}, "rationale": {"claim"},
	})
	if rAssign.Code != http.StatusSeeOther || !strings.Contains(rAssign.Header().Get("Location"), "/command/incidents/inc-prg-1") ||
		!strings.Contains(rAssign.Header().Get("Location"), "notice=assignment-updated") {
		t.Fatalf("assign PRG failed: %d loc=%q body=%s", rAssign.Code, rAssign.Header().Get("Location"), rAssign.Body.String())
	}
	rPrio := postForm("/command/priority/update", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "kind": {"Incident"}, "object_id": {"inc-prg-1"},
		"expected_rev": {"5"}, "priority": {"p2"}, "rationale": {"escalated impact"},
	})
	if rPrio.Code != http.StatusSeeOther || !strings.Contains(rPrio.Header().Get("Location"), "notice=priority-updated") {
		t.Fatalf("priority PRG failed: %d loc=%q body=%s", rPrio.Code, rPrio.Header().Get("Location"), rPrio.Body.String())
	}

	// 5. Task create -> 303, publish freshness -> transition -> 303, close -> 303!
	rTask := postForm("/command/tasks/create", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "task_id": {"tsk-prg-1"}, "title": {"Inspect hosts"},
		"expected_result": {"List compromised hosts"}, "source_kind": {"standalone"}, "rationale": {"work item"},
	})
	if rTask.Code != http.StatusSeeOther || !strings.Contains(rTask.Header().Get("Location"), "/command/tasks/tsk-prg-1") ||
		!strings.Contains(rTask.Header().Get("Location"), "notice=task-created") {
		t.Fatalf("task create PRG failed: %d loc=%q body=%s", rTask.Code, rTask.Header().Get("Location"), rTask.Body.String())
	}
	taskFreshPayload := `{"kind":"Task","target_id":"tsk-prg-1","expected_rev":1,"rationale":"publish task freshness","source_freshness":{"Source":"siem","SourceVersion":"v1","ObservedAt":"` + now.Add(-time.Minute).Format(time.RFC3339) + `","Health":"available","AgingAfterSeconds":300,"StaleAfterSeconds":600,"PolicyVersion":"pol-1"}}`
	reqTF := httptest.NewRequest(http.MethodPost, "https://cmdr.local/command/freshness/update", strings.NewReader(taskFreshPayload))
	reqTF.Header.Set("Authorization", "Bearer tok-alice")
	reqTF.Header.Set("Content-Type", "application/json")
	reqTF.Header.Set("Accept", "application/json")
	reqTF.Header.Set("X-CSRF-Token", csrfAlice)
	reqTF.Header.Set("Origin", "https://cmdr.local")
	reqTF.Header.Set("Sec-Fetch-Site", "same-origin")
	recTF := httptest.NewRecorder()
	h.ServeHTTP(recTF, reqTF)
	if recTF.Code != http.StatusOK {
		t.Fatalf("task freshness update failed: %d %s", recTF.Code, recTF.Body.String())
	}
	rTTrans := postForm("/command/tasks/transition", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "task_id": {"tsk-prg-1"},
		"expected_rev": {"2"}, "target_state": {"in-progress"}, "rationale": {"start"},
	})
	if rTTrans.Code != http.StatusSeeOther || !strings.Contains(rTTrans.Header().Get("Location"), "notice=task-transitioned") {
		t.Fatalf("task transition PRG failed: %d loc=%q body=%s", rTTrans.Code, rTTrans.Header().Get("Location"), rTTrans.Body.String())
	}
	rTClose := postForm("/command/tasks/close", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "task_id": {"tsk-prg-1"},
		"expected_rev": {"3"}, "terminal_state": {"done"}, "outcome": {"completed"}, "close_reason": {"verified"},
	})
	if rTClose.Code != http.StatusSeeOther || !strings.Contains(rTClose.Header().Get("Location"), "notice=task-closed") {
		t.Fatalf("task close PRG failed: %d loc=%q body=%s", rTClose.Code, rTClose.Header().Get("Location"), rTClose.Body.String())
	}

	// 6. Permission denied (403 HTML), bad input (400 HTML), bad CSRF (403 HTML), invalid notice (400).
	if rForb := postForm("/command/incidents/create", "tok-viewer", "text/html", url.Values{
		"_csrf": {csrfViewer}, "_ui_flow": {"prg"}, "title": {"Denied"}, "priority": {"low"},
		"source_ref": {"siem"}, "source_version": {"v1"}, "rationale": {"r"},
	}); rForb.Code != http.StatusForbidden || !strings.Contains(rForb.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("permission denied HTML failed: %d %s", rForb.Code, rForb.Header().Get("Content-Type"))
	}
	if rBad := postForm("/command/incidents/create", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"evil"}, "title": {"Bad"},
	}); rBad.Code != http.StatusBadRequest || !strings.Contains(rBad.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("bad _ui_flow expected 400 HTML, got %d", rBad.Code)
	}
	if rCSRF := postForm("/command/incidents/create", "tok-alice", "text/html", url.Values{
		"_csrf": {"bad"}, "_ui_flow": {"prg"}, "incident_id": {"inc-csrf-hidden-77"}, "title": {"Bad"},
	}); rCSRF.Code != http.StatusForbidden || !strings.Contains(rCSRF.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rCSRF.Body.String(), "inc-csrf-hidden-77") {
		t.Fatalf("bad CSRF expected 403 HTML without leaking object ID, got %d body=%s", rCSRF.Code, rCSRF.Body.String())
	}
	if rNotFound := postForm("/command/incidents/transition", "tok-alice", "text/html", url.Values{
		"_csrf": {csrfAlice}, "_ui_flow": {"prg"}, "incident_id": {"inc-denied-99"}, "expected_rev": {"1"},
		"target_state": {"triaged"}, "rationale": {"probe"},
	}); rNotFound.Code != http.StatusNotFound || !strings.Contains(rNotFound.Header().Get("Content-Type"), "text/html") ||
		strings.Contains(rNotFound.Body.String(), "inc-denied-99") {
		t.Fatalf("404 HTML error must scrub object ID from back-to-surface link: %d body=%s", rNotFound.Code, rNotFound.Body.String())
	}
	if rBadN := getPage("/command/incidents?notice=evil", "tok-alice"); rBadN.Code != http.StatusBadRequest {
		t.Fatalf("invalid notice expected 400, got %d", rBadN.Code)
	}

	// 7. JSON API contract remains 100% preserved with Accept: application/json!
	rJSON := postForm("/command/incidents/create", "tok-alice", "application/json", url.Values{
		"_csrf": {csrfAlice}, "incident_id": {"inc-json-1"}, "title": {"JSON API Incident"}, "priority": {"p2"},
		"source_ref": {"siem"}, "source_version": {"v1"}, "rationale": {"api"},
	})
	if rJSON.Code != http.StatusCreated || !strings.Contains(rJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("JSON API create expected 201 JSON, got %d ct=%s", rJSON.Code, rJSON.Header().Get("Content-Type"))
	}
	var parsed map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &parsed); err != nil || parsed["incident"] == nil {
		t.Fatalf("expected JSON incident payload, got %v %s", err, rJSON.Body.String())
	}
}
