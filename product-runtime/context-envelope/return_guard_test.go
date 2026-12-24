package contextenvelope

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type stubReturnAuthorizer struct {
	fn     func(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error)
	destFn func(ctx context.Context, req DestinationContextAuthRequest) (DestinationContextAuthDecision, error)
	reg    *RouteRegistry
}

func (s *stubReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
	return s.fn(ctx, req)
}

func (s *stubReturnAuthorizer) AuthorizeDestinationContext(ctx context.Context, req DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
	if s.destFn != nil {
		return s.destFn(ctx, req)
	}
	return DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          true,
	}, nil
}

func (s *stubReturnAuthorizer) RouteRegistry() *RouteRegistry {
	if s.reg != nil {
		return s.reg
	}
	reg, err := NewRouteRegistry(
		RouteEntry{Path: "/investigate/cases", OwnerModule: "case-queue", Product: "investigate", SurfaceKind: SurfaceDomainContract, AllowObjectSuffix: true, MaxObjectSegments: 1, RequiredPermissions: []string{"perm.investigate.case.read"}},
		RouteEntry{Path: "/settings/tenants", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: SurfaceDomainContract, RequiredPermissions: []string{"perm.platform-settings.tenant.read"}},
	)
	if err != nil {
		panic(err)
	}
	return reg
}

type legacyReturnOnlyAuthorizer struct {
	fn func(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error)
}

func (s *legacyReturnOnlyAuthorizer) AuthorizeReturnRoute(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
	return s.fn(ctx, req)
}

