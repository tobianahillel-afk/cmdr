package commandinvestigatehost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"sync"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// UnifiedCommandPolicy enforces OPEN-013 across all Command and Timeline mutation services.
type UnifiedCommandPolicy struct {
	mu     sync.RWMutex
	denied bool
}

func NewUnifiedCommandPolicy() *UnifiedCommandPolicy { return &UnifiedCommandPolicy{} }

func (p *UnifiedCommandPolicy) SetDenied(denied bool) {
	p.mu.Lock()
	p.denied = denied
	p.mu.Unlock()
}

func (p *UnifiedCommandPolicy) CheckClass2Authority(ctx context.Context, _ queue.CommandClass2PolicyRequest) (bool, string, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, "context-cancelled", errors.New("context cancelled")
	}
	p.mu.RLock()
	denied := p.denied
	p.mu.RUnlock()
	if denied {
		return false, "policy-denied", nil
	}
	return true, "policy-allowed", nil
}

type timelineCommandPolicyAdapter struct{ base *UnifiedCommandPolicy }

func (a timelineCommandPolicyAdapter) CheckClass2Authority(ctx context.Context, _ timeline.TimelineClass2Request) (bool, string, error) {
	return a.base.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{})
}

type wsPrincipalScopeKey struct {
	principal string
	tenant    string
	env       string
}

type wsObjectKey struct {
	tenant string
	env    string
	kind   queue.Kind
	id     string
}

type wsScopedIDKey struct {
	tenant string
	env    string
	id     string
}

// WorkspaceCommandAuthorizer provides live revocable per-principal permission and per-object read checks.
type WorkspaceCommandAuthorizer struct {
	mu     sync.RWMutex
	perms  map[wsPrincipalScopeKey]map[string]bool
	denied map[wsObjectKey]bool
}

func NewWorkspaceCommandAuthorizer() *WorkspaceCommandAuthorizer {
	return &WorkspaceCommandAuthorizer{
		perms:  make(map[wsPrincipalScopeKey]map[string]bool),
		denied: make(map[wsObjectKey]bool),
	}
}

func (a *WorkspaceCommandAuthorizer) Grant(principal, tenant, env string, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.perms[k] == nil {
		a.perms[k] = make(map[string]bool)
	}
	for _, p := range perms {
		a.perms[k][p] = true
	}
}

func (a *WorkspaceCommandAuthorizer) RevokePermission(principal, tenant, env, perm string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.perms[k] != nil {
		delete(a.perms[k], perm)
	}
}

func (a *WorkspaceCommandAuthorizer) RevokeObject(tenant, env string, kind queue.Kind, id string) {
	a.mu.Lock()
	a.denied[wsObjectKey{tenant: tenant, env: env, kind: kind, id: id}] = true
	a.mu.Unlock()
}

func (a *WorkspaceCommandAuthorizer) RestoreObject(tenant, env string, kind queue.Kind, id string) {
	a.mu.Lock()
	delete(a.denied, wsObjectKey{tenant: tenant, env: env, kind: kind, id: id})
	a.mu.Unlock()
}

func (a *WorkspaceCommandAuthorizer) HasPermission(ctx context.Context, principal, tenant, env, perm string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, errors.New("context cancelled")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.perms[wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}][perm], nil
}

func (a *WorkspaceCommandAuthorizer) CanReadObject(ctx context.Context, principal, tenant, env string, kind queue.Kind, id string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, errors.New("context cancelled")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.denied[wsObjectKey{tenant: tenant, env: env, kind: kind, id: id}] {
		return false, nil
	}
	want := queue.PermIncidentRead
	if kind == queue.Task {
		want = queue.PermCommandRead
	}
	return a.perms[wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}][want], nil
}

// WorkspaceInvestigateCaseBridge bridges Command Incident->Case handoffs and Investigate Case Timeline authorization
// without transferring Command Incident.read into Investigate Case.read.
type WorkspaceInvestigateCaseBridge struct {
	auth  *WorkspaceCommandAuthorizer
	mu    sync.RWMutex
	cases map[wsScopedIDKey]bridgedCase
	seq   int
}

type bridgedCase struct {
	CaseID      string
	Tenant      string
	Environment string
	Status      string
	Revoked     bool
}

func NewWorkspaceInvestigateCaseBridge(auth *WorkspaceCommandAuthorizer) *WorkspaceInvestigateCaseBridge {
	return &WorkspaceInvestigateCaseBridge{auth: auth, cases: make(map[wsScopedIDKey]bridgedCase)}
}

func (b *WorkspaceInvestigateCaseBridge) SeedCase(tenant, env, caseID, status string) {
	b.mu.Lock()
	b.cases[wsScopedIDKey{tenant: tenant, env: env, id: caseID}] = bridgedCase{
		CaseID: caseID, Tenant: tenant, Environment: env, Status: status,
	}
	b.mu.Unlock()
}

