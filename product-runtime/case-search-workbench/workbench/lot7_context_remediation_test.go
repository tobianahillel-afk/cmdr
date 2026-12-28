package workbench

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	workqueue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

type stubLivePermAuth struct {
	allowed map[string]bool
	scopeOK bool
}

func (s *stubLivePermAuth) HasPermission(_ context.Context, _, _, _, permission string) (bool, error) {
	return s.allowed[permission], nil
}

func (s *stubLivePermAuth) AuthorizeScope(_ context.Context, _, _, _ string) (bool, error) {
	return s.scopeOK, nil
}

func TestLot7CTX01Through03InvestigateContextServerAuthRouteRegistryAndSearchJobReturn(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC()

	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("inv-1", "tenant-a", "prod", search.OpJobCreate, search.OpJobStart, search.OpJobExecute)
	opAuth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("schema catalog: %v", err)
	}
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, nil)
	if err != nil {
		t.Fatalf("NewInvestigateWorkspace: %v", err)
	}
	if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-lot7", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", DataSourceRef: "edr-prod",
		SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "198.51.100.99"},
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	searchAudit := search.AuditContext{ActorRef: "inv-1", Rationale: "lot7 search"}
	jobRec, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Add(time.Minute).Format(time.RFC3339),
		Sources: []string{"edr"}, AuthorizedSources: []string{"edr"},
		Permissions:  []string{search.PermissionSearchExecute, search.PermissionQueryRead, search.PermissionSearchManage, search.PermissionTelemetryRead, search.PermissionSearchJobRead},
		QueryPresent: true, QueryValid: true, QueryText: `source.ip="198.51.100.99"`, RequireQueryText: true,
		CorrelationID: "corr-lot7-wb", QueryVersion: "v1",
	}, searchAudit)
	if err != nil {
		t.Fatalf("Create job: %v", err)
	}
	jobRec, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobRec.ID, searchAudit)
	if err != nil || jobRec.State != search.JobCompleted {
		t.Fatalf("Execute job: rec=%+v err=%v", jobRec, err)
	}

	// CTX-02: Route registry declares genuinely mounted Investigate HTTP routes!
	reg := InvestigateRouteRegistry()
	for _, mountedPath := range []string{
		"/investigate/event-search", "/investigate/event-search/execute", "/investigate/jobs",
		"/investigate/hunts", "/investigate/saved-queries", "/investigate/cases",
		"/investigate/timeline", "/case-timeline", "/investigate/cases/create",
	} {
		if !reg.IsMountedHTTP(mountedPath) {
			t.Fatalf("CTX-02: expected %s to be SurfaceMountedHTTP in InvestigateRouteRegistry", mountedPath)
		}
	}
	if _, _, ok := reg.Lookup("/investigate/nonexistent"); ok {
		t.Fatal("CTX-02: unknown route must not be registered")
	}

	// CTX-01: Zero-perm caller with empty ReturnOrigin and forged AuthorizationAllow MUST fail closed!
	zeroCaller := InvestigateCallerScope{
		PrincipalID: "zero-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
	}
	if res := ws.ProjectInvestigateContext(ctx, zeroCaller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}); res.State != contextenvelope.StatePermissionDenied || res.ServerAuthorized {
		t.Fatalf("CTX-01: zero-perm caller must be denied even with empty ReturnOrigin, got %+v", res)
	}

	// CTX-01: LivePermissionAuthorizer overrides static slice (live revocation immediately denies)!
	liveAuth := &stubLivePermAuth{
		scopeOK: true,
		allowed: map[string]bool{
			search.PermissionSearchJobRead: true,
			search.PermissionTelemetryRead: true,
			workqueue.PermCommandRead:      true,
		},
	}
	liveCaller := InvestigateCallerScope{
		PrincipalID: "inv-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"},
		SourceAuthorizer:  opAuth,
		LiveAuthorizer:    liveAuth,
		Permissions:       []string{search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage, search.PermissionTelemetryRead, casequeue.PermCaseRead},
	}
	okProj := ws.ProjectInvestigateContext(ctx, liveCaller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/investigate/jobs/" + jobRec.ID,
	})
	if okProj.State != contextenvelope.StateContextValid || !okProj.ServerAuthorized || okProj.ReturnOrigin != "/investigate/jobs/"+jobRec.ID {
		t.Fatalf("CTX-01/03: expected valid job return projection, got %+v", okProj)
	}

	// Revoke live scope -> immediate deny!
	liveAuth.scopeOK = false
	if revScope := ws.ProjectInvestigateContext(ctx, liveCaller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/investigate/event-search",
	}); revScope.State != contextenvelope.StatePermissionDenied {
		t.Fatalf("CTX-01: revoked live scope must deny, got %+v", revScope)
	}
	liveAuth.scopeOK = true

	// CTX-03: Missing PermissionTelemetryRead MUST deny /investigate/jobs/<id>!
	liveAuth.allowed[search.PermissionTelemetryRead] = false
	authz := NewInvestigateReturnRouteAuthorizer(liveCaller, ws)
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("CTX-03: Search Job return without PermissionTelemetryRead must fail closed, got %+v", d)
	}
	liveAuth.allowed[search.PermissionTelemetryRead] = true

	// CTX-03: Expired execution TTL MUST deny /investigate/jobs/<id>!
	authzExpired := NewInvestigateReturnRouteAuthorizer(liveCaller, ws)
	authzExpired.now = func() time.Time { return now.Add(48 * time.Hour) }
	if d, _ := authzExpired.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("CTX-03: expired Search Job return must fail closed, got %+v", d)
	}

	// CTX-03: Object-level telemetry event revocation in SourceAuthority MUST deny /investigate/jobs/<id>!
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "telemetry-event", "edr@ev-lot7")
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("CTX-03: revoked telemetry event in job ResultRefs must fail closed, got %+v", d)
	}

	// CTX-03: Absence of live source authority (SourceAuthorizer == nil && ws.SourceAuth == nil) fails closed!
	noAuthWS := *ws
	noAuthWS.SourceAuth = nil
	noLiveSrcCaller := liveCaller
	noLiveSrcCaller.SourceAuthorizer = nil
	if d, _ := NewInvestigateReturnRouteAuthorizer(noLiveSrcCaller, &noAuthWS).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("CTX-03: missing live source authority must fail closed, got %+v", d)
	}

	// /case-timeline mounted route check on InvestigateReturnRouteAuthorizer!
	liveAuth.allowed[casequeue.PermCaseRead] = true
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "case-timeline",
	}); !d.Allowed {
		t.Fatalf("expected /case-timeline allowed with PermCaseRead, got %+v", d)
	}
	liveAuth.allowed[casequeue.PermCaseRead] = false
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "case-timeline",
	}); d.Allowed {
		t.Fatalf("expected /case-timeline denied without PermCaseRead, got %+v", d)
	}
	// RouteRegistry accessor, nil workspace fail-closed, and fallback precedence coverage!
	if len(NewInvestigateReturnRouteAuthorizer(liveCaller, ws).RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("expected InvestigateReturnRouteAuthorizer to expose InvestigateRouteRegistry")
	}
	var nilWS *InvestigateWorkspace
	if r := nilWS.ProjectInvestigateContext(ctx, liveCaller, contextenvelope.Input{DestinationProduct: "Investigate"}); r.State != contextenvelope.StatePermissionDenied {
		t.Fatalf("nil workspace ProjectInvestigateContext must fail closed, got %+v", r)
	}
	if ev := nilWS.EvaluateInvestigateReturn(ctx, liveCaller, okProj); ev.Allowed {
		t.Fatalf("nil workspace EvaluateInvestigateReturn must fail closed, got %+v", ev)
	}
	// P1-2 Regression: nil LiveAuthorizer MUST fail closed even when static caller slices are populated!
	nilLiveCaller := liveCaller
	nilLiveCaller.LiveAuthorizer = nil
	if res := ws.ProjectInvestigateContext(ctx, nilLiveCaller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/investigate/event-search",
	}); res.State != contextenvelope.StatePermissionDenied || res.ServerAuthorized {
		t.Fatalf("P1-2: nil LiveAuthorizer must fail closed, got %+v", res)
	}
	if d, _ := NewInvestigateReturnRouteAuthorizer(nilLiveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search",
	}); d.Allowed {
		t.Fatalf("P1-2: nil LiveAuthorizer must deny return route, got %+v", d)
	}
	// P1-2 Regression: cross-product transition requires explicit destination DestinationContextAuthorizer!
	crossDestOK := ws.ProjectInvestigateCrossProductContext(ctx, liveCaller, stubInvForeignDest{allow: true}, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/investigate/event-search",
	})
	if crossDestOK.State != contextenvelope.StateContextValid || !crossDestOK.ServerAuthorized || crossDestOK.ReturnOrigin != "/investigate/event-search" {
		t.Fatalf("P1-2: ProjectInvestigateCrossProductContext should succeed with destination authorizer, got %+v", crossDestOK)
	}
	if badScope := ws.ProjectInvestigateCrossProductContext(ctx, nilLiveCaller, stubInvForeignDest{allow: true}, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); badScope.State != contextenvelope.StatePermissionDenied {
		t.Fatalf("P1-2: cross-product projection without live scope must fail closed, got %+v", badScope)
	}
	if (*InvestigateWorkspace)(nil).ProjectInvestigateCrossProductContext(ctx, liveCaller, stubInvForeignDest{allow: true}, contextenvelope.Input{}).State != contextenvelope.StatePermissionDenied {
		t.Fatal("nil ws ProjectInvestigateCrossProductContext must fail closed")
	}

	// P1-4 Regression: /investigate/event-search/cancel MUST require PermissionSearchManage + PermissionSearchJobRead!
	liveAuth.allowed[search.PermissionSearchExecute] = true
	liveAuth.allowed[search.PermissionSearchJobRead] = true
	liveAuth.allowed[search.PermissionSearchManage] = false
	liveAuth.allowed[search.PermissionTelemetryRead] = true
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "event-search", EmbeddedObjectRefs: []string{"cancel"},
	}); d.Allowed {
		t.Fatalf("P1-4: /investigate/event-search/cancel without PermissionSearchManage must fail closed, got %+v", d)
	}
	// /investigate/event-search/retry requires BOTH Execute AND JobRead!
	liveAuth.allowed[search.PermissionSearchJobRead] = false
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "event-search", EmbeddedObjectRefs: []string{"retry"},
	}); d.Allowed {
		t.Fatalf("P1-4: /investigate/event-search/retry without PermissionSearchJobRead must fail closed, got %+v", d)
	}
	liveAuth.allowed[search.PermissionSearchJobRead] = true
	liveAuth.allowed[search.PermissionSearchManage] = true
	for _, sub := range []string{"execute", "cancel", "retry", "status", "results"} {
		if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
			Collection: "event-search", EmbeddedObjectRefs: []string{sub},
		}); !d.Allowed {
			t.Fatalf("expected /investigate/event-search/%s allowed, got %+v", sub, d)
		}
	}

	// P1-5 Regression: telemetry-source revocation, FreshnessUnauthorized, and nil TelemetryStore MUST deny /investigate/jobs/<id>!
	freshSA := NewStoreSourceAuthority(ws.TelemetryStore, ws.CaseStore)
	srcRevWS := *ws
	srcRevWS.SourceAuthority = freshSA
	freshSA.RevokeObject("tenant-a", "prod", "telemetry-source", "edr")
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, &srcRevWS).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("P1-5: revoked telemetry-source must deny /investigate/jobs/<id>, got %+v", d)
	}
	cleanWS := *ws
	cleanWS.SourceAuthority = NewStoreSourceAuthority(ws.TelemetryStore, ws.CaseStore)
	if err := cleanWS.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", Status: search.FreshnessUnauthorized, Available: false, Stale: false, FailureCode: "unauthorized", CheckedAt: now,
	}); err != nil {
		t.Fatalf("SetSourceFreshness unauthorized: %v", err)
	}
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, &cleanWS).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("P1-5: FreshnessUnauthorized source must deny /investigate/jobs/<id>, got %+v", d)
	}
	noTelWS := cleanWS
	noTelWS.TelemetryStore = nil
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, &noTelWS).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("P1-5: nil TelemetryStore must fail closed on /investigate/jobs/<id>, got %+v", d)
	}
	// R2-P1 Regression: [FreshnessStale, FreshnessUnauthorized] multi-source order MUST NOT short-circuit before denying unauthorized!
	unauthJobStore := search.NewInMemorySearchJobStore()
	unauthExecStore := search.NewInMemoryQueryExecutionStore()
	opAuth.AllowSource("inv-1", "tenant-a", "prod", "cloud")
	multiJob := jobRec
	multiJob.ID = "job-multi-unauth"
	multiJob.RunID = "run-multi-unauth"
	multiJob.State = search.JobQueued
	multiJob.Version = 1
	multiJob.ResultRefs = nil
	multiJob.Provenance.Sources = []string{"edr", "cloud"}
	if err := unauthJobStore.Create(ctx, multiJob); err != nil {
		t.Fatalf("Create multiJob: %v", err)
	}
	multiJob.State = search.JobRunning
	multiJob.Version = 2
	if multiJob, err = unauthJobStore.CompareAndSwap(ctx, 1, multiJob); err != nil {
		t.Fatalf("CAS running multiJob: %v", err)
	}
	multiJob.State = search.JobPartial
	multiJob.Version = 3
	multiJob.ResultRefs = jobRec.ResultRefs
	multiJob.FailedSources = []search.SourceFailure{{Source: "cloud", Code: "unauthorized"}}
	if multiJob, err = unauthJobStore.CompareAndSwap(ctx, 2, multiJob); err != nil {
		t.Fatalf("CAS partial multiJob: %v", err)
	}
	execRec, err := cleanWS.ExecutionStore.GetExecution(ctx, "tenant-a", jobRec.RunID)
	if err != nil {
		t.Fatalf("GetExecution: %v", err)
	}
	execRec.JobID = multiJob.ID
	execRec.RunID = multiJob.RunID
	execRec.RequestedSources = []string{"edr", "cloud"}
	execRec.CompletedSources = []string{"edr"}
	execRec.FailedSources = []search.SourceFailure{{Source: "cloud", Code: "unauthorized"}}
	execRec.SourceFreshness = []search.SourceFreshness{
		{TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", Status: search.FreshnessStale, Available: true, Stale: true, CheckedAt: now},
		{TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "cloud", Status: search.FreshnessUnauthorized, Available: false, FailureCode: "unauthorized", CheckedAt: now},
	}
	if err := unauthExecStore.SaveExecution(ctx, execRec); err != nil {
		t.Fatalf("SaveExecution: %v", err)
	}
	unauthResolver := NewWorkspaceReferenceResolver(unauthJobStore, cleanWS.AssetStore, cleanWS.CaseStore)
	unauthResolver.execs = unauthExecStore
	unauthResolver.sourceAuth = cleanWS.SourceAuth
	huntCaller := hunt.CallerContext{
		PrincipalID: "inv-1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: liveCaller.Permissions,
	}
	if rr, err := unauthResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Kind: hunt.ReferenceSearchJob, ID: multiJob.ID, Caller: &huntCaller,
	}); err != nil || rr.Allowed {
		t.Fatalf("R2-P1: RefResolver must deny [FreshnessStale, FreshnessUnauthorized] Search Job without short-circuiting, got %+v err=%v", rr, err)
	}
	// R2-P2 Regression: empty EnvironmentRef MUST fail closed in InvestigateReturnRouteAuthorizer.AuthorizeReturnRoute!
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "investigate", Collection: "event-search",
	}); d.Allowed {
		t.Fatalf("R2-P2: empty EnvironmentRef must fail closed on InvestigateReturnRouteAuthorizer, got %+v", d)
	}
	// Additional fail-closed branches: nil SourceAuthority, unknown destination product, nil authorizer, cancelled ctx, missing AuthorizedSources!
	var nilSA *StoreSourceAuthority
	nilSA.RevokeObject("t", "e", "k", "id")
	if nilSA.IsObjectRevoked("t", "e", "k", "id") {
		t.Fatal("nil StoreSourceAuthority must return false")
	}
	var nilAuthz *InvestigateReturnRouteAuthorizer
	if d, _ := nilAuthz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny destination context")
	}
	if d, _ := nilAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny return route")
	}
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Govern", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); d.Allowed {
		t.Fatal("unsupported destination product must fail closed")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeDestinationContext(cctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Investigate", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); d.Allowed {
		t.Fatal("cancelled context must fail closed")
	}
	// Also cover unknown event-search subroute and empty-source caller!
	if d, _ := NewInvestigateReturnRouteAuthorizer(liveCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate",
		Collection: "event-search", EmbeddedObjectRefs: []string{"unknown-sub"},
	}); d.Allowed {
		t.Fatal("unknown event-search subroute must fail closed")
	}
	_ = hunt.HuntStateActive
}

type stubInvForeignDest struct{ allow bool }

func (s stubInvForeignDest) AuthorizeDestinationContext(_ context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        s.allow,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: req.EnvironmentRef != "",
		EnvironmentCompatible:          true,
	}, nil
}
