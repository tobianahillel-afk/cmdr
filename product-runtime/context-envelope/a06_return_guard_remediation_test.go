package contextenvelope

import (
	"context"
	"testing"
	"time"
)

type nilRegistryReturnAuthorizer struct {
	fn func(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error)
}

func (n *nilRegistryReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
	return n.fn(ctx, req)
}

func (n *nilRegistryReturnAuthorizer) RouteRegistry() *RouteRegistry {
	return nil
}

func TestA06_EvaluateReturnAtRequiresNonNilRouteRegistry(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	exp := now.Add(15 * time.Minute)
	env := Result{
		State:                StateContextValid,
		TenantRef:            "tenant-a",
		EnvironmentRef:       "prod",
		ReturnOrigin:         "/investigate/cases/case-99",
		ProtectedRefsVisible: true,
		ServerAuthorized:     true,
		IssuedAt:             &now,
		ExpiresAt:            &exp,
	}
	scope := ReturnScope{
		TenantRef:              "tenant-a",
		EnvironmentRef:         "prod",
		AuthorizedTenants:      []string{"tenant-a"},
		AuthorizedEnvironments: []string{"prod"},
	}

	// 1. Authorizer that does NOT implement RouteRegistryProvider MUST fail closed with route-registry-required!
	legacy := &legacyReturnOnlyAuthorizer{
		fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
	}
	evLegacy := EvaluateReturnAt(ctx, now.Add(time.Minute), env, scope, legacy)
	if evLegacy.Allowed || !evLegacy.Scrubbed || evLegacy.Reason != "route-registry-required" || evLegacy.ReturnOrigin != "" || evLegacy.ProtectedRefsVisible {
		t.Fatalf("A06: EvaluateReturnAt without RouteRegistryProvider MUST fail closed (route-registry-required), got %+v", evLegacy)
	}

	// 2. Authorizer implementing RouteRegistryProvider returning nil MUST ALSO fail closed!
	nilReg := &nilRegistryReturnAuthorizer{
		fn: func(context.Context, ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error) {
			return ReturnRouteAuthDecision{Allowed: true}, nil
		},
	}
	evNilReg := EvaluateReturnAt(ctx, now.Add(time.Minute), env, scope, nilReg)
	if evNilReg.Allowed || !evNilReg.Scrubbed || evNilReg.Reason != "route-registry-required" || evNilReg.ReturnOrigin != "" || evNilReg.ProtectedRefsVisible {
		t.Fatalf("A06: EvaluateReturnAt with nil RouteRegistry MUST fail closed (route-registry-required), got %+v", evNilReg)
	}
}
