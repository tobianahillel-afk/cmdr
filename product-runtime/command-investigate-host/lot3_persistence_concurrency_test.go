package commandinvestigatehost

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestLot3HostSessionResolverMultiInstanceSyncAndRevocation(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "ws-sessions-multi.json")

	rA, err := NewDurableWorkspaceSessionResolver(storePath)
	if err != nil {
		t.Fatalf("rA: %v", err)
	}
	rB, err := NewDurableWorkspaceSessionResolver(storePath)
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
			e := rA.RegisterSession(fmt.Sprintf("tok-a-multi-%04d", idx), queue.SessionScope{
				Principal: fmt.Sprintf("user-a-%d", idx), Tenant: "tenant-a", Environment: "prod",
			}, exp)
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			e := rB.RegisterSession(fmt.Sprintf("tok-b-multi-%04d", idx), queue.SessionScope{
				Principal: fmt.Sprintf("user-b-%d", idx), Tenant: "tenant-a", Environment: "prod",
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
	reqA := httptest.NewRequest("GET", "/command", nil)
	reqA.Header.Set("Authorization", "Bearer tok-a-multi-0000")
	scope, err := rB.ResolveSession(ctx, reqA)
	if err != nil || scope.Principal != "user-a-0" {
		t.Fatalf("expected rB to resolve token from rA, got %+v err=%v", scope, err)
	}

	// Revocation on B immediately rejects token on A!
	if err := rB.RevokeSessionErr("tok-a-multi-0000"); err != nil {
		t.Fatalf("RevokeSessionErr: %v", err)
	}
	if _, err := rA.ResolveSession(ctx, reqA); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("expected revoked token to fail immediately on rA, got %v", err)
	}

	// Rotation on A immediately invalidates old token and activates new token on B!
	if err := rA.RotateSession("tok-b-multi-0000", "tok-b-rotated-0000", queue.SessionScope{
		Principal: "user-b-0", Tenant: "tenant-a", Environment: "prod",
	}, exp); err != nil {
		t.Fatalf("RotateSession: %v", err)
	}
	reqOld := httptest.NewRequest("GET", "/command", nil)
	reqOld.Header.Set("Authorization", "Bearer tok-b-multi-0000")
	if _, err := rB.ResolveSession(ctx, reqOld); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("expected rotated old token to fail on rB, got %v", err)
	}
	reqNew := httptest.NewRequest("GET", "/command", nil)
	reqNew.Header.Set("Authorization", "Bearer tok-b-rotated-0000")
	if sc, err := rB.ResolveSession(ctx, reqNew); err != nil || sc.Principal != "user-b-0" {
		t.Fatalf("expected rotated new token to succeed on rB, got %+v err=%v", sc, err)
	}
}

