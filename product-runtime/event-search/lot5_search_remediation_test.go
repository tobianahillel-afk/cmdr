package eventsearch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// faultInjectingTelemetryStore wraps InMemoryTelemetryEventStore so tests can deterministically
// inject per-source freshness read errors, per-source QueryEvents errors, and per-event GetEvent errors.
type faultInjectingTelemetryStore struct {
	*InMemoryTelemetryEventStore
	mu            sync.Mutex
	freshnessErr  map[string]error
	queryErr      map[string]error
	getEventErr   map[ResultReference]error
	corruptReturn map[ResultReference]TelemetryRecord
}

func newFaultTelemetryStore() *faultInjectingTelemetryStore {
	return &faultInjectingTelemetryStore{
		InMemoryTelemetryEventStore: NewInMemoryTelemetryEventStore(),
		freshnessErr:                make(map[string]error),
		queryErr:                    make(map[string]error),
		getEventErr:                 make(map[ResultReference]error),
		corruptReturn:               make(map[ResultReference]TelemetryRecord),
	}
}

func (f *faultInjectingTelemetryStore) GetSourceFreshness(ctx context.Context, tenantRef, envRef, source string) (SourceFreshness, bool, error) {
	f.mu.Lock()
	err := f.freshnessErr[source]
	f.mu.Unlock()
	if err != nil {
		return SourceFreshness{}, false, err
	}
	return f.InMemoryTelemetryEventStore.GetSourceFreshness(ctx, tenantRef, envRef, source)
}

func (f *faultInjectingTelemetryStore) QueryEvents(ctx context.Context, tenantRef, envRef string, sources []string, start, end time.Time) ([]TelemetryRecord, error) {
	f.mu.Lock()
	for _, s := range sources {
		if err := f.queryErr[s]; err != nil {
			f.mu.Unlock()
			return nil, err
		}
	}
	f.mu.Unlock()
	return f.InMemoryTelemetryEventStore.QueryEvents(ctx, tenantRef, envRef, sources, start, end)
}

func (f *faultInjectingTelemetryStore) GetEvent(ctx context.Context, tenantRef, envRef, source, eventRef string) (TelemetryRecord, error) {
	key := ResultReference{Source: source, Ref: eventRef}
	f.mu.Lock()
	err := f.getEventErr[key]
	corrupt, hasCorrupt := f.corruptReturn[key]
	f.mu.Unlock()
	if err != nil {
		return TelemetryRecord{}, err
	}
	if hasCorrupt {
		return corrupt, nil
	}
	return f.InMemoryTelemetryEventStore.GetEvent(ctx, tenantRef, envRef, source, eventRef)
}

type failingReadPolicy struct {
	err error
}

func (p failingReadPolicy) EvaluateTelemetryRead(_ context.Context, _ TelemetryReadRequest) (TelemetryReadDecision, error) {
	return TelemetryReadDecision{}, p.err
}

type eventDenyPolicy struct {
	base    *CanonicalTelemetryReadPolicy
	denyRef ResultReference
	errRef  ResultReference
	errVal  error
}

func (p eventDenyPolicy) EvaluateTelemetryRead(ctx context.Context, req TelemetryReadRequest) (TelemetryReadDecision, error) {
	key := ResultReference{Source: req.Source, Ref: req.EventRef}
	if p.errVal != nil && p.errRef.Ref != "" && key == p.errRef {
		return TelemetryReadDecision{}, p.errVal
	}
	if p.denyRef.Ref != "" && key == p.denyRef {
		return TelemetryReadDecision{Allowed: false, SearchJobReadAllowed: true, TelemetryReadAllowed: false}, nil
	}
	return p.base.EvaluateTelemetryRead(ctx, req)
}

// TestLot5_INV_S01_CanonicalTelemetryReadPolicyAndRedaction proves that QueryAuthorizedResults
// NEVER trusts caller-supplied AuthorizedSources, Permissions, or RawAccessAllowed booleans,
// applies field redaction BEFORE projection and aggregation, and immediately enforces live revocation.
func TestLot5_INV_S01_CanonicalTelemetryReadPolicyAndRedaction(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	tel := NewInMemoryTelemetryEventStore()
	execStore := NewInMemoryQueryExecutionStore()
	jobStore := NewInMemorySearchJobStore()

	if err := tel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-sec-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields:        map[string]string{"host": "wkst-01", "secret_tag": "classified-alpha", "action": "login"},
		NormalizedFields:    map[string]string{"host.name": "wkst-01", "secret_tag": "classified-alpha"},
		MissingFields:       []string{"secret_tag", "other_missing"},
		RawPayload:          []byte(`{"secret_tag":"classified-alpha","raw":true}`),
		RenderedPayload:     []byte(`rendered secret_tag=classified-alpha`),
		RawDerivedSensitive: map[string]string{"raw_cmdline": "curl -u secret"},
		Enrichments:         []TelemetryEnrichment{{Producer: "geo", Version: "1", Freshness: "fresh", Values: map[string]string{"secret_tag": "classified-alpha", "country": "FR"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-sec-2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		OccurredAt: now.Add(-4 * time.Minute), IngestedAt: now.Add(-3 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-02", "action": "login"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = tel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr", Available: true, CheckedAt: now})
	_ = tel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud", Available: true, CheckedAt: now})

	backend, _ := NewDeterministicQueryBackend(tel, execStore)
	backend.WithClock(func() time.Time { return now })
	orch, _ := NewAuthorizedOrchestrator(backend, allowAllOpAuth{})
	coord, _ := NewSearchJobCoordinator(orch, jobStore)

	audit := AuditContext{ActorRef: "analyst-1", Rationale: "INV-S01 policy test"}
	job, err := coord.Create(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		Sources: []string{"src-edr", "src-cloud"}, AuthorizedSources: []string{"src-edr", "src-cloud"},
		Permissions:  []string{PermissionSearchExecute, PermissionQueryRead, PermissionSearchManage, PermissionSearchJobRead, PermissionTelemetryRead},
		QueryPresent: true, QueryValid: true, QueryText: "action=login", RequireQueryText: true,
		CorrelationID: "corr-s01", QueryVersion: "v1",
	}, audit)
	if err != nil {
		t.Fatal(err)
	}
	doneJob, err := coord.Execute(ctx, "tenant-a", job.ID, audit)
	if err != nil || doneJob.State != JobCompleted {
		t.Fatalf("Execute failed: %v %+v", err, doneJob)
	}

	// 1. Nil policy MUST fail closed even if caller passes all flags=true!
	if _, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		AuthorizedSources: []string{"src-edr", "src-cloud"},
		Permissions:       []string{PermissionSearchJobRead, PermissionTelemetryRead},
		JobID:             doneJob.ID, RawAccessAllowed: true, RenderedAccessAllowed: true,
	}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("nil Policy must fail closed with ErrOperationUnauthorized, got %v", err)
	}

	// 2. Canonical policy granting ONLY src-edr with global redaction of secret_tag:
	//    - Caller sends spoofed AuthorizedSources=[src-edr, src-cloud] and RawAccessAllowed=true -> IGNORED!
	//    - src-cloud is NOT returned.
	//    - secret_tag is redacted across Fields, RawPayload, RenderedSummary, MissingFields, Enrichments.
	//    - Aggregating by redacted field secret_tag fails closed with ErrOperationUnauthorized!
	pol := NewCanonicalTelemetryReadPolicy()
	pol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, true, true, true)
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	pol.SetSourceRedactedFields("tenant-a", "env-prod", "src-edr", "secret_tag")

	// Also verify wildcard grants/redactions are rejected and Clone/AuthorizeSource work cleanly.
	pol.GrantScope("*", "tenant-a", "env-prod", true, true, true, true, true)
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "*")
	pol.SetSourceRedactedFields("*", "env-prod", "src-edr", "x")
	if !pol.AuthorizeSource(ctx, "analyst-1", "tenant-a", "env-prod", "src-edr") {
		t.Fatal("AuthorizeSource should allow src-edr")
	}
	if pol.AuthorizeSource(ctx, "analyst-1", "tenant-a", "env-prod", "src-cloud") {
		t.Fatal("AuthorizeSource must deny ungranted src-cloud")
	}
	if pol.AuthorizeSource(nil, "analyst-1", "tenant-a", "env-prod", "src-edr") {
		t.Fatal("AuthorizeSource must fail closed on nil ctx")
	}

	page, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		AuthorizedSources: []string{"src-edr", "src-cloud"}, // Spoofed!
		JobID:             doneJob.ID, RawAccessAllowed: true, RenderedAccessAllowed: true,
		AggregateByField: "action",
	})
	if err != nil {
		t.Fatalf("QueryAuthorizedResults with canonical policy failed: %v", err)
	}
	if len(page.Rows) != 1 || page.Rows[0].Source != "src-edr" || page.Rows[0].TenantRef != "tenant-a" || page.Rows[0].EnvironmentRef != "env-prod" {
		t.Fatalf("expected only authorized src-edr row with tenant/env identity, got %#v", page.Rows)
	}
	if _, leaked := page.Rows[0].Fields["secret_tag"]; leaked {
		t.Fatalf("redacted field leaked into TabularRow.Fields: %#v", page.Rows[0].Fields)
	}
	if page.Rows[0].RawPayload != "" || page.Rows[0].RenderedSummary != "" {
		t.Fatalf("opaque raw/rendered payload leaked while redactions active: %#v", page.Rows[0])
	}
	// Aggregating on redacted field MUST fail closed with ErrOperationUnauthorized!
	if _, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		JobID: doneJob.ID, AggregateByField: "secret_tag",
	}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("aggregating on redacted field must fail ErrOperationUnauthorized, got %v", err)
	}

	// 3. RedactTelemetryRecord deep-scrubs MissingFields, Enrichments, RawDerivedSensitive, and payloads.
	evRaw, _ := tel.GetEvent(ctx, "tenant-a", "env-prod", "src-edr", "ev-sec-1")
	dec, _ := pol.EvaluateTelemetryRead(ctx, TelemetryReadRequest{
		ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
	})
	decCopy := dec.Clone()
	scrubbed := RedactTelemetryRecord(evRaw, decCopy)
	if len(scrubbed.RawPayload) != 0 || len(scrubbed.RenderedPayload) != 0 || len(scrubbed.RawDerivedSensitive) != 0 {
		t.Fatalf("RedactTelemetryRecord failed to suppress payloads/raw-derived when redactions active: %#v", scrubbed)
	}
	for _, mf := range scrubbed.MissingFields {
		if mf == "secret_tag" {
			t.Fatal("RedactTelemetryRecord leaked redacted field into MissingFields")
		}
	}
	if _, ok := scrubbed.Enrichments[0].Values["secret_tag"]; ok {
		t.Fatal("RedactTelemetryRecord leaked redacted field into Enrichments")
	}

	// 4. Live revocation: revoking source or scope immediately hides results / denies access!
	pol.RevokeSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	afterRevoke, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		JobID: doneJob.ID,
	})
	if err != nil || len(afterRevoke.Rows) != 0 {
		t.Fatalf("live source revocation must hide src-edr rows, got err=%v rows=%#v", err, afterRevoke.Rows)
	}
	pol.RevokeScope("analyst-1", "tenant-a", "env-prod")
	if _, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		JobID: doneJob.ID,
	}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("live scope revocation must fail ErrOperationUnauthorized, got %v", err)
	}

	// 5. Nil receiver & invalid scope checks on CanonicalTelemetryReadPolicy.
	var nilPol *CanonicalTelemetryReadPolicy
	if _, err := nilPol.EvaluateTelemetryRead(ctx, TelemetryReadRequest{}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("nil policy EvaluateTelemetryRead must fail, got %v", err)
	}
	if _, err := pol.EvaluateTelemetryRead(nil, TelemetryReadRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx EvaluateTelemetryRead must fail, got %v", err)
	}
	if _, err := QueryAuthorizedResults(ctx, jobStore, execStore, tel, now.Add(time.Minute), ResultQueryRequest{
		Policy: failingReadPolicy{err: errors.New("pdp down")}, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	}); err == nil {
		t.Fatal("failing policy must propagate error")
	}
}

