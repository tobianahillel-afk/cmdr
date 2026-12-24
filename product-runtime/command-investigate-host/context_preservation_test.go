package commandinvestigatehost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestWorkspaceSessionResolverFailClosedExpiryAndRevocation(t *testing.T) {
	ctx := context.Background()
	ws, err := NewCommandInvestigateWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	resolver := NewWorkspaceSessionResolver().WithClock(func() time.Time { return now })

	tok := "opaque-session-" + "bearer-token-01"
	scope := queue.SessionScope{Principal: "cmd-op-1", Tenant: "tenant-a", Environment: "prod"}
	if err := resolver.RegisterSession(tok, scope, now.Add(30*time.Minute)); err != nil {
		t.Fatalf("register session: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/command/work-queue?view=all", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Tenant-ID", "tenant-spoof")
	got, err := resolver.ResolveSession(ctx, req)
	if err != nil || got != scope {
		t.Fatalf("expected %+v, got %+v err=%v", scope, got, err)
	}

	cookieReq := httptest.NewRequest(http.MethodGet, "/case-timeline?caseId=case-1", nil)
	cookieReq.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tok})
	tlPrincipal, err := resolver.ResolveTimelinePrincipal(cookieReq)
	if err != nil || tlPrincipal.ActorRef != "cmd-op-1" || tlPrincipal.TenantRef != "tenant-a" || tlPrincipal.EnvironmentRef != "prod" {
		t.Fatalf("unexpected timeline principal %+v err=%v", tlPrincipal, err)
	}

	ws.Auth.Grant("cmd-op-1", "tenant-a", "prod", queue.PermCommandRead, queue.PermIncidentRead, queue.PermInvestigateCaseRead)
	_ = ws.CaseBridge.SeedCase("tenant-a", "prod", "case-1", "investigating")
	handler, err := ws.NewSameOriginHTTPHandler(resolver, resolver.ResolveTimelinePrincipal)
	if err != nil {
		t.Fatalf("new same-origin handler: %v", err)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on work-queue via WorkspaceSessionResolver, got %d: %s", rec.Code, rec.Body.String())
	}

	// L2 #14 Regression: duplicate Authorization headers and duplicate cmdr_session cookies MUST fail closed!
	dupAuth := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dupAuth.Header.Add("Authorization", "Bearer "+tok)
	dupAuth.Header.Add("Authorization", "Bearer second-token-999")
	if _, err := resolver.ResolveSession(ctx, dupAuth); err == nil {
		t.Fatal("L2 #14: duplicate Authorization headers must fail closed")
	}
	dupCookie := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tok})
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "other-cookie-999"})
	if _, err := resolver.ResolveSession(ctx, dupCookie); err == nil {
		t.Fatal("L2 #14: duplicate cmdr_session cookies must fail closed")
	}

	unauthReq := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	if _, err := resolver.ResolveSession(ctx, unauthReq); err == nil {
		t.Fatal("missing auth must fail closed")
	}
	badScheme := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	badScheme.Header.Set("Authorization", "Basic abcdefghij")
	if _, err := resolver.ResolveSession(ctx, badScheme); err == nil {
		t.Fatal("non-Bearer auth must fail closed")
	}
	badTok := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	badTok.Header.Set("Authorization", "Bearer short")
	if _, err := resolver.ResolveSession(ctx, badTok); err == nil {
		t.Fatal("short bearer token must fail closed")
	}
	badCookie := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	badCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "short"})
	if _, err := resolver.ResolveSession(ctx, badCookie); err == nil {
		t.Fatal("short cookie token must fail closed")
	}
	if _, err := resolver.ResolveTimelinePrincipal(nil); err == nil {
		t.Fatal("nil request must fail closed")
	}
	if _, err := resolver.ResolveTimelinePrincipal(unauthReq); err == nil {
		t.Fatal("unauth timeline request must fail closed")
	}
	if err := resolver.RegisterSession("short", scope, now.Add(time.Minute)); err == nil {
		t.Fatal("short token registration must fail")
	}
	if err := resolver.RegisterSession(tok, queue.SessionScope{Principal: "all", Tenant: "tenant-a", Environment: "prod"}, now.Add(time.Minute)); err == nil {
		t.Fatal("wildcard principal must fail")
	}
	if err := resolver.RegisterSession(tok, queue.SessionScope{Principal: "p", Tenant: "bad*t", Environment: "prod"}, now.Add(time.Minute)); err == nil {
		t.Fatal("wildcard tenant must fail")
	}
	// Expiry fails closed!
	now = now.Add(31 * time.Minute)
	if _, err := resolver.ResolveSession(ctx, req); err != ErrSessionExpired {
		t.Fatalf("expected ErrSessionExpired, got %v", err)
	}
	// Revocation fails closed AND cannot be resurrected (L2 #14)!
	now = now.Add(-15 * time.Minute)
	resolver.RevokeSession(tok)
	if _, err := resolver.ResolveSession(ctx, req); err != ErrSessionUnauthorized {
		t.Fatalf("expected ErrSessionUnauthorized after revoke, got %v", err)
	}
	if err := resolver.RegisterSession(tok, scope, now.Add(time.Hour)); err != ErrSessionUnauthorized {
		t.Fatalf("L2 #14: revoked token resurrection must fail closed, got %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := resolver.ResolveSession(cctx, req); err == nil {
		t.Fatal("cancelled ctx must fail closed")
	}
	var nilRes *WorkspaceSessionResolver
	nilRes.RevokeSession(tok)
	if err := nilRes.RegisterSession(tok, scope, now); err == nil {
		t.Fatal("nil resolver must fail")
	}
}

