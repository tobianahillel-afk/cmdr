package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type liveCaseVerifier struct {
	mu    sync.RWMutex
	cases map[string]bool
}

func (v *liveCaseVerifier) VerifyCaseTarget(_ context.Context, tenantRef, envRef, caseRef, _ string) (bool, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.cases[tenantRef+"/"+envRef+"/"+caseRef], nil
}

type liveClass2Policy struct{}

func (liveClass2Policy) CheckClass2Authority(_ context.Context, req inspection.Class2PolicyRequest) (bool, string, error) {
	return req.TenantRef == "tenant-a" && req.EnvironmentID == "prod", "", nil
}

type liveAuditRecorder struct {
	mu     sync.Mutex
	events []inspectionhost.InspectionActionAudit
}

func (r *liveAuditRecorder) RecordInspectionActionAudit(_ context.Context, ev inspectionhost.InspectionActionAudit) error {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	return nil
}

// Live loopback fixture backed by the REAL durable Go stack:
// FileTelemetryEventStore, FileQueryExecutionStore, FileSearchJobStore, FileInspectionHandoffStore,
// DeterministicQueryBackend, SearchJobCoordinator, CanonicalInspectionAccessPolicy,
// VerifiedSessionResolver, SearchJobStoreOwner (with QueryExecutionStore), TelemetryStoreOwner,
// and NewUnifiedInvestigateHandler (INV-S08 / INV-S09 / INV-S12).
func main() {
	token := strings.TrimSpace(os.Getenv("CMDR_TEST_BEARER"))
	adminSecret := strings.TrimSpace(os.Getenv("CMDR_LIVE_FIXTURE_ADMIN"))
	if len(token) < 16 || len(adminSecret) < 16 {
		os.Exit(2)
	}
	dir, err := os.MkdirTemp("", "cmdr-live-investigate-*")
	if err != nil {
		os.Exit(2)
	}
	defer os.RemoveAll(dir)

	var clockMu sync.Mutex
	clockNow := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clockNow
	}

	ctx := context.Background()
	telStore, err := eventsearch.NewFileTelemetryEventStore(filepath.Join(dir, "tel.json"))
	if err != nil {
		os.Exit(2)
	}
	execStore, err := eventsearch.NewFileQueryExecutionStore(filepath.Join(dir, "exec.json"))
	if err != nil {
		os.Exit(2)
	}
	jobStore, err := eventsearch.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	if err != nil {
		os.Exit(2)
	}
	handoffStore, err := inspection.NewFileInspectionHandoffStore(filepath.Join(dir, "handoffs.json"))
	if err != nil {
		os.Exit(2)
	}

	// Seed colliding EventRef ("ev-shared") across TWO distinct sources (edr & cloud) plus a down source (firewall)!
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-shared", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		DataSourceRef: "ds-edr", SourceKind: "edr", ParserRef: "parser-edr", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: clockNow.Add(-15 * time.Minute), IngestedAt: clockNow.Add(-14 * time.Minute),
		SourceFields:        map[string]string{"host": "wkst-edr-01", "secret_col": "TOP-SECRET-VALUE", "action": "login"},
		NormalizedFields:    map[string]string{"event.action": "login"},
		MissingFields:       []string{"secret_col", "network.server.ip"},
		RawPayload:          []byte(`{"raw":"TOP-SECRET-VALUE","host":"wkst-edr-01"}`),
		RenderedPayload:     []byte(`rendered login TOP-SECRET-VALUE`),
		RawDerivedSensitive: map[string]string{"raw_cmd": "whoami"},
		Enrichments: []eventsearch.TelemetryEnrichment{
			{Producer: "geo", Version: "v1", Freshness: "fresh", Values: map[string]string{"country": "FR"}},
		},
	})
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-shared", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "cloud",
		DataSourceRef: "ds-cloud", SourceKind: "cloud", ParserRef: "parser-cloud", ParserVersion: "1.0", ParserStatus: "ok",
		OccurredAt: clockNow.Add(-10 * time.Minute), IngestedAt: clockNow.Add(-9 * time.Minute),
		SourceFields:     map[string]string{"host": "wkst-cloud-02", "action": "login"},
		NormalizedFields: map[string]string{"event.action": "login"},
		RawPayload:       []byte(`{"cloud":"ok"}`),
		RenderedPayload:  []byte(`cloud login ok`),
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, CheckedAt: clockNow.Add(-time.Minute), ExpiresAt: clockNow.Add(30 * time.Minute),
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "cloud",
		Available: true, Stale: true, CheckedAt: clockNow.Add(-20 * time.Minute), ExpiresAt: clockNow.Add(-5 * time.Minute),
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "firewall",
		Available: false, CheckedAt: clockNow, FailureCode: "upstream-timeout",
	})

	pol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	pol.Grant("analyst-1", "tenant-a", "prod",
		eventsearch.PermissionSearchExecute,
		eventsearch.PermissionQueryRead,
		eventsearch.PermissionSearchManage,
		eventsearch.PermissionSearchJobRead,
		eventsearch.PermissionTelemetryRead,
		inspection.PermissionCaseManage,
		inspection.PermissionArtifactManage,
		inspection.PermissionEvidenceManage,
	)
	pol.AllowSource("analyst-1", "tenant-a", "prod", "edr")
	pol.AllowSource("analyst-1", "tenant-a", "prod", "cloud")
	pol.AllowSource("analyst-1", "tenant-a", "prod", "firewall")
	pol.AllowRawAccess("analyst-1", "tenant-a", "prod")
	pol.AllowRenderedAccess("analyst-1", "tenant-a", "prod")
	pol.AllowPivotDraft("analyst-1", "tenant-a", "prod")
	pol.SetRedactedFields("analyst-1", "tenant-a", "prod", "edr", "secret_col")

	sessions := inspectionhost.NewVerifiedSessionResolver().WithClock(nowFn)
	if err := sessions.RegisterSession(token, inspectionhost.Session{
		Principal: "analyst-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, clockNow.Add(2*time.Hour)); err != nil {
		os.Exit(2)
	}

	backend, _ := eventsearch.NewDeterministicQueryBackend(telStore, execStore)
	backend.WithClock(nowFn).WithResultTTL(15 * time.Minute).WithReadPolicy(pol)
	orch, _ := eventsearch.NewAuthorizedOrchestrator(backend, pol)
	coord, _ := eventsearch.NewSearchJobCoordinator(orch, jobStore, eventsearch.WithExecutionStore(execStore))

	searchOwner, _ := inspectionhost.NewSearchJobStoreOwner(jobStore, pol)
	searchOwner.WithExecutionStore(execStore).WithClock(nowFn)
	telOwner, _ := inspectionhost.NewTelemetryStoreOwner(telStore, pol)
	telOwner.WithClock(nowFn)

	inspHandler, _ := inspectionhost.NewHandlerWithPivotAuthorizer(sessions, searchOwner, telOwner, pol)
	searchHandler, _ := inspectionhost.NewSearchHandler(inspectionhost.SearchHTTPConfig{
		Sessions: sessions, Coordinator: coord, JobStore: jobStore, ExecStore: execStore,
		Events: telStore, ReadPolicy: pol, Policy: pol, Now: nowFn,
	})
	caseVerifier := &liveCaseVerifier{cases: map[string]bool{"tenant-a/prod/case-42": true}}
	auditRec := &liveAuditRecorder{}
	actionsHandler, _ := inspectionhost.NewActionsHandler(inspectionhost.InspectionActionsConfig{
		Sessions: sessions, Search: searchOwner, Events: telOwner, Policy: pol,
		Class2Policy: liveClass2Policy{}, CaseVerifier: caseVerifier,
		HandoffStore: handoffStore, AuditRecorder: auditRec, Now: nowFn,
	})
	unified := inspectionhost.NewUnifiedInvestigateHandler(inspHandler, searchHandler, actionsHandler)

	mux := http.NewServeMux()
	mux.Handle("/", unified)
	// Test-only loopback control plane gated behind CMDR_LIVE_FIXTURE_ADMIN for live revocation & clock advance!
	mux.HandleFunc("/__test/control", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Fixture-Admin") != adminSecret || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var cmd struct {
			Action         string `json:"action"`
			Source         string `json:"source"`
			AdvanceMinutes int    `json:"advanceMinutes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch cmd.Action {
		case "revoke-source":
			pol.RevokeSource("analyst-1", "tenant-a", "prod", cmd.Source)
		case "allow-source":
			pol.AllowSource("analyst-1", "tenant-a", "prod", cmd.Source)
		case "revoke-pivot":
			pol.RevokePivotDraft("analyst-1", "tenant-a", "prod")
		case "allow-pivot":
			pol.AllowPivotDraft("analyst-1", "tenant-a", "prod")
		case "advance-clock":
			clockMu.Lock()
			clockNow = clockNow.Add(time.Duration(cmd.AdvanceMinutes) * time.Minute)
			clockMu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	fmt.Printf("http://%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	_ = srv.Serve(ln)
}
