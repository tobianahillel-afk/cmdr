package workqueue

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// liveTargetRev returns the current persisted Revision for an Incident or Task (or 1 when absent
// so negative not-found/unauthorized tests pass valid non-zero optimistic revisions).
func liveTargetRev(store *FileCommandStore, caller CommandCallerContext, kind Kind, id string) uint64 {
	if store == nil {
		return 1
	}
	if kind == Incident {
		if r, ok := store.GetIncident(caller.TenantRef, caller.EnvironmentRef, id); ok && r.Revision > 0 {
			return r.Revision
		}
	} else if kind == Task {
		if r, ok := store.GetTask(caller.TenantRef, caller.EnvironmentRef, id); ok && r.Revision > 0 {
			return r.Revision
		}
	}
	return 1
}

// liveEscRev returns the current persisted Revision for an Escalation (or 1 when absent).
func liveEscRev(store *FileCommandStore, caller CommandCallerContext, escID string) uint64 {
	if store == nil {
		return 1
	}
	if r, ok := store.GetEscalation(caller.TenantRef, caller.EnvironmentRef, escID); ok && r.Revision > 0 {
		return r.Revision
	}
	return 1
}

// liveSavedViewRev returns the current persisted Revision for a Saved View (or 1 when absent).
func liveSavedViewRev(store *FileCommandStore, caller CommandCallerContext, viewID string) uint64 {
	if store == nil {
		return 1
	}
	if r, ok := store.GetSavedView(caller.TenantRef, caller.EnvironmentRef, viewID); ok && r.Revision > 0 {
		return r.Revision
	}
	return 1
}