// TestLot5_INV_S02_SourceFreshnessIsolationAndNoFabricatedTimestamps proves:
// - Missing freshness returns FreshnessUnknown with ZERO CheckedAt (never fabricated now!).
// - Per-source GetSourceFreshness or QueryEvents error isolates ONLY that source and preserves healthy sources.
// - Explicit statuses (fresh, stale, unavailable, unknown, read-failed, unauthorized, failed) are tracked cleanly.
func TestLot5_INV_S02_SourceFreshnessIsolationAndNoFabricatedTimestamps(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	faultTel := newFaultTelemetryStore()
	execStore := NewInMemoryQueryExecutionStore()

	// Seed 4 sources:
	// - src-healthy: fresh & returns 1 hit
	// - src-unknown: NO freshness metadata -> FreshnessUnknown, CheckedAt.IsZero() == true, still returns its event!
	// - src-fresh-err: GetSourceFreshness returns storage error -> isolated to src-fresh-err ONLY!
	// - src-query-err: QueryEvents returns error -> isolated to src-query-err ONLY!
	// - src-stale: Available=true, ExpiresAt < now -> FreshnessStale
	for _, s := range []string{"src-healthy", "src-unknown", "src-fresh-err", "src-query-err", "src-stale"} {
		_ = faultTel.PutEvent(ctx, TelemetryRecord{
			EventRef: "ev-" + s, TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: s,
			OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
			SourceFields: map[string]string{"action": "login"},
		})
	}
	_ = faultTel.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-healthy",
		Available: true, CheckedAt: now.Add(-time.Minute), ExpiresAt: now.Add(10 * time.Minute),
	})
	_ = faultTel.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-stale",
		Available: true, CheckedAt: now.Add(-20 * time.Minute), ExpiresAt: now.Add(-5 * time.Minute),
	})
	_ = faultTel.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-query-err",
		Available: true, CheckedAt: now.Add(-time.Minute), ExpiresAt: now.Add(10 * time.Minute),
	})
	faultTel.freshnessErr["src-fresh-err"] = errors.New("freshness backend timeout")
	faultTel.queryErr["src-query-err"] = errors.New("source query shard failed")

	backend, _ := NewDeterministicQueryBackend(faultTel, execStore)
	backend.WithClock(func() time.Time { return now })

	res, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-s02", RunID: "run-s02", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources:   []string{"src-healthy", "src-unknown", "src-fresh-err", "src-query-err", "src-stale"},
		TimeStart: now.Add(-30 * time.Minute), TimeEnd: now,
		QueryText: "action=login", QueryVersion: "v1", CorrelationID: "corr-s02",
	})
	if err != nil {
		t.Fatalf("multi-source partial failure must NOT abort healthy sources, got err=%v", err)
	}
	// Completed: src-healthy, src-stale, src-unknown (3 sources); Failed: src-fresh-err, src-query-err (2 sources)!
	if len(res.CompletedSources) != 3 || len(res.FailedSources) != 2 || len(res.ResultRefs) != 3 {
		t.Fatalf("unexpected source isolation outcome: completed=%v failed=%v refs=%v", res.CompletedSources, res.FailedSources, res.ResultRefs)
	}
	execRec, err := execStore.GetExecution(ctx, "tenant-a", "run-s02")
	if err != nil {
		t.Fatal(err)
	}
	bySrc := map[string]SourceFreshness{}
	for _, fr := range execRec.SourceFreshness {
		bySrc[fr.Source] = fr
	}
	if bySrc["src-healthy"].Status != FreshnessFresh || bySrc["src-healthy"].CheckedAt.IsZero() {
		t.Fatalf("src-healthy status mismatch: %+v", bySrc["src-healthy"])
	}
	if bySrc["src-stale"].Status != FreshnessStale || !bySrc["src-stale"].Stale {
		t.Fatalf("src-stale status mismatch: %+v", bySrc["src-stale"])
	}
	if bySrc["src-unknown"].Status != FreshnessUnknown || !bySrc["src-unknown"].CheckedAt.IsZero() {
		t.Fatalf("src-unknown MUST have FreshnessUnknown and ZERO CheckedAt (no fabricated timestamp!), got %+v", bySrc["src-unknown"])
	}
	if bySrc["src-fresh-err"].Status != FreshnessReadFailed || !bySrc["src-fresh-err"].CheckedAt.IsZero() {
		t.Fatalf("src-fresh-err MUST have FreshnessReadFailed and ZERO CheckedAt, got %+v", bySrc["src-fresh-err"])
	}
	if bySrc["src-query-err"].Status != FreshnessReadFailed {
		t.Fatalf("src-query-err MUST have FreshnessReadFailed, got %+v", bySrc["src-query-err"])
	}

	// Verify context cancellation IS propagated immediately (never swallowed as partial failure).
	faultTel.freshnessErr["src-fresh-err"] = context.Canceled
	if _, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-s02-c", RunID: "run-s02-c", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources: []string{"src-fresh-err"}, TimeStart: now.Add(-30 * time.Minute), TimeEnd: now,
		QueryText: "action=login", QueryVersion: "v1", CorrelationID: "corr-s02-c",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("freshness context.Canceled must propagate immediately, got %v", err)
	}
	// Per-source timeout (ctx still active) isolates src-query-err with Code="context-deadline" cleanly!
	faultTel.freshnessErr["src-fresh-err"] = nil
	faultTel.queryErr["src-query-err"] = context.DeadlineExceeded
	resTimeout, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-s02-d", RunID: "run-s02-d", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources: []string{"src-healthy", "src-query-err"}, TimeStart: now.Add(-30 * time.Minute), TimeEnd: now,
		QueryText: "action=login", QueryVersion: "v1", CorrelationID: "corr-s02-d",
	})
	if err != nil || len(resTimeout.CompletedSources) != 1 || len(resTimeout.FailedSources) != 1 || resTimeout.FailedSources[0].Code != "context-deadline" {
		t.Fatalf("per-source deadline should isolate src-query-err and preserve src-healthy, got res=%#v err=%v", resTimeout, err)
	}
	// Overall caller context deadline MUST propagate immediately!
	expCtx, expCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer expCancel()
	if _, err := backend.Execute(expCtx, BackendRequest{
		JobID: "job-s02-e", RunID: "run-s02-e", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Sources: []string{"src-healthy"}, TimeStart: now.Add(-30 * time.Minute), TimeEnd: now,
		QueryText: "action=login", QueryVersion: "v1", CorrelationID: "corr-s02-e",
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired caller context must propagate context.DeadlineExceeded, got %v", err)
	}
}

