package studiocatalog

import (
	"context"
	"testing"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestLot7CTX01Through04StudioContextServerAuthRouteRegistryAndExplicitEmptyEnvs(t *testing.T) {
	ctx := context.Background()

	// CTX-02: Studio routes are explicitly registered as SurfaceDomainContract (no unmounted HTTP claim)!
	reg := StudioRouteRegistry()
	for _, p := range []string{"/studio/tools", "/studio/library", "/studio/builder", "/studio/control-room"} {
		entry, _, ok := reg.Lookup(p)
		if !ok || entry.SurfaceKind != contextenvelope.SurfaceDomainContract || reg.IsMountedHTTP(p) {
			t.Fatalf("CTX-02: expected %s as SurfaceDomainContract (not mounted-http), got %+v ok=%v", p, entry, ok)
		}
	}
	if _, _, ok := reg.Lookup("/studio/nonexistent"); ok {
		t.Fatal("CTX-02: unregistered studio route must fail lookup")
	}

	// CTX-01: Zero-perm caller with EMPTY ReturnOrigin and forged AuthorizationAllow MUST fail closed!
	zeroCaller := AuthContext{
		PrincipalID: "zero-std", TenantID: "tenant-a", AuthorizedTenantSet: []string{"tenant-a"},
		EnvironmentID: "prod", AuthorizedEnvironments: []string{"prod"},
	}
	if res := ProjectStudioContext(ctx, zeroCaller, nil, nil, nil, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}); res.State != contextenvelope.StatePermissionDenied || res.ServerAuthorized {
		t.Fatalf("CTX-01: zero-perm studio caller must fail closed on empty ReturnOrigin, got %+v", res)
	}

	// Authorized Studio caller succeeds even when client flags claim AuthorizationDeny/ContextFresh=false!
	stdCaller := AuthContext{
		PrincipalID: "std-1", TenantID: "tenant-a", AuthorizedTenantSet: []string{"tenant-a"},
		EnvironmentID: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: map[string]bool{
			PermStudioLibraryRead:     true,
			PermStudioBuilderRead:     true,
			PermStudioControlRoomRead: true,
		},
	}
	okRes := ProjectStudioContext(ctx, stdCaller, nil, nil, nil, contextenvelope.Input{
		SourceProduct: "Command", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationAuthorization: contextenvelope.AuthorizationDeny, ContextFresh: false,
		ReturnOrigin: "/studio/library",
	})
	if okRes.State != contextenvelope.StateContextValid || !okRes.ServerAuthorized ||
		okRes.ReturnSurfaceKind != contextenvelope.SurfaceDomainContract || okRes.ReturnOrigin != "/studio/library" {
		t.Fatalf("CTX-01/02: expected valid server-authorized studio context, got %+v", okRes)
	}

	// RouteRegistry accessor check!
	if len(NewStudioReturnRouteAuthorizer(stdCaller, nil, nil, nil).RouteRegistry().Entries()) != len(reg.Entries()) {
		t.Fatal("expected StudioReturnRouteAuthorizer to expose StudioRouteRegistry")
	}

	// CTX-04 parity: Explicit empty authorizedEnvs ([]string{}) in toolMatchesCallerEnvironment MUST fail closed!
	tool := &ToolDefinition{ID: "tool-ctx04", TenantID: "tenant-a", EnvironmentID: "prod"}
	contract := &ToolInputContract{EnvironmentID: "prod"}
	if toolMatchesCallerEnvironment("prod", []string{}, tool, contract) {
		t.Fatal("CTX-04: explicit empty authorizedEnvs slice must fail closed in toolMatchesCallerEnvironment")
	}
	if !toolMatchesCallerEnvironment("prod", []string{"prod"}, tool, contract) {
		t.Fatal("CTX-04: matching authorizedEnvs slice must succeed in toolMatchesCallerEnvironment")
	}
}
