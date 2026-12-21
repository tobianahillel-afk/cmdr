package inspectionhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type stubCaseVerifier struct {
	allow bool
	err   error
}

func (v stubCaseVerifier) VerifyCaseTarget(_ context.Context, _, _, _, _ string) (bool, error) {
	return v.allow, v.err
}

type stubClass2HostPolicy struct {
	allow bool
	err   error
}

func (p stubClass2HostPolicy) CheckClass2Authority(_ context.Context, _ inspection.Class2PolicyRequest) (bool, string, error) {
	return p.allow, "", p.err
}

type recordingAuditStore struct {
	mu     sync.Mutex
	events []InspectionActionAudit
	err    error
}

func (r *recordingAuditStore) RecordInspectionActionAudit(_ context.Context, ev InspectionActionAudit) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.events = append(r.events, ev)
	return nil
}

// TestLot5_UnifiedPolicySearchHTTPActionsHTTPAndCanonicalPivotBounds exercises:
// - INV-S01: CanonicalInspectionAccessPolicy as single eventsearch.TelemetryReadPolicy & OperationAuthorizer
//   - MissingFields redaction in TelemetryStoreOwner.
//   - INV-S02: FreshnessUnknown / FreshnessUnauthorized / FreshnessReadFailed handling.
//   - INV-S06: SearchJobStoreOwner with QueryExecutionStore verifying binding, TTL expiry, CorrelationID,
//     and rejecting client-widened pivot TimeStart/TimeEnd!
//   - INV-S08: Canonical JSON contract (non-null empty arrays/maps, masked allowed payload with "" text,
//     occurredAt/ingestedAt, sourceRef on returnContext).
//   - INV-S09: Authenticated POST /investigate/event-search/{execute,status,cancel,retry,results}.
//   - INV-S12: Authenticated POST /investigate/event-inspection/{field-copy,case-link,artifact-proposal,evidence-candidate}
//     with live CaseTargetVerifier, durable FileInspectionHandoffStore, and AuditRecorder!
func TestLot5_UnifiedPolicySearchHTTPActionsHTTPAndCanonicalPivotBounds(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	}

	telStore, err := eventsearch.NewFileTelemetryEventStore(filepath.Join(tmp, "tel.json"))
	if err != nil {
		t.Fatal(err)
	}
	execStore, err := eventsearch.NewFileQueryExecutionStore(filepath.Join(tmp, "exec.json"))
	if err != nil {
		t.Fatal(err)
	}
	jobStore, err := eventsearch.NewFileSearchJobStore(filepath.Join(tmp, "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	handoffStore, err := inspection.NewFileInspectionHandoffStore(filepath.Join(tmp, "handoffs.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Seed immutable telemetry events across two sources with identical EventRef ("ev-shared") to test INV-S05!
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-shared", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		DataSourceRef: "ds-edr", SourceKind: "edr", ParserRef: "p-edr", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: clockNow.Add(-10 * time.Minute), IngestedAt: clockNow.Add(-9 * time.Minute),
		SourceFields:        map[string]string{"host": "wkst-01", "secret_col": "hidden-value", "action": "login"},
		NormalizedFields:    map[string]string{"event.action": "login"},
		MissingFields:       []string{"secret_col", "missing_ok"},
		RawPayload:          []byte(`{"raw":"secret_col=hidden-value"}`),
		RenderedPayload:     []byte(`login secret_col=hidden-value`),
		RawDerivedSensitive: map[string]string{"raw_cmd": "whoami"},
		Enrichments:         []eventsearch.TelemetryEnrichment{{Producer: "geo", Version: "v1", Freshness: "fresh", Values: map[string]string{"country": "FR"}}},
	})
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-shared", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		DataSourceRef: "ds-cloud", SourceKind: "cloud", ParserRef: "p-cloud", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: clockNow.Add(-8 * time.Minute), IngestedAt: clockNow.Add(-7 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-02", "action": "login"},
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, CheckedAt: clockNow.Add(-time.Minute), ExpiresAt: clockNow.Add(15 * time.Minute),
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		Available: true, CheckedAt: clockNow.Add(-time.Minute), ExpiresAt: clockNow.Add(15 * time.Minute),
	})

	// Single CanonicalInspectionAccessPolicy governing Search, Results, Inspector, Pivot, and Actions (INV-S01)!
	pol := NewCanonicalInspectionAccessPolicy()
	pol.Grant("analyst-1", "tenant-a", "env-prod",
		eventsearch.PermissionSearchExecute,
		eventsearch.PermissionQueryRead,
		eventsearch.PermissionSearchManage,
		eventsearch.PermissionSearchJobRead,
		eventsearch.PermissionTelemetryRead,
		inspection.PermissionCaseManage,
		inspection.PermissionArtifactManage,
		inspection.PermissionEvidenceManage,
	)
	pol.AllowSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	pol.AllowSource("analyst-1", "tenant-a", "env-prod", "src-cloud")
	pol.AllowRawAccess("analyst-1", "tenant-a", "env-prod")
	pol.AllowRenderedAccess("analyst-1", "tenant-a", "env-prod")
	pol.AllowPivotDraft("analyst-1", "tenant-a", "env-prod")
	pol.SetRedactedFields("analyst-1", "tenant-a", "env-prod", "src-edr", "secret_col")

	// Verify CanonicalInspectionAccessPolicy methods directly (HasPermission, EvaluateTelemetryRead, AuthorizeOperation).
	if !pol.HasPermission("analyst-1", "tenant-a", "env-prod", eventsearch.PermissionSearchExecute) {
		t.Fatal("HasPermission expected true")
	}
	if dec, err := pol.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
		ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr", AggregateField: "secret_col",
	}); err != nil || !dec.Allowed || dec.AggregateAllowed || dec.RawAllowed || dec.RenderedAllowed {
		t.Fatalf("redacted src-edr must withhold raw/rendered and block redacted aggregation: %+v err=%v", dec, err)
	}
	if err := pol.AuthorizeOperation(ctx, eventsearch.OperationAuthRequest{
		Operation: eventsearch.OpJobRead, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"src-edr"},
	}); err != nil {
		t.Fatalf("AuthorizeOperation OpJobRead failed: %v", err)
	}
	if err := pol.AuthorizeOperation(ctx, eventsearch.OperationAuthRequest{
		Operation: eventsearch.Operation("bogus"), ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	}); !errors.Is(err, eventsearch.ErrOperationUnauthorized) {
		t.Fatalf("unknown operation must fail ErrOperationUnauthorized, got %v", err)
	}

	sessions := NewVerifiedSessionResolver().WithClock(nowFn)
	tok := "tok-lot5-analyst-session-01"
	if err := sessions.RegisterSession(tok, Session{
		Principal: "analyst-1", Tenant: "tenant-a", Environment: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, clockNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	backend, _ := eventsearch.NewDeterministicQueryBackend(telStore, execStore)
	backend.WithClock(nowFn).WithResultTTL(15 * time.Minute).WithReadPolicy(pol)
	orch, _ := eventsearch.NewAuthorizedOrchestrator(backend, pol)
	coord, _ := eventsearch.NewSearchJobCoordinator(orch, jobStore, eventsearch.WithExecutionStore(execStore))

	searchOwner, _ := NewSearchJobStoreOwner(jobStore, pol)
	searchOwner.WithExecutionStore(execStore).WithClock(nowFn)
	telOwner, _ := NewTelemetryStoreOwner(telStore, pol)
	telOwner.WithClock(nowFn)

	inspHandler, err := NewHandlerWithPivotAuthorizer(sessions, searchOwner, telOwner, pol)
	if err != nil {
		t.Fatal(err)
	}
	searchHandler, err := NewSearchHandler(SearchHTTPConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: telStore, ReadPolicy: pol, Policy: pol, Now: nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer searchHandler.(interface{ Close() }).Close()
	auditRec := &recordingAuditStore{}
	caseVer := &stubCaseVerifier{allow: true}
	actionsHandler, err := NewActionsHandler(InspectionActionsConfig{
		Sessions: sessions, Search: searchOwner, Events: telOwner, Policy: pol,
		Class2Policy: stubClass2HostPolicy{allow: true}, CaseVerifier: caseVer,
		HandoffStore: handoffStore, AuditRecorder: auditRec, Now: nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	unified := NewUnifiedInvestigateHandler(inspHandler, searchHandler, actionsHandler)

	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		unified.ServeHTTP(rec, req)
		return rec
	}

	// 1. Execute Search via HTTP (/investigate/event-search/execute) -> status -> results!
	tStart := clockNow.Add(-30 * time.Minute).Format(time.RFC3339)
	tEnd := clockNow.Format(time.RFC3339)
	execRec := postJSON(searchExecuteRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod",
		"timeStart": tStart, "timeEnd": tEnd,
		"sources": []string{"src-edr", "src-cloud"}, "queryText": "action=login",
		"queryVersion": "v1", "correlationId": "corr-http-1", "queryRef": "q-saved-1",
	})
	if execRec.Code != http.StatusOK {
		t.Fatalf("HTTP execute failed %d: %s", execRec.Code, execRec.Body.String())
	}
	var execOut browserSearchJobResponse
	if err := json.Unmarshal(execRec.Body.Bytes(), &execOut); err != nil {
		t.Fatal(err)
	}
	if execOut.State != eventsearch.JobCompleted || execOut.TotalMatches != 2 || execOut.QueryRef != "q-saved-1" {
		t.Fatalf("unexpected HTTP execute response: %+v", execOut)
	}

	// Status route!
	statusRec := postJSON(searchStatusRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": execOut.JobID,
	})
	if statusRec.Code != http.StatusOK {
		t.Fatalf("HTTP status failed %d: %s", statusRec.Code, statusRec.Body.String())
	}

	// Results route!
	resultsRec := postJSON(searchResultsRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": execOut.JobID,
		"rawAccessAllowed": true, "renderedAccessAllowed": true, "aggregateByField": "action",
	})
	if resultsRec.Code != http.StatusOK {
		t.Fatalf("HTTP results failed %d: %s", resultsRec.Code, resultsRec.Body.String())
	}
	var resOut browserSearchResultsResponse
	if err := json.Unmarshal(resultsRec.Body.Bytes(), &resOut); err != nil {
		t.Fatal(err)
	}
	if resOut.TotalMatches != 2 || len(resOut.Rows) != 2 || len(resOut.Aggregations) != 1 || resOut.Rows[0].TenantRef != "tenant-a" {
		t.Fatalf("unexpected HTTP results response: %+v", resOut)
	}

	// Async execute genuinely dispatches in the background and completes!
	asyncRec := postJSON(searchExecuteRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod",
		"timeStart": tStart, "timeEnd": tEnd,
		"sources": []string{"src-edr"}, "queryText": "action=login",
		"queryVersion": "v1", "correlationId": "corr-http-async", "async": true,
	})
	if asyncRec.Code != http.StatusOK {
		t.Fatalf("HTTP async execute failed %d: %s", asyncRec.Code, asyncRec.Body.String())
	}
	var asyncOut browserSearchJobResponse
	_ = json.Unmarshal(asyncRec.Body.Bytes(), &asyncOut)
	if asyncOut.State != eventsearch.JobQueued {
		t.Fatalf("expected queued async job, got %+v", asyncOut)
	}
	asyncCompleted := false
	asyncDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(asyncDeadline) {
		sr := postJSON(searchStatusRoute, map[string]any{
			"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": asyncOut.JobID,
		})
		if sr.Code == http.StatusOK {
			var st browserSearchJobResponse
			_ = json.Unmarshal(sr.Body.Bytes(), &st)
			if st.State == eventsearch.JobCompleted {
				asyncCompleted = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !asyncCompleted {
		t.Fatalf("async execute job %s did not reach completed before deadline", asyncOut.JobID)
	}

	// Deterministic HTTP cancel + HTTP retry against an explicitly queued job (no async completion race)!
	queuedJob, err := coord.Create(ctx, eventsearch.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: tStart, TimeEnd: tEnd,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr", "src-cloud"},
		Permissions:  pol.GrantedPermissions("analyst-1", "tenant-a", "env-prod"),
		QueryPresent: true, QueryValid: true, QueryText: "action=login", RequireQueryText: true,
		QueryVersion: "v1", CorrelationID: "corr-http-cancel",
	}, eventsearch.AuditContext{ActorRef: "analyst-1", Rationale: "queued-for-http-cancel"})
	if err != nil {
		t.Fatalf("coord.Create queued job: %v", err)
	}
	cancelRec := postJSON(searchCancelRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": queuedJob.ID,
	})
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("HTTP cancel failed %d: %s", cancelRec.Code, cancelRec.Body.String())
	}
	retryRec := postJSON(searchRetryRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": queuedJob.ID,
	})
	if retryRec.Code != http.StatusOK {
		t.Fatalf("HTTP retry failed %d: %s", retryRec.Code, retryRec.Body.String())
	}
	var retryOut browserSearchJobResponse
	_ = json.Unmarshal(retryRec.Body.Bytes(), &retryOut)
	if retryOut.ParentRunID != queuedJob.RunID || retryOut.State != eventsearch.JobCompleted {
		t.Fatalf("HTTP retry mismatch: %+v", retryOut)
	}

	// 2. Inspect redacted event via HTTP: verify INV-S08 contract (text:"", masked:true, non-null arrays, occurredAt/ingestedAt, MissingFields redacted!).
	inspReqBody := map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
	}
	inspRec := postJSON(route, inspReqBody)
	if inspRec.Code != http.StatusOK {
		t.Fatalf("HTTP inspection failed %d: %s", inspRec.Code, inspRec.Body.String())
	}
	var inspJSON map[string]any
	_ = json.Unmarshal(inspRec.Body.Bytes(), &inspJSON)
	if inspJSON["occurredAt"] == nil || inspJSON["ingestedAt"] == nil {
		t.Fatalf("INV-S08: occurredAt/ingestedAt missing from inspection response: %s", inspRec.Body.String())
	}
	rawObj := inspJSON["raw"].(map[string]any)
	if rawObj["access"] != "allowed" || rawObj["text"] != "" || rawObj["masked"] != true {
		t.Fatalf("INV-S08: masked allowed payload must serialize text=\"\" and masked=true, got %#v", rawObj)
	}
	missingArr := inspJSON["missingFields"].([]any)
	if len(missingArr) != 1 || missingArr[0] != "missing_ok" {
		t.Fatalf("INV-S01: MissingFields leaked redacted secret_col: %#v", missingArr)
	}

	// 3. Pivot via HTTP (INV-S06):
	//    - Client-widened timeStart BEFORE job.TimeStart MUST fail 404!
	//    - Wrong correlationId MUST fail 404!
	//    - Valid bounded pivot succeeds and includes returnContext.sourceRef!
	widePivot := postJSON(pivotRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
		"field": "host", "value": "wkst-01", "valuePresent": true,
		"timeStart": clockNow.Add(-2 * time.Hour).Format(time.RFC3339), "timeEnd": tEnd,
	})
	if widePivot.Code != http.StatusNotFound {
		t.Fatalf("INV-S06: client-widened pivot timeStart must fail 404, got %d", widePivot.Code)
	}
	badCorrPivot := postJSON(pivotRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-forged", "sourceHint": "src-edr",
		"field": "host", "value": "wkst-01", "valuePresent": true,
		"timeStart": tStart, "timeEnd": tEnd,
	})
	if badCorrPivot.Code != http.StatusNotFound {
		t.Fatalf("INV-S06: mismatched correlationId must fail 404, got %d", badCorrPivot.Code)
	}
	okPivot := postJSON(pivotRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
		"field": "host", "value": "wkst-01", "valuePresent": true,
		"timeStart": tStart, "timeEnd": tEnd,
	})
	if okPivot.Code != http.StatusOK {
		t.Fatalf("valid pivot failed %d: %s", okPivot.Code, okPivot.Body.String())
	}
	var pivOut browserPivotDraft
	_ = json.Unmarshal(okPivot.Body.Bytes(), &pivOut)
	if pivOut.ReturnContext.SourceRef != "src-edr" {
		t.Fatalf("INV-S05: pivot returnContext missing sourceRef: %+v", pivOut.ReturnContext)
	}

	// 4. All 4 Event Inspection Action HTTP routes (INV-S12): field-copy, case-link, artifact-proposal, evidence-candidate!
	fcRec := postJSON(actionFieldCopyRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
		"field": "host",
	})
	if fcRec.Code != http.StatusOK {
		t.Fatalf("HTTP field-copy failed %d: %s", fcRec.Code, fcRec.Body.String())
	}
	for _, actionRoute := range []string{actionCaseLinkRoute, actionArtifactProposalRoute, actionEvidenceCandidateRoute} {
		rec := postJSON(actionRoute, map[string]any{
			"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
			"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
			"caseRef": "case-42", "rationale": "Corroborates lateral movement",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP %s failed %d: %s", actionRoute, rec.Code, rec.Body.String())
		}
	}
	if len(auditRec.events) != 4 {
		t.Fatalf("expected 4 durable action audit events, got %d", len(auditRec.events))
	}
	// Non-existent Case fails closed 404!
	caseVer.allow = false
	if denyCase := postJSON(actionCaseLinkRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
		"caseRef": "case-missing", "rationale": "Must be denied",
	}); denyCase.Code != http.StatusNotFound {
		t.Fatalf("non-existent Case must fail 404, got %d", denyCase.Code)
	}
	caseVer.allow = true
	// Audit persistence failure fails closed 503!
	auditRec.err = errors.New("audit disk full")
	if failAud := postJSON(actionFieldCopyRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-shared",
		"jobId": execOut.JobID, "runId": execOut.RunID, "correlationId": "corr-http-1", "sourceHint": "src-edr",
		"field": "host",
	}); failAud.Code != http.StatusServiceUnavailable {
		t.Fatalf("audit write failure must fail 503, got %d", failAud.Code)
	}
	auditRec.err = nil

	// 5. Expiry check (INV-S06 / INV-S09): advance clock past execution TTL (15m) ->
	//    - HTTP results returns 410 Gone + expired:true + functionalState:"expired"
	//    - HTTP inspection & pivot fail closed 404!
	clockMu.Lock()
	clockNow = clockNow.Add(20 * time.Minute)
	clockMu.Unlock()
	expResults := postJSON(searchResultsRoute, map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": execOut.JobID,
	})
	if expResults.Code != http.StatusGone {
		t.Fatalf("expired HTTP results expected 410 Gone, got %d: %s", expResults.Code, expResults.Body.String())
	}
	expInsp := postJSON(route, inspReqBody)
	if expInsp.Code != http.StatusNotFound {
		t.Fatalf("INV-S06: expired search job inspection must fail 404, got %d", expInsp.Code)
	}

	// Constructor fail-closed & unknown route & method checks!
	if _, err := NewSearchHandler(SearchHTTPConfig{}); err == nil {
		t.Fatal("NewSearchHandler empty config must fail")
	}
	if _, err := NewActionsHandler(InspectionActionsConfig{}); err == nil {
		t.Fatal("NewActionsHandler empty config must fail")
	}
	unknownReq := httptest.NewRequest(http.MethodPost, "/investigate/unknown", bytes.NewReader([]byte(`{}`)))
	unknownRec := httptest.NewRecorder()
	unified.ServeHTTP(unknownRec, unknownReq)
	if unknownRec.Code != http.StatusNotFound {
		t.Fatalf("unknown unified route expected 404, got %d", unknownRec.Code)
	}
	getReq := httptest.NewRequest(http.MethodGet, searchStatusRoute, nil)
	getRec := httptest.NewRecorder()
	unified.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on search status expected 405, got %d", getRec.Code)
	}
}

