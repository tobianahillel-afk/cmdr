package eventsearch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type toggleAuthorizer struct {
	mu      sync.RWMutex
	allowed map[Operation]bool
	reqs    []OperationAuthRequest
}

func newAllowAllAuthorizer() *toggleAuthorizer {
	return &toggleAuthorizer{
		allowed: map[Operation]bool{
			OpJobCreate:  true,
			OpJobStart:   true,
			OpJobExecute: true,
			OpJobCancel:  true,
			OpJobRetry:   true,
			OpJobRead:    true,
			OpJobRecover: true,
		},
	}
}

func (a *toggleAuthorizer) SetAllowed(op Operation, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.allowed[op] = ok
}

func (a *toggleAuthorizer) AuthorizeOperation(_ context.Context, req OperationAuthRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reqs = append(a.reqs, req)
	if !a.allowed[req.Operation] {
		return errors.New("INTERNAL_PDP_DENY_DETAIL")
	}
	return nil
}

type funcBackend struct {
	fn func(context.Context, BackendRequest) (BackendResult, error)
}

func (f funcBackend) Execute(ctx context.Context, req BackendRequest) (BackendResult, error) {
	return f.fn(ctx, req)
}

func strictValidInput() Input {
	in := validInput()
	in.AuthorizedEnvironments = []string{"env-prod"}
	in.QueryText = "host=web-01 AND level=error"
	in.RequireQueryText = true
	return in
}

func TestAUDIT_H_CreateAuthorizedAndStrictBackendEnvironment(t *testing.T) {
	ctx := context.Background()
	auth := newAllowAllAuthorizer()
	backend := funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{
			TenantRef:        req.TenantRef,
			EnvironmentRef:   req.EnvironmentRef,
			CompletedSources: append([]string(nil), req.Sources...),
			ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-1"}},
		}, nil
	}}
	orch, err := NewAuthorizedOrchestrator(backend, auth)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}

	// Legacy orchestrator fails closed on CreateAuthorized.
	legacy, _ := NewOrchestrator(backend)
	if _, err := legacy.CreateAuthorized(ctx, strictValidInput(), testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected ErrOperationUnauthorized from legacy CreateAuthorized, got %v", err)
	}
	// Nil ctx or cancelled ctx fails closed on CreateAuthorized.
	if _, err := orch.CreateAuthorized(nil, strictValidInput(), testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected ErrOperationUnauthorized on nil ctx, got %v", err)
	}
	// Missing AuthorizedEnvironments or blank QueryText rejected by ValidateStrict in CreateAuthorized.
	noEnv := strictValidInput()
	noEnv.AuthorizedEnvironments = nil
	if _, err := orch.CreateAuthorized(ctx, noEnv, testAudit()); err == nil || !strings.Contains(err.Error(), string(ErrorUnauthorizedEnvironment)) {
		t.Fatalf("expected unauthorized-environment from CreateAuthorized, got %v", err)
	}
	noQuery := strictValidInput()
	noQuery.QueryText = ""
	if _, err := orch.CreateAuthorized(ctx, noQuery, testAudit()); err == nil || !strings.Contains(err.Error(), string(ErrorInvalidQuery)) {
		t.Fatalf("expected invalid-query from CreateAuthorized, got %v", err)
	}

	// Revoking OpJobCreate rejects BOTH CreateAuthorized and Create on an authorized orchestrator.
	auth.SetAllowed(OpJobCreate, false)
	if _, err := orch.CreateAuthorized(ctx, strictValidInput(), testAudit()); !errors.Is(err, ErrOperationUnauthorized) || strings.Contains(err.Error(), "INTERNAL_PDP_DENY_DETAIL") {
		t.Fatalf("expected sanitized ErrOperationUnauthorized on denied CreateAuthorized, got %v", err)
	}
	if _, err := orch.Create(strictValidInput(), testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected OpJobCreate enforcement in Create when authorizer is configured, got %v", err)
	}
	auth.SetAllowed(OpJobCreate, true)

	job, err := orch.CreateAuthorized(ctx, strictValidInput(), testAudit())
	if err != nil || job.State != JobQueued || job.Provenance.QueryText != "host=web-01 AND level=error" {
		t.Fatalf("CreateAuthorized failed: err=%v job=%+v", err, job)
	}

	// Authoritative ExecuteAuthorized MUST reject BackendResult with empty EnvironmentRef.
	missingEnvBackend := funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{
			TenantRef:        req.TenantRef,
			EnvironmentRef:   "",
			CompletedSources: append([]string(nil), req.Sources...),
			ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-leak"}},
		}, nil
	}}
	strictOrch, err := NewAuthorizedOrchestrator(missingEnvBackend, auth)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}
	failed, err := strictOrch.ExecuteAuthorized(ctx, job, testAudit())
	if !errors.Is(err, ErrBackendResultInvalid) || failed.State != JobFailed || len(failed.ResultRefs) != 0 {
		t.Fatalf("expected ErrBackendResultInvalid on empty BackendResult.EnvironmentRef, got state=%s refs=%v err=%v", failed.State, failed.ResultRefs, err)
	}
}