// TestLot5_INV_S03_GetEventErrorClassificationNeverSwallowed proves QueryAuthorizedResults
// distinguishes every failure class (not_found, permission_denied, storage_error, invalid_data,
// infrastructure_error, expired, cancelled) and NEVER claims clean JobCompleted when reads fail.
func TestLot5_INV_S03_GetEventErrorClassificationNeverSwallowed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	faultTel := newFaultTelemetryStore()
	execStore := NewInMemoryQueryExecutionStore()
	jobStore := NewInMemorySearchJobStore()

	_ = faultTel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-ok", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields: map[string]string{"action": "login"},
	})
	_ = faultTel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-bad", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-4 * time.Minute), IngestedAt: now.Add(-3 * time.Minute),
		SourceFields: map[string]string{"action": "login"},
	})
	_ = faultTel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr", Available: true, CheckedAt: now})

	backend, _ := NewDeterministicQueryBackend(faultTel, execStore)
	backend.WithClock(func() time.Time { return now })
	orch, _ := NewAuthorizedOrchestrator(backend, allowAllOpAuth{})
	coord, _ := NewSearchJobCoordinator(orch, jobStore)

	audit := AuditContext{ActorRef: "analyst-1", Rationale: "INV-S03 read error test"}
	job, _ := coord.Create(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"},
		Permissions:  []string{PermissionSearchExecute, PermissionQueryRead, PermissionSearchManage, PermissionSearchJobRead, PermissionTelemetryRead},
		QueryPresent: true, QueryValid: true, QueryText: "action=login", RequireQueryText: true,
		CorrelationID: "corr-s03", QueryVersion: "v1",
	}, audit)
	doneJob, err := coord.Execute(ctx, "tenant-a", job.ID, audit)
	if err != nil || doneJob.State != JobCompleted {
		t.Fatalf("Execute failed: %v %+v", err, doneJob)
	}

	pol := NewCanonicalTelemetryReadPolicy()
	pol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-edr")
	badKey := ResultReference{Source: "src-edr", Ref: "ev-bad"}

	// Case 1: ErrTelemetryEventNotFound -> Incomplete=true, FunctionalState="partial", ReadFailures has EventReadNotFound!
	faultTel.getEventErr[badKey] = ErrTelemetryEventNotFound
	page, err := QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if err != nil || !page.Incomplete || page.FunctionalState != string(JobPartial) || page.MissingResultCount != 1 || len(page.ReadFailures) != 1 || page.ReadFailures[0].Kind != EventReadNotFound {
		t.Fatalf("not_found read error must degrade to partial/incomplete with EventReadNotFound, got page=%#v err=%v", page, err)
	}

	// Case 2: Storage error -> returns ErrTelemetryStorageFailure + Incomplete=true + EventReadStorage!
	faultTel.getEventErr[badKey] = ErrInvalidStore
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if !errors.Is(err, ErrTelemetryStorageFailure) || !page.Incomplete || page.ReadFailures[0].Kind != EventReadStorage {
		t.Fatalf("storage error must return ErrTelemetryStorageFailure, got page=%#v err=%v", page, err)
	}

	// Case 3: Infrastructure error -> returns ErrTelemetryInfrastructure + EventReadInfrastructure!
	faultTel.getEventErr[badKey] = errors.New("socket reset by peer")
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if !errors.Is(err, ErrTelemetryInfrastructure) || !page.Incomplete || page.ReadFailures[0].Kind != EventReadInfrastructure {
		t.Fatalf("infra error must return ErrTelemetryInfrastructure, got page=%#v err=%v", page, err)
	}

	// Case 4: Invalid/corrupt telemetry record returned -> ErrTelemetryInvalidData + EventReadInvalidData!
	delete(faultTel.getEventErr, badKey)
	faultTel.corruptReturn[badKey] = TelemetryRecord{EventRef: "wrong-ref", TenantRef: "tenant-other", EnvironmentRef: "env-prod", Source: "src-edr"}
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if !errors.Is(err, ErrTelemetryInvalidData) || !page.Incomplete || page.ReadFailures[0].Kind != EventReadInvalidData {
		t.Fatalf("corrupt record must return ErrTelemetryInvalidData, got page=%#v err=%v", page, err)
	}
	delete(faultTel.corruptReturn, badKey)

	// Case 5: Permission denied on single event (via store or policy) -> EventReadPermissionDenied without leaking eventRef!
	faultTel.getEventErr[badKey] = ErrOperationUnauthorized
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if err != nil || !page.Incomplete || page.ReadFailures[0].Kind != EventReadPermissionDenied || page.ReadFailures[0].EventRef != "" {
		t.Fatalf("permission denied read must hide EventRef & mark EventReadPermissionDenied, got page=%#v err=%v", page, err)
	}
	delete(faultTel.getEventErr, badKey)

	// Per-event policy deny & error paths:
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: eventDenyPolicy{base: pol, denyRef: badKey}, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if err != nil || !page.Incomplete || page.ReadFailures[0].Kind != EventReadPermissionDenied {
		t.Fatalf("per-event policy deny mismatch: page=%#v err=%v", page, err)
	}
	page, err = QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: eventDenyPolicy{base: pol, errRef: badKey, errVal: errors.New("pdp rpc error")}, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if !errors.Is(err, ErrTelemetryInfrastructure) || !page.Incomplete {
		t.Fatalf("per-event policy rpc error must return ErrTelemetryInfrastructure, got page=%#v err=%v", page, err)
	}

	// Case 6: Expired & Cancelled errors from GetEvent propagate immediately!
	faultTel.getEventErr[badKey] = ErrResultsExpired
	expPage, expErr := QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	})
	if !errors.Is(expErr, ErrResultsExpired) || !expPage.Expired {
		t.Fatalf("ErrResultsExpired from GetEvent must return expired page, got %#v %v", expPage, expErr)
	}
	faultTel.getEventErr[badKey] = context.Canceled
	if _, cErr := QueryAuthorizedResults(ctx, jobStore, execStore, faultTel, now.Add(time.Minute), ResultQueryRequest{
		Policy: pol, ActorRef: "analyst-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: doneJob.ID,
	}); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("context.Canceled from GetEvent must propagate, got %v", cErr)
	}
}

// TestLot5_INV_S04_UnifiedQueryGrammarRejectsMalformedAndAmbiguousQueries proves
// ValidateQueryStructure and ParseQuery share one strict recursive-descent grammar.
func TestLot5_INV_S04_UnifiedQueryGrammarRejectsMalformedAndAmbiguousQueries(t *testing.T) {
	badQueries := []string{
		"AND",
		"OR",
		"NOT host=web-01",
		"host=",
		"=web-01",
		"host~",
		"host!=",
		"host:",
		"host=a AND",
		"AND host=a",
		"host=a OR",
		"OR host=a",
		"host=a AND OR host=b",
		"host=a AND AND host=b",
		"(host=a)(host=b)",
		"host=a host=b",
		"host=a=b",
		"host==a",
		"host!a",
		`"host"=web-01`,
		"()",
		"host=a AND ()",
		"[status:{401}]",
		"host={{target_host}}", // unresolved template rejected in live execution grammar
		"host=*",
		`host="*"`,
		`""`,
		"bad$field=1",
		"a:b:c",
		"host=a)",
		"(host=a",
	}
	for _, q := range badQueries {
		if ValidateQueryStructure(q) {
			t.Errorf("ValidateQueryStructure MUST reject malformed/ambiguous query %q", q)
		}
		if _, err := ParseQuery(q); !errors.Is(err, ErrInvalidPredicate) {
			t.Errorf("ParseQuery(%q) expected ErrInvalidPredicate, got %v", q, err)
		}
	}

	// Saved-query templates permit {{param}} via ValidateQueryTemplateStructure, while rejecting malformed templates.
	if !ValidateQueryTemplateStructure("host={{target_host}} AND action={{action_kind}}") {
		t.Fatal("ValidateQueryTemplateStructure must accept valid parameterized template")
	}
	if !ValidateQueryTemplateStructure("{{free_term}}") {
		t.Fatal("ValidateQueryTemplateStructure must accept template term")
	}
	for _, badTpl := range []string{
		"host={{bad param}}",
		"host={{}}",
		"host={{unclosed",
		"host={{p}} AND",
		"host={{p}}=x",
	} {
		if ValidateQueryTemplateStructure(badTpl) {
			t.Errorf("ValidateQueryTemplateStructure must reject malformed template %q", badTpl)
		}
	}
}

// TestLot5_INV_S05_CompositeIdentityAndAmbiguousEventRefRefusal proves PrepareCaseResultLink
// rejects ambiguous bare SelectedEventRefs across sources with ErrAmbiguousEventRef, while
// explicit composite SelectedResults and durable FileCaseLinkHandoffStore work cleanly.
func TestLot5_INV_S05_CompositeIdentityAndAmbiguousEventRefRefusal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	js := NewInMemorySearchJobStore()
	job := SearchJob{
		ID: "job-s05", RunID: "run-s05", State: JobQueued, Version: 1, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			TimeStart: now.Add(-time.Hour), TimeEnd: now,
			Sources: []string{"src-a", "src-b"}, QueryText: "action=login",
			CorrelationID: "corr-s05", QueryVersion: "v1", QueryRef: "q-saved-1",
		},
	}
	_ = js.Create(ctx, job)
	job.State = JobRunning
	job.Version = 2
	_, _ = js.CompareAndSwap(ctx, 1, job)
	job.State = JobCompleted
	job.Version = 3
	job.ResultRefs = []ResultReference{
		{Source: "src-a", Ref: "ev-dup"},
		{Source: "src-b", Ref: "ev-dup"},
	}
	_, _ = js.CompareAndSwap(ctx, 2, job)

	pol := NewCanonicalTelemetryReadPolicy()
	pol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, false, true, true)
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-a")
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-b")
	perms := []string{PermissionSearchJobRead, PermissionTelemetryRead, PermissionCaseManage}

	s05ExecStore := NewInMemoryQueryExecutionStore()
	if err := s05ExecStore.SaveExecution(ctx, QueryExecutionRecord{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", JobID: "job-s05", RunID: "run-s05",
		QueryText: job.Provenance.QueryText, QueryVersion: job.Provenance.QueryVersion,
		QueryRef: job.Provenance.QueryRef, SavedAssetID: job.Provenance.SavedAssetID,
		CorrelationID: job.Provenance.CorrelationID, ActorRef: job.Provenance.ActorRef,
		TimeStart: job.Provenance.TimeStart, TimeEnd: job.Provenance.TimeEnd,
		ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
		RequestedSources: []string{"src-a", "src-b"}, CompletedSources: []string{"src-a", "src-b"},
		ResultRefs: job.ResultRefs,
	}); err != nil {
		t.Fatalf("SaveExecution s05ExecStore: %v", err)
	}

	// Bare SelectedEventRefs when BOTH src-a and src-b are authorized MUST fail closed with ErrAmbiguousEventRef!
	if _, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: pol, ExecutionStore: s05ExecStore, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, ActorRef: "analyst-1", JobID: "job-s05", CaseRef: "case-1",
		SelectedEventRefs: []string{"ev-dup"}, Rationale: "ambiguous bare ref", CorrelationID: "corr-s05",
	}); !errors.Is(err, ErrAmbiguousEventRef) {
		t.Fatalf("expected ErrAmbiguousEventRef for colliding bare EventRef across two authorized sources, got %v", err)
	}

	// Explicit composite SelectedResults succeeds and persists durably into FileCaseLinkHandoffStore!
	handoffPath := filepath.Join(t.TempDir(), "search-handoffs.json")
	handoffStore, err := NewFileCaseLinkHandoffStore(handoffPath)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := PrepareCaseResultLink(ctx, js, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: pol, ExecutionStore: s05ExecStore, HandoffStore: handoffStore, Now: func() time.Time { return now }, TTL: 15 * time.Minute,
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms, ActorRef: "analyst-1", JobID: "job-s05", CaseRef: "case-1",
		SelectedResults: []ResultReference{{Source: "src-b", Ref: "ev-dup"}},
		Rationale:       "explicit composite source+ref link", CorrelationID: "corr-s05",
	})
	if err != nil {
		t.Fatalf("PrepareCaseResultLink with composite SelectedResults failed: %v", err)
	}
	if draft.DraftID == "" || draft.PayloadDigest == "" || draft.PayloadDigest != ComputeCaseResultLinkDigest(draft) || len(draft.SelectedResults) != 1 || draft.SelectedResults[0].Source != "src-b" || draft.QueryRef != "q-saved-1" {
		t.Fatalf("unexpected CaseResultLinkDraft: %+v", draft)
	}
	// Reload durable handoff store across process restart!
	reopened, err := NewFileCaseLinkHandoffStore(handoffPath)
	if err != nil {
		t.Fatal(err)
	}
	gotDraft, err := reopened.GetDraft(ctx, "tenant-a", draft.DraftID)
	if err != nil || gotDraft.PayloadDigest != draft.PayloadDigest || gotDraft.SelectedResults[0].Source != "src-b" {
		t.Fatalf("reopened handoff draft mismatch: %+v err=%v", gotDraft, err)
	}
	// Duplicate save fails closed; cross-tenant lookup fails closed!
	if err := reopened.SaveDraft(ctx, draft); !errors.Is(err, ErrJobAlreadyExists) {
		t.Fatalf("duplicate handoff draft save must fail ErrJobAlreadyExists, got %v", err)
	}
	if _, err := reopened.GetDraft(ctx, "tenant-other", draft.DraftID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("cross-tenant GetDraft must fail ErrHandoffNotFound, got %v", err)
	}
	if _, err := NewFileCaseLinkHandoffStore("relative.json"); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("relative handoff store path must fail ErrInvalidStore, got %v", err)
	}
	var nilH *InMemoryCaseLinkHandoffStore
	if err := nilH.SaveDraft(ctx, draft); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil handoff store SaveDraft: %v", err)
	}
	if _, err := nilH.GetDraft(ctx, "tenant-a", draft.DraftID); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil handoff store GetDraft: %v", err)
	}
}

