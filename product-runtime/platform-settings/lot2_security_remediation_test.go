package platformsettings

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestLot2_SET01_SecretReferenceGovernanceFailClosedMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	adminA := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-a-1")
	adminB := NewAuthContext("admin-b", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-b-1")

	regReq := RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01",
		Purpose: "EDR connector", SecretType: "api-token", OpaqueLocator: "opaque:edr-1",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: SecretRefStateActive, ExpiresAt: now.Add(24 * time.Hour), Reason: "register",
	}

	// 1. Standard constructor without policies MUST refuse Class-2 mutations fail-closed.
	bareSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).WithClock(func() time.Time { return now })
	if _, err := bareSvc.RegisterSecretReference(ctx, adminA, regReq); !errors.Is(err, ErrSoDViolation) {
		t.Fatalf("SET-01(1): bare constructor without SoD must fail closed, got %v", err)
	}

	// 2. Governance gate absent or unavailable MUST refuse fail-closed.
	noGateSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute})
	if _, err := noGateSvc.RegisterSecretReference(ctx, adminA, regReq); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("SET-01(2a): missing governance gate must fail closed, got %v", err)
	}
	unavailableGateSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(stubGovernanceGate{err: errors.New("governance service unreachable")})
	if _, err := unavailableGateSvc.RegisterSecretReference(ctx, adminA, regReq); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("SET-01(2b): unavailable governance gate must fail closed, got %v", err)
	}

	// 3. Step-up policy absent when required MUST refuse fail-closed.
	gate := newTestGovernanceGate([]string{"tenant-a"}, []string{"env-prod"})
	noStepUpPolicySvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithClass2GovernanceGate(gate)
	if _, err := noStepUpPolicySvc.RegisterSecretReference(ctx, adminA, regReq); err != nil {
		t.Fatalf("registration (no step-up required) should succeed with SoD+gate: %v", err)
	}
	if _, err := noStepUpPolicySvc.TransitionSecretReference(ctx, adminB, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01", ExpectedVersion: 1,
		TargetState: SecretRefStateRevoked, Reason: "revoke without step-up policy",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("SET-01(3): missing step-up policy on sensitive transition must fail closed, got %v", err)
	}

	// 4. Full positive policies allow register -> start rotation -> handoff, SoD blocks creator revocation,
	//    missing step-up blocks sensitive mutation, and governance revocation between prepare & mutation blocks execution!
	svc, liveGate, _ := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	if _, err := svc.RegisterSecretReference(ctx, adminA, regReq); err != nil {
		t.Fatalf("SET-01(5): positive configured register failed: %v", err)
	}
	// SoD unsatisfied (creator tries to revoke own secret).
	if _, err := svc.TransitionSecretReference(ctx, adminA, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01", ExpectedVersion: 1,
		TargetState: SecretRefStateRevoked, Reason: "self revoke",
	}); !errors.Is(err, ErrSoDViolation) {
		t.Fatalf("SET-01(3-SoD): creator must not revoke own reference, got %v", err)
	}
	// Step-up required & absent.
	noStepUpAdminB := NewAuthContext("admin-b", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-prod")
	if _, err := svc.TransitionSecretReference(ctx, noStepUpAdminB, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01", ExpectedVersion: 1,
		TargetState: SecretRefStateRevoked, Reason: "missing step-up",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("SET-01(4): absent step-up must fail closed, got %v", err)
	}
	// Prepare handoff succeeds while governance grant is active.
	handoff, err := svc.PrepareExternalOperationHandoff(ctx, adminA, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", Reason: "prepare",
	})
	if err != nil || handoff == nil || handoff.Status != "handoff-prepared" {
		t.Fatalf("expected prepared handoff, got %#v err=%v", handoff, err)
	}
	// 6. Revocation of governance scope between prepare and subsequent mutation MUST refuse!
	liveGate.RevokeScope("tenant-a", "env-prod", ActionSecretStartRotation)
	liveGate.RevokeScope("tenant-a", "env-prod", ActionSecretRecordExternalOutcome)
	if _, err := svc.TransitionSecretReference(ctx, adminA, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01", ExpectedVersion: 1,
		TargetState: SecretRefStateRotating, Reason: "post-revocation rotation",
	}); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("SET-01(6a): revoked governance scope must block transition, got %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, adminB, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-set01", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "sec-owner", Operation: "rotate-underlying-secret",
		Result: "success", Summary: "post-revocation outcome", ObservedAt: now,
	}); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("SET-01(6b): revoked governance scope must block recording outcome, got %v", err)
	}
}