// TestAUDIT_I_CoordinatorMandatoryLifecycleAndConcurrency covers all 7 mandatory AUDIT-I tests:
// 1. Cancel before start
// 2. Cancel during live execution (bound to backend context)
// 3. Simultaneous cancel vs completion race
// 4. Double execution prevention
// 5. Concurrent retry with unique IDs/RunIDs
// 6. Permission revocation across Create/Start/Execute/Cancel/Retry
// 7. Restart and durable restoration (+ timeout partial-result preservation)
func TestAUDIT_I_CoordinatorMandatoryLifecycleAndConcurrency(t *testing.T) {
	ctx := context.Background()

	// Constructor fail-closed checks.
	legacyOrch, _ := NewOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}})
	if _, err := NewSearchJobCoordinator(legacyOrch, NewInMemorySearchJobStore()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected fail-closed rejection when orchestrator lacks authorizer, got %v", err)
	}
	authCheck := newAllowAllAuthorizer()
	authOrchCheck, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}, authCheck)
	var typedNilStore *InMemorySearchJobStore
	if _, err := NewSearchJobCoordinator(authOrchCheck, typedNilStore); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected ErrInvalidStore for typed-nil store, got %v", err)
	}

	// 1. Cancel before start: queued -> cancelled, backend never called, subsequent Execute rejected.
	t.Run("1_cancel_before_start", func(t *testing.T) {
		var calls atomic.Int32
		auth := newAllowAllAuthorizer()
		orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			calls.Add(1)
			return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
		}}, auth)
		coord, err := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
		if err != nil {
			t.Fatal(err)
		}
		created, err := coord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatal(err)
		}
		cancelled, err := coord.Cancel(ctx, "tenant-a", created.ID, testAudit())
		if err != nil || cancelled.State != JobCancelled || cancelled.Version != 2 {
			t.Fatalf("cancel before start failed: err=%v job=%+v", err, cancelled)
		}
		if _, err := coord.Execute(ctx, "tenant-a", created.ID, testAudit()); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition executing cancelled job, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("backend was invoked on pre-cancelled job: %d", calls.Load())
		}
		// Cross-tenant lookup fails closed.
		if _, err := coord.Get(ctx, "tenant-b", created.ID, testAudit()); !errors.Is(err, ErrJobNotFound) {
			t.Fatalf("cross-tenant Get did not fail with ErrJobNotFound: %v", err)
		}
	})

	// 2. Cancel during live execution: Cancel fires live execCtx.Done() and commits JobCancelled with zero results.
	t.Run("2_cancel_during_live_execution", func(t *testing.T) {
		startedCh := make(chan struct{})
		observedCancel := make(chan bool, 1)
		auth := newAllowAllAuthorizer()
		orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(execCtx context.Context, req BackendRequest) (BackendResult, error) {
			close(startedCh)
			<-execCtx.Done()
			observedCancel <- errors.Is(execCtx.Err(), context.Canceled)
			return BackendResult{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
				CompletedSources: req.Sources, ResultRefs: []ResultReference{{Source: req.Sources[0], Ref: "late-ref"}},
			}, execCtx.Err()
		}}, auth)
		coord, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
		created, err := coord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatal(err)
		}
		execDone := make(chan SearchJob, 1)
		execErr := make(chan error, 1)
		go func() {
			j, e := coord.Execute(ctx, "tenant-a", created.ID, testAudit())
			execDone <- j
			execErr <- e
		}()
		<-startedCh
		cancelled, err := coord.Cancel(ctx, "tenant-a", created.ID, AuditContext{ActorRef: "analyst-2", Rationale: "stop live run"})
		if err != nil || cancelled.State != JobCancelled {
			t.Fatalf("Cancel during live execution failed: err=%v job=%+v", err, cancelled)
		}
		if !<-observedCancel {
			t.Fatal("backend context did not observe live context.Canceled")
		}
		finalJob := <-execDone
		if err := <-execErr; err != nil {
			t.Fatalf("Execute returned unexpected error after live cancel: %v", err)
		}
		if finalJob.State != JobCancelled || len(finalJob.ResultRefs) != 0 {
			t.Fatalf("late results leaked after live cancel: %+v", finalJob)
		}
		stored, _ := coord.Get(ctx, "tenant-a", created.ID, testAudit())
		if stored.State != JobCancelled || len(stored.ResultRefs) != 0 {
			t.Fatalf("authoritative store state corrupted after cancel: %+v", stored)
		}
	})

	// 3. Simultaneous cancel vs completion race (25 iterations under -race).
	t.Run("3_simultaneous_cancel_and_completion", func(t *testing.T) {
		for iter := 0; iter < 25; iter++ {
			ready := make(chan struct{})
			release := make(chan struct{})
			auth := newAllowAllAuthorizer()
			orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
				close(ready)
				<-release
				return BackendResult{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
					CompletedSources: req.Sources, ResultRefs: []ResultReference{{Source: req.Sources[0], Ref: "evt-race"}},
				}, nil
			}}, auth)
			coord, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
			created, err := coord.Create(ctx, strictValidInput(), testAudit())
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			wg.Add(2)
			var execJob, cancelJob SearchJob
			var execErr, cancelErr error
			go func() {
				defer wg.Done()
				execJob, execErr = coord.Execute(ctx, "tenant-a", created.ID, testAudit())
			}()
			<-ready
			go func() {
				defer wg.Done()
				cancelJob, cancelErr = coord.Cancel(ctx, "tenant-a", created.ID, AuditContext{ActorRef: "analyst-race", Rationale: "race cancel"})
			}()
			close(release)
			wg.Wait()

			stored, err := coord.Get(ctx, "tenant-a", created.ID, testAudit())
			if err != nil {
				t.Fatalf("iter %d: Get failed: %v", iter, err)
			}
			if stored.State != JobCompleted && stored.State != JobCancelled {
				t.Fatalf("iter %d: non-terminal or invalid final state %q", iter, stored.State)
			}
			if stored.State == JobCancelled {
				if len(stored.ResultRefs) != 0 || execErr != nil || execJob.State != JobCancelled || cancelErr != nil || cancelJob.State != JobCancelled {
					t.Fatalf("iter %d: cancel won in store but inconsistent results: stored=%+v exec=(%s,%v) cancel=(%s,%v)",
						iter, stored, execJob.State, execErr, cancelJob.State, cancelErr)
				}
			} else {
				if len(stored.ResultRefs) != 1 || execErr != nil || execJob.State != JobCompleted || !errors.Is(cancelErr, ErrIllegalTransition) {
					t.Fatalf("iter %d: complete won in store but inconsistent results: stored=%+v exec=(%s,%v) cancel=(%s,%v)",
						iter, stored, execJob.State, execErr, cancelJob.State, cancelErr)
				}
			}
		}
	})

	// 4. Double execution prevention: concurrent Execute calls invoke backend strictly once.
	t.Run("4_double_execution_prevented", func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		auth := newAllowAllAuthorizer()
		orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			calls.Add(1)
			close(entered)
			<-release
			return BackendResult{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
				CompletedSources: req.Sources, ResultRefs: []ResultReference{{Source: req.Sources[0], Ref: "evt-once"}},
			}, nil
		}}, auth)
		coord, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
		created, _ := coord.Create(ctx, strictValidInput(), testAudit())
		// Pre-start with optimistic version check + conflict check.
		if _, err := coord.Start(ctx, "tenant-a", created.ID, 99, testAudit()); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("expected ErrVersionConflict on stale Start version, got %v", err)
		}
		started, err := coord.Start(ctx, "tenant-a", created.ID, 1, testAudit())
		if err != nil || started.State != JobRunning || started.Version != 2 {
			t.Fatalf("Start failed: err=%v job=%+v", err, started)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		var firstJob SearchJob
		var firstErr error
		go func() {
			defer wg.Done()
			firstJob, firstErr = coord.Execute(ctx, "tenant-a", created.ID, testAudit())
		}()
		<-entered
		// Second concurrent Execute MUST fail closed with ErrDuplicateExecution without calling backend.
		if _, dupErr := coord.Execute(ctx, "tenant-a", created.ID, testAudit()); !errors.Is(dupErr, ErrDuplicateExecution) {
			t.Fatalf("expected ErrDuplicateExecution on concurrent Execute, got %v", dupErr)
		}
		close(release)
		wg.Wait()
		if firstErr != nil || firstJob.State != JobCompleted || calls.Load() != 1 {
			t.Fatalf("unexpected double-exec outcome: err=%v state=%s calls=%d", firstErr, firstJob.State, calls.Load())
		}
		// Third Execute after completion MUST fail closed with ErrIllegalTransition.
		if _, postErr := coord.Execute(ctx, "tenant-a", created.ID, testAudit()); !errors.Is(postErr, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition after completion, got %v", postErr)
		}
	})

	// 5. Concurrent retry: N concurrent Retry calls produce N unique JobIDs & RunIDs linked via ParentRunID.
	t.Run("5_concurrent_retry", func(t *testing.T) {
		auth := newAllowAllAuthorizer()
		orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			return BackendResult{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
				CompletedSources: req.Sources,
			}, nil
		}}, auth)
		store := NewInMemorySearchJobStore()
		coord, _ := NewSearchJobCoordinator(orch, store)
		created, _ := coord.Create(ctx, strictValidInput(), testAudit())
		done, err := coord.Execute(ctx, "tenant-a", created.ID, testAudit())
		if err != nil || done.State != JobCompleted {
			t.Fatalf("initial execute failed: err=%v job=%+v", err, done)
		}
		const n = 12
		results := make([]SearchJob, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], errs[idx] = coord.Retry(ctx, "tenant-a", done.ID, AuditContext{
					ActorRef: "analyst-retry", Rationale: "concurrent retry verification",
				})
			}(i)
		}
		wg.Wait()
		seenJobs := map[string]bool{done.ID: true}
		seenRuns := map[string]bool{done.RunID: true}
		for i := 0; i < n; i++ {
			if errs[i] != nil {
				t.Fatalf("retry %d failed: %v", i, errs[i])
			}
			r := results[i]
			if r.State != JobQueued || r.Provenance.ParentRunID != done.RunID || seenJobs[r.ID] || seenRuns[r.RunID] {
				t.Fatalf("retry %d violated unique identity/provenance: %+v", i, r)
			}
			seenJobs[r.ID] = true
			seenRuns[r.RunID] = true
		}
		all, err := store.ListByTenant(ctx, "tenant-a")
		if err != nil || len(all) != n+1 {
			t.Fatalf("expected %d persisted jobs, got err=%v count=%d", n+1, err, len(all))
		}
	})

	// 6. Permission revocation: revoking Execute, Cancel, or Retry fails closed without mutating store or invoking backend.
	t.Run("6_permission_revocation", func(t *testing.T) {
		var calls atomic.Int32
		auth := newAllowAllAuthorizer()
		orch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			calls.Add(1)
			return BackendResult{
				TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
				CompletedSources: req.Sources,
			}, nil
		}}, auth)
		coord, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
		j1, err := coord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatal(err)
		}
		// Revoke Execute after Create.
		auth.SetAllowed(OpJobExecute, false)
		if _, err := coord.Execute(ctx, "tenant-a", j1.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("expected ErrOperationUnauthorized after Execute revocation, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatal("backend executed despite revoked OpJobExecute")
		}
		// Revoke Cancel.
		auth.SetAllowed(OpJobCancel, false)
		if _, err := coord.Cancel(ctx, "tenant-a", j1.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("expected ErrOperationUnauthorized after Cancel revocation, got %v", err)
		}
		stored, _ := coord.Get(ctx, "tenant-a", j1.ID, testAudit())
		if stored.State != JobQueued || stored.Version != 1 {
			t.Fatalf("revoked operations mutated job state: %+v", stored)
		}
		// Restore Execute, complete job, then revoke Retry.
		auth.SetAllowed(OpJobExecute, true)
		done, err := coord.Execute(ctx, "tenant-a", j1.ID, testAudit())
		if err != nil || done.State != JobCompleted {
			t.Fatalf("execute failed after restore: err=%v job=%+v", err, done)
		}
		auth.SetAllowed(OpJobRetry, false)
		if _, err := coord.Retry(ctx, "tenant-a", j1.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("expected ErrOperationUnauthorized after Retry revocation, got %v", err)
		}
	})

	// 7. Restart and durable restoration + timeout & partial-result preservation.
	t.Run("7_restart_restore_and_timeout_partial", func(t *testing.T) {
		snapPath := filepath.Join(t.TempDir(), "search-jobs.json")
		store1, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("NewFileSearchJobStore: %v", err)
		}
		auth := newAllowAllAuthorizer()
		var mode atomic.Int32 // 0=complete, 1=timeout-partial, 2=timeout-hard
		orch1, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(execCtx context.Context, req BackendRequest) (BackendResult, error) {
			switch mode.Load() {
			case 1:
				<-execCtx.Done()
				return BackendResult{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
					CompletedSources: []string{req.Sources[0]},
					ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "partial-evt-1"}},
					FailedSources:    []SourceFailure{{Source: req.Sources[1], Code: "source-timeout"}},
				}, execCtx.Err()
			case 2:
				<-execCtx.Done()
				return BackendResult{}, execCtx.Err()
			default:
				return BackendResult{
					TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
					CompletedSources: req.Sources,
					ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "dur-evt-1"}},
				}, nil
			}
		}}, auth)
		coord1, err := NewSearchJobCoordinator(orch1, store1, WithExecutionTimeout(25*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}

		// Create & complete job A.
		jobA, err := coord1.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatal(err)
		}
		jobA, err = coord1.Execute(ctx, "tenant-a", jobA.ID, testAudit())
		if err != nil || jobA.State != JobCompleted {
			t.Fatalf("jobA execute: err=%v state=%s", err, jobA.State)
		}

		// Create & run job B hitting timeout WITH valid partial results -> JobPartial preserved!
		mode.Store(1)
		inMulti := strictValidInput()
		inMulti.Sources = []string{"source-a", "source-b"}
		inMulti.AuthorizedSources = []string{"source-a", "source-b"}
		jobB, err := coord1.Create(ctx, inMulti, testAudit())
		if err != nil {
			t.Fatal(err)
		}
		jobB, err = coord1.Execute(ctx, "tenant-a", jobB.ID, testAudit())
		if err != nil || jobB.State != JobPartial || len(jobB.ResultRefs) != 1 || len(jobB.FailedSources) != 1 {
			t.Fatalf("expected JobPartial with preserved results on partial timeout, got err=%v job=%+v", err, jobB)
		}

		// Create & run job C hitting hard timeout without partial results -> JobFailed.
		mode.Store(2)
		jobC, err := coord1.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatal(err)
		}
		jobC, err = coord1.Execute(ctx, "tenant-a", jobC.ID, testAudit())
		if !errors.Is(err, ErrBackendExecution) || jobC.State != JobFailed {
			t.Fatalf("expected JobFailed on hard timeout, got err=%v job=%+v", err, jobC)
		}

		// Create job D and start it (simulating crash mid-run before finish), and leave job E queued.
		mode.Store(0)
		jobD, _ := coord1.Create(ctx, strictValidInput(), testAudit())
		jobD, err = coord1.Start(ctx, "tenant-a", jobD.ID, 1, testAudit())
		if err != nil || jobD.State != JobRunning {
			t.Fatalf("jobD start: err=%v state=%s", err, jobD.State)
		}
		jobE, _ := coord1.Create(ctx, strictValidInput(), testAudit())

		// Simulate process restart: reload FileSearchJobStore from disk into a brand-new Coordinator.
		store2, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("reload FileSearchJobStore: %v", err)
		}
		coord2, err := NewSearchJobCoordinator(orch1, store2)
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := coord2.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "system-recovery", Rationale: "recover interrupted runs after restart"})
		if err != nil || len(recovered) != 1 || recovered[0].ID != jobD.ID || recovered[0].State != JobFailed {
			t.Fatalf("RecoverInterruptedRuns mismatch: err=%v recovered=%+v", err, recovered)
		}
		// Verify completed, partial, failed, and queued jobs survived restart intact.
		gotA, err := coord2.Get(ctx, "tenant-a", jobA.ID, testAudit())
		if err != nil || gotA.State != JobCompleted || len(gotA.ResultRefs) != 1 || gotA.ResultRefs[0].Ref != "dur-evt-1" || len(gotA.AuditTrail) != 3 {
			t.Fatalf("restored jobA mismatch: err=%v job=%+v", err, gotA)
		}
		gotB, err := coord2.Get(ctx, "tenant-a", jobB.ID, testAudit())
		if err != nil || gotB.State != JobPartial || len(gotB.ResultRefs) != 1 || len(gotB.FailedSources) != 1 {
			t.Fatalf("restored jobB mismatch: err=%v job=%+v", err, gotB)
		}
		gotE, err := coord2.Get(ctx, "tenant-a", jobE.ID, testAudit())
		if err != nil || gotE.State != JobQueued {
			t.Fatalf("restored queued jobE mismatch: err=%v job=%+v", err, gotE)
		}
		// Queued jobE can still execute after restart!
		doneE, err := coord2.Execute(ctx, "tenant-a", jobE.ID, testAudit())
		if err != nil || doneE.State != JobCompleted {
			t.Fatalf("post-restart execution of queued jobE failed: err=%v job=%+v", err, doneE)
		}
		// Recovered failed jobD can be retried after restart!
		retryD, err := coord2.Retry(ctx, "tenant-a", jobD.ID, testAudit())
		if err != nil || retryD.State != JobQueued || retryD.Provenance.ParentRunID != jobD.RunID {
			t.Fatalf("post-restart retry of recovered jobD failed: err=%v job=%+v", err, retryD)
		}

		// FileSearchJobStore negative validation: relative path, corrupt JSON, trailing data, unsupported schema.
		if _, err := NewFileSearchJobStore("relative/path.json"); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore on relative path, got %v", err)
		}
		badPath := filepath.Join(t.TempDir(), "corrupt.json")
		_ = os.WriteFile(badPath, []byte(`{"schema_version":99,"jobs":[]}`), 0o600)
		if _, err := NewFileSearchJobStore(badPath); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore on unsupported schema, got %v", err)
		}
		trailPath := filepath.Join(t.TempDir(), "trail.json")
		_ = os.WriteFile(trailPath, []byte(`{"schema_version":1,"jobs":[]}{}`), 0o600)
		if _, err := NewFileSearchJobStore(trailPath); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore on trailing data, got %v", err)
		}
		emptyPath := filepath.Join(t.TempDir(), "empty.json")
		_ = os.WriteFile(emptyPath, []byte("   \n"), 0o600)
		if st, err := NewFileSearchJobStore(emptyPath); err != nil || st == nil {
			t.Fatalf("expected empty snapshot file to initialize cleanly, got err=%v", err)
		}
		badJobPath := filepath.Join(t.TempDir(), "bad-job.json")
		_ = os.WriteFile(badJobPath, []byte(`{"schema_version":1,"jobs":[{"ID":"bad","State":"bogus"}]}`), 0o600)
		if _, err := NewFileSearchJobStore(badJobPath); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore on invalid persisted job, got %v", err)
		}
	})
}

