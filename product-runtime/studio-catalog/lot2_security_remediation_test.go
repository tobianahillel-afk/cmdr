package studiocatalog

import (
	"context"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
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

func TestLot2_L2Round1_SecretBridgeFailClosedSoDAndCanonicalPerms(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)

	// P1-1: PlatformSettingsSecretAuthorizer.VerifySecretReference MUST fail closed when ctx lacks
	// server-attested AuthenticatedConsumerContext — never promoting untrusted req.Caller* fields!
	secretStore := platformsettings.NewInMemorySecretReferenceStore()
	cPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	cPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "edr:read", "validate-binding")
	govGate := platformsettings.NewDefaultClass2GovernanceGate()
	govGate.AllowScope("tenant-a", "env-prod", platformsettings.ActionSecretRegister)
	secretSvc := platformsettings.NewSecretReferenceService(secretStore).
		WithClock(func() time.Time { return now }).
		WithClass2GovernanceGate(govGate).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithConsumerAccessPolicy(cPolicy)
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-1")
	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		RefID: "sec-edr-p1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Purpose: "EDR key", SecretType: "api-token", OpaqueLocator: "vault://tenant-a/edr",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed secret: %v", err)
	}
	bridge := NewPlatformSettingsSecretAuthorizer(secretSvc)
	forgedReq := SecretReferenceCheckRequest{
		RefID: "sec-edr-p1", Owner: "Settings", SecretType: "api-token", RequiredScope: "edr:read",
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "forged-caller", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		CallerAuthorizedTenants: []string{"tenant-a"}, CallerAuthorizedEnvironments: []string{"env-prod"},
	}
	if res, err := bridge.VerifySecretReference(context.Background(), forgedReq); err != nil || res.Exists || res.Authorized {
		t.Fatalf("P1-1: VerifySecretReference without server-attested AuthenticatedConsumerContext must fail closed, got %#v err=%v", res, err)
	}
	if res, err := bridge.VerifySecretReference(nil, forgedReq); err != nil || res.Exists || res.Authorized {
		t.Fatalf("P1-1: VerifySecretReference with nil ctx must fail closed, got %#v err=%v", res, err)
	}
	// Mismatched forged CallerPrincipalID against server-attested AuthContext ("op-1") MUST fail closed!
	validAuth := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	attestedCtx := attachVerifiedStudioConsumerContext(ctx, validAuth, "env-prod")
	if res, err := bridge.VerifySecretReference(attestedCtx, forgedReq); err != nil || res.Exists || res.Authorized {
		t.Fatalf("P1-1: mismatched CallerPrincipalID vs attested ctx must fail closed, got %#v err=%v", res, err)
	}
	// Positive path with matching server-attested context derived from validated AuthContext succeeds.
	matchingReq := forgedReq
	matchingReq.CallerPrincipalID = "op-1"
	if res, err := bridge.VerifySecretReference(attestedCtx, matchingReq); err != nil || !res.Exists || !res.Authorized {
		t.Fatalf("P1-1: attested VerifySecretReference expected authorized, got %#v err=%v", res, err)
	}

	// P1-4: Sensitive invocation enforces SoD (Assurance Approvers DENIED; nil policy fails closed)
	// and RequestCancel denies Human Gate authors without Control Room + Deployment authority!
	ts := NewInMemoryToolStore()
	_ = ts.Put(ctx, &ToolDefinition{
		ID: "tool-sens", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "tool-sens", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass1Assessment, RiskClassification: RiskClassificationHigh,
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		Dependencies:        []Dependency{{RefID: "rt-1", Kind: "runtime"}},
	})
	sensPolicy := NewDefaultSensitiveInvocationPolicy()
	sensPolicy.AllowOperator("*", "bad")      // ignored wildcard
	sensPolicy.AllowOperator("tenant-a", "*") // ignored wildcard
	sensPolicy.AllowOperator("tenant-a", "approver-1")
	sensPolicy.AllowOperator("tenant-a", "op-clean")

	depSvcP14 := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	setAdminP14 := platformsettings.NewAuthContext("set-adm-p14", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).
		WithEnvironment("env-prod", "env-prod")
	_, _ = depSvcP14.UpsertProjection(ctx, setAdminP14, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-1", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT1", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-p14",
	})
	boundP14 := NewDependencyBoundaryService(nil, depSvcP14, secretSvc).WithClock(func() time.Time { return now })

	// Nil sensitivePolicy fails closed!
	eligNilPolicy := NewEligibilityService(ts, boundP14).WithClock(func() time.Time { return now }).
		WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-1", ExpiresAt: now.Add(time.Hour)}})
	cleanOp := NewAuthContext("op-clean", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
	if r, _ := eligNilPolicy.EvaluateEligibility(ctx, cleanOp, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-sens", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-1",
	}); r.Eligible || r.State != EligibilityStatePermissionBlocked {
		t.Fatalf("P1-4: nil sensitive policy must fail closed, got %#v", r)
	}

	eligWithPolicy := NewEligibilityService(ts, boundP14).WithClock(func() time.Time { return now }).
		WithSensitiveInvocationPolicy(sensPolicy).
		WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-1", ExpiresAt: now.Add(time.Hour)}})
	// Assurance Approver holding PermStudioAssuranceApprove MUST be rejected by SoD even if AllowOperator was called!
	approverAuth := NewAuthContext("approver-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioAssuranceApprove).WithEnvironment("env-prod", "env-prod")
	if r, _ := eligWithPolicy.EvaluateEligibility(ctx, approverAuth, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-sens", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-1",
	}); r.Eligible || r.State != EligibilityStatePermissionBlocked {
		t.Fatalf("P1-4 SoD: PermStudioAssuranceApprove holder must NEVER invoke sensitive tool, got %#v", r)
	}
	// Clean authorized operator passes; after RevokeOperator, fails closed!
	if r, _ := eligWithPolicy.EvaluateEligibility(ctx, cleanOp, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-sens", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-1",
	}); !r.Eligible {
		t.Fatalf("P1-4: authorized non-approver operator expected eligible, got %#v", r)
	}
	sensPolicy.RevokeOperator("tenant-a", "op-clean")
	if r, _ := eligWithPolicy.EvaluateEligibility(ctx, cleanOp, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-sens", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-1",
	}); r.Eligible || r.State != EligibilityStatePermissionBlocked {
		t.Fatalf("P1-4: revoked operator must fail closed, got %#v", r)
	}
	sensPolicy.AllowOperator("tenant-a", "op-clean")

	// RequestCancel: Human Gate author (PermCmdrStudioHumanGateManage only) and Deployment-only / ControlRoom-only callers MUST be denied!
	callStore := NewInMemoryToolCallStore()
	_ = callStore.Create(ctx, &ToolCallRecord{
		CallID: "c-cancel-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "tool-sens", ToolVersion: "1.0.0", RuntimeSource: "rt-1",
		ReturnOrigin: "/investigate/cases/c1", State: CallStateReady, Version: 1, CreatedAt: now,
		RequiresSensitiveInvoke: true, GovernAuthorityRef: "dec-1",
		FreshnessExpiresAt: now.Add(5 * time.Minute),
	})
	callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), eligWithPolicy).WithClock(func() time.Time { return now })
	// MarkCallSubmitted rejects Assurance Approver by SoD!
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, approverAuth, "tenant-a", "env-prod", "c-cancel-1", ""); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("P1-4 SoD: MarkCallSubmitted must reject Assurance Approver, got %v", errEnv)
	}
	humanGateOnly := NewAuthContext("hg-author", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermCmdrStudioHumanGateManage).WithEnvironment("env-prod", "env-prod")
	controlRoomOnly := NewAuthContext("cr-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
	deployOnly := NewAuthContext("dep-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")
	for _, tc := range []struct {
		name string
		auth AuthContext
	}{
		{"human_gate_author", humanGateOnly},
		{"control_room_only", controlRoomOnly},
		{"deploy_only", deployOnly},
	} {
		if _, errEnv := callSvc.RequestCancel(ctx, tc.auth, CancelToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: "c-cancel-1", Reason: "unauthorized cancel",
		}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P1-4: %s must NOT cancel Tool Call, got %v", tc.name, errEnv)
		}
	}
	if canceled, errEnv := callSvc.RequestCancel(ctx, cleanOp, CancelToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: "c-cancel-1", Reason: "authorized cancel",
	}); errEnv != nil || canceled.State != CallStateCancelled {
		t.Fatalf("P1-4: operator with ControlRoomRead+DeploymentManage expected cancel success, got %#v err=%v", canceled, errEnv)
	}

	// P2-2: DiscoverDependencies clears AuthoritativeSource & CheckedAt on unauthorized [RESTRICTED] deps.
	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now })
	depAdmin := platformsettings.NewAuthContext("da", "tenant-a", platformsettings.PermPlatformSettingsIntegrationManage).WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, depAdmin, platformsettings.UpsertDependencyProjectionRequest{
		RefID: "int-restricted", Kind: platformsettings.DependencyKindIntegration, TenantID: "tenant-a", EnvironmentID: "env-prod",
		DisplayName: "Secret SIEM", HealthState: platformsettings.DependencyStateAvailable,
		AllowedConsumers: []string{"other-product"}, CompatibleAssetKinds: []string{"tool"},
		AuthoritativeSource: "private-probe", EvidenceRef: "ev-priv", CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})
	bndSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	disc, errEnv := bndSvc.DiscoverDependencies(ctx, cleanOp, DiscoverDependenciesRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", Kind: StudioDepKindIntegration})
	if errEnv != nil || len(disc) != 1 || disc[0].State != StudioDepStateUnauthorized ||
		disc[0].AuthoritativeSource != "" || !disc[0].CheckedAt.IsZero() || !disc[0].ExpiresAt.IsZero() || disc[0].EvidenceRef != "" {
		t.Fatalf("P2-2: DiscoverDependencies leaked metadata on unauthorized ref: %#v err=%v", disc, errEnv)
	}

	// P2-4: canonicalAssetReadPermission returns strictly canonical catalog IDs (never perm.studio.tool.read).
	for kind, want := range map[AssetKind]string{
		AssetKindSkill:           PermStudioSkillRead,
		AssetKindWorkflow:        PermStudioWorkflowRead,
		AssetKindAutomationAgent: PermStudioAutomationAgentRead,
		AssetKindAgentTeam:       PermStudioAgentTeamRead,
		AssetKindTool:            PermStudioLibraryRead,
	} {
		if got := canonicalAssetReadPermission(kind); got != want {
			t.Fatalf("P2-4: canonicalAssetReadPermission(%q) = %q, want %q", kind, got, want)
		}
	}
}