func TestLot2_SET04_SET05_DependencyAuthoritySeparationAndHealthProducer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)

	prodAuth := NewDefaultHealthProducerAuthorizer()
	svc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now }).
		WithHealthProducerAuthorizer(prodAuth)

	providerAdmin := NewAuthContext("prov-admin", "tenant-a", PermPlatformSettingsModelProviderManage).WithEnvironment("env-prod", "env-prod")
	integrationAliasAdmin := NewAuthContext("int-admin", "tenant-a", PermSettingsSourceManage).WithEnvironment("env-prod", "env-prod")
	runtimeAliasAdmin := NewAuthContext("rt-admin", "tenant-a", PermSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
	healthReader := NewAuthContext("health-reader", "tenant-a", PermSettingsHealthRead).WithEnvironment("env-prod", "env-prod")
	providerReaderOnly := NewAuthContext("prov-reader", "tenant-a", PermSettingsModelRead).WithEnvironment("env-prod", "env-prod")

	// SET-04: Kind-specific canonical permissions cannot cross-administer other dependency kinds.
	if _, err := svc.UpsertProjection(ctx, providerAdmin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-1", Kind: DependencyKindRuntime,
		DisplayName: "Sandbox Runtime", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-1",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("SET-04: model-provider admin must not manage runtime dependency, got %v", err)
	}

	// Admin creates dependencies with canonical kind permissions (and dual-namespace aliases).
	prov, err := svc.UpsertProjection(ctx, providerAdmin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", Kind: DependencyKindProvider,
		DisplayName: "Model Provider A", HealthState: DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings-admin", EvidenceRef: "ev-p1",
	})
	if err != nil || prov.Version != 1 {
		t.Fatalf("provider upsert failed: %#v err=%v", prov, err)
	}
	if _, err := svc.UpsertProjection(ctx, integrationAliasAdmin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-1", Kind: DependencyKindIntegration,
		DisplayName: "SIEM Integration", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings-admin", EvidenceRef: "ev-i1",
	}); err != nil {
		t.Fatalf("integration alias upsert failed: %v", err)
	}
	if _, err := svc.UpsertProjection(ctx, runtimeAliasAdmin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-1", Kind: DependencyKindRuntime,
		DisplayName: "Sandbox Runtime", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings-admin", EvidenceRef: "ev-r1",
	}); err != nil {
		t.Fatalf("runtime alias upsert failed: %v", err)
	}

	// SET-07: providerReaderOnly can inspect prov-1, gets uniform ErrNotFound on int-1, and ListProjections returns only prov-1.
	if got, err := svc.InspectProjection(ctx, providerReaderOnly, "tenant-a", "env-prod", "prov-1", "cmdr-studio"); err != nil || got.RefID != "prov-1" {
		t.Fatalf("provider reader should inspect provider, got %#v err=%v", got, err)
	}
	if _, err := svc.InspectProjection(ctx, providerReaderOnly, "tenant-a", "env-prod", "int-1", "cmdr-studio"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SET-07: provider reader probing integration must get uniform ErrNotFound, got %v", err)
	}
	if _, err := svc.ListProjections(ctx, providerReaderOnly, "tenant-a", "env-prod", "cmdr-studio", DependencyKindIntegration); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("listing explicitly unauthorized kind must return ErrPermissionDenied, got %v", err)
	}
	filtered, err := svc.ListProjections(ctx, providerReaderOnly, "tenant-a", "env-prod", "cmdr-studio", "")
	if err != nil || len(filtered) != 1 || filtered[0].RefID != "prov-1" {
		t.Fatalf("provider reader list should only return provider kind, got %#v err=%v", filtered, err)
	}

	// SET-05: Unregistered health producer fails closed; cannot create non-existent dependency.
	producer := AuthenticatedHealthProducer{
		ProducerID: "health-probe-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AllowedKinds: []DependencyKind{DependencyKindProvider},
	}
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-new", ExpectedVersion: 1,
		HealthState: DependencyStateAvailable, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-new",
	}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("SET-05/P2-1: health producer must never create a dependency (uniform ErrUnauthorizedHealthReport), got %v", err)
	}
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 1,
		HealthState: DependencyStateDegraded, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-unauth",
	}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("SET-05: unregistered health producer must fail closed, got %v", err)
	}

	// Authorize producer for (tenant-a, env-prod, prov-1): wildcard AuthorizeProducer calls are ignored.
	prodAuth.AuthorizeProducer("*", "tenant-a", "env-prod", "prov-1")
	prodAuth.AuthorizeProducer("health-probe-1", "tenant-a", "env-prod", "prov-1")
	prodAuth.AuthorizeProducer("health-probe-1", "tenant-a", "env-prod", "int-1") // wrong kind in producer.AllowedKinds!

	// Producer restricted to Provider kind cannot report health for Integration int-1.
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-1", ExpectedVersion: 1,
		HealthState: DependencyStateDegraded, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-wrong-kind",
	}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("SET-05: health producer with wrong AllowedKinds must be denied, got %v", err)
	}

	// Stale version and stale CheckedAt rejected by ReportDependencyHealth.
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 99,
		HealthState: DependencyStateDegraded, CheckedAt: now.Add(time.Second), ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-ver",
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("SET-05: wrong version must fail with ErrVersionConflict, got %v", err)
	}
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 1,
		HealthState: DependencyStateDegraded, CheckedAt: now.Add(-time.Second), ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-stale",
	}); !errors.Is(err, ErrStaleHealthEvidence) {
		t.Fatalf("SET-05: non-monotonic CheckedAt must fail with ErrStaleHealthEvidence, got %v", err)
	}

	// Valid operational health report updates ONLY operational fields and preserves admin ACL/identity/compatibility/revocation!
	updated, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 1,
		HealthState: DependencyStateDegraded, CheckedAt: now.Add(10 * time.Second), ExpiresAt: now.Add(10 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-p2", Message: "elevated latency",
	})
	if err != nil || updated.Version != 2 || updated.HealthState != DependencyStateDegraded ||
		updated.DisplayName != "Model Provider A" || len(updated.AllowedConsumers) != 1 ||
		updated.AllowedConsumers[0] != "cmdr-studio" || len(updated.CompatibleAssetKinds) != 1 || updated.Revoked {
		t.Fatalf("SET-05: ReportDependencyHealth must preserve admin fields, got %#v err=%v", updated, err)
	}

	// Revoking producer immediately blocks further health reports.
	prodAuth.RevokeProducer("health-probe-1", "tenant-a", "env-prod", "prov-1")
	if _, err := svc.ReportDependencyHealth(ctx, producer, ReportDependencyHealthRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 2,
		HealthState: DependencyStateAvailable, CheckedAt: now.Add(20 * time.Second), ExpiresAt: now.Add(10 * time.Minute),
		AuthoritativeSource: "probe-1", EvidenceRef: "ev-p3",
	}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("SET-05: revoked health producer must fail closed, got %v", err)
	}

	// Admin-only ACL mutation (UpdateDependencyConsumers) & revocation/restoration (SetDependencyRevocation).
	if _, err := svc.UpdateDependencyConsumers(ctx, healthReader, UpdateDependencyConsumersRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 2,
		AllowedConsumers: []string{"cmdr-studio", "cmdr-investigate"}, Reason: "unauthorized ACL attempt",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("SET-05: non-admin must not mutate AllowedConsumers, got %v", err)
	}
	aclUpd, err := svc.UpdateDependencyConsumers(ctx, providerAdmin, UpdateDependencyConsumersRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 2,
		AllowedConsumers: []string{}, Reason: "remove all consumers (fail-closed)",
	})
	if err != nil || aclUpd.Version != 3 || len(aclUpd.AllowedConsumers) != 0 {
		t.Fatalf("UpdateDependencyConsumers failed: %#v err=%v", aclUpd, err)
	}
	// Empty AllowedConsumers fails closed in InspectProjection & VerifyRuntimeHealthEvidence!
	unauthProj, err := svc.InspectProjection(ctx, healthReader, "tenant-a", "env-prod", "prov-1", "cmdr-studio")
	if err != nil || unauthProj.HealthState != DependencyStateUnauthorized || unauthProj.DisplayName != "[RESTRICTED]" {
		t.Fatalf("SET-06: empty AllowedConsumers must project unauthorized, got %#v err=%v", unauthProj, err)
	}
	unauthVer, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"prov-1"},
		ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateDegraded, EvidenceRef: "ev-p2",
	})
	if err != nil || unauthVer.Authorized || unauthVer.EffectiveState != DependencyStateUnauthorized {
		t.Fatalf("SET-06: empty AllowedConsumers must fail closed in VerifyRuntimeHealthEvidence, got %#v err=%v", unauthVer, err)
	}

	// Admin revocation & restoration.
	if _, err := svc.SetDependencyRevocation(ctx, healthReader, SetDependencyRevocationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 3, Revoked: true, Reason: "no perm",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("non-admin must not revoke dependency, got %v", err)
	}
	revDep, err := svc.SetDependencyRevocation(ctx, providerAdmin, SetDependencyRevocationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 3, Revoked: true, Reason: "incident revocation",
	})
	if err != nil || !revDep.Revoked || revDep.Version != 4 {
		t.Fatalf("SetDependencyRevocation failed: %#v err=%v", revDep, err)
	}
	restoredDep, err := svc.SetDependencyRevocation(ctx, providerAdmin, SetDependencyRevocationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-1", ExpectedVersion: 4, Revoked: false, Reason: "restored",
	})
	if err != nil || restoredDep.Revoked || restoredDep.Version != 5 {
		t.Fatalf("SetDependencyRevocation restore failed: %#v err=%v", restoredDep, err)
	}
}

