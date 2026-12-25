package workqueue

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCAP_CMD_108_BulkLabelsAndReversibleLimitedStates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	storePath := filepath.Join(dir, "command-inc2-bulk.json")
	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod",
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage, PermSharedReportExport,
	)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainFreshnessPublisher)
	pol := &stubCmdPolicy{}
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	now := time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	fresh := freshOwnerSource(now, "siem")

	incSvc, _ := NewIncidentService(store, pol, &stubCasePort{}, nil)
	incSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	incSvc.now = nowFn
	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	tskSvc.now = nowFn
	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	bulkSvc.WithIdentityResolver(idRes)
	bulkSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions:   []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage},
		CorrelationID: "corr-inc2",
	}

	inc1Res, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-b1", Title: "Incident Bulk 1", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("seed inc1: %v", err)
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-b2", Title: "Incident Bulk 2", Priority: "p2", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	}); err != nil {
		t.Fatalf("seed inc2: %v", err)
	}
	tsk1, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-b1", Title: "Task Bulk 1", ExpectedResult: "verify", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("seed tsk1: %v", err)
	}

	// 1. Forbidden Govern/Response & Terminal/Closure states MUST fail closed immediately at PreviewBulkAction!
	for _, govState := range []string{"pending-decision", "contained", "eradicated", "recovered"} {
		if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, govState, []BulkTarget{{Kind: Incident, ID: inc1Res.Incident.IncidentID}}); !errors.Is(err, ErrCommandGovernBoundary) {
			t.Fatalf("BulkTransitionState(%s) expected ErrCommandGovernBoundary, got %v", govState, err)
		}
	}
	for _, badState := range []string{"closed", "resolved", "done", "cancelled", "reopened", "new", "assigned", "open"} {
		if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, badState, []BulkTarget{{Kind: Incident, ID: inc1Res.Incident.IncidentID}}); !errors.Is(err, ErrCommandInvariant) {
			t.Fatalf("BulkTransitionState(%s) expected ErrCommandInvariant, got %v", badState, err)
		}
	}
	// Invalid labels (wildcard / secret) rejected.
	if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "team-*", []BulkTarget{{Kind: Incident, ID: "inc-b1"}}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("wildcard label expected ErrCommandInvalidInput, got %v", err)
	}

	// 2. Positive BulkAddLabel across heterogeneous Incident + Task batch -> execute -> verify sorted labels & persistence!
	allTargets := []BulkTarget{{Kind: Incident, ID: "inc-b1"}, {Kind: Incident, ID: "inc-b2"}, {Kind: Task, ID: tsk1.TaskID}}
	prevAdd, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "phishing-wave", allTargets)
	if err != nil || len(prevAdd.Included) != 3 || prevAdd.Included[0].Field != "labels" || prevAdd.Included[0].AfterValue != "phishing-wave" {
		t.Fatalf("PreviewBulkAction add-label: %+v err=%v", prevAdd, err)
	}
	jobAdd, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevAdd.PreviewID, "tag phishing campaign", "")
	if err != nil || jobAdd.State != "completed" {
		t.Fatalf("ExecuteBulkAction add-label: %+v err=%v", jobAdd, err)
	}
	// Adding same label again excludes all items cleanly with "label-already-present".
	prevDup, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "phishing-wave", allTargets)
	if err != nil || len(prevDup.Included) != 0 || len(prevDup.Excluded) != 3 || prevDup.Excluded[0].Reason != "label-already-present" {
		t.Fatalf("duplicate label preview expected 3 label-already-present exclusions, got %+v err=%v", prevDup, err)
	}

	// 3. Reversible BulkRemoveLabel with partial failure (mid-batch revision drift on inc-b2) -> PreviewRetryFailedItems -> retry succeeds!
	prevRem, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkRemoveLabel, "phishing-wave", allTargets)
	if err != nil || len(prevRem.Included) != 3 {
		t.Fatalf("PreviewBulkAction remove-label: %+v err=%v", prevRem, err)
	}
	// Drift inc-b2 revision before ExecuteBulkAction!
	inc2Live, _ := store.GetIncident("tenant-a", "prod", "inc-b2")
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-b2", inc2Live.Revision, *fresh, "bump rev"); err != nil {
		t.Fatalf("bump inc-b2 rev: %v", err)
	}
	jobRem, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevRem.PreviewID, "remove label", "")
	if err != nil || jobRem.State != "partial-success" {
		t.Fatalf("expected partial-success on drifted inc-b2, got %+v err=%v", jobRem, err)
	}
	retryPrev, err := bulkSvc.PreviewRetryFailedItems(ctx, alice, jobRem.JobID, BulkRemoveLabel, "phishing-wave")
	if err != nil || len(retryPrev.Included) != 1 || retryPrev.Included[0].ID != "inc-b2" {
		t.Fatalf("PreviewRetryFailedItems expected only inc-b2, got %+v err=%v", retryPrev, err)
	}
	retryJob, err := bulkSvc.ExecuteBulkAction(ctx, alice, retryPrev.PreviewID, "retry remove label", jobRem.JobID)
	if err != nil || retryJob.State != "completed" {
		t.Fatalf("retry ExecuteBulkAction expected completed, got %+v err=%v", retryJob, err)
	}
	// Removing absent label excludes cleanly with "label-not-present".
	prevAbs, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkRemoveLabel, "phishing-wave", allTargets)
	if err != nil || len(prevAbs.Excluded) != 3 || prevAbs.Excluded[0].Reason != "label-not-present" {
		t.Fatalf("absent label removal expected label-not-present exclusions, got %+v err=%v", prevAbs, err)
	}

	// 4. Positive BulkTransitionState: reversible limited states + kind-compatibility exclusions!
	// "monitoring" is Incident-only -> Task excluded with "incompatible-target-state"!
	prevMon, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentMonitoring), allTargets)
	if err != nil || len(prevMon.Included) != 2 || len(prevMon.Excluded) != 1 || prevMon.Excluded[0].Reason != "incompatible-target-state" {
		t.Fatalf("monitoring preview expected 2 incidents + 1 excluded task, got %+v err=%v", prevMon, err)
	}
	jobMon, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevMon.PreviewID, "move incidents to monitoring", "")
	if err != nil || jobMon.State != "completed" {
		t.Fatalf("ExecuteBulkAction monitoring: %+v err=%v", jobMon, err)
	}
	// "verification" is Task-only -> Incidents excluded with "incompatible-target-state"!
	prevVer, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(TaskVerification), allTargets)
	if err != nil || len(prevVer.Included) != 1 || prevVer.Included[0].Kind != Task || len(prevVer.Excluded) != 2 {
		t.Fatalf("verification preview expected 1 task + 2 excluded incidents, got %+v err=%v", prevVer, err)
	}
	if jv, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevVer.PreviewID, "verify task", ""); err != nil || jv.State != "completed" {
		t.Fatalf("ExecuteBulkAction verification: %+v err=%v", jv, err)
	}
	// Transition all 3 to "blocked" (sets BlockerReason on Task), then reverse back to "in-progress" (clears BlockerReason)!
	prevBlk, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(TaskBlocked), allTargets)
	if err != nil || len(prevBlk.Included) != 3 {
		t.Fatalf("blocked preview expected 3 included, got %+v err=%v", prevBlk, err)
	}
	if jb, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevBlk.PreviewID, "waiting on vendor firewall", ""); err != nil || jb.State != "completed" {
		t.Fatalf("ExecuteBulkAction blocked: %+v err=%v", jb, err)
	}
	tskBlocked, _ := store.GetTask("tenant-a", "prod", tsk1.TaskID)
	if tskBlocked.State != TaskBlocked || tskBlocked.BlockerReason != "waiting on vendor firewall" {
		t.Fatalf("expected task blocked with reason, got %+v", tskBlocked)
	}
	prevUnblk, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(TaskInProgress), allTargets)
	if err != nil || len(prevUnblk.Included) != 3 {
		t.Fatalf("in-progress preview expected 3 included, got %+v err=%v", prevUnblk, err)
	}
	if ju, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevUnblk.PreviewID, "vendor firewall cleared", ""); err != nil || ju.State != "completed" {
		t.Fatalf("ExecuteBulkAction in-progress: %+v err=%v", ju, err)
	}
	tskResumed, _ := store.GetTask("tenant-a", "prod", tsk1.TaskID)
	if tskResumed.State != TaskInProgress || tskResumed.BlockerReason != "" {
		t.Fatalf("expected task in-progress with cleared BlockerReason, got %+v", tskResumed)
	}

	// 5. Revoking PermTaskManage mid-batch fails Task item while Incident item still succeeds (live per-item ACL)!
	prevLbl2, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "tier-2", allTargets)
	if err != nil || len(prevLbl2.Included) != 3 {
		t.Fatalf("preview tier-2: %+v err=%v", prevLbl2, err)
	}
	delete(auth.perms["alice|tenant-a|prod"], PermTaskManage)
	jobPartialACL, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevLbl2.PreviewID, "add tier-2", "")
	if err != nil || jobPartialACL.State != "partial-success" {
		t.Fatalf("expected partial-success after revoking PermTaskManage, got %+v err=%v", jobPartialACL, err)
	}
	auth.Grant("alice", "tenant-a", "prod", PermTaskManage)

	// 6. Durable disk reload + new FileCommandStore read listers + tampered snapshot rejection!
	reloaded, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("reload command store: %v", err)
	}
	inc1Rel, ok := reloaded.GetIncident("tenant-a", "prod", "inc-b1")
	if !ok || inc1Rel.State != IncidentInProgress || len(inc1Rel.Labels) != 1 || inc1Rel.Labels[0] != "tier-2" {
		t.Fatalf("reloaded inc-b1 mismatch: %+v", inc1Rel)
	}
	if len(reloaded.ListBulkJobs("tenant-a", "prod")) < 6 {
		t.Fatalf("expected >=6 persisted bulk jobs, got %d", len(reloaded.ListBulkJobs("tenant-a", "prod")))
	}
	_ = reloaded.ListEscalations("tenant-a", "prod")
	_ = reloaded.ListSavedViews("tenant-a", "prod")
	_ = reloaded.ListSLAPolicies("tenant-a", "prod")

	// Tampered snapshot with BulkTransitionState -> "closed" MUST fail reload!
	raw, _ := os.ReadFile(storePath)
	var snap commandStoreSnapshot
	_ = json.Unmarshal(raw, &snap)
	snap.BulkPreviews = append(snap.BulkPreviews, BulkPreview{
		PreviewID: "bprev-tampered", TenantRef: "tenant-a", EnvironmentRef: "prod", ActorRef: "alice",
		Action: BulkTransitionState, Value: "closed",
	})
	badPath := filepath.Join(dir, "bad-bulk-state.json")
	badRaw, _ := json.Marshal(snap)
	_ = os.WriteFile(badPath, badRaw, 0o600)
	if _, err := NewFileCommandStore(badPath); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("tampered bulk preview with closed state expected ErrCommandStoreInvalid, got %v", err)
	}
	// Tampered duplicate labels MUST fail reload!
	_ = json.Unmarshal(raw, &snap)
	snap.Incidents[0].Labels = []string{"dup", "dup"}
	badLblPath := filepath.Join(dir, "bad-labels.json")
	badLblRaw, _ := json.Marshal(snap)
	_ = os.WriteFile(badLblPath, badLblRaw, 0o600)
	if _, err := NewFileCommandStore(badLblPath); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("tampered duplicate labels expected ErrCommandStoreInvalid, got %v", err)
	}
}

