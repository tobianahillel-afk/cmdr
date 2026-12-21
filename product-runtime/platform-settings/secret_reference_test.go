package platformsettings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubGovernanceGate struct {
	allow bool
	msg   string
	err   error
}

func (g stubGovernanceGate) EvaluateClass2Authority(_ context.Context, _ Class2GovernanceRequest) (bool, string, error) {
	return g.allow, g.msg, g.err
}

type stubSoDPolicy struct {
	allow bool
	msg   string
	err   error
}

func (s stubSoDPolicy) CheckSeparationOfDuties(_ context.Context, _ SoDCheckRequest) (bool, string, error) {
	return s.allow, s.msg, s.err
}

type stubStepUpPolicy struct {
	allow bool
	msg   string
	err   error
}

func (s stubStepUpPolicy) VerifyStepUp(_ context.Context, _ StepUpCheckRequest) (bool, string, error) {
	return s.allow, s.msg, s.err
}

func newTestGovernanceGate(tenants []string, envs []string) *DefaultClass2GovernanceGate {
	gate := NewDefaultClass2GovernanceGate()
	actions := []string{
		ActionSecretRegister,
		ActionSecretActivate,
		ActionSecretStartRotation,
		ActionSecretCompleteRotation,
		ActionSecretRevoke,
		ActionSecretExpire,
		ActionSecretExternalRotate,
		ActionSecretExternalRevoke,
		ActionSecretRecordExternalOutcome,
	}
	for _, tenant := range tenants {
		for _, env := range envs {
			for _, action := range actions {
				gate.AllowScope(tenant, env, action)
			}
		}
	}
	return gate
}

func newTestTechnicalOwnerAuthorizer() *DefaultTechnicalOwnerAuthorizer {
	authz := NewDefaultTechnicalOwnerAuthorizer()
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		for _, env := range []string{"", "env-prod", "env-dev"} {
			for _, owner := range []string{"security-credential-owner", "sec-owner", "owner"} {
				for _, op := range []string{"rotate-underlying-secret", "revoke-underlying-credential"} {
					authz.AuthorizeOwner(owner, tenant, env, op)
				}
			}
		}
	}
	return authz
}

func withTestTechnicalOwner(ctx context.Context, ownerID, tenantID, envID string, ops ...string) context.Context {
	return WithAuthenticatedTechnicalOwner(ctx, AuthenticatedTechnicalOwner{
		OwnerID:           ownerID,
		TenantID:          tenantID,
		EnvironmentID:     envID,
		AllowedOperations: ops,
	})
}

func newTestConfiguredSecretService(store SecretReferenceStore, now func() time.Time) (*SecretReferenceService, *DefaultClass2GovernanceGate, *DefaultConsumerAccessPolicy) {
	gate := newTestGovernanceGate([]string{"tenant-a", "tenant-b"}, []string{"", "env-prod", "env-dev"})
	consumerPolicy := NewDefaultConsumerAccessPolicy()
	svc := NewSecretReferenceService(store).
		WithClock(now).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy).
		WithTechnicalOwnerAuthorizer(newTestTechnicalOwnerAuthorizer())
	return svc, gate, consumerPolicy
}

func withTestConsumer(ctx context.Context, principal, tenant, env, product, action string, authEnvs ...string) context.Context {
	cc := AuthenticatedConsumerContext{
		PrincipalID:     principal,
		TenantID:        tenant,
		EnvironmentID:   env,
		ConsumerProduct: product,
		Action:          action,
	}
	if len(authEnvs) > 0 {
		cc.AuthorizedEnvironments = append([]string(nil), authEnvs...)
		cc.ExplicitAuthorizedEnvironments = true
	}
	return WithAuthenticatedConsumerContext(ctx, cc)
}

func TestAuthorizationSecretReferenceDeniedAndSoDStepUp(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	svc, _, _ := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })

	adminA := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-2*time.Minute), "stepup-a-1")
	adminB := NewAuthContext("admin-b", "tenant-a", PermSettingsSecretManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-1*time.Minute), "stepup-b-1")
	readerAlias := NewAuthContext("reader-1", "tenant-a", PermSettingsSecretReadMetadata).
		WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("viewer-0", "tenant-a")

	// Missing manage permission must deny registration.
	if _, err := svc.RegisterSecretReference(ctx, readerAlias, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", Purpose: "SIEM connector", SecretType: "api-token", OpaqueLocator: "vault-ref://tenant-a/siem-1",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("read-only caller must be denied registration, got %v", err)
	}

	// Offline mutation must fail closed (CAP-SET-009 §15).
	offlineAdmin := adminA
	offlineAdmin.Offline = true
	if _, err := svc.RegisterSecretReference(ctx, offlineAdmin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", Purpose: "SIEM connector", SecretType: "api-token", OpaqueLocator: "vault-ref://tenant-a/siem-1",
	}); !errors.Is(err, ErrOfflineMutationForbidden) {
		t.Fatalf("offline registration must fail closed, got %v", err)
	}

	// Register active Secret Reference cleanly.
	reg, err := svc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-1", Purpose: "EDR API reference",
		SecretType: "api-token", OpaqueLocator: "opaque-locator:edr-prod-01", AccessPolicyRef: "pol-edr-read",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
		InitialState: SecretRefStateActive, ExpiresAt: now.Add(24 * time.Hour), Reason: "initial registration",
	})
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if reg.Owner != CanonicalOwnerSettings || reg.Version != 1 || !strings.Contains(reg.String(), "value=***") {
		t.Fatalf("unexpected registered reference: %#v (%s)", reg, reg.String())
	}

	// Missing read permission must deny inspect & list & audit.
	if _, err := svc.InspectSecretReference(ctx, noPerm, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-1"}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected permission denied on inspect, got %v", err)
	}
	if _, err := svc.ListSecretReferences(ctx, noPerm, "tenant-a"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected permission denied on list, got %v", err)
	}
	if _, err := svc.ListAuditEvents(ctx, noPerm, "tenant-a", "sec-1"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected permission denied on list audit, got %v", err)
	}

	// Dual-namespace reader alias succeeds for Class 0 inspect & Class 1 deterministic validation (even offline!).
	offlineReader := readerAlias
	offlineReader.Offline = true
	proj, err := svc.InspectSecretReference(ctx, offlineReader, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-1"})
	if err != nil || proj.ValueExposed || proj.MaskedValue != MaskedSecretMarker || !proj.OfflineReadOnly {
		t.Fatalf("expected masked read-only inspection via alias, got proj=%#v err=%v", proj, err)
	}
	val, err := svc.ValidateSecretReference(ctx, offlineReader, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-1"})
	if err != nil || !val.Valid || !val.UsableForBinding || !val.DeterministicValidated || val.MutationExecuted {
		t.Fatalf("expected deterministic non-mutating validation, got %#v err=%v", val, err)
	}

	// Missing or stale step-up blocks sensitive rotation/revocation.
	noStepUp := NewAuthContext("admin-b", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-prod")
	if _, err := svc.TransitionSecretReference(ctx, noStepUp, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "scheduled rotation",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("missing step-up must block rotation, got %v", err)
	}
	staleStepUp := noStepUp.WithStepUp(now.Add(-20*time.Minute), "stepup-old")
	if _, err := svc.TransitionSecretReference(ctx, staleStepUp, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "scheduled rotation",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("expired step-up must block rotation, got %v", err)
	}
	futureStepUp := noStepUp.WithStepUp(now.Add(5*time.Minute), "stepup-future")
	if _, err := svc.TransitionSecretReference(ctx, futureStepUp, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "scheduled rotation",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("future step-up must block rotation, got %v", err)
	}

	// Start rotation succeeds with fresh step-up.
	rot, err := svc.TransitionSecretReference(ctx, adminA, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "begin rotation",
	})
	if err != nil || rot.State != SecretRefStateRotating || rot.ExternalRotationStatus != ExternalOpStatusPending {
		t.Fatalf("start rotation failed: %#v err=%v", rot, err)
	}

	// SoD forbids creator (admin-a) from completing rotation or revoking.
	if _, err := svc.TransitionSecretReference(ctx, adminA, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 2, TargetState: SecretRefStateActive, Reason: "self complete",
	}); !errors.Is(err, ErrSoDViolation) {
		t.Fatalf("SoD must block creator from completing rotation, got %v", err)
	}

	// Distinct reviewer (admin-b) with dual-namespace perm completes rotation.
	doneRot, err := svc.TransitionSecretReference(ctx, adminB, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-1", ExpectedVersion: 2, TargetState: SecretRefStateActive,
		NewOpaqueLocator: "opaque-locator:edr-prod-02", NewExpiresAt: now.Add(48 * time.Hour), Reason: "rotation reference updated",
	})
	if err != nil || doneRot.State != SecretRefStateActive || doneRot.Version != 3 || doneRot.ExternalRotationStatus != ExternalOpStatusUnknown {
		t.Fatalf("complete rotation failed: %#v err=%v", doneRot, err)
	}

	// OPEN-013 Class 2 governance gate denial blocks mutations fail-closed.
	gatedSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(stubGovernanceGate{allow: false, msg: "OPEN-013 policy denied"})
	if _, err := gatedSvc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-gated", Purpose: "gated", SecretType: "api-token", OpaqueLocator: "opaque-locator:x",
	}); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("OPEN-013 governance gate must fail closed, got %v", err)
	}
	errGatedSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(stubGovernanceGate{err: errors.New("policy down")})
	if _, err := errGatedSvc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-gated", Purpose: "gated", SecretType: "api-token", OpaqueLocator: "opaque-locator:x",
	}); !errors.Is(err, ErrGovernancePolicyBlocked) {
		t.Fatalf("governance gate error must fail closed, got %v", err)
	}

	// SoD/StepUp errors fail closed too.
	errSoDSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(stubSoDPolicy{err: errors.New("sod error")}).
		WithClass2GovernanceGate(newTestGovernanceGate([]string{"tenant-a"}, []string{"", "env-prod"}))
	if _, err := errSoDSvc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-sod", Purpose: "sod", SecretType: "api-token", OpaqueLocator: "opaque-locator:x",
	}); !errors.Is(err, ErrSoDViolation) {
		t.Fatalf("SoD error must fail closed, got %v", err)
	}
	errStepSvc := NewSecretReferenceService(NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(stubStepUpPolicy{err: errors.New("stepup error")}).
		WithClass2GovernanceGate(newTestGovernanceGate([]string{"tenant-a"}, []string{"", "env-prod"}))
	_, _ = errStepSvc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-st", Purpose: "st", SecretType: "api-token", OpaqueLocator: "opaque-locator:x", InitialState: SecretRefStateActive,
	})
	if _, err := errStepSvc.TransitionSecretReference(ctx, adminB, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-st", ExpectedVersion: 1, TargetState: SecretRefStateRevoked, Reason: "revoke",
	}); !errors.Is(err, ErrStepUpRequired) {
		t.Fatalf("step-up error must fail closed, got %v", err)
	}
}

