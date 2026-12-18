package workqueue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type stubCmdPolicy struct {
	deny bool
}

func (p *stubCmdPolicy) CheckClass2Authority(_ context.Context, _ CommandClass2PolicyRequest) (bool, string, error) {
	if p.deny {
		return false, "policy-denied", nil
	}
	return true, "ok", nil
}

type stubCmdAuth struct {
	mu     sync.RWMutex
	perms  map[string]map[string]bool // principal|tenant|env -> perm -> bool
	denied map[string]bool            // tenant|env|kind|id -> true
}

func newStubCmdAuth() *stubCmdAuth {
	return &stubCmdAuth{
		perms:  make(map[string]map[string]bool),
		denied: make(map[string]bool),
	}
}

func (a *stubCmdAuth) Grant(principal, tenant, env string, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := principal + "|" + tenant + "|" + env
	if a.perms[k] == nil {
		a.perms[k] = make(map[string]bool)
	}
	for _, p := range perms {
		a.perms[k][p] = true
	}
}

func (a *stubCmdAuth) DenyObject(tenant, env string, kind Kind, id string) {
	a.mu.Lock()
	a.denied[tenant+"|"+env+"|"+string(kind)+"|"+id] = true
	a.mu.Unlock()
}

func (a *stubCmdAuth) HasPermission(_ context.Context, principal, tenant, env, perm string) (bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.perms[principal+"|"+tenant+"|"+env][perm], nil
}

func (a *stubCmdAuth) CanReadObject(_ context.Context, principal, tenant, env string, kind Kind, id string) (bool, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.denied[tenant+"|"+env+"|"+string(kind)+"|"+id] {
		return false, nil
	}
	want := PermIncidentRead
	if kind == Task {
		want = PermCommandRead
	}
	return a.perms[principal+"|"+tenant+"|"+env][want], nil
}

type stubCasePort struct {
	cases    map[string]*LinkedCaseSummary
	nextNum  int
	failNext bool
}

func (p *stubCasePort) ReadAuthorizedCaseSummary(_ context.Context, _, _, _, caseID string) (*LinkedCaseSummary, error) {
	if p.failNext {
		return nil, errors.New("investigate unavailable")
	}
	return p.cases[caseID], nil
}

