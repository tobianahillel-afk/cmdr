package platformsettings

import (
	"context"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestLot7CTX01Through02SettingsServerComputedDestinationAuthAndRouteRegistry(t *testing.T) {
	ctx := context.Background()
	reg := SettingsRouteRegistry()
	for _, p := range []string{"/settings/context", "/settings/secrets", "/settings/dependencies"} {
		entry, _, ok := reg.Lookup(p)
		if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !reg.IsMountedHTTP(p) {
			t.Fatalf("CTX-02: expected %s as SurfaceMountedHTTP, got %+v ok=%v", p, entry, ok)
		}
	}
	for _, p := range []string{"/settings", "/settings/general", "/settings/tenants", "/settings/environments"} {
		entry, _, ok := reg.Lookup(p)
		if !ok || entry.SurfaceKind != contextenvelope.SurfaceDomainContract || reg.IsMountedHTTP(p) {
			t.Fatalf("CTX-02: expected %s as SurfaceDomainContract (not mounted-http), got %+v ok=%v", p, entry, ok)
		}
	}
	if _, _, ok := reg.Lookup("/settings/nonexistent"); ok {
		t.Fatal("CTX-02: unregistered settings route must fail lookup")
	}

	svc := NewContextPreservationService(nil, nil)

	// CTX-01: Zero-perm caller with EMPTY ReturnOrigin and forged AuthorizationAllow MUST fail closed!
	zeroCaller := AuthContext{
		PrincipalID: "zero-set", TenantID: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentID: "prod", AuthorizedEnvironments: []string{"prod"},
	}
	if res := svc.ProjectCrossProductContext(ctx, zeroCaller, contextenvelope.Input{
		SourceProduct: "Platform Settings", DestinationProduct: "Platform Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil); res.State != contextenvelope.StatePermissionDenied || res.ServerAuthorized {
		t.Fatalf("CTX-01: zero-perm settings caller must fail closed on empty ReturnOrigin, got %+v", res)
	}

	// Authorized Settings caller succeeds server-side even when client flags claim Deny/stale!
	adminCaller := AuthContext{
		PrincipalID: "admin-1", TenantID: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentID: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: map[string]bool{
			PermPlatformSettingsTenantRead:    true,
			PermPlatformSettingsSecretRefRead: true,
		},
	}
	okRes := svc.ProjectCrossProductContext(ctx, adminCaller, contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Platform Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/settings/secrets",
	}, nil)
	if okRes.State != contextenvelope.StateContextValid || !okRes.ServerAuthorized ||
		okRes.ReturnSurfaceKind != contextenvelope.SurfaceMountedHTTP || okRes.ReturnOrigin != "/settings/secrets" ||
		okRes.IssuedAt == nil || okRes.ExpiresAt == nil {
		t.Fatalf("CTX-01/02: expected valid server-authorized settings context, got %+v", okRes)
	}

	// P1-1 Regression: Settings-only principal MUST NOT self-authorize foreign DestinationProduct
	// transitions (Studio, Command, Investigate, Govern) when authorizer is nil or lacks DestinationContextAuthorizer!
	for _, foreign := range []string{"Studio", "Command", "Investigate", "Govern"} {
		deniedForeign := svc.ProjectCrossProductContext(ctx, adminCaller, contextenvelope.Input{
			SourceProduct: "Settings", DestinationProduct: foreign,
			SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
			EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
			DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
			DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
			ReturnOrigin: "/settings/secrets",
		}, nil)
		if deniedForeign.State != contextenvelope.StatePermissionDenied || deniedForeign.ServerAuthorized || deniedForeign.ProtectedRefsVisible {
			t.Fatalf("P1-1: Settings must not self-authorize foreign destination %q, got %+v", foreign, deniedForeign)
		}
	}
	// Passing a return-only authorizer (without DestinationContextAuthorizer) for a foreign product MUST fail closed!
	retOnly := stubSettingsReturnOnly{}
	if deniedRetOnly := svc.ProjectCrossProductContext(ctx, adminCaller, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/settings/secrets",
	}, retOnly); deniedRetOnly.State != contextenvelope.StatePermissionDenied || deniedRetOnly.ServerAuthorized {
		t.Fatalf("P1-1: return-only authorizer for foreign product must fail closed, got %+v", deniedRetOnly)
	}
	// Explicit destination-owned DestinationContextAuthorizer via ProjectCrossProductContextWithDestination succeeds!
	crossOK := svc.ProjectCrossProductContextWithDestination(ctx, adminCaller, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/settings/secrets",
	}, stubSettingsForeignDest{allow: true}, nil)
	if crossOK.State != contextenvelope.StateContextValid || !crossOK.ServerAuthorized || crossOK.ReturnOrigin != "/settings/secrets" {
		t.Fatalf("P1-1: ProjectCrossProductContextWithDestination with destination authorizer should succeed, got %+v", crossOK)
	}
	if (*ContextPreservationService)(nil).ProjectCrossProductContextWithDestination(ctx, adminCaller, contextenvelope.Input{}, stubSettingsForeignDest{allow: true}, nil).State != contextenvelope.StatePermissionDenied {
		t.Fatal("nil service ProjectCrossProductContextWithDestination must fail closed")
	}

	// Expired Settings envelope MUST scrub with context-expired!
	authz := NewSettingsReturnRouteAuthorizer(adminCaller, nil, nil)
	if len(authz.RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("expected SettingsReturnRouteAuthorizer to expose SettingsRouteRegistry")
	}
	expEval := contextenvelope.EvaluateReturnAt(ctx, okRes.ExpiresAt.Add(time.Minute), okRes, contextenvelope.ReturnScope{
		TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
	}, authz)
	if expEval.Allowed || !expEval.Scrubbed || expEval.Reason != "context-expired" {
		t.Fatalf("CTX-01: expired settings envelope must fail closed with context-expired, got %+v", expEval)
	}
}

type stubSettingsReturnOnly struct{}

func (stubSettingsReturnOnly) AuthorizeReturnRoute(context.Context, contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
}

type stubSettingsForeignDest struct{ allow bool }

func (s stubSettingsForeignDest) AuthorizeDestinationContext(_ context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        s.allow,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: req.EnvironmentRef != "",
		EnvironmentCompatible:          true,
	}, nil
}
