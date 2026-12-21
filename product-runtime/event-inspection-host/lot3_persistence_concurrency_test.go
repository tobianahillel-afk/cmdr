package inspectionhost

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLot3InspectionSessionResolverMultiInstanceSyncAndRevocation(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "insp-sessions-multi.json")

	rA, err := NewDurableVerifiedSessionResolver(storePath)
	if err != nil {
		t.Fatalf("rA: %v", err)
	}
	rB, err := NewDurableVerifiedSessionResolver(storePath)
	if err != nil {
		t.Fatalf("rB: %v", err)
	}

	exp := time.Now().UTC().Add(time.Hour)
	const perInst = 6
	var wg sync.WaitGroup
	errCh := make(chan error, perInst*2)
	for i := 0; i < perInst; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			e := rA.RegisterSession(fmt.Sprintf("insp-a-multi-%04d", idx), Session{
				Principal: fmt.Sprintf("user-a-%d", idx), Tenant: "tenant-a", Environment: "prod",
				AuthorizedEnvironments: []string{"prod"},
			}, exp)
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			e := rB.RegisterSession(fmt.Sprintf("insp-b-multi-%04d", idx), Session{
				Principal: fmt.Sprintf("user-b-%d", idx), Tenant: "tenant-a", Environment: "prod",
				AuthorizedEnvironments: []string{"prod"},
			}, exp)
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent RegisterSession error: %v", e)
	}

	// Token registered on A is immediately resolvable on B without restart.
	reqA := httptest.NewRequest("GET", "/inspect", nil)
	reqA.Header.Set("Authorization", "Bearer insp-a-multi-0000")
	_, sess, err := rB.ResolveInspectionSession(reqA)
	if err != nil || sess.Principal != "user-a-0" {
		t.Fatalf("expected rB to resolve token from rA, got %+v err=%v", sess, err)
	}

	// Revocation on B immediately rejects token on A!
	if err := rB.RevokeSessionErr("insp-a-multi-0000"); err != nil {
		t.Fatalf("RevokeSessionErr: %v", err)
	}
	if _, _, err := rA.ResolveInspectionSession(reqA); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("expected revoked token to fail immediately on rA, got %v", err)
	}

	// Rotation on A immediately invalidates old token and activates new token on B!
	if err := rA.RotateSession("insp-b-multi-0000", "insp-b-rotated-0000", Session{
		Principal: "user-b-0", Tenant: "tenant-a", Environment: "prod",
		AuthorizedEnvironments: []string{"prod"},
	}, exp); err != nil {
		t.Fatalf("RotateSession: %v", err)
	}
	reqOld := httptest.NewRequest("GET", "/inspect", nil)
	reqOld.Header.Set("Authorization", "Bearer insp-b-multi-0000")
	if _, _, err := rB.ResolveInspectionSession(reqOld); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("expected rotated old token to fail on rB, got %v", err)
	}
	reqNew := httptest.NewRequest("GET", "/inspect", nil)
	reqNew.Header.Set("Authorization", "Bearer insp-b-rotated-0000")
	if _, sc, err := rB.ResolveInspectionSession(reqNew); err != nil || sc.Principal != "user-b-0" {
		t.Fatalf("expected rotated new token to succeed on rB, got %+v err=%v", sc, err)
	}
}

func TestLot3InspectionStaleLockRecoveryAndTimeout(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "insp-lock.json")
	lockPath := storePath + ".lock"

	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&inspStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&inspStaleFileLockTTLOverride, 0) })

	unlock, err := acquireInspectionFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	atomic.StoreInt64(&inspStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&inspFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&inspFileLockTimeoutOverride, 0) })

	hold, err := acquireInspectionFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireInspectionFileLock(context.Background(), storePath); !errors.Is(err, ErrInspectionStoreLockTimeout) {
		t.Fatalf("expected ErrInspectionStoreLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireInspectionFileLock(canceledCtx, storePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	hold()

	// Lot 3 P1-1 regression: RevokeSessionErr under transient lock failure MUST NOT resurrect on subsequent reload.
	sessPath := filepath.Join(t.TempDir(), "insp-rev-p1.json")
	r1, err := NewDurableVerifiedSessionResolver(sessPath)
	if err != nil {
		t.Fatalf("r1: %v", err)
	}
	r2, err := NewDurableVerifiedSessionResolver(sessPath)
	if err != nil {
		t.Fatalf("r2: %v", err)
	}
	exp := time.Now().UTC().Add(time.Hour)
	scA := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	scB := Session{Principal: "bob", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	if err := r1.RegisterSession("insp-p1-tok-0001", scA, exp); err != nil {
		t.Fatalf("r1 register: %v", err)
	}
	if err := r2.RegisterSession("insp-p1-tok-0002", scB, exp); err != nil {
		t.Fatalf("r2 register: %v", err)
	}
	hSess, err := acquireInspectionFileLock(context.Background(), sessPath)
	if err != nil {
		t.Fatalf("hSess: %v", err)
	}
	if err := r1.RevokeSessionErr("insp-p1-tok-0001"); !errors.Is(err, ErrInspectionStoreLockTimeout) {
		t.Fatalf("expected lock timeout revoking tok-1, got %v", err)
	}
	if err := r1.RevokeSessionErr("insp-p1-tok-0002"); !errors.Is(err, ErrInspectionStoreLockTimeout) {
		t.Fatalf("expected lock timeout revoking unloaded tok-2, got %v", err)
	}
	hSess()
	// After lock clears (disk STILL has Revoked:false), both tok-1 and tok-2 MUST remain rejected on r1!
	for _, tok := range []string{"insp-p1-tok-0001", "insp-p1-tok-0002"} {
		req := httptest.NewRequest("GET", "/inspect", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if _, _, err := r1.ResolveInspectionSession(req); !errors.Is(err, ErrInspectionUnauthorized) {
			t.Fatalf("P1-1: token %s resurrected after transient lock failure, got %v", tok, err)
		}
	}

	// Lot 3 P1-2 regression: multi-contender kernel lock mutual exclusion with pre-existing lockfile.
	racePath := filepath.Join(t.TempDir(), "insp-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	_ = os.Chtimes(racePath+".lock", old, old)
	_ = os.Chtimes(racePath+".lock.reclaim", old, old)
	atomic.StoreInt64(&inspStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&inspFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ul, e := acquireInspectionFileLock(context.Background(), racePath)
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
	wg.Wait()
}

func TestLot3_CodexP1_LiveLockExceedingTTLNeverReclaimed(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "codex-p1-live-ttl.json")
	lockPath := storePath + ".lock"
	atomic.StoreInt64(&inspStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&inspFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&inspStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&inspFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireInspectionFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireInspectionFileLock(context.Background(), storePath); !errors.Is(err, ErrInspectionStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireInspectionFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireInspectionFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait while lock is held returns context.DeadlineExceeded cleanly.
	atomic.StoreInt64(&inspFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireInspectionFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireInspectionFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireInspectionFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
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