func TestAUDIT_L_ReturnContextHardening(t *testing.T) {
	ctx := context.Background()

	// 1. Canonical route validation & reference extraction.
	root, col, refs, ok := ExtractReturnRouteRefs("/investigate/cases/case-42/findings/f-9")
	if !ok || root != "investigate" || col != "cases" || !reflect.DeepEqual(refs, []string{"case-42", "findings", "f-9"}) {
		t.Fatalf("unexpected extracted route refs: ok=%t root=%q col=%q refs=%v", ok, root, col, refs)
	}
	if _, _, _, ok := ExtractReturnRouteRefs(""); ok {
		t.Fatal("empty origin must not extract route refs")
	}
	if _, _, _, ok := ExtractReturnRouteRefs("/noncanonical/object-1"); ok {
		t.Fatal("non-canonical route must not extract route refs")
	}
	if validReference("all") || validReference("tenant%a") {
		t.Fatal("wildcard/all references must be rejected")
	}

	// 2. Project scrubs ReturnOrigin on tenant change, denial, expiry, source-missing,
	// environment-tenant-mismatch, and object-bearing routes on environment incompatibility.
	base := Input{
		SourceProduct:                  "investigate",
		DestinationProduct:             "command",
		SourceTenantRef:                "tenant-a",
		DestinationTenantRef:           "tenant-a",
		EnvironmentRef:                 "env-prod",
		EnvironmentTenantRef:           "tenant-a",
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          true,
		DestinationAuthorization:       AuthorizationAllow,
		ContextFresh:                   true,
		ReturnOrigin:                   "/investigate/cases/case-secret-99",
	}

	// Tenant change scrubs object-bearing return route completely.
	tc := base
	tc.DestinationTenantRef = "tenant-b"
	if res := Project(tc); res.ReturnOrigin != "" || res.ClearedReason != "tenant-changed" {
		t.Fatalf("tenant change leaked return_origin: %#v", res)
	}

	// Permission denied / expired / source-missing scrub return_origin.
	denied := base
	denied.DestinationAuthorization = AuthorizationDeny
	if res := Project(denied); res.ReturnOrigin != "" || res.State != StatePermissionDenied {
		t.Fatalf("permission-denied leaked return_origin: %#v", res)
	}
	expired := base
	expired.ContextFresh = false
	if res := Project(expired); res.ReturnOrigin != "" || res.State != StateExpired {
		t.Fatalf("expired leaked return_origin: %#v", res)
	}
	missingSrc := base
	missingSrc.SourceTenantRef = ""
	if res := Project(missingSrc); res.ReturnOrigin != "" || res.State != StateSourceMissing {
		t.Fatalf("source-missing leaked return_origin: %#v", res)
	}

	// Environment mismatch or incompatibility scrubs deep object-bearing routes like /investigate/cases/case-secret-99.
	incomp := base
	incomp.EnvironmentCompatible = false
	if res := Project(incomp); res.ReturnOrigin != "" || res.State != StateContextIncompatible {
		t.Fatalf("incompatible env leaked object-bearing return_origin: %#v", res)
	}
	envReq := base
	envReq.EnvironmentRef = ""
	if res := Project(envReq); res.ReturnOrigin != "" || !res.EnvironmentChoiceRequired {
		t.Fatalf("missing required env leaked object-bearing return_origin: %#v", res)
	}
	envTenantMismatch := base
	envTenantMismatch.EnvironmentTenantRef = "tenant-b"
	if res := Project(envTenantMismatch); res.ReturnOrigin != "" || res.ClearedReason != "environment-tenant-mismatch" {
		t.Fatalf("env-tenant mismatch leaked return_origin: %#v", res)
	}
	if scrubObjectReturnOrigin("/invalid/path") != "" {
		t.Fatal("invalid route must scrub to empty")
	}

	// 3. ProjectAuthorized re-authorizes embedded object references and scrubs denied routes cleanly.
	var typedNil *stubReturnAuthorizer
	if res := ProjectAuthorized(nil, base, &stubReturnAuthorizer{}); res.State != StatePermissionDenied || res.ReturnOrigin != "" {
		t.Fatalf("nil ctx ProjectAuthorized must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, base, nil); res.State != StatePermissionDenied || res.ReturnOrigin != "" {
		t.Fatalf("nil authorizer ProjectAuthorized must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, base, typedNil); res.State != StatePermissionDenied || res.ReturnOrigin != "" {
		t.Fatalf("typed-nil authorizer ProjectAuthorized must fail closed: %#v", res)
	}
	// Invalid input passes through invalid error without calling authorizer.
	badIn := base
	badIn.ReturnOrigin = "/bad/route"
	if res := ProjectAuthorized(ctx, badIn, &stubReturnAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		t.Fatal("authorizer must not run on invalid input")
		return ReturnRouteAuthDecision{}, nil
	}}); res.Error != ErrorUnsafeReturnOrigin {
		t.Fatalf("expected ErrorUnsafeReturnOrigin, got %#v", res)
	}

	allowAuth := &stubReturnAuthorizer{fn: func(_ context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		if !reflect.DeepEqual(req.EmbeddedObjectRefs, []string{"case-secret-99"}) {
			t.Fatalf("expected embedded object refs passed to authorizer, got %v", req.EmbeddedObjectRefs)
		}
		return ReturnRouteAuthDecision{Allowed: true}, nil
	}}
	authRes := ProjectAuthorized(ctx, base, allowAuth)
	if authRes.State != StateContextValid || authRes.ReturnOrigin != "/investigate/cases/case-secret-99" {
		t.Fatalf("expected authorized projection preserving return route, got %#v", authRes)
	}

	// Denied return route with safe collection fallback replaces object route without leaking object ID.
	fallbackAuth := &stubReturnAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		return ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
	}}
	if res := ProjectAuthorized(ctx, base, fallbackAuth); res.State != StateContextValid || res.ReturnOrigin != "/investigate/cases" {
		t.Fatalf("expected safe collection fallback on denied return route, got %#v", res)
	}
	// Unsafe (object-bearing) fallback from authorizer is rejected and scrubbed to "".
	unsafeFallbackAuth := &stubReturnAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		return ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases/other-secret"}, nil
	}}
	if res := ProjectAuthorized(ctx, base, unsafeFallbackAuth); res.ReturnOrigin != "" {
		t.Fatalf("object-bearing fallback route must be scrubbed to empty, got %#v", res)
	}
	// Authorizer error scrubs return route to "".
	errAuth := &stubReturnAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		return ReturnRouteAuthDecision{}, errors.New("pdp down")
	}}
	if res := ProjectAuthorized(ctx, base, errAuth); res.ReturnOrigin != "" {
		t.Fatalf("authorizer error must scrub return route, got %#v", res)
	}
	// P1-3 Regression: legacy ReturnRouteAuthorizer without DestinationContextAuthorizer MUST fail closed in ProjectAuthorized!
	legacyOnly := &legacyReturnOnlyAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		return ReturnRouteAuthDecision{Allowed: true}, nil
	}}
	if res := ProjectAuthorized(ctx, base, legacyOnly); res.State != StatePermissionDenied || res.ServerAuthorized || res.ProtectedRefsVisible || res.ReturnOrigin != "" {
		t.Fatalf("P1-3: legacy non-DestinationContextAuthorizer must fail closed, got %#v", res)
	}
	// P1-3 Regression: ProjectServerAuthorized with nil RouteRegistry MUST fail closed!
	if res := ProjectServerAuthorized(ctx, base, allowAuth, allowAuth, nil); res.State != StatePermissionDenied || res.ServerAuthorized || res.ProtectedRefsVisible {
		t.Fatalf("P1-3: ProjectServerAuthorized with nil RouteRegistry must fail closed, got %#v", res)
	}

	// 4. EvaluateReturn re-checks tenant/environment drift & live revocation on return navigation.
	liveScope := ReturnScope{
		TenantRef:              "tenant-a",
		EnvironmentRef:         "env-prod",
		AuthorizedTenants:      []string{"tenant-a"},
		AuthorizedEnvironments: []string{"env-prod"},
	}
	evalOK := EvaluateReturn(ctx, authRes, liveScope, allowAuth)
	if !evalOK.Allowed || evalOK.Scrubbed || evalOK.ReturnOrigin != "/investigate/cases/case-secret-99" || !evalOK.ProtectedRefsVisible {
		t.Fatalf("expected allowed EvaluateReturn, got %#v", evalOK)
	}

	// Nil ctx / nil authorizer / masked envelope fail closed.
	if ev := EvaluateReturn(nil, authRes, liveScope, allowAuth); ev.Allowed || !ev.Scrubbed || ev.ReturnOrigin != "" {
		t.Fatalf("nil ctx EvaluateReturn must fail closed: %#v", ev)
	}
	if ev := EvaluateReturn(ctx, Project(denied), liveScope, allowAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-origin-unavailable" {
		t.Fatalf("masked envelope EvaluateReturn must fail closed: %#v", ev)
	}

	// Tenant switched after navigation -> scrub return route!
	switchedTenant := liveScope
	switchedTenant.TenantRef = "tenant-b"
	switchedTenant.AuthorizedTenants = []string{"tenant-b"}
	if ev := EvaluateReturn(ctx, authRes, switchedTenant, allowAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "tenant-changed" || ev.ReturnOrigin != "" {
		t.Fatalf("tenant switch must scrub return route: %#v", ev)
	}

	// Environment switched or revoked after navigation -> scrub return route!
	switchedEnv := liveScope
	switchedEnv.EnvironmentRef = "env-staging"
	switchedEnv.AuthorizedEnvironments = []string{"env-staging"}
	if ev := EvaluateReturn(ctx, authRes, switchedEnv, allowAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "environment-changed" || ev.ReturnOrigin != "" {
		t.Fatalf("environment switch must scrub return route: %#v", ev)
	}

	// Permission revoked on the referenced Case at return time -> scrub old object ID, allow only verified safe collection fallback.
	if ev := EvaluateReturn(ctx, authRes, liveScope, fallbackAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-permission-denied" || ev.ReturnOrigin != "/investigate/cases" {
		t.Fatalf("revoked return permission must scrub object ID to safe fallback: %#v", ev)
	}
	if ev := EvaluateReturn(ctx, authRes, liveScope, errAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-authorization-failed" || ev.ReturnOrigin != "" {
		t.Fatalf("authorizer error on return must fail closed with empty route: %#v", ev)
	}

	// L2 Round 1 [P1-3]: EvaluateReturn must validate current.EnvironmentRef even when
	// envelope.EnvironmentRef is empty, enforce state allowlist, and scrub tampered
	// StateContextIncompatible envelopes with object-bearing routes.
	tenantOnlyEnv := Project(Input{
		SourceProduct: "platform-settings", DestinationProduct: "govern",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		DestinationAuthorization: AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/settings/tenants",
	})
	if tenantOnlyEnv.State != StateContextValid || tenantOnlyEnv.EnvironmentRef != "" {
		t.Fatalf("expected valid tenant-only envelope, got %#v", tenantOnlyEnv)
	}
	allowSettings := &stubReturnAuthorizer{fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
		return ReturnRouteAuthDecision{Allowed: true}, nil
	}}
	for _, badEnv := range []string{"*", "all", "env\nprod", "env-unauth", "env\u200bprod"} {
		scope := ReturnScope{
			TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
			EnvironmentRef: badEnv, AuthorizedEnvironments: []string{"env-prod"},
		}
		if ev := EvaluateReturn(ctx, tenantOnlyEnv, scope, allowSettings); ev.Allowed || !ev.Scrubbed || ev.Reason != "environment-changed" || ev.ReturnOrigin != "" {
			t.Fatalf("P1-3: invalid/unauthorized current.EnvironmentRef %q with empty envelope env must fail closed, got %#v", badEnv, ev)
		}
	}
	// Unknown / empty envelope.State with ProtectedRefsVisible=true must fail closed.
	forgedState := authRes
	forgedState.State = State("")
	if ev := EvaluateReturn(ctx, forgedState, liveScope, allowSettings); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-origin-unavailable" {
		t.Fatalf("P1-3: forged empty state must fail closed, got %#v", ev)
	}
	forgedState.State = State("forged-state")
	if ev := EvaluateReturn(ctx, forgedState, liveScope, allowSettings); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-origin-unavailable" {
		t.Fatalf("P1-3: forged unknown state must fail closed, got %#v", ev)
	}
	// Tampered StateContextIncompatible carrying object-bearing route must fail closed.
	tamperedIncomp := Result{
		State: StateContextIncompatible, TenantRef: "tenant-a", EnvironmentRef: "",
		ReturnOrigin: "/investigate/cases/case-secret-99", ProtectedRefsVisible: true,
	}
	if ev := EvaluateReturn(ctx, tamperedIncomp, ReturnScope{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}}, allowSettings); ev.Allowed || !ev.Scrubbed || ev.Reason != "return-origin-unavailable" {
		t.Fatalf("P1-3: tampered StateContextIncompatible object route must fail closed, got %#v", ev)
	}
	// Legitimate StateContextIncompatible with tenant-level /settings/tenants collection route succeeds when authorized.
	validIncomp := Result{
		State: StateContextIncompatible, TenantRef: "tenant-a", EnvironmentRef: "",
		ReturnOrigin: "/settings/tenants", ProtectedRefsVisible: true,
	}
	if ev := EvaluateReturn(ctx, validIncomp, ReturnScope{TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}}, allowSettings); !ev.Allowed || ev.Scrubbed || ev.ReturnOrigin != "/settings/tenants" {
		t.Fatalf("P1-3: valid StateContextIncompatible /settings/tenants should evaluate cleanly, got %#v", ev)
	}
}