func TestAUDIT_I_StoreAndCoordinatorEdgeCases(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()

	// Nil receiver guards on InMemorySearchJobStore and SearchJobCoordinator.
	var nilStore *InMemorySearchJobStore
	if err := nilStore.Create(ctx, SearchJob{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil Create: %v", err)
	}
	if _, err := nilStore.Get(ctx, "tenant-a", "job-1"); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil Get: %v", err)
	}
	if _, err := nilStore.CompareAndSwap(ctx, 1, SearchJob{}); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil CAS: %v", err)
	}
	if _, err := nilStore.ListByTenant(ctx, "tenant-a"); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil ListByTenant: %v", err)
	}
	if _, err := nilStore.ListAll(ctx); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil ListAll: %v", err)
	}
	var nilCoord *SearchJobCoordinator
	if _, err := nilCoord.Create(ctx, strictValidInput(), testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Create: %v", err)
	}
	if _, err := nilCoord.Get(ctx, "tenant-a", "job-1", testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Get: %v", err)
	}
	if _, err := nilCoord.Start(ctx, "tenant-a", "job-1", 1, testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Start: %v", err)
	}
	if _, err := nilCoord.Cancel(ctx, "tenant-a", "job-1", testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Cancel: %v", err)
	}
	if _, err := nilCoord.Execute(ctx, "tenant-a", "job-1", testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Execute: %v", err)
	}
	if _, err := nilCoord.Retry(ctx, "tenant-a", "job-1", testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Retry: %v", err)
	}
	if _, err := nilCoord.RecoverInterruptedRuns(ctx, testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("nil coord Recover: %v", err)
	}

	// Store validation, duplicate creation, CAS conflicts, immutability, sorting, and cancelled ctx.
	store := NewInMemorySearchJobStore()
	auth := newAllowAllAuthorizer()
	backend := funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{
			TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
			CompletedSources: req.Sources,
		}, nil
	}}
	orch, _ := NewAuthorizedOrchestrator(backend, auth)
	job1, err := orch.CreateAuthorized(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(canceledCtx, job1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Create, got %v", err)
	}
	if _, err := store.Get(canceledCtx, "tenant-a", job1.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Get, got %v", err)
	}
	if _, err := store.CompareAndSwap(canceledCtx, 1, job1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on CAS, got %v", err)
	}
	if _, err := store.ListByTenant(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ListByTenant, got %v", err)
	}
	if _, err := store.ListAll(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ListAll, got %v", err)
	}
	if _, err := store.ListByTenant(ctx, "*"); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("expected ErrInvalidIdentity on wildcard ListByTenant, got %v", err)
	}
	if _, err := store.Get(ctx, "*", job1.ID); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("expected ErrJobNotFound on wildcard Get, got %v", err)
	}
	badStateJob := cloneJob(job1)
	badStateJob.State = JobCompleted
	if err := store.Create(ctx, badStateJob); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition creating non-queued job, got %v", err)
	}
	if err := store.Create(ctx, SearchJob{}); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("expected ErrInvalidIdentity creating invalid job, got %v", err)
	}
	if err := store.Create(ctx, job1); err != nil {
		t.Fatalf("store.Create job1: %v", err)
	}
	if err := store.Create(ctx, job1); !errors.Is(err, ErrJobAlreadyExists) {
		t.Fatalf("expected ErrJobAlreadyExists, got %v", err)
	}

	// CAS error cases: version 0, invalid identity, missing job, illegal state, provenance rebinding, audit truncation.
	if _, err := store.CompareAndSwap(ctx, 0, job1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict for expectedVersion=0, got %v", err)
	}
	if _, err := store.CompareAndSwap(ctx, 1, SearchJob{}); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("expected ErrInvalidIdentity in CAS, got %v", err)
	}
	missing := cloneJob(job1)
	missing.ID = "job-absent"
	if _, err := store.CompareAndSwap(ctx, 1, missing); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("expected ErrJobNotFound in CAS, got %v", err)
	}
	jumpComplete := cloneJob(job1)
	jumpComplete.State = JobCompleted
	jumpComplete.Version = 2
	if _, err := store.CompareAndSwap(ctx, 1, jumpComplete); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition queued->completed, got %v", err)
	}
	rebindProv := cloneJob(job1)
	rebindProv.State = JobRunning
	rebindProv.Version = 2
	rebindProv.Provenance.QueryText = "tampered=1"
	if _, err := store.CompareAndSwap(ctx, 1, rebindProv); !errors.Is(err, ErrInvalidIdentity) {
		t.Fatalf("expected ErrInvalidIdentity on provenance mutation in CAS, got %v", err)
	}
	truncAudit := cloneJob(job1)
	truncAudit.State = JobRunning
	truncAudit.Version = 2
	truncAudit.AuditTrail = nil
	if _, err := store.CompareAndSwap(ctx, 1, truncAudit); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition on audit truncation in CAS, got %v", err)
	}
	tamperAudit := cloneJob(job1)
	tamperAudit.State = JobRunning
	tamperAudit.Version = 2
	tamperAudit.AuditTrail[0].Rationale = "rewritten"
	if _, err := store.CompareAndSwap(ctx, 1, tamperAudit); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition on audit rewrite in CAS, got %v", err)
	}
	// Running -> queued backward transition rejected; terminal -> running rejected.
	runningJob := cloneJob(job1)
	runningJob.State = JobRunning
	runningJob.Version = 2
	if _, err := store.CompareAndSwap(ctx, 1, runningJob); err != nil {
		t.Fatalf("CAS queued->running: %v", err)
	}
	backToQueued := cloneJob(runningJob)
	backToQueued.State = JobQueued
	backToQueued.Version = 3
	if _, err := store.CompareAndSwap(ctx, 2, backToQueued); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition running->queued, got %v", err)
	}
	completed := cloneJob(runningJob)
	completed.State = JobCompleted
	completed.Version = 3
	if _, err := store.CompareAndSwap(ctx, 2, completed); err != nil {
		t.Fatalf("CAS running->completed: %v", err)
	}
	reopen := cloneJob(completed)
	reopen.State = JobRunning
	reopen.Version = 4
	if _, err := store.CompareAndSwap(ctx, 3, reopen); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition on terminal CAS, got %v", err)
	}

	// Multi-tenant deterministic sorting in ListAll + FileSearchJobStore rollback on persist error.
	inB := strictValidInput()
	inB.TenantRef = "tenant-b"
	inB.AuthorizedTenants = []string{"tenant-b"}
	jobB, err := orch.CreateAuthorized(ctx, inB, testAudit())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, jobB); err != nil {
		t.Fatal(err)
	}
	all, err := store.ListAll(ctx)
	if err != nil || len(all) != 2 || all[0].Provenance.TenantRef != "tenant-a" || all[1].Provenance.TenantRef != "tenant-b" {
		t.Fatalf("ListAll deterministic tenant ordering failed: err=%v all=%+v", err, all)
	}

	// Coordinator edge paths: nil orchestrator, invalid audit, nil ctx Execute, backend error, invalid backend result, caller ctx cancel.
	if _, err := NewSearchJobCoordinator(nil, store); err == nil {
		t.Fatal("expected error for nil orchestrator")
	}
	var backendMode atomic.Int32
	edgeOrch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(execCtx context.Context, req BackendRequest) (BackendResult, error) {
		switch backendMode.Load() {
		case 1:
			return BackendResult{}, errors.New("backend boom")
		case 2:
			return BackendResult{TenantRef: "tenant-wrong", EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
		case 3:
			<-execCtx.Done()
			return BackendResult{}, execCtx.Err()
		default:
			return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
		}
	}}, auth)
	coord, err := NewSearchJobCoordinator(edgeOrch, NewInMemorySearchJobStore())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Execute(nil, "tenant-a", "job-1", testAudit()); !errors.Is(err, ErrBackendExecution) {
		t.Fatalf("expected ErrBackendExecution on nil ctx Execute, got %v", err)
	}
	if _, err := coord.Start(ctx, "tenant-a", "job-1", 1, AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext on Start, got %v", err)
	}
	if _, err := coord.Cancel(ctx, "tenant-a", "job-1", AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext on Cancel, got %v", err)
	}
	if _, err := coord.Execute(ctx, "tenant-a", "job-1", AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext on Execute, got %v", err)
	}
	if _, err := coord.Retry(ctx, "tenant-a", "job-1", AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext on Retry, got %v", err)
	}
	if _, err := coord.RecoverInterruptedRuns(ctx, AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext on RecoverInterruptedRuns, got %v", err)
	}

	jErr, _ := coord.Create(ctx, strictValidInput(), testAudit())
	backendMode.Store(1)
	if failed, err := coord.Execute(ctx, "tenant-a", jErr.ID, testAudit()); !errors.Is(err, ErrBackendExecution) || failed.State != JobFailed {
		t.Fatalf("expected backend error -> JobFailed, got state=%s err=%v", failed.State, err)
	}
	jBadRes, _ := coord.Create(ctx, strictValidInput(), testAudit())
	backendMode.Store(2)
	if failed, err := coord.Execute(ctx, "tenant-a", jBadRes.ID, testAudit()); !errors.Is(err, ErrBackendResultInvalid) || failed.State != JobFailed {
		t.Fatalf("expected invalid backend result -> JobFailed, got state=%s err=%v", failed.State, err)
	}
	// Caller context cancel mid-execution triggers commitCancelIfStillRunning -> JobCancelled.
	jCallerCancel, _ := coord.Create(ctx, strictValidInput(), testAudit())
	backendMode.Store(3)
	callCtx, callCancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(15 * time.Millisecond)
		callCancel()
	}()
	if res, err := coord.Execute(callCtx, "tenant-a", jCallerCancel.ID, testAudit()); err != nil || res.State != JobCancelled {
		t.Fatalf("expected caller-cancel mid-run -> JobCancelled, got state=%s err=%v", res.State, err)
	}
	// Start on terminal job fails with ErrIllegalTransition.
	if _, err := coord.Start(ctx, "tenant-a", jCallerCancel.ID, 0, testAudit()); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition starting cancelled job, got %v", err)
	}
	if validJobState("bogus-state") {
		t.Fatal("validJobState accepted bogus state")
	}

	// Additional error-branch coverage for store persist rollback, deterministic sort tie-breakers,
	// missing job operations, and RecoverInterruptedRuns skipping active in-flight runs.
	failPersistStore := NewInMemorySearchJobStore()
	failPersistStore.onCommit = func([]SearchJob) error { return errors.New("disk full") }
	jPersist, _ := orch.CreateAuthorized(ctx, strictValidInput(), testAudit())
	if err := failPersistStore.Create(ctx, jPersist); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected persist rollback error on Create, got %v", err)
	}
	failPersistStore.onCommit = nil
	if err := failPersistStore.Create(ctx, jPersist); err != nil {
		t.Fatalf("Create after clearing onCommit: %v", err)
	}
	failPersistStore.onCommit = func([]SearchJob) error { return errors.New("disk full") }
	jPersistRun := cloneJob(jPersist)
	jPersistRun.State = JobRunning
	jPersistRun.Version = 2
	if _, err := failPersistStore.CompareAndSwap(ctx, 1, jPersistRun); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected persist rollback error on CAS, got %v", err)
	}
	if got, _ := failPersistStore.Get(ctx, "tenant-a", jPersist.ID); got.State != JobQueued || got.Version != 1 {
		t.Fatalf("CAS persist failure did not roll back state: %+v", got)
	}
	// Missing-job errors across Start, Cancel, Execute, Retry.
	if _, err := coord.Start(ctx, "tenant-a", "job-missing", 1, testAudit()); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Start missing job: %v", err)
	}
	if _, err := coord.Cancel(ctx, "tenant-a", "job-missing", testAudit()); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Cancel missing job: %v", err)
	}
	if _, err := coord.Execute(ctx, "tenant-a", "job-missing", testAudit()); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Execute missing job: %v", err)
	}
	if _, err := coord.Retry(ctx, "tenant-a", "job-missing", testAudit()); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Retry missing job: %v", err)
	}
	// Start fails when OpJobStart is revoked.
	jRevStart, _ := coord.Create(ctx, strictValidInput(), testAudit())
	auth.SetAllowed(OpJobStart, false)
	if _, err := coord.Start(ctx, "tenant-a", jRevStart.ID, 1, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected ErrOperationUnauthorized on revoked Start, got %v", err)
	}
	auth.SetAllowed(OpJobStart, true)
	// Same-timestamp sort tie-breaking on ID + RecoverInterruptedRuns skipping active live run.
	fixedTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sameA := cloneJob(jPersist)
	sameA.ID = "job-aaa"
	sameA.CreatedAt = fixedTime
	sameB := cloneJob(jPersist)
	sameB.ID = "job-bbb"
	sameB.CreatedAt = fixedTime
	sorted := []SearchJob{sameB, sameA}
	sortJobsDeterministic(sorted)
	if sorted[0].ID != "job-aaa" || sorted[1].ID != "job-bbb" {
		t.Fatalf("expected ID tie-break sort, got %+v", sorted)
	}
	// RecoverInterruptedRuns skips a currently active in-flight run.
	liveEntered := make(chan struct{})
	liveRelease := make(chan struct{})
	liveOrch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		close(liveEntered)
		<-liveRelease
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}, auth)
	liveCoord, _ := NewSearchJobCoordinator(liveOrch, NewInMemorySearchJobStore())
	jLive, _ := liveCoord.Create(ctx, strictValidInput(), testAudit())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = liveCoord.Execute(ctx, "tenant-a", jLive.ID, testAudit())
	}()
	<-liveEntered
	rec, err := liveCoord.RecoverInterruptedRuns(ctx, testAudit())
	if err != nil || len(rec) != 0 {
		t.Fatalf("RecoverInterruptedRuns must skip active in-flight run, got err=%v rec=%+v", err, rec)
	}
	close(liveRelease)
	<-doneCh

	// Extra edge coverage: zero-value store map init, FileSearchJobStore dir/corrupt/dup/mkdir-fail,
	// validateStoreTransition RunID/UpdatedAt/Version, Cancel/Retry terminal/non-terminal errors,
	// and Cancel-wins-over-late-failure in commitFailureIfStillRunning.
	var zeroStore InMemorySearchJobStore
	if err := zeroStore.Create(ctx, jPersist); err != nil {
		t.Fatalf("zero-value store Create: %v", err)
	}
	if _, err := NewFileSearchJobStore(t.TempDir()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected ErrInvalidStore opening directory as file, got %v", err)
	}
	badJSON := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(badJSON, []byte("{bad"), 0o600)
	if _, err := NewFileSearchJobStore(badJSON); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected ErrInvalidStore on bad JSON, got %v", err)
	}
	// Duplicate job ID in persisted snapshot rejected on load.
	dupSnap := filepath.Join(t.TempDir(), "dup.json")
	dupStore, _ := NewFileSearchJobStore(dupSnap)
	_ = dupStore.Create(ctx, jPersist)
	rawSnap, _ := os.ReadFile(dupSnap)
	dupRaw := strings.Replace(string(rawSnap), "[\n", "[\n", 1)
	if idx := strings.Index(dupRaw, "{"); idx >= 0 {
		// Duplicate the single job object inside "jobs": [ ... ]
		jStart := strings.Index(dupRaw, "\"jobs\": [")
		jEnd := strings.LastIndex(dupRaw, "]")
		if jStart > 0 && jEnd > jStart {
			inner := strings.TrimSpace(dupRaw[jStart+len("\"jobs\": [") : jEnd])
			dupContent := dupRaw[:jStart+len("\"jobs\": [")] + "\n" + inner + ",\n" + inner + "\n" + dupRaw[jEnd:]
			_ = os.WriteFile(dupSnap, []byte(dupContent), 0o600)
			if _, err := NewFileSearchJobStore(dupSnap); !errors.Is(err, ErrInvalidStore) {
				t.Fatalf("expected ErrInvalidStore on duplicate persisted job, got %v", err)
			}
		}
	}
	// File-as-parent path triggers writeSnapshotAtomic MkdirAll error and rolls back Create.
	parentDir := t.TempDir()
	blockerFile := filepath.Join(parentDir, "not-a-dir")
	badFileStore, err := NewFileSearchJobStore(filepath.Join(blockerFile, "sub", "jobs.json"))
	if err != nil {
		t.Fatalf("init badFileStore: %v", err)
	}
	_ = os.WriteFile(blockerFile, []byte("x"), 0o600)
	if err := badFileStore.Create(ctx, jPersist); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("expected ErrInvalidStore when snapshot dir cannot be created, got %v", err)
	}
	// validateStoreTransition: RunID change, backward UpdatedAt, skipped Version.
	badRunID := cloneJob(jPersist)
	badRunID.State = JobRunning
	badRunID.Version = 2
	badRunID.RunID = "run-other"
	if err := validateStoreTransition(jPersist, badRunID); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition on RunID change, got %v", err)
	}
	badTime := cloneJob(jPersist)
	badTime.State = JobRunning
	badTime.Version = 2
	badTime.UpdatedAt = jPersist.UpdatedAt.Add(-time.Second)
	if err := validateStoreTransition(jPersist, badTime); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition on backward UpdatedAt, got %v", err)
	}
	// Cancel on terminal job & Retry on queued job fail closed.
	if _, err := coord.Cancel(ctx, "tenant-a", jErr.ID, testAudit()); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition cancelling failed job, got %v", err)
	}
	jQueued, _ := coord.Create(ctx, strictValidInput(), testAudit())
	if _, err := coord.Retry(ctx, "tenant-a", jQueued.ID, testAudit()); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition retrying queued job, got %v", err)
	}
	// Cancel wins over late backend error in commitFailureIfStillRunning.
	failStarted := make(chan struct{})
	failRelease := make(chan struct{})
	failOrch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, _ BackendRequest) (BackendResult, error) {
		close(failStarted)
		<-failRelease
		return BackendResult{}, errors.New("late backend failure")
	}}, auth)
	failCoord, _ := NewSearchJobCoordinator(failOrch, NewInMemorySearchJobStore())
	jLateFail, _ := failCoord.Create(ctx, strictValidInput(), testAudit())
	lfDone := make(chan SearchJob, 1)
	lfErr := make(chan error, 1)
	go func() {
		j, e := failCoord.Execute(ctx, "tenant-a", jLateFail.ID, testAudit())
		lfDone <- j
		lfErr <- e
	}()
	<-failStarted
	if cJob, cErr := failCoord.Cancel(ctx, "tenant-a", jLateFail.ID, testAudit()); cErr != nil || cJob.State != JobCancelled {
		t.Fatalf("Cancel before late backend error failed: err=%v job=%+v", cErr, cJob)
	}
	close(failRelease)
	if gotJob, gotErr := <-lfDone, <-lfErr; gotErr != nil || gotJob.State != JobCancelled {
		t.Fatalf("late backend error overwrote JobCancelled: err=%v job=%+v", gotErr, gotJob)
	}
	// Cancel wins over late backend completion in commitResultIfStillRunning.
	okStarted := make(chan struct{})
	okRelease := make(chan struct{})
	okOrch, _ := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		close(okStarted)
		<-okRelease
		return BackendResult{TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef, CompletedSources: req.Sources}, nil
	}}, auth)
	okCoord, _ := NewSearchJobCoordinator(okOrch, NewInMemorySearchJobStore())
	jLateOk, _ := okCoord.Create(ctx, strictValidInput(), testAudit())
	loDone := make(chan SearchJob, 1)
	loErr := make(chan error, 1)
	go func() {
		j, e := okCoord.Execute(ctx, "tenant-a", jLateOk.ID, testAudit())
		loDone <- j
		loErr <- e
	}()
	<-okStarted
	if cJob, cErr := okCoord.Cancel(ctx, "tenant-a", jLateOk.ID, testAudit()); cErr != nil || cJob.State != JobCancelled {
		t.Fatalf("Cancel before late backend completion failed: err=%v job=%+v", cErr, cJob)
	}
	close(okRelease)
	if gotJob, gotErr := <-loDone, <-loErr; gotErr != nil || gotJob.State != JobCancelled || len(gotJob.ResultRefs) != 0 {
		t.Fatalf("late backend completion overwrote JobCancelled: err=%v job=%+v", gotErr, gotJob)
	}
}

