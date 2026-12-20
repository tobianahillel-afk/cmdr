package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

func TestLot3_STD02_MultiInstanceNoLostWritesAcrossAllStudioFileStores(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// 1. FileCatalogStore: two independent instances sharing the exact same file path!
	catPath := filepath.Join(tmp, "multi-cat.json")
	cat1, err := NewFileCatalogStore(catPath)
	if err != nil {
		t.Fatal(err)
	}
	cat2, err := NewFileCatalogStore(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, e := cat1.Create(ctx, &Asset{
				ID: fmt.Sprintf("skill-a-%02d", idx), TenantID: "tenant-a", Type: AssetKindSkill,
				Name: fmt.Sprintf("skill-a-%02d", idx), DisplayName: "A", LifecycleState: LifecycleStateDraft,
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
				Owner:   Owner{OwnerID: "o1", OwnerName: "O1"}, CreatedAt: now, UpdatedAt: now,
			})
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			_, e := cat2.Create(ctx, &Asset{
				ID: fmt.Sprintf("skill-b-%02d", idx), TenantID: "tenant-a", Type: AssetKindSkill,
				Name: fmt.Sprintf("skill-b-%02d", idx), DisplayName: "B", LifecycleState: LifecycleStateDraft,
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
				Owner:   Owner{OwnerID: "o2", OwnerName: "O2"}, CreatedAt: now, UpdatedAt: now,
			})
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("STD-02 FileCatalogStore multi-instance create error: %v", e)
	}
	if list1, err := cat1.List(ctx, "tenant-a"); err != nil || len(list1) != 12 {
		t.Fatalf("STD-02 FileCatalogStore instance 1 lost writes: len=%d err=%v", len(list1), err)
	}
	if list2, err := cat2.List(ctx, "tenant-a"); err != nil || len(list2) != 12 {
		t.Fatalf("STD-02 FileCatalogStore instance 2 lost writes: len=%d err=%v", len(list2), err)
	}
	// Competing CAS across instances on skill-a-00 -> exactly 1 wins, 1 gets ErrConcurrencyConflict!
	a0, err := cat1.Get(ctx, "tenant-a", "skill-a-00")
	if err != nil {
		t.Fatal(err)
	}
	var wins, conflicts int32
	var wgCAS sync.WaitGroup
	for idx, st := range []*FileCatalogStore{cat1, cat2} {
		wgCAS.Add(1)
		go func(i int, target *FileCatalogStore) {
			defer wgCAS.Done()
			next := a0.Clone()
			next.Description = fmt.Sprintf("winner-%d", i)
			_, e := target.CompareAndSwap(ctx, a0.Revision, next)
			if e == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(e, ErrConcurrencyConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected catalog CAS error: %v", e)
			}
		}(idx, st)
	}
	wgCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("STD-02/R-01 FileCatalogStore competing CAS: wins=%d conflicts=%d", wins, conflicts)
	}

	// 2. FileToolStore: two independent instances sharing the exact same file path!
	toolPath := filepath.Join(tmp, "multi-tools.json")
	ts1, err := NewFileToolStore(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	ts2, err := NewFileToolStore(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	var wgT sync.WaitGroup
	errT := make(chan error, 12)
	for i := 0; i < 6; i++ {
		wgT.Add(2)
		go func(idx int) {
			defer wgT.Done()
			if e := ts1.Create(ctx, &ToolDefinition{
				ID: fmt.Sprintf("tool-a-%02d", idx), TenantID: "tenant-a", Name: fmt.Sprintf("ta-%d", idx), Purpose: "p",
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
			}); e != nil {
				errT <- e
			}
		}(i)
		go func(idx int) {
			defer wgT.Done()
			if e := ts2.Create(ctx, &ToolDefinition{
				ID: fmt.Sprintf("tool-b-%02d", idx), TenantID: "tenant-a", Name: fmt.Sprintf("tb-%d", idx), Purpose: "p",
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
			}); e != nil {
				errT <- e
			}
		}(i)
	}
	wgT.Wait()
	close(errT)
	for e := range errT {
		t.Fatalf("STD-02 FileToolStore multi-instance create error: %v", e)
	}
	if list, err := ts1.List(ctx, "tenant-a"); err != nil || len(list) != 12 {
		t.Fatalf("STD-02 FileToolStore lost writes: len=%d err=%v", len(list), err)
	}

	// 3. FileToolCallStore: two independent instances sharing the exact same file path + competing CAS!
	callPath := filepath.Join(tmp, "multi-calls.json")
	cs1, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatal(err)
	}
	cs2, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatal(err)
	}
	var wgC sync.WaitGroup
	errC := make(chan error, 12)
	for i := 0; i < 5; i++ {
		wgC.Add(2)
		go func(idx int) {
			defer wgC.Done()
			if e := cs1.Create(ctx, &ToolCallRecord{
				CallID: fmt.Sprintf("call-a-%02d", idx), TenantID: "tenant-a", ToolID: "tool-1", ToolVersion: "1.0.0",
				RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", State: CallStateReady, Version: 1, CreatedAt: now, UpdatedAt: now,
			}); e != nil {
				errC <- e
			}
		}(i)
		go func(idx int) {
			defer wgC.Done()
			if e := cs2.Create(ctx, &ToolCallRecord{
				CallID: fmt.Sprintf("call-b-%02d", idx), TenantID: "tenant-a", ToolID: "tool-1", ToolVersion: "1.0.0",
				RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", State: CallStateReady, Version: 1, CreatedAt: now, UpdatedAt: now,
			}); e != nil {
				errC <- e
			}
		}(i)
	}
	wgC.Wait()
	close(errC)
	for e := range errC {
		t.Fatalf("STD-02 FileToolCallStore multi-instance create error: %v", e)
	}
	if list, err := cs2.List(ctx, "tenant-a"); err != nil || len(list) != 10 {
		t.Fatalf("STD-02 FileToolCallStore lost writes: len=%d err=%v", len(list), err)
	}
	wins, conflicts = 0, 0
	var wgCCAS sync.WaitGroup
	for idx, st := range []*FileToolCallStore{cs1, cs2} {
		wgCCAS.Add(1)
		go func(i int, target *FileToolCallStore) {
			defer wgCCAS.Done()
			next := &ToolCallRecord{
				CallID: "call-a-00", TenantID: "tenant-a", ToolID: "tool-1", ToolVersion: "1.0.0",
				RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1", State: CallStateQueued, Version: 2, CreatedAt: now, UpdatedAt: now.Add(time.Second),
			}
			e := target.CompareAndSwap(ctx, 1, next)
			if e == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(e, ErrConcurrencyConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected call CAS error: %v", e)
			}
		}(idx, st)
	}
	wgCCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("STD-02/R-01 FileToolCallStore competing CAS: wins=%d conflicts=%d", wins, conflicts)
	}

	// 4. FileToolOutputContractStore: two independent instances sharing the exact same file path!
	outPath := filepath.Join(tmp, "multi-out.json")
	os1, err := NewFileToolOutputContractStore(outPath)
	if err != nil {
		t.Fatal(err)
	}
	os2, err := NewFileToolOutputContractStore(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var wgO sync.WaitGroup
	errO := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wgO.Add(2)
		go func(idx int) {
			defer wgO.Done()
			if e := os1.Put(ctx, ToolOutputContract{
				TenantID: "tenant-a", ToolID: fmt.Sprintf("t-a-%d", idx), ToolVersion: "1.0.0",
				Fields: []OutputFieldDefinition{{Name: "host", FunctionalType: "string", Required: true}},
			}); e != nil {
				errO <- e
			}
		}(i)
		go func(idx int) {
			defer wgO.Done()
			if e := os2.Put(ctx, ToolOutputContract{
				TenantID: "tenant-a", ToolID: fmt.Sprintf("t-b-%d", idx), ToolVersion: "1.0.0",
				Fields: []OutputFieldDefinition{{Name: "host", FunctionalType: "string", Required: true}},
			}); e != nil {
				errO <- e
			}
		}(i)
	}
	wgO.Wait()
	close(errO)
	for e := range errO {
		t.Fatalf("STD-02 FileToolOutputContractStore multi-instance put error: %v", e)
	}
	for i := 0; i < 4; i++ {
		if _, err := os1.Get(ctx, "tenant-a", fmt.Sprintf("t-b-%d", i)); err != nil {
			t.Fatalf("STD-02 os1 missing contract written by os2: %v", err)
		}
		if _, err := os2.Get(ctx, "tenant-a", fmt.Sprintf("t-a-%d", i)); err != nil {
			t.Fatalf("STD-02 os2 missing contract written by os1: %v", err)
		}
	}
}

