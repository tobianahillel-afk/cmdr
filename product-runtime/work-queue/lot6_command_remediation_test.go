package workqueue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubSourceRefreshPort struct {
	mu          sync.Mutex
	failErr     error
	unconfirmed bool
	requests    []SourceRefreshRequest
}

func (p *stubSourceRefreshPort) RequestRefresh(_ context.Context, _ CommandCallerContext, req SourceRefreshRequest) (SourceRefreshReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.failErr != nil {
		return SourceRefreshReceipt{Status: "unavailable"}, p.failErr
	}
	if p.unconfirmed {
		return SourceRefreshReceipt{Status: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false}, nil
	}
	return SourceRefreshReceipt{
		ReceiptID:                   fmt.Sprintf("ref-rcpt-%d", len(p.requests)),
		Status:                      "transmitted",
		AuthoritativeOwnerConfirmed: true,
		TransmittedAt:               time.Now().UTC(),
	}, nil
}

type stubSourceContestPort struct {
	mu            sync.Mutex
	failErr       error
	forgedMutated bool
	unconfirmed   bool
	requests      []SourceContestRequest
}

func (p *stubSourceContestPort) SubmitSourceContest(_ context.Context, _ CommandCallerContext, req SourceContestRequest) (SourceContestReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.failErr != nil {
		return SourceContestReceipt{Status: "unavailable"}, p.failErr
	}
	if p.unconfirmed {
		return SourceContestReceipt{Status: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false}, nil
	}
	return SourceContestReceipt{
		ReceiptID:                   fmt.Sprintf("cnt-rcpt-%d", len(p.requests)),
		Status:                      "transmitted",
		AuthoritativeOwnerConfirmed: true,
		SourceMutated:               p.forgedMutated,
		TransmittedAt:               time.Now().UTC(),
	}, nil
}

type stubNotificationPort struct {
	mu          sync.Mutex
	failErr     error
	unconfirmed bool
	requests    []NotificationDeliveryRequest
}

func (p *stubNotificationPort) DeliverNotification(_ context.Context, _ CommandCallerContext, req NotificationDeliveryRequest) (NotificationDeliveryReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.failErr != nil {
		return NotificationDeliveryReceipt{Status: "failed"}, p.failErr
	}
	if p.unconfirmed {
		return NotificationDeliveryReceipt{Status: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false}, nil
	}
	return NotificationDeliveryReceipt{
		DeliveryReceiptID:           fmt.Sprintf("notif-rcpt-%d", len(p.requests)),
		Status:                      "delivered",
		AuthoritativeOwnerConfirmed: true,
		DeliveredAt:                 time.Now().UTC(),
	}, nil
}

type lot6Fixture struct {
	storePath string
	store     *FileCommandStore
	pol       *stubCmdPolicy
	auth      *stubCmdAuth
	idRes     *stubCmdIdentityResolver
	govRes    *stubGovernResultOwner
	casePort  *stubCasePort
	govPort   *stubGovernPort
	expPort   *stubExportPort
	refPort   *stubSourceRefreshPort
	cntPort   *stubSourceContestPort
	notPort   *stubNotificationPort
	owner     *CanonicalCommandOwner
	queueSvc  *CommandQueueService
	asgnSvc   *AssignmentService
	ownSvc    *OwnershipService
	prioSvc   *PriorityService
	slaSvc    *SLAService
	incSvc    *IncidentService
	tskSvc    *TaskService
	bulkSvc   *BulkService
	escSvc    *EscalationService
}

func newLot6Fixture(t *testing.T) *lot6Fixture {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "lot6-command.json")
	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore: %v", err)
	}
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("owner-svc", "tenant-a", "prod", fullCmdPerms()...)
	grantAllOwnerDomains(auth, "owner-svc", "tenant-a", "prod")
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("bob", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("coord-min", "tenant-a", "prod",
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage,
	)

	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	idRes.SetPrincipal(ResolvedCommandPrincipal{
		PrincipalRef: "owner-svc", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	})
	idRes.SetPrincipal(ResolvedCommandPrincipal{
		PrincipalRef: "coord-min", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	})
	govRes := newStubGovernResultOwner(auth)
	casePort := &stubCasePort{}
	govPort := &stubGovernPort{}
	expPort := &stubExportPort{}
	refPort := &stubSourceRefreshPort{}
	cntPort := &stubSourceContestPort{}
	notPort := &stubNotificationPort{}

	owner, err := NewCanonicalCommandOwner(store, auth, casePort)
	if err != nil {
		t.Fatalf("NewCanonicalCommandOwner: %v", err)
	}
	queueSvc, _ := NewCommandQueueService(store, owner, pol)
	queueSvc.WithAuthorizer(owner).WithSourceRefreshPort(refPort)
	asgnSvc, _ := NewAssignmentService(store, pol)
	asgnSvc.WithAuthorizer(owner).WithIdentityResolver(idRes)
	ownSvc, _ := NewOwnershipService(store, pol)
	ownSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	prioSvc, _ := NewPriorityService(store, pol)
	prioSvc.WithAuthorizer(owner).WithSourceContestPort(cntPort)
	slaSvc, _ := NewSLAService(store, pol)
	slaSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes).WithNotificationPort(notPort)
	incSvc, _ := NewIncidentService(store, pol, casePort, govPort)
	incSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithGovernResultOwner(govRes)
	tskSvc, _ := NewTaskService(store, pol)
	tskSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes).WithGovernResultOwner(govRes)
	bulkSvc, _ := NewBulkService(store, owner, pol, expPort)
	bulkSvc.WithIdentityResolver(idRes)
	escSvc, _ := NewEscalationService(store, pol, casePort, govPort)
	escSvc.WithAuthorizer(owner).WithIdentityResolver(idRes).WithNotificationPort(notPort)

	return &lot6Fixture{
		storePath: storePath, store: store, pol: pol, auth: auth, idRes: idRes, govRes: govRes,
		casePort: casePort, govPort: govPort, expPort: expPort, refPort: refPort, cntPort: cntPort, notPort: notPort,
		owner: owner, queueSvc: queueSvc, asgnSvc: asgnSvc, ownSvc: ownSvc, prioSvc: prioSvc,
		slaSvc: slaSvc, incSvc: incSvc, tskSvc: tskSvc, bulkSvc: bulkSvc, escSvc: escSvc,
	}
}

func TestLot6_CMD01_LiveAuthRevocationAndOwnerPrivilegeSeparation(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvcCaller := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)

	// 1. Regular user (alice) has full user RBAC perms but NO owner-service domains -> blocked on ALL owner-service ops!
	if _, err := f.incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{
		AlertID: "al-u1", Kind: "alert", DedupKey: "dk-1", Severity: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	}); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01: user without alert producer domain must be rejected, got %v", err)
	}
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-user-fresh", Title: "Forged Freshness", SourceRef: "cmd", SourceVersion: "v1",
		SourceFreshness: freshOwnerSource(now, "edr"),
	}); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01/CMD-06: user publishing SourceFreshness on Incident create must fail, got %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-user-fresh", Title: "Forged Task Freshness", ExpectedResult: "Done", SourceKind: "standalone",
		SourceFreshness: freshOwnerSource(now, "cmd"),
	}); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01/CMD-06: user publishing SourceFreshness on Task create must fail, got %v", err)
	}
	if _, err := f.slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{
		PolicyID: "pol-u", Version: "v1", PolicySource: "sla", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 600, AtRiskThresholdSeconds: 60, ApproachingSeconds: 120, Applicable: true,
	}); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01/CMD-08: user without SLA owner domain must fail RegisterPolicy, got %v", err)
	}

	// Owner service succeeds on privileged ops!
	if _, err := f.incSvc.IngestAlertOrSignal(ctx, ownerSvcCaller, IngestAlertRequest{
		AlertID: "al-o1", Kind: "alert", DedupKey: "dk-1", Severity: "critical", Confidence: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	}); err != nil {
		t.Fatalf("owner-svc IngestAlertOrSignal: %v", err)
	}
	incRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvcCaller, CreateIncidentRequest{
		IncidentID: "inc-o1", DedupKey: "dk-1", Title: "Owner Seeded Incident", AlertIDs: []string{"al-o1"},
		SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("owner-svc CreateIncident: %v", err)
	}
	if _, err := f.ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-o1", ProductOwner: "po-1", RegisterSource: "cmdb", RegisterVersion: "v1", IdentityStatus: "resolved",
	}); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01: user without ownership register domain must fail RegisterCanonicalOwnership, got %v", err)
	}
	if err := f.incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-o1", liveTargetRev(f.incSvc.store, alice, Incident, "inc-o1"), *freshOwnerSource(now, "edr"), "spoof"); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("CMD-01/CMD-06: user without freshness publisher domain must fail UpdateSourceFreshness, got %v", err)
	}

	// 2. Live revocation beats stale CommandCallerContext.Permissions across ALL Command services!
	f.auth.RevokePerm("alice", "tenant-a", "prod", PermIncidentManage)
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: "inc-o1", ExpectedRevision: incRes.Incident.Revision, TargetState: IncidentTriaged, Rationale: "stale ctx",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: stale caller ctx with revoked PermIncidentManage must fail TransitionIncident, got %v", err)
	}
	f.auth.Grant("alice", "tenant-a", "prod", PermIncidentManage)

	// Live scope revocation beats stale AuthorizedTenants/AuthorizedEnvironments!
	f.auth.RevokeScope("alice", "tenant-a", "prod")
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-o1", ExpectedRevision: incRes.Incident.Revision, NewOwner: "bob", Rationale: "revoked scope",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked scope must block Assign, got %v", err)
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, "inc-o1"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked scope must block PreparePriorityManagementNavigationWithContext, got %v", err)
	}
	if _, err := f.queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked scope must block QueryWorkQueue, got %v", err)
	}
	f.auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)

	// Live object revocation blocks mutations & navigation on that specific Incident!
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), "inc-o1")
	if _, err := f.prioSvc.UpdateCommandFactors(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Incident, ObjectID: "inc-o1", ExpectedRevision: incRes.Incident.Revision, Priority: "p0", Rationale: "revoked obj",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked object must block UpdateCommandFactors, got %v", err)
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, "inc-o1"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked object must block PreparePriorityManagementNavigationWithContext, got %v", err)
	}
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: "inc-o1", ExpectedRevision: incRes.Incident.Revision, TargetState: IncidentTriaged, Rationale: "revoked obj",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: revoked object must block TransitionIncident, got %v", err)
	}
	// Nil authorizer fails closed!
	unwiredAsgn, _ := NewAssignmentService(f.store, f.pol)
	if _, err := unwiredAsgn.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-o1", ExpectedRevision: incRes.Incident.Revision, NewOwner: "bob", Rationale: "nil auth",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-01: nil authorizer must fail closed, got %v", err)
	}
}

func TestLot6_CMD02_UnifiedProjectionMaskingAndZeroSLAOracle(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	coordMin := makeCmdCaller("coord-min", "tenant-a", "prod", DeploymentInternal)
	coordMin.Permissions = []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage}

	// Seed Alert + Incident + SLA policy + Linked Case + Linked Govern Result via owner-svc!
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-secret", Kind: "alert", DedupKey: "dk-mask", Severity: "critical", Confidence: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	f.govRes.Register(AuthorizedGovernResult{ID: "gr-secret", Tenant: "tenant-a", Environment: "prod", SourceRef: "govern", SourceVersion: "v1"})
	incSeed, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-mask", DedupKey: "dk-mask", Title: "Masked Incident", Priority: "p1", Urgency: "high", Impact: "high",
		AlertIDs: []string{"al-secret"}, SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("seed inc-mask: %v", err)
	}
	_, _ = f.incSvc.OpenOrLinkInvestigateCase(ctx, ownerSvc, "inc-mask", "", "Secret Case", "Obj", "link case")
	_ = f.incSvc.LinkGovernResultRef(ctx, ownerSvc, "inc-mask", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-mask"), "gr-secret", "link result")
	_, _ = f.slaSvc.RegisterPolicy(ctx, ownerSvc, SLAPolicyRecord{
		PolicyID: "pol-risk", Version: "v1", PolicySource: "sla-eng", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 60, AtRiskThresholdSeconds: 30, ApproachingSeconds: 45, PauseAllowed: true, Applicable: true,
	})
	_ = f.slaSvc.AttachPolicy(ctx, ownerSvc, Incident, "inc-mask", liveTargetRev(f.slaSvc.store, ownerSvc, Incident, "inc-mask"), "pol-risk", "attach risk")
	// Backdate CreatedAt by 45s so SLA is at-risk (remaining = 15s <= 30s)!
	f.store.mu.Lock()
	rec := f.store.incidents[cmdScopedKey{"tenant-a", "prod", "inc-mask"}]
	rec.CreatedAt = now.Add(-45 * time.Second)
	f.store.incidents[cmdScopedKey{"tenant-a", "prod", "inc-mask"}] = rec
	_ = f.store.persistLocked()
	f.store.mu.Unlock()

	// 1. UpdateCommandFactorsWithRevision by coordMin MUST mask Severity, Confidence & SLARisk!
	cur, _ := f.store.GetIncident("tenant-a", "prod", "inc-mask")
	factors, newRev, err := f.prioSvc.UpdateCommandFactorsWithRevision(ctx, coordMin, UpdateCommandFactorsRequest{
		Kind: Incident, ObjectID: "inc-mask", ExpectedRevision: cur.Revision, Priority: "p0", Rationale: "escalate",
	})
	if err != nil || newRev != cur.Revision+1 {
		t.Fatalf("UpdateCommandFactorsWithRevision: rev=%d err=%v", newRev, err)
	}
	if factors.Priority == nil || factors.Priority.Value != "p0" || factors.Severity != nil || factors.Confidence != nil || factors.SLARisk != nil {
		t.Fatalf("CMD-02: mutation response leaked protected factors to coordMin: %+v", factors)
	}

	// 2. TransitionIncident by coordMin MUST mask AlertIDs, LinkedCaseIDs, LinkedResultIDs, SLAPolicyID, Severity, Confidence, SLARisk!
	trInc, err := f.incSvc.TransitionIncident(ctx, coordMin, TransitionIncidentRequest{
		IncidentID: "inc-mask", ExpectedRevision: newRev, TargetState: IncidentTriaged, Rationale: "triage",
	})
	if err != nil {
		t.Fatalf("TransitionIncident coordMin: %v", err)
	}
	if len(trInc.AlertIDs) != 0 || len(trInc.LinkedCaseIDs) != 0 || len(trInc.LinkedResultIDs) != 0 ||
		trInc.SLAPolicyID != "" || trInc.SLAPolicyVersion != "" ||
		trInc.Factors.Severity != nil || trInc.Factors.Confidence != nil || trInc.Factors.SLARisk != nil {
		t.Fatalf("CMD-02: TransitionIncident leaked protected fields to coordMin: %+v", trInc)
	}

	// 3. Deduplication by coordMin returns masked Incident; revoking object hides Incident on dedup (zero oracle)!
	dedupRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, coordMin, CreateIncidentRequest{
		DedupKey: "dk-mask", Title: "Dup attempt", SourceRef: "cmd", SourceVersion: "v1",
	})
	if err != nil || !dedupRes.Deduplicated {
		t.Fatalf("CreateOrDeduplicateIncident coordMin dedup: %+v err=%v", dedupRes, err)
	}
	if len(dedupRes.Incident.AlertIDs) != 0 || len(dedupRes.Incident.LinkedCaseIDs) != 0 || dedupRes.Incident.SLAPolicyID != "" {
		t.Fatalf("CMD-02: dedup leaked protected fields to coordMin: %+v", dedupRes.Incident)
	}
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), "inc-mask")
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, coordMin, CreateIncidentRequest{
		DedupKey: "dk-mask", Title: "Dup revoked", SourceRef: "cmd", SourceVersion: "v1",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-02: dedup on revoked Incident must deny instead of leaking object, got %v", err)
	}
	delete(f.owner.revoked, cmdRevocationKey{"tenant-a", "prod", string(Incident), "inc-mask"})

	// 4. Work Queue View=SLARisk MUST NOT act as an SLA oracle for coordMin (without PermSettingsTenantRead)!
	wqAuth, err := f.queueSvc.QueryWorkQueue(ctx, ownerSvc, QueryWorkQueueRequest{ViewKey: string(SLARisk)})
	if err != nil || len(wqAuth.Result.Rows) != 1 || wqAuth.Result.Rows[0].ID != "inc-mask" {
		t.Fatalf("CMD-02: authorized ownerSvc should see inc-mask in SLARisk view, got %+v err=%v", wqAuth.Result, err)
	}
	wqNoSLA, err := f.queueSvc.QueryWorkQueue(ctx, coordMin, QueryWorkQueueRequest{ViewKey: string(SLARisk)})
	if err != nil || len(wqNoSLA.Result.Rows) != 0 || wqNoSLA.Result.State != "partial-sources" {
		t.Fatalf("CMD-02: unauthorized coordMin must see 0 rows and partial-sources (zero SLA oracle!), got rows=%d state=%q err=%v", len(wqNoSLA.Result.Rows), wqNoSLA.Result.State, err)
	}

	// 5. Task mutation responses also mask SLA & Govern Result & unauthorized Incident/Alert refs!
	tsk, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-mask", Title: "Mask Task", ExpectedResult: "Done", SourceKind: "result", SourceID: "gr-secret",
		SourceFreshness: freshOwnerSource(now, "cmd"),
	})
	if err != nil {
		t.Fatalf("CreateTask result: %v", err)
	}
	_ = f.slaSvc.AttachPolicy(ctx, ownerSvc, Task, "tsk-mask", liveTargetRev(f.slaSvc.store, ownerSvc, Task, "tsk-mask"), "pol-risk", "attach")
	tskCur, _ := f.store.GetTask("tenant-a", "prod", "tsk-mask")
	trTask, err := f.tskSvc.TransitionTask(ctx, coordMin, "tsk-mask", tskCur.Revision, TaskInProgress, "", "work")
	if err != nil {
		t.Fatalf("TransitionTask coordMin: %v", err)
	}
	if trTask.ResultID != "" || trTask.SourceID != "" || trTask.SLAPolicyID != "" || trTask.Factors.SLARisk != nil {
		t.Fatalf("CMD-02: TransitionTask leaked Result/SLA to coordMin: %+v", trTask)
	}
	_ = incSeed
	_ = tsk
}

