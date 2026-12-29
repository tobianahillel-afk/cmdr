package inspectionhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

func TestSearchPageHTTP_AuthorizedDegradedStatesExpiryAndSecurity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC)

	jobStore, err := eventsearch.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	if err != nil {
		t.Fatalf("NewFileSearchJobStore: %v", err)
	}
	execStore, err := eventsearch.NewFileQueryExecutionStore(filepath.Join(dir, "execs.json"))
	if err != nil {
		t.Fatalf("NewFileQueryExecutionStore: %v", err)
	}
	evStore, err := eventsearch.NewFileTelemetryEventStore(filepath.Join(dir, "events.json"))
	if err != nil {
		t.Fatalf("NewFileTelemetryEventStore: %v", err)
	}
	if err := evStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", DataSourceRef: "ds-edr",
		EventRef: "ev-page-1", OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"host": "srv-1"}, NormalizedFields: map[string]string{"host": "srv-1"},
		RawPayload: []byte("raw"), RenderedPayload: []byte("rendered"), ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	job := eventsearch.SearchJob{
		ID: "job-page-1", RunID: "run-page-1", State: eventsearch.JobQueued, Version: 1,
		Provenance: eventsearch.JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Sources: []string{"edr"},
			QueryRef: "q-1", QueryVersion: "v1", QueryText: `host = "srv-1"`,
			CorrelationID: "corr-page-1", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	_ = jobStore.Create(ctx, job)
	job.State = eventsearch.JobRunning
	job.Version = 2
	job, _ = jobStore.CompareAndSwap(ctx, 1, job)
	job.State = eventsearch.JobCompleted
	job.Version = 3
	job.ResultRefs = []eventsearch.ResultReference{{Source: "edr", Ref: "ev-page-1"}}
	_, _ = jobStore.CompareAndSwap(ctx, 2, job)
	_ = execStore.SaveExecution(ctx, eventsearch.QueryExecutionRecord{
		JobID: "job-page-1", RunID: "run-page-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		QueryRef: "q-1", ActorRef: "alice", QueryText: `host = "srv-1"`,
		RequestedSources: []string{"edr"}, CompletedSources: []string{"edr"},
		ResultRefs:   []eventsearch.ResultReference{{Source: "edr", Ref: "ev-page-1"}},
		QueryVersion: "v1", CorrelationID: "corr-page-1",
		TimeStart: now.Add(-time.Hour), TimeEnd: now, ExecutedAt: now, ExpiresAt: now.Add(15 * time.Minute),
	})

	sessions := NewVerifiedSessionResolver().WithClock(func() time.Time { return now })
	if err := sessions.RegisterSession("tok-alice-1234", Session{
		Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession alice: %v", err)
	}
	if err := sessions.RegisterSession("tok-noperm-1234", Session{
		Principal: "noperm", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession noperm: %v", err)
	}
	if err := sessions.RegisterSession("tok-tenantb-1234", Session{
		Principal: "eve", Tenant: "tenant-b", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession eve: %v", err)
	}

	pol := NewCanonicalInspectionAccessPolicy()
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowSource("alice", "tenant-a", "prod", "edr")
	pol.AllowRenderedAccess("alice", "tenant-a", "prod")
	pol.Grant("eve", "tenant-b", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowSource("eve", "tenant-b", "prod", "edr")
	pol.AllowRenderedAccess("eve", "tenant-b", "prod")

	csrfSecret := []byte("0123456789abcdef0123456789abcdef")
	// Fail-closed constructor guards.
	if _, err := NewSearchPageHandler(SearchPageConfig{}); err == nil {
		t.Fatal("expected nil config rejected")
	}
	if _, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, JobStore: jobStore, ExecStore: execStore, Events: evStore, ReadPolicy: pol, Policy: pol, CSRFSecret: []byte("short"),
	}); err == nil {
		t.Fatal("expected short CSRF secret rejected")
	}

	curNow := now
	pageH, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, JobStore: jobStore, ExecStore: execStore, Events: evStore,
		ReadPolicy: pol, Policy: pol, CSRFSecret: csrfSecret, Now: func() time.Time { return curNow },
	})
	if err != nil {
		t.Fatalf("NewSearchPageHandler: %v", err)
	}
	unified := NewUnifiedInvestigateHandlerWithPages(nil, nil, nil, pageH)

	doReq := func(method, target, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)
		return rec
	}

	// 1. Authorized HTML render of /investigate/event-search with active job_id, Context Bar, CSRF meta, POST form, and results!
	rOK := doReq(http.MethodGet, "/investigate/event-search?q=host%3D%22srv-1%22&job_id=job-page-1&return=%2Finvestigate%2Fjobs", "tok-alice-1234", "text/html")
	if rOK.Code != http.StatusOK ||
		!strings.Contains(rOK.Body.String(), `aria-label="Context bar"`) ||
		!strings.Contains(rOK.Body.String(), "ev-page-1") ||
		!strings.Contains(rOK.Body.String(), `name="csrf-token"`) ||
		!strings.Contains(rOK.Body.String(), `<form method="POST" action="/investigate/event-search/submit"`) ||
		!strings.Contains(rOK.Body.String(), `<input type="hidden" name="_csrf"`) ||
		!strings.Contains(rOK.Body.String(), `href="/investigate/jobs"`) ||
		!strings.Contains(rOK.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("unexpected authorized HTML response: code=%d csp=%q body=%s", rOK.Code, rOK.Header().Get("Content-Security-Policy"), rOK.Body.String())
	}
	// F06: Unwired foreign ?return=/investigate/cases and POST-only ?return=/investigate/event-search/submit are scrubbed fail-closed!
	for _, scrubPath := range []string{"/investigate/cases", "/investigate/event-search/submit"} {
		rScrub := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1&return="+url.QueryEscape(scrubPath), "tok-alice-1234", "text/html")
		if rScrub.Code != http.StatusOK || strings.Contains(rScrub.Body.String(), `data-context="return-link"`) {
			t.Fatalf("F06 unauthorized/POST-only return %q must be scrubbed fail-closed", scrubPath)
		}
	}

	// Verify CSRF token helper round-trip & negative rejection (both legacy & request-bound).
	sessAlice := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	tok := ComputeInspectionCSRFToken(csrfSecret, sessAlice)
	if !VerifyInspectionCSRFToken(csrfSecret, sessAlice, tok) || VerifyInspectionCSRFToken(csrfSecret, sessAlice, "bad") {
		t.Fatal("CSRF verify check failed")
	}
	reqTok1 := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqTok1.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-1234"})
	reqTok2 := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqTok2.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-rotated"})
	reqCSRF := ComputeInspectionCSRFTokenForRequest(csrfSecret, sessAlice, reqTok1)
	if !VerifyInspectionCSRFTokenForRequest(csrfSecret, sessAlice, reqTok1, reqCSRF) || VerifyInspectionCSRFTokenForRequest(csrfSecret, sessAlice, reqTok2, reqCSRF) {
		t.Fatal("P3-1: rotated session cookie must invalidate prior CSRF token")
	}

	// 2. F08: Synthetic ?ui_state= must be rejected with 400 Bad Request; real server states (loading, offline, empty) derive strictly from server!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		rec := doReq(http.MethodGet, "/investigate/event-search?ui_state="+st, "tok-alice-1234", "text/html")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("F08 synthetic ui_state=%s expected 400, got %d", st, rec.Code)
		}
	}
	if recJobsBad := doReq(http.MethodGet, "/investigate/jobs?ui_state=empty", "tok-alice-1234", "text/html"); recJobsBad.Code != http.StatusBadRequest {
		t.Fatalf("F08 /investigate/jobs?ui_state=empty expected 400, got %d", recJobsBad.Code)
	}
	// Real server-derived "loading" state from a genuine running SearchJob!
	runningJob := eventsearch.SearchJob{
		ID: "job-running-1", RunID: "run-running-1", State: eventsearch.JobQueued, Version: 1,
		Provenance: eventsearch.JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Sources: []string{"edr"},
			QueryRef: "q-run", QueryVersion: "v1", QueryText: `host = "srv-1"`,
			CorrelationID: "corr-run", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := jobStore.Create(ctx, runningJob); err != nil {
		t.Fatalf("create runningJob: %v", err)
	}
	runningJob.State = eventsearch.JobRunning
	runningJob.Version = 2
	if _, err := jobStore.CompareAndSwap(ctx, 1, runningJob); err != nil {
		t.Fatalf("transition runningJob: %v", err)
	}
	rLoad := doReq(http.MethodGet, "/investigate/event-search?job_id=job-running-1", "tok-alice-1234", "text/html")
	if rLoad.Code != http.StatusOK || !strings.Contains(rLoad.Body.String(), `data-ui-state="loading"`) || !strings.Contains(rLoad.Body.String(), `aria-busy="true"`) {
		t.Fatalf("real running job expected loading+aria-busy, got %d %s", rLoad.Code, rLoad.Body.String())
	}
	// Real server-derived "offline" state via WithInspectionOffline disables submit!
	reqOff := httptest.NewRequest(http.MethodGet, "/investigate/event-search", nil).WithContext(WithInspectionOffline(ctx, true))
	reqOff.Header.Set("Authorization", "Bearer tok-alice-1234")
	reqOff.Header.Set("Accept", "text/html")
	recOff := httptest.NewRecorder()
	unified.ServeHTTP(recOff, reqOff)
	if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `data-ui-state="offline"`) || !strings.Contains(recOff.Body.String(), " disabled>") {
		t.Fatalf("real offline event-search expected offline+disabled, got %d", recOff.Code)
	}
	// F08: Inspection MountedRoutes must NOT register ui_state anywhere!
	for _, entry := range MountedRoutes() {
		for _, qp := range entry.AllowedQueryParams {
			if qp == "ui_state" {
				t.Fatalf("F08 violation: MountedRoutes(%s) still registers ui_state", entry.Path)
			}
		}
	}

	// 3. JSON response on /investigate/event-search and /investigate/jobs!
	rJSON := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-alice-1234", "application/json")
	if rJSON.Code != http.StatusOK {
		t.Fatalf("JSON search page expected 200, got %d", rJSON.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rJSON.Body.Bytes(), &payload); err != nil || payload["tenant_ref"] != "tenant-a" {
		t.Fatalf("unexpected JSON payload: %s err=%v", rJSON.Body.String(), err)
	}
	rJobs := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "text/html")
	if rJobs.Code != http.StatusOK || !strings.Contains(rJobs.Body.String(), "job-page-1") {
		t.Fatalf("GET /investigate/jobs failed: code=%d body=%s", rJobs.Code, rJobs.Body.String())
	}
	rJobsJSON := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "application/json")
	if rJobsJSON.Code != http.StatusOK {
		t.Fatalf("GET /investigate/jobs JSON failed: %d", rJobsJSON.Code)
	}
	rJobDetail := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-alice-1234", "text/html")
	if rJobDetail.Code != http.StatusOK || !strings.Contains(rJobDetail.Body.String(), "ev-page-1") {
		t.Fatalf("GET /investigate/jobs/job-page-1 failed: %d", rJobDetail.Code)
	}

	// 4. Adversarial negative security checks:
	// - Non-GET -> 405
	if r := doReq(http.MethodPost, "/investigate/event-search", "tok-alice-1234", "text/html"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /investigate/event-search expected 405, got %d", r.Code)
	}
	// - Client-supplied tenant/principal/permission/unknown query params -> 400
	for _, badQ := range []string{"?tenant=tenant-b", "?principal=admin", "?permission=all", "?ui_state=bogus", "?source=*"} {
		if r := doReq(http.MethodGet, "/investigate/event-search"+badQ, "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
			t.Fatalf("bad query %s expected 400, got %d", badQ, r.Code)
		}
	}
	// - Unauthenticated -> 401
	if r := doReq(http.MethodGet, "/investigate/event-search", "", "text/html"); r.Code != http.StatusUnauthorized {
		t.Fatalf("missing session expected 401, got %d", r.Code)
	}
	// - Unauthorized principal -> 403 permission-denied with ZERO protected job data
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-noperm-1234", "text/html"); r.Code != http.StatusForbidden ||
		!strings.Contains(r.Body.String(), `data-ui-state="permission-denied"`) || strings.Contains(r.Body.String(), "ev-page-1") {
		t.Fatalf("unauthorized expected 403 permission-denied zero leak, got %d %s", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-noperm-1234", "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("unauthorized /investigate/jobs JSON expected 403, got %d", r.Code)
	}
	// - Cross-tenant anti-oracle -> uniform 404
	if r := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-tenantb-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant job expected 404, got %d", r.Code)
	}
	// - Revoked source -> uniform 404 and excluded from /investigate/jobs!
	pol.RevokeSource("alice", "tenant-a", "prod", "edr")
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("revoked source job expected 404, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "text/html"); r.Code != http.StatusOK || strings.Contains(r.Body.String(), "job-page-1") {
		t.Fatalf("revoked source job leaked in /investigate/jobs: %d %s", r.Code, r.Body.String())
	}
	pol.AllowSource("alice", "tenant-a", "prod", "edr")

	// 5. Expired job -> explicit 410 Gone on /investigate/jobs/{id} & expired banner (zero results) on /investigate/event-search!
	curNow = now.Add(20 * time.Minute)
	if r := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-alice-1234", "text/html"); r.Code != http.StatusGone || !strings.Contains(r.Body.String(), `data-ui-state="expired"`) {
		t.Fatalf("expired job detail expected 410 expired, got %d %s", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-alice-1234", "application/json"); r.Code != http.StatusGone {
		t.Fatalf("expired job detail JSON expected 410, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-alice-1234", "text/html"); r.Code != http.StatusOK ||
		!strings.Contains(r.Body.String(), `data-ui-state="expired"`) || strings.Contains(r.Body.String(), "ev-page-1") {
		t.Fatalf("expired job on search page expected expired banner + zero leaked items, got %d %s", r.Code, r.Body.String())
	}

	// 6. Extra edge coverage: unknown route 404, non-empty body on GET 400, bad jobs query 400, bad job_id 400,
	//    empty sources/no-exec reader, unsafe return path scrubbed, missing job 404, partial/stale auto-detection!
	if r := doReq(http.MethodGet, "/investigate/unknown-page", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("unknown page expected 404, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs?tenant=tenant-b", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad /investigate/jobs query expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs/bad/nested", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("nested job id expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=bad*id", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("bad job_id expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?source=edr&return=%2F%2Fevil.example", "tok-alice-1234", "text/html"); r.Code != http.StatusOK || strings.Contains(r.Body.String(), "evil.example") {
		t.Fatalf("unsafe return link must be scrubbed: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?return=%2Finvestigate%2Fjobs", "tok-alice-1234", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `href="/investigate/jobs"`) {
		t.Fatalf("mounted return link expected preserved: %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search", "tok-noperm-1234", "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("noperm search JSON expected 403, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-noperm-1234", "text/html"); r.Code != http.StatusForbidden {
		t.Fatalf("noperm jobs HTML expected 403, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs/job-missing", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("missing job expected 404, got %d", r.Code)
	}
	// Reset clock and test partial job auto-detection + direct pageH unknown route + nil pageHandler fallback!
	curNow = now
	pol.RevokePermission("alice", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)
	if r := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("missing TelemetryRead expected 404, got %d", r.Code)
	}
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)
	reqBodyGet := httptest.NewRequest(http.MethodGet, "/investigate/event-search", strings.NewReader("body"))
	reqBodyGet.Header.Set("Authorization", "Bearer tok-alice-1234")
	recBG := httptest.NewRecorder()
	pageH.ServeHTTP(recBG, reqBodyGet)
	if recBG.Code != http.StatusBadRequest {
		t.Fatalf("GET with body expected 400, got %d", recBG.Code)
	}
	recNF := httptest.NewRecorder()
	pageH.ServeHTTP(recNF, httptest.NewRequest(http.MethodGet, "/other", nil))
	if recNF.Code != http.StatusNotFound {
		t.Fatalf("direct pageH /other expected 404, got %d", recNF.Code)
	}
	// Verify default Now clock path in NewSearchPageHandler.
	if _, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, JobStore: jobStore, ExecStore: execStore, Events: evStore,
		ReadPolicy: pol, Policy: pol, CSRFSecret: csrfSecret,
	}); err != nil {
		t.Fatalf("default Now NewSearchPageHandler: %v", err)
	}
	// Additional ServeHTTP branch coverage: duplicate params, >16 sources, invalid source, bad ui_state,
	// POST 405 on jobs, jobs JSON 403, exec-only user denied on jobs, search JSON with job_id, missing exec binding!
	if r := doReq(http.MethodGet, "/investigate/event-search?q=a&q=b", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("duplicate q expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?source=bad*src", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid source expected 400, got %d", r.Code)
	}
	manySrc := strings.Repeat("source=edr&", 17)
	if r := doReq(http.MethodGet, "/investigate/event-search?"+manySrc+"q=a", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf(">16 sources expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?ui_state=invalid", "tok-alice-1234", "text/html"); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid ui_state expected 400, got %d", r.Code)
	}
	if r := doReq(http.MethodPost, "/investigate/jobs", "tok-alice-1234", "application/json"); r.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /investigate/jobs expected 405, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-noperm-1234", "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("noperm jobs JSON expected 403, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-alice-1234", "application/json"); r.Code != http.StatusOK {
		t.Fatalf("search page JSON with job_id expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "application/json"); r.Code != http.StatusOK {
		t.Fatalf("jobs list JSON expected 200, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs/job-page-1", "tok-alice-1234", "application/json"); r.Code != http.StatusOK {
		t.Fatalf("job detail JSON expected 200, got %d", r.Code)
	}
	pol.RevokePermission("alice", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "text/html"); r.Code != http.StatusForbidden {
		t.Fatalf("exec-only user on /investigate/jobs HTML expected 403, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-alice-1234", "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("exec-only user on /investigate/jobs JSON expected 403, got %d", r.Code)
	}
	if r := doReq(http.MethodGet, "/investigate/event-search?job_id=job-page-1", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("exec-only user reading job_id expected 404, got %d", r.Code)
	}
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	// Job without execution record -> 404 anti-oracle!
	noExecJob := eventsearch.SearchJob{
		ID: "job-no-exec", RunID: "run-no-exec", State: eventsearch.JobCompleted, Version: 1,
		Provenance: eventsearch.JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "prod", Sources: []string{"edr"},
			QueryRef: "q-2", QueryVersion: "v1", QueryText: `host = "srv-1"`,
			CorrelationID: "corr-ne", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	_ = jobStore.Create(ctx, noExecJob)
	if r := doReq(http.MethodGet, "/investigate/jobs/job-no-exec", "tok-alice-1234", "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("job missing exec record expected 404, got %d", r.Code)
	}
	// Empty tenant /investigate/jobs -> 200 empty!
	if r := doReq(http.MethodGet, "/investigate/jobs", "tok-tenantb-1234", "text/html"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("empty tenant jobs expected 200 empty, got %d", r.Code)
	}
	sh := pageH.(*searchPageHandler)
	if sh.authorizeReturnPath(ctx, sessAlice, "/unknown/route") != "" || sh.authorizeReturnPath(ctx, sessAlice, "/investigate/event-search/submit") != "" {
		t.Fatal("unknown or POST-only return path must return empty string")
	}

	// 7. L2 Round 1 Regression Tests (P1-6 ReadPolicy + RenderedAccess intersection, P2-2 GET form + live cookie CSRF, P3-1/P3-2):
	sepReadPol := eventsearch.NewCanonicalTelemetryReadPolicy()
	sepReadPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	sepReadPol.GrantSource("alice", "tenant-a", "prod", "edr")
	curNow = now
	sepPageH, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, JobStore: jobStore, ExecStore: execStore, Events: evStore,
		ReadPolicy: sepReadPol, Policy: pol, CSRFSecret: csrfSecret, Now: func() time.Time { return curNow },
	})
	if err != nil {
		t.Fatalf("sep NewSearchPageHandler: %v", err)
	}
	postCalled := 0
	stubSearchPost := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		postCalled++
		w.WriteHeader(http.StatusOK)
	})
	sepUnified := NewUnifiedInvestigateHandlerWithPages(nil, stubSearchPost, nil, sepPageH)

	// P1-6a: RevokeRenderedAccess on Policy scrubs RenderedSummary even when sepReadPol allows rendered!
	pol.RevokeRenderedAccess("alice", "tenant-a", "prod")
	reqNoRender := httptest.NewRequest(http.MethodGet, "/investigate/event-search?job_id=job-page-1", nil)
	reqNoRender.Header.Set("Authorization", "Bearer tok-alice-1234")
	reqNoRender.Header.Set("Accept", "application/json")
	recNoRender := httptest.NewRecorder()
	sepUnified.ServeHTTP(recNoRender, reqNoRender)
	if recNoRender.Code != http.StatusOK || strings.Contains(recNoRender.Body.String(), `"rendered"`) {
		t.Fatalf("P1-6: Policy.RevokeRenderedAccess must scrub RenderedSummary, got %d %s", recNoRender.Code, recNoRender.Body.String())
	}
	pol.AllowRenderedAccess("alice", "tenant-a", "prod")

	// P1-6b: Revoke source on sepReadPol (while Policy still allows) -> hidden from /investigate/jobs & uniform 404 (NEVER 410!) even when expired!
	sepReadPol.RevokeSource("alice", "tenant-a", "prod", "edr")
	reqJobsRev := httptest.NewRequest(http.MethodGet, "/investigate/jobs", nil)
	reqJobsRev.Header.Set("Authorization", "Bearer tok-alice-1234")
	reqJobsRev.Header.Set("Accept", "application/json")
	recJobsRev := httptest.NewRecorder()
	sepUnified.ServeHTTP(recJobsRev, reqJobsRev)
	if recJobsRev.Code != http.StatusOK || strings.Contains(recJobsRev.Body.String(), "job-page-1") {
		t.Fatalf("P1-6: ReadPolicy revoked source must exclude job from /investigate/jobs, got %d %s", recJobsRev.Code, recJobsRev.Body.String())
	}
	curNow = now.Add(20 * time.Minute) // Expired! Must STILL be 404, NOT 410!
	reqExpRev := httptest.NewRequest(http.MethodGet, "/investigate/jobs/job-page-1", nil)
	reqExpRev.Header.Set("Authorization", "Bearer tok-alice-1234")
	recExpRev := httptest.NewRecorder()
	sepUnified.ServeHTTP(recExpRev, reqExpRev)
	if recExpRev.Code != http.StatusNotFound {
		t.Fatalf("P1-6: expired job with ReadPolicy-revoked source must return uniform 404 (not 410), got %d", recExpRev.Code)
	}
	curNow = now
	sepReadPol.GrantSource("alice", "tenant-a", "prod", "edr")

	// P2-2 + P3-1 + P3-2: Cookie-authenticated POST enforces live CSRF + Same-Origin + duplicate Origin rejection!
	reqCookieGet := httptest.NewRequest(http.MethodGet, "/investigate/event-search?q=host%3D%22srv-1%22&from=2026-12-25T18:00:00Z&to=2026-12-25T19:00:00Z", nil)
	reqCookieGet.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-1234"})
	reqCookieGet.Header.Set("Accept", "application/json")
	recCookieGet := httptest.NewRecorder()
	sepUnified.ServeHTTP(recCookieGet, reqCookieGet)
	if recCookieGet.Code != http.StatusOK {
		t.Fatalf("P2-2: GET form filter submission expected 200, got %d", recCookieGet.Code)
	}
	var getOut map[string]any
	_ = json.Unmarshal(recCookieGet.Body.Bytes(), &getOut)
	cookieCSRF, _ := getOut["csrf_token"].(string)

	// Cookie POST without CSRF -> 403
	reqCookieNoCSRF := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqCookieNoCSRF.Host = "cmdr.local"
	reqCookieNoCSRF.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-1234"})
	reqCookieNoCSRF.Header.Set("Origin", "https://cmdr.local")
	reqCookieNoCSRF.Header.Set("Sec-Fetch-Site", "same-origin")
	recNoCSRF := httptest.NewRecorder()
	sepUnified.ServeHTTP(recNoCSRF, reqCookieNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden || postCalled != 0 {
		t.Fatalf("P2-2: cookie POST without CSRF must return 403, got %d calls=%d", recNoCSRF.Code, postCalled)
	}
	// Duplicate Origin header -> 403 (P3-2)
	reqDupOrig := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqDupOrig.Host = "cmdr.local"
	reqDupOrig.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-1234"})
	reqDupOrig.Header.Add("Origin", "https://cmdr.local")
	reqDupOrig.Header.Add("Origin", "https://evil.example")
	reqDupOrig.Header.Set("X-CSRF-Token", cookieCSRF)
	recDupOrig := httptest.NewRecorder()
	sepUnified.ServeHTTP(recDupOrig, reqDupOrig)
	if recDupOrig.Code != http.StatusForbidden {
		t.Fatalf("P3-2: duplicate Origin header must return 403, got %d", recDupOrig.Code)
	}
	// Origin with path/query -> 403 (P3-2)
	reqPathOrig := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqPathOrig.Host = "cmdr.local"
	reqPathOrig.Header.Set("Origin", "https://cmdr.local/extra")
	recPathOrig := httptest.NewRecorder()
	sepUnified.ServeHTTP(recPathOrig, reqPathOrig)
	if recPathOrig.Code != http.StatusForbidden {
		t.Fatalf("P3-2: Origin with path must return 403, got %d", recPathOrig.Code)
	}
	// Valid cookie POST with valid CSRF + single same-origin passes through!
	reqCookieOK := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqCookieOK.Host = "cmdr.local"
	reqCookieOK.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-alice-1234"})
	reqCookieOK.Header.Set("Origin", "https://cmdr.local")
	reqCookieOK.Header.Set("Sec-Fetch-Site", "same-origin")
	reqCookieOK.Header.Set("X-CSRF-Token", cookieCSRF)
	recCookieOK := httptest.NewRecorder()
	sepUnified.ServeHTTP(recCookieOK, reqCookieOK)
	if recCookieOK.Code != http.StatusOK || postCalled != 1 {
		t.Fatalf("P2-2: valid cookie POST with CSRF expected 200, got %d calls=%d", recCookieOK.Code, postCalled)
	}
	// Invalid cookie POST -> 401; cross-site / duplicate Sec-Fetch-Site -> 403; nil helpers fail closed; ReadPolicy rendered-false scrubs summary!
	reqBadCookie := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqBadCookie.Host = "cmdr.local"
	reqBadCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-nonexistent"})
	recBadCookie := httptest.NewRecorder()
	sepUnified.ServeHTTP(recBadCookie, reqBadCookie)
	if recBadCookie.Code != http.StatusUnauthorized {
		t.Fatalf("invalid cookie POST expected 401, got %d", recBadCookie.Code)
	}
	reqCrossSFS := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqCrossSFS.Header.Set("Sec-Fetch-Site", "cross-site")
	recCrossSFS := httptest.NewRecorder()
	sepUnified.ServeHTTP(recCrossSFS, reqCrossSFS)
	if recCrossSFS.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", recCrossSFS.Code)
	}
	reqDupSFS := httptest.NewRequest(http.MethodPost, "/investigate/event-search/execute", nil)
	reqDupSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	reqDupSFS.Header.Add("Sec-Fetch-Site", "cross-site")
	if checkInspectionSameOrigin(reqDupSFS) || checkInspectionSameOrigin(nil) || hasSessionCookie(nil) || requestCredentialDigest(nil) != "" {
		t.Fatal("nil/duplicate same-origin/cookie helpers must fail closed")
	}
	sepReadPol.GrantScope("alice", "tenant-a", "prod", true, true, false, false, false)
	reqReadNoRender := httptest.NewRequest(http.MethodGet, "/investigate/event-search?job_id=job-page-1", nil)
	reqReadNoRender.Header.Set("Authorization", "Bearer tok-alice-1234")
	reqReadNoRender.Header.Set("Accept", "application/json")
	recReadNoRender := httptest.NewRecorder()
	sepUnified.ServeHTTP(recReadNoRender, reqReadNoRender)
	if recReadNoRender.Code != http.StatusOK || strings.Contains(recReadNoRender.Body.String(), `"rendered"`) {
		t.Fatalf("ReadPolicy rendered=false must scrub rendered summary, got %d %s", recReadNoRender.Code, recReadNoRender.Body.String())
	}
	if ph, ok := sepPageH.(*searchPageHandler); ok {
		if ph.allJobSourcesAllowed(ctx, sessAlice, eventsearch.SearchJob{}, true) || ph.allJobRenderedAllowed(ctx, sessAlice, eventsearch.SearchJob{}) {
			t.Fatal("empty job sources must fail closed")
		}
		if len(uniqueJobSources(eventsearch.SearchJob{
			Provenance: eventsearch.JobProvenance{Sources: []string{"edr"}},
			ResultRefs: []eventsearch.ResultReference{{Source: "edr"}, {Source: "siem"}},
		})) != 2 {
			t.Fatal("uniqueJobSources expected 2 distinct sources")
		}
	}
	reqNilURL := &http.Request{Method: http.MethodGet}
	recNilURL := httptest.NewRecorder()
	sepPageH.ServeHTTP(recNilURL, reqNilURL)
	if recNilURL.Code != http.StatusBadRequest {
		t.Fatalf("nil URL expected 400, got %d", recNilURL.Code)
	}
	// R2-P2-2: Policy.SetRedactedFields suppresses RenderedSummary even when sepReadPol allows rendered access!
	sepReadPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	pol.SetRedactedFields("alice", "tenant-a", "prod", "edr", "host")
	reqPolRedact := httptest.NewRequest(http.MethodGet, "/investigate/event-search?job_id=job-page-1", nil)
	reqPolRedact.Header.Set("Authorization", "Bearer tok-alice-1234")
	reqPolRedact.Header.Set("Accept", "application/json")
	recPolRedact := httptest.NewRecorder()
	sepUnified.ServeHTTP(recPolRedact, reqPolRedact)
	if recPolRedact.Code != http.StatusOK || strings.Contains(recPolRedact.Body.String(), `"rendered"`) {
		t.Fatalf("R2-P2-2: Policy.SetRedactedFields must suppress RenderedSummary, got %d %s", recPolRedact.Code, recPolRedact.Body.String())
	}
	pol.SetRedactedFields("alice", "tenant-a", "prod", "edr")
	reqBadQuery := httptest.NewRequest(http.MethodGet, "/investigate/event-search?q=%zz", nil)
	recBadQuery := httptest.NewRecorder()
	sepPageH.ServeHTTP(recBadQuery, reqBadQuery)
	if recBadQuery.Code != http.StatusBadRequest {
		t.Fatalf("malformed query expected 400, got %d", recBadQuery.Code)
	}
}

func TestSearchPageHTTP_FormSubmitExecutesSearchAndSecurity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	jobStore, err := eventsearch.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	if err != nil {
		t.Fatalf("NewFileSearchJobStore: %v", err)
	}
	execStore, err := eventsearch.NewFileQueryExecutionStore(filepath.Join(dir, "execs.json"))
	if err != nil {
		t.Fatalf("NewFileQueryExecutionStore: %v", err)
	}
	evStore, err := eventsearch.NewFileTelemetryEventStore(filepath.Join(dir, "events.json"))
	if err != nil {
		t.Fatalf("NewFileTelemetryEventStore: %v", err)
	}
	if err := evStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", DataSourceRef: "ds-edr",
		EventRef: "ev-submit-1", OccurredAt: now.Add(-15 * time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"host": "srv-submit"}, NormalizedFields: map[string]string{"host": "srv-submit"},
		RawPayload: []byte("raw"), RenderedPayload: []byte("rendered-submit-hit"), ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	_ = evStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: eventsearch.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})

	pol := NewCanonicalInspectionAccessPolicy()
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionQueryRead, eventsearch.PermissionSearchManage, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowSource("alice", "tenant-a", "prod", "edr")
	pol.AllowRenderedAccess("alice", "tenant-a", "prod")
	pol.Grant("readonly", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	pol.Grant("nosrc", "tenant-a", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionQueryRead, eventsearch.PermissionSearchManage, eventsearch.PermissionSearchJobRead)

	backend, err := eventsearch.NewDeterministicQueryBackend(evStore, execStore)
	if err != nil {
		t.Fatalf("NewDeterministicQueryBackend: %v", err)
	}
	backend.WithClock(nowFn).WithResultTTL(15 * time.Minute).WithReadPolicy(pol)
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, pol)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jobStore, eventsearch.WithExecutionStore(execStore))
	if err != nil {
		t.Fatalf("NewSearchJobCoordinator: %v", err)
	}

	sessions := NewVerifiedSessionResolver().WithClock(nowFn)
	_ = sessions.RegisterSession("tok-alice-sub", Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-readonly-sub", Session{Principal: "readonly", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-nosrc-sub", Session{Principal: "nosrc", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(time.Hour))

	csrfSecret := []byte("0123456789abcdef0123456789abcdef")
	pageH, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: evStore, ReadPolicy: pol, Policy: pol, CSRFSecret: csrfSecret, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("NewSearchPageHandler: %v", err)
	}
	unified := NewUnifiedInvestigateHandlerWithPages(nil, nil, nil, pageH)

	// Step 1: Fetch /investigate/event-search JSON to obtain live request-bound CSRF token.
	getCSRF := func(tok string) string {
		req := httptest.NewRequest(http.MethodGet, "/investigate/event-search", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		s, _ := out["csrf_token"].(string)
		return s
	}
	aliceCSRF := getCSRF("tok-alice-sub")

	postForm := func(tok, accept, origin, sfs string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(vals.Encode()))
		req.Host = "cmdr.local"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)
		return rec
	}

	// Step 2: Authorized HTML form submit creates & executes a real Search Job and redirects (303) to /investigate/event-search?job_id=...
	rSubmit := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf":  {aliceCSRF},
		"q":      {`host = "srv-submit"`},
		"from":   {now.Add(-time.Hour).Format(time.RFC3339)},
		"to":     {now.Format(time.RFC3339)},
		"source": {"edr"},
		"return": {"/investigate/jobs"},
	})
	if rSubmit.Code != http.StatusSeeOther {
		t.Fatalf("Codex P2: expected 303 See Other from Search form submit, got %d body=%s", rSubmit.Code, rSubmit.Body.String())
	}
	loc := rSubmit.Header().Get("Location")
	if !strings.HasPrefix(loc, "/investigate/event-search?") || !strings.Contains(loc, "job_id=") || !strings.Contains(loc, "return=%2Finvestigate%2Fjobs") {
		t.Fatalf("Codex P2: unexpected redirect Location %q", loc)
	}
	// Follow the 303 Location -> renders real results from the newly executed Search Job!
	reqFollow := httptest.NewRequest(http.MethodGet, loc, nil)
	reqFollow.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqFollow.Header.Set("Accept", "text/html")
	recFollow := httptest.NewRecorder()
	unified.ServeHTTP(recFollow, reqFollow)
	if recFollow.Code != http.StatusOK || !strings.Contains(recFollow.Body.String(), "ev-submit-1") {
		t.Fatalf("Codex P2: following Search submit redirect expected rendered hit ev-submit-1, got %d %s", recFollow.Code, recFollow.Body.String())
	}

	// Step 3: Default blank from/to & blank source form submit works cleanly with JSON Accept!
	rJSONSub := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{
		"_csrf":  {aliceCSRF},
		"q":      {`host = "srv-submit"`},
		"source": {""},
	})
	if rJSONSub.Code != http.StatusOK || !strings.Contains(rJSONSub.Body.String(), `"job_id"`) {
		t.Fatalf("JSON form submit with default window/sources expected 200, got %d %s", rJSONSub.Code, rJSONSub.Body.String())
	}

	// Step 4: JSON body submit works cleanly with X-CSRF-Token header!
	reqJSONBody := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(`{"q":"host = \"srv-submit\""}`))
	reqJSONBody.Host = "cmdr.local"
	reqJSONBody.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqJSONBody.Header.Set("Accept", "application/json")
	reqJSONBody.Header.Set("Content-Type", "application/json")
	reqJSONBody.Header.Set("Origin", "https://cmdr.local")
	reqJSONBody.Header.Set("Sec-Fetch-Site", "same-origin")
	reqJSONBody.Header.Set("X-CSRF-Token", aliceCSRF)
	recJSONBody := httptest.NewRecorder()
	unified.ServeHTTP(recJSONBody, reqJSONBody)
	if recJSONBody.Code != http.StatusOK || !strings.Contains(recJSONBody.Body.String(), `"redirect_url"`) {
		t.Fatalf("JSON body submit expected 200, got %d %s", recJSONBody.Code, recJSONBody.Body.String())
	}

	// Step 5: Adversarial negative checks on POST /investigate/event-search/submit!
	// GET -> 405
	reqGetSub := httptest.NewRequest(http.MethodGet, "/investigate/event-search/submit", nil)
	reqGetSub.Header.Set("Authorization", "Bearer tok-alice-sub")
	recGetSub := httptest.NewRecorder()
	unified.ServeHTTP(recGetSub, reqGetSub)
	if recGetSub.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /investigate/event-search/submit expected 405, got %d", recGetSub.Code)
	}
	// Cross-origin -> 403
	if r := postForm("tok-alice-sub", "text/html", "https://evil.example", "cross-site", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusForbidden {
		t.Fatalf("cross-origin submit expected 403, got %d", r.Code)
	}
	// Missing/bad CSRF -> 403
	if r := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"q": {`host = "x"`}}); r.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF submit expected 403, got %d", r.Code)
	}
	// Unauthenticated -> 401
	if r := postForm("", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated submit expected 401, got %d", r.Code)
	}
	// Missing PermissionSearchExecute -> 403 (both HTML & JSON)
	roCSRF := getCSRF("tok-readonly-sub")
	if r := postForm("tok-readonly-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {roCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `permission-denied`) {
		t.Fatalf("readonly HTML submit expected 403 permission-denied, got %d", r.Code)
	}
	if r := postForm("tok-readonly-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {roCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusForbidden {
		t.Fatalf("readonly JSON submit expected 403, got %d", r.Code)
	}
	// No authorized sources -> 403
	noSrcCSRF := getCSRF("tok-nosrc-sub")
	if r := postForm("tok-nosrc-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {noSrcCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusForbidden {
		t.Fatalf("no authorized sources submit expected 403, got %d", r.Code)
	}
	// Unknown / client-supplied scope param -> 400
	if r := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "tenant": {"tenant-b"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("client-supplied tenant param expected 400, got %d", r.Code)
	}
	// Invalid query / partial time range / bad RFC3339 -> 400
	if r := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {""}}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), `data-ui-state="error"`) {
		t.Fatalf("empty query submit expected 400 error banner, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {""}}); r.Code != http.StatusBadRequest {
		t.Fatalf("empty query JSON submit expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "from": {now.Format(time.RFC3339)}}); r.Code != http.StatusBadRequest {
		t.Fatalf("missing to param expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "from": {now.Format(time.RFC3339)}, "to": {now.Add(-time.Hour).Format(time.RFC3339)}}); r.Code != http.StatusBadRequest {
		t.Fatalf("inverted time range expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "source": {"bad*src"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid source submit expected 400, got %d", r.Code)
	}
	// Unsupported media type -> 415
	reqBadCT := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader("plain"))
	reqBadCT.Host = "cmdr.local"
	reqBadCT.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqBadCT.Header.Set("Content-Type", "text/plain")
	recBadCT := httptest.NewRecorder()
	unified.ServeHTTP(recBadCT, reqBadCT)
	if recBadCT.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain submit expected 415, got %d", recBadCT.Code)
	}
	// Nil coordinator -> 503 fail-closed
	noCoordH, _ := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, JobStore: jobStore, ExecStore: execStore, Events: evStore,
		ReadPolicy: pol, Policy: pol, CSRFSecret: csrfSecret, Now: nowFn,
	})
	reqNoCoord := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}}.Encode()))
	reqNoCoord.Host = "cmdr.local"
	reqNoCoord.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqNoCoord.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recNoCoord := httptest.NewRecorder()
	noCoordH.ServeHTTP(recNoCoord, reqNoCoord)
	if recNoCoord.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil Coordinator submit expected 503, got %d", recNoCoord.Code)
	}
	// Unauthorized source -> 403 (both HTML & JSON)
	if r := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "source": {"siem"}}); r.Code != http.StatusForbidden {
		t.Fatalf("unauthorized source HTML submit expected 403, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}, "source": {"siem"}}); r.Code != http.StatusForbidden {
		t.Fatalf("unauthorized source JSON submit expected 403, got %d", r.Code)
	}
	if r := postForm("tok-nosrc-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {noSrcCSRF}, "q": {`host = "x"`}}); r.Code != http.StatusForbidden {
		t.Fatalf("no authorized sources JSON submit expected 403, got %d", r.Code)
	}
	// Extra negative branch coverage on serveSearchFormSubmit:
	// query string on POST, mismatched _csrf vs X-CSRF-Token, duplicate form key, >16 sources, bad query_version/correlation_id, bad/trailing/unknown JSON!
	reqQS := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit?extra=1", strings.NewReader(""))
	reqQS.Header.Set("Authorization", "Bearer tok-alice-sub")
	recQS := httptest.NewRecorder()
	unified.ServeHTTP(recQS, reqQS)
	if recQS.Code != http.StatusBadRequest {
		t.Fatalf("POST submit with query string expected 400, got %d", recQS.Code)
	}
	reqMismatchCSRF := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(url.Values{"_csrf": {aliceCSRF}, "q": {`host = "x"`}}.Encode()))
	reqMismatchCSRF.Host = "cmdr.local"
	reqMismatchCSRF.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqMismatchCSRF.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqMismatchCSRF.Header.Set("X-CSRF-Token", "0000000000000000000000000000000000000000000000000000000000000000")
	recMismatch := httptest.NewRecorder()
	unified.ServeHTTP(recMismatch, reqMismatchCSRF)
	if recMismatch.Code != http.StatusForbidden {
		t.Fatalf("mismatched _csrf vs X-CSRF-Token expected 403, got %d", recMismatch.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "a"`, `host = "b"`}}); r.Code != http.StatusBadRequest {
		t.Fatalf("duplicate q form param expected 400, got %d", r.Code)
	}
	manySources := make([]string, 17)
	for i := range manySources {
		manySources[i] = "edr"
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "a"`}, "source": manySources}); r.Code != http.StatusBadRequest {
		t.Fatalf(">16 source values expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "a"`}, "source": {"bad\x00src"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("control char source expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "a"`}, "query_version": {"bad*ver"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid query_version expected 400, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "a"`}, "correlation_id": {"bad*corr"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid correlation_id expected 400, got %d", r.Code)
	}
	for _, badJSON := range []string{`{"unknown":1}`, `{"q":"a"} {"q":"b"}`, `{invalid`} {
		reqBJ := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(badJSON))
		reqBJ.Host = "cmdr.local"
		reqBJ.Header.Set("Authorization", "Bearer tok-alice-sub")
		reqBJ.Header.Set("Content-Type", "application/json")
		reqBJ.Header.Set("X-CSRF-Token", aliceCSRF)
		recBJ := httptest.NewRecorder()
		unified.ServeHTTP(recBJ, reqBJ)
		if recBJ.Code != http.StatusBadRequest {
			t.Fatalf("bad JSON %q expected 400, got %d", badJSON, recBJ.Code)
		}
	}
	reqBadForm := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader("q=%zz"))
	reqBadForm.Host = "cmdr.local"
	reqBadForm.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqBadForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recBF := httptest.NewRecorder()
	unified.ServeHTTP(recBF, reqBadForm)
	if recBF.Code != http.StatusBadRequest {
		t.Fatalf("malformed form body expected 400, got %d", recBF.Code)
	}
	// Missing PermissionSearchManage fails Coordinator.Create -> HTML error / JSON status.
	pol.RevokePermission("alice", "tenant-a", "prod", eventsearch.PermissionSearchManage)
	if r := postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}}); r.Code != http.StatusNotFound {
		t.Fatalf("coordinator reject HTML expected 404, got %d", r.Code)
	}
	if r := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}}); r.Code != http.StatusNotFound {
		t.Fatalf("coordinator reject JSON expected 404, got %d", r.Code)
	}
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionSearchManage)

	// L2 P3-2: JSON submit with >16 sources rejected with 400 (parity with form-urlencoded)!
	manyJSONSources, _ := json.Marshal(map[string]any{"q": `host = "srv-submit"`, "sources": manySources})
	reqManyJSON := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(string(manyJSONSources)))
	reqManyJSON.Host = "cmdr.local"
	reqManyJSON.Header.Set("Authorization", "Bearer tok-alice-sub")
	reqManyJSON.Header.Set("Content-Type", "application/json")
	reqManyJSON.Header.Set("X-CSRF-Token", aliceCSRF)
	recManyJSON := httptest.NewRecorder()
	unified.ServeHTTP(recManyJSON, reqManyJSON)
	if recManyJSON.Code != http.StatusBadRequest {
		t.Fatalf("L2 P3-2: >16 JSON sources expected 400, got %d", recManyJSON.Code)
	}

	// L2 P1-1 (a): Separate ReadPolicy revoking "edr" MUST block POST /investigate/event-search/submit with 403 (HTML & JSON) without executing a job!
	sepReadPol := eventsearch.NewCanonicalTelemetryReadPolicy()
	sepReadPol.GrantScope("alice", "tenant-a", "prod", true, true, true, true, true)
	// Intentionally do NOT grant "edr" on sepReadPol while pol still allows "edr"!
	sepPageH, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: evStore, ReadPolicy: sepReadPol, Policy: pol, CSRFSecret: csrfSecret, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("sepPageH: %v", err)
	}
	beforeJobs, _ := jobStore.ListByTenant(ctx, "tenant-a")
	for _, acc := range []string{"text/html", "application/json"} {
		reqRevRP := httptest.NewRequest(http.MethodPost, "/investigate/event-search/submit", strings.NewReader(url.Values{
			"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "source": {"edr"},
		}.Encode()))
		reqRevRP.Host = "cmdr.local"
		reqRevRP.Header.Set("Authorization", "Bearer tok-alice-sub")
		reqRevRP.Header.Set("Accept", acc)
		reqRevRP.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recRevRP := httptest.NewRecorder()
		sepPageH.ServeHTTP(recRevRP, reqRevRP)
		if recRevRP.Code != http.StatusForbidden {
			t.Fatalf("L2 P1-1 (a): separate ReadPolicy revoking edr (%s) expected 403, got %d %s", acc, recRevRP.Code, recRevRP.Body.String())
		}
	}
	afterJobs, _ := jobStore.ListByTenant(ctx, "tenant-a")
	if len(afterJobs) != len(beforeJobs) {
		t.Fatalf("L2 P1-1 (a): denied ReadPolicy submit must not create jobs: before=%d after=%d", len(beforeJobs), len(afterJobs))
	}

	// L2 P1-1 (b): Caller with PermissionSearchExecute (+ QueryRead/SearchManage/TelemetryRead) WITHOUT PermissionSearchJobRead
	// MUST receive sanitized JSON with empty resultRefs and ZERO leaked ev-submit-1 or audit_trail!
	pol.RevokePermission("alice", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	rNoJobRead := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "source": {"edr"},
	})
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	if rNoJobRead.Code != http.StatusOK || strings.Contains(rNoJobRead.Body.String(), "ev-submit-1") || strings.Contains(rNoJobRead.Body.String(), "audit_trail") {
		t.Fatalf("L2 P1-1 (b): JSON submit without PermissionSearchJobRead leaked ResultRefs or AuditTrail: %d %s", rNoJobRead.Code, rNoJobRead.Body.String())
	}
	// Verify projectSubmittedJob returns matched resultRefs when authorized AND zero audit_trail!
	rAuthJSON := postForm("tok-alice-sub", "application/json", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "source": {"edr"},
	})
	if rAuthJSON.Code != http.StatusOK || !strings.Contains(rAuthJSON.Body.String(), "ev-submit-1") || strings.Contains(rAuthJSON.Body.String(), "audit_trail") {
		t.Fatalf("L2 P1-1: authorized JSON submit expected sanitized browserSearchJobResponse with ev-submit-1 and zero audit_trail, got %d %s", rAuthJSON.Code, rAuthJSON.Body.String())
	}

	// L2 P1-3: searchPageHandler.authorizeReturnPath for /investigate/jobs/{id} MUST require PermissionTelemetryRead,
	// ReadPolicy source authorization, and valid non-expired ExecutionStore binding!
	var subOut struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(rAuthJSON.Body.Bytes(), &subOut)
	if subOut.JobID == "" {
		t.Fatalf("expected job ID from submit response: %s", rAuthJSON.Body.String())
	}
	aliceSess := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	sh := pageH.(*searchPageHandler)
	jobRet := "/investigate/jobs/" + subOut.JobID
	if got := sh.authorizeReturnPath(ctx, aliceSess, jobRet); got != jobRet {
		t.Fatalf("expected active authorized job return %q, got %q", jobRet, got)
	}
	pol.RevokePermission("alice", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)
	if got := sh.authorizeReturnPath(ctx, aliceSess, jobRet); got != "" {
		t.Fatalf("L2 P1-3: job return without PermissionTelemetryRead must be denied, got %q", got)
	}
	pol.Grant("alice", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)
	// Expired job return must be denied!
	expiredPageH, err := NewSearchPageHandler(SearchPageConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: evStore, ReadPolicy: sh.cfg.ReadPolicy, Policy: pol, CSRFSecret: csrfSecret,
		Now: func() time.Time { return now.Add(2 * time.Hour) },
	})
	if err != nil {
		t.Fatalf("expiredPageH: %v", err)
	}
	if got := expiredPageH.(*searchPageHandler).authorizeReturnPath(ctx, aliceSess, jobRet); got != "" {
		t.Fatalf("L2 P1-3: expired job return must be denied, got %q", got)
	}

	// F04 P2-1: HTML form submit (Accept: text/html) MUST return Content-Type: text/html with data-ui-state="error"
	// (NEVER raw JSON) across ALL validation, CSRF/origin, form-parse, and Execute error paths, while Accept: application/json stays JSON!
	assertHTMLError := func(label string, rec *httptest.ResponseRecorder, wantStatus int) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("F04 %s: expected status %d, got %d body=%s", label, wantStatus, rec.Code, rec.Body.String())
		}
		ct := rec.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "text/html") || !strings.Contains(rec.Body.String(), `data-ui-state="error"`) {
			t.Fatalf("F04 %s: expected HTML error page, got ct=%q body=%s", label, ct, rec.Body.String())
		}
	}
	// Partial from/to, inverted from/to, invalid RFC3339, invalid source syntax, bad query_version & correlation_id!
	assertHTMLError("partial-from", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "from": {now.Format(time.RFC3339)},
	}), http.StatusBadRequest)
	assertHTMLError("inverted-range", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "from": {now.Format(time.RFC3339)}, "to": {now.Add(-time.Hour).Format(time.RFC3339)},
	}), http.StatusBadRequest)
	assertHTMLError("invalid-source-syntax", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "source": {"bad*src"},
	}), http.StatusBadRequest)
	assertHTMLError("invalid-query-version", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "query_version": {"bad*ver"},
	}), http.StatusBadRequest)
	assertHTMLError("invalid-correlation-id", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "correlation_id": {"bad*corr"},
	}), http.StatusBadRequest)
	// Pre-CSRF HTML error paths: cross-origin 403, missing CSRF 403, unknown param 400, unauth 401!
	assertHTMLError("cross-origin", postForm("tok-alice-sub", "text/html", "https://evil.example", "cross-site", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`},
	}), http.StatusForbidden)
	assertHTMLError("missing-csrf", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"q": {`host = "srv-submit"`},
	}), http.StatusForbidden)
	assertHTMLError("unknown-param", postForm("tok-alice-sub", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`}, "tenant": {"tenant-b"},
	}), http.StatusBadRequest)
	assertHTMLError("unauth", postForm("", "text/html", "https://cmdr.local", "same-origin", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`},
	}), http.StatusUnauthorized)
	// Verify JSON Accept on pre-CSRF & validation errors STILL returns application/json!
	rJSONBad := postForm("tok-alice-sub", "application/json", "https://evil.example", "cross-site", url.Values{
		"_csrf": {aliceCSRF}, "q": {`host = "srv-submit"`},
	})
	if rJSONBad.Code != http.StatusForbidden || !strings.HasPrefix(rJSONBad.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("F04 JSON Accept expected 403 application/json, got %d ct=%q", rJSONBad.Code, rJSONBad.Header().Get("Content-Type"))
	}
}