// TestA07_MandatoryOptimisticRevisionControlAndConcurrentConflictRejection proves:
// 1. Every previously unversioned Command mutation (AttachPolicy, PauseSLA, ResumeSLA,
//    RecordDivergenceExplanation, SubmitFactorSuggestion, LinkGovernResultRef, AddDependency,
//    AcceptEscalation, DeclineOrReturnEscalation) rejects expectedRev == 0 with ErrCommandInvalidInput.
// 2. Every mutation rejects a stale/mismatched expectedRev with ErrCommandConflict.
// 3. Under concurrent goroutines racing with the same revision, strictly ONE succeeds and the
//    concurrent loser fails closed with ErrCommandConflict (zero silent lost updates).
func TestA07_MandatoryOptimisticRevisionControlAndConcurrentConflictRejection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	store, err := NewFileCommandStore(filepath.Join(t.TempDir(), "cmd.json"))
	if err != nil {
		t.Fatal(err)
	}
	govOwner := &stubGovernResultOwner{
		results: map[cmdScopedKey]AuthorizedGovernResult{
			{tenant: "tenant-a", env: "prod", id: "res-1"}: {ID: "res-1", Tenant: "tenant-a", Environment: "prod", SourceVersion: "v1"},
			{tenant: "tenant-a", env: "prod", id: "res-2"}: {ID: "res-2", Tenant: "tenant-a", Environment: "prod", SourceVersion: "v2"},
		},
	}
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	fullPerms := []string{
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage,
		PermSettingsTenantRead, PermSettingsTenantManage, PermGovernResultRead,
		PermAlertRead, PermInvestigateCaseRead,
	}
	auth.Grant("alice", "tenant-a", "prod", fullPerms...)
	auth.Grant("bob", "tenant-a", "prod", fullPerms...)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainFreshnessPublisher, OwnerDomainSLAPolicyOwner)
	incSvc, _ := NewIncidentService(store, pol, nil, nil)
	incSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithGovernResultOwner(govOwner)
	incSvc.now = nowFn
	prioSvc, _ := NewPriorityService(store, pol)
	prioSvc.WithAuthorizer(auth)
	prioSvc.now = nowFn
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	slaSvc, _ := NewSLAService(store, pol)
	slaSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	slaSvc.now = nowFn
	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	tskSvc.now = nowFn
	escSvc, _ := NewEscalationService(store, pol, nil, nil)
	escSvc.WithAuthorizer(auth).WithIdentityResolver(idRes)
	escSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: fullPerms, CorrelationID: "corr-a07",
	}
	bob := CommandCallerContext{
		ActorRef: "bob", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: fullPerms, CorrelationID: "corr-a07-bob",
	}
	fresh := freshOwnerSource(now, "edr")
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-a07", Title: "A07 Incident", Priority: "p1",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "seed",
	}); err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-a07-1", Title: "Task 1", ExpectedResult: "Done",
		SourceKind: "incident", SourceID: "inc-a07", IncidentID: "inc-a07",
		Priority: "p1", SourceFreshness: fresh,
	}); err != nil {
		t.Fatalf("seed task 1: %v", err)
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-a07-2", Title: "Task 2", ExpectedResult: "Done",
		SourceKind: "incident", SourceID: "inc-a07", IncidentID: "inc-a07",
		Priority: "p1", SourceFreshness: fresh,
	}); err != nil {
		t.Fatalf("seed task 2: %v", err)
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-a07-3", Title: "Task 3", ExpectedResult: "Done",
		SourceKind: "incident", SourceID: "inc-a07", IncidentID: "inc-a07",
		Priority: "p1", SourceFreshness: fresh,
	}); err != nil {
		t.Fatalf("seed task 3: %v", err)
	}
	if _, err := slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "pol-a07", Version: "v1", PolicySource: "sla-engine", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 3600,
		AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	}); err != nil {
		t.Fatalf("register SLA policy: %v", err)
	}
	esc1, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-a07", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "seed esc1",
	})
	if err != nil {
		t.Fatalf("seed esc1: %v", err)
	}
	esc2, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-a07", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "seed esc2",
	})
	if err != nil {
		t.Fatalf("seed esc2: %v", err)
	}

	// 1. expectedRev == 0 MUST fail with ErrCommandInvalidInput across ALL hardened methods!
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-a07", 0, "pol-a07", "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("AttachPolicy(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-a07", 0, "UTC", "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("PauseSLA(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Incident, "inc-a07", 0, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("ResumeSLA(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := prioSvc.RecordDivergenceExplanation(ctx, alice, "inc-a07", 0, []string{"priority", "severity"}, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("RecordDivergenceExplanation(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := prioSvc.SubmitFactorSuggestion(ctx, alice, "inc-a07", 0, "urgency", "high", "zero rev", false); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("SubmitFactorSuggestion(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if err := incSvc.LinkGovernResultRef(ctx, alice, "inc-a07", 0, "res-1", "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("LinkGovernResultRef(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-a07-1", 0, "tsk-a07-2", "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("AddDependency(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := escSvc.AcceptEscalation(ctx, bob, esc1.EscalationID, 0, false, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("AcceptEscalation(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, bob, esc1.EscalationID, 0, EscalationDeclined, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("DeclineOrReturnEscalation(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}

	// 2. Stale/mismatched expectedRev MUST fail with ErrCommandConflict across ALL hardened methods!
	staleRev := liveTargetRev(store, alice, Incident, "inc-a07") + 99
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-a07", staleRev, "pol-a07", "stale"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("AttachPolicy(stale) expected ErrCommandConflict, got %v", err)
	}
	// Attach at current revision so PauseSLA/ResumeSLA can be tested properly.
	curRev := liveTargetRev(store, alice, Incident, "inc-a07")
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-a07", curRev, "pol-a07", "attach valid"); err != nil {
		t.Fatalf("AttachPolicy(current): %v", err)
	}
	// Reusing old curRev after AttachPolicy bumped revision MUST fail ErrCommandConflict!
	if _, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-a07", curRev, "UTC", "stale pause"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("PauseSLA(stale) expected ErrCommandConflict, got %v", err)
	}
	pausedRev := liveTargetRev(store, alice, Incident, "inc-a07")
	if _, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-a07", pausedRev, "UTC", "valid pause"); err != nil {
		t.Fatalf("PauseSLA(current): %v", err)
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Incident, "inc-a07", pausedRev, "stale resume"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("ResumeSLA(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Incident, "inc-a07", liveTargetRev(store, alice, Incident, "inc-a07"), "valid resume"); err != nil {
		t.Fatalf("ResumeSLA(current): %v", err)
	}
	if _, err := prioSvc.RecordDivergenceExplanation(ctx, alice, "inc-a07", pausedRev, []string{"priority", "severity"}, "stale div"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("RecordDivergenceExplanation(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := prioSvc.SubmitFactorSuggestion(ctx, alice, "inc-a07", pausedRev, "urgency", "high", "stale sug", false); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("SubmitFactorSuggestion(stale) expected ErrCommandConflict, got %v", err)
	}
	if err := incSvc.LinkGovernResultRef(ctx, alice, "inc-a07", pausedRev, "res-1", "stale link"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("LinkGovernResultRef(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-a07-1", 99, "tsk-a07-2", "stale dep"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("AddDependency(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := escSvc.AcceptEscalation(ctx, bob, esc1.EscalationID, esc1.Revision+5, false, "stale accept"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("AcceptEscalation(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, bob, esc1.EscalationID, esc1.Revision+5, EscalationDeclined, "stale decline"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("DeclineOrReturnEscalation(stale) expected ErrCommandConflict, got %v", err)
	}

	// 3. Concurrent contention under -race: two writers submit identical expectedRev -> strictly 1 wins, 1 conflicts!
	runRacePair := func(label string, fnA, fnB func() error) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs[0] = fnA()
		}()
		go func() {
			defer wg.Done()
			<-start
			errs[1] = fnB()
		}()
		close(start)
		wg.Wait()
		wins, conflicts := 0, 0
		for _, e := range errs {
			if e == nil {
				wins++
			} else if errors.Is(e, ErrCommandConflict) {
				conflicts++
			} else {
				t.Fatalf("A07 race %s unexpected error: %v", label, e)
			}
		}
		if wins != 1 || conflicts != 1 {
			t.Fatalf("A07 race %s expected 1 win + 1 ErrCommandConflict, got wins=%d conflicts=%d errs=%v", label, wins, conflicts, errs)
		}
	}

	incRaceRev := liveTargetRev(store, alice, Incident, "inc-a07")
	runRacePair("LinkGovernResultRef-vs-SubmitFactorSuggestion",
		func() error { return incSvc.LinkGovernResultRef(ctx, alice, "inc-a07", incRaceRev, "res-1", "race-link") },
		func() error { _, e := prioSvc.SubmitFactorSuggestion(ctx, alice, "inc-a07", incRaceRev, "urgency", "high", "race-sug", false); return e },
	)

	incRaceRev2 := liveTargetRev(store, alice, Incident, "inc-a07")
	runRacePair("PauseSLA-vs-RecordDivergenceExplanation",
		func() error { _, e := slaSvc.PauseSLA(ctx, alice, Incident, "inc-a07", incRaceRev2, "UTC", "race-pause"); return e },
		func() error { _, e := prioSvc.RecordDivergenceExplanation(ctx, alice, "inc-a07", incRaceRev2, []string{"priority", "severity"}, "race-div"); return e },
	)
	// Deterministically resume inc-a07 if PauseSLA won the 50/50 race above so later breach tests are 100% deterministic.
	if _, rErr := slaSvc.ResumeSLA(ctx, alice, Incident, "inc-a07", liveTargetRev(store, alice, Incident, "inc-a07"), "resume after race if paused"); rErr != nil && !errors.Is(rErr, ErrCommandConflict) && !errors.Is(rErr, ErrCommandInvariant) {
		t.Fatalf("ResumeSLA post-race unexpected error: %v", rErr)
	}

	tskRaceRev := liveTargetRev(store, alice, Task, "tsk-a07-1")
	runRacePair("TaskAddDependency-concurrent",
		func() error { _, e := tskSvc.AddDependency(ctx, alice, "tsk-a07-1", tskRaceRev, "tsk-a07-2", "race-dep-2"); return e },
		func() error { _, e := tskSvc.AddDependency(ctx, alice, "tsk-a07-1", tskRaceRev, "tsk-a07-3", "race-dep-3"); return e },
	)

	runRacePair("EscalationAccept-vs-Decline",
		func() error { _, e := escSvc.AcceptEscalation(ctx, bob, esc2.EscalationID, esc2.Revision, false, "race-accept"); return e },
		func() error { _, e := escSvc.DeclineOrReturnEscalation(ctx, bob, esc2.EscalationID, esc2.Revision, EscalationDeclined, "race-decline"); return e },
	)

	// 4. L2 P2-4 & P2-5: Mandatory expectedRev > 0 & concurrent conflict rejection on UpdateSourceFreshness,
	//    RevokeView, AcknowledgeStaleness, ContestSourceFactor, and CreateBreachFollowUp (Incident & Task)!
	auth.Grant("alice", "tenant-a", "prod", PermSharedSavedViewManage, PermSharedSavedViewRead, PermAlertRead)
	alice.Permissions = append(alice.Permissions, PermSharedSavedViewManage, PermSharedSavedViewRead, PermAlertRead)
	owner, err := NewCanonicalCommandOwner(store, auth, &stubCasePort{})
	if err != nil {
		t.Fatalf("NewCanonicalCommandOwner: %v", err)
	}
	qSvc, _ := NewCommandQueueService(store, owner, pol)
	qSvc.WithAuthorizer(owner)
	qSvc.now = nowFn

	sv, err := qSvc.SaveView(ctx, alice, SaveCommandViewRequest{
		ViewID: "sv-a07", Name: "A07 View", BaseView: All, Version: "v1",
	})
	if err != nil {
		t.Fatalf("SaveView: %v", err)
	}
	if _, err := qSvc.RevokeView(ctx, alice, sv.ViewID, 0, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("RevokeView(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := qSvc.RevokeView(ctx, alice, sv.ViewID, sv.Revision+7, "stale rev"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("RevokeView(stale) expected ErrCommandConflict, got %v", err)
	}
	runRacePair("RevokeView-concurrent",
		func() error { _, e := qSvc.RevokeView(ctx, alice, sv.ViewID, sv.Revision, "race-revoke-1"); return e },
		func() error { _, e := qSvc.RevokeView(ctx, alice, sv.ViewID, sv.Revision, "race-revoke-2"); return e },
	)

	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-a07", 0, *fresh, "zero rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("UpdateSourceFreshness(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-a07", 999, *fresh, "stale rev"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("UpdateSourceFreshness(stale) expected ErrCommandConflict, got %v", err)
	}
	freshRev := liveTargetRev(store, alice, Incident, "inc-a07")
	runRacePair("UpdateSourceFreshness-concurrent",
		func() error { return incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-a07", freshRev, *fresh, "race-fresh-1") },
		func() error { return incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-a07", freshRev, *fresh, "race-fresh-2") },
	)

	if _, err := qSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-a07", 0, "zero rev", false); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("AcknowledgeStaleness(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := qSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-a07", 999, "stale rev", false); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("AcknowledgeStaleness(stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := qSvc.AcknowledgeStaleness(ctx, alice, Task, "tsk-a07-1", 999, "stale task rev", false); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("AcknowledgeStaleness(task stale) expected ErrCommandConflict, got %v", err)
	}
	ackRev := liveTargetRev(store, alice, Incident, "inc-a07")
	runRacePair("AcknowledgeStaleness-concurrent",
		func() error { _, e := qSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-a07", ackRev, "race-ack-1", false); return e },
		func() error { _, e := qSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-a07", ackRev, "race-ack-2", false); return e },
	)

	// ContestSourceFactor zero-rev, stale-rev, and concurrent race on an incident with source severity factor from an ingested Alert.
	auth.Grant("alice", "tenant-a", "prod", PermAlertManage)
	alice.Permissions = append(alice.Permissions, PermAlertManage)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainAlertProducer)
	if _, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{
		AlertID: "al-a07", Kind: "alert", DedupKey: "dedup-a07", Severity: "high", Confidence: "high",
		Status: "open", SourceRef: "siem", SourceVersion: "v1", ObservedAt: now,
	}); err != nil {
		t.Fatalf("IngestAlertOrSignal: %v", err)
	}
	incContest, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-a07-contest", Title: "Contest Incident", Priority: "p1",
		AlertIDs: []string{"al-a07"}, SourceRef: "siem", SourceVersion: "v1", SourceFreshness: fresh, Rationale: "seed contest",
	})
	if err != nil {
		t.Fatalf("seed contest incident: %v", err)
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, alice, incContest.Incident.IncidentID, 0, "severity", "siem", "zero"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("ContestSourceFactor(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, alice, incContest.Incident.IncidentID, 999, "severity", "siem", "stale"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("ContestSourceFactor(stale) expected ErrCommandConflict, got %v", err)
	}
	cRev := liveTargetRev(store, alice, Incident, incContest.Incident.IncidentID)
	runRacePair("ContestSourceFactor-concurrent",
		func() error { _, e := prioSvc.ContestSourceFactor(ctx, alice, incContest.Incident.IncidentID, cRev, "severity", "siem", "race-c1"); return e },
		func() error { _, e := prioSvc.ContestSourceFactor(ctx, alice, incContest.Incident.IncidentID, cRev, "severity", "siem", "race-c2"); return e },
	)

	// CreateBreachFollowUp zero-rev, stale-rev, and concurrent race on BOTH breached Incident AND breached Task!
	breachNow := now.Add(2 * time.Hour)
	breachFresh := freshOwnerSource(breachNow, "edr")
	slaSvc.now = func() time.Time { return breachNow }
	incSvc.now = func() time.Time { return breachNow }
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-a07", liveTargetRev(store, alice, Incident, "inc-a07"), *breachFresh, "fresh at breach"); err != nil {
		t.Fatalf("UpdateSourceFreshness inc breach: %v", err)
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Task, "tsk-a07-2", liveTargetRev(store, alice, Task, "tsk-a07-2"), *breachFresh, "fresh task at breach"); err != nil {
		t.Fatalf("UpdateSourceFreshness task breach: %v", err)
	}
	if err := slaSvc.AttachPolicy(ctx, alice, Task, "tsk-a07-2", liveTargetRev(store, alice, Task, "tsk-a07-2"), "pol-a07", "attach task sla"); err != nil {
		t.Fatalf("AttachPolicy task: %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-a07", 0, "bob", "zero"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CreateBreachFollowUp(rev=0) expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-a07", 999, "bob", "stale"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CreateBreachFollowUp(inc stale) expected ErrCommandConflict, got %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-2", 999, "bob", "stale"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CreateBreachFollowUp(task stale) expected ErrCommandConflict, got %v", err)
	}
	incBreachRev := liveTargetRev(store, alice, Incident, "inc-a07")
	runRacePair("CreateBreachFollowUp-Incident-concurrent",
		func() error { _, e := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-a07", incBreachRev, "bob", "race-bf-1"); return e },
		func() error { _, e := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-a07", incBreachRev, "bob", "race-bf-2"); return e },
	)
	tskBreachRev := liveTargetRev(store, alice, Task, "tsk-a07-2")
	runRacePair("CreateBreachFollowUp-Task-concurrent",
		func() error { _, e := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-2", tskBreachRev, "bob", "race-tbf-1"); return e },
		func() error { _, e := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-2", tskBreachRev, "bob", "race-tbf-2"); return e },
	)

	// 5. Additional fail-closed edge guards across hardened Command mutations (missing/closed/terminal/policy/third-party expiry/update-view).
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-missing", 1, "bob", "missing inc"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CreateBreachFollowUp missing incident: %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-missing", 1, "bob", "missing task"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CreateBreachFollowUp missing task: %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-3", liveTargetRev(store, alice, Task, "tsk-a07-3"), "bob", "no policy"); !errors.Is(err, ErrCommandInvariant) && !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("CreateBreachFollowUp task without policy: %v", err)
	}
	// Refresh tsk-a07-3 so policy-missing branch hits ErrCommandInvariant deterministically.
	_ = incSvc.UpdateSourceFreshness(ctx, alice, Task, "tsk-a07-3", liveTargetRev(store, alice, Task, "tsk-a07-3"), *breachFresh, "fresh tsk-3")
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-3", liveTargetRev(store, alice, Task, "tsk-a07-3"), "bob", "no policy"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateBreachFollowUp task missing policy expected ErrCommandInvariant, got %v", err)
	}
	// Close tsk-a07-3 -> terminal guards on CreateBreachFollowUp, AcknowledgeStaleness, CreateEscalation!
	tskSvc.now = func() time.Time { return breachNow }
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: "tsk-a07-3", ExpectedRevision: liveTargetRev(store, alice, Task, "tsk-a07-3"),
		TerminalState: TaskDone, Outcome: "completed", CloseReason: "done",
	}); err != nil {
		t.Fatalf("CloseTask tsk-a07-3: %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-a07-3", liveTargetRev(store, alice, Task, "tsk-a07-3"), "bob", "terminal task"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateBreachFollowUp terminal task expected ErrCommandInvariant, got %v", err)
	}
	if _, err := qSvc.AcknowledgeStaleness(ctx, alice, Task, "tsk-missing", 1, "missing task", false); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("AcknowledgeStaleness missing task expected ErrCommandNotFound, got %v", err)
	}
	if _, err := qSvc.AcknowledgeStaleness(ctx, alice, Task, "tsk-a07-3", liveTargetRev(store, alice, Task, "tsk-a07-3"), "terminal task", false); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("AcknowledgeStaleness terminal task expected ErrCommandInvariant, got %v", err)
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, alice, "inc-missing", 1, "severity", "siem", "missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("ContestSourceFactor missing incident expected ErrCommandNotFound, got %v", err)
	}
	// Close inc-a07-contest -> closed incident guards on ContestSourceFactor & CreateEscalation!
	incSvc.now = func() time.Time { return breachNow }
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, incContest.Incident.IncidentID, liveTargetRev(store, alice, Incident, incContest.Incident.IncidentID), *breachFresh, "fresh contest"); err != nil {
		t.Fatalf("refresh contest incident: %v", err)
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incContest.Incident.IncidentID, ExpectedRevision: liveTargetRev(store, alice, Incident, incContest.Incident.IncidentID),
		TargetState: IncidentClosed, Rationale: "close for guard check",
	}); err != nil {
		t.Fatalf("close contest incident: %v", err)
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, alice, incContest.Incident.IncidentID, liveTargetRev(store, alice, Incident, incContest.Incident.IncidentID), "severity", "siem", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("ContestSourceFactor closed incident expected ErrCommandInvariant, got %v", err)
	}
	escSvc.now = func() time.Time { return breachNow }
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incContest.Incident.IncidentID, Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: breachNow.Add(time.Hour), Rationale: "closed inc",
	}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateEscalation closed incident expected ErrCommandInvariant, got %v", err)
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: "tsk-missing", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: breachNow.Add(time.Hour), Rationale: "missing task",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CreateEscalation missing task expected ErrCommandNotFound, got %v", err)
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: "tsk-a07-3", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: breachNow.Add(time.Hour), Rationale: "terminal task",
	}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateEscalation terminal task expected ErrCommandInvariant, got %v", err)
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-a07", Type: EscalationHierarchical,
		TargetRecipientRef: "bob", DeadlineAt: breachNow.Add(-time.Minute), Rationale: "past deadline",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CreateEscalation past deadline expected ErrCommandInvalidInput, got %v", err)
	}
	// Third-party EscalationExpired unauthorized vs authorized manager!
	charlie := CommandCallerContext{
		ActorRef: "charlie", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead}, CorrelationID: "corr-c",
	}
	auth.Grant("charlie", "tenant-a", "prod", PermCommandRead, PermCommandCoordinate, PermIncidentRead)
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, charlie, esc1.EscalationID, esc1.Revision, EscalationExpired, "no mgr perm"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("third-party EscalationExpired without PermIncidentManage expected ErrCommandUnauthorized, got %v", err)
	}
	// SaveView update existing view (version bump) + OwnershipService release owner.
	sv2, err := qSvc.SaveView(ctx, alice, SaveCommandViewRequest{
		ViewID: "sv-a07-upd", Name: "Initial", BaseView: All, Version: "v1",
	})
	if err != nil {
		t.Fatalf("SaveView initial: %v", err)
	}
	if _, err := qSvc.SaveView(ctx, alice, SaveCommandViewRequest{
		ViewID: "sv-a07-upd", Name: "Updated", BaseView: All, Version: "v2", ExpectedRevision: sv2.Revision,
	}); err != nil {
		t.Fatalf("SaveView update: %v", err)
	}
	ownSvc, _ := NewOwnershipService(store, pol)
	ownSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	ownSvc.now = func() time.Time { return breachNow }
	if _, err := ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-a07", ExpectedRevision: liveTargetRev(store, alice, Incident, "inc-a07"),
		OperationalOwner: "", TeamRef: "", Provenance: "CAP-CMD-103:clear-owner", Rationale: "release operational owner",
	}); err != nil {
		t.Fatalf("UpdateOperationalOwnership clear owner: %v", err)
	}
}