func TestLot6_CMD04_TransactionalOutboxIdempotencyAndReconciliation(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	_, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-ob", Title: "Outbox Incident", SourceRef: "cmd", SourceVersion: "v1",
		SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("seed inc-ob: %v", err)
	}

	// 1. Failure BEFORE external send (Phase-1 persistence fails -> 0 external calls made!).
	f.store.maxWriteBytes = 16
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-ob", "", "Case Fail", "Obj", "pre-send fail"); err == nil {
		t.Fatal("CMD-04: Phase-1 persist failure must fail before calling CasePort")
	}
	if f.casePort.nextNum != 0 {
		t.Fatalf("CMD-04: external CasePort was called despite Phase-1 persist failure: nextNum=%d", f.casePort.nextNum)
	}
	f.store.maxWriteBytes = 0

	// 2. Failure DURING external send (lost response / outage) -> durable outbox records unavailable, retry reuses same OutboxID/IdempotencyKey!
	f.casePort.failNext = true
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-ob", "", "Retry Case", "Obj", "first attempt"); err == nil {
		t.Fatal("expected external failure")
	}
	obs := f.store.ListOutbox("tenant-a", "prod")
	if len(obs) != 1 || obs[0].State != "pending" || obs[0].Attempts != 1 || obs[0].LastError == "" {
		t.Fatalf("CMD-04: expected 1 retryable pending outbox with error after external error, got %+v", obs)
	}
	f.casePort.failNext = false
	res1, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-ob", "", "Retry Case", "Obj", "retry attempt")
	if err != nil || res1.OutboxID != obs[0].OutboxID {
		t.Fatalf("CMD-04: retry must reuse same OutboxID %q, got %+v err=%v", obs[0].OutboxID, res1, err)
	}
	// Repeating exact same idempotent request returns reconciled result WITHOUT creating a second Case!
	res2, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-ob", "", "Retry Case", "Obj", "duplicate retry")
	if err != nil || res2.CaseID != res1.CaseID || f.casePort.nextNum != 1 {
		t.Fatalf("CMD-04: duplicate retry must not create second Case: res2=%+v nextNum=%d err=%v", res2, f.casePort.nextNum, err)
	}

	// 3. Simulated crash / Phase-3 commit failure leaving "dispatched" outbox on disk -> restart -> ReconcileOutboxEntry completes link!
	escGov, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-ob", Type: EscalationGovern, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "gov",
	})
	if err != nil {
		t.Fatalf("CreateEscalation gov: %v", err)
	}
	// Seed a "dispatched" investigate-case-handoff outbox + "dispatched" govern-action-request outbox directly on disk, then reload!
	f.store.mu.Lock()
	f.store.outbox[cmdScopedKey{"tenant-a", "prod", "ob-crash-case"}] = CommandOutboxRecord{
		OutboxID: "ob-crash-case", IdempotencyKey: "idem-crash-case", Kind: "investigate-case-handoff",
		TenantRef: "tenant-a", EnvironmentRef: "prod", TargetKind: string(Incident), TargetID: "inc-ob",
		ActorRef: "alice", PayloadDigest: computeCanonicalDigest("crash-case"), State: "dispatched",
		ExternalRef: "case-external-99", Attempts: 1, CreatedAt: now, UpdatedAt: now,
	}
	f.store.outbox[cmdScopedKey{"tenant-a", "prod", "ob-crash-gov"}] = CommandOutboxRecord{
		OutboxID: "ob-crash-gov", IdempotencyKey: "idem-crash-gov", Kind: "govern-action-request",
		TenantRef: "tenant-a", EnvironmentRef: "prod", TargetKind: string(Incident), TargetID: "inc-ob",
		EscalationID: escGov.EscalationID, ActorRef: "bob", PayloadDigest: computeCanonicalDigest("crash-gov"),
		State: "dispatched", ExternalRef: "gov-external-77", Attempts: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := f.store.persistLocked(); err != nil {
		f.store.mu.Unlock()
		t.Fatalf("persist crash outbox: %v", err)
	}
	f.store.mu.Unlock()

	reloadedStore, err := NewFileCommandStore(f.storePath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	// Seed authoritative Investigate Case so live revalidation on ReconcileOutboxEntry passes!
	f.casePort.mu.Lock()
	if f.casePort.cases == nil {
		f.casePort.cases = make(map[string]*LinkedCaseSummary)
	}
	f.casePort.cases["case-external-99"] = &LinkedCaseSummary{CaseID: "case-external-99", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"}
	f.casePort.mu.Unlock()
	reloadedIncSvc, _ := NewIncidentService(reloadedStore, f.pol, f.casePort, f.govPort)
	reloadedIncSvc.WithAuthorizer(f.owner).WithOwnerServiceAuthorizer(f.auth).WithGovernResultOwner(f.govRes)
	recCaseOB, err := reloadedIncSvc.ReconcileOutboxEntry(ctx, alice, "ob-crash-case")
	if err != nil || recCaseOB.State != "reconciled" {
		t.Fatalf("CMD-04 ReconcileOutboxEntry case: %+v err=%v", recCaseOB, err)
	}
	// Idempotent second reconcile succeeds cleanly.
	if recAgain, err := reloadedIncSvc.ReconcileOutboxEntry(ctx, alice, "ob-crash-case"); err != nil || recAgain.State != "reconciled" {
		t.Fatalf("CMD-04 idempotent ReconcileOutboxEntry: %+v err=%v", recAgain, err)
	}
	recGovOB, err := reloadedIncSvc.ReconcileOutboxEntry(ctx, bob, "ob-crash-gov")
	if err != nil || recGovOB.State != "reconciled" {
		t.Fatalf("CMD-04 ReconcileOutboxEntry gov: %+v err=%v", recGovOB, err)
	}
	incAfter, _ := reloadedStore.GetIncident("tenant-a", "prod", "inc-ob")
	if !cmdHasScope(incAfter.LinkedCaseIDs, "case-external-99") {
		t.Fatalf("CMD-04: reconciled case missing on Incident: %+v", incAfter.LinkedCaseIDs)
	}
	escAfter, _ := reloadedStore.GetEscalation("tenant-a", "prod", escGov.EscalationID)
	if escAfter.GovernActionReqID != "gov-external-77" {
		t.Fatalf("CMD-04: reconciled GovernActionReqID missing on Escalation: %+v", escAfter)
	}
	if _, ok := reloadedStore.GetOutbox("tenant-a", "prod", "ob-crash-case"); !ok {
		t.Fatal("expected GetOutbox to find reconciled entry")
	}
	// Negative ReconcileOutboxEntry checks.
	if _, err := reloadedIncSvc.ReconcileOutboxEntry(ctx, alice, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("expected invalid input, got %v", err)
	}
	if _, err := reloadedIncSvc.ReconcileOutboxEntry(ctx, alice, "ob-missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	// Govern submit failure + retry idempotency on IncidentService.SubmitActionRequest.
	f.govPort.failNext = true
	if _, err := reloadedIncSvc.SubmitActionRequest(ctx, alice, "inc-ob", "block-ip", "198.51.100.1", "first gov"); err == nil {
		t.Fatal("expected govern failure")
	}
	f.govPort.failNext = false
	gr1, err := reloadedIncSvc.SubmitActionRequest(ctx, alice, "inc-ob", "block-ip", "198.51.100.1", "retry gov")
	if err != nil || !gr1.AuthoritativeOwnerConfirmed {
		t.Fatalf("retry SubmitActionRequest: %+v err=%v", gr1, err)
	}
	gr2, err := reloadedIncSvc.SubmitActionRequest(ctx, alice, "inc-ob", "block-ip", "198.51.100.1", "dup gov")
	if err != nil || gr2.ActionRequestID != gr1.ActionRequestID || len(f.govPort.submitted) != 1 {
		t.Fatalf("CMD-04: duplicate SubmitActionRequest must return same ID: gr2=%+v submitted=%d err=%v", gr2, len(f.govPort.submitted), err)
	}
}

func TestLot6_CMD05_BulkCrashRecoveryCheckpointsAndStrictRetryBinding(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	for _, id := range []string{"inc-b1", "inc-b2", "inc-b3"} {
		if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
			IncidentID: id, Title: "Bulk " + id, SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	// 1. Durable BulkPreview survives restart!
	prev, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{
		{Kind: Incident, ID: "inc-b1"}, {Kind: Incident, ID: "inc-b2"}, {Kind: Incident, ID: "inc-b3"},
	})
	if err != nil || len(prev.Included) != 3 {
		t.Fatalf("PreviewBulkAction: %+v err=%v", prev, err)
	}
	reloadedStore, err := NewFileCommandStore(f.storePath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	reloadedOwner, _ := NewCanonicalCommandOwner(reloadedStore, f.auth, f.casePort)
	reloadedBulk, _ := NewBulkService(reloadedStore, reloadedOwner, f.pol, f.expPort)
	reloadedBulk.WithIdentityResolver(f.idRes)

	// 2. Simulate crash mid-batch: job persisted as "executing" with inc-b1 succeeded, inc-b2 pending, inc-b3 pending!
	tDone := now
	reloadedStore.mu.Lock()
	reloadedStore.bulkJobs[cmdScopedKey{"tenant-a", "prod", "bjob-crashed"}] = BulkJobRecord{
		JobID: "bjob-crashed", PreviewID: prev.PreviewID, TenantRef: "tenant-a", EnvironmentRef: "prod",
		ActorRef: "alice", Action: string(BulkUpdatePriority), Value: "p0", ParamDigest: prev.ParamDigest,
		Rationale: "crash simulation", State: "executing", ExecutedAt: now,
		Results: []BulkItemResult{
			{Kind: Incident, ID: "inc-b1", Status: "succeeded", BeforeRev: 1, AfterRev: 2, ProcessedAt: &tDone},
			{Kind: Incident, ID: "inc-b2", Status: "pending", BeforeRev: 1},
			{Kind: Incident, ID: "inc-b3", Status: "pending", BeforeRev: 1},
		},
	}
	_ = reloadedStore.persistLocked()
	reloadedStore.mu.Unlock()

	// Non-owner cannot recover (uniform ErrCommandNotFound anti-oracle); owner recovers cleanly!
	if _, err := reloadedBulk.RecoverInterruptedBulkJob(ctx, bob, "bjob-crashed", "hijack"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CMD-05: non-owner RecoverInterruptedBulkJob must fail uniformly with ErrCommandNotFound, got %v", err)
	}
	recJob, err := reloadedBulk.RecoverInterruptedBulkJob(ctx, alice, "bjob-crashed", "process crashed after item 1")
	if err != nil || recJob.State != "partial-success" || recJob.Results[1].Status != "interrupted" || recJob.Results[2].Status != "interrupted" {
		t.Fatalf("CMD-05 RecoverInterruptedBulkJob: %+v err=%v", recJob, err)
	}
	// Idempotent recover on already-recovered job returns cleanly.
	if recAgain, err := reloadedBulk.RecoverInterruptedBulkJob(ctx, alice, "bjob-crashed", "again"); err != nil || recAgain.State != "partial-success" {
		t.Fatalf("CMD-05 idempotent recover: %+v err=%v", recAgain, err)
	}

	// 3. Strict retry binding: mismatched action or value MUST be rejected with ErrCommandConflict!
	if _, err := reloadedBulk.PreviewRetryFailedItems(ctx, alice, "bjob-crashed", BulkAssign, "bob"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-05: mismatched retry action must conflict, got %v", err)
	}
	if _, err := reloadedBulk.PreviewRetryFailedItems(ctx, alice, "bjob-crashed", BulkUpdatePriority, "p3"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-05: mismatched retry value must conflict, got %v", err)
	}
	if _, err := reloadedBulk.PreviewRetryFailedItems(ctx, bob, "bjob-crashed", BulkUpdatePriority, "p0"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CMD-05: wrong actor retry preview must fail uniformly with ErrCommandNotFound, got %v", err)
	}
	// Valid retry preview selects ONLY inc-b2 and inc-b3 (NOT already-succeeded inc-b1)!
	retryPrev, err := reloadedBulk.PreviewRetryFailedItems(ctx, alice, "bjob-crashed", BulkUpdatePriority, "p0")
	if err != nil || len(retryPrev.Included) != 2 || retryPrev.RetryOfJobID != "bjob-crashed" {
		t.Fatalf("CMD-05 PreviewRetryFailedItems: %+v err=%v", retryPrev, err)
	}
	// Cannot execute retry preview WITHOUT matching retryOfJobID!
	if _, err := reloadedBulk.ExecuteBulkAction(ctx, alice, retryPrev.PreviewID, "wrong retry binding", ""); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-05: executing retry preview without matching retryOfJobID must fail ErrCommandConflict, got %v", err)
	}
	// Execute retry succeeds and checkpoints durable AfterRev for inc-b2 and inc-b3!
	retryJob, err := reloadedBulk.ExecuteBulkAction(ctx, alice, retryPrev.PreviewID, "resume interrupted", "bjob-crashed")
	if err != nil || retryJob.State != "completed" || len(retryJob.Results) != 2 || retryJob.Results[0].AfterRev <= retryJob.Results[0].BeforeRev || retryJob.Results[0].ProcessedAt == nil {
		t.Fatalf("CMD-05 ExecuteBulkAction retry: %+v err=%v", retryJob, err)
	}
	// Second retry preview finds 0 remaining unrecovered items and fails ErrCommandConflict!
	if _, err := reloadedBulk.PreviewRetryFailedItems(ctx, alice, "bjob-crashed", BulkUpdatePriority, "p0"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-05: already-recovered items must not produce a second retry preview, got %v", err)
	}
}

func TestLot6_CMD06_AuthenticFreshnessRefreshAndSourceContest(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	coordMin := makeCmdCaller("coord-min", "tenant-a", "prod", DeploymentInternal)
	coordMin.Permissions = []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage}

	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-f1", Kind: "alert", DedupKey: "dk-f1", Severity: "high", Confidence: "medium", Status: "open", SourceRef: "edr-sensor", SourceVersion: "v1", ObservedAt: now,
	})
	incNoFresh, err := f.incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
		IncidentID: "inc-f1", DedupKey: "dk-f1", Title: "Freshness Test", AlertIDs: []string{"al-f1"}, SourceRef: "cmd", SourceVersion: "v1",
	})
	if err != nil {
		t.Fatalf("CreateIncident without freshness: %v", err)
	}

	// 1. Nil freshness blocks unsafe mutation fail-closed!
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: "inc-f1", ExpectedRevision: incNoFresh.Incident.Revision, TargetState: IncidentTriaged, Rationale: "nil fresh",
	}); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("CMD-06: nil freshness must block unsafe mutation, got %v", err)
	}

	// 2. Future freshness, expired freshness, and old partial freshness are rejected!
	futureSF := &SourceFreshness{Source: "edr-sensor", SourceVersion: "v1", ObservedAt: now.Add(time.Hour).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120}
	if err := f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-f1", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-f1"), *futureSF, "future"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-06: future ObservedAt must be rejected, got %v", err)
	}
	if _, err := checkFreshnessForMutationStrict(futureSF, now); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("CMD-06: future freshness must fail strict check, got %v", err)
	}
	expiredSF := &SourceFreshness{
		Source: "edr-sensor", SourceVersion: "v1", ObservedAt: now.Add(-2 * time.Minute).Format(time.RFC3339Nano),
		ExpiresAt: now.Add(-time.Minute).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	if _, err := checkFreshnessForMutationStrict(expiredSF, now); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("CMD-06: expired ExpiresAt must fail strict check, got %v", err)
	}
	oldPartialSF := &SourceFreshness{
		Source: "edr-sensor", SourceVersion: "v1", ObservedAt: now.Add(-5 * time.Minute).Format(time.RFC3339Nano),
		Health: "partial", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}
	if _, err := checkFreshnessForMutationStrict(oldPartialSF, now); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("CMD-06: old partial freshness must fail strict check, got %v", err)
	}

	// 3. Stale freshness + AcknowledgeStaleness: separate RefreshIntentRecorded from RefreshTransmitted!
	staleSF := SourceFreshness{Source: "edr-sensor", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120}
	if err := f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-f1", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-f1"), staleSF, "stale"); err != nil {
		t.Fatalf("UpdateSourceFreshness stale: %v", err)
	}
	// Nil refresh port -> blocked-no-canonical-owner, RefreshTransmitted == false!
	f.queueSvc.WithSourceRefreshPort(nil)
	ackNoPort, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", liveTargetRev(f.queueSvc.store, alice, Incident, "inc-f1"), "no port", false)
	if err != nil || !ackNoPort.RefreshIntentRecorded || ackNoPort.RefreshTransmitted || ackNoPort.RefreshRequested || ackNoPort.RefreshStatus != "blocked-no-canonical-owner" {
		t.Fatalf("CMD-06 nil refresh port must not claim transmitted: %+v err=%v", ackNoPort, err)
	}
	// Failing refresh port -> unavailable, RefreshTransmitted == false!
	f.refPort.failErr = errors.New("source down")
	f.queueSvc.WithSourceRefreshPort(f.refPort)
	ackFailPort, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", liveTargetRev(f.queueSvc.store, alice, Incident, "inc-f1"), "port failed", false)
	if err != nil || !ackFailPort.RefreshIntentRecorded || ackFailPort.RefreshTransmitted || ackFailPort.RefreshStatus != "unavailable" {
		t.Fatalf("CMD-06 failing refresh port must report unavailable: %+v err=%v", ackFailPort, err)
	}
	// Authoritative refresh port -> transmitted with receipt, freshness STILL stale!
	f.refPort.failErr = nil
	ackOK, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", liveTargetRev(f.queueSvc.store, alice, Incident, "inc-f1"), "refresh ok", false)
	if err != nil || !ackOK.RefreshTransmitted || !ackOK.RefreshRequested || ackOK.RefreshReceiptID == "" || ackOK.FreshnessRemains != "stale" {
		t.Fatalf("CMD-06 authoritative refresh port: %+v err=%v", ackOK, err)
	}

	// 4. ContestSourceFactor: live source perm, targetSource mismatch check, nil/failing/forged/confirmed port!
	if _, err := f.prioSvc.ContestSourceFactor(ctx, coordMin, "inc-f1", liveTargetRev(f.prioSvc.store, coordMin, Incident, "inc-f1"), "severity", "edr-sensor", "no alert read"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-06/CMD-02: ContestSourceFactor without PermAlertRead must fail, got %v", err)
	}
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-f1"), "severity", "wrong-source", "mismatch"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-06: mismatched targetSource must fail ErrCommandConflict, got %v", err)
	}
	// Nil contest port -> blocked-no-canonical-owner!
	f.prioSvc.WithSourceContestPort(nil)
	cNoPort, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-f1"), "severity", "edr-sensor", "no port")
	if err != nil || cNoPort.DeliveryStatus != "blocked-no-canonical-owner" || cNoPort.SourceMutated {
		t.Fatalf("CMD-06 nil contest port: %+v err=%v", cNoPort, err)
	}
	// Forged SourceMutated=true rejected!
	f.cntPort.forgedMutated = true
	f.prioSvc.WithSourceContestPort(f.cntPort)
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-f1"), "severity", "edr-sensor", "forged"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CMD-06: forged SourceMutated=true must fail ErrCommandInvariant, got %v", err)
	}
	// Confirmed authoritative contest succeeds!
	f.cntPort.forgedMutated = false
	cOK, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-f1"), "severity", "edr-sensor", "noisy signature")
	if err != nil || cOK.DeliveryStatus != "transmitted" || cOK.OwnerReceiptID == "" || cOK.TransmittedAt == nil || cOK.SourceMutated {
		t.Fatalf("CMD-06 authoritative contest: %+v err=%v", cOK, err)
	}
}

func TestLot6_CMD07_IdentityResolutionMandatoryRevisionsAndProposalInvalidation(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	// Register inactive, ineligible, and unavailable principals + inactive team!
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "inactive-u", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: false, EligibleForAssignment: true, Availability: "available"})
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "inelig-u", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: true, EligibleForAssignment: false, Availability: "available"})
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "ooo-u", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: true, EligibleForAssignment: true, Availability: "unavailable"})
	f.idRes.SetTeam(ResolvedCommandTeam{TeamRef: "dead-team", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: false, Eligible: false})

	incRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-id", Title: "Identity Test", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("seed inc-id: %v", err)
	}
	rev := incRes.Incident.Revision

	// 1. Unknown / inactive / ineligible / unavailable principals & teams MUST be rejected!
	for _, bad := range []struct {
		user, team string
		wantErr    error
	}{
		{"ghost-user", "", ErrCommandInvalidInput},
		{"inactive-u", "", ErrCommandInvalidInput},
		{"inelig-u", "", ErrCommandUnauthorized},
		{"ooo-u", "", ErrCommandConflict},
		{"bob", "ghost-team", ErrCommandInvalidInput},
		{"bob", "dead-team", ErrCommandInvalidInput},
	} {
		if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
			Kind: Incident, TargetID: "inc-id", ExpectedRevision: rev, NewOwner: bad.user, NewTeam: bad.team, Rationale: "bad id",
		}); !errors.Is(err, bad.wantErr) {
			t.Fatalf("CMD-07: Assign(%+v) must fail %v, got %v", bad, bad.wantErr, err)
		}
	}
	// Identity resolver outage fails closed with ErrCommandExternalUnavailable!
	f.idRes.failErr = errors.New("directory timeout")
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-id", ExpectedRevision: rev, NewOwner: "bob", Rationale: "outage",
	}); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("CMD-07: identity outage must fail ErrCommandExternalUnavailable, got %v", err)
	}
	f.idRes.failErr = nil

	// 2. Mandatory ExpectedRevision == 0 rejected across mutations!
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Incident, TargetID: "inc-id", ExpectedRevision: 0, NewOwner: "bob", Rationale: "no rev"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-07: zero ExpectedRevision Assign must fail, got %v", err)
	}
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-id", ExpectedRevision: 0, TargetState: IncidentTriaged, Rationale: "no rev"}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-07: zero ExpectedRevision TransitionIncident must fail, got %v", err)
	}

	// 3. Stale proposal invalidated after competing Assign, AND expired proposal rejected!
	expShort := now.Add(time.Minute)
	p1, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: "inc-id", ExpectedRevision: rev, ProposedOwner: "bob", ProposedTeam: "soc-tier2",
		ExpiresAt: &expShort, Rationale: "proposal 1",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment p1: %v", err)
	}
	cur, _ := f.store.GetIncident("tenant-a", "prod", "inc-id")
	// Wrong team on Assign with ProposalID rejected!
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-id", ExpectedRevision: cur.Revision, NewOwner: "bob", NewTeam: "soc-tier3", ProposalID: p1.ProposalID, Rationale: "wrong team",
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-07: mismatched team for proposal must fail ErrCommandConflict, got %v", err)
	}
	// Competing direct Assign supersedes p1!
	revAfterAssign, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-id", ExpectedRevision: cur.Revision, NewOwner: "alice", NewTeam: "soc-ir", Rationale: "direct assign",
	})
	if err != nil {
		t.Fatalf("direct Assign: %v", err)
	}
	// Accepting superseded p1 MUST fail with ErrCommandConflict!
	if _, err := f.asgnSvc.AcceptAssignment(ctx, bob, Incident, "inc-id", revAfterAssign, p1.ProposalID, "stale accept"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-07: stale superseded proposal must fail ErrCommandConflict, got %v", err)
	}
	// Verify OwnershipHistory head matches persisted (OwnerRef, TeamRef)!
	snap, _ := f.store.GetIncident("tenant-a", "prod", "inc-id")
	if len(snap.OwnershipHistory) == 0 || snap.OwnershipHistory[len(snap.OwnershipHistory)-1].OwnerRef != snap.OwnerRef || snap.OwnershipHistory[len(snap.OwnershipHistory)-1].TeamRef != snap.TeamRef {
		t.Fatalf("CMD-07: OwnershipHistory head out of sync with persisted state: owner=%q team=%q hist=%+v", snap.OwnerRef, snap.TeamRef, snap.OwnershipHistory)
	}
	// Expired proposal rejected when clock advances past ExpiresAt!
	exp2 := now.Add(30 * time.Second)
	p2, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: "inc-id", ExpectedRevision: snap.Revision, ProposedOwner: "bob", ExpiresAt: &exp2, Rationale: "expiring",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment p2: %v", err)
	}
	snap2, _ := f.store.GetIncident("tenant-a", "prod", "inc-id")
	f.asgnSvc.now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := f.asgnSvc.AcceptAssignment(ctx, bob, Incident, "inc-id", snap2.Revision, p2.ProposalID, "too late"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-07: expired proposal must fail ErrCommandConflict, got %v", err)
	}
	f.asgnSvc.now = func() time.Time { return time.Now().UTC() }
}

func TestLot6_CMD08_VersionedSLABusinessHoursDSTHolidaysClosureFreezeOverflow(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)

	// 1. RegisterPolicy enforces immutability per (PolicyID, Version), allows v1 & v2, rejects overflow!
	polV1 := SLAPolicyRecord{
		PolicyID: "sla-bh", Version: "v1", PolicySource: "sla-cat", CalendarSource: "us-east-bh",
		Timezone: "America/New_York", DeploymentMode: DeploymentInternal,
		TargetSeconds: 4 * 3600, AtRiskThresholdSeconds: 1800, ApproachingSeconds: 3600,
		PauseAllowed: true, Applicable: true,
		Calendar: SLACalendar{
			Mode: "business-hours", Workdays: []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday},
			StartMinute: 9 * 60, EndMinute: 17 * 60, Holidays: []string{"2026-12-25"},
		},
	}
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polV1); err != nil {
		t.Fatalf("RegisterPolicy v1: %v", err)
	}
	// Duplicate (sla-bh, v1) MUST fail ErrCommandConflict (immutable versions)!
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polV1); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-08: duplicate SLA policy version must conflict, got %v", err)
	}
	// Overflow > maxSLASeconds MUST fail!
	polOver := polV1
	polOver.Version = "v-over"
	polOver.TargetSeconds = maxSLASeconds + 1
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polOver); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-08: >maxSLASeconds must fail ErrCommandInvalidInput, got %v", err)
	}
	// Invalid holiday format MUST fail!
	polBadCal := polV1
	polBadCal.Version = "v-badcal"
	polBadCal.Calendar.Holidays = []string{"not-a-date"}
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polBadCal); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-08: invalid calendar holiday must fail, got %v", err)
	}
	// Register v2 with stricter 1h target -> v1 MUST remain intact!
	polV2 := polV1
	polV2.Version = "v2"
	polV2.TargetSeconds = 3600
	polV2.ApproachingSeconds = 1800
	polV2.AtRiskThresholdSeconds = 600
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polV2); err != nil {
		t.Fatalf("RegisterPolicy v2: %v", err)
	}
	if p1, ok := f.store.GetSLAPolicy("tenant-a", "prod", "sla-bh", "v1"); !ok || p1.TargetSeconds != 4*3600 {
		t.Fatalf("CMD-08: v1 must remain preserved after v2 registered, got %+v ok=%v", p1, ok)
	}

	// 2. AttachPolicyVersion pins v1; v2 does NOT rewrite pinned Incident!
	incRes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-sla-v1", Title: "Pinned V1", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-sla-v1", incRes.Incident.Revision, "sla-bh", "v1", "pin v1"); err != nil {
		t.Fatalf("AttachPolicyVersion v1: %v", err)
	}
	if slaRead, err := f.owner.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Incident, "inc-sla-v1"); err != nil || slaRead == nil || slaRead.PolicyVersion != "v1" {
		t.Fatalf("CMD-08: expected pinned PolicyVersion v1, got %+v err=%v", slaRead, err)
	}

	// 3. Business-hours + Holiday + DST Spring-Forward + DST Fall-Back + Closure Freeze deterministic math!
	ny, _ := time.LoadLocation("America/New_York")
	// Thursday 2026-12-24 15:00 EST -> Friday 2026-12-25 is holiday -> Sat/Sun weekend -> Monday 2026-12-28 10:00 EST:
	// Working elapsed = 2h (Thu 15:00-17:00) + 1h (Mon 09:00-10:00) = 3h = 10800s; remaining = 1h = 3600s ("approaching")!
	startHol := time.Date(2026, 12, 24, 15, 0, 0, 0, ny)
	evalHol := time.Date(2026, 12, 28, 10, 0, 0, 0, ny)
	resHol := evaluateSLADeterministicV2(polV1, startHol, nil, nil, evalHol)
	if resHol.State != "approaching" || resHol.RemainingSeconds == nil || *resHol.RemainingSeconds != 3600 {
		t.Fatalf("CMD-08 holiday+weekend business-hours mismatch: state=%s rem=%v", resHol.State, resHol.RemainingSeconds)
	}
	// DST spring-forward weekend: Fri 2026-03-06 16:00 EST -> Mon 2026-03-09 10:00 EDT (Sun Mar 8 sprang forward 23h day):
	// Working elapsed = 1h (Fri 16-17 EST) + 1h (Mon 9-10 EDT) = 2h = 7200s; remaining = 2h = 7200s ("healthy")!
	startDST1 := time.Date(2026, 3, 6, 16, 0, 0, 0, ny)
	evalDST1 := time.Date(2026, 3, 9, 10, 0, 0, 0, ny)
	resDST1 := evaluateSLADeterministicV2(polV1, startDST1, nil, nil, evalDST1)
	if resDST1.State != "healthy" || resDST1.RemainingSeconds == nil || *resDST1.RemainingSeconds != 7200 {
		t.Fatalf("CMD-08 DST spring-forward mismatch: state=%s rem=%v", resDST1.State, resDST1.RemainingSeconds)
	}
	// DST fall-back weekend: Fri 2026-10-30 16:00 EDT -> Mon 2026-11-02 10:00 EST (Sun Nov 1 fell back 25h day):
	// Working elapsed = 1h + 1h = 2h = 7200s!
	startDST2 := time.Date(2026, 10, 30, 16, 0, 0, 0, ny)
	evalDST2 := time.Date(2026, 11, 2, 10, 0, 0, 0, ny)
	resDST2 := evaluateSLADeterministicV2(polV1, startDST2, nil, nil, evalDST2)
	if resDST2.State != "healthy" || resDST2.RemainingSeconds == nil || *resDST2.RemainingSeconds != 7200 {
		t.Fatalf("CMD-08 DST fall-back mismatch: state=%s rem=%v", resDST2.State, resDST2.RemainingSeconds)
	}
	// Closure Freeze: closed at 16:00 EST (1h elapsed) -> evaluated 10 days later STILL has 3h remaining ("healthy"), NEVER breached!
	closedAt := time.Date(2026, 12, 24, 16, 0, 0, 0, ny)
	resClosed := evaluateSLADeterministicV2(polV1, startHol, &closedAt, nil, startHol.Add(10*24*time.Hour))
	if resClosed.State != "healthy" || resClosed.RemainingSeconds == nil || *resClosed.RemainingSeconds != 3*3600 {
		t.Fatalf("CMD-08 closure freeze failed: state=%s rem=%v", resClosed.State, resClosed.RemainingSeconds)
	}
	// Astronomical span (>15y) fails gracefully to "unknown" instead of hanging or overflowing!
	resAstro := evaluateSLADeterministicV2(polV1, startHol, nil, nil, startHol.AddDate(20, 0, 0))
	if resAstro.State != "unknown" {
		t.Fatalf("CMD-08 astronomical span must return unknown, got %s", resAstro.State)
	}

	// 4. Live closure freeze on Incident + complete Task factors & Escalation delivery on CreateBreachFollowUp!
	curInc, _ := f.store.GetIncident("tenant-a", "prod", "inc-sla-v1")
	closedInc, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: "inc-sla-v1", ExpectedRevision: curInc.Revision, TargetState: IncidentClosed, Rationale: "resolved cleanly",
	})
	if err != nil || closedInc.ClosedAt == nil {
		t.Fatalf("CMD-08 closing Incident must stamp ClosedAt: %+v err=%v", closedInc, err)
	}
	// Seed a breached 24x7 Incident and verify CreateBreachFollowUp produces complete Task factors + Escalation notification receipt!
	polShort := SLAPolicyRecord{
		PolicyID: "sla-short", Version: "v1", PolicySource: "sla-cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 60, AtRiskThresholdSeconds: 20, ApproachingSeconds: 40, PauseAllowed: true, Applicable: true,
	}
	_, _ = f.slaSvc.RegisterPolicy(ctx, ownerSvc, polShort)
	incB, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-breach", Title: "Breached", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	_ = f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-breach", incB.Incident.Revision, "sla-short", "v1", "attach")
	f.slaSvc.now = func() time.Time { return now.Add(2 * time.Minute) }
	fu, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-breach", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-breach"), "bob", "breach response")
	if err != nil {
		t.Fatalf("CreateBreachFollowUp: %v", err)
	}
	if fu.Task.Factors.Priority == nil || fu.Task.Factors.Urgency == nil || fu.Task.Factors.Impact == nil || fu.Task.Factors.SLARisk == nil ||
		fu.Task.DueAt == "" || len(fu.Task.OwnershipHistory) != 1 || fu.Escalation.DeadlineAt.IsZero() ||
		len(fu.Escalation.Notifications) != 1 || fu.Escalation.Notifications[0].DeliveryStatus != "delivered" || fu.Escalation.Notifications[0].DeliveryReceiptID == "" {
		t.Fatalf("CMD-08/CMD-09 breach follow-up incomplete: task=%+v esc=%+v", fu.Task, fu.Escalation)
	}
}