type failingGetStore struct {
	*InMemorySearchJobStore
	getErr error
}

func (f failingGetStore) Get(_ context.Context, _, _ string) (SearchJob, error) {
	return SearchJob{}, f.getErr
}

// TestAUDIT_I_L2Round1AdversarialRegressions locks down every P1/P2/P3 finding from independent L2 Round 1.
func TestAUDIT_I_L2Round1AdversarialRegressions(t *testing.T) {
	ctx := context.Background()
	auth := newAllowAllAuthorizer()
	backend := funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
		return BackendResult{
			TenantRef: req.TenantRef, EnvironmentRef: req.EnvironmentRef,
			CompletedSources: req.Sources, ResultRefs: []ResultReference{{Source: req.Sources[0], Ref: "evt-secret-1"}},
		}, nil
	}}
	orch, _ := NewAuthorizedOrchestrator(backend, auth)
	coord, _ := NewSearchJobCoordinator(orch, NewInMemorySearchJobStore())
	created, err := coord.Create(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}

	// P1-1: Denied Start, Cancel, Execute, and Retry MUST return strictly zero-valued SearchJob{}.
	assertZeroJob := func(op string, j SearchJob, err error) {
		t.Helper()
		if !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("P1-1 (%s): expected ErrOperationUnauthorized, got %v", op, err)
		}
		if j.ID != "" || j.RunID != "" || j.Provenance.QueryText != "" || len(j.Provenance.Sources) != 0 ||
			len(j.ResultRefs) != 0 || len(j.FailedSources) != 0 || len(j.AuditTrail) != 0 || j.Version != 0 {
			t.Fatalf("P1-1 (%s): denied operation leaked SearchJob data: %+v", op, j)
		}
	}
	auth.SetAllowed(OpJobStart, false)
	j, err := coord.Start(ctx, "tenant-a", created.ID, 1, testAudit())
	assertZeroJob("Start", j, err)
	auth.SetAllowed(OpJobStart, true)

	auth.SetAllowed(OpJobCancel, false)
	j, err = coord.Cancel(ctx, "tenant-a", created.ID, testAudit())
	assertZeroJob("Cancel", j, err)
	auth.SetAllowed(OpJobCancel, true)

	auth.SetAllowed(OpJobExecute, false)
	j, err = coord.Execute(ctx, "tenant-a", created.ID, testAudit())
	assertZeroJob("Execute", j, err)
	auth.SetAllowed(OpJobExecute, true)

	done, err := coord.Execute(ctx, "tenant-a", created.ID, testAudit())
	if err != nil || done.State != JobCompleted {
		t.Fatalf("Execute: %v %+v", err, done)
	}
	auth.SetAllowed(OpJobRetry, false)
	j, err = coord.Retry(ctx, "tenant-a", done.ID, testAudit())
	assertZeroJob("Retry", j, err)
	auth.SetAllowed(OpJobRetry, true)

	// P2-1: Symlink load/save rejection, oversized snapshot rejection, and persisted/stored state-result invariants.
	tmpDir := t.TempDir()
	realTarget := filepath.Join(tmpDir, "real.json")
	_ = os.WriteFile(realTarget, []byte(`{"schema_version":1,"jobs":[]}`), 0o600)
	symPath := filepath.Join(tmpDir, "link.json")
	if symErr := os.Symlink(realTarget, symPath); symErr == nil {
		if _, err := NewFileSearchJobStore(symPath); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("P2-1: NewFileSearchJobStore must reject symlink path, got %v", err)
		}
		// Existing FileSearchJobStore must also refuse overwriting a path swapped to a symlink.
		swapPath := filepath.Join(tmpDir, "swap.json")
		swapStore, err := NewFileSearchJobStore(swapPath)
		if err != nil {
			t.Fatalf("init swapStore: %v", err)
		}
		_ = os.Symlink(realTarget, swapPath)
		jSwap, _ := orch.CreateAuthorized(ctx, strictValidInput(), testAudit())
		if err := swapStore.Create(ctx, jSwap); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("P2-1: writeSnapshotAtomic must refuse replacing symlink, got %v", err)
		}
	}
	oversized := filepath.Join(tmpDir, "huge.json")
	if f, err := os.Create(oversized); err == nil {
		_ = f.Truncate(maxSnapshotBytes + 1024)
		_ = f.Close()
		if _, err := NewFileSearchJobStore(oversized); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("P2-1: oversized snapshot must fail closed, got %v", err)
		}
	}
	// State-result invariants in Create, CAS, and persisted JSON.
	baseQueued, _ := orch.CreateAuthorized(ctx, strictValidInput(), testAudit())
	badInvariants := []struct {
		name string
		edit func(*SearchJob)
	}{
		{"invalid-state", func(s *SearchJob) { s.State = "bogus" }},
		{"updated-before-created", func(s *SearchJob) { s.UpdatedAt = s.CreatedAt.Add(-time.Second) }},
		{"queued-with-results", func(s *SearchJob) { s.ResultRefs = []ResultReference{{Source: "source-a", Ref: "r1"}} }},
		{"queued-with-failures", func(s *SearchJob) { s.FailedSources = []SourceFailure{{Source: "source-a", Code: "err"}} }},
		{"completed-with-failures", func(s *SearchJob) {
			s.State = JobCompleted
			s.FailedSources = []SourceFailure{{Source: "source-a", Code: "err"}}
		}},
		{"partial-without-failures", func(s *SearchJob) { s.State = JobPartial }},
		{"failed-with-results", func(s *SearchJob) {
			s.State = JobFailed
			s.ResultRefs = []ResultReference{{Source: "source-a", Ref: "r1"}}
		}},
		{"foreign-result-source", func(s *SearchJob) {
			s.State = JobCompleted
			s.ResultRefs = []ResultReference{{Source: "source-foreign", Ref: "r1"}}
		}},
		{"foreign-failed-source", func(s *SearchJob) {
			s.State = JobPartial
			s.FailedSources = []SourceFailure{{Source: "source-foreign", Code: "err"}}
		}},
	}
	for _, tc := range badInvariants {
		cand := cloneJob(baseQueued)
		tc.edit(&cand)
		err := validateJobStateInvariants(cand)
		if !errors.Is(err, ErrIllegalTransition) || strings.Contains(err.Error(), "<nil>") {
			t.Fatalf("P2-1 (%s): expected clean ErrIllegalTransition, got %v", tc.name, err)
		}
	}
	mem := NewInMemorySearchJobStore()
	badQueued := cloneJob(baseQueued)
	badQueued.ResultRefs = []ResultReference{{Source: "source-a", Ref: "r1"}}
	if err := mem.Create(ctx, badQueued); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("P2-1: Create must reject queued job with ResultRefs, got %v", err)
	}
	_ = mem.Create(ctx, baseQueued)
	badRun := cloneJob(baseQueued)
	badRun.State = JobRunning
	badRun.Version = 2
	badRun.ResultRefs = []ResultReference{{Source: "source-a", Ref: "r1"}}
	if _, err := mem.CompareAndSwap(ctx, 1, badRun); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("P2-1: CAS must reject running job with ResultRefs, got %v", err)
	}

	// P2-2: RecoverInterruptedRuns propagates mid-loop store.Get errors and handles backward wall-clock steps.
	runningStore := NewInMemorySearchJobStore()
	runCoord, _ := NewSearchJobCoordinator(orch, runningStore)
	jOrphan, _ := runCoord.Create(ctx, strictValidInput(), testAudit())
	_, _ = runCoord.Start(ctx, "tenant-a", jOrphan.ID, 1, testAudit())
	errStore := failingGetStore{InMemorySearchJobStore: runningStore, getErr: ErrInvalidStore}
	errCoord, _ := NewSearchJobCoordinator(orch, errStore)
	if _, err := errCoord.RecoverInterruptedRuns(ctx, testAudit()); !errors.Is(err, ErrInvalidStore) {
		t.Fatalf("P2-2: RecoverInterruptedRuns swallowed mid-loop store.Get error: %v", err)
	}
	// Backward wall-clock step across restart recovery must clamp monotonically instead of failing CAS.
	futureClock := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	pastClock := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	clockVal := futureClock
	skewOrch, _ := newOrchestrator(backend, func() time.Time { return clockVal }, randomOpaqueID)
	skewOrch.authorizer = auth
	skewStore := NewInMemorySearchJobStore()
	skewCoord, _ := NewSearchJobCoordinator(skewOrch, skewStore)
	jSkew, err := skewCoord.Create(ctx, strictValidInput(), testAudit())
	if err != nil {
		t.Fatal(err)
	}
	jSkew, err = skewCoord.Start(ctx, "tenant-a", jSkew.ID, 1, testAudit())
	if err != nil {
		t.Fatal(err)
	}
	// Step wall clock backwards before restart recovery!
	clockVal = pastClock
	restartedSkewCoord, _ := NewSearchJobCoordinator(skewOrch, skewStore)
	rec, err := restartedSkewCoord.RecoverInterruptedRuns(ctx, AuditContext{ActorRef: "recovery", Rationale: "clock skew recovery"})
	if err != nil || len(rec) != 1 || rec[0].State != JobFailed || rec[0].UpdatedAt.Before(jSkew.UpdatedAt) {
		t.Fatalf("P2-2: backward wall-clock step bricked recovery: err=%v rec=%+v", err, rec)
	}
	// Cancel with backward wall clock also succeeds monotonically.
	jSkewCancel, _ := restartedSkewCoord.Create(ctx, strictValidInput(), testAudit())
	clockVal = pastClock.Add(-time.Hour)
	if cJob, err := restartedSkewCoord.Cancel(ctx, "tenant-a", jSkewCancel.ID, testAudit()); err != nil || cJob.State != JobCancelled {
		t.Fatalf("P2-2: backward wall-clock step bricked Cancel: err=%v job=%+v", err, cJob)
	}

	// P3-2 & P3-3: nil ctx rejected across store/coordinator, and nil *Orchestrator.CreateAuthorized returns ErrOperationUnauthorized.
	if err := mem.Create(nil, baseQueued); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx Create: %v", err)
	}
	if _, err := mem.Get(nil, "tenant-a", baseQueued.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx Get: %v", err)
	}
	if _, err := mem.CompareAndSwap(nil, 1, baseQueued); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx CAS: %v", err)
	}
	if _, err := mem.ListByTenant(nil, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx ListByTenant: %v", err)
	}
	if _, err := mem.ListAll(nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx ListAll: %v", err)
	}
	if _, err := coord.Start(nil, "tenant-a", created.ID, 1, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P3-2: nil ctx coord Start: %v", err)
	}
	if _, err := coord.Cancel(nil, "tenant-a", created.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P3-2: nil ctx coord Cancel: %v", err)
	}
	if _, err := coord.Retry(nil, "tenant-a", done.ID, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P3-2: nil ctx coord Retry: %v", err)
	}
	if _, err := coord.RecoverInterruptedRuns(nil, testAudit()); !errors.Is(err, context.Canceled) {
		t.Fatalf("P3-2: nil ctx coord Recover: %v", err)
	}
	var nilOrch *Orchestrator
	if _, err := nilOrch.CreateAuthorized(ctx, strictValidInput(), testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("P3-3: nil Orchestrator.CreateAuthorized must return ErrOperationUnauthorized, got %v", err)
	}
}