func (p *stubCasePort) OpenOrLinkCaseFromCommand(_ context.Context, _ CommandCallerContext, req CommandCaseHandoffRequest) (CommandCaseHandoffResult, error) {
	if p.failNext {
		return CommandCaseHandoffResult{}, errors.New("investigate handoff failed")
	}
	cid := req.ExistingCaseID
	created := false
	if cid == "" {
		p.nextNum++
		cid = fmt.Sprintf("case-inv-%d", p.nextNum)
		created = true
	}
	if p.cases == nil {
		p.cases = make(map[string]*LinkedCaseSummary)
	}
	p.cases[cid] = &LinkedCaseSummary{CaseID: cid, Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"}
	return CommandCaseHandoffResult{CaseID: cid, CaseOwner: "Investigate", CreatedNew: created, IncidentMutated: false}, nil
}

type stubGovernPort struct {
	forgedDecision bool
	failNext       bool
	submitted      []CommandActionRequestInput
}

func (g *stubGovernPort) SubmitActionRequest(_ context.Context, _ CommandCallerContext, req CommandActionRequestInput) (GovernActionRequestReceipt, error) {
	if g.failNext {
		return GovernActionRequestReceipt{}, errors.New("govern unavailable")
	}
	g.submitted = append(g.submitted, req)
	return GovernActionRequestReceipt{
		ActionRequestID:    fmt.Sprintf("actreq-%d", len(g.submitted)),
		State:              "pending-govern-decision",
		DecisionCreated:    g.forgedDecision,
		ExecutionTriggered: false,
		ReceivedAt:         time.Now().UTC(),
	}, nil
}

type stubExportPort struct {
	receipts []CommandExportRequest
}

func (e *stubExportPort) PrepareExportJob(_ context.Context, _ CommandCallerContext, req CommandExportRequest) (CommandExportReceipt, error) {
	e.receipts = append(e.receipts, req)
	return CommandExportReceipt{
		ExportJobID: fmt.Sprintf("expjob-%d", len(e.receipts)), OwnerModule: "Shared",
		ExportEngineOwned: false, ItemCount: len(req.ItemRefs), QueuedAt: time.Now().UTC(),
	}, nil
}

func fullCmdPerms() []string {
	return []string{
		PermCommandRead, PermCommandCoordinate,
		PermIncidentRead, PermIncidentManage,
		PermAlertRead, PermAlertManage,
		PermSignalRead, PermSignalManage,
		PermDetectionRead, PermDetectionManage,
		PermTaskManage, PermCommandSavedViewShare,
		PermSLAPolicyRead, PermSLAPolicyManage,
		PermSharedSavedViewRead, PermSharedSavedViewManage,
		PermSharedOwnershipRead, PermSharedOwnershipManage,
		PermSharedExportCreate,
		PermInvestigateCaseRead, PermInvestigateCaseCreate,
		PermGovernActionRequestCreate, PermGovernResultRead,
	}
}

func makeCmdCaller(actor, tenant, env string, mode DeploymentMode) CommandCallerContext {
	return CommandCallerContext{
		ActorRef:               actor,
		TenantRef:              tenant,
		AuthorizedTenants:      []string{tenant},
		EnvironmentRef:         env,
		AuthorizedEnvironments: []string{env},
		Permissions:            fullCmdPerms(),
		DeploymentMode:         mode,
		CorrelationID:          "corr-" + actor,
	}
}

func TestCommandCapabilitiesFullLifecycleAndPersistence(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "command-store.json")
	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("bob", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("mssp-op", "tenant-mssp", "prod", fullCmdPerms()...)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}
	expPort := &stubExportPort{}

	owner, err := NewCanonicalCommandOwner(store, auth, casePort)
	if err != nil {
		t.Fatalf("NewCanonicalCommandOwner: %v", err)
	}
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	asgnSvc, _ := NewAssignmentService(store, pol)
	ownSvc, _ := NewOwnershipService(store, pol)
	prioSvc, _ := NewPriorityService(store, pol)
	slaSvc, _ := NewSLAService(store, pol)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	tskSvc, _ := NewTaskService(store, pol)
	bulkSvc, _ := NewBulkService(store, auth, pol, expPort)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	now := time.Now().UTC()

	// 1. CAP-CMD-106: Ingest Alert + Signal -> Create Incident -> Deduplicate second Alert!
	al1, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{
		AlertID: "alrt-1", Kind: "alert", DedupKey: "ddk-c2", Severity: "high", Confidence: "high",
		Status: "open", Disposition: "triaging", SourceRef: "edr-sensor", SourceVersion: "v1", ObservedAt: now,
	})
	if err != nil || al1.AlertID != "alrt-1" {
		t.Fatalf("IngestAlert 1: %v", err)
	}
	al2, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{
		AlertID: "sig-2", Kind: "signal", DedupKey: "ddk-c2", Severity: "high", Confidence: "medium",
		Status: "open", SourceRef: "ndr-sensor", SourceVersion: "v1", ObservedAt: now,
	})
	if err != nil || al2.AlertID != "sig-2" {
		t.Fatalf("IngestSignal 2: %v", err)
	}
	freshCurrent := &SourceFreshness{
		Source: "edr-sensor", ObservedAt: now.Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	cr1, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-1", DedupKey: "ddk-c2", Title: "C2 Beaconing on ws-01",
		BusinessImpact: "endpoint compromise", NextAction: "assign commander",
		NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority:        "p1", Urgency: "high", Impact: "high", AlertIDs: []string{"alrt-1"},
		SourceRef: "command-intake", SourceVersion: "v1", SourceFreshness: freshCurrent, Rationale: "initial alert",
	})
	if err != nil || cr1.Deduplicated || len(cr1.Incident.AlertIDs) != 1 {
		t.Fatalf("CreateIncident 1: %+v err=%v", cr1, err)
	}
	cr2, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		DedupKey: "ddk-c2", Title: "Duplicate C2 Signal", AlertIDs: []string{"sig-2"},
		SourceRef: "command-intake", SourceVersion: "v1", Rationale: "dedup signal",
	})
	if err != nil || !cr2.Deduplicated || cr2.Incident.IncidentID != "inc-1" || len(cr2.Incident.AlertIDs) != 2 {
		t.Fatalf("Deduplicate Incident: %+v err=%v", cr2, err)
	}
	// Multi-Case Investigate handoff + read-only Govern Result link.
	hc1, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-1", "", "Investigate ws-01", "Verify lateral movement", "open first case")
	if err != nil || hc1.CaseOwner != "Investigate" || !hc1.CreatedNew {
		t.Fatalf("OpenOrLinkInvestigateCase 1: %+v err=%v", hc1, err)
	}
	hc2, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-1", "case-existing-2", "", "", "link second case")
	if err != nil || hc2.CreatedNew || hc2.CaseID != "case-existing-2" {
		t.Fatalf("OpenOrLinkInvestigateCase 2: %+v err=%v", hc2, err)
	}
	if err := incSvc.LinkGovernResultRef(ctx, alice, "inc-1", "res-gov-1", "attach govern outcome"); err != nil {
		t.Fatalf("LinkGovernResultRef: %v", err)
	}
	// 11 §14 transitions: new -> triaging -> investigating -> closed -> reject active -> reopened -> investigating.
	incRec, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-1", TargetState: IncidentTriaging, Rationale: "start triage"})
	if err != nil || incRec.State != IncidentTriaging {
		t.Fatalf("Transition triaging: %v", err)
	}
	incRec, err = incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-1", ExpectedRevision: incRec.Revision, TargetState: IncidentClosed, Rationale: "false positive check"})
	if err != nil || incRec.CloseReason == "" {
		t.Fatalf("Transition closed: %v", err)
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-1", TargetState: IncidentInvestigating, Rationale: "skip reopen"}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("expected closed->investigating blocked, got %v", err)
	}
	incRec, err = incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-1", TargetState: IncidentReopened, Rationale: "new beacon"})
	if err != nil || incRec.ReopenReason == "" {
		t.Fatalf("Transition reopened: %v", err)
	}

	// 2. CAP-CMD-102: AI non-effective proposal -> decline -> new proposal -> accept -> assign -> release -> version conflict!
	aiProp, err := asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: "inc-1", ProposedOwner: "bob", ProposedTeam: "soc-tier2",
		Rationale: "AI routing suggestion", AIProposed: true, AgentRef: "agent-cmd", AgentVersion: "v1",
	})
	if err != nil || aiProp.Effective {
		t.Fatalf("ProposeAssignment: %+v err=%v", aiProp, err)
	}
	// Owner MUST still be empty after AI proposal!
	curInc, _ := store.GetIncident("tenant-a", "prod", "inc-1")
	if curInc.OwnerRef != "" {
		t.Fatalf("AI proposal must never mutate OwnerRef, got %q", curInc.OwnerRef)
	}
	if err := asgnSvc.DeclineAssignmentProposal(ctx, bob, Incident, "inc-1", aiProp.ProposalID, "at capacity"); err != nil {
		t.Fatalf("DeclineAssignmentProposal: %v", err)
	}
	p2, err := asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: "inc-1", ProposedOwner: "bob", Rationale: "manual proposal",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment 2: %v", err)
	}
	rev, err := asgnSvc.AcceptAssignment(ctx, bob, Incident, "inc-1", 0, p2.ProposalID, "taking command")
	if err != nil || rev == 0 {
		t.Fatalf("AcceptAssignment: rev=%d err=%v", rev, err)
	}
	if _, err := asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Incident, TargetID: "inc-1", ExpectedRevision: 1, NewOwner: "alice", Rationale: "stale cas"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expected CAS ErrCommandConflict, got %v", err)
	}
	rev, err = asgnSvc.ReleaseAssignment(ctx, bob, Incident, "inc-1", rev, "handoff shift")
	if err != nil {
		t.Fatalf("ReleaseAssignment: %v", err)
	}
	rev, err = asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Incident, TargetID: "inc-1", ExpectedRevision: rev, NewOwner: "alice", NewTeam: "soc-ir", Rationale: "assigned commander"})
	if err != nil {
		t.Fatalf("Assign alice: %v", err)
	}

	// 3. CAP-CMD-103: Canonical Product Owner (distinct from operational owner & Govern approver) + Operational Ownership.
	co, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-1", ProductOwner: "prod-owner-payments",
		RegisterSource: "cmdb-register", RegisterVersion: "v4", IdentityStatus: "resolved",
		GovernApproverRef: "ciso-approver",
	})
	if err != nil || co.ProductOwner != "prod-owner-payments" || co.GovernApproverRef != "ciso-approver" {
		t.Fatalf("RegisterCanonicalOwnership: %+v err=%v", co, err)
	}
	rev, err = ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-1", ExpectedRevision: rev, OperationalOwner: "alice", TeamRef: "soc-ir",
		Contributors: []string{"bob", "alice"}, Watchers: []string{"ciso-viewer"},
		Provenance: "shift-roster", Rationale: "add contributor and watcher",
	})
	if err != nil {
		t.Fatalf("UpdateOperationalOwnership: %v", err)
	}

	// 4. CAP-CMD-104: 6 separate dimensions, Command mutates ONLY priority/urgency/impact, severity contest routes back!
	if _, err := prioSvc.UpdateCommandFactors(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Incident, ObjectID: "inc-1", AttemptedSeverity: "low", Rationale: "forbidden override",
	}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("expected severity mutation blocked, got %v", err)
	}
	fUpd, err := prioSvc.UpdateCommandFactors(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Incident, ObjectID: "inc-1", ExpectedRevision: rev, Priority: "p0", Urgency: "critical", Impact: "high", Rationale: "escalated impact",
	})
	if err != nil || fUpd.Priority.Value != "p0" || fUpd.Severity.Value != "high" {
		t.Fatalf("UpdateCommandFactors: %+v err=%v", fUpd, err)
	}
	if _, err := prioSvc.RecordDivergenceExplanation(ctx, alice, "inc-1", []string{"priority", "severity"}, "Business impact makes priority P0 despite high severity"); err != nil {
		t.Fatalf("RecordDivergenceExplanation: %v", err)
	}
	if sug, err := prioSvc.SubmitFactorSuggestion(ctx, alice, "inc-1", "urgency", "medium", "AI suggests downgrade", true); err != nil || sug.AutoApplied {
		t.Fatalf("SubmitFactorSuggestion: %+v err=%v", sug, err)
	}
	if cont, err := prioSvc.ContestSourceFactor(ctx, alice, "inc-1", "severity", "edr-sensor", "signature noisy"); err != nil || cont.SourceMutated {
		t.Fatalf("ContestSourceFactor: %+v err=%v", cont, err)
	}
	if nav, err := prioSvc.PreparePriorityManagementNavigation(alice, "inc-1"); err != nil || !nav.ReauthRequired {
		t.Fatalf("PreparePriorityManagementNavigation: %+v err=%v", nav, err)
	}

	// 5. CAP-CMD-105: SLA Policy (Internal vs MSSP), Pause/Resume with history, missing policy -> unknown!
	slaUnknown, err := owner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Incident, "inc-1")
	if err != nil || slaUnknown == nil || slaUnknown.State != "unknown" {
		t.Fatalf("expected missing SLA policy to return unknown, got %+v err=%v", slaUnknown, err)
	}
	_, err = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "sla-internal-p0", Version: "v2", PolicySource: "sla-catalog", CalendarSource: "24x7-cal",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 3600,
		AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	})
	if err != nil {
		t.Fatalf("RegisterPolicy: %v", err)
	}
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-1", "sla-internal-p0", "apply p0 sla"); err != nil {
		t.Fatalf("AttachPolicy: %v", err)
	}
	pausedSLA, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-1", "UTC", "awaiting customer window")
	if err != nil || pausedSLA.State != "paused" || pausedSLA.PauseReason != "awaiting customer window" {
		t.Fatalf("PauseSLA: %+v err=%v", pausedSLA, err)
	}
	resumedSLA, err := slaSvc.ResumeSLA(ctx, alice, Incident, "inc-1", "customer replied")
	if err != nil || resumedSLA.State == "paused" {
		t.Fatalf("ResumeSLA: %+v err=%v", resumedSLA, err)
	}

	// 6. CAP-CMD-107: Tasks with mandatory ExpectedResult, acyclic dependency check, non-mutating close!
	t1, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-1", Title: "Capture volatile memory", ExpectedResult: "Verified RAM image hash",
		SourceKind: "incident", SourceID: "inc-1", IncidentID: "inc-1", OwnerRef: "bob",
		Priority: "p1", DueAt: now.Add(2 * time.Hour).Format(time.RFC3339Nano),
	})
	if err != nil || t1.SourceMutated {
		t.Fatalf("CreateTask 1: %v", err)
	}
	t2, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-2", Title: "Run detection tuning improvement", ExpectedResult: "Updated suppression rule PR",
		SourceKind: "improvement", SourceID: "inc-1", IncidentID: "inc-1", ImprovementAction: true, OwnerRef: "alice",
	})
	if err != nil || !t2.ImprovementAction {
		t.Fatalf("CreateTask 2: %v", err)
	}
	t2, err = tskSvc.AddDependency(ctx, alice, "tsk-2", "tsk-1", "wait for ram capture")
	if err != nil || len(t2.DependsOnTaskIDs) != 1 {
		t.Fatalf("AddDependency: %v", err)
	}
	// Cyclic dependency tsk-1 -> tsk-2 MUST fail!
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-1", "tsk-2", "cycle"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expected cyclic dependency rejected, got %v", err)
	}
	// Completing tsk-2 while dependency tsk-1 is open MUST fail!
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "tsk-2", TerminalState: TaskCompleted, Outcome: "done", CloseReason: "early"}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("expected incomplete dependency to block CloseTask, got %v", err)
	}
	if _, err := tskSvc.TransitionTask(ctx, bob, "tsk-1", t1.Revision, TaskBlocked, "awaiting edr relay", "blocked"); err != nil {
		t.Fatalf("TransitionTask blocked: %v", err)
	}
	incBeforeClose, _ := store.GetIncident("tenant-a", "prod", "inc-1")
	t1Closed, err := tskSvc.CloseTask(ctx, bob, CloseTaskRequest{TaskID: "tsk-1", TerminalState: TaskCompleted, Outcome: "hash-captured", CloseReason: "verified"})
	if err != nil || t1Closed.SourceMutated {
		t.Fatalf("CloseTask tsk-1: %v", err)
	}
	incAfterClose, _ := store.GetIncident("tenant-a", "prod", "inc-1")
	if incAfterClose.Revision != incBeforeClose.Revision || incAfterClose.State != incBeforeClose.State {
		t.Fatal("CAP-CMD-107 violated: closing Task silently mutated source Incident!")
	}

	// 7. CAP-CMD-101 & CAP-CMD-109: Saved Views, CMD-IWQ-005 team-load migration, column ACL strip, search, staleness ack!
	sv, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{
		ViewID: "sv-p0", Name: "Critical Queue", BaseView: All, SearchQuery: "ws-01",
		Columns: []CommandSavedViewColumn{
			{Name: "title", AccessDecision: "allow"},
			{Name: "sla", RequiredPerm: PermSLAPolicyRead, AccessDecision: "allow"},
			{Name: "secret-col", RequiredPerm: "perm.command.unheld", AccessDecision: "allow"},
		},
		SharedWith: []string{"bob"}, Version: "v1",
	})
	if err != nil {
		t.Fatalf("SaveView: %v", err)
	}
	qResp, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{
		SavedViewID: sv.ViewID, SelectedToken: "Incident:inc-1", Dirty: true,
	})
	if err != nil || len(qResp.Result.Rows) != 1 || qResp.Result.SelectedFactors == nil ||
		qResp.Result.SelectedSLA == nil || qResp.Result.SelectedCanonicalOwnership == nil ||
		len(qResp.StrippedColumns) != 1 || qResp.StrippedColumns[0] != "secret-col" {
		t.Fatalf("QueryWorkQueue saved view: %+v err=%v", qResp, err)
	}
	migResp, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{ViewKey: "team-load"})
	if err != nil || migResp.MigrationNotice == "" || migResp.Result.View != All {
		t.Fatalf("CMD-IWQ-005 team-load migration failed: %+v err=%v", migResp, err)
	}
	// Mark inc-1 stale -> unsafe mutation blocked -> AcknowledgeStaleness keeps freshness stale + creates validation Task!
	staleFresh := SourceFreshness{
		Source: "edr-sensor", ObservedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-1", staleFresh, "sensor lag"); err != nil {
		t.Fatalf("UpdateSourceFreshness stale: %v", err)
	}
	if _, err := queueSvc.RequireFreshForMutation("tenant-a", "prod", Incident, "inc-1"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("expected stale mutation blocked, got %v", err)
	}
	if _, err := incSvc.SubmitActionRequest(ctx, alice, "inc-1", "isolate-host", "ws-01", "stale action"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("expected stale SubmitActionRequest blocked, got %v", err)
	}
	ackRes, err := queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-1", "verified lag with ops", true)
	if err != nil || ackRes.Ack.MarkedCurrent || ackRes.FreshnessRemains != "stale" || ackRes.ValidationTaskID == "" {
		t.Fatalf("AcknowledgeStaleness: %+v err=%v", ackRes, err)
	}
	// Restore current freshness -> SubmitActionRequest succeeds with zero local decision/execution!
	_ = incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-1", *freshCurrent, "sensor recovered")
	actRec, err := incSvc.SubmitActionRequest(ctx, alice, "inc-1", "isolate-host", "ws-01", "contain active beacon")
	if err != nil || actRec.DecisionCreated || actRec.ExecutionTriggered {
		t.Fatalf("SubmitActionRequest: %+v err=%v", actRec, err)
	}

	// 8. CAP-CMD-108: Bulk Preview -> Live Per-Item ACL Partial Success -> Targeted Retry -> Shared Export!
	inc2Res, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-2", Title: "Secondary alert", SourceRef: "cmd", SourceVersion: "v1",
	})
	prev, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p1", []BulkTarget{
		{Kind: Incident, ID: "inc-1"}, {Kind: Incident, ID: inc2Res.Incident.IncidentID},
		{Kind: Incident, ID: "inc-missing"}, {Kind: Incident, ID: "inc-1"},
	})
	if err != nil || len(prev.Included) != 2 || len(prev.Excluded) != 2 {
		t.Fatalf("PreviewBulkAction: %+v err=%v", prev, err)
	}
	// Revoke inc-2 between Preview and Execute -> partial result!
	auth.DenyObject("tenant-a", "prod", Incident, "inc-2")
	bJob, err := bulkSvc.ExecuteBulkAction(ctx, alice, prev.PreviewID, "bulk p1 triage", "")
	if err != nil || bJob.State != "partial" {
		t.Fatalf("ExecuteBulkAction partial: %+v err=%v", bJob, err)
	}
	// Reusing consumed preview MUST fail!
	if _, err := bulkSvc.ExecuteBulkAction(ctx, alice, prev.PreviewID, "replay", ""); !errors.Is(err, ErrCommandPreviewRequired) {
		t.Fatalf("expected consumed preview rejected, got %v", err)
	}
	// Restore inc-2 -> targeted retry with fresh preview succeeds!
	delete(auth.denied, "tenant-a|prod|Incident|inc-2")
	retryPrev, err := bulkSvc.PreviewRetryFailedItems(ctx, alice, bJob.JobID, BulkUpdatePriority, "p1")
	if err != nil || len(retryPrev.Included) != 1 || retryPrev.Included[0].ID != "inc-2" {
		t.Fatalf("PreviewRetryFailedItems: %+v err=%v", retryPrev, err)
	}
	retryJob, err := bulkSvc.ExecuteBulkAction(ctx, alice, retryPrev.PreviewID, "retry failed item", bJob.JobID)
	if err != nil || retryJob.State != "completed" || retryJob.RetryOfJobID != bJob.JobID {
		t.Fatalf("ExecuteBulkAction retry: %+v err=%v", retryJob, err)
	}
	expRec, err := bulkSvc.PrepareBulkExport(ctx, alice, "csv", []BulkTarget{{Kind: Incident, ID: "inc-1"}}, "export for briefing")
	if err != nil || expRec.ExportEngineOwned || expRec.OwnerModule != "Shared" || expRec.ItemCount != 1 {
		t.Fatalf("PrepareBulkExport: %+v err=%v", expRec, err)
	}

	// 9. CAP-CMD-110: Escalations (5 types, owner preserved until accept, decline/return, Investigate & Govern handoffs)!
	escHier, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-1", Type: EscalationHierarchical, TargetRecipientRef: "bob", Rationale: "need director",
	})
	if err != nil || escHier.PreservedOwnerRef != "alice" || len(escHier.Notifications) != 1 {
		t.Fatalf("CreateEscalation: %+v err=%v", escHier, err)
	}
	// Owner is STILL alice before acceptance!
	incCheck, _ := store.GetIncident("tenant-a", "prod", "inc-1")
	if incCheck.OwnerRef != "alice" {
		t.Fatalf("CAP-CMD-110 violated: escalation changed owner before acceptance!")
	}
	escHier, err = escSvc.AcceptEscalation(ctx, bob, escHier.EscalationID, true, "taking over incident")
	if err != nil || escHier.State != EscalationAccepted {
		t.Fatalf("AcceptEscalation: %v", err)
	}
	incCheck, _ = store.GetIncident("tenant-a", "prod", "inc-1")
	if incCheck.OwnerRef != "bob" {
		t.Fatalf("expected owner bob after AcceptEscalation(takeOwnership=true), got %q", incCheck.OwnerRef)
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, bob, escHier.EscalationID, EscalationReturned, "returning after review"); err != nil {
		t.Fatalf("ReturnEscalation: %v", err)
	}
	escDecl, _ := escSvc.CreateEscalation(ctx, bob, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-1", Type: EscalationTechnical, TargetRecipientRef: "alice", Rationale: "tech consult",
	})
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, alice, escDecl.EscalationID, EscalationDeclined, "wrong squad"); err != nil {
		t.Fatalf("DeclineEscalation: %v", err)
	}
	escInv, _ := escSvc.CreateEscalation(ctx, bob, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-1", Type: EscalationInvestigate, TargetRecipientRef: "alice", Rationale: "deep dive",
	})
	escInv, hRes, err := escSvc.HandoffToInvestigate(ctx, bob, escInv.EscalationID, "", "Deep Dive Case", "Trace C2", "handoff")
	if err != nil || escInv.LinkedCaseID != hRes.CaseID || hRes.CaseOwner != "Investigate" {
		t.Fatalf("HandoffToInvestigate: %+v err=%v", escInv, err)
	}
	escGov, _ := escSvc.CreateEscalation(ctx, bob, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-1", Type: EscalationGovern, TargetRecipientRef: "ciso-approver", Rationale: "host isolation",
	})
	escGov, gRec, err := escSvc.SubmitGovernActionRequest(ctx, bob, escGov.EscalationID, "isolate-host", "ws-01", "contain")
	if err != nil || escGov.GovernActionReqID != gRec.ActionRequestID || escGov.LocalDecisionMade || escGov.LocalActionExecuted {
		t.Fatalf("SubmitGovernActionRequest: %+v err=%v", escGov, err)
	}

	// 10. Durable Reload Verification across disk restart!
	reloaded, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("reload FileCommandStore: %v", err)
	}
	if len(reloaded.ListIncidents("tenant-a", "prod")) != 2 || len(reloaded.ListTasks("tenant-a", "prod")) != 3 {
		t.Fatalf("unexpected reloaded counts: incs=%d tasks=%d", len(reloaded.ListIncidents("tenant-a", "prod")), len(reloaded.ListTasks("tenant-a", "prod")))
	}
	if _, ok := reloaded.GetEscalation("tenant-a", "prod", escGov.EscalationID); !ok {
		t.Fatal("expected escalation persisted across reload")
	}
	if _, ok := reloaded.GetBulkJob("tenant-a", "prod", retryJob.JobID); !ok {
		t.Fatal("expected bulk job persisted across reload")
	}
}

