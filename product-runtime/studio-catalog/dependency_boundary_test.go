package studiocatalog

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

func newTestStudioSecretService(now func() time.Time) (*platformsettings.SecretReferenceService, *platformsettings.DefaultConsumerAccessPolicy) {
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	actions := []string{
		platformsettings.ActionSecretRegister,
		platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretStartRotation,
		platformsettings.ActionSecretCompleteRotation,
		platformsettings.ActionSecretRevoke,
		platformsettings.ActionSecretExpire,
		platformsettings.ActionSecretExternalRotate,
		platformsettings.ActionSecretExternalRevoke,
		platformsettings.ActionSecretRecordExternalOutcome,
	}
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		for _, env := range []string{"", "env-prod", "env-dev"} {
			for _, act := range actions {
				gate.AllowScope(tenant, env, act)
			}
		}
	}
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	svc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).
		WithClock(now).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	return svc, consumerPolicy
}

func TestCAP_SET_009_WiredIntoCAP_STD_004_ToolInputValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	// Real Platform Settings CAP-SET-009 service (zero mocks).
	secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-binding")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-set-1")
	setReviewer := platformsettings.NewAuthContext("set-reviewer", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-set-2")

	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-edr-live",
		Purpose: "EDR enrichment API key", SecretType: "api-token", OpaqueLocator: "opaque:edr-prod-01",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-pending",
		Purpose: "Pending key", SecretType: "api-token", OpaqueLocator: "opaque:edr-pend",
		AllowedConsumers: []string{"cmdr-studio"}, InitialState: platformsettings.SecretRefStatePending,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-wrong-consumer",
		Purpose: "Endpoint-only key", SecretType: "api-token", OpaqueLocator: "opaque:ept-only",
		AllowedConsumers: []string{"endpoint-agent"}, InitialState: platformsettings.SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}

	// Real Studio ToolStore + ToolInputService wired directly to PlatformSettingsSecretAuthorizer.
	toolStore := NewInMemoryToolStore()
	toolSvc := NewDefaultToolService(toolStore)
	studioAuth := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")

	created, err := toolSvc.CreateDraftTool(ctx, &studioAuth, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-edr-enrich",
		Name: "edr-enrich", Purpose: "Enrich host alerts via EDR",
		Owner: Owner{OwnerID: "team-secops", OwnerName: "SecOps"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup-host"}, ActionClass: ActionClass0Observation,
		RiskClassification: RiskClassificationLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	toolWithContract := created.Clone()
	toolWithContract.FunctionalState = ToolStateAvailableReference
	toolWithContract.InputContract = &ToolInputContract{
		ToolID: created.ID, ToolVersion: created.Version.SemVer,
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{
				Name: "api_cred", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
				SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "edr:read"},
			},
		},
	}
	if err := toolStore.Put(ctx, toolWithContract); err != nil {
		t.Fatal(err)
	}

	authorizer := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inputSvc := NewDefaultToolInputServiceWithAuthorizer(toolStore, authorizer)

	// 1. Valid active Settings Secret Reference succeeds with masked opaque ref only.
	okResp, err := inputSvc.ValidateInputBindings(ctx, &studioAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-edr-enrich", ToolVersion: created.Version.SemVer,
		Bindings: []InputBinding{{
			ParameterName: "api_cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
			SecretRef: &SecretReference{RefID: "sec-edr-live", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"},
		}},
	})
	if err != nil || !okResp.Valid || okResp.State != ValidationStateValid || !okResp.SecretAuthorityVerified || !okResp.InvocationReady {
		t.Fatalf("expected valid CAP-SET-009 -> CAP-STD-004 validation, got resp=%#v err=%v", okResp, err)
	}

	// 2. Pending or unauthorized-consumer Secret Reference fails closed with restricted-input.
	for _, refID := range []string{"sec-pending", "sec-wrong-consumer", "sec-does-not-exist"} {
		res, err := inputSvc.ValidateInputBindings(ctx, &studioAuth, &ValidateInputBindingsRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-edr-enrich", ToolVersion: created.Version.SemVer,
			Bindings: []InputBinding{{
				ParameterName: "api_cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
				SecretRef: &SecretReference{RefID: refID, Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"},
			}},
		})
		if err != nil || res.Valid || res.State != ValidationStateRestrictedInput || res.InvocationReady {
			t.Fatalf("ref %s must fail closed with restricted-input, got resp=%#v err=%v", refID, res, err)
		}
	}

	// 3. Revoking the Secret Reference in Platform Settings IMMEDIATELY blocks Studio CAP-STD-004 validation!
	if _, err := secretSvc.TransitionSecretReference(ctx, setReviewer, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-edr-live",
		ExpectedVersion: 1, TargetState: platformsettings.SecretRefStateRevoked, Reason: "compromised token",
	}); err != nil {
		t.Fatal(err)
	}
	revResp, err := inputSvc.ValidateInputBindings(ctx, &studioAuth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-edr-enrich", ToolVersion: created.Version.SemVer,
		Bindings: []InputBinding{{
			ParameterName: "api_cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
			SecretRef: &SecretReference{RefID: "sec-edr-live", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"},
		}},
	})
	if err != nil || revResp.Valid || revResp.State != ValidationStateRestrictedInput || revResp.InvocationReady {
		t.Fatalf("revoked Settings secret ref must immediately fail CAP-STD-004 validation, got %#v err=%v", revResp, err)
	}

	// 4. Nil authorizer / non-Settings owner fails closed.
	var nilAuth *PlatformSettingsSecretAuthorizer
	if r, err := nilAuth.VerifySecretReference(ctx, SecretReferenceCheckRequest{RefID: "sec-edr-live", Owner: "Settings"}); err != nil || r.Authorized {
		t.Fatalf("nil authorizer must fail closed: %#v err=%v", r, err)
	}
	if r, err := authorizer.VerifySecretReference(ctx, SecretReferenceCheckRequest{RefID: "sec-edr-live", Owner: "ExternalVault"}); err != nil || r.Authorized {
		t.Fatalf("non-Settings owner must fail closed: %#v err=%v", r, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if r, err := authorizer.VerifySecretReference(canceledCtx, SecretReferenceCheckRequest{RefID: "sec-edr-live", Owner: "Settings"}); err == nil || r.Authorized {
		t.Fatalf("canceled context must fail closed with error: %#v err=%v", r, err)
	}
}

func TestCAP_STD_015_RuntimeHealthAuthorityWiredIntoCAP_STD_003(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSandboxManage, platformsettings.PermPlatformSettingsModelProviderManage, platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod")

	if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-det-01",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "Deterministic Worker 01",
		HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now.Add(-15 * time.Second),
		ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings-runtime-monitor", EvidenceRef: "ev-health-101",
	}); err != nil {
		t.Fatal(err)
	}

	toolStore := NewInMemoryToolStore()
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, toolStore)
	toolSvc := NewDefaultToolService(toolStore).WithRuntimeHealthAuthority(healthAuthority)

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	healthReporter := NewAuthContext("health-svc", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	healthCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-svc", TenantID: "tenant-a", EnvironmentID: "env-prod",
	})

	// Create tool bound to rt-det-01 and an unbound tool.
	_, err := toolSvc.CreateDraftTool(ctx, &designer, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-bound",
		Name: "bound-tool", Purpose: "Query bound runtime", Owner: Owner{OwnerID: "team-a", OwnerName: "Team A"},
		ExecutionNature: ExecutionNatureDeterministic, SupportedOperations: []string{"query"},
		ProviderRefs: []ProviderReference{{ProviderID: "rt-det-01", ProviderType: "runtime-host"}},
		Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-det-01"}},
		ActionClass:  ActionClass0Observation, RiskClassification: RiskClassificationLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = toolSvc.CreateDraftTool(ctx, &designer, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-unbound",
		Name: "unbound-tool", Purpose: "Unbound runtime", Owner: Owner{OwnerID: "team-a", OwnerName: "Team A"},
		ExecutionNature: ExecutionNatureDeterministic, SupportedOperations: []string{"query"},
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Tool without bound Settings refs cannot be marked available.
	if err := toolSvc.SetRuntimeAvailability(healthCtx, &healthReporter, "tenant-a", "tool-unbound", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-health-101",
	}); err == nil {
		t.Fatal("unbound tool must fail SetRuntimeAvailability against real Settings authority")
	}

	// 2. Bound tool succeeds with matching fresh Settings evidence.
	if err := toolSvc.SetRuntimeAvailability(healthCtx, &healthReporter, "tenant-a", "tool-bound", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-health-101",
	}); err != nil {
		t.Fatalf("expected bound tool availability update to pass, got %v", err)
	}
	insp, err := toolSvc.InspectTool(ctx, &designer, "tenant-a", "tool-bound")
	if err != nil || !insp.RuntimeAvailability.IsAvailable || insp.IsExecutable || !strings.HasPrefix(insp.RuntimeAvailability.AuthoritativeSource, "platform-settings:") {
		t.Fatalf("unexpected inspected runtime availability: %#v err=%v", insp, err)
	}

	// 3. Degraded/revoked Settings projection blocks claiming "available" while allowing "degraded"/"unavailable" report.
	if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-det-01",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "Deterministic Worker 01",
		HealthState: platformsettings.DependencyStateDegraded, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings-runtime-monitor", EvidenceRef: "ev-health-102",
	}); err != nil {
		t.Fatal(err)
	}
	if err := toolSvc.SetRuntimeAvailability(healthCtx, &healthReporter, "tenant-a", "tool-bound", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(time.Second), EvidenceRef: "ev-health-102",
	}); err == nil {
		t.Fatal("claiming available when Settings projection is degraded must be rejected")
	}
	if err := toolSvc.SetRuntimeAvailability(healthCtx, &healthReporter, "tenant-a", "tool-bound", RuntimeAvailabilityStatus{
		IsAvailable: false, HealthStatus: "degraded", CheckedAt: now.Add(time.Second), EvidenceRef: "ev-health-102",
	}); err != nil {
		t.Fatalf("reporting degraded matching Settings projection must succeed, got %v", err)
	}

	// Direct adapter negative paths: nil adapter, missing tool, cross-env mismatch, state mapping, canceled ctx.
	var nilAuth *PlatformSettingsRuntimeHealthAuthority
	if r, _ := nilAuth.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{}); r.Authorized {
		t.Fatal("nil runtime health authority must fail closed")
	}
	if r, _ := healthAuthority.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{TenantID: "tenant-a", ToolID: "missing"}); r.Authorized {
		t.Fatal("missing tool must fail closed")
	}
	if r, _ := healthAuthority.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{TenantID: "tenant-a", EnvironmentID: "env-dev", ToolID: "tool-bound"}); r.Authorized {
		t.Fatal("mismatched tool environment must fail closed")
	}
	if st, ok := mapStudioHealthToSettingsState(RuntimeAvailabilityStatus{HealthStatus: "stale"}); !ok || st != platformsettings.DependencyStateStale {
		t.Fatal("mapStudioHealthToSettingsState stale mismatch")
	}
	if st, ok := mapStudioHealthToSettingsState(RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); !ok || st != platformsettings.DependencyStateUnavailable {
		t.Fatal("mapStudioHealthToSettingsState unavailable mismatch")
	}
	if st, ok := mapStudioHealthToSettingsState(RuntimeAvailabilityStatus{IsAvailable: true}); !ok || st != platformsettings.DependencyStateAvailable {
		t.Fatal("mapStudioHealthToSettingsState available mismatch")
	}
	if st, ok := mapStudioHealthToSettingsState(RuntimeAvailabilityStatus{}); !ok || st != platformsettings.DependencyStateUnavailable {
		t.Fatal("mapStudioHealthToSettingsState default mismatch")
	}
	if _, ok := mapStudioHealthToSettingsState(RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "degraded"}); ok {
		t.Fatal("P1-7: contradictory IsAvailable=true with HealthStatus=degraded must fail")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if r, err := healthAuthority.VerifyRuntimeHealthReport(canceledCtx, RuntimeHealthVerificationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-bound"}); err == nil || r.Authorized {
		t.Fatalf("canceled context must fail closed: %#v err=%v", r, err)
	}
}