func TestLot3HostCaseBridgeMultiInstanceConcurrency(t *testing.T) {
	ctx := context.Background()
	bridgePath := filepath.Join(t.TempDir(), "case-bridge-multi.json")

	auth := NewWorkspaceCommandAuthorizer()
	auth.Grant("alice", "tenant-a", "prod", queue.PermInvestigateCaseCreate, queue.PermInvestigateCaseRead)

	bA, err := NewFileWorkspaceInvestigateCaseBridge(bridgePath, auth)
	if err != nil {
		t.Fatalf("bA: %v", err)
	}
	bB, err := NewFileWorkspaceInvestigateCaseBridge(bridgePath, auth)
	if err != nil {
		t.Fatalf("bB: %v", err)
	}

	caller := queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}
	const perInst = 5
	var wg sync.WaitGroup
	idsCh := make(chan string, perInst*2)
	errCh := make(chan error, perInst*2)
	for i := 0; i < perInst; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, e := bA.OpenOrLinkCaseFromCommand(ctx, caller, queue.CommandCaseHandoffRequest{
				TenantRef: "tenant-a", EnvironmentRef: "prod",
			})
			if e != nil {
				errCh <- e
				return
			}
			idsCh <- res.CaseID
		}()
		go func() {
			defer wg.Done()
			res, e := bB.OpenOrLinkCaseFromCommand(ctx, caller, queue.CommandCaseHandoffRequest{
				TenantRef: "tenant-a", EnvironmentRef: "prod",
			})
			if e != nil {
				errCh <- e
				return
			}
			idsCh <- res.CaseID
		}()
	}
	wg.Wait()
	close(errCh)
	close(idsCh)
	for e := range errCh {
		t.Fatalf("concurrent OpenOrLinkCaseFromCommand error: %v", e)
	}

	seen := map[string]bool{}
	for id := range idsCh {
		if seen[id] {
			t.Fatalf("duplicate case ID allocated across concurrent instances: %s", id)
		}
		seen[id] = true
	}
	if len(seen) != perInst*2 {
		t.Fatalf("expected %d unique case IDs, got %d", perInst*2, len(seen))
	}

	idsB, err := bB.ListCasesForScope(ctx, "tenant-a", "prod")
	if err != nil || len(idsB) != perInst*2 {
		t.Fatalf("expected %d cases on bB, got %d err=%v", perInst*2, len(idsB), err)
	}

	// Revocation on bA immediately denies AuthorizeCaseRead and ReadAuthorizedCaseSummary on bB!
	revokedID := idsB[0]
	if err := bA.RevokeCase("tenant-a", "prod", revokedID); err != nil {
		t.Fatalf("RevokeCase: %v", err)
	}
	sum, err := bB.ReadAuthorizedCaseSummary(ctx, "alice", "tenant-a", "prod", revokedID)
	if err != nil || sum != nil {
		t.Fatalf("expected nil summary for revoked case on bB, got %+v err=%v", sum, err)
	}
	dec, err := bB.AuthorizeCaseRead(ctx, timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, revokedID)
	if err != nil || dec != "deny" {
		t.Fatalf("expected deny on bB for revoked case, got %q err=%v", dec, err)
	}

	if fi, err := os.Stat(bridgePath); err != nil {
		t.Fatalf("stat bridge: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 permissions, got %o", fi.Mode().Perm())
	}
}

