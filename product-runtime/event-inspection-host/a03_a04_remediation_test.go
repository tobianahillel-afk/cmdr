package inspectionhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type mismatchedSourceTelemetryStore struct {
	rec eventsearch.TelemetryRecord
}

func (m *mismatchedSourceTelemetryStore) PutEvent(_ context.Context, _ eventsearch.TelemetryRecord) error {
	return nil
}
func (m *mismatchedSourceTelemetryStore) SetSourceFreshness(_ context.Context, _ eventsearch.SourceFreshness) error {
	return nil
}
func (m *mismatchedSourceTelemetryStore) GetEvent(_ context.Context, _, _, _, _ string) (eventsearch.TelemetryRecord, error) {
	return m.rec, nil
}
func (m *mismatchedSourceTelemetryStore) QueryEvents(_ context.Context, _, _ string, _ []string, _, _ time.Time) ([]eventsearch.TelemetryRecord, error) {
	return []eventsearch.TelemetryRecord{m.rec}, nil
}
func (m *mismatchedSourceTelemetryStore) GetSourceFreshness(_ context.Context, _, _, source string) (eventsearch.SourceFreshness, bool, error) {
	return eventsearch.SourceFreshness{Source: source, Status: eventsearch.FreshnessFresh, Available: true}, true, nil
}

type allowAllTelemetryPolicy struct{}

func (allowAllTelemetryPolicy) EvaluateTelemetryAccess(_ context.Context, _ Session, _, _ string) (TelemetryAccessDecision, error) {
	return TelemetryAccessDecision{
		Allowed:        true,
		RawDecision:    inspection.AccessAllow,
		RenderDecision: inspection.AccessAllow,
	}, nil
}

type stubMismatchedTelemetryOwner struct {
	ev inspection.Event
}

func (s stubMismatchedTelemetryOwner) ReadAuthorizedInspectionEvent(_ context.Context, _ Session, _ Request) (AuthorizedEvent, error) {
	return AuthorizedEvent{
		Allowed:        true,
		RawDecision:    inspection.AccessAllow,
		RenderDecision: inspection.AccessAllow,
		Event:          s.ev,
	}, nil
}

type stubAllowSearchOwner struct{}

func (stubAllowSearchOwner) CanInspectSearchResult(_ context.Context, _ Session, _ Request) (bool, error) {
	return true, nil
}

type stubFixedSessionResolver struct{ s Session }

func (r stubFixedSessionResolver) ResolveInspectionSession(req *http.Request) (context.Context, Session, error) {
	return req.Context(), r.s, nil
}