func TestTenantIsolationSecretReferenceAndConsumerBoundary(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	svc, _, consumerPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "studio:invoke", "")
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "", "")

	adminA := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-a")
	adminB := NewAuthContext("admin-b", "tenant-b", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-b")

	// Wildcard and missing tenant/env rejected everywhere.
	for _, tc := range []struct {
		name string
		auth AuthContext
		tid  string
		env  string
		want error
	}{
		{"missing_tenant", NewAuthContext("admin-a", "", PermPlatformSettingsSecretRefManage), "", "", ErrMissingTenant},
		{"wildcard_tenant", NewAuthContext("admin-a", "*", PermPlatformSettingsSecretRefManage), "*", "", ErrWildcardScope},
		{"wildcard_target_tenant", adminA, "all", "", ErrWildcardScope},
		{"cross_tenant_register", adminB, "tenant-a", "env-prod", ErrCrossTenant},
		{"wildcard_env", adminA, "tenant-a", "*", ErrWildcardScope},
		{"cross_env_register", adminA, "tenant-a", "env-dev", ErrCrossEnvironment},
		{"bad_principal", NewAuthContext("bad/id", "tenant-a", PermPlatformSettingsSecretRefManage), "tenant-a", "", ErrPermissionDenied},
		{"bad_auth_env", NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-dev"), "tenant-a", "env-prod", ErrCrossEnvironment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.RegisterSecretReference(ctx, tc.auth, RegisterSecretReferenceRequest{
				TenantID: tc.tid, EnvironmentID: tc.env, RefID: "sec-x", Purpose: "test", SecretType: "api-token", OpaqueLocator: "opaque-locator:x",
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s: got %v want %v", tc.name, err, tc.want)
			}
		})
	}

	// Register tenant-a env-prod ref + tenant-a tenant-scoped ref (no env).
	_, err := svc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod", Purpose: "prod key",
		SecretType: "api-token", OpaqueLocator: "opaque-locator:prod", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"studio:invoke"}, InitialState: SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterSecretReference(ctx, adminA, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-tenant-wide", Purpose: "tenant wide key",
		SecretType: "oauth-ref", OpaqueLocator: "opaque-locator:wide", InitialState: SecretRefStateActive,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Tenant B cannot inspect or transition tenant A's secret reference.
	if _, err := svc.InspectSecretReference(ctx, adminB, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-prod"}); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant inspect must fail: %v", err)
	}
	if _, err := svc.InspectSecretReference(ctx, adminB, InspectSecretReferenceRequest{TenantID: "tenant-b", RefID: "sec-prod"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign lookup under own tenant must return NotFound: %v", err)
	}

	// Caller in tenant-a but env-dev cannot inspect env-prod reference (uniform ErrNotFound per SET-07), but CAN see tenant-wide ref in List.
	adminADev := NewAuthContext("admin-a-dev", "tenant-a", PermPlatformSettingsSecretRefRead).WithEnvironment("env-dev", "env-dev")
	if _, err := svc.InspectSecretReference(ctx, adminADev, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-prod"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env inspect must fail uniformly with ErrNotFound (SET-07): %v", err)
	}
	listDev, err := svc.ListSecretReferences(ctx, adminADev, "tenant-a")
	if err != nil || len(listDev) != 1 || listDev[0].Reference.RefID != "sec-tenant-wide" {
		t.Fatalf("expected only tenant-wide ref visible in env-dev, got %#v err=%v", listDev, err)
	}

	// Consumer boundary verification (CAP-SET-009 -> CAP-STD-004, server-authenticated context required per SET-06).
	consumerCtx := withTestConsumer(ctx, "user-1", "tenant-a", "env-prod", "cmdr-studio", "")
	okRes, err := svc.ResolveSecretReferenceForConsumer(consumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "user-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token", RequiredScope: "studio:invoke",
	})
	if err != nil || !okRes.Exists || !okRes.Authorized || okRes.Revoked || okRes.Expired || okRes.MaskedValue != MaskedSecretMarker {
		t.Fatalf("expected authorized consumer resolution, got %#v err=%v", okRes, err)
	}

	// Negative consumer checks: unauthenticated ctx, cross-tenant, cross-env, wildcard, wrong consumer, wrong type, wrong scope, missing.
	for _, tc := range []struct {
		name string
		cctx context.Context
		req  ConsumerSecretCheckRequest
	}{
		{"unauthenticated_ctx", ctx, ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "user-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod", ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token", RequiredScope: "studio:invoke"}},
		{"cross_tenant", withTestConsumer(ctx, "u", "tenant-b", "env-prod", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", CallerPrincipalID: "u", CallerTenantID: "tenant-b", ConsumerProduct: "cmdr-studio"}},
		{"wildcard_tenant", withTestConsumer(ctx, "u", "*", "", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "*", CallerPrincipalID: "u", CallerTenantID: "*", ConsumerProduct: "cmdr-studio"}},
		{"cross_env", withTestConsumer(ctx, "u", "tenant-a", "env-dev", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-dev", CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-dev", ConsumerProduct: "cmdr-studio"}},
		{"mismatched_caller_env", withTestConsumer(ctx, "u", "tenant-a", "env-dev", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-dev", ConsumerProduct: "cmdr-studio"}},
		{"unauthorized_consumer", withTestConsumer(ctx, "u", "tenant-a", "env-prod", "other-product", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod", ConsumerProduct: "other-product"}},
		{"wrong_type", withTestConsumer(ctx, "u", "tenant-a", "env-prod", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod", ConsumerProduct: "cmdr-studio", ExpectedSecretType: "ssh-key"}},
		{"wrong_scope", withTestConsumer(ctx, "u", "tenant-a", "env-prod", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod", ConsumerProduct: "cmdr-studio", RequiredScope: "admin:all"}},
		{"missing_ref", withTestConsumer(ctx, "u", "tenant-a", "env-prod", "cmdr-studio", ""), ConsumerSecretCheckRequest{RefID: "sec-missing", TenantID: "tenant-a", CallerPrincipalID: "u", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio"}},
	} {
		t.Run("consumer_"+tc.name, func(t *testing.T) {
			res, err := svc.ResolveSecretReferenceForConsumer(tc.cctx, tc.req)
			if err != nil || res.Authorized {
				t.Fatalf("%s: expected fail-closed consumer denial, got %#v err=%v", tc.name, res, err)
			}
		})
	}

	// Expiry auto-blocks consumer even before explicit state transition.
	now = now.Add(2 * time.Hour)
	expRes, err := svc.ResolveSecretReferenceForConsumer(consumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "user-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", RequiredScope: "studio:invoke",
	})
	if err != nil || expRes.Authorized || !expRes.Expired || expRes.EffectiveState != SecretRefStateExpired {
		t.Fatalf("expired secret reference must fail closed for consumer, got %#v err=%v", expRes, err)
	}
}

func TestSecretReferenceLifecycleExternalHandoffAndAudit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	svc, _, consumerPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "", "cmdr-studio", "", "", "")
	admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-1")
	adminReviewer := NewAuthContext("admin-2", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-2")

	// Reject raw secret material in registration fields (constructed dynamically to avoid static scanner hits).
	rawSamples := []string{
		"Bearer " + "syntheticTokenValue123456",
		"https://svc:" + "syntheticPass99@vault.local/k",
		"gh" + "p_syntheticSecret1234567890",
		"password=" + "syntheticPass123",
		"-----BEGIN " + "PRIVATE KEY-----\nMIIB",
	}
	for i, sample := range rawSamples {
		if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
			TenantID: "tenant-a", RefID: "sec-raw", Purpose: "test", SecretType: "api-token", OpaqueLocator: sample,
		}); !errors.Is(err, ErrRawSecretRejected) {
			t.Fatalf("sample %d must be rejected with ErrRawSecretRejected, got %v", i, err)
		}
	}

	// Pending ref is NOT authorized for consumer until activated.
	ref, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-life", Purpose: "SIEM integration", SecretType: "api-token",
		OpaqueLocator: "opaque:siem-1", AllowedConsumers: []string{"cmdr-studio"},
	})
	if err != nil || ref.State != SecretRefStatePending {
		t.Fatalf("expected pending state, got %#v err=%v", ref, err)
	}
	lifeConsumerCtx := withTestConsumer(ctx, "u", "tenant-a", "", "cmdr-studio", "")
	pendCheck, _ := svc.ResolveSecretReferenceForConsumer(lifeConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-life", TenantID: "tenant-a", CallerPrincipalID: "u", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
	})
	if pendCheck.Authorized {
		t.Fatalf("pending secret reference must not authorize consumer: %#v", pendCheck)
	}

	// Activate pending -> active.
	ref, err = svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 1, TargetState: SecretRefStateActive, Reason: "activated after verification",
	})
	if err != nil || ref.State != SecretRefStateActive || ref.Version != 2 {
		t.Fatalf("activation failed: %#v err=%v", ref, err)
	}

	// Stale version fails CAS with ErrVersionConflict.
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "stale",
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}

	// External handoff without canonical technical owner explicitly blocks (CAP-SET-009 §25).
	blockedHandoff, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", RefID: "sec-life", Operation: "rotate-underlying-secret", Reason: "rotate external credential",
	})
	if !errors.Is(err, ErrExternalOwnerUnassigned) || blockedHandoff == nil || blockedHandoff.Status != "blocked-no-canonical-owner" || blockedHandoff.ExecutedBySettings {
		t.Fatalf("expected blocked-no-canonical-owner handoff, got %#v err=%v", blockedHandoff, err)
	}

	// External handoff WITH canonical technical owner prepares opaque handoff (ExecutedBySettings=false).
	okHandoff, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", RefID: "sec-life", Operation: "rotate-underlying-secret",
		TargetTechnicalOwner: "security-credential-owner", Constraints: []string{"no-plaintext-export"}, Reason: "quarterly rotation",
	})
	if err != nil || okHandoff.Status != "handoff-prepared" || okHandoff.ExecutedBySettings || okHandoff.OwnershipRetainedBy != CanonicalOwnerSettings {
		t.Fatalf("expected handoff-prepared, got %#v err=%v", okHandoff, err)
	}

	// Record real observed external outcome (rejects raw secrets in summary!).
	if _, err := svc.RecordObservedExternalOutcome(ctx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 2, HandoffID: okHandoff.HandoffID,
		TechnicalOwner: "security-credential-owner", Operation: "rotate-underlying-secret",
		Result: "success", Summary: "token=" + "syntheticLeakedValue999", ObservedAt: now,
	}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in outcome summary must be rejected, got %v", err)
	}
	ownerCtx := withTestTechnicalOwner(ctx, "security-credential-owner", "tenant-a", "", "rotate-underlying-secret")
	ref, err = svc.RecordObservedExternalOutcome(ownerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 2, HandoffID: okHandoff.HandoffID,
		TechnicalOwner: "security-credential-owner", Operation: "rotate-underlying-secret",
		Result: "success", Summary: "external credential rotated by security owner", ObservedAt: now,
	})
	if err != nil || ref.ExternalRotationStatus != ExternalOpStatusObservedSuccess || ref.LastObservedExternalOutcome == nil {
		t.Fatalf("observed external outcome failed: %#v err=%v", ref, err)
	}

	// Revoke reference (distinct reviewer for SoD) -> terminal state; external revocation stays unknown until observed!
	ref, err = svc.TransitionSecretReference(ctx, adminReviewer, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 3, TargetState: SecretRefStateRevoked, Reason: "decommissioned",
	})
	if err != nil || ref.State != SecretRefStateRevoked || ref.ExternalRevocationStatus != ExternalOpStatusUnknown {
		t.Fatalf("revocation failed: %#v err=%v", ref, err)
	}
	// Cannot reactivate or rotate a revoked reference!
	if _, err := svc.TransitionSecretReference(ctx, adminReviewer, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-life", ExpectedVersion: 4, TargetState: SecretRefStateActive, Reason: "re-enable",
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("revoked must be terminal, got %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, adminReviewer, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", RefID: "sec-life", Operation: "rotate-underlying-secret",
		TargetTechnicalOwner: "security-credential-owner", Reason: "rotate revoked",
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("cannot prepare rotation handoff for revoked reference, got %v", err)
	}
	// Consumer check reports Revoked=true, Authorized=false.
	revCheck, _ := svc.ResolveSecretReferenceForConsumer(lifeConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-life", TenantID: "tenant-a", CallerPrincipalID: "u", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
	})
	if revCheck.Authorized || !revCheck.Revoked {
		t.Fatalf("revoked reference must block consumer, got %#v", revCheck)
	}

	// Immutable audit trail captured all allowed and denied operations with zero secret leakage.
	events, err := svc.ListAuditEvents(ctx, admin, "tenant-a", "sec-life")
	if err != nil || len(events) < 5 {
		t.Fatalf("expected immutable audit trail, got len=%d err=%v", len(events), err)
	}
}