func TestLot2_SET06_ConsumerSecretResolutionFailClosedAndAntiOracle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	svc, _, consumerPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	admin := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-1")

	// Register ref with empty AllowedConsumers (must fail closed) and ref with AccessPolicyRef + AllowedConsumers.
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-empty-acl",
		Purpose: "Empty ACL", SecretType: "api-token", OpaqueLocator: "opaque:empty",
		AllowedConsumers: nil, InitialState: SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-pol",
		Purpose: "Policy gated", SecretType: "api-token", OpaqueLocator: "opaque:pol",
		AccessPolicyRef: "pol-strict-1", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"siem:query"}, InitialState: SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	cctx := withTestConsumer(ctx, "studio-actor", "tenant-a", "env-prod", "cmdr-studio", "validate-binding")
	baseReq := ConsumerSecretCheckRequest{
		RefID: "sec-pol", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
		ExpectedVersion: 1, ExpectedSecretType: "api-token", RequiredScope: "siem:query",
	}

	// 1. Unauthenticated context (no AuthenticatedConsumerContext) MUST fail closed.
	if res, err := svc.ResolveSecretReferenceForConsumer(ctx, baseReq); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: unauthenticated ctx must fail closed without revealing existence, got %#v err=%v", res, err)
	}

	// 2. Spoofed request attempting to widen CallerEnvironmentID / CallerAuthorizedEnvironments MUST fail closed.
	narrowCtx := withTestConsumer(ctx, "studio-actor", "tenant-a", "", "cmdr-studio", "validate-binding", "env-dev")
	if res, err := svc.ResolveSecretReferenceForConsumer(narrowCtx, ConsumerSecretCheckRequest{
		RefID: "sec-pol", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a",
		CallerEnvironmentID: "env-prod", CallerAuthorizedEnvironments: []string{"env-prod"},
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	}); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: self-declared env widening must fail closed, got %#v err=%v", res, err)
	}

	// 3. Empty AllowedConsumers MUST fail closed with Exists: false (never wildcard).
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "", "validate-binding")
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, ConsumerSecretCheckRequest{
		RefID: "sec-empty-acl", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	}); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: empty AllowedConsumers must fail closed with Exists=false, got %#v err=%v", res, err)
	}

	// 4. AccessPolicyRef without positive ConsumerAccessPolicy grant MUST fail closed with Exists: false!
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, baseReq); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: ungranted AccessPolicyRef must fail closed with Exists=false, got %#v err=%v", res, err)
	}

	// 5. Grant exact policy tuple -> succeeds; wrong ExpectedVersion or wrong Action fails closed; Revoke immediately blocks!
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "pol-strict-1", "siem:query", "validate-binding")
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, baseReq); err != nil || !res.Authorized || !res.Exists {
		t.Fatalf("SET-06: granted policy must authorize, got %#v err=%v", res, err)
	}
	wrongVerReq := baseReq
	wrongVerReq.ExpectedVersion = 2
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, wrongVerReq); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: ExpectedVersion mismatch must fail closed, got %#v err=%v", res, err)
	}
	wrongActionReq := baseReq
	wrongActionReq.Action = "other-action"
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, wrongActionReq); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: mismatched action vs consumer ctx must fail closed, got %#v err=%v", res, err)
	}
	consumerPolicy.Revoke("tenant-a", "env-prod", "cmdr-studio", "pol-strict-1", "siem:query", "validate-binding")
	if res, err := svc.ResolveSecretReferenceForConsumer(cctx, baseReq); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: revoked consumer policy must fail closed immediately, got %#v err=%v", res, err)
	}

	// 6. Nil consumerPolicy on service fails closed unconditionally.
	noPolicySvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(newTestGovernanceGate([]string{"tenant-a"}, []string{"env-prod"}))
	if _, err := noPolicySvc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-nopol",
		Purpose: "No consumer policy", SecretType: "api-token", OpaqueLocator: "opaque:nopol",
		AllowedConsumers: []string{"cmdr-studio"}, InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := noPolicySvc.ResolveSecretReferenceForConsumer(cctx, ConsumerSecretCheckRequest{
		RefID: "sec-nopol", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	}); err != nil || res.Authorized || res.Exists {
		t.Fatalf("SET-06: service without ConsumerAccessPolicy must fail closed, got %#v err=%v", res, err)
	}
}

type recordingContextAuditSink struct {
	mu      sync.Mutex
	records []AdministrativeAuditEvent
}

func (s *recordingContextAuditSink) append(ctx context.Context, record AdministrativeAuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
	return nil
}