func TestCAP_STD_015_DependencyBoundaryDiscoveryValidationBindingAndRefresh(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now })
	secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-dependency")
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "", "validate-dependency")
	toolStore := NewInMemoryToolStore()
	_ = toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-1", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "tool-1", Purpose: "p",
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference,
		CreatedAt: now, UpdatedAt: now,
	})
	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithAssetOwners(NewInMemoryStore(), toolStore).
		WithClock(func() time.Time { return now })

	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermPlatformSettingsSecretRefManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-dep-1")
	setReviewer := platformsettings.NewAuthContext("set-reviewer", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-dep-2")

	// Seed all 6 CAP-STD-015 scenarios in real Platform Settings.
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-ok", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Provider OK", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-1",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-degraded", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "Runtime Degraded", HealthState: platformsettings.DependencyStateDegraded,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-2",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-unauth", Kind: platformsettings.DependencyKindIntegration,
		DisplayName: "Restricted Integration", HealthState: platformsettings.DependencyStateAvailable,
		AllowedConsumers: []string{"govern"}, CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute),
		AuthoritativeSource: "settings", EvidenceRef: "ev-3",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-revoked", Kind: platformsettings.DependencyKindIntegration,
		DisplayName: "Revoked Integration", HealthState: platformsettings.DependencyStateAvailable, Revoked: true,
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute),
		AuthoritativeSource: "settings", EvidenceRef: "ev-4",
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", Purpose: "Studio connector key",
		SecretType: "api-token", OpaqueLocator: "opaque:studio-1", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"siem:read"}, InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(10 * time.Minute),
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-unauth", Purpose: "Govern-only key",
		SecretType: "api-token", OpaqueLocator: "opaque:gov-1", AllowedConsumers: []string{"govern"},
		InitialState: platformsettings.SecretRefStateActive,
	})

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	readerOnly := NewAuthContext("reader-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("none-1", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	msspAuth := NewAuthContext("mssp-1", "tenant-mssp", []string{"tenant-mssp", "tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")

	// 1. DiscoverDependencies returns Settings projections + masked Secret References (never raw secret values).
	discovered, errEnv := boundarySvc.DiscoverDependencies(ctx, designer, DiscoverDependenciesRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod"})
	if errEnv != nil || len(discovered) != 6 {
		t.Fatalf("expected 6 discovered dependencies, got %d err=%v", len(discovered), errEnv)
	}
	for _, d := range discovered {
		if d.SettingsOwner != platformsettings.CanonicalOwnerSettings || d.ValueExposed {
			t.Fatalf("ownership/secret-safe invariant violated: %#v", d)
		}
		if d.Kind == StudioDepKindSecretReference && d.MaskedValue != platformsettings.MaskedSecretMarker {
			t.Fatalf("secret reference must be masked: %#v", d)
		}
	}
	// MSSP read-only discovery returns provider/runtime/integration projections (4 items) while
	// excluding foreign-tenant Secret References (CAP-SET-009 §22 / P2-4); MSSP bind stays forbidden (ADR-0008).
	if msspList, errEnv := boundarySvc.DiscoverDependencies(ctx, msspAuth, DiscoverDependenciesRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod"}); errEnv != nil || len(msspList) != 4 {
		t.Fatalf("MSSP read-only discovery failed: len=%d err=%v", len(msspList), errEnv)
	}
	if msspSecVal, errEnv := boundarySvc.ValidateDependencyAvailability(ctx, msspAuth, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", Kind: StudioDepKindSecretReference,
	}); errEnv != nil || msspSecVal.State != StudioDepStateUnauthorized {
		t.Fatalf("P2-4: MSSP foreign-tenant secret ref validation must fail closed as unauthorized, got %#v err=%v", msspSecVal, errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, msspAuth, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-ok", Kind: StudioDepKindProvider, Purpose: "mssp write attempt",
	}); errEnv == nil || errEnv.Code != ErrorCodeCrossTenantMutationForbidden {
		t.Fatalf("MSSP cross-tenant bind must fail closed (ADR-0008), got %v", errEnv)
	}

	// 2. ValidateDependencyAvailability demonstrates all 6 canonical CAP-STD-015 states and availability != authorization.
	checkState := func(req ValidateDependencyRequest, want StudioDependencyState) {
		t.Helper()
		res, errEnv := boundarySvc.ValidateDependencyAvailability(ctx, readerOnly, req)
		if errEnv != nil {
			t.Fatalf("unexpected error for %s: %v", req.RefID, errEnv)
		}
		if res.State != want || res.GrantsPermission || res.GrantsExecutionAuthorization || res.GrantsEligibility || !res.SettingsOwnershipRetained || res.ValueExposed {
			t.Fatalf("ref %s: got state=%q grants=(%t,%t,%t) ownerRetained=%t, want %q",
				req.RefID, res.State, res.GrantsPermission, res.GrantsExecutionAuthorization, res.GrantsEligibility, res.SettingsOwnershipRetained, want)
		}
	}
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-ok", Kind: StudioDepKindProvider, TargetAssetKind: AssetKindTool}, StudioDepStateAvailable)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-degraded", Kind: StudioDepKindRuntime, TargetAssetKind: AssetKindTool}, StudioDepStateDegraded)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "int-revoked", Kind: StudioDepKindIntegration, TargetAssetKind: AssetKindTool}, StudioDepStateUnavailable)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "int-unauth", Kind: StudioDepKindIntegration, TargetAssetKind: AssetKindTool}, StudioDepStateUnauthorized)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-ok", Kind: StudioDepKindProvider, TargetAssetKind: AssetKindWorkflow}, StudioDepStateIncompatible)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-ok", Kind: StudioDepKindRuntime, TargetAssetKind: AssetKindTool}, StudioDepStateIncompatible)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", Kind: StudioDepKindSecretReference, ExpectedSecretType: "api-token", RequiredScope: "siem:read"}, StudioDepStateAvailable)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", Kind: StudioDepKindSecretReference, ExpectedSecretType: "ssh-key", RequiredScope: "siem:read"}, StudioDepStateIncompatible)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", Kind: StudioDepKindSecretReference, ExpectedSecretType: "api-token"}, StudioDepStateUnauthorized)
	checkState(ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-unauth", Kind: StudioDepKindSecretReference}, StudioDepStateUnauthorized)

	// 3. Bind authorized provider & opaque Secret Reference; reject unauthorized, incompatible, unavailable, reader-only, and raw secrets.
	provBind, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-ok", Kind: StudioDepKindProvider, Purpose: "model inference provider",
	})
	if errEnv != nil || provBind.HealthState != StudioDepStateAvailable || provBind.GrantsExecutionAuthorization {
		t.Fatalf("provider bind failed: %#v err=%v", provBind, errEnv)
	}
	secBind, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "sec-ok", Kind: StudioDepKindSecretReference, Purpose: "SIEM API token reference",
		ExpectedSecretType: "api-token", RequiredScope: "siem:read",
	})
	if errEnv != nil || secBind.MaskedDisplay != platformsettings.MaskedSecretMarker || !strings.Contains(secBind.String(), `masked="***"`) {
		t.Fatalf("secret ref bind failed: %#v err=%v", secBind, errEnv)
	}

	// Negative binding checks.
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, readerOnly, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "prov-ok", Kind: StudioDepKindProvider, Purpose: "p"}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("reader must not bind dependency, got %v", errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "int-unauth", Kind: StudioDepKindIntegration, Purpose: "p"}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("unauthorized dependency bind must fail 403, got %v", errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "prov-ok", Kind: StudioDepKindRuntime, Purpose: "p"}); errEnv == nil || errEnv.Code != ErrorCodeIncompatibleDependency {
		t.Fatalf("incompatible dependency bind must fail, got %v", errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "int-revoked", Kind: StudioDepKindIntegration, Purpose: "p"}); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime {
		t.Fatalf("revoked dependency bind must fail, got %v", errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "prov-ok", Kind: StudioDepKindProvider, Purpose: "Bearer " + "syntheticRawSecret123"}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("raw secret in binding purpose must fail, got %v", errEnv)
	}

	// 4. Advance clock past expiry -> RefreshDependencyHealth updates snapshot to STALE without rebinding!
	now = now.Add(15 * time.Minute)
	refreshedProv, errEnv := boundarySvc.RefreshDependencyHealth(ctx, readerOnly, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: provBind.BindingID,
	})
	if errEnv != nil || refreshedProv.HealthState != StudioDepStateStale || refreshedProv.BindingID != provBind.BindingID || !refreshedProv.BoundAt.Equal(provBind.BoundAt) {
		t.Fatalf("expected stale health refresh without rebinding, got %#v err=%v", refreshedProv, errEnv)
	}
	refreshedSec, errEnv := boundarySvc.RefreshDependencyHealth(ctx, readerOnly, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: secBind.BindingID,
	})
	if errEnv != nil || refreshedSec.HealthState != StudioDepStateStale {
		t.Fatalf("expected expired secret ref to refresh to stale, got %#v err=%v", refreshedSec, errEnv)
	}

	// 5. Revoke secret ref in Settings (with fresh step-up after clock advance) -> refresh reflects unavailable without mutating Settings.
	setReviewerFresh := setReviewer.WithStepUp(now.Add(-time.Minute), "su-dep-2-fresh")
	if _, err := secretSvc.TransitionSecretReference(ctx, setReviewerFresh, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok", ExpectedVersion: 1, TargetState: platformsettings.SecretRefStateRevoked, Reason: "revoke",
	}); err != nil {
		t.Fatal(err)
	}
	refreshedRev, errEnv := boundarySvc.RefreshDependencyHealth(ctx, readerOnly, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: secBind.BindingID,
	})
	if errEnv != nil || refreshedRev.HealthState != StudioDepStateUnavailable {
		t.Fatalf("expected revoked secret ref to refresh to unavailable, got %#v err=%v", refreshedRev, errEnv)
	}

	// 6. ListBindings, ListBindingAudit, environment isolation, and 5 blocked REQ-PROD-006 execution verbs.
	bindings, errEnv := boundarySvc.ListBindings(ctx, readerOnly, "tenant-a", "tool-1")
	if errEnv != nil || len(bindings) != 2 {
		t.Fatalf("expected 2 bindings, got %d err=%v", len(bindings), errEnv)
	}
	devReader := NewAuthContext("dev-r", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-dev", "env-dev")
	devBindings, errEnv := boundarySvc.ListBindings(ctx, devReader, "tenant-a", "tool-1")
	if errEnv != nil || len(devBindings) != 0 {
		t.Fatalf("cross-env bindings must be hidden, got %d err=%v", len(devBindings), errEnv)
	}
	if _, errEnv := boundarySvc.RefreshDependencyHealth(ctx, devReader, RefreshDependencyHealthRequest{TenantRef: "tenant-a", BindingID: provBind.BindingID}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env refresh must return uniform 404, got %v", errEnv)
	}
	audits, errEnv := boundarySvc.ListBindingAudit(ctx, readerOnly, "tenant-a", "tool-1")
	if errEnv != nil || len(audits) < 5 {
		t.Fatalf("expected immutable CAP-STD-015 audit provenance, got %d err=%v", len(audits), errEnv)
	}
	for _, fn := range []func(context.Context, AuthContext, any) error{
		boundarySvc.Invoke, boundarySvc.Execute, boundarySvc.Run, boundarySvc.Call, boundarySvc.Trigger,
	} {
		if err := fn(ctx, designer, nil); err == nil || !strings.Contains(err.Error(), string(ErrorCodeExecutionBlocked)) {
			t.Fatalf("REQ-PROD-006 execution verb must fail with 400 execution-blocked, got %v", err)
		}
	}

	// Additional negative/edge-case coverage for >90% changed security-critical coverage.
	if StudioDependencyKind("bad").IsValid() || StudioDependencyState("bad").IsValid() || (*StudioDependencyBinding)(nil).Clone() != nil {
		t.Fatal("enum/nil clone checks failed")
	}
	if _, errEnv := boundarySvc.DiscoverDependencies(ctx, noPerm, DiscoverDependenciesRequest{TenantRef: "tenant-a"}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm discover must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.DiscoverDependencies(ctx, readerOnly, DiscoverDependenciesRequest{TenantRef: "tenant-a", Kind: "bad"}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("bad kind discover must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.DiscoverDependencies(ctx, readerOnly, DiscoverDependenciesRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev"}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("cross-env discover must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.ValidateDependencyAvailability(ctx, noPerm, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "prov-ok", Kind: StudioDepKindProvider}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm validate must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.ValidateDependencyAvailability(ctx, readerOnly, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "bad/id", Kind: StudioDepKindProvider}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("bad ref_id validate must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.ValidateDependencyAvailability(ctx, readerOnly, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "prov-ok", Kind: "bad"}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("bad kind validate must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.ListBindings(ctx, noPerm, "tenant-a", ""); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm list bindings must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.ListBindingAudit(ctx, noPerm, "tenant-a", ""); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm list audit must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.RefreshDependencyHealth(ctx, noPerm, RefreshDependencyHealthRequest{TenantRef: "tenant-a", BindingID: provBind.BindingID}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm refresh must fail: %v", errEnv)
	}
	if _, errEnv := boundarySvc.RefreshDependencyHealth(ctx, readerOnly, RefreshDependencyHealthRequest{TenantRef: "tenant-a", BindingID: "missing"}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("missing binding refresh must fail: %v", errEnv)
	}
	studioAllowed := []string{studioConsumerProduct}
	if mapSettingsDepState("unknown") != StudioDepStateUnavailable ||
		mapSecretEffectiveStateToStudio(platformsettings.SecretRefStateActive, nil) != StudioDepStateUnauthorized ||
		mapSecretEffectiveStateToStudio(platformsettings.SecretRefStateRotating, studioAllowed) != StudioDepStateDegraded ||
		mapSecretEffectiveStateToStudio(platformsettings.SecretRefStateExpired, studioAllowed) != StudioDepStateStale ||
		mapSecretEffectiveStateToStudio(platformsettings.SecretRefStatePending, studioAllowed) != StudioDepStateUnavailable ||
		mapSecretEffectiveStateToStudio("unknown", studioAllowed) != StudioDepStateUnavailable {
		t.Fatal("state mapping edge checks failed")
	}

	// Concurrent discovery and refresh under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = boundarySvc.DiscoverDependencies(ctx, readerOnly, DiscoverDependenciesRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod"})
			_, _ = boundarySvc.RefreshDependencyHealth(ctx, readerOnly, RefreshDependencyHealthRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: provBind.BindingID})
			_, _ = boundarySvc.ListBindings(ctx, readerOnly, "tenant-a", "tool-1")
		}()
	}
	wg.Wait()
}

