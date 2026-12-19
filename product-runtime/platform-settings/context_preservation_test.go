package platformsettings

import (
	"context"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestDefaultClass2GovernanceGateFailClosedAndRevocation(t *testing.T) {
	ctx := context.Background()
	gate := NewDefaultClass2GovernanceGate()

	// Fail closed by default (OPEN-013).
	ok, reason, err := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	})
	if err != nil || ok || !strings.Contains(reason, "OPEN-013") {
		t.Fatalf("expected fail-closed deny, got ok=%v reason=%q err=%v", ok, reason, err)
	}

	// Wildcard "all" MUST be rejected in both AllowScope and EvaluateClass2Authority (L2 #5).
	gate.AllowScope("all", "prod", "secret-ref.register")
	gate.AllowScope("tenant-a", "all", "secret-ref.register")
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "all", EnvironmentID: "prod", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	}); ok {
		t.Fatal("wildcard tenant 'all' must fail closed")
	}
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "tenant-a", EnvironmentID: "all", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	}); ok {
		t.Fatal("wildcard env 'all' must fail closed")
	}

	// Explicit scope allow works and respects exact env/action boundaries.
	gate.AllowScope("tenant-a", "prod", "secret-ref.register")
	if ok, _, err := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	}); err != nil || !ok {
		t.Fatalf("expected allow after explicit grant, got ok=%v err=%v", ok, err)
	}
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "tenant-a", EnvironmentID: "staging", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	}); ok {
		t.Fatal("cross-env scope must remain denied")
	}

	// Revocation takes immediate effect.
	gate.RevokeScope("tenant-a", "prod", "secret-ref.register")
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", ActorPrincipalID: "admin-1", Action: "secret-ref.register",
	}); ok {
		t.Fatal("revoked scope must deny")
	}

	// Invalid request fields, cancelled context, and nil gate fail closed.
	gate.AllowScope("bad*", "prod", "act")
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{TenantID: "bad*", ActorPrincipalID: "a", Action: "x"}); ok {
		t.Fatal("invalid tenant must deny")
	}
	if ok, _, _ := gate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{TenantID: "tenant-a", EnvironmentID: "bad*", ActorPrincipalID: "a", Action: "x"}); ok {
		t.Fatal("invalid env must deny")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, _, err := gate.EvaluateClass2Authority(cctx, Class2GovernanceRequest{TenantID: "tenant-a", ActorPrincipalID: "a", Action: "x"}); ok || err == nil {
		t.Fatal("cancelled ctx must fail closed")
	}
	var nilGate *DefaultClass2GovernanceGate
	nilGate.AllowScope("t", "e", "a")
	nilGate.RevokeScope("t", "e", "a")
	if ok, _, err := nilGate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{}); ok || err == nil {
		t.Fatal("nil gate must fail closed")
	}
}

