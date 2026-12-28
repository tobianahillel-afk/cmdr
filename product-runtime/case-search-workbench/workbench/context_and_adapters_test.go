package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	workqueue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

type workbenchCommandAuthStub struct {
	allow           bool
	allowedByCaller map[string]bool
}

func (s workbenchCommandAuthStub) HasPermission(_ context.Context, principal, _, _, _ string) (bool, error) {
	if s.allowedByCaller != nil {
		return s.allowedByCaller[principal], nil
	}
	return s.allow, nil
}

func (s workbenchCommandAuthStub) CanReadObject(_ context.Context, principal, _, _ string, _ workqueue.Kind, _ string) (bool, error) {
	if s.allowedByCaller != nil {
		return s.allowedByCaller[principal], nil
	}
	return s.allow, nil
}

type workbenchNoCasesStub struct{}

func (workbenchNoCasesStub) ReadAuthorizedCaseSummary(_ context.Context, _, _, _, _ string) (*workqueue.LinkedCaseSummary, error) {
	return nil, nil
}

type workbenchCmdPolicyAllow struct{}

func (workbenchCmdPolicyAllow) CheckClass2Authority(_ context.Context, _ workqueue.CommandClass2PolicyRequest) (bool, string, error) {
	return true, "ok", nil
}

func TestWorkspaceOperationAuthorizerFailClosedAndRevocable(t *testing.T) {
	ctx := context.Background()
	auth := NewWorkspaceOperationAuthorizer()
	req := search.OperationAuthRequest{
		Operation: search.OpJobExecute, ActorRef: "inv-1", TenantRef: "tenant-a",
		EnvironmentRef: "prod", Sources: []string{"edr"},
	}
	if err := auth.AuthorizeOperation(ctx, req); err == nil {
		t.Fatal("expected fail-closed deny before grants")
	}
	auth.GrantOperation("inv-1", "tenant-a", "prod", search.OpJobCreate, search.OpJobStart, search.OpJobExecute)
	if err := auth.AuthorizeOperation(ctx, req); err == nil {
		t.Fatal("missing source grant must deny")
	}
	auth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	if err := auth.AuthorizeOperation(ctx, req); err != nil {
		t.Fatalf("expected allow after op+source grants, got %v", err)
	}
	// Extra unauthorized source must fail closed!
	req2 := req
	req2.Sources = []string{"edr", "siem"}
	if err := auth.AuthorizeOperation(ctx, req2); err == nil {
		t.Fatal("partially unauthorized sources must deny")
	}
	// Revoke source & revoke operation!
	auth.RevokeSource("inv-1", "tenant-a", "prod", "edr")
	if err := auth.AuthorizeOperation(ctx, req); err == nil {
		t.Fatal("revoked source must deny")
	}
	auth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	auth.RevokeOperation("inv-1", "tenant-a", "prod", search.OpJobExecute)
	if err := auth.AuthorizeOperation(ctx, req); err == nil {
		t.Fatal("revoked op must deny")
	}
	// Bad refs, cancelled ctx, nil receiver.
	if err := auth.AuthorizeOperation(ctx, search.OperationAuthRequest{Operation: search.OpJobExecute, ActorRef: "all", TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("wildcard actor must deny")
	}
	// AuthorizeSource direct checks (allow, revoke, invalid ref, cancelled ctx, nil receiver).
	auth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	if !auth.AuthorizeSource(ctx, "inv-1", "tenant-a", "prod", "edr") {
		t.Fatal("expected AuthorizeSource true")
	}
	if auth.AuthorizeSource(ctx, "inv-1", "all", "prod", "edr") {
		t.Fatal("wildcard tenant must fail AuthorizeSource")
	}
	auth.RevokeSource("inv-1", "tenant-a", "prod", "edr")
	if auth.AuthorizeSource(ctx, "inv-1", "tenant-a", "prod", "edr") {
		t.Fatal("revoked source must fail AuthorizeSource")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := auth.AuthorizeOperation(cctx, req); err == nil {
		t.Fatal("cancelled ctx must deny")
	}
	if auth.AuthorizeSource(cctx, "inv-1", "tenant-a", "prod", "edr") {
		t.Fatal("cancelled ctx must fail AuthorizeSource")
	}
	var nilAuth *WorkspaceOperationAuthorizer
	nilAuth.GrantOperation("a", "t", "e", search.OpJobCreate)
	nilAuth.RevokeOperation("a", "t", "e", search.OpJobCreate)
	nilAuth.AllowSource("a", "t", "e", "s")
	nilAuth.RevokeSource("a", "t", "e", "s")
	if err := nilAuth.AuthorizeOperation(ctx, req); err == nil {
		t.Fatal("nil authorizer must deny")
	}
	if nilAuth.AuthorizeSource(ctx, "a", "t", "e", "s") {
		t.Fatal("nil authorizer must fail AuthorizeSource")
	}
}

func TestFileSourceSchemaCatalogDurabilityAndResolution(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "schema-catalog.json")

	if _, err := NewFileSourceSchemaCatalog("relative/path.json"); err == nil {
		t.Fatal("relative path must fail")
	}
	cat, err := NewFileSourceSchemaCatalog(path)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	entry := SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{
			{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable},
			{Name: "secret.token", Allowed: false, State: savedquery.FieldMissing},
		},
	}
	if err := cat.RegisterSource(ctx, entry); err != nil {
		t.Fatalf("register source: %v", err)
	}
	// Register second source in same tenant and second tenant to cover deterministic sort & multi-entry persist.
	if err := cat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "aaa-dns", Allowed: true, State: savedquery.SourceAvailable,
	}); err != nil {
		t.Fatalf("register dns source: %v", err)
	}
	if err := cat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-b", EnvironmentRef: "prod", SourceID: "edr", Allowed: true, State: savedquery.SourceAvailable,
	}); err != nil {
		t.Fatalf("register tenant-b source: %v", err)
	}
	// Verify atomic rollback on RegisterSource (new & overwrite) and RevokeSource when persist fails!
	cat.maxSnapshotBytes = 16
	if err := cat.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "tenant-c", SourceID: "new-src", Allowed: true, State: savedquery.SourceAvailable}); err == nil {
		t.Fatal("oversized new source must fail and roll back")
	}
	if err := cat.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "tenant-a", SourceID: "edr", Allowed: false, State: savedquery.SourceMissing}); err == nil {
		t.Fatal("oversized overwrite must fail and roll back")
	}
	if err := cat.RevokeSource(ctx, "tenant-a", "edr"); err == nil {
		t.Fatal("oversized revoke must fail and roll back")
	}
	cat.maxSnapshotBytes = 0
	// Ensure rolled-back overwrite left tenant-a/edr intact!
	checkIntact, err := cat.ResolveSourceSchema(ctx, "tenant-a", "edr", []string{"source.ip"})
	if err != nil || !checkIntact.Allowed {
		t.Fatalf("rollback failed to preserve prior entry: %+v err=%v", checkIntact, err)
	}

	// Reopen from disk to prove atomic durability!
	reopened, err := NewFileSourceSchemaCatalog(path)
	if err != nil {
		t.Fatalf("reopen catalog: %v", err)
	}
	res, err := reopened.ResolveSourceSchema(ctx, "tenant-a", "edr", []string{"source.ip", "secret.token", "dropped.field"})
	if err != nil || !res.Exists || !res.Allowed || len(res.Fields) != 3 ||
		res.Fields[0].State != savedquery.FieldAvailable || !res.Fields[0].Allowed ||
		res.Fields[1].Allowed || res.Fields[2].State != savedquery.FieldRemoved {
		t.Fatalf("unexpected resolved schema: %+v err=%v", res, err)
	}
	// Missing source returns Exists=false!
	missing, err := reopened.ResolveSourceSchema(ctx, "tenant-a", "unknown", []string{"a"})
	if err != nil || missing.Exists || missing.State != savedquery.SourceMissing {
		t.Fatalf("expected missing source, got %+v err=%v", missing, err)
	}
	// Revoke source persists across reopen!
	if err := reopened.RevokeSource(ctx, "tenant-a", "edr"); err != nil {
		t.Fatalf("revoke source: %v", err)
	}
	reopened2, err := NewFileSourceSchemaCatalog(path)
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	revRes, err := reopened2.ResolveSourceSchema(ctx, "tenant-a", "edr", []string{"source.ip"})
	if err != nil || !revRes.Exists || revRes.Allowed {
		t.Fatalf("expected revoked source Allowed=false, got %+v err=%v", revRes, err)
	}
	if err := reopened2.RevokeSource(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("revoke missing must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "bad*t", SourceID: "edr", State: savedquery.SourceAvailable}); err == nil {
		t.Fatal("invalid tenant must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "tenant-a", EnvironmentRef: "all", SourceID: "edr", State: savedquery.SourceAvailable}); err == nil {
		t.Fatal("wildcard environment must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "tenant-a", SourceID: "edr", State: savedquery.SourceState("bogus")}); err == nil {
		t.Fatal("invalid source state must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", SourceID: "edr", State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "bad*field", Allowed: true, State: savedquery.FieldAvailable}},
	}); err == nil {
		t.Fatal("invalid field name must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", SourceID: "edr", State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{
			{Name: "dup.f", Allowed: true, State: savedquery.FieldAvailable},
			{Name: "dup.f", Allowed: true, State: savedquery.FieldAvailable},
		},
	}); err == nil {
		t.Fatal("duplicate field name must fail")
	}
	if err := reopened2.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", SourceID: "edr", State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "ok.f", Allowed: true, State: savedquery.FieldState("bogus")}},
	}); err == nil {
		t.Fatal("invalid field state must fail")
	}

	// Corrupt, empty, trailing JSON, bad schema, duplicate snapshot, non-regular file, cancelled ctx!
	emptyPath := filepath.Join(dir, "empty.json")
	_ = os.WriteFile(emptyPath, nil, 0o600)
	if _, err := NewFileSourceSchemaCatalog(emptyPath); err == nil {
		t.Fatal("empty snapshot must fail")
	}
	badJSON := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badJSON, []byte(`{"schema_version":9}`), 0o600)
	if _, err := NewFileSourceSchemaCatalog(badJSON); err == nil {
		t.Fatal("bad schema version must fail")
	}
	trailingJSON := filepath.Join(dir, "trailing.json")
	_ = os.WriteFile(trailingJSON, []byte(`{"schema_version":1,"sources":[]} {"extra":true}`), 0o600)
	if _, err := NewFileSourceSchemaCatalog(trailingJSON); err == nil {
		t.Fatal("trailing JSON data must fail")
	}
	badEntry := filepath.Join(dir, "badentry.json")
	_ = os.WriteFile(badEntry, []byte(`{"schema_version":1,"sources":[{"tenant_ref":"bad*t","source_id":"x","state":"available"}]}`), 0o600)
	if _, err := NewFileSourceSchemaCatalog(badEntry); err == nil {
		t.Fatal("bad entry must fail")
	}
	dupEntry := filepath.Join(dir, "dup.json")
	_ = os.WriteFile(dupEntry, []byte(`{"schema_version":1,"sources":[{"tenant_ref":"t","source_id":"s","state":"available"},{"tenant_ref":"t","source_id":"s","state":"available"}]}`), 0o600)
	if _, err := NewFileSourceSchemaCatalog(dupEntry); err == nil {
		t.Fatal("duplicate entry must fail")
	}
	if _, err := NewFileSourceSchemaCatalog(dir); err == nil {
		t.Fatal("directory path must fail")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := reopened2.RegisterSource(cctx, entry); err == nil {
		t.Fatal("cancelled RegisterSource must fail")
	}
	if err := reopened2.RevokeSource(cctx, "tenant-a", "edr"); err == nil {
		t.Fatal("cancelled RevokeSource must fail")
	}
	if _, err := reopened2.ResolveSourceSchema(cctx, "tenant-a", "edr", nil); err == nil {
		t.Fatal("cancelled ResolveSourceSchema must fail")
	}
}

