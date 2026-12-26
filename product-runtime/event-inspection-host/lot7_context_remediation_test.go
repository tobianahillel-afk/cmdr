package inspectionhost

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

func TestLot7CTX01Through03InspectionRouteRegistryDestinationAuthAndSearchJobReturn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC()

	// CTX-02: Verify InspectionRouteRegistry exposes ALL 13 mounted HTTP routes from NewUnifiedInvestigateHandlerWithPages!
	reg := InspectionRouteRegistry()
	mounted := MountedRoutes()
	if len(mounted) != 13 {
		t.Fatalf("expected 13 mounted HTTP routes, got %d", len(mounted))
	}
	for _, entry := range mounted {
		if !reg.IsMountedHTTP(entry.Path) {
			t.Fatalf("CTX-02: mounted route %q not recognized as mounted-http", entry.Path)
		}
	}
	if entry, _, ok := reg.Lookup("/investigate/event-search"); !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP {
		t.Fatalf("CTX-02: /investigate/event-search must be SurfaceMountedHTTP, got %+v ok=%v", entry, ok)
	}
	if entry, _, ok := reg.Lookup("/investigate/jobs"); !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP {
		t.Fatalf("CTX-02: /investigate/jobs must be SurfaceMountedHTTP, got %+v ok=%v", entry, ok)
	}
	if _, _, ok := reg.Lookup("/investigate/nonexistent"); ok {
		t.Fatal("CTX-02: unregistered route must not exist in InspectionRouteRegistry")
	}

	// CTX-01: Zero-grant session with empty ReturnOrigin and forged AuthorizationAllow MUST fail closed!
	pol := NewCanonicalInspectionAccessPolicy()
	sess := Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	if denied := ProjectInspectionContext(ctx, sess, pol, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}); denied.State != contextenvelope.StatePermissionDenied || denied.ServerAuthorized {
		t.Fatalf("CTX-01: zero-grant inspection session must fail closed even with empty ReturnOrigin, got %+v", denied)
	}

	// Seed real durable FileSearchJobStore + FileQueryExecutionStore to verify CTX-03 Search Job return checks!
	jobStore, err := eventsearch.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	if err != nil {
		t.Fatalf("NewFileSearchJobStore: %v", err)
	}
	execStore, err := eventsearch.NewFileQueryExecutionStore(filepath.Join(dir, "execs.json"))
	if err != nil {
		t.Fatalf("NewFileQueryExecutionStore: %v", err)
	}
	job := eventsearch.SearchJob{
		ID: "job-lot7", RunID: "run-lot7", State: eventsearch.JobQueued, Version: 1,
		Provenance: eventsearch.JobProvenance{
			TenantRef: "tenant-a", EnvironmentRef: "prod",
			Sources: []string{"edr"}, QueryRef: "q-1", QueryVersion: "v1",
			QueryText:     `source.ip="198.51.100.7"`,
			CorrelationID: "corr-1", TimeStart: now.Add(-time.Hour), TimeEnd: now,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := jobStore.Create(ctx, job); err != nil {
		t.Fatalf("jobStore.Create: %v", err)
	}
	job.State = eventsearch.JobRunning
	job.Version = 2
	if job, err = jobStore.CompareAndSwap(ctx, 1, job); err != nil {
		t.Fatalf("jobStore.CompareAndSwap running: %v", err)
	}
	job.State = eventsearch.JobCompleted
	job.Version = 3
	job.ResultRefs = []eventsearch.ResultReference{{Source: "edr", Ref: "ev-1"}}
	if _, err := jobStore.CompareAndSwap(ctx, 2, job); err != nil {
		t.Fatalf("jobStore.CompareAndSwap completed: %v", err)
	}
	execRec := eventsearch.QueryExecutionRecord{
		JobID: "job-lot7", RunID: "run-lot7", TenantRef: "tenant-a", EnvironmentRef: "prod",
		QueryRef: "q-1", ActorRef: "inv-1", QueryText: `source.ip="198.51.100.7"`,
		RequestedSources: []string{"edr"}, CompletedSources: []string{"edr"},
		ResultRefs:   []eventsearch.ResultReference{{Source: "edr", Ref: "ev-1"}},
		QueryVersion: "v1", CorrelationID: "corr-1",
		TimeStart: now.Add(-time.Hour), TimeEnd: now,
		ExecutedAt: now, ExpiresAt: now.Add(15 * time.Minute),
	}
	if err := execStore.SaveExecution(ctx, execRec); err != nil {
		t.Fatalf("execStore.SaveExecution: %v", err)
	}

	pol.Grant("inv-1", "tenant-a", "prod", eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowSource("inv-1", "tenant-a", "prod", "edr")
	authz := NewInspectionReturnRouteAuthorizer(sess, pol).WithStores(jobStore, execStore)
	if len(authz.RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("expected RouteRegistry accessor to return inspection registry")
	}

	// P1-4 Regression: /investigate/event-search/cancel MUST fail closed with Execute alone (requires PermissionSearchManage + JobRead)!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "event-search", EmbeddedObjectRefs: []string{"cancel"},
	}); d.Allowed {
		t.Fatalf("P1-4: /investigate/event-search/cancel without PermissionSearchManage must fail closed, got %+v", d)
	}
	pol.Grant("inv-1", "tenant-a", "prod", eventsearch.PermissionSearchManage)
	// Mounted event-search sub-routes (execute, cancel, retry, status, results) allowed with live grants!
	for _, sub := range []string{"execute", "cancel", "retry", "status", "results"} {
		if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
			Collection: "event-search", EmbeddedObjectRefs: []string{sub},
		}); !d.Allowed {
			t.Fatalf("expected /investigate/event-search/%s allowed, got %+v", sub, d)
		}
	}
	// P2-3 Regression: empty EnvironmentRef MUST fail closed in InspectionReturnRouteAuthorizer.AuthorizeReturnRoute!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "investigate", Collection: "event-search",
	}); d.Allowed {
		t.Fatalf("P2-3: empty EnvironmentRef must fail closed on InspectionReturnRouteAuthorizer, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "investigate", Collection: "event-inspection",
	}); d.Allowed {
		t.Fatalf("P2-3: empty EnvironmentRef must fail closed on /investigate/event-inspection, got %+v", d)
	}

	// Valid Search Job return allowed!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"job-lot7"},
	}); !d.Allowed {
		t.Fatalf("expected /investigate/jobs/job-lot7 allowed, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs",
	}); !d.Allowed {
		t.Fatalf("expected /investigate/jobs root allowed, got %+v", d)
	}

	// CTX-03: Expired execution TTL denies /investigate/jobs/job-lot7!
	authz.now = func() time.Time { return now.Add(time.Hour) }
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"job-lot7"},
	}); d.Allowed || d.SafeFallbackRoute != "/investigate/event-search" {
		t.Fatalf("CTX-03: expired Search Job must deny with fallback, got %+v", d)
	}
	authz.now = func() time.Time { return now }

	// CTX-03: Missing PermissionTelemetryRead denies /investigate/jobs/job-lot7!
	pol.RevokePermission("inv-1", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"job-lot7"},
	}); d.Allowed {
		t.Fatalf("CTX-03: missing PermissionTelemetryRead must deny Search Job return, got %+v", d)
	}
	pol.Grant("inv-1", "tenant-a", "prod", eventsearch.PermissionTelemetryRead)

	// CTX-03: Revoked source denies /investigate/jobs/job-lot7!
	pol.RevokeSource("inv-1", "tenant-a", "prod", "edr")
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"job-lot7"},
	}); d.Allowed {
		t.Fatalf("CTX-03: revoked source must deny Search Job return, got %+v", d)
	}

	// Direct pivotReturnAuthorizer (searchPreVerified=false) enforces live SearchOwner check!
	sOwner, searchOwner, _ := standardOwners()
	searchOwner.allowed = false
	pAuth := pivotReturnAuthorizer{
		session: sOwner.scope,
		req:     standardRequest(),
		search:  searchOwner,
	}
	if len(pAuth.RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("pivotReturnAuthorizer must expose inspection registry")
	}
	if d, _ := pAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Investigate", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); d.Allowed {
		t.Fatal("CTX-01: denied SearchOwner must deny pivot destination context")
	}
	if d, _ := pAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search",
	}); d.Allowed {
		t.Fatal("CTX-01: denied SearchOwner must deny pivot return route")
	}
	// Allowed live pivotReturnAuthorizer (searchPreVerified=false) + cancelled/foreign/bad-scope fail-closed branches!
	searchOwner.allowed = true
	if d, _ := pAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Investigate", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); !d.Allowed || !d.ContextFresh {
		t.Fatalf("expected live pivot destination allowed, got %+v", d)
	}
	if d, _ := pAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search",
	}); !d.Allowed {
		t.Fatalf("expected live pivot return route allowed, got %+v", d)
	}
	if d, _ := pAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Command", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); d.Allowed {
		t.Fatal("foreign destination product must fail closed on pivotReturnAuthorizer")
	}
	if d, _ := pAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Investigate", DestinationTenantRef: "tenant-b", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
	}); d.Allowed {
		t.Fatal("cross-tenant must fail closed on pivotReturnAuthorizer")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := pAuth.AuthorizeDestinationContext(cctx, contextenvelope.DestinationContextAuthRequest{}); d.Allowed {
		t.Fatal("cancelled ctx must fail closed")
	}
	if d, _ := pAuth.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{}); d.Allowed {
		t.Fatal("cancelled ctx must fail closed on return route")
	}
	// Additional nil/invalid/edge branches on InspectionReturnRouteAuthorizer, EvaluateInspectionReturn, and isTerminalSearchState!
	var nilAuthz *InspectionReturnRouteAuthorizer
	if nilAuthz.WithStores(jobStore, execStore) != nil {
		t.Fatal("nil authorizer WithStores must return nil")
	}
	if d, _ := nilAuthz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny destination context")
	}
	if d, _ := nilAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny return route")
	}
	if ev := EvaluateInspectionReturn(ctx, sess, nil, []string{"tenant-a"}, contextenvelope.Result{}); ev.Allowed || ev.Reason != "session-scope-invalid" {
		t.Fatalf("nil policy EvaluateInspectionReturn must fail closed, got %+v", ev)
	}
	// Missing stores on jobs/<id> and unknown job ID fail closed!
	pol.AllowSource("inv-1", "tenant-a", "prod", "edr")
	if d, _ := NewInspectionReturnRouteAuthorizer(sess, pol).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"job-lot7"},
	}); d.Allowed {
		t.Fatal("jobs/<id> without wired stores must fail closed")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{"missing-job"},
	}); d.Allowed {
		t.Fatal("missing job ID must fail closed")
	}
	if isTerminalSearchState(eventsearch.SearchJob{State: eventsearch.JobCompleted}) ||
		!isTerminalSearchState(eventsearch.SearchJob{ID: "j1", State: eventsearch.JobCompleted}) ||
		!isTerminalSearchState(eventsearch.SearchJob{ID: "j1", State: eventsearch.JobFailed}) ||
		!isTerminalSearchState(eventsearch.SearchJob{ID: "j1", State: eventsearch.JobPartial}) ||
		!isTerminalSearchState(eventsearch.SearchJob{ID: "j1", State: eventsearch.JobCancelled}) ||
		isTerminalSearchState(eventsearch.SearchJob{ID: "j1", State: eventsearch.JobQueued}) {
		t.Fatal("unexpected isTerminalSearchState classification")
	}
}