func TestLot3_STD03_UnifiedStudioStoreWALRecoveryAndOwnershipEnforcement(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 16, 30, 0, 0, time.UTC)
	tmp := t.TempDir()
	catPath := filepath.Join(tmp, "u-cat.json")
	toolPath := filepath.Join(tmp, "u-tools.json")

	u1, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-instance concurrent UnifiedStudioStore writes: zero divergence between ToolStore and CatalogStore!
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if e := u1.ToolStore().Create(ctx, &ToolDefinition{
				ID: fmt.Sprintf("u-tool-1-%d", idx), TenantID: "tenant-a", Name: fmt.Sprintf("ut1-%d", idx), Purpose: "p",
				Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
				CreatedAt: now, UpdatedAt: now,
			}); e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if e := u2.ToolStore().Create(ctx, &ToolDefinition{
				ID: fmt.Sprintf("u-tool-2-%d", idx), TenantID: "tenant-a", Name: fmt.Sprintf("ut2-%d", idx), Purpose: "p",
				Owner: Owner{OwnerID: "o2", OwnerName: "O2"}, ExecutionNature: ExecutionNatureDeterministic,
				Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
				CreatedAt: now, UpdatedAt: now,
			}); e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("STD-03 multi-instance UnifiedStudioStore create failed: %v", e)
	}
	toolsAll, err := u1.ToolStore().List(ctx, "tenant-a")
	if err != nil || len(toolsAll) != 8 {
		t.Fatalf("expected 8 tools, got %d err=%v", len(toolsAll), err)
	}
	catsAll, err := u2.CatalogStore().List(ctx, "tenant-a")
	if err != nil || len(catsAll) != 8 {
		t.Fatalf("expected 8 mirrored catalog assets, got %d err=%v", len(catsAll), err)
	}

	// 2. STD-03 Crash Injection between toolPath rename and catalogPath rename -> WAL recovers deterministically on reopen!
	injectedErr := errors.New("simulated-power-loss-after-tool-commit")
	u1.afterToolCommitHook = func() error { return injectedErr }
	err = u1.ToolStore().Create(ctx, &ToolDefinition{
		ID: "tool-wal-crash", TenantID: "tenant-a", Name: "wal-crash", Purpose: "must survive mid-commit crash",
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
		CreatedAt: now, UpdatedAt: now,
	})
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected simulated crash error, got %v", err)
	}
	u1.afterToolCommitHook = nil
	// Verify WAL file exists on disk right after crash!
	if _, statErr := os.Stat(u1.walPath()); statErr != nil {
		t.Fatalf("STD-03: expected uncommitted WAL file on disk after crash, stat err=%v", statErr)
	}
	// Reopen brand-new UnifiedStudioStore -> WAL MUST replay and synchronize BOTH toolPath and catalogPath, then remove WAL!
	recovered, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatalf("STD-03: WAL recovery on reopen failed: %v", err)
	}
	if _, statErr := os.Stat(recovered.walPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("STD-03: WAL file must be deleted after recovery, got statErr=%v", statErr)
	}
	if recTool, err := recovered.ToolStore().Get(ctx, "tenant-a", "tool-wal-crash"); err != nil || recTool == nil {
		t.Fatalf("STD-03: recovered tool missing: %#v err=%v", recTool, err)
	}
	if recCat, err := recovered.CatalogStore().Get(ctx, "tenant-a", "tool-wal-crash"); err != nil || recCat == nil || recCat.Type != AssetKindTool {
		t.Fatalf("STD-03: recovered catalog mirror missing after crash recovery: %#v err=%v", recCat, err)
	}

	// 3. Corrupt/tampered WAL fails closed with ErrStudioCorruptSnapshot!
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty_wal", ""},
		{"bad_json_wal", "{bad"},
		{"bad_header_wal", `{"schema_version":99,"txn_id":"x"}`},
		{"wrong_path_wal", fmt.Sprintf(`{"schema_version":1,"txn_id":"t1","catalog_path":%q,"tool_path":%q,"catalog_sha256":"a","tool_sha256":"b","catalog_json":"{}","tool_json":"{}"}`, "/other/cat.json", toolPath)},
		{"digest_mismatch_wal", fmt.Sprintf(`{"schema_version":1,"txn_id":"t1","catalog_path":%q,"tool_path":%q,"catalog_sha256":"deadbeef","tool_sha256":"deadbeef","catalog_json":"{}","tool_json":"{}"}`, catPath, toolPath)},
	} {
		if err := os.WriteFile(recovered.walPath(), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileUnifiedStudioStore(catPath, toolPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("STD-03 %s: expected ErrStudioCorruptSnapshot, got %v", tc.name, err)
		}
		_ = os.Remove(recovered.walPath())
	}

	// 4. STD-03 Canonical Tool Ownership Enforcement: direct CatalogStore mutations bypassing ToolStore MUST FAIL!
	rogueToolAsset := &Asset{
		ID: "rogue-tool", TenantID: "tenant-a", Type: AssetKindTool, Name: "rogue",
		LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"},
	}
	if _, err := recovered.CatalogStore().Create(ctx, rogueToolAsset); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: direct CatalogStore.Create on AssetKindTool must fail with ErrToolOwnershipViolation, got %v", err)
	}
	if err := recovered.CatalogStore().Put(ctx, rogueToolAsset); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: direct CatalogStore.Put on AssetKindTool must fail with ErrToolOwnershipViolation, got %v", err)
	}
	if _, err := recovered.CatalogStore().(VersionedAssetStore).RegisterVersion(ctx, rogueToolAsset); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: direct CatalogStore.RegisterVersion on AssetKindTool must fail with ErrToolOwnershipViolation, got %v", err)
	}
	if _, err := recovered.CatalogStore().CompareAndSwap(ctx, 1, rogueToolAsset); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: direct CatalogStore.CompareAndSwap on AssetKindTool must fail with ErrToolOwnershipViolation, got %v", err)
	}
	if err := recovered.CatalogStore().Delete(ctx, "tenant-a", "tool-wal-crash"); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: direct CatalogStore.Delete on AssetKindTool must fail with ErrToolOwnershipViolation, got %v", err)
	}
	// Attempting to overwrite existing tool with a non-tool type via CatalogStore.Put/CAS/RegisterVersion -> ErrToolOwnershipViolation!
	overwriteNonTool := &Asset{
		ID: "tool-wal-crash", TenantID: "tenant-a", Type: AssetKindSkill, Name: "hijack",
		LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"},
	}
	if err := recovered.CatalogStore().Put(ctx, overwriteNonTool); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: overwriting ToolDefinition via CatalogStore.Put must fail, got %v", err)
	}
	if _, err := recovered.CatalogStore().CompareAndSwap(ctx, 1, overwriteNonTool); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: overwriting ToolDefinition via CatalogStore.CAS must fail, got %v", err)
	}
	curToolCat, err := recovered.CatalogStore().Get(ctx, "tenant-a", "tool-wal-crash")
	if err != nil {
		t.Fatal(err)
	}
	// Non-governance CatalogStore.Update on Tool -> ErrToolOwnershipViolation!
	if _, err := recovered.CatalogStore().Update(ctx, "tenant-a", "tool-wal-crash", curToolCat.Revision, false, func(a *Asset) error {
		a.Description = "hijacked"
		return nil
	}); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: non-governance CatalogStore.Update on Tool must fail, got %v", err)
	}
	// Governance CatalogStore.Update attempting to mutate Tool-owned Description -> ErrToolOwnershipViolation!
	if _, err := recovered.CatalogStore().Update(ctx, "tenant-a", "tool-wal-crash", curToolCat.Revision, true, func(a *Asset) error {
		a.Description = "hijacked-under-gov"
		return nil
	}); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: governance CatalogStore.Update altering Tool-owned field must fail, got %v", err)
	}
	// Pure Library governance metadata update (Owner/AuditTrail/Supersession) on Tool -> ALLOWED!
	if _, err := recovered.CatalogStore().Update(ctx, "tenant-a", "tool-wal-crash", curToolCat.Revision, true, func(a *Asset) error {
		a.AuditTrail = append(a.AuditTrail, AuditRecord{Action: "assign-owner", Actor: "gov-admin", Timestamp: now})
		return nil
	}); err != nil {
		t.Fatalf("STD-03: pure Library governance metadata update on Tool should succeed, got %v", err)
	}
	// RecordSupersessionAtomic altering Tool-owned field -> ErrToolOwnershipViolation!
	if _, _, err := recovered.CatalogStore().RecordSupersessionAtomic(ctx, "tenant-a", "u-tool-1-0", "tool-wal-crash", func(older, newer *Asset, _ []*Asset) error {
		older.Description = "tampered-in-supersession"
		return nil
	}); !errors.Is(err, ErrToolOwnershipViolation) {
		t.Fatalf("STD-03: RecordSupersessionAtomic tampering with Tool-owned field must fail, got %v", err)
	}
	// Legitimate RecordSupersessionAtomic updating only Supersession/LifecycleState -> ALLOWED!
	if _, _, err := recovered.CatalogStore().RecordSupersessionAtomic(ctx, "tenant-a", "u-tool-1-0", "tool-wal-crash", func(older, newer *Asset, _ []*Asset) error {
		older.LifecycleState = LifecycleStateSuperseded
		older.Supersession = Supersession{IsSuperseded: true, SupersededBy: newer.ID}
		newer.Supersession = Supersession{Supersedes: older.ID}
		return nil
	}); err != nil {
		t.Fatalf("STD-03: legitimate RecordSupersessionAtomic on Tools should succeed, got %v", err)
	}
}

