package inspectionhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

func TestVerifiedSessionResolverFailClosedExpiryAndRevocation(t *testing.T) {
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	res := NewVerifiedSessionResolver().WithClock(func() time.Time { return now })

	tok := "insp-opaque-" + "token-9988"
	sess := Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	if err := res.RegisterSession(tok, sess, now.Add(20*time.Minute)); err != nil {
		t.Fatalf("register: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, route, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	ctx, got, err := res.ResolveInspectionSession(req)
	if err != nil || ctx == nil || got.Principal != "inv-1" || len(got.AuthorizedEnvironments) != 1 || got.AuthorizedEnvironments[0] != "prod" {
		t.Fatalf("bearer resolve failed: got=%+v err=%v", got, err)
	}

	cookieReq := httptest.NewRequest(http.MethodPost, route, nil)
	cookieReq.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tok})
	if _, gotC, err := res.ResolveInspectionSession(cookieReq); err != nil || gotC.Tenant != "tenant-a" {
		t.Fatalf("cookie resolve failed: got=%+v err=%v", gotC, err)
	}

	// L2 #7 Regression: empty, wildcard, or mismatched AuthorizedEnvironments MUST be rejected at RegisterSession!
	if err := res.RegisterSession("tok-empty-envs-1", Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod"}, now.Add(time.Minute)); err == nil {
		t.Fatal("L2 #7: empty AuthorizedEnvironments must fail registration")
	}
	if err := res.RegisterSession("tok-wild-envs-1", Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"*"}}, now.Add(time.Minute)); err == nil {
		t.Fatal("L2 #7: wildcard AuthorizedEnvironments must fail registration")
	}
	if err := res.RegisterSession("tok-mismatch-envs-1", Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"staging"}}, now.Add(time.Minute)); err == nil {
		t.Fatal("L2 #7: active env absent from AuthorizedEnvironments must fail registration")
	}

	// L2 #14 Regression: duplicate Authorization headers and duplicate cmdr_session cookies MUST fail closed!
	dupAuth := httptest.NewRequest(http.MethodPost, route, nil)
	dupAuth.Header.Add("Authorization", "Bearer "+tok)
	dupAuth.Header.Add("Authorization", "Bearer second-token-999")
	if _, _, err := res.ResolveInspectionSession(dupAuth); err == nil {
		t.Fatal("L2 #14: duplicate Authorization headers must fail closed")
	}
	dupCookie := httptest.NewRequest(http.MethodPost, route, nil)
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tok})
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "second-cookie-999"})
	if _, _, err := res.ResolveInspectionSession(dupCookie); err == nil {
		t.Fatal("L2 #14: duplicate cmdr_session cookies must fail closed")
	}

	if _, _, err := res.ResolveInspectionSession(httptest.NewRequest(http.MethodPost, route, nil)); err == nil {
		t.Fatal("missing auth must fail")
	}
	badScheme := httptest.NewRequest(http.MethodPost, route, nil)
	badScheme.Header.Set("Authorization", "Basic abcdefghij")
	if _, _, err := res.ResolveInspectionSession(badScheme); err == nil {
		t.Fatal("non-Bearer must fail")
	}
	shortReq := httptest.NewRequest(http.MethodPost, route, nil)
	shortReq.Header.Set("Authorization", "Bearer short")
	if _, _, err := res.ResolveInspectionSession(shortReq); err == nil {
		t.Fatal("short bearer must fail")
	}
	badCookie := httptest.NewRequest(http.MethodPost, route, nil)
	badCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "has space here"})
	if _, _, err := res.ResolveInspectionSession(badCookie); err == nil {
		t.Fatal("whitespace cookie must fail")
	}
	if err := res.RegisterSession("short", sess, now.Add(time.Minute)); err == nil {
		t.Fatal("short token must fail registration")
	}
	if err := res.RegisterSession(tok, Session{Principal: "p", Tenant: "*", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(time.Minute)); err == nil {
		t.Fatal("wildcard tenant must fail registration")
	}
	now = now.Add(25 * time.Minute)
	if _, _, err := res.ResolveInspectionSession(req); err != ErrInspectionExpired {
		t.Fatalf("expected ErrInspectionExpired, got %v", err)
	}
	now = now.Add(-10 * time.Minute)
	res.RevokeSession(tok)
	if _, _, err := res.ResolveInspectionSession(req); err != ErrInspectionUnauthorized {
		t.Fatalf("expected ErrInspectionUnauthorized after revoke, got %v", err)
	}
	// L2 #14 Regression: revoked token MUST NOT be resurrectable!
	if err := res.RegisterSession(tok, sess, now.Add(time.Hour)); err != ErrInspectionUnauthorized {
		t.Fatalf("L2 #14: revoked token resurrection must fail closed, got %v", err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := res.ResolveInspectionSession(req.WithContext(cctx)); err == nil {
		t.Fatal("cancelled ctx must fail")
	}
	var nilRes *VerifiedSessionResolver
	nilRes.RevokeSession(tok)
	if _, _, err := nilRes.ResolveInspectionSession(nil); err == nil {
		t.Fatal("nil resolver must fail")
	}
}

func TestCanonicalInspectionAccessPolicyAndContextEnvelope(t *testing.T) {
	ctx := context.Background()
	pol := NewCanonicalInspectionAccessPolicy()
	sess := Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	req := Request{TenantRef: "tenant-a", EnvironmentRef: "prod", EventRef: "ev-1", JobID: "job-1", RunID: "run-1", CorrelationID: "c-1", SourceHint: "edr"}

	// Fail-closed before grants!
	if ok, _ := pol.CanReadSearchJobSource(ctx, sess, "job-1", "edr"); ok {
		t.Fatal("must deny search before grants")
	}
	if dec, _ := pol.EvaluateTelemetryAccess(ctx, sess, "edr", "ev-1"); dec.Allowed {
		t.Fatal("must deny telemetry before grants")
	}
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "source.ip", "1.2.3.4"); ok {
		t.Fatal("must deny pivot before grants")
	}

	// L2 #3: Grant ONLY canonical catalog permissions + typed host raw/rendered/pivot access!
	pol.Grant("inv-1", "tenant-a", "prod", eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead)
	pol.AllowRenderedAccess("inv-1", "tenant-a", "prod")
	pol.AllowSource("inv-1", "tenant-a", "prod", "edr")
	pol.SetRedactedFields("inv-1", "tenant-a", "prod", "edr", "secret.field")

	if ok, _ := pol.CanReadSearchJobSource(ctx, sess, "job-1", "edr"); !ok {
		t.Fatal("expected search read allowed")
	}
	dec, _ := pol.EvaluateTelemetryAccess(ctx, sess, "edr", "ev-1")
	if !dec.Allowed || dec.RawDecision != inspection.AccessDeny || dec.RenderDecision != inspection.AccessAllow || !dec.RedactedFields["secret.field"] {
		t.Fatalf("unexpected telemetry decision: %+v", dec)
	}
	// Telemetry read alone MUST NOT grant Pivot draft!
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "source.ip", "1.2.3.4"); ok {
		t.Fatal("telemetry read alone must NOT grant pivot")
	}
	// Pivot requires BOTH AllowPivotDraft AND canonical Query/Search permission!
	pol.AllowPivotDraft("inv-1", "tenant-a", "prod")
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "source.ip", "1.2.3.4"); ok {
		t.Fatal("AllowPivotDraft without canonical Search/Query perm must deny")
	}
	pol.Grant("inv-1", "tenant-a", "prod", eventsearch.PermissionQueryRead)
	pol.AllowRawAccess("inv-1", "tenant-a", "prod")
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "source.ip", "1.2.3.4"); !ok {
		t.Fatal("expected pivot allowed on non-redacted field")
	}
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "secret.field", "val"); ok {
		t.Fatal("redacted field must be blocked from pivot")
	}
	decRaw, _ := pol.EvaluateTelemetryAccess(ctx, sess, "edr", "ev-1")
	if decRaw.RawDecision != inspection.AccessAllow {
		t.Fatal("expected raw allow after AllowRawAccess")
	}

	// Bad session envs fail closed across all 3 methods (L2 #7)!
	badEnvSess := Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"staging"}}
	if ok, _ := pol.CanReadSearchJobSource(ctx, badEnvSess, "job-1", "edr"); ok {
		t.Fatal("mismatched session AuthorizedEnvironments must deny search")
	}
	if dec, _ := pol.EvaluateTelemetryAccess(ctx, badEnvSess, "edr", "ev-1"); dec.Allowed {
		t.Fatal("mismatched session AuthorizedEnvironments must deny telemetry")
	}
	if ok, _ := pol.CanDraftPivot(ctx, badEnvSess, req, "source.ip", "1"); ok {
		t.Fatal("mismatched session AuthorizedEnvironments must deny pivot")
	}

	// Revocation coverage + nil receiver!
	if ok, _ := pol.CanDraftPivot(ctx, sess, Request{TenantRef: "tenant-b", EnvironmentRef: "prod", SourceHint: "edr"}, "source.ip", "1"); ok {
		t.Fatal("cross-tenant pivot must deny")
	}
	pol.RevokeRawAccess("inv-1", "tenant-a", "prod")
	pol.RevokeRenderedAccess("inv-1", "tenant-a", "prod")
	pol.RevokePivotDraft("inv-1", "tenant-a", "prod")
	pol.SetRedactedFields("inv-1", "tenant-a", "prod", "edr")
	pol.RevokeSource("inv-1", "tenant-a", "prod", "edr")
	if ok, _ := pol.CanReadSearchJobSource(ctx, sess, "job-1", "edr"); ok {
		t.Fatal("revoked source must deny search")
	}
	if dec, _ := pol.EvaluateTelemetryAccess(ctx, sess, "edr", "ev-1"); dec.Allowed {
		t.Fatal("revoked source must deny telemetry")
	}
	pol.AllowPivotDraft("inv-1", "tenant-a", "prod")
	if ok, _ := pol.CanDraftPivot(ctx, sess, req, "source.ip", "1"); ok {
		t.Fatal("revoked source must deny pivot")
	}
	pol.RevokePermission("inv-1", "tenant-a", "prod", eventsearch.PermissionQueryRead)
	var nilPol *CanonicalInspectionAccessPolicy
	nilPol.Grant("p", "t", "e", eventsearch.PermissionSearchJobRead)
	nilPol.RevokePermission("p", "t", "e", eventsearch.PermissionSearchJobRead)
	nilPol.AllowRawAccess("p", "t", "e")
	nilPol.RevokeRawAccess("p", "t", "e")
	nilPol.AllowRenderedAccess("p", "t", "e")
	nilPol.RevokeRenderedAccess("p", "t", "e")
	nilPol.AllowPivotDraft("p", "t", "e")
	nilPol.RevokePivotDraft("p", "t", "e")
	nilPol.AllowSource("p", "t", "e", "s")
	nilPol.RevokeSource("p", "t", "e", "s")
	nilPol.SetRedactedFields("p", "t", "e", "s", "f")
	if ok, _ := nilPol.CanReadSearchJobSource(ctx, sess, "j", "s"); ok {
		t.Fatal("nil policy must deny")
	}
	if dec, _ := nilPol.EvaluateTelemetryAccess(ctx, sess, "s", "e"); dec.Allowed {
		t.Fatal("nil policy must deny telemetry")
	}
	if ok, _ := nilPol.CanDraftPivot(ctx, sess, req, "f", "v"); ok {
		t.Fatal("nil policy must deny pivot")
	}

	// L2 #1 Regression: cross-tenant ProjectInspectionContext with empty ReturnOrigin MUST fail closed!
	crossProj := ProjectInspectionContext(ctx, sess, pol, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	})
	if crossProj.State != contextenvelope.StatePermissionDenied || crossProj.ProtectedRefsVisible {
		t.Fatalf("L2 #1: cross-tenant inspection projection must fail closed, got %+v", crossProj)
	}

	// CTX-01: Investigate-only inspection authorizer MUST fail closed when destination is a foreign product (Command).
	foreignDest := ProjectInspectionContext(ctx, sess, pol, contextenvelope.Input{
		SourceProduct: "Investigate", DestinationProduct: "Command",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/investigate/event-search",
	})
	if foreignDest.State != contextenvelope.StatePermissionDenied || foreignDest.ServerAuthorized {
		t.Fatalf("CTX-01: foreign destination product must fail closed under Investigate-only authorizer, got %+v", foreignDest)
	}

	// Context Envelope Projection & Return Evaluation (server-computed destination auth, ignoring forged client flags)!
	envRes := ProjectInspectionContext(ctx, sess, pol, contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: false, EnvironmentCompatible: false,
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/investigate/event-search",
	})
	if envRes.State != contextenvelope.StateContextValid || !envRes.ServerAuthorized || envRes.ReturnOrigin != "/investigate/event-search" {
		t.Fatalf("expected valid server-authorized inspection context projection, got %+v", envRes)
	}
	evalOK := EvaluateInspectionReturn(ctx, sess, pol, []string{"tenant-a"}, envRes)
	if !evalOK.Allowed || evalOK.Scrubbed || evalOK.ReturnOrigin != "/investigate/event-search" {
		t.Fatalf("expected allowed return, got %+v", evalOK)
	}
	// L2 #7 Regression: empty AuthorizedEnvironments MUST fail closed on EvaluateInspectionReturn (no silent synthesis)!
	evalEmptyEnvs := EvaluateInspectionReturn(ctx, Session{Principal: "inv-1", Tenant: "tenant-a", Environment: "prod"}, pol, []string{"tenant-a"}, envRes)
	if evalEmptyEnvs.Allowed || !evalEmptyEnvs.Scrubbed || evalEmptyEnvs.Reason != "environment-changed" {
		t.Fatalf("L2 #7: empty AuthorizedEnvironments must fail closed with environment-changed, got %+v", evalEmptyEnvs)
	}

	authz := NewInspectionReturnRouteAuthorizer(sess, pol)
	// CTX-03: With zero authorized sources after RevokeSource above, event-inspection MUST deny fail-closed!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection"}); d.Allowed {
		t.Fatalf("event-inspection without any authorized source must fail closed, got %+v", d)
	}
	pol.AllowSource("inv-1", "tenant-a", "prod", "edr")
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection"}); !d.Allowed {
		t.Fatalf("event-inspection collection with live source grant must allow, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-search", EmbeddedObjectRefs: []string{"ev-1"}}); d.Allowed || d.SafeFallbackRoute != "/investigate/event-search" {
		t.Fatalf("object ref on event-search must scrub to /investigate/event-search, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection", EmbeddedObjectRefs: []string{"ev-1"}}); d.Allowed || d.SafeFallbackRoute != "/investigate/event-search" {
		t.Fatalf("object ref on event-inspection must scrub to /investigate/event-search, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "other"}); d.Allowed || d.SafeFallbackRoute != "/investigate/event-search" {
		t.Fatalf("unknown investigate collection must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-b", EnvironmentRef: "prod", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("tenant mismatch must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("env mismatch must deny")
	}
	pol.RevokePermission("inv-1", "tenant-a", "prod", eventsearch.PermissionSearchJobRead)
	evalRevoked := EvaluateInspectionReturn(ctx, sess, pol, []string{"tenant-a"}, envRes)
	if evalRevoked.Allowed || !evalRevoked.Scrubbed || evalRevoked.ReturnOrigin != "" {
		t.Fatalf("revoked search perm must scrub return origin, got %+v", evalRevoked)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "event-inspection", EmbeddedObjectRefs: []string{"ev-1"}}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("without search perm fallback must be empty, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate", Collection: "other"}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("without search perm unknown fallback must be empty, got %+v", d)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := authz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate"}); d.Allowed {
		t.Fatal("cancelled ctx must deny")
	}
	pivAuthz := pivotReturnAuthorizer{session: sess}
	if d, _ := pivAuthz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{}); d.Allowed {
		t.Fatal("cancelled pivotReturnAuthorizer must deny")
	}
	if d, _ := pivAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-b", EnvironmentRef: "prod"}); d.Allowed {
		t.Fatal("mismatched tenant pivotReturnAuthorizer must deny")
	}
	if d, _ := pivAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command"}); d.Allowed {
		t.Fatal("foreign root pivotReturnAuthorizer must deny")
	}

	// L2 #16 Regression: oversized >128-byte tenant ref in pivot_http.go fails closed (404) instead of 200 OK with error envelope!
	longTenant := "t-" + strings.Repeat("a", 140)
	s, srch, ev := standardOwners()
	s.scope.Tenant = longTenant
	ev.owned.Event.TenantRef = longTenant
	h := newTestHandler(t, s, srch, ev)
	status, _ := pivotRequest(t, h, func(q map[string]any) {
		q["tenantRef"] = longTenant
	})
	if status != http.StatusNotFound {
		t.Fatalf("L2 #16: >128-byte tenantRef rejected by context-envelope must fail closed with 404, got %d", status)
	}
}
