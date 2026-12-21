package platformsettings

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAuthorizationAndTenantIsolationDependencyProjection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	svc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).
		WithClock(func() time.Time { return now })

	settingsAdmin := NewAuthContext("set-admin", "tenant-a",
		PermPlatformSettingsSandboxManage, PermPlatformSettingsModelProviderManage, PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod")
	studioReader := NewAuthContext("studio-user", "tenant-a", PermSettingsHealthRead).
		WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("viewer", "tenant-a").WithEnvironment("env-prod", "env-prod")
	tenantB := NewAuthContext("set-admin-b", "tenant-b",
		PermPlatformSettingsSandboxManage, PermPlatformSettingsModelProviderManage, PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod")

	baseReq := UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-worker-1",
		Kind: DependencyKindRuntime, DisplayName: "Deterministic Runtime Worker",
		HealthState: DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now.Add(-30 * time.Second),
		ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings-health-controller",
		EvidenceRef: "ev-rt-001", Message: "healthy",
	}

	// Authorization & scope negative checks.
	if _, err := svc.UpsertProjection(ctx, studioReader, baseReq); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("read-only user must not upsert dependency projection, got %v", err)
	}
	if _, err := svc.UpsertProjection(ctx, tenantB, baseReq); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant upsert must fail, got %v", err)
	}
	offlineAdmin := settingsAdmin
	offlineAdmin.Offline = true
	if _, err := svc.UpsertProjection(ctx, offlineAdmin, baseReq); !errors.Is(err, ErrOfflineMutationForbidden) {
		t.Fatalf("offline upsert must fail, got %v", err)
	}
	rawReq := baseReq
	rawReq.Message = "api_key=" + "syntheticRawLeak9999"
	if _, err := svc.UpsertProjection(ctx, settingsAdmin, rawReq); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret in message must fail, got %v", err)
	}

	// Valid upsert.
	proj, err := svc.UpsertProjection(ctx, settingsAdmin, baseReq)
	if err != nil || proj.Owner != CanonicalOwnerSettings || proj.Version != 1 || proj.HealthState != DependencyStateAvailable {
		t.Fatalf("upsert failed: %#v err=%v", proj, err)
	}

	// Rebinding kind or environment on existing RefID fails closed.
	rebindKind := baseReq
	rebindKind.Kind = DependencyKindProvider
	if _, err := svc.UpsertProjection(ctx, settingsAdmin, rebindKind); !errors.Is(err, ErrInvalidDependencyKind) {
		t.Fatalf("kind rebinding must fail, got %v", err)
	}
	rebindEnv := baseReq
	rebindEnv.EnvironmentID = ""
	if _, err := svc.UpsertProjection(ctx, settingsAdmin, rebindEnv); !errors.Is(err, ErrNotFound) {
		t.Fatalf("environment rebinding must fail uniformly with ErrNotFound, got %v", err)
	}

	// Monotonic CheckedAt enforcement rejects older timestamp.
	olderReq := baseReq
	olderReq.CheckedAt = now.Add(-2 * time.Minute)
	if _, err := svc.UpsertProjection(ctx, settingsAdmin, olderReq); !errors.Is(err, ErrStaleHealthEvidence) {
		t.Fatalf("older CheckedAt must fail with ErrStaleHealthEvidence, got %v", err)
	}

	// Inspection permission & cross-tenant/cross-env isolation.
	if _, err := svc.InspectProjection(ctx, noPerm, "tenant-a", "env-prod", "rt-worker-1", "cmdr-studio"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("no-perm inspect must fail: %v", err)
	}
	if _, err := svc.InspectProjection(ctx, tenantB, "tenant-a", "env-prod", "rt-worker-1", "cmdr-studio"); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("cross-tenant inspect must fail: %v", err)
	}
	devReader := NewAuthContext("dev-reader", "tenant-a", PermSettingsHealthRead).WithEnvironment("env-dev", "env-dev")
	if _, err := svc.InspectProjection(ctx, devReader, "tenant-a", "env-dev", "rt-worker-1", "cmdr-studio"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-env inspect must fail uniformly with ErrNotFound (SET-07), got %v", err)
	}

	// Unauthorized consumer sees DependencyStateUnauthorized.
	unauthView, err := svc.InspectProjection(ctx, studioReader, "tenant-a", "env-prod", "rt-worker-1", "other-product")
	if err != nil || unauthView.HealthState != DependencyStateUnauthorized {
		t.Fatalf("expected unauthorized state for foreign consumer, got %#v err=%v", unauthView, err)
	}

	// VerifyRuntimeHealthEvidence succeeds when fresh & available, blocks when evidence mismatches or stale or degraded/revoked.
	okCheck, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"rt-worker-1"},
		ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "ev-rt-001",
	})
	if err != nil || !okCheck.Authorized || okCheck.EffectiveState != DependencyStateAvailable || okCheck.FreshnessTTL <= 0 {
		t.Fatalf("expected authorized runtime health verification, got %#v err=%v", okCheck, err)
	}
	badEvCheck, _ := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"rt-worker-1"},
		ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "forged-ev",
	})
	if badEvCheck.Authorized {
		t.Fatalf("mismatched evidence_ref must fail closed: %#v", badEvCheck)
	}

	// Advance clock past ExpiresAt -> InspectProjection projects stale & VerifyRuntimeHealthEvidence blocks!
	now = now.Add(10 * time.Minute)
	staleView, err := svc.InspectProjection(ctx, studioReader, "tenant-a", "env-prod", "rt-worker-1", "cmdr-studio")
	if err != nil || staleView.HealthState != DependencyStateStale {
		t.Fatalf("expired projection must auto-project stale, got %#v err=%v", staleView, err)
	}
	staleCheck, _ := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"rt-worker-1"},
		ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable,
	})
	if staleCheck.Authorized || staleCheck.EffectiveState != DependencyStateStale {
		t.Fatalf("stale projection must block available claim, got %#v", staleCheck)
	}

	// Revoked integration projects unavailable and blocks claiming available.
	revReq := baseReq
	revReq.RefID = "int-siem-1"
	revReq.Kind = DependencyKindIntegration
	revReq.CheckedAt = now
	revReq.ExpiresAt = now.Add(5 * time.Minute)
	revReq.Revoked = true
	if _, err := svc.UpsertProjection(ctx, settingsAdmin, revReq); err != nil {
		t.Fatal(err)
	}
	revView, err := svc.InspectProjection(ctx, studioReader, "tenant-a", "env-prod", "int-siem-1", "cmdr-studio")
	if err != nil || revView.HealthState != DependencyStateUnavailable {
		t.Fatalf("revoked integration must project unavailable, got %#v err=%v", revView, err)
	}
	revCheck, _ := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"int-siem-1"},
		ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable,
	})
	if revCheck.Authorized || revCheck.EffectiveState != DependencyStateUnavailable {
		t.Fatalf("revoked integration must block available claim, got %#v", revCheck)
	}

	// ListProjections filters by kind and tenant/env.
	listAll, err := svc.ListProjections(ctx, studioReader, "tenant-a", "env-prod", "cmdr-studio", "")
	if err != nil || len(listAll) != 2 {
		t.Fatalf("expected 2 projections, got %d err=%v", len(listAll), err)
	}
	listInt, err := svc.ListProjections(ctx, studioReader, "tenant-a", "env-prod", "cmdr-studio", DependencyKindIntegration)
	if err != nil || len(listInt) != 1 || listInt[0].RefID != "int-siem-1" {
		t.Fatalf("expected 1 integration projection, got %#v err=%v", listInt, err)
	}
}