func TestCommandStoreIncidentReadAdapterAndInvestigateContextEnvelope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC()

	// 1. Live Command FileCommandStore + CanonicalCommandOwner -> CommandStoreIncidentReadAdapter!
	cmdStore, err := workqueue.NewFileCommandStore(filepath.Join(dir, "command.json"))
	if err != nil {
		t.Fatalf("new command store: %v", err)
	}
	cmdAuth := &workbenchCommandAuthStub{allowedByCaller: map[string]bool{"inv-1": true, "alice": true}}
	cmdOwner, err := workqueue.NewCanonicalCommandOwner(cmdStore, cmdAuth, workbenchNoCasesStub{})
	if err != nil {
		t.Fatalf("new command owner: %v", err)
	}
	incSvc, err := workqueue.NewIncidentService(cmdStore, workbenchCmdPolicyAllow{}, nil, nil)
	if err != nil {
		t.Fatalf("new incident service: %v", err)
	}
	incSvc.WithAuthorizer(cmdOwner)
	cmdCaller := workqueue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		CorrelationID: "corr-inc-1", DeploymentMode: workqueue.DeploymentInternal,
		Permissions: []string{workqueue.PermCommandRead, workqueue.PermIncidentRead, workqueue.PermIncidentManage},
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, cmdCaller, workqueue.CreateIncidentRequest{
		IncidentID: "inc-live-1", DedupKey: "ddk-live-1", Title: "Live Command Incident",
		BusinessImpact: "service impact", NextAction: "investigate",
		NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority:        "p1", Urgency: "high", Impact: "high",
		SourceRef: "command", SourceVersion: "v1", Rationale: "seed command incident",
	}); err != nil {
		t.Fatalf("create command incident: %v", err)
	}
	if _, err := NewCommandStoreIncidentReadAdapter(nil, cmdOwner); err == nil {
		t.Fatal("nil store must fail")
	}
	if _, ok := CommandIncidentPrincipalFromContext(nil); ok {
		t.Fatal("nil ctx must yield false")
	}
	incAdapter, err := NewCommandStoreIncidentReadAdapter(cmdStore, cmdOwner)
	if err != nil {
		t.Fatalf("new incident adapter: %v", err)
	}
	// Missing context principal MUST fail closed (no static identity)!
	if noCtxInc, err := incAdapter.ResolveIncidentReadOnly(ctx, "tenant-a", "prod", "inc-live-1"); err != nil || noCtxInc.Exists || noCtxInc.Allowed {
		t.Fatalf("missing ctx principal must hide existence, got %+v err=%v", noCtxInc, err)
	}
	ctxInv1 := WithCommandIncidentPrincipal(nil, "inv-1")
	resInc, err := incAdapter.ResolveIncidentReadOnly(ctxInv1, "tenant-a", "prod", "inc-live-1")
	if err != nil || !resInc.Exists || !resInc.Allowed || resInc.Priority != "p1" || resInc.Impact != "high" {
		t.Fatalf("unexpected resolved incident: %+v err=%v", resInc, err)
	}
	// Confused-deputy regression: unauthorized caller inv-2 on the SAME adapter MUST be denied!
	ctxInv2 := WithCommandIncidentPrincipal(ctx, "inv-2")
	if deniedCaller2, err := incAdapter.ResolveIncidentReadOnly(ctxInv2, "tenant-a", "prod", "inc-live-1"); err != nil || deniedCaller2.Exists || deniedCaller2.Allowed {
		t.Fatalf("unauthorized caller inv-2 must not impersonate inv-1, got %+v err=%v", deniedCaller2, err)
	}
	// Missing incident & wildcard tenant return identical Exists=false, Allowed=false (zero oracle!).
	missInc, err := incAdapter.ResolveIncidentReadOnly(ctxInv1, "tenant-a", "prod", "inc-missing")
	if err != nil || missInc.Exists || missInc.Allowed {
		t.Fatalf("missing incident must return false/false, got %+v err=%v", missInc, err)
	}
	badInc, err := incAdapter.ResolveIncidentReadOnly(ctxInv1, "all", "prod", "inc-live-1")
	if err != nil || badInc.Exists || badInc.Allowed {
		t.Fatalf("wildcard tenant must return false/false, got %+v err=%v", badInc, err)
	}
	cctx, cancel := context.WithCancel(ctxInv1)
	cancel()
	if _, err := incAdapter.ResolveIncidentReadOnly(cctx, "tenant-a", "prod", "inc-live-1"); err == nil {
		t.Fatal("cancelled ctx must fail")
	}

	// 2. Wire InvestigateWorkspace with ALL real first-party adapters (zero test stubs)!
	opAuth := NewWorkspaceOperationAuthorizer()
	opAuth.GrantOperation("inv-1", "tenant-a", "prod", search.OpJobCreate, search.OpJobStart, search.OpJobExecute)
	opAuth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	schemaCat, err := NewFileSourceSchemaCatalog(filepath.Join(dir, "schema.json"))
	if err != nil {
		t.Fatalf("new schema catalog: %v", err)
	}
	_ = schemaCat.RegisterSource(ctx, SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	})
	ws, err := NewInvestigateWorkspace(dir, opAuth, schemaCat, incAdapter)
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}

	// Seed Telemetry + Job + Case + Hunt + Saved Query Asset for real CAP-SET-004 & Pivot HTTP verification!
	if err := ws.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-p5", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr", DataSourceRef: "edr-prod",
		SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields:     map[string]string{"source.ip": "198.51.100.7"},
		NormalizedFields: map[string]string{"host.name": "ws-09"},
		RenderedPayload:  []byte(`{"ip":"198.51.100.7"}`),
	}); err != nil {
		t.Fatalf("put event: %v", err)
	}
	fromStr := now.Add(-time.Hour).Format(time.RFC3339)
	toStr := now.Add(time.Minute).Format(time.RFC3339)
	searchAudit := search.AuditContext{ActorRef: "inv-1", Rationale: "phase5 search"}
	jobRec, err := ws.SearchCoordinator.Create(ctx, search.Input{
		TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		TimeStart: fromStr, TimeEnd: toStr,
		Sources: []string{"edr"}, AuthorizedSources: []string{"edr"},
		Permissions:  []string{search.PermissionSearchExecute, search.PermissionQueryRead, search.PermissionSearchManage, search.PermissionTelemetryRead, search.PermissionSearchJobRead},
		QueryPresent: true, QueryValid: true, QueryText: `source.ip="198.51.100.7"`, RequireQueryText: true,
		CorrelationID: "corr-p5", QueryVersion: "v1",
	}, searchAudit)
	if err != nil {
		t.Fatalf("create search job: %v", err)
	}
	jobRec, err = ws.SearchCoordinator.Execute(ctx, "tenant-a", jobRec.ID, searchAudit)
	if err != nil || jobRec.State != search.JobCompleted {
		t.Fatalf("search job failed: rec=%+v err=%v", jobRec, err)
	}

	// Wire NewInspectionHTTPHandlerWithPivot with VerifiedSessionResolver + CanonicalInspectionAccessPolicy!
	sessRes := inspectionhost.NewVerifiedSessionResolver()
	tok := "inv-p5-opaque-" + "session-token-1"
	_ = sessRes.RegisterSession(tok, inspectionhost.Session{
		Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
	}, now.Add(time.Hour))
	inspPol := inspectionhost.NewCanonicalInspectionAccessPolicy()
	inspPol.Grant("inv-1", "tenant-a", "prod",
		search.PermissionSearchJobRead, search.PermissionTelemetryRead, search.PermissionQueryRead,
	)
	inspPol.AllowRenderedAccess("inv-1", "tenant-a", "prod")
	inspPol.AllowPivotDraft("inv-1", "tenant-a", "prod")
	inspPol.AllowSource("inv-1", "tenant-a", "prod", "edr")
	hPivot, err := ws.NewInspectionHTTPHandlerWithPivot(sessRes, inspPol, inspPol, inspPol)
	if err != nil {
		t.Fatalf("NewInspectionHTTPHandlerWithPivot: %v", err)
	}
	pivotBody, _ := json.Marshal(map[string]any{
		"tenantRef": "tenant-a", "environmentRef": "prod", "eventRef": "ev-p5",
		"jobId": jobRec.ID, "runId": jobRec.RunID, "correlationId": "corr-p5", "sourceHint": "edr",
		"field": "source.ip", "value": "198.51.100.7", "valuePresent": true,
		"timeStart": fromStr, "timeEnd": toStr,
	})
	pReq := httptest.NewRequest(http.MethodPost, "/investigate/event-inspection/pivot", bytes.NewReader(pivotBody))
	pReq.Header.Set("Content-Type", "application/json")
	pReq.Header.Set("Authorization", "Bearer "+tok)
	pRec := httptest.NewRecorder()
	hPivot.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("pivot HTTP failed: %d %s", pRec.Code, pRec.Body.String())
	}
	var pOut map[string]any
	if err := json.Unmarshal(pRec.Body.Bytes(), &pOut); err != nil {
		t.Fatalf("decode pivot response: %v", err)
	}
	envMap, ok := pOut["contextEnvelope"].(map[string]any)
	if !ok || envMap["state"] != "context-valid" || envMap["return_origin"] != "/investigate/event-search" {
		t.Fatalf("expected valid contextEnvelope in pivot draft, got %+v", pOut["contextEnvelope"])
	}
	// Error branches of NewInspectionHTTPHandlerWithPivot!
	if _, err := ws.NewInspectionHTTPHandlerWithPivot(sessRes, nil, inspPol, inspPol); err == nil {
		t.Fatal("nil searchPol must fail")
	}
	if _, err := ws.NewInspectionHTTPHandlerWithPivot(sessRes, inspPol, nil, inspPol); err == nil {
		t.Fatal("nil telPol must fail")
	}

	// Seed Case, Hunt, and Saved Query Assets (Tenant, Personal, Team, Archived) to verify CAP-SET-004 across all Investigate collections!
	caseCaller := casequeue.CallerContext{
		ActorRef: "inv-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{casequeue.PermCaseRead, casequeue.PermCaseCreate},
		CorrelationID: "corr-c1",
	}
	cRec, err := ws.Cases.CreateCase(ctxInv1, caseCaller, casequeue.CreateCaseRequest{
		HumanID: "CASE-P5", Title: "Phase 5 Case", Objective: "Context test", Scope: "ws-09",
	})
	if err != nil {
		t.Fatalf("create case linked to live Command incident: %v", err)
	}
	if err := ws.HuntStore.Create(ctx, &hunt.HuntRecord{
		HuntID: "hunt-p5", TenantRef: "tenant-a", EnvironmentRef: "prod", OwnerRef: "inv-1",
		Question: "Active Hunt", Scope: "edr", TimeStart: fromStr, TimeEnd: toStr,
		State: hunt.HuntStateActive, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed hunt-p5: %v", err)
	}
	if err := ws.HuntStore.Create(ctx, &hunt.HuntRecord{
		HuntID: "hunt-arch", TenantRef: "tenant-a", EnvironmentRef: "prod", OwnerRef: "inv-1",
		Question: "Archived Hunt", Scope: "edr", TimeStart: fromStr, TimeEnd: toStr,
		State: hunt.HuntStateArchived, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed hunt-arch: %v", err)
	}
	for _, sq := range []*savedquery.SavedQueryAssetRecord{
		{
			AssetID: "sq-p5", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
			Name: "Saved Q1", QueryRef: "q-p5", QueryVersion: "v1", QueryText: `source.ip="198.51.100.7"`,
			AuthorRef: "inv-1", LifecycleState: savedquery.LifecycleDraft, SharingScope: savedquery.ShareTenant,
			RequiredSourceIDs: []string{"edr"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
		},
		{
			AssetID: "sq-personal-other", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
			Name: "Other Private Q", QueryRef: "q-priv", QueryVersion: "v1", QueryText: `source.ip="198.51.100.7"`,
			AuthorRef: "inv-other", LifecycleState: savedquery.LifecycleDraft, SharingScope: savedquery.SharePersonal,
			RequiredSourceIDs: []string{"edr"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
		},
		{
			AssetID: "sq-team-secops", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
			Name: "Team Q", QueryRef: "q-team", QueryVersion: "v1", QueryText: `source.ip="198.51.100.7"`,
			AuthorRef: "inv-other", LifecycleState: savedquery.LifecycleShared, SharingScope: savedquery.ShareTeam,
			AllowedTeams: []string{"team-secops"}, RequiredSourceIDs: []string{"edr"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
		},
		{
			AssetID: "sq-archived", TenantRef: "tenant-a", EnvironmentRef: "prod", AssetKind: savedquery.AssetSavedSearch,
			Name: "Archived Q", QueryRef: "q-arch", QueryVersion: "v1", QueryText: `source.ip="198.51.100.7"`,
			AuthorRef: "inv-1", LifecycleState: savedquery.LifecycleArchived, SharingScope: savedquery.ShareTenant,
			RequiredSourceIDs: []string{"edr"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
		},
	} {
		if err := ws.AssetStore.Create(ctx, sq); err != nil {
			t.Fatalf("seed %s: %v", sq.AssetID, err)
		}
	}

	liveAuth := &stubLivePermAuth{
		scopeOK: true,
		allowed: map[string]bool{
			search.PermissionSearchExecute: true,
			search.PermissionSearchJobRead: true,
			search.PermissionSearchManage:  true,
			search.PermissionTelemetryRead: true,
			casequeue.PermCaseRead:         true,
			hunt.PermissionHypothesisRead:  true,
			savedquery.PermissionQueryRead: true,
		},
	}
	caller := InvestigateCallerScope{
		PrincipalID: "inv-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		AuthorizedSources: []string{"edr"},
		Teams:             []string{"team-ir"},
		SourceAuthorizer:  opAuth,
		LiveAuthorizer:    liveAuth,
		Permissions: []string{
			search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionTelemetryRead,
			casequeue.PermCaseRead, hunt.PermissionHypothesisRead, savedquery.PermissionQueryRead,
		},
	}

	// Cross-tenant & cross-env ProjectInvestigateContext bypass MUST fail closed with StatePermissionDenied!
	if bypass := ws.ProjectInvestigateContext(ctx, caller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}); bypass.State != contextenvelope.StatePermissionDenied || bypass.ProtectedRefsVisible {
		t.Fatalf("cross-tenant projection must fail closed, got %+v", bypass)
	}
	if bypassEnv := ws.ProjectInvestigateContext(ctx, caller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "staging", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}); bypassEnv.State != contextenvelope.StatePermissionDenied || bypassEnv.ProtectedRefsVisible {
		t.Fatalf("cross-env projection must fail closed, got %+v", bypassEnv)
	}

	// CTX-01 / P1-2: InvestigateReturnRouteAuthorizer MUST NOT self-authorize foreign "Command" destinations!
	crossProductCaller := caller
	crossProductCaller.Permissions = append(append([]string(nil), caller.Permissions...), workqueue.PermCommandRead)
	if deniedCmd := ws.ProjectInvestigateContext(ctx, crossProductCaller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/investigate/cases/" + cRec.CaseID,
	}); deniedCmd.State != contextenvelope.StatePermissionDenied || deniedCmd.ServerAuthorized {
		t.Fatalf("CTX-01/P1-2: InvestigateReturnRouteAuthorizer must deny foreign Command destination, got %+v", deniedCmd)
	}

	// Project Investigate context with live server-computed auth (ignoring forged client flags)!
	envCase := ws.ProjectInvestigateContext(ctx, caller, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: false, EnvironmentCompatible: false,
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/investigate/cases/" + cRec.CaseID,
	})
	if envCase.State != contextenvelope.StateContextValid || !envCase.ServerAuthorized || envCase.ReturnOrigin != "/investigate/cases/"+cRec.CaseID {
		t.Fatalf("expected valid server-authorized case projection, got %+v", envCase)
	}
	if eval := ws.EvaluateInvestigateReturn(ctx, caller, envCase); !eval.Allowed || eval.Scrubbed || eval.ReturnOrigin != "/investigate/cases/"+cRec.CaseID {
		t.Fatalf("expected allowed case return, got %+v", eval)
	}
	// Revoking Case in CaseAuthority scrubs return origin back to /investigate/cases!
	ws.CaseAuthority.RevokeCaseForScope("tenant-a", "prod", cRec.CaseID)
	if eval := ws.EvaluateInvestigateReturn(ctx, caller, envCase); eval.Allowed || !eval.Scrubbed || eval.ReturnOrigin != "/investigate/cases" {
		t.Fatalf("revoked case must scrub to /investigate/cases, got %+v", eval)
	}

	// Exhaustive authorizer routes across event-search, event-inspection, hunts, saved-queries (ACL+archived), jobs (perm+source+revocation), unknown, and nil workspace!
	authz := NewInvestigateReturnRouteAuthorizer(caller, ws)
	checks := []struct {
		name     string
		req      contextenvelope.ReturnRouteAuthRequest
		wantOK   bool
		wantFall string
	}{
		{"event-search", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search"}, true, ""},
		{"event-search ref", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search", EmbeddedObjectRefs: []string{"x"}}, false, "/investigate/event-search"},
		{"event-inspection", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection"}, true, ""},
		{"event-inspection ref", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection", EmbeddedObjectRefs: []string{"x"}}, false, "/investigate/event-search"},
		{"cases root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases"}, true, ""},
		{"cases extra seg", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases", EmbeddedObjectRefs: []string{"a", "b"}}, false, "/investigate/cases"},
		{"hunts root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts"}, true, ""},
		{"hunts active", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts", EmbeddedObjectRefs: []string{"hunt-p5"}}, true, ""},
		{"hunts archived", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts", EmbeddedObjectRefs: []string{"hunt-arch"}}, false, "/investigate/hunts"},
		{"hunts extra seg", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts", EmbeddedObjectRefs: []string{"a", "b"}}, false, "/investigate/hunts"},
		{"saved-queries root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries"}, true, ""},
		{"saved-queries ok", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-p5"}}, true, ""},
		{"saved-queries personal other denied", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-personal-other"}}, false, "/investigate/saved-queries"},
		{"saved-queries team other denied", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-team-secops"}}, false, "/investigate/saved-queries"},
		{"saved-queries archived denied", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-archived"}}, false, "/investigate/saved-queries"},
		{"saved-queries missing", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"missing"}}, false, "/investigate/saved-queries"},
		{"saved-queries extra", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"a", "b"}}, false, "/investigate/saved-queries"},
		{"jobs root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs"}, true, ""},
		{"jobs ok", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID}}, true, ""},
		{"jobs missing", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{"missing"}}, false, "/investigate/event-search"},
		{"jobs extra", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{"a", "b"}}, false, "/investigate/event-search"},
		{"unknown collection", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "unknown"}, false, "/investigate/event-search"},
		{"foreign root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command"}, false, ""},
		{"env mismatch", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", ProductRoot: "investigate"}, false, ""},
	}
	for _, tc := range checks {
		d, err := authz.AuthorizeReturnRoute(ctx, tc.req)
		if err != nil || d.Allowed != tc.wantOK || d.SafeFallbackRoute != tc.wantFall {
			t.Fatalf("%s: got %+v err=%v, want ok=%v fallback=%q", tc.name, d, err, tc.wantOK, tc.wantFall)
		}
	}

	// Team member IS allowed to open team-shared Saved Query!
	teamCaller := caller
	teamCaller.Teams = []string{"team-secops"}
	if d, _ := NewInvestigateReturnRouteAuthorizer(teamCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-team-secops"},
	}); !d.Allowed {
		t.Fatalf("team member should access sq-team-secops, got %+v", d)
	}
	// Search Execute alone WITHOUT PermissionSearchJobRead MUST NOT authorize /investigate/jobs/<id>!
	execOnlyCaller := caller
	execOnlyCaller.Permissions = []string{search.PermissionSearchExecute}
	if d, _ := NewInvestigateReturnRouteAuthorizer(execOnlyCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed || d.SafeFallbackRoute != "/investigate/event-search" {
		t.Fatalf("execute-only caller must be denied /jobs/<id>, got %+v", d)
	}
	// Missing source in caller.AuthorizedSources MUST deny /investigate/jobs/<id>!
	noSrcCaller := caller
	noSrcCaller.AuthorizedSources = nil
	if d, _ := NewInvestigateReturnRouteAuthorizer(noSrcCaller, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("caller without job source grant must be denied /jobs/<id>, got %+v", d)
	}
	// Live source revocation on opAuth MUST deny /investigate/jobs/<id>!
	opAuth.RevokeSource("inv-1", "tenant-a", "prod", "edr")
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("live source revocation must deny /jobs/<id>, got %+v", d)
	}
	opAuth.AllowSource("inv-1", "tenant-a", "prod", "edr")
	// Revoking job in RefResolver MUST deny /investigate/jobs/<id>!
	ws.RefResolver.RevokeReference("tenant-a", "prod", hunt.ReferenceSearchJob, jobRec.ID)
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs", EmbeddedObjectRefs: []string{jobRec.ID},
	}); d.Allowed {
		t.Fatalf("revoked job reference must deny /jobs/<id>, got %+v", d)
	}

	// Fallback hierarchy: case-only, query-only, hyp-only, no-perm + cross-env hunt/asset + nil workspace + cancelled ctx!
	caseOnlyCaller := InvestigateCallerScope{
		PrincipalID: "inv-2", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		LiveAuthorizer: liveAuth,
		Permissions:    []string{casequeue.PermCaseRead},
	}
	caseOnlyAuthz := NewInvestigateReturnRouteAuthorizer(caseOnlyCaller, ws)
	if d, _ := caseOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries"}); d.Allowed || d.SafeFallbackRoute != "/investigate/cases" {
		t.Fatalf("case-only saved-queries mismatch: %+v", d)
	}
	if d, _ := caseOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "jobs"}); d.Allowed || d.SafeFallbackRoute != "/investigate/cases" {
		t.Fatalf("case-only jobs mismatch: %+v", d)
	}
	queryOnlyAuthz := NewInvestigateReturnRouteAuthorizer(InvestigateCallerScope{
		PrincipalID: "inv-q", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		LiveAuthorizer: liveAuth,
		Permissions:    []string{savedquery.PermissionQueryRead},
	}, ws)
	if d, _ := queryOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases"}); d.Allowed || d.SafeFallbackRoute != "/investigate/saved-queries" {
		t.Fatalf("query-only fallback mismatch: %+v", d)
	}
	hypOnlyAuthz := NewInvestigateReturnRouteAuthorizer(InvestigateCallerScope{
		PrincipalID: "inv-h", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		LiveAuthorizer: liveAuth,
		Permissions:    []string{hunt.PermissionHypothesisRead},
	}, ws)
	if d, _ := hypOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases"}); d.Allowed || d.SafeFallbackRoute != "/investigate/hunts" {
		t.Fatalf("hyp-only fallback mismatch: %+v", d)
	}
	noPermCaller := InvestigateCallerScope{PrincipalID: "inv-0", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}, LiveAuthorizer: liveAuth}
	noPermAuthz := NewInvestigateReturnRouteAuthorizer(noPermCaller, ws)
	if d, _ := noPermAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases"}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("no-perm cases must deny with empty fallback, got %+v", d)
	}
	if d, _ := noPermAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts"}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("no-perm hunts must deny with empty fallback, got %+v", d)
	}
	if d, _ := NewInvestigateReturnRouteAuthorizer(InvestigateCallerScope{PrincipalID: "inv-0", TenantRef: "tenant-a"}, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("missing authorized tenant must deny")
	}
	if d, _ := NewInvestigateReturnRouteAuthorizer(InvestigateCallerScope{PrincipalID: "inv-0", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "prod"}, ws).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("missing authorized env must deny")
	}
	if err := ws.HuntStore.Create(ctx, &hunt.HuntRecord{
		HuntID: "hunt-stg", TenantRef: "tenant-a", EnvironmentRef: "staging", OwnerRef: "inv-1",
		Question: "Stg Hunt", Scope: "edr", TimeStart: fromStr, TimeEnd: toStr,
		State: hunt.HuntStateActive, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed hunt-stg: %v", err)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "hunts", EmbeddedObjectRefs: []string{"hunt-stg"}}); d.Allowed {
		t.Fatal("cross-env hunt must deny")
	}
	if err := ws.AssetStore.Create(ctx, &savedquery.SavedQueryAssetRecord{
		AssetID: "sq-stg", TenantRef: "tenant-a", EnvironmentRef: "staging", AssetKind: savedquery.AssetSavedSearch,
		Name: "Stg Q", QueryRef: "q-stg", QueryVersion: "v1", QueryText: `source.ip="198.51.100.7"`,
		AuthorRef: "inv-1", LifecycleState: savedquery.LifecycleDraft, SharingScope: savedquery.ShareTenant,
		RequiredSourceIDs: []string{"edr"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed sq-stg: %v", err)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "saved-queries", EmbeddedObjectRefs: []string{"sq-stg"}}); d.Allowed {
		t.Fatal("cross-env asset must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("cancelled ctx must deny")
	}
	var nilWS *InvestigateWorkspace
	if r := nilWS.ProjectInvestigateContext(ctx, caller, contextenvelope.Input{DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true}); r.State != contextenvelope.StatePermissionDenied {
		t.Fatal("nil workspace must fail closed")
	}
	if e := nilWS.EvaluateInvestigateReturn(ctx, caller, envCase); e.Allowed {
		t.Fatal("nil workspace return must fail closed")
	}
	if _, err := nilWS.NewInspectionHTTPHandlerWithPivot(sessRes, inspPol, inspPol, inspPol); err == nil {
		t.Fatal("nil workspace pivot handler must fail closed")
	}
	if _, err := nilWS.NewUnifiedInvestigateHTTPHandler(sessRes, inspPol, inspPol, nil, nil); err == nil {
		t.Fatal("nil workspace unified HTTP handler must fail closed")
	}
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(sessRes, nil, inspPol, nil, nil); err == nil {
		t.Fatal("nil access policy unified HTTP handler must fail closed")
	}
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(sessRes, inspPol, nil, nil, nil); err == nil {
		t.Fatal("nil read policy unified HTTP handler must fail closed")
	}
	var nilAuditStore *FileInspectionActionAuditStore
	if nilAuditStore.List() != nil {
		t.Fatal("nil audit store List must return nil")
	}
	if err := nilAuditStore.RecordInspectionActionAudit(ctx, inspectionhost.InspectionActionAudit{}); err == nil {
		t.Fatal("nil audit store RecordInspectionActionAudit must fail closed")
	}
	if err := ws.InspectionAuditStore.RecordInspectionActionAudit(cctx, inspectionhost.InspectionActionAudit{}); err == nil {
		t.Fatal("cancelled ctx RecordInspectionActionAudit must fail closed")
	}
	var nilCatalog *FileSourceSchemaCatalog
	if err := nilCatalog.RegisterSource(ctx, SourceSchemaEntry{}); err == nil {
		t.Fatal("nil catalog RegisterSource must fail closed")
	}
	edgeCat, err := NewFileSourceSchemaCatalog(filepath.Join(t.TempDir(), "edge-schema.json"))
	if err != nil {
		t.Fatalf("new edge catalog: %v", err)
	}
	if err := edgeCat.RegisterSource(cctx, SourceSchemaEntry{TenantRef: "tenant-a", SourceID: "edr", Fields: []SourceFieldSpec{{Name: "host.name", Allowed: true, State: savedquery.FieldAvailable}}, Allowed: true, State: savedquery.SourceAvailable}); err == nil {
		t.Fatal("cancelled ctx RegisterSource must fail closed")
	}
	if err := edgeCat.RegisterSource(ctx, SourceSchemaEntry{TenantRef: "tenant-a", SourceID: "", Fields: []SourceFieldSpec{{Name: "host.name", Allowed: true, State: savedquery.FieldAvailable}}, Allowed: true, State: savedquery.SourceAvailable}); err == nil {
		t.Fatal("empty sourceID RegisterSource must fail closed")
	}
	if err := nilCatalog.RevokeSourceForEnvironment(ctx, "tenant-a", "prod", "edr"); err == nil {
		t.Fatal("nil catalog RevokeSourceForEnvironment must fail closed")
	}
	if err := edgeCat.RevokeSourceForEnvironment(cctx, "tenant-a", "prod", "edr"); err == nil {
		t.Fatal("cancelled ctx RevokeSourceForEnvironment must fail closed")
	}
	if err := edgeCat.RevokeSourceForEnvironment(ctx, "tenant-a", "prod", "unknown-source-xyz"); err == nil {
		t.Fatal("unknown source RevokeSourceForEnvironment must fail closed")
	}
	if _, err := ws.NewUnifiedInvestigateHTTPHandler(sessRes, inspPol, inspPol, nil, nil); err != nil {
		t.Fatalf("valid NewUnifiedInvestigateHTTPHandler must succeed: %v", err)
	}
	// Cover StoreSourceAuthority.ResolveSourceIdentity & AuthorizeSourceRead edge cases.
	var nilSrcAuth *StoreSourceAuthority
	if _, err := nilSrcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "event:edr@ev-p5"); err == nil {
		t.Fatal("nil StoreSourceAuthority ResolveSourceIdentity must fail closed")
	}
	if dec, _ := nilSrcAuth.AuthorizeSourceRead(ctx, timeline.PrincipalIdentity{}, timeline.SourceOwnerIdentity{}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("nil StoreSourceAuthority must deny, got %s", dec)
	}
	srcAuth := ws.SourceAuthority
	if _, err := srcAuth.ResolveSourceIdentity(cctx, "tenant-a", "prod", cRec.CaseID, "event:edr@ev-p5"); err == nil {
		t.Fatal("cancelled ctx ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "badref"); err == nil {
		t.Fatal("malformed ref ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", "missing-case", "event:edr@ev-p5"); err == nil {
		t.Fatal("missing case ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "unknown:id-1"); err == nil {
		t.Fatal("unknown kind ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "artifact:missing-art"); err == nil {
		t.Fatal("missing artifact ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "evidence:missing-ev"); err == nil {
		t.Fatal("missing evidence ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "hypothesis:missing-hyp"); err == nil {
		t.Fatal("missing hypothesis ResolveSourceIdentity must fail closed")
	}
	if _, err := srcAuth.ResolveSourceIdentity(ctx, "tenant-a", "prod", cRec.CaseID, "finding:missing-fnd"); err == nil {
		t.Fatal("missing finding ResolveSourceIdentity must fail closed")
	}
	pID := timeline.PrincipalIdentity{
		ActorRef: "inv-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Permissions: []string{
			search.PermissionTelemetryRead, casequeue.PermCaseRead,
			casequeue.PermArtifactRead, casequeue.PermEvidenceRead,
			casequeue.PermHypothesisRead, casequeue.PermFindingRead,
		},
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(cctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", Kind: "telemetry-event"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("cancelled ctx must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-b", Environment: "prod", Kind: "telemetry-event"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("cross-tenant identity must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", Kind: "unsupported-kind"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("unsupported kind must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "telemetry-event", ObjectID: "no-separator"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("malformed telemetry objectID must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: "missing-case", Kind: "telemetry-event", ObjectID: "edr@ev-p5"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("missing case must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "telemetry-event", ObjectID: "edr@ev-p5"}, search.PermissionTelemetryRead); dec != "deny" {
		t.Fatalf("unlinked event must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "artifact", ObjectID: "missing-art"}, casequeue.PermArtifactRead); dec != "deny" {
		t.Fatalf("missing artifact must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "evidence", ObjectID: "missing-ev"}, casequeue.PermEvidenceRead); dec != "deny" {
		t.Fatalf("missing evidence must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "hypothesis", ObjectID: "missing-hyp"}, casequeue.PermHypothesisRead); dec != "deny" {
		t.Fatalf("missing hypothesis must deny, got %s", dec)
	}
	if dec, _ := srcAuth.AuthorizeSourceRead(ctx, pID, timeline.SourceOwnerIdentity{Tenant: "tenant-a", Environment: "prod", CaseID: cRec.CaseID, Kind: "finding", ObjectID: "missing-fnd"}, casequeue.PermFindingRead); dec != "deny" {
		t.Fatalf("missing finding must deny, got %s", dec)
	}
	// Cover WorkspaceHandoffVerifier nil/cancelled/missing guard on VerifyHuntPromotion & VerifyEventSearchLink!
	hv := NewWorkspaceHandoffVerifier(ws)
	var nilHV *WorkspaceHandoffVerifier
	if _, err := nilHV.VerifyHuntPromotion(ctx, casequeue.CallerContext{}, &hunt.CasePromotionPackage{}); err == nil {
		t.Fatal("nil handoff verifier must fail closed")
	}
	if _, err := hv.VerifyHuntPromotion(cctx, casequeue.CallerContext{TenantRef: "tenant-a", EnvironmentRef: "prod"}, &hunt.CasePromotionPackage{PromotionID: "missing"}); err == nil {
		t.Fatal("cancelled ctx VerifyHuntPromotion must fail closed")
	}
	if _, err := hv.VerifyHuntPromotion(ctx, casequeue.CallerContext{TenantRef: "tenant-a", EnvironmentRef: "prod"}, &hunt.CasePromotionPackage{PromotionID: "missing"}); err == nil {
		t.Fatal("missing promotion VerifyHuntPromotion must fail closed")
	}
	if _, err := nilHV.VerifyEventSearchLink(ctx, casequeue.CallerContext{}, &search.CaseResultLinkDraft{}); err == nil {
		t.Fatal("nil handoff verifier VerifyEventSearchLink must fail closed")
	}
	if _, err := hv.VerifyEventSearchLink(ctx, casequeue.CallerContext{TenantRef: "tenant-a", EnvironmentRef: "prod", Permissions: []string{search.PermissionSearchJobRead, search.PermissionTelemetryRead}}, &search.CaseResultLinkDraft{DraftID: "missing"}); err == nil {
		t.Fatal("missing link package VerifyEventSearchLink must fail closed")
	}
	if _, err := hv.VerifyEventSearchLink(ctx, casequeue.CallerContext{TenantRef: "tenant-a", EnvironmentRef: "prod"}, &search.CaseResultLinkDraft{DraftID: "missing"}); err == nil {
		t.Fatal("missing perms VerifyEventSearchLink must fail closed")
	}
	// Cover ResolveEvidenceSource nil/cancelled/unsupported branches cleanly.
	var nilEvRes *WorkspaceEvidenceSourceResolver
	if got, _ := nilEvRes.ResolveEvidenceSource(ctx, casequeue.CallerContext{}, "case-1", "result", "res-1", "result:res-1"); got.Allowed {
		t.Fatal("nil evidence source resolver must fail closed")
	}
	evRes := NewWorkspaceEvidenceSourceResolver(ws.TelemetryStore, ws.CaseStore, ws.SourceAuthority)
	if got, _ := evRes.ResolveEvidenceSource(cctx, caseCaller, cRec.CaseID, "result", "res-1", "result:res-1"); got.Allowed {
		t.Fatal("cancelled ctx ResolveEvidenceSource must fail closed")
	}
	if got, _ := evRes.ResolveEvidenceSource(ctx, caseCaller, cRec.CaseID, "unknown-kind", "res-1", "unknown:res-1"); got.Allowed {
		t.Fatal("unsupported kind ResolveEvidenceSource must fail closed")
	}
	if got, _ := evRes.ResolveEvidenceSource(ctx, caseCaller, cRec.CaseID, "result", "missing-res", "result:missing-res"); got.Allowed {
		t.Fatal("missing external result ResolveEvidenceSource must fail closed")
	}
	if got, _ := evRes.ResolveEvidenceSource(ctx, caseCaller, cRec.CaseID, "telemetry-event", "ev-p5", "malformed"); got.Allowed {
		t.Fatal("malformed telemetry-event ResolveEvidenceSource must fail closed")
	}
	nilEvRes.RegisterExternalSource(RegisteredExternalSource{TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: cRec.CaseID, Kind: "result", ID: "res-nil", Available: true})
	evRes.RegisterExternalSource(RegisteredExternalSource{TenantRef: "tenant-a", EnvironmentRef: "prod", CaseID: cRec.CaseID, Kind: "result", ID: "res-ok", Available: true})
	if got, _ := evRes.ResolveEvidenceSource(ctx, caseCaller, cRec.CaseID, "result", "res-ok", "result:res-ok"); !got.Exists || got.Allowed {
		t.Fatalf("caller without govern.result.read must deny external result: %+v", got)
	}
	resCaller := caseCaller
	resCaller.Permissions = append(append([]string(nil), caseCaller.Permissions...), workqueue.PermGovernResultRead)
	if got, _ := evRes.ResolveEvidenceSource(ctx, resCaller, cRec.CaseID, "result", "res-ok", "result:res-ok"); !got.Allowed || !got.Available {
		t.Fatalf("registered external result must resolve allowed+available: %+v", got)
	}
	telCaller := caseCaller
	telCaller.Permissions = append(append([]string(nil), caseCaller.Permissions...), search.PermissionTelemetryRead)
	if got, _ := evRes.ResolveEvidenceSource(ctx, telCaller, cRec.CaseID, "telemetry-event", "ev-p5", "event:edr@ev-p5"); got.Allowed {
		t.Fatal("unlinked telemetry-event must not resolve allowed")
	}
	ws.SourceAuthority.RevokeObject("tenant-a", "prod", "result", "res-ok")
	if got, _ := evRes.ResolveEvidenceSource(ctx, resCaller, cRec.CaseID, "result", "res-ok", "result:res-ok"); got.Allowed {
		t.Fatal("revoked external result must deny")
	}
	if validSchemaFieldName("") || validSchemaFieldName("bad field!") || !validSchemaFieldName("source.ip_v4") {
		t.Fatal("validSchemaFieldName check failed")
	}
}