func TestLot6_CMD09_EscalationTransitionsDeadlineNotificationHonesty(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	_, _ = f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-e9", Title: "Esc 9", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})

	// 1. Missing or past DeadlineAt rejected!
	if _, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-e9", Type: EscalationFunctional, TargetRecipientRef: "bob", Rationale: "no deadline",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-09: missing DeadlineAt must fail, got %v", err)
	}
	if _, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-e9", Type: EscalationFunctional, TargetRecipientRef: "bob", DeadlineAt: now.Add(-time.Minute), Rationale: "past deadline",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CMD-09: past DeadlineAt must fail, got %v", err)
	}

	// 2. Draft -> SendEscalation (with nil notification port -> blocked-no-canonical-owner!) -> Return -> Re-send (with failing port -> failed) -> Re-send (with working port -> delivered) -> Accept!
	draft, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-e9", Type: EscalationHierarchical, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "draft esc", Draft: true,
	})
	if err != nil || draft.State != EscalationDrafted || len(draft.Notifications) != 0 {
		t.Fatalf("CMD-09 draft: %+v err=%v", draft, err)
	}
	// Non-initiator bob CANNOT send alice's draft!
	if _, err := f.escSvc.SendEscalation(ctx, bob, draft.EscalationID, draft.Revision, now.Add(2*time.Hour), "hijack send"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-09 non-initiator SendEscalation must fail, got %v", err)
	}
	f.escSvc.WithNotificationPort(nil)
	sentBlocked, err := f.escSvc.SendEscalation(ctx, alice, draft.EscalationID, draft.Revision, now.Add(2*time.Hour), "send without port")
	if err != nil || sentBlocked.State != EscalationSent || len(sentBlocked.Notifications) != 1 ||
		sentBlocked.Notifications[0].DeliveryStatus != "blocked-no-canonical-owner" || sentBlocked.Notifications[0].DeliveredAt != nil {
		t.Fatalf("CMD-09 nil notif port must never fabricate delivery: %+v err=%v", sentBlocked, err)
	}
	returned, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, sentBlocked.EscalationID, liveEscRev(f.escSvc.store, bob, sentBlocked.EscalationID), EscalationReturnedForInfo, "need host list")
	if err != nil || returned.State != EscalationReturnedForInfo {
		t.Fatalf("CMD-09 return: %+v err=%v", returned, err)
	}
	// Re-send with failing notification port records DeliveryStatus == "failed"!
	f.notPort.failErr = errors.New("smtp down")
	f.escSvc.WithNotificationPort(f.notPort)
	resentFail, err := f.escSvc.SendEscalation(ctx, alice, returned.EscalationID, returned.Revision, now.Add(3*time.Hour), "host list attached")
	if err != nil || resentFail.State != EscalationSent || resentFail.Notifications[len(resentFail.Notifications)-1].DeliveryStatus != "failed" || resentFail.Notifications[len(resentFail.Notifications)-1].DeliveredAt != nil {
		t.Fatalf("CMD-09 failed notif port must record failed: %+v err=%v", resentFail, err)
	}
	// Return again and re-send with healthy authoritative notification port -> delivered with receipt!
	returned2, _ := f.escSvc.DeclineOrReturnEscalation(ctx, bob, resentFail.EscalationID, liveEscRev(f.escSvc.store, bob, resentFail.EscalationID), EscalationReturnedForInfo, "clarify timeline")
	f.notPort.failErr = nil
	resentOK, err := f.escSvc.SendEscalation(ctx, alice, returned2.EscalationID, returned2.Revision, now.Add(4*time.Hour), "timeline attached")
	if err != nil || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveryStatus != "delivered" || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveredAt == nil || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveryReceiptID == "" {
		t.Fatalf("CMD-09 delivered notif port: %+v err=%v", resentOK, err)
	}
	// AcceptEscalation after deadline MUST be rejected!
	f.escSvc.now = func() time.Time { return now.Add(5 * time.Hour) }
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, resentOK.EscalationID, liveEscRev(f.escSvc.store, bob, resentOK.EscalationID), true, "after deadline"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-09 accepting expired escalation must fail ErrCommandConflict, got %v", err)
	}
	f.escSvc.now = func() time.Time { return now.Add(10 * time.Minute) }
	// AcceptEscalation(takeOwnership=true) transfers ownership, updates OwnershipHistory, and supersedes pending proposals!
	acc, err := f.escSvc.AcceptEscalation(ctx, bob, resentOK.EscalationID, liveEscRev(f.escSvc.store, bob, resentOK.EscalationID), true, "accepting ownership")
	if err != nil || acc.State != EscalationAccepted {
		t.Fatalf("CMD-09 AcceptEscalation: %+v err=%v", acc, err)
	}
	incSnap, _ := f.store.GetIncident("tenant-a", "prod", "inc-e9")
	if incSnap.OwnerRef != "bob" || len(incSnap.OwnershipHistory) == 0 || incSnap.OwnershipHistory[len(incSnap.OwnershipHistory)-1].OwnerRef != "bob" {
		t.Fatalf("CMD-09 takeOwnership failed to sync OwnershipHistory: %+v", incSnap)
	}
}

func TestLot6_CMD10_TypedRelationsBacklinksAndInvalidation(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)

	_, _ = f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-r10", Title: "Relation Incident", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})

	// 1. LinkGovernResultRef rejects unknown Govern Result, accepts authentic registered Result + records relation!
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-r10", liveTargetRev(f.incSvc.store, alice, Incident, "inc-r10"), "gr-nonexistent", "fake"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CMD-10: unknown Govern Result must fail ErrCommandNotFound, got %v", err)
	}
	f.govRes.Register(AuthorizedGovernResult{ID: "gr-real-10", Tenant: "tenant-a", Environment: "prod", SourceRef: "govern", SourceVersion: "v2"})
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-r10", liveTargetRev(f.incSvc.store, alice, Incident, "inc-r10"), "gr-real-10", "real result"); err != nil {
		t.Fatalf("LinkGovernResultRef real: %v", err)
	}

	// 2. CreateTask with SourceKind="incident" WITHOUT explicit IncidentID auto-normalizes IncidentID & creates coherent backlink!
	tInc, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-auto-inc", Title: "Auto Backlink", ExpectedResult: "Verified",
		SourceKind: "incident", SourceID: "inc-r10", SourceFreshness: freshOwnerSource(now, "cmd"),
	})
	if err != nil || tInc.IncidentID != "inc-r10" {
		t.Fatalf("CMD-10 auto-normalized IncidentID failed: %+v err=%v", tInc, err)
	}
	incSnap, _ := f.store.GetIncident("tenant-a", "prod", "inc-r10")
	if !cmdHasScope(incSnap.LinkedTaskIDs, "tsk-auto-inc") {
		t.Fatalf("CMD-10 bidirectional backlink missing on Incident.LinkedTaskIDs: %+v", incSnap.LinkedTaskIDs)
	}

	// 3. CreateTask with SourceKind="result" rejects unknown result & succeeds for authentic result!
	if _, err := f.tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-bad-res", Title: "Bad Res", ExpectedResult: "Done", SourceKind: "result", SourceID: "gr-nonexistent",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CMD-10 CreateTask with nonexistent Govern Result must fail, got %v", err)
	}
	tRes, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-real-res", Title: "Follow Up Res", ExpectedResult: "Verify", SourceKind: "result", SourceID: "gr-real-10",
		SourceFreshness: freshOwnerSource(now, "cmd"),
	})
	if err != nil || tRes.ResultID != "gr-real-10" {
		t.Fatalf("CMD-10 CreateTask real result: %+v err=%v", tRes, err)
	}

	// 4. Dependency relation created on AddDependency; cancelling upstream Task invalidates incoming dependency relation AND blocks new deps on cancelled task!
	if _, err := f.tskSvc.AddDependency(ctx, alice, "tsk-real-res", liveTargetRev(f.tskSvc.store, alice, Task, "tsk-real-res"), "tsk-auto-inc", "depends on inc task"); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}
	if _, err := f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: "tsk-auto-inc", ExpectedRevision: tInc.Revision, TerminalState: TaskCancelled, Outcome: "obsolete", CloseReason: "cancelled upstream",
	}); err != nil {
		t.Fatalf("CloseTask cancelled: %v", err)
	}
	rels := f.store.ListRelations("tenant-a", "prod")
	foundInvalidatedDep := false
	var anyActiveRelID string
	for _, r := range rels {
		if r.RelationType == "task-depends-on" && r.FromID == "tsk-real-res" && r.ToID == "tsk-auto-inc" {
			if r.Status == "invalidated" && r.InvalidatedAt != nil {
				foundInvalidatedDep = true
			}
		} else if r.Status == "active" {
			anyActiveRelID = r.RelationID
		}
	}
	if !foundInvalidatedDep {
		t.Fatalf("CMD-10 cancelling upstream task must invalidate incoming task-depends-on relation, got %+v", rels)
	}
	tThird, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{TaskID: "tsk-3", Title: "T3", ExpectedResult: "E3", SourceKind: "standalone", SourceFreshness: freshOwnerSource(now, "command")})
	if err != nil {
		t.Fatalf("CreateTask tsk-3: %v", err)
	}
	if _, err := f.tskSvc.AddDependency(ctx, alice, tThird.TaskID, liveTargetRev(f.tskSvc.store, alice, Task, tThird.TaskID), "tsk-auto-inc", "dep on cancelled"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CMD-10 AddDependency on cancelled task must fail ErrCommandInvariant, got %v", err)
	}
	// Explicit InvalidateRelation (and idempotent repeat + negative checks)!
	if anyActiveRelID == "" {
		t.Fatal("expected at least one active relation")
	}
	invRel, err := f.tskSvc.InvalidateRelation(ctx, alice, anyActiveRelID, "source revoked")
	if err != nil || invRel.Status != "invalidated" || invRel.InvalidatedAt == nil {
		t.Fatalf("CMD-10 InvalidateRelation: %+v err=%v", invRel, err)
	}
	if invAgain, err := f.tskSvc.InvalidateRelation(ctx, alice, anyActiveRelID, "idempotent"); err != nil || invAgain.Status != "invalidated" {
		t.Fatalf("CMD-10 idempotent InvalidateRelation: %+v err=%v", invAgain, err)
	}
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, "rel-missing", "missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("expected ErrCommandNotFound, got %v", err)
	}

	// 5. Snapshot corruption guards for CMD-04/CMD-07/CMD-08/CMD-10/CMD-11 on disk reload!
	corruptPayloads := []string{
		// Broken bidirectional link: Task.IncidentID points to inc-1 but inc-1.LinkedTaskIDs misses tsk-1!
		`{"schema_version":1,"incidents":[{"incident_id":"inc-1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","state":"new","revision":1}],"tasks":[{"task_id":"tsk-1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","expected_result":"E","source_kind":"incident","source_id":"inc-1","incident_id":"inc-1","state":"open","revision":1}]}`,
		// OwnershipHistory head out of sync with Incident.OwnerRef!
		`{"schema_version":1,"incidents":[{"incident_id":"inc-1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","state":"new","owner_ref":"bob","revision":1,"ownership_history":[{"owner_ref":"alice","started_at":"2026-12-21T00:00:00Z","changed_by":"alice"}]}]}`,
		// Outbox with invalid state!
		`{"schema_version":1,"outbox":[{"outbox_id":"ob-1","idempotency_key":"k1","kind":"investigate-case-handoff","tenant_ref":"t","environment_ref":"prod","target_kind":"Incident","target_id":"i1","actor_ref":"a","payload_digest":"abc","state":"bogus"}]}`,
		// Relation with unknown relation_type!
		`{"schema_version":1,"relations":[{"relation_id":"r1","tenant_ref":"t","environment_ref":"prod","relation_type":"invented","from_kind":"Incident","from_id":"i1","to_kind":"case","to_id":"c1","to_owner":"Investigate","status":"active","created_by":"a"}]}`,
		// Escalation notification claiming delivered without receipt!
		`{"schema_version":1,"incidents":[{"incident_id":"inc-1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","state":"new","revision":1}],"escalations":[{"escalation_id":"e1","tenant_ref":"t","environment_ref":"prod","target_kind":"Incident","target_id":"inc-1","type":"functional","state":"sent","initiated_by":"a","target_recipient_ref":"b","revision":1,"notifications":[{"notification_id":"n1","recipient_ref":"b","delivery_status":"delivered"}]}]}`,
	}
	for i, pl := range corruptPayloads {
		cp := filepath.Join(t.TempDir(), fmt.Sprintf("lot6-corrupt-%d.json", i))
		_ = os.WriteFile(cp, []byte(pl), 0o600)
		if _, err := NewFileCommandStore(cp); !errors.Is(err, ErrCommandStoreInvalid) {
			t.Fatalf("CMD-11 corrupt snapshot[%d] must fail ErrCommandStoreInvalid, got %v", i, err)
		}
	}
	_ = strings.TrimSpace("lot6")
}

func TestLot6_CoverageHardeningEdgePaths(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	coordMin := makeCmdCaller("coord-min", "tenant-a", "prod", DeploymentInternal)
	coordMin.Permissions = []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage}

	// 1. Seed Alert, Signal, Govern Result, Incident, SLA policy, Task for searchFilteredOwner.ReadAuthorizedSLA + closure freeze + task masking!
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-cov", Kind: "alert", DedupKey: "dk-cov", Severity: "high", Confidence: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "sig-cov", Kind: "signal", DedupKey: "dk-sig-cov", Severity: "medium", Status: "open", SourceRef: "ndr", SourceVersion: "v1", ObservedAt: now,
	})
	f.govRes.Register(AuthorizedGovernResult{ID: "gr-cov", Tenant: "tenant-a", Environment: "prod", SourceRef: "govern", SourceVersion: "v1"})
	incRes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-cov", DedupKey: "dk-cov", Title: "CoverageNeedle Incident", AlertIDs: []string{"al-cov"},
		SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	_, _ = f.slaSvc.RegisterPolicy(ctx, ownerSvc, SLAPolicyRecord{
		PolicyID: "sla-cov", Version: "v1", PolicySource: "sla", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 60, AtRiskThresholdSeconds: 30, ApproachingSeconds: 45, PauseAllowed: true, Applicable: true,
	})
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-cov", 0, "sla-cov", "v1", "rev0"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("AttachPolicyVersion rev 0 must fail, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-cov", incRes.Incident.Revision, "sla-cov", "v99", "missing ver"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("AttachPolicyVersion missing version must fail, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-cov", incRes.Incident.Revision, "sla-cov", "v1", "ok"); err != nil {
		t.Fatalf("AttachPolicyVersion: %v", err)
	}
	// Trigger searchFilteredOwner.ReadAuthorizedSLA via View=SLARisk + SearchQuery!
	if _, err := f.queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{ViewKey: string(SLARisk), SearchQuery: "CoverageNeedle"}); err != nil {
		t.Fatalf("QueryWorkQueue SLARisk+SearchQuery: %v", err)
	}

	// 2. incidentSLAClosureTime & taskSLAClosureTime across ResolvedAt, ClosedAt, legacy nil ClosedAt, and TaskDone/TaskCancelled!
	tResolved := now.Add(5 * time.Second)
	tClosed := now.Add(10 * time.Second)
	if got := incidentSLAClosureTime(CommandIncidentRecord{State: IncidentResolved, ResolvedAt: &tResolved, UpdatedAt: now}); got == nil || !got.Equal(tResolved) {
		t.Fatalf("expected ResolvedAt, got %v", got)
	}
	if got := incidentSLAClosureTime(CommandIncidentRecord{State: IncidentResolved, UpdatedAt: tResolved}); got == nil || !got.Equal(tResolved) {
		t.Fatalf("expected Resolved UpdatedAt fallback, got %v", got)
	}
	if got := incidentSLAClosureTime(CommandIncidentRecord{State: IncidentClosed, ClosedAt: &tClosed, UpdatedAt: now}); got == nil || !got.Equal(tClosed) {
		t.Fatalf("expected ClosedAt, got %v", got)
	}
	if got := incidentSLAClosureTime(CommandIncidentRecord{State: IncidentClosed, UpdatedAt: tClosed}); got == nil || !got.Equal(tClosed) {
		t.Fatalf("expected Closed UpdatedAt fallback, got %v", got)
	}
	if got := taskSLAClosureTime(CommandTaskRecord{State: TaskDone, ClosedAt: &tClosed}); got == nil || !got.Equal(tClosed) {
		t.Fatalf("expected Task ClosedAt, got %v", got)
	}
	if got := taskSLAClosureTime(CommandTaskRecord{State: TaskCancelled, UpdatedAt: tClosed}); got == nil || !got.Equal(tClosed) {
		t.Fatalf("expected Task UpdatedAt fallback, got %v", got)
	}

	// 3. CreateTask source kinds (alert, signal, sla, improvement, result error/nil) + maskTaskRecordLive for alert/signal/sla/revoked incident!
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-al", Title: "From Alert", ExpectedResult: "Done", SourceKind: "alert", SourceID: "al-cov", SourceFreshness: freshOwnerSource(now, "edr"),
	}); err != nil {
		t.Fatalf("CreateTask alert: %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-sig", Title: "From Signal", ExpectedResult: "Done", SourceKind: "alert", SourceID: "sig-cov", SourceFreshness: freshOwnerSource(now, "ndr"),
	}); err != nil {
		t.Fatalf("CreateTask signal: %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-sla", Title: "From SLA", ExpectedResult: "Done", SourceKind: "sla", SourceID: "inc-cov", SourceFreshness: freshOwnerSource(now, "cmd"),
	}); err != nil {
		t.Fatalf("CreateTask sla: %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-sla-miss", Title: "Bad SLA", ExpectedResult: "Done", SourceKind: "sla", SourceID: "inc-missing",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CreateTask missing sla target must fail, got %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-imp-miss", Title: "Bad Imp", ExpectedResult: "Done", SourceKind: "improvement", SourceID: "inc-missing",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CreateTask missing improvement target must fail, got %v", err)
	}
	f.govRes.failErr = errors.New("govern down")
	if _, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-res-err", Title: "Res Err", ExpectedResult: "Done", SourceKind: "result", SourceID: "gr-cov",
	}); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("CreateTask govern result owner error must fail ErrCommandExternalUnavailable, got %v", err)
	}
	f.govRes.failErr = nil
	noGovTaskSvc, _ := NewTaskService(f.store, f.pol)
	noGovTaskSvc.WithAuthorizer(f.owner).WithIdentityResolver(f.idRes)
	if _, err := noGovTaskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-res-nil", Title: "Res Nil", ExpectedResult: "Done", SourceKind: "result", SourceID: "gr-cov",
	}); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("CreateTask nil govResultOwner must fail ErrCommandExternalUnavailable, got %v", err)
	}
	// maskTaskRecordLive masking alert, signal, sla, and revoked incident!
	for _, tid := range []string{"tsk-src-al", "tsk-src-sig", "tsk-src-sla"} {
		tRec, _ := f.store.GetTask("tenant-a", "prod", tid)
		masked, err := maskTaskRecordLive(ctx, f.owner, f.store, coordMin, tRec)
		if err != nil || masked.SourceID != "" {
			t.Fatalf("maskTaskRecordLive(%s) must clear unauthorized SourceID, got %+v err=%v", tid, masked, err)
		}
	}
	tIncRec, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-src-inc-m", Title: "From Inc", ExpectedResult: "Done", SourceKind: "incident", SourceID: "inc-cov", SourceFreshness: freshOwnerSource(now, "cmd"),
	})
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), "inc-cov")
	if mIncTask, err := maskTaskRecordLive(ctx, f.owner, f.store, coordMin, tIncRec); err != nil || mIncTask.IncidentID != "" || mIncTask.SourceID != "" {
		t.Fatalf("maskTaskRecordLive must clear revoked IncidentID/SourceID, got %+v err=%v", mIncTask, err)
	}
	delete(f.owner.revoked, cmdRevocationKey{"tenant-a", "prod", string(Incident), "inc-cov"})

	// 4. validateOwnerPublishedFreshness + validateSLACalendar + safeAddInt64 + durationSecondsSafe + advanceWorkingSeconds + evaluateSLADeterministicV2 edges!
	if err := validateOwnerPublishedFreshness(nil, now); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("nil freshness must fail")
	}
	badFreshList := []*SourceFreshness{
		{Source: "bad*src", SourceVersion: "v1", PolicyVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano), Health: "available", AgingAfterSeconds: 60, StaleAfterSeconds: 120},
		{Source: "edr", SourceVersion: "v1", PolicyVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano), Health: "available", AgingAfterSeconds: 120, StaleAfterSeconds: 60},
		{Source: "edr", SourceVersion: "v1", PolicyVersion: "v1", ObservedAt: "", Health: "available", AgingAfterSeconds: 60, StaleAfterSeconds: 120},
		{Source: "edr", SourceVersion: "v1", PolicyVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(-time.Minute).Format(time.RFC3339Nano), Health: "available", AgingAfterSeconds: 60, StaleAfterSeconds: 120},
		{Source: "edr", SourceVersion: "v1", PolicyVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano), Health: "bogus", AgingAfterSeconds: 60, StaleAfterSeconds: 120},
	}
	for i, bf := range badFreshList {
		if err := validateOwnerPublishedFreshness(bf, now); !errors.Is(err, ErrCommandInvalidInput) {
			t.Fatalf("badFresh[%d] must fail, got %v", i, err)
		}
	}
	validWithExp := freshOwnerSource(now, "edr")
	validWithExp.ExpiresAt = now.Add(time.Hour).Format(time.RFC3339Nano)
	if err := validateOwnerPublishedFreshness(validWithExp, now); err != nil {
		t.Fatalf("valid freshness with ExpiresAt failed: %v", err)
	}
	badCals := []SLACalendar{
		{Mode: "lunar"},
		{Mode: "business-hours", Workdays: nil, StartMinute: 540, EndMinute: 1020},
		{Mode: "business-hours", Workdays: []time.Weekday{9}, StartMinute: 540, EndMinute: 1020},
		{Mode: "business-hours", Workdays: []time.Weekday{time.Monday}, StartMinute: 600, EndMinute: 600},
		{Mode: "business-hours", Workdays: []time.Weekday{time.Monday}, StartMinute: -1, EndMinute: 600},
		{Mode: "business-hours", Workdays: []time.Weekday{time.Monday}, StartMinute: 540, EndMinute: 1020, Holidays: []string{"bad-date"}},
	}
	for i, bc := range badCals {
		if err := validateSLACalendar(bc); err == nil {
			t.Fatalf("badCal[%d] must fail", i)
		}
	}
	if _, ok := safeAddInt64(1<<62, 1<<62); ok {
		t.Fatal("expected positive int64 overflow rejected")
	}
	if _, ok := safeAddInt64(-(1<<62)-1, -(1 << 62)); ok {
		t.Fatal("expected negative int64 overflow rejected")
	}
	if secs, ok := durationSecondsSafe(now, now.Add(-time.Second)); !ok || secs != 0 {
		t.Fatalf("expected 0 for reversed range, got %d %v", secs, ok)
	}
	if secs, ok := durationSecondsSafe(now.Add(500*time.Millisecond), now.Add(1200*time.Millisecond)); !ok || secs != 0 {
		t.Fatalf("expected 0 sub-second floor, got %d %v", secs, ok)
	}
	if _, ok := advanceWorkingSeconds(SLACalendar{Mode: "24x7"}, time.UTC, now, 0, nil); !ok {
		t.Fatal("expected zero advance ok")
	}
	if _, ok := advanceWorkingSeconds(SLACalendar{Mode: "24x7"}, time.UTC, now, maxSLASeconds*3, nil); ok {
		t.Fatal("expected huge 24x7 advance rejected")
	}
	// Pause clamped before start and after closure + active pause!
	pBefore := now.Add(-time.Hour)
	pAfter := now.Add(time.Hour)
	clAt := now.Add(30 * time.Second)
	pol24 := SLAPolicyRecord{PolicySource: "s", Version: "v1", CalendarSource: "24x7", Timezone: "UTC", TargetSeconds: 3600, AtRiskThresholdSeconds: 600, ApproachingSeconds: 1800, Applicable: true}
	if s := evaluateSLADeterministicV2(pol24, now, &clAt, []SLAPauseInterval{{PausedAt: pBefore, ResumedAt: &pAfter}}, now.Add(2*time.Hour)); s.State != "healthy" {
		t.Fatalf("clamped pause across start/close expected healthy, got %+v", s)
	}
	if s := evaluateSLADeterministicV2(pol24, now, nil, []SLAPauseInterval{{PausedAt: now.Add(10 * time.Second), Reason: "wait"}}, now.Add(20*time.Second)); s.State != "paused" || s.PauseReason != "wait" {
		t.Fatalf("active pause expected paused, got %+v", s)
	}

	// 5. validatePendingProposalMatch & findValidPendingProposalFor exhaustive branches!
	pastExp := now.Add(-time.Minute)
	futureExp := now.Add(time.Hour)
	props := []AssignmentProposal{
		{ProposalID: "p-ok", ProposedOwner: "bob", ProposedTeam: "soc-ir", Status: "pending", TargetRevision: 5, TargetState: "new", ExpiresAt: &futureExp},
		{ProposalID: "p-decl", ProposedOwner: "bob", Status: "declined", TargetRevision: 5, TargetState: "new"},
		{ProposalID: "p-exp", ProposedOwner: "bob", Status: "pending", TargetRevision: 5, TargetState: "new", ExpiresAt: &pastExp},
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-ir", 5, "new", now); err != nil {
		t.Fatalf("valid match failed: %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-ir", 6, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("revision drift must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "", 5, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("missing required team must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-1", 5, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("mismatched team must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-ir", 5, "triaged", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("state changed must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-decl", "bob", "", 5, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("declined proposal must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-exp", "bob", "", 5, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired proposal must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-missing", "bob", "", 5, "new", now); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing proposal must return not found, got %v", err)
	}
	if _, err := findValidPendingProposalFor(props, "p-ok", "alice", 5, "new", now); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("wrong actor must fail unauthorized, got %v", err)
	}
	if _, err := findValidPendingProposalFor(props, "p-ok", "bob", 6, "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("revision drift must conflict, got %v", err)
	}
	if _, err := findValidPendingProposalFor(props, "p-ok", "bob", 5, "triaged", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("state drift must conflict, got %v", err)
	}
	if _, err := findValidPendingProposalFor(props, "p-missing", "bob", 5, "new", now); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing proposal must fail not found, got %v", err)
	}
	if isValidProposalStatus("bogus") || validCommandOutboxKind("bogus") || validCommandRelationOwner("bogus") || validBulkItemStatus("bogus") {
		t.Fatal("bogus enum helpers must return false")
	}

	// 6. PrepareBulkExport nil/error/unconfirmed/reconciled-replay + RecoverInterruptedBulkJob 0-succeeded -> conflicted + ReconcileOutboxEntry edges!
	nilExpBulk, _ := NewBulkService(f.store, f.owner, f.pol, nil)
	if rec, err := nilExpBulk.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Incident, ID: "inc-cov"}}, "nil exp"); !errors.Is(err, ErrCommandExternalUnavailable) || rec.Status != "blocked-no-canonical-owner" {
		t.Fatalf("nil export port must fail honestly, got %+v err=%v", rec, err)
	}
	if rec1, err := f.bulkSvc.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Incident, ID: "inc-cov"}}, "exp ok"); err != nil || !rec1.AuthoritativeOwnerConfirmed {
		t.Fatalf("PrepareBulkExport ok: %+v err=%v", rec1, err)
	}
	if rec2, err := f.bulkSvc.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Incident, ID: "inc-cov"}}, "exp replay"); err != nil || rec2.ExportJobID == "" {
		t.Fatalf("PrepareBulkExport idempotent replay: %+v err=%v", rec2, err)
	}
	f.store.mu.Lock()
	f.store.bulkJobs[cmdScopedKey{"tenant-a", "prod", "bjob-zero"}] = BulkJobRecord{
		JobID: "bjob-zero", PreviewID: "bp-z", TenantRef: "tenant-a", EnvironmentRef: "prod", ActorRef: "alice",
		Action: string(BulkUpdatePriority), Value: "p1", State: "executing", ExecutedAt: now,
		Results: []BulkItemResult{{Kind: Incident, ID: "inc-cov", Status: "pending", BeforeRev: 1}},
	}
	f.store.outbox[cmdScopedKey{"tenant-a", "prod", "ob-pend-only"}] = CommandOutboxRecord{
		OutboxID: "ob-pend-only", IdempotencyKey: "k-pend", Kind: "investigate-case-handoff",
		TenantRef: "tenant-a", EnvironmentRef: "prod", TargetKind: string(Incident), TargetID: "inc-cov",
		ActorRef: "alice", PayloadDigest: "abc", State: "pending", CreatedAt: now, UpdatedAt: now,
	}
	// Also test addOrUpdateRelationLocked re-activating an invalidated relation!
	invT := now
	f.store.relations[cmdScopedKey{"tenant-a", "prod", "rel-inv-react"}] = CommandRelationRecord{
		RelationID: "rel-inv-react", TenantRef: "tenant-a", EnvironmentRef: "prod", RelationType: "incident-case",
		FromKind: string(Incident), FromID: "inc-cov", ToKind: "case", ToID: "case-re", ToOwner: "Investigate",
		Status: "invalidated", CreatedBy: "alice", CreatedAt: now, InvalidatedAt: &invT, InvalidationReason: "old",
	}
	addOrUpdateRelationLocked(f.store, CommandRelationRecord{
		TenantRef: "tenant-a", EnvironmentRef: "prod", RelationType: "incident-case",
		FromKind: string(Incident), FromID: "inc-cov", ToKind: "case", ToID: "case-re", ToOwner: "Investigate",
		Status: "active", CreatedBy: "alice", CreatedAt: now,
	})
	_ = f.store.persistLocked()
	f.store.mu.Unlock()
	if rZero, err := f.bulkSvc.RecoverInterruptedBulkJob(ctx, alice, "bjob-zero", "all pending"); err != nil || rZero.State != "conflicted" {
		t.Fatalf("RecoverInterruptedBulkJob 0 succeeded must be conflicted, got %+v err=%v", rZero, err)
	}
	if _, err := f.bulkSvc.RecoverInterruptedBulkJob(ctx, alice, "", ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid RecoverInterruptedBulkJob must fail")
	}
	if _, err := f.bulkSvc.RecoverInterruptedBulkJob(ctx, alice, "bjob-missing", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing RecoverInterruptedBulkJob must fail")
	}
	if _, err := f.incSvc.ReconcileOutboxEntry(ctx, alice, "ob-pend-only"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("reconciling pending outbox without external ref must conflict, got %v", err)
	}

	// 7. Escalation HandoffToInvestigate / SubmitGovernActionRequest / SendEscalation negative & edge paths!
	escNilGov, _ := NewEscalationService(f.store, f.pol, nil, nil)
	escNilGov.WithAuthorizer(f.owner).WithIdentityResolver(f.idRes)
	escI, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-cov", Type: EscalationInvestigate, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "inv",
	})
	if _, _, err := escNilGov.HandoffToInvestigate(ctx, bob, escI.EscalationID, "", "T", "O", "nil port"); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("nil casePort HandoffToInvestigate must fail ErrCommandExternalUnavailable, got %v", err)
	}
	escG, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-cov", Type: EscalationGovern, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "gov",
	})
	if _, rec, err := escNilGov.SubmitGovernActionRequest(ctx, bob, escG.EscalationID, "iso", "ws", "nil gov"); !errors.Is(err, ErrCommandExternalUnavailable) || rec.State != "blocked-no-canonical-owner" {
		t.Fatalf("nil govPort SubmitGovernActionRequest must fail honestly, got %+v err=%v", rec, err)
	}
	// External error on HandoffToInvestigate + retry!
	f.casePort.failNext = true
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escI.EscalationID, "", "Esc Case", "Obj", "fail once"); err == nil {
		t.Fatal("expected HandoffToInvestigate external error")
	}
	f.casePort.failNext = false
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escI.EscalationID, "", "Esc Case", "Obj", "retry ok"); err != nil {
		t.Fatalf("retry HandoffToInvestigate failed: %v", err)
	}
	// Forged decision & external failure on EscalationService.SubmitGovernActionRequest!
	f.govPort.forgedDecision = true
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escG.EscalationID, "iso", "ws", "forged"); !errors.Is(err, ErrCommandGovernBoundary) {
		t.Fatalf("forged decision on Escalation SubmitGovernActionRequest must fail ErrCommandGovernBoundary, got %v", err)
	}
	f.govPort.forgedDecision = false
	f.govPort.byIdem = nil
	f.govPort.failNext = true
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escG.EscalationID, "iso", "ws", "fail once"); err == nil {
		t.Fatal("expected govern failure")
	}
	f.govPort.failNext = false
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escG.EscalationID, "iso", "ws", "retry ok"); err != nil {
		t.Fatalf("retry Escalation SubmitGovernActionRequest failed: %v", err)
	}
	// SendEscalation negative checks (invalid input, missing, CAS conflict, past deadline)!
	if _, err := f.escSvc.SendEscalation(ctx, alice, "", 0, time.Time{}, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("invalid SendEscalation must fail")
	}
	if _, err := f.escSvc.SendEscalation(ctx, alice, "esc-missing", 1, now.Add(time.Hour), "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatal("missing SendEscalation must fail")
	}
	escD, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-cov", Type: EscalationFunctional, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "d", Draft: true,
	})
	if _, err := f.escSvc.SendEscalation(ctx, alice, escD.EscalationID, 99, now.Add(time.Hour), "cas"); !errors.Is(err, ErrCommandConflict) {
		t.Fatal("CAS SendEscalation must conflict")
	}
	if _, err := f.escSvc.SendEscalation(ctx, alice, escD.EscalationID, escD.Revision, now.Add(-time.Minute), "past"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatal("past deadline SendEscalation must fail")
	}
	// ReconcileOutboxEntry WITH EscalationID for investigate-case-handoff!
	escRecTarget, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-cov", Type: EscalationInvestigate, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "rec",
	})
	// Seed authoritative Investigate Case so live revalidation on ReconcileOutboxEntry passes!
	f.casePort.mu.Lock()
	if f.casePort.cases == nil {
		f.casePort.cases = make(map[string]*LinkedCaseSummary)
	}
	f.casePort.cases["case-esc-rec"] = &LinkedCaseSummary{CaseID: "case-esc-rec", Status: "investigating", LinkSource: "Shared", StatusSource: "Investigate"}
	f.casePort.mu.Unlock()
	f.store.mu.Lock()
	f.store.outbox[cmdScopedKey{"tenant-a", "prod", "ob-esc-rec"}] = CommandOutboxRecord{
		OutboxID: "ob-esc-rec", IdempotencyKey: "k-esc-rec", Kind: "investigate-case-handoff",
		TenantRef: "tenant-a", EnvironmentRef: "prod", TargetKind: string(Incident), TargetID: "inc-cov",
		EscalationID: escRecTarget.EscalationID, ActorRef: "bob", PayloadDigest: "xyz", State: "dispatched",
		ExternalRef: "case-esc-rec", Attempts: 1, CreatedAt: now, UpdatedAt: now,
	}
	_ = f.store.persistLocked()
	f.store.mu.Unlock()
	// P1-1: Wrong actor (alice) cannot reconcile bob's outbox entry; bob (outbox actor & recipient) succeeds!
	if _, err := f.incSvc.ReconcileOutboxEntry(ctx, alice, "ob-esc-rec"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("ReconcileOutboxEntry by non-actor must fail ErrCommandUnauthorized, got %v", err)
	}
	if obDone, err := f.incSvc.ReconcileOutboxEntry(ctx, bob, "ob-esc-rec"); err != nil || obDone.State != "reconciled" {
		t.Fatalf("ReconcileOutboxEntry with EscalationID failed: %+v err=%v", obDone, err)
	}
	// Direct owner liveHasPerm/AuthorizeScope/CanReadObject nil/cancelled checks!
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := f.owner.HasPermission(cctx, "alice", "tenant-a", "prod", PermCommandRead); ok || err == nil {
		t.Fatal("cancelled owner.HasPermission must fail")
	}
	if ok, err := f.owner.AuthorizeScope(cctx, "alice", "tenant-a", "prod"); ok || err == nil {
		t.Fatal("cancelled owner.AuthorizeScope must fail")
	}
	if ok, err := f.owner.CanReadObject(cctx, "alice", "tenant-a", "prod", Incident, "inc-cov"); ok || err == nil {
		t.Fatal("cancelled owner.CanReadObject must fail")
	}
	// Unconfirmed source refresh & source contest receipts!
	f.refPort.unconfirmed = true
	f.cntPort.unconfirmed = true
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-cov", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-cov"), SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale")
	if aUnc, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-cov", liveTargetRev(f.queueSvc.store, alice, Incident, "inc-cov"), "unconf", false); err != nil || aUnc.RefreshTransmitted || aUnc.RefreshStatus != "blocked-no-canonical-owner" {
		t.Fatalf("unconfirmed refresh receipt must stay blocked: %+v err=%v", aUnc, err)
	}
	if cUnc, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-cov", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-cov"), "severity", "edr", "unconf"); err != nil || cUnc.DeliveryStatus != "blocked-no-canonical-owner" {
		t.Fatalf("unconfirmed contest receipt must stay blocked: %+v err=%v", cUnc, err)
	}
	f.cntPort.unconfirmed = false
	f.cntPort.failErr = errors.New("contest backend down")
	if cErrRes, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-cov", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-cov"), "severity", "edr", "down"); err != nil || cErrRes.DeliveryStatus != "unavailable" {
		t.Fatalf("failing contest receipt must record unavailable: %+v err=%v", cErrRes, err)
	}
}