func TestCommandAdversarialGuardsMSSPPolicyRevocationAndCorruptSnapshots(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryCommandStore()
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("limited", "tenant-a", "prod", PermCommandRead, PermIncidentRead)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}

	owner, _ := NewCanonicalCommandOwner(store, auth, casePort)
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	asgnSvc, _ := NewAssignmentService(store, pol)
	ownSvc, _ := NewOwnershipService(store, pol)
	prioSvc, _ := NewPriorityService(store, pol)
	slaSvc, _ := NewSLAService(store, pol)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	tskSvc, _ := NewTaskService(store, pol)
	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	msspAgg := makeCmdCaller("alice", "tenant-a", "prod", DeploymentMSSP)
	msspAgg.MSSPAggregatedView = true
	noPerm := CommandCallerContext{ActorRef: "noperm", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}}

	// 1. ADR-0008: MSSP aggregated view blocks EVERY mutation!
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, msspAgg, CreateIncidentRequest{Title: "T", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandMSSPReadOnly) {
		t.Fatalf("ADR-0008: MSSP aggregated CreateIncident must fail closed, got %v", err)
	}
	if _, err := bulkSvc.PreviewBulkAction(ctx, msspAgg, BulkAssign, "alice", []BulkTarget{{Kind: Incident, ID: "i1"}}); !errors.Is(err, ErrCommandMSSPReadOnly) {
		t.Fatalf("ADR-0008: MSSP aggregated PreviewBulkAction must fail closed, got %v", err)
	}
	// 2. OPEN-013: nil policy & denied policy fail closed!
	nilPolInc, _ := NewIncidentService(store, nil, casePort, govPort)
	if _, err := nilPolInc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "T", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandPolicyRequired) {
		t.Fatalf("OPEN-013: nil policy must return ErrCommandPolicyRequired, got %v", err)
	}
	pol.deny = true
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "T", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("OPEN-013: denied policy must fail closed, got %v", err)
	}
	pol.deny = false

	// 3. Govern boundary guard: forged local decision from GovernPort is rejected!
	inc, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-sec", Title: "Sec", SourceRef: "s", SourceVersion: "v1"})
	govPort.forgedDecision = true
	if _, err := incSvc.SubmitActionRequest(ctx, alice, inc.Incident.IncidentID, "isolate", "ws-1", "test"); !errors.Is(err, ErrCommandGovernBoundary) {
		t.Fatalf("Govern boundary must reject local DecisionCreated=true, got %v", err)
	}
	govPort.forgedDecision = false
	if err := authorizeCommandMutation(ctx, pol, alice, permGovernDecisionApprove, "CAP-CMD-110", "forged", "x"); !errors.Is(err, ErrCommandGovernBoundary) {
		t.Fatalf("Command must never exercise perm.govern.decision.approve, got %v", err)
	}

	// 4. Separate read permissions on CanonicalCommandOwner: limited caller (only IncidentRead) gets nil Severity, SLA, CanonicalOwnership, Alert!
	_, _ = ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-sec", ProductOwner: "owner-1", RegisterSource: "cmdb", RegisterVersion: "v1", IdentityStatus: "resolved",
	})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "sla-1", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 3600, AtRiskThresholdSeconds: 300, ApproachingSeconds: 900, Applicable: true,
	})
	_ = slaSvc.AttachPolicy(ctx, alice, Incident, "inc-sec", "sla-1", "attach")
	fLim, err := owner.ReadAuthorizedFactors(ctx, "limited", "tenant-a", "prod", Incident, "inc-sec")
	if err != nil || fLim.Severity != nil || fLim.SLARisk != nil {
		t.Fatalf("limited caller must not read Severity or SLARisk without independent perms: %+v err=%v", fLim, err)
	}
	if slaLim, _ := owner.ReadAuthorizedSLA(ctx, "limited", "tenant-a", "prod", Incident, "inc-sec"); slaLim != nil {
		t.Fatalf("limited caller must not read SLA without PermSLAPolicyRead: %+v", slaLim)
	}
	if coLim, _ := owner.ReadAuthorizedCanonicalOwnership(ctx, "limited", "tenant-a", "prod", Incident, "inc-sec"); coLim != nil {
		t.Fatalf("limited caller must not read CanonicalOwnership without PermSharedOwnershipRead: %+v", coLim)
	}
	// Live revocation on CanonicalCommandOwner hides object!
	owner.RevokeObject("tenant-a", "prod", string(Incident), "inc-sec")
	if ok, _ := owner.CanRead(ctx, "alice", "tenant-a", "prod", Incident, "inc-sec"); ok {
		t.Fatal("revoked object must fail CanRead")
	}

	// 5. Input hardening: bidi runes, wildcards, raw secrets, cross-tenant, cross-env, revoked SavedView resurrection!
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "Bad\u202e", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bidi rune must be rejected, got %v", err)
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "api_key=supersecret123", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("raw secret must be rejected, got %v", err)
	}
	sv, _ := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-rev", Name: "V", BaseView: All, Version: "v1"})
	_, _ = queueSvc.RevokeView(ctx, alice, sv.ViewID, "retire")
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: sv.ViewID, Name: "V2", BaseView: All, Version: "v2"}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("revoked saved view resurrection must fail, got %v", err)
	}
	// Cross-env & noPerm negative guards across services.
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{Title: "T", SourceKind: "standalone"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("missing ExpectedResult must fail, got %v", err)
	}
	if _, err := asgnSvc.ProposeAssignment(ctx, noPerm, ProposeAssignmentRequest{Kind: Incident, TargetID: "inc-sec", ProposedOwner: "bob", Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("noPerm ProposeAssignment must fail, got %v", err)
	}
	if _, err := prioSvc.UpdateCommandFactors(ctx, noPerm, UpdateCommandFactorsRequest{Kind: Incident, ObjectID: "inc-sec", Priority: "p1", Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("noPerm UpdateCommandFactors must fail, got %v", err)
	}
	if _, err := escSvc.CreateEscalation(ctx, noPerm, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-sec", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("noPerm CreateEscalation must fail, got %v", err)
	}

	// 6. Snapshot integrity: relative path, empty/truncated file, unknown field, trailing data, bad version, duplicates, oversized!
	if _, err := NewFileCommandStore("relative.json"); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("relative path must fail")
	}
	if _, err := NewFileCommandStore(t.TempDir()); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("directory path must fail")
	}
	badPayloads := []string{
		"   ",
		`{"schema_version":1,"unknown":true}`,
		`{"schema_version":1}{"extra":1}`,
		`{"schema_version":99}`,
		`{"schema_version":1,"incidents":[{"incident_id":"i1","tenant_ref":"t","environment_ref":"prod","state":"new","revision":1},{"incident_id":"i1","tenant_ref":"t","environment_ref":"prod","state":"new","revision":1}]}`,
		`{"schema_version":1,"alerts":[{"alert_id":"a1","tenant_ref":"t","environment_ref":"prod","kind":"alert"},{"alert_id":"a1","tenant_ref":"t","environment_ref":"prod","kind":"alert"}]}`,
		`{"schema_version":1,"tasks":[{"task_id":"t1","tenant_ref":"t","environment_ref":"prod","state":"open","revision":1},{"task_id":"t1","tenant_ref":"t","environment_ref":"prod","state":"open","revision":1}]}`,
		`{"schema_version":1,"sla_policies":[{"policy_id":"p1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal"},{"policy_id":"p1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal"}]}`,
		`{"schema_version":1,"canonical_ownership":[{"kind":"Incident","object_id":"i1","tenant_ref":"t","environment_ref":"prod"},{"kind":"Incident","object_id":"i1","tenant_ref":"t","environment_ref":"prod"}]}`,
		`{"schema_version":1,"saved_views":[{"view_id":"v1","tenant_ref":"t","environment_ref":"prod","version":"v1","revision":1},{"view_id":"v1","tenant_ref":"t","environment_ref":"prod","version":"v1","revision":1}]}`,
		`{"schema_version":1,"escalations":[{"escalation_id":"e1","tenant_ref":"t","environment_ref":"prod","type":"functional","state":"requested","revision":1},{"escalation_id":"e1","tenant_ref":"t","environment_ref":"prod","type":"functional","state":"requested","revision":1}]}`,
		`{"schema_version":1,"bulk_jobs":[{"job_id":"b1","tenant_ref":"t","environment_ref":"prod"},{"job_id":"b1","tenant_ref":"t","environment_ref":"prod"}]}`,
	}
	for i, pl := range badPayloads {
		p := filepath.Join(t.TempDir(), fmt.Sprintf("bad-%d.json", i))
		_ = os.WriteFile(p, []byte(pl), 0o600)
		if _, err := NewFileCommandStore(p); !errors.Is(err, ErrCommandStoreInvalid) {
			t.Fatalf("bad payload %d must fail closed, got %v", i, err)
		}
	}
	over := filepath.Join(t.TempDir(), "over.json")
	_ = os.WriteFile(over, make([]byte, maxCommandStoreBytes+16), 0o600)
	if _, err := NewFileCommandStore(over); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("oversized snapshot must fail closed")
	}
}