// TestLot5_INV_S10_ExecutionBindingAndOrphanCleanup proves:
// - ValidateExecutionBinding rejects mismatched JobID/RunID/QueryText/Sources/Results.
// - Cancelled/failed/invalid-result executions purge orphan QueryExecutionRecords via DeleteExecution.
func TestLot5_INV_S10_ExecutionBindingAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	tel := NewInMemoryTelemetryEventStore()
	execPath := filepath.Join(t.TempDir(), "execs.json")
	execStore, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatal(err)
	}
	jobStore := NewInMemorySearchJobStore()

	// Backend that saves an execution record BEFORE observing cancellation (simulating mid-run cancel race).
	started := make(chan struct{})
	release := make(chan struct{})
	var lastRunID atomic.Value
	racyBackend := funcBackend{fn: func(execCtx context.Context, req BackendRequest) (BackendResult, error) {
		lastRunID.Store(req.RunID)
		_ = execStore.SaveExecution(context.Background(), QueryExecutionRecord{
			JobID: req.JobID, RunID: req.RunID, TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
			QueryText: req.QueryText, QueryVersion: req.QueryVersion, CorrelationID: req.CorrelationID,
			TimeStart: req.TimeStart, TimeEnd: req.TimeEnd,
			RequestedSources: req.Sources, CompletedSources: req.Sources,
			ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
		})
		close(started)
		select {
		case <-execCtx.Done():
			return BackendResult{}, execCtx.Err()
		case <-release:
			return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
		}
	}}

	orch, _ := NewAuthorizedOrchestrator(racyBackend, newAllowAllAuthorizer())
	coord, _ := NewSearchJobCoordinator(orch, jobStore, WithExecutionStore(execStore))
	created, err := coord.Create(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, e := coord.Execute(ctx, "tenant-a", created.ID, testAudit())
		done <- e
	}()
	<-started
	if _, err := coord.Cancel(ctx, "tenant-a", created.ID, testAudit()); err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
	<-done

	// Orphan execution record MUST be purged both in memory and on disk!
	reopenedExec, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopenedExec.GetExecution(ctx, "tenant-a", created.RunID); !errors.Is(err, ErrExecutionNotFound) {
		t.Fatalf("orphan execution record survived cancellation! got err=%v", err)
	}

	// ValidateExecutionBinding rejects tampered/mismatched execution records.
	baseJob := SearchJob{
		ID: "job-bind", RunID: "run-bind", State: JobCompleted, Version: 3, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			TimeStart: now.Add(-time.Hour), TimeEnd: now, Sources: []string{"s1"},
			QueryText: "k=v", QueryVersion: "v1", CorrelationID: "c1", QueryRef: "q1",
		},
		ResultRefs: []ResultReference{{Source: "s1", Ref: "e1"}},
	}
	baseExec := QueryExecutionRecord{
		JobID: "job-bind", RunID: "run-bind", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		TimeStart: now.Add(-time.Hour), TimeEnd: now, RequestedSources: []string{"s1"}, CompletedSources: []string{"s1"},
		QueryText: "k=v", QueryVersion: "v1", CorrelationID: "c1", QueryRef: "q1",
		ResultRefs: []ResultReference{{Source: "s1", Ref: "e1"}},
		ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := ValidateExecutionBinding(baseJob, baseExec); err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	for name, mutate := range map[string]func(*QueryExecutionRecord){
		"wrong-job-id":     func(r *QueryExecutionRecord) { r.JobID = "job-other" },
		"wrong-run-id":     func(r *QueryExecutionRecord) { r.RunID = "run-other" },
		"wrong-query-text": func(r *QueryExecutionRecord) { r.QueryText = "k=tampered" },
		"wrong-results":    func(r *QueryExecutionRecord) { r.ResultRefs = []ResultReference{{Source: "s1", Ref: "e-other"}} },
		"wrong-query-ref":  func(r *QueryExecutionRecord) { r.QueryRef = "q-other" },
	} {
		bad := baseExec
		mutate(&bad)
		if err := ValidateExecutionBinding(baseJob, bad); !errors.Is(err, ErrInvalidIdentity) {
			t.Fatalf("%s: expected ErrInvalidIdentity, got %v", name, err)
		}
	}
	_ = tel
	_ = lastRunID
}

type failNthGetStore struct {
	*InMemorySearchJobStore
	failOnCall int32
	calls      atomic.Int32
	err        error
}

func (s *failNthGetStore) Get(ctx context.Context, tenantRef, jobID string) (SearchJob, error) {
	if s.calls.Add(1) == s.failOnCall {
		return SearchJob{}, s.err
	}
	return s.InMemorySearchJobStore.Get(ctx, tenantRef, jobID)
}