type failingExportPort struct {
	failErr     error
	forgedOwned bool
	unconfirmed bool
}

func (e *failingExportPort) PrepareExportJob(_ context.Context, _ CommandCallerContext, _ CommandExportRequest) (CommandExportReceipt, error) {
	if e.failErr != nil {
		return CommandExportReceipt{Status: "unavailable"}, e.failErr
	}
	if e.forgedOwned {
		return CommandExportReceipt{ExportJobID: "x", ExportEngineOwned: true, AuthoritativeOwnerConfirmed: true}, nil
	}
	if e.unconfirmed {
		return CommandExportReceipt{Status: "blocked-no-canonical-owner", AuthoritativeOwnerConfirmed: false}, nil
	}
	return CommandExportReceipt{ExportJobID: "ok-exp", OwnerModule: "Shared", Status: "queued", AuthoritativeOwnerConfirmed: true}, nil
}

func TestLot6_CoverageMatrixNegativeAndMultiTenantPaths(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	coordMin := makeCmdCaller("coord-min", "tenant-a", "prod", DeploymentInternal)
	coordMin.Permissions = []string{PermCommandRead, PermCommandCoordinate, PermIncidentRead}

	// Seed multi-tenant & multi-env records to cover ALL persistLocked sort comparators & store getters!
	f.auth.Grant("owner-svc", "tenant-a", "staging", fullCmdPerms()...)
	f.auth.Grant("owner-svc", "tenant-b", "prod", fullCmdPerms()...)
	grantAllOwnerDomains(f.auth, "owner-svc", "tenant-a", "staging")
	grantAllOwnerDomains(f.auth, "owner-svc", "tenant-b", "prod")
	f.idRes.AddScopeDefaults("tenant-a", "staging")
	f.idRes.AddScopeDefaults("tenant-b", "prod")
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "owner-svc", TenantRef: "tenant-a", EnvironmentRef: "staging", Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available"})
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "owner-svc", TenantRef: "tenant-b", EnvironmentRef: "prod", Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available"})
	ownerStg := makeCmdCaller("owner-svc", "tenant-a", "staging", DeploymentInternal)
	ownerB := makeCmdCaller("owner-svc", "tenant-b", "prod", DeploymentInternal)

	inc1, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-m1", Title: "M1", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	incClosed, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-mclosed", Title: "Closed M", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	incClosedRec, _ := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: "inc-mclosed", ExpectedRevision: incClosed.Incident.Revision, TargetState: IncidentClosed, Rationale: "closed",
	})
	_, _ = f.incSvc.CreateOrDeduplicateIncident(ctx, ownerStg, CreateIncidentRequest{
		IncidentID: "inc-mstg", Title: "Stg", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	_, _ = f.incSvc.CreateOrDeduplicateIncident(ctx, ownerB, CreateIncidentRequest{
		IncidentID: "inc-mb", Title: "B", SourceRef: "cmd", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	// Multi-tenant SLA policies, BulkPreviews, Outbox, and Relations -> triggers every sort comparator in persistLocked!
	for _, tc := range []struct {
		c   CommandCallerContext
		id  string
		ver string
	}{
		{ownerB, "pol-b", "v1"}, {ownerStg, "pol-s", "v1"}, {ownerSvc, "pol-a", "v2"}, {ownerSvc, "pol-a", "v1"}, {ownerSvc, "pol-z", "v1"},
	} {
		_, _ = f.slaSvc.RegisterPolicy(ctx, tc.c, SLAPolicyRecord{
			PolicyID: tc.id, Version: tc.ver, PolicySource: "cat", CalendarSource: "24x7", Timezone: "UTC",
			DeploymentMode: DeploymentInternal, TargetSeconds: 600, AtRiskThresholdSeconds: 60, ApproachingSeconds: 120, PauseAllowed: true, Applicable: true,
		})
	}
	_, _ = f.bulkSvc.PreviewBulkAction(ctx, ownerB, BulkUpdatePriority, "p1", []BulkTarget{{Kind: Incident, ID: "inc-mb"}})
	_, _ = f.bulkSvc.PreviewBulkAction(ctx, ownerStg, BulkUpdatePriority, "p1", []BulkTarget{{Kind: Incident, ID: "inc-mstg"}})
	_, _ = f.bulkSvc.PreviewBulkAction(ctx, ownerSvc, BulkUpdatePriority, "p1", []BulkTarget{{Kind: Incident, ID: "inc-m1"}})
	_, _ = f.bulkSvc.PreviewBulkAction(ctx, ownerSvc, BulkUpdatePriority, "p2", []BulkTarget{{Kind: Incident, ID: "inc-m1"}})
	_, _ = f.incSvc.OpenOrLinkInvestigateCase(ctx, ownerB, "inc-mb", "", "CB", "O", "r")
	_, _ = f.incSvc.OpenOrLinkInvestigateCase(ctx, ownerStg, "inc-mstg", "", "CS", "O", "r")
	_, _ = f.incSvc.OpenOrLinkInvestigateCase(ctx, ownerSvc, "inc-m1", "", "CA1", "O", "r")
	_, _ = f.incSvc.OpenOrLinkInvestigateCase(ctx, ownerSvc, "inc-m1", "", "CA2", "O", "r")
	if _, ok := f.store.GetSLAPolicy("tenant-a", "prod", "pol-a", "v1"); !ok {
		t.Fatal("expected pol-a v1")
	}
	if _, ok := f.store.GetSLAPolicy("tenant-a", "prod", "pol-missing", "v1"); ok {
		t.Fatal("expected missing policy false")
	}

	// 1. PrepareBulkExport negative branches: backend error, forged ExportEngineOwned, unconfirmed receipt!
	badExp := &failingExportPort{failErr: errors.New("export down")}
	badBulk, _ := NewBulkService(f.store, f.owner, f.pol, badExp)
	if _, err := badBulk.PrepareBulkExport(ctx, alice, "json", []BulkTarget{{Kind: Incident, ID: "inc-m1"}}, "down"); err == nil {
		t.Fatal("expected export backend error")
	}
	badExp.failErr = nil
	badExp.forgedOwned = true
	if _, err := badBulk.PrepareBulkExport(ctx, alice, "csv", []BulkTarget{{Kind: Incident, ID: "inc-m1"}}, "forged"); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("forged ExportEngineOwned must fail ErrCommandExternalUnavailable, got %v", err)
	}
	badExp.forgedOwned = false
	badExp.unconfirmed = true
	if _, err := badBulk.PrepareBulkExport(ctx, alice, "csv", []BulkTarget{{Kind: Incident, ID: "inc-m1"}}, "unconf"); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("unconfirmed export must fail ErrCommandExternalUnavailable, got %v", err)
	}

	// 2. ReleaseAssignment: releasing unassigned fails conflict; non-owner without manage perm denied; non-owner WITH manage perm succeeds!
	curM1, _ := f.store.GetIncident("tenant-a", "prod", "inc-m1")
	if _, err := f.asgnSvc.ReleaseAssignment(ctx, alice, Incident, "inc-m1", curM1.Revision, "unassigned"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("release unassigned must conflict, got %v", err)
	}
	m1Rev, _ := f.asgnSvc.Assign(ctx, alice, AssignRequest{Kind: Incident, TargetID: "inc-m1", ExpectedRevision: curM1.Revision, NewOwner: "alice", Rationale: "own"})
	f.auth.RevokePerm("coord-min", "tenant-a", "prod", PermIncidentManage)
	if _, err := f.asgnSvc.ReleaseAssignment(ctx, coordMin, Incident, "inc-m1", m1Rev, "no mgr perm"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-owner release without PermIncidentManage must fail, got %v", err)
	}
	if _, err := f.asgnSvc.ReleaseAssignment(ctx, bob, Incident, "inc-m1", m1Rev, "mgr release"); err != nil {
		t.Fatalf("manager release should succeed: %v", err)
	}
	// Task non-owner release without PermTaskManage denied!
	tRel, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-rel", Title: "Rel", ExpectedResult: "E", SourceKind: "standalone", OwnerRef: "alice", SourceFreshness: freshOwnerSource(now, "cmd"),
	})
	f.auth.RevokePerm("coord-min", "tenant-a", "prod", PermTaskManage)
	if _, err := f.asgnSvc.ReleaseAssignment(ctx, coordMin, Task, "tsk-rel", tRel.Revision, "no task mgr"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-owner task release without PermTaskManage must fail, got %v", err)
	}

	// 3. AttachPolicyVersion negative branches (bad kind, closed target, CAS mismatch, missing target, Task attach)!
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Kind("Bad"), "inc-m1", 1, "pol-a", "v1", "bad kind"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad kind must fail, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-mclosed", incClosedRec.Revision, "pol-a", "v1", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("closed incident attach must fail, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-m1", 999, "pol-a", "v1", "cas"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CAS attach must fail, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Task, "tsk-rel", tRel.Revision, "pol-a", "v1", "task ok"); err != nil {
		t.Fatalf("Task AttachPolicyVersion failed: %v", err)
	}
	if err := f.slaSvc.AttachPolicy(ctx, alice, Task, "tsk-missing", liveTargetRev(f.slaSvc.store, alice, Task, "tsk-missing"), "pol-z", "missing task"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing task attach must fail, got %v", err)
	}

	// 4. Escalation DeclineOrReturnEscalation / HandoffToInvestigate / SubmitGovernActionRequest negative & deadline matrix!
	escM1, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationInvestigate, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Minute), Rationale: "m1 inv",
	})
	escM2, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationGovern, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Minute), Rationale: "m1 gov",
	})
	// Non-recipient alice cannot decline, return, handoff, or submit govern from "sent"!
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, liveEscRev(f.escSvc.store, alice, escM1.EscalationID), EscalationDeclined, "wrong actor"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-recipient decline must fail, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, alice, escM1.EscalationID, "", "T", "O", "wrong actor"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-recipient handoff must fail, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, alice, escM2.EscalationID, "iso", "ws", "wrong actor"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("non-recipient govern submit must fail, got %v", err)
	}
	// Expired escalation blocks decline, return, handoff, and govern submit!
	f.escSvc.now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, liveEscRev(f.escSvc.store, bob, escM1.EscalationID), EscalationDeclined, "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired decline must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, liveEscRev(f.escSvc.store, bob, escM1.EscalationID), EscalationReturnedForInfo, "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired return must conflict, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escM1.EscalationID, "", "T", "O", "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired handoff must conflict, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escM2.EscalationID, "iso", "ws", "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired govern submit must conflict, got %v", err)
	}
	// Expire escM1 now that deadline passed, then declining/cancelling/returning an expired escalation conflicts!
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, liveEscRev(f.escSvc.store, alice, escM1.EscalationID), EscalationExpired, "expired"); err != nil {
		t.Fatalf("expire after deadline: %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, liveEscRev(f.escSvc.store, bob, escM1.EscalationID), EscalationDeclined, "already expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("decline already-expired must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, liveEscRev(f.escSvc.store, bob, escM1.EscalationID), EscalationReturnedForInfo, "already expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("return already-expired must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, liveEscRev(f.escSvc.store, alice, escM1.EscalationID), EscalationCancelled, "already expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("cancel already-expired must conflict, got %v", err)
	}
	f.escSvc.now = func() time.Time { return time.Now().UTC() }

	// 5. OpenOrLinkInvestigateCase & SubmitActionRequest on closed Incident + ContestSourceFactor missing factor + PreparePriorityManagementNavigationWithContext bad input!
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-mclosed", "", "T", "O", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("handoff on closed incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.incSvc.SubmitActionRequest(ctx, alice, "inc-mclosed", "iso", "ws", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("action request on closed incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-m1", liveTargetRev(f.prioSvc.store, alice, Incident, "inc-m1"), "severity", "edr", "no severity factor"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("contesting absent severity factor must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, ""); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("empty incidentID nav must fail, got %v", err)
	}
	// UpdateOperationalOwnership zero rev + bad contributor/watcher + ineligible ownership + team membership mismatch!
	if _, err := f.ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-m1", ExpectedRevision: 0, OperationalOwner: "bob", Provenance: "p", Rationale: "r",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("zero rev UpdateOperationalOwnership must fail, got %v", err)
	}
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{PrincipalRef: "no-own", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: false, Availability: "available"})
	f.idRes.SetTeam(ResolvedCommandTeam{TeamRef: "strict-team", TenantRef: "tenant-a", EnvironmentRef: "prod", Exists: true, Active: true, Eligible: true, MemberRefs: []string{"alice"}})
	curM1Rev, _ := f.store.GetIncident("tenant-a", "prod", "inc-m1")
	if _, err := f.ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-m1", ExpectedRevision: curM1Rev.Revision, OperationalOwner: "no-own", Provenance: "p", Rationale: "r",
	}); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("ineligible ownership must fail ErrCommandUnauthorized, got %v", err)
	}
	if _, err := f.ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-m1", ExpectedRevision: curM1Rev.Revision, OperationalOwner: "bob", TeamRef: "strict-team", Provenance: "p", Rationale: "r",
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("non-member team assignment must conflict, got %v", err)
	}
	// Create an Investigate escalation BEFORE marking inc-m1 stale so we test stale handoff & stale govern submit!
	escStaleInv, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationInvestigate, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "draft", Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateEscalation draft before stale: %v", err)
	}
	if _, err := f.escSvc.SendEscalation(ctx, alice, escStaleInv.EscalationID, escStaleInv.Revision, now.Add(time.Hour), "send before stale"); err != nil {
		t.Fatalf("SendEscalation draft: %v", err)
	}
	// Stale Incident blocks OpenOrLinkInvestigateCase, SubmitActionRequest, HandoffToInvestigate, SubmitGovernActionRequest!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-m1"), SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale m1")
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, "inc-m1", "", "T", "O", "stale"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("stale OpenOrLinkInvestigateCase must fail ErrCommandStaleMutation, got %v", err)
	}
	if _, err := f.incSvc.SubmitActionRequest(ctx, alice, "inc-m1", "iso", "ws", "stale"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("stale SubmitActionRequest must fail ErrCommandStaleMutation, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escM2.EscalationID, "", "T", "O", "wrong type"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("wrong type handoff must fail, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escStaleInv.EscalationID, "", "T", "O", "stale"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("stale HandoffToInvestigate must fail ErrCommandStaleMutation, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escM2.EscalationID, "iso", "ws", "stale"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("stale SubmitGovernActionRequest must fail ErrCommandStaleMutation, got %v", err)
	}
	// Restore freshness on inc-m1 -> test closed incident & CreateBreachFollowUp edge paths (nil notif port, closed target, bad recipient)!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-m1"), *freshOwnerSource(now, "edr"), "fresh again")
	if _, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-mclosed", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-mclosed"), "bob", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateBreachFollowUp on closed incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-m1", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-m1"), "ghost-user", "bad recipient"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CreateBreachFollowUp with ghost recipient must fail ErrCommandInvalidInput, got %v", err)
	}
	_ = f.slaSvc.AttachPolicy(ctx, alice, Incident, "inc-m1", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-m1"), "pol-z", "attach")
	f.slaSvc.WithNotificationPort(nil)
	tFuture := now.Add(20 * time.Minute)
	f.slaSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.incSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.escSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.asgnSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.ownSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	// P2-2: Stale source must block CreateBreachFollowUp BEFORE refreshing freshness at tFuture!
	if _, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-m1", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-m1"), "bob", "stale breach"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("P2-2 stale CreateBreachFollowUp must fail ErrCommandStaleMutation, got %v", err)
	}
	// Refresh freshness at tFuture+1m so inc-m1 is fresh at the advanced clock!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", liveTargetRev(f.incSvc.store, ownerSvc, Incident, "inc-m1"), *freshOwnerSource(tFuture.Add(time.Minute), "edr"), "fresh at tFuture")
	if fuNilNotif, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-m1", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-m1"), "bob", "nil notif breach"); err != nil || fuNilNotif.Escalation.Notifications[0].DeliveryStatus != "blocked-no-canonical-owner" {
		t.Fatalf("CreateBreachFollowUp with nil notif port must record blocked-no-canonical-owner: %+v err=%v", fuNilNotif, err)
	}
	// Payload mismatch conflict on existing outbox idemKey in EscalationService.HandoffToInvestigate & SubmitGovernActionRequest!
	escDupPayload, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationGovern, TargetRecipientRef: "bob", DeadlineAt: tFuture.Add(time.Hour), Rationale: "dup",
	})
	if err != nil {
		t.Fatalf("CreateEscalation dup payload: %v", err)
	}
	f.govPort.failNext = true
	_, _, _ = f.escSvc.SubmitGovernActionRequest(ctx, bob, escDupPayload.EscalationID, "act-1", "scope-1", "try 1")
	f.govPort.failNext = false
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escDupPayload.EscalationID, "act-2", "scope-2", "different payload"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("different payload on same escalation govern outbox must fail ErrCommandConflict, got %v", err)
	}
	// ProposeAssignment past ExpiresAt on Incident & Task + UpdateOperationalOwnership invalid contributors/watchers!
	curM1P, _ := f.store.GetIncident("tenant-a", "prod", "inc-m1")
	pastExp := tFuture.Add(-time.Hour)
	if _, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: "inc-m1", ExpectedRevision: curM1P.Revision, ProposedOwner: "bob", ExpiresAt: &pastExp, Rationale: "past exp",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("past ExpiresAt on Incident ProposeAssignment must fail, got %v", err)
	}
	curTskRel, _ := f.store.GetTask("tenant-a", "prod", "tsk-rel")
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Task, "tsk-rel", liveTargetRev(f.incSvc.store, ownerSvc, Task, "tsk-rel"), *freshOwnerSource(tFuture.Add(time.Minute), "cmd"), "fresh task")
	curTskRel, _ = f.store.GetTask("tenant-a", "prod", "tsk-rel")
	if _, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Task, TargetID: "tsk-rel", ExpectedRevision: curTskRel.Revision, ProposedOwner: "bob", ExpiresAt: &pastExp, Rationale: "past exp task",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("past ExpiresAt on Task ProposeAssignment must fail, got %v", err)
	}
	if _, err := f.ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-m1", ExpectedRevision: curM1P.Revision, Contributors: []string{"bad*id"}, Provenance: "p", Rationale: "r",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad contributor must fail, got %v", err)
	}
	if _, err := f.ownSvc.UpdateOperationalOwnership(ctx, alice, UpdateOperationalOwnershipRequest{
		Kind: Incident, ObjectID: "inc-m1", ExpectedRevision: curM1P.Revision, Watchers: []string{"bad*id"}, Provenance: "p", Rationale: "r",
	}); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad watcher must fail, got %v", err)
	}
	// Closed target blocks HandoffToInvestigate & SubmitGovernActionRequest!
	escOnClosed, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationInvestigate, TargetRecipientRef: "bob", DeadlineAt: tFuture.Add(time.Hour), Rationale: "before close",
	})
	if err != nil {
		t.Fatalf("CreateEscalation before close inv: %v", err)
	}
	escGovClosed, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: "inc-m1", Type: EscalationGovern, TargetRecipientRef: "bob", DeadlineAt: tFuture.Add(time.Hour), Rationale: "before close",
	})
	if err != nil {
		t.Fatalf("CreateEscalation before close gov: %v", err)
	}
	curM1End, _ := f.store.GetIncident("tenant-a", "prod", "inc-m1")
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-m1", ExpectedRevision: curM1End.Revision, TargetState: IncidentClosed, Rationale: "close"}); err != nil {
		t.Fatalf("close inc-m1: %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escOnClosed.EscalationID, "", "T", "O", "closed target"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("HandoffToInvestigate on closed Incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escGovClosed.EscalationID, "iso", "ws", "closed target"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("SubmitGovernActionRequest on closed Incident must fail ErrCommandInvariant, got %v", err)
	}
	// Auth backend error propagation across CanonicalCommandOwner readers + masking helpers + cmdValidRFC3339 whitespace!
	if cmdValidRFC3339(" " + now.Format(time.RFC3339Nano)) {
		t.Fatal("leading space timestamp must be invalid")
	}
	f.auth.failErr = errors.New("auth down")
	if _, err := f.owner.ReadAuthorizedLinkedCases(ctx, "alice", "tenant-a", "prod", "inc-m1"); err == nil {
		t.Fatal("ReadAuthorizedLinkedCases must propagate auth error")
	}
	if _, err := f.owner.ReadAuthorizedIncidentAlertReferences(ctx, "alice", "tenant-a", "prod", "inc-m1"); err == nil {
		t.Fatal("ReadAuthorizedIncidentAlertReferences must propagate auth error")
	}
	if _, err := f.owner.ReadAuthorizedIncidentTaskReferences(ctx, "alice", "tenant-a", "prod", "inc-m1"); err == nil {
		t.Fatal("ReadAuthorizedIncidentTaskReferences must propagate auth error")
	}
	if _, err := f.owner.ReadAuthorizedIncidentResultReferences(ctx, "alice", "tenant-a", "prod", "inc-m1"); err == nil {
		t.Fatal("ReadAuthorizedIncidentResultReferences must propagate auth error")
	}
	if _, err := maskIncidentRecordLive(ctx, f.owner, f.store, alice, curM1End); err == nil {
		t.Fatal("maskIncidentRecordLive must propagate auth error")
	}
	if _, err := maskTaskRecordLive(ctx, f.owner, f.store, alice, curTskRel); err == nil {
		t.Fatal("maskTaskRecordLive must propagate auth error")
	}
	f.auth.failErr = nil
	// Corrupt store getter checks!
	if err := os.WriteFile(f.storePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt store: %v", err)
	}
	if _, ok := f.store.GetOutbox("tenant-a", "prod", "x"); ok {
		t.Fatal("corrupt store GetOutbox must return false")
	}
	if got := f.store.ListOutbox("tenant-a", "prod"); got != nil {
		t.Fatal("corrupt store ListOutbox must return nil")
	}
	if got := f.store.ListRelations("tenant-a", "prod"); got != nil {
		t.Fatal("corrupt store ListRelations must return nil")
	}
	if _, ok := f.store.GetSLAPolicy("tenant-a", "prod", "pol-a", "v1"); ok {
		t.Fatal("corrupt store GetSLAPolicy must return false")
	}
	_ = inc1
}

