package studiocatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestFileCatalogToolAndUnifiedStoreFullLifecycleAndGuards(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Now().UTC().Truncate(time.Second)
	tmp := t.TempDir()

	// Empty paths & invalid snapshots fail closed.
	if _, err := NewFileCatalogStore(""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty catalog path: %v", err)
	}
	if _, err := NewFileToolStore(""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty tool path: %v", err)
	}
	if _, err := NewFileUnifiedStudioStore("", filepath.Join(tmp, "t.json")); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty unified cat path: %v", err)
	}
	if _, err := NewFileUnifiedStudioStore(filepath.Join(tmp, "c.json"), ""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty unified tool path: %v", err)
	}

	// Corrupt JSON, bad schema version, duplicate keys, oversized snapshots.
	badJSON := filepath.Join(tmp, "bad.json")
	_ = os.WriteFile(badJSON, []byte("{bad"), 0o600)
	if _, err := NewFileCatalogStore(badJSON); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("corrupt catalog json: %v", err)
	}
	if _, err := NewFileToolStore(badJSON); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("corrupt tool json: %v", err)
	}
	badVer := filepath.Join(tmp, "badver.json")
	_ = os.WriteFile(badVer, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileCatalogStore(badVer); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("bad schema catalog: %v", err)
	}
	if _, err := NewFileToolStore(badVer); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("bad schema tool: %v", err)
	}
	dupCat := filepath.Join(tmp, "dupcat.json")
	_ = os.WriteFile(dupCat, []byte(`{"schema_version":1,"assets":[{"id":"a1","tenant_id":"t1","type":"skill"},{"id":"a1","tenant_id":"t1","type":"skill"}]}`), 0o600)
	if _, err := NewFileCatalogStore(dupCat); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("dup catalog keys: %v", err)
	}
	dupTool := filepath.Join(tmp, "duptool.json")
	_ = os.WriteFile(dupTool, []byte(`{"schema_version":1,"tools":[{"id":"tl1","tenant_id":"t1"},{"id":"tl1","tenant_id":"t1"}]}`), 0o600)
	if _, err := NewFileToolStore(dupTool); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("dup tool keys: %v", err)
	}
	if _, _, err := readBoundedStudioSnapshot(dupTool, 8); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("bounded read limit: %v", err)
	}
	fileAsDir := filepath.Join(tmp, "file-as-dir")
	_ = os.WriteFile(fileAsDir, []byte("x"), 0o600)
	if err := writeStudioSnapshotAtomic(filepath.Join(fileAsDir, "sub", "s.json"), []byte("{}"), 1024); err == nil {
		t.Fatal("expected MkdirAll failure")
	}
	if err := writeStudioSnapshotAtomic(filepath.Join(tmp, "oversize.json"), []byte("1234567890"), 4); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("expected ErrStudioSnapshotTooLarge: %v", err)
	}

	// Full FileCatalogStore operations: Put, Create, Update, CompareAndSwap, RecordSupersessionAtomic, RegisterVersion, GetByVersion, ListVersions, GetAllAssetsAcrossTenants, Delete.
	catPath := filepath.Join(tmp, "full-cat.json")
	toolPath := filepath.Join(tmp, "full-tool.json")
	fCat, err := NewFileCatalogStore(catPath)
	if err != nil {
		t.Fatal(err)
	}
	a1 := &Asset{
		ID: "skill-1", TenantID: "tenant-a", EnvironmentID: "env-prod", Type: AssetKindSkill,
		Name: "skill-one", DisplayName: "Skill One", LifecycleState: LifecycleStateDraft,
		FunctionalState: FunctionalStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner: Owner{OwnerID: "o1", OwnerName: "Owner 1"}, CreatedAt: now, UpdatedAt: now,
	}
	if err := fCat.Put(ctx, a1); err != nil {
		t.Fatal(err)
	}
	a2 := a1.Clone()
	a2.ID = "skill-2"
	a2.Name = "skill-two"
	createdA2, err := fCat.Create(ctx, a2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fCat.CompareAndSwap(ctx, createdA2.Revision, func() *Asset { c := createdA2.Clone(); c.Description = "updated"; return c }()); err != nil {
		t.Fatal(err)
	}
	if _, err := fCat.Update(ctx, "tenant-a", "skill-2", createdA2.Revision+1, false, func(cur *Asset) error { cur.DisplayName = "Skill Two Updated"; return nil }); err != nil {
		t.Fatal(err)
	}
	v2 := createdA2.Clone()
	v2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now, IsImmutable: true}
	v2.LifecycleState = LifecycleStatePublished
	if _, err := fCat.RegisterVersion(ctx, v2); err != nil {
		t.Fatal(err)
	}
	if gotV, err := fCat.GetByVersion(ctx, "tenant-a", "skill-2", "2.0.0"); err != nil || gotV == nil {
		t.Fatalf("GetByVersion failed: %#v err=%v", gotV, err)
	}
	if vers, err := fCat.ListVersions(ctx, "tenant-a", "skill-2"); err != nil || len(vers) < 2 {
		t.Fatalf("ListVersions mismatch: len=%d err=%v", len(vers), err)
	}
	if all, err := fCat.GetAllAssetsAcrossTenants(ctx); err != nil || len(all) != 2 {
		t.Fatalf("GetAllAssetsAcrossTenants mismatch: len=%d err=%v", len(all), err)
	}
	if _, _, err := fCat.RecordSupersessionAtomic(ctx, "tenant-a", "skill-1", "skill-2", func(older, newer *Asset, _ []*Asset) error {
		older.Supersession = Supersession{IsSuperseded: true, SupersededBy: newer.ID}
		newer.Supersession = Supersession{Supersedes: older.ID}
		return nil
	}); err != nil {
		t.Fatalf("RecordSupersessionAtomic failed: %v", err)
	}
	// Superseded immutable skill-1 cannot be deleted; a fresh draft skill-del can be deleted cleanly!
	if err := fCat.Delete(ctx, "tenant-a", "skill-1"); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("immutable superseded skill-1 delete must fail, got %v", err)
	}
	aDel := a1.Clone()
	aDel.ID = "skill-del"
	aDel.Name = "skill-del"
	if _, err := fCat.Create(ctx, aDel); err != nil {
		t.Fatal(err)
	}
	if err := fCat.Delete(ctx, "tenant-a", "skill-del"); err != nil {
		t.Fatal(err)
	}
	// Reopen FileCatalogStore to exercise version loading & sort paths.
	if reopened, err := NewFileCatalogStore(catPath); err != nil {
		t.Fatalf("reopen FileCatalogStore failed: %v", err)
	} else if list, _ := reopened.List(ctx, "tenant-a"); len(list) != 2 {
		t.Fatalf("reopened catalog list mismatch: %d", len(list))
	}

	// Full FileToolStore + UnifiedStudioStore operations: Create, UpdateDraft, List, ListVersions, Put, Delete, collision guard, ToolToCatalogAsset all states!
	uStore, err := NewFileUnifiedStudioStore(filepath.Join(tmp, "u-cat.json"), toolPath)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-seed a non-tool workflow asset with ID "wf-collision" to verify Create collision rejection!
	_, _ = uStore.CatalogStore().Create(ctx, &Asset{
		ID: "wf-collision", TenantID: "tenant-a", Type: AssetKindWorkflow, Name: "wf", LifecycleState: LifecycleStateDraft,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, Owner: Owner{OwnerID: "o", OwnerName: "O"},
	})
	if err := uStore.ToolStore().Create(ctx, &ToolDefinition{
		ID: "wf-collision", TenantID: "tenant-a", Name: "collide", Purpose: "p",
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
	}); !errors.Is(err, ErrAssetAlreadyExists) {
		t.Fatalf("non-tool catalog collision must fail with ErrAssetAlreadyExists, got %v", err)
	}

	t1 := &ToolDefinition{
		ID: "tool-u1", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "u1", Purpose: "unified test",
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow, CreatedAt: now, UpdatedAt: now,
	}
	if err := uStore.ToolStore().Create(ctx, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := uStore.ToolStore().UpdateDraft(ctx, "tenant-a", "tool-u1", func(d *ToolDefinition) error {
		d.Purpose = "updated unified purpose"
		return nil
	}); err != nil {
		t.Fatalf("UpdateDraft failed: %v", err)
	}
	if list, err := uStore.ToolStore().List(ctx, "tenant-a"); err != nil || len(list) != 1 {
		t.Fatalf("unified ToolStore.List failed: len=%d err=%v", len(list), err)
	}
	if vers, err := uStore.ToolStore().ListVersions(ctx, "tenant-a", "tool-u1"); err != nil || len(vers) != 1 {
		t.Fatalf("unified ToolStore.ListVersions failed: len=%d err=%v", len(vers), err)
	}
	t1Put := t1.Clone()
	t1Put.Purpose = "put updated"
	if err := uStore.ToolStore().Put(ctx, t1Put); err != nil {
		t.Fatalf("unified ToolStore.Put failed: %v", err)
	}
	if err := uStore.ToolStore().Delete(ctx, "tenant-a", "tool-u1"); err != nil {
		t.Fatalf("unified ToolStore.Delete failed: %v", err)
	}
	if c, _ := uStore.CatalogStore().Get(ctx, "tenant-a", "tool-u1"); c != nil {
		t.Fatal("deleting tool from UnifiedStudioStore must remove mirrored catalog entry")
	}

	// ToolToCatalogAsset across all 6 canonical ToolFunctionalStates + nil guard.
	if ToolToCatalogAsset(nil) != nil {
		t.Fatal("nil ToolToCatalogAsset must return nil")
	}
	for _, st := range []ToolFunctionalState{
		ToolStateDraft, ToolStateReviewReady, ToolStateAvailableReference,
		ToolStateDeprecated, ToolStateDisabled, ToolStateSuperseded,
	} {
		a := ToolToCatalogAsset(&ToolDefinition{ID: "t", TenantID: "ten", FunctionalState: st})
		if a == nil || a.DisplayName != "t" || a.Type != AssetKindTool {
			t.Fatalf("ToolToCatalogAsset mismatch for %s: %#v", st, a)
		}
	}

	// LibraryCatalogFacade negative & state coverage (ready, stale, permission-filtered, bad kind, bad filter, bad origin, nil catalog).
	var nilFacade *LibraryCatalogFacade
	designer := NewAuthContext("d", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	if _, errEnv := nilFacade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a"}); errEnv == nil {
		t.Fatal("nil facade discover must fail")
	}
	if _, errEnv := nilFacade.OpenOwningSurface(ctx, designer, "tenant-a", "x", "/studio", nil, ""); errEnv == nil {
		t.Fatal("nil facade open must fail")
	}
	catSvc := NewCatalogService(uStore.CatalogStore())
	facade := NewLibraryCatalogFacade(catSvc, nil)
	if _, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", KindFilter: "bogus"}); errEnv == nil {
		t.Fatal("bad kind filter must fail")
	}
	if _, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", ReturnOrigin: "https://evil.test"}); errEnv == nil {
		t.Fatal("external return origin must fail")
	}
	if _, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", CorrelationID: "gh" + "p_syntheticSecret12345"}); errEnv == nil {
		t.Fatal("secret in correlation_id must fail")
	}
	if _, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", Filters: map[string]string{"k": "password=" + "syntheticPass123"}}); errEnv == nil {
		t.Fatal("secret in filter must fail")
	}
	if _, errEnv := facade.OpenOwningSurface(ctx, designer, "tenant-a", "x", "https://evil.test", nil, ""); errEnv == nil {
		t.Fatal("bad open return origin must fail")
	}
	if _, errEnv := facade.OpenOwningSurface(ctx, designer, "tenant-a", "x", "/studio", map[string]string{"k": "Bearer " + "syntheticTok12345"}, ""); errEnv == nil {
		t.Fatal("secret in open filters must fail")
	}
	// Permission-filtered state (caller lacks PermStudioSkillRead etc.) + Stale state!
	_ = uStore.ToolStore().Create(ctx, &ToolDefinition{
		ID: "tool-stale-vis", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "stale-vis", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDisabled,
		CreatedAt: now, UpdatedAt: now,
	})
	if v, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", Query: "stale-vis"}); errEnv != nil || v.State != FunctionalStateStale {
		t.Fatalf("expected stale catalog view, got %#v err=%v", v, errEnv)
	}
	if v, errEnv := facade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{TenantRef: "tenant-a", Query: "no-match"}); errEnv != nil || v.State != FunctionalStatePermissionFiltered {
		t.Fatalf("expected permission-filtered view, got %#v err=%v", v, errEnv)
	}

	// FileToolCallStore full coverage: List, CAS conflicts, duplicate keys, bad schema, corrupt JSON, canceled context, snapshot limit!
	if _, err := NewFileToolCallStore(""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("empty file tool call path must fail")
	}
	if _, err := NewFileToolCallStore(badJSON); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatal("corrupt tool call json must fail")
	}
	if _, err := NewFileToolCallStore(badVer); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatal("bad schema tool call must fail")
	}
	dupCall := filepath.Join(tmp, "dupcall.json")
	_ = os.WriteFile(dupCall, []byte(`{"schema_version":1,"calls":[{"call_id":"c1","tenant_id":"t1","state":"ready"},{"call_id":"c1","tenant_id":"t1","state":"ready"}]}`), 0o600)
	if _, err := NewFileToolCallStore(dupCall); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatal("dup tool call snapshot must fail")
	}
	fcPath := filepath.Join(tmp, "fc.json")
	fc, err := NewFileToolCallStore(fcPath)
	if err != nil {
		t.Fatal(err)
	}
	cRec := &ToolCallRecord{
		CallID: "c1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1",
		ReturnOrigin: "/investigate/cases/case-1", State: CallStateReady, Version: 1,
	}
	if err := fc.Create(ctx, cRec); err != nil {
		t.Fatal(err)
	}
	if err := fc.Create(ctx, cRec); !errors.Is(err, ErrToolCallAlreadyExists) {
		t.Fatalf("dup create must fail: %v", err)
	}
	if list, err := fc.List(ctx, "tenant-a"); err != nil || len(list) != 1 {
		t.Fatalf("FileToolCallStore.List failed: %#v err=%v", list, err)
	}
	if err := fc.CompareAndSwap(ctx, 99, cRec); !errors.Is(err, ErrConcurrencyConflict) {
		t.Fatalf("stale CAS must fail: %v", err)
	}
	if err := fc.CompareAndSwap(ctx, 1, &ToolCallRecord{CallID: "missing", TenantID: "tenant-a", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", State: CallStateReady, Version: 2}); !errors.Is(err, ErrToolCallNotFound) {
		t.Fatalf("missing CAS must fail: %v", err)
	}
	if _, err := fc.Get(canceledCtx, "tenant-a", "c1"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled get")
	}
	if _, err := fc.List(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled list")
	}
	if err := fc.Create(canceledCtx, cRec); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled create")
	}
	if err := fc.CompareAndSwap(canceledCtx, 1, cRec); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled CAS")
	}
	fc.maxSnapshotBytes = 32
	if err := fc.Create(ctx, &ToolCallRecord{CallID: "c2", TenantID: "tenant-a", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", State: CallStateReady, Version: 1}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("oversized tool call write must fail: %v", err)
	}
	// InMemoryToolCallStore canceled/nil/error coverage + Clone nil.
	if (*ToolCallRecord)(nil).Clone() != nil || ToolCallLifecycleState("bogus").IsValid() {
		t.Fatal("nil clone / bogus enum check failed")
	}
	mc := NewInMemoryToolCallStore()
	if err := mc.Create(canceledCtx, cRec); !errors.Is(err, context.Canceled) {
		t.Fatal("mc canceled create")
	}
	if _, err := mc.Get(canceledCtx, "t", "c"); !errors.Is(err, context.Canceled) {
		t.Fatal("mc canceled get")
	}
	if _, err := mc.List(canceledCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatal("mc canceled list")
	}
	if err := mc.CompareAndSwap(canceledCtx, 1, cRec); !errors.Is(err, context.Canceled) {
		t.Fatal("mc canceled CAS")
	}
	if err := mc.Create(ctx, nil); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("mc nil create")
	}
	if err := mc.CompareAndSwap(ctx, 1, cRec); !errors.Is(err, ErrToolCallNotFound) {
		t.Fatal("mc missing CAS")
	}
}