func TestCommandInvestigateContextPreservationAndReturnScrubbing(t *testing.T) {
	ctx := context.Background()
	ws, err := NewCommandInvestigateWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("new workspace: %v", err)
	}
	ws.Auth.Grant("op-1", "tenant-a", "prod",
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage,
		queue.PermTaskManage, queue.PermInvestigateCaseRead,
	)
	if err := ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
		PrincipalRef: "op-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	}); err != nil {
		t.Fatalf("register op-1 identity: %v", err)
	}
	now := time.Now().UTC()
	caller := queue.CommandCallerContext{
		ActorRef: "op-1", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		CorrelationID:  "corr-ctx-1",
		DeploymentMode: queue.DeploymentInternal,
		Permissions: []string{
			queue.PermCommandRead, queue.PermCommandCoordinate,
			queue.PermIncidentManage, queue.PermIncidentRead,
			queue.PermTaskManage, queue.PermInvestigateCaseRead,
		},
	}
	incRes, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, caller, queue.CreateIncidentRequest{
		IncidentID: "inc-ctx-1", DedupKey: "ddk-ctx-1", Title: "Suspicious Auth Spike",
		BusinessImpact: "auth latency", NextAction: "verify auth logs",
		NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority:        "p1", Urgency: "high", Impact: "high",
		SourceRef: "command-intake", SourceVersion: "v1", Rationale: "ctx test",
	})
	if err != nil {
		t.Fatalf("create incident: %v", err)
	}
	inc := incRes.Incident
	tsk, err := ws.TaskSvc.CreateTask(ctx, caller, queue.CreateTaskRequest{
		TaskID: "tsk-ctx-1", Title: "Verify host logs", ExpectedResult: "logs checked",
		SourceKind: "incident", SourceID: inc.IncidentID, IncidentID: inc.IncidentID, OwnerRef: "op-1", Priority: "p1",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	_ = ws.CaseBridge.SeedCase("tenant-a", "prod", "case-cmd-42", "investigating")

	// L2 #1 Regression: cross-tenant / cross-env ProjectCommandContext with empty ReturnOrigin MUST fail closed!
	crossProj := ws.ProjectCommandContext(ctx, "op-1", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	})
	if crossProj.State != contextenvelope.StatePermissionDenied || crossProj.ProtectedRefsVisible {
		t.Fatalf("L2 #1: cross-tenant command projection must fail closed, got %+v", crossProj)
	}

	// 1. Command Incident -> Investigate projection preserves /command/incidents/<id>.
	envInc := ws.ProjectCommandContext(ctx, "op-1", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/command/incidents/" + inc.IncidentID,
	})
	if envInc.State != contextenvelope.StateContextValid || envInc.ReturnOrigin != "/command/incidents/"+inc.IncidentID {
		t.Fatalf("expected valid incident return origin, got %+v", envInc)
	}
	evalOK := ws.EvaluateCommandReturn(ctx, "op-1", "tenant-a", "prod", []string{"tenant-a"}, []string{"prod"}, envInc)
	if !evalOK.Allowed || evalOK.Scrubbed || evalOK.ReturnOrigin != "/command/incidents/"+inc.IncidentID {
		t.Fatalf("expected allowed return, got %+v", evalOK)
	}

	// Revoking incident object scrubs /command/incidents/<id> back to /command/work-queue!
	ws.CommandOwner.RevokeObject("tenant-a", "prod", string(queue.Incident), inc.IncidentID)
	evalRevoked := ws.EvaluateCommandReturn(ctx, "op-1", "tenant-a", "prod", []string{"tenant-a"}, []string{"prod"}, envInc)
	if evalRevoked.Allowed || !evalRevoked.Scrubbed || evalRevoked.ReturnOrigin != "/command/work-queue" || evalRevoked.ProtectedRefsVisible {
		t.Fatalf("revoked incident must scrub to /command/work-queue, got %+v", evalRevoked)
	}

	evalTenant := ws.EvaluateCommandReturn(ctx, "op-1", "tenant-b", "prod", []string{"tenant-b"}, []string{"prod"}, envInc)
	if evalTenant.Allowed || !evalTenant.Scrubbed || evalTenant.Reason != "tenant-changed" || evalTenant.ReturnOrigin != "" {
		t.Fatalf("tenant change must scrub completely, got %+v", evalTenant)
	}
	evalEnv := ws.EvaluateCommandReturn(ctx, "op-1", "tenant-a", "staging", []string{"tenant-a"}, []string{"staging"}, envInc)
	if evalEnv.Allowed || !evalEnv.Scrubbed || evalEnv.Reason != "environment-changed" {
		t.Fatalf("env change must scrub, got %+v", evalEnv)
	}

	// 2. L2 #8 & P1-5 Regression: legacy BuildWorkQueueReturnURL strips unverified `selected` tokens,
	// while BuildAuthorizedWorkQueueReturnURL re-verifies live CommandOwner access and round-trips HTTP 200!
	envWQ := ws.ProjectCommandContext(ctx, "op-1", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/command/work-queue",
	})
	evalWQ := ws.EvaluateCommandReturn(ctx, "op-1", "tenant-a", "prod", []string{"tenant-a"}, []string{"prod"}, envWQ)
	presOnlyURL := BuildWorkQueueReturnURL(evalWQ, "tasks", string(tsk.State), "op-1", "newest", "Task:"+tsk.TaskID)
	if strings.Contains(presOnlyURL, "selected=") {
		t.Fatalf("P1-5: legacy BuildWorkQueueReturnURL must NEVER inject unverified selected token, got %q", presOnlyURL)
	}
	retTaskURL := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "op-1", "tenant-a", "prod", evalWQ, "tasks", string(tsk.State), "op-1", "", "newest", "", "Task:"+tsk.TaskID)
	for _, want := range []string{"/command/work-queue?", "view=tasks", "status=" + string(tsk.State), "owner=op-1", "sort=newest", "selected=Task%3A" + tsk.TaskID, "restore=1", "#selected-context"} {
		if !strings.Contains(retTaskURL, want) {
			t.Fatalf("expected preserved authorized work-queue return URL with %q, got %q", want, retTaskURL)
		}
	}
	// Invalid view/sort/unprefixed selected are stripped cleanly!
	badParamsURL := BuildWorkQueueReturnURL(evalWQ, "invalid-view", "", "", "invalid-sort", inc.IncidentID)
	if badParamsURL != "/command/work-queue" {
		t.Fatalf("L2 #8: invalid view/sort/selection must be omitted, got %q", badParamsURL)
	}
	// Round-trip generated URL directly against live workqueue.NewHTTPHandler!
	sessRes := NewWorkspaceSessionResolver()
	tok := "wq-roundtrip-" + "opaque-tok-1"
	_ = sessRes.RegisterSession(tok, queue.SessionScope{Principal: "op-1", Tenant: "tenant-a", Environment: "prod"}, now.Add(time.Hour))
	wqHandler := queue.NewHTTPHandler(sessRes, ws.CommandOwner)
	rtReq := httptest.NewRequest(http.MethodGet, strings.Split(retTaskURL, "#")[0], nil)
	rtReq.Header.Set("Authorization", "Bearer "+tok)
	rtReq.Header.Set("Accept", "text/html")
	rtRec := httptest.NewRecorder()
	wqHandler.ServeHTTP(rtRec, rtReq)
	if rtRec.Code != http.StatusOK {
		t.Fatalf("L2 #8: BuildWorkQueueReturnURL %q rejected by /command/work-queue with %d: %s", retTaskURL, rtRec.Code, rtRec.Body.String())
	}
	if got := BuildWorkQueueReturnURL(evalRevoked, "incidents", "new", "op-1", "newest", "Incident:"+inc.IncidentID); got != "/command/work-queue" {
		t.Fatalf("scrubbed return must drop selected/filters, got %q", got)
	}
	if got := BuildWorkQueueReturnURL(evalOK, "incidents", "new", "", "", ""); got != "/command/incidents/"+inc.IncidentID {
		t.Fatalf("non-work-queue origin must pass through unchanged, got %q", got)
	}

	// 3. Exhaustive authorizer coverage!
	authz := NewCommandInvestigateReturnAuthorizer("op-1", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents", EmbeddedObjectRefs: []string{"missing-inc"}}); d.Allowed || d.SafeFallbackRoute != "/command/work-queue" {
		t.Fatalf("missing incident must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "tasks", EmbeddedObjectRefs: []string{tsk.TaskID}}); !d.Allowed {
		t.Fatalf("readable task must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "tasks"}); !d.Allowed {
		t.Fatalf("tasks collection must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "tasks", EmbeddedObjectRefs: []string{"missing"}}); d.Allowed || d.SafeFallbackRoute != "/command/work-queue" {
		t.Fatalf("missing task must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents"}); !d.Allowed {
		t.Fatalf("incidents collection must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "work-queue", EmbeddedObjectRefs: []string{"extra"}}); d.Allowed {
		t.Fatal("work-queue with object ref must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "unknown"}); d.Allowed {
		t.Fatal("unknown command collection must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases", EmbeddedObjectRefs: []string{"case-cmd-42"}}); !d.Allowed {
		t.Fatalf("readable case must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases"}); !d.Allowed {
		t.Fatalf("cases collection must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases", EmbeddedObjectRefs: []string{"missing"}}); d.Allowed || d.SafeFallbackRoute != "/investigate/cases" {
		t.Fatalf("missing case must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "unknown"}); d.Allowed {
		t.Fatal("unknown investigate collection must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio"}); d.Allowed {
		t.Fatal("foreign product root must deny")
	}
	ws.Auth.Grant("cmd-only", "tenant-a", "prod", queue.PermIncidentRead)
	cmdOnlyAuthz := NewCommandInvestigateReturnAuthorizer("cmd-only", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
	if d, _ := cmdOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases", EmbeddedObjectRefs: []string{"case-cmd-42"}}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("Command incident.read must NOT grant Investigate case access, got %+v", d)
	}
	if d, _ := cmdOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "tasks"}); d.Allowed {
		t.Fatal("incident.read alone must not allow tasks collection")
	}
	ws.Auth.Grant("no-perms", "tenant-a", "prod")
	noPermAuthz := NewCommandInvestigateReturnAuthorizer("no-perms", "tenant-a", "prod", ws.Auth, nil, nil, nil)
	if d, _ := noPermAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents"}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("no-perm must deny with empty fallback, got %+v", d)
	}
	if d, _ := NewCommandInvestigateReturnAuthorizer("op-1", "tenant-a", "prod", ws.Auth, nil, nil, nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents", EmbeddedObjectRefs: []string{inc.IncidentID}}); d.Allowed {
		t.Fatal("nil owner must deny incident ref")
	}
	if d, _ := NewCommandInvestigateReturnAuthorizer("op-1", "tenant-a", "prod", ws.Auth, nil, nil, nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "tasks", EmbeddedObjectRefs: []string{tsk.TaskID}}); d.Allowed {
		t.Fatal("nil owner must deny task ref")
	}
	if d, _ := NewCommandInvestigateReturnAuthorizer("op-1", "tenant-a", "prod", ws.Auth, nil, nil, nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "cases", EmbeddedObjectRefs: []string{"case-cmd-42"}}); d.Allowed {
		t.Fatal("nil case bridge must deny case ref")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-b", EnvironmentRef: "prod", ProductRoot: "command"}); d.Allowed {
		t.Fatal("tenant mismatch must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "all", EnvironmentRef: "prod", ProductRoot: "command"}); d.Allowed {
		t.Fatal("wildcard tenant must deny")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := authz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command"}); d.Allowed {
		t.Fatal("cancelled ctx must deny")
	}
	var nilWS *CommandInvestigateWorkspace
	if r := nilWS.ProjectCommandContext(ctx, "op-1", "tenant-a", "prod", contextenvelope.Input{}); r.State != contextenvelope.StatePermissionDenied {
		t.Fatalf("nil workspace must fail closed, got %+v", r)
	}
	if e := nilWS.EvaluateCommandReturn(ctx, "op-1", "tenant-a", "prod", nil, nil, envInc); e.Allowed {
		t.Fatalf("nil workspace return eval must fail closed, got %+v", e)
	}
}
