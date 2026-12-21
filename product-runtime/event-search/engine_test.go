package eventsearch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubClass2Policy struct {
	allow bool
	msg   string
	err   error
}

func (p stubClass2Policy) CheckClass2Authority(_ context.Context, _ Class2PolicyRequest) (bool, string, error) {
	return p.allow, p.msg, p.err
}

type allowAllOpAuth struct {
	denyOp Operation
}

func (a allowAllOpAuth) AuthorizeOperation(_ context.Context, req OperationAuthRequest) error {
	if a.denyOp != "" && req.Operation == a.denyOp {
		return errors.New("denied")
	}
	return nil
}

// TestPhase3EventSearchEnginePersistenceAndCaseLink validates CAP-INV-002 dialect-neutral
// deterministic execution, durable FileTelemetryEventStore / FileQueryExecutionStore restarts,
// partial source failures & per-source freshness, tabular/aggregated results, raw vs rendered
// separation, expired results, and OPEN-013/OPEN-014 Case Result Link preparation.
func TestPhase3EventSearchEnginePersistenceAndCaseLink(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	telPath := filepath.Join(tmp, "telemetry.json")
	execPath := filepath.Join(tmp, "executions.json")
	jobPath := filepath.Join(tmp, "jobs.json")

	telStore, err := NewFileTelemetryEventStore(telPath)
	if err != nil {
		t.Fatal(err)
	}
	execStore, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatal(err)
	}
	jobStore, err := NewFileSearchJobStore(jobPath)
	if err != nil {
		t.Fatal(err)
	}

	// Populate immutable telemetry events across two tenants, two environments, and two sources.
	events := []TelemetryRecord{
		{
			EventRef: "ev-edr-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
			DataSourceRef: "ds-edr-prod", SourceKind: "edr", ParserRef: "p-edr", ParserVersion: "1.0", ParserStatus: "ok",
			OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now.Add(-9 * time.Minute),
			SourceFields:        map[string]string{"host": "wkst-01", "action": "login"},
			NormalizedFields:    map[string]string{"event.action": "login", "host.name": "wkst-01"},
			RawPayload:          []byte(`{"raw":"sensitive-line"}`),
			RenderedPayload:     []byte(`login on wkst-01`),
			RawDerivedSensitive: map[string]string{"raw_cmdline": "curl -H auth"},
			Enrichments:         []TelemetryEnrichment{{Producer: "geo", Version: "v1", Freshness: "fresh", Values: map[string]string{"country": "FR"}}},
		},
		{
			EventRef: "ev-edr-2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
			OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
			SourceFields:     map[string]string{"host": "wkst-02", "action": "exec"},
			NormalizedFields: map[string]string{"event.action": "exec", "host.name": "wkst-02"},
			RenderedPayload:  []byte(`exec on wkst-02`),
		},
		{
			EventRef: "ev-cloud-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
			OccurredAt: now.Add(-8 * time.Minute), IngestedAt: now.Add(-7 * time.Minute),
			SourceFields: map[string]string{"host": "wkst-01", "action": "login"},
		},
		{
			EventRef: "ev-dev-1", TenantRef: "tenant-a", EnvironmentRef: "env-dev", Source: "src-edr",
			OccurredAt: now.Add(-8 * time.Minute), IngestedAt: now.Add(-7 * time.Minute),
			SourceFields: map[string]string{"host": "wkst-01", "action": "login"},
		},
		{
			EventRef: "ev-other-tenant", TenantRef: "tenant-b", EnvironmentRef: "env-prod", Source: "src-edr",
			OccurredAt: now.Add(-8 * time.Minute), IngestedAt: now.Add(-7 * time.Minute),
			SourceFields: map[string]string{"host": "wkst-01", "action": "login"},
		},
	}
	for _, ev := range events {
		if err := telStore.PutEvent(ctx, ev); err != nil {
			t.Fatalf("PutEvent %s failed: %v", ev.EventRef, err)
		}
	}
	// Immutability check: overwriting an existing telemetry event MUST fail with ErrTelemetryImmutable!
	if err := telStore.PutEvent(ctx, events[0]); !errors.Is(err, ErrTelemetryImmutable) {
		t.Fatalf("duplicate PutEvent must fail ErrTelemetryImmutable, got %v", err)
	}

	// Mark src-cloud as unavailable (partial search scenario -> Parcours E) and src-edr as fresh!
	if err := telStore.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, CheckedAt: now.Add(-1 * time.Minute), ExpiresAt: now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		Available: false, CheckedAt: now, FailureCode: "upstream-timeout",
	}); err != nil {
		t.Fatal(err)
	}

	backend, err := NewDeterministicQueryBackend(telStore, execStore)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(func() time.Time { return now }).WithResultTTL(15 * time.Minute)
	if backend.ExecutionStore() == nil {
		t.Fatal("ExecutionStore should be non-nil")
	}

	orch, err := NewAuthorizedOrchestrator(backend, allowAllOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	coord, err := NewSearchJobCoordinator(orch, jobStore)
	if err != nil {
		t.Fatal(err)
	}

	perms := []string{
		PermissionSearchExecute, PermissionQueryRead, PermissionSearchManage,
		PermissionSearchJobRead, PermissionTelemetryRead, PermissionCaseManage,
	}
	audit := AuditContext{ActorRef: "analyst-1", Rationale: "Parcours A & E search"}

	// Execute partial search (src-edr available + src-cloud down) with AND/OR predicate & parentheses!
	job, err := coord.Create(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		Sources: []string{"src-edr", "src-cloud"}, AuthorizedSources: []string{"src-edr", "src-cloud"},
		Permissions: perms, QueryPresent: true, QueryValid: true,
		QueryText: `(host="wkst-01" AND action=login) OR host~wkst-02`, RequireQueryText: true,
		CorrelationID: "corr-p3-1", QueryVersion: "v1",
	}, audit)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	doneJob, err := coord.Execute(ctx, "tenant-a", job.ID, audit)
	if err != nil || doneJob.State != JobPartial || len(doneJob.ResultRefs) != 2 || len(doneJob.FailedSources) != 1 || doneJob.FailedSources[0].Source != "src-cloud" {
		t.Fatalf("expected partial job with 2 hits and 1 failed source, got state=%s refs=%v failed=%v err=%v", doneJob.State, doneJob.ResultRefs, doneJob.FailedSources, err)
	}

	// Query authorized tabular & aggregated results using canonical server-side TelemetryReadPolicy (INV-S01)!
	readPolNoRaw := NewCanonicalTelemetryReadPolicy()
	readPolNoRaw.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	readPolNoRaw.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	readPolNoRaw.GrantSource("analyst-1", "tenant-a", "env-prod", "src-cloud")

	pageNoRaw, err := QueryAuthorizedResults(ctx, jobStore, execStore, telStore, now.Add(time.Minute), ResultQueryRequest{
		Policy: readPolNoRaw, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"src-edr", "src-cloud"}, Permissions: perms,
		JobID: doneJob.ID, RawAccessAllowed: true, RenderedAccessAllowed: true, // client RawAccessAllowed=true MUST NOT bypass policy!
		AggregateByField: "action", Limit: 10,
	})
	if err != nil || pageNoRaw.TotalMatches != 2 || len(pageNoRaw.Rows) != 2 || pageNoRaw.Rows[0].RawPayload != "" || pageNoRaw.Rows[0].RenderedSummary == "" || len(pageNoRaw.Aggregations) != 2 {
		t.Fatalf("QueryAuthorizedResults (no raw) mismatch: %#v err=%v", pageNoRaw, err)
	}
	readPolWithRaw := NewCanonicalTelemetryReadPolicy()
	readPolWithRaw.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, true, true, true)
	readPolWithRaw.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	pageWithRaw, err := QueryAuthorizedResults(ctx, jobStore, execStore, telStore, now.Add(time.Minute), ResultQueryRequest{
		Policy: readPolWithRaw, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"src-edr"}, Permissions: perms,
		JobID: doneJob.ID, RawAccessAllowed: true, RenderedAccessAllowed: true,
	})
	if err != nil || pageWithRaw.Rows[0].RawPayload == "" || len(pageWithRaw.FailedSources) != 0 {
		t.Fatalf("QueryAuthorizedResults (raw allowed, src-cloud revoked) mismatch: %#v err=%v", pageWithRaw, err)
	}
	// Expired result check: advancing clock past TTL returns ErrResultsExpired + FunctionalState="expired"!
	expPage, expErr := QueryAuthorizedResults(ctx, jobStore, execStore, telStore, now.Add(20*time.Minute), ResultQueryRequest{
		Policy: readPolWithRaw, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"src-edr"}, Permissions: perms, JobID: doneJob.ID,
	})
	if !errors.Is(expErr, ErrResultsExpired) || !expPage.Expired || expPage.FunctionalState != FunctionalJobStateExpired || len(expPage.Rows) != 0 {
		t.Fatalf("expired results must fail closed: page=%#v err=%v", expPage, expErr)
	}

	// OPEN-013 & OPEN-014 Case Result Link preparation:
	// 1. Fails closed when Class2PolicyPort is nil or denies, or TelemetryReadPolicy is nil!
	linkPol := NewCanonicalTelemetryReadPolicy()
	linkPol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	linkPol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	linkReq := CaseResultLinkRequest{
		Policy: linkPol, ExecutionStore: execStore, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"src-edr"}, Permissions: perms,
		ActorRef: "analyst-1", JobID: doneJob.ID, CaseRef: "case-101",
		SelectedEventRefs: []string{"ev-edr-1"}, Rationale: "Corroborates suspicious login",
		CorrelationID: "corr-link-1",
	}
	if _, err := PrepareCaseResultLink(ctx, jobStore, nil, linkReq); !errors.Is(err, ErrPolicyRequired) {
		t.Fatalf("nil OPEN-013 policy must fail closed, got %v", err)
	}
	if _, err := PrepareCaseResultLink(ctx, jobStore, stubClass2Policy{allow: false}, linkReq); !errors.Is(err, ErrPolicyRequired) {
		t.Fatalf("denied OPEN-013 policy must fail closed, got %v", err)
	}
	// 2. Rejects revoked source (via TelemetryReadPolicy), non-member event, or raw secret rationale!
	revokedPol := NewCanonicalTelemetryReadPolicy()
	revokedPol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	revokedPol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-cloud")
	revokedSrcReq := linkReq
	revokedSrcReq.Policy = revokedPol
	revokedSrcReq.AuthorizedSources = []string{"src-cloud"}
	if _, err := PrepareCaseResultLink(ctx, jobStore, stubClass2Policy{allow: true}, revokedSrcReq); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("revoked source link must fail unauthorized, got %v", err)
	}
	nonMemberReq := linkReq
	nonMemberReq.SelectedEventRefs = []string{"ev-dev-1"}
	if _, err := PrepareCaseResultLink(ctx, jobStore, stubClass2Policy{allow: true}, nonMemberReq); !errors.Is(err, ErrTelemetryEventNotFound) {
		t.Fatalf("non-member event link must fail not found, got %v", err)
	}
	secretReq := linkReq
	secretReq.Rationale = "leaked " + "gh" + "p_syntheticSecret123456"
	if _, err := PrepareCaseResultLink(ctx, jobStore, stubClass2Policy{allow: true}, secretReq); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("raw secret rationale must fail, got %v", err)
	}
	// 3. Authorized link produces CaseResultLinkDraft with EventMutated=false & AutoCreated*=false!
	draft, err := PrepareCaseResultLink(ctx, jobStore, stubClass2Policy{allow: true}, linkReq)
	if err != nil || draft.CaseRef != "case-101" || len(draft.SelectedResults) != 1 || draft.EventMutated || draft.AutoCreatedArtifact || draft.AutoCreatedEvidence {
		t.Fatalf("valid CaseResultLinkDraft mismatch: %#v err=%v", draft, err)
	}

	// Restore src-cloud -> Retry creates new job/run and completes cleanly (Parcours E)!
	if err := telStore.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		Available: true, CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	retryJob, err := coord.Retry(ctx, "tenant-a", doneJob.ID, audit)
	if err != nil {
		t.Fatal(err)
	}
	doneRetry, err := coord.Execute(ctx, "tenant-a", retryJob.ID, audit)
	if err != nil || doneRetry.State != JobCompleted || len(doneRetry.ResultRefs) != 3 {
		t.Fatalf("retry after source recovery must complete with 3 hits, got state=%s refs=%v err=%v", doneRetry.State, doneRetry.ResultRefs, err)
	}

	// Durable disk reopen verification for BOTH FileTelemetryEventStore & FileQueryExecutionStore!
	reopenedTel, err := NewFileTelemetryEventStore(telPath)
	if err != nil {
		t.Fatalf("reopen FileTelemetryEventStore failed: %v", err)
	}
	if ev, err := reopenedTel.GetEvent(ctx, "tenant-a", "env-prod", "src-edr", "ev-edr-1"); err != nil || ev.EventRef != "ev-edr-1" {
		t.Fatalf("reopened telemetry missing event: %#v err=%v", ev, err)
	}
	reopenedExec, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatalf("reopen FileQueryExecutionStore failed: %v", err)
	}
	if list, err := reopenedExec.ListExecutions(ctx, "tenant-a"); err != nil || len(list) != 2 {
		t.Fatalf("reopened execution store mismatch: len=%d err=%v", len(list), err)
	}

	// Negative & edge coverage: corrupt/empty/oversized snapshots, canceled ctx, predicate operators (!=, plain text, enrichment), concurrency under -race!
	for _, bad := range []struct {
		name string
		body string
	}{
		{"empty.json", ""},
		{"badjson.json", "{bad"},
		{"badver.json", `{"schema_version":99}`},
		{"trailing.json", `{"schema_version":1,"events":[]}{"extra":1}`},
		{"dupevent.json", `{"schema_version":1,"events":[{"event_ref":"e1","tenant_ref":"t1","environment_ref":"p","source":"s1","occurred_at":"2026-12-17T10:00:00Z","ingested_at":"2026-12-17T10:00:00Z"},{"event_ref":"e1","tenant_ref":"t1","environment_ref":"p","source":"s1","occurred_at":"2026-12-17T10:00:00Z","ingested_at":"2026-12-17T10:00:00Z"}]}`},
		{"badevent.json", `{"schema_version":1,"events":[{"event_ref":"*","tenant_ref":"t1","environment_ref":"p","source":"s1","occurred_at":"2026-12-17T10:00:00Z","ingested_at":"2026-12-17T10:00:00Z"}]}`},
	} {
		p := filepath.Join(tmp, "tel-"+bad.name)
		_ = os.WriteFile(p, []byte(bad.body), 0o600)
		if _, err := NewFileTelemetryEventStore(p); err == nil {
			t.Fatalf("corrupt telemetry snapshot %s must fail closed", bad.name)
		}
	}
	for _, bad := range []struct {
		name string
		body string
	}{
		{"empty.json", ""},
		{"badjson.json", "{bad"},
		{"badver.json", `{"schema_version":99}`},
		{"trailing.json", `{"schema_version":1,"records":[]}{"extra":1}`},
		{"badrec.json", `{"schema_version":1,"records":[{"run_id":""}]}`},
	} {
		p := filepath.Join(tmp, "exec-"+bad.name)
		_ = os.WriteFile(p, []byte(bad.body), 0o600)
		if _, err := NewFileQueryExecutionStore(p); err == nil {
			t.Fatalf("corrupt exec snapshot %s must fail closed", bad.name)
		}
	}
	if _, err := NewFileTelemetryEventStore("relative.json"); err == nil {
		t.Fatal("relative telemetry path must fail")
	}
	if _, err := NewFileQueryExecutionStore("relative.json"); err == nil {
		t.Fatal("relative exec path must fail")
	}
	if err := telStore.PutEvent(canceledCtx, events[0]); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled PutEvent")
	}
	if _, err := telStore.GetEvent(canceledCtx, "tenant-a", "env-prod", "src-edr", "ev-edr-1"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled GetEvent")
	}
	if _, err := telStore.QueryEvents(canceledCtx, "tenant-a", "env-prod", []string{"src-edr"}, now.Add(-time.Hour), now); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled QueryEvents")
	}
	if err := telStore.SetSourceFreshness(canceledCtx, SourceFreshness{TenantRef: "tenant-a", Source: "src-edr", Available: true, CheckedAt: now}); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled SetSourceFreshness")
	}
	if _, _, err := telStore.GetSourceFreshness(canceledCtx, "tenant-a", "env-prod", "src-edr"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled GetSourceFreshness")
	}
	if _, err := execStore.GetExecution(canceledCtx, "tenant-a", doneJob.RunID); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled GetExecution")
	}
	if _, err := execStore.ListExecutions(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled ListExecutions")
	}
	// Plain text, !=, enrichment field, and secret rejection in backend Execute!
	if _, err := backend.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"src-edr"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "country=FR AND action!=exec",
	}); err != nil {
		t.Fatalf("enrichment & != predicate failed: %v", err)
	}
	if _, err := backend.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"src-edr"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "wkst-01",
	}); err != nil {
		t.Fatalf("plain text search failed: %v", err)
	}
	if _, err := backend.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"src-edr"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "password=" + "syntheticPass99",
	}); !errors.Is(err, ErrSecretMaterialDetected) {
		t.Fatalf("secret query must fail ErrSecretMaterialDetected, got %v", err)
	}
	// Concurrent readers under -race!
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = QueryAuthorizedResults(ctx, jobStore, execStore, telStore, now.Add(time.Minute), ResultQueryRequest{
				Policy: readPolWithRaw, ActorRef: "analyst-1",
				TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
				EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
				AuthorizedSources: []string{"src-edr"}, Permissions: perms, JobID: doneJob.ID,
			})
		}()
	}
	wg.Wait()
}