func TestCommandOwnerPortsTaskPathsAndExhaustiveNegatives(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryCommandStore()
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("bob", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("other", "tenant-b", "prod", fullCmdPerms()...)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}
	expPort := &stubExportPort{}

	// Nil constructor guards across all services.
	if _, err := NewCanonicalCommandOwner(nil, auth, casePort); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil store owner must fail")
	}
	if _, err := NewCommandQueueService(nil, nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil queue svc must fail")
	}
	if _, err := NewAssignmentService(nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil assign svc must fail")
	}
	if _, err := NewOwnershipService(nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil ownership svc must fail")
	}
	if _, err := NewPriorityService(nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil priority svc must fail")
	}
	if _, err := NewSLAService(nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil sla svc must fail")
	}
	if _, err := NewIncidentService(nil, pol, casePort, govPort); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil incident svc must fail")
	}
	if _, err := NewTaskService(nil, pol); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil task svc must fail")
	}
	if _, err := NewBulkService(nil, nil, pol, expPort); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil bulk svc must fail")
	}
	if _, err := NewEscalationService(nil, pol, casePort, govPort); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatal("nil escalation svc must fail")
	}

	// Enum & caller validator negative checks.
	if IncidentState("bogus").IsValid() || TaskState("bogus").IsValid() ||
		EscalationType("bogus").IsValid() || EscalationState("bogus").IsValid() ||
		DeploymentMode("bogus").IsValid() || cmdValidRFC3339("not-a-time") {
		t.Fatal("invalid enums/timestamps must return false")
	}
	badCorr := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	badCorr.CorrelationID = "corr-*"
	if _, err := cmdValidateCaller(badCorr); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("wildcard correlation ID must fail")
	}
	badMode := makeCmdCaller("alice", "tenant-a", "prod", DeploymentMode("bogus"))
	if _, err := cmdValidateCaller(badMode); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("bogus deployment mode must fail")
	}
	badPerm := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	badPerm.Permissions = []string{"perm.*"}
	if _, err := cmdValidateCaller(badPerm); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("wildcard perm must fail")
	}
	unauthTenant := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	unauthTenant.AuthorizedTenants = []string{"tenant-z"}
	if _, err := cmdValidateCaller(unauthTenant); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauthorized tenant must fail")
	}
	if _, err := cmdSanitizeActors([]string{"bad*actor"}, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("wildcard actor must fail")
	}

	owner, _ := NewCanonicalCommandOwner(store, auth, casePort)
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	asgnSvc, _ := NewAssignmentService(store, pol)
	ownSvc, _ := NewOwnershipService(store, pol)
	prioSvc, _ := NewPriorityService(store, pol)
	slaSvc, _ := NewSLAService(store, pol)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	tskSvc, _ := NewTaskService(store, pol)
	bulkSvc, _ := NewBulkService(store, auth, pol, expPort)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	otherTenant := makeCmdCaller("other", "tenant-b", "prod", DeploymentInternal)
	now := time.Now().UTC()

	// Create data in tenant-a and tenant-b to exercise multi-tenant store sorting & isolation!
	_, _ = incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{
		AlertID: "alrt-x", Kind: "alert", DedupKey: "k-x", Severity: "medium", Confidence: "high",
		Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	_, _ = incSvc.IngestAlertOrSignal(ctx, otherTenant, IngestAlertRequest{
		AlertID: "alrt-b", Kind: "signal", DedupKey: "k-b", Severity: "low", Status: "open",
		SourceRef: "ndr", SourceVersion: "v1", ObservedAt: now,
	})
	incA, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-a", DedupKey: "k-x", Title: "Incident Alpha", BusinessImpact: "medium",
		NextAction: "triage", NextActionDueAt: now.Add(time.Hour).Format(time.RFC3339Nano),
		Priority: "p2", AlertIDs: []string{"alrt-x"}, SourceRef: "cmd", SourceVersion: "v1",
	})
	_, _ = incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-dup-src", Title: "Duplicate Source", SourceRef: "cmd", SourceVersion: "v1",
	})
	_, _ = incSvc.CreateOrDeduplicateIncident(ctx, otherTenant, CreateIncidentRequest{
		IncidentID: "inc-b", Title: "Tenant B Incident", SourceRef: "cmd", SourceVersion: "v1",
	})
	_, _ = incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-a", "case-1", "", "", "link case-1")
	_ = incSvc.LinkGovernResultRef(ctx, alice, "inc-a", "res-1", "link res-1")

	tskA, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-a", Title: "Task Alpha", ExpectedResult: "Verify patch",
		SourceKind: "incident", SourceID: "inc-a", IncidentID: "inc-a", OwnerRef: "alice", Priority: "p2",
	})
	_, _ = tskSvc.CreateTask(ctx, otherTenant, CreateTaskRequest{
		TaskID: "tsk-b", Title: "Task B", ExpectedResult: "Done", SourceKind: "standalone",
	})

	// Exercise ALL 10 CanonicalCommandOwner read methods on BOTH Incident and Task + negative/missing/revoked paths!
	if ov, err := owner.ReadAuthorizedIncidentOverview(ctx, "alice", "tenant-a", "prod", "inc-a"); err != nil || ov == nil || ov.Title != "Incident Alpha" {
		t.Fatalf("ReadAuthorizedIncidentOverview: %+v err=%v", ov, err)
	}
	if ov, _ := owner.ReadAuthorizedIncidentOverview(ctx, "alice", "tenant-a", "prod", "missing"); ov != nil {
		t.Fatal("missing overview must return nil")
	}
	if refs, err := owner.ReadAuthorizedIncidentAlertReferences(ctx, "alice", "tenant-a", "prod", "inc-a"); err != nil || len(refs) != 1 {
		t.Fatalf("ReadAuthorizedIncidentAlertReferences: %+v err=%v", refs, err)
	}
	if al, err := owner.ReadAuthorizedIncidentAlert(ctx, "alice", "tenant-a", "prod", "alrt-x"); err != nil || al == nil || al.ID != "alrt-x" {
		t.Fatalf("ReadAuthorizedIncidentAlert: %+v err=%v", al, err)
	}
	owner.RevokeObject("tenant-a", "prod", "alert", "alrt-x")
	if al, _ := owner.ReadAuthorizedIncidentAlert(ctx, "alice", "tenant-a", "prod", "alrt-x"); al != nil {
		t.Fatal("revoked alert must return nil")
	}
	if tRefs, err := owner.ReadAuthorizedIncidentTaskReferences(ctx, "alice", "tenant-a", "prod", "inc-a"); err != nil || len(tRefs) != 1 {
		t.Fatalf("ReadAuthorizedIncidentTaskReferences: %+v err=%v", tRefs, err)
	}
	if rRefs, err := owner.ReadAuthorizedIncidentResultReferences(ctx, "alice", "tenant-a", "prod", "inc-a"); err != nil || len(rRefs) != 1 {
		t.Fatalf("ReadAuthorizedIncidentResultReferences: %+v err=%v", rRefs, err)
	}
	if lc, err := owner.ReadAuthorizedLinkedCases(ctx, "alice", "tenant-a", "prod", "inc-a"); err != nil || lc == nil || len(lc.Cases) != 1 {
		t.Fatalf("ReadAuthorizedLinkedCases: %+v err=%v", lc, err)
	}
	// Task-side CanonicalCommandOwner reads (Factors, SLA unknown/attached, CanonicalOwnership unknown/registered).
	if tf, err := owner.ReadAuthorizedFactors(ctx, "alice", "tenant-a", "prod", Task, "tsk-a"); err != nil || tf.Priority == nil {
		t.Fatalf("ReadAuthorizedFactors Task: %+v err=%v", tf, err)
	}
	if ts, err := owner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Task, "tsk-a"); err != nil || ts == nil || ts.State != "unknown" {
		t.Fatalf("ReadAuthorizedSLA Task unknown: %+v err=%v", ts, err)
	}
	if tco, err := owner.ReadAuthorizedCanonicalOwnership(ctx, "alice", "tenant-a", "prod", Task, "tsk-a"); err != nil || tco == nil || tco.IdentityStatus != "unknown" {
		t.Fatalf("ReadAuthorizedCanonicalOwnership Task unknown: %+v err=%v", tco, err)
	}
	// Cancelled context & missing object checks on CanonicalCommandOwner.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := owner.List(cctx, "tenant-a", "prod"); !errors.Is(err, ErrOwner) {
		t.Fatal("cancelled List must fail")
	}
	if _, err := owner.CanRead(cctx, "alice", "tenant-a", "prod", Incident, "inc-a"); !errors.Is(err, ErrOwner) {
		t.Fatal("cancelled CanRead must fail")
	}
	if fMiss, _ := owner.ReadAuthorizedFactors(ctx, "alice", "tenant-a", "prod", Task, "missing"); fMiss.Priority != nil {
		t.Fatal("missing Task factors must be empty")
	}
	if sMiss, _ := owner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Task, "missing"); sMiss != nil {
		t.Fatal("missing Task SLA must be nil")
	}

	// Task-side lifecycle: Propose -> Decline -> Propose -> Accept -> Release -> Assign -> OperationalOwnership -> Factors -> SLA Pause/Resume -> StalenessAck -> Escalation!
	tp1, err := asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{Kind: Task, TargetID: "tsk-a", ProposedOwner: "bob", Rationale: "delegate"})
	if err != nil {
		t.Fatalf("ProposeAssignment Task: %v", err)
	}
	if err := asgnSvc.DeclineAssignmentProposal(ctx, bob, Task, "tsk-a", tp1.ProposalID, "busy"); err != nil {
		t.Fatalf("DeclineAssignmentProposal Task: %v", err)
	}
	tp2, _ := asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{Kind: Task, TargetID: "tsk-a", ProposedOwner: "bob", Rationale: "retry"})
	tRev, err := asgnSvc.AcceptAssignment(ctx, bob, Task, "tsk-a", 0, tp2.ProposalID, "accepted")
	if err != nil {
		t.Fatalf("AcceptAssignment Task: %v", err)
	}
	tRev, err = asgnSvc.ReleaseAssignment(ctx, bob, Task, "tsk-a", tRev, "release")
	if err != nil {
		t.Fatalf("ReleaseAssignment Task: %v", err)
	}
	if _, err := asgnSvc.ReleaseAssignment(ctx, bob, Task, "tsk-a", tRev, "double release"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double ReleaseAssignment Task must conflict, got %v", err)
	}
	tRev, err = asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Task, TargetID: "tsk-a", ExpectedRevision: tRev, NewOwner: "alice", NewTeam: "soc-1", Rationale: "reassigned"})
	if err != nil {
		t.Fatalf("Assign Task: %v", err)
	}
	tRev, err = ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Task, ObjectID: "tsk-a", ExpectedRevision: tRev, OperationalOwner: "bob", TeamRef: "soc-2",
		Contributors: []string{"alice"}, Watchers: []string{"lead"}, Provenance: "roster", Rationale: "handoff",
	})
	if err != nil {
		t.Fatalf("UpdateOperationalOwnership Task: %v", err)
	}
	if _, err := prioSvc.UpdateCommandFactors(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Task, ObjectID: "tsk-a", ExpectedRevision: tRev, Priority: "p1", Urgency: "high", Impact: "medium", Rationale: "bump",
	}); err != nil {
		t.Fatalf("UpdateCommandFactors Task: %v", err)
	}

	// SLA states: not-applicable, approaching, at-risk, breached, MSSP mode mismatch, pause-not-allowed, Task pause/resume!
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "sla-na", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: false, Applicable: false,
	})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "sla-mssp", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentMSSP, TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "sla-task", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true,
	})
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-a", "sla-mssp", "wrong mode"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("MSSP policy on Internal Incident must fail, got %v", err)
	}
	if err := slaSvc.AttachPolicy(ctx, alice, Task, "tsk-a", "sla-mssp", "wrong mode"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("MSSP policy on Internal Task must fail, got %v", err)
	}
	_ = slaSvc.AttachPolicy(ctx, alice, Incident, "inc-a", "sla-na", "na policy")
	if na, _ := owner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Incident, "inc-a"); na == nil || na.State != "not-applicable" {
		t.Fatalf("expected not-applicable SLA, got %+v", na)
	}
	if _, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-a", "UTC", "pause disallowed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("pause disallowed policy must fail, got %v", err)
	}
	_ = slaSvc.AttachPolicy(ctx, alice, Task, "tsk-a", "sla-task", "attach task sla")
	if _, err := slaSvc.PauseSLA(ctx, alice, Task, "tsk-a", "UTC", "wait vendor"); err != nil {
		t.Fatalf("PauseSLA Task: %v", err)
	}
	if _, err := slaSvc.PauseSLA(ctx, alice, Task, "tsk-a", "UTC", "double pause"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double PauseSLA Task must fail, got %v", err)
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Task, "tsk-a", "resumed"); err != nil {
		t.Fatalf("ResumeSLA Task: %v", err)
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Task, "tsk-a", "double resume"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double ResumeSLA Task must fail, got %v", err)
	}
	// Deterministic SLA approaching, at-risk, breached coverage via evaluateSLADeterministic!
	polTask := SLAPolicyRecord{PolicySource: "cat", Version: "v1", CalendarSource: "24x7", TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, Applicable: true}
	if s := evaluateSLADeterministic(polTask, now.Add(-2000*time.Second), nil, now); s.State != "approaching" {
		t.Fatalf("expected approaching, got %s", s.State)
	}
	if s := evaluateSLADeterministic(polTask, now.Add(-3200*time.Second), nil, now); s.State != "at-risk" {
		t.Fatalf("expected at-risk, got %s", s.State)
	}
	if s := evaluateSLADeterministic(polTask, now.Add(-4000*time.Second), nil, now); s.State != "breached" {
		t.Fatalf("expected breached, got %s", s.State)
	}
	// List() includes Task with SLA at-risk flag evaluated.
	if items, err := owner.List(ctx, "tenant-a", "prod"); err != nil || len(items) < 2 {
		t.Fatalf("owner.List: len=%d err=%v", len(items), err)
	}

	// Task StalenessAck + Escalation on Task + Incident duplicate transition!
	_ = incSvc.UpdateSourceFreshness(ctx, alice, Task, "tsk-a", SourceFreshness{
		Source: "cmd", ObservedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale task")
	if ackT, err := queueSvc.AcknowledgeStaleness(ctx, alice, Task, "tsk-a", "ack task stale", false); err != nil || ackT.FreshnessRemains != "stale" {
		t.Fatalf("AcknowledgeStaleness Task: %+v err=%v", ackT, err)
	}
	escTask, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: "tsk-a", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "need help",
	})
	if err != nil {
		t.Fatalf("CreateEscalation Task: %v", err)
	}
	if _, err := escSvc.AcceptEscalation(ctx, alice, escTask.EscalationID, true, "wrong recipient"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("wrong recipient AcceptEscalation must fail, got %v", err)
	}
	if _, err := escSvc.AcceptEscalation(ctx, bob, escTask.EscalationID, true, "taking task"); err != nil {
		t.Fatalf("AcceptEscalation Task: %v", err)
	}
	// Transition inc-dup-src -> IncidentDuplicate of inc-a, plus negative self-duplicate & non-closed reopen.
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-a", TargetState: IncidentDuplicate, DuplicateOfID: "inc-a", Rationale: "self"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("self duplicate must fail, got %v", err)
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-a", TargetState: IncidentReopened, Rationale: "not closed"}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("reopening open incident must fail, got %v", err)
	}
	if dupInc, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-dup-src", TargetState: IncidentDuplicate, DuplicateOfID: "inc-a", Rationale: "dup of alpha"}); err != nil || dupInc.DuplicateOfID != "inc-a" {
		t.Fatalf("TransitionIncident duplicate: %+v err=%v", dupInc, err)
	}

	// BulkAssign on Task + Bulk negative paths (stale task excluded per CAP-CMD-109, then refreshed & executed).
	bpStale, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "alice", []BulkTarget{
		{Kind: Task, ID: "tsk-a"}, {Kind: Incident, ID: "inc-dup-src"}, {Kind: Kind("Bad"), ID: "x"},
	})
	if err != nil || len(bpStale.Included) != 0 || len(bpStale.Excluded) != 3 || bpStale.Excluded[0].Reason != "stale-source" {
		t.Fatalf("PreviewBulkAction on stale task must exclude stale-source: %+v err=%v", bpStale, err)
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Task, "tsk-a", SourceFreshness{
		Source: "cmd", ObservedAt: now.Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 600, StaleAfterSeconds: 1800,
	}, "refresh task freshness before bulk assign"); err != nil {
		t.Fatalf("refresh Task freshness: %v", err)
	}
	bpAsgn, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "alice", []BulkTarget{
		{Kind: Task, ID: "tsk-a"}, {Kind: Incident, ID: "inc-dup-src"}, {Kind: Kind("Bad"), ID: "x"},
	})
	if err != nil || len(bpAsgn.Included) != 1 || len(bpAsgn.Excluded) != 2 {
		t.Fatalf("PreviewBulkAction BulkAssign: %+v err=%v", bpAsgn, err)
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, bob, bpAsgn.PreviewID, "wrong actor", ""); !errors.Is(err, ErrCommandPreviewRequired) {
		t.Fatalf("wrong actor ExecuteBulkAction must fail, got %v", err)
	}
	if bj, err := bulkSvc.ExecuteBulkAction(ctx, alice, bpAsgn.PreviewID, "bulk assign task", ""); err != nil || bj.State != "completed" {
		t.Fatalf("ExecuteBulkAction BulkAssign: %+v err=%v", bj, err)
	}
	if _, err := bulkSvc.PreviewRetryFailedItems(ctx, alice, "missing-job", BulkAssign, "alice"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing prior bulk job must fail, got %v", err)
	}
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "xml", []BulkTarget{{Kind: Incident, ID: "inc-a"}}, "bad fmt"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad export format must fail, got %v", err)
	}

	// SavedView share-perm check, non-owner revoke, double revoke, search on Task title, missing selected token.
	noShare := alice
	noShare.Permissions = []string{PermSharedSavedViewManage}
	if _, err := queueSvc.SaveView(ctx, noShare, SaveCommandViewRequest{Name: "S", BaseView: All, SharedWith: []string{"bob"}, Version: "v1"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("sharing saved view without PermCommandSavedViewShare must fail, got %v", err)
	}
	svA, _ := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-a", Name: "Task Search", BaseView: Tasks, SearchQuery: "Alpha", Version: "v1"})
	if _, err := queueSvc.SaveView(ctx, bob, SaveCommandViewRequest{ViewID: "sv-a", Name: "Hijack", BaseView: All, Version: "v2"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-owner SaveView overwrite must fail, got %v", err)
	}
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-a", ExpectedRevision: 99, Name: "CAS", BaseView: All, Version: "v2"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("SavedView CAS mismatch must fail, got %v", err)
	}
	if qr, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{SavedViewID: svA.ViewID}); err != nil || len(qr.Result.Rows) != 1 {
		t.Fatalf("QueryWorkQueue task search: %+v err=%v", qr, err)
	}
	if _, err := queueSvc.QueryWorkQueue(ctx, bob, QueryWorkQueueRequest{SavedViewID: svA.ViewID}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("unshared saved view must deny bob, got %v", err)
	}
	if _, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{SelectedToken: "Incident:missing"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing selected token must fail, got %v", err)
	}
	if _, err := queueSvc.RevokeView(ctx, bob, "sv-a", "hijack"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-owner RevokeView must fail, got %v", err)
	}
	_, _ = queueSvc.RevokeView(ctx, alice, "sv-a", "done")
	if _, err := queueSvc.RevokeView(ctx, alice, "sv-a", "twice"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double RevokeView must fail, got %v", err)
	}

	// CloseTask cancelled path + double close + missing dep/self-dep + terminal mutation block!
	_, _ = tskSvc.TransitionTask(ctx, alice, "tsk-a", 0, TaskInProgress, "", "working")
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "tsk-a", TerminalState: TaskCancelled, Outcome: "no-longer-needed", CloseReason: "superseded"}); err != nil {
		t.Fatalf("CloseTask cancelled: %v", err)
	}
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "tsk-a", TerminalState: TaskCancelled, Outcome: "x", CloseReason: "y"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double CloseTask must fail, got %v", err)
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-a", "tsk-a", "self"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("self dependency must fail, got %v", err)
	}
	if _, err := asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Task, TargetID: "tsk-a", NewOwner: "bob", Rationale: "closed task"}); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("mutating cancelled Task must fail, got %v", err)
	}

	// Verify Escalation wrong-type handoff & persist multi-tenant snapshot cleanly to disk!
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, escTask.EscalationID, "", "T", "O", "wrong type"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("HandoffToInvestigate on functional escalation must fail, got %v", err)
	}
	if _, _, err := escSvc.SubmitGovernActionRequest(ctx, alice, escTask.EscalationID, "act", "scope", "wrong type"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("SubmitGovernActionRequest on functional escalation must fail, got %v", err)
	}
	// Persist a full multi-tenant store to disk and reload (hits all multi-tenant sort comparators in persistLocked!).
	diskPath := filepath.Join(t.TempDir(), "multi.json")
	store.path = diskPath
	store.mu.Lock()
	pErr := store.persistLocked()
	store.mu.Unlock()
	if pErr != nil {
		t.Fatalf("persistLocked multi-tenant: %v", pErr)
	}
	if _, err := NewFileCommandStore(diskPath); err != nil {
		t.Fatalf("reload multi-tenant store: %v", err)
	}
	_ = tskA
	_ = incA
}