func TestFileSecretReferenceStoreDurabilityAndLimits(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "secret-refs.json")

	store, err := NewFileSecretReferenceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	svc, _, _ := newTestConfiguredSecretService(store, func() time.Time { return now })
	admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-dur")

	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-durable", Purpose: "durable ref", SecretType: "api-token",
		OpaqueLocator: "opaque:durable-1", InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-durable", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "rotate",
	}); err != nil {
		t.Fatal(err)
	}

	// Reopen from disk and verify exact state, version, and immutable audit trail persisted.
	reopened, err := NewFileSecretReferenceStore(storePath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	svc2, _, _ := newTestConfiguredSecretService(reopened, func() time.Time { return now })
	proj, err := svc2.InspectSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-durable"})
	if err != nil || proj.Reference.Version != 2 || proj.EffectiveState != SecretRefStateRotating {
		t.Fatalf("durable reload mismatch: %#v err=%v", proj, err)
	}
	aud, err := svc2.ListAuditEvents(ctx, admin, "tenant-a", "sec-durable")
	if err != nil || len(aud) != 2 {
		t.Fatalf("expected 2 persisted audit events, got %d err=%v", len(aud), err)
	}

	// Pre-write snapshot size limit prevents bricking store on reopen.
	reopened.maxSnapshotBytes = 64
	if _, err := svc2.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-too-big", Purpose: "exceeds limit", SecretType: "api-token", OpaqueLocator: "opaque:big",
	}); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("expected ErrSnapshotTooLarge on oversized write, got %v", err)
	}

	// Corrupt snapshot file fails closed on reopen.
	corruptPath := filepath.Join(tmp, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSecretReferenceStore(corruptPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("expected ErrCorruptSnapshot, got %v", err)
	}
}