func (b *WorkspaceInvestigateCaseBridge) RevokeCase(tenant, env, caseID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := wsScopedIDKey{tenant: tenant, env: env, id: caseID}
	if c, ok := b.cases[k]; ok {
		c.Revoked = true
		b.cases[k] = c
	}
}

func (b *WorkspaceInvestigateCaseBridge) ReadAuthorizedCaseSummary(ctx context.Context, principal, tenant, env, caseID string) (*queue.LinkedCaseSummary, error) {
	hasPerm, err := b.auth.HasPermission(ctx, principal, tenant, env, queue.PermInvestigateCaseRead)
	if err != nil || !hasPerm {
		return nil, err
	}
	b.mu.RLock()
	c, ok := b.cases[wsScopedIDKey{tenant: tenant, env: env, id: caseID}]
	b.mu.RUnlock()
	if !ok || c.Revoked {
		return nil, nil
	}
	return &queue.LinkedCaseSummary{
		CaseID:       c.CaseID,
		Status:       c.Status,
		LinkSource:   "Shared",
		StatusSource: "Investigate",
	}, nil
}

func (b *WorkspaceInvestigateCaseBridge) OpenOrLinkCaseFromCommand(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandCaseHandoffRequest) (queue.CommandCaseHandoffResult, error) {
	if ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
	}
	wantPerm := queue.PermInvestigateCaseCreate
	if req.ExistingCaseID != "" {
		wantPerm = queue.PermInvestigateCaseRead
	}
	hasPerm, err := b.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, wantPerm)
	if err != nil || !hasPerm {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cid := req.ExistingCaseID
	created := false
	if cid == "" {
		b.seq++
		cid = fmt.Sprintf("case-cmd-%d", b.seq)
		created = true
		k := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: cid}
		b.cases[k] = bridgedCase{CaseID: cid, Tenant: req.TenantRef, Environment: req.EnvironmentRef, Status: "investigating"}
	} else {
		k := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: cid}
		existing, exists := b.cases[k]
		if !exists || existing.Revoked {
			return queue.CommandCaseHandoffResult{}, queue.ErrCommandNotFound
		}
	}
	return queue.CommandCaseHandoffResult{CaseID: cid, CaseOwner: "Investigate", CreatedNew: created, IncidentMutated: false}, nil
}