// TestLot5_INV_S11_CoordinatorReadRecoverAuthLeasesAndPreExecuteFailClosed proves:
// 1. coord.Get enforces OpJobRead + validAuditContext fail-closed.
// 2. RecoverInterruptedRuns enforces OpJobRecover AND respects unexpired leases across coordinators.
// 3. Pre-execute store.Get error aborts BEFORE backend.Execute is ever called.
func TestLot5_INV_S11_CoordinatorReadRecoverAuthLeasesAndPreExecuteFailClosed(t *testing.T) {
	ctx := context.Background()
	auth := newAllowAllAuthorizer()

	var backendCalls atomic.Int32
	backend := funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		backendCalls.Add(1)
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}

	// 1. coord.Get enforces OpJobRead + audit + nil ctx.
	orch, _ := NewAuthorizedOrchestrator(backend, auth)
	store := NewInMemorySearchJobStore()
	coord, _ := NewSearchJobCoordinator(orch, store)
	j, err := coord.Create(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Get(nil, "tenant-a", j.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("nil ctx coord.Get must fail ErrOperationUnauthorized, got %v", err)
	}
	if _, err := coord.Get(ctx, "tenant-a", j.ID, AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("invalid audit coord.Get must fail ErrInvalidAuditContext, got %v", err)
	}
	auth.SetAllowed(OpJobRead, false)
	if got, err := coord.Get(ctx, "tenant-a", j.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) || got.ID != "" {
		t.Fatalf("revoked OpJobRead must fail closed with zero job, got err=%v job=%+v", err, got)
	}
	auth.SetAllowed(OpJobRead, true)

	// 2. Durable lease protects a live run from another coordinator's RecoverInterruptedRuns until lease expires,
	//    AND unauthorized OpJobRecover is denied!
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clockNow := now
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	}
	leaseOrch, _ := newOrchestrator(backend, clockFn, randomOpaqueID)
	leaseOrch.authorizer = auth
	leaseStore := NewInMemorySearchJobStore()
	coordA, _ := NewSearchJobCoordinator(leaseOrch, leaseStore, WithLeaseDuration(30*time.Second))
	coordB, _ := NewSearchJobCoordinator(leaseOrch, leaseStore, WithLeaseDuration(30*time.Second))

	jLease, _ := coordA.Create(ctx, strictValidInput(), testAudit())
	// Simulate coordA owning a live lease persisted in store (e.g. another process, not in coordB's broker).
	owned := cloneJob(jLease)
	owned.State = JobRunning
	owned.ExecutionOwner = "remote-coord-process"
	owned.ExecutionFence = 1
	owned.ExecutionLeaseExpiresAt = now.Add(30 * time.Second)
	owned.Version = 2
	owned.UpdatedAt = now.Add(time.Second)
	if _, err := leaseStore.CompareAndSwap(ctx, 1, owned); err != nil {
		t.Fatal(err)
	}

	// Unauthorized OpJobRecover MUST fail closed BEFORE recovering!
	auth.SetAllowed(OpJobRecover, false)
	if _, err := coordB.RecoverInterruptedRuns(ctx, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("revoked OpJobRecover must fail ErrOperationUnauthorized, got %v", err)
	}
	auth.SetAllowed(OpJobRecover, true)

	// While lease is unexpired (now < ExecutionLeaseExpiresAt), coordB MUST NOT kill remote-coord-process's job!
	if rec, err := coordB.RecoverInterruptedRuns(ctx, testAudit()); err != nil || len(rec) != 0 {
		t.Fatalf("RecoverInterruptedRuns must NOT kill unexpired leased run, got err=%v rec=%+v", err, rec)
	}

	// Advance clock past lease expiry -> coordB recovers job with bumped ExecutionFence!
	clockMu.Lock()
	clockNow = now.Add(31 * time.Second)
	clockMu.Unlock()
	rec, err := coordB.RecoverInterruptedRuns(ctx, testAudit())
	if err != nil || len(rec) != 1 || rec[0].State != JobFailed || rec[0].ExecutionFence != 2 {
		t.Fatalf("expired leased run must recover with bumped ExecutionFence=2, got err=%v rec=%+v", err, rec)
	}

	// 3. Pre-execute store.Get failure MUST abort BEFORE backend.Execute is ever invoked!
	backendCalls.Store(0)
	fStore := &failNthGetStore{
		InMemorySearchJobStore: NewInMemorySearchJobStore(),
		failOnCall:             3, // 1=initial Get, 2=locked Get, 3=pre-execute authoritative Get!
		err:                    ErrInvalidStore,
	}
	fCoord, _ := NewSearchJobCoordinator(orch, fStore)
	jFail, err := fCoord.Create(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fCoord.Execute(ctx, "tenant-a", jFail.ID, testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("pre-execute Get failure must propagate ErrInvalidStore, got %v", err)
	}
	if backendCalls.Load() != 0 {
		t.Fatalf("backend.Execute MUST NOT be invoked when pre-execute store.Get fails! calls=%d", backendCalls.Load())
	}

	// 4. Lease-renewal heartbeat extends lease during a live run without races under -race!
	hbStarted := make(chan struct{})
	hbRelease := make(chan struct{})
	hbOrch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		close(hbStarted)
		<-hbRelease
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}, auth)
	hbStore := NewInMemorySearchJobStore()
	hbCoord, _ := NewSearchJobCoordinator(hbOrch, hbStore, WithLeaseDuration(30*time.Millisecond))
	jHB, _ := hbCoord.Create(ctx, strictValidInput(), testAudit())
	hbDone := make(chan error, 1)
	go func() {
		_, e := hbCoord.Execute(ctx, "tenant-a", jHB.ID, testAudit())
		hbDone <- e
	}()
	<-hbStarted
	time.Sleep(50 * time.Millisecond) // allow at least one lease heartbeat renewal tick
	close(hbRelease)
	if err := <-hbDone; err != nil {
		t.Fatalf("heartbeat execution failed: %v", err)
	}
	// Verify AuthorizeSourceRead wrapper fails closed on invalid inputs / revoked OpJobRead.
	if err := hbCoord.AuthorizeSourceRead(ctx, "analyst-1", "tenant-a", "env-prod", []string{"s1"}); err != nil {
		t.Fatalf("AuthorizeSourceRead allowed failed: %v", err)
	}
	auth.SetAllowed(OpJobRead, false)
	if err := hbCoord.AuthorizeSourceRead(ctx, "analyst-1", "tenant-a", "env-prod", []string{"s1"}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("AuthorizeSourceRead denied expected ErrOperationUnauthorized, got %v", err)
	}
	auth.SetAllowed(OpJobRead, true)
	if !strings.Contains(ErrAmbiguousEventRef.Error(), "ambiguous") {
		t.Fatal("ErrAmbiguousEventRef message check")
	}
}

