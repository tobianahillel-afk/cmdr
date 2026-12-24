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
	for _, p := range []string{"/settings", "/settings/general", "/settings/context", "/settings/tenants", "/settings/environments", "/settings/secrets", "/settings/dependencies"} {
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
		okRes.ReturnSurfaceKind != contextenvelope.SurfaceDomainContract || okRes.ReturnOrigin != "/settings/secrets" ||
		okRes.IssuedAt == nil || okRes.ExpiresAt == nil {
		t.Fatalf("CTX-01/02: expected valid server-authorized settings context, got %+v", okRes)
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