func TestLot2_SET07_AntiOracleUniformErrorsAndScopedContextDiagnostics(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)

	svc, _, _ := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	prodAdmin := NewAuthContext("prod-admin", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-p")
	devAdmin := NewAuthContext("dev-admin", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-dev", "env-dev").
		WithStepUp(now.Add(-time.Minute), "su-d")

	if _, err := svc.RegisterSecretReference(ctx, prodAdmin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-only-prod",
		Purpose: "Prod key", SecretType: "api-token", OpaqueLocator: "opaque:prod-only",
		InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}

	// SET-07: Cross-env probe for existing "sec-only-prod" MUST return the exact same error as non-existent "sec-never-existed".
	_, errCrossInspect := svc.InspectSecretReference(ctx, devAdmin, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-only-prod"})
	_, errMissingInspect := svc.InspectSecretReference(ctx, devAdmin, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-never-existed"})
	if !errors.Is(errCrossInspect, ErrNotFound) || !errors.Is(errMissingInspect, ErrNotFound) || errCrossInspect.Error() != errMissingInspect.Error() {
		t.Fatalf("SET-07: cross-env inspect must be indistinguishable from missing: cross=%v missing=%v", errCrossInspect, errMissingInspect)
	}

	_, errCrossTrans := svc.TransitionSecretReference(ctx, devAdmin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-only-prod", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "probe",
	})
	_, errMissingTrans := svc.TransitionSecretReference(ctx, devAdmin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-never-existed", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "probe",
	})
	if !errors.Is(errCrossTrans, ErrNotFound) || errCrossTrans.Error() != errMissingTrans.Error() {
		t.Fatalf("SET-07: cross-env transition oracle detected: cross=%v missing=%v", errCrossTrans, errMissingTrans)
	}

	// Denied audit events for devAdmin MUST NOT leak target BeforeState, BeforeVersion, or "env-prod"!
	devAudits, err := svc.ListAuditEvents(ctx, devAdmin, "tenant-a", "sec-only-prod")
	if err != nil || len(devAudits) == 0 {
		t.Fatalf("expected devAdmin denied audit recorded under dev scope, got len=%d err=%v", len(devAudits), err)
	}
	for _, ev := range devAudits {
		if ev.EnvironmentID == "env-prod" || ev.BeforeState != "" || ev.BeforeVersion != 0 {
			t.Fatalf("SET-07: denied cross-env audit leaked target metadata: %#v", ev)
		}
	}

	// ContextPreservationService: DiagnosticOnly flag + WithAuditSink + tenant/env-scoped ListContextDiagnosticsForScope.
	ephemeralSvc := NewContextPreservationService(nil, nil)
	sink := &recordingContextAuditSink{}
	ctxSvc := NewContextPreservationService(nil, nil).WithAuditSink(sink.append)
	authProd := NewAuthContext("a1", "tenant-a", PermSettingsTenantRead).WithEnvironment("env-prod", "env-prod")
	authDev := NewAuthContext("a2", "tenant-a", PermSettingsTenantRead).WithEnvironment("env-dev", "env-dev")
	authB := NewAuthContext("b1", "tenant-b", PermSettingsTenantRead).WithEnvironment("env-prod", "env-prod")

	_ = ephemeralSvc.ProjectCrossProductContext(ctx, authProd, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil)
	if recs := ephemeralSvc.AuditRecords(); len(recs) != 1 || !recs[0].DiagnosticOnly {
		t.Fatalf("SET-07: in-memory-only context records must be flagged DiagnosticOnly=true, got %#v", recs)
	}

	_ = ctxSvc.ProjectCrossProductContext(ctx, authProd, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil)
	_ = ctxSvc.ProjectCrossProductContext(ctx, authB, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Settings",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil)

	if len(sink.records) != 2 {
		t.Fatalf("SET-07: expected WithAuditSink to receive 2 persisted events, got %#v", sink.records)
	}
	if recs := ctxSvc.AuditRecords(); len(recs) != 2 || recs[0].DiagnosticOnly {
		t.Fatalf("SET-07: sink-backed context records must have DiagnosticOnly=false, got %#v", recs)
	}
	// devAdmin in tenant-a cannot see prod records or tenant-b records via ListContextDiagnosticsForScope.
	devDiag, err := ctxSvc.ListContextDiagnosticsForScope(authDev, "tenant-a")
	if err != nil || len(devDiag) != 0 {
		t.Fatalf("SET-07: env-dev must not see env-prod context diagnostics, got %#v err=%v", devDiag, err)
	}
	prodDiag, err := ctxSvc.ListContextDiagnosticsForScope(authProd, "tenant-a")
	if err != nil || len(prodDiag) != 1 || prodDiag[0].TenantRef != "tenant-a" {
		t.Fatalf("SET-07: env-prod should see only own tenant-a/env-prod diagnostics, got %#v err=%v", prodDiag, err)
	}
	if _, err := ctxSvc.ListContextDiagnosticsForScope(authProd, "tenant-b"); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("SET-07: cross-tenant diagnostics query must fail closed, got %v", err)
	}
}

func TestLot2_CTX04_EmptyAuthorizedScopesAndLastTenantEnvRevocationFailClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

	svc, _, consumerPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "", "validate-binding")
	admin := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage, PermPlatformSettingsSecretRefRead).
		WithAuthorizedTenants("tenant-a").
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-ctx04")

	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ctx04",
		Purpose: "CTX-04 test", SecretType: "api-token", OpaqueLocator: "opaque:ctx04",
		AllowedConsumers: []string{"cmdr-studio"}, InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Explicitly empty AuthorizedTenants ([]string{}) MUST fail closed (never fall back to TenantID).
	emptyTenants := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefRead).WithAuthorizedTenants()
	if _, err := svc.InspectSecretReference(ctx, emptyTenants, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-ctx04"}); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("CTX-04: explicitly empty AuthorizedTenants must fail closed with ErrCrossTenant, got %v", err)
	}

	// 2. Revoking the last tenant via RevokeTenant MUST leave ExplicitAuthorizedTenants=true and fail closed!
	revokedTenant := admin.RevokeTenant("tenant-a")
	if !revokedTenant.ExplicitAuthorizedTenants || len(revokedTenant.AuthorizedTenants) != 0 {
		t.Fatalf("CTX-04: RevokeTenant on last tenant must preserve explicit empty slice, got %#v", revokedTenant)
	}
	if _, err := svc.InspectSecretReference(ctx, revokedTenant, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-ctx04"}); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("CTX-04: revoked last tenant must fail closed, got %v", err)
	}

	// 3. Revoking the last environment via RevokeEnvironment MUST fail closed on env-scoped operations!
	revokedEnv := admin.RevokeEnvironment("env-prod")
	if !revokedEnv.ExplicitAuthorizedEnvironments || len(revokedEnv.AuthorizedEnvironments) != 0 {
		t.Fatalf("CTX-04: RevokeEnvironment on last env must preserve explicit empty slice, got %#v", revokedEnv)
	}
	if _, err := svc.InspectSecretReference(ctx, revokedEnv, InspectSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ctx04"}); !errors.Is(err, ErrCrossEnvironment) {
		t.Fatalf("CTX-04: revoked last environment must fail closed, got %v", err)
	}

	// 4. ContextPreservationService.EvaluateCrossProductReturn scrubs when last tenant or env is revoked!
	ctxSvc := NewContextPreservationService(nil, nil)
	baseAuth := NewAuthContext("admin-a", "tenant-a", PermSettingsTenantRead).WithAuthorizedTenants("tenant-a").WithEnvironment("env-prod", "env-prod")
	envRes := ctxSvc.ProjectCrossProductContext(ctx, baseAuth, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Settings",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/settings/tenants",
	}, nil)
	if envRes.State != contextenvelope.StateContextValid {
		t.Fatalf("expected valid projection, got %+v", envRes)
	}
	retRevTenant := ctxSvc.EvaluateCrossProductReturn(ctx, baseAuth.RevokeTenant("tenant-a"), envRes, nil)
	if retRevTenant.Allowed || !retRevTenant.Scrubbed || retRevTenant.ReturnOrigin != "" {
		t.Fatalf("CTX-04: EvaluateCrossProductReturn must scrub after last-tenant revocation, got %+v", retRevTenant)
	}
	retRevEnv := ctxSvc.EvaluateCrossProductReturn(ctx, baseAuth.RevokeEnvironment("env-prod"), envRes, nil)
	if retRevEnv.Allowed || !retRevEnv.Scrubbed || retRevEnv.ReturnOrigin != "" {
		t.Fatalf("CTX-04: EvaluateCrossProductReturn must scrub after last-environment revocation, got %+v", retRevEnv)
	}

	// 5. ResolveSecretReferenceForConsumer fails closed when AuthenticatedConsumerContext has explicit empty AuthorizedTenants or AuthorizedEnvironments!
	emptyTenantConsumerCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID:               "studio-actor",
		TenantID:                  "tenant-a",
		EnvironmentID:             "env-prod",
		AuthorizedTenants:         []string{},
		ExplicitAuthorizedTenants: true,
		AuthorizedEnvironments:    []string{"env-prod"},
		ConsumerProduct:           "cmdr-studio",
		Action:                    "validate-binding",
	})
	if res, err := svc.ResolveSecretReferenceForConsumer(emptyTenantConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-ctx04", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	}); err != nil || res.Authorized || res.Exists {
		t.Fatalf("CTX-04: consumer with explicit empty AuthorizedTenants must fail closed, got %#v err=%v", res, err)
	}
	emptyEnvConsumerCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID:                    "studio-actor",
		TenantID:                       "tenant-a",
		EnvironmentID:                  "env-prod",
		AuthorizedTenants:              []string{"tenant-a"},
		AuthorizedEnvironments:         []string{},
		ExplicitAuthorizedEnvironments: true,
		ConsumerProduct:                "cmdr-studio",
		Action:                         "validate-binding",
	})
	if res, err := svc.ResolveSecretReferenceForConsumer(emptyEnvConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-ctx04", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-actor", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	}); err != nil || res.Authorized || res.Exists {
		t.Fatalf("CTX-04: consumer with explicit empty AuthorizedEnvironments must fail closed, got %#v err=%v", res, err)
	}
}

