package studiocatalog

import (
	"context"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestLot2_CTX04_StudioEmptyAuthorizedScopesAndLastRevocationFailClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)

	catStore := NewInMemoryStore()
	toolStore := NewInMemoryToolStore()
	callStore := NewInMemoryToolCallStore()

	_, _ = catStore.Create(ctx, &Asset{
		ID: "skl-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod", Type: AssetKindSkill,
		Name: "skill-prod", DisplayName: "Prod Skill", LifecycleState: LifecycleStatePublished,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner:   Owner{OwnerID: "team-a", OwnerName: "Team A"}, CreatedAt: now, UpdatedAt: now,
	})

	baseAuth := NewAuthContext("u-ctx04", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioControlRoomRead,
	).WithEnvironment("env-prod", "env-prod")

	// 1. Explicitly empty ATS ([]string{}) MUST fail closed in ValidateTenantScope even for own active TenantID!
	emptyATS := NewAuthContext("u-ctx04", "tenant-a", []string{}, PermStudioLibraryRead, PermStudioSkillRead)
	if errEnv := ValidateTenantScope(emptyATS, "tenant-a", "corr-ctx04-1"); errEnv == nil || errEnv.Code != ErrorCodeUnauthorizedTenantInSet {
		t.Fatalf("CTX-04: explicitly empty ATS must fail closed for own tenant, got %v", errEnv)
	}
	emptyATS2 := NewAuthContext("u-ctx04", "tenant-a", nil, PermStudioLibraryRead).WithAuthorizedTenants()
	if errEnv := ValidateTenantScope(emptyATS2, "tenant-a", "corr-ctx04-2"); errEnv == nil || errEnv.Code != ErrorCodeUnauthorizedTenantInSet {
		t.Fatalf("CTX-04: WithAuthorizedTenants() empty must fail closed, got %v", errEnv)
	}

	// 2. Revoking the last tenant via RevokeTenant MUST fail closed (never fall back to TenantID).
	revTenant := baseAuth.RevokeTenant("tenant-a")
	if !revTenant.ExplicitAuthorizedTenants || len(revTenant.AuthorizedTenantSet) != 0 {
		t.Fatalf("CTX-04: RevokeTenant on last tenant must preserve explicit empty set, got %#v", revTenant)
	}
	if errEnv := ValidateTenantScope(revTenant, "tenant-a", "corr-ctx04-3"); errEnv == nil || errEnv.Code != ErrorCodeUnauthorizedTenantInSet {
		t.Fatalf("CTX-04: revoked last tenant must fail closed, got %v", errEnv)
	}

	// 3. Revoking the last environment via RevokeEnvironment / empty WithAuthorizedEnvironments() MUST fail closed!
	revEnv := baseAuth.RevokeEnvironment("env-prod")
	if !revEnv.ExplicitAuthorizedEnvironments || len(revEnv.AuthorizedEnvironments) != 0 {
		t.Fatalf("CTX-04: RevokeEnvironment on last env must preserve explicit empty set, got %#v", revEnv)
	}
	if errEnv := ValidateEnvironmentContext(revEnv, "corr-ctx04-4"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("CTX-04: revoked last environment must fail ValidateEnvironmentContext, got %v", errEnv)
	}
	if EnvironmentVisibleToCaller(revEnv, "env-prod") {
		t.Fatal("CTX-04: revoked last environment must fail EnvironmentVisibleToCaller")
	}
	emptyEnvs := NewAuthContext("u-ctx04", "tenant-a", nil, PermStudioLibraryRead).WithEnvironment("env-prod").WithAuthorizedEnvironments()
	if errEnv := ValidateEnvironmentContext(emptyEnvs, "corr-ctx04-5"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("CTX-04: empty WithAuthorizedEnvironments must fail closed, got %v", errEnv)
	}
	if EnvironmentVisibleToCaller(emptyEnvs, "env-prod") {
		t.Fatal("CTX-04: empty WithAuthorizedEnvironments must hide env-scoped objects")
	}

	// 4. EvaluateStudioReturn MUST scrub when the last tenant or last environment is revoked (never resurrect auth.TenantID!).
	proj := ProjectStudioContext(ctx, baseAuth, catStore, toolStore, callStore, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/studio/library/skl-prod-1",
	})
	if proj.State != contextenvelope.StateContextValid || proj.ReturnOrigin != "/studio/library/skl-prod-1" {
		t.Fatalf("expected valid studio projection, got %+v", proj)
	}
	retRevTenant := EvaluateStudioReturn(ctx, revTenant, catStore, toolStore, callStore, proj)
	if retRevTenant.Allowed || !retRevTenant.Scrubbed || retRevTenant.ReturnOrigin != "" {
		t.Fatalf("CTX-04: EvaluateStudioReturn must scrub after last-tenant revocation, got %+v", retRevTenant)
	}
	retRevEnv := EvaluateStudioReturn(ctx, revEnv, catStore, toolStore, callStore, proj)
	if retRevEnv.Allowed || !retRevEnv.Scrubbed || retRevEnv.ReturnOrigin != "" {
		t.Fatalf("CTX-04: EvaluateStudioReturn must scrub after last-environment revocation, got %+v", retRevEnv)
	}

	// 5. Partial revocation preserves remaining authorized tenant/environment cleanly.
	partial := NewAuthContext("u", "tenant-a", []string{"tenant-a", "tenant-b"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod", "env-dev").
		RevokeTenant("tenant-b").
		RevokeEnvironment("env-dev")
	if ValidateTenantScope(partial, "tenant-a", "c") != nil || ValidateTenantScope(partial, "tenant-b", "c") == nil {
		t.Fatal("partial tenant revocation mismatch")
	}
	if !EnvironmentVisibleToCaller(partial, "env-prod") || EnvironmentVisibleToCaller(partial, "env-dev") {
		t.Fatal("partial environment revocation mismatch")
	}
}

func TestLot2_NEW01_StudioServiceIdentityGuardsForHealthAndReconcile(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Nil context helper guards.
	if _, ok := RuntimeHealthReporterFromContext(nil); ok {
		t.Fatal("nil ctx must not have runtime health reporter")
	}
	if _, ok := RuntimeReconcilerFromContext(nil); ok {
		t.Fatal("nil ctx must not have runtime reconciler")
	}
	_ = WithAuthenticatedRuntimeHealthReporter(nil, AuthenticatedRuntimeHealthReporter{ReporterID: "r", TenantID: "t"})
	_ = WithAuthenticatedRuntimeReconciler(nil, AuthenticatedRuntimeReconciler{ReconcilerID: "r", TenantID: "t", RuntimeSource: "rt"})

	ts := NewInMemoryToolStore()
	toolSvc := NewDefaultToolService(ts).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
		authorized: true, source: "probe-owner", evidence: "ev-1", ttl: 5 * time.Minute,
	})
	author := NewAuthContext("author", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage, PermStudioDeploymentManage).
		WithEnvironment("env-prod", "env-prod")
	if _, err := toolSvc.CreateDraftTool(ctx, &author, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "t-svc-id", Name: "svc-id", Purpose: "test",
		SupportedOperations: []string{"op"},
	}); err != nil {
		t.Fatal(err)
	}

	// Negative AuthenticatedRuntimeHealthReporter guards: missing, wildcard, cross-tenant, wrong env, mismatched authoritative source!
	for _, tc := range []struct {
		name string
		rctx context.Context
		st   RuntimeAvailabilityStatus
	}{
		{"missing_reporter", ctx, RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}},
		{"wildcard_reporter", WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{ReporterID: "*", TenantID: "tenant-a", EnvironmentID: "env-prod"}), RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}},
		{"cross_tenant_reporter", WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{ReporterID: "hp-1", TenantID: "tenant-b", EnvironmentID: "env-prod"}), RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}},
		{"invalid_env_reporter", WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{ReporterID: "hp-1", TenantID: "tenant-a", EnvironmentID: "*"}), RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}},
		{"wrong_env_reporter", WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{ReporterID: "hp-1", TenantID: "tenant-a", EnvironmentID: "env-dev"}), RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}},
		{"mismatched_source", WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{ReporterID: "hp-1", TenantID: "tenant-a", EnvironmentID: "env-prod", AuthoritativeSource: "probe-a"}), RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, AuthoritativeSource: "probe-b"}},
	} {
		t.Run("health_"+tc.name, func(t *testing.T) {
			if err := toolSvc.SetRuntimeAvailability(tc.rctx, &author, "tenant-a", "t-svc-id", tc.st); err == nil {
				t.Fatalf("expected SetRuntimeAvailability to reject %s", tc.name)
			}
		})
	}

	// Negative AuthenticatedRuntimeReconciler guards: missing, wildcard, cross-tenant, invalid env, mismatched env, mismatched runtime source!
	callStore := NewInMemoryToolCallStore()
	_ = callStore.Create(ctx, &ToolCallRecord{
		CallID: "c-rec-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "t-svc-id", ToolVersion: "1.0.0", RuntimeSource: "rt-prod",
		ReturnOrigin: "/investigate/cases/c1", State: CallStateQueued, Version: 1, CreatedAt: now,
	})
	callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), NewEligibilityService(ts, nil)).WithClock(func() time.Time { return now })
	for _, tc := range []struct {
		name string
		rctx context.Context
	}{
		{"missing_reconciler", ctx},
		{"wildcard_reconciler", WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "*", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-prod"})},
		{"cross_tenant_reconciler", WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "rc-1", TenantID: "tenant-b", EnvironmentID: "env-prod", RuntimeSource: "rt-prod"})},
		{"invalid_env_reconciler", WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "rc-1", TenantID: "tenant-a", EnvironmentID: "*", RuntimeSource: "rt-prod"})},
		{"wrong_env_reconciler", WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "rc-1", TenantID: "tenant-a", EnvironmentID: "env-dev", RuntimeSource: "rt-prod"})},
		{"wrong_runtime_source", WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "rc-1", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-other"})},
	} {
		t.Run("reconcile_"+tc.name, func(t *testing.T) {
			if _, errEnv := callSvc.ReconcileRuntimeStatus(tc.rctx, author, ReconcileRuntimeStatusRequest{
				TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: "c-rec-1",
				EventID: "ev-1", RuntimeSource: "rt-prod", TargetState: CallStateAccepted, EventTime: now,
			}); errEnv == nil {
				t.Fatalf("expected ReconcileRuntimeStatus to reject %s", tc.name)
			}
		})
	}
}