// TestLot5_EventSearchBackendPolicyAndEdgeCoverage exercises DeterministicQueryBackend.WithReadPolicy,
// per-source redactions during query matching, FileCaseLinkHandoffStore corrupt/multi-draft recovery,
// ValidateExecutionBinding edge cases, and DeleteExecution negative paths.
func TestLot5_EventSearchBackendPolicyAndEdgeCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	tel := NewInMemoryTelemetryEventStore()
	execStore := NewInMemoryQueryExecutionStore()
	_ = tel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-p1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-a",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-01", "secret_val": "topsecret"},
	})
	_ = tel.PutEvent(ctx, TelemetryRecord{
		EventRef: "ev-p2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-b",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-01"},
	})
	_ = tel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-a", Available: true, CheckedAt: now})
	_ = tel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-b", Available: true, CheckedAt: now})

	pol := NewCanonicalTelemetryReadPolicy()
	pol.GrantScope("analyst-1", "tenant-a", "env-prod", true, true, true, true, true, "scope_redacted")
	pol.GrantSource("analyst-1", "tenant-a", "env-prod", "src-a", "secret_val")
	// src-b NOT granted to analyst-1 -> backend MUST mark src-b FreshnessUnauthorized!

	backend, _ := NewDeterministicQueryBackend(tel, execStore)
	backend.WithClock(func() time.Time { return now }).WithReadPolicy(pol)

	// Querying a redacted field on src-a MUST yield 0 hits (preventing side-channel probing via predicates!),
	// AND src-b MUST be isolated as source-unauthorized!
	res, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-pol-1", RunID: "run-pol-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		ActorRef: "analyst-1", Sources: []string{"src-a", "src-b"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "secret_val=topsecret",
		QueryVersion: "v1", CorrelationID: "corr-pol-1",
	})
	if err != nil || len(res.ResultRefs) != 0 || len(res.CompletedSources) != 1 || len(res.FailedSources) != 1 || res.FailedSources[0].Code != "source-unauthorized" {
		t.Fatalf("WithReadPolicy predicate redaction + source-unauthorized isolation failed: %#v err=%v", res, err)
	}
	// Backend with failing read policy marks source-unauthorized cleanly (and propagates cancel).
	backend.WithReadPolicy(failingReadPolicy{err: errors.New("pdp down")})
	resErr, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-pol-2", RunID: "run-pol-2", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		ActorRef: "analyst-1", Sources: []string{"src-a"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "host=wkst-01",
		QueryVersion: "v1", CorrelationID: "corr-pol-2",
	})
	if err != nil || len(resErr.FailedSources) != 1 || resErr.FailedSources[0].Code != "source-unauthorized" {
		t.Fatalf("failing read policy must mark source-unauthorized: %#v err=%v", resErr, err)
	}
	backend.WithReadPolicy(failingReadPolicy{err: context.Canceled})
	if _, err := backend.Execute(ctx, BackendRequest{
		JobID: "job-pol-3", RunID: "run-pol-3", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		ActorRef: "analyst-1", Sources: []string{"src-a"},
		TimeStart: now.Add(-time.Hour), TimeEnd: now, QueryText: "host=wkst-01",
		QueryVersion: "v1", CorrelationID: "corr-pol-3",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read policy must propagate: %v", err)
	}

	// DeleteExecution negative paths (nil store, nil/canceled ctx, invalid/missing key, rollback on persist err).
	var nilExec *InMemoryQueryExecutionStore
	if err := nilExec.DeleteExecution(ctx, "tenant-a", "run-1"); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil DeleteExecution: %v", err)
	}
	if err := execStore.DeleteExecution(nil, "tenant-a", "run-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx DeleteExecution: %v", err)
	}
	if err := execStore.DeleteExecution(canceledCtx, "tenant-a", "run-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled DeleteExecution: %v", err)
	}
	if err := execStore.DeleteExecution(ctx, "*", "run-1"); err != nil {
		t.Fatalf("wildcard DeleteExecution no-op: %v", err)
	}
	if err := execStore.DeleteExecution(ctx, "tenant-a", "missing-run"); err != nil {
		t.Fatalf("missing DeleteExecution no-op: %v", err)
	}

	// ValidateExecutionBinding partial failures + mismatched failures/sources/state coverage.
	partialJob := SearchJob{
		ID: "job-p", RunID: "run-p", State: JobPartial, Version: 3, CreatedAt: now, UpdatedAt: now,
		Provenance: JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "env-prod", TimeStart: now.Add(-time.Hour), TimeEnd: now,
			Sources: []string{"s1", "s2"}, QueryText: "k=v", QueryVersion: "v1", CorrelationID: "c1",
			SavedAssetID: "asset-1",
		},
		FailedSources: []SourceFailure{{Source: "s2", Code: "timeout"}},
	}
	partialExec := QueryExecutionRecord{
		JobID: "job-p", RunID: "run-p", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		SavedAssetID: "asset-1", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		RequestedSources: []string{"s1", "s2"}, CompletedSources: []string{"s1"},
		FailedSources: []SourceFailure{{Source: "s2", Code: "timeout"}},
		QueryText:     "k=v", QueryVersion: "v1", CorrelationID: "c1",
		ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := ValidateExecutionBinding(partialJob, partialExec); err != nil {
		t.Fatalf("valid partial binding rejected: %v", err)
	}
	badFailExec := partialExec
	badFailExec.FailedSources = []SourceFailure{{Source: "s2", Code: "other-code"}}
	if err := ValidateExecutionBinding(partialJob, badFailExec); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("mismatched FailedSources code must fail: %v", err)
	}
	badAssetExec := partialExec
	badAssetExec.SavedAssetID = "asset-other"
	if err := ValidateExecutionBinding(partialJob, badAssetExec); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("mismatched SavedAssetID must fail: %v", err)
	}
	queuedJob := partialJob
	queuedJob.State = JobQueued
	queuedJob.FailedSources = nil
	queuedExec := partialExec
	queuedExec.FailedSources = nil
	queuedExec.CompletedSources = []string{"s1", "s2"}
	if err := ValidateExecutionBinding(queuedJob, queuedExec); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("queued job binding must fail ErrIllegalTransition: %v", err)
	}

	// FileCaseLinkHandoffStore multi-draft sorting, validation, corrupt/empty/oversized snapshot handling!
	tmp := t.TempDir()
	hPath := filepath.Join(tmp, "handoffs.json")
	hs, err := NewFileCaseLinkHandoffStore(hPath)
	if err != nil {
		t.Fatal(err)
	}
	makeDraft := func(id, tenant string, at time.Time) CaseResultLinkDraft {
		d := CaseResultLinkDraft{
			DraftID: id, TenantRef: tenant, EnvironmentRef: "env-prod", CaseRef: "case-1",
			JobID: "job-1", RunID: "run-1", QueryVersion: "v1", QueryText: "k=v",
			ActorRef: "analyst-1", Rationale: "ok", CorrelationID: "c1",
			SelectedResults: []ResultReference{{Source: "s1", Ref: "e1"}},
			PreparedAt:      at, ExpiresAt: at.Add(time.Hour),
		}
		d.PayloadDigest = ComputeCaseResultLinkDigest(d)
		return d
	}
	if err := hs.SaveDraft(ctx, makeDraft("d-b", "tenant-b", now)); err != nil {
		t.Fatal(err)
	}
	if err := hs.SaveDraft(ctx, makeDraft("d-a2", "tenant-a", now)); err != nil {
		t.Fatal(err)
	}
	if err := hs.SaveDraft(ctx, makeDraft("d-a1", "tenant-a", now.Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	if err := hs.SaveDraft(ctx, makeDraft("d-a0", "tenant-a", now)); err != nil {
		t.Fatal(err)
	}
	if err := hs.SaveDraft(canceledCtx, makeDraft("d-c", "tenant-a", now)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SaveDraft: %v", err)
	}
	if _, err := hs.GetDraft(canceledCtx, "tenant-a", "d-a1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GetDraft: %v", err)
	}
	badDraft := makeDraft("d-bad", "tenant-a", now)
	badDraft.PayloadDigest = "sha256:tampered"
	if err := hs.SaveDraft(ctx, badDraft); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("tampered digest draft must fail: %v", err)
	}
	for name, body := range map[string]string{
		"empty":   "",
		"badjson": "{bad",
		"badver":  `{"schema_version":99}`,
		"trail":   `{"schema_version":1,"drafts":[]}{}`,
		"badd":    `{"schema_version":1,"drafts":[{"draft_id":""}]}`,
	} {
		p := filepath.Join(tmp, "bad-"+name+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileCaseLinkHandoffStore(p); err == nil {
			t.Fatalf("corrupt handoff snapshot %s must fail", name)
		}
	}
	// Duplicate draft ID in persisted snapshot + oversized handoff write rollback + nil/bad AuthorizeSourceRead/Clone/QueryGrammar edges.
	rawH, _ := os.ReadFile(hPath)
	if len(rawH) > 0 {
		hs.maxBytes = 16
		if err := hs.SaveDraft(ctx, makeDraft("d-over", "tenant-a", now)); err == nil {
			t.Fatal("oversized handoff write must fail and roll back")
		}
		hs.maxBytes = maxSnapshotBytes
	}
	var nilCoord *SearchJobCoordinator
	if err := nilCoord.AuthorizeSourceRead(ctx, "a", "t", "e", []string{"s"}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatal("nil coord AuthorizeSourceRead must fail")
	}
	if err := hbCoordErrCheck(ctx); err != nil {
		t.Fatal(err)
	}
	if validFreshnessStatus(SourceFreshnessStatus("bogus")) {
		t.Fatal("bogus freshness status must be rejected")
	}
	if !equalStringSlices([]string{"a"}, []string{"a"}) || equalStringSlices([]string{"a"}, []string{"b"}) || equalStringSlices([]string{"a"}, []string{"a", "b"}) {
		t.Fatal("equalStringSlices edge mismatch")
	}
	if equalSourceFailures([]SourceFailure{{Source: "a", Code: "c"}}, []SourceFailure{{Source: "b", Code: "c"}}) ||
		equalSourceFailures([]SourceFailure{{Source: "a", Code: "c"}}, []SourceFailure{{Source: "a", Code: "c"}, {Source: "b", Code: "d"}}) {
		t.Fatal("equalSourceFailures edge mismatch")
	}
	if equalResultReferences([]ResultReference{{Source: "a", Ref: "1"}}, []ResultReference{{Source: "a", Ref: "2"}}) ||
		equalResultReferences([]ResultReference{{Source: "a", Ref: "1"}}, []ResultReference{{Source: "a", Ref: "1"}, {Source: "b", Ref: "2"}}) {
		t.Fatal("equalResultReferences edge mismatch")
	}
	var emptyDec TelemetryReadDecision
	if len(emptyDec.Clone().RedactedFields) != 0 {
		t.Fatal("empty TelemetryReadDecision.Clone should have nil RedactedFields")
	}
	if _, err := ParseQuery("host=a AND ("); !errors.Is(err, ErrInvalidPredicate) {
		t.Fatal("unclosed paren in ParseQuery")
	}
	// Coverage top-up: CaseLinkHandoffStore nil/cancelled/missing/invalid branches + SetSourceFreshness invalid inputs.
	var nilHS *InMemoryCaseLinkHandoffStore
	if err := nilHS.SaveDraft(ctx, CaseResultLinkDraft{}); err == nil {
		t.Fatal("nil handoff store SaveDraft must fail")
	}
	if _, err := nilHS.GetDraft(ctx, "tenant-a", "d1"); err == nil {
		t.Fatal("nil handoff store GetDraft must fail")
	}
	memHS := NewInMemoryCaseLinkHandoffStore()
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if err := memHS.SaveDraft(cctx, makeDraft("d-c", "tenant-a", now)); err == nil {
		t.Fatal("cancelled SaveDraft must fail")
	}
	if _, err := memHS.GetDraft(cctx, "tenant-a", "d-c"); err == nil {
		t.Fatal("cancelled GetDraft must fail")
	}
	if _, err := memHS.GetDraft(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing GetDraft must fail")
	}
	if err := memHS.SaveDraft(ctx, CaseResultLinkDraft{DraftID: ""}); err == nil {
		t.Fatal("invalid draft SaveDraft must fail")
	}
	validD := makeDraft("d-mem", "tenant-a", now)
	if err := memHS.SaveDraft(ctx, validD); err != nil {
		t.Fatalf("mem SaveDraft failed: %v", err)
	}
	if err := memHS.SaveDraft(ctx, validD); err == nil {
		t.Fatal("duplicate mem SaveDraft must fail")
	}
	telMem := NewInMemoryTelemetryEventStore()
	if err := telMem.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "*", EnvironmentRef: "prod", Source: "s1", CheckedAt: now}); err == nil {
		t.Fatal("wildcard tenant SetSourceFreshness must fail")
	}
	if err := telMem.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "s1", Status: SourceFreshnessStatus("bad"), CheckedAt: now}); err == nil {
		t.Fatal("bad status SetSourceFreshness must fail")
	}
	if err := telMem.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "s1", Available: true}); err == nil {
		t.Fatal("zero CheckedAt SetSourceFreshness must fail")
	}
	// Coverage top-up: QueryExecutionStore nil/cancelled/missing/duplicate + validateExecutionRecord invalid cases.
	var nilES *InMemoryQueryExecutionStore
	if err := nilES.SaveExecution(ctx, QueryExecutionRecord{}); err == nil {
		t.Fatal("nil SaveExecution must fail")
	}
	if _, err := nilES.GetExecution(ctx, "tenant-a", "r1"); err == nil {
		t.Fatal("nil GetExecution must fail")
	}
	if _, err := nilES.ListExecutions(ctx, "tenant-a"); err == nil {
		t.Fatal("nil ListExecutions must fail")
	}
	memES := NewInMemoryQueryExecutionStore()
	if err := memES.SaveExecution(cctx, QueryExecutionRecord{}); err == nil {
		t.Fatal("cancelled SaveExecution must fail")
	}
	if _, err := memES.GetExecution(cctx, "tenant-a", "r1"); err == nil {
		t.Fatal("cancelled GetExecution must fail")
	}
	if _, err := memES.ListExecutions(cctx, "tenant-a"); err == nil {
		t.Fatal("cancelled ListExecutions must fail")
	}
	if _, err := memES.GetExecution(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing GetExecution must fail")
	}
	goodRec := QueryExecutionRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", JobID: "job-1", RunID: "run-1",
		QueryText: `host="a"`, QueryVersion: "v1", CorrelationID: "corr-1",
		TimeStart: now.Add(-time.Hour), TimeEnd: now, ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
		RequestedSources: []string{"s1"}, CompletedSources: []string{"s1"},
	}
	if err := memES.SaveExecution(ctx, goodRec); err != nil {
		t.Fatalf("SaveExecution goodRec failed: %v", err)
	}
	if err := memES.SaveExecution(ctx, goodRec); err == nil {
		t.Fatal("duplicate SaveExecution must fail")
	}
	for name, mut := range map[string]func(*QueryExecutionRecord){
		"bad-tenant":   func(r *QueryExecutionRecord) { r.TenantRef = "*" },
		"bad-env":      func(r *QueryExecutionRecord) { r.EnvironmentRef = "*" },
		"bad-query":    func(r *QueryExecutionRecord) { r.QueryText = "" },
		"bad-window":   func(r *QueryExecutionRecord) { r.TimeEnd = r.TimeStart.Add(-time.Minute) },
		"bad-expiry":   func(r *QueryExecutionRecord) { r.ExpiresAt = r.ExecutedAt.Add(-time.Minute) },
		"bad-job":      func(r *QueryExecutionRecord) { r.JobID = "*" },
		"bad-queryref": func(r *QueryExecutionRecord) { r.QueryRef = "*" },
		"bad-assetid":  func(r *QueryExecutionRecord) { r.SavedAssetID = "*" },
		"bad-actorref": func(r *QueryExecutionRecord) { r.ActorRef = "*" },
		"bad-req-src":  func(r *QueryExecutionRecord) { r.RequestedSources = []string{"*"} },
		"bad-comp-src": func(r *QueryExecutionRecord) { r.CompletedSources = []string{"other"} },
	} {
		bad := goodRec
		bad.RunID = "run-" + name
		mut(&bad)
		if err := memES.SaveExecution(ctx, bad); err == nil {
			t.Fatalf("validateExecutionRecord %s must fail", name)
		}
	}
}