func TestEligibilityAndToolCallInputValidationMatrixAndConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	tStore := NewInMemoryToolStore()
	_ = tStore.Put(ctx, &ToolDefinition{
		ID: "t-agent", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-agent", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Boundary: ToolContractBoundary{AutonomousPlanningLoop: true},
		Version:  VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	_ = tStore.Put(ctx, &ToolDefinition{
		ID: "t-draft", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-draft", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	_ = tStore.Put(ctx, &ToolDefinition{
		ID: "t-stale-rt", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-stale-rt", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(-10 * time.Minute), ExpiresAt: now.Add(-time.Minute)},
	})
	_ = tStore.Put(ctx, &ToolDefinition{
		ID: "t-ok", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-ok", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		InputContract: &ToolInputContract{
			ToolID: "t-ok", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{{Name: "host", FunctionalType: FunctionalTypeString, Required: true}},
		},
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
	})

	invoker := NewAuthContext("inv", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead, PermCmdrStudioHumanGateManage).
		WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("no", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	devAuth := NewAuthContext("dev", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-dev", "env-dev")
	recCtxRT1 := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "reconciler-rt-1", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1",
	})

	eligSvc := NewEligibilityService(tStore, nil).WithClock(func() time.Time { return now })
	// Eligibility negative matrix.
	rawTok := "gh" + "p_syntheticEligTok123456"
	for _, bad := range []EvaluateEligibilityRequest{
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CorrelationID: rawTok},
		{TenantRef: "tenant-a", ToolID: "bad/id", ToolVersion: "1.0.0"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "latest"},
		{TenantRef: "tenant-a", EnvironmentID: "env-dev", ToolID: "t-ok", ToolVersion: "1.0.0"},
		{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0", GovernAuthorityRef: rawTok},
		{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "missing", ToolVersion: "1.0.0"},
	} {
		if _, errEnv := eligSvc.EvaluateEligibility(ctx, invoker, bad); errEnv == nil {
			t.Fatalf("expected error for bad eligibility request %#v", bad)
		}
	}
	if _, errEnv := eligSvc.EvaluateEligibility(ctx, noPerm, EvaluateEligibilityRequest{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0"}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm eligibility must fail 403: %v", errEnv)
	}
	if _, errEnv := eligSvc.EvaluateEligibility(ctx, devAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0"}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env eligibility must return 404: %v", errEnv)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-agent", ToolVersion: "1.0.0"}); r.State != EligibilityStateIncompatible {
		t.Fatalf("anti-agent violation must be incompatible: %#v", r)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-draft", ToolVersion: "1.0.0", RequireAvailableReference: true}); r.State != EligibilityStateIncompatible {
		t.Fatalf("draft tool with RequireAvailableReference must be incompatible: %#v", r)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-stale-rt", ToolVersion: "1.0.0"}); r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("stale runtime must be runtime-unavailable: %#v", r)
	}
	if mapToolDepKindToStudioKind("integration") != StudioDepKindIntegration ||
		mapToolDepKindToStudioKind("secret-reference") != StudioDepKindSecretReference ||
		mapToolDepKindToStudioKind("unknown") != "" {
		t.Fatal("mapToolDepKindToStudioKind mismatch")
	}
	if _, errEnv := eligSvc.ListEligibilityAudit(ctx, noPerm, "tenant-a", ""); errEnv == nil {
		t.Fatal("no-perm ListEligibilityAudit must fail")
	}

	// ToolCallService input validation & CAP-STD-004 validation-pending path + MarkCallSubmitted / Reconcile / Cancel / Handoff negatives!
	inputSvc := NewDefaultToolInputService(tStore)
	callStore := NewInMemoryToolCallStore()
	callSvc := NewToolCallService(callStore, tStore, inputSvc, eligSvc).WithClock(func() time.Time { return now })

	// Missing required parameter -> validation-pending call state!
	vpCall, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "missing param test",
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
	})
	if errEnv != nil || vpCall.State != CallStateValidationPending || vpCall.RequestState != CallReqStateValidationPending {
		t.Fatalf("missing required input must produce validation-pending call: %#v err=%v", vpCall, errEnv)
	}
	// Bad PrepareToolCall inputs rejected:
	for _, bad := range []PrepareToolCallRequest{
		{TenantRef: "tenant-a", ToolID: "bad/id", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "latest", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "bad/p", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "bad/o", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "password=" + "syntheticPass99", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "bad/rt", ReturnOrigin: "/investigate/cases/case-1"},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", Targets: []string{rawTok}},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", RuntimeProviderRefs: []string{rawTok}},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", TraceRef: rawTok},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", GovernAuthorityRef: rawTok},
		{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", CorrelationID: rawTok},
	} {
		if _, errEnv := callSvc.PrepareToolCall(ctx, invoker, bad); errEnv == nil {
			t.Fatalf("expected PrepareToolCall error for %#v", bad)
		}
	}
	// MarkCallSubmitted / Reconcile / Cancel / Handoff negative checks:
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, invoker, "tenant-a", "env-prod", vpCall.CallID, ""); errEnv == nil {
		t.Fatal("cannot submit validation-pending call")
	}
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, invoker, "tenant-a", "env-prod", "missing", ""); errEnv == nil {
		t.Fatal("missing call submit must fail")
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(ctx, noPerm, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, EventID: "e1", RuntimeSource: "rt-1", TargetState: CallStateRunning, EventTime: now}); errEnv == nil {
		t.Fatal("unauthenticated reconcile must fail")
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, EventID: "e1", RuntimeSource: "rt-1", TargetState: "bogus", EventTime: now}); errEnv == nil {
		t.Fatal("bogus target state reconcile must fail")
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, EventID: "e1", RuntimeSource: "rt-1", TargetState: CallStateRunning, ProgressPercent: 150, EventTime: now}); errEnv == nil {
		t.Fatal("progress > 100 must fail")
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, EventID: "e1", RuntimeSource: "rt-1", TargetState: CallStateRunning, EventTime: now.Add(5 * time.Minute)}); errEnv == nil {
		t.Fatal("future event_time must fail")
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, EventID: "e1", RuntimeSource: "rt-1", TargetState: CallStateRunning, Message: rawTok, EventTime: now}); errEnv == nil {
		t.Fatal("secret in message must fail")
	}
	if _, errEnv := callSvc.RequestCancel(ctx, noPerm, CancelToolCallRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, Reason: "no perm"}); errEnv == nil {
		t.Fatal("no-perm cancel must fail")
	}
	if _, errEnv := callSvc.RequestCancel(ctx, invoker, CancelToolCallRequest{TenantRef: "tenant-a", CallID: vpCall.CallID, Reason: rawTok}); errEnv == nil {
		t.Fatal("secret in cancel reason must fail")
	}
	if _, errEnv := callSvc.PrepareCrossProductHandoff(ctx, invoker, "tenant-a", vpCall.CallID, "unknown-dest"); errEnv == nil {
		t.Fatal("unknown handoff destination must fail")
	}
	// Cancel validation-pending -> terminal cancelled; second cancel must fail!
	if c, errEnv := callSvc.RequestCancel(ctx, invoker, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: vpCall.CallID, Reason: "cancel vp"}); errEnv != nil || c.State != CallStateCancelled {
		t.Fatalf("cancel validation-pending failed: %#v err=%v", c, errEnv)
	}
	if _, errEnv := callSvc.RequestCancel(ctx, invoker, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: vpCall.CallID, Reason: "again"}); errEnv == nil {
		t.Fatal("cannot cancel already-terminal call")
	}
	// Partial handoff + CanonicalToolCallProvenanceVerifier mismatch branches:
	okCall, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-9", Reason: "run ok",
		Bindings:      []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "h1"}},
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-9", CorrelationID: "corr-ok-9",
	})
	if errEnv != nil || okCall.State != CallStateReady {
		t.Fatalf("prepare okCall failed: %#v err=%v", okCall, errEnv)
	}
	_, _ = callSvc.MarkCallSubmitted(ctx, invoker, "tenant-a", "env-prod", okCall.CallID, "corr-ok-9")
	_, _ = callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID,
		EventID: "ev-p", RuntimeSource: "rt-1", TargetState: CallStatePartial, ProgressPercent: 60, EventTime: now.Add(time.Second),
	})
	if pkg, errEnv := callSvc.PrepareCrossProductHandoff(ctx, invoker, "tenant-a", okCall.CallID, "command"); errEnv != nil || pkg.State != HandoffStatePartial {
		t.Fatalf("expected partial handoff: %#v err=%v", pkg, errEnv)
	}
	ver := NewCanonicalToolCallProvenanceVerifier(callStore)
	if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID,
		ToolID: "t-ok", ToolVersion: "1.0.0", CallerPrincipalID: "wrong-caller", RuntimeSource: "rt-1", CorrelationID: "corr-ok-9", InputRefs: okCall.InputRefs,
	}); r.Verified {
		t.Fatal("mismatched caller must fail VerifyToolCall")
	}
	if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID,
		ToolID: "t-ok", ToolVersion: "1.0.0", CallerPrincipalID: "inv", RuntimeSource: "rt-1", CorrelationID: "corr-ok-9", InputRefs: []string{"param:tampered"},
	}); r.Verified {
		t.Fatal("mismatched input_refs must fail VerifyToolCall")
	}
	if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID,
		ToolID: "t-ok", ToolVersion: "1.0.0", CallerPrincipalID: "inv", RuntimeSource: "rt-1", CorrelationID: "corr-ok-9",
		InputRefs: okCall.InputRefs, StartedAt: now.Add(-10 * time.Minute),
	}); r.Verified {
		t.Fatal("backdated started_at must fail VerifyToolCall")
	}

	// Concurrent reads & writes under -race across EligibilityService and ToolCallService!
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0"})
			_, _ = callSvc.InspectToolCall(ctx, invoker, "tenant-a", okCall.CallID)
			_, _ = callSvc.ListToolCalls(ctx, invoker, "tenant-a")
		}()
	}
	wg.Wait()

	// Additional branch coverage for validToolCallRuntimeTransition, fallback bindings, and OpenOwningSurface 404.
	for _, pair := range [][2]ToolCallLifecycleState{
		{CallStateReady, CallStateQueued},
		{CallStateQueued, CallStateAccepted},
		{CallStateAccepted, CallStateRunning},
		{CallStatePartial, CallStateCompleted},
		{CallStateCompleted, CallStateFailed},
		{CallStatePrepared, CallStateRunning},
	} {
		_ = validToolCallRuntimeTransition(pair[0], pair[1])
	}
	noInputSvc := NewToolCallService(nil, tStore, nil, eligSvc).WithClock(func() time.Time { return now })
	if _, errEnv := noInputSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-10", Reason: "nil inputs fail closed",
		Bindings:      []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "x"}},
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-10",
	}); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime {
		t.Fatalf("nil ToolInputService must fail closed 503 (P0-2), got %v", errEnv)
	}
	if _, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-10", Reason: "bad binding",
		Bindings:      []InputBinding{{ParameterName: "bad/p", SourceType: BindingSourceLiteral, Value: "x"}},
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-10",
	}); errEnv == nil {
		t.Fatal("invalid parameter_name in PrepareToolCall must fail")
	}
	if _, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-10", Reason: "bad secret ref",
		Bindings:      []InputBinding{{ParameterName: "sec", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{RefID: rawTok}}},
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-10",
	}); errEnv == nil {
		t.Fatal("raw token in secret ref id in PrepareToolCall must fail")
	}
	// Verify nil EligibilityService fails closed on PrepareToolCall.
	nilEligCallSvc := NewToolCallService(nil, tStore, nil, nil)
	if _, errEnv := nilEligCallSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-10", Reason: "nil elig",
		RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-10",
	}); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime {
		t.Fatalf("nil EligibilityService must fail closed 503, got %v", errEnv)
	}
}