func TestLot3HostStaleLockRecoveryAndTimeout(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "host-lock.json")
	lockPath := storePath + ".lock"

	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&hostStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&hostStaleFileLockTTLOverride, 0) })

	unlock, err := acquireHostFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	atomic.StoreInt64(&hostStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&hostFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&hostFileLockTimeoutOverride, 0) })

	hold, err := acquireHostFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireHostFileLock(context.Background(), storePath); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected ErrHostStoreLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireHostFileLock(canceledCtx, storePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireHostFileLock(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty lock path")
	}
	if err := syncHostStoreDir(filepath.Join(t.TempDir(), "missing-dir")); err == nil {
		t.Fatal("expected error syncing nonexistent dir")
	}

	// Verify durable resolvers and case bridge handle held lock + corrupt snapshot fail-closed.
	if _, err := NewDurableWorkspaceSessionResolver(storePath); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout opening durable resolver, got %v", err)
	}
	auth := NewWorkspaceCommandAuthorizer()
	auth.Grant("alice", "tenant-a", "prod", queue.PermInvestigateCaseCreate, queue.PermInvestigateCaseRead)
	if _, err := NewFileWorkspaceInvestigateCaseBridge(storePath, auth); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout opening case bridge, got %v", err)
	}
	hold()

	// Codex P1 fail-closed: RevokeSessionErr MUST still revoke in memory even if file lock times out or disk is corrupt.
	sessPath := filepath.Join(t.TempDir(), "rev-failclosed.json")
	res, err := NewDurableWorkspaceSessionResolver(sessPath)
	if err != nil {
		t.Fatalf("NewDurableWorkspaceSessionResolver: %v", err)
	}
	exp := time.Now().UTC().Add(time.Hour)
	if err := res.RegisterSession("tok-fc-00000001", queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}, exp); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if err := res.RegisterSession("tok-fc-00000002", queue.SessionScope{Principal: "bob", Tenant: "tenant-a", Environment: "prod"}, exp); err != nil {
		t.Fatalf("RegisterSession 2: %v", err)
	}
	holdSess, err := acquireHostFileLock(context.Background(), sessPath)
	if err != nil {
		t.Fatalf("holdSess: %v", err)
	}
	if err := res.RegisterSession("tok-fc-00000003", queue.SessionScope{Principal: "carol", Tenant: "tenant-a", Environment: "prod"}, exp); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout on RegisterSession, got %v", err)
	}
	if err := res.RotateSession("tok-fc-00000001", "tok-fc-rot-0001", queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}, exp); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout on RotateSession, got %v", err)
	}
	if err := res.RevokeSessionErr("tok-fc-00000001"); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout error on RevokeSessionErr, got %v", err)
	}
	// Also revoke a cross-instance token not yet loaded in res while lock is held (Lot 3 P1-1).
	if err := res.RevokeSessionErr("tok-cross-inst-001"); !errors.Is(err, ErrHostStoreLockTimeout) {
		t.Fatalf("expected lock timeout on unloaded token RevokeSessionErr, got %v", err)
	}
	req1 := httptest.NewRequest("GET", "/command", nil)
	req1.Header.Set("Authorization", "Bearer tok-fc-00000001")
	if _, err := res.ResolveSession(context.Background(), req1); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("expected ResolveSession fail-closed under lock timeout, got %v", err)
	}
	holdSess()

	// Lot 3 P1-1 regression: Once lock clears and disk STILL has Revoked:false, reload MUST NOT resurrect tok-fc-00000001!
	if _, err := res.ResolveSession(context.Background(), req1); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P1-1: transient lock failure on RevokeSessionErr MUST NOT allow resurrection on reload, got %v", err)
	}
	// Register tok-cross-inst-001 via Instance 2 on disk, then verify Instance 1 still refuses it due to localRevoked!
	res2, err := NewDurableWorkspaceSessionResolver(sessPath)
	if err != nil {
		t.Fatalf("res2: %v", err)
	}
	if err := res2.RegisterSession("tok-cross-inst-001", queue.SessionScope{Principal: "dave", Tenant: "tenant-a", Environment: "prod"}, exp); err != nil {
		t.Fatalf("res2 RegisterSession: %v", err)
	}
	reqCross := httptest.NewRequest("GET", "/command", nil)
	reqCross.Header.Set("Authorization", "Bearer tok-cross-inst-001")
	if _, err := res.ResolveSession(context.Background(), reqCross); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P1-1: unloaded cross-instance token revoked during lock failure MUST stay rejected after reload, got %v", err)
	}
	if err := res.RegisterSession("tok-fc-00000001", queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}, exp); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P1-1: re-registering locally revoked token must fail, got %v", err)
	}
	if err := res.RotateSession("tok-fc-00000001", "tok-fc-new-0009", queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}, exp); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P1-1: rotating locally revoked token must fail, got %v", err)
	}

	// Lot 3 P1-2 regression: nil-ctx timeout + multi-contender kernel lock mutual exclusion.
	lockRacePath := filepath.Join(t.TempDir(), "race-host.json")
	u1, err := acquireHostFileLock(context.Background(), lockRacePath)
	if err != nil {
		t.Fatalf("u1: %v", err)
	}
	if _, err := acquireHostFileLock(nil, lockRacePath); !errors.Is(err, ErrHostStoreLockTimeout) { //nolint:staticcheck // intentional nil-context check
		u1()
		t.Fatalf("expected ErrHostStoreLockTimeout with nil ctx, got %v", err)
	}
	u1()
	if _, statErr := os.Lstat(lockRacePath + ".lock"); statErr != nil {
		t.Fatalf("kernel lock anchor expected: %v", statErr)
	}
	// Pre-existing dead lockfile under 8 concurrent contenders.
	_ = os.WriteFile(lockRacePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(lockRacePath+".lock.reclaim", []byte("stale"), 0o600)
	oldTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockRacePath+".lock", oldTime, oldTime)
	_ = os.Chtimes(lockRacePath+".lock.reclaim", oldTime, oldTime)
	atomic.StoreInt64(&hostStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&hostFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireHostFileLock(context.Background(), lockRacePath)
			if e != nil {
				t.Errorf("concurrent stale reclaim failed: %v", e)
				return
			}
			if cur := atomic.AddInt32(&active, 1); cur != 1 {
				t.Errorf("P1-2: mutual exclusion violated during stale reclaim: active=%d", cur)
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			ul()
		}()
	}
	rWG.Wait()
	atomic.StoreInt64(&hostStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&hostFileLockTimeoutOverride, int64(30*time.Millisecond))

	// Corrupt session snapshot on disk -> RevokeSessionErr returns ErrSessionStoreCorrupt and still marks in-memory revoked.
	if err := os.WriteFile(sessPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt sessPath: %v", err)
	}
	if err := res.RevokeSessionErr("tok-fc-00000002"); !errors.Is(err, ErrSessionStoreCorrupt) {
		t.Fatalf("expected ErrSessionStoreCorrupt on RevokeSessionErr, got %v", err)
	}
	if _, err := res.ResolveSession(context.Background(), req1); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("expected unauthorized on corrupt snapshot, got %v", err)
	}

	// Case bridge error paths: corrupt disk snapshot & writeBoundedCaseSnapshot guards.
	bridgePath := filepath.Join(t.TempDir(), "bridge-err.json")
	br, err := NewFileWorkspaceInvestigateCaseBridge(bridgePath, auth)
	if err != nil {
		t.Fatalf("NewFileWorkspaceInvestigateCaseBridge: %v", err)
	}
	if err := br.SeedCase("tenant-a", "prod", "case-cmd-5", "open"); err != nil {
		t.Fatalf("SeedCase: %v", err)
	}
	if err := os.WriteFile(bridgePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt bridgePath: %v", err)
	}
	if err := br.SeedCase("tenant-a", "prod", "case-cmd-6", "open"); err == nil {
		t.Fatal("expected error seeding on corrupt bridge")
	}
	if err := br.RevokeCase("tenant-a", "prod", "case-cmd-5"); err == nil {
		t.Fatal("expected error revoking on corrupt bridge")
	}
	if _, err := br.ReadAuthorizedCaseSummary(context.Background(), "alice", "tenant-a", "prod", "case-cmd-5"); err == nil {
		t.Fatal("expected error reading summary on corrupt bridge")
	}
	if _, err := br.OpenOrLinkCaseFromCommand(context.Background(), queue.CommandCallerContext{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod"}); err == nil {
		t.Fatal("expected error on OpenOrLinkCaseFromCommand with corrupt bridge")
	}
	if _, err := br.ListCasesForScope(context.Background(), "tenant-a", "prod"); err == nil {
		t.Fatal("expected error listing cases on corrupt bridge")
	}
	if dec, err := br.AuthorizeCaseRead(context.Background(), timeline.PrincipalIdentity{ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod"}, "case-cmd-5"); err == nil || dec != "deny" {
		t.Fatalf("expected deny+err on corrupt bridge, got %q err=%v", dec, err)
	}
	srcBr := &WorkspaceTimelineSourceBridge{auth: auth, cases: br}
	if _, err := srcBr.ResolveSourceIdentity(context.Background(), "tenant-a", "prod", "case-cmd-5", "src-1"); err == nil {
		t.Fatal("expected error resolving source identity on corrupt bridge")
	}
	if err := writeBoundedCaseSnapshot(t.TempDir(), map[string]string{"a": "b"}, 1024); err == nil {
		t.Fatal("expected error writing bridge snapshot to directory")
	}
	if err := writeBoundedCaseSnapshot(filepath.Join(t.TempDir(), "small.json"), map[string]string{"a": "0123456789abcdef"}, 8); err == nil {
		t.Fatal("expected error exceeding bridge snapshot limit")
	}
	// canReadWorkQueue with nil auth & non-WorkQueue fallback.
	retNil := NewCommandInvestigateReturnAuthorizer("alice", "tenant-a", "prod", nil, nil, nil, nil)
	if retNil.canReadWorkQueue(context.Background(), "tenant-a", "prod") {
		t.Fatal("expected false for nil auth")
	}
}

func TestLot3_CodexP1_LiveLockExceedingTTLNeverReclaimed(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "codex-p1-live-ttl.json")
	lockPath := storePath + ".lock"
	atomic.StoreInt64(&hostStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&hostFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&hostStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&hostFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireHostFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireHostFileLock(context.Background(), storePath); !errors.Is(err, ErrHostStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireHostFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireHostFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait while lock is held returns context.Canceled cleanly.
	atomic.StoreInt64(&hostFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireHostFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireHostFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireHostFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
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