func TestLot3_STD10_CentralValidationLatestPointersAndRestartSafeIDs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// 1. STD-10: FileToolCallStore rejects invalid records on Create & CompareAndSwap BEFORE writing to disk!
	fc, err := NewFileToolCallStore(filepath.Join(tmp, "val-calls.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, badCall := range []*ToolCallRecord{
		nil,
		{CallID: "c1", TenantID: "t1", ToolID: "tool-1", ToolVersion: "latest", RuntimeSource: "rt-1", State: CallStateReady, Version: 1},
		{CallID: "c1", TenantID: "t1", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", State: CallStateReady, Version: 0},
		{CallID: "c1", TenantID: "t1", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", State: CallStateReady, Version: 1, IsAutomationRun: true},
		{CallID: "c1", TenantID: "t1", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", State: CallStateReady, Version: 1, CreatedAt: now, UpdatedAt: now.Add(-time.Second)},
		{CallID: "c1", TenantID: "t1", ToolID: "tool-1", ToolVersion: "1.0.0", RuntimeSource: "rt-1", State: CallStateReady, Version: 1, ReturnOrigin: "https://evil.test"},
	} {
		if err := fc.Create(ctx, badCall); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("STD-10: FileToolCallStore.Create must reject invalid call %#v, got %v", badCall, err)
		}
		if err := fc.CompareAndSwap(ctx, 1, badCall); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("STD-10: FileToolCallStore.CompareAndSwap must reject invalid call %#v, got %v", badCall, err)
		}
	}

	// 2. STD-10: FileToolOutputContractStore MUST REJECT missing authoritative Latest pointers when contracts exist!
	missingLatestPath := filepath.Join(tmp, "missing-latest.json")
	if err := os.WriteFile(missingLatestPath, []byte(`{"schema_version":1,"contracts":[{"tenant_id":"t1","tool_id":"tool-1","tool_version":"1.0.0","fields":[{"name":"host","functional_type":"string","required":true}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileToolOutputContractStore(missingLatestPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("STD-10: missing authoritative latest pointers must fail with ErrStudioCorruptSnapshot, got %v", err)
	}
	// Orphan Latest pointers with empty contracts -> ErrStudioCorruptSnapshot!
	orphanLatestPath := filepath.Join(tmp, "orphan-latest.json")
	if err := os.WriteFile(orphanLatestPath, []byte(`{"schema_version":1,"contracts":[],"latest":[{"tenant_id":"t1","tool_id":"tool-1","tool_version":"1.0.0"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileToolOutputContractStore(orphanLatestPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("STD-10: orphan latest pointers must fail with ErrStudioCorruptSnapshot, got %v", err)
	}

	// 3. STD-10: Orphan asset/tool versions & unknown fields rejected on FileCatalogStore & FileToolStore!
	orphanCatPath := filepath.Join(tmp, "orphan-cat.json")
	if err := os.WriteFile(orphanCatPath, []byte(`{"schema_version":1,"assets":[],"versions":[{"id":"s1","tenant_id":"t1","type":"skill","name":"s1","lifecycle_state":"draft","version":{"version_id":"v1","sem_ver":"1.0.0"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileCatalogStore(orphanCatPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("STD-10: orphan asset version must fail with ErrStudioCorruptSnapshot, got %v", err)
	}
	orphanToolPath := filepath.Join(tmp, "orphan-tool.json")
	if err := os.WriteFile(orphanToolPath, []byte(`{"schema_version":1,"tools":[],"versions":[{"id":"tool1","tenant_id":"t1","name":"tool1","version":{"version_id":"v1","sem_ver":"1.0.0"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileToolStore(orphanToolPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("STD-10: orphan tool version must fail with ErrStudioCorruptSnapshot, got %v", err)
	}

	// 4. SET-03: DependencyBoundaryService produces globally unique restart-safe IDs & DependencyBindingStore rejects duplicates!
	bs := NewDependencyBindingStore()
	svc1 := NewDependencyBoundaryService(bs, nil, nil)
	svc2 := NewDependencyBoundaryService(bs, nil, nil) // simulated restart with seq=0
	id1 := svc1.nextID("bind-std015")
	id2 := svc2.nextID("bind-std015")
	if id1 == id2 {
		t.Fatalf("SET-03: restarted DependencyBoundaryService generated colliding ID %s", id1)
	}
	b := &StudioDependencyBinding{BindingID: id1, TenantID: "t1", AssetID: "a1"}
	ev := DependencyBindingAuditRecord{EventID: svc1.nextID("aud-std015"), TenantID: "t1", AssetID: "a1"}
	if err := bs.createWithAudit(b, ev); err != nil {
		t.Fatal(err)
	}
	if err := bs.createWithAudit(b, DependencyBindingAuditRecord{EventID: svc1.nextID("aud-std015")}); !errors.Is(err, ErrStudioDuplicateID) {
		t.Fatalf("SET-03: duplicate BindingID must fail with ErrStudioDuplicateID, got %v", err)
	}
	if err := bs.appendAudit(ev); !errors.Is(err, ErrStudioDuplicateID) {
		t.Fatalf("SET-03: duplicate audit EventID must fail with ErrStudioDuplicateID, got %v", err)
	}

	// 5. Stale lock recovery, lock timeout, non-regular file rejection.
	stalePath := filepath.Join(tmp, "stale-studio.json")
	if err := os.WriteFile(stalePath+".lock", []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePath+".lock", old, old)
	if _, err := NewFileCatalogStore(stalePath); err != nil {
		t.Fatalf("stale studio lock should be recovered cleanly, got %v", err)
	}
	heldPath := filepath.Join(tmp, "held-studio.json")
	holdHeld, err := acquireStudioFileLock(ctx, heldPath)
	if err != nil {
		t.Fatalf("acquire held-studio lock: %v", err)
	}
	defer holdHeld()
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&studioFileLockTimeoutOverride, 0) })
	if _, err := acquireStudioFileLock(ctx, heldPath); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout, got %v", err)
	}
	holdHeld()
	atomic.StoreInt64(&studioFileLockTimeoutOverride, 0)
	dirPath := filepath.Join(tmp, "not-a-file")
	_ = os.MkdirAll(dirPath, 0o750)
	if _, _, err := readBoundedStudioSnapshot(dirPath, 1024); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot on directory path, got %v", err)
	}

	// 6. Exercise UnifiedStudioStore catalog/tool versioned views, UpdateDraft, UpdateRuntimeAvailability, Delete, and held-lock timeouts.
	atomic.StoreInt64(&studioStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&studioStaleFileLockTTLOverride, 0) })
	atomic.StoreInt64(&studioStaleFileLockTTLOverride, int64(10*time.Second))
	if err := syncStudioDirectory(filepath.Join(tmp, "missing-dir")); err == nil {
		t.Fatal("expected syncStudioDirectory error")
	}
	if _, err := acquireStudioFileLock(ctx, ""); err == nil {
		t.Fatal("expected invalid empty lock path error")
	}
	if err := writeStudioSnapshotAtomic(dirPath, []byte(`{"a":"b"}`), 1024); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot writing to dir, got %v", err)
	}
	if err := writeStudioSnapshotAtomic(filepath.Join(tmp, "tiny.json"), []byte(`{"a":"0123456789abcdef"}`), 8); !errors.Is(err, ErrStudioSnapshotTooLarge) {
		t.Fatalf("expected ErrStudioSnapshotTooLarge exceeding size limit, got %v", err)
	}

	uCatPath := filepath.Join(tmp, "u-cov-cat.json")
	uToolPath := filepath.Join(tmp, "u-cov-tool.json")
	uStore, err := NewFileUnifiedStudioStore(uCatPath, uToolPath)
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	// Non-tool Skill via unifiedCatalogStoreView: Create, Update, CompareAndSwap, RegisterVersion, GetAllAssetsAcrossTenants, GetByVersion, ListVersions, Delete.
	sk1 := &Asset{
		ID: "sk-cov", TenantID: "tenant-a", Type: AssetKindSkill, Name: "Skill Cov",
		LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"},
	}
	createdSk, err := uStore.CatalogStore().Create(ctx, sk1)
	if err != nil {
		t.Fatalf("create skill: %v", err)
	}
	updSk, err := uStore.CatalogStore().Update(ctx, "tenant-a", "sk-cov", createdSk.Revision, false, func(cur *Asset) error {
		cur.Name = "Skill Cov Updated"
		return nil
	})
	if err != nil || updSk.Name != "Skill Cov Updated" {
		t.Fatalf("unified CatalogStore.Update skill: %+v err=%v", updSk, err)
	}
	casSk := updSk.Clone()
	casSk.Name = "Skill Cov CAS"
	casSk.Revision = updSk.Revision + 1
	casOut, err := uStore.CatalogStore().CompareAndSwap(ctx, updSk.Revision, casSk)
	if err != nil || casOut.Name != "Skill Cov CAS" {
		t.Fatalf("unified CatalogStore.CompareAndSwap skill: %+v err=%v", casOut, err)
	}
	sk2 := *casOut
	sk2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now}
	if _, err := uStore.CatalogStore().(VersionedAssetStore).RegisterVersion(ctx, &sk2); err != nil {
		t.Fatalf("register skill v2: %v", err)
	}
	if all, err := uStore.CatalogStore().GetAllAssetsAcrossTenants(ctx); err != nil || len(all) == 0 {
		t.Fatalf("GetAllAssetsAcrossTenants: len=%d err=%v", len(all), err)
	}
	if gotV, err := uStore.CatalogStore().(VersionedAssetStore).GetByVersion(ctx, "tenant-a", "sk-cov", "1.0.0"); err != nil || gotV.Version.SemVer != "1.0.0" {
		t.Fatalf("GetByVersion skill: %+v err=%v", gotV, err)
	}
	if vers, err := uStore.CatalogStore().(VersionedAssetStore).ListVersions(ctx, "tenant-a", "sk-cov"); err != nil || len(vers) < 2 {
		t.Fatalf("ListVersions skill: len=%d err=%v", len(vers), err)
	}
	if err := uStore.CatalogStore().Delete(ctx, "tenant-a", "sk-cov"); err != nil {
		t.Fatalf("Delete skill: %v", err)
	}

	// Tool via unifiedToolStoreView: Create, RegisterVersion, GetByVersion, ListVersions, UpdateDraft, UpdateRuntimeAvailability, Delete.
	td1 := &ToolDefinition{
		ID: "tool-cov", TenantID: "tenant-a", Name: "Tool Cov", Purpose: "desc",
		FunctionalState: ToolStateDraft, RuntimeAvailability: RuntimeAvailabilityStatus{HealthStatus: "unverified"},
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner:   Owner{OwnerID: "o1", OwnerName: "O1"},
	}
	if err := uStore.ToolStore().Create(ctx, td1); err != nil {
		t.Fatalf("create tool: %v", err)
	}
	if _, err := uStore.ToolStore().UpdateDraft(ctx, "tenant-a", "tool-cov", func(t *ToolDefinition) error {
		t.Purpose = "updated desc"
		return nil
	}); err != nil {
		t.Fatalf("UpdateDraft tool: %v", err)
	}
	if err := uStore.ToolStore().UpdateRuntimeAvailability(ctx, "tenant-a", "tool-cov", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}); err != nil {
		t.Fatalf("UpdateRuntimeAvailability tool: %v", err)
	}
	td2 := *td1
	td2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now}
	if err := uStore.ToolStore().(VersionedToolStore).RegisterVersion(ctx, &td2); err != nil {
		t.Fatalf("RegisterVersion tool: %v", err)
	}
	if gotT, err := uStore.ToolStore().(VersionedToolStore).GetByVersion(ctx, "tenant-a", "tool-cov", "1.0.0"); err != nil || gotT.Version.SemVer != "1.0.0" {
		t.Fatalf("GetByVersion tool: %+v err=%v", gotT, err)
	}
	if tvers, err := uStore.ToolStore().(VersionedToolStore).ListVersions(ctx, "tenant-a", "tool-cov"); err != nil || len(tvers) < 2 {
		t.Fatalf("ListVersions tool: len=%d err=%v", len(tvers), err)
	}
	if err := uStore.ToolStore().Delete(ctx, "tenant-a", "tool-cov"); err != nil {
		t.Fatalf("Delete tool: %v", err)
	}

	// Direct FileToolStore.GetByVersion & ListVersions + UpdateDraft/UpdateRuntimeAvailability/Delete + held-lock timeouts.
	ftPath := filepath.Join(tmp, "direct-ft.json")
	ft, err := NewFileToolStore(ftPath)
	if err != nil {
		t.Fatalf("NewFileToolStore: %v", err)
	}
	if err := ft.Create(ctx, td1); err != nil {
		t.Fatalf("ft.Create: %v", err)
	}
	if err := ft.RegisterVersion(ctx, &td2); err != nil {
		t.Fatalf("ft.RegisterVersion: %v", err)
	}
	if _, err := ft.GetByVersion(ctx, "tenant-a", "tool-cov", "1.0.0"); err != nil {
		t.Fatalf("ft.GetByVersion: %v", err)
	}
	if _, err := ft.ListVersions(ctx, "tenant-a", "tool-cov"); err != nil {
		t.Fatalf("ft.ListVersions: %v", err)
	}
	if gotFT, err := ft.Get(ctx, "tenant-a", "tool-cov"); err != nil || gotFT.ID != "tool-cov" {
		t.Fatalf("ft.Get: %+v err=%v", gotFT, err)
	}
	if listFT, err := ft.List(ctx, "tenant-a"); err != nil || len(listFT) != 1 {
		t.Fatalf("ft.List: len=%d err=%v", len(listFT), err)
	}
	if updFT, err := ft.UpdateDraft(ctx, "tenant-a", "tool-cov", func(t *ToolDefinition) error {
		t.Purpose = "direct updated"
		return nil
	}); err != nil || updFT.Purpose != "direct updated" {
		t.Fatalf("ft.UpdateDraft: %+v err=%v", updFT, err)
	}
	if err := ft.UpdateRuntimeAvailability(ctx, "tenant-a", "tool-cov", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now}); err != nil {
		t.Fatalf("ft.UpdateRuntimeAvailability: %v", err)
	}
	if err := ft.Put(ctx, &td2); err != nil {
		t.Fatalf("ft.Put: %v", err)
	}
	// Direct FileCatalogStore Update, CompareAndSwap, RegisterVersion, GetByVersion, ListVersions, Delete.
	fcatPath := filepath.Join(tmp, "direct-fc.json")
	fcat, err := NewFileCatalogStore(fcatPath)
	if err != nil {
		t.Fatalf("NewFileCatalogStore: %v", err)
	}
	fcSk := &Asset{
		ID: "fc-sk-1", TenantID: "tenant-a", Type: AssetKindSkill, Name: "Direct Skill",
		LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner: Owner{OwnerID: "o1", OwnerName: "O1"},
	}
	fcCreated, err := fcat.Create(ctx, fcSk)
	if err != nil {
		t.Fatalf("fcat.Create: %v", err)
	}
	fcUpd, err := fcat.Update(ctx, "tenant-a", "fc-sk-1", fcCreated.Revision, false, func(a *Asset) error {
		a.Name = "Direct Skill Updated"
		return nil
	})
	if err != nil || fcUpd.Name != "Direct Skill Updated" {
		t.Fatalf("fcat.Update: %+v err=%v", fcUpd, err)
	}
	fcCas := fcUpd.Clone()
	fcCas.Name = "Direct Skill CAS"
	fcCas.Revision = fcUpd.Revision + 1
	fcCasOut, err := fcat.CompareAndSwap(ctx, fcUpd.Revision, fcCas)
	if err != nil || fcCasOut.Name != "Direct Skill CAS" {
		t.Fatalf("fcat.CompareAndSwap: %+v err=%v", fcCasOut, err)
	}
	fcV2 := fcCasOut.Clone()
	fcV2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now}
	if _, err := fcat.RegisterVersion(ctx, fcV2); err != nil {
		t.Fatalf("fcat.RegisterVersion: %v", err)
	}
	if _, err := fcat.GetByVersion(ctx, "tenant-a", "fc-sk-1", "1.0.0"); err != nil {
		t.Fatalf("fcat.GetByVersion: %v", err)
	}
	if vers, err := fcat.ListVersions(ctx, "tenant-a", "fc-sk-1"); err != nil || len(vers) < 2 {
		t.Fatalf("fcat.ListVersions: len=%d err=%v", len(vers), err)
	}
	if allFC, err := fcat.GetAllAssetsAcrossTenants(ctx); err != nil || len(allFC) != 1 {
		t.Fatalf("fcat.GetAllAssetsAcrossTenants: len=%d err=%v", len(allFC), err)
	}
	if err := fcat.Delete(ctx, "tenant-a", "fc-sk-1"); err != nil {
		t.Fatalf("fcat.Delete: %v", err)
	}
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(25*time.Millisecond))
	hFT, err := acquireStudioFileLock(ctx, ftPath)
	if err != nil {
		t.Fatalf("hFT: %v", err)
	}
	if _, err := ft.Get(ctx, "tenant-a", "tool-cov"); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.Get, got %v", err)
	}
	if _, err := ft.GetByVersion(ctx, "tenant-a", "tool-cov", "1.0.0"); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.GetByVersion, got %v", err)
	}
	if _, err := ft.ListVersions(ctx, "tenant-a", "tool-cov"); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.ListVersions, got %v", err)
	}
	if _, err := ft.UpdateDraft(ctx, "tenant-a", "tool-cov", func(t *ToolDefinition) error { return nil }); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.UpdateDraft, got %v", err)
	}
	if err := ft.UpdateRuntimeAvailability(ctx, "tenant-a", "tool-cov", RuntimeAvailabilityStatus{HealthStatus: "degraded", CheckedAt: now}); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.UpdateRuntimeAvailability, got %v", err)
	}
	if err := ft.Delete(ctx, "tenant-a", "tool-cov"); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.Delete, got %v", err)
	}
	if err := ft.RegisterVersion(ctx, &td2); !errors.Is(err, ErrStudioLockTimeout) {
		t.Fatalf("expected ErrStudioLockTimeout on ft.RegisterVersion, got %v", err)
	}
	hFT()
	atomic.StoreInt64(&studioFileLockTimeoutOverride, 0)
	if err := ft.Delete(ctx, "tenant-a", "tool-cov"); err != nil {
		t.Fatalf("ft.Delete: %v", err)
	}

	// Verify CAP-STD-015 DependencyBoundaryService fail-closed handling on consumer-unauthorized & backing store error.
	secSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-lot3-1")
	if _, err := secSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-not-studio",
		Purpose: "Non-studio consumer secret", SecretType: "api-token", OpaqueLocator: "opaque:non-studio",
		AllowedConsumers: []string{"endpoint-agent"}, InitialState: platformsettings.SecretRefStateActive,
	}); err != nil {
		t.Fatalf("register non-studio secret: %v", err)
	}
	depSvc := NewDependencyBoundaryService(nil, nil, secSvc).WithClock(func() time.Time { return now })
	studioAuth := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	unauthRes, errEnv := depSvc.ValidateDependencyAvailability(ctx, studioAuth, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", Kind: StudioDepKindSecretReference, RefID: "sec-not-studio",
	})
	if errEnv != nil || unauthRes.State != StudioDepStateUnauthorized {
		t.Fatalf("expected StudioDepStateUnauthorized for non-studio consumer, got %+v err=%v", unauthRes, errEnv)
	}
	// Canceled context forces secret lookup error -> StudioDepStateUnavailable fail-closed.
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	errRes, errEnv2 := depSvc.ValidateDependencyAvailability(canceledCtx, studioAuth, ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", Kind: StudioDepKindSecretReference, RefID: "sec-not-studio",
	})
	if errEnv2 != nil || errRes.State != StudioDepStateUnavailable {
		t.Fatalf("expected StudioDepStateUnavailable on secret lookup error, got %+v err=%v", errRes, errEnv2)
	}

	// Exercise ToolCallService.resolvePinnedTool non-versioned ToolStore fallback path (matching & mismatched versions).
	nonVerStore := struct{ ToolStore }{ToolStore: NewInMemoryToolStore()}
	if err := nonVerStore.Create(ctx, td1); err != nil {
		t.Fatalf("nonVerStore.Create: %v", err)
	}
	tcSvc := NewToolCallService(NewInMemoryToolCallStore(), nonVerStore, nil, nil)
	if got, err := tcSvc.resolvePinnedTool(ctx, "tenant-a", "tool-cov", "1.0.0"); err != nil || got == nil || got.ID != "tool-cov" {
		t.Fatalf("resolvePinnedTool matching version: %+v err=%v", got, err)
	}
	if got, err := tcSvc.resolvePinnedTool(ctx, "tenant-a", "tool-cov", "9.9.9"); err != nil || got != nil {
		t.Fatalf("resolvePinnedTool mismatched version: %+v err=%v", got, err)
	}
	if got, err := tcSvc.resolvePinnedTool(ctx, "tenant-a", "tool-missing", "1.0.0"); err != nil || got != nil {
		t.Fatalf("resolvePinnedTool missing tool: %+v err=%v", got, err)
	}

	// Lot 3 P2-3 & P3-3 regressions:
	// 1. NewFileUnifiedStudioStore rejects identical catalogPath == toolPath.
	samePath := filepath.Join(tmp, "same.json")
	if _, err := NewFileUnifiedStudioStore(samePath, samePath); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("P2-3: expected ErrInvalidIdentifier for identical catalog/tool path, got %v", err)
	}
	// 2. Pre-rename Step 2 failure in UnifiedStudioStore removes WAL so failed write NEVER silently commits on next read!
	catDir := filepath.Join(tmp, "p23-cat")
	toolDir := filepath.Join(tmp, "p23-tool")
	if err := os.MkdirAll(catDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(toolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p23Cat := filepath.Join(catDir, "cat.json")
	p23Tool := filepath.Join(toolDir, "tool.json")
	uP23, err := NewFileUnifiedStudioStore(p23Cat, p23Tool)
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore p23: %v", err)
	}
	// Trigger deterministic pre-rename Step 2 failure by setting toolDir read-only (non-root Unix).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(toolDir, 0o500); err != nil {
			t.Fatalf("chmod toolDir 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(toolDir, 0o700) })
		tdAbort := *td1
		tdAbort.ID = "tool-must-abort"
		if err := uP23.ToolStore().Create(ctx, &tdAbort); err == nil {
			t.Fatal("P2-3: expected Step 2 write failure on read-only toolDir")
		}
		_ = os.Chmod(toolDir, 0o700)
		if _, statErr := os.Lstat(uP23.walPath()); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("P2-3: WAL must be removed after pre-rename Step 2 failure, stat err=%v", statErr)
		}
		uP23Reopen, err := NewFileUnifiedStudioStore(p23Cat, p23Tool)
		if err != nil {
			t.Fatalf("reopen after aborted txn: %v", err)
		}
		if got, _ := uP23Reopen.ToolStore().Get(ctx, "tenant-a", "tool-must-abort"); got != nil {
			t.Fatalf("P2-3: aborted transaction MUST NOT silently commit on reopen, got %+v", got)
		}
	}
	// 3. P3-3: FileToolStore.UpdateDraft rejects invalid mutated ToolDefinition.
	ftValPath := filepath.Join(tmp, "ft-val.json")
	ftVal, err := NewFileToolStore(ftValPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := ftVal.Create(ctx, td1); err != nil {
		t.Fatal(err)
	}
	if _, err := ftVal.UpdateDraft(ctx, "tenant-a", "tool-cov", func(td *ToolDefinition) error {
		td.FunctionalState = ToolFunctionalState("forged-state")
		return nil
	}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("P3-3: expected ErrInvalidIdentifier when UpdateDraft sets invalid FunctionalState, got %v", err)
	}

	// Lot 3 P1-2 regression: verified unlock ownership + stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(tmp, "studio-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&studioStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireStudioFileLock(ctx, racePath)
			if e != nil {
				t.Errorf("concurrent stale reclaim failed: %v", e)
				return
			}
			if cur := atomic.AddInt32(&active, 1); cur != 1 {
				t.Errorf("P1-2: mutual exclusion violated: active=%d", cur)
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			ul()
		}()
	}
	rWG.Wait()
}

func TestLot3_CodexP1_LiveLockExceedingTTLNeverReclaimed(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "codex-p1-live-ttl.json")
	lockPath := storePath + ".lock"
	atomic.StoreInt64(&studioStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&studioStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&studioFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireStudioFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireStudioFileLock(context.Background(), storePath); !errors.Is(err, ErrStudioLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireStudioFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireStudioFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait and nil-ctx timeout while lock is held.
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireStudioFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireStudioFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	atomic.StoreInt64(&studioFileLockTimeoutOverride, int64(20*time.Millisecond))
	if _, err := acquireStudioFileLock(nil, storePath); !errors.Is(err, ErrStudioLockTimeout) {
		uHold2()
		t.Fatalf("expected ErrStudioLockTimeout with nil ctx while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireStudioFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
		t.Fatal("expected error when lock parent path is a regular file")
	}

	// tryLockFileHandle on closed file returns an OS error.
	closedF, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	_ = closedF.Close()
	if locked, err := tryLockFileHandle(closedF); locked || err == nil {
		t.Fatalf("expected error locking closed file handle, got locked=%v err=%v", locked, err)
	}
}