func TestLot2_PlatformSettingsNegativeGuardsAndCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)

	// Dual-namespace canonical permissions & WithAuthorizedEnvironments / RevokeTenant / RevokeEnvironment edge cases.
	aliasAuth := NewAuthContext("u", "tenant-a",
		PermPlatformSettingsModelProviderRead, PermSettingsModelManage,
		PermPlatformSettingsIntegrationRead, PermSettingsSourceManage,
		PermPlatformSettingsSandboxRead, PermSettingsSandboxManage,
	).WithAuthorizedEnvironments("env-prod", "env-dev")
	for _, perm := range []string{
		PermSettingsModelRead, PermPlatformSettingsModelProviderManage,
		PermSettingsSourceRead, PermPlatformSettingsIntegrationManage,
		PermSettingsSandboxRead, PermPlatformSettingsSandboxManage,
	} {
		if !aliasAuth.HasPermission(perm) {
			t.Fatalf("expected dual-namespace alias match for %s", perm)
		}
	}
	if aliasAuth.CanManageDependencyKind("bogus") || aliasAuth.CanReadDependencyKind("bogus") {
		t.Fatal("bogus dependency kind must fail closed")
	}
	rev2 := aliasAuth.WithAuthorizedTenants("tenant-a", "tenant-b").RevokeTenant("tenant-b").RevokeEnvironment("env-dev")
	if len(rev2.AuthorizedTenants) != 1 || rev2.AuthorizedTenants[0] != "tenant-a" || len(rev2.AuthorizedEnvironments) != 1 || rev2.AuthorizedEnvironments[0] != "env-prod" {
		t.Fatalf("unexpected partial revocation state: %#v", rev2)
	}

	// DefaultConsumerAccessPolicy nil & invalid argument guards + nil context helpers.
	if _, ok := AuthenticatedConsumerFromContext(nil); ok {
		t.Fatal("nil context must not have authenticated consumer")
	}
	_ = WithAuthenticatedConsumerContext(nil, AuthenticatedConsumerContext{PrincipalID: "p", TenantID: "t", ConsumerProduct: "c"})
	var nilPol *DefaultConsumerAccessPolicy
	nilPol.Allow("t", "e", "c", "p", "s", "a")
	nilPol.Revoke("t", "e", "c", "p", "s", "a")
	if ok, _, err := nilPol.AuthorizeConsumerSecretAccess(ctx, AuthenticatedConsumerContext{}, &SecretReference{}, ConsumerSecretCheckRequest{}); ok || err == nil {
		t.Fatal("nil consumer policy must fail closed")
	}
	pol := NewDefaultConsumerAccessPolicy()
	pol.Allow("*", "e", "c", "p", "s", "a")
	pol.Allow("t", "*", "c", "p", "s", "a")
	pol.Allow("t", "e", "c", "*", "s", "a")
	pol.Allow("t", "e", "c", "p", "*", "a")
	pol.Allow("t", "e", "c", "p", "s", "*")

	// DefaultHealthProducerAuthorizer nil & invalid guards + ReportDependencyHealth / UpdateDependencyConsumers / SetDependencyRevocation negative guards.
	var nilProdAuth *DefaultHealthProducerAuthorizer
	nilProdAuth.AuthorizeProducer("p", "t", "e", "r")
	nilProdAuth.RevokeProducer("p", "t", "e", "r")
	if ok, _, err := nilProdAuth.AuthorizeHealthProducer(ctx, AuthenticatedHealthProducer{}, &DependencyProjection{}); ok || err == nil {
		t.Fatal("nil health producer authorizer must fail closed")
	}
	prodAuth := NewDefaultHealthProducerAuthorizer()
	prodAuth.AuthorizeProducer("p", "t", "*", "r")
	if ok, _, _ := prodAuth.AuthorizeHealthProducer(ctx, AuthenticatedHealthProducer{ProducerID: "*", TenantID: "t"}, &DependencyProjection{TenantID: "t", RefID: "r"}); ok {
		t.Fatal("wildcard producer must be denied")
	}
	if ok, _, _ := prodAuth.AuthorizeHealthProducer(ctx, AuthenticatedHealthProducer{ProducerID: "p", TenantID: "t2"}, &DependencyProjection{TenantID: "t", RefID: "r"}); ok {
		t.Fatal("cross-tenant producer must be denied")
	}
	if ok, _, _ := prodAuth.AuthorizeHealthProducer(ctx, AuthenticatedHealthProducer{ProducerID: "p", TenantID: "t", EnvironmentID: "dev"}, &DependencyProjection{TenantID: "t", EnvironmentID: "prod", RefID: "r"}); ok {
		t.Fatal("cross-env producer must be denied")
	}

	noAuthDepSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	validProd := AuthenticatedHealthProducer{ProducerID: "hp-1", TenantID: "tenant-a", EnvironmentID: "env-prod"}
	if _, err := noAuthDepSvc.ReportDependencyHealth(ctx, validProd, ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "r1", ExpectedVersion: 1}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("nil healthProducerAuth must deny, got %v", err)
	}
	depSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now }).WithHealthProducerAuthorizer(prodAuth)
	admin := NewAuthContext("adm", "tenant-a", PermPlatformSettingsModelProviderManage).WithEnvironment("env-prod", "env-prod")
	if _, err := depSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", Kind: DependencyKindProvider,
		DisplayName: "P", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "src", EvidenceRef: "ev",
	}); err != nil {
		t.Fatal(err)
	}
	prodAuth.AuthorizeProducer("hp-1", "tenant-a", "env-prod", "prov-neg")

	if _, err := depSvc.ReportDependencyHealth(canceledCtx, validProd, ReportDependencyHealthRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ReportDependencyHealth: %v", err)
	}
	if _, err := depSvc.ReportDependencyHealth(ctx, AuthenticatedHealthProducer{ProducerID: "*", TenantID: "tenant-a"}, ReportDependencyHealthRequest{}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("bad producer: %v", err)
	}
	if _, err := depSvc.ReportDependencyHealth(ctx, AuthenticatedHealthProducer{ProducerID: "hp-1", TenantID: "tenant-a", EnvironmentID: "*"}, ReportDependencyHealthRequest{}); !errors.Is(err, ErrUnauthorizedHealthReport) {
		t.Fatalf("bad producer env: %v", err)
	}
	for _, tc := range []struct {
		name string
		req  ReportDependencyHealthRequest
		want error
	}{
		{"bad_tenant", ReportDependencyHealthRequest{TenantID: "*"}, ErrInvalidIdentifier},
		{"cross_tenant", ReportDependencyHealthRequest{TenantID: "tenant-b"}, ErrCrossTenant},
		{"bad_env", ReportDependencyHealthRequest{TenantID: "tenant-a", EnvironmentID: "*"}, ErrInvalidIdentifier},
		{"bad_ref", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "bad/ref"}, ErrInvalidIdentifier},
		{"zero_ver", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 0}, ErrVersionConflict},
		{"bad_state", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: "bad"}, ErrInvalidState},
		{"raw_src", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "token=" + "syntheticRaw999"}, ErrRawSecretRejected},
		{"empty_src", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: ""}, ErrInvalidIdentifier},
		{"raw_ev", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "password=" + "syntheticRaw999"}, ErrRawSecretRejected},
		{"empty_ev", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: ""}, ErrInvalidIdentifier},
		{"raw_msg", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "e", Message: "Bearer " + "syntheticRaw999"}, ErrRawSecretRejected},
		{"bad_msg", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "e", Message: "bad\x00msg"}, ErrInvalidIdentifier},
		{"bad_ts", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now}, ErrInvalidTimestamp},
		{"future_ts", ReportDependencyHealthRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now.Add(5 * time.Minute), ExpiresAt: now.Add(10 * time.Minute)}, ErrInvalidTimestamp},
		{"mismatch_env", ReportDependencyHealthRequest{TenantID: "tenant-a", EnvironmentID: "env-dev", RefID: "prov-neg", ExpectedVersion: 1, HealthState: DependencyStateAvailable, AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}, ErrUnauthorizedHealthReport},
	} {
		t.Run("report_"+tc.name, func(t *testing.T) {
			if _, err := depSvc.ReportDependencyHealth(ctx, validProd, tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("report_%s: got %v want %v", tc.name, err, tc.want)
			}
		})
	}

	offlineAdmin := admin
	offlineAdmin.Offline = true
	devAdmin := NewAuthContext("dev", "tenant-a", PermPlatformSettingsModelProviderManage).WithEnvironment("env-dev", "env-dev")
	if _, err := depSvc.UpdateDependencyConsumers(ctx, offlineAdmin, UpdateDependencyConsumersRequest{}); !errors.Is(err, ErrOfflineMutationForbidden) {
		t.Fatalf("offline UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-b"}); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "bad/id"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad ref UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 0}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("zero ver UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 1, Reason: "password=" + "syntheticRaw999"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw reason UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 1, Reason: ""}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty reason UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 1, Reason: "ok", AllowedConsumers: []string{"bad/c"}}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad consumer UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "missing", ExpectedVersion: 1, Reason: "ok"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, devAdmin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, Reason: "ok"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env UpdateDependencyConsumers: %v", err)
	}
	if _, err := depSvc.UpdateDependencyConsumers(ctx, admin, UpdateDependencyConsumersRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 99, Reason: "ok"}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale ver UpdateDependencyConsumers: %v", err)
	}

	if _, err := depSvc.SetDependencyRevocation(ctx, offlineAdmin, SetDependencyRevocationRequest{}); !errors.Is(err, ErrOfflineMutationForbidden) {
		t.Fatalf("offline SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-b"}); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "bad/id"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad ref SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 0}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("zero ver SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 1, Reason: "token=" + "syntheticRaw999"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw reason SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 1, Reason: ""}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty reason SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "missing", ExpectedVersion: 1, Reason: "ok"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, devAdmin, SetDependencyRevocationRequest{TenantID: "tenant-a", RefID: "prov-neg", ExpectedVersion: 1, Reason: "ok"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env SetDependencyRevocation: %v", err)
	}
	if _, err := depSvc.SetDependencyRevocation(ctx, admin, SetDependencyRevocationRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-neg", ExpectedVersion: 99, Reason: "ok"}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale ver SetDependencyRevocation: %v", err)
	}

	// Consumer invalid authenticated contexts in ResolveSecretReferenceForConsumer.
	secSvc, _, _ := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	for _, cc := range []AuthenticatedConsumerContext{
		{PrincipalID: "*", TenantID: "tenant-a", ConsumerProduct: "cmdr-studio"},
		{PrincipalID: "u", TenantID: "tenant-a", EnvironmentID: "*", ConsumerProduct: "cmdr-studio"},
		{PrincipalID: "u", TenantID: "tenant-a", AuthorizedTenants: []string{"*"}, ConsumerProduct: "cmdr-studio"},
		{PrincipalID: "u", TenantID: "tenant-a", AuthorizedEnvironments: []string{"*"}, ConsumerProduct: "cmdr-studio"},
	} {
		c := WithAuthenticatedConsumerContext(ctx, cc)
		if r, _ := secSvc.ResolveSecretReferenceForConsumer(c, ConsumerSecretCheckRequest{
			RefID: "r1", TenantID: "tenant-a", CallerTenantID: "tenant-a", CallerPrincipalID: cc.PrincipalID, ConsumerProduct: "cmdr-studio",
		}); r.Authorized {
			t.Fatalf("invalid consumer ctx %#v must fail closed", cc)
		}
	}
	if r, _ := secSvc.ResolveSecretReferenceForConsumer(
		withTestConsumer(ctx, "u", "tenant-a", "env-prod", "cmdr-studio", "act"),
		ConsumerSecretCheckRequest{RefID: "r1", TenantID: "tenant-a", CallerTenantID: "tenant-a", CallerPrincipalID: "u", ConsumerProduct: "cmdr-studio", Action: "*"},
	); r.Authorized {
		t.Fatal("wildcard consumer action must fail closed")
	}
}

