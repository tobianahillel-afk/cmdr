package huntmanagement

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLot3_INV_C10_FileHuntStoreMultiInstanceAndGraphCorruption(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 17, 30, 0, 0, time.UTC)
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "multi-hunts.json")

	s1, err := NewFileHuntStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewFileHuntStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	mkHunt := func(id string) *HuntRecord {
		return &HuntRecord{
			HuntID: id, TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			Question: "detect lateral movement", Scope: "edr-prod",
			TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
			OwnerRef: "hunter-1", State: HuntStateActive, Revision: 1,
			CreatedAt: now, UpdatedAt: now,
		}
	}

	// 1. Two independent FileHuntStore instances concurrently creating hunts without lost writes!
	var wg sync.WaitGroup
	errCh := make(chan error, 10)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if e := s1.Create(ctx, mkHunt(fmt.Sprintf("hunt-a-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if e := s2.Create(ctx, mkHunt(fmt.Sprintf("hunt-b-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("FileHuntStore multi-instance create failed: %v", e)
	}
	if all, err := s1.List(ctx, "tenant-a"); err != nil || len(all) != 8 {
		t.Fatalf("FileHuntStore lost concurrent multi-instance writes: len=%d err=%v", len(all), err)
	}
	// Competing CAS across instances on hunt-a-00 -> 1 winner, 1 ErrHuntStoreConflict!
	h0, err := s2.Get(ctx, "tenant-a", "hunt-a-00")
	if err != nil {
		t.Fatal(err)
	}
	var wins, conflicts int32
	var wgCAS sync.WaitGroup
	for idx, st := range []*FileHuntStore{s1, s2} {
		wgCAS.Add(1)
		go func(i int, target *FileHuntStore) {
			defer wgCAS.Done()
			next := h0.Clone()
			next.Revision = 2
			next.Conclusion = fmt.Sprintf("conclusion-%d", i)
			next.UpdatedAt = now.Add(time.Second)
			e := target.CompareAndSwap(ctx, 1, next)
			if e == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(e, ErrHuntStoreConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected hunt CAS error: %v", e)
			}
		}(idx, st)
	}
	wgCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("FileHuntStore competing CAS: wins=%d conflicts=%d", wins, conflicts)
	}

	// 2. INV-C10 Controlled corruption tests on reload: orphan parent derivation, cyclic derivation, cross-env derivation, duplicate audit ID, inverted timestamps!
	baseTimeStart := now.Add(-time.Hour).Format(time.RFC3339)
	baseTimeEnd := now.Format(time.RFC3339)
	corruptCases := map[string]string{
		"orphan_parent": fmt.Sprintf(`{"schema_version":1,"hunts":[{"hunt_id":"h1","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","derived_from_hunt_id":"missing-parent","revision":1,"created_at":%q,"updated_at":%q}]}`, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd),
		"cycle_parent":  fmt.Sprintf(`{"schema_version":1,"hunts":[{"hunt_id":"h1","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","derived_from_hunt_id":"h2","revision":1,"created_at":%q,"updated_at":%q},{"hunt_id":"h2","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","derived_from_hunt_id":"h1","revision":1,"created_at":%q,"updated_at":%q}]}`, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd),
		"cross_env_der": fmt.Sprintf(`{"schema_version":1,"hunts":[{"hunt_id":"h1","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","revision":1,"created_at":%q,"updated_at":%q},{"hunt_id":"h2","tenant_ref":"t1","environment_ref":"dev","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","derived_from_hunt_id":"h1","revision":1,"created_at":%q,"updated_at":%q}]}`, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd),
		"dup_audit":     fmt.Sprintf(`{"schema_version":1,"hunts":[{"hunt_id":"h1","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","revision":1,"created_at":%q,"updated_at":%q,"audit_trail":[{"event_id":"ev1","at":%q,"actor_ref":"a","tenant_ref":"t1","environment_ref":"prod","action":"create","hunt_id":"h1","correlation_id":"c1"},{"event_id":"ev1","at":%q,"actor_ref":"a","tenant_ref":"t1","environment_ref":"prod","action":"update","hunt_id":"h1","correlation_id":"c2"}]}]}`, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeEnd, baseTimeEnd, baseTimeEnd),
		"bad_times":     fmt.Sprintf(`{"schema_version":1,"hunts":[{"hunt_id":"h1","tenant_ref":"t1","environment_ref":"prod","question":"q","scope":"s","time_start":%q,"time_end":%q,"owner_ref":"o1","state":"active","revision":1,"created_at":%q,"updated_at":%q}]}`, baseTimeStart, baseTimeEnd, baseTimeEnd, baseTimeStart),
	}
	for name, body := range corruptCases {
		p := filepath.Join(tmp, name+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileHuntStore(p); !errors.Is(err, ErrHuntStoreInvalid) {
			t.Fatalf("INV-C10 %s: expected ErrHuntStoreInvalid, got %v", name, err)
		}
	}

	// 3. Stale lock recovery & active lock timeout.
	stalePath := filepath.Join(tmp, "stale-hunt.json")
	_ = os.WriteFile(stalePath+".lock", []byte(`{"pid":99999}`), 0o600)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePath+".lock", old, old)
	if _, err := NewFileHuntStore(stalePath); err != nil {
		t.Fatalf("stale hunt lock recovery failed: %v", err)
	}
	heldPath := filepath.Join(tmp, "held-hunt.json")
	holdHeld, err := acquireHuntFileLock(ctx, heldPath)
	if err != nil {
		t.Fatalf("acquire held-hunt lock: %v", err)
	}
	defer holdHeld()
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&huntFileLockTimeoutOverride, 0) })
	if _, err := acquireHuntFileLock(ctx, heldPath); !errors.Is(err, ErrHuntStoreLockTimeout) {
		t.Fatalf("expected ErrHuntStoreLockTimeout, got %v", err)
	}
	holdHeld()
	atomic.StoreInt64(&huntFileLockTimeoutOverride, 0)

	// 4. Validator & lock guard edge coverage for >=90% module coverage.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireHuntFileLock(canceledCtx, heldPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireHuntFileLock(ctx, ""); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatalf("expected ErrHuntStoreInvalid on empty lock path, got %v", err)
	}
	var nilStore *FileHuntStore
	if err := nilStore.Create(ctx, mkHunt("x")); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("nil store Create must fail")
	}
	if err := s1.Create(nil, mkHunt("x")); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Create must fail")
	}
	if err := s1.Create(canceledCtx, mkHunt("x")); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled ctx Create must fail")
	}
	badClosed := mkHunt("bad-closed")
	badClosed.ClosedAt = now.Add(-time.Hour)
	if err := validateHuntRecord(badClosed); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("closed_at < created_at must fail")
	}
	badArch := mkHunt("bad-arch")
	badArch.ArchivedAt = now.Add(-time.Hour)
	if err := validateHuntRecord(badArch); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("archived_at < created_at must fail")
	}
	badSelf := mkHunt("bad-self")
	badSelf.DerivedFromHuntID = "bad-self"
	if err := validateHuntRecord(badSelf); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("self derivation must fail")
	}
	badRef := mkHunt("bad-ref")
	badRef.References = []Reference{{Kind: "", ID: "r1"}}
	if err := validateHuntRecord(badRef); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("invalid ref must fail")
	}
	badProm := mkHunt("bad-prom")
	badProm.PromotedCaseRefs = []string{"c1", "c1"}
	if err := validateHuntRecord(badProm); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("dup promoted case must fail")
	}

	// Held lock fails closed across FileHuntStore Create/Get/List/CompareAndSwap + syncHuntDir error.
	if err := syncHuntDir(filepath.Join(tmp, "missing-dir")); err == nil {
		t.Fatal("expected syncHuntDir error")
	}
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&huntFileLockTimeoutOverride, 0) })
	holdH, err := acquireHuntFileLock(ctx, storePath)
	if err != nil {
		t.Fatalf("holdH: %v", err)
	}
	defer holdH()
	if _, err := NewFileHuntStore(storePath); err == nil {
		t.Fatal("expected lock timeout on NewFileHuntStore")
	}
	if err := s1.Create(ctx, mkHunt("h-locked")); !errors.Is(err, ErrHuntStoreLockTimeout) {
		t.Fatalf("expected ErrHuntStoreLockTimeout on Create, got %v", err)
	}
	if _, err := s1.Get(ctx, "tenant-a", "h-a-00"); !errors.Is(err, ErrHuntStoreLockTimeout) {
		t.Fatalf("expected ErrHuntStoreLockTimeout on Get, got %v", err)
	}
	if _, err := s1.List(ctx, "tenant-a"); !errors.Is(err, ErrHuntStoreLockTimeout) {
		t.Fatalf("expected ErrHuntStoreLockTimeout on List, got %v", err)
	}
	if err := s1.CompareAndSwap(ctx, 1, mkHunt("h-a-00")); !errors.Is(err, ErrHuntStoreLockTimeout) {
		t.Fatalf("expected ErrHuntStoreLockTimeout on CompareAndSwap, got %v", err)
	}
	holdH()
	atomic.StoreInt64(&huntFileLockTimeoutOverride, 0)

	// Lot 3 P2-2 regression: Create & CompareAndSwap MUST enforce DerivedFromHuntID existence/env/acyclicity on write!
	p22Path := filepath.Join(tmp, "hunt-p22.json")
	p22Store, err := NewFileHuntStore(p22Path)
	if err != nil {
		t.Fatalf("p22Store: %v", err)
	}
	parentH := mkHunt("hp-1")
	if err := p22Store.Create(ctx, parentH); err != nil {
		t.Fatalf("create hp-1: %v", err)
	}
	childMissing := mkHunt("hc-miss")
	childMissing.DerivedFromHuntID = "does-not-exist"
	if err := p22Store.Create(ctx, childMissing); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatalf("P2-2: expected ErrHuntStoreInvalid for missing DerivedFromHuntID on Create, got %v", err)
	}
	childWrongEnv := mkHunt("hc-env")
	childWrongEnv.EnvironmentRef = "env-staging"
	childWrongEnv.DerivedFromHuntID = "hp-1"
	if err := p22Store.Create(ctx, childWrongEnv); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatalf("P2-2: expected ErrHuntStoreInvalid for cross-env DerivedFromHuntID on Create, got %v", err)
	}
	childValid := mkHunt("hc-2")
	childValid.DerivedFromHuntID = "hp-1"
	if err := p22Store.Create(ctx, childValid); err != nil {
		t.Fatalf("create valid derived child: %v", err)
	}
	// Attempting CAS on hp-1 to derive from hc-2 would form a cycle -> MUST fail on write!
	parentCyclic := mkHunt("hp-1")
	parentCyclic.Revision = 2
	parentCyclic.DerivedFromHuntID = "hc-2"
	if err := p22Store.CompareAndSwap(ctx, 1, parentCyclic); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatalf("P2-2: expected ErrHuntStoreInvalid for cyclic DerivedFromHuntID on CAS, got %v", err)
	}
	if _, err := NewFileHuntStore(p22Path); err != nil {
		t.Fatalf("P2-2: store must remain reopenable after rejected invalid derivations: %v", err)
	}

	// Lot 3 P1-2 regression: verified unlock ownership + stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(tmp, "hunt-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&huntStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireHuntFileLock(ctx, racePath)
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
	atomic.StoreInt64(&huntStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&huntStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&huntFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireHuntFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireHuntFileLock(context.Background(), storePath); !errors.Is(err, ErrHuntStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireHuntFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireHuntFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait while lock is held returns context.DeadlineExceeded cleanly.
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireHuntFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireHuntFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	atomic.StoreInt64(&huntFileLockTimeoutOverride, int64(20*time.Millisecond))
	if _, err := acquireHuntFileLock(nil, storePath); !errors.Is(err, ErrHuntStoreLockTimeout) {
		uHold2()
		t.Fatalf("expected ErrHuntStoreLockTimeout with nil ctx while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireHuntFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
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