type erroringReadPolicy struct{ err error }

func (p erroringReadPolicy) EvaluateTelemetryRead(_ context.Context, req TelemetryReadRequest) (TelemetryReadDecision, error) {
	if req.Source == "" {
		return TelemetryReadDecision{
			Allowed:              true,
			SearchJobReadAllowed: true,
			TelemetryReadAllowed: true,
			AggregateAllowed:     true,
		}, nil
	}
	return TelemetryReadDecision{}, p.err
}

// TestLot5_L2Regressions_P101_P104_P105_P203 covers all event-search L2 findings:
// - P1-01: DeterministicQueryBackend with readPolicy != nil fails closed when ActorRef == "".
// - P1-04: QueryAuthorizedResults propagates source-level PDP errors as Incomplete + ErrTelemetryInfrastructure.
// - P1-05: RecoverInterruptedRuns enforces OpJobRecover upfront even when 0 orphaned jobs exist.
// - P2-03: PrepareCaseResultLink requires Policy != nil & checks ExecutionStore TTL; ValidateExecutionBinding rejects forged QueryRef/SavedAssetID/ActorRef.
func TestLot5_L2Regressions_P101_P104_P105_P203(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)

	// P1-01: Empty ActorRef with readPolicy != nil MUST fail closed (never bypass redaction)!
	tel := NewInMemoryTelemetryEventStore()
	_ = tel.PutEvent(ctx, TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", DataSourceRef: "ds",
		EventRef: "ev-1", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		SourceFields: map[string]string{"pii_note": "CLASSIFIED-VAL"},
	})
	_ = tel.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", Status: FreshnessFresh, Available: true, CheckedAt: now,
	})
	execStore := NewInMemoryQueryExecutionStore()
	backend, _ := NewDeterministicQueryBackend(tel, execStore)
	rp := NewCanonicalTelemetryReadPolicy()
	rp.GrantScope("alice", "tenant-a", "prod", true, true, false, true, true, "pii_note")
	rp.GrantSource("alice", "tenant-a", "prod", "edr")
	backend.WithClock(func() time.Time { return now }).WithReadPolicy(rp)
	resNoActor, err := backend.Execute(ctx, BackendRequest{
		JobID: "j1", RunID: "r1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		Sources: []string{"edr"}, QueryText: `pii_note="CLASSIFIED-VAL"`, QueryVersion: "v1", CorrelationID: "c1",
		ActorRef: "", // empty ActorRef MUST NOT bypass readPolicy!
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(resNoActor.ResultRefs) != 0 || len(resNoActor.FailedSources) != 1 || resNoActor.FailedSources[0].Code != "source-unauthorized" {
		t.Fatalf("P1-01: empty ActorRef must fail closed as source-unauthorized, got %+v", resNoActor)
	}
	// P1-01: PDP error & denied source in DeterministicQueryBackend.Execute both fail closed as source-unauthorized; canceled propagates!
	errBackend, _ := NewDeterministicQueryBackend(tel, execStore)
	errBackend.WithClock(func() time.Time { return now }).WithReadPolicy(erroringReadPolicy{err: errors.New("pdp-down")})
	resPDPErr, err := errBackend.Execute(ctx, BackendRequest{
		JobID: "j2", RunID: "r2", TenantRef: "tenant-a", EnvironmentRef: "prod",
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		Sources: []string{"edr"}, QueryText: `edr`, QueryVersion: "v1", CorrelationID: "c2", ActorRef: "alice",
	})
	if err != nil || len(resPDPErr.ResultRefs) != 0 || len(resPDPErr.FailedSources) != 1 || resPDPErr.FailedSources[0].Code != "source-unauthorized" {
		t.Fatalf("P1-01: PDP error in backend must fail closed, got %+v err=%v", resPDPErr, err)
	}
	errBackend.WithReadPolicy(erroringReadPolicy{err: context.Canceled})
	if _, err := errBackend.Execute(ctx, BackendRequest{
		JobID: "j3", RunID: "r3", TenantRef: "tenant-a", EnvironmentRef: "prod",
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		Sources: []string{"edr"}, QueryText: `edr`, QueryVersion: "v1", CorrelationID: "c3", ActorRef: "alice",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("P1-01: context.Canceled from PDP must propagate, got %v", err)
	}
	// Denied actor in backend readPolicy fails closed.
	resDenied, err := backend.Execute(ctx, BackendRequest{
		JobID: "j4", RunID: "r4", TenantRef: "tenant-a", EnvironmentRef: "prod",
		TimeStart: now.Add(-time.Hour), TimeEnd: now.Add(time.Minute),
		Sources: []string{"edr"}, QueryText: `edr`, QueryVersion: "v1", CorrelationID: "c4", ActorRef: "mallory",
	})
	if err != nil || len(resDenied.ResultRefs) != 0 || len(resDenied.FailedSources) != 1 || resDenied.FailedSources[0].Code != "source-unauthorized" {
		t.Fatalf("P1-01: unauthorized actor in backend must fail closed, got %+v err=%v", resDenied, err)
	}

	// P1-05: RecoverInterruptedRuns denies unauthorized OpJobRecover EVEN WHEN 0 jobs exist in store!
	auth := newAllowAllAuthorizer()
	auth.SetAllowed(OpJobRecover, false)
	orch, _ := NewAuthorizedOrchestrator(backend, auth)
	emptyJobStore := NewInMemorySearchJobStore()
	coord, _ := NewSearchJobCoordinator(orch, emptyJobStore, WithExecutionStore(execStore))
	if _, err := coord.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "unauth-actor", Rationale: "probe"}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P1-05: RecoverInterruptedRuns with 0 jobs must still enforce OpJobRecover upfront, got %v", err)
	}
	auth.SetAllowed(OpJobRecover, true)

	// Run a real completed job to test P1-04 & P2-03.
	job, err := coord.Create(ctx, Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Add(time.Minute).Format(time.RFC3339),
		Sources: []string{"edr"}, AuthorizedSources: []string{"edr"},
		Permissions:  []string{PermissionSearchExecute, PermissionQueryRead, PermissionSearchManage, PermissionSearchJobRead, PermissionTelemetryRead},
		QueryPresent: true, QueryValid: true, QueryText: `edr`, RequireQueryText: true,
		CorrelationID: "c-l2", QueryVersion: "v1",
	}, AuditContext{ActorRef: "alice", Rationale: "l2 regression"})
	if err != nil {
		t.Fatal(err)
	}
	job, err = coord.Execute(ctx, "tenant-a", job.ID, AuditContext{ActorRef: "alice", Rationale: "exec"})
	if err != nil {
		t.Fatal(err)
	}

	// P1-04: QueryAuthorizedResults with failing PDP error returns Incomplete + ErrTelemetryInfrastructure!
	pageErr, qErr := QueryAuthorizedResults(ctx, emptyJobStore, execStore, tel, now, ResultQueryRequest{
		ActorRef: "alice", Policy: erroringReadPolicy{err: errors.New("pdp-timeout")},
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, JobID: job.ID,
	})
	if !errors.Is(qErr, ErrTelemetryInfrastructure) || !pageErr.Incomplete || len(pageErr.ReadFailures) == 0 {
		t.Fatalf("P1-04: PDP error must yield Incomplete + ErrTelemetryInfrastructure, got page=%+v err=%v", pageErr, qErr)
	}

	// P2-03: PrepareCaseResultLink fails closed when Policy == nil, and rejects expired ExecutionStore!
	perms := []string{PermissionSearchJobRead, PermissionTelemetryRead, PermissionCaseManage}
	if _, err := PrepareCaseResultLink(ctx, emptyJobStore, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: nil, TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: perms, ActorRef: "alice",
		JobID: job.ID, CaseRef: "c1", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		Rationale: "nil policy", CorrelationID: "c-nil",
	}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P2-03: nil Policy in PrepareCaseResultLink must fail ErrOperationUnauthorized, got %v", err)
	}
	if _, err := PrepareCaseResultLink(ctx, emptyJobStore, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: rp, ExecutionStore: execStore, Now: func() time.Time { return now.Add(48 * time.Hour) },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: perms, ActorRef: "alice",
		JobID: job.ID, CaseRef: "c1", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		Rationale: "expired exec", CorrelationID: "c-exp",
	}); !errors.Is(err, ErrResultsExpired) {
		t.Fatalf("P2-03: expired ExecutionStore in PrepareCaseResultLink must fail ErrResultsExpired, got %v", err)
	}

	// P2-03: ValidateExecutionBinding rejects forged fields across ALL provenance bindings!
	rec, err := execStore.GetExecution(ctx, "tenant-a", job.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*QueryExecutionRecord){
		"forged-queryref": func(r *QueryExecutionRecord) { r.QueryRef = "forged-qref" },
		"forged-assetid":  func(r *QueryExecutionRecord) { r.SavedAssetID = "forged-asset" },
		"forged-actor":    func(r *QueryExecutionRecord) { r.ActorRef = "mallory" },
		"forged-tenant":   func(r *QueryExecutionRecord) { r.TenantRef = "tenant-b" },
		"forged-env":      func(r *QueryExecutionRecord) { r.EnvironmentRef = "staging" },
		"forged-jobid":    func(r *QueryExecutionRecord) { r.JobID = "other-job" },
		"forged-runid":    func(r *QueryExecutionRecord) { r.RunID = "other-run" },
		"forged-qver":     func(r *QueryExecutionRecord) { r.QueryVersion = "v999" },
		"forged-corr":     func(r *QueryExecutionRecord) { r.CorrelationID = "other-corr" },
		"forged-qtext":    func(r *QueryExecutionRecord) { r.QueryText = "tampered=1" },
	} {
		forged := rec
		mut(&forged)
		if err := ValidateExecutionBinding(job, forged); !errors.Is(err, ErrInvalidIdentity) {
			t.Fatalf("P2-03: ValidateExecutionBinding %s must fail ErrInvalidIdentity, got %v", name, err)
		}
	}
	// P1-05: RecoverInterruptedRuns skips unauthorized foreign-tenant running jobs without aborting caller's tenant recovery!
	mtStore := NewInMemorySearchJobStore()
	mtAuth := &tenantScopedRecoverAuth{allowedTenant: "tenant-a"}
	mtOrch, _ := NewAuthorizedOrchestrator(backend, mtAuth)
	mtCoord, _ := NewSearchJobCoordinator(mtOrch, mtStore, WithExecutionStore(execStore))
	mkRunning := func(ten, jid, rid string) SearchJob {
		return SearchJob{
			ID: jid, RunID: rid, State: JobRunning, Version: 2,
			ExecutionOwner: "dead-worker", ExecutionLeaseExpiresAt: now.Add(-time.Minute), ExecutionFence: 1,
			CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			Provenance: JobProvenance{
				TenantRef: ten, EnvironmentRef: "prod", QueryText: "edr", QueryVersion: "v1",
				CorrelationID: "c-" + jid, ActorRef: "alice",
				TimeStart: now.Add(-2 * time.Hour), TimeEnd: now, Sources: []string{"edr"},
			},
		}
	}
	mtStore.jobs[jobStoreKey{tenantRef: "tenant-a", jobID: "j-rec-a"}] = mkRunning("tenant-a", "j-rec-a", "r-rec-a")
	mtStore.jobs[jobStoreKey{tenantRef: "tenant-b", jobID: "j-rec-b"}] = mkRunning("tenant-b", "j-rec-b", "r-rec-b")
	recJobs, err := mtCoord.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "alice", Rationale: "tenant-a recover"})
	if err != nil {
		t.Fatalf("P1-05: multi-tenant RecoverInterruptedRuns should skip tenant-b and recover tenant-a, got err=%v", err)
	}
	if len(recJobs) != 1 || recJobs[0].ID != "j-rec-a" || recJobs[0].State != JobFailed {
		t.Fatalf("P1-05: expected only tenant-a job recovered to failed, got %+v", recJobs)
	}
	if bJob, _ := mtStore.Get(ctx, "tenant-b", "j-rec-b"); bJob.State != JobRunning {
		t.Fatalf("P1-05: unauthorized foreign tenant-b job must NOT be mutated, got state=%s", bJob.State)
	}
	// R2-P2-02: PrepareCaseResultLink MUST fail closed with ErrInvalidStore when ExecutionStore is nil!
	if _, err := PrepareCaseResultLink(ctx, emptyJobStore, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: rp, ExecutionStore: nil, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: perms, ActorRef: "alice",
		JobID: job.ID, CaseRef: "c1", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		Rationale: "nil exec store", CorrelationID: "c-nilexec",
	}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("R2-P2-02: nil ExecutionStore must fail ErrInvalidStore, got %v", err)
	}
	// P2-03: PrepareCaseResultLink fails closed when ExecutionStore has no matching execution record or binding fails.
	missingExecStore := NewInMemoryQueryExecutionStore()
	if _, err := PrepareCaseResultLink(ctx, emptyJobStore, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: rp, ExecutionStore: missingExecStore, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: perms, ActorRef: "alice",
		JobID: job.ID, CaseRef: "c1", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		Rationale: "missing exec", CorrelationID: "c-miss",
	}); !errors.Is(err, ErrResultsExpired) {
		t.Fatalf("P2-03: missing execution record must fail ErrResultsExpired, got %v", err)
	}
	// P2-03: PrepareCaseResultLink rejects source-unauthorized telemetry policy on selected result.
	if _, err := PrepareCaseResultLink(ctx, emptyJobStore, stubClass2Policy{allow: true}, CaseResultLinkRequest{
		Policy: rp, ExecutionStore: execStore, Now: func() time.Time { return now },
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"}, Permissions: perms, ActorRef: "mallory",
		JobID: job.ID, CaseRef: "c1", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		Rationale: "denied actor", CorrelationID: "c-deny",
	}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P2-03: unauthorized actor must fail ErrOperationUnauthorized, got %v", err)
	}

	// Deterministic fail-closed guards across store, binding, recovery, and handoff validation.
	var nilTel *InMemoryTelemetryEventStore
	var nilExec *InMemoryQueryExecutionStore
	var nilCoord *SearchJobCoordinator
	var nilRP *CanonicalTelemetryReadPolicy
	var nilBackend *DeterministicQueryBackend
	var nilCtx context.Context
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if nilBackend.currentReadPolicy() != nil {
		t.Fatal("nil backend currentReadPolicy must be nil")
	}
	nilRP.RevokeScope("alice", "tenant-a", "prod")
	if err := nilTel.SetSourceFreshness(ctx, SourceFreshness{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil SetSourceFreshness: %v", err)
	}
	if err := tel.SetSourceFreshness(nilCtx, SourceFreshness{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx SetSourceFreshness: %v", err)
	}
	if err := tel.SetSourceFreshness(cctx, SourceFreshness{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SetSourceFreshness: %v", err)
	}
	if err := tel.SetSourceFreshness(ctx, SourceFreshness{TenantRef: "*", Source: "edr"}); err == nil {
		t.Fatal("invalid SetSourceFreshness must fail")
	}
	if err := nilTel.PutEvent(ctx, TelemetryRecord{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil PutEvent: %v", err)
	}
	if err := tel.PutEvent(nilCtx, TelemetryRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx PutEvent: %v", err)
	}
	if err := tel.PutEvent(cctx, TelemetryRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PutEvent: %v", err)
	}
	if err := nilExec.SaveExecution(ctx, QueryExecutionRecord{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil SaveExecution: %v", err)
	}
	if err := execStore.SaveExecution(nilCtx, QueryExecutionRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx SaveExecution: %v", err)
	}
	if err := execStore.SaveExecution(cctx, QueryExecutionRecord{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SaveExecution: %v", err)
	}
	if _, err := nilCoord.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "a", Rationale: "r"}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord RecoverInterruptedRuns: %v", err)
	}
	if _, err := coord.RecoverInterruptedRuns(nilCtx, AuditContext{ActorRef: "a", Rationale: "r"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ctx RecoverInterruptedRuns: %v", err)
	}
	if _, err := coord.RecoverInterruptedRuns(cctx, AuditContext{ActorRef: "a", Rationale: "r"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RecoverInterruptedRuns: %v", err)
	}
	if _, err := coord.RecoverInterruptedRuns(ctx, AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("empty audit RecoverInterruptedRuns: %v", err)
	}
	unwiredCoord := &SearchJobCoordinator{store: emptyJobStore}
	if _, err := unwiredCoord.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "a", Rationale: "r"}); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("nil orchestrator RecoverInterruptedRuns must fail ErrOperationUnauthorized, got %v", err)
	}
	// ValidateExecutionBinding mismatched FailedSources length & entries!
	forgedFS := rec
	forgedFS.FailedSources = []SourceFailure{{Source: "edr", Code: "down"}}
	if err := ValidateExecutionBinding(job, forgedFS); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("mismatched FailedSources length must fail: %v", err)
	}
	jobWithFS := job
	jobWithFS.FailedSources = []SourceFailure{{Source: "edr", Code: "other"}}
	if err := ValidateExecutionBinding(jobWithFS, forgedFS); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("mismatched FailedSources entry must fail: %v", err)
	}
	// extractSafeFieldValue coverage across built-in & normalized fields.
	sampleRec := TelemetryRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", EventRef: "ev-1",
		SourceFields: map[string]string{"sf": "sv"}, NormalizedFields: map[string]string{"nf": "nv"},
	}
	if extractSafeFieldValue(sampleRec, "source") != "edr" ||
		extractSafeFieldValue(sampleRec, "event_ref") != "ev-1" ||
		extractSafeFieldValue(sampleRec, "nf") != "nv" ||
		extractSafeFieldValue(sampleRec, "sf") != "sv" ||
		extractSafeFieldValue(sampleRec, "absent") != "" {
		t.Fatal("extractSafeFieldValue mismatch")
	}
	// validateCaseLinkDraft negative branches.
	if err := validateCaseLinkDraft(CaseResultLinkDraft{}); err == nil {
		t.Fatal("empty CaseResultLinkDraft must fail")
	}
	badDraft := CaseResultLinkDraft{
		DraftID: "d1", TenantRef: "tenant-a", EnvironmentRef: "prod", CaseRef: "c1",
		JobID: "j1", RunID: "r1", QueryVersion: "v1", QueryText: "edr", ActorRef: "alice",
		Rationale: "r", CorrelationID: "c", SelectedResults: []ResultReference{{Source: "edr", Ref: "ev-1"}},
		PreparedAt: now, ExpiresAt: now.Add(time.Hour), EventMutated: true,
	}
	badDraft.PayloadDigest = ComputeCaseResultLinkDigest(badDraft)
	if err := validateCaseLinkDraft(badDraft); err == nil {
		t.Fatal("EventMutated=true CaseResultLinkDraft must fail")
	}
}

type tenantScopedRecoverAuth struct{ allowedTenant string }

func (a *tenantScopedRecoverAuth) AuthorizeOperation(_ context.Context, req OperationAuthRequest) error {
	if req.Operation == OpJobRecover && (req.TenantRef == "" || req.TenantRef == a.allowedTenant) {
		return nil
	}
	return ErrOperationUnauthorized
}

func hbCoordErrCheck(ctx context.Context) error {
	auth := newAllowAllAuthorizer()
	orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}, auth)
	c, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
	if err := c.AuthorizeSourceRead(ctx, "*", "tenant-a", "env-prod", []string{"s1"}); !errors.Is(err, ErrOperationUnauthorized) {
		return errors.New("wildcard actor AuthorizeSourceRead should fail")
	}
	if err := c.AuthorizeSourceRead(ctx, "analyst-1", "tenant-a", "env-prod", []string{"*"}); !errors.Is(err, ErrOperationUnauthorized) {
		return errors.New("wildcard source AuthorizeSourceRead should fail")
	}
	return nil
}
