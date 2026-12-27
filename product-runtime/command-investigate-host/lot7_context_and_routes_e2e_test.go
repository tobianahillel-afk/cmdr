package commandinvestigatehost

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestLot7CMD12MultiPageFilteredWorkQueueIncidentDetailTimelineReturnAndRevocation(t *testing.T) {
	ctx := context.Background()
	ws, err := NewCommandInvestigateWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	now := time.Now().UTC()
	perms := fullJourneyPerms()
	ws.Auth.Grant("alice", "tenant-a", "prod", perms...)
	ws.Auth.GrantOwnerService("alice", "tenant-a", "prod",
		queue.OwnerDomainAlertProducer, queue.OwnerDomainFreshnessPublisher,
		queue.OwnerDomainOwnershipRegister, queue.OwnerDomainSLAPolicyOwner,
	)
	if err := ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
		PrincipalRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	}); err != nil {
		t.Fatalf("RegisterPrincipal: %v", err)
	}
	alice := queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: perms, DeploymentMode: queue.DeploymentInternal, CorrelationID: "corr-lot7",
	}
	fresh := &queue.SourceFreshness{
		Source: "edr-prod", SourceVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	// Seed 55 Incidents so target inc-054 sits cleanly on page 2 (page size = 50),
	// verifying multi-page restore=1 + presentation filters (view=all, status=new, group=status, sort=oldest)!
	for i := 0; i < 55; i++ {
		id := fmt.Sprintf("inc-%03d", i)
		if _, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, alice, queue.CreateIncidentRequest{
			IncidentID: id, DedupKey: "ddk-" + id, Title: "Incident " + id,
			Priority: "high", Urgency: "high", Impact: "medium",
			SourceRef: "edr-prod", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "lot7 seed",
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := ws.CaseBridge.SeedCase("tenant-a", "prod", "case-lot7", "investigating"); err != nil {
		t.Fatalf("SeedCase: %v", err)
	}
	if _, err := ws.IncidentSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-054", "case-lot7", "", "", "link case"); err != nil {
		t.Fatalf("OpenOrLinkInvestigateCase: %v", err)
	}

	sessions := journeyCmdSessions{scopes: map[string]queue.SessionScope{
		"Bearer alice": {Principal: "alice", Tenant: "tenant-a", Environment: "prod"},
	}}
	tlAuth := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		if r.Header.Get("Authorization") != "Bearer alice" {
			return timeline.PrincipalIdentity{}, timeline.ErrTimelineUnauthorized
		}
		return timeline.PrincipalIdentity{
			ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
			EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
			Permissions: perms, CorrelationID: "corr-lot7",
		}, nil
	}
	h, err := ws.NewSameOriginHTTPHandler(sessions, tlAuth)
	if err != nil {
		t.Fatalf("NewSameOriginHTTPHandler: %v", err)
	}
	getHTML := func(target string) (int, string) {
		t.Helper()
		wire, _, _ := strings.Cut(target, "#")
		req := httptest.NewRequest(http.MethodGet, wire, nil)
		req.Header.Set("Authorization", "Bearer alice")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Open filtered/grouped/sorted Work Queue page 2 with inc-054 selected via restore=1!
	startURL := "/command/work-queue?view=all&status=new&group=status&sort=oldest&selected=Incident%3Ainc-054&restore=1"
	code, wqHTML := getHTML(startURL)
	if code != http.StatusOK || !strings.Contains(wqHTML, "Incident — inc-054") ||
		!strings.Contains(wqHTML, `aria-selected="true"`) ||
		!strings.Contains(wqHTML, `id="selected-context" tabindex="-1"`) ||
		!strings.Contains(wqHTML, "Page précédente") {
		t.Fatalf("filtered multi-page restore failed: code=%d body=%s", code, wqHTML)
	}

	// 2. Follow generated Incident Detail link — must carry presentation-only return_* params!
	detMatch := regexp.MustCompile(`href="(/command/incident-detail\?[^"]+)"`).FindStringSubmatch(wqHTML)
	if len(detMatch) != 2 {
		t.Fatalf("missing Incident Detail link in Work Queue HTML: %s", wqHTML)
	}
	detailHref := html.UnescapeString(detMatch[1])
	for _, want := range []string{"incident=inc-054", "return_view=all", "return_status=new", "return_group=status", "return_sort=oldest"} {
		if !strings.Contains(detailHref, want) {
			t.Fatalf("Incident Detail link lost return param %q: %s", want, detailHref)
		}
	}
	code, detHTML := getHTML(detailHref)
	if code != http.StatusOK || !strings.Contains(detHTML, "Incident inc-054") {
		t.Fatalf("Incident Detail failed: code=%d body=%s", code, detHTML)
	}

	// 3. Follow Case Timeline link from Incident Detail, then return to Incident Detail, then return to Work Queue!
	caseMatch := regexp.MustCompile(`href="(/case-timeline\?[^"]+)"`).FindStringSubmatch(detHTML)
	if len(caseMatch) != 2 {
		t.Fatalf("missing Case Timeline link in Incident Detail: %s", detHTML)
	}
	caseHref := html.UnescapeString(caseMatch[1])
	code, tlHTML := getHTML(caseHref)
	if code != http.StatusOK || !strings.Contains(tlHTML, "Retour à Incident Detail") {
		t.Fatalf("Case Timeline failed: code=%d body=%s", code, tlHTML)
	}
	backDetMatch := regexp.MustCompile(`href="(/command/incident-detail\?[^"]+)"`).FindStringSubmatch(tlHTML)
	if len(backDetMatch) != 2 {
		t.Fatalf("missing Incident Detail return link on Case Timeline: %s", tlHTML)
	}
	backDetHref := html.UnescapeString(backDetMatch[1])
	if !strings.Contains(backDetHref, "return_status=new") || !strings.Contains(backDetHref, "return_group=status") {
		t.Fatalf("Case Timeline dropped Work Queue return filters: %s", backDetHref)
	}
	code, detHTML2 := getHTML(backDetHref)
	if code != http.StatusOK {
		t.Fatalf("returned Incident Detail failed: %d", code)
	}

	// 4. Follow Incident Detail ReturnHref back to Work Queue — filters, sort, group, restore=1, #selected-context intact!
	retMatch := regexp.MustCompile(`aria-label="Retour à la Work Queue"><a href="([^"]+)"`).FindStringSubmatch(detHTML2)
	if len(retMatch) != 2 {
		t.Fatalf("missing Work Queue return link in Incident Detail: %s", detHTML2)
	}
	retHref := html.UnescapeString(retMatch[1])
	if !strings.HasSuffix(retHref, "#selected-context") || !strings.Contains(retHref, "restore=1") ||
		!strings.Contains(retHref, "status=new") || !strings.Contains(retHref, "group=status") || !strings.Contains(retHref, "sort=oldest") {
		t.Fatalf("Work Queue return href lost filters/restore/focus anchor: %s", retHref)
	}
	code, wqReturned := getHTML(retHref)
	if code != http.StatusOK || !strings.Contains(wqReturned, "Incident — inc-054") ||
		!strings.Contains(wqReturned, `aria-selected="true"`) ||
		!strings.Contains(wqReturned, `id="selected-context" tabindex="-1"`) {
		t.Fatalf("restored Work Queue failed: code=%d body=%s", code, wqReturned)
	}

	// 5. Reject forged scope params on Incident Detail BEFORE session/owner access!
	for _, bad := range []string{
		"/command/incident-detail?incident=inc-054&tenant=t2",
		"/command/incident-detail?incident=inc-054&return_view=tasks",
		"/command/incident-detail?incident=inc-054&return_group=evil",
		"/command/incident-detail?incident=inc-054&return_sort=random",
	} {
		if badCode, _ := getHTML(bad); badCode != http.StatusBadRequest {
			t.Fatalf("expected 400 on forged Incident Detail param %q, got %d", bad, badCode)
		}
	}

	// 6. CTX-03: BuildAuthorizedWorkQueueReturnURL preserves authorized selection, and strips revoked selection!
	evalOK := contextenvelope.ReturnEvaluation{Allowed: true, Scrubbed: false, ReturnOrigin: "/command/work-queue"}
	authURL := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "all", "new", "", "status", "oldest", "", "Incident:inc-054")
	if !strings.Contains(authURL, "selected=Incident%3Ainc-054") || !strings.Contains(authURL, "restore=1") || !strings.HasSuffix(authURL, "#selected-context") {
		t.Fatalf("BuildAuthorizedWorkQueueReturnURL failed for authorized incident: url=%q", authURL)
	}
	// Empty view with valid Incident selection auto-assigns view=incidents + restore=1!
	autoViewURL := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "", "", "", "", "", "", "Incident:inc-054")
	if !strings.Contains(autoViewURL, "view=incidents") || !strings.Contains(autoViewURL, "restore=1") {
		t.Fatalf("expected auto view=incidents on empty view, got %q", autoViewURL)
	}
	// Revoke inc-054: BuildAuthorizedWorkQueueReturnURL MUST scrub selected AND HTTP return MUST 404!
	ws.CommandOwner.RevokeObject("tenant-a", "prod", string(queue.Incident), "inc-054")
	scrubbedURL := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "all", "new", "", "status", "oldest", "", "Incident:inc-054")
	if strings.Contains(scrubbedURL, "inc-054") || strings.Contains(scrubbedURL, "selected=") || strings.Contains(scrubbedURL, "restore=") {
		t.Fatalf("CTX-03: revoked incident leaked into return URL: url=%q", scrubbedURL)
	}
	if parsed, pErr := url.Parse(scrubbedURL); pErr != nil || parsed.Path != "/command/work-queue" || parsed.Query().Get("status") != "new" {
		t.Fatalf("CTX-03: scrubbed return URL did not preserve safe collection filters: %q err=%v", scrubbedURL, pErr)
	}
	if revCode, revBody := getHTML(retHref); revCode != http.StatusNotFound || strings.Contains(revBody, "inc-054") {
		t.Fatalf("CTX-03: revoked incident returned HTTP %d or leaked ID: %s", revCode, revBody)
	}
}

