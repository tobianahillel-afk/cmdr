package contextenvelope

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubServerAuthorizer struct {
	destFn func(ctx context.Context, req DestinationContextAuthRequest) (DestinationContextAuthDecision, error)
	retFn  func(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error)
	reg    *RouteRegistry
}

func (s *stubServerAuthorizer) AuthorizeDestinationContext(ctx context.Context, req DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
	return s.destFn(ctx, req)
}

func (s *stubServerAuthorizer) AuthorizeReturnRoute(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
	return s.retFn(ctx, req)
}

func (s *stubServerAuthorizer) RouteRegistry() *RouteRegistry {
	return s.reg
}

func TestLot7_CTX01_CTX02_ServerAuthAndRouteRegistry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	exp := now.Add(15 * time.Minute)

	// 1. RouteRegistry validation & mounted HTTP vs domain surface contract distinction (CTX-02 / R-15).
	if _, err := NewRouteRegistry(); err == nil {
		t.Fatal("empty RouteRegistry must fail")
	}
	badEntries := []RouteEntry{
		{Path: "", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}},
		{Path: "/unknown-root/x", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}},
		{Path: "/command/work-queue", OwnerModule: "", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}},
		{Path: "/command/work-queue", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP},
		{Path: "/command/work-queue", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"TRACE"}},
		{Path: "/settings/tenants", OwnerModule: "m", Product: "settings", SurfaceKind: SurfaceDomainContract, Methods: []string{"GET"}},
		{Path: "/settings/tenants", OwnerModule: "m", Product: "settings", SurfaceKind: RouteSurfaceKind("bogus")},
		{Path: "/settings/secrets", OwnerModule: "m", Product: "settings", SurfaceKind: SurfaceDomainContract, AllowObjectSuffix: true, MaxObjectSegments: 0},
		{Path: "/settings/secrets", OwnerModule: "m", Product: "settings", SurfaceKind: SurfaceDomainContract, AllowObjectSuffix: false, MaxObjectSegments: 1},
	}
	for i, bad := range badEntries {
		if _, err := NewRouteRegistry(bad); err == nil {
			t.Fatalf("bad RouteEntry[%d] must fail validation: %+v", i, bad)
		}
	}
	if _, err := NewRouteRegistry(
		RouteEntry{Path: "/command/work-queue", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}},
		RouteEntry{Path: "/command/work-queue", OwnerModule: "m", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}},
	); err == nil {
		t.Fatal("duplicate RouteEntry must fail")
	}

	regCmd, err := NewRouteRegistry(
		RouteEntry{Path: "/command/work-queue", OwnerModule: "command-investigate-host", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"view", "selected"}, RequiredPermissions: []string{"perm.command.read"}},
		RouteEntry{Path: "/command/incident-detail", OwnerModule: "command-investigate-host", Product: "command", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"incident"}, RequiredPermissions: []string{"perm.command.incident.read"}},
		RouteEntry{Path: "/case-timeline", OwnerModule: "command-investigate-host", Product: "investigate", SurfaceKind: SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"case_id"}, RequiredPermissions: []string{"perm.investigate.case.read"}},
	)
	if err != nil {
		t.Fatalf("NewRouteRegistry cmd: %v", err)
	}
	regSettings, err := NewRouteRegistry(
		RouteEntry{Path: "/settings/tenants", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: SurfaceDomainContract, RequiredPermissions: []string{"perm.platform-settings.tenant.read"}},
		RouteEntry{Path: "/settings/secrets", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: SurfaceDomainContract, AllowObjectSuffix: true, MaxObjectSegments: 1, RequiredPermissions: []string{"perm.platform-settings.secret-reference.read"}},
	)
	if err != nil {
		t.Fatalf("NewRouteRegistry settings: %v", err)
	}
	merged, err := MergeRouteRegistries(nil, regCmd, regSettings)
	if err != nil || len(merged.Entries()) != 5 {
		t.Fatalf("MergeRouteRegistries failed: len=%d err=%v", len(merged.Entries()), err)
	}
	if !merged.IsMountedHTTP("/command/work-queue") || !merged.IsMountedHTTP("/case-timeline") {
		t.Fatal("mounted HTTP routes must report IsMountedHTTP=true")
	}
	if merged.IsMountedHTTP("/settings/tenants") || merged.IsMountedHTTP("/command/incidents/inc-1") || merged.IsMountedHTTP("/govern/decisions") {
		t.Fatal("domain-surface contracts and unmounted routes must NEVER report IsMountedHTTP=true")
	}
	if e, suf, ok := merged.Lookup("/settings/secrets/sec-1"); !ok || e.SurfaceKind != SurfaceDomainContract || len(suf) != 1 || suf[0] != "sec-1" {
		t.Fatalf("suffix Lookup failed: entry=%+v suf=%v ok=%v", e, suf, ok)
	}
	if _, _, ok := merged.Lookup("/settings/secrets/sec-1/extra"); ok {
		t.Fatal("exceeding MaxObjectSegments must fail Lookup")
	}
	if _, _, ok := merged.Lookup("/command/incident-detail/inc-1"); ok {
		t.Fatal("mounted route with AllowObjectSuffix=false must reject path suffix")
	}
	if validReturnOrigin("/case-timeline/case-1") {
		t.Fatal("/case-timeline must reject path suffixes (uses query ?case_id=...)")
	}
	if !validReturnOrigin("/case-timeline") {
		t.Fatal("/case-timeline must be accepted as a valid canonical return origin")
	}
	var nilReg *RouteRegistry
	if nilReg.Entries() != nil || nilReg.IsMountedHTTP("/command/work-queue") {
		t.Fatal("nil RouteRegistry must fail closed")
	}

	// 2. CTX-01: Empty ReturnOrigin MUST STILL execute server-side DestinationContextAuthorizer
	// and NEVER trust client-supplied Allow / ContextFresh / EnvironmentCompatible flags!
	denyDestAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{Allowed: false, ContextFresh: true, EnvironmentCompatible: true}, nil
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	forgedClientInput := Input{
		SourceProduct:                  "settings",
		DestinationProduct:             "command",
		SourceTenantRef:                "tenant-a",
		DestinationTenantRef:           "tenant-a",
		EnvironmentRef:                 "prod",
		EnvironmentTenantRef:           "tenant-a",
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          true,
		DestinationAuthorization:       AuthorizationAllow,
		ContextFresh:                   true,
		ReturnOrigin:                   "", // Empty ReturnOrigin previously bypassed authorizer!
	}
	if res := ProjectAuthorized(ctx, forgedClientInput, denyDestAuth); res.State != StatePermissionDenied || res.ProtectedRefsVisible || res.ServerAuthorized {
		t.Fatalf("CTX-01: empty ReturnOrigin with forged client Allow MUST be denied by server DestinationContextAuthorizer, got %+v", res)
	}

	// Forged ContextFresh=true & EnvironmentCompatible=true overridden by server-computed stale / incompatible!
	staleServerAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{Allowed: true, ContextFresh: false, DestinationRequiresEnvironment: true, EnvironmentCompatible: true}, nil
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	if res := ProjectAuthorized(ctx, forgedClientInput, staleServerAuth); res.State != StateExpired || res.ProtectedRefsVisible {
		t.Fatalf("CTX-01: server ContextFresh=false must override client ContextFresh=true, got %+v", res)
	}
	incompServerAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{Allowed: true, ContextFresh: true, DestinationRequiresEnvironment: true, EnvironmentCompatible: false, IssuedAt: &now, ExpiresAt: &exp}, nil
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	if res := ProjectAuthorized(ctx, forgedClientInput, incompServerAuth); res.State != StateContextIncompatible || !res.Cleared || res.ClearedReason != "environment-incompatible" || !res.ServerAuthorized {
		t.Fatalf("CTX-01: server EnvironmentCompatible=false must override client true, got %+v", res)
	}
	// Invalid IssuedAt/ExpiresAt (ExpiresAt <= IssuedAt) fails closed as expired!
	badWindow := now
	badWinAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{Allowed: true, ContextFresh: true, IssuedAt: &now, ExpiresAt: &badWindow}, nil
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	if res := ProjectAuthorized(ctx, forgedClientInput, badWinAuth); res.State != StateExpired {
		t.Fatalf("ExpiresAt <= IssuedAt must fail closed as expired, got %+v", res)
	}
	// DestinationContextAuthorizer error fails closed!
	errDestAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{}, errors.New("pdp unavailable")
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	if res := ProjectServerAuthorized(ctx, forgedClientInput, errDestAuth, errDestAuth, merged); res.State != StatePermissionDenied {
		t.Fatalf("DestinationContextAuthorizer error must fail closed, got %+v", res)
	}
	// ProjectServerAuthorized rejects nil destAuth / nil returnAuth / bad inputs!
	if res := ProjectServerAuthorized(ctx, forgedClientInput, nil, errDestAuth, merged); res.State != StatePermissionDenied {
		t.Fatalf("nil destAuth must fail closed, got %+v", res)
	}
	badOriginIn := forgedClientInput
	badOriginIn.ReturnOrigin = "/bad/origin"
	if res := ProjectServerAuthorized(ctx, badOriginIn, errDestAuth, errDestAuth, merged); res.Error != ErrorUnsafeReturnOrigin {
		t.Fatalf("bad origin must return ErrorUnsafeReturnOrigin, got %+v", res)
	}
	missingSrcIn := forgedClientInput
	missingSrcIn.SourceTenantRef = ""
	if res := ProjectServerAuthorized(ctx, missingSrcIn, errDestAuth, errDestAuth, merged); res.State != StateSourceMissing {
		t.Fatalf("missing source tenant must return StateSourceMissing, got %+v", res)
	}
	badTenantIn := forgedClientInput
	badTenantIn.DestinationTenantRef = "*"
	if res := ProjectServerAuthorized(ctx, badTenantIn, errDestAuth, errDestAuth, merged); res.Error != ErrorInvalidTenantRef {
		t.Fatalf("wildcard tenant must return ErrorInvalidTenantRef, got %+v", res)
	}

	// 3. CTX-02 + Expiry: Unregistered ReturnOrigin & unregistered SafeFallbackRoute are scrubbed;
	// valid mounted /command/work-queue succeeds and expires cleanly past ExpiresAt!
	allowAuth := &stubServerAuthorizer{
		destFn: func(context.Context, DestinationContextAuthRequest) (DestinationContextAuthDecision, error) {
			return DestinationContextAuthDecision{Allowed: true, ContextFresh: true, DestinationRequiresEnvironment: true, EnvironmentCompatible: true, IssuedAt: &now, ExpiresAt: &exp}, nil
		},
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
		reg: merged,
	}
	unregIn := forgedClientInput
	unregIn.ReturnOrigin = "/command/incidents/inc-99" // NOT registered in merged!
	if res := ProjectAuthorized(ctx, unregIn, allowAuth); res.State != StateContextValid || res.ReturnOrigin != "" {
		t.Fatalf("CTX-02: unregistered ReturnOrigin must be scrubbed to empty, got %+v", res)
	}
	validIn := forgedClientInput
	validIn.ReturnOrigin = "/command/work-queue"
	proj := ProjectAuthorized(ctx, validIn, allowAuth)
	if proj.State != StateContextValid || !proj.ServerAuthorized || proj.ReturnOrigin != "/command/work-queue" || proj.ReturnSurfaceKind != SurfaceMountedHTTP || proj.ExpiresAt == nil {
		t.Fatalf("valid server-authorized projection failed: %+v", proj)
	}
	scope := ReturnScope{TenantRef: "tenant-a", EnvironmentRef: "prod", AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"}}
	if ev := EvaluateReturnAt(ctx, now.Add(5*time.Minute), proj, scope, allowAuth); !ev.Allowed || ev.ReturnSurfaceKind != SurfaceMountedHTTP {
		t.Fatalf("valid EvaluateReturnAt before expiry failed: %+v", ev)
	}
	if ev := EvaluateReturnAt(ctx, exp, proj, scope, allowAuth); ev.Allowed || !ev.Scrubbed || ev.Reason != "context-expired" {
		t.Fatalf("EvaluateReturnAt at/after ExpiresAt must scrub context-expired: %+v", ev)
	}
	badEnv := proj
	badEnv.ExpiresAt = &now
	if ev := EvaluateReturnAt(ctx, now.Add(-time.Minute), badEnv, scope, allowAuth); ev.Allowed || ev.Reason != "context-expired" {
		t.Fatalf("envelope with ExpiresAt <= IssuedAt must scrub context-expired: %+v", ev)
	}
	// EvaluateReturn rejects unregistered route in a tampered envelope!
	tamperedRoute := proj
	tamperedRoute.ReturnOrigin = "/command/incidents"
	if ev := EvaluateReturnAt(ctx, now.Add(time.Minute), tamperedRoute, scope, allowAuth); ev.Allowed || ev.Reason != "route-unregistered" {
		t.Fatalf("CTX-02: EvaluateReturn must reject unregistered route, got %+v", ev)
	}
	// Unregistered SafeFallbackRoute is scrubbed to "" on denial; registered collection fallback is preserved!
	denyUnregFB := &stubServerAuthorizer{
		destFn: allowAuth.destFn,
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/command/incidents"}, nil
		},
		reg: merged,
	}
	if res := ProjectAuthorized(ctx, validIn, denyUnregFB); res.ReturnOrigin != "" {
		t.Fatalf("unregistered SafeFallbackRoute must be scrubbed on ProjectAuthorized, got %+v", res)
	}
	if ev := EvaluateReturnAt(ctx, now.Add(time.Minute), proj, scope, denyUnregFB); ev.Allowed || ev.ReturnOrigin != "" {
		t.Fatalf("unregistered SafeFallbackRoute must be scrubbed on EvaluateReturn, got %+v", ev)
	}
	denyRegFB := &stubServerAuthorizer{
		destFn: allowAuth.destFn,
		retFn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/command/work-queue"}, nil
		},
		reg: merged,
	}
	if ev := EvaluateReturnAt(ctx, now.Add(time.Minute), proj, scope, denyRegFB); ev.Allowed || ev.ReturnOrigin != "/command/work-queue" || ev.ReturnSurfaceKind != SurfaceMountedHTTP {
		t.Fatalf("registered SafeFallbackRoute should be preserved: %+v", ev)
	}
}
