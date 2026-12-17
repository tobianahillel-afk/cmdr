package inspectionhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type stubSearchAccessPolicy struct {
	allow bool
}

func (p stubSearchAccessPolicy) CanReadSearchJobSource(_ context.Context, _ Session, _, _ string) (bool, error) {
	return p.allow, nil
}

type stubTelemetryPolicy struct {
	dec TelemetryAccessDecision
}

func (p stubTelemetryPolicy) EvaluateTelemetryAccess(_ context.Context, _ Session, _, _ string) (TelemetryAccessDecision, error) {
	return p.dec, nil
}

type stubSessionResolver struct {
	session Session
}

func (s stubSessionResolver) ResolveInspectionSession(r *http.Request) (context.Context, Session, error) {
	return r.Context(), s.session, nil
}

type stubHostPivotAuth struct{ allow bool }

func (a stubHostPivotAuth) CanDraftPivot(_ context.Context, _ Session, _ Request, _, _ string) (bool, error) {
	return a.allow, nil
}

type stubSearchOpAuth struct{}

func (stubSearchOpAuth) AuthorizeOperation(_ context.Context, _ eventsearch.OperationAuthRequest) error {
	return nil
}

// TestPhase3InspectionHostRealOwnerAdaptersAndEndToEndHTTP validates real SearchJobStoreOwner
// and TelemetryStoreOwner adapters wired end-to-end with eventsearch.SearchJobCoordinator,
// DeterministicQueryBackend, and inspectionhost HTTP inspection + pivot routes (Parcours A).
func TestPhase3InspectionHostRealOwnerAdaptersAndEndToEndHTTP(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)

	// Fail-closed constructor checks.
	if _, err := NewSearchJobStoreOwner(nil, stubSearchAccessPolicy{allow: true}); err == nil {
		t.Fatal("nil job store must fail")
	}
	if _, err := NewTelemetryStoreOwner(nil, stubTelemetryPolicy{}); err == nil {
		t.Fatal("nil event store must fail")
	}

	telStore := eventsearch.NewInMemoryTelemetryEventStore()
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-host-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		DataSourceRef: "ds-edr", SourceKind: "edr", ParserRef: "p-edr", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields:        map[string]string{"host": "wkst-01", "secret_col": "private-value"},
		NormalizedFields:    map[string]string{"event.action": "login"},
		RawPayload:          []byte(`{"raw":"line","secret_col":"private-value"}`),
		RenderedPayload:     []byte(`login on wkst-01 secret_col=private-value`),
		RawDerivedSensitive: map[string]string{"raw_cmd": "whoami"},
		Enrichments:         []eventsearch.TelemetryEnrichment{{Producer: "geo", Version: "v1", Freshness: "fresh", Values: map[string]string{"country": "FR"}}},
	})
	backend, err := eventsearch.NewDeterministicQueryBackend(telStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(func() time.Time { return now })
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, stubSearchOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	jobStore := eventsearch.NewInMemorySearchJobStore()
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jobStore)
	if err != nil {
		t.Fatal(err)
	}
	audit := eventsearch.AuditContext{ActorRef: "analyst-1", Rationale: "Inspect search result"}
	perms := []string{
		eventsearch.PermissionSearchExecute, eventsearch.PermissionQueryRead,
		eventsearch.PermissionSearchManage, eventsearch.PermissionTelemetryRead,
	}
	job, err := coord.Create(ctx, eventsearch.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: now.Add(-15 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Permissions: perms, QueryPresent: true, QueryValid: true, QueryText: "host=wkst-01", RequireQueryText: true,
		CorrelationID: "corr-host-1", QueryVersion: "v1",
	}, audit)
	if err != nil {
		t.Fatal(err)
	}
	doneJob, err := coord.Execute(ctx, "tenant-a", job.ID, audit)
	if err != nil || doneJob.State != eventsearch.JobCompleted {
		t.Fatalf("execute job failed: %#v err=%v", doneJob, err)
	}

	searchOwner, err := NewSearchJobStoreOwner(jobStore, stubSearchAccessPolicy{allow: true})
	if err != nil {
		t.Fatal(err)
	}
	telOwner, err := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{
			Allowed: true, RawDecision: inspection.AccessDeny, RenderDecision: inspection.AccessAllow,
			RedactedFields: map[string]bool{"secret_col": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	sess := Session{Principal: "analyst-1", Tenant: "tenant-a", Environment: "env-prod", AuthorizedEnvironments: []string{"env-prod"}}
	h, err := NewHandlerWithPivotAuthorizer(stubSessionResolver{session: sess}, searchOwner, telOwner, stubHostPivotAuth{allow: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Authorized HTTP Inspection (raw denied, rendered allowed, secret_col redacted!).
	body, _ := json.Marshal(Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1",
		JobID: doneJob.ID, RunID: doneJob.RunID, CorrelationID: "corr-host-1", SourceHint: "src-edr",
	})
	req := httptest.NewRequest(http.MethodPost, "/investigate/event-inspection", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from real owner-backed inspection host, got %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["state"] != string(inspection.StateRestricted) {
		t.Fatalf("expected restricted state when raw denied, got %v", out["state"])
	}
	sf := out["sourceFields"].(map[string]any)
	if _, leaked := sf["secret_col"]; leaked {
		t.Fatal("redacted secret_col leaked in HTTP inspection response!")
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("private-value")) {
		t.Fatalf("Codex P1 regression: redacted field value leaked via payload in HTTP response: %s", rec.Body.String())
	}

	// 2. Wrong RunID or unlinked EventRef fails closed 404!
	badBody, _ := json.Marshal(Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1",
		JobID: doneJob.ID, RunID: "run-forged", CorrelationID: "corr-host-1", SourceHint: "src-edr",
	})
	reqBad := httptest.NewRequest(http.MethodPost, "/investigate/event-inspection", bytes.NewReader(badBody))
	reqBad.Header.Set("Content-Type", "application/json")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusNotFound {
		t.Fatalf("forged RunID must return 404, got %d", recBad.Code)
	}

	// 3. Direct adapter edge tests: stale/unavailable freshness, denied policies, both-deny raw+rendered!
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr", Available: true, Stale: true, CheckedAt: now,
	})
	telRawAllow, _ := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{Allowed: true, RawDecision: inspection.AccessAllow, RenderDecision: inspection.AccessAllow},
	})
	gotStale, _ := telRawAllow.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	})
	if !gotStale.Allowed || gotStale.Event.State != inspection.StatePartial || len(gotStale.Event.RawPayload) == 0 {
		t.Fatalf("expected partial state with raw payload allowed: %#v", gotStale)
	}
	telBothDeny, _ := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{Allowed: true, RawDecision: inspection.AccessDeny, RenderDecision: inspection.AccessDeny},
	})
	if gotDeny, _ := telBothDeny.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	}); gotDeny.Allowed {
		t.Fatal("raw=deny && render=deny must fail closed")
	}
	if ok, _ := searchOwner.CanInspectSearchResult(ctx, Session{Tenant: "tenant-b", Environment: "env-prod"}, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod"}); ok {
		t.Fatal("cross-tenant search owner must deny")
	}
	// Additional negative branch coverage for SearchJobStoreOwner & TelemetryStoreOwner!
	var nilSearchOwner *SearchJobStoreOwner
	var nilTelOwner *TelemetryStoreOwner
	if ok, _ := nilSearchOwner.CanInspectSearchResult(ctx, sess, Request{}); ok {
		t.Fatal("nil SearchJobStoreOwner must deny")
	}
	if got, _ := nilTelOwner.ReadAuthorizedInspectionEvent(ctx, sess, Request{}); got.Allowed {
		t.Fatal("nil TelemetryStoreOwner must deny")
	}
	if ok, _ := searchOwner.CanInspectSearchResult(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: "missing", RunID: "r", EventRef: "e", SourceHint: "s"}); ok {
		t.Fatal("missing job must deny")
	}
	// Queued (non-completed) job and wrong environment job must deny!
	queuedJob := eventsearch.SearchJob{
		ID: "job-queued", RunID: "run-q", State: eventsearch.JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: eventsearch.JobProvenance{TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"src-edr"}, QueryText: "host=1", CorrelationID: "c", QueryVersion: "v1"},
	}
	_ = jobStore.Create(ctx, queuedJob)
	if ok, _ := searchOwner.CanInspectSearchResult(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: "job-queued", RunID: "run-q", EventRef: "ev-host-1", SourceHint: "src-edr"}); ok {
		t.Fatal("queued job must deny inspection")
	}
	if ok, _ := searchOwner.CanInspectSearchResult(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID, RunID: doneJob.RunID, EventRef: "ev-not-in-job", SourceHint: "src-edr"}); ok {
		t.Fatal("unmatched event ref must deny")
	}
	// Unavailable source freshness + missing DataSourceRef fallback + cross-tenant TelemetryStoreOwner + nil map redactFieldMap!
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr", Available: false, CheckedAt: now, FailureCode: "down",
	})
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-nods", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now,
	})
	if got, _ := telRawAllow.ReadAuthorizedInspectionEvent(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-nods", SourceHint: "src-edr"}); !got.Allowed || got.Event.State != inspection.StateSourceUnavailable || got.Event.Source.DataSourceRef != "src-edr" {
		t.Fatalf("expected source-unavailable + DataSourceRef fallback: %#v", got)
	}
	if got, _ := telRawAllow.ReadAuthorizedInspectionEvent(ctx, Session{Tenant: "tenant-b", Environment: "env-prod"}, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-nods", SourceHint: "src-edr"}); got.Allowed {
		t.Fatal("cross-tenant TelemetryStoreOwner must deny")
	}
	if got, _ := telRawAllow.ReadAuthorizedInspectionEvent(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "missing-ev", SourceHint: "src-edr"}); got.Allowed {
		t.Fatal("missing event TelemetryStoreOwner must deny")
	}
	telDenyPol, _ := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{dec: TelemetryAccessDecision{Allowed: false}})
	if got, _ := telDenyPol.ReadAuthorizedInspectionEvent(ctx, sess, Request{TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-nods", SourceHint: "src-edr"}); got.Allowed {
		t.Fatal("denied policy must fail closed")
	}
	if redactFieldMap(nil, nil) != nil {
		t.Fatal("nil redactFieldMap must return nil")
	}

	// L2 Round 1 Regression P2-3: expired SourceFreshness.ExpiresAt must report StatePartial,
	// and GetSourceFreshness store errors must fail closed instead of defaulting to StateAvailable!
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, Stale: false, CheckedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute),
	})
	telClocked := telRawAllow.WithClock(func() time.Time { return now })
	gotExpired, err := telClocked.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	})
	if err != nil || !gotExpired.Allowed || gotExpired.Event.State != inspection.StatePartial {
		t.Fatalf("P2-3 expired freshness must produce StatePartial: %#v err=%v", gotExpired, err)
	}
	errStore := &errFreshnessTelemetryStore{TelemetryEventStore: telStore, freshnessErr: errors.New("freshness backend down")}
	telErrOwner, _ := NewTelemetryStoreOwner(errStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{Allowed: true, RawDecision: inspection.AccessAllow, RenderDecision: inspection.AccessAllow},
	})
	if gotFail, fErr := telErrOwner.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	}); fErr == nil || gotFail.Allowed {
		t.Fatalf("P2-3 GetSourceFreshness error must fail closed: %#v err=%v", gotFail, fErr)
	}

	// Codex P1 Regression (PRRT_kwDOR7G4ec7Fs_gY): when RedactedFields marks any classified field active,
	// BOTH RawPayload and RenderedPayload MUST be withheld fail-closed even when RawDecision/RenderDecision == AccessAllow,
	// and evState transitions to StateRestricted; inactive redactions (false/empty) preserve payloads normally.
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, Stale: false, CheckedAt: now,
	})
	telBothAllowRedacted, _ := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{
			Allowed: true, RawDecision: inspection.AccessAllow, RenderDecision: inspection.AccessAllow,
			RedactedFields: map[string]bool{"secret_col": true},
		},
	})
	gotRedacted, err := telBothAllowRedacted.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	})
	if err != nil || !gotRedacted.Allowed || gotRedacted.Event.State != inspection.StateRestricted ||
		len(gotRedacted.Event.RawPayload) != 0 || len(gotRedacted.Event.RenderedPayload) != 0 {
		t.Fatalf("Codex P1: active redaction must withhold raw & rendered payloads and set StateRestricted: %#v err=%v", gotRedacted, err)
	}
	if _, leaked := gotRedacted.Event.SourceFields["secret_col"]; leaked {
		t.Fatal("Codex P1: secret_col leaked in SourceFields")
	}
	telNoRedaction, _ := NewTelemetryStoreOwner(telStore, stubTelemetryPolicy{
		dec: TelemetryAccessDecision{
			Allowed: true, RawDecision: inspection.AccessAllow, RenderDecision: inspection.AccessAllow,
			RedactedFields: map[string]bool{"secret_col": false},
		},
	})
	gotUnredacted, err := telNoRedaction.ReadAuthorizedInspectionEvent(ctx, sess, Request{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", EventRef: "ev-host-1", SourceHint: "src-edr",
	})
	if err != nil || !gotUnredacted.Allowed || gotUnredacted.Event.State != inspection.StateAvailable ||
		len(gotUnredacted.Event.RawPayload) == 0 || len(gotUnredacted.Event.RenderedPayload) == 0 {
		t.Fatalf("inactive redaction map must preserve raw & rendered payloads and StateAvailable: %#v err=%v", gotUnredacted, err)
	}
}

type errFreshnessTelemetryStore struct {
	eventsearch.TelemetryEventStore
	freshnessErr error
}

func (s *errFreshnessTelemetryStore) GetSourceFreshness(context.Context, string, string, string) (eventsearch.SourceFreshness, bool, error) {
	return eventsearch.SourceFreshness{}, false, s.freshnessErr
}