func TestSecretReferenceConcurrencyRace(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	svc, _, consumerPolicy := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "", "cmdr-studio", "", "", "")
	admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-race")
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-race", Purpose: "race", SecretType: "api-token",
		OpaqueLocator: "opaque:race", AllowedConsumers: []string{"cmdr-studio"}, InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}

	raceConsumerCtx := withTestConsumer(ctx, "u", "tenant-a", "", "cmdr-studio", "")
	var wg sync.WaitGroup
	var wins int
	var mu sync.Mutex
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
				TenantID: "tenant-a", RefID: "sec-race", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "concurrent rotate",
			})
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
			_, _ = svc.ResolveSecretReferenceForConsumer(raceConsumerCtx, ConsumerSecretCheckRequest{
				RefID: "sec-race", TenantID: "tenant-a", CallerPrincipalID: "u", CallerTenantID: "tenant-a", ConsumerProduct: "cmdr-studio",
			})
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("optimistic CAS must permit exactly 1 concurrent writer, got %d", wins)
	}
}

func TestSecretReferenceEdgeCasesAndStoreCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)

	// Default nil store constructors & helper edge cases.
	svc, _, _ := newTestConfiguredSecretService(nil, func() time.Time { return now })
	if (*SecretReference)(nil).Clone() != nil {
		t.Fatal("nil clone must return nil")
	}
	if SecretReferenceState("bogus").IsValid() {
		t.Fatal("bogus state must be invalid")
	}
	if (AuthContext{}).HasPermission(PermPlatformSettingsSecretRefRead) {
		t.Fatal("empty permissions must return false")
	}
	aliasAuth := NewAuthContext("u", "tenant-a", PermPlatformSettingsSecretRefRead, PermSettingsSecretManage)
	if !aliasAuth.HasPermission(PermSettingsSecretReadMetadata) || !aliasAuth.HasPermission(PermPlatformSettingsSecretRefManage) || aliasAuth.HasPermission("unknown.perm") {
		t.Fatal("permission alias resolution mismatch")
	}
	if !validSafeText("clean text") || validSafeText("bad\x00ctrl") || validSafeText("bad\u200bzero-width") {
		t.Fatal("validSafeText check failed")
	}
	if validIdentifier("") || validIdentifier(" bad") || validIdentifier("a..b") || validIdentifier("a/b") || validIdentifier("a\u200bb") {
		t.Fatal("validIdentifier check failed")
	}
	if ok, _, _ := (CreatorDistinctSoDPolicy{}).CheckSeparationOfDuties(ctx, SoDCheckRequest{}); ok {
		t.Fatal("blank actor SoD must deny")
	}
	if ok, _, _ := (DefaultStepUpPolicy{}).VerifyStepUp(ctx, StepUpCheckRequest{StepUpVerified: true, StepUpEvidenceRef: "e", StepUpVerifiedAt: now, Now: now}); !ok {
		t.Fatal("fresh default step-up must allow")
	}
	if err := validateCallerScope(NewAuthContext("u", "tenant-a").WithEnvironment("env-prod"), "tenant-a", "env-dev"); !errors.Is(err, ErrCrossEnvironment) {
		t.Fatalf("expected ErrCrossEnvironment, got %v", err)
	}
	if err := validateCallerScope(NewAuthContext("u", "tenant-a"), "tenant-a", "env-prod"); !errors.Is(err, ErrCrossEnvironment) {
		t.Fatalf("caller without env must not access env-scoped target, got %v", err)
	}
	badEnvAuth := NewAuthContext("u", "tenant-a")
	badEnvAuth.AuthorizedEnvironments = []string{"*"}
	if err := validateCallerScope(badEnvAuth, "tenant-a", ""); !errors.Is(err, ErrWildcardScope) {
		t.Fatalf("wildcard authorized_environments must fail, got %v", err)
	}
	badEnvAuth2 := NewAuthContext("u", "tenant-a")
	badEnvAuth2.AuthorizedEnvironments = []string{"bad/env"}
	if err := validateCallerScope(badEnvAuth2, "tenant-a", ""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("invalid authorized_environments must fail, got %v", err)
	}
	badActiveEnv := NewAuthContext("u", "tenant-a").WithEnvironment("bad/env")
	if err := validateCallerScope(badActiveEnv, "tenant-a", ""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("invalid active env must fail, got %v", err)
	}
	badTargetEnv := NewAuthContext("u", "tenant-a").WithEnvironment("env-prod")
	if err := validateCallerScope(badTargetEnv, "tenant-a", "bad/env"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("invalid target env must fail, got %v", err)
	}
	if err := validateCallerScope(NewAuthContext("u", "bad/tenant"), "bad/tenant", ""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("invalid tenant must fail, got %v", err)
	}
	crossATS := NewAuthContext("u", "tenant-a")
	crossATS.AuthorizedTenants = []string{"tenant-b"}
	if err := validateCallerScope(crossATS, "tenant-a", ""); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("tenant outside AuthorizedTenants must fail, got %v", err)
	}

	admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-edge-1")
	adminRev := NewAuthContext("admin-2", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-edge-2")
	// Registration input error matrix.
	for _, tc := range []struct {
		name string
		req  RegisterSecretReferenceRequest
		want error
	}{
		{"bad_ref", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "bad/id", Purpose: "p", SecretType: "api", OpaqueLocator: "loc"}, ErrInvalidIdentifier},
		{"bad_type", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "bad/type", OpaqueLocator: "loc"}, ErrInvalidIdentifier},
		{"empty_loc", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: ""}, ErrInvalidIdentifier},
		{"empty_purpose", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "", SecretType: "api", OpaqueLocator: "loc"}, ErrInvalidIdentifier},
		{"raw_purpose", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "password=" + "syntheticPass99", SecretType: "api", OpaqueLocator: "loc"}, ErrRawSecretRejected},
		{"bad_policy", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", AccessPolicyRef: "bad\x00pol"}, ErrInvalidIdentifier},
		{"raw_policy", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", AccessPolicyRef: "token=" + "syntheticTok99"}, ErrRawSecretRejected},
		{"bad_reason", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", Reason: "bad\x00r"}, ErrInvalidIdentifier},
		{"raw_reason", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", Reason: "Bearer " + "syntheticTok99"}, ErrRawSecretRejected},
		{"bad_consumer", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", AllowedConsumers: []string{"bad/c"}}, ErrInvalidIdentifier},
		{"bad_scope", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", AllowedScopes: []string{"bad/s"}}, ErrInvalidIdentifier},
		{"bad_init_state", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", InitialState: SecretRefStateRevoked}, ErrInvalidState},
		{"past_expiry", RegisterSecretReferenceRequest{TenantID: "tenant-a", RefID: "r1", Purpose: "p", SecretType: "api", OpaqueLocator: "loc", ExpiresAt: now.Add(-time.Minute)}, ErrInvalidTimestamp},
	} {
		t.Run("reg_"+tc.name, func(t *testing.T) {
			if _, err := svc.RegisterSecretReference(ctx, admin, tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("reg_%s: got %v want %v", tc.name, err, tc.want)
			}
		})
	}

	// Register pending, validate across pending/rotating/expired/revoked states, exercise duplicate register & explicit correlation.
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", Purpose: "all states", SecretType: "api",
		OpaqueLocator: "loc:1", CorrelationID: "corr-explicit-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", Purpose: "dup", SecretType: "api", OpaqueLocator: "loc:1",
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate registration must fail with ErrAlreadyExists, got %v", err)
	}
	if v, err := svc.ValidateSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all"}); err != nil || v.UsableForBinding {
		t.Fatalf("pending validate must not be usable, got %#v err=%v", v, err)
	}
	// Transition pending -> expired -> rotating -> revoked + test ValidateSecretReference at each stage.
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", ExpectedVersion: 1, TargetState: SecretRefStateExpired, Reason: "expired",
	}); err != nil {
		t.Fatal(err)
	}
	if v, err := svc.ValidateSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all"}); err != nil || v.UsableForBinding || !v.IsExpired {
		t.Fatalf("expired validate mismatch: %#v err=%v", v, err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", ExpectedVersion: 2, TargetState: SecretRefStateRotating, Reason: "rotating after expiry",
	}); err != nil {
		t.Fatal(err)
	}
	if v, err := svc.ValidateSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all"}); err != nil || !v.UsableForBinding || v.Valid {
		t.Fatalf("rotating validate should be usable with advisory issue, got %#v err=%v", v, err)
	}
	if _, err := svc.TransitionSecretReference(ctx, adminRev, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", ExpectedVersion: 3, TargetState: SecretRefStateRevoked, Reason: "revoked",
	}); err != nil {
		t.Fatal(err)
	}
	if v, err := svc.ValidateSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all"}); err != nil || v.UsableForBinding {
		t.Fatalf("revoked validate must not be usable, got %#v err=%v", v, err)
	}

	// Transition, Handoff, Outcome, Inspect, ListAudit negative validation checks.
	if _, err := svc.InspectSecretReference(ctx, admin, InspectSecretReferenceRequest{TenantID: "tenant-a", RefID: "bad/id"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad inspect ref_id: %v", err)
	}
	if _, err := svc.ListAuditEvents(ctx, admin, "tenant-a", "bad/id"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad audit ref_id: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "bad/id", ExpectedVersion: 1, TargetState: SecretRefStateActive, Reason: "r"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad transition ref_id: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 1, TargetState: "bogus", Reason: "r"}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad transition state: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 0, TargetState: SecretRefStateActive, Reason: "r"}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("zero expected_version: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 4, TargetState: SecretRefStateActive, Reason: "password=" + "syntheticPass99"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in transition reason: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 4, TargetState: SecretRefStateActive, Reason: "ok", NewOpaqueLocator: "Bearer " + "syntheticTok99"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in new_opaque_locator: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-missing", ExpectedVersion: 1, TargetState: SecretRefStateActive, Reason: "ok"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ref transition: %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{TenantID: "tenant-a", RefID: "sec-all", Operation: "bad-op", Reason: "ok"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad external op: %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{TenantID: "tenant-a", RefID: "sec-all", Operation: "revoke-underlying-credential", Reason: "token=" + "syntheticTok99"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in handoff reason: %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{TenantID: "tenant-a", RefID: "sec-all", Operation: "revoke-underlying-credential", Constraints: []string{"password=" + "syntheticPass99"}, Reason: "ok"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in handoff constraints: %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{TenantID: "tenant-a", RefID: "sec-all", Operation: "revoke-underlying-credential", TargetTechnicalOwner: "bad/owner", Reason: "ok"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad handoff owner: %v", err)
	}
	revokeHandoff, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", RefID: "sec-all", Operation: "revoke-underlying-credential",
		TargetTechnicalOwner: "sec-owner", Reason: "revoke credential",
	})
	if err != nil {
		t.Fatalf("prepare revoke handoff failed: %v", err)
	}
	revokeOwnerCtx := withTestTechnicalOwner(ctx, "sec-owner", "tenant-a", "env-prod", "revoke-underlying-credential")
	if _, err := svc.RecordObservedExternalOutcome(revokeOwnerCtx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 4, HandoffID: revokeHandoff.HandoffID, TechnicalOwner: "sec-owner", Operation: "revoke-underlying-credential", Result: "error", Summary: "provider timeout", ObservedAt: now}); err != nil {
		t.Fatalf("expected observed error outcome to succeed, got %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(revokeOwnerCtx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 5, HandoffID: revokeHandoff.HandoffID, TechnicalOwner: "sec-owner", Operation: "bad-op", Result: "error", Summary: "x", ObservedAt: now}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad outcome op: %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(revokeOwnerCtx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 5, HandoffID: revokeHandoff.HandoffID, TechnicalOwner: "sec-owner", Operation: "revoke-underlying-credential", Result: "maybe", Summary: "x", ObservedAt: now}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad outcome result: %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(revokeOwnerCtx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 5, HandoffID: revokeHandoff.HandoffID, TechnicalOwner: "sec-owner", Operation: "revoke-underlying-credential", Result: "error", Summary: "x", ObservedAt: now.Add(5 * time.Minute)}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("future outcome timestamp: %v", err)
	}
	revokeHandoff2, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", RefID: "sec-all", Operation: "revoke-underlying-credential",
		TargetTechnicalOwner: "sec-owner", Reason: "revoke credential retry",
	})
	if err != nil {
		t.Fatalf("prepare second revoke handoff failed: %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(revokeOwnerCtx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-all", ExpectedVersion: 99, HandoffID: revokeHandoff2.HandoffID, TechnicalOwner: "sec-owner", Operation: "revoke-underlying-credential", Result: "error", Summary: "x", ObservedAt: now}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale outcome version: %v", err)
	}

	// Consumer cancelled context & malformed requests.
	if _, err := svc.ResolveSecretReferenceForConsumer(canceledCtx, ConsumerSecretCheckRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if r, _ := svc.ResolveSecretReferenceForConsumer(ctx, ConsumerSecretCheckRequest{RefID: "bad/id", CallerPrincipalID: "u", ConsumerProduct: "s"}); r.Authorized {
		t.Fatal("invalid consumer ref must fail closed")
	}
	if r, _ := svc.ResolveSecretReferenceForConsumer(ctx, ConsumerSecretCheckRequest{RefID: "r", TenantID: "", CallerTenantID: "", CallerPrincipalID: "u", ConsumerProduct: "s"}); r.Authorized {
		t.Fatal("missing consumer tenant must fail closed")
	}
	if r, _ := svc.ResolveSecretReferenceForConsumer(ctx, ConsumerSecretCheckRequest{RefID: "r", TenantID: "tenant-a", CallerTenantID: "tenant-a", EnvironmentID: "*", CallerPrincipalID: "u", ConsumerProduct: "s"}); r.Authorized {
		t.Fatal("wildcard consumer env must fail closed")
	}

	// Exercise InMemory & File store List, canceled context, missing CAS, corrupt snapshots.
	mem := NewInMemorySecretReferenceStore()
	if err := mem.Create(canceledCtx, &SecretReference{}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled create")
	}
	if _, err := mem.Get(canceledCtx, "t", "r"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled get")
	}
	if _, err := mem.List(canceledCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled list")
	}
	if err := mem.CompareAndSwap(ctx, 1, &SecretReference{TenantID: "tenant-a", RefID: "missing", State: SecretRefStateActive, Version: 2}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on CAS missing, got %v", err)
	}
	if err := mem.AppendAudit(canceledCtx, AdministrativeAuditEvent{}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled append audit")
	}
	if _, err := mem.ListAudit(canceledCtx, "t", ""); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled list audit")
	}

	tmp := t.TempDir()
	if _, err := NewFileSecretReferenceStore(""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("empty path must fail")
	}
	fs, err := NewFileSecretReferenceStore(filepath.Join(tmp, "list-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = fs.Create(ctx, &SecretReference{TenantID: "tenant-a", RefID: "r2", State: SecretRefStateActive, Version: 1})
	_ = fs.Create(ctx, &SecretReference{TenantID: "tenant-a", RefID: "r1", State: SecretRefStateActive, Version: 1})
	listed, err := fs.List(ctx, "tenant-a")
	if err != nil || len(listed) != 2 || listed[0].RefID != "r1" {
		t.Fatalf("file store list mismatch: %#v err=%v", listed, err)
	}
	if err := fs.CompareAndSwap(ctx, 99, &SecretReference{TenantID: "tenant-a", RefID: "r1", State: SecretRefStateActive, Version: 2}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected version conflict, got %v", err)
	}
	if err := fs.CompareAndSwap(ctx, 1, &SecretReference{TenantID: "tenant-a", RefID: "missing", State: SecretRefStateActive, Version: 2}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	if _, err := fs.List(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled file list")
	}
	dupSnapPath := filepath.Join(tmp, "dup.json")
	if err := os.WriteFile(dupSnapPath, []byte(`{"schema_version":1,"references":[{"tenant_id":"tenant-a","ref_id":"r1","state":"active"},{"tenant_id":"tenant-a","ref_id":"r1","state":"active"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSecretReferenceStore(dupSnapPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("duplicate snapshot entries must fail, got %v", err)
	}
	badSchemaPath := filepath.Join(tmp, "bad-schema.json")
	if err := os.WriteFile(badSchemaPath, []byte(`{"schema_version":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSecretReferenceStore(badSchemaPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("bad schema must fail, got %v", err)
	}
	// Truncated 0-byte snapshot file fails closed with ErrCorruptSnapshot (P3-3).
	emptySnap := filepath.Join(tmp, "empty.json")
	if err := os.WriteFile(emptySnap, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSecretReferenceStore(emptySnap); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("truncated empty snapshot file must fail closed with ErrCorruptSnapshot, got %v", err)
	}
	fileAsDir := filepath.Join(tmp, "regular-file")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshotFileAtomic(filepath.Join(fileAsDir, "sub", "s.json"), []byte("{}"), 1024); err == nil {
		t.Fatal("expected MkdirAll failure when parent is regular file")
	}
	nonEmptyDir := filepath.Join(tmp, "dir-target")
	_ = os.MkdirAll(filepath.Join(nonEmptyDir, "child"), 0o750)
	if err := writeSnapshotFileAtomic(nonEmptyDir, []byte("{}"), 1024); err == nil {
		t.Fatal("expected Rename failure onto non-empty directory")
	}
	// Exercise remaining service/store guard branches for >92% security-critical coverage.
	readerOnly := NewAuthContext("r1", "tenant-a", PermPlatformSettingsSecretRefRead).WithEnvironment("env-prod", "env-prod")
	if _, err := svc.TransitionSecretReference(ctx, readerOnly, TransitionSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-all", ExpectedVersion: 4, TargetState: SecretRefStateRevoked, Reason: "no perm"}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("reader must not transition: %v", err)
	}
	if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-x2", Purpose: "p", SecretType: "api", OpaqueLocator: "loc:2", InitialState: SecretRefStateActive}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-x2", ExpectedVersion: 1, TargetState: SecretRefStateActive, Reason: "same state"}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("same-state transition must fail: %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, admin, TransitionSecretReferenceRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-x2", ExpectedVersion: 1, TargetState: SecretRefStateRotating, NewExpiresAt: now.Add(-time.Minute), Reason: "past expiry"}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("past new_expires_at must fail: %v", err)
	}
	devAdmin := NewAuthContext("admin-dev", "tenant-a", PermPlatformSettingsSecretRefManage).WithEnvironment("env-dev", "env-dev").WithStepUp(now.Add(-time.Minute), "su-dev")
	if _, err := svc.TransitionSecretReference(ctx, devAdmin, TransitionSecretReferenceRequest{TenantID: "tenant-a", RefID: "sec-x2", ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "cross env"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env transition must fail uniformly with ErrNotFound (SET-07): %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, devAdmin, ExternalOperationHandoffRequest{TenantID: "tenant-a", RefID: "sec-x2", Operation: "rotate-underlying-secret", Reason: "cross env"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env handoff must fail uniformly with ErrNotFound (SET-07): %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, readerOnly, ExternalOperationHandoffRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-x2", Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", Reason: "no perm"}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("reader handoff must fail: %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-missing", Operation: "rotate-underlying-secret", Reason: "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ref handoff must fail: %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, devAdmin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", RefID: "sec-x2", ExpectedVersion: 1, HandoffID: "h1", TechnicalOwner: "owner", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env outcome must fail uniformly with ErrNotFound (SET-07): %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, readerOnly, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-x2", ExpectedVersion: 1, HandoffID: "h1", TechnicalOwner: "owner", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("reader outcome must fail: %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, admin, RecordObservedExternalOutcomeRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-missing", ExpectedVersion: 1, HandoffID: "h1", TechnicalOwner: "owner", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing outcome must fail: %v", err)
	}
	if _, err := svc.ListSecretReferences(ctx, devAdmin, "tenant-b"); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant list must fail: %v", err)
	}
	if _, err := svc.ListAuditEvents(ctx, devAdmin, "tenant-b", ""); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant audit list must fail: %v", err)
	}
	depSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	depAdmin := NewAuthContext("da", "tenant-a", PermPlatformSettingsModelProviderManage).WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, depAdmin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "dp1", Kind: DependencyKindProvider, DisplayName: "P1", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "src", EvidenceRef: "ev"})
	if _, err := depSvc.ListProjections(ctx, NewAuthContext("no", "tenant-a"), "tenant-a", "", "cmdr-studio", ""); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("no-perm list projections must fail: %v", err)
	}
	if _, err := depSvc.ListProjections(ctx, NewAuthContext("tb", "tenant-b", PermSettingsHealthRead), "tenant-a", "", "cmdr-studio", ""); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant list projections must fail: %v", err)
	}
	unauthList, err := depSvc.ListProjections(ctx, NewAuthContext("r", "tenant-a", PermSettingsHealthRead).WithEnvironment("env-prod", "env-prod"), "tenant-a", "env-prod", "foreign-prod", "")
	if err != nil || len(unauthList) != 1 || unauthList[0].HealthState != DependencyStateUnauthorized {
		t.Fatalf("expected unauthorized state in ListProjections, got %#v err=%v", unauthList, err)
	}
	devList, err := depSvc.ListProjections(ctx, NewAuthContext("r", "tenant-a", PermSettingsHealthRead).WithEnvironment("env-dev", "env-dev"), "tenant-a", "env-dev", "cmdr-studio", "")
	if err != nil || len(devList) != 0 {
		t.Fatalf("cross-env item must be hidden in ListProjections, got %#v err=%v", devList, err)
	}
}