func TestCAP_STD_015_EdgeCasesAndNilGuards(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")

	// Nil backing Platform Settings services fail closed cleanly without panicking.
	nilSvc := NewDependencyBoundaryService(NewDependencyBindingStore(), nil, nil).WithClock(func() time.Time { return now })
	if res, errEnv := nilSvc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-1", Kind: StudioDepKindSecretReference,
	}); errEnv != nil || res.State != StudioDepStateUnavailable {
		t.Fatalf("nil secret service must return unavailable: %#v err=%v", res, errEnv)
	}
	if res, errEnv := nilSvc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", Kind: StudioDepKindProvider,
	}); errEnv != nil || res.State != StudioDepStateUnavailable {
		t.Fatalf("nil dep service must return unavailable: %#v err=%v", res, errEnv)
	}
	if !StudioDepStateAvailable.IsValid() || mapSettingsDepState(platformsettings.DependencyStateIncompatible) != StudioDepStateIncompatible {
		t.Fatal("enum mapping failed")
	}

	// Secret ref pending/rotating/missing + Discover filtering + Bind validation edge cases.
	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "", "validate-dependency")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage, platformsettings.PermPlatformSettingsModelProviderManage).
		WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-edge-1")
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-pend", Purpose: "pend", SecretType: "api-token",
		OpaqueLocator: "opaque:pend", AllowedConsumers: []string{"cmdr-studio"}, InitialState: platformsettings.SecretRefStatePending,
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-rot", Purpose: "rot", SecretType: "api-token",
		OpaqueLocator: "opaque:rot", AllowedConsumers: []string{"cmdr-studio"}, InitialState: platformsettings.SecretRefStateActive,
	})
	_, _ = secretSvc.TransitionSecretReference(ctx, setAdmin, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-rot", ExpectedVersion: 1, TargetState: platformsettings.SecretRefStateRotating, Reason: "rotate",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "p-only", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "P", HealthState: platformsettings.DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "s", EvidenceRef: "e",
	})

	edgeToolStore := NewInMemoryToolStore()
	_ = edgeToolStore.Put(ctx, &ToolDefinition{
		ID: "t1", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t1", Purpose: "p",
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference,
		CreatedAt: now, UpdatedAt: now,
	})
	svc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithAssetOwners(NewInMemoryStore(), edgeToolStore).
		WithClock(func() time.Time { return now })
	if r, _ := svc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "sec-missing", Kind: StudioDepKindSecretReference}); r.State != StudioDepStateUnauthorized {
		t.Fatalf("missing secret ref must return uniform unauthorized anti-oracle (SET-07): %#v", r)
	}
	if r, _ := svc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "sec-pend", Kind: StudioDepKindSecretReference}); r.State != StudioDepStateUnavailable {
		t.Fatalf("pending secret ref must be unavailable: %#v", r)
	}
	if r, _ := svc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "sec-rot", Kind: StudioDepKindSecretReference}); r.State != StudioDepStateDegraded {
		t.Fatalf("rotating secret ref must be degraded: %#v", r)
	}
	if r, _ := svc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{TenantRef: "tenant-a", RefID: "dep-missing", Kind: StudioDepKindProvider}); r.State != StudioDepStateUnavailable {
		t.Fatalf("missing dep ref must be unavailable: %#v", r)
	}
	if _, errEnv := svc.ValidateDependencyAvailability(ctx, designer, ValidateDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", RefID: "p-only", Kind: StudioDepKindProvider}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("cross-env validate must fail 403, got %v", errEnv)
	}
	if listSec, errEnv := svc.DiscoverDependencies(ctx, designer, DiscoverDependenciesRequest{TenantRef: "tenant-a", Kind: StudioDepKindSecretReference}); errEnv != nil || len(listSec) != 2 {
		t.Fatalf("secret-only discovery mismatch: len=%d err=%v", len(listSec), errEnv)
	}
	if listProv, errEnv := svc.DiscoverDependencies(ctx, designer, DiscoverDependenciesRequest{TenantRef: "tenant-a", Kind: StudioDepKindProvider}); errEnv != nil || len(listProv) != 1 {
		t.Fatalf("provider-only discovery mismatch: len=%d err=%v", len(listProv), errEnv)
	}
	for _, badBind := range []BindDependencyRequest{
		{TenantRef: "tenant-a", AssetID: "", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "p-only", Kind: StudioDepKindProvider, Purpose: "p"},
		{TenantRef: "tenant-a", AssetID: "t1", AssetKind: AssetKindTool, AssetVersion: "", RefID: "p-only", Kind: StudioDepKindProvider, Purpose: "p"},
		{TenantRef: "tenant-a", AssetID: "t1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "", Kind: StudioDepKindProvider, Purpose: "p"},
		{TenantRef: "tenant-a", AssetID: "t1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "p-only", Kind: StudioDepKindProvider, Purpose: ""},
		{TenantRef: "tenant-a", EnvironmentID: "env-dev", AssetID: "t1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "p-only", Kind: StudioDepKindProvider, Purpose: "p"},
	} {
		if _, errEnv := svc.BindDependencyReference(ctx, designer, badBind); errEnv == nil {
			t.Fatalf("expected invalid bind request %#v to fail", badBind)
		}
	}
	// List all bindings/audit across assets (empty assetID filter) & different tenant isolation.
	_, _ = svc.BindDependencyReference(ctx, designer, BindDependencyRequest{TenantRef: "tenant-a", AssetID: "t1", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "p-only", Kind: StudioDepKindProvider, Purpose: "ok"})
	if b, errEnv := svc.ListBindings(ctx, designer, "tenant-a", ""); errEnv != nil || len(b) != 1 {
		t.Fatalf("expected 1 binding across all assets, got %d err=%v", len(b), errEnv)
	}
	if a, errEnv := svc.ListBindingAudit(ctx, designer, "tenant-a", ""); errEnv != nil || len(a) != 1 {
		t.Fatalf("expected 1 audit record across all assets, got %d err=%v", len(a), errEnv)
	}
}

func TestL2Round1StudioBoundarySecurityRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "", "validate-dependency")
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "", "validate-binding")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage, platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-l2-1")
	setReviewer := platformsettings.NewAuthContext("set-reviewer", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-l2-2")

	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-prod", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Prod Provider", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-prod",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-wf", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Workflow Only", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"workflow"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-wf",
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod", Purpose: "Prod Secret",
		SecretType: "api-token", OpaqueLocator: "opaque:prod", AllowedConsumers: []string{"cmdr-studio"},
		InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-gov-revoked", Purpose: "Sensitive Govern Secret",
		SecretType: "ssh-key", OpaqueLocator: "opaque:gov", AllowedConsumers: []string{"govern"},
		InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	})
	_, _ = secretSvc.TransitionSecretReference(ctx, setReviewer, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-gov-revoked", ExpectedVersion: 1,
		TargetState: platformsettings.SecretRefStateRevoked, Reason: "revoked",
	})

	l2ToolStore := NewInMemoryToolStore()
	for _, id := range []string{"tool-1", "tool-prod"} {
		_ = l2ToolStore.Put(ctx, &ToolDefinition{
			ID: id, TenantID: "tenant-a", EnvironmentID: "env-prod", Name: id, Purpose: "p",
			Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference,
			CreatedAt: now, UpdatedAt: now,
		})
	}
	svc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithAssetOwners(NewInMemoryStore(), l2ToolStore).
		WithClock(func() time.Time { return now })
	designerProd := NewAuthContext("designer-prod", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	designerMulti := NewAuthContext("designer-multi", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("", "env-prod", "env-dev")
	devReader := NewAuthContext("dev-reader", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-dev", "env-dev")
	msspAuth := NewAuthContext("mssp-1", "tenant-mssp", []string{"tenant-mssp", "tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")

	// P0-1: Single-line PEM in Purpose, raw token in CorrelationID, ExpectedSecretType, RequiredScope are all rejected!
	rawPEM := "-----BEGIN " + "PRIVATE KEY----- MIIB"
	rawTok := "gh" + "p_syntheticStudioTok123456"
	if _, errEnv := svc.BindDependencyReference(ctx, designerProd, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-prod", Kind: StudioDepKindProvider, Purpose: rawPEM,
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("P0-1: single-line PEM in Purpose must be rejected, got %v", errEnv)
	}
	if _, errEnv := svc.BindDependencyReference(ctx, designerProd, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-prod", Kind: StudioDepKindProvider, Purpose: "ok", CorrelationID: rawTok,
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("P0-1: raw token in CorrelationID must be rejected, got %v", errEnv)
	}
	if _, errEnv := svc.BindDependencyReference(ctx, designerProd, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-prod", Kind: StudioDepKindProvider, Purpose: "ok", ExpectedSecretType: rawTok,
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("P0-1: raw token in ExpectedSecretType must be rejected, got %v", errEnv)
	}
	if _, errEnv := svc.BindDependencyReference(ctx, designerProd, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-1", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-prod", Kind: StudioDepKindProvider, Purpose: "ok", RequiredScope: rawTok,
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("P0-1: raw token in RequiredScope must be rejected, got %v", errEnv)
	}

	// P1-6: Multi-env caller binding an env-prod dependency WITHOUT req.EnvironmentID adopts env-prod (no scope stripping)!
	bound, errEnv := svc.BindDependencyReference(ctx, designerMulti, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "", AssetID: "tool-prod", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-prod", Kind: StudioDepKindProvider, Purpose: "prod inference",
	})
	if errEnv != nil || bound.EnvironmentID != "env-prod" {
		t.Fatalf("P1-6: binding must adopt target env-prod scope, got %#v err=%v", bound, errEnv)
	}

	// P1-2: env-dev caller MUST NOT see env-prod audit records in ListBindingAudit!
	devAudits, errEnv := svc.ListBindingAudit(ctx, devReader, "tenant-a", "tool-prod")
	if errEnv != nil || len(devAudits) != 0 {
		t.Fatalf("P1-2: env-dev caller leaked env-prod binding audits: %#v err=%v", devAudits, errEnv)
	}

	// P1-5: MSSP caller MUST NOT mutate/corrupt tenant-a binding via RefreshDependencyHealth (ADR-0008),
	// and explicit mismatched/wildcard req.EnvironmentID must fail closed!
	if _, errEnv := svc.RefreshDependencyHealth(ctx, msspAuth, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: bound.BindingID,
	}); errEnv == nil || errEnv.Code != ErrorCodeCrossTenantMutationForbidden {
		t.Fatalf("P1-5: MSSP cross-tenant RefreshDependencyHealth must be forbidden, got %v", errEnv)
	}
	if _, errEnv := svc.RefreshDependencyHealth(ctx, designerMulti, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-dev", BindingID: bound.BindingID,
	}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("P1-5: mismatched req.EnvironmentID on RefreshDependencyHealth must fail closed, got %v", errEnv)
	}
	if _, errEnv := svc.RefreshDependencyHealth(ctx, designerProd, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "*", BindingID: bound.BindingID,
	}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("P1-5: wildcard req.EnvironmentID on RefreshDependencyHealth must fail closed, got %v", errEnv)
	}

	// P2-2: Unauthorized revoked secret ref shows unauthorized (NOT unavailable) AND redacts DisplayName/SecretType/ExpiresAt in Discover!
	unauthVal, errEnv := svc.ValidateDependencyAvailability(ctx, designerProd, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-gov-revoked", Kind: StudioDepKindSecretReference,
	})
	if errEnv != nil || unauthVal.State != StudioDepStateUnauthorized {
		t.Fatalf("P2-2: unauthorized revoked secret ref must report unauthorized without lifecycle leak, got %#v err=%v", unauthVal, errEnv)
	}
	discovered, errEnv := svc.DiscoverDependencies(ctx, designerProd, DiscoverDependenciesRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", Kind: StudioDepKindSecretReference,
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	for _, d := range discovered {
		if d.RefID == "sec-gov-revoked" {
			if d.State != StudioDepStateUnauthorized || d.DisplayName != "[RESTRICTED]" || d.SecretType != "" || !d.ExpiresAt.IsZero() {
				t.Fatalf("P2-2: unauthorized discovered secret ref leaked protected metadata: %#v", d)
			}
		}
	}

	// P1-3: Unscoped PlatformSettingsSecretAuthorizer call cannot bypass env-prod isolation!
	secAuth := NewPlatformSettingsSecretAuthorizer(secretSvc)
	unscopedRes, err := secAuth.VerifySecretReference(ctx, SecretReferenceCheckRequest{
		RefID: "sec-prod", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "", CallerAuthorizedEnvironments: nil,
	})
	if err != nil || unscopedRes.Authorized {
		t.Fatalf("P1-3: unscoped VerifySecretReference must fail closed for env-prod ref, got %#v err=%v", unscopedRes, err)
	}

	// P1-7: PlatformSettingsRuntimeHealthAuthority enforces strict env equality, contradictory flags, and workflow-only incompatibility!
	toolStore := NewInMemoryToolStore()
	toolSvc := NewDefaultToolService(toolStore)
	_, err = toolSvc.CreateDraftTool(ctx, &designerProd, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-wf-incompat", Name: "wf-incompat",
		Purpose: "test", Owner: Owner{OwnerID: "t", OwnerName: "T"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"op"}, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Dependencies: []Dependency{{Kind: "provider", RefID: "prov-wf"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	healthAuth := NewPlatformSettingsRuntimeHealthAuthority(depSvc, toolStore)
	// Direct call omitting req.EnvironmentID against env-prod tool must fail closed!
	if r, _ := healthAuth.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "", ToolID: "tool-wf-incompat",
		Status: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", EvidenceRef: "ev-wf"},
	}); r.Authorized {
		t.Fatalf("P1-7: omitted req.EnvironmentID on env-prod tool must fail closed: %#v", r)
	}
	// Workflow-only provider bound to tool must NOT authorize marking tool available!
	if r, _ := healthAuth.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-wf-incompat",
		Status: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", EvidenceRef: "ev-wf"},
	}); r.Authorized {
		t.Fatalf("P1-7: workflow-only provider must not authorize tool runtime health: %#v", r)
	}
	// Contradictory IsAvailable=true with HealthStatus=degraded must fail closed!
	if r, _ := healthAuth.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-wf-incompat",
		Status: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "degraded", EvidenceRef: "ev-wf"},
	}); r.Authorized {
		t.Fatalf("P1-7: contradictory runtime availability flags must fail closed: %#v", r)
	}
}
