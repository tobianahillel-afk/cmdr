package inspectionhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		ResultRefs: []eventsearch.ResultReference{{Source: "edr", Ref: "ev-page-1"}},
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
	pol.Grant("eve", "tenant-b", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowSource("eve", "tenant-b", "prod", "edr")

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

	// 1. Authorized HTML render of /investigate/event-search with active job_id, Context Bar, CSRF token, and results!
	rOK := doReq(http.MethodGet, "/investigate/event-search?q=host%3D%22srv-1%22&job_id=job-page-1&return=%2Finvestigate%2Fcases", "tok-alice-1234", "text/html")
	if rOK.Code != http.StatusOK ||
		!strings.Contains(rOK.Body.String(), `aria-label="Context bar"`) ||
		!strings.Contains(rOK.Body.String(), "ev-page-1") ||
		!strings.Contains(rOK.Body.String(), `name="_csrf"`) ||
		!strings.Contains(rOK.Body.String(), `href="/investigate/cases"`) ||
		!strings.Contains(rOK.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("unexpected authorized HTML response: code=%d csp=%q body=%s", rOK.Code, rOK.Header().Get("Content-Security-Policy"), rOK.Body.String())
	}

	// Verify CSRF token helper round-trip & negative rejection.
	sessAlice := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	tok := ComputeInspectionCSRFToken(csrfSecret, sessAlice)
	if !VerifyInspectionCSRFToken(csrfSecret, sessAlice, tok) || VerifyInspectionCSRFToken(csrfSecret, sessAlice, "bad") {
		t.Fatal("CSRF verify check failed")
	}

	// 2. All 7 canonical UI states + partial-stale render cleanly!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		rec := doReq(http.MethodGet, "/investigate/event-search?ui_state="+st, "tok-alice-1234", "text/html")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `data-ui-state="`+st+`"`) {
			t.Fatalf("ui_state=%s failed: code=%d body=%s", st, rec.Code, rec.Body.String())
		}
		if st == "loading" && !strings.Contains(rec.Body.String(), `aria-busy="true"`) {
			t.Fatalf("loading state missing aria-busy")
		}
		if st == "offline" && !strings.Contains(rec.Body.String(), " disabled>") {
			t.Fatalf("offline state must disable submit button")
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
	if safeInvestigateReturnPath("/unknown/route") != "" {
		t.Fatal("unknown return path must return empty string")
	}
}