func TestLot6_EdgeGuardsAndLiveSearchSLAProjection(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	noSLA := makeCmdCaller("no-sla-user", "tenant-a", "prod", DeploymentInternal)
	f.auth.Grant("no-sla-user", "tenant-a", "prod", PermCommandRead, PermIncidentRead)

	// Seed an Incident with an at-risk SLA policy so searchFilteredOwner.ReadAuthorizedSLA is exercised!
	pol := SLAPolicyRecord{
		PolicyID: "sla-edge-1", Version: "v1", PolicySource: "sla-cat", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 300, AtRiskThresholdSeconds: 200, ApproachingSeconds: 260,
		PauseAllowed: true, Applicable: true,
	}
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, pol); err != nil {
		t.Fatalf("RegisterPolicy: %v", err)
	}
	inc, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-search-sla", Title: "Edge Search SLA Incident", SourceRef: "cmd", SourceVersion: "v1",
		SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("CreateOrDeduplicateIncident: %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, "inc-search-sla", inc.Incident.Revision, "sla-edge-1", "v1", "attach"); err != nil {
		t.Fatalf("AttachPolicyVersion: %v", err)
	}
	f.owner.now = func() time.Time { return now.Add(250 * time.Second) }
	// Authorized principal searching SLARisk view sees the incident via searchFilteredOwner.ReadAuthorizedSLA!
	resAuth, err := f.queueSvc.QueryWorkQueue(ctx, alice, QueryWorkQueueRequest{
		ViewKey: string(SLARisk), SearchQuery: "Edge Search SLA",
	})
	if err != nil || len(resAuth.Result.Rows) != 1 || resAuth.Result.Rows[0].ID != "inc-search-sla" {
		t.Fatalf("authorized SLARisk search must return inc-search-sla: rows=%+v err=%v", resAuth.Result.Rows, err)
	}
	// Unauthorized principal without SLA permission searching SLARisk view gets partial-sources & 0 rows (no SLA oracle)!
	resUnauth, err := f.queueSvc.QueryWorkQueue(ctx, noSLA, QueryWorkQueueRequest{
		ViewKey: string(SLARisk), SearchQuery: "Edge Search SLA",
	})
	if err != nil || len(resUnauth.Result.Rows) != 0 {
		t.Fatalf("unauthorized SLARisk search must degrade cleanly with 0 rows: rows=%+v err=%v", resUnauth.Result.Rows, err)
	}
	// Also test searchFilteredOwner.ReadAuthorizedSLA when base is NOT an SLAOwner.
	sfo := &searchFilteredOwner{base: nil}
	if got, err := sfo.ReadAuthorizedSLA(ctx, "alice", "tenant-a", "prod", Incident, "inc-search-sla"); err != nil || got != nil {
		t.Fatalf("non-SLAOwner base must return nil, nil: got=%+v err=%v", got, err)
	}

	// Owner-service guard edge cases: MSSP read-only & nil ownerAuth & cancelled context!
	msspCaller := alice
	msspCaller.MSSPAggregatedView = true
	if err := authorizeOwnerServiceOp(ctx, f.auth, msspCaller, OwnerDomainSLAPolicyOwner, "sla.policy.register", "sla-edge-1"); !errors.Is(err, ErrCommandMSSPReadOnly) {
		t.Fatalf("MSSP caller must fail ErrCommandMSSPReadOnly, got %v", err)
	}
	if err := authorizeOwnerServiceOp(ctx, nil, ownerSvc, OwnerDomainSLAPolicyOwner, "sla.policy.register", "sla-edge-1"); !errors.Is(err, ErrCommandOwnerAuthorityRequired) || !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("nil ownerAuth must wrap both ErrCommandUnauthorized and ErrCommandOwnerAuthorityRequired, got %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := authorizeOwnerServiceOp(cctx, f.auth, ownerSvc, OwnerDomainSLAPolicyOwner, "sla.policy.register", "sla-edge-1"); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
		t.Fatalf("cancelled ctx must fail owner authority check, got %v", err)
	}

	// liveHasPerm nil/cancelled/empty checks + maskIncidentRecordLive nil auth check!
	if ok, err := liveHasPerm(ctx, nil, alice, PermIncidentRead); ok || err == nil {
		t.Fatalf("liveHasPerm nil auth must fail closed: ok=%v err=%v", ok, err)
	}
	if ok, err := liveHasPerm(cctx, f.owner, alice, PermIncidentRead); ok || err == nil {
		t.Fatalf("liveHasPerm cancelled ctx must fail closed: ok=%v err=%v", ok, err)
	}
	if ok, err := liveHasPerm(ctx, f.owner, alice, ""); ok || err != nil {
		t.Fatalf("liveHasPerm empty perm must return false, nil: ok=%v err=%v", ok, err)
	}
	if _, err := maskIncidentRecordLive(ctx, nil, f.store, alice, inc.Incident); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("maskIncidentRecordLive nil auth must fail ErrCommandUnauthorized, got %v", err)
	}

	// InvalidateRelation edge paths: invalid ID, not-found ID, valid invalidation + idempotent repeat!
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, "bad id!", "reason"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("InvalidateRelation invalid ID must fail ErrCommandInvalidInput, got %v", err)
	}
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, "rel-does-not-exist", "reason"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("InvalidateRelation missing ID must fail ErrCommandNotFound, got %v", err)
	}
	tsk, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-rel-edge", Title: "Edge Task", ExpectedResult: "verify edge", SourceKind: "incident", SourceID: "inc-search-sla",
		OwnerRef: "bob", DueAt: now.Add(2 * time.Hour).Format(time.RFC3339), SourceFreshness: freshOwnerSource(now, "edr"),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	rels := f.store.ListRelations("tenant-a", "prod")
	if len(rels) == 0 {
		t.Fatal("expected at least 1 relation created for task")
	}
	relID := rels[0].RelationID
	inv1, err := f.tskSvc.InvalidateRelation(ctx, alice, relID, "source withdrawn")
	if err != nil || inv1.Status != "invalidated" || inv1.InvalidatedAt == nil {
		t.Fatalf("InvalidateRelation first call failed: %+v err=%v", inv1, err)
	}
	inv2, err := f.tskSvc.InvalidateRelation(ctx, alice, relID, "repeat")
	if err != nil || inv2.Status != "invalidated" {
		t.Fatalf("InvalidateRelation idempotent second call failed: %+v err=%v", inv2, err)
	}
	_ = tsk

	// SendEscalation edge paths: invalid ID, not-found ID!
	if _, err := f.escSvc.SendEscalation(ctx, alice, "bad id!", 1, now.Add(time.Hour), "send"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("SendEscalation invalid ID must fail ErrCommandInvalidInput, got %v", err)
	}
	if _, err := f.escSvc.SendEscalation(ctx, alice, "esc-nonexistent", 1, now.Add(time.Hour), "send"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("SendEscalation missing ID must fail ErrCommandNotFound, got %v", err)
	}
	if validTaskSourceKind("unknown-kind") || !validTaskSourceKind("incident") || !validTaskSourceKind("result") || !validTaskSourceKind("standalone") {
		t.Fatal("validTaskSourceKind check failed")
	}

	// Direct snapshot I/O guards (cmdReadBoundedRegularSnapshot / cmdWriteBoundedRegularSnapshot)!
	if _, _, err := cmdReadBoundedRegularSnapshot(".", 1024); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("dot path read must fail ErrCommandStoreInvalid, got %v", err)
	}
	if _, _, err := cmdReadBoundedRegularSnapshot(t.TempDir(), 1024); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("dir path read must fail ErrCommandStoreInvalid, got %v", err)
	}
	smallFile := filepath.Join(t.TempDir(), "small.json")
	_ = os.WriteFile(smallFile, []byte(`{"abcdefghij":1}`), 0o600)
	if _, _, err := cmdReadBoundedRegularSnapshot(smallFile, 4); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("oversized read must fail ErrCommandStoreInvalid, got %v", err)
	}
	if err := cmdWriteBoundedRegularSnapshot(t.TempDir(), ".tmp-*", map[string]any{}, 1024); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("dir target write must fail ErrCommandStoreInvalid, got %v", err)
	}
	if err := cmdWriteBoundedRegularSnapshot(filepath.Join(t.TempDir(), "bad.json"), ".tmp-*", make(chan int), 1024); err == nil {
		t.Fatal("unmarshalable write must fail")
	}
	if err := cmdWriteBoundedRegularSnapshot(filepath.Join(t.TempDir(), "big.json"), ".tmp-*", map[string]any{"k": "1234567890"}, 4); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("oversized write must fail ErrCommandStoreInvalid, got %v", err)
	}

	// resolvePolicyInMap single-version fallback & multi-version ambiguity + Task SLA attach error branches!
	polV2 := pol
	polV2.Version = "v2"
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polV2); err != nil {
		t.Fatalf("RegisterPolicy v2: %v", err)
	}
	polMSSP := pol
	polMSSP.PolicyID = "sla-edge-mssp"
	polMSSP.Version = "v1"
	polMSSP.DeploymentMode = DeploymentMSSP
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, polMSSP); err != nil {
		t.Fatalf("RegisterPolicy mssp: %v", err)
	}
	polMap := map[cmdVersionedPolicyKey]SLAPolicyRecord{
		{"tenant-a", "prod", "solo", "v1"}: {PolicyID: "solo", Version: "v1"},
		{"tenant-a", "prod", "dup", "v1"}:  {PolicyID: "dup", Version: "v1"},
		{"tenant-a", "prod", "dup", "v2"}:  {PolicyID: "dup", Version: "v2"},
	}
	if got, ok := resolvePolicyInMap(polMap, "tenant-a", "prod", "solo", ""); !ok || got.Version != "v1" {
		t.Fatalf("single-version policy lookup must succeed: %+v ok=%v", got, ok)
	}
	if _, ok := resolvePolicyInMap(polMap, "tenant-a", "prod", "dup", ""); ok {
		t.Fatal("ambiguous multi-version lookup without version must fail")
	}
	if err := f.slaSvc.AttachPolicy(ctx, alice, Task, "tsk-rel-edge", liveTargetRev(f.slaSvc.store, alice, Task, "tsk-rel-edge"), "sla-edge-1", "ambiguous"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("ambiguous Task policy attach must fail ErrCommandConflict, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Task, "tsk-rel-edge", tsk.Revision, "sla-missing", "v1", "missing"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing Task policy attach must fail ErrCommandNotFound, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Task, "tsk-rel-edge", tsk.Revision, "sla-edge-mssp", "v1", "mode mismatch"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("mode-mismatch Task policy attach must fail ErrCommandInvariant, got %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Task, "tsk-rel-edge", tsk.Revision, "sla-edge-1", "v1", "valid task attach"); err != nil {
		t.Fatalf("valid Task policy attach failed: %v", err)
	}
	// Also test Incident ambiguous policy attach!
	if err := f.slaSvc.AttachPolicy(ctx, alice, Incident, "inc-search-sla", liveTargetRev(f.slaSvc.store, alice, Incident, "inc-search-sla"), "sla-edge-1", "ambiguous"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("ambiguous Incident policy attach must fail ErrCommandConflict, got %v", err)
	}

	// closeAndAppendOwnershipPeriod invalid/regression + AuthorizeScope nil/cancelled + EvaluateItemFreshness edge cases!
	var hist []OwnershipPeriod
	if err := closeAndAppendOwnershipPeriod(&hist, "bob", "", "", "cmd", "r", now); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("empty actor must fail ErrCommandInvalidInput, got %v", err)
	}
	if err := closeAndAppendOwnershipPeriod(&hist, "bob", "", "alice", "cmd", "r", now); err != nil {
		t.Fatalf("valid append failed: %v", err)
	}
	if err := closeAndAppendOwnershipPeriod(&hist, "carol", "", "alice", "cmd", "r", now.Add(-time.Minute)); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("clock regression must fail ErrCommandInvariant, got %v", err)
	}
	if ok, err := f.owner.AuthorizeScope(cctx, "alice", "tenant-a", "prod"); ok || !errors.Is(err, ErrOwner) {
		t.Fatalf("cancelled AuthorizeScope must fail ErrOwner: ok=%v err=%v", ok, err)
	}
	if _, err := f.queueSvc.EvaluateItemFreshness("tenant-a", "prod", Kind("bad"), "x"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("invalid kind EvaluateItemFreshness must fail ErrCommandInvalidInput, got %v", err)
	}
	if _, err := f.queueSvc.EvaluateItemFreshness("tenant-a", "prod", Incident, "missing-inc"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing Incident EvaluateItemFreshness must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := f.queueSvc.EvaluateItemFreshness("tenant-a", "prod", Task, "missing-tsk"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing Task EvaluateItemFreshness must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := f.queueSvc.EvaluateItemFreshness("tenant-a", "prod", Task, "tsk-rel-edge"); err != nil {
		t.Fatalf("valid Task EvaluateItemFreshness failed: %v", err)
	}

	// PreparePriorityManagementNavigationWithContext, LinkGovernResultRef, & CanonicalCommandOwner cancelled-ctx guards!
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(cctx, alice, "inc-search-sla"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("cancelled nav must fail ErrCommandUnauthorized, got %v", err)
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, CommandCallerContext{}, "inc-search-sla"); err == nil {
		t.Fatal("empty caller nav must fail")
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, "bad id!"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("bad id nav must fail ErrCommandInvalidInput, got %v", err)
	}
	if _, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, "inc-does-not-exist"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing inc nav must fail ErrCommandNotFound, got %v", err)
	}
	if nav, err := f.prioSvc.PreparePriorityManagementNavigationWithContext(ctx, alice, "inc-search-sla"); err != nil || !nav.ReauthRequired {
		t.Fatalf("valid nav failed: %+v err=%v", nav, err)
	}
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "bad id!", liveTargetRev(f.incSvc.store, alice, Incident, "bad id!"), "res-1", "r"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("invalid LinkGovernResultRef must fail ErrCommandInvalidInput, got %v", err)
	}
	if err := f.incSvc.LinkGovernResultRef(ctx, noSLA, "inc-search-sla", liveTargetRev(f.incSvc.store, noSLA, Incident, "inc-search-sla"), "res-1", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("unauthorized LinkGovernResultRef must fail ErrCommandUnauthorized, got %v", err)
	}
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-search-sla", liveTargetRev(f.incSvc.store, alice, Incident, "inc-search-sla"), "res-missing", "r"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("missing result LinkGovernResultRef must fail ErrCommandNotFound, got %v", err)
	}
	if _, err := f.owner.ReadAuthorizedLinkedCases(cctx, "alice", "tenant-a", "prod", "inc-search-sla"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cancelled ReadAuthorizedLinkedCases must fail ErrOwner, got %v", err)
	}
	if _, err := f.owner.ReadAuthorizedIncidentAlertReferences(cctx, "alice", "tenant-a", "prod", "inc-search-sla"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cancelled ReadAuthorizedIncidentAlertReferences must fail ErrOwner, got %v", err)
	}
	if _, err := f.owner.ReadAuthorizedIncidentTaskReferences(cctx, "alice", "tenant-a", "prod", "inc-search-sla"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cancelled ReadAuthorizedIncidentTaskReferences must fail ErrOwner, got %v", err)
	}
	if _, err := f.owner.ReadAuthorizedIncidentResultReferences(cctx, "alice", "tenant-a", "prod", "inc-search-sla"); !errors.Is(err, ErrOwner) {
		t.Fatalf("cancelled ReadAuthorizedIncidentResultReferences must fail ErrOwner, got %v", err)
	}
	if f.bulkSvc.hasLivePerm(cctx, alice, PermCommandCoordinate) {
		t.Fatal("cancelled BulkService.hasLivePerm must return false")
	}
}

func restoreOwnerObj(o *CanonicalCommandOwner, tenant, env, kind, id string) {
	o.mu.Lock()
	delete(o.revoked, cmdRevocationKey{tenant: tenant, env: env, kind: kind, id: id})
	o.mu.Unlock()
}