type plainToolStore struct{ inner ToolStore }

func (p plainToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	return p.inner.Get(ctx, tenantID, toolID)
}
func (p plainToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	return p.inner.Create(ctx, tool)
}
func (p plainToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	return p.inner.UpdateDraft(ctx, tenantID, toolID, mutate)
}
func (p plainToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	return p.inner.UpdateRuntimeAvailability(ctx, tenantID, toolID, status)
}
func (p plainToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	return p.inner.Put(ctx, tool)
}
func (p plainToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	return p.inner.Delete(ctx, tenantID, toolID)
}
func (p plainToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	return p.inner.List(ctx, tenantID)
}

func TestPR255ChangedSecurityCriticalBranchCoverage(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	tmp := t.TempDir()
	rawTok := "gh" + "p_syntheticCovTok123456789"

	// 1. eligibility.go branches: nil store, plain non-versioned ToolStore, sensitive dep/binding, multi-env mismatch, empty health status, required unavailable dep, ListEligibilityAudit multi-tenant.
	if toolRequiresSensitiveInvoke(nil, nil) {
		t.Fatal("nil tool must not require sensitive invoke")
	}
	if !toolRequiresSensitiveInvoke(&ToolDefinition{Dependencies: []Dependency{{Kind: "secret_reference", RefID: "s1"}}}, nil) {
		t.Fatal("secret_reference dep must require sensitive invoke")
	}
	if !toolRequiresSensitiveInvoke(&ToolDefinition{}, []InputBinding{{SourceType: BindingSourceSecretRef}}) {
		t.Fatal("secret binding must require sensitive invoke")
	}
	multiAuth := NewAuthContext("m1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioAssuranceApprove,
		PermStudioControlRoomRead, PermCmdrStudioHumanGateManage).
		WithEnvironment("", "env-prod", "env-dev")
	msspAuth := NewAuthContext("mssp", "tenant-mssp", []string{"tenant-mssp", "tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermCmdrStudioHumanGateManage).
		WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("np", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	devAuth := NewAuthContext("dev", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead, PermCmdrStudioHumanGateManage).
		WithEnvironment("env-dev", "env-dev")
	recCtxProd := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "rec-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt",
	})
	recCtxDev := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "rec-dev", TenantID: "tenant-a", EnvironmentID: "env-dev", RuntimeSource: "rt",
	})

	nilElig := NewEligibilityService(nil, nil)
	if _, errEnv := nilElig.EvaluateEligibility(ctx, multiAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", ToolID: "x", ToolVersion: "1.0.0"}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("nil tool store eligibility must 404: %v", errEnv)
	}
	baseTS := NewInMemoryToolStore()
	_ = baseTS.Put(ctx, &ToolDefinition{
		ID: "t-unv", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-unv", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Dependencies: []Dependency{{Kind: "tool", RefID: "other"}, {Kind: "runtime", RefID: "rt-missing"}},
	})
	_ = baseTS.Put(ctx, &ToolDefinition{
		ID: "t-b", TenantID: "tenant-b", Name: "t-b", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	plainElig := NewEligibilityService(plainToolStore{inner: baseTS}, NewDependencyBoundaryService(nil, nil, nil)).WithClock(func() time.Time { return now })
	if _, errEnv := plainElig.EvaluateEligibility(ctx, multiAuth, EvaluateEligibilityRequest{TenantRef: "tenant-b", ToolID: "t-b", ToolVersion: "1.0.0"}); errEnv == nil {
		t.Fatal("cross-tenant eligibility must fail")
	}
	if _, errEnv := plainElig.EvaluateEligibility(ctx, multiAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", ToolID: "t-unv", ToolVersion: "9.9.9"}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("mismatched version on plain ToolStore must 404: %v", errEnv)
	}
	if _, errEnv := plainElig.EvaluateEligibility(ctx, multiAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", ToolID: "t-unv", ToolVersion: "1.0.0"}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("multi-env mismatch must 403: %v", errEnv)
	}
	// Missing required runtime dependency returns runtime-unavailable!
	if r, errEnv := plainElig.EvaluateEligibility(ctx, multiAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-unv", ToolVersion: "1.0.0"}); errEnv != nil || r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("missing required dep must be runtime-unavailable: %#v err=%v", r, errEnv)
	}
	authB := NewAuthContext("b1", "tenant-b", []string{"tenant-b"}, PermStudioLibraryRead, PermStudioDeploymentManage)
	_, _ = plainElig.EvaluateEligibility(ctx, authB, EvaluateEligibilityRequest{TenantRef: "tenant-b", ToolID: "t-b", ToolVersion: "1.0.0"})
	if _, errEnv := plainElig.ListEligibilityAudit(ctx, multiAuth, "tenant-b", ""); errEnv == nil {
		t.Fatal("cross-tenant ListEligibilityAudit must fail")
	}
	if aList, errEnv := plainElig.ListEligibilityAudit(ctx, multiAuth, "tenant-a", ""); errEnv != nil || len(aList) != 1 {
		t.Fatalf("tenant-a eligibility audit should skip tenant-b: len=%d err=%v", len(aList), errEnv)
	}

	// 2. unified_store.go branches: persist failure rollbacks, invalid snapshot entries, multi-tenant sort, OpenOwningSurface errors, non-empty dir rename.
	nonEmptyDir := filepath.Join(tmp, "nonempty-dir")
	_ = os.MkdirAll(filepath.Join(nonEmptyDir, "child"), 0o750)
	if err := writeStudioSnapshotAtomic(nonEmptyDir, []byte("{}"), 1024); err == nil {
		t.Fatal("rename onto non-empty dir must fail")
	}
	for name, content := range map[string]string{
		"bad_asset.json":    `{"schema_version":1,"assets":[{"id":"","tenant_id":"t1"}]}`,
		"bad_asset_v.json":  `{"schema_version":1,"versions":[{"id":"a1","tenant_id":"t1"}]}`,
		"dup_asset_v.json":  `{"schema_version":1,"versions":[{"id":"a1","tenant_id":"t1","version":{"semver":"1.0.0"}},{"id":"a1","tenant_id":"t1","version":{"semver":"1.0.0"}}]}`,
		"bad_asset_v2.json": `{"schema_version":1,"versions":[{"id":"","tenant_id":"t1","version":{"semver":"1.0.0"}}]}`,
	} {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := NewFileCatalogStore(p); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("%s must fail corrupt catalog snapshot, got %v", name, err)
		}
	}
	for name, content := range map[string]string{
		"bad_tool.json":    `{"schema_version":1,"tools":[{"id":"","tenant_id":"t1"}]}`,
		"bad_tool_v.json":  `{"schema_version":1,"versions":[{"id":"t1","tenant_id":"t1"}]}`,
		"dup_tool_v.json":  `{"schema_version":1,"versions":[{"id":"t1","tenant_id":"t1","version":{"semver":"1.0.0"}},{"id":"t1","tenant_id":"t1","version":{"semver":"1.0.0"}}]}`,
		"bad_tool_v2.json": `{"schema_version":1,"versions":[{"id":"","tenant_id":"t1","version":{"semver":"1.0.0"}}]}`,
	} {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := NewFileToolStore(p); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("%s must fail corrupt tool snapshot, got %v", name, err)
		}
	}

	// FileCatalogStore & FileToolStore multi-tenant sorting + oversized persist rollback!
	fc, _ := NewFileCatalogStore(filepath.Join(tmp, "sort-cat.json"))
	ft, _ := NewFileToolStore(filepath.Join(tmp, "sort-tool.json"))
	for _, tid := range []string{"tenant-b", "tenant-a"} {
		for _, aid := range []string{"id-2", "id-1"} {
			_ = fc.Put(ctx, &Asset{ID: aid, TenantID: tid, Type: AssetKindSkill, Name: aid, LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, Owner: Owner{OwnerID: "o", OwnerName: "O"}})
			_ = ft.Put(ctx, &ToolDefinition{ID: aid, TenantID: tid, Name: aid, Purpose: "p", Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft})
		}
	}
	fc.maxSnapshotBytes = 16
	if err := fc.Put(ctx, &Asset{ID: "x", TenantID: "tenant-a", Type: AssetKindSkill, Name: "x", LifecycleState: LifecycleStateDraft, Version: VersionInfo{SemVer: "1.0.0"}}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized Put: %v", err)
	}
	if _, err := fc.Create(ctx, &Asset{ID: "x2", TenantID: "tenant-a", Type: AssetKindSkill, Name: "x2", LifecycleState: LifecycleStateDraft, Version: VersionInfo{SemVer: "1.0.0"}}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized Create: %v", err)
	}
	if _, err := fc.Update(ctx, "tenant-a", "id-1", 1, false, func(a *Asset) error { a.Description = "x"; return nil }); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized Update: %v", err)
	}
	if _, err := fc.CompareAndSwap(ctx, 1, &Asset{ID: "id-1", TenantID: "tenant-a", Type: AssetKindSkill, Name: "id-1", LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, Owner: Owner{OwnerID: "o", OwnerName: "O"}}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized CAS: %v", err)
	}
	if _, err := fc.RegisterVersion(ctx, &Asset{ID: "id-1", TenantID: "tenant-a", Type: AssetKindSkill, Name: "id-1", LifecycleState: LifecycleStatePublished, Version: VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now, IsImmutable: true}, Owner: Owner{OwnerID: "o", OwnerName: "O"}}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized RegisterVersion: %v", err)
	}
	if _, _, err := fc.RecordSupersessionAtomic(ctx, "tenant-a", "id-1", "id-2", func(o, n *Asset, _ []*Asset) error { o.Supersession.IsSuperseded = true; return nil }); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized Supersession: %v", err)
	}
	if err := fc.Delete(ctx, "tenant-a", "id-1"); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("fc oversized Delete: %v", err)
	}

	ft.maxSnapshotBytes = 16
	if err := ft.Create(ctx, &ToolDefinition{ID: "nx", TenantID: "tenant-a", Name: "nx", Purpose: "p", Version: VersionInfo{SemVer: "1.0.0"}, FunctionalState: ToolStateDraft}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized Create: %v", err)
	}
	if _, err := ft.UpdateDraft(ctx, "tenant-a", "id-1", func(d *ToolDefinition) error { d.Purpose = "x"; return nil }); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized UpdateDraft: %v", err)
	}
	if err := ft.UpdateRuntimeAvailability(ctx, "tenant-a", "id-1", RuntimeAvailabilityStatus{HealthStatus: "unavailable", CheckedAt: now}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized UpdateRuntimeAvailability: %v", err)
	}
	if err := ft.Put(ctx, &ToolDefinition{ID: "nx2", TenantID: "tenant-a", Name: "nx2", Purpose: "p", Version: VersionInfo{SemVer: "1.0.0"}, FunctionalState: ToolStateDraft}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized Put: %v", err)
	}
	if err := ft.Delete(ctx, "tenant-a", "id-1"); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized Delete: %v", err)
	}
	if err := ft.RegisterVersion(ctx, &ToolDefinition{ID: "id-1", TenantID: "tenant-a", Name: "id-1", Purpose: "p", Version: VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("ft oversized RegisterVersion: %v", err)
	}

	// UnifiedStudioStore error forwarding + OpenOwningSurface negative paths!
	uMem := NewInMemoryUnifiedStudioStore()
	if err := mirrorToolIntoCatalog(ctx, uMem.catalog.(*InMemoryStore), nil, false); err != nil {
		t.Fatal("nil mirror must no-op")
	}
	if err := uMem.ToolStore().Create(ctx, nil); err == nil {
		t.Fatal("nil create must fail")
	}
	if _, err := uMem.ToolStore().UpdateDraft(ctx, "tenant-a", "missing", func(*ToolDefinition) error { return nil }); err == nil {
		t.Fatal("missing UpdateDraft must fail")
	}
	if err := uMem.ToolStore().UpdateRuntimeAvailability(ctx, "tenant-a", "missing", RuntimeAvailabilityStatus{}); err == nil {
		t.Fatal("missing UpdateRuntimeAvailability must fail")
	}
	if err := uMem.ToolStore().Put(ctx, nil); err == nil {
		t.Fatal("nil Put must fail")
	}
	if err := uMem.ToolStore().Delete(ctx, "bad/t", "id"); err == nil {
		t.Fatal("bad Delete must fail")
	}
	if err := uMem.ToolStore().RegisterVersion(ctx, nil); err == nil {
		t.Fatal("nil RegisterVersion must fail")
	}
	fac := NewLibraryCatalogFacade(NewCatalogService(uMem.CatalogStore()), nil)
	if _, errEnv := fac.OpenOwningSurface(ctx, multiAuth, "tenant-a", "missing", "/studio", nil, rawTok); errEnv == nil {
		t.Fatal("secret corr in OpenOwningSurface must fail")
	}
	if _, errEnv := fac.OpenOwningSurface(ctx, multiAuth, "tenant-a", "missing", "/studio", nil, ""); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("missing OpenOwningSurface must 404: %v", errEnv)
	}

	// 3. tool_call.go branches: FileToolCallStore invalid entry + multi-tenant sort + Prepare/Submit/Reconcile/Cancel/Handoff full error matrix!
	badCallSnap := filepath.Join(tmp, "badcall.json")
	_ = os.WriteFile(badCallSnap, []byte(`{"schema_version":1,"calls":[{"call_id":"","tenant_id":"t1","state":"ready"}]}`), 0o600)
	if _, err := NewFileToolCallStore(badCallSnap); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("invalid call snapshot entry: %v", err)
	}
	fCall, _ := NewFileToolCallStore(filepath.Join(tmp, "sort-call.json"))
	_ = fCall.Create(ctx, &ToolCallRecord{CallID: "c2", TenantID: "tenant-b", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/c2", State: CallStateReady, Version: 1})
	_ = fCall.Create(ctx, &ToolCallRecord{CallID: "c1", TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/c1", State: CallStateReady, Version: 1})
	fCall.maxSnapshotBytes = 32
	if err := fCall.CompareAndSwap(ctx, 1, &ToolCallRecord{CallID: "c1", TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/c1", State: CallStateQueued, Version: 2}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("oversized FileToolCallStore CAS: %v", err)
	}

	// PrepareToolCall across runtime-unavailable, rejected, MSSP, no-perm, bad masked_value, validated bindings!
	ts2 := NewInMemoryToolStore()
	_ = ts2.Put(ctx, &ToolDefinition{
		ID: "t-ok", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-ok", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		InputContract: &ToolInputContract{
			ToolID: "t-ok", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{
				{Name: "host", FunctionalType: FunctionalTypeString, Required: true},
			},
		},
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
	})
	_ = ts2.Put(ctx, &ToolDefinition{
		ID: "t-down", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-down", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		InputContract:       &ToolInputContract{ToolID: "t-down", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod"},
		RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now},
	})
	_ = ts2.Put(ctx, &ToolDefinition{
		ID: "t-dis", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-dis", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDisabled,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		InputContract: &ToolInputContract{ToolID: "t-dis", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod"},
	})
	elig2 := NewEligibilityService(ts2, nil).WithClock(func() time.Time { return now })
	in2 := NewDefaultToolInputService(ts2)
	cs2 := NewToolCallService(NewInMemoryToolCallStore(), ts2, in2, elig2).WithClock(func() time.Time { return now })

	if _, errEnv := cs2.PrepareToolCall(ctx, msspAuth, PrepareToolCallRequest{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"}); errEnv == nil || errEnv.Code != ErrorCodeCrossTenantMutationForbidden {
		t.Fatalf("MSSP PrepareToolCall must fail 403: %v", errEnv)
	}
	if _, errEnv := cs2.PrepareToolCall(ctx, noPerm, PrepareToolCallRequest{TenantRef: "tenant-a", ToolID: "t-ok", ToolVersion: "1.0.0", CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1"}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm PrepareToolCall must fail 403: %v", errEnv)
	}
	if _, errEnv := cs2.PrepareToolCall(ctx, multiAuth, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
		Bindings: []InputBinding{{ParameterName: "s", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-1", MaskedValue: rawTok}}},
	}); errEnv == nil {
		t.Fatal("raw secret in MaskedValue must fail")
	}
	// Runtime-unavailable & Rejected calls + CAP-STD-016 HandoffStateBlocked!
	downCall, errEnv := cs2.PrepareToolCall(ctx, multiAuth, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-down", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
	})
	if errEnv != nil || downCall.State != CallStateRuntimeUnavailable {
		t.Fatalf("expected runtime-unavailable call: %#v err=%v", downCall, errEnv)
	}
	disCall, errEnv := cs2.PrepareToolCall(ctx, multiAuth, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-dis", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
	})
	if errEnv != nil || disCall.State != CallStateRejected {
		t.Fatalf("expected rejected call: %#v err=%v", disCall, errEnv)
	}
	if blkPkg, errEnv := cs2.PrepareCrossProductHandoff(ctx, multiAuth, "tenant-a", disCall.CallID, "investigate"); errEnv != nil || blkPkg.State != HandoffStateBlocked {
		t.Fatalf("expected HandoffStateBlocked: %#v err=%v", blkPkg, errEnv)
	}
	// Validated literal binding call -> ready!
	okCall, errEnv := cs2.PrepareToolCall(ctx, multiAuth, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
		Bindings: []InputBinding{
			{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "h1"},
		},
	})
	if errEnv != nil || okCall.State != CallStateReady {
		t.Fatalf("validated ready call failed: %#v err=%v", okCall, errEnv)
	}

	// MarkCallSubmitted, ReconcileRuntimeStatus, RequestCancel, ListToolCalls, PrepareCrossProductHandoff negative guards!
	if _, errEnv := cs2.MarkCallSubmitted(ctx, msspAuth, "tenant-a", "env-prod", okCall.CallID, ""); errEnv == nil {
		t.Fatal("MSSP submit must fail")
	}
	if _, errEnv := cs2.MarkCallSubmitted(ctx, noPerm, "tenant-a", "env-prod", okCall.CallID, ""); errEnv == nil {
		t.Fatal("no-perm submit must fail")
	}
	if _, errEnv := cs2.MarkCallSubmitted(ctx, multiAuth, "tenant-a", "*", okCall.CallID, ""); errEnv == nil {
		t.Fatal("wildcard env submit must fail")
	}
	if _, errEnv := cs2.MarkCallSubmitted(ctx, multiAuth, "tenant-a", "env-prod", "bad/id", ""); errEnv == nil {
		t.Fatal("bad call id submit must fail")
	}
	if _, errEnv := cs2.MarkCallSubmitted(ctx, devAuth, "tenant-a", "env-dev", okCall.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env submit must 404: %v", errEnv)
	}
	if _, errEnv := cs2.MarkCallSubmitted(ctx, multiAuth, "tenant-a", "env-dev", okCall.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("multi-env mismatch submit must 403: %v", errEnv)
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, msspAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, EventTime: now}); errEnv == nil {
		t.Fatal("MSSP reconcile must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "*", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, EventTime: now}); errEnv == nil {
		t.Fatal("wildcard env reconcile must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxDev, devAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, EventTime: now}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env reconcile must 404: %v", errEnv)
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, EventTime: now}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("multi-env mismatch reconcile must 403: %v", errEnv)
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, EventTime: now.Add(-time.Minute)}); errEnv == nil {
		t.Fatal("backdated event_time before CreatedAt must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, Warnings: []string{rawTok}, EventTime: now}); errEnv == nil {
		t.Fatal("secret in warnings must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, Errors: []string{rawTok}, EventTime: now}); errEnv == nil {
		t.Fatal("secret in errors must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: okCall.CallID, EventID: "e1", RuntimeSource: "rt", TargetState: CallStateQueued, ProducedRefs: []string{rawTok}, EventTime: now}); errEnv == nil {
		t.Fatal("secret in produced_refs must fail")
	}
	if _, errEnv := cs2.ReconcileRuntimeStatus(recCtxProd, multiAuth, ReconcileRuntimeStatusRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: disCall.CallID, EventID: "e-term", RuntimeSource: "rt", TargetState: CallStateRunning, EventTime: now}); errEnv == nil {
		t.Fatal("reconciling terminal call must fail")
	}
	if _, errEnv := cs2.RequestCancel(ctx, msspAuth, CancelToolCallRequest{TenantRef: "tenant-a", CallID: okCall.CallID, Reason: "mssp"}); errEnv == nil {
		t.Fatal("MSSP cancel must fail")
	}
	if _, errEnv := cs2.RequestCancel(ctx, multiAuth, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "*", CallID: okCall.CallID, Reason: "wc"}); errEnv == nil {
		t.Fatal("wildcard env cancel must fail")
	}
	if _, errEnv := cs2.RequestCancel(ctx, multiAuth, CancelToolCallRequest{TenantRef: "tenant-a", CallID: "bad/id", Reason: "bad"}); errEnv == nil {
		t.Fatal("bad call id cancel must fail")
	}
	if _, errEnv := cs2.RequestCancel(ctx, devAuth, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", CallID: okCall.CallID, Reason: "dev"}); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env cancel must 404: %v", errEnv)
	}
	if _, errEnv := cs2.RequestCancel(ctx, multiAuth, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-dev", CallID: okCall.CallID, Reason: "mismatch"}); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("multi-env mismatch cancel must 403: %v", errEnv)
	}
	if _, errEnv := cs2.ListToolCalls(ctx, noPerm, "tenant-a"); errEnv == nil {
		t.Fatal("no-perm ListToolCalls must fail")
	}
	if _, errEnv := cs2.PrepareCrossProductHandoff(ctx, noPerm, "tenant-a", okCall.CallID, "investigate"); errEnv == nil {
		t.Fatal("no-perm handoff must fail")
	}
	if _, errEnv := cs2.PrepareCrossProductHandoff(ctx, multiAuth, "tenant-a", "missing", "investigate"); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("missing call handoff must 404: %v", errEnv)
	}
}