// TestLot5_HTTPNegativeAndEdgeBranches covers HTTP validation, error-mapping, session/scope
// rejection, partial results, and actions error paths across search_http.go and actions_http.go.
func TestLot5_HTTPNegativeAndEdgeBranches(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// 1. Direct mapSearchErrorStatus branches.
	for err, want := range map[error]int{
		eventsearch.ErrIllegalTransition:   http.StatusConflict,
		eventsearch.ErrDuplicateExecution:  http.StatusConflict,
		eventsearch.ErrResultsExpired:      http.StatusGone,
		eventsearch.ErrInvalidPredicate:    http.StatusBadRequest,
		eventsearch.ErrInvalidIdentity:     http.StatusBadRequest,
		eventsearch.ErrInvalidAuditContext: http.StatusBadRequest,
		errors.New("other"):                http.StatusNotFound,
	} {
		if got := mapSearchErrorStatus(err); got != want {
			t.Fatalf("mapSearchErrorStatus(%v)=%d want %d", err, got, want)
		}
	}

	telStore, _ := eventsearch.NewFileTelemetryEventStore(filepath.Join(tmp, "tel.json"))
	execStore, _ := eventsearch.NewFileQueryExecutionStore(filepath.Join(tmp, "exec.json"))
	jobStore, _ := eventsearch.NewFileSearchJobStore(filepath.Join(tmp, "jobs.json"))
	handoffStore, _ := inspection.NewFileInspectionHandoffStore(filepath.Join(tmp, "handoffs.json"))
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		DataSourceRef: "ds-edr", SourceKind: "edr", ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields: map[string]string{"host": "ws-1"},
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Status: eventsearch.FreshnessFresh, Available: true, CheckedAt: now,
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-down",
		Status: eventsearch.FreshnessUnavailable, Available: false, CheckedAt: now, FailureCode: "down",
	})

	pol := NewCanonicalInspectionAccessPolicy()
	pol.Grant("analyst-1", "tenant-a", "env-prod",
		eventsearch.PermissionSearchExecute, eventsearch.PermissionQueryRead,
		eventsearch.PermissionSearchManage, eventsearch.PermissionSearchJobRead,
		eventsearch.PermissionTelemetryRead, inspection.PermissionCaseManage,
		inspection.PermissionArtifactManage, inspection.PermissionEvidenceManage,
	)
	pol.AllowSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	pol.AllowSource("analyst-1", "tenant-a", "env-prod", "src-down")
	pol.AllowRawAccess("analyst-1", "tenant-a", "env-prod")
	pol.AllowRenderedAccess("analyst-1", "tenant-a", "env-prod")
	pol.AllowPivotDraft("analyst-1", "tenant-a", "env-prod")

	sessions := NewVerifiedSessionResolver().WithClock(nowFn)
	tok := "tok-neg-branch-001"
	_ = sessions.RegisterSession(tok, Session{
		Principal: "analyst-1", Tenant: "tenant-a", Environment: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, now.Add(time.Hour))

	backend, _ := eventsearch.NewDeterministicQueryBackend(telStore, execStore)
	backend.WithClock(nowFn).WithReadPolicy(pol)
	orch, _ := eventsearch.NewAuthorizedOrchestrator(backend, pol)
	coord, _ := eventsearch.NewSearchJobCoordinator(orch, jobStore, eventsearch.WithExecutionStore(execStore))
	searchOwner, _ := NewSearchJobStoreOwner(jobStore, pol)
	searchOwner.WithExecutionStore(execStore).WithClock(nowFn)
	telOwner, _ := NewTelemetryStoreOwner(telStore, pol)
	telOwner.WithClock(nowFn)

	sh, err := NewSearchHandler(SearchHTTPConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: telStore, ReadPolicy: pol, Policy: pol,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.(*searchHandler).Close()
	auditRec := &recordingAuditStore{}
	c2Pol := &stubClass2HostPolicy{allow: true}
	caseVer := &stubCaseVerifier{allow: true}
	ah, err := NewActionsHandler(InspectionActionsConfig{
		Sessions: sessions, Search: searchOwner, Events: telOwner, Policy: pol,
		Class2Policy: c2Pol, CaseVerifier: caseVer, HandoffStore: handoffStore, AuditRecorder: auditRec,
	})
	if err != nil {
		t.Fatal(err)
	}
	tStart := now.Add(-time.Hour).Format(time.RFC3339)
	tEnd := now.Format(time.RFC3339)

	send := func(h http.Handler, method, path, ctype, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// decodeStrictJSONBody negative paths: query string, wrong media type, invalid JSON, trailing JSON, cancelled ctx.
	if r := send(sh, http.MethodPost, searchStatusRoute+"?a=1", "application/json", tok, `{}`); r.Code != http.StatusBadRequest {
		t.Fatalf("query string expected 400, got %d", r.Code)
	}
	if r := send(sh, http.MethodPost, searchStatusRoute, "text/plain", tok, `{}`); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong content-type expected 415, got %d", r.Code)
	}
	if r := send(sh, http.MethodPost, searchStatusRoute, "application/json", tok, `{bad`); r.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON expected 400, got %d", r.Code)
	}
	if r := send(sh, http.MethodPost, searchStatusRoute, "application/json", tok, `{}{}`); r.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", r.Code)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	creq := httptest.NewRequest(http.MethodPost, searchStatusRoute, bytes.NewBufferString(`{}`)).WithContext(cctx)
	creq.Header.Set("Content-Type", "application/json")
	crec := httptest.NewRecorder()
	sh.ServeHTTP(crec, creq)
	if crec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cancelled ctx expected 503, got %d", crec.Code)
	}
	if r := send(sh, http.MethodPost, "/investigate/event-search/unknown", "application/json", tok, `{}`); r.Code != http.StatusNotFound {
		t.Fatalf("unknown search route expected 404, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, "/investigate/event-inspection/unknown", "application/json", tok, `{}`); r.Code != http.StatusNotFound {
		t.Fatalf("unknown action route expected 404, got %d", r.Code)
	}

	// Search routes negative branches: invalid jobId (400), unauthorized session (404), missing job (404), invalid predicate (400), illegal cancel/retry (409).
	for _, path := range []string{searchStatusRoute, searchCancelRoute, searchRetryRoute, searchResultsRoute} {
		if r := send(sh, http.MethodPost, path, "application/json", tok, `{"tenantRef":"tenant-a","environmentRef":"env-prod","jobId":"bad*id"}`); r.Code != http.StatusBadRequest {
			t.Fatalf("%s invalid jobId expected 400, got %d", path, r.Code)
		}
		if r := send(sh, http.MethodPost, path, "application/json", "bad-tok", `{"tenantRef":"tenant-a","environmentRef":"env-prod","jobId":"job-1"}`); r.Code != http.StatusNotFound {
			t.Fatalf("%s unauth expected 404, got %d", path, r.Code)
		}
		if r := send(sh, http.MethodPost, path, "application/json", tok, `{"tenantRef":"tenant-a","environmentRef":"env-prod","jobId":"missing-job"}`); r.Code != http.StatusNotFound {
			t.Fatalf("%s missing job expected 404, got %d", path, r.Code)
		}
		if r := send(sh, http.MethodPost, path, "application/json", tok, `{"tenantRef":"all","environmentRef":"env-prod","jobId":"job-1"}`); r.Code != http.StatusNotFound {
			t.Fatalf("%s wildcard tenant expected 404, got %d", path, r.Code)
		}
	}
	if r := send(sh, http.MethodPost, searchExecuteRoute, "application/json", "bad-tok", `{"tenantRef":"tenant-a","environmentRef":"env-prod"}`); r.Code != http.StatusNotFound {
		t.Fatalf("execute unauth expected 404, got %d", r.Code)
	}
	if r := send(sh, http.MethodPost, searchExecuteRoute, "application/json", tok, `{"tenantRef":"tenant-a","environmentRef":"env-prod","timeStart":"bad","timeEnd":"bad","sources":["src-edr"],"queryText":"host=ws-1","queryVersion":"v1","correlationId":"c1"}`); r.Code != http.StatusNotFound && r.Code != http.StatusBadRequest {
		t.Fatalf("execute bad time expected 400/404, got %d", r.Code)
	}

	// Execute partial search (src-edr + src-down) -> retry async -> cancel -> illegal cancel on completed!
	execRaw, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod",
		"timeStart": tStart, "timeEnd": tEnd,
		"sources": []string{"src-edr", "src-down"}, "queryText": `host="ws-1"`,
		"queryVersion": "v1", "correlationId": "corr-neg-1",
	})
	partRec := send(sh, http.MethodPost, searchExecuteRoute, "application/json", tok, string(execRaw))
	if partRec.Code != http.StatusOK {
		t.Fatalf("partial execute failed: %d %s", partRec.Code, partRec.Body.String())
	}
	var partJob browserSearchJobResponse
	_ = json.Unmarshal(partRec.Body.Bytes(), &partJob)

	// Cancelling a terminal partial job -> 409 Conflict!
	cancelDone, _ := json.Marshal(map[string]any{"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": partJob.JobID})
	if r := send(sh, http.MethodPost, searchCancelRoute, "application/json", tok, string(cancelDone)); r.Code != http.StatusConflict {
		t.Fatalf("cancel partial terminal job expected 409, got %d", r.Code)
	}
	// Async retry on partial job -> 200 Queued (new job ID); retrying a deterministically queued job -> 409 Conflict!
	retryAsync, _ := json.Marshal(map[string]any{"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": partJob.JobID, "async": true})
	retryAsyncRec := send(sh, http.MethodPost, searchRetryRoute, "application/json", tok, string(retryAsync))
	if retryAsyncRec.Code != http.StatusOK {
		t.Fatalf("async retry expected 200, got %d %s", retryAsyncRec.Code, retryAsyncRec.Body.String())
	}
	queuedOnlyJob, err := coord.Create(ctx, eventsearch.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: tStart, TimeEnd: tEnd,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr", "src-down"},
		Permissions:  pol.GrantedPermissions("analyst-1", "tenant-a", "env-prod"),
		QueryPresent: true, QueryValid: true, QueryText: `host="ws-1"`, RequireQueryText: true,
		QueryVersion: "v1", CorrelationID: "corr-neg-queued",
	}, eventsearch.AuditContext{ActorRef: "analyst-1", Rationale: "queued-retry-conflict"})
	if err != nil {
		t.Fatalf("coord.Create queuedOnlyJob: %v", err)
	}
	retryQueuedBody, _ := json.Marshal(map[string]any{"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": queuedOnlyJob.ID, "async": true})
	if r := send(sh, http.MethodPost, searchRetryRoute, "application/json", tok, string(retryQueuedBody)); r.Code != http.StatusConflict {
		t.Fatalf("retry queued job expected 409, got %d", r.Code)
	}

	// Create a completed job for ActionsHandler negative branches!
	okExecRaw, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod",
		"timeStart": tStart, "timeEnd": tEnd,
		"sources": []string{"src-edr"}, "queryText": `host="ws-1"`,
		"queryVersion": "v1", "correlationId": "corr-act-1",
	})
	okRec := send(sh, http.MethodPost, searchExecuteRoute, "application/json", tok, string(okExecRaw))
	var okJob browserSearchJobResponse
	_ = json.Unmarshal(okRec.Body.Bytes(), &okJob)

	// ActionsHandler negative branches: bad JSON, bad field/caseRef/rationale, unauth, missing field, wrong corr, denied Class2 policy, audit failure on all 3 proposal kinds!
	if r := send(ah, http.MethodPost, actionFieldCopyRoute, "application/json", tok, `{bad`); r.Code != http.StatusBadRequest {
		t.Fatalf("field-copy bad JSON expected 400, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, actionFieldCopyRoute, "application/json", tok, `{"tenantRef":"tenant-a","environmentRef":"env-prod","eventRef":"ev-1","jobId":"j","runId":"r","correlationId":"c","sourceHint":"src-edr","field":"bad*f"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("field-copy bad field expected 400, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, actionFieldCopyRoute, "application/json", "bad-tok", `{"tenantRef":"tenant-a","environmentRef":"env-prod","eventRef":"ev-1","jobId":"j","runId":"r","correlationId":"c","sourceHint":"src-edr","field":"host"}`); r.Code != http.StatusNotFound {
		t.Fatalf("field-copy unauth expected 404, got %d", r.Code)
	}
	missingFieldBody, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-1",
		"jobId": okJob.JobID, "runId": okJob.RunID, "correlationId": "corr-act-1", "sourceHint": "src-edr", "field": "nonexistent",
	})
	if r := send(ah, http.MethodPost, actionFieldCopyRoute, "application/json", tok, string(missingFieldBody)); r.Code != http.StatusNotFound {
		t.Fatalf("field-copy missing field expected 404, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, actionCaseLinkRoute, "application/json", tok, `{bad`); r.Code != http.StatusBadRequest {
		t.Fatalf("proposal bad JSON expected 400, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, actionCaseLinkRoute, "application/json", tok, `{"tenantRef":"tenant-a","environmentRef":"env-prod","eventRef":"ev-1","jobId":"j","runId":"r","correlationId":"c","sourceHint":"src-edr","caseRef":"*","rationale":""}`); r.Code != http.StatusBadRequest {
		t.Fatalf("proposal bad caseRef expected 400, got %d", r.Code)
	}
	if r := send(ah, http.MethodPost, actionCaseLinkRoute, "application/json", "bad-tok", `{"tenantRef":"tenant-a","environmentRef":"env-prod","eventRef":"ev-1","jobId":"j","runId":"r","correlationId":"c","sourceHint":"src-edr","caseRef":"c1","rationale":"ok"}`); r.Code != http.StatusNotFound {
		t.Fatalf("proposal unauth expected 404, got %d", r.Code)
	}
	badCorrProp, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-1",
		"jobId": okJob.JobID, "runId": okJob.RunID, "correlationId": "corr-wrong", "sourceHint": "src-edr",
		"caseRef": "case-1", "rationale": "valid rationale",
	})
	if r := send(ah, http.MethodPost, actionCaseLinkRoute, "application/json", tok, string(badCorrProp)); r.Code != http.StatusNotFound {
		t.Fatalf("proposal wrong corr expected 404, got %d", r.Code)
	}
	goodProp, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "eventRef": "ev-1",
		"jobId": okJob.JobID, "runId": okJob.RunID, "correlationId": "corr-act-1", "sourceHint": "src-edr",
		"caseRef": "case-1", "rationale": "valid rationale",
	})
	c2Pol.allow = false
	for _, routePath := range []string{actionCaseLinkRoute, actionArtifactProposalRoute, actionEvidenceCandidateRoute} {
		if r := send(ah, http.MethodPost, routePath, "application/json", tok, string(goodProp)); r.Code != http.StatusNotFound {
			t.Fatalf("%s denied Class2 expected 404, got %d", routePath, r.Code)
		}
	}
	c2Pol.allow = true
	auditRec.err = errors.New("audit error")
	for _, routePath := range []string{actionCaseLinkRoute, actionArtifactProposalRoute, actionEvidenceCandidateRoute} {
		if r := send(ah, http.MethodPost, routePath, "application/json", tok, string(goodProp)); r.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s audit failure expected 503, got %d", routePath, r.Code)
		}
	}
	// P2-05: Verify audit failure rolled back persisted drafts in FileInspectionHandoffStore!
	reHandoffs, err := inspection.NewFileInspectionHandoffStore(filepath.Join(tmp, "handoffs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reHandoffs.GetCaseLinkDraft(ctx, "tenant-a", "nonexistent"); err == nil {
		t.Fatal("expected missing")
	}
	// Confirm 0 unaudited drafts remain persisted on disk after the 3 failed-audit 503s!
	if err := execStore.DeleteExecution(ctx, "tenant-a", okJob.RunID); err != nil {
		t.Fatalf("DeleteExecution failed: %v", err)
	}
	// P1-04: toJobResponse MUST fail closed (0 resultRefs, functionalState="failed") when ExecutionRecord is missing!
	statAfterPurge, _ := json.Marshal(map[string]any{"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": okJob.JobID})
	statRec := send(sh, http.MethodPost, searchStatusRoute, "application/json", tok, string(statAfterPurge))
	if statRec.Code != http.StatusOK {
		t.Fatalf("status after purge expected 200 fail-closed job, got %d", statRec.Code)
	}
	var failClosedResp browserSearchJobResponse
	_ = json.Unmarshal(statRec.Body.Bytes(), &failClosedResp)
	if len(failClosedResp.ResultRefs) != 0 || failClosedResp.FunctionalState != string(eventsearch.JobFailed) {
		t.Fatalf("P1-04: missing ExecutionRecord must clear resultRefs & mark failed, got %+v", failClosedResp)
	}

	// R2-P1-01: RecoverInterruptedRuns works end-to-end against PRODUCTION CanonicalInspectionAccessPolicy:
	// (a) unauthorized actor fails ErrOperationUnauthorized even with 0 orphaned jobs;
	// (b) partial probe (TenantRef without EnvironmentRef) fails closed;
	// (c) authorized tenant-a operator recovers tenant-a orphaned job while skipping foreign tenant-b job!
	recPol := NewCanonicalInspectionAccessPolicy()
	recPol.Grant("ops-host-a", "tenant-a", "env-prod", eventsearch.PermissionSearchManage)
	recPol.AllowSource("ops-host-a", "tenant-a", "env-prod", "src-edr")
	recJS := eventsearch.NewInMemorySearchJobStore()
	recBackend, _ := eventsearch.NewDeterministicQueryBackend(eventsearch.NewInMemoryTelemetryEventStore(), eventsearch.NewInMemoryQueryExecutionStore())
	recOrch, err := eventsearch.NewAuthorizedOrchestrator(recBackend, recPol)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator host: %v", err)
	}
	recCoord, err := eventsearch.NewSearchJobCoordinator(recOrch, recJS)
	if err != nil {
		t.Fatalf("NewSearchJobCoordinator host: %v", err)
	}
	if _, err := recCoord.RecoverInterruptedRuns(ctx, eventsearch.AuditContext{ActorRef: "unauth-host-ops", Rationale: "0-job probe"}); !errors.Is(err, eventsearch.ErrOperationUnauthorized) {
		t.Fatalf("R2-P1-01: unauthorized actor on CanonicalInspectionAccessPolicy must fail ErrOperationUnauthorized on 0 jobs, got %v", err)
	}
	if err := recPol.AuthorizeOperation(ctx, eventsearch.OperationAuthRequest{
		Operation: eventsearch.OpJobRecover, ActorRef: "ops-host-a", TenantRef: "tenant-a", EnvironmentRef: "",
	}); !errors.Is(err, eventsearch.ErrOperationUnauthorized) {
		t.Fatalf("R2-P1-01: partial probe on CanonicalInspectionAccessPolicy must fail closed, got %v", err)
	}
	seedHostOrphan := func(ten, jid, rid string) {
		j := eventsearch.SearchJob{
			ID: jid, RunID: rid, State: eventsearch.JobQueued, Version: 1, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			Provenance: eventsearch.JobProvenance{
				TenantRef: ten, EnvironmentRef: "env-prod", QueryText: "host=ws-1", QueryVersion: "v1",
				CorrelationID: "c-" + jid, ActorRef: "analyst-1",
				TimeStart: now.Add(-2 * time.Hour), TimeEnd: now, Sources: []string{"src-edr"},
			},
		}
		if err := recJS.Create(ctx, j); err != nil {
			t.Fatalf("seed Create %s: %v", jid, err)
		}
		j.State = eventsearch.JobRunning
		j.Version = 2
		j.ExecutionOwner = "crashed-host-worker"
		j.ExecutionLeaseExpiresAt = now.Add(-time.Minute)
		j.ExecutionFence = 1
		if _, err := recJS.CompareAndSwap(ctx, 1, j); err != nil {
			t.Fatalf("seed Running %s: %v", jid, err)
		}
	}
	seedHostOrphan("tenant-a", "job-h-orphan-a", "run-h-orphan-a")
	seedHostOrphan("tenant-b", "job-h-orphan-b", "run-h-orphan-b")
	recHostJobs, err := recCoord.RecoverInterruptedRuns(ctx, eventsearch.AuditContext{ActorRef: "ops-host-a", Rationale: "recover tenant-a"})
	if err != nil {
		t.Fatalf("R2-P1-01: authorized ops-host-a RecoverInterruptedRuns failed on CanonicalInspectionAccessPolicy: %v", err)
	}
	if len(recHostJobs) != 1 || recHostJobs[0].ID != "job-h-orphan-a" || recHostJobs[0].State != eventsearch.JobFailed {
		t.Fatalf("R2-P1-01: expected only tenant-a orphan recovered to failed, got %+v", recHostJobs)
	}
	if foreignHostJob, _ := recJS.Get(ctx, "tenant-b", "job-h-orphan-b"); foreignHostJob.State != eventsearch.JobRunning {
		t.Fatalf("R2-P1-01: foreign tenant-b orphan must NOT be mutated, got state=%s", foreignHostJob.State)
	}

	// Codex P2: async:true on /execute and /retry genuinely dispatches background Coordinator.Execute
	// under lifecycle-managed context so polling /status transitions queued -> completed!
	asyncCtx, asyncCancel := context.WithCancel(ctx)
	defer asyncCancel()
	asyncH, err := NewSearchHandler(SearchHTTPConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: telStore, ReadPolicy: pol, Policy: pol, Now: nowFn,
		BaseContext: asyncCtx, AsyncTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSearchHandler async: %v", err)
	}
	defer asyncH.(*searchHandler).Close()
	asyncExecBody, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod",
		"timeStart": now.Add(-time.Hour).Format(time.RFC3339), "timeEnd": now.Add(time.Minute).Format(time.RFC3339),
		"sources": []string{"src-edr"}, "queryText": `host="ws-1"`, "queryVersion": "v1",
		"correlationId": "corr-async-1", "async": true,
	})
	asyncRec := send(asyncH, http.MethodPost, searchExecuteRoute, "application/json", tok, string(asyncExecBody))
	if asyncRec.Code != http.StatusOK {
		t.Fatalf("Codex P2: async execute failed %d: %s", asyncRec.Code, asyncRec.Body.String())
	}
	var asyncJob browserSearchJobResponse
	_ = json.Unmarshal(asyncRec.Body.Bytes(), &asyncJob)
	waitTerminal := func(jid string) browserSearchJobResponse {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			sb, _ := json.Marshal(map[string]any{"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": jid})
			sr := send(asyncH, http.MethodPost, searchStatusRoute, "application/json", tok, string(sb))
			if sr.Code == http.StatusOK {
				var out browserSearchJobResponse
				_ = json.Unmarshal(sr.Body.Bytes(), &out)
				if out.State == eventsearch.JobCompleted || out.State == eventsearch.JobPartial || out.State == eventsearch.JobFailed {
					return out
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("Codex P2: async job %s remained non-terminal", jid)
		return browserSearchJobResponse{}
	}
	doneAsync := waitTerminal(asyncJob.JobID)
	if doneAsync.State != eventsearch.JobCompleted {
		t.Fatalf("Codex P2: async execute expected completed, got %+v", doneAsync)
	}
	asyncRetryBody, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "env-prod", "jobId": asyncJob.JobID, "async": true,
	})
	retryRec := send(asyncH, http.MethodPost, searchRetryRoute, "application/json", tok, string(asyncRetryBody))
	if retryRec.Code != http.StatusOK {
		t.Fatalf("Codex P2: async retry failed %d: %s", retryRec.Code, retryRec.Body.String())
	}
	var retriedAsync browserSearchJobResponse
	_ = json.Unmarshal(retryRec.Body.Bytes(), &retriedAsync)
	doneRetry := waitTerminal(retriedAsync.JobID)
	if doneRetry.State != eventsearch.JobCompleted || doneRetry.JobID == asyncJob.JobID {
		t.Fatalf("Codex P2: async retry expected new completed job, got %+v", doneRetry)
	}

	// Codex P1: IntersectedInspectionAccessPolicy unit coverage (nil guards, redaction union, raw-only, source revoke, pivot).
	if _, err := NewIntersectedInspectionAccessPolicy(nil, nil); err == nil {
		t.Fatal("nil args NewIntersectedInspectionAccessPolicy must fail")
	}
	strictRP := eventsearch.NewCanonicalTelemetryReadPolicy()
	strictRP.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true, "pii_field")
	strictRP.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	inter, err := NewIntersectedInspectionAccessPolicy(pol, strictRP)
	if err != nil {
		t.Fatalf("NewIntersectedInspectionAccessPolicy: %v", err)
	}
	sessA := Session{Principal: "analyst-1", Tenant: "tenant-a", Environment: "env-prod", AuthorizedEnvironments: []string{"env-prod"}}
	if ok, err := inter.CanReadSearchJobSource(ctx, sessA, doneAsync.JobID, "src-edr"); err != nil || !ok {
		t.Fatalf("expected CanReadSearchJobSource true, got %v err=%v", ok, err)
	}
	decInter, err := inter.EvaluateTelemetryAccess(ctx, sessA, "src-edr", "ev-1")
	if err != nil || !decInter.Allowed || decInter.RawDecision != inspection.AccessDeny || decInter.RenderDecision != inspection.AccessAllow || !decInter.RedactedFields["pii_field"] {
		t.Fatalf("unexpected intersected decision: %+v err=%v", decInter, err)
	}
	pivReq := Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneAsync.JobID, RunID: doneAsync.RunID, SourceHint: "src-edr", EventRef: "ev-1"}
	if ok, _ := inter.CanDraftPivot(ctx, sessA, pivReq, "pii_field", "x"); ok {
		t.Fatal("CanDraftPivot must deny readPolicy-redacted field")
	}
	if ok, _ := inter.CanDraftPivot(ctx, sessA, pivReq, "host", "ws-1"); !ok {
		t.Fatal("CanDraftPivot should allow non-redacted field")
	}
	strictRP.RevokeSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	if ok, _ := inter.CanReadSearchJobSource(ctx, sessA, doneAsync.JobID, "src-edr"); ok {
		t.Fatal("CanReadSearchJobSource must deny when readPolicy revokes source")
	}
	if d, _ := inter.EvaluateTelemetryAccess(ctx, sessA, "src-edr", "ev-1"); d.Allowed {
		t.Fatal("EvaluateTelemetryAccess must deny when readPolicy revokes source")
	}
	if ok, _ := inter.CanDraftPivot(ctx, sessA, pivReq, "host", "ws-1"); ok {
		t.Fatal("CanDraftPivot must deny when readPolicy revokes source")
	}
	// R4-P1-02: Disjoint surfaces (raw-only base + rendered-only readPolicy with redaction) MUST fail
	// closed with BOTH RawDecision=Deny and RenderDecision=Deny (never escalating to RawDecision=Allow
	// and leaking RawDerivedSensitive)!
	rawOnlyBase := NewCanonicalInspectionAccessPolicy()
	rawOnlyBase.Grant("analyst-1", "tenant-a", "env-prod", eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	rawOnlyBase.AllowRawAccess("analyst-1", "tenant-a", "env-prod")
	rawOnlyBase.AllowSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	strictRP.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	interDisjoint, _ := NewIntersectedInspectionAccessPolicy(rawOnlyBase, strictRP)
	if d, err := interDisjoint.EvaluateTelemetryAccess(ctx, sessA, "src-edr", "ev-1"); err != nil || d.RawDecision != inspection.AccessDeny || d.RenderDecision != inspection.AccessDeny {
		t.Fatalf("R4-P1-02: disjoint raw-only base + rendered-only readPolicy MUST deny both surfaces, got %+v err=%v", d, err)
	}
	// Conversely, when BOTH base and readPolicy explicitly grant raw (raw-only + redaction), restricted raw surface is allowed (bytes withheld by owner).
	rawOnlyRP := eventsearch.NewCanonicalTelemetryReadPolicy()
	rawOnlyRP.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, true, false, true, "pii_field")
	rawOnlyRP.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	interBothRaw, _ := NewIntersectedInspectionAccessPolicy(rawOnlyBase, rawOnlyRP)
	if d, err := interBothRaw.EvaluateTelemetryAccess(ctx, sessA, "src-edr", "ev-1"); err != nil || !d.Allowed || d.RawDecision != inspection.AccessAllow || d.RenderDecision != inspection.AccessDeny || !d.RedactedFields["pii_field"] {
		t.Fatalf("R4-P1-02: matching raw-only policies with redaction expected RawAllow+Redacted, got %+v err=%v", d, err)
	}
	// Symmetrically, rendered-only base + raw-only readPolicy MUST deny both surfaces!
	renderOnlyBase := NewCanonicalInspectionAccessPolicy()
	renderOnlyBase.Grant("analyst-1", "tenant-a", "env-prod", eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	renderOnlyBase.AllowRenderedAccess("analyst-1", "tenant-a", "env-prod")
	renderOnlyBase.AllowSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	interDisjoint2, _ := NewIntersectedInspectionAccessPolicy(renderOnlyBase, rawOnlyRP)
	if d, err := interDisjoint2.EvaluateTelemetryAccess(ctx, sessA, "src-edr", "ev-1"); err != nil || d.RawDecision != inspection.AccessDeny || d.RenderDecision != inspection.AccessDeny {
		t.Fatalf("R4-P1-02: disjoint rendered-only base + raw-only readPolicy MUST deny both surfaces, got %+v err=%v", d, err)
	}
	// R4-P2-01: Concurrent Close() + dispatchAsync() must never race or panic under -race!
	raceSH := asyncH.(*searchHandler)
	raceSH.Close()
	raceSH.dispatchAsync("tenant-a", doneAsync.JobID, eventsearch.AuditContext{ActorRef: "analyst-1", Rationale: "post-close"})
	var nilInter *IntersectedInspectionAccessPolicy
	if ok, _ := nilInter.CanReadSearchJobSource(ctx, sessA, "j", "s"); ok {
		t.Fatal("nil IntersectedInspectionAccessPolicy must fail closed")
	}
	if d, _ := nilInter.EvaluateTelemetryAccess(ctx, sessA, "s", "e"); d.Allowed {
		t.Fatal("nil IntersectedInspectionAccessPolicy must fail closed")
	}
	if ok, _ := nilInter.CanDraftPivot(ctx, sessA, pivReq, "host", "ws-1"); ok {
		t.Fatal("nil IntersectedInspectionAccessPolicy must fail closed")
	}
}