// TestLot6_L2R1_P1_1_To_P1_4_LiveACLAndMaskingAdversarial covers L2 Round 1 P1-1, P1-2, P1-3, P1-4, P3-1, P3-6.
func TestLot6_L2R1_P1_1_To_P1_4_LiveACLAndMaskingAdversarial(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	charlie := makeCmdCaller("charlie", "tenant-a", "prod", DeploymentInternal)
	alertOnly := makeCmdCaller("alert-only", "tenant-a", "prod", DeploymentInternal)
	f.auth.Grant("charlie", "tenant-a", "prod", fullCmdPerms()...)
	f.auth.Grant("alert-only", "tenant-a", "prod",
		PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage, PermAlertRead, PermSettingsTenantRead,
	)
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{
		PrincipalRef: "charlie", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	})
	f.idRes.SetPrincipal(ResolvedCommandPrincipal{
		PrincipalRef: "alert-only", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
	})

	// Seed an Alert and a Signal!
	if _, err := f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-p14", Kind: "alert", DedupKey: "dk-al-p14", Severity: "high", Confidence: "0.9", Status: "open",
		SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	}); err != nil {
		t.Fatalf("IngestAlert: %v", err)
	}
	if _, err := f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "sig-p14", Kind: "signal", DedupKey: "dk-sig-p14", Severity: "critical", Confidence: "0.95", Status: "open",
		SourceRef: "siem", SourceVersion: "v1", ObservedAt: now,
	}); err != nil {
		t.Fatalf("IngestSignal: %v", err)
	}

	// P1-4(5): Signal existence oracle — alert-only caller lacks PermSignalRead -> MUST get uniform ErrCommandNotFound for BOTH existing Signal and missing ID!
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p14-sig", Title: "Signal Incident", Priority: "p1", AlertIDs: []string{"sig-p14"},
		SourceRef: "siem", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "siem"), Rationale: "sig inc",
	}); err != nil {
		t.Fatalf("CreateIncident sig: %v", err)
	}
	f.auth.GrantOwnerService("alert-only", "tenant-a", "prod", OwnerDomainAlertProducer)
	f.auth.GrantOwnerService("alert-only", "tenant-a", "prod", OwnerDomainFreshnessPublisher)
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, alertOnly, CreateIncidentRequest{
		IncidentID: "inc-probe-sig", Title: "Probe", Priority: "p2", AlertIDs: []string{"sig-p14"},
		SourceRef: "siem", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "siem"), Rationale: "probe",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-4 unauthorized Signal in CreateOrDeduplicateIncident must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, alertOnly, CreateIncidentRequest{
		IncidentID: "inc-probe-miss", Title: "Probe", Priority: "p2", AlertIDs: []string{"sig-missing"},
		SourceRef: "siem", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "siem"), Rationale: "probe",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-4 missing Signal in CreateOrDeduplicateIncident must return ErrCommandNotFound, got %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, alertOnly, CreateTaskRequest{
		TaskID: "tsk-probe-sig", Title: "Probe", ExpectedResult: "E", SourceKind: "alert", SourceID: "sig-p14",
		SourceFreshness: freshOwnerSource(now, "siem"),
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-4 unauthorized Signal in CreateTask must return uniform ErrCommandNotFound, got %v", err)
	}

	// Create main Incidents & Tasks for P1-1..P1-4 testing!
	incMainRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p1-main", Title: "Main", Priority: "p1", AlertIDs: []string{"al-p14"},
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "main",
	})
	if err != nil {
		t.Fatalf("CreateIncident main: %v", err)
	}
	incMain := incMainRes.Incident
	incSecretRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p1-secret", Title: "Secret", Priority: "p1", AlertIDs: []string{"al-p14"},
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "secret",
	})
	if err != nil {
		t.Fatalf("CreateIncident secret: %v", err)
	}
	incSecret := incSecretRes.Incident
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incSecret.IncidentID)

	// P1-4(5): Improvement existence oracle — revoked Incident vs missing Incident both return uniform ErrCommandNotFound!
	if _, err := f.tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-imp-rev", Title: "Imp", ExpectedResult: "E", SourceKind: "improvement", SourceID: incSecret.IncidentID,
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-4 revoked improvement Incident must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, err := f.tskSvc.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-imp-miss", Title: "Imp", ExpectedResult: "E", SourceKind: "improvement", SourceID: "inc-nope",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-4 missing improvement Incident must return ErrCommandNotFound, got %v", err)
	}

	// P1-4(3): Signal-sourced Task & Incident-Signal Task MUST strip Severity/Confidence for alert-only caller!
	tskSig, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-p14-sig", Title: "Sig Task", ExpectedResult: "E", SourceKind: "alert", SourceID: "sig-p14",
		SourceFreshness: freshOwnerSource(now, "siem"),
	})
	if err != nil {
		t.Fatalf("CreateTask sig: %v", err)
	}
	f.store.mu.Lock()
	tsCopy := f.store.tasks[cmdScopedKey{"tenant-a", "prod", tskSig.TaskID}]
	tsCopy.Factors.Severity = &Dimension{Value: "critical", Source: "siem", ObservedAt: now.Format(time.RFC3339Nano)}
	tsCopy.Factors.Confidence = &Dimension{Value: "0.95", Source: "siem", ObservedAt: now.Format(time.RFC3339Nano)}
	f.store.tasks[cmdScopedKey{"tenant-a", "prod", tskSig.TaskID}] = tsCopy
	_ = f.store.persistLocked()
	f.store.mu.Unlock()
	if fac, err := f.owner.ReadAuthorizedFactors(ctx, "alert-only", "tenant-a", "prod", Task, tskSig.TaskID); err != nil || fac.Severity != nil || fac.Confidence != nil {
		t.Fatalf("P1-4 ReadAuthorizedFactors on signal Task leaked severity/confidence to alert-only: %+v err=%v", fac, err)
	}
	if updFac, err := f.prioSvc.UpdateCommandFactors(ctx, alertOnly, UpdateCommandFactorsRequest{
		Kind: Task, ObjectID: tskSig.TaskID, ExpectedRevision: tskSig.Revision, Priority: "p1", Rationale: "alert-only update",
	}); err != nil || updFac.Severity != nil || updFac.Confidence != nil {
		t.Fatalf("P1-4 UpdateCommandFactors on signal Task leaked severity/confidence to alert-only: %+v err=%v", updFac, err)
	}
	// Per-object Alert revocation masks Alert ID & Severity/Confidence in maskIncidentRecordLive & ReadAuthorizedFactors!
	f.owner.RevokeObject("tenant-a", "prod", "alert", "al-p14")
	if maskedInc, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incMain.IncidentID, ExpectedRevision: incMain.Revision, TargetState: IncidentTriaged, Rationale: "triage check mask",
	}); err != nil || len(maskedInc.AlertIDs) != 0 || maskedInc.Factors.Severity != nil {
		t.Fatalf("P1-4 revoked alert must be masked on Incident: alerts=%v sev=%v err=%v", maskedInc.AlertIDs, maskedInc.Factors.Severity, err)
	} else {
		incMain = maskedInc
	}
	if fac, err := f.owner.ReadAuthorizedFactors(ctx, "alice", "tenant-a", "prod", Incident, incMain.IncidentID); err != nil || fac.Severity != nil {
		t.Fatalf("P1-4 ReadAuthorizedFactors must mask revoked alert severity: %+v err=%v", fac, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", "alert", "al-p14")

	// P1-4(1) & (2): maskTaskRecordLive filters revoked DependsOnTaskIDs AND masks improvement/sla SourceID!
	tskDepSecret, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-dep-secret", Title: "Dep Secret", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(now, "command"),
	})
	tskDepMain, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-dep-main", Title: "Dep Main", ExpectedResult: "E", SourceKind: "improvement", SourceID: incMain.IncidentID,
		SourceFreshness: freshOwnerSource(now, "command"),
	})
	if _, err := f.tskSvc.AddDependency(ctx, alice, tskDepMain.TaskID, liveTargetRev(f.tskSvc.store, alice, Task, tskDepMain.TaskID), tskDepSecret.TaskID, "add dep"); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}
	// P3-6: CloseTask with uncompleted dependency MUST NOT leak depID in error message!
	curDepMain, _ := f.store.GetTask("tenant-a", "prod", tskDepMain.TaskID)
	if _, err := f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tskDepMain.TaskID, ExpectedRevision: curDepMain.Revision, TerminalState: TaskDone, Outcome: "done", CloseReason: "try",
	}); !errors.Is(err, ErrCommandInvariant) || strings.Contains(err.Error(), tskDepSecret.TaskID) {
		t.Fatalf("P3-6 CloseTask error must not disclose depID: %v", err)
	}
	// Revoke dependency task & improvement source Incident -> maskTaskRecordLive strips BOTH DependsOnTaskIDs and SourceID!
	f.owner.RevokeObject("tenant-a", "prod", string(Task), tskDepSecret.TaskID)
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incMain.IncidentID)
	if maskedTsk, err := f.tskSvc.TransitionTask(ctx, alice, tskDepMain.TaskID, curDepMain.Revision, TaskInProgress, "", "mask check"); err != nil || len(maskedTsk.DependsOnTaskIDs) != 0 || maskedTsk.SourceID != "" {
		t.Fatalf("P1-4 maskTaskRecordLive must strip revoked dep & improvement SourceID: deps=%v source=%q err=%v", maskedTsk.DependsOnTaskIDs, maskedTsk.SourceID, err)
	}
	// Also test sla SourceKind masking when target Incident is revoked (even with PermSettingsTenantRead)!
	tskSLA := CommandTaskRecord{
		TaskID: "tsk-sla-mask", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceKind: "sla", SourceID: incMain.IncidentID, IncidentID: incMain.IncidentID,
	}
	if maskedSLA, err := maskTaskRecordLive(ctx, f.owner, f.store, alice, tskSLA); err != nil || maskedSLA.SourceID != "" || maskedSLA.IncidentID != "" {
		t.Fatalf("P1-4 maskTaskRecordLive must mask revoked sla SourceID: %+v err=%v", maskedSLA, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Task), tskDepSecret.TaskID)
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Incident), incMain.IncidentID)

	// P1-2: TransitionIncident DuplicateOfID live ACL (uniform ErrCommandNotFound anti-oracle) & maskIncidentRecordLive DuplicateOfID masking!
	incDupSrcRes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-dup-src", Title: "Dup Src", Priority: "p2",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "dup",
	})
	incDupSrc := incDupSrcRes.Incident
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incDupSrc.IncidentID, ExpectedRevision: incDupSrc.Revision, TargetState: IncidentClosed,
		DuplicateOfID: incSecret.IncidentID, Rationale: "probe secret dup",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-2 revoked DuplicateOfID must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incDupSrc.IncidentID, ExpectedRevision: incDupSrc.Revision, TargetState: IncidentClosed,
		DuplicateOfID: "inc-nonexistent-dup", Rationale: "probe missing dup",
	}); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-2 missing DuplicateOfID must return ErrCommandNotFound, got %v", err)
	}
	// Close as duplicate of incMain, then revoke incMain and verify maskIncidentRecordLive clears DuplicateOfID!
	dupClosed, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incDupSrc.IncidentID, ExpectedRevision: incDupSrc.Revision, TargetState: IncidentClosed,
		DuplicateOfID: incMain.IncidentID, Rationale: "legit dup",
	})
	if err != nil || dupClosed.DuplicateOfID != incMain.IncidentID {
		t.Fatalf("legit duplicate close failed: %+v err=%v", dupClosed, err)
	}
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incMain.IncidentID)
	if maskedDup, err := maskIncidentRecordLive(ctx, f.owner, f.store, alice, dupClosed); err != nil || maskedDup.DuplicateOfID != "" {
		t.Fatalf("P1-2 maskIncidentRecordLive must clear revoked DuplicateOfID: %+v err=%v", maskedDup, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Incident), incMain.IncidentID)

	// P1-2: InvalidateRelation live endpoint ACL & external domain perms (zero leak on denial)!
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, incMain.IncidentID, "", "Case Rel", "Obj", "rel"); err != nil {
		t.Fatalf("OpenOrLinkInvestigateCase: %v", err)
	}
	var incCaseRelID string
	for _, r := range f.store.ListRelations("tenant-a", "prod") {
		if r.RelationType == "incident-case" && r.FromID == incMain.IncidentID && r.Status == "active" {
			incCaseRelID = r.RelationID
		}
	}
	if incCaseRelID == "" {
		t.Fatal("expected active incident-case relation")
	}
	// Revoked From endpoint -> uniform ErrCommandNotFound & empty record!
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incMain.IncidentID)
	if leaked, err := f.tskSvc.InvalidateRelation(ctx, alice, incCaseRelID, "revoked probe"); !errors.Is(err, ErrCommandNotFound) || leaked.FromID != "" || leaked.ToID != "" {
		t.Fatalf("P1-2 revoked InvalidateRelation must fail uniform ErrCommandNotFound without leak: %+v err=%v", leaked, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Incident), incMain.IncidentID)
	// Caller lacking PermInvestigateCaseRead (alert-only) -> ErrCommandUnauthorized without leak!
	if leaked, err := f.tskSvc.InvalidateRelation(ctx, alertOnly, incCaseRelID, "no inv perm"); !errors.Is(err, ErrCommandUnauthorized) || leaked.ToID != "" {
		t.Fatalf("P1-2 InvalidateRelation without external Investigate read perm must fail ErrCommandUnauthorized: %+v err=%v", leaked, err)
	}

	// P1-1: ReconcileOutboxEntry live target ACL, external-domain perm, cross-actor deny, audit trail, & full rollback!
	escP11, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationInvestigate, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "p11 esc",
	})
	if err != nil {
		t.Fatalf("CreateEscalation p11: %v", err)
	}
	// Inject real Phase-3 persist failure via beforePersist after Phase-2.5 persists "dispatched"!
	f.store.mu.Lock()
	p3Calls := 0
	f.store.beforePersist = func() error {
		p3Calls++
		if p3Calls == 3 { // 1=Phase1 pending, 2=Phase2.5 dispatched, 3=Phase3 commit!
			return errors.New("injected phase3 disk fail")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escP11.EscalationID, "", "P11 Case", "Obj", "handoff"); err == nil {
		t.Fatal("expected injected Phase-3 failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	var p11OBID string
	for _, ob := range f.store.outbox {
		if ob.EscalationID == escP11.EscalationID && ob.Kind == "investigate-case-handoff" {
			p11OBID = ob.OutboxID
		}
	}
	f.store.mu.Unlock()
	if p11OBID == "" {
		t.Fatal("expected durable dispatched outbox entry after Phase-3 failure")
	}
	// Revoked target -> uniform ErrCommandNotFound & zero ExternalRef leak!
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incMain.IncidentID)
	if leaked, err := f.incSvc.ReconcileOutboxEntry(ctx, bob, p11OBID); !errors.Is(err, ErrCommandNotFound) || leaked.ExternalRef != "" {
		t.Fatalf("P1-1 revoked target ReconcileOutboxEntry must fail uniform ErrCommandNotFound without leak: %+v err=%v", leaked, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Incident), incMain.IncidentID)
	// Missing Investigate perm -> ErrCommandUnauthorized!
	if leaked, err := f.incSvc.ReconcileOutboxEntry(ctx, alertOnly, p11OBID); !errors.Is(err, ErrCommandUnauthorized) || leaked.ExternalRef != "" {
		t.Fatalf("P1-1 missing Investigate perm must fail ErrCommandUnauthorized without leak: %+v err=%v", leaked, err)
	}
	// Wrong actor (charlie) -> ErrCommandUnauthorized!
	if leaked, err := f.incSvc.ReconcileOutboxEntry(ctx, charlie, p11OBID); !errors.Is(err, ErrCommandUnauthorized) || leaked.ExternalRef != "" {
		t.Fatalf("P1-1 wrong actor must fail ErrCommandUnauthorized without leak: %+v err=%v", leaked, err)
	}
	// Rollback on persist failure inside ReconcileOutboxEntry (outbox, incident, escalation, relations all rolled back)!
	relCountBefore := len(f.store.ListRelations("tenant-a", "prod"))
	f.store.mu.Lock()
	f.store.beforePersist = func() error { return errors.New("reconcile disk fail") }
	f.store.mu.Unlock()
	if _, err := f.incSvc.ReconcileOutboxEntry(ctx, bob, p11OBID); err == nil {
		t.Fatal("expected ReconcileOutboxEntry persist failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()
	if len(f.store.ListRelations("tenant-a", "prod")) != relCountBefore {
		t.Fatalf("P1-1 ReconcileOutboxEntry failed to roll back relations")
	}
	// Genuine reconcile by bob succeeds and appends audit trail on BOTH Incident and Escalation!
	reconciledOB, err := f.incSvc.ReconcileOutboxEntry(ctx, bob, p11OBID)
	if err != nil || reconciledOB.State != "reconciled" || reconciledOB.ExternalRef == "" {
		t.Fatalf("P1-1 legitimate ReconcileOutboxEntry failed: %+v err=%v", reconciledOB, err)
	}
	incAfterRec, _ := f.store.GetIncident("tenant-a", "prod", incMain.IncidentID)
	if incAfterRec.AuditTrail[len(incAfterRec.AuditTrail)-1].Action != "incident.reconcile-outbox-case" {
		t.Fatalf("P1-1 expected reconcile audit entry on Incident, got %+v", incAfterRec.AuditTrail[len(incAfterRec.AuditTrail)-1])
	}

	// P1-3: EscalationService ACL ordering (zero existence/type/state/revision/deadline oracle), closed/stale Send & Accept, third-party hijack, & P3-1 cancellation recipient!
	escDraft, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationHierarchical, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "draft p13", Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateEscalation draft: %v", err)
	}
	// Revoke incMain -> EVERY Escalation mutation returns uniform ErrCommandNotFound EVEN WITH wrong Type/State/Revision!
	f.owner.RevokeObject("tenant-a", "prod", string(Incident), incMain.IncidentID)
	if _, err := f.escSvc.SendEscalation(ctx, bob, escDraft.EscalationID, 999, now.Add(-time.Hour), "oracle"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-3 revoked SendEscalation must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, err := f.escSvc.AcceptEscalation(ctx, charlie, escDraft.EscalationID, liveEscRev(f.escSvc.store, charlie, escDraft.EscalationID), false, "oracle"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-3 revoked AcceptEscalation must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, charlie, escDraft.EscalationID, liveEscRev(f.escSvc.store, charlie, escDraft.EscalationID), EscalationDeclined, "oracle"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-3 revoked DeclineOrReturnEscalation must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, charlie, escDraft.EscalationID, "", "T", "O", "oracle"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-3 revoked HandoffToInvestigate must return uniform ErrCommandNotFound, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, charlie, escDraft.EscalationID, "act", "scope", "oracle"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("P1-3 revoked SubmitGovernActionRequest must return uniform ErrCommandNotFound, got %v", err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Incident), incMain.IncidentID)

	// SendEscalation rejects stale target!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, incMain.IncidentID, liveTargetRev(f.incSvc.store, ownerSvc, Incident, incMain.IncidentID), SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale for send")
	if _, err := f.escSvc.SendEscalation(ctx, alice, escDraft.EscalationID, escDraft.Revision, now.Add(time.Hour), "stale send"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("P1-3 SendEscalation on stale target must fail ErrCommandStaleMutation, got %v", err)
	}
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, incMain.IncidentID, liveTargetRev(f.incSvc.store, ownerSvc, Incident, incMain.IncidentID), *freshOwnerSource(now, "edr"), "fresh")
	sentEsc, err := f.escSvc.SendEscalation(ctx, alice, escDraft.EscalationID, escDraft.Revision, now.Add(time.Hour), "fresh send")
	if err != nil || sentEsc.State != EscalationSent {
		t.Fatalf("SendEscalation fresh: %+v err=%v", sentEsc, err)
	}
	// P3-1: Cancelling an escalation notifies TargetRecipientRef ("bob"), NOT InitiatedBy ("alice")!
	cancEsc, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, sentEsc.EscalationID, liveEscRev(f.escSvc.store, alice, sentEsc.EscalationID), EscalationCancelled, "cancel test")
	if err != nil || cancEsc.Notifications[len(cancEsc.Notifications)-1].RecipientRef != "bob" {
		t.Fatalf("P3-1 EscalationCancelled must notify bob, got %+v err=%v", cancEsc.Notifications, err)
	}
	// Third-party hijack on EscalationAccepted for BOTH HandoffToInvestigate and SubmitGovernActionRequest MUST fail ErrCommandUnauthorized!
	escInvAcc, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationInvestigate, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "inv acc",
	})
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, escInvAcc.EscalationID, liveEscRev(f.escSvc.store, bob, escInvAcc.EscalationID), false, "bob accepts"); err != nil {
		t.Fatalf("AcceptEscalation inv: %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, charlie, escInvAcc.EscalationID, "", "Hijack", "Obj", "hijack"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("P1-3 third-party HandoffToInvestigate on EscalationAccepted must fail ErrCommandUnauthorized, got %v", err)
	}
	escGovAcc, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationGovern, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "gov acc",
	})
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, escGovAcc.EscalationID, liveEscRev(f.escSvc.store, bob, escGovAcc.EscalationID), false, "bob accepts gov"); err != nil {
		t.Fatalf("AcceptEscalation gov: %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, charlie, escGovAcc.EscalationID, "isolate", "host-1", "hijack"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("P1-3 third-party SubmitGovernActionRequest on EscalationAccepted must fail ErrCommandUnauthorized, got %v", err)
	}
	// SendEscalation & AcceptEscalation(takeOwnership: false) reject closed/resolved targets!
	escClosedDraft, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationFunctional, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "draft before close", Draft: true,
	})
	escClosedSent, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incMain.IncidentID, Type: EscalationFunctional, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "sent before close",
	})
	curMain, _ := f.store.GetIncident("tenant-a", "prod", incMain.IncidentID)
	if _, err := f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incMain.IncidentID, ExpectedRevision: curMain.Revision, TargetState: IncidentResolved, Rationale: "resolve",
	}); err != nil {
		t.Fatalf("resolve incMain: %v", err)
	}
	if _, err := f.escSvc.SendEscalation(ctx, alice, escClosedDraft.EscalationID, escClosedDraft.Revision, now.Add(time.Hour), "resolved"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("P1-3 SendEscalation on resolved incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, escClosedSent.EscalationID, liveEscRev(f.escSvc.store, bob, escClosedSent.EscalationID), false, "resolved"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("P1-3 AcceptEscalation(takeOwnership=false) on resolved incident must fail ErrCommandInvariant, got %v", err)
	}
}