func TestPhase3EventSearchEngineNegativeAndBoundaryMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// Nil receiver, nil context, invalid record & freshness validation, oversized persist rollback!
	var nilTel *InMemoryTelemetryEventStore
	var nilExec *InMemoryQueryExecutionStore
	var nilBack *DeterministicQueryBackend
	if err := nilTel.PutEvent(ctx, TelemetryRecord{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil tel PutEvent")
	}
	if _, err := nilTel.GetEvent(ctx, "t", "e", "s", "r"); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil tel GetEvent")
	}
	if _, err := nilTel.QueryEvents(ctx, "t", "e", []string{"s"}, now, now.Add(time.Minute)); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil tel QueryEvents")
	}
	if err := nilTel.SetSourceFreshness(ctx, SourceFreshness{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil tel SetSourceFreshness")
	}
	if _, _, err := nilTel.GetSourceFreshness(ctx, "t", "e", "s"); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil tel GetSourceFreshness")
	}
	if err := nilExec.SaveExecution(ctx, QueryExecutionRecord{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil exec SaveExecution")
	}
	if _, err := nilExec.GetExecution(ctx, "t", "r"); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil exec GetExecution")
	}
	if _, err := nilExec.ListExecutions(ctx, "t"); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil exec ListExecutions")
	}
	if nilBack.ExecutionStore() != nil {
		t.Fatal("nil backend ExecutionStore")
	}
	if _, err := nilBack.Execute(ctx, BackendRequest{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil backend Execute")
	}
	if _, err := NewDeterministicQueryBackend(nil, nil); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("NewDeterministicQueryBackend nil events")
	}

	ft, err := NewFileTelemetryEventStore(filepath.Join(tmp, "ft.json"))
	if err != nil {
		t.Fatal(err)
	}
	fe, err := NewFileQueryExecutionStore(filepath.Join(tmp, "fe.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Nil contexts on all store methods.
	var nilCtx context.Context
	if err := ft.PutEvent(nilCtx, TelemetryRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx PutEvent")
	}
	if _, err := ft.GetEvent(nilCtx, "t", "e", "s", "r"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx GetEvent")
	}
	if _, err := ft.QueryEvents(nilCtx, "t", "e", []string{"s"}, now, now.Add(time.Minute)); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx QueryEvents")
	}
	if err := ft.SetSourceFreshness(nilCtx, SourceFreshness{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx SetSourceFreshness")
	}
	if _, _, err := ft.GetSourceFreshness(nilCtx, "t", "e", "s"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx GetSourceFreshness")
	}
	if err := fe.SaveExecution(nilCtx, QueryExecutionRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx SaveExecution")
	}
	if _, err := fe.GetExecution(nilCtx, "t", "r"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx GetExecution")
	}
	if _, err := fe.ListExecutions(nilCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx ListExecutions")
	}

	// Validation matrix for TelemetryRecord & SourceFreshness!
	for _, badRec := range []TelemetryRecord{
		{TenantRef: "*", EnvironmentRef: "p", Source: "s", EventRef: "e", OccurredAt: now, IngestedAt: now},
		{TenantRef: "t", EnvironmentRef: "*", Source: "s", EventRef: "e", OccurredAt: now, IngestedAt: now},
		{TenantRef: "t", EnvironmentRef: "p", Source: "*", EventRef: "e", OccurredAt: now, IngestedAt: now},
		{TenantRef: "t", EnvironmentRef: "p", Source: "s", EventRef: "*", OccurredAt: now, IngestedAt: now},
		{TenantRef: "t", EnvironmentRef: "p", Source: "s", EventRef: "e"},
		{TenantRef: "t", EnvironmentRef: "p", Source: "s", EventRef: "e", OccurredAt: now, IngestedAt: now, Enrichments: []TelemetryEnrichment{{Producer: ""}}},
	} {
		if err := ft.PutEvent(ctx, badRec); err == nil {
			t.Fatalf("bad TelemetryRecord must fail: %#v", badRec)
		}
	}
	for _, badFr := range []SourceFreshness{
		{TenantRef: "*", Source: "s", Available: true, CheckedAt: now},
		{TenantRef: "t", EnvironmentRef: "*", Source: "s", Available: true, CheckedAt: now},
		{TenantRef: "t", Source: "*", Available: true, CheckedAt: now},
		{TenantRef: "t", Source: "s", Available: true},
		{TenantRef: "t", Source: "s", Available: false, CheckedAt: now, FailureCode: ""},
	} {
		if err := ft.SetSourceFreshness(ctx, badFr); err == nil {
			t.Fatalf("bad SourceFreshness must fail: %#v", badFr)
		}
	}
	if _, err := ft.GetEvent(ctx, "*", "e", "s", "r"); !errors.Is(err, ErrTelemetryEventNotFound) {
		t.Fatal("wildcard GetEvent")
	}
	if _, err := ft.GetEvent(ctx, "t", "e", "s", "missing"); !errors.Is(err, ErrTelemetryEventNotFound) {
		t.Fatal("missing GetEvent")
	}
	if _, err := ft.QueryEvents(ctx, "*", "e", []string{"s"}, now, now.Add(time.Minute)); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatal("wildcard QueryEvents")
	}
	if _, err := ft.QueryEvents(ctx, "t", "e", []string{"*"}, now, now.Add(time.Minute)); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatal("wildcard source QueryEvents")
	}

	// Tenant-level freshness fallback + multi-tenant sorting + oversized persist rollback!
	_ = ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-b", Source: "s1", Available: true, CheckedAt: now})
	_ = ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", Source: "s1", Available: true, CheckedAt: now, ExpiresAt: now.Add(-time.Minute)})
	if fr, ok, err := ft.GetSourceFreshness(ctx, "tenant-a", "env-prod", "s1"); err != nil || !ok || fr.Source != "s1" {
		t.Fatalf("tenant fallback freshness failed: %#v ok=%v err=%v", fr, ok, err)
	}
	_ = ft.PutEvent(ctx, TelemetryRecord{
		EventRef: "e-b", TenantRef: "tenant-b", EnvironmentRef: "env-prod", Source: "s1",
		DataSourceRef: "ds1", ParserRef: "p1", OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"k": "v"},
	})
	_ = ft.PutEvent(ctx, TelemetryRecord{
		EventRef: "e-a2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s2",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now, SourceFields: map[string]string{"k": "v"},
	})
	_ = ft.PutEvent(ctx, TelemetryRecord{
		EventRef: "e-a1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s1",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now,
		Enrichments: []TelemetryEnrichment{{Producer: "p", Version: "1", Freshness: "fresh", Values: map[string]string{"enr": "hit"}}},
	})
	// Oversized persist rollback on both PutEvent & SetSourceFreshness!
	ft.maxBytes = 16
	if err := ft.PutEvent(ctx, TelemetryRecord{EventRef: "e-over", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s1", OccurredAt: now, IngestedAt: now}); err == nil {
		t.Fatal("oversized PutEvent must fail and roll back")
	}
	if err := ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", Source: "s1", Available: false, CheckedAt: now, FailureCode: "down"}); err == nil {
		t.Fatal("oversized SetSourceFreshness update must fail and roll back")
	}
	if err := ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", Source: "s-new", Available: true, CheckedAt: now}); err == nil {
		t.Fatal("oversized SetSourceFreshness insert must fail and roll back")
	}
	ft.maxBytes = maxSnapshotBytes

	// Execution store duplicate, missing, invalid, multi-tenant sort, oversized rollback!
	validExec := QueryExecutionRecord{
		JobID: "job-comp-clamp", RunID: "run-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryText: "k=v",
		QueryVersion: "v1", CorrelationID: "c1", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		RequestedSources: []string{"s1"}, CompletedSources: []string{"s1"},
		ResultRefs: []ResultReference{{Source: "s1", Ref: "e-a1"}},
		ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := fe.SaveExecution(ctx, QueryExecutionRecord{}); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatal("invalid execution record")
	}
	if err := fe.SaveExecution(ctx, validExec); err != nil {
		t.Fatal(err)
	}
	if err := fe.SaveExecution(ctx, validExec); !errors.Is(err, ErrJobAlreadyExists) {
		t.Fatal("duplicate SaveExecution")
	}
	validExec2 := validExec
	validExec2.TenantRef = "tenant-b"
	validExec2.RunID = "run-2"
	_ = fe.SaveExecution(ctx, validExec2)
	if _, err := fe.GetExecution(ctx, "*", "run-1"); !errors.Is(err, ErrExecutionNotFound) {
		t.Fatal("wildcard GetExecution")
	}
	if _, err := fe.GetExecution(ctx, "tenant-a", "missing"); !errors.Is(err, ErrExecutionNotFound) {
		t.Fatal("missing GetExecution")
	}
	if _, err := fe.ListExecutions(ctx, "*"); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatal("wildcard ListExecutions")
	}
	fe.maxBytes = 16
	validExec3 := validExec
	validExec3.RunID = "run-over"
	if err := fe.SaveExecution(ctx, validExec3); err == nil {
		t.Fatal("oversized SaveExecution must fail and roll back")
	}
	fe.maxBytes = maxSnapshotBytes

	// Backend Execute negative paths & predicate helpers (source, event_ref, data_source, parser, missing field, quotes/escaped)!
	b, _ := NewDeterministicQueryBackend(ft, fe)
	b.WithClock(func() time.Time { return now })
	if _, err := b.Execute(nilCtx, BackendRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Execute")
	}
	if _, err := b.Execute(ctx, BackendRequest{TenantRef: "*"}); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatal("invalid BackendRequest")
	}
	if _, err := b.Execute(ctx, BackendRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"s1"}, TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "   "}); !errors.Is(err, ErrInvalidPredicate) {
		t.Fatal("empty predicate Execute")
	}
	if _, err := b.Execute(ctx, BackendRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"s1"}, TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: `((source=s1 AND event_ref=e-a1) OR data_source=ds1 OR parser=p1 OR "enr")`}); err != nil {
		t.Fatalf("multi-field predicate failed: %v", err)
	}
	if _, err := b.Execute(ctx, BackendRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"s1"}, TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: `(a="x\"y") AND (b='z')`}); err != nil {
		t.Fatalf("escaped quotes predicate failed: %v", err)
	}
	if _, err := ParseQuery("(a) OR (b)"); err != nil {
		t.Fatalf("ParseQuery failed on (a) OR (b): %v", err)
	}

	// QueryAuthorizedResults & PrepareCaseResultLink full negative matrix!
	js := NewInMemorySearchJobStore()
	if _, err := QueryAuthorizedResults(nilCtx, js, fe, ft, now, ResultQueryRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx QueryAuthorizedResults")
	}
	if _, err := QueryAuthorizedResults(ctx, nil, fe, ft, now, ResultQueryRequest{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil store QueryAuthorizedResults")
	}
	for _, badReq := range []ResultQueryRequest{
		{TenantRef: "*", AuthorizedTenants: []string{"tenant-a"}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "*", AuthorizedEnvironments: []string{"env-prod"}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: []string{PermissionSearchJobRead}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: []string{PermissionSearchJobRead, PermissionTelemetryRead}, AuthorizedSources: []string{"*"}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: []string{PermissionSearchJobRead, PermissionTelemetryRead}, AuthorizedSources: []string{"s1"}, JobID: "missing"},
	} {
		if _, err := QueryAuthorizedResults(ctx, js, fe, ft, now, badReq); err == nil {
			t.Fatalf("bad ResultQueryRequest must fail: %#v", badReq)
		}
	}
	// Queued job cannot query results or prepare case link; limit > 500 & offset < 0 clamped!
	qJob := SearchJob{
		ID: "job-q1", RunID: "run-1", State: JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"s1"}, QueryText: "k=v", CorrelationID: "c1", QueryVersion: "v1"},
	}
	_ = js.Create(ctx, qJob)
	perms := []string{PermissionSearchJobRead, PermissionTelemetryRead, PermissionCaseManage}
	negPol := NewCanonicalTelemetryReadPolicy()
	negPol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	negPol.GrantSource("analyst-1", "tenant-a", "env-prod", "s1")
	negPol.GrantScope("analyst-1", "tenant-a", "env-staging", true, true, false, true, true)
	negPol.GrantSource("analyst-1", "tenant-a", "env-staging", "s1")
	if _, err := QueryAuthorizedResults(ctx, js, fe, ft, now, ResultQueryRequest{
		Policy: negPol, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"s1"}, Permissions: perms, JobID: "job-q1",
	}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("queued job QueryAuthorizedResults must fail ErrIllegalTransition, got %v", err)
	}
	if _, err := PrepareCaseResultLink(nilCtx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx PrepareCaseResultLink")
	}
	if _, err := PrepareCaseResultLink(ctx, nil, stubClass2Policy{allow: true}, CaseResultLinkRequest{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil store PrepareCaseResultLink")
	}
	for _, badL := range []CaseResultLinkRequest{
		{TenantRef: "*"},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "*"},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: perms, AuthorizedSources: []string{"*"}},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "*"},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1", Rationale: "ok"},
		{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}, Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1", Rationale: "ok", SelectedEventRefs: []string{"e1"}, JobID: "job-q1"},
	} {
		if _, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, badL); err == nil {
			t.Fatalf("bad CaseResultLinkRequest must fail: %#v", badL)
		}
	}

	// Non-regular snapshot target (directory) fails closed on read & write!
	dirTarget := filepath.Join(tmp, "dir-snap")
	_ = os.MkdirAll(filepath.Join(dirTarget, "sub"), 0o700)
	if _, _, err := readBoundedRegularSnapshot(dirTarget, maxSnapshotBytes); err == nil {
		t.Fatal("reading directory snapshot must fail")
	}
	if err := writeBoundedRegularSnapshot(dirTarget, ".tmp-*", map[string]int{"a": 1}, maxSnapshotBytes); err == nil {
		t.Fatal("writing onto directory snapshot must fail")
	}

	// Additional deterministic coverage for NewDeterministicQueryBackend defaults, cancelled ctx,
	// freshness defaults/unavailable code fallback, != and ~ and text predicates, and PrepareCaseResultLink edges!
	bDef, err := NewDeterministicQueryBackend(ft, nil)
	if err != nil || bDef.ExecutionStore() == nil {
		t.Fatalf("NewDeterministicQueryBackend default exec store failed: %v", err)
	}
	var nilBackend *DeterministicQueryBackend
	if nilBackend.ExecutionStore() != nil {
		t.Fatal("nil backend ExecutionStore must return nil")
	}
	if _, err := nilBackend.Execute(ctx, BackendRequest{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatal("nil backend Execute must fail ErrInvalidStore")
	}
	bDef.WithResultTTL(30 * time.Minute)
	bDef.resultTTL = 0 // triggers fallback TTL branch on Execute
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, err := bDef.Execute(canceledCtx, BackendRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled Execute must fail context.Canceled")
	}
	if _, err := QueryAuthorizedResults(canceledCtx, js, fe, ft, now, ResultQueryRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled QueryAuthorizedResults must fail context.Canceled")
	}
	if _, err := PrepareCaseResultLink(canceledCtx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled PrepareCaseResultLink must fail context.Canceled")
	}
	// SetSourceFreshness rejects Available=false without FailureCode; simulate defensive fallback via valid record + second down source.
	if err := ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s-down-nocode", Available: false, CheckedAt: now}); err == nil {
		t.Fatal("SetSourceFreshness must reject unavailable source without FailureCode")
	}
	if err := ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s-down-b", Available: false, FailureCode: "unreachable", CheckedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := ft.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s-down-a", Available: false, FailureCode: "timeout", CheckedAt: now}); err != nil {
		t.Fatal(err)
	}
	resMulti, err := bDef.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources:   []string{"s-down-b", "s-down-a", "s2", "s1"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		QueryText: `k!=other AND enr~hit`, RunID: "run-def-1", QueryVersion: "v1", CorrelationID: "corr-def-1",
	})
	if err != nil || len(resMulti.FailedSources) != 2 || resMulti.FailedSources[0].Source != "s-down-a" || resMulti.FailedSources[1].Source != "s-down-b" {
		t.Fatalf("unexpected Execute multi-source result: %#v err=%v", resMulti, err)
	}
	// Free-text match on event_ref, source, source fields, enrichment values, and non-matching text + unknown operator!
	if !matchSinglePredicate(TelemetryRecord{EventRef: "ev-needle"}, simplePredicate{op: "text", value: "needle"}) {
		t.Fatal("text match on EventRef failed")
	}
	if !matchSinglePredicate(TelemetryRecord{SourceFields: map[string]string{"host": "wkst-99"}}, simplePredicate{op: "text", value: "wkst"}) {
		t.Fatal("text match on SourceFields failed")
	}
	if !matchSinglePredicate(TelemetryRecord{Enrichments: []TelemetryEnrichment{{Values: map[string]string{"geo": "paris"}}}}, simplePredicate{op: "text", value: "paris"}) {
		t.Fatal("text match on Enrichments failed")
	}
	if matchSinglePredicate(TelemetryRecord{EventRef: "ev-1"}, simplePredicate{op: "text", value: "absent"}) {
		t.Fatal("non-matching text predicate should return false")
	}
	if matchSinglePredicate(TelemetryRecord{EventRef: "ev-1"}, simplePredicate{field: "unknown_f", op: "??", value: "x"}) {
		t.Fatal("unknown operator should return false")
	}
	if extractSafeFieldValue(TelemetryRecord{SourceFields: map[string]string{"sf": "sv"}}, "sf") != "sv" {
		t.Fatal("extractSafeFieldValue SourceFields failed")
	}
	if extractSafeFieldValue(TelemetryRecord{Enrichments: []TelemetryEnrichment{{Values: map[string]string{"ef": "ev"}}}}, "ef") != "ev" {
		t.Fatal("extractSafeFieldValue Enrichments failed")
	}
	if extractSafeFieldValue(TelemetryRecord{}, "missing_field") != "" {
		t.Fatal("extractSafeFieldValue missing field should return empty")
	}
	if _, err := parseDialectNeutralExpr("a=1 AND ()"); !errors.Is(err, ErrInvalidPredicate) {
		t.Fatalf("empty parenthesized AND clause should fail ErrInvalidPredicate, got %v", err)
	}

	// L2 Round 1 Regressions: P1-6 (recursive parenthesized OR, quoted parens, unescaped quotes),
	// P2-1 (duplicate req.Sources dedup), P2-2 (cross-source EventRef non-shadowing in PrepareCaseResultLink)!
	_ = ft.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-l2-or", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s1",
		OccurredAt: now.Add(-4 * time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"host": "wkst-02", "action": "login", "note": `a)b`, "quoted": `x"y`},
	})
	_ = ft.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-l2-or2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s1",
		OccurredAt: now.Add(-3 * time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"host": "wkst-03", "action": "logout"},
	})
	resNestedOr, err := bDef.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources:   []string{"s1", "s1"}, // P2-1 duplicate source dedup!
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		QueryText: `action=login AND (host=wkst-01 OR host=wkst-02)`,
		RunID:     "run-l2-p1-6", QueryVersion: "v1", CorrelationID: "corr-l2-p1-6",
	})
	if err != nil || len(resNestedOr.CompletedSources) != 1 || len(resNestedOr.ResultRefs) != 1 || resNestedOr.ResultRefs[0].Ref != "ev-l2-or" {
		t.Fatalf("P1-6/P2-1 nested parenthesized OR + source dedup failed: %#v err=%v", resNestedOr, err)
	}
	resQuotedParen, err := bDef.Execute(ctx, BackendRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Sources: []string{"s1"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		QueryText: `(note="a)b") AND (quoted="x\"y")`,
		RunID:     "run-l2-p1-6b", QueryVersion: "v1", CorrelationID: "corr-l2-p1-6b",
	})
	if err != nil || len(resQuotedParen.ResultRefs) != 1 || resQuotedParen.ResultRefs[0].Ref != "ev-l2-or" {
		t.Fatalf("P1-6 quoted paren & escaped quote matching failed: %#v err=%v", resQuotedParen, err)
	}
	if _, err := parseDialectNeutralExpr(strings.Repeat("(b=1 OR ", 35) + "a=1" + strings.Repeat(")", 35)); !errors.Is(err, ErrInvalidPredicate) {
		t.Fatalf("excessive paren depth should fail ErrInvalidPredicate, got %v", err)
	}
	// P2-2: same EventRef emitted by authorized s1 and unauthorized s2 must link s1 without unauthorized overwrite!
	dupEvJob := SearchJob{
		ID: "job-p2-2", RunID: "run-p2-2", State: JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"s1", "s2"}, QueryText: "k=v", CorrelationID: "c1", QueryVersion: "v1"},
	}
	_ = js.Create(ctx, dupEvJob)
	dupEvJob.State = JobRunning
	dupEvJob.Version = 2
	_, _ = js.CompareAndSwap(ctx, 1, dupEvJob)
	dupEvJob.State = JobCompleted
	dupEvJob.Version = 3
	dupEvJob.ResultRefs = []ResultReference{{Source: "s1", Ref: "ev-shared-id"}, {Source: "s2", Ref: "ev-shared-id"}}
	_, _ = js.CompareAndSwap(ctx, 2, dupEvJob)
	_ = fe.SaveExecution(ctx, QueryExecutionRecord{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: "job-p2-2", RunID: "run-p2-2",
		QueryText: "k=v", QueryVersion: "v1", CorrelationID: "c1",
		TimeStart: now.Add(-time.Hour), TimeEnd: now, ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
		RequestedSources: []string{"s1", "s2"}, CompletedSources: []string{"s1", "s2"},
		ResultRefs: dupEvJob.ResultRefs,
	})
	p22Pol := NewCanonicalTelemetryReadPolicy()
	p22Pol.GrantScope("a1", "tenant-a", "env-prod", true, true, false, true, true)
	p22Pol.GrantSource("a1", "tenant-a", "env-prod", "s1")
	linkP22, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: p22Pol, ExecutionStore: fe, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1",
		Rationale: "P2-2 authorized source not shadowed by unauthorized source", SelectedEventRefs: []string{"ev-shared-id"}, JobID: "job-p2-2",
	})
	if err != nil || len(linkP22.SelectedResults) != 1 || linkP22.SelectedResults[0].Source != "s1" {
		t.Fatalf("P2-2 cross-source EventRef collision failed: %#v err=%v", linkP22, err)
	}
	// QueryAuthorizedResults: job env mismatch, missing execution record, and oversized Limit / negative Offset clamping!
	compJob := SearchJob{
		ID: "job-comp-noexec", RunID: "run-nonexistent", State: JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"s1"}, QueryText: "k=v", CorrelationID: "c1", QueryVersion: "v1"},
	}
	if err := js.Create(ctx, compJob); err != nil {
		t.Fatalf("create compJob failed: %v", err)
	}
	compJob.State = JobRunning
	compJob.Version = 2
	if _, err := js.CompareAndSwap(ctx, 1, compJob); err != nil {
		t.Fatalf("running compJob failed: %v", err)
	}
	compJob.State = JobCompleted
	compJob.Version = 3
	compJob.ResultRefs = []ResultReference{{Source: "s1", Ref: "e-a1"}}
	if _, err := js.CompareAndSwap(ctx, 2, compJob); err != nil {
		t.Fatalf("completed compJob failed: %v", err)
	}
	if _, err := QueryAuthorizedResults(ctx, js, fe, ft, now, ResultQueryRequest{
		Policy: negPol, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-staging", AuthorizedEnvironments: []string{"env-staging"},
		AuthorizedSources: []string{"s1"}, Permissions: perms, JobID: "job-comp-noexec",
	}); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("env mismatch QueryAuthorizedResults must fail uniform ErrJobNotFound (anti-oracle), got %v", err)
	}
	// Missing execution record fails closed with ErrExecutionNotFound; existing execution record exercises limit/offset clamping!
	if _, err := QueryAuthorizedResults(ctx, js, fe, ft, now, ResultQueryRequest{
		Policy: negPol, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"s1"}, Permissions: perms, JobID: "job-comp-noexec", Offset: -5, Limit: 9999,
	}); !errors.Is(err, ErrExecutionNotFound) {
		t.Fatalf("missing execution record must fail ErrExecutionNotFound, got %v", err)
	}
	compJob2 := SearchJob{
		ID: "job-comp-clamp", RunID: "run-1", State: JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"s1"}, QueryText: "k=v", CorrelationID: "c1", QueryVersion: "v1"},
	}
	if err := js.Create(ctx, compJob2); err != nil {
		t.Fatal(err)
	}
	compJob2.State = JobRunning
	compJob2.Version = 2
	_, _ = js.CompareAndSwap(ctx, 1, compJob2)
	compJob2.State = JobCompleted
	compJob2.Version = 3
	compJob2.ResultRefs = []ResultReference{{Source: "s1", Ref: "e-a1"}}
	_, _ = js.CompareAndSwap(ctx, 2, compJob2)
	pageClamp, err := QueryAuthorizedResults(ctx, js, fe, ft, now, ResultQueryRequest{
		Policy: negPol, ActorRef: "analyst-1",
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"s1"}, Permissions: perms, JobID: "job-comp-clamp", Offset: -5, Limit: 9999,
	})
	if err != nil || pageClamp.Offset != 0 || pageClamp.Limit != 500 {
		t.Fatalf("limit/offset clamping failed: %#v err=%v", pageClamp, err)
	}
	// PrepareCaseResultLink: policy denial, invalid secret rationale, unattached event ref, and env mismatch!
	if _, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: false}, CaseResultLinkRequest{
		Policy: p22Pol, ExecutionStore: fe, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1", Rationale: "ok", SelectedEventRefs: []string{"e-a1"}, JobID: "job-comp-clamp",
	}); !errors.Is(err, ErrPolicyRequired) {
		t.Fatalf("policy denial must fail ErrPolicyRequired, got %v", err)
	}
	if _, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: p22Pol, ExecutionStore: fe, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1", Rationale: "password=" + "syntheticPass123", SelectedEventRefs: []string{"e-a1"}, JobID: "job-comp-clamp",
	}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("secret rationale must fail ErrInvalidAuditContext, got %v", err)
	}
	if _, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: p22Pol, ExecutionStore: fe, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, AuthorizedSources: []string{"s1"}, ActorRef: "a1", CaseRef: "c1", CorrelationID: "corr1", Rationale: "ok", SelectedEventRefs: []string{"not-in-job"}, JobID: "job-comp-clamp",
	}); !errors.Is(err, ErrTelemetryEventNotFound) {
		t.Fatalf("unattached event ref must fail ErrTelemetryEventNotFound, got %v", err)
	}
}
