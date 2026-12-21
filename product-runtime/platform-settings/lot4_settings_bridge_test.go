package platformsettings

import (
	"context"
	"testing"
	"time"
)

func TestLot4_SettingsBridge_AuthoritativeVersionExpiryAndRuntimeProofBounds(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

	gate := NewDefaultClass2GovernanceGate()
	for _, act := range []string{
		ActionSecretRegister, ActionSecretActivate,
		ActionSecretStartRotation, ActionSecretCompleteRotation,
		ActionSecretRevoke, ActionSecretExpire,
	} {
		gate.AllowScope("tenant-a", "env-prod", act)
	}
	consumerPolicy := NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "siem:read", "validate-binding")
	secretSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)

	admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-1")
	reviewer := NewAuthContext("reviewer-1", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-2")

	expAt := now.Add(30 * time.Minute)
	if _, err := secretSvc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		Purpose: "Studio SIEM token", SecretType: "api-token", OpaqueLocator: "opaque:siem-1",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"siem:read"},
		InitialState: SecretRefStateActive, ExpiresAt: expAt,
	}); err != nil {
		t.Fatalf("RegisterSecretReference failed: %v", err)
	}

	consumerCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		ConsumerProduct: "cmdr-studio", PrincipalID: "op-1",
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		ExplicitAuthorizedTenants: true, ExplicitAuthorizedEnvironments: true,
		Action: "validate-binding",
	})

	// Authorized check returns authoritative Version=1 and ExpiresAt=expAt (STD-06).
	res, err := secretSvc.ResolveSecretReferenceForConsumer(consumerCtx, ConsumerSecretCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token",
		RequiredScope: "siem:read", Action: "validate-binding",
		CallerPrincipalID: "op-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
	})
	if err != nil || !res.Exists || !res.Authorized || res.Version != 1 || !res.ExpiresAt.Equal(expAt) {
		t.Fatalf("expected authorized check with Version=1 and ExpiresAt=%v, got %#v err=%v", expAt, res, err)
	}

	// Unauthorized consumer MUST NOT receive Version or ExpiresAt metadata (anti-oracle).
	unauthCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		ConsumerProduct: "govern", PrincipalID: "op-1",
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		ExplicitAuthorizedTenants: true, ExplicitAuthorizedEnvironments: true,
		Action: "validate-binding",
	})
	unauthRes, err := secretSvc.ResolveSecretReferenceForConsumer(unauthCtx, ConsumerSecretCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ConsumerProduct: "govern", ExpectedSecretType: "api-token",
		RequiredScope: "siem:read", Action: "validate-binding",
		CallerPrincipalID: "op-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
	})
	if err != nil || unauthRes.Authorized || unauthRes.Version != 0 || !unauthRes.ExpiresAt.IsZero() {
		t.Fatalf("unauthorized consumer must not leak Version/ExpiresAt, got %#v err=%v", unauthRes, err)
	}

	// Rotate secret -> Version increments to 3 (so caller pinned to ExpectedVersion=1 detects drift).
	if _, err := secretSvc.TransitionSecretReference(ctx, reviewer, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "rotate",
	}); err != nil {
		t.Fatalf("start rotation failed: %v", err)
	}
	if _, err := secretSvc.TransitionSecretReference(ctx, reviewer, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ExpectedVersion: 2, TargetState: SecretRefStateActive, Reason: "complete rotation",
	}); err != nil {
		t.Fatalf("complete rotation failed: %v", err)
	}
	resAfterRot, err := secretSvc.ResolveSecretReferenceForConsumer(consumerCtx, ConsumerSecretCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token",
		RequiredScope: "siem:read", Action: "validate-binding",
		CallerPrincipalID: "op-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
	})
	if err != nil || !resAfterRot.Authorized || resAfterRot.Version != 3 {
		t.Fatalf("expected rotated Version=3, got %#v err=%v", resAfterRot, err)
	}
	resStalePin, err := secretSvc.ResolveSecretReferenceForConsumer(consumerCtx, ConsumerSecretCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-lot4-1",
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token",
		RequiredScope: "siem:read", Action: "validate-binding", ExpectedVersion: 1,
		CallerPrincipalID: "op-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
	})
	if err != nil || resStalePin.Authorized || resStalePin.Exists || resStalePin.Reason != "secret reference version mismatch" {
		t.Fatalf("expected fail-closed version mismatch for ExpectedVersion=1, got %#v err=%v", resStalePin, err)
	}

	// DependencyProjectionService.VerifyRuntimeHealthEvidence returns authoritative CheckedAt, ExpiresAt, ProofVersion (STD-09).
	depSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now })
	depAdmin := NewAuthContext("dep-admin", "tenant-a", PermPlatformSettingsSandboxManage).
		WithEnvironment("env-prod", "env-prod")
	checkedAt := now.Add(-15 * time.Second)
	depExp := now.Add(4 * time.Minute)
	if _, err := depSvc.UpsertProjection(ctx, depAdmin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-worker-1",
		Kind: DependencyKindRuntime, DisplayName: "RT Worker 1",
		HealthState: DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: checkedAt, ExpiresAt: depExp,
		AuthoritativeSource: "settings-ctrl", EvidenceRef: "ev-rt-1",
	}); err != nil {
		t.Fatalf("UpsertProjection failed: %v", err)
	}
	verRes, err := depSvc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		DependencyRefIDs:   []string{"rt-worker-1"},
		ExpectedKindsByRef: map[string]DependencyKind{"rt-worker-1": DependencyKindRuntime},
		TargetAssetKind:    "tool", ConsumerProduct: "cmdr-studio",
		RequestedState: DependencyStateAvailable, EvidenceRef: "ev-rt-1",
	})
	if err != nil || !verRes.Authorized || !verRes.CheckedAt.Equal(checkedAt) || !verRes.ExpiresAt.Equal(depExp) || verRes.ProofVersion != 1 {
		t.Fatalf("expected authoritative CheckedAt=%v ExpiresAt=%v ProofVersion=1, got %#v err=%v", checkedAt, depExp, verRes, err)
	}
	// Advance clock past ExpiresAt -> VerifyRuntimeHealthEvidence rejects stale projection!
	now = depExp.Add(time.Second)
	staleRes, err := depSvc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod",
		DependencyRefIDs:   []string{"rt-worker-1"},
		ExpectedKindsByRef: map[string]DependencyKind{"rt-worker-1": DependencyKindRuntime},
		TargetAssetKind:    "tool", ConsumerProduct: "cmdr-studio",
		RequestedState: DependencyStateAvailable, EvidenceRef: "ev-rt-1",
	})
	if err != nil || staleRes.Authorized {
		t.Fatalf("expired runtime projection must fail closed, got %#v err=%v", staleRes, err)
	}
}