// TestLot6_L2R1_P1_5_To_P1_7_And_P2_RealFailureInjectionAndInvariants exercises real Phase-3 failure injection,
// real mid-batch Bulk crash/recovery, assignment revision/team invariants, and P2-1..P2-5 invariants.
func TestLot6_L2R1_P1_5_To_P1_7_And_P2_RealFailureInjectionAndInvariants(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	// Configure strict team ("strict-team") containing ONLY "alice" (NOT "bob")!
	f.idRes.SetTeam(ResolvedCommandTeam{
		TeamRef: "strict-team", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, Eligible: true, MemberRefs: []string{"alice"},
	})

	// P1-6: Assign stale proposal rejection, DeclineAssignmentProposal exact errors, & effective team membership!
	incAsgnRes, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p16", Title: "P16", Priority: "p2",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "p16",
	})
	if err != nil {
		t.Fatalf("create inc-p16: %v", err)
	}
	incAsgn := incAsgnRes.Incident
	// Assign alice + strict-team!
	revAfterTeam, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: incAsgn.IncidentID, ExpectedRevision: incAsgn.Revision,
		NewOwner: "alice", NewTeam: "strict-team", Rationale: "assign strict team",
	})
	if err != nil {
		t.Fatalf("assign strict-team: %v", err)
	}
	// P1-6: Assigning bob with NewTeam == "" MUST validate against existing TeamRef ("strict-team") and FAIL!
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: incAsgn.IncidentID, ExpectedRevision: revAfterTeam,
		NewOwner: "bob", NewTeam: "", Rationale: "bypass team membership",
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P1-6 Assign non-member bob with empty NewTeam must fail ErrCommandConflict, got %v", err)
	}
	// AcceptEscalation(takeOwnership: true) for non-member bob on strict-team Incident MUST ALSO fail ErrCommandConflict!
	escTeam, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incAsgn.IncidentID, Type: EscalationHierarchical, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "team esc",
	})
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, escTeam.EscalationID, liveEscRev(f.escSvc.store, bob, escTeam.EscalationID), true, "take over strict-team"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P1-6 AcceptEscalation(takeOwnership=true) for non-member must fail ErrCommandConflict, got %v", err)
	}
	// Proposal revision drift: ProposeAssignment for alice at revAfterTeam -> mutate priority -> Assign with stale ProposalID MUST fail ErrCommandConflict!
	prop, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: incAsgn.IncidentID, ExpectedRevision: revAfterTeam,
		ProposedOwner: "alice", ProposedTeam: "strict-team", Rationale: "prop",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment: %v", err)
	}
	// DeclineAssignmentProposal by non-recipient bob returns exact ErrCommandUnauthorized (NOT ErrCommandNotFound)!
	if err := f.asgnSvc.DeclineAssignmentProposal(ctx, bob, Incident, incAsgn.IncidentID, revAfterTeam+1, prop.ProposalID, "hijack decline"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("P1-6 non-recipient DeclineAssignmentProposal must return ErrCommandUnauthorized, got %v", err)
	}
	// Drift revision by updating priority (does NOT supersede proposal, increments revision)!
	_, revAfterPrio, err := f.prioSvc.UpdateCommandFactorsWithRevision(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Incident, ObjectID: incAsgn.IncidentID, ExpectedRevision: revAfterTeam + 1, Priority: "p1", Rationale: "drift rev",
	})
	if err != nil {
		t.Fatalf("drift revision: %v", err)
	}
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: incAsgn.IncidentID, ExpectedRevision: revAfterPrio,
		NewOwner: "alice", NewTeam: "strict-team", ProposalID: prop.ProposalID, Rationale: "stale prop",
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P1-6 Assign with stale ProposalID after revision drift must fail ErrCommandConflict, got %v", err)
	}
	// Decline stale proposal after revision drift returns exact ErrCommandConflict; fresh proposal declines once then conflicts!
	if err := f.asgnSvc.DeclineAssignmentProposal(ctx, alice, Incident, incAsgn.IncidentID, revAfterPrio, prop.ProposalID, "decline stale"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P1-6 stale DeclineAssignmentProposal must return ErrCommandConflict, got %v", err)
	}
	prop2, err := f.asgnSvc.ProposeAssignment(ctx, alice, ProposeAssignmentRequest{
		Kind: Incident, TargetID: incAsgn.IncidentID, ExpectedRevision: revAfterPrio,
		ProposedOwner: "alice", ProposedTeam: "strict-team", Rationale: "prop2",
	})
	if err != nil {
		t.Fatalf("ProposeAssignment prop2: %v", err)
	}
	if err := f.asgnSvc.DeclineAssignmentProposal(ctx, alice, Incident, incAsgn.IncidentID, revAfterPrio+1, prop2.ProposalID, "decline once"); err != nil {
		t.Fatalf("DeclineAssignmentProposal: %v", err)
	}
	if err := f.asgnSvc.DeclineAssignmentProposal(ctx, alice, Incident, incAsgn.IncidentID, revAfterPrio+2, prop2.ProposalID, "decline twice"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P1-6 double DeclineAssignmentProposal must return ErrCommandConflict, got %v", err)
	}

	// P1-5 & P1-7: REAL Phase-3 commit failure after Phase-2.5 "dispatched" on OpenOrLinkInvestigateCase & Escalation.SubmitGovernActionRequest + Idempotent Retry!
	incOB1Res, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p17-ob1", Title: "OB1", Priority: "p1",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "ob1",
	})
	incOB1 := incOB1Res.Incident
	caseCallsBefore := f.casePort.nextNum
	f.store.mu.Lock()
	writeSeq := 0
	f.store.beforePersist = func() error {
		writeSeq++
		if writeSeq == 3 { // 1=Phase1 pending, 2=Phase2.5 dispatched, 3=Phase3 commit!
			return errors.New("injected phase3 open-case failure")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, incOB1.IncidentID, "", "Real Phase3 Case", "Obj", "real fail"); err == nil {
		t.Fatal("expected Phase-3 OpenOrLinkInvestigateCase persist failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()
	if f.casePort.nextNum != caseCallsBefore+1 {
		t.Fatalf("expected exactly 1 external case call before Phase-3 failure, got %d", f.casePort.nextNum-caseCallsBefore)
	}
	// Disk reload proves outbox is "dispatched" with ExternalRef AND Incident/relations were cleanly rolled back!
	reloadedStore1, err := NewFileCommandStore(f.storePath)
	if err != nil {
		t.Fatalf("reload store after Phase-3 fail: %v", err)
	}
	if incCheck, _ := reloadedStore1.GetIncident("tenant-a", "prod", incOB1.IncidentID); len(incCheck.LinkedCaseIDs) != 0 {
		t.Fatalf("P1-5 Incident LinkedCaseIDs must be empty after Phase-3 rollback, got %v", incCheck.LinkedCaseIDs)
	}
	// Idempotent retry on reloaded service skips Phase-2 (0 additional external case calls!) and reconciles cleanly!
	relOwner1, _ := NewCanonicalCommandOwner(reloadedStore1, f.auth, f.casePort)
	relIncSvc1, _ := NewIncidentService(reloadedStore1, f.pol, f.casePort, f.govPort)
	relIncSvc1.WithAuthorizer(relOwner1)
	retryRes, err := relIncSvc1.OpenOrLinkInvestigateCase(ctx, alice, incOB1.IncidentID, "", "Real Phase3 Case", "Obj", "real fail")
	if err != nil || retryRes.CaseID == "" || f.casePort.nextNum != caseCallsBefore+1 {
		t.Fatalf("P1-7 idempotent retry after Phase-3 failure must reuse dispatched ExternalRef with 0 extra calls: res=%+v calls=%d err=%v", retryRes, f.casePort.nextNum-caseCallsBefore, err)
	}
	// P1-5: Cross-actor outbox isolation — bob submitting identical OpenOrLinkInvestigateCase with empty CorrelationID does NOT reuse alice's outbox!
	bobRes, err := relIncSvc1.OpenOrLinkInvestigateCase(ctx, bob, incOB1.IncidentID, "", "Real Phase3 Case", "Obj", "real fail")
	if err != nil || bobRes.CaseID == retryRes.CaseID {
		t.Fatalf("P1-5 cross-actor outbox collision: bob got alice's case %+v vs %+v err=%v", bobRes, retryRes, err)
	}

	// P1-7 & P2-4: REAL ExecuteBulkAction mid-batch interruption via store.beforePersist (item 1, intermediate item 2, and finalization)!
	for _, id := range []string{"inc-bk-1", "inc-bk-2", "inc-bk-3"} {
		if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
			IncidentID: id, Title: "Bulk " + id, Priority: "p2",
			SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "bk",
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	// Scenario A: Crash after item 1 succeeds (item 2 checkpoint persist fails)!
	prevA, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{
		{Kind: Incident, ID: "inc-bk-1"}, {Kind: Incident, ID: "inc-bk-2"}, {Kind: Incident, ID: "inc-bk-3"},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction A: %v", err)
	}
	f.store.mu.Lock()
	bkWrites := 0
	f.store.beforePersist = func() error {
		bkWrites++
		// 1=Phase1 executing, 2=item1 atomic mut+ckpt, 3=item2 atomic mut+ckpt FAIL!
		if bkWrites == 3 {
			return errors.New("injected crash on item2 atomic commit")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, prevA.PreviewID, "real crash A", ""); err == nil {
		t.Fatal("expected injected bulk checkpoint failure on item 2")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()
	// Reload from disk -> find the "executing" BulkJob!
	diskStoreA, err := NewFileCommandStore(f.storePath)
	if err != nil {
		t.Fatalf("reload diskStoreA: %v", err)
	}
	var execJobID string
	for _, j := range diskStoreA.bulkJobs {
		if j.PreviewID == prevA.PreviewID {
			execJobID = j.JobID
		}
	}
	if execJobID == "" {
		t.Fatal("expected durable executing BulkJob on disk after real interruption")
	}
	diskOwnerA, _ := NewCanonicalCommandOwner(diskStoreA, f.auth, f.casePort)
	diskBulkA, _ := NewBulkService(diskStoreA, diskOwnerA, f.pol, f.expPort)
	diskBulkA.WithIdentityResolver(f.idRes)
	// P2-4: PreviewRetryFailedItems MUST reject unrecovered "executing" job!
	if _, err := diskBulkA.PreviewRetryFailedItems(ctx, alice, execJobID, BulkUpdatePriority, "p0"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P2-4 PreviewRetryFailedItems on executing job must fail ErrCommandConflict, got %v", err)
	}
	// RecoverInterruptedBulkJob -> partial-success (item 1 succeeded, items 2 & 3 interrupted)!
	recA, err := diskBulkA.RecoverInterruptedBulkJob(ctx, alice, execJobID, "recovered after crash")
	if err != nil || recA.State != "partial-success" || recA.Results[0].Status != "succeeded" || recA.Results[1].Status != "interrupted" || recA.Results[2].Status != "interrupted" {
		t.Fatalf("P1-7 RecoverInterruptedBulkJob A: %+v err=%v", recA, err)
	}
	// Retry selects ONLY items 2 & 3, NOT item 1!
	retryPrevA, err := diskBulkA.PreviewRetryFailedItems(ctx, alice, execJobID, BulkUpdatePriority, "p0")
	if err != nil || len(retryPrevA.Included) != 2 {
		t.Fatalf("P1-7 retry preview A expected 2 items, got %+v err=%v", retryPrevA, err)
	}
	inc1BeforeRetry, _ := diskStoreA.GetIncident("tenant-a", "prod", "inc-bk-1")
	retryJobA, err := diskBulkA.ExecuteBulkAction(ctx, alice, retryPrevA.PreviewID, "resume A", execJobID)
	if err != nil || retryJobA.State != "completed" {
		t.Fatalf("P1-7 retry execute A: %+v err=%v", retryJobA, err)
	}
	inc1AfterRetry, _ := diskStoreA.GetIncident("tenant-a", "prod", "inc-bk-1")
	if inc1AfterRetry.Revision != inc1BeforeRetry.Revision {
		t.Fatalf("P1-7 item 1 must NOT be double-mutated on retry: before=%d after=%d", inc1BeforeRetry.Revision, inc1AfterRetry.Revision)
	}

	// Scenario B: Crash right before finalization (after ALL items succeeded) -> RecoverInterruptedBulkJob transitions to "completed"!
	prevB, err := diskBulkA.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p1", []BulkTarget{
		{Kind: Incident, ID: "inc-bk-1"}, {Kind: Incident, ID: "inc-bk-2"},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction B: %v", err)
	}
	diskStoreA.mu.Lock()
	finWrites := 0
	diskStoreA.beforePersist = func() error {
		finWrites++
		// 1=executing, 2=item1 atomic mut+ckpt, 3=item2 atomic mut+ckpt, 4=finalize FAIL!
		if finWrites == 4 {
			return errors.New("injected crash on finalize")
		}
		return nil
	}
	diskStoreA.mu.Unlock()
	if _, err := diskBulkA.ExecuteBulkAction(ctx, alice, prevB.PreviewID, "crash before finalize", ""); err == nil {
		t.Fatal("expected injected finalize crash")
	}
	diskStoreA.mu.Lock()
	diskStoreA.beforePersist = nil
	var finJobID string
	for _, j := range diskStoreA.bulkJobs {
		if j.PreviewID == prevB.PreviewID {
			finJobID = j.JobID
		}
	}
	diskStoreA.mu.Unlock()
	recB, err := diskBulkA.RecoverInterruptedBulkJob(ctx, alice, finJobID, "recover pre-finalize")
	if err != nil || recB.State != "completed" {
		t.Fatalf("P1-7 crash before finalization after all items succeeded must recover to completed, got %+v err=%v", recB, err)
	}

	// P2-1: freshness.go ExpiresAt <= ObservedAt rejection AND expired ExpiresAt -> "stale" in sourceFreshness / EvaluateItemFreshness!
	badExpSF := SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano),
		ExpiresAt: now.Add(-time.Second).Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 600,
	}
	if _, err := sourceFreshness(&badExpSF, now); !errors.Is(err, errFreshness) {
		t.Fatalf("P2-1 ExpiresAt <= ObservedAt must fail errFreshness, got %v", err)
	}
	expiredSF := SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano),
		ExpiresAt: now.Add(-1 * time.Second).Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 3600, StaleAfterSeconds: 7200,
	}
	if res, err := sourceFreshness(&expiredSF, now); err != nil || res.State != "stale" {
		t.Fatalf("P2-1 expired ExpiresAt with age < AgingAfterSeconds must evaluate to stale, got %+v err=%v", res, err)
	}
	unavailExpiredSF := expiredSF
	unavailExpiredSF.Health = "unavailable"
	if res, err := sourceFreshness(&unavailExpiredSF, now); err != nil || res.State != "source-unavailable" {
		t.Fatalf("P2-1 unavailable health must stay source-unavailable even when expired, got %+v err=%v", res, err)
	}

	// P2-2: PauseSLA rejects resolved & breached, PauseSLAWithRevision/ResumeSLAWithRevision CAS, overlapping pauses rejected & clamped!
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, SLAPolicyRecord{
		PolicyID: "pol-p22", Version: "v1", PolicySource: "settings", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 600,
		AtRiskThresholdSeconds: 120, ApproachingSeconds: 300, Applicable: true, PauseAllowed: true,
	}); err != nil {
		t.Fatalf("RegisterPolicy pol-p22: %v", err)
	}
	incSLARes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p22", Title: "SLA P22", Priority: "p1",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "p22",
	})
	incSLA := incSLARes.Incident
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Incident, incSLA.IncidentID, incSLA.Revision, "pol-p22", "v1", "pin"); err != nil {
		t.Fatalf("AttachPolicyVersion: %v", err)
	}
	// PauseSLAWithRevision rev=0 invalid, wrong rev conflicts, valid rev succeeds!
	if _, err := f.slaSvc.PauseSLAWithRevision(ctx, alice, Incident, incSLA.IncidentID, 0, "UTC", "bad rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("P2-2 PauseSLAWithRevision rev=0 must fail ErrCommandInvalidInput, got %v", err)
	}
	if _, err := f.slaSvc.PauseSLAWithRevision(ctx, alice, Incident, incSLA.IncidentID, 999, "UTC", "stale rev"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("P2-2 PauseSLAWithRevision stale rev must fail ErrCommandConflict, got %v", err)
	}
	curSLA, _ := f.store.GetIncident("tenant-a", "prod", incSLA.IncidentID)
	if ps, err := f.slaSvc.PauseSLAWithRevision(ctx, alice, Incident, incSLA.IncidentID, curSLA.Revision, "UTC", "wait vendor"); err != nil || ps.State != "paused" {
		t.Fatalf("P2-2 PauseSLAWithRevision valid: %+v err=%v", ps, err)
	}
	if _, err := f.slaSvc.ResumeSLAWithRevision(ctx, alice, Incident, incSLA.IncidentID, 0, "bad rev"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("P2-2 ResumeSLAWithRevision rev=0 must fail ErrCommandInvalidInput, got %v", err)
	}
	curSLA2, _ := f.store.GetIncident("tenant-a", "prod", incSLA.IncidentID)
	if rs, err := f.slaSvc.ResumeSLAWithRevision(ctx, alice, Incident, incSLA.IncidentID, curSLA2.Revision, "resumed"); err != nil || rs.State != "healthy" {
		t.Fatalf("P2-2 ResumeSLAWithRevision valid: %+v err=%v", rs, err)
	}
	// Breach SLA by advancing clock past 600s -> PauseSLA MUST be rejected (cannot mask breached as paused)!
	tBreach := now.Add(20 * time.Minute)
	f.slaSvc.now = func() time.Time { return tBreach }
	f.incSvc.now = func() time.Time { return tBreach }
	if err := f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, incSLA.IncidentID, liveTargetRev(f.incSvc.store, ownerSvc, Incident, incSLA.IncidentID), *freshOwnerSource(tBreach, "edr"), "fresh at breach"); err != nil {
		t.Fatalf("UpdateSourceFreshness at breach: %v", err)
	}
	if _, err := f.slaSvc.PauseSLA(ctx, alice, Incident, incSLA.IncidentID, liveTargetRev(f.slaSvc.store, alice, Incident, incSLA.IncidentID), "UTC", "mask breach"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("P2-2 PauseSLA on breached SLA must fail ErrCommandInvariant, got %v", err)
	}
	// P3-5: CreateBreachFollowUp sets ToOwner == "Command" on task-source-sla relation!
	fuP22, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, incSLA.IncidentID, liveTargetRev(f.slaSvc.store, alice, Incident, incSLA.IncidentID), "bob", "breach followup")
	if err != nil {
		t.Fatalf("CreateBreachFollowUp p22: %v", err)
	}
	f.incSvc.now = func() time.Time { return now }
	foundSLACmdOwner := false
	for _, r := range f.store.ListRelations("tenant-a", "prod") {
		if r.RelationType == "task-source-sla" && r.FromID == fuP22.Task.TaskID && r.ToOwner == "Command" {
			foundSLACmdOwner = true
		}
	}
	if !foundSLACmdOwner {
		t.Fatal("P3-5 expected task-source-sla relation with ToOwner == Command")
	}
	// Overlapping pauses rejected by validateCommandSLAPauses & merged cleanly by evaluateSLADeterministicV2!
	t1, t2, t3, t4 := now.Add(time.Minute), now.Add(3*time.Minute), now.Add(2*time.Minute), now.Add(4*time.Minute)
	if err := validateCommandSLAPauses([]SLAPauseInterval{{PausedAt: t1, ResumedAt: &t2}, {PausedAt: t3, ResumedAt: &t4}}); err == nil {
		t.Fatal("P2-2 validateCommandSLAPauses must reject overlapping pauses")
	}
	polOverlap := SLAPolicyRecord{PolicySource: "s", Version: "v1", CalendarSource: "24x7", Timezone: "UTC", TargetSeconds: 600, AtRiskThresholdSeconds: 60, ApproachingSeconds: 180, Applicable: true}
	// Without overlap merging, 2m+2m=4m paused would make 9m elapsed look like 5m (healthy); merged union is [1m,4m]=3m so 9m-3m=6m -> 4m left (healthy, RemainingSeconds==240, NOT 300)!
	ovEval := evaluateSLADeterministicV2(polOverlap, now, nil, []SLAPauseInterval{{PausedAt: t1, ResumedAt: &t2}, {PausedAt: t3, ResumedAt: &t4}}, now.Add(9*time.Minute))
	if ovEval == nil || ovEval.RemainingSeconds == nil || *ovEval.RemainingSeconds != 240 {
		t.Fatalf("P2-2 evaluateSLADeterministicV2 must merge overlapping pauses (expected 240s remaining), got %+v", ovEval)
	}

	// P2-3: CloseTask, AddDependency, & CreateOrDeduplicateIncident (dedup path) enforce strict freshness!
	tskStale, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-p23-stale", Title: "Stale Task", ExpectedResult: "E", SourceKind: "standalone",
		SourceFreshness: &SourceFreshness{
			Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
			Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
		},
	})
	if err != nil {
		t.Fatalf("create tskStale: %v", err)
	}
	tskOther, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-p23-other", Title: "Other", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(now, "command"),
	})
	if err != nil {
		t.Fatalf("create tskOther: %v", err)
	}
	if _, err := f.tskSvc.AddDependency(ctx, alice, tskStale.TaskID, liveTargetRev(f.tskSvc.store, alice, Task, tskStale.TaskID), tskOther.TaskID, "stale dep"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("P2-3 stale AddDependency must fail ErrCommandStaleMutation, got %v", err)
	}
	if _, err := f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tskStale.TaskID, ExpectedRevision: tskStale.Revision, TerminalState: TaskDone, Outcome: "done", CloseReason: "stale close",
	}); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("P2-3 stale CloseTask must fail ErrCommandStaleMutation, got %v", err)
	}
	// Dedup path on stale Incident must fail ErrCommandStaleMutation!
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-dedup-1", Kind: "alert", DedupKey: "dk-p23", Severity: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-dedup-2", Kind: "alert", DedupKey: "dk-p23", Severity: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	incDedupRes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-p23-dedup", Title: "Dedup", Priority: "p1", DedupKey: "dk-p23", AlertIDs: []string{"al-dedup-1"},
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "dedup",
	})
	incDedup := incDedupRes.Incident
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, incDedup.IncidentID, liveTargetRev(f.incSvc.store, ownerSvc, Incident, incDedup.IncidentID), SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale dedup")
	if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		Title: "Dedup 2", Priority: "p1", DedupKey: "dk-p23", AlertIDs: []string{"al-dedup-2"},
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "dedup 2",
	}); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("P2-3 dedup onto stale Incident must fail ErrCommandStaleMutation, got %v", err)
	}

	// P2-5: AcknowledgeStaleness(Task, createValidationTask: true) persists valid SourceKind=="improvement" + relation & survives reload;
	// validateCommandSnapshotGraph rejects bad SourceKind, asymmetric LinkedTaskIDs, and orphan active Command relations!
	ackTsk, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Task, tskStale.TaskID, liveTargetRev(f.queueSvc.store, alice, Task, tskStale.TaskID), "validate stale task", true)
	if err != nil || ackTsk.ValidationTaskID == "" {
		t.Fatalf("P2-5 AcknowledgeStaleness(Task, true): %+v err=%v", ackTsk, err)
	}
	valTsk, ok := f.store.GetTask("tenant-a", "prod", ackTsk.ValidationTaskID)
	if !ok || valTsk.SourceKind != "improvement" || valTsk.SourceID != tskStale.TaskID {
		t.Fatalf("P2-5 validation task must have canonical SourceKind=improvement: %+v", valTsk)
	}
	if _, err := NewFileCommandStore(f.storePath); err != nil {
		t.Fatalf("P2-5 store reload after AcknowledgeStaleness(Task, true) failed: %v", err)
	}
	badGraphPayloads := []string{
		// Invalid Task SourceKind ("task")
		`{"schema_version":1,"tasks":[{"task_id":"t1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","expected_result":"E","source_kind":"task","source_id":"t0","state":"open","revision":1}]}`,
		// Asymmetric Incident.LinkedTaskIDs (points to task whose IncidentID is empty)
		`{"schema_version":1,"incidents":[{"incident_id":"i1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"I","linked_task_ids":["t1"],"state":"new","revision":1}],"tasks":[{"task_id":"t1","tenant_ref":"t","environment_ref":"prod","deployment_mode":"internal","title":"T","expected_result":"E","source_kind":"standalone","state":"open","revision":1}]}`,
		// Orphan active Command relation (FromID missing)
		`{"schema_version":1,"relations":[{"relation_id":"r1","tenant_ref":"t","environment_ref":"prod","relation_type":"incident-task","from_kind":"Incident","from_id":"i-missing","to_kind":"Task","to_id":"t-missing","to_owner":"Command","status":"active"}]}`,
	}
	for i, raw := range badGraphPayloads {
		cp := filepath.Join(t.TempDir(), fmt.Sprintf("p25-bad-%d.json", i))
		_ = os.WriteFile(cp, []byte(raw), 0o600)
		if _, err := NewFileCommandStore(cp); err == nil {
			t.Fatalf("P2-5 corrupt graph payload %d must fail reload", i)
		}
	}
}