func TestCommandNegativeMatrixAndPersistenceRollback(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryCommandStore()
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}
	expPort := &stubExportPort{}

	owner, _ := NewCanonicalCommandOwner(store, auth, casePort)
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	asgnSvc, _ := NewAssignmentService(store, pol)
	ownSvc, _ := NewOwnershipService(store, pol)
	prioSvc, _ := NewPriorityService(store, pol)
	slaSvc, _ := NewSLAService(store, pol)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	tskSvc, _ := NewTaskService(store, pol)
	bulkSvc, _ := NewBulkService(store, auth, pol, expPort)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	noPerm := CommandCallerContext{ActorRef: "nop", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"}}
	now := time.Now().UTC()

	// Seed 1 Incident, 1 Task, 1 SLA Policy, 1 SavedView, 1 Escalation for rollback & negative tests.
	_, _ = incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{AlertID: "al-rb", Kind: "alert", DedupKey: "k-rb", Severity: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now})
	incRB, _ := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-rb", DedupKey: "k-rb", Title: "RB Incident", AlertIDs: []string{"al-rb"}, SourceRef: "cmd", SourceVersion: "v1"})
	tskRB, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-rb", Title: "RB Task", ExpectedResult: "Result", SourceKind: "incident", SourceID: "inc-rb", IncidentID: "inc-rb", OwnerRef: "alice"})
	tskDep, _ := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-dep", Title: "Dep Task", ExpectedResult: "Dep", SourceKind: "standalone"})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{PolicyID: "pol-rb", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, PauseAllowed: true, Applicable: true})
	_ = slaSvc.AttachPolicy(ctx, alice, Incident, "inc-rb", "pol-rb", "attach")
	svRB, _ := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-rb", Name: "RB View", BaseView: All, Version: "v1"})
	escRB, _ := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-rb", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "esc"})
	escInvRB, _ := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-rb", Type: EscalationInvestigate, TargetRecipientRef: "bob", Rationale: "inv"})
	escGovRB, _ := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-rb", Type: EscalationGovern, TargetRecipientRef: "bob", Rationale: "gov"})

	// 1. Exhaustive invalid-input, unauthorized, and not-found guards across ALL services.
	if _, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid IngestAlertOrSignal")
	}
	if _, err := incSvc.IngestAlertOrSignal(ctx, noPerm, IngestAlertRequest{AlertID: "a2", Kind: "alert", DedupKey: "k", Severity: "low", Status: "open", SourceRef: "s", SourceVersion: "v1", ObservedAt: now}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth IngestAlertOrSignal")
	}
	if _, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{AlertID: "al-rb", Kind: "alert", DedupKey: "k", Severity: "low", Status: "open", SourceRef: "s", SourceVersion: "v1", ObservedAt: now}); !errors.Is(err, ErrCommandConflict) {
		t.Fatal("dup IngestAlertOrSignal")
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "T", NextActionDueAt: now.Format(time.RFC3339Nano), SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("due without next action")
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{Title: "T", AlertIDs: []string{"missing"}, SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing alert on create incident")
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-rb", Title: "Dup ID", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatal("dup incident id")
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid TransitionIncident")
	}
	if _, err := incSvc.TransitionIncident(ctx, noPerm, TransitionIncidentRequest{IncidentID: "inc-rb", TargetState: IncidentTriaging, Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth TransitionIncident")
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "missing", TargetState: IncidentTriaging, Rationale: "r"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing TransitionIncident")
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-rb", ExpectedRevision: 99, TargetState: IncidentTriaging, Rationale: "r"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatal("cas TransitionIncident")
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-rb", TargetState: IncidentDuplicate, DuplicateOfID: "missing", Rationale: "r"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing dup target")
	}
	if err := incSvc.UpdateSourceFreshness(ctx, alice, Kind("Bad"), "inc-rb", SourceFreshness{}, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid UpdateSourceFreshness")
	}
	if err := incSvc.UpdateSourceFreshness(ctx, noPerm, Incident, "inc-rb", SourceFreshness{Source: "s", Health: "available"}, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth UpdateSourceFreshness")
	}
	if _, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, "", "", "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid OpenOrLinkInvestigateCase")
	}
	if _, err := incSvc.OpenOrLinkInvestigateCase(ctx, noPerm, "inc-rb", "case-1", "", "", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth OpenOrLinkInvestigateCase")
	}
	if _, err := incSvc.OpenOrLinkInvestigateCase(ctx, alice, "missing", "case-1", "", "", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing OpenOrLinkInvestigateCase")
	}
	nilCaseInc, _ := NewIncidentService(store, pol, nil, nil)
	if _, err := nilCaseInc.OpenOrLinkInvestigateCase(ctx, alice, "inc-rb", "case-1", "", "", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("nil casePort must fail")
	}
	if _, err := nilCaseInc.SubmitActionRequest(ctx, alice, "inc-rb", "iso", "ws", "r"); !errors.Is(err, ErrCommandGovernBoundary) {
		t.Fatal("nil governPort must fail")
	}
	if err := incSvc.LinkGovernResultRef(ctx, alice, "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid LinkGovernResultRef")
	}
	if err := incSvc.LinkGovernResultRef(ctx, noPerm, "inc-rb", "res-1", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth LinkGovernResultRef")
	}
	if _, err := incSvc.SubmitActionRequest(ctx, alice, "", "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid SubmitActionRequest")
	}
	if _, err := incSvc.SubmitActionRequest(ctx, noPerm, "inc-rb", "iso", "ws", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth SubmitActionRequest")
	}
	if _, err := incSvc.SubmitActionRequest(ctx, alice, "missing", "iso", "ws", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing SubmitActionRequest")
	}

	// TaskService negatives.
	if _, err := tskSvc.CreateTask(ctx, noPerm, CreateTaskRequest{Title: "T", ExpectedResult: "E", SourceKind: "standalone"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth CreateTask")
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-rb", Title: "T", ExpectedResult: "E", SourceKind: "standalone"}); !errors.Is(err, ErrCommandConflict) {
		t.Fatal("dup CreateTask")
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{Title: "T", ExpectedResult: "E", SourceKind: "incident", SourceID: "missing", IncidentID: "missing"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing incident CreateTask")
	}
	if _, err := tskSvc.AddDependency(ctx, noPerm, "tsk-rb", "tsk-dep", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth AddDependency")
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "missing", "tsk-dep", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing AddDependency")
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-rb", "missing", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing dep target AddDependency")
	}
	if _, err := tskSvc.TransitionTask(ctx, alice, "", 0, TaskBlocked, "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid TransitionTask")
	}
	if _, err := tskSvc.TransitionTask(ctx, noPerm, "tsk-rb", 0, TaskInProgress, "", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth TransitionTask")
	}
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid CloseTask")
	}
	if _, err := tskSvc.CloseTask(ctx, noPerm, CloseTaskRequest{TaskID: "tsk-rb", TerminalState: TaskCompleted, Outcome: "o", CloseReason: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth CloseTask")
	}
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "missing", TerminalState: TaskCompleted, Outcome: "o", CloseReason: "r"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing CloseTask")
	}

	// Queue / Assignment / Ownership / Priority / SLA / Bulk / Escalation negatives.
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{Name: "Bad", BaseView: View("bad"), Version: "v1"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid SaveView")
	}
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{Name: "BadCol", BaseView: All, Version: "v1", Columns: []CommandSavedViewColumn{{Name: "c", AccessDecision: "deny"}}}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("deny col SaveView")
	}
	if _, err := queueSvc.RevokeView(ctx, alice, "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid RevokeView")
	}
	if _, err := queueSvc.RevokeView(ctx, alice, "missing", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing RevokeView")
	}
	if _, err := queueSvc.QueryWorkQueue(ctx, noPerm, QueryWorkQueueRequest{}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth QueryWorkQueue")
	}
	if _, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{SavedViewID: "missing"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing savedview QueryWorkQueue")
	}
	if _, err := queueSvc.EvaluateItemFreshness("tenant-a", "prod", Kind("Bad"), "x"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid EvaluateItemFreshness")
	}
	if _, err := queueSvc.EvaluateItemFreshness("tenant-a", "prod", Incident, "missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing EvaluateItemFreshness")
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, alice, Kind("Bad"), "", "", false); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid AcknowledgeStaleness")
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, noPerm, Incident, "inc-rb", "r", false); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth AcknowledgeStaleness")
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "missing", "r", false); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing AcknowledgeStaleness")
	}
	if _, err := asgnSvc.Assign(ctx, alice, AssignRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid Assign")
	}
	if _, err := asgnSvc.Assign(ctx, noPerm, AssignRequest{Kind: Incident, TargetID: "inc-rb", NewOwner: "bob", Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth Assign")
	}
	if _, err := asgnSvc.AcceptAssignment(ctx, alice, Kind("Bad"), "", 0, "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid AcceptAssignment")
	}
	if _, err := asgnSvc.AcceptAssignment(ctx, noPerm, Incident, "inc-rb", 0, "", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth AcceptAssignment")
	}
	if err := asgnSvc.DeclineAssignmentProposal(ctx, alice, Kind("Bad"), "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid DeclineAssignmentProposal")
	}
	if err := asgnSvc.DeclineAssignmentProposal(ctx, noPerm, Incident, "inc-rb", "p1", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth DeclineAssignmentProposal")
	}
	if err := asgnSvc.DeclineAssignmentProposal(ctx, alice, Incident, "inc-rb", "missing-p", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing DeclineAssignmentProposal")
	}
	if _, err := asgnSvc.ReleaseAssignment(ctx, alice, Kind("Bad"), "", 0, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid ReleaseAssignment")
	}
	if _, err := asgnSvc.ReleaseAssignment(ctx, noPerm, Incident, "inc-rb", 0, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth ReleaseAssignment")
	}
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{Kind: Incident, ObjectID: "inc-rb", RegisterSource: "s", RegisterVersion: "v1", IdentityStatus: "resolved"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("resolved without ProductOwner must fail")
	}
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, noPerm, RegisterCanonicalOwnershipRequest{Kind: Incident, ObjectID: "inc-rb", ProductOwner: "o", RegisterSource: "s", RegisterVersion: "v1", IdentityStatus: "resolved"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth RegisterCanonicalOwnership")
	}
	if _, err := ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid UpdateOperationalOwnership")
	}
	if _, err := ownSvc.UpdateOperationalOwnership(ctx, noPerm, UpdateOperationalOwnershipRequest{Kind: Incident, ObjectID: "inc-rb", Provenance: "p", Rationale: "r"}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth UpdateOperationalOwnership")
	}
	if _, err := prioSvc.RecordDivergenceExplanation(ctx, alice, "inc-rb", []string{"bad"}, "e"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid RecordDivergenceExplanation")
	}
	if _, err := prioSvc.RecordDivergenceExplanation(ctx, noPerm, "inc-rb", []string{"priority", "severity"}, "e"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth RecordDivergenceExplanation")
	}
	if _, err := prioSvc.SubmitFactorSuggestion(ctx, alice, "inc-rb", "severity", "high", "r", false); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid SubmitFactorSuggestion")
	}
	if _, err := prioSvc.SubmitFactorSuggestion(ctx, noPerm, "inc-rb", "priority", "p1", "r", false); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth SubmitFactorSuggestion")
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, alice, "inc-rb", "priority", "s", "r"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid ContestSourceFactor")
	}
	if _, err := prioSvc.ContestSourceFactor(ctx, noPerm, "inc-rb", "severity", "s", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth ContestSourceFactor")
	}
	if _, err := prioSvc.PreparePriorityManagementNavigation(noPerm, "inc-rb"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth PreparePriorityManagementNavigation")
	}
	if _, err := prioSvc.PreparePriorityManagementNavigation(alice, "missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing PreparePriorityManagementNavigation")
	}
	if _, err := slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{PolicyID: "p", Version: "v1", PolicySource: "s", CalendarSource: "c", Timezone: "Bad/TZ", TargetSeconds: 10}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid timezone RegisterPolicy")
	}
	if _, err := slaSvc.RegisterPolicy(ctx, noPerm, SLAPolicyRecord{PolicyID: "p", Version: "v1", PolicySource: "s", CalendarSource: "c", Timezone: "UTC", TargetSeconds: 10}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth RegisterPolicy")
	}
	if err := slaSvc.AttachPolicy(ctx, alice, Incident, "inc-rb", "missing", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing policy AttachPolicy")
	}
	if _, err := slaSvc.PauseSLA(ctx, alice, Incident, "inc-rb", "Bad/TZ", "r"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid tz PauseSLA")
	}
	if _, err := slaSvc.PauseSLA(ctx, noPerm, Incident, "inc-rb", "UTC", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth PauseSLA")
	}
	if _, err := slaSvc.ResumeSLA(ctx, alice, Incident, "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid ResumeSLA")
	}
	if _, err := slaSvc.ResumeSLA(ctx, noPerm, Incident, "inc-rb", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth ResumeSLA")
	}
	if _, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkActionType("bad"), "x", nil); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid PreviewBulkAction")
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, alice, "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid ExecuteBulkAction")
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, noPerm, "p1", "r", ""); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth ExecuteBulkAction")
	}
	if _, err := bulkSvc.PrepareBulkExport(ctx, noPerm, "json", []BulkTarget{{Kind: Incident, ID: "inc-rb"}}, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth PrepareBulkExport")
	}
	if _, err := bulkSvc.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Incident, ID: "missing"}}, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("empty authorized export must fail")
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid CreateEscalation")
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "missing", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "r"}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing CreateEscalation")
	}
	if _, err := escSvc.AcceptEscalation(ctx, alice, "", false, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid AcceptEscalation")
	}
	if _, err := escSvc.AcceptEscalation(ctx, noPerm, escRB.EscalationID, false, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth AcceptEscalation")
	}
	if _, err := escSvc.AcceptEscalation(ctx, bob, "missing", false, "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing AcceptEscalation")
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, alice, "", EscalationRequested, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid DeclineOrReturnEscalation")
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, noPerm, escRB.EscalationID, EscalationDeclined, "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth DeclineOrReturnEscalation")
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, bob, "missing", EscalationDeclined, "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing DeclineOrReturnEscalation")
	}
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, "", "", "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid HandoffToInvestigate")
	}
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, "missing", "c1", "", "", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing HandoffToInvestigate")
	}
	if _, _, err := escSvc.SubmitGovernActionRequest(ctx, alice, "", "", "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid SubmitGovernActionRequest")
	}
	if _, _, err := escSvc.SubmitGovernActionRequest(ctx, alice, "missing", "a", "s", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing SubmitGovernActionRequest")
	}
	if _, _, err := escSvc.SubmitGovernActionRequest(ctx, noPerm, escGovRB.EscalationID, "a", "s", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatal("unauth SubmitGovernActionRequest")
	}

	// 2. Atomic Persistence Rollback Verification: point store.path at a directory so persistLocked() fails cleanly!
	prevBulk, _ := bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{{Kind: Incident, ID: "inc-rb"}})
	store.path = t.TempDir()
	if _, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{AlertID: "al-fail", Kind: "alert", DedupKey: "k-f", Severity: "low", Status: "open", SourceRef: "s", SourceVersion: "v1", ObservedAt: now}); err == nil {
		t.Fatal("expected persist failure on IngestAlert")
	}
	if _, ok := store.GetAlert("tenant-a", "prod", "al-fail"); ok {
		t.Fatal("IngestAlert failed to roll back")
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-fail", Title: "F", SourceRef: "s", SourceVersion: "v1"}); err == nil {
		t.Fatal("expected persist failure on CreateIncident")
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{DedupKey: "k-rb", Title: "Dedup Fail", SourceRef: "s", SourceVersion: "v1"}); err == nil {
		t.Fatal("expected persist failure on Dedup")
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-rb", TargetState: IncidentTriaging, Rationale: "fail"}); err == nil {
		t.Fatal("expected persist failure on TransitionIncident")
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-fail", Title: "F", ExpectedResult: "E", SourceKind: "incident", SourceID: "inc-rb", IncidentID: "inc-rb"}); err == nil {
		t.Fatal("expected persist failure on CreateTask")
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-rb", "tsk-dep", "fail"); err == nil {
		t.Fatal("expected persist failure on AddDependency")
	}
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "tsk-rb", TerminalState: TaskCompleted, Outcome: "o", CloseReason: "r"}); err == nil {
		t.Fatal("expected persist failure on CloseTask")
	}
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-fail", Name: "F", BaseView: All, Version: "v1"}); err == nil {
		t.Fatal("expected persist failure on SaveView new")
	}
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: svRB.ViewID, Name: "Upd Fail", BaseView: All, Version: "v2"}); err == nil {
		t.Fatal("expected persist failure on SaveView update")
	}
	if _, err := queueSvc.RevokeView(ctx, alice, svRB.ViewID, "fail"); err == nil {
		t.Fatal("expected persist failure on RevokeView")
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-rb", "fail", true); err == nil {
		t.Fatal("expected persist failure on AcknowledgeStaleness Incident")
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, alice, Task, "tsk-rb", "fail", true); err == nil {
		t.Fatal("expected persist failure on AcknowledgeStaleness Task")
	}
	if _, err := asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Incident, TargetID: "inc-rb", NewOwner: "bob", Rationale: "fail"}); err == nil {
		t.Fatal("expected persist failure on Assign Incident")
	}
	if _, err := asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Task, TargetID: "tsk-rb", NewOwner: "bob", Rationale: "fail"}); err == nil {
		t.Fatal("expected persist failure on Assign Task")
	}
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{Kind: Incident, ObjectID: "inc-rb", ProductOwner: "o", RegisterSource: "s", RegisterVersion: "v1", IdentityStatus: "resolved"}); err == nil {
		t.Fatal("expected persist failure on RegisterCanonicalOwnership")
	}
	if _, err := slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{PolicyID: "pol-fail", Version: "v1", PolicySource: "s", CalendarSource: "c", Timezone: "UTC", TargetSeconds: 10}); err == nil {
		t.Fatal("expected persist failure on RegisterPolicy")
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-rb", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "fail"}); err == nil {
		t.Fatal("expected persist failure on CreateEscalation")
	}
	if _, err := escSvc.AcceptEscalation(ctx, bob, escRB.EscalationID, true, "fail"); err == nil {
		t.Fatal("expected persist failure on AcceptEscalation")
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, bob, escRB.EscalationID, EscalationDeclined, "fail"); err == nil {
		t.Fatal("expected persist failure on DeclineOrReturnEscalation")
	}
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, escInvRB.EscalationID, "case-rb", "", "", "fail"); err == nil {
		t.Fatal("expected persist failure on HandoffToInvestigate")
	}
	if _, _, err := escSvc.SubmitGovernActionRequest(ctx, alice, escGovRB.EscalationID, "iso", "ws", "fail"); err == nil {
		t.Fatal("expected persist failure on SubmitGovernActionRequest")
	}
	if _, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevBulk.PreviewID, "fail", ""); err == nil {
		t.Fatal("expected persist failure on ExecuteBulkAction")
	}
	// Verify in-memory inc-rb & tsk-rb revisions rolled back cleanly!
	gotInc, _ := store.GetIncident("tenant-a", "prod", "inc-rb")
	if gotInc.State != incRB.Incident.State {
		t.Fatalf("inc-rb did not roll back: got state %s", gotInc.State)
	}
	gotTsk, _ := store.GetTask("tenant-a", "prod", "tsk-rb")
	if gotTsk.State != tskRB.State {
		t.Fatalf("tsk-rb did not roll back: got state %s", gotTsk.State)
	}
	_ = tskDep
}