func TestLot7CTX01Through03ServerComputedDestinationAuthRouteRegistryAndExpiry(t *testing.T) {
	ctx := context.Background()
	ws, err := NewCommandInvestigateWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	// Route Registry verification (CTX-02): mounted routes vs unmounted ghost routes!
	reg := CommandInvestigateRouteRegistry()
	if reg == nil || !reg.IsMountedHTTP("/command/work-queue") || !reg.IsMountedHTTP("/command/incident-detail") || !reg.IsMountedHTTP("/case-timeline") {
		t.Fatal("CTX-02: expected all 3 mounted HTTP routes in CommandInvestigateRouteRegistry")
	}
	if _, _, ok := reg.Lookup("/command"); ok {
		t.Fatal("CTX-02: unmounted bare /command route must NOT be registered")
	}
	if _, _, ok := reg.Lookup("/investigate/case-timeline"); ok {
		t.Fatal("CTX-02: unmounted /investigate/case-timeline ghost route must NOT be registered")
	}
	merged, mErr := contextenvelope.MergeRouteRegistries(reg)
	if mErr != nil || len(merged.Entries()) != len(reg.Entries()) || len(CommandInvestigateMountedRoutes()) != 54 {
		t.Fatalf("expected %d merged entries and 54 mounted routes, got merged=%d mounted=%d err=%v", len(reg.Entries()), len(merged.Entries()), len(CommandInvestigateMountedRoutes()), mErr)
	}
	for _, mountedPath := range []string{"/command/incidents", "/command/tasks", "/command/bulk", "/command/escalations", "/investigate/timeline", "/command/incidents/create", "/investigate/timeline/entries"} {
		if !reg.IsMountedHTTP(mountedPath) {
			t.Fatalf("CTX-02: expected %s to be registered as SurfaceMountedHTTP", mountedPath)
		}
	}

	// CTX-01: Zero-permission caller with EMPTY ReturnOrigin and forged DestinationAuthorization=Allow MUST FAIL CLOSED!
	forgedEmpty := ws.ProjectCommandContext(ctx, "intruder", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "",
	})
	if forgedEmpty.State != contextenvelope.StatePermissionDenied || forgedEmpty.ServerAuthorized || forgedEmpty.ProtectedRefsVisible {
		t.Fatalf("CTX-01: forged empty-ReturnOrigin projection must fail closed, got %+v", forgedEmpty)
	}

	// Authorize alice with live scope + Command read + Case read!
	ws.Auth.Grant("alice", "tenant-a", "prod", queue.PermCommandRead, queue.PermIncidentRead, queue.PermInvestigateCaseRead)
	// Client passes AuthorizationDeny & ContextFresh=false — server ignores client flags and authorizes!
	validEnv := ws.ProjectCommandContext(ctx, "alice", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: false, EnvironmentCompatible: false,
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/command/work-queue",
	})
	if validEnv.State != contextenvelope.StateContextValid || !validEnv.ServerAuthorized || validEnv.IssuedAt == nil || validEnv.ExpiresAt == nil ||
		validEnv.ReturnSurfaceKind != contextenvelope.SurfaceMountedHTTP {
		t.Fatalf("CTX-01/02: expected server-authorized mounted-http envelope, got %+v", validEnv)
	}

	// Unregistered ghost route /investigate/case-timeline MUST scrub ReturnOrigin & ReturnSurfaceKind even when destination is authorized!
	ghostEnv := ws.ProjectCommandContext(ctx, "alice", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/investigate/case-timeline",
	})
	if ghostEnv.ReturnOrigin != "" || ghostEnv.ReturnSurfaceKind != "" {
		t.Fatalf("CTX-02: unregistered ghost route must be scrubbed, got %+v", ghostEnv)
	}

	// /case-timeline mounted route allowed when alice has PermInvestigateCaseRead!
	tlEnv := ws.ProjectCommandContext(ctx, "alice", "tenant-a", "prod", contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/case-timeline",
	})
	if tlEnv.State != contextenvelope.StateContextValid || tlEnv.ReturnOrigin != "/case-timeline" || tlEnv.ReturnSurfaceKind != contextenvelope.SurfaceMountedHTTP {
		t.Fatalf("expected valid /case-timeline return envelope, got %+v", tlEnv)
	}

	// Expired envelope MUST fail closed with context-expired!
	authz := NewCommandInvestigateReturnAuthorizer("alice", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
	if len(authz.RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("expected CommandInvestigateReturnAuthorizer to expose CommandInvestigateRouteRegistry")
	}
	expEval := contextenvelope.EvaluateReturnAt(ctx, validEnv.ExpiresAt.Add(time.Minute), validEnv, contextenvelope.ReturnScope{
		TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
	}, authz)
	if expEval.Allowed || !expEval.Scrubbed || expEval.Reason != "context-expired" {
		t.Fatalf("CTX-01: expired envelope must fail closed with context-expired, got %+v", expEval)
	}

	// CTX-05 nit: ".." in scope ref rejected by validScopeRef!
	if validScopeRef("tenant..a") || validScopeRef("..") {
		t.Fatal("CTX-05: validScopeRef must reject .. path traversal")
	}

	// Nil workspace / scrubbed evaluation fail closed on BuildAuthorizedWorkQueueReturnURL!
	var nilWS *CommandInvestigateWorkspace
	evalOK := contextenvelope.ReturnEvaluation{Allowed: true, Scrubbed: false, ReturnOrigin: "/command/work-queue"}
	if u := nilWS.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "all", "", "", "", "", "", "Incident:x"); u != "/command/work-queue" {
		t.Fatalf("nil workspace must return bare origin without selected, got %q", u)
	}
	evalScrub := contextenvelope.ReturnEvaluation{Allowed: false, Scrubbed: true, ReturnOrigin: ""}
	if u := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalScrub, "all", "", "", "", "", "", "Incident:x"); u != "" {
		t.Fatalf("scrubbed eval must return empty URL, got %q", u)
	}

	// P3-3 & Coverage: exercise base64url cursor up to 256 bytes (>128 bytes allowed!), task auto-view, empty query,
	// and AuthorizeDestinationContext / AuthorizeReturnRoute branches (safeCommandFallback, nil/cancelled/cross-tenant/
	// empty-env/investigate/default/case-timeline/incident-detail/incidents-collection)!
	longCursor := strings.Repeat("AbCdEf0123456789_-", 10) // 180 bytes (>128, <=256)
	if u := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "", "", "", "", "", longCursor, ""); !strings.Contains(u, "cursor="+longCursor) {
		t.Fatalf("P3-3: 180-byte base64url cursor should be preserved, got %q", u)
	}
	if u := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "", "", "", "", "", strings.Repeat("a", 257), ""); u != "/command/work-queue" {
		t.Fatalf("P3-3: >256-byte cursor must be stripped, got %q", u)
	}
	if isValidQueueCursor("bad+cursor=") || isValidQueueCursor("") {
		t.Fatal("P3-3: invalid base64url cursor characters must be rejected")
	}
	// Seed a real Incident + Task via IncidentSvc/TaskSvc to test Task auto-view (view=tasks + restore=1) in BuildAuthorizedWorkQueueReturnURL!
	ws.Auth.Grant("alice", "tenant-a", "prod", queue.PermIncidentManage, queue.PermTaskManage, queue.PermCommandCoordinate)
	if err := ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
		PrincipalRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	}); err != nil {
		t.Fatalf("register alice: %v", err)
	}
	aliceCaller := queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		CorrelationID:  "corr-lot7-cov",
		DeploymentMode: queue.DeploymentInternal,
		Permissions:    []string{queue.PermCommandRead, queue.PermCommandCoordinate, queue.PermIncidentRead, queue.PermIncidentManage, queue.PermTaskManage},
	}
	incNow := time.Now().UTC()
	if _, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, aliceCaller, queue.CreateIncidentRequest{
		IncidentID: "inc-cov-1", DedupKey: "ddk-cov-1", Title: "Cov incident",
		BusinessImpact: "impact", NextAction: "verify", NextActionDueAt: incNow.Add(time.Hour).Format(time.RFC3339Nano),
		Priority: "p2", Urgency: "medium", Impact: "medium", SourceRef: "command-intake", SourceVersion: "v1", Rationale: "cov",
	}); err != nil {
		t.Fatalf("CreateIncident: %v", err)
	}
	if _, err := ws.TaskSvc.CreateTask(ctx, aliceCaller, queue.CreateTaskRequest{
		TaskID: "tsk-cov-1", Title: "Cov task", ExpectedResult: "done",
		SourceKind: "incident", SourceID: "inc-cov-1", IncidentID: "inc-cov-1", OwnerRef: "alice", Priority: "p2",
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if u := ws.BuildAuthorizedWorkQueueReturnURL(ctx, "alice", "tenant-a", "prod", evalOK, "", "", "", "", "", "", "Task:tsk-cov-1"); !strings.Contains(u, "view=tasks") || !strings.Contains(u, "restore=1") || !strings.HasSuffix(u, "#selected-context") {
		t.Fatalf("expected auto view=tasks + restore=1 for task selection, got %q", u)
	}

	// AuthorizeDestinationContext & AuthorizeReturnRoute exhaustive branches!
	var nilAuthz *CommandInvestigateReturnAuthorizer
	if d, _ := nilAuthz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny destination context")
	}
	if d, _ := nilAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{}); d.Allowed {
		t.Fatal("nil authorizer must deny return route")
	}
	noAuthz := NewCommandInvestigateReturnAuthorizer("bob", "tenant-a", "prod", nil, nil, nil, nil)
	if noAuthz.canReadWorkQueue(ctx, "tenant-a", "prod") || noAuthz.safeCommandFallback(ctx, "tenant-a", "prod") != "" {
		t.Fatal("nil auth must deny work-queue read and return empty fallback")
	}
	if d, _ := authz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Command", DestinationTenantRef: "tenant-b", EnvironmentRef: "prod",
	}); d.Allowed {
		t.Fatal("cross-tenant destination must fail closed")
	}
	if d, _ := authz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Command", DestinationTenantRef: "tenant-a", EnvironmentRef: "",
	}); !d.Allowed || d.EnvironmentCompatible {
		t.Fatalf("empty env should check active env and report envCompat=false, got %+v", d)
	}
	if d, _ := authz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Investigate", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); !d.Allowed || !d.EnvironmentCompatible {
		t.Fatalf("investigate destination with PermInvestigateCaseRead should allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "Govern", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
	}); d.Allowed {
		t.Fatal("unsupported destination product Govern must fail closed")
	}
	// AuthorizeReturnRoute branches: /case-timeline extra ref, /command/incident-detail, /command/incidents collection!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "case-timeline", EmbeddedObjectRefs: []string{"extra"},
	}); d.Allowed {
		t.Fatal("/case-timeline with embedded object refs must fail closed")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incident-detail",
	}); !d.Allowed {
		t.Fatalf("/command/incident-detail with PermIncidentRead should allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incident-detail", EmbeddedObjectRefs: []string{"inc-1"},
	}); d.Allowed || d.SafeFallbackRoute != "/command/work-queue" {
		t.Fatalf("/command/incident-detail with path ref must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents",
	}); !d.Allowed {
		t.Fatalf("/command/incidents collection with PermIncidentRead should allow, got %+v", d)
	}
	// Caller with CommandRead only (no IncidentRead) gets fallback on /command/incidents!
	ws.Auth.Grant("cmd-only", "tenant-a", "prod", queue.PermCommandRead)
	cmdOnlyAuthz := NewCommandInvestigateReturnAuthorizer("cmd-only", "tenant-a", "prod", ws.Auth, ws.CommandStore, ws.CommandOwner, ws.CaseBridge)
	if d, _ := cmdOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "incidents",
	}); d.Allowed || d.SafeFallbackRoute != "/command/work-queue" {
		t.Fatalf("cmd-only caller on /command/incidents must deny with fallback, got %+v", d)
	}
	if d, _ := cmdOnlyAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "work-queue", EmbeddedObjectRefs: []string{"x"},
	}); d.Allowed || d.SafeFallbackRoute != "/command/work-queue" {
		t.Fatalf("/command/work-queue with path ref must deny with fallback, got %+v", d)
	}
}