func TestAUDIT_I_CodexPR252Regressions(t *testing.T) {
	ctx := context.Background()

	// Codex P1 (PRRT_kwDOR7G4ec7D1rr9): enforce snapshot size limit (including trailing '\n')
	// BEFORE replacing durable state, leaving both memory and last loadable disk snapshot intact.
	t.Run("snapshot_size_limit_enforced_before_replacing_durable_state", func(t *testing.T) {
		snapPath := filepath.Join(t.TempDir(), "jobs.json")
		store, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("NewFileSearchJobStore: %v", err)
		}
		orch, err := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			return BackendResult{
				TenantRef:        req.TenantRef,
				EnvironmentRef:   req.EnvironmentRef,
				CompletedSources: append([]string(nil), req.Sources...),
				ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-1"}},
			}, nil
		}}, newAllowAllAuthorizer())
		if err != nil {
			t.Fatalf("NewAuthorizedOrchestrator: %v", err)
		}
		coord, err := NewSearchJobCoordinator(orch, store)
		if err != nil {
			t.Fatalf("NewSearchJobCoordinator: %v", err)
		}
		job1, err := coord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create job1: %v", err)
		}
		diskBefore, err := os.ReadFile(snapPath)
		if err != nil {
			t.Fatalf("ReadFile before limit: %v", err)
		}
		// Exact-size boundary: adding one more job or audit event exceeds maxBytes (including trailing '\n').
		store.maxBytes = len(diskBefore)
		if _, err := coord.Create(ctx, strictValidInput(), testAudit()); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore when Create exceeds snapshot size limit, got %v", err)
		}
		// CAS transition exceeding snapshot size limit must also fail and roll back cleanly.
		if _, err := coord.Start(ctx, "tenant-a", job1.ID, job1.Version, testAudit()); !errors.Is(err, ErrInvalidStore) {
			t.Fatalf("expected ErrInvalidStore when CAS exceeds snapshot size limit, got %v", err)
		}
		// In-memory state must remain rolled back to job1 (queued, version 1).
		inMem, err := store.Get(ctx, "tenant-a", job1.ID)
		if err != nil || inMem.State != JobQueued || inMem.Version != 1 {
			t.Fatalf("expected in-memory rollback to queued v1, got err=%v job=%+v", err, inMem)
		}
		allInMem, err := store.ListAll(ctx)
		if err != nil || len(allInMem) != 1 {
			t.Fatalf("expected only job1 in memory after rejected Create, got err=%v len=%d", err, len(allInMem))
		}
		// On-disk snapshot must be byte-for-byte identical and cleanly reopenable.
		diskAfter, err := os.ReadFile(snapPath)
		if err != nil {
			t.Fatalf("ReadFile after rejected writes: %v", err)
		}
		if string(diskAfter) != string(diskBefore) {
			t.Fatalf("durable snapshot was modified after oversized write rejection")
		}
		reopened, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("NewFileSearchJobStore reopen failed after rejected oversized write: %v", err)
		}
		loaded, err := reopened.Get(ctx, "tenant-a", job1.ID)
		if err != nil || loaded.ID != job1.ID || loaded.State != JobQueued {
			t.Fatalf("expected job1 cleanly recovered on reopen, got err=%v job=%+v", err, loaded)
		}
	})

	// Codex P2 (PRRT_kwDOR7G4ec7D1rsF): exclusive execution claim in shared store across
	// multiple coordinators + cross-coordinator live cancellation + safe recovery.
	t.Run("shared_store_multi_coordinator_exclusive_execution_and_cancel", func(t *testing.T) {
		store := NewInMemorySearchJobStore()
		var backendCalls atomic.Int32
		startedCh := make(chan struct{}, 4)
		releaseCh := make(chan struct{})
		observedCancel := make(chan struct{}, 2)

		blockingBackend := funcBackend{fn: func(execCtx context.Context, req BackendRequest) (BackendResult, error) {
			backendCalls.Add(1)
			startedCh <- struct{}{}
			select {
			case <-execCtx.Done():
				observedCancel <- struct{}{}
				return BackendResult{}, execCtx.Err()
			case <-releaseCh:
				return BackendResult{
					TenantRef:        req.TenantRef,
					EnvironmentRef:   req.EnvironmentRef,
					CompletedSources: append([]string(nil), req.Sources...),
					ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-1"}},
				}, nil
			}
		}}

		orchA, err := NewAuthorizedOrchestrator(blockingBackend, newAllowAllAuthorizer())
		if err != nil {
			t.Fatalf("NewAuthorizedOrchestrator A: %v", err)
		}
		orchB, err := NewAuthorizedOrchestrator(blockingBackend, newAllowAllAuthorizer())
		if err != nil {
			t.Fatalf("NewAuthorizedOrchestrator B: %v", err)
		}
		coordA, err := NewSearchJobCoordinator(orchA, store)
		if err != nil {
			t.Fatalf("NewSearchJobCoordinator A: %v", err)
		}
		coordB, err := NewSearchJobCoordinator(orchB, store)
		if err != nil {
			t.Fatalf("NewSearchJobCoordinator B: %v", err)
		}

		// Case A & B: coordA executes a job; coordB.Execute fails with ErrDuplicateExecution
		// without invoking backend; coordB.RecoverInterruptedRuns does NOT kill coordA's live run;
		// coordB.Cancel cancels coordA's live execCtx cleanly.
		job1, err := coordA.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create job1: %v", err)
		}
		execDone := make(chan struct {
			job SearchJob
			err error
		}, 1)
		go func() {
			j, e := coordA.Execute(ctx, "tenant-a", job1.ID, testAudit())
			execDone <- struct {
				job SearchJob
				err error
			}{j, e}
		}()
		<-startedCh

		if _, err := coordB.Execute(ctx, "tenant-a", job1.ID, testAudit()); !errors.Is(err, ErrDuplicateExecution) {
			t.Fatalf("expected coordB.Execute on coordA's active job to fail with ErrDuplicateExecution, got %v", err)
		}
		if calls := backendCalls.Load(); calls != 1 {
			t.Fatalf("expected exactly 1 backend call, got %d", calls)
		}
		if rec, err := coordB.RecoverInterruptedRuns(ctx, testAudit()); err != nil || len(rec) != 0 {
			t.Fatalf("coordB.RecoverInterruptedRuns must skip coordA's live run, got err=%v rec=%+v", err, rec)
		}

		cancelled, err := coordB.Cancel(ctx, "tenant-a", job1.ID, testAudit())
		if err != nil || cancelled.State != JobCancelled || cancelled.ExecutionOwner != "" {
			t.Fatalf("coordB.Cancel failed: err=%v job=%+v", err, cancelled)
		}
		select {
		case <-observedCancel:
		case <-time.After(2 * time.Second):
			t.Fatalf("coordB.Cancel did not cancel coordA's live execution context")
		}
		resA := <-execDone
		if resA.err != nil || resA.job.State != JobCancelled {
			t.Fatalf("expected coordA.Execute to settle cleanly as JobCancelled, got err=%v job=%+v", resA.err, resA.job)
		}
		if calls := backendCalls.Load(); calls != 1 {
			t.Fatalf("expected exactly 1 total backend call after cross-coordinator cancel, got %d", calls)
		}

		// Case C: pre-started job (Start -> JobRunning with ExecutionOwner==""):
		// concurrent coordA.Execute vs coordB.Execute must atomically elect exactly ONE owner.
		backendCalls.Store(0)
		job2, err := coordA.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create job2: %v", err)
		}
		if started, err := coordA.Start(ctx, "tenant-a", job2.ID, job2.Version, testAudit()); err != nil || started.State != JobRunning || started.ExecutionOwner != "" {
			t.Fatalf("Start job2 failed: err=%v job=%+v", err, started)
		}
		startGate := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startGate
			_, e := coordA.Execute(ctx, "tenant-a", job2.ID, testAudit())
			errs <- e
		}()
		go func() {
			defer wg.Done()
			<-startGate
			_, e := coordB.Execute(ctx, "tenant-a", job2.ID, testAudit())
			errs <- e
		}()
		close(startGate)
		<-startedCh
		// Wait for the losing goroutine to fail with ErrDuplicateExecution while the winner
		// is still blocked in backend.Execute (100% deterministic, zero scheduler flakiness).
		firstErr := <-errs
		if !errors.Is(firstErr, ErrDuplicateExecution) {
			close(releaseCh)
			wg.Wait()
			t.Fatalf("expected losing goroutine in pre-started Execute race to get ErrDuplicateExecution, got %v", firstErr)
		}
		close(releaseCh)
		wg.Wait()
		close(errs)
		secondErr := <-errs
		if secondErr != nil || backendCalls.Load() != 1 {
			t.Fatalf("expected winning goroutine nil error and 1 backend call; got err=%v calls=%d", secondErr, backendCalls.Load())
		}
		final2, err := store.Get(ctx, "tenant-a", job2.ID)
		if err != nil || final2.State != JobCompleted || final2.ExecutionOwner != "" {
			t.Fatalf("expected final completed job2 with empty ExecutionOwner, got err=%v job=%+v", err, final2)
		}

		// Case D: concurrent race directly on JobQueued across coordA & coordB.
		backendCalls.Store(0)
		releaseCh = make(chan struct{})
		job3, err := coordA.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create job3: %v", err)
		}
		gate3 := make(chan struct{})
		errs3 := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate3
			_, e := coordA.Execute(ctx, "tenant-a", job3.ID, testAudit())
			errs3 <- e
		}()
		go func() {
			defer wg.Done()
			<-gate3
			_, e := coordB.Execute(ctx, "tenant-a", job3.ID, testAudit())
			errs3 <- e
		}()
		close(gate3)
		<-startedCh
		firstErr3 := <-errs3
		if !errors.Is(firstErr3, ErrDuplicateExecution) {
			close(releaseCh)
			wg.Wait()
			t.Fatalf("expected losing goroutine in queued Execute race to get ErrDuplicateExecution, got %v", firstErr3)
		}
		close(releaseCh)
		wg.Wait()
		close(errs3)
		secondErr3 := <-errs3
		if secondErr3 != nil || backendCalls.Load() != 1 {
			t.Fatalf("expected queued race winning goroutine nil error and 1 backend call; got err=%v calls=%d", secondErr3, backendCalls.Load())
		}
	})

	// Case E & F: crashed coordinator recovery with persisted dead ExecutionOwner + store ExecutionOwner invariants.
	t.Run("crashed_owner_recovery_and_execution_owner_invariants", func(t *testing.T) {
		snapPath := filepath.Join(t.TempDir(), "crash-owner.json")
		store1, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("NewFileSearchJobStore: %v", err)
		}
		orch1, err := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			return BackendResult{
				TenantRef:        req.TenantRef,
				EnvironmentRef:   req.EnvironmentRef,
				CompletedSources: append([]string(nil), req.Sources...),
				ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-1"}},
			}, nil
		}}, newAllowAllAuthorizer())
		if err != nil {
			t.Fatalf("NewAuthorizedOrchestrator: %v", err)
		}
		coord1, err := NewSearchJobCoordinator(orch1, store1)
		if err != nil {
			t.Fatalf("NewSearchJobCoordinator: %v", err)
		}
		j, err := coord1.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Reject setting ExecutionOwner on queued job directly.
		badQueued := cloneJob(j)
		badQueued.ID = "job-bad-owner"
		badQueued.ExecutionOwner = "coord-forged"
		if err := store1.Create(ctx, badQueued); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition for ExecutionOwner on JobQueued, got %v", err)
		}
		// Transition to JobRunning with a persisted ExecutionOwner + expired lease simulating a crashed process.
		running := cloneJob(j)
		running.State = JobRunning
		running.ExecutionOwner = "coord-crashed-process"
		running.ExecutionFence = 1
		running.ExecutionLeaseExpiresAt = j.UpdatedAt.Add(-time.Second)
		running.Version = 2
		running.UpdatedAt = j.UpdatedAt.Add(time.Second)
		running, err = store1.CompareAndSwap(ctx, 1, running)
		if err != nil {
			t.Fatalf("CAS to owned running: %v", err)
		}
		// Reject stealing an already-owned JobRunning via JobRunning -> JobRunning CAS.
		steal := cloneJob(running)
		steal.ExecutionOwner = "coord-thief"
		steal.Version = 3
		steal.UpdatedAt = running.UpdatedAt.Add(time.Second)
		if _, err := store1.CompareAndSwap(ctx, 2, steal); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition when stealing ExecutionOwner, got %v", err)
		}
		// Reject invalid non-opaque ExecutionOwner on JobRunning.
		badOwner := cloneJob(j)
		badOwner.State = JobRunning
		badOwner.ExecutionOwner = "bad owner with spaces"
		badOwner.Version = 2
		if err := validateJobStateInvariants(badOwner); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition for non-opaque ExecutionOwner, got %v", err)
		}
		// Reject non-empty ExecutionOwner on terminal states.
		for _, st := range []JobState{JobCompleted, JobPartial, JobFailed, JobCancelled} {
			badTerm := cloneJob(running)
			badTerm.State = st
			badTerm.ExecutionOwner = "coord-leftover"
			if st == JobPartial {
				badTerm.FailedSources = []SourceFailure{{Source: "edr", Code: "timeout"}}
			}
			if err := validateJobStateInvariants(badTerm); !errors.Is(err, ErrIllegalTransition) {
				t.Fatalf("expected ErrIllegalTransition for ExecutionOwner on terminal state %s, got %v", st, err)
			}
		}

		// Reopen on fresh process and recover the crashed owned running job.
		store2, err := NewFileSearchJobStore(snapPath)
		if err != nil {
			t.Fatalf("reopen FileSearchJobStore: %v", err)
		}
		coord2, err := NewSearchJobCoordinator(orch1, store2)
		if err != nil {
			t.Fatalf("NewSearchJobCoordinator 2: %v", err)
		}
		recovered, err := coord2.RecoverInterruptedRuns(ctx, testAudit())
		if err != nil || len(recovered) != 1 || recovered[0].State != JobFailed || recovered[0].ExecutionOwner != "" {
			t.Fatalf("expected crashed owned run to recover cleanly to JobFailed with empty owner, got err=%v rec=%+v", err, recovered)
		}

		// Nil receiver activeCancelBroker safety and post-claim store cancellation/owner mismatch guards.
		var nilStore *InMemorySearchJobStore
		nilStore.registerActiveCancel(activeCancelKey{jobID: "j"}, func() {})
		nilStore.unregisterActiveCancel(activeCancelKey{jobID: "j"})
		nilStore.cancelActiveRun("tenant-a", "j", "r")
		if nilStore.hasActiveRun("tenant-a", "j", "r") {
			t.Fatalf("nil store must report no active run")
		}

		// Store wrapper that cancels job right after Execute claims ownership, exercising post-claim cancel abort.
		baseMem := NewInMemorySearchJobStore()
		var wrappedCancelFired atomic.Bool
		cancelAfterClaimStore := &postClaimHookStore{
			SearchJobStore: baseMem,
			afterClaim: func(committed SearchJob) {
				if !wrappedCancelFired.Swap(true) {
					c := cloneJob(committed)
					c.State = JobCancelled
					c.ExecutionOwner = ""
					c.ExecutionLeaseExpiresAt = time.Time{}
					c.Version++
					c.UpdatedAt = committed.UpdatedAt.Add(time.Second)
					c.AuditTrail = append(c.AuditTrail, c.auditEvent(c.UpdatedAt, testAudit(), "search-job.cancel", "cancelled"))
					_, _ = baseMem.CompareAndSwap(ctx, committed.Version, c)
				}
			},
		}
		var hookBackendCalls atomic.Int32
		hookOrch, err := NewAuthorizedOrchestrator(funcBackend{fn: func(_ context.Context, req BackendRequest) (BackendResult, error) {
			hookBackendCalls.Add(1)
			return BackendResult{
				TenantRef:        req.TenantRef,
				EnvironmentRef:   req.EnvironmentRef,
				CompletedSources: append([]string(nil), req.Sources...),
				ResultRefs:       []ResultReference{{Source: req.Sources[0], Ref: "evt-1"}},
			}, nil
		}}, newAllowAllAuthorizer())
		if err != nil {
			t.Fatalf("hookOrch: %v", err)
		}
		hookCoord, err := NewSearchJobCoordinator(hookOrch, cancelAfterClaimStore)
		if err != nil {
			t.Fatalf("hookCoord: %v", err)
		}
		hookJob, err := hookCoord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("hookCoord.Create: %v", err)
		}
		res, err := hookCoord.Execute(ctx, "tenant-a", hookJob.ID, testAudit())
		if err != nil || res.State != JobCancelled || hookBackendCalls.Load() != 0 {
			t.Fatalf("expected post-claim cancelled job to abort before backend, got err=%v state=%s calls=%d", err, res.State, hookBackendCalls.Load())
		}

		// Verify commitResult/commitFailure/commitCancel reject mismatched ExecutionOwner.
		ownerJob, err := hookCoord.Create(ctx, strictValidInput(), testAudit())
		if err != nil {
			t.Fatalf("Create ownerJob: %v", err)
		}
		runOwner := cloneJob(ownerJob)
		runOwner.State = JobRunning
		runOwner.ExecutionOwner = "coord-other"
		runOwner.ExecutionFence = 1
		runOwner.ExecutionLeaseExpiresAt = ownerJob.UpdatedAt.Add(time.Minute)
		runOwner.Version = 2
		runOwner.UpdatedAt = ownerJob.UpdatedAt.Add(time.Second)
		runOwner, err = baseMem.CompareAndSwap(ctx, 1, runOwner)
		if err != nil {
			t.Fatalf("CAS ownerJob: %v", err)
		}
		wrongOwner := cloneJob(runOwner)
		wrongOwner.ExecutionOwner = "coord-wrong"
		if _, err := hookCoord.commitResultIfStillRunning(wrongOwner, JobCompleted, nil, nil, nil, testAudit()); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition on commitResult owner mismatch, got %v", err)
		}
		if _, err := hookCoord.commitFailureIfStillRunning(wrongOwner, testAudit(), "err", ErrBackendExecution); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition on commitFailure owner mismatch, got %v", err)
		}
		if _, err := hookCoord.commitCancelIfStillRunning(wrongOwner, testAudit()); !errors.Is(err, ErrIllegalTransition) {
			t.Fatalf("expected ErrIllegalTransition on commitCancel owner mismatch, got %v", err)
		}
	})
}

type postClaimHookStore struct {
	SearchJobStore
	afterClaim func(SearchJob)
}

func (p *postClaimHookStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, job SearchJob) (SearchJob, error) {
	committed, err := p.SearchJobStore.CompareAndSwap(ctx, expectedVersion, job)
	if err == nil && committed.State == JobRunning && committed.ExecutionOwner != "" && p.afterClaim != nil {
		p.afterClaim(committed)
	}
	return committed, err
}