// Implement timeline.CaseAuthorityPort so the same-origin /case-timeline route enforces independent Case ACL.
func (b *WorkspaceInvestigateCaseBridge) ListCasesForScope(_ context.Context, tenantRef, environmentRef string) ([]string, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var ids []string
	for _, c := range b.cases {
		if c.Tenant == tenantRef && c.Environment == environmentRef && !c.Revoked {
			ids = append(ids, c.CaseID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (b *WorkspaceInvestigateCaseBridge) AuthorizeCaseRead(ctx context.Context, principal timeline.PrincipalIdentity, caseID string) (string, error) {
	hasPerm, err := b.auth.HasPermission(ctx, principal.ActorRef, principal.TenantRef, principal.EnvironmentRef, queue.PermInvestigateCaseRead)
	if err != nil || !hasPerm {
		return "deny", err
	}
	b.mu.RLock()
	c, ok := b.cases[wsScopedIDKey{tenant: principal.TenantRef, env: principal.EnvironmentRef, id: caseID}]
	b.mu.RUnlock()
	if !ok || c.Revoked {
		return "deny", nil
	}
	return "allow", nil
}

// WorkspaceTimelineSourceBridge authorizes Timeline source entries independently.
type WorkspaceTimelineSourceBridge struct {
	auth  *WorkspaceCommandAuthorizer
	cases *WorkspaceInvestigateCaseBridge
}

func (s *WorkspaceTimelineSourceBridge) ResolveSourceIdentity(_ context.Context, tenantRef, envRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	if tenantRef == "" || envRef == "" || caseID == "" || sourceRef == "" {
		return timeline.SourceOwnerIdentity{}, errors.New("invalid timeline source identity")
	}
	if s.cases != nil {
		s.cases.mu.RLock()
		c, ok := s.cases.cases[wsScopedIDKey{tenant: tenantRef, env: envRef, id: caseID}]
		s.cases.mu.RUnlock()
		if !ok || c.Revoked {
			return timeline.SourceOwnerIdentity{}, errors.New("case not found or revoked")
		}
	}
	return timeline.SourceOwnerIdentity{
		Reference: sourceRef, Kind: "artifact", ObjectID: sourceRef,
		Tenant: tenantRef, Environment: envRef, CaseID: caseID,
	}, nil
}

func (s *WorkspaceTimelineSourceBridge) AuthorizeSourceRead(ctx context.Context, principal timeline.PrincipalIdentity, ident timeline.SourceOwnerIdentity, permission string) (string, error) {
	if ident.Tenant != principal.TenantRef || ident.Environment != principal.EnvironmentRef {
		return "deny", nil
	}
	hasPerm, err := s.auth.HasPermission(ctx, principal.ActorRef, principal.TenantRef, principal.EnvironmentRef, permission)
	if err != nil || !hasPerm {
		return "deny", err
	}
	return "allow", nil
}

// GovernBoundaryAdapter is the minimal authoritative Govern boundary for Command Action Requests and Result reads.
// It NEVER creates a Decision or executes a Response Run locally in Command (CAP-CMD-106 / CAP-CMD-110).
type GovernBoundaryAdapter struct {
	auth    *WorkspaceCommandAuthorizer
	mu      sync.RWMutex
	results map[wsScopedIDKey]queue.AuthorizedGovernResult
	reqs    []queue.CommandActionRequestInput
	seq     int
}

func NewGovernBoundaryAdapter(auth *WorkspaceCommandAuthorizer) *GovernBoundaryAdapter {
	return &GovernBoundaryAdapter{auth: auth, results: make(map[wsScopedIDKey]queue.AuthorizedGovernResult)}
}

func (g *GovernBoundaryAdapter) RegisterResult(res queue.AuthorizedGovernResult) {
	g.mu.Lock()
	g.results[wsScopedIDKey{tenant: res.Tenant, env: res.Environment, id: res.ID}] = res
	g.mu.Unlock()
}

func (g *GovernBoundaryAdapter) SubmitActionRequest(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error) {
	if ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandUnauthorized
	}
	hasPerm, err := g.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, queue.PermGovernActionRequestCreate)
	if err != nil || !hasPerm {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandUnauthorized
	}
	g.mu.Lock()
	g.seq++
	id := fmt.Sprintf("gov-actreq-%d", g.seq)
	g.reqs = append(g.reqs, req)
	g.mu.Unlock()
	return queue.GovernActionRequestReceipt{
		ActionRequestID:    id,
		State:              "pending-govern-decision",
		DecisionCreated:    false,
		ExecutionTriggered: false,
		ReceivedAt:         time.Now().UTC(),
	}, nil
}

func (g *GovernBoundaryAdapter) ReadAuthorizedGovernResult(ctx context.Context, principal, tenant, env, resultID string) (*queue.AuthorizedGovernResult, error) {
	hasPerm, err := g.auth.HasPermission(ctx, principal, tenant, env, queue.PermGovernResultRead)
	if err != nil || !hasPerm {
		return nil, err
	}
	g.mu.RLock()
	res, ok := g.results[wsScopedIDKey{tenant: tenant, env: env, id: resultID}]
	g.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	cp := res
	return &cp, nil
}

// WorkspaceSharedExportAdapter delegates Command bulk exports to Shared Capabilities.
type WorkspaceSharedExportAdapter struct {
	auth *WorkspaceCommandAuthorizer
	mu   sync.Mutex
	seq  int
}

func (e *WorkspaceSharedExportAdapter) PrepareExportJob(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandExportRequest) (queue.CommandExportReceipt, error) {
	if ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.CommandExportReceipt{}, queue.ErrCommandUnauthorized
	}
	if e.auth != nil {
		hasPerm, err := e.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, queue.PermSharedExportCreate)
		if err != nil || !hasPerm {
			return queue.CommandExportReceipt{}, queue.ErrCommandUnauthorized
		}
	}
	e.mu.Lock()
	e.seq++
	id := fmt.Sprintf("shared-exp-%d", e.seq)
	e.mu.Unlock()
	return queue.CommandExportReceipt{
		ExportJobID: id, OwnerModule: "Shared", ExportEngineOwned: false,
		ItemCount: len(req.ItemRefs), QueuedAt: time.Now().UTC(),
	}, nil
}

// CommandInvestigateWorkspace wires durable Command services, CanonicalCommandOwner (all 10 read ports),
// durable Investigation Timeline, Govern boundary, and the same-origin HTTP router.
type CommandInvestigateWorkspace struct {
	Dir               string
	Policy            *UnifiedCommandPolicy
	Auth              *WorkspaceCommandAuthorizer
	CaseBridge        *WorkspaceInvestigateCaseBridge
	Govern            *GovernBoundaryAdapter
	Export            *WorkspaceSharedExportAdapter
	CommandStore      *queue.FileCommandStore
	CommandOwner      *queue.CanonicalCommandOwner
	QueueSvc          *queue.CommandQueueService
	AssignmentSvc     *queue.AssignmentService
	OwnershipSvc      *queue.OwnershipService
	PrioritySvc       *queue.PriorityService
	SLASvc            *queue.SLAService
	IncidentSvc       *queue.IncidentService
	TaskSvc           *queue.TaskService
	BulkSvc           *queue.BulkService
	EscalationSvc     *queue.EscalationService
	TimelineStore     *timeline.FileTimelineEntryStore
	TimelineMutations *timeline.TimelineMutationService
}

