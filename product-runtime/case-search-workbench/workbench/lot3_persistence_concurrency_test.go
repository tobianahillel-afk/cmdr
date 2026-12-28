package workbench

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

	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

func TestLot3WorkbenchSchemaCatalogMultiInstanceConcurrency(t *testing.T) {
	ctx := context.Background()
	catPath := filepath.Join(t.TempDir(), "schema-catalog-multi.json")

	catA, err := NewFileSourceSchemaCatalog(catPath)
	if err != nil {
		t.Fatalf("catA: %v", err)
	}
	catB, err := NewFileSourceSchemaCatalog(catPath)
	if err != nil {
		t.Fatalf("catB: %v", err)
	}

	const perInst = 6
	var wg sync.WaitGroup
	errCh := make(chan error, perInst*2)
	for i := 0; i < perInst; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			e := catA.RegisterSource(ctx, SourceSchemaEntry{
				TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: fmt.Sprintf("src-a-%d", idx),
				Allowed: true, State: savedquery.SourceAvailable,
				Fields: []SourceFieldSpec{{Name: "host", Allowed: true, State: savedquery.FieldAvailable}},
			})
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			e := catB.RegisterSource(ctx, SourceSchemaEntry{
				TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: fmt.Sprintf("src-b-%d", idx),
				Allowed: true, State: savedquery.SourceAvailable,
				Fields: []SourceFieldSpec{{Name: "user", Allowed: true, State: savedquery.FieldAvailable}},
			})
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent RegisterSource error: %v", e)
	}

	// Verify all 12 sources are immediately resolvable from both instances without reopen!
	for i := 0; i < perInst; i++ {
		resB, err := catB.ResolveSourceSchema(ctx, "tenant-a", fmt.Sprintf("src-a-%d", i), []string{"host"})
		if err != nil || !resB.Exists || !resB.Allowed {
			t.Fatalf("catB missed src-a-%d: %+v err=%v", i, resB, err)
		}
		resA, err := catA.ResolveSourceSchema(ctx, "tenant-a", fmt.Sprintf("src-b-%d", i), []string{"user"})
		if err != nil || !resA.Exists || !resA.Allowed {
			t.Fatalf("catA missed src-b-%d: %+v err=%v", i, resA, err)
		}
	}

	// Revocation on instance A is immediately enforced on instance B.
	if err := catA.RevokeSource(ctx, "tenant-a", "src-b-0"); err != nil {
		t.Fatalf("RevokeSource: %v", err)
	}
	revokedRes, err := catB.ResolveSourceSchema(ctx, "tenant-a", "src-b-0", []string{"user"})
	if err != nil || revokedRes.Allowed {
		t.Fatalf("expected immediate revocation visibility on catB, got %+v err=%v", revokedRes, err)
	}

	if fi, err := os.Stat(catPath); err != nil {
		t.Fatalf("stat catalog: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 permissions, got %o", fi.Mode().Perm())
	}
}

func TestLot3WorkbenchStaleLockRecoveryAndTimeout(t *testing.T) {
	catPath := filepath.Join(t.TempDir(), "wb-lock.json")
	lockPath := catPath + ".lock"

	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&wbStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&wbStaleFileLockTTLOverride, 0) })

	unlock, err := acquireWorkbenchFileLock(context.Background(), catPath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	atomic.StoreInt64(&wbStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&wbFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&wbFileLockTimeoutOverride, 0) })

	hold, err := acquireWorkbenchFileLock(context.Background(), catPath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireWorkbenchFileLock(context.Background(), catPath); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		t.Fatalf("expected ErrWorkbenchStoreLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireWorkbenchFileLock(canceledCtx, catPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireWorkbenchFileLock(context.Background(), ""); err == nil {
		t.Fatal("expected invalid lock path error")
	}
	if err := syncWorkbenchDir(filepath.Join(t.TempDir(), "missing-dir")); err == nil {
		t.Fatal("expected syncWorkbenchDir error")
	}
	// Held lock fails closed on NewFileSourceSchemaCatalog, RegisterSource, RevokeSource, ResolveSourceSchema.
	if _, err := NewFileSourceSchemaCatalog(catPath); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		t.Fatalf("expected lock timeout opening catalog, got %v", err)
	}
	hold()
	cat, err := NewFileSourceSchemaCatalog(catPath)
	if err != nil {
		t.Fatalf("NewFileSourceSchemaCatalog: %v", err)
	}
	hold2, err := acquireWorkbenchFileLock(context.Background(), catPath)
	if err != nil {
		t.Fatalf("hold2: %v", err)
	}
	defer hold2()
	if err := cat.RegisterSource(context.Background(), SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "src-1",
		Allowed: true, State: savedquery.SourceAvailable,
	}); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		t.Fatalf("expected lock timeout on RegisterSource, got %v", err)
	}
	if err := cat.RevokeSource(context.Background(), "tenant-a", "src-1"); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		t.Fatalf("expected lock timeout on RevokeSource, got %v", err)
	}
	if _, err := cat.ResolveSourceSchema(context.Background(), "tenant-a", "src-1", nil); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		t.Fatalf("expected lock timeout on ResolveSourceSchema, got %v", err)
	}
	hold2()

	// Lot 3 P1-2 regression: multi-contender kernel lock mutual exclusion with pre-existing lockfile.
	racePath := filepath.Join(t.TempDir(), "wb-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&wbStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&wbFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireWorkbenchFileLock(context.Background(), racePath)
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
	atomic.StoreInt64(&wbStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&wbFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&wbStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&wbFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireWorkbenchFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireWorkbenchFileLock(context.Background(), storePath); !errors.Is(err, ErrWorkbenchStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireWorkbenchFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireWorkbenchFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}
}