func TestContextPreservationServiceAndSettingsReturnRouteAuthorizer(t *testing.T) {
	ctx := WithContextCorrelationID(context.Background(), "corr-set-004")
	secStore := NewInMemorySecretReferenceStore()
	depStore := NewInMemoryDependencyProjectionStore()
	now := time.Now().UTC()

	// Seed active secret, revoked secret, active dep, and revoked dep in (tenant-a, prod).
	if err := secStore.Create(ctx, &SecretReference{
		RefID: "sec-prod-1", Owner: CanonicalOwnerSettings, TenantID: "tenant-a", EnvironmentID: "prod",
		State: SecretRefStateActive, Purpose: "connector", SecretType: "opaque", OpaqueLocator: "vault://prod/1",
		Version: 1, CreatedBy: "admin-1", UpdatedBy: "admin-1", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed active secret: %v", err)
	}
	if err := secStore.Create(ctx, &SecretReference{
		RefID: "sec-revoked", Owner: CanonicalOwnerSettings, TenantID: "tenant-a", EnvironmentID: "prod",
		State: SecretRefStateRevoked, Purpose: "connector", SecretType: "opaque", OpaqueLocator: "vault://prod/rev",
		Version: 1, CreatedBy: "admin-1", UpdatedBy: "admin-1", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed revoked secret: %v", err)
	}
	if err := depStore.Put(ctx, &DependencyProjection{
		RefID: "dep-prod-1", Owner: CanonicalOwnerSettings, TenantID: "tenant-a", EnvironmentID: "prod",
		Kind: DependencyKindRuntime, DisplayName: "Prod Runtime", HealthState: DependencyStateAvailable,
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-1",
		Version: 1, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed dep projection: %v", err)
	}
	if err := depStore.Put(ctx, &DependencyProjection{
		RefID: "dep-revoked", Owner: CanonicalOwnerSettings, TenantID: "tenant-a", EnvironmentID: "prod",
		Kind: DependencyKindRuntime, DisplayName: "Revoked Runtime", HealthState: DependencyStateUnavailable,
		Revoked: true, CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-2",
		Version: 1, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed revoked dep projection: %v", err)
	}

	svc := NewContextPreservationService(secStore, depStore)
	adminAuth := NewAuthContext("admin-1", "tenant-a",
		PermPlatformSettingsSecretRefRead, PermPlatformSettingsDependencyRead,
		PermPlatformSettingsTenantRead, PermPlatformSettingsEnvironmentRead,
	).WithEnvironment("prod", "prod", "staging")

	// L2 #1 Regression: cross-tenant / cross-env projection with empty ReturnOrigin MUST fail closed!
	crossTenantProj := svc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil)
	if crossTenantProj.State != contextenvelope.StatePermissionDenied || crossTenantProj.ProtectedRefsVisible {
		t.Fatalf("L2 #1: cross-tenant projection must fail closed, got %+v", crossTenantProj)
	}
	// Cross-env active EnvironmentID mismatch MUST fail closed (L2 #1 & #5)!
	crossEnvProj := svc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "staging", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	}, nil)
	if crossEnvProj.State != contextenvelope.StatePermissionDenied || crossEnvProj.ProtectedRefsVisible {
		t.Fatalf("L2 #1/#5: active env mismatch must fail closed, got %+v", crossEnvProj)
	}

	// 1. Authorized projection preserves active secret ref ReturnOrigin across Settings -> Studio!
	res := svc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{
		SourceProduct:                  "Settings",
		DestinationProduct:             "Studio",
		SourceTenantRef:                "tenant-a",
		DestinationTenantRef:           "tenant-a",
		EnvironmentRef:                 "prod",
		EnvironmentTenantRef:           "tenant-a",
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          true,
		DestinationAuthorization:       contextenvelope.AuthorizationAllow,
		ContextFresh:                   true,
		ReturnOrigin:                   "/settings/secrets/sec-prod-1",
	}, nil)
	if res.State != contextenvelope.StateContextValid || res.ReturnOrigin != "/settings/secrets/sec-prod-1" {
		t.Fatalf("expected valid settings->studio projection, got %+v", res)
	}

	// 2. Return evaluation succeeds under same live scope and scrubs on tenant change, env change, and permission loss!
	evalOK := svc.EvaluateCrossProductReturn(ctx, adminAuth, res, nil)
	if !evalOK.Allowed || evalOK.Scrubbed || evalOK.ReturnOrigin != "/settings/secrets/sec-prod-1" {
		t.Fatalf("expected allowed return evaluation, got %+v", evalOK)
	}
	tenantBAuth := NewAuthContext("admin-1", "tenant-b", PermPlatformSettingsSecretRefRead).WithEnvironment("prod", "prod")
	evalTenantChange := svc.EvaluateCrossProductReturn(ctx, tenantBAuth, res, nil)
	if evalTenantChange.Allowed || !evalTenantChange.Scrubbed || evalTenantChange.Reason != "tenant-changed" || evalTenantChange.ReturnOrigin != "" {
		t.Fatalf("expected tenant-changed scrub, got %+v", evalTenantChange)
	}
	stagingAuth := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefRead).WithEnvironment("staging", "prod", "staging")
	evalEnvChange := svc.EvaluateCrossProductReturn(ctx, stagingAuth, res, nil)
	if evalEnvChange.Allowed || !evalEnvChange.Scrubbed || evalEnvChange.Reason != "environment-changed" {
		t.Fatalf("expected environment-changed scrub, got %+v", evalEnvChange)
	}
	// L2 #5 Regression: zero-permission caller gets empty fallback (NOT /settings)!
	noPermAuth := NewAuthContext("admin-1", "tenant-a").WithEnvironment("prod", "prod")
	evalDenied := svc.EvaluateCrossProductReturn(ctx, noPermAuth, res, nil)
	if evalDenied.Allowed || !evalDenied.Scrubbed || evalDenied.ReturnOrigin != "" || evalDenied.ProtectedRefsVisible {
		t.Fatalf("L2 #5: zero-perm caller must scrub with empty fallback, got %+v", evalDenied)
	}
	// Caller with tenant-read (but not secret-read) gets safe /settings fallback!
	tenantReadOnlyAuth := NewAuthContext("admin-1", "tenant-a", PermSettingsTenantRead).WithEnvironment("prod", "prod")
	evalTenantFallback := svc.EvaluateCrossProductReturn(ctx, tenantReadOnlyAuth, res, nil)
	if evalTenantFallback.Allowed || !evalTenantFallback.Scrubbed || evalTenantFallback.ReturnOrigin != "/settings" {
		t.Fatalf("caller with settings read perm should scrub to /settings, got %+v", evalTenantFallback)
	}

	// 3. Revoked secret, active dep, and exhaustive authorizer checks!
	resRevoked := svc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/settings/secrets/sec-revoked",
	}, nil)
	if resRevoked.ReturnOrigin != "/settings/secrets" {
		t.Fatalf("revoked secret must scrub to /settings/secrets, got %q", resRevoked.ReturnOrigin)
	}
	resDep := svc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{
		SourceProduct: "Settings", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/settings/dependencies/dep-prod-1",
	}, nil)
	if resDep.ReturnOrigin != "/settings/dependencies/dep-prod-1" {
		t.Fatalf("expected allowed dep return origin, got %q", resDep.ReturnOrigin)
	}

	authz := NewSettingsReturnRouteAuthorizer(adminAuth, secStore, depStore)
	// L2 #5 Regression: active EnvironmentID ("prod") blocks "staging" even if staging is in AuthorizedEnvironments!
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"dep-prod-1"}}); d.Allowed {
		t.Fatalf("L2 #5: active env mismatch must deny, got %+v", d)
	}
	stagingAdminAuth := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefRead, PermPlatformSettingsDependencyRead).WithEnvironment("staging", "prod", "staging")
	stagingAuthz := NewSettingsReturnRouteAuthorizer(stagingAdminAuth, secStore, depStore)
	if d, _ := stagingAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"dep-prod-1"}}); d.Allowed || d.SafeFallbackRoute != "/settings/dependencies" {
		t.Fatalf("env mismatch dep must deny with fallback, got %+v", d)
	}
	if d, _ := stagingAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "staging", ProductRoot: "settings", Collection: "secrets", EmbeddedObjectRefs: []string{"sec-prod-1"}}); d.Allowed || d.SafeFallbackRoute != "/settings/secrets" {
		t.Fatalf("env mismatch secret must deny with fallback, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"dep-prod-1"}}); d.Allowed {
		t.Fatalf("empty env on env-scoped dep must fail closed, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"dep-revoked"}}); d.Allowed {
		t.Fatalf("revoked dep must deny, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "settings", Collection: "secrets", EmbeddedObjectRefs: []string{"sec-prod-1"}}); d.Allowed {
		t.Fatalf("empty env on env-scoped secret must fail closed, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"missing"}}); d.Allowed {
		t.Fatalf("missing dep must deny, got %+v", d)
	}
	for _, coll := range []string{"", "general", "context", "tenants", "environments", "secrets", "dependencies"} {
		if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: coll}); !d.Allowed {
			t.Fatalf("/settings/%s must allow for authorized admin, got %+v", coll, d)
		}
	}
	// L2 #5 Regression: zero-perm caller denied on /settings, /settings/tenants, /settings/environments!
	noPermAuthz := NewSettingsReturnRouteAuthorizer(noPermAuth, secStore, depStore)
	for _, coll := range []string{"", "general", "tenants", "environments", "secrets", "dependencies"} {
		if d, _ := noPermAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: coll}); d.Allowed || d.SafeFallbackRoute != "" {
			t.Fatalf("L2 #5: zero-perm caller must be denied /settings/%s with empty fallback, got %+v", coll, d)
		}
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "general", EmbeddedObjectRefs: []string{"obj-1"}}); d.Allowed {
		t.Fatalf("general with object ref must deny, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "unknown-coll"}); d.Allowed || d.SafeFallbackRoute != "/settings" {
		t.Fatalf("unknown settings collection must deny, got %+v", d)
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command", Collection: "work-queue"}); d.Allowed || d.SafeFallbackRoute != "" {
		t.Fatalf("non-settings root must deny without fallback, got %+v", d)
	}
	nilStoreAuthz := NewSettingsReturnRouteAuthorizer(adminAuth, nil, nil)
	if d, _ := nilStoreAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "secrets", EmbeddedObjectRefs: []string{"a"}}); d.Allowed {
		t.Fatal("nil secret store must deny object ref")
	}
	if d, _ := nilStoreAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "settings", Collection: "dependencies", EmbeddedObjectRefs: []string{"a"}}); d.Allowed {
		t.Fatal("nil dep store must deny object ref")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := authz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", ProductRoot: "settings"}); d.Allowed {
		t.Fatal("cancelled ctx must deny")
	}
	if d, _ := NewSettingsReturnRouteAuthorizer(AuthContext{}, nil, nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a"}); d.Allowed {
		t.Fatal("empty principal must deny")
	}

	// L2 #13 Regression: nil ContextPreservationService fails closed without panic, and audit carries CorrelationID without secrets!
	var nilSvc *ContextPreservationService
	if r := nilSvc.ProjectCrossProductContext(ctx, adminAuth, contextenvelope.Input{}, nil); r.State != contextenvelope.StatePermissionDenied {
		t.Fatalf("nil service projection must fail closed, got %+v", r)
	}
	if e := nilSvc.EvaluateCrossProductReturn(ctx, adminAuth, res, nil); e.Allowed {
		t.Fatalf("nil service return eval must fail closed, got %+v", e)
	}
	if recs := nilSvc.AuditRecords(); recs != nil {
		t.Fatalf("nil service AuditRecords must return nil")
	}
	_ = WithContextCorrelationID(nil, "corr-nil")
	_ = correlationIDFromContext(nil)

	syntheticSecret := "pass" + "word=" + "synth-" + "secret-val"
	_ = svc.ProjectCrossProductContext(ctx, AuthContext{PrincipalID: "bad*actor"}, contextenvelope.Input{
		SourceProduct: syntheticSecret, DestinationProduct: "bad*dest",
	}, nil)
	records := svc.AuditRecords()
	if len(records) < 5 {
		t.Fatalf("expected >=5 audit records, got %d", len(records))
	}
	hasCorr := false
	for _, rec := range records {
		if rec.CorrelationID == "corr-set-004" {
			hasCorr = true
		}
		if strings.Contains(rec.SourceProduct, "synth-secret") || strings.Contains(rec.Reason, "sec-revoked") {
			t.Fatalf("CAP-SET-004 audit leaked secret or denied ref: %+v", rec)
		}
	}
	if !hasCorr {
		t.Fatal("L2 #13: expected CAP-SET-004 CorrelationID recorded in ContextAuditRecord")
	}
}