func NewCommandInvestigateWorkspace(dir string) (*CommandInvestigateWorkspace, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("command-investigate workspace requires absolute dir")
	}
	cmdStore, err := queue.NewFileCommandStore(filepath.Join(dir, "command.json"))
	if err != nil {
		return nil, err
	}
	tlStore, err := timeline.NewFileTimelineEntryStore(filepath.Join(dir, "timeline.json"))
	if err != nil {
		return nil, err
	}
	pol := NewUnifiedCommandPolicy()
	auth := NewWorkspaceCommandAuthorizer()
	caseBridge := NewWorkspaceInvestigateCaseBridge(auth)
	gov := NewGovernBoundaryAdapter(auth)
	exp := &WorkspaceSharedExportAdapter{auth: auth}

	cmdOwner, err := queue.NewCanonicalCommandOwner(cmdStore, auth, caseBridge)
	if err != nil {
		return nil, err
	}
	qSvc, _ := queue.NewCommandQueueService(cmdStore, cmdOwner, pol)
	asgnSvc, _ := queue.NewAssignmentService(cmdStore, pol)
	ownSvc, _ := queue.NewOwnershipService(cmdStore, pol)
	prioSvc, _ := queue.NewPriorityService(cmdStore, pol)
	slaSvc, _ := queue.NewSLAService(cmdStore, pol)
	incSvc, _ := queue.NewIncidentService(cmdStore, pol, caseBridge, gov)
	tskSvc, _ := queue.NewTaskService(cmdStore, pol)
	// Pass cmdOwner as CommandAccessAuthorizer so CommandOwner.RevokeObject and Auth.RevokeObject share one live revocation view.
	bulkSvc, _ := queue.NewBulkService(cmdStore, cmdOwner, pol, exp)
	escSvc, _ := queue.NewEscalationService(cmdStore, pol, caseBridge, gov)

	srcBridge := &WorkspaceTimelineSourceBridge{auth: auth, cases: caseBridge}
	tlSvc, err := timeline.NewTimelineMutationService(tlStore, timelineCommandPolicyAdapter{base: pol}, caseBridge, srcBridge)
	if err != nil {
		return nil, err
	}
	return &CommandInvestigateWorkspace{
		Dir: dir, Policy: pol, Auth: auth, CaseBridge: caseBridge, Govern: gov, Export: exp,
		CommandStore: cmdStore, CommandOwner: cmdOwner,
		QueueSvc: qSvc, AssignmentSvc: asgnSvc, OwnershipSvc: ownSvc, PrioritySvc: prioSvc,
		SLASvc: slaSvc, IncidentSvc: incSvc, TaskSvc: tskSvc, BulkSvc: bulkSvc, EscalationSvc: escSvc,
		TimelineStore: tlStore, TimelineMutations: tlSvc,
	}, nil
}

// NewSameOriginHTTPHandler composes /command/work-queue, /command/incident-detail, and /case-timeline
// using independent Command & Timeline session resolvers over the live durable owners.
func (w *CommandInvestigateWorkspace) NewSameOriginHTTPHandler(
	cmdSessions queue.SessionResolver,
	tlAuth func(*http.Request) (timeline.PrincipalIdentity, error),
) (http.Handler, error) {
	if cmdSessions == nil || tlAuth == nil {
		return nil, errors.New("independent command and timeline session resolvers are required")
	}
	cmdHTTP := queue.NewHTTPHandler(cmdSessions, w.CommandOwner)
	detailHTTP := queue.NewIncidentDetailHTTPHandlerWithResults(cmdSessions, w.CommandOwner, w.CommandOwner, w.Govern)
	tlProvider, err := timeline.NewCanonicalTimelineProvider(tlAuth, w.TimelineStore, w.CaseBridge, &WorkspaceTimelineSourceBridge{auth: w.Auth, cases: w.CaseBridge})
	if err != nil {
		return nil, err
	}
	tlHandlers, err := timeline.NewCaseInvestigationHTTPHandlers(tlProvider, tlProvider, tlProvider, tlProvider, tlProvider, tlProvider)
	if err != nil {
		return nil, err
	}
	return NewHandler(cmdHTTP, tlHandlers.Timeline, detailHTTP)
}