func TestFileDependencyProjectionStoreDurabilityAndRace(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	path := filepath.Join(tmp, "dep-proj.json")
	now := time.Date(2026, 12, 14, 16, 30, 0, 0, time.UTC)

	store, err := NewFileDependencyProjectionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewDependencyProjectionService(store).WithClock(func() time.Time { return now })
	admin := NewAuthContext("set-admin", "tenant-a",
		PermPlatformSettingsModelProviderManage, PermPlatformSettingsSandboxManage, PermPlatformSettingsIntegrationManage,
	)
	if _, err := svc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", RefID: "prov-model-1", Kind: DependencyKindProvider, DisplayName: "Provider One",
		HealthState: DependencyStateDegraded, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings-probe", EvidenceRef: "ev-1",
	}); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewFileDependencyProjectionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	svc2 := NewDependencyProjectionService(reopened).WithClock(func() time.Time { return now })
	got, err := svc2.InspectProjection(ctx, admin, "tenant-a", "", "prov-model-1", "cmdr-studio")
	if err != nil || got.HealthState != DependencyStateDegraded || got.Version != 1 {
		t.Fatalf("reopened dependency projection mismatch: %#v err=%v", got, err)
	}

	// Oversized snapshot cap fails closed.
	reopened.maxSnapshotBytes = 32
	if _, err := svc2.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", RefID: "prov-2", Kind: DependencyKindProvider, DisplayName: "Provider Two",
		HealthState: DependencyStateAvailable, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings-probe", EvidenceRef: "ev-2",
	}); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("expected ErrSnapshotTooLarge, got %v", err)
	}
	reopened.maxSnapshotBytes = maxSnapshotBytes

	// Corrupt snapshot fails closed.
	badPath := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badPath, []byte("{\"schema_version\":99}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileDependencyProjectionStore(badPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("expected ErrCorruptSnapshot, got %v", err)
	}

	// Concurrent reads and writes under -race.
	memSvc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = memSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
				TenantID: "tenant-a", RefID: "prov-race", Kind: DependencyKindProvider, DisplayName: "Race Provider",
				HealthState: DependencyStateAvailable, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
				AuthoritativeSource: "probe", EvidenceRef: "ev-race",
			})
			_, _ = memSvc.ListProjections(ctx, admin, "tenant-a", "", "cmdr-studio", "")
		}(i)
	}
	wg.Wait()

	// Additional edge-case & store coverage for DependencyProjectionService and stores.
	if DependencyKind("bad").IsValid() || DependencyHealthState("bad").IsValid() || (*DependencyProjection)(nil).Clone() != nil {
		t.Fatal("invalid enum or nil clone check failed")
	}
	defaultSvc := NewDependencyProjectionService(nil).WithClock(func() time.Time { return now })
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "bad/id", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad ref_id: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: "bad", HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrInvalidDependencyKind) {
		t.Fatalf("bad kind: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: "bad", DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad health state: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "Bearer " + "syntheticTok99", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret display_name: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "token=" + "syntheticTok99", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret authoritative_source: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "password=" + "syntheticPass99", CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret evidence_ref: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now, ExpiresAt: now}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("non-increasing expires_at: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CheckedAt: now.Add(5 * time.Minute), ExpiresAt: now.Add(10 * time.Minute)}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("future checked_at: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", CompatibleAssetKinds: []string{"bad/k"}, CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad compatible kind: %v", err)
	}
	if _, err := defaultSvc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{TenantID: "tenant-a", RefID: "p1", Kind: DependencyKindRuntime, HealthState: DependencyStateAvailable, DisplayName: "d", AuthoritativeSource: "s", EvidenceRef: "e", AllowedConsumers: []string{"bad/c"}, CheckedAt: now, ExpiresAt: now.Add(time.Minute)}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad allowed consumer: %v", err)
	}
	if _, err := defaultSvc.ListProjections(ctx, admin, "tenant-a", "", "cmdr-studio", "bad"); !errors.Is(err, ErrInvalidDependencyKind) {
		t.Fatalf("bad list kind: %v", err)
	}
	if _, err := defaultSvc.InspectProjection(ctx, admin, "tenant-a", "", "bad/id", "cmdr-studio"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad inspect ref: %v", err)
	}
	// File store List + empty path + cancelled context.
	if _, err := NewFileDependencyProjectionStore(""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("empty file dep path must fail")
	}
	listed, err := reopened.List(ctx, "tenant-a")
	if err != nil || len(listed) != 1 || listed[0].RefID != "prov-model-1" {
		t.Fatalf("file dep store list mismatch: %#v err=%v", listed, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reopened.List(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled list")
	}
	if _, err := defaultSvc.VerifyRuntimeHealthEvidence(canceledCtx, RuntimeHealthCheckRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled verify")
	}
	for _, badReq := range []RuntimeHealthCheckRequest{
		{TenantID: "*"},
		{TenantID: "tenant-a", EnvironmentID: "*"},
		{TenantID: "tenant-a"},
		{TenantID: "tenant-a", DependencyRefIDs: []string{"bad/id"}},
		{TenantID: "tenant-a", DependencyRefIDs: []string{"missing-ref"}},
	} {
		if r, _ := defaultSvc.VerifyRuntimeHealthEvidence(ctx, badReq); r.Authorized {
			t.Fatalf("invalid verify req %#v must fail closed", badReq)
		}
	}
}

func TestL2Round1DependencyProjectionSecurityRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 21, 30, 0, 0, time.UTC)

	tmp := t.TempDir()
	// P3-3: Truncated 0-byte snapshot file fails closed with ErrCorruptSnapshot.
	emptyPath := filepath.Join(tmp, "empty-dep.json")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileDependencyProjectionStore(emptyPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("P3-3: truncated empty dependency snapshot must fail with ErrCorruptSnapshot, got %v", err)
	}

	// P2-1: Duplicate (TenantID, RefID) key in dependency snapshot fails closed with ErrCorruptSnapshot.
	dupPath := filepath.Join(tmp, "dup-dep.json")
	dupJSON := `{"schema_version":1,"projections":[{"tenant_id":"tenant-a","ref_id":"p1","kind":"provider","health_state":"available"},{"tenant_id":"tenant-a","ref_id":"p1","kind":"provider","health_state":"degraded"}]}`
	if err := os.WriteFile(dupPath, []byte(dupJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileDependencyProjectionStore(dupPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("P2-1: duplicate dependency snapshot keys must return ErrCorruptSnapshot, got %v", err)
	}

	// P1-7: VerifyRuntimeHealthEvidence rejects incompatible asset kind, mismatched dependency kind,
	// upgrading revoked/unavailable/unauthorized to degraded, and validates canonical multi-dep EvidenceRef!
	svc := NewDependencyProjectionService(NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	admin := NewAuthContext("set-admin", "tenant-a",
		PermPlatformSettingsSandboxManage, PermPlatformSettingsModelProviderManage, PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod")

	_, _ = svc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-wf-only", Kind: DependencyKindProvider,
		DisplayName: "Workflow Provider", HealthState: DependencyStateAvailable,
		CompatibleAssetKinds: []string{"workflow"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-wf",
	})
	_, _ = svc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-revoked", Kind: DependencyKindRuntime,
		DisplayName: "Revoked Runtime", HealthState: DependencyStateAvailable, Revoked: true,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-rev",
	})
	_, _ = svc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "dep-1", Kind: DependencyKindProvider,
		DisplayName: "Dep 1", HealthState: DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-b",
	})
	_, _ = svc.UpsertProjection(ctx, admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "dep-2", Kind: DependencyKindRuntime,
		DisplayName: "Dep 2", HealthState: DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-a",
	})

	// 1. Incompatible TargetAssetKind ("tool" against workflow-only provider) must be rejected!
	incompatRes, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"prov-wf-only"},
		TargetAssetKind: "tool", ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "ev-wf",
	})
	if err != nil || incompatRes.Authorized || incompatRes.EffectiveState != DependencyStateIncompatible {
		t.Fatalf("P1-7: workflow-only provider must not authorize tool, got %#v err=%v", incompatRes, err)
	}

	// 2. ExpectedKindsByRef mismatch ("runtime" expected vs "provider" actual) must be rejected!
	wrongKindRes, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"dep-1"},
		ExpectedKindsByRef: map[string]DependencyKind{"dep-1": DependencyKindRuntime},
		TargetAssetKind:    "tool", ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "ev-b",
	})
	if err != nil || wrongKindRes.Authorized || wrongKindRes.EffectiveState != DependencyStateIncompatible {
		t.Fatalf("P1-7: mismatched dependency kind must return incompatible, got %#v err=%v", wrongKindRes, err)
	}

	// 3. Revoked/unavailable projection MUST NOT authorize claiming "degraded"!
	upgradeRes, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"rt-revoked"},
		TargetAssetKind: "tool", ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateDegraded, EvidenceRef: "ev-rev",
	})
	if err != nil || upgradeRes.Authorized || upgradeRes.EffectiveState != DependencyStateUnavailable {
		t.Fatalf("P1-7: revoked dependency must NOT authorize degraded claim, got %#v err=%v", upgradeRes, err)
	}

	// 4. Multi-dependency canonical sorted EvidenceRef ("ev-a,ev-b") succeeds while partial single ("ev-a") fails!
	partialEv, _ := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"dep-1", "dep-2"},
		TargetAssetKind: "tool", ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "ev-a",
	})
	if partialEv.Authorized {
		t.Fatalf("P1-7: partial single evidence must fail multi-dependency verification: %#v", partialEv)
	}
	fullEv, err := svc.VerifyRuntimeHealthEvidence(ctx, RuntimeHealthCheckRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", DependencyRefIDs: []string{"dep-1", "dep-2"},
		TargetAssetKind: "tool", ConsumerProduct: "cmdr-studio", RequestedState: DependencyStateAvailable, EvidenceRef: "ev-a,ev-b",
	})
	if err != nil || !fullEv.Authorized || fullEv.EvidenceRef != "ev-a,ev-b" {
		t.Fatalf("P1-7: canonical multi-dependency evidence must pass, got %#v err=%v", fullEv, err)
	}
	// Exercise direct Put methods on InMemory & File DependencyProjectionStore and severity rank ordering.
	memDep := NewInMemoryDependencyProjectionStore()
	if err := memDep.Put(ctx, &DependencyProjection{TenantID: "tenant-a", RefID: "direct-1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable}); err != nil {
		t.Fatal(err)
	}
	fileDep, err := NewFileDependencyProjectionStore(filepath.Join(tmp, "direct-dep.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fileDep.Put(ctx, &DependencyProjection{TenantID: "tenant-a", RefID: "direct-1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable}); err != nil {
		t.Fatal(err)
	}
	if dependencySeverityRank(DependencyStateAvailable) >= dependencySeverityRank(DependencyStateDegraded) ||
		dependencySeverityRank(DependencyStateDegraded) >= dependencySeverityRank(DependencyStateStale) ||
		dependencySeverityRank(DependencyStateStale) >= dependencySeverityRank(DependencyStateUnavailable) ||
		dependencySeverityRank(DependencyStateUnavailable) >= dependencySeverityRank(DependencyStateIncompatible) ||
		dependencySeverityRank(DependencyStateIncompatible) >= dependencySeverityRank(DependencyStateUnauthorized) {
		t.Fatal("dependencySeverityRank ordering violated")
	}
}