// TestLot6_L2R1_AdversarialBranchesAndRollbackCoverage exercises remaining P1/P2 adversarial
// security & persistence-rollback branches across InvalidateRelation, maskTaskRecordLive,
// Task SLA Pause/Resume, Task SendEscalation, validateCommandSLAPauses, ContestSourceFactor,
// AcknowledgeStaleness, dispatchEscalationNotification, and Phase-2.5/3 outbox rollbacks.
func TestLot6_L2R1_AdversarialBranchesAndRollbackCoverage(t *testing.T) {
	ctx := context.Background()
	f := newLot6Fixture(t)
	now := time.Now().UTC()
	ownerSvc := makeCmdCaller("owner-svc", "tenant-a", "prod", DeploymentInternal)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)
	coordOnly := makeCmdCaller("coord-only", "tenant-a", "prod", DeploymentInternal)
	f.auth.Grant("coord-only", "tenant-a", "prod", PermCommandRead, PermCommandCoordinate, PermIncidentRead)
	noGovRead := makeCmdCaller("no-gov", "tenant-a", "prod", DeploymentInternal)
	f.auth.Grant("no-gov", "tenant-a", "prod", PermCommandRead, PermCommandCoordinate, PermIncidentRead, PermIncidentManage, PermTaskManage)

	// 1. validateCommandSLAPauses exhaustive rejection cases (zero PausedAt, ResumedAt < PausedAt, unresumed non-last, unsorted)!
	t0 := now
	tPrev := now.Add(-time.Minute)
	t1 := now.Add(time.Minute)
	t2 := now.Add(2 * time.Minute)
	if err := validateCommandSLAPauses([]SLAPauseInterval{{}}); err == nil {
		t.Fatal("zero PausedAt must fail")
	}
	if err := validateCommandSLAPauses([]SLAPauseInterval{{PausedAt: t0, ResumedAt: &tPrev}}); err == nil {
		t.Fatal("ResumedAt < PausedAt must fail")
	}
	if err := validateCommandSLAPauses([]SLAPauseInterval{{PausedAt: t0}, {PausedAt: t1}}); err == nil {
		t.Fatal("non-last unresumed pause must fail")
	}
	if err := validateCommandSLAPauses([]SLAPauseInterval{{PausedAt: t2, ResumedAt: &t2}, {PausedAt: t1, ResumedAt: &t2}}); err == nil {
		t.Fatal("unsorted pauses must fail")
	}

	// 2. Task SLA Pause/Resume (including PauseSLAWithRevision/ResumeSLAWithRevision, terminal Task, breached Task, clock skew)!
	if _, err := f.slaSvc.RegisterPolicy(ctx, ownerSvc, SLAPolicyRecord{
		PolicyID: "pol-tsk-cov", Version: "v1", PolicySource: "settings", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 600,
		AtRiskThresholdSeconds: 120, ApproachingSeconds: 300, Applicable: true, PauseAllowed: true,
	}); err != nil {
		t.Fatalf("RegisterPolicy pol-tsk-cov: %v", err)
	}
	tskSLA, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-sla-cov", Title: "Task SLA", ExpectedResult: "E", SourceKind: "standalone",
		SourceFreshness: freshOwnerSource(now, "command"),
	})
	if err != nil {
		t.Fatalf("CreateTask tsk-sla-cov: %v", err)
	}
	if err := f.slaSvc.AttachPolicyVersion(ctx, alice, Task, tskSLA.TaskID, tskSLA.Revision, "pol-tsk-cov", "v1", "pin task sla"); err != nil {
		t.Fatalf("AttachPolicyVersion Task: %v", err)
	}
	curT, _ := f.store.GetTask("tenant-a", "prod", tskSLA.TaskID)
	f.slaSvc.now = func() time.Time { return now.Add(time.Minute) }
	if ps, err := f.slaSvc.PauseSLAWithRevision(ctx, alice, Task, tskSLA.TaskID, curT.Revision, "UTC", "task pause"); err != nil || ps.State != "paused" {
		t.Fatalf("PauseSLAWithRevision Task: %+v err=%v", ps, err)
	}
	// Double pause on Task conflicts!
	curT2, _ := f.store.GetTask("tenant-a", "prod", tskSLA.TaskID)
	if _, err := f.slaSvc.PauseSLAWithRevision(ctx, alice, Task, tskSLA.TaskID, curT2.Revision, "UTC", "double"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double PauseSLA Task must conflict, got %v", err)
	}
	// Clock skew resume (now < PausedAt) -> ErrCommandInvariant!
	f.slaSvc.now = func() time.Time { return now }
	if _, err := f.slaSvc.ResumeSLAWithRevision(ctx, alice, Task, tskSLA.TaskID, curT2.Revision, "clock skew"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("ResumeSLA Task with now < PausedAt must fail ErrCommandInvariant, got %v", err)
	}
	f.slaSvc.now = func() time.Time { return now.Add(2 * time.Minute) }
	if rs, err := f.slaSvc.ResumeSLAWithRevision(ctx, alice, Task, tskSLA.TaskID, curT2.Revision, "task resume"); err != nil || rs.State != "healthy" {
		t.Fatalf("ResumeSLAWithRevision Task: %+v err=%v", rs, err)
	}
	// Double resume conflicts!
	curT3, _ := f.store.GetTask("tenant-a", "prod", tskSLA.TaskID)
	if _, err := f.slaSvc.ResumeSLAWithRevision(ctx, alice, Task, tskSLA.TaskID, curT3.Revision, "double resume"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("double ResumeSLA Task must conflict, got %v", err)
	}
	// Breached Task SLA cannot be paused!
	tBreach := now.Add(20 * time.Minute)
	f.slaSvc.now = func() time.Time { return tBreach }
	f.incSvc.now = func() time.Time { return tBreach }
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Task, tskSLA.TaskID, liveTargetRev(f.incSvc.store, ownerSvc, Task, tskSLA.TaskID), *freshOwnerSource(tBreach, "command"), "fresh breach task")
	if _, err := f.slaSvc.PauseSLA(ctx, alice, Task, tskSLA.TaskID, liveTargetRev(f.slaSvc.store, alice, Task, tskSLA.TaskID), "UTC", "mask task breach"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("PauseSLA on breached Task must fail ErrCommandInvariant, got %v", err)
	}
	// Close Task -> PauseSLA and ResumeSLA on terminal Task fail ErrCommandInvariant!
	f.tskSvc.now = func() time.Time { return tBreach }
	curT4, _ := f.store.GetTask("tenant-a", "prod", tskSLA.TaskID)
	if _, err := f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tskSLA.TaskID, ExpectedRevision: curT4.Revision, TerminalState: TaskDone, Outcome: "done", CloseReason: "finished",
	}); err != nil {
		t.Fatalf("CloseTask tsk-sla-cov: %v", err)
	}
	if _, err := f.slaSvc.PauseSLA(ctx, alice, Task, tskSLA.TaskID, liveTargetRev(f.slaSvc.store, alice, Task, tskSLA.TaskID), "UTC", "terminal task"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("PauseSLA on terminal Task must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.slaSvc.ResumeSLA(ctx, alice, Task, tskSLA.TaskID, liveTargetRev(f.slaSvc.store, alice, Task, tskSLA.TaskID), "terminal task"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("ResumeSLA on terminal Task must fail ErrCommandInvariant, got %v", err)
	}
	f.slaSvc.now = func() time.Time { return time.Now().UTC() }
	f.incSvc.now = func() time.Time { return time.Now().UTC() }
	f.tskSvc.now = func() time.Time { return time.Now().UTC() }

	// 3. Task-target SendEscalation (valid, stale, terminal, persist rollback)!
	tskEsc, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-esc-cov", Title: "Esc Task", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(now, "command"),
	})
	escT1, err := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: tskEsc.TaskID, Type: EscalationFunctional, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "task draft", Draft: true,
	})
	if err != nil {
		t.Fatalf("CreateEscalation task draft: %v", err)
	}
	// Stale Task blocks SendEscalation!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Task, tskEsc.TaskID, liveTargetRev(f.incSvc.store, ownerSvc, Task, tskEsc.TaskID), SourceFreshness{
		Source: "command", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale task")
	if _, err := f.escSvc.SendEscalation(ctx, alice, escT1.EscalationID, escT1.Revision, now.Add(time.Hour), "stale"); !errors.Is(err, ErrCommandStaleMutation) {
		t.Fatalf("SendEscalation on stale Task must fail ErrCommandStaleMutation, got %v", err)
	}
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Task, tskEsc.TaskID, liveTargetRev(f.incSvc.store, ownerSvc, Task, tskEsc.TaskID), *freshOwnerSource(now, "command"), "fresh task")
	// Persist rollback inside SendEscalation!
	f.store.mu.Lock()
	f.store.beforePersist = func() error { return errors.New("send esc persist fail") }
	f.store.mu.Unlock()
	if _, err := f.escSvc.SendEscalation(ctx, alice, escT1.EscalationID, escT1.Revision, now.Add(time.Hour), "fail persist"); err == nil {
		t.Fatal("expected SendEscalation persist failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()
	// Valid SendEscalation on Task succeeds!
	if sentT, err := f.escSvc.SendEscalation(ctx, alice, escT1.EscalationID, escT1.Revision, now.Add(time.Hour), "valid send"); err != nil || sentT.State != EscalationSent {
		t.Fatalf("SendEscalation Task valid: %+v err=%v", sentT, err)
	}
	// Close Task -> SendEscalation on drafted Task fails ErrCommandInvariant & AcceptEscalation fails ErrCommandInvariant!
	escT2, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Task, TargetID: tskEsc.TaskID, Type: EscalationFunctional, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "task draft 2", Draft: true,
	})
	curTEsc, _ := f.store.GetTask("tenant-a", "prod", tskEsc.TaskID)
	_, _ = f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tskEsc.TaskID, ExpectedRevision: curTEsc.Revision, TerminalState: TaskDone, Outcome: "done", CloseReason: "closed",
	})
	if _, err := f.escSvc.SendEscalation(ctx, alice, escT2.EscalationID, escT2.Revision, now.Add(time.Hour), "closed task"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("SendEscalation on closed Task must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, escT1.EscalationID, liveEscRev(f.escSvc.store, bob, escT1.EscalationID), false, "closed task"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("AcceptEscalation on closed Task must fail ErrCommandInvariant, got %v", err)
	}

	// 4. InvalidateRelation full endpoint ACL matrix (Task From, missing manage perm, Command To Task/alert/signal, Govern/Settings To, persist rollback)!
	_, _ = f.incSvc.IngestAlertOrSignal(ctx, ownerSvc, IngestAlertRequest{
		AlertID: "al-rel-cov", Kind: "alert", DedupKey: "dk-rel-cov", Severity: "high", Status: "open", SourceRef: "edr", SourceVersion: "v1", ObservedAt: now,
	})
	incRelRes, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-rel-cov", Title: "Rel Cov", Priority: "p1", AlertIDs: []string{"al-rel-cov"},
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(now, "edr"), Rationale: "rel",
	})
	f.govRes.Register(AuthorizedGovernResult{
		ID: "gov-rel-cov", Tenant: "tenant-a", Environment: "prod", SourceVersion: "v1",
	})
	_ = f.incSvc.LinkGovernResultRef(ctx, alice, incRelRes.Incident.IncidentID, liveTargetRev(f.incSvc.store, alice, Incident, incRelRes.Incident.IncidentID), "gov-rel-cov", "link gov")
	tskRelA, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-rel-a", Title: "Rel A", ExpectedResult: "E", SourceKind: "alert", SourceID: "al-rel-cov", SourceFreshness: freshOwnerSource(now, "edr"),
	})
	tskRelB, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-rel-b", Title: "Rel B", ExpectedResult: "E", SourceKind: "result", SourceID: "gov-rel-cov", SourceFreshness: freshOwnerSource(now, "govern"),
	})
	_, _ = f.tskSvc.AddDependency(ctx, alice, tskRelA.TaskID, liveTargetRev(f.tskSvc.store, alice, Task, tskRelA.TaskID), tskRelB.TaskID, "dep a->b")
	var relTaskDepID, relTaskAlertID, relIncGovID string
	for _, r := range f.store.ListRelations("tenant-a", "prod") {
		switch {
		case r.RelationType == "task-depends-on" && r.FromID == tskRelA.TaskID:
			relTaskDepID = r.RelationID
		case r.RelationType == "task-source-alert" && r.FromID == tskRelA.TaskID:
			relTaskAlertID = r.RelationID
		case r.RelationType == "incident-govern-result" && r.FromID == incRelRes.Incident.IncidentID:
			relIncGovID = r.RelationID
		}
	}
	// Missing PermTaskManage on From Task -> ErrCommandUnauthorized!
	if _, err := f.tskSvc.InvalidateRelation(ctx, coordOnly, relTaskDepID, "no task manage"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("InvalidateRelation lacking PermTaskManage must fail ErrCommandUnauthorized, got %v", err)
	}
	// Revoked To Task endpoint -> uniform ErrCommandNotFound!
	f.owner.RevokeObject("tenant-a", "prod", string(Task), tskRelB.TaskID)
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, relTaskDepID, "revoked to task"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("InvalidateRelation with revoked To Task must fail uniform ErrCommandNotFound, got %v", err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Task), tskRelB.TaskID)
	// Revoked alert To endpoint -> uniform ErrCommandNotFound!
	f.owner.RevokeObject("tenant-a", "prod", "alert", "al-rel-cov")
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, relTaskAlertID, "revoked alert"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("InvalidateRelation with revoked alert To must fail uniform ErrCommandNotFound, got %v", err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", "alert", "al-rel-cov")
	// Missing PermGovernResultRead on Govern To -> ErrCommandUnauthorized!
	if _, err := f.tskSvc.InvalidateRelation(ctx, noGovRead, relIncGovID, "no gov perm"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("InvalidateRelation lacking PermGovernResultRead must fail ErrCommandUnauthorized, got %v", err)
	}
	// Persist failure rollback inside InvalidateRelation!
	f.store.mu.Lock()
	f.store.beforePersist = func() error { return errors.New("inv rel persist fail") }
	f.store.mu.Unlock()
	if _, err := f.tskSvc.InvalidateRelation(ctx, alice, relIncGovID, "fail persist"); err == nil {
		t.Fatal("expected InvalidateRelation persist failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()

	// 5. maskTaskRecordLive branches: alert/result/improvement(Task & Govern Result) masking!
	if mt, err := maskTaskRecordLive(ctx, f.owner, f.store, noGovRead, tskRelB); err != nil || mt.SourceID != "" || mt.ResultID != "" {
		t.Fatalf("maskTaskRecordLive must strip result SourceID/ResultID without PermGovernResultRead: %+v err=%v", mt, err)
	}
	tskImpGov := CommandTaskRecord{TaskID: "t-ig", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceKind: "improvement", SourceID: "gov-rel-cov"}
	if mt, err := maskTaskRecordLive(ctx, f.owner, f.store, noGovRead, tskImpGov); err != nil || mt.SourceID != "" {
		t.Fatalf("maskTaskRecordLive must strip improvement govern SourceID without PermGovernResultRead: %+v err=%v", mt, err)
	}
	f.owner.RevokeObject("tenant-a", "prod", string(Task), tskRelB.TaskID)
	tskImpTask := CommandTaskRecord{TaskID: "t-it", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceKind: "improvement", SourceID: tskRelB.TaskID}
	if mt, err := maskTaskRecordLive(ctx, f.owner, f.store, alice, tskImpTask); err != nil || mt.SourceID != "" {
		t.Fatalf("maskTaskRecordLive must strip improvement revoked Task SourceID: %+v err=%v", mt, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", string(Task), tskRelB.TaskID)
	f.owner.RevokeObject("tenant-a", "prod", "alert", "al-rel-cov")
	if mt, err := maskTaskRecordLive(ctx, f.owner, f.store, alice, tskRelA); err != nil || mt.SourceID != "" {
		t.Fatalf("maskTaskRecordLive must strip revoked alert SourceID: %+v err=%v", mt, err)
	}
	restoreOwnerObj(f.owner, "tenant-a", "prod", "alert", "al-rel-cov")

	// 6. Real persistLocked() error propagation & rollback in ContestSourceFactor, AcknowledgeStaleness, SubmitGovernActionRequest (Phase 2.5 & Phase 3 + retry), and ReconcileOutboxEntry (Govern)!
	f.store.mu.Lock()
	f.store.beforePersist = func() error { return errors.New("contest persist fail") }
	f.store.mu.Unlock()
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, incRelRes.Incident.IncidentID, liveTargetRev(f.prioSvc.store, alice, Incident, incRelRes.Incident.IncidentID), "severity", "edr", "persist fail"); err == nil {
		t.Fatal("P1-5 ContestSourceFactor must propagate persist error")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()

	escGovRec, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incRelRes.Incident.IncidentID, Type: EscalationGovern, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "gov p3 fail",
	})
	govCallsBefore := len(f.govPort.submitted)
	f.store.mu.Lock()
	gWrites := 0
	f.store.beforePersist = func() error {
		gWrites++
		if gWrites == 3 { // 1=Phase1 pending, 2=Phase2.5 dispatched, 3=Phase3 FAIL!
			return errors.New("injected govern phase3 fail")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escGovRec.EscalationID, "isolate-node", "node-1", "gov fail"); err == nil {
		t.Fatal("expected injected Govern Phase-3 failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	f.store.mu.Unlock()
	if len(f.govPort.submitted) != govCallsBefore+1 {
		t.Fatalf("expected exactly 1 Govern submission before Phase-3 failure, got %d", len(f.govPort.submitted)-govCallsBefore)
	}
	// Idempotent retry skips Phase-2 (0 extra Govern submissions!) and reconciles cleanly!
	escDone, govDone, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escGovRec.EscalationID, "isolate-node", "node-1", "gov fail")
	if err != nil || escDone.GovernActionReqID == "" || govDone.ActionRequestID != escDone.GovernActionReqID || len(f.govPort.submitted) != govCallsBefore+1 {
		t.Fatalf("P1-7 Govern idempotent retry after Phase-3 failure failed: esc=%+v gov=%+v calls=%d err=%v", escDone, govDone, len(f.govPort.submitted)-govCallsBefore, err)
	}
	// ReconcileOutboxEntry for govern-action-request missing PermGovernActionRequestCreate -> ErrCommandUnauthorized!
	escGovRec2, _ := f.escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{
		TargetKind: Incident, TargetID: incRelRes.Incident.IncidentID, Type: EscalationGovern, TargetRecipientRef: "bob",
		DeadlineAt: now.Add(time.Hour), Rationale: "gov reconcile",
	})
	f.store.mu.Lock()
	gWrites2 := 0
	f.store.beforePersist = func() error {
		gWrites2++
		if gWrites2 == 3 {
			return errors.New("injected govern2 phase3 fail")
		}
		return nil
	}
	f.store.mu.Unlock()
	_, _, _ = f.escSvc.SubmitGovernActionRequest(ctx, bob, escGovRec2.EscalationID, "block-ip", "10.0.0.9", "gov fail 2")
	f.store.mu.Lock()
	f.store.beforePersist = nil
	var govOBID string
	for _, ob := range f.store.outbox {
		if ob.EscalationID == escGovRec2.EscalationID && ob.Kind == "govern-action-request" {
			govOBID = ob.OutboxID
		}
	}
	f.store.mu.Unlock()
	if _, err := f.incSvc.ReconcileOutboxEntry(ctx, noGovRead, govOBID); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("P1-1 ReconcileOutboxEntry govern without PermGovernActionRequestCreate must fail ErrCommandUnauthorized, got %v", err)
	}
	if obRec, err := f.incSvc.ReconcileOutboxEntry(ctx, bob, govOBID); err != nil || obRec.State != "reconciled" {
		t.Fatalf("P1-1 ReconcileOutboxEntry govern valid failed: %+v err=%v", obRec, err)
	}

	// 7. Codex PR #267 Regression 1 (P1): Revoked Case MUST fail live revalidation on cached OpenOrLinkInvestigateCase,
	// HandoffToInvestigate, and ReconcileOutboxEntry (idempotency NEVER bypasses revocation)!
	openRes, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, incRelRes.Incident.IncidentID, "", "Codex Revoke Case", "Obj", "codex p1")
	if err != nil || openRes.CaseID == "" {
		t.Fatalf("OpenOrLinkInvestigateCase codex p1: %+v err=%v", openRes, err)
	}
	// Repeat while valid -> succeeds!
	if repOK, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, incRelRes.Incident.IncidentID, "", "Codex Revoke Case", "Obj", "codex p1"); err != nil || repOK.CaseID != openRes.CaseID {
		t.Fatalf("valid cached handoff replay failed: %+v err=%v", repOK, err)
	}
	// Revoke the Case in Investigate -> repeating OpenOrLinkInvestigateCase MUST fail ErrCommandNotFound with zero CaseID leak!
	f.casePort.mu.Lock()
	delete(f.casePort.cases, openRes.CaseID)
	f.casePort.mu.Unlock()
	if leaked, err := f.incSvc.OpenOrLinkInvestigateCase(ctx, alice, incRelRes.Incident.IncidentID, "", "Codex Revoke Case", "Obj", "codex p1"); !errors.Is(err, ErrCommandNotFound) || leaked.CaseID != "" {
		t.Fatalf("Codex P1: revoked Case replay must fail ErrCommandNotFound without leak, got %+v err=%v", leaked, err)
	}
	// Revoked Case on ReconcileOutboxEntry must ALSO fail ErrCommandNotFound without leaking ExternalRef!
	if leakedOB, err := f.incSvc.ReconcileOutboxEntry(ctx, alice, openRes.OutboxID); !errors.Is(err, ErrCommandNotFound) || leakedOB.ExternalRef != "" {
		t.Fatalf("Codex P1: revoked Case ReconcileOutboxEntry must fail ErrCommandNotFound without leak, got %+v err=%v", leakedOB, err)
	}

	// 8. Codex PR #267 Regression 2 (P2): Atomic BulkAssign commit — crash on item 2 commit rolls back item 2 completely;
	// recovery + retry mutates item 2 EXACTLY ONCE (exact Revision==2, exact 1 OwnershipPeriod, ZERO double-mutation)!
	for _, id := range []string{"inc-cdx-b1", "inc-cdx-b2"} {
		if _, err := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
			IncidentID: id, Title: "Codex Bulk " + id, Priority: "p2",
			SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(time.Now().UTC(), "edr"), Rationale: "cdx bulk",
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	cdxPrev, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "bob", []BulkTarget{
		{Kind: Incident, ID: "inc-cdx-b1"}, {Kind: Incident, ID: "inc-cdx-b2"},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction cdx: %v", err)
	}
	f.store.mu.Lock()
	cdxWrites := 0
	f.store.beforePersist = func() error {
		cdxWrites++
		if cdxWrites == 3 { // 1=executing, 2=item1 atomic commit, 3=item2 atomic commit FAIL!
			return errors.New("codex item2 atomic commit fail")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, cdxPrev.PreviewID, "codex bulk assign", ""); err == nil {
		t.Fatal("expected Codex item2 atomic commit failure")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	var cdxJobID string
	for _, j := range f.store.bulkJobs {
		if j.PreviewID == cdxPrev.PreviewID {
			cdxJobID = j.JobID
		}
	}
	f.store.mu.Unlock()
	// Verify item 2 was rolled back completely (still Revision 1, 0 OwnershipHistory periods)!
	if b2Mid, _ := f.store.GetIncident("tenant-a", "prod", "inc-cdx-b2"); b2Mid.Revision != 1 || len(b2Mid.OwnershipHistory) != 0 {
		t.Fatalf("Codex P2: failed atomic commit must roll back item 2 completely: rev=%d history=%d", b2Mid.Revision, len(b2Mid.OwnershipHistory))
	}
	if _, err := f.bulkSvc.RecoverInterruptedBulkJob(ctx, alice, cdxJobID, "recover cdx"); err != nil {
		t.Fatalf("RecoverInterruptedBulkJob cdx: %v", err)
	}
	cdxRetryPrev, err := f.bulkSvc.PreviewRetryFailedItems(ctx, alice, cdxJobID, BulkAssign, "bob")
	if err != nil || len(cdxRetryPrev.Included) != 1 || cdxRetryPrev.Included[0].ID != "inc-cdx-b2" {
		t.Fatalf("Codex P2 retry preview expected only inc-cdx-b2, got %+v err=%v", cdxRetryPrev, err)
	}
	if _, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, cdxRetryPrev.PreviewID, "retry cdx", cdxJobID); err != nil {
		t.Fatalf("ExecuteBulkAction retry cdx: %v", err)
	}
	b1Fin, _ := f.store.GetIncident("tenant-a", "prod", "inc-cdx-b1")
	b2Fin, _ := f.store.GetIncident("tenant-a", "prod", "inc-cdx-b2")
	if b1Fin.Revision != 2 || len(b1Fin.OwnershipHistory) != 1 || b1Fin.State != IncidentAssigned || b1Fin.PriorState != IncidentNew ||
		b2Fin.Revision != 2 || len(b2Fin.OwnershipHistory) != 1 || b2Fin.State != IncidentAssigned || b2Fin.PriorState != IncidentNew {
		t.Fatalf("Codex P2 / L2 P2-R3-1: both items must have rev=2, 1 ownership period, State=assigned, PriorState=new; got b1=(rev=%d hist=%d state=%s prior=%s) b2=(rev=%d hist=%d state=%s prior=%s)",
			b1Fin.Revision, len(b1Fin.OwnershipHistory), b1Fin.State, b1Fin.PriorState,
			b2Fin.Revision, len(b2Fin.OwnershipHistory), b2Fin.State, b2Fin.PriorState)
	}

	// 9. Codex PR #267 Regression 3 (P2): Empty MemberRefs team MUST reject non-member principal with empty TeamRefs!
	f.idRes.SetTeam(ResolvedCommandTeam{
		TeamRef: "empty-roster-team", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, Eligible: true, MemberRefs: nil,
	})
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: "inc-cdx-b1", ExpectedRevision: b1Fin.Revision,
		NewOwner: "bob", NewTeam: "empty-roster-team", Rationale: "empty team bypass",
	}); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("Codex P2: Assign with empty MemberRefs team & no TeamRefs on principal must fail ErrCommandConflict, got %v", err)
	}

	// 10. Atomic BulkAssign + BulkUpdatePriority on Tasks (success, atomic rollback on persist fail, revision drift, closed task)!
	nowTaskBulk := time.Now().UTC()
	tBulk1, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-cdx-b1", Title: "Task Bulk 1", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(nowTaskBulk, "command"),
	})
	if err != nil {
		t.Fatalf("create tsk-cdx-b1: %v", err)
	}
	tBulk2, err := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-cdx-b2", Title: "Task Bulk 2", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(nowTaskBulk, "command"),
	})
	if err != nil {
		t.Fatalf("create tsk-cdx-b2: %v", err)
	}
	tPrevA, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "bob", []BulkTarget{
		{Kind: Task, ID: tBulk1.TaskID}, {Kind: Task, ID: tBulk2.TaskID},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction Task Assign: %v", err)
	}
	// Inject atomic commit failure on Task 2 -> Task 1 succeeds, Task 2 rolls back cleanly (rev 1, 0 ownership periods)!
	f.store.mu.Lock()
	tbWrites := 0
	f.store.beforePersist = func() error {
		tbWrites++
		if tbWrites == 3 {
			return errors.New("task2 atomic commit fail")
		}
		return nil
	}
	f.store.mu.Unlock()
	if _, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, tPrevA.PreviewID, "task bulk assign", ""); err == nil {
		t.Fatal("expected Task 2 atomic commit fail")
	}
	f.store.mu.Lock()
	f.store.beforePersist = nil
	var tJobID string
	for _, j := range f.store.bulkJobs {
		if j.PreviewID == tPrevA.PreviewID {
			tJobID = j.JobID
		}
	}
	f.store.mu.Unlock()
	if t2Mid, _ := f.store.GetTask("tenant-a", "prod", tBulk2.TaskID); t2Mid.Revision != 1 || len(t2Mid.OwnershipHistory) != 0 {
		t.Fatalf("Codex P2 Task atomic rollback failed: rev=%d hist=%d", t2Mid.Revision, len(t2Mid.OwnershipHistory))
	}
	_, _ = f.bulkSvc.RecoverInterruptedBulkJob(ctx, alice, tJobID, "recover task bulk")
	tRetryPrev, err := f.bulkSvc.PreviewRetryFailedItems(ctx, alice, tJobID, BulkAssign, "bob")
	if err != nil || len(tRetryPrev.Included) != 1 || tRetryPrev.Included[0].ID != tBulk2.TaskID {
		t.Fatalf("Task retry preview failed: %+v err=%v", tRetryPrev, err)
	}
	if _, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, tRetryPrev.PreviewID, "retry task bulk", tJobID); err != nil {
		t.Fatalf("Task retry execute failed: %v", err)
	}
	if tb1Post, _ := f.store.GetTask("tenant-a", "prod", tBulk1.TaskID); tb1Post.State != TaskAssigned {
		t.Fatalf("L2 P2-R3-1: bulk-assigned Task 1 must transition TaskOpen -> TaskAssigned, got %s", tb1Post.State)
	}
	if tb2Post, _ := f.store.GetTask("tenant-a", "prod", tBulk2.TaskID); tb2Post.State != TaskAssigned || tb2Post.Revision != 2 || len(tb2Post.OwnershipHistory) != 1 {
		t.Fatalf("L2 P2-R3-1: retried bulk-assigned Task 2 must have State=assigned, rev=2, 1 ownership period; got state=%s rev=%d hist=%d", tb2Post.State, tb2Post.Revision, len(tb2Post.OwnershipHistory))
	}
	// BulkUpdatePriority on Tasks including closed Task & revision-drifted Task!
	tPrevP, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p1", []BulkTarget{
		{Kind: Task, ID: tBulk1.TaskID}, {Kind: Task, ID: tBulk2.TaskID},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction Task Priority: %v", err)
	}
	// Close tBulk2 between preview and execute -> partial-success (tBulk1 updated, tBulk2 failed)!
	curTB2, _ := f.store.GetTask("tenant-a", "prod", tBulk2.TaskID)
	_, _ = f.tskSvc.CloseTask(ctx, alice, CloseTaskRequest{
		TaskID: tBulk2.TaskID, ExpectedRevision: curTB2.Revision, TerminalState: TaskDone, Outcome: "done", CloseReason: "close before bulk",
	})
	tPrioJob, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, tPrevP.PreviewID, "task bulk prio", "")
	if err != nil || tPrioJob.State != "partial-success" {
		t.Fatalf("Task bulk priority with 1 closed task expected partial-success, got %+v err=%v", tPrioJob, err)
	}
	// Cover remaining atomic BulkAssign/BulkUpdatePriority branches (TeamRef check on Incident & Task, rev drift, closed Incident, policy deny, ghost user, & revalidateCaseHandoffAccess error/unauth)!
	f.idRes.SetTeam(ResolvedCommandTeam{
		TeamRef: "strict-team", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Exists: true, Active: true, Eligible: true, MemberRefs: []string{"alice"},
	})
	incTeamBulk, _ := f.incSvc.CreateOrDeduplicateIncident(ctx, ownerSvc, CreateIncidentRequest{
		IncidentID: "inc-cdx-team", Title: "Inc Team Bulk", Priority: "p2",
		SourceRef: "edr", SourceVersion: "v1", SourceFreshness: freshOwnerSource(nowTaskBulk, "edr"), Rationale: "team",
	})
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Incident, TargetID: incTeamBulk.Incident.IncidentID, ExpectedRevision: incTeamBulk.Incident.Revision,
		NewOwner: "alice", NewTeam: "strict-team", Rationale: "set team",
	}); err != nil {
		t.Fatalf("assign strict-team on inc-cdx-team: %v", err)
	}
	tskTeamBulk, _ := f.tskSvc.CreateTask(ctx, ownerSvc, CreateTaskRequest{
		TaskID: "tsk-cdx-team", Title: "Task Team Bulk", ExpectedResult: "E", SourceKind: "standalone", SourceFreshness: freshOwnerSource(nowTaskBulk, "command"),
	})
	if _, err := f.asgnSvc.Assign(ctx, alice, AssignRequest{
		Kind: Task, TargetID: tskTeamBulk.TaskID, ExpectedRevision: tskTeamBulk.Revision,
		NewOwner: "alice", NewTeam: "strict-team", Rationale: "set task team",
	}); err != nil {
		t.Fatalf("assign strict-team on tsk-cdx-team: %v", err)
	}
	// BulkAssign non-member bob onto strict-team Incident & Task -> fails cleanly per-item inside atomic commit!
	tbTeamPrev, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkAssign, "bob", []BulkTarget{
		{Kind: Incident, ID: incTeamBulk.Incident.IncidentID}, {Kind: Task, ID: tskTeamBulk.TaskID},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction team fail: %v", err)
	}
	if jTeam, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, tbTeamPrev.PreviewID, "non-member bulk", ""); err != nil || jTeam.State != "conflicted" {
		t.Fatalf("BulkAssign non-member on strict-team items expected conflicted, got %+v err=%v", jTeam, err)
	}
	// Revision drift & closed Incident between preview and execute!
	tbDriftPrev, err := f.bulkSvc.PreviewBulkAction(ctx, alice, BulkUpdatePriority, "p0", []BulkTarget{
		{Kind: Incident, ID: incTeamBulk.Incident.IncidentID}, {Kind: Task, ID: tskTeamBulk.TaskID},
	})
	if err != nil {
		t.Fatalf("PreviewBulkAction drift: %v", err)
	}
	curIncTB, _ := f.store.GetIncident("tenant-a", "prod", incTeamBulk.Incident.IncidentID)
	_, _ = f.incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{
		IncidentID: incTeamBulk.Incident.IncidentID, ExpectedRevision: curIncTB.Revision, TargetState: IncidentClosed, Rationale: "close",
	})
	curTskTB, _ := f.store.GetTask("tenant-a", "prod", tskTeamBulk.TaskID)
	_, _, _ = f.prioSvc.UpdateCommandFactorsWithRevision(ctx, alice, UpdateCommandFactorsRequest{
		Kind: Task, ObjectID: tskTeamBulk.TaskID, ExpectedRevision: curTskTB.Revision, Priority: "p3", Rationale: "drift rev",
	})
	if jDrift, err := f.bulkSvc.ExecuteBulkAction(ctx, alice, tbDriftPrev.PreviewID, "drift bulk", ""); err != nil || jDrift.State != "conflicted" {
		t.Fatalf("BulkUpdatePriority on closed inc + drifted task expected conflicted, got %+v err=%v", jDrift, err)
	}
	// Policy deny & revalidateCaseHandoffAccess unauthorized/nil/backend-error edges!
	if err := revalidateCaseHandoffAccess(ctx, f.owner, nil, alice, "case-1"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("nil caseHand must fail ErrCommandNotFound, got %v", err)
	}
	if err := revalidateCaseHandoffAccess(ctx, f.owner, f.casePort, noGovRead, "case-1"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("missing PermInvestigateCaseRead must fail ErrCommandUnauthorized, got %v", err)
	}
	f.casePort.failNext = true
	if err := revalidateCaseHandoffAccess(ctx, f.owner, f.casePort, alice, "case-1"); err == nil {
		t.Fatal("casePort ReadAuthorizedCaseSummary error must propagate")
	}
	f.casePort.failNext = false
	if err := revalidateCaseHandoffAccess(ctx, f.owner, minimalCaseHandoffOnly{}, alice, "case-1"); !errors.Is(err, ErrCommandExternalUnavailable) {
		t.Fatalf("L2 P3-R3-1: handoff port without InvestigateCaseReadPort must fail closed ErrCommandExternalUnavailable, got %v", err)
	}

	// 11. Codex P2 (PRRT_kwDOR7G4ec7HUvZX): Registering a 2nd SLA policy version pins legacy unversioned
	// Incident/Task references to the existing single version (with atomic rollback on persist failure)!
	legPath := filepath.Join(t.TempDir(), "legacy-sla.json")
	legJSON := fmt.Sprintf(`{
		"schema_version": 1,
		"sla_policies": [{"policy_id":"pol-leg","version":"v1","tenant_ref":"tenant-a","environment_ref":"prod","deployment_mode":"internal","policy_source":"settings","calendar_source":"24x7","timezone":"UTC","target_seconds":3600,"at_risk_threshold_seconds":600,"approaching_seconds":1800,"applicable":true,"pause_allowed":true,"created_at":%q}],
		"incidents": [{"incident_id":"inc-leg-1","tenant_ref":"tenant-a","environment_ref":"prod","deployment_mode":"internal","title":"Legacy Inc","sla_policy_id":"pol-leg","state":"new","revision":1,"created_at":%q,"updated_at":%q}],
		"tasks": [{"task_id":"tsk-leg-1","tenant_ref":"tenant-a","environment_ref":"prod","deployment_mode":"internal","title":"Legacy Task","expected_result":"Done","source_kind":"standalone","sla_policy_id":"pol-leg","state":"open","revision":1,"created_at":%q,"updated_at":%q}]
	}`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err := os.WriteFile(legPath, []byte(legJSON), 0o600); err != nil {
		t.Fatalf("write legacy-sla.json: %v", err)
	}
	legStore, err := NewFileCommandStore(legPath)
	if err != nil {
		t.Fatalf("load legacy-sla.json: %v", err)
	}
	legOwner, _ := NewCanonicalCommandOwner(legStore, f.auth, f.casePort)
	legSLA, _ := NewSLAService(legStore, f.pol)
	legSLA.WithAuthorizer(legOwner).WithOwnerServiceAuthorizer(f.auth)
	polV2 := SLAPolicyRecord{
		PolicyID: "pol-leg", Version: "v2", PolicySource: "settings", CalendarSource: "24x7",
		Timezone: "UTC", DeploymentMode: DeploymentInternal, TargetSeconds: 7200,
		AtRiskThresholdSeconds: 900, ApproachingSeconds: 3600, Applicable: true, PauseAllowed: true,
	}
	// First verify atomic rollback if persistLocked() fails while pinning legacy items!
	legStore.mu.Lock()
	legStore.beforePersist = func() error { return errors.New("legacy pin persist fail") }
	legStore.mu.Unlock()
	if _, err := legSLA.RegisterPolicy(ctx, ownerSvc, polV2); err == nil {
		t.Fatal("expected RegisterPolicy persist failure")
	}
	legStore.mu.Lock()
	legStore.beforePersist = nil
	legStore.mu.Unlock()
	if li, _ := legStore.GetIncident("tenant-a", "prod", "inc-leg-1"); li.SLAPolicyVersion != "" {
		t.Fatalf("failed RegisterPolicy must roll back legacy Incident pin, got %q", li.SLAPolicyVersion)
	}
	if lt, _ := legStore.GetTask("tenant-a", "prod", "tsk-leg-1"); lt.SLAPolicyVersion != "" {
		t.Fatalf("failed RegisterPolicy must roll back legacy Task pin, got %q", lt.SLAPolicyVersion)
	}
	// Now register v2 cleanly -> succeeds, pins legacy Incident & Task to v1, and reloads cleanly from disk!
	if _, err := legSLA.RegisterPolicy(ctx, ownerSvc, polV2); err != nil {
		t.Fatalf("Codex P2 RegisterPolicy v2 with legacy unversioned refs failed: %v", err)
	}
	legReload, err := NewFileCommandStore(legPath)
	if err != nil {
		t.Fatalf("reload legacy-sla.json after v2: %v", err)
	}
	if li, _ := legReload.GetIncident("tenant-a", "prod", "inc-leg-1"); li.SLAPolicyVersion != "v1" {
		t.Fatalf("legacy Incident must be pinned to v1, got %q", li.SLAPolicyVersion)
	}
	if lt, _ := legReload.GetTask("tenant-a", "prod", "tsk-leg-1"); lt.SLAPolicyVersion != "v1" {
		t.Fatalf("legacy Task must be pinned to v1, got %q", lt.SLAPolicyVersion)
	}
}

type minimalCaseHandoffOnly struct{}

func (minimalCaseHandoffOnly) OpenOrLinkCaseFromCommand(context.Context, CommandCallerContext, CommandCaseHandoffRequest) (CommandCaseHandoffResult, error) {
	return CommandCaseHandoffResult{}, nil
}
