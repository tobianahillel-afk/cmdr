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
	if err := f.incSvc.UpdateSourceFreshness(ctx, alice, Incident, "inc-o1", *freshOwnerSource(now, "edr"), "spoof"); !errors.Is(err, ErrCommandOwnerAuthorityRequired) {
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
	_ = f.incSvc.LinkGovernResultRef(ctx, ownerSvc, "inc-mask", "gr-secret", "link result")
	_, _ = f.slaSvc.RegisterPolicy(ctx, ownerSvc, SLAPolicyRecord{
		PolicyID: "pol-risk", Version: "v1", PolicySource: "sla-eng", CalendarSource: "24x7", Timezone: "UTC",
		DeploymentMode: DeploymentInternal, TargetSeconds: 60, AtRiskThresholdSeconds: 30, ApproachingSeconds: 45, PauseAllowed: true, Applicable: true,
	})
	_ = f.slaSvc.AttachPolicy(ctx, ownerSvc, Incident, "inc-mask", "pol-risk", "attach risk")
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
	_ = f.slaSvc.AttachPolicy(ctx, ownerSvc, Task, "tsk-mask", "pol-risk", "attach")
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

	// Non-owner cannot recover; owner recovers cleanly!
	if _, err := reloadedBulk.RecoverInterruptedBulkJob(ctx, bob, "bjob-crashed", "hijack"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-05: non-owner RecoverInterruptedBulkJob must fail, got %v", err)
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
	if _, err := reloadedBulk.PreviewRetryFailedItems(ctx, bob, "bjob-crashed", BulkUpdatePriority, "p0"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-05: wrong actor retry preview must fail, got %v", err)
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
	if err := f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-f1", *futureSF, "future"); !errors.Is(err, ErrCommandInvalidInput) {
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
	if err := f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-f1", staleSF, "stale"); err != nil {
		t.Fatalf("UpdateSourceFreshness stale: %v", err)
	}
	// Nil refresh port -> blocked-no-canonical-owner, RefreshTransmitted == false!
	f.queueSvc.WithSourceRefreshPort(nil)
	ackNoPort, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", "no port", false)
	if err != nil || !ackNoPort.RefreshIntentRecorded || ackNoPort.RefreshTransmitted || ackNoPort.RefreshRequested || ackNoPort.RefreshStatus != "blocked-no-canonical-owner" {
		t.Fatalf("CMD-06 nil refresh port must not claim transmitted: %+v err=%v", ackNoPort, err)
	}
	// Failing refresh port -> unavailable, RefreshTransmitted == false!
	f.refPort.failErr = errors.New("source down")
	f.queueSvc.WithSourceRefreshPort(f.refPort)
	ackFailPort, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", "port failed", false)
	if err != nil || !ackFailPort.RefreshIntentRecorded || ackFailPort.RefreshTransmitted || ackFailPort.RefreshStatus != "unavailable" {
		t.Fatalf("CMD-06 failing refresh port must report unavailable: %+v err=%v", ackFailPort, err)
	}
	// Authoritative refresh port -> transmitted with receipt, freshness STILL stale!
	f.refPort.failErr = nil
	ackOK, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-f1", "refresh ok", false)
	if err != nil || !ackOK.RefreshTransmitted || !ackOK.RefreshRequested || ackOK.RefreshReceiptID == "" || ackOK.FreshnessRemains != "stale" {
		t.Fatalf("CMD-06 authoritative refresh port: %+v err=%v", ackOK, err)
	}

	// 4. ContestSourceFactor: live source perm, targetSource mismatch check, nil/failing/forged/confirmed port!
	if _, err := f.prioSvc.ContestSourceFactor(ctx, coordMin, "inc-f1", "severity", "edr-sensor", "no alert read"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("CMD-06/CMD-02: ContestSourceFactor without PermAlertRead must fail, got %v", err)
	}
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", "severity", "wrong-source", "mismatch"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-06: mismatched targetSource must fail ErrCommandConflict, got %v", err)
	}
	// Nil contest port -> blocked-no-canonical-owner!
	f.prioSvc.WithSourceContestPort(nil)
	cNoPort, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", "severity", "edr-sensor", "no port")
	if err != nil || cNoPort.DeliveryStatus != "blocked-no-canonical-owner" || cNoPort.SourceMutated {
		t.Fatalf("CMD-06 nil contest port: %+v err=%v", cNoPort, err)
	}
	// Forged SourceMutated=true rejected!
	f.cntPort.forgedMutated = true
	f.prioSvc.WithSourceContestPort(f.cntPort)
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", "severity", "edr-sensor", "forged"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CMD-06: forged SourceMutated=true must fail ErrCommandInvariant, got %v", err)
	}
	// Confirmed authoritative contest succeeds!
	f.cntPort.forgedMutated = false
	cOK, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-f1", "severity", "edr-sensor", "noisy signature")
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
	fu, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-breach", "bob", "breach response")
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
	returned, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, sentBlocked.EscalationID, EscalationReturnedForInfo, "need host list")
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
	returned2, _ := f.escSvc.DeclineOrReturnEscalation(ctx, bob, resentFail.EscalationID, EscalationReturnedForInfo, "clarify timeline")
	f.notPort.failErr = nil
	resentOK, err := f.escSvc.SendEscalation(ctx, alice, returned2.EscalationID, returned2.Revision, now.Add(4*time.Hour), "timeline attached")
	if err != nil || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveryStatus != "delivered" || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveredAt == nil || resentOK.Notifications[len(resentOK.Notifications)-1].DeliveryReceiptID == "" {
		t.Fatalf("CMD-09 delivered notif port: %+v err=%v", resentOK, err)
	}
	// AcceptEscalation after deadline MUST be rejected!
	f.escSvc.now = func() time.Time { return now.Add(5 * time.Hour) }
	if _, err := f.escSvc.AcceptEscalation(ctx, bob, resentOK.EscalationID, true, "after deadline"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("CMD-09 accepting expired escalation must fail ErrCommandConflict, got %v", err)
	}
	f.escSvc.now = func() time.Time { return now.Add(10 * time.Minute) }
	// AcceptEscalation(takeOwnership=true) transfers ownership, updates OwnershipHistory, and supersedes pending proposals!
	acc, err := f.escSvc.AcceptEscalation(ctx, bob, resentOK.EscalationID, true, "accepting ownership")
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
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-r10", "gr-nonexistent", "fake"); !errors.Is(err, ErrCommandNotFound) {
		t.Fatalf("CMD-10: unknown Govern Result must fail ErrCommandNotFound, got %v", err)
	}
	f.govRes.Register(AuthorizedGovernResult{ID: "gr-real-10", Tenant: "tenant-a", Environment: "prod", SourceRef: "govern", SourceVersion: "v2"})
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-r10", "gr-real-10", "real result"); err != nil {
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
	if _, err := f.tskSvc.AddDependency(ctx, alice, "tsk-real-res", "tsk-auto-inc", "depends on inc task"); err != nil {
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
	tThird, _ := f.tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-3", Title: "T3", ExpectedResult: "E3", SourceKind: "standalone"})
	if _, err := f.tskSvc.AddDependency(ctx, alice, tThird.TaskID, "tsk-auto-inc", "dep on cancelled"); !errors.Is(err, ErrCommandInvariant) {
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
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-ir", "new", now); err != nil {
		t.Fatalf("valid match failed: %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "", "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("missing required team must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-1", "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("mismatched team must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-ok", "bob", "soc-ir", "triaged", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("state changed must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-decl", "bob", "", "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("declined proposal must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-exp", "bob", "", "new", now); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired proposal must conflict, got %v", err)
	}
	if err := validatePendingProposalMatch(props, "p-missing", "bob", "", "new", now); !errors.Is(err, ErrCommandNotFound) {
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
	f.store.mu.Lock()
	f.store.outbox[cmdScopedKey{"tenant-a", "prod", "ob-esc-rec"}] = CommandOutboxRecord{
		OutboxID: "ob-esc-rec", IdempotencyKey: "k-esc-rec", Kind: "investigate-case-handoff",
		TenantRef: "tenant-a", EnvironmentRef: "prod", TargetKind: string(Incident), TargetID: "inc-cov",
		EscalationID: escRecTarget.EscalationID, ActorRef: "bob", PayloadDigest: "xyz", State: "dispatched",
		ExternalRef: "case-esc-rec", Attempts: 1, CreatedAt: now, UpdatedAt: now,
	}
	_ = f.store.persistLocked()
	f.store.mu.Unlock()
	if obDone, err := f.incSvc.ReconcileOutboxEntry(ctx, alice, "ob-esc-rec"); err != nil || obDone.State != "reconciled" {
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
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-cov", SourceFreshness{
		Source: "edr", SourceVersion: "v1", ObservedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 60, StaleAfterSeconds: 120,
	}, "stale")
	if aUnc, err := f.queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-cov", "unconf", false); err != nil || aUnc.RefreshTransmitted || aUnc.RefreshStatus != "blocked-no-canonical-owner" {
		t.Fatalf("unconfirmed refresh receipt must stay blocked: %+v err=%v", aUnc, err)
	}
	if cUnc, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-cov", "severity", "edr", "unconf"); err != nil || cUnc.DeliveryStatus != "blocked-no-canonical-owner" {
		t.Fatalf("unconfirmed contest receipt must stay blocked: %+v err=%v", cUnc, err)
	}
	f.cntPort.unconfirmed = false
	f.cntPort.failErr = errors.New("contest backend down")
	if cErrRes, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-cov", "severity", "edr", "down"); err != nil || cErrRes.DeliveryStatus != "unavailable" {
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
	if err := f.slaSvc.AttachPolicy(ctx, alice, Task, "tsk-missing", "pol-z", "missing task"); !errors.Is(err, ErrCommandNotFound) {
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
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, EscalationDeclined, "wrong actor"); !errors.Is(err, ErrCommandUnauthorized) {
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
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, EscalationDeclined, "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired decline must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, EscalationReturnedForInfo, "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired return must conflict, got %v", err)
	}
	if _, _, err := f.escSvc.HandoffToInvestigate(ctx, bob, escM1.EscalationID, "", "T", "O", "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired handoff must conflict, got %v", err)
	}
	if _, _, err := f.escSvc.SubmitGovernActionRequest(ctx, bob, escM2.EscalationID, "iso", "ws", "expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("expired govern submit must conflict, got %v", err)
	}
	// Expire escM1 now that deadline passed, then declining/cancelling/returning an expired escalation conflicts!
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, EscalationExpired, "expired"); err != nil {
		t.Fatalf("expire after deadline: %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, EscalationDeclined, "already expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("decline already-expired must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, bob, escM1.EscalationID, EscalationReturnedForInfo, "already expired"); !errors.Is(err, ErrCommandConflict) {
		t.Fatalf("return already-expired must conflict, got %v", err)
	}
	if _, err := f.escSvc.DeclineOrReturnEscalation(ctx, alice, escM1.EscalationID, EscalationCancelled, "already expired"); !errors.Is(err, ErrCommandConflict) {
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
	if _, err := f.prioSvc.ContestSourceFactor(ctx, alice, "inc-m1", "severity", "edr", "no severity factor"); !errors.Is(err, ErrCommandNotFound) {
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
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", SourceFreshness{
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
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", *freshOwnerSource(now, "edr"), "fresh again")
	if _, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-mclosed", "bob", "closed"); !errors.Is(err, ErrCommandInvariant) {
		t.Fatalf("CreateBreachFollowUp on closed incident must fail ErrCommandInvariant, got %v", err)
	}
	if _, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-m1", "ghost-user", "bad recipient"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("CreateBreachFollowUp with ghost recipient must fail ErrCommandInvalidInput, got %v", err)
	}
	_ = f.slaSvc.AttachPolicy(ctx, alice, Incident, "inc-m1", "pol-z", "attach")
	f.slaSvc.WithNotificationPort(nil)
	tFuture := now.Add(20 * time.Minute)
	f.slaSvc.now = func() time.Time { return tFuture }
	f.incSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.escSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.asgnSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	f.ownSvc.now = func() time.Time { return tFuture.Add(time.Minute) }
	if fuNilNotif, err := f.slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-m1", "bob", "nil notif breach"); err != nil || fuNilNotif.Escalation.Notifications[0].DeliveryStatus != "blocked-no-canonical-owner" {
		t.Fatalf("CreateBreachFollowUp with nil notif port must record blocked-no-canonical-owner: %+v err=%v", fuNilNotif, err)
	}
	// Refresh freshness at tFuture+1m so inc-m1 is fresh at the advanced clock!
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Incident, "inc-m1", *freshOwnerSource(tFuture.Add(time.Minute), "edr"), "fresh at tFuture")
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
	_ = f.incSvc.UpdateSourceFreshness(ctx, ownerSvc, Task, "tsk-rel", *freshOwnerSource(tFuture.Add(time.Minute), "cmd"), "fresh task")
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
	if err := f.slaSvc.AttachPolicy(ctx, alice, Task, "tsk-rel-edge", "sla-edge-1", "ambiguous"); !errors.Is(err, ErrCommandConflict) {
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
	if err := f.slaSvc.AttachPolicy(ctx, alice, Incident, "inc-search-sla", "sla-edge-1", "ambiguous"); !errors.Is(err, ErrCommandConflict) {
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
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "bad id!", "res-1", "r"); !errors.Is(err, ErrCommandInvalidInput) {
		t.Fatalf("invalid LinkGovernResultRef must fail ErrCommandInvalidInput, got %v", err)
	}
	if err := f.incSvc.LinkGovernResultRef(ctx, noSLA, "inc-search-sla", "res-1", "r"); !errors.Is(err, ErrCommandUnauthorized) {
		t.Fatalf("unauthorized LinkGovernResultRef must fail ErrCommandUnauthorized, got %v", err)
	}
	if err := f.incSvc.LinkGovernResultRef(ctx, alice, "inc-search-sla", "res-missing", "r"); !errors.Is(err, ErrCommandNotFound) {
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
