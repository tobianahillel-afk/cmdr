package eventsearch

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

func TestLot3_EventSearchMultiInstanceConcurrencyAndReloadAcrossAllThreeStores(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// 1. FileSearchJobStore: two independent instances sharing the exact same snapshot file!
	jobPath := filepath.Join(tmp, "multi-jobs.json")
	js1, err := NewFileSearchJobStore(jobPath)
	if err != nil {
		t.Fatal(err)
	}
	js2, err := NewFileSearchJobStore(jobPath)
	if err != nil {
		t.Fatal(err)
	}
	makeJob := func(id string) SearchJob {
		return SearchJob{
			ID:        id,
			RunID:     "run-" + id,
			State:     JobQueued,
			Version:   1,
			CreatedAt: now,
			UpdatedAt: now,
			Provenance: JobProvenance{
				TenantRef:      "tenant-a",
				EnvironmentRef: "env-prod",
				TimeStart:      now.Add(-time.Hour),
				TimeEnd:        now,
				Sources:        []string{"siem-edr"},
				QueryText:      "severity=high",
				CorrelationID:  "corr-" + id,
				QueryVersion:   "qv-1",
			},
			AuditTrail: []AuditEvent{{
				At: now, ActorRef: "analyst-1", TenantRef: "tenant-a", Action: "job.create",
				TargetRef: id, Outcome: "allow", CorrelationID: "corr-" + id, QueryVersion: "qv-1", RunID: "run-" + id,
			}},
		}
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 5; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if e := js1.Create(ctx, makeJob(fmt.Sprintf("job-a-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if e := js2.Create(ctx, makeJob(fmt.Sprintf("job-b-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("FileSearchJobStore multi-instance Create failed: %v", e)
	}
	if all, err := js1.ListByTenant(ctx, "tenant-a"); err != nil || len(all) != 10 {
		t.Fatalf("FileSearchJobStore lost concurrent multi-instance writes: len=%d err=%v", len(all), err)
	}
	// Competing CAS across instances on job-a-00 -> exactly 1 winner, 1 ErrVersionConflict!
	j0, err := js2.Get(ctx, "tenant-a", "job-a-00")
	if err != nil {
		t.Fatal(err)
	}
	var wins, conflicts int32
	var wgCAS sync.WaitGroup
	for idx, st := range []*FileSearchJobStore{js1, js2} {
		wgCAS.Add(1)
		go func(i int, target *FileSearchJobStore) {
			defer wgCAS.Done()
			cand := cloneJob(j0)
			cand.State = JobRunning
			cand.Version = 2
			cand.ExecutionOwner = fmt.Sprintf("coord-%d", i)
			cand.ExecutionFence = 1
			cand.ExecutionLeaseExpiresAt = now.Add(time.Minute)
			cand.UpdatedAt = now.Add(time.Second)
			_, e := target.CompareAndSwap(ctx, 1, cand)
			if e == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(e, ErrVersionConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected FileSearchJobStore CAS error: %v", e)
			}
		}(idx, st)
	}
	wgCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 CAS winner and 1 conflict, got wins=%d conflicts=%d", wins, conflicts)
	}

	// 2. FileTelemetryEventStore: two independent instances sharing the exact same snapshot file!
	telPath := filepath.Join(tmp, "multi-tel.json")
	ts1, err := NewFileTelemetryEventStore(telPath)
	if err != nil {
		t.Fatal(err)
	}
	ts2, err := NewFileTelemetryEventStore(telPath)
	if err != nil {
		t.Fatal(err)
	}
	var wgT sync.WaitGroup
	errT := make(chan error, 10)
	for i := 0; i < 4; i++ {
		wgT.Add(2)
		go func(idx int) {
			defer wgT.Done()
			if e := ts1.PutEvent(ctx, TelemetryRecord{
				EventRef: fmt.Sprintf("evt-a-%02d", idx), TenantRef: "tenant-a", EnvironmentRef: "env-prod",
				Source: "siem-edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
				NormalizedFields: map[string]string{"host": "h1"},
			}); e != nil {
				errT <- e
			}
		}(i)
		go func(idx int) {
			defer wgT.Done()
			if e := ts2.PutEvent(ctx, TelemetryRecord{
				EventRef: fmt.Sprintf("evt-b-%02d", idx), TenantRef: "tenant-a", EnvironmentRef: "env-prod",
				Source: "siem-edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
				NormalizedFields: map[string]string{"host": "h2"},
			}); e != nil {
				errT <- e
			}
		}(i)
	}
	wgT.Wait()
	close(errT)
	for e := range errT {
		t.Fatalf("FileTelemetryEventStore multi-instance PutEvent failed: %v", e)
	}
	evts, err := ts1.QueryEvents(ctx, "tenant-a", "env-prod", []string{"siem-edr"}, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || len(evts) != 8 {
		t.Fatalf("FileTelemetryEventStore lost writes: len=%d err=%v", len(evts), err)
	}
	if err := ts2.SetSourceFreshness(ctx, SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "siem-edr", Available: true, CheckedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if fr, ok, err := ts1.GetSourceFreshness(ctx, "tenant-a", "env-prod", "siem-edr"); err != nil || !ok || fr.Source != "siem-edr" {
		t.Fatalf("FileTelemetryEventStore cross-instance freshness reload failed: %#v ok=%v err=%v", fr, ok, err)
	}
	if _, err := ts2.GetEvent(ctx, "tenant-a", "env-prod", "siem-edr", "evt-a-00"); err != nil {
		t.Fatalf("FileTelemetryEventStore cross-instance GetEvent failed: %v", err)
	}

	// 3. FileQueryExecutionStore: two independent instances sharing the exact same snapshot file!
	execPath := filepath.Join(tmp, "multi-exec.json")
	es1, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatal(err)
	}
	es2, err := NewFileQueryExecutionStore(execPath)
	if err != nil {
		t.Fatal(err)
	}
	var wgE sync.WaitGroup
	errE := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wgE.Add(2)
		go func(idx int) {
			defer wgE.Done()
			if e := es1.SaveExecution(ctx, QueryExecutionRecord{
				JobID: fmt.Sprintf("job-a-%02d", idx), RunID: fmt.Sprintf("run-a-%02d", idx), TenantRef: "tenant-a", EnvironmentRef: "env-prod",
				QueryText: "severity=high", QueryVersion: "qv-1", CorrelationID: "corr-1",
				TimeStart: now.Add(-time.Hour), TimeEnd: now, RequestedSources: []string{"siem-edr"}, CompletedSources: []string{"siem-edr"},
				ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
			}); e != nil {
				errE <- e
			}
		}(i)
		go func(idx int) {
			defer wgE.Done()
			if e := es2.SaveExecution(ctx, QueryExecutionRecord{
				JobID: fmt.Sprintf("job-b-%02d", idx), RunID: fmt.Sprintf("run-b-%02d", idx), TenantRef: "tenant-a", EnvironmentRef: "env-prod",
				QueryText: "severity=high", QueryVersion: "qv-1", CorrelationID: "corr-2",
				TimeStart: now.Add(-time.Hour), TimeEnd: now, RequestedSources: []string{"siem-edr"}, CompletedSources: []string{"siem-edr"},
				ExecutedAt: now, ExpiresAt: now.Add(time.Hour),
			}); e != nil {
				errE <- e
			}
		}(i)
	}
	wgE.Wait()
	close(errE)
	for e := range errE {
		t.Fatalf("FileQueryExecutionStore multi-instance SaveExecution failed: %v", e)
	}
	if list, err := es1.ListExecutions(ctx, "tenant-a"); err != nil || len(list) != 8 {
		t.Fatalf("FileQueryExecutionStore lost writes: len=%d err=%v", len(list), err)
	}
	if _, err := es2.GetExecution(ctx, "tenant-a", "run-a-00"); err != nil {
		t.Fatalf("FileQueryExecutionStore cross-instance GetExecution failed: %v", err)
	}

	// 4. Stale lock recovery & active lock timeout.
	stalePath := filepath.Join(tmp, "stale-es.json")
	_ = os.WriteFile(stalePath+".lock", []byte(`{"pid":99999}`), 0o600)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePath+".lock", old, old)
	if _, err := NewFileSearchJobStore(stalePath); err != nil {
		t.Fatalf("stale lock recovery failed: %v", err)
	}
	heldPath := filepath.Join(tmp, "held-es.json")
	holdHeld, err := acquireEventSearchFileLock(ctx, heldPath)
	if err != nil {
		t.Fatalf("acquire held-es lock: %v", err)
	}
	defer holdHeld()
	atomic.StoreInt64(&esFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&esFileLockTimeoutOverride, 0) })
	if _, err := acquireEventSearchFileLock(ctx, heldPath); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout, got %v", err)
	}
	if _, err := acquireEventSearchFileLock(nil, heldPath); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout with nil ctx, got %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireEventSearchFileLock(canceledCtx, heldPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireEventSearchFileLock(ctx, ""); err == nil {
		t.Fatal("expected empty path lock error")
	}
	if err := syncEventSearchDir(filepath.Join(tmp, "missing-dir")); err == nil {
		t.Fatal("expected syncEventSearchDir error")
	}
	// Held lock fails closed across all 3 Event Search file stores.
	if _, err := NewFileSearchJobStore(heldPath); err == nil {
		t.Fatal("expected lock timeout on NewFileSearchJobStore")
	}
	if _, err := NewFileTelemetryEventStore(heldPath); err == nil {
		t.Fatal("expected lock timeout on NewFileTelemetryEventStore")
	}
	if _, err := NewFileQueryExecutionStore(heldPath); err == nil {
		t.Fatal("expected lock timeout on NewFileQueryExecutionStore")
	}
	holdHeld()
	hJob, err := acquireEventSearchFileLock(ctx, jobPath)
	if err != nil {
		t.Fatalf("hJob: %v", err)
	}
	if err := js1.Create(ctx, makeJob("j-lock")); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on job Create, got %v", err)
	}
	if _, err := js1.Get(ctx, "tenant-a", "job-a-00"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on job Get, got %v", err)
	}
	if _, err := js1.CompareAndSwap(ctx, 1, makeJob("job-a-00")); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on job CAS, got %v", err)
	}
	if _, err := js1.ListByTenant(ctx, "tenant-a"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on job ListByTenant, got %v", err)
	}
	hJob()

	hTel, err := acquireEventSearchFileLock(ctx, telPath)
	if err != nil {
		t.Fatalf("hTel: %v", err)
	}
	if err := ts1.PutEvent(ctx, TelemetryRecord{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "siem-edr", EventRef: "ev-l"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on tel PutEvent, got %v", err)
	}
	if _, err := ts1.GetEvent(ctx, "tenant-a", "env-prod", "siem-edr", "ev-a-00"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on tel GetEvent, got %v", err)
	}
	if _, err := ts1.QueryEvents(ctx, "tenant-a", "env-prod", []string{"siem-edr"}, now.Add(-time.Hour), now.Add(time.Hour)); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on tel QueryEvents, got %v", err)
	}
	hTel()

	hExec, err := acquireEventSearchFileLock(ctx, execPath)
	if err != nil {
		t.Fatalf("hExec: %v", err)
	}
	if err := es1.SaveExecution(ctx, QueryExecutionRecord{RunID: "r-lock", TenantRef: "tenant-a"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on exec SaveExecution, got %v", err)
	}
	if _, err := es1.GetExecution(ctx, "tenant-a", "run-a-00"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on exec GetExecution, got %v", err)
	}
	if _, err := es1.ListExecutions(ctx, "tenant-a"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout on exec ListExecutions, got %v", err)
	}
	hExec()
	atomic.StoreInt64(&esFileLockTimeoutOverride, 0)

	// Lot 3 P1-2 regression: verified unlock ownership & stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(tmp, "es-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&esStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&esFileLockTimeoutOverride, int64(5*time.Second))
	t.Cleanup(func() {
		atomic.StoreInt64(&esStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&esFileLockTimeoutOverride, 0)
	})
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireEventSearchFileLock(ctx, racePath)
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
	atomic.StoreInt64(&esStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&esFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&esStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&esFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireEventSearchFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireEventSearchFileLock(context.Background(), storePath); !errors.Is(err, ErrStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireEventSearchFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireEventSearchFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait while lock is held returns context.DeadlineExceeded cleanly.
	atomic.StoreInt64(&esFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireEventSearchFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireEventSearchFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireEventSearchFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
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

	// writeSnapshotAtomic fails closed when target is a directory or parent is blocked by a regular file.
	if err := (&FileSearchJobStore{path: t.TempDir()}).writeSnapshotAtomic(nil); err == nil {
		t.Fatal("expected error writing search job snapshot onto directory")
	}
	if err := (&FileSearchJobStore{path: filepath.Join(blocker, "jobs.json")}).writeSnapshotAtomic(nil); err == nil {
		t.Fatal("expected error writing search job snapshot under file parent")
	}
}