func TestLot2_L2Round1_AntiOracleMetadataRedactionAndConsumerScope(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)

	// P1-3: Zero-permission, read-only, and cross-kind callers MUST NOT distinguish existing vs missing RefID
	// in UpdateDependencyConsumers or SetDependencyRevocation.
	prodAuth := NewDefaultHealthProducerAuthorizer()
	depSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now }).
		WithHealthProducerAuthorizer(prodAuth)
	provAdmin := NewAuthContext("prov-admin", "tenant-a", PermPlatformSettingsModelProviderManage).WithEnvironment("env-prod", "env-prod")
	intAdmin := NewAuthContext("int-admin", "tenant-a", PermPlatformSettingsIntegrationManage).WithEnvironment("env-prod", "env-prod")
	healthReader := NewAuthContext("health-reader", "tenant-a", PermSettingsHealthRead).WithEnvironment("env-prod", "env-prod")
	zeroPerm := NewAuthContext("zero-perm", "tenant-a").WithEnvironment("env-prod", "env-prod")

	if _, err := depSvc.UpsertProjection(ctx, provAdmin, UpsertDependencyProjectionRequest{
		RefID: "prov-secret-name", Kind: DependencyKindProvider, TenantID: "tenant-a", EnvironmentID: "env-prod",
		DisplayName: "Primary Provider", HealthState: DependencyStateAvailable,
		AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"},
		AuthoritativeSource: "settings-probe", EvidenceRef: "ev-prov-1",
		CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed prov-secret-name: %v", err)
	}
	if _, err := depSvc.UpsertProjection(ctx, provAdmin, UpsertDependencyProjectionRequest{
		RefID: "prov-tenant-wide", Kind: DependencyKindProvider, TenantID: "tenant-a",
		DisplayName: "Tenant Wide Provider", HealthState: DependencyStateAvailable,
		AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"},
		AuthoritativeSource: "settings-probe", EvidenceRef: "ev-tw-1",
		CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed prov-tenant-wide: %v", err)
	}

	for _, actor := range []struct {
		name string
		auth AuthContext
		want error
	}{
		{"zero_perm", zeroPerm, ErrPermissionDenied},
		{"health_reader", healthReader, ErrPermissionDenied},
		{"cross_kind_admin", intAdmin, ErrNotFound},
	} {
		for _, refID := range []string{"prov-secret-name", "prov-does-not-exist"} {
			if _, err := depSvc.UpdateDependencyConsumers(ctx, actor.auth, UpdateDependencyConsumersRequest{
				TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: refID, ExpectedVersion: 1,
				AllowedConsumers: []string{"cmdr-studio"}, Reason: "probe",
			}); !errors.Is(err, actor.want) {
				t.Fatalf("P1-3 UpdateDependencyConsumers %s/%s: got %v want %v", actor.name, refID, err, actor.want)
			}
			if _, err := depSvc.SetDependencyRevocation(ctx, actor.auth, SetDependencyRevocationRequest{
				TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: refID, ExpectedVersion: 1,
				Revoked: true, Reason: "probe",
			}); !errors.Is(err, actor.want) {
				t.Fatalf("P1-3 SetDependencyRevocation %s/%s: got %v want %v", actor.name, refID, err, actor.want)
			}
		}
	}

	// P2-1: ReportDependencyHealth returns uniform ErrUnauthorizedHealthReport for missing, cross-env,
	// unauthorized, and tenant-wide-with-mismatched-env probes.
	devProd := AuthenticatedHealthProducer{
		ProducerID: "hp-dev", TenantID: "tenant-a", EnvironmentID: "env-dev",
		AllowedKinds: []DependencyKind{DependencyKindProvider},
	}
	for _, tc := range []struct {
		name  string
		refID string
		envID string
	}{
		{"missing_ref", "prov-nonexistent", ""},
		{"existing_other_env_empty_req_env", "prov-secret-name", ""},
		{"tenant_wide_with_dev_req_env", "prov-tenant-wide", "env-dev"},
	} {
		if _, err := depSvc.ReportDependencyHealth(ctx, devProd, ReportDependencyHealthRequest{
			TenantID: "tenant-a", EnvironmentID: tc.envID, RefID: tc.refID, ExpectedVersion: 1,
			HealthState: DependencyStateAvailable, AuthoritativeSource: "probe", EvidenceRef: "ev-1",
			CheckedAt: now, ExpiresAt: now.Add(time.Minute),
		}); !errors.Is(err, ErrUnauthorizedHealthReport) {
			t.Fatalf("P2-1 %s: expected uniform ErrUnauthorizedHealthReport, got %v", tc.name, err)
		}
	}

	// P2-2: Unauthorized consumer projection clears ALL protected metadata in InspectProjection and ListProjections.
	inspUnauth, err := depSvc.InspectProjection(ctx, healthReader, "tenant-a", "env-prod", "prov-secret-name", "unauthorized-product")
	if err != nil {
		t.Fatalf("InspectProjection unauthorized consumer: %v", err)
	}
	if inspUnauth.HealthState != DependencyStateUnauthorized || inspUnauth.DisplayName != "[RESTRICTED]" ||
		len(inspUnauth.AllowedConsumers) != 0 || len(inspUnauth.CompatibleAssetKinds) != 0 ||
		inspUnauth.AuthoritativeSource != "" || inspUnauth.EvidenceRef != "" || inspUnauth.Revoked ||
		!inspUnauth.CheckedAt.IsZero() || !inspUnauth.ExpiresAt.IsZero() || inspUnauth.Version != 0 || !inspUnauth.UpdatedAt.IsZero() {
		t.Fatalf("P2-2: unauthorized InspectProjection leaked metadata: %#v", inspUnauth)
	}
	listUnauth, err := depSvc.ListProjections(ctx, healthReader, "tenant-a", "env-prod", "unauthorized-product", DependencyKindProvider)
	if err != nil || len(listUnauth) == 0 {
		t.Fatalf("ListProjections unauthorized consumer: %#v err=%v", listUnauth, err)
	}
	for _, item := range listUnauth {
		if item.HealthState != DependencyStateUnauthorized || len(item.AllowedConsumers) != 0 ||
			len(item.CompatibleAssetKinds) != 0 || item.AuthoritativeSource != "" || item.EvidenceRef != "" ||
			!item.CheckedAt.IsZero() || !item.ExpiresAt.IsZero() || item.Version != 0 || !item.UpdatedAt.IsZero() {
			t.Fatalf("P2-2: unauthorized ListProjections leaked metadata: %#v", item)
		}
	}

	// P2-3: ResolveSecretReferenceForConsumer fails closed on (a) tenant-wide secret when req.EnvironmentID is unauthorized
	// or environments were revoked, and (b) empty RequiredScope when secret declares non-empty AllowedScopes.
	secSvc, _, cPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	cPolicy.Allow("tenant-a", "", "cmdr-studio", "", "", "")
	secAdmin := NewAuthContext("sec-admin", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-tw")
	if _, err := secSvc.RegisterSecretReference(ctx, secAdmin, RegisterSecretReferenceRequest{
		RefID: "sec-tw-scoped", TenantID: "tenant-a", Purpose: "tenant-wide scoped secret",
		SecretType: "api-token", OpaqueLocator: "vault://tenant-a/tw",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed sec-tw-scoped: %v", err)
	}
	revokedEnvConsumerCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID: "svc-1", TenantID: "tenant-a", EnvironmentID: "",
		AuthorizedEnvironments: []string{}, ExplicitAuthorizedEnvironments: true,
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	})
	if r, err := secSvc.ResolveSecretReferenceForConsumer(revokedEnvConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-tw-scoped", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "svc-1", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
		ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}); err != nil || r.Exists || r.Authorized {
		t.Fatalf("P2-3: revoked-env consumer requesting env-prod on tenant-wide secret must fail closed, got %#v err=%v", r, err)
	}
	noEnvConsumerCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID: "svc-1", TenantID: "tenant-a", ConsumerProduct: "cmdr-studio", Action: "validate-binding",
	})
	if r, err := secSvc.ResolveSecretReferenceForConsumer(noEnvConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-tw-scoped", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "svc-1", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
		ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}); err != nil || r.Exists || r.Authorized {
		t.Fatalf("P2-3: consumer without env scope requesting env-prod must fail closed, got %#v err=%v", r, err)
	}
	if r, err := secSvc.ResolveSecretReferenceForConsumer(noEnvConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-tw-scoped", TenantID: "tenant-a",
		CallerPrincipalID: "svc-1", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
		ExpectedSecretType: "api-token", RequiredScope: "", // Empty RequiredScope MUST fail closed when AllowedScopes is non-empty!
	}); err != nil || r.Exists || r.Authorized {
		t.Fatalf("P2-3: empty RequiredScope against non-empty AllowedScopes must fail closed, got %#v err=%v", r, err)
	}

	// Codex P1 (PRRT_kwDOR7G4ec7GrDoJ): WithAuthenticatedConsumerContext MUST preserve non-nil empty
	// AuthorizedTenants / AuthorizedEnvironments slices even when ExplicitAuthorized* booleans are omitted!
	cPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "edr:read", "validate-binding")
	cPolicy.Allow("tenant-a", "", "cmdr-studio", "", "edr:read", "validate-binding")
	envAdmin := NewAuthContext("sec-admin-env", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-env")
	if _, err := secSvc.RegisterSecretReference(ctx, envAdmin, RegisterSecretReferenceRequest{
		RefID: "sec-env-codex", TenantID: "tenant-a", EnvironmentID: "env-prod", Purpose: "codex p1 check",
		SecretType: "api-token", OpaqueLocator: "vault://tenant-a/env-prod/codex",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("seed sec-env-codex: %v", err)
	}
	emptyTenantsOnlyCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID: "svc-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{}, // non-nil empty WITHOUT ExplicitAuthorizedTenants=true!
		ConsumerProduct:   "cmdr-studio", Action: "validate-binding",
	})
	if r, err := secSvc.ResolveSecretReferenceForConsumer(emptyTenantsOnlyCtx, ConsumerSecretCheckRequest{
		RefID: "sec-env-codex", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "svc-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding", ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}); err != nil || r.Exists || r.Authorized {
		t.Fatalf("Codex P1: non-nil empty AuthorizedTenants without explicit flag must fail closed, got %#v err=%v", r, err)
	}
	emptyEnvsOnlyCtx := WithAuthenticatedConsumerContext(ctx, AuthenticatedConsumerContext{
		PrincipalID: "svc-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants:      []string{"tenant-a"},
		AuthorizedEnvironments: []string{}, // non-nil empty WITHOUT ExplicitAuthorizedEnvironments=true!
		ConsumerProduct:        "cmdr-studio", Action: "validate-binding",
	})
	if r, err := secSvc.ResolveSecretReferenceForConsumer(emptyEnvsOnlyCtx, ConsumerSecretCheckRequest{
		RefID: "sec-env-codex", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "svc-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding", ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}); err != nil || r.Exists || r.Authorized {
		t.Fatalf("Codex P1: non-nil empty AuthorizedEnvironments without explicit flag must fail closed, got %#v err=%v", r, err)
	}

	// Hygiene: Failing ContextPreservationService auditSink must mark DiagnosticOnly=true!
	ctxSvc := NewContextPreservationService(NewInMemorySecretReferenceStore(), NewInMemoryDependencyProjectionStore()).WithAuditSink(func(context.Context, AdministrativeAuditEvent) error {
		return errors.New("audit sink down")
	})
	ctxSvc.recordAudit(ctx, ContextAuditRecord{
		CorrelationID: "c-fail", ActorPrincipalID: "a", TenantRef: "tenant-a",
		Operation: "project", State: "context-valid", DiagnosticOnly: false, Timestamp: now,
	})
	diags, err := ctxSvc.ListContextDiagnosticsForScope(healthReader, "tenant-a")
	if err != nil || len(diags) != 1 || !diags[0].DiagnosticOnly {
		t.Fatalf("failed audit sink must downgrade DiagnosticOnly=true, got %#v err=%v", diags, err)
	}
}