func TestA04_SourceMismatchRejectedInTelemetryStoreOwnerAndHTTPHandler(t *testing.T) {
	ctx := context.Background()
	sess := Session{
		Principal:              "alice",
		Tenant:                 "tenant-a",
		Environment:            "prod",
		AuthorizedEnvironments: []string{"prod"},
	}
	req := Request{
		TenantRef:      "tenant-a",
		EnvironmentRef: "prod",
		EventRef:       "ev-shared",
		JobID:          "job-1",
		RunID:          "run-1",
		CorrelationID:  "corr-1",
		SourceHint:     "edr",
	}

	// 1. TelemetryStoreOwner MUST reject a TelemetryRecord whose rec.Source ("cloud") != query.SourceHint ("edr")!
	badStore := &mismatchedSourceTelemetryStore{
		rec: eventsearch.TelemetryRecord{
			TenantRef:       "tenant-a",
			EnvironmentRef:  "prod",
			EventRef:        "ev-shared",
			Source:          "cloud",
			DataSourceRef:   "ds-cloud",
			OccurredAt:      time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC),
			IngestedAt:      time.Date(2026, 12, 21, 10, 31, 0, 0, time.UTC),
			SourceFields:    map[string]string{"host": "cloud-box"},
			RawPayload:      []byte("CLOUD-RAW-SECRET"),
			RenderedPayload: []byte("cloud rendered"),
		},
	}
	owner, err := NewTelemetryStoreOwner(badStore, allowAllTelemetryPolicy{})
	if err != nil {
		t.Fatalf("NewTelemetryStoreOwner: %v", err)
	}
	got, err := owner.ReadAuthorizedInspectionEvent(ctx, sess, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Allowed {
		t.Fatalf("A04: TelemetryStoreOwner MUST reject record with Source=%q when SourceHint=%q", got.Event.Source.SourceRef, req.SourceHint)
	}

	// 2. HTTP handler MUST ALSO reject an AuthorizedEvent whose Event.Source.SourceRef ("cloud") != query.SourceHint ("edr")!
	h, err := NewHandler(
		stubFixedSessionResolver{s: sess},
		stubAllowSearchOwner{},
		stubMismatchedTelemetryOwner{
			ev: inspection.Event{
				Ref:             "ev-shared",
				TenantRef:       "tenant-a",
				EnvironmentRef:  "prod",
				State:           inspection.StateAvailable,
				Source:          inspection.SourceMetadata{SourceRef: "cloud", DataSourceRef: "ds-cloud", Kind: "telemetry"},
				Parser:          inspection.ParserMetadata{ParserRef: "p", Version: "1", Status: "ok"},
				SourceFields:    map[string]string{"host": "cloud-box"},
				RenderedPayload: []byte("cloud rendered"),
			},
		},
	)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	body, _ := json.Marshal(req)
	httpReq := httptest.NewRequest(http.MethodPost, "/investigate/event-inspection", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("A04: HTTP handler MUST reject mismatched SourceRef with 404, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestA03_SearchHTTPEnforcesRunIDWhenSuppliedOnStatusCancelRetryResults(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	tmp := t.TempDir()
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
	if err := telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-1", Source: "edr",
		DataSourceRef: "ds-edr", SourceKind: "edr", ParserRef: "p", ParserVersion: "1", ParserStatus: "ok",
		OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now.Add(-9 * time.Minute),
		SourceFields:    map[string]string{"action": "login", "host": "h1"},
		RenderedPayload: []byte("login"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Status: eventsearch.FreshnessFresh, Available: true, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	pol := NewCanonicalInspectionAccessPolicy()
	pol.Grant("alice", "tenant-a", "prod",
		eventsearch.PermissionSearchExecute,
		eventsearch.PermissionQueryRead,
		eventsearch.PermissionSearchJobRead,
		eventsearch.PermissionSearchManage,
		eventsearch.PermissionTelemetryRead,
	)
	pol.AllowSource("alice", "tenant-a", "prod", "edr")
	pol.AllowRenderedAccess("alice", "tenant-a", "prod")

	backend, err := eventsearch.NewDeterministicQueryBackend(telStore, execStore)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(nowFn).WithResultTTL(15 * time.Minute).WithReadPolicy(pol)
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, pol)
	if err != nil {
		t.Fatal(err)
	}
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jobStore, eventsearch.WithExecutionStore(execStore))
	if err != nil {
		t.Fatal(err)
	}
	sess := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	h, err := NewSearchHandler(SearchHTTPConfig{
		Sessions:    stubFixedSessionResolver{s: sess},
		Coordinator: coord,
		JobStore:    jobStore,
		ExecStore:   execStore,
		Events:      telStore,
		ReadPolicy:  pol,
		Policy:      pol,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.(*searchHandler).Close()

	// Execute a real Search Job.
	execBody, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod",
		"timeStart": now.Add(-time.Hour).Format(time.RFC3339), "timeEnd": now.Format(time.RFC3339),
		"sources": []string{"edr"}, "queryText": "action=login",
		"queryVersion": "v1", "correlationId": "corr-a03",
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, searchExecuteRoute, bytes.NewReader(execBody))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("execute failed: %d %s", rec.Code, rec.Body.String())
	}
	var executed browserSearchJobResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &executed); err != nil {
		t.Fatal(err)
	}

	// Matching runId succeeds on status & results; mismatched runId ("run-other") MUST fail closed (404) on status, cancel, retry, results!
	for _, routePath := range []string{searchStatusRoute, searchResultsRoute} {
		okBody, _ := json.Marshal(map[string]any{
			"tenantRef": "tenant-a", "environmentRef": "prod",
			"jobId": executed.JobID, "runId": executed.RunID,
		})
		okRec := httptest.NewRecorder()
		okReq := httptest.NewRequest(http.MethodPost, routePath, bytes.NewReader(okBody))
		okReq.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("A03: %s with matching runId expected 200, got %d %s", routePath, okRec.Code, okRec.Body.String())
		}
	}
	for _, routePath := range []string{searchStatusRoute, searchCancelRoute, searchRetryRoute, searchResultsRoute} {
		badBody, _ := json.Marshal(map[string]any{
			"tenantRef": "tenant-a", "environmentRef": "prod",
			"jobId": executed.JobID, "runId": "run-other",
		})
		badRec := httptest.NewRecorder()
		badReq := httptest.NewRequest(http.MethodPost, routePath, bytes.NewReader(badBody))
		badReq.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusNotFound {
			t.Fatalf("A03: %s with substituted runId=run-other must return 404, got %d %s", routePath, badRec.Code, badRec.Body.String())
		}
	}
}