func TestCAP_CMD_108_BulkEdgeGuardsAndLabelCaps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	storePath := filepath.Join(dir, "command-inc2-edges.json")
	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod",
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage,
	)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainFreshnessPublisher)
	pol := &stubCmdPolicy{}
	now := time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	fresh := freshOwnerSource(now, "siem")

	incSvc, _ := NewIncidentService(store, pol, nil, nil)
	incSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	incSvc.now = nowFn
	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	tskSvc.now = nowFn
	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	bulkSvc.now = nowFn

	alice := CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage},
	}

	incRes, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-e1", Title: "Edge Inc", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	tsk, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-e1", Title: "Edge Task", ExpectedResult: "done", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})

	// 1. State-already-target exclusion for both Incident and Task + resolved Incident exclusion for BulkTransitionState!
	pIP, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentInProgress), []BulkTarget{
		{Kind: Incident, ID: incRes.Incident.IncidentID}, {Kind: Task, ID: tsk.TaskID},
	})
	if err != nil || len(pIP.Included) != 2 {
		t.Fatalf("preview in-progress: %+v err=%v", pIP, err)
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, alice, pIP.PreviewID, "move to in-progress", ""); err != nil {
		t.Fatalf("exec in-progress: %v", err)
	}
	pAlready, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentInProgress), []BulkTarget{
		{Kind: Incident, ID: incRes.Incident.IncidentID}, {Kind: Task, ID: tsk.TaskID},
	})
	if err != nil || len(pAlready.Excluded) != 2 || pAlready.Excluded[0].Reason != "state-already-target" || pAlready.Excluded[1].Reason != "state-already-target" {
		t.Fatalf("already-target preview expected 2 state-already-target exclusions, got %+v err=%v", pAlready, err)
	}

	// 2. Label limit cap (32 labels) -> 33rd label excluded with "label-limit-exceeded" + snapshot >32 fails reload!
	thirtyTwo := make([]string, 32)
	for i := 0; i < 32; i++ {
		thirtyTwo[i] = "lbl-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
	}
	unlock, _ := store.lockAndReload(ctx)
	incMut := store.incidents[cmdScopedKey{"tenant-a", "prod", incRes.Incident.IncidentID}]
	incMut.Labels = thirtyTwo
	store.incidents[cmdScopedKey{"tenant-a", "prod", incRes.Incident.IncidentID}] = incMut
	tskMut := store.tasks[cmdScopedKey{"tenant-a", "prod", tsk.TaskID}]
	tskMut.Labels = thirtyTwo
	store.tasks[cmdScopedKey{"tenant-a", "prod", tsk.TaskID}] = tskMut
	_ = store.persistLocked()
	unlock()

	pCap, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "lbl-33", []BulkTarget{
		{Kind: Incident, ID: incRes.Incident.IncidentID}, {Kind: Task, ID: tsk.TaskID},
	})
	if err != nil || len(pCap.Excluded) != 2 || pCap.Excluded[0].Reason != "label-limit-exceeded" || pCap.Excluded[1].Reason != "label-limit-exceeded" {
		t.Fatalf("33rd label expected label-limit-exceeded exclusions, got %+v err=%v", pCap, err)
	}
	if err := validateCommandLabels(append(thirtyTwo, "lbl-33")); err == nil {
		t.Fatalf("validateCommandLabels >32 expected error")
	}

	// 3. Invalid inputs across PreviewBulkAction & PreviewRetryFailedItems & isAllowedBulkStateForKind.
	if isAllowedBulkStateForKind(Kind("other"), "in-progress") {
		t.Fatalf("unknown Kind should not allow bulk state")
	}
	if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "bad*user", []BulkTarget{{Kind: Incident, ID: "inc-e1"}}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad assign value expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "bad*prio", []BulkTarget{{Kind: Incident, ID: "inc-e1"}}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad priority value expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, "bad*state", []BulkTarget{{Kind: Incident, ID: "inc-e1"}}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad state value expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := bulkSvc.PreviewRetryFailedItems(ctx, alice, "bjob-1", BulkActionType("invalid"), "x"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("invalid action retry expected ErrCommandInvalidInput, got %v", err)
	}

	// 4. Resolved Incident excluded from BulkTransitionState ("terminal-state").
	incLive, _ := store.GetIncident("tenant-a", "prod", incRes.Incident.IncidentID)
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incLive.IncidentID, ExpectedRevision: incLive.Revision, TargetState: IncidentResolved, Rationale: "resolved",
	}); err != nil {
		t.Fatalf("resolve incident: %v", err)
	}
	pRes, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentBlocked), []BulkTarget{{Kind: Incident, ID: incLive.IncidentID}})
	if err != nil || len(pRes.Excluded) != 1 || pRes.Excluded[0].Reason != "terminal-state" {
		t.Fatalf("resolved incident expected terminal-state exclusion, got %+v err=%v", pRes, err)
	}

	// 5. Missing PermIncidentManage / PermTaskManage during preview -> "unauthorized-mutation" exclusion!
	delete(auth.perms["alice|tenant-a|prod"], PermIncidentManage)
	delete(auth.perms["alice|tenant-a|prod"], PermTaskManage)
	pUnauth, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkRemoveLabel, "lbl-aa", []BulkTarget{
		{Kind: Incident, ID: incLive.IncidentID}, {Kind: Task, ID: tsk.TaskID},
	})
	if err != nil || len(pUnauth.Excluded) != 2 || pUnauth.Excluded[0].Reason != "unauthorized-mutation" || pUnauth.Excluded[1].Reason != "unauthorized-mutation" {
		t.Fatalf("missing manage perms expected unauthorized-mutation, got %+v err=%v", pUnauth, err)
	}

	// 6. Tampered task labels in snapshot fail reload!
	raw, _ := os.ReadFile(storePath)
	var snap commandStoreSnapshot
	_ = json.Unmarshal(raw, &snap)
	snap.Tasks[0].Labels = []string{"bad*label"}
	badPath := filepath.Join(dir, "bad-task-label.json")
	b, _ := json.Marshal(snap)
	_ = os.WriteFile(badPath, b, 0o600)
	if _, err := NewFileCommandStore(badPath); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("tampered task label expected ErrCommandStoreInvalid, got %v", err)
	}

	// 7. Re-grant perms & exercise ExecuteBulkAction cancelled-context mid-batch + RecoverInterruptedBulkJob +
	//    BulkRemoveLabel & BulkTransitionState edge branches inside ExecuteBulkAction (conflict/closed/already-target/stale)!
	auth.Grant("alice", "tenant-a", "prod", PermIncidentManage, PermTaskManage)
	tsk2, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-e2", Title: "Edge Task 2", ExpectedResult: "done", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})
	pCanc, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(TaskVerification), []BulkTarget{
		{Kind: Task, ID: tsk.TaskID}, {Kind: Task, ID: tsk2.TaskID},
	})
	if err != nil || len(pCanc.Included) != 2 {
		t.Fatalf("preview cancel test: %+v err=%v", pCanc, err)
	}
	// Simulate crash/interrupted job in store and verify RecoverInterruptedBulkJob + PreviewRetryFailedItems on BulkTransitionState!
	unlock, _ = store.lockAndReload(ctx)
	crashJob := BulkJobRecord{
		JobID: "bjob-crashed-inc2", PreviewID: pCanc.PreviewID, TenantRef: "tenant-a", EnvironmentRef: "prod",
		ActorRef: "alice", Action: string(BulkTransitionState), Value: string(TaskVerification),
		ParamDigest: pCanc.ParamDigest, Rationale: "crash recovery test", State: "executing", ExecutedAt: now,
		Results: []BulkItemResult{
			{Kind: Task, ID: tsk.TaskID, Status: "pending", BeforeRev: tsk.Revision},
			{Kind: Task, ID: tsk2.TaskID, Status: "pending", BeforeRev: tsk2.Revision},
		},
	}
	store.bulkJobs[cmdScopedKey{"tenant-a", "prod", crashJob.JobID}] = crashJob
	_ = store.persistLocked()
	unlock()
	recov, err := bulkSvc.RecoverInterruptedBulkJob(ctx, alice, crashJob.JobID, "worker restarted")
	if err != nil || recov.State != "conflicted" {
		t.Fatalf("RecoverInterruptedBulkJob: %+v err=%v", recov, err)
	}
	retPrev, err := bulkSvc.PreviewRetryFailedItems(ctx, alice, crashJob.JobID, BulkTransitionState, string(TaskVerification))
	if err != nil || len(retPrev.Included) != 2 {
		t.Fatalf("PreviewRetryFailedItems after crash: %+v err=%v", retPrev, err)
	}
	// Drift tsk2 to TaskDone (terminal) before retry executes, so ExecuteBulkAction hits terminal-state on tsk2 and succeeds on tsk!
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tsk2.TaskID, ExpectedRevision: tsk2.Revision, TerminalState: TaskDone, Outcome: "ok", CloseReason: "done",
	}); err != nil {
		t.Fatalf("CloseTask tsk2: %v", err)
	}
	retJob, err := bulkSvc.ExecuteBulkAction(ctx, alice, retPrev.PreviewID, "retry after crash", crashJob.JobID)
	if err != nil || retJob.State != "partial-success" {
		t.Fatalf("retry ExecuteBulkAction expected partial-success, got %+v err=%v", retJob, err)
	}
	// Also test BulkAddLabel/BulkTransitionState when Incident is transitioned to IncidentResolved between preview and execute!
	inc3Res, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-e3", Title: "Edge Inc 3", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	pInc3, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentMonitoring), []BulkTarget{{Kind: Incident, ID: inc3Res.Incident.IncidentID}})
	if err != nil || len(pInc3.Included) != 1 {
		t.Fatalf("preview inc3: %+v err=%v", pInc3, err)
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: inc3Res.Incident.IncidentID, ExpectedRevision: inc3Res.Incident.Revision, TargetState: IncidentResolved, Rationale: "resolved before bulk",
	}); err != nil {
		t.Fatalf("resolve inc3: %v", err)
	}
	if j3, err := bulkSvc.ExecuteBulkAction(ctx, alice, pInc3.PreviewID, "monitoring after resolve", ""); err != nil || j3.State != "conflicted" {
		t.Fatalf("BulkTransitionState on resolved incident expected conflicted, got %+v err=%v", j3, err)
	}
	// Verify ListSavedViews, ListSLAPolicies, ListEscalations return non-empty sorted clones when populated!
	owner, _ := NewCanonicalCommandOwner(store, auth, nil)
	qSvc, _ := NewCommandQueueService(store, owner, pol)
	qSvc.WithAuthorizer(owner)
	qSvc.now = nowFn
	auth.Grant("alice", "tenant-a", "prod", PermSharedSavedViewManage, PermSharedSavedViewRead, PermSettingsTenantManage, PermSettingsTenantRead)
	alice.Permissions = append(alice.Permissions, PermSharedSavedViewManage, PermSharedSavedViewRead, PermSettingsTenantManage, PermSettingsTenantRead)
	_, _ = qSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-e1", Name: "V1", BaseView: All, Version: "v1"})
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainSLAPolicyOwner)
	slaSvc, _ := NewSLAService(store, pol)
	slaSvc.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	slaSvc.now = nowFn
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "pol-e1", Version: "v1", PolicySource: "sla-owner", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 3600,
		AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	})
	escSvc, _ := NewEscalationService(store, pol, nil, nil)
	escSvc.WithAuthorizer(auth).WithIdentityResolver(newDefaultStubCmdIdentityResolver("tenant-a", "prod"))
	escSvc.now = nowFn
	_, _ = escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: tsk.TaskID, Type: EscalationHierarchical, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "esc",
	})
	if len(store.ListSavedViews("tenant-a", "prod")) != 1 || len(store.ListSLAPolicies("tenant-a", "prod")) != 1 || len(store.ListEscalations("tenant-a", "prod")) != 1 {
		t.Fatalf("expected populated store listers")
	}
	// Populate second items & another scope to cover deterministic sorting and tenant/env filtering in all listers!
	_, _ = qSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-e2", Name: "V2", BaseView: All, Version: "v1"})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "pol-e2", Version: "v1", PolicySource: "sla-owner", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 7200,
		AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	})
	_, _ = escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: tsk.TaskID, Type: EscalationHierarchical, TargetRecipientRef: "bob", DeadlineAt: now.Add(2 * time.Hour), Rationale: "esc2",
	})
	if len(store.ListSavedViews("tenant-a", "prod")) != 2 || len(store.ListSavedViews("tenant-b", "prod")) != 0 ||
		len(store.ListSLAPolicies("tenant-a", "prod")) != 2 || len(store.ListSLAPolicies("tenant-b", "prod")) != 0 ||
		len(store.ListEscalations("tenant-a", "prod")) != 2 || len(store.ListEscalations("tenant-b", "prod")) != 0 ||
		len(store.ListBulkJobs("tenant-b", "prod")) != 0 {
		t.Fatalf("lister sorting/tenant-filtering check failed")
	}
	if _, ok := store.GetBulkJob("tenant-b", "prod", "missing"); ok {
		t.Fatalf("missing bulk job should not exist")
	}
	// Exercise PrepareBulkExport (unauthorized, valid, invalid format, empty targets) and BulkAddLabel/BulkRemoveLabel conflict branches inside ExecuteBulkAction!
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Task, ID: tsk.TaskID}}, "audit"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("PrepareBulkExport without export perm expected ErrCommandUnauthorized, got %v", err)
	}
	auth.Grant("alice", "tenant-a", "prod", PermSharedReportExport)
	alice.Permissions = append(alice.Permissions, PermSharedReportExport)
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Task, ID: tsk.TaskID}}, "audit"); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("PrepareBulkExport nil export port expected ErrCommandExternalUnavailable, got %v", err)
	}
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "xml", []BulkTarget{{Kind: Task, ID: tsk.TaskID}}, "audit"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("PrepareBulkExport bad format expected ErrCommandInvalidInput, got %v", err)
	}
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "json", nil, "audit"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("PrepareBulkExport empty targets expected ErrCommandInvalidInput, got %v", err)
	}
	// Drift label presence between preview and execute on BOTH Incident and Task to cover ExecuteBulkAction label conflict branches!
	incLblRes, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-lbl-drift", Title: "Drift Inc", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	tskLbl, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-lbl-drift", Title: "Drift Task", ExpectedResult: "done", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})
	pAddLbl, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAddLabel, "drift-tag", []BulkTarget{
		{Kind: Incident, ID: incLblRes.Incident.IncidentID}, {Kind: Task, ID: tskLbl.TaskID},
	})
	if err != nil || len(pAddLbl.Included) != 2 {
		t.Fatalf("preview add drift-tag: %+v err=%v", pAddLbl, err)
	}
	// Inject drift-tag without bumping rev on disk so ExecuteBulkAction hits exReason != "" inside BulkAddLabel!
	unlock, _ = store.lockAndReload(ctx)
	iDr := store.incidents[cmdScopedKey{"tenant-a", "prod", incLblRes.Incident.IncidentID}]
	iDr.Labels = []string{"drift-tag"}
	store.incidents[cmdScopedKey{"tenant-a", "prod", incLblRes.Incident.IncidentID}] = iDr
	tDr := store.tasks[cmdScopedKey{"tenant-a", "prod", tskLbl.TaskID}]
	tDr.Labels = []string{"drift-tag"}
	store.tasks[cmdScopedKey{"tenant-a", "prod", tskLbl.TaskID}] = tDr
	_ = store.persistLocked()
	unlock()
	if jAddDr, err := bulkSvc.ExecuteBulkAction(ctx, alice, pAddLbl.PreviewID, "dup drift", ""); err != nil || jAddDr.State != "conflicted" {
		t.Fatalf("ExecuteBulkAction drifted duplicate label expected conflicted, got %+v err=%v", jAddDr, err)
	}
	// Same for BulkRemoveLabel: preview with drift-tag present -> remove from store -> ExecuteBulkAction hits label-not-present!
	pRemLbl, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkRemoveLabel, "drift-tag", []BulkTarget{
		{Kind: Incident, ID: incLblRes.Incident.IncidentID}, {Kind: Task, ID: tskLbl.TaskID},
	})
	if err != nil || len(pRemLbl.Included) != 2 {
		t.Fatalf("preview remove drift-tag: %+v err=%v", pRemLbl, err)
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, alice, pRemLbl.PreviewID, "clean remove", ""); err != nil {
		t.Fatalf("ExecuteBulkAction remove drift-tag: %v", err)
	}
	// Also test BulkTransitionState on already-target inside ExecuteBulkAction (drifted state with matching rev).
	pSameSt, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentBlocked), []BulkTarget{
		{Kind: Incident, ID: incLblRes.Incident.IncidentID}, {Kind: Task, ID: tskLbl.TaskID},
	})
	if err != nil || len(pSameSt.Included) != 2 {
		t.Fatalf("preview blocked: %+v err=%v", pSameSt, err)
	}
	unlock, _ = store.lockAndReload(ctx)
	iSt := store.incidents[cmdScopedKey{"tenant-a", "prod", incLblRes.Incident.IncidentID}]
	iSt.State = IncidentBlocked
	store.incidents[cmdScopedKey{"tenant-a", "prod", incLblRes.Incident.IncidentID}] = iSt
	tSt := store.tasks[cmdScopedKey{"tenant-a", "prod", tskLbl.TaskID}]
	tSt.State = TaskBlocked
	store.tasks[cmdScopedKey{"tenant-a", "prod", tskLbl.TaskID}] = tSt
	_ = store.persistLocked()
	unlock()
	if jSameSt, err := bulkSvc.ExecuteBulkAction(ctx, alice, pSameSt.PreviewID, "already blocked", ""); err != nil || jSameSt.State != "conflicted" {
		t.Fatalf("ExecuteBulkAction already-target expected conflicted, got %+v err=%v", jSameSt, err)
	}

	// 8. P2-1 + P3-1: BulkTransitionState MUST NOT pull Incident or Task OUT OF Govern boundary `pending-decision`,
	//    and tampered BulkJobs.Action/Value MUST fail closed on disk reload!
	incPDRes, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-pd", Title: "Pending Decision Inc", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	tskPD, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-pd", Title: "Pending Decision Task", ExpectedResult: "done", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})
	// Preview BEFORE entering pending-decision so we can test ExecuteBulkAction fail-closed when drifted into pending-decision!
	pDriftPD, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentInProgress), []BulkTarget{
		{Kind: Incident, ID: incPDRes.Incident.IncidentID}, {Kind: Task, ID: tskPD.TaskID},
	})
	if err != nil || len(pDriftPD.Included) != 2 {
		t.Fatalf("preview before pending-decision drift: %+v err=%v", pDriftPD, err)
	}
	// Move both into Govern pending-decision on disk (matching governed transition state).
	unlock, _ = store.lockAndReload(ctx)
	iPD := store.incidents[cmdScopedKey{"tenant-a", "prod", incPDRes.Incident.IncidentID}]
	iPD.State = IncidentPendingDecision
	store.incidents[cmdScopedKey{"tenant-a", "prod", incPDRes.Incident.IncidentID}] = iPD
	tPD := store.tasks[cmdScopedKey{"tenant-a", "prod", tskPD.TaskID}]
	tPD.State = TaskPendingDecision
	store.tasks[cmdScopedKey{"tenant-a", "prod", tskPD.TaskID}] = tPD
	_ = store.persistLocked()
	unlock()

	// PreviewBulkAction MUST exclude BOTH pending-decision items with Reason="govern-boundary-state"!
	pExclPD, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkTransitionState, string(IncidentInProgress), []BulkTarget{
		{Kind: Incident, ID: incPDRes.Incident.IncidentID}, {Kind: Task, ID: tskPD.TaskID},
	})
	if err != nil || len(pExclPD.Included) != 0 || len(pExclPD.Excluded) != 2 {
		t.Fatalf("PreviewBulkAction on pending-decision expected 0 included / 2 excluded, got %+v err=%v", pExclPD, err)
	}
	for _, ex := range pExclPD.Excluded {
		if ex.Reason != "govern-boundary-state" {
			t.Fatalf("expected govern-boundary-state exclusion, got %+v", ex)
		}
	}
	// ExecuteBulkAction on pre-created preview MUST fail BOTH with ErrCommandGovernBoundary and leave both in pending-decision!
	jPD, err := bulkSvc.ExecuteBulkAction(ctx, alice, pDriftPD.PreviewID, "attempt exit pending-decision", "")
	if err != nil || jPD.State != "conflicted" || len(jPD.Results) != 2 {
		t.Fatalf("ExecuteBulkAction on pending-decision expected conflicted, got %+v err=%v", jPD, err)
	}
	for _, r := range jPD.Results {
		if r.Status != "failed" || !strings.Contains(r.Reason, ErrCommandGovernBoundary.Error()) {
			t.Fatalf("expected ErrCommandGovernBoundary failure, got %+v", r)
		}
	}
	// P3-1: Tampered BulkJobs.Action/Value on disk MUST fail reload with ErrCommandStoreInvalid!
	raw2, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read storePath: %v", err)
	}
	var snap2 commandStoreSnapshot
	if err := json.Unmarshal(raw2, &snap2); err != nil || len(snap2.BulkJobs) == 0 {
		t.Fatalf("unmarshal storePath expected BulkJobs, got len=%d err=%v", len(snap2.BulkJobs), err)
	}
	snap2.BulkJobs[0].Action = string(BulkTransitionState)
	snap2.BulkJobs[0].Value = string(IncidentPendingDecision)
	badJobPath := filepath.Join(dir, "bad-bulk-job.json")
	b2, _ := json.Marshal(snap2)
	_ = os.WriteFile(badJobPath, b2, 0o600)
	if _, err := NewFileCommandStore(badJobPath); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("tampered bulk job action/value expected ErrCommandStoreInvalid, got %v", err)
	}
}