func TestL2Round1SecretReferenceSecurityRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 21, 0, 0, 0, time.UTC)

	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "l2-secret-refs.json")
	fileStore, err := NewFileSecretReferenceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	svc, _, consumerPolicy := newTestConfiguredSecretService(fileStore, func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", "cmdr-studio", "", "siem:read", "")

	adminProd := NewAuthContext("admin-prod", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-prod-1")
	adminProdB := NewAuthContext("admin-prod-b", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-prod-2")
	adminMulti := NewAuthContext("admin-multi", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("", "env-prod", "env-dev").
		WithStepUp(now.Add(-time.Minute), "su-multi-1")
	devReader := NewAuthContext("dev-reader", "tenant-a", PermPlatformSettingsSecretRefRead).
		WithEnvironment("env-dev", "env-dev")
	noPerm := NewAuthContext("zero-perm", "tenant-a").WithEnvironment("env-prod", "env-prod")

	// P0-1: Raw secrets in identifiers, JSON-quoted fields, Authorization: Token/ApiKey/Digest, secret=, and denied audits must be rejected & redacted.
	rawTok := "gh" + "p_syntheticSecret1234567890"
	rawJSON := `{"` + `pass` + `word": "syntheticJsonSecret99"}`
	rawAuthHdr := "Authori" + "zation: ApiKey syntheticHeaderKey999"
	rawSecretEq := "sec" + "ret=syntheticInlineVal999"
	rawPEM := "-----BEGIN " + "PRIVATE KEY-----"
	for _, sample := range []string{rawTok, rawJSON, rawAuthHdr, rawSecretEq, rawPEM} {
		if !containsRawSecretMaterial(sample) {
			t.Fatalf("P0-1: containsRawSecretMaterial failed to detect %q", sample)
		}
	}
	if _, err := svc.RegisterSecretReference(ctx, adminProd, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: rawTok,
		Purpose: "test", SecretType: "api-token", OpaqueLocator: "opaque:1",
	}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("P0-1: raw token in RefID must return ErrRawSecretRejected, got %v", err)
	}
	if _, err := svc.RegisterSecretReference(ctx, adminProd, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok-p0",
		Purpose: "test", SecretType: "api-token", OpaqueLocator: "opaque:1",
		CorrelationID: rawTok,
	}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("P0-1: raw token in CorrelationID must return ErrRawSecretRejected, got %v", err)
	}
	if _, err := svc.RegisterSecretReference(ctx, adminProd, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-ok-p0",
		Purpose: rawJSON, SecretType: "api-token", OpaqueLocator: "opaque:1",
	}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("P0-1: JSON-quoted secret in Purpose must return ErrRawSecretRejected, got %v", err)
	}
	// Verify disk snapshot contains ZERO raw secret strings after denied registrations!
	diskBytes, readErr := os.ReadFile(storePath)
	if readErr != nil {
		t.Fatalf("expected denied audit written to disk: %v", readErr)
	}
	for _, needle := range []string{rawTok, "syntheticJsonSecret99"} {
		if strings.Contains(string(diskBytes), needle) {
			t.Fatalf("P0-1: raw secret leaked into persisted snapshot on disk!")
		}
	}

	// Register an env-prod active ref and an env-prod pending ref that expires shortly.
	if _, err := svc.RegisterSecretReference(ctx, adminProd, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-1",
		Purpose: "Prod SIEM secret", SecretType: "api-token", OpaqueLocator: "opaque:prod-1",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"siem:read"},
		InitialState: SecretRefStateActive, ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterSecretReference(ctx, adminProd, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		Purpose: "Expiring pending secret", SecretType: "api-token", OpaqueLocator: "opaque:prod-pend",
		AllowedConsumers: []string{"cmdr-studio"}, InitialState: SecretRefStatePending,
		ExpiresAt: now.Add(30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// P1-1: Zero-perm / offline caller must get ErrPermissionDenied / ErrOfflineMutationForbidden BEFORE store existence/env/revoked oracles!
	if _, err := svc.TransitionSecretReference(ctx, noPerm, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-does-not-exist",
		ExpectedVersion: 1, TargetState: SecretRefStateRevoked, Reason: "probe",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("P1-1: unprivileged caller probing missing RefID must get ErrPermissionDenied (no existence oracle), got %v", err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, noPerm, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-does-not-exist",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", Reason: "probe",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("P1-1: unprivileged handoff must fail before lookup, got %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, noPerm, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-does-not-exist",
		ExpectedVersion: 1, HandoffID: "h1", TechnicalOwner: "sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now,
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("P1-1: unprivileged outcome must fail before lookup, got %v", err)
	}
	// Multi-env caller targeting req.EnvironmentID="env-dev" cannot operate on env-prod ref in Handoff or Outcome (uniform ErrNotFound per SET-07)!
	if _, err := svc.PrepareExternalOperationHandoff(ctx, adminMulti, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-dev", RefID: "sec-prod-1",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", Reason: "mismatch env",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SET-07: handoff req.EnvironmentID mismatch must return uniform ErrNotFound, got %v", err)
	}
	if _, err := svc.RecordObservedExternalOutcome(ctx, adminMulti, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-dev", RefID: "sec-prod-1",
		ExpectedVersion: 1, HandoffID: "h1", TechnicalOwner: "sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "mismatch env", ObservedAt: now,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SET-07: outcome req.EnvironmentID mismatch must return uniform ErrNotFound, got %v", err)
	}

	// P3-2: Recording rotation outcome on a pending reference must fail with ErrInvalidTransition.
	pendHandoff, err := svc.PrepareExternalOperationHandoff(ctx, adminProdB, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", Reason: "prepare on pending",
	})
	if err != nil {
		t.Fatalf("prepare handoff on pending ref failed: %v", err)
	}
	prodOwnerCtx := withTestTechnicalOwner(ctx, "sec-owner", "tenant-a", "env-prod", "rotate-underlying-secret")
	if _, err := svc.RecordObservedExternalOutcome(prodOwnerCtx, adminProdB, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		ExpectedVersion: 1, HandoffID: pendHandoff.HandoffID, TechnicalOwner: "sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now,
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("P3-2: rotation outcome on pending ref must return ErrInvalidTransition, got %v", err)
	}

	// P1-2 & SET-07: env-dev reader MUST NOT see env-prod audit events or any leaked target state/version/env!
	devAudit, err := svc.ListAuditEvents(ctx, devReader, "tenant-a", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range devAudit {
		if ev.EnvironmentID == "env-prod" || (ev.RefID == "sec-prod-1" && (ev.Outcome == "allowed" || ev.BeforeState != "" || ev.AfterState != "" || ev.BeforeVersion != 0 || ev.AfterVersion != 0)) {
			t.Fatalf("P1-2/SET-07: env-dev caller leaked env-prod audit event: %#v", ev)
		}
	}

	// P1-3: Unscoped consumer (CallerEnvironmentID=="" and empty CallerAuthorizedEnvironments) MUST NOT access env-prod ref!
	unscopedCtx := withTestConsumer(ctx, "user-unscoped", "tenant-a", "", "cmdr-studio", "")
	bypassRes, err := svc.ResolveSecretReferenceForConsumer(unscopedCtx, ConsumerSecretCheckRequest{
		RefID: "sec-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "user-unscoped", CallerTenantID: "tenant-a",
		CallerEnvironmentID: "", CallerAuthorizedEnvironments: nil,
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token", RequiredScope: "siem:read",
	})
	if err != nil || bypassRes.Authorized {
		t.Fatalf("P1-3: unscoped consumer must fail closed for env-prod ref, got %#v err=%v", bypassRes, err)
	}
	// Multi-env consumer with server-attested AuthorizedEnvironments=["env-prod","env-dev"] succeeds for env-prod.
	multiConsumerCtx := withTestConsumer(ctx, "user-multi", "tenant-a", "", "cmdr-studio", "", "env-prod", "env-dev")
	multiRes, err := svc.ResolveSecretReferenceForConsumer(multiConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "user-multi", CallerTenantID: "tenant-a",
		CallerEnvironmentID: "", CallerAuthorizedEnvironments: []string{"env-prod", "env-dev"},
		ConsumerProduct: "cmdr-studio", ExpectedSecretType: "api-token", RequiredScope: "siem:read",
	})
	if err != nil || !multiRes.Authorized {
		t.Fatalf("P1-3: multi-env authorized consumer should pass, got %#v err=%v", multiRes, err)
	}

	// SET-06 / SET-07: Unauthorized consumer receives uniform Exists=false and zeroed Revoked/Expired/EffectiveState/SecretType/EnvironmentID (no existence or lifecycle oracle).
	foreignConsumerCtx := withTestConsumer(ctx, "user-1", "tenant-a", "env-prod", "unauthorized-app", "")
	foreignConsumer, err := svc.ResolveSecretReferenceForConsumer(foreignConsumerCtx, ConsumerSecretCheckRequest{
		RefID: "sec-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "user-1", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "unauthorized-app",
	})
	if err != nil || foreignConsumer.Exists || foreignConsumer.Authorized ||
		foreignConsumer.Revoked || foreignConsumer.Expired || foreignConsumer.EffectiveState != "" ||
		foreignConsumer.SecretType != "" || foreignConsumer.EnvironmentID != "" {
		t.Fatalf("SET-06/07: unauthorized consumer must not leak existence, lifecycle, or type metadata: %#v err=%v", foreignConsumer, err)
	}

	// P1-4: Advance clock past sec-prod-pend.ExpiresAt -> cannot resurrect expired pending directly to active!
	now = now.Add(45 * time.Minute)
	adminProdFresh := adminProd.WithStepUp(now.Add(-time.Minute), "su-fresh-1")
	adminProdBFresh := adminProdB.WithStepUp(now.Add(-time.Minute), "su-fresh-2")
	if _, err := svc.TransitionSecretReference(ctx, adminProdBFresh, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		ExpectedVersion: 1, TargetState: SecretRefStateActive,
		NewExpiresAt: now.Add(time.Hour), Reason: "attempt direct resurrection",
	}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("P1-4: expired pending ref must NOT transition directly to active, got %v", err)
	}
	// Transition expired pending -> rotating (requires step-up!) -> active with future NewExpiresAt succeeds via distinct SoD actor.
	if _, err := svc.TransitionSecretReference(ctx, adminProdFresh, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		ExpectedVersion: 1, TargetState: SecretRefStateRotating, Reason: "rotate expired pending",
	}); err != nil {
		t.Fatalf("P1-4: expired pending -> rotating failed: %v", err)
	}
	// Rotating -> active WITHOUT future NewExpiresAt must fail closed because stored ExpiresAt is still in the past!
	if _, err := svc.TransitionSecretReference(ctx, adminProdBFresh, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		ExpectedVersion: 2, TargetState: SecretRefStateActive, Reason: "activate without fresh expiry",
	}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("P1-4: activating ref with past ExpiresAt must return ErrInvalidTimestamp, got %v", err)
	}
	if _, err := svc.TransitionSecretReference(ctx, adminProdBFresh, TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-pend",
		ExpectedVersion: 2, TargetState: SecretRefStateActive,
		NewExpiresAt: now.Add(2 * time.Hour), Reason: "activate with fresh expiry",
	}); err != nil {
		t.Fatalf("P1-4: activating rotating ref with fresh expiry failed: %v", err)
	}

	// P2-3: Atomic mutation+audit persistence: hitting snapshot limit rolls back BOTH ref mutation and audit!
	fileStore.maxSnapshotBytes = 200
	if _, err := svc.RegisterSecretReference(ctx, adminProdFresh, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-atomic-fail",
		Purpose: "must rollback atomically", SecretType: "api-token", OpaqueLocator: "opaque:atomic",
	}); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("P2-3: expected ErrSnapshotTooLarge, got %v", err)
	}
	fileStore.maxSnapshotBytes = maxSnapshotBytes
	if _, err := fileStore.Get(ctx, "tenant-a", "sec-atomic-fail"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("P2-3: failed atomic CreateWithAudit must NOT persist reference, got %v", err)
	}
	// Exercise direct store interface Create/CompareAndSwap/Put & severity rank branches for >91% coverage.
	memDirect := NewInMemorySecretReferenceStore()
	if err := memDirect.Create(ctx, &SecretReference{TenantID: "tenant-a", RefID: "d1", State: SecretRefStateActive, Version: 1}); err != nil {
		t.Fatal(err)
	}
	if err := memDirect.Create(ctx, &SecretReference{TenantID: "tenant-a", RefID: "d1", State: SecretRefStateActive, Version: 1}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists: %v", err)
	}
	if err := memDirect.CompareAndSwap(ctx, 1, &SecretReference{TenantID: "tenant-a", RefID: "d1", State: SecretRefStateRotating, Version: 2}); err != nil {
		t.Fatal(err)
	}
	if err := memDirect.CompareAndSwap(ctx, 1, &SecretReference{TenantID: "tenant-a", RefID: "d1", State: SecretRefStateActive, Version: 3}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict: %v", err)
	}
	if sanitizeAuditReason("") != "" || sanitizeAuditReason("password="+"syntheticSecret99") != "[REDACTED]" {
		t.Fatal("sanitizeAuditReason check failed")
	}
	if sanitizeAuditIdentifier("") != "" || sanitizeAuditIdentifier("bad/id") != "[REDACTED]" {
		t.Fatal("sanitizeAuditIdentifier check failed")
	}
	// Exercise oversized file reopen via readBoundedSnapshotFile (P3-3) and canceled contexts on atomic store calls.
	bigSnapPath := filepath.Join(tmp, "oversized.json")
	if err := os.WriteFile(bigSnapPath, []byte(`{"schema_version":1,"references":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readBoundedSnapshotFile(bigSnapPath, 8); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("P3-3: expected ErrSnapshotTooLarge on bounded read, got %v", err)
	}
	// Exercise CallerAuthorizedEnvironments wildcard/invalid rejection in ResolveSecretReferenceForConsumer.
	if badAuthEnvRes, _ := svc.ResolveSecretReferenceForConsumer(ctx, ConsumerSecretCheckRequest{
		RefID: "sec-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerAuthorizedEnvironments: []string{"*"},
		ConsumerProduct: "cmdr-studio",
	}); badAuthEnvRes.Authorized {
		t.Fatalf("wildcard CallerAuthorizedEnvironments must fail closed: %#v", badAuthEnvRes)
	}
	if badAuthEnvRes2, _ := svc.ResolveSecretReferenceForConsumer(ctx, ConsumerSecretCheckRequest{
		RefID: "sec-prod-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		CallerPrincipalID: "u", CallerTenantID: "tenant-a", CallerEnvironmentID: "env-prod",
		CallerAuthorizedEnvironments: []string{"env-dev"}, ConsumerProduct: "cmdr-studio",
	}); badAuthEnvRes2.Authorized {
		t.Fatalf("caller env not in CallerAuthorizedEnvironments must fail closed: %#v", badAuthEnvRes2)
	}
	if badRefAudit, err := svc.ListAuditEvents(ctx, adminProdFresh, "tenant-a", "sec-prod-1"); err != nil || len(badRefAudit) == 0 {
		t.Fatalf("expected env-prod audit events for sec-prod-1, got len=%d err=%v", len(badRefAudit), err)
	}
	// Exercise canceled context on CreateWithAudit, CompareAndSwapWithAudit, and FileSecretReferenceStore.Get/ListAudit.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := memDirect.CreateWithAudit(canceledCtx, &SecretReference{}, AdministrativeAuditEvent{}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled CreateWithAudit")
	}
	if err := memDirect.CompareAndSwapWithAudit(canceledCtx, 1, &SecretReference{}, AdministrativeAuditEvent{}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled CompareAndSwapWithAudit")
	}
	if _, err := fileStore.Get(canceledCtx, "tenant-a", "sec-prod-1"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled fileStore.Get")
	}
	if _, err := fileStore.ListAudit(canceledCtx, "tenant-a", ""); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled fileStore.ListAudit")
	}
}

func FuzzSecretReferenceInputSanitization(f *testing.F) {
	f.Add("sec-1", "opaque:locator", "purpose")
	f.Add("../escape", "Bearer "+"syntheticFuzzToken1234", "ok")
	f.Add("sec*\x00", "ok", "password="+"syntheticFuzz123")
	f.Fuzz(func(t *testing.T, refID, locator, purpose string) {
		svc, _, _ := newTestConfiguredSecretService(NewInMemorySecretReferenceStore(), func() time.Time { return time.Now().UTC() })
		admin := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage)
		ref, err := svc.RegisterSecretReference(context.Background(), admin, RegisterSecretReferenceRequest{
			TenantID: "tenant-a", RefID: refID, Purpose: purpose, SecretType: "api-token", OpaqueLocator: locator,
		})
		if err == nil {
			if ref == nil || ref.Owner != CanonicalOwnerSettings || !validIdentifier(ref.RefID) {
				t.Fatalf("accepted invalid secret reference: %#v", ref)
			}
			if containsRawSecretMaterial(ref.OpaqueLocator) || containsRawSecretMaterial(ref.Purpose) {
				t.Fatalf("accepted raw secret material in %#v", ref)
			}
		}
	})
}