func TestCommandSelfAuditHardeningSLABreachFollowUpAndStaleTaskGuards(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryCommandStore()
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("bob", "tenant-a", "prod", fullCmdPerms()...)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}

	owner, _ := NewCanonicalCommandOwner(store, auth, casePort)
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	ownSvc, _ := NewOwnershipService(store, pol)
	slaSvc, _ := NewSLAService(store, pol)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	tskSvc, _ := NewTaskService(store, pol)
	bulkSvc, _ := NewBulkService(store, auth, pol, nil)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	now := time.Now().UTC()

	// 1. RegisterCanonicalOwnership rejects missing Incident/Task!
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{
		Kind: Incident, ObjectID: "missing-inc", ProductOwner: "o", RegisterSource: "s", RegisterVersion: "v1", IdentityStatus: "resolved",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing Incident canonical ownership must fail, got %v", err)
	}
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{
		Kind: Task, ObjectID: "missing-tsk", ProductOwner: "o", RegisterSource: "s", RegisterVersion: "v1", IdentityStatus: "resolved",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing Task canonical ownership must fail, got %v", err)
	}

	// 2. CreateTask validates alert & incident SourceID even without IncidentID!
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		Title: "Bad Alert Ref", ExpectedResult: "E", SourceKind: "alert", SourceID: "missing-alrt",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing alert source on CreateTask must fail, got %v", err)
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		Title: "Bad Inc Ref", ExpectedResult: "E", SourceKind: "incident", SourceID: "missing-inc",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing incident source on CreateTask must fail, got %v", err)
	}

	// 3. SLAService.CreateBreachFollowUp on breached Incident & Task (and blocked on healthy!).
	_, _ = incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-sla", Title: "SLA Incident", SourceRef: "cmd", SourceVersion: "v1"})
	_, _ = tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-sla", Title: "SLA Task", ExpectedResult: "Verify", SourceKind: "incident", SourceID: "inc-sla"})
	_, _ = slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "pol-short", Version: "v1", PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 60, AtRiskThresholdSeconds: 20, ApproachingSeconds: 40, PauseAllowed: true, Applicable: true,
	})
	_ = slaSvc.AttachPolicy(ctx, alice, Incident, "inc-sla", "pol-short", "attach")
	_ = slaSvc.AttachPolicy(ctx, alice, Task, "tsk-sla", "pol-short", "attach")
	// Healthy SLA must reject CreateBreachFollowUp!
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-sla", "bob", "too early"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("healthy SLA must reject CreateBreachFollowUp, got %v", err)
	}
	// Advance SLA clock past target -> breached -> CreateBreachFollowUp creates Task + Escalation!
	slaSvc.now = func() time.Time { return now.Add(2 * time.Minute) }
	fuInc, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-sla", "bob", "sla breached")
	if err != nil || fuInc.SLAState != "breached" || fuInc.Task.SourceKind != "sla" || fuInc.Escalation.Type != EscalationHierarchical {
		t.Fatalf("CreateBreachFollowUp Incident: %+v err=%v", fuInc, err)
	}
	fuTsk, err := slaSvc.CreateBreachFollowUp(ctx, alice, Task, "tsk-sla", "bob", "task sla breached")
	if err != nil || fuTsk.SLAState != "breached" {
		t.Fatalf("CreateBreachFollowUp Task: %+v err=%v", fuTsk, err)
	}
	// Zero-match search sets State == "no-authorized-items".
	if qr, err := queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{SearchQuery: "zzz-no-match"}); err != nil || qr.Result.State != "no-authorized-items" {
		t.Fatalf("zero-match search must set no-authorized-items, got %+v err=%v", qr, err)
	}

	// 4. BulkService stale Task exclusion on Preview + stale Task failure on Execute!
	staleFresh := SourceFreshness{
		Source: "cmd", ObservedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}
	prevFresh, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{{Kind: Task, ID: "tsk-sla"}})
	if err != nil || len(prevFresh.Included) != 1 {
		t.Fatalf("Preview fresh task: %+v err=%v", prevFresh, err)
	}
	// Task becomes stale between Preview and Execute -> Execute fails closed on stale-source!
	_ = incSvc.UpdateSourceFreshness(ctx, alice, Task, "tsk-sla", staleFresh, "stale")
	bjStale, err := bulkSvc.ExecuteBulkAction(ctx, alice, prevFresh.PreviewID, "stale task exec", "")
	if err != nil || bjStale.State != "failed" || bjStale.Results[0].Reason != "stale-source" {
		t.Fatalf("stale Task must fail ExecuteBulkAction, got %+v err=%v", bjStale, err)
	}
	// Preview on already-stale Task excludes it immediately!
	prevStale, err := bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{{Kind: Task, ID: "tsk-sla"}})
	if err != nil || len(prevStale.Included) != 0 || len(prevStale.Excluded) != 1 || prevStale.Excluded[0].Reason != "stale-source" {
		t.Fatalf("stale Task must be excluded on Preview, got %+v err=%v", prevStale, err)
	}

	// 5. Escalation: double handoff rejected; AcceptEscalation(takeOwnership) blocked after Incident closed!
	escInv, _ := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-sla", Type: EscalationInvestigate, TargetRecipientRef: "bob", Rationale: "inv"})
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, escInv.EscalationID, "case-1", "", "", "first"); err != nil {
		t.Fatalf("first HandoffToInvestigate: %v", err)
	}
	if _, _, err := escSvc.HandoffToInvestigate(ctx, alice, escInv.EscalationID, "case-1", "", "", "second"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double HandoffToInvestigate must fail ErrCommandConflict, got %v", err)
	}
	escOpen, _ := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-sla", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "esc"})
	_, _ = incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-sla", TargetState: IncidentClosed, Rationale: "closed"})
	if _, err := escSvc.AcceptEscalation(ctx, bob, escOpen.EscalationID, true, "closed incident"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("AcceptEscalation(takeOwnership) on closed Incident must fail, got %v", err)
	}
	// Rollback check on CreateBreachFollowUp.
	_, _ = incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-sla", TargetState: IncidentReopened, Rationale: "reopen"})
	store.path = t.TempDir()
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-sla", "bob", "persist fail"); err == nil {
		t.Fatal("expected persist failure on CreateBreachFollowUp")
	}
}
