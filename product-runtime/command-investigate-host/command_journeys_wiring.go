package commandinvestigatehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

const maxCaseBridgeSnapshotBytes = 1 << 20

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
// without transferring Command Incident.read into Investigate Case.read, persisting Case authority & sequence durably.
type WorkspaceInvestigateCaseBridge struct {
	auth  *WorkspaceCommandAuthorizer
	path  string
	mu    sync.RWMutex
	cases map[wsScopedIDKey]bridgedCase
	seq   int
}

type bridgedCase struct {
	CaseID      string `json:"case_id"`
	Tenant      string `json:"tenant"`
	Environment string `json:"environment"`
	Status      string `json:"status"`
	Revoked     bool   `json:"revoked,omitempty"`
}

type caseBridgeSnapshot struct {
	SchemaVersion int           `json:"schema_version"`
	NextSeq       int           `json:"next_seq"`
	Cases         []bridgedCase `json:"cases,omitempty"`
}

func NewWorkspaceInvestigateCaseBridge(auth *WorkspaceCommandAuthorizer) *WorkspaceInvestigateCaseBridge {
	return &WorkspaceInvestigateCaseBridge{auth: auth, cases: make(map[wsScopedIDKey]bridgedCase)}
}

// NewFileWorkspaceInvestigateCaseBridge loads or initializes durable Case authority state and identity allocation.
func NewFileWorkspaceInvestigateCaseBridge(path string, auth *WorkspaceCommandAuthorizer) (*WorkspaceInvestigateCaseBridge, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("case bridge path must be absolute")
	}
	cleaned := filepath.Clean(path)
	b := &WorkspaceInvestigateCaseBridge{
		auth:  auth,
		path:  cleaned,
		cases: make(map[wsScopedIDKey]bridgedCase),
	}
	if statInfo, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireHostFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := b.reloadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return b, nil
}

func (b *WorkspaceInvestigateCaseBridge) reloadLocked() error {
	if b.path == "" {
		return nil
	}
	raw, exists, err := readBoundedCaseSnapshot(b.path, maxCaseBridgeSnapshotBytes)
	if err != nil {
		return err
	}
	if !exists {
		b.cases = make(map[wsScopedIDKey]bridgedCase)
		b.seq = 0
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("case bridge snapshot is empty")
	}
	var snap caseBridgeSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("decode case bridge snapshot: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing data in case bridge snapshot")
	}
	if snap.SchemaVersion != 1 || snap.NextSeq < 0 {
		return errors.New("invalid case bridge snapshot schema or sequence")
	}
	loaded := make(map[wsScopedIDKey]bridgedCase, len(snap.Cases))
	maxSeq := snap.NextSeq
	for _, c := range snap.Cases {
		if strings.TrimSpace(c.Tenant) == "" || strings.TrimSpace(c.Environment) == "" || strings.TrimSpace(c.CaseID) == "" || strings.TrimSpace(c.Status) == "" {
			return errors.New("invalid case bridge record")
		}
		k := wsScopedIDKey{tenant: c.Tenant, env: c.Environment, id: c.CaseID}
		if _, dup := loaded[k]; dup {
			return errors.New("duplicate case bridge record")
		}
		if strings.HasPrefix(c.CaseID, "case-cmd-") {
			if n, convErr := strconv.Atoi(strings.TrimPrefix(c.CaseID, "case-cmd-")); convErr == nil && n > maxSeq {
				maxSeq = n
			}
		}
		loaded[k] = c
	}
	b.cases = loaded
	b.seq = maxSeq
	return nil
}

func (b *WorkspaceInvestigateCaseBridge) lockAndReload(ctx context.Context) (func(), error) {
	b.mu.Lock()
	if b.path == "" {
		return func() { b.mu.Unlock() }, nil
	}
	unlockFile, err := acquireHostFileLock(ctx, b.path)
	if err != nil {
		b.mu.Unlock()
		return nil, err
	}
	if err := b.reloadLocked(); err != nil {
		unlockFile()
		b.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		b.mu.Unlock()
	}, nil
}

func (b *WorkspaceInvestigateCaseBridge) persistLocked() error {
	if b.path == "" {
		return nil
	}
	snap := caseBridgeSnapshot{SchemaVersion: 1, NextSeq: b.seq}
	for _, c := range b.cases {
		snap.Cases = append(snap.Cases, c)
	}
	sort.Slice(snap.Cases, func(i, j int) bool {
		if snap.Cases[i].Tenant != snap.Cases[j].Tenant {
			return snap.Cases[i].Tenant < snap.Cases[j].Tenant
		}
		if snap.Cases[i].Environment != snap.Cases[j].Environment {
			return snap.Cases[i].Environment < snap.Cases[j].Environment
		}
		return snap.Cases[i].CaseID < snap.Cases[j].CaseID
	})
	return writeBoundedCaseSnapshot(b.path, snap, maxCaseBridgeSnapshotBytes)
}

func readBoundedCaseSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("case bridge snapshot must be regular file")
	}
	f, err := os.Open(path) // #nosec G304 -- validated absolute regular file checked via Lstat + SameFile.
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, false, errors.New("case bridge snapshot identity mismatch")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(raw) > maxBytes {
		return nil, false, errors.New("case bridge snapshot exceeds limit")
	}
	return raw, true, nil
}

func writeBoundedCaseSnapshot(path string, v any, maxBytes int) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("case bridge target is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxBytes {
		return errors.New("case bridge snapshot exceeds limit")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cmdr-cases-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return syncHostStoreDir(dir)
}

func (b *WorkspaceInvestigateCaseBridge) SeedCase(tenant, env, caseID, status string) error {
	unlock, err := b.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	k := wsScopedIDKey{tenant: tenant, env: env, id: caseID}
	prev, had := b.cases[k]
	prevSeq := b.seq
	b.cases[k] = bridgedCase{CaseID: caseID, Tenant: tenant, Environment: env, Status: status}
	if strings.HasPrefix(caseID, "case-cmd-") {
		if n, err := strconv.Atoi(strings.TrimPrefix(caseID, "case-cmd-")); err == nil && n > b.seq {
			b.seq = n
		}
	}
	if err := b.persistLocked(); err != nil {
		if had {
			b.cases[k] = prev
		} else {
			delete(b.cases, k)
		}
		b.seq = prevSeq
		return err
	}
	return nil
}

func (b *WorkspaceInvestigateCaseBridge) RevokeCase(tenant, env, caseID string) error {
	unlock, err := b.lockAndReload(context.Background())
	if err != nil {
		return err
	}
	defer unlock()
	k := wsScopedIDKey{tenant: tenant, env: env, id: caseID}
	orig, ok := b.cases[k]
	if !ok {
		return nil
	}
	upd := orig
	upd.Revoked = true
	b.cases[k] = upd
	if err := b.persistLocked(); err != nil {
		b.cases[k] = orig
		return err
	}
	return nil
}

func (b *WorkspaceInvestigateCaseBridge) ReadAuthorizedCaseSummary(ctx context.Context, principal, tenant, env, caseID string) (*queue.LinkedCaseSummary, error) {
	hasPerm, err := b.auth.HasPermission(ctx, principal, tenant, env, queue.PermInvestigateCaseRead)
	if err != nil || !hasPerm {
		return nil, err
	}
	unlock, err := b.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	c, ok := b.cases[wsScopedIDKey{tenant: tenant, env: env, id: caseID}]
	unlock()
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
	unlock, err := b.lockAndReload(ctx)
	if err != nil {
		return queue.CommandCaseHandoffResult{}, err
	}
	defer unlock()
	cid := req.ExistingCaseID
	created := false
	if cid == "" {
		prevSeq := b.seq
		b.seq++
		cid = fmt.Sprintf("case-cmd-%d", b.seq)
		created = true
		k := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: cid}
		b.cases[k] = bridgedCase{CaseID: cid, Tenant: req.TenantRef, Environment: req.EnvironmentRef, Status: "investigating"}
		if err := b.persistLocked(); err != nil {
			delete(b.cases, k)
			b.seq = prevSeq
			return queue.CommandCaseHandoffResult{}, err
		}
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
func (b *WorkspaceInvestigateCaseBridge) ListCasesForScope(ctx context.Context, tenantRef, environmentRef string) ([]string, error) {
	unlock, err := b.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	unlock, err := b.lockAndReload(ctx)
	if err != nil {
		return "deny", err
	}
	c, ok := b.cases[wsScopedIDKey{tenant: principal.TenantRef, env: principal.EnvironmentRef, id: caseID}]
	unlock()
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

func (s *WorkspaceTimelineSourceBridge) ResolveSourceIdentity(ctx context.Context, tenantRef, envRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	if tenantRef == "" || envRef == "" || caseID == "" || sourceRef == "" {
		return timeline.SourceOwnerIdentity{}, errors.New("invalid timeline source identity")
	}
	if s.cases != nil {
		unlock, err := s.cases.lockAndReload(ctx)
		if err != nil {
			return timeline.SourceOwnerIdentity{}, err
		}
		c, ok := s.cases.cases[wsScopedIDKey{tenant: tenantRef, env: envRef, id: caseID}]
		unlock()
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
		hasPerm, err := e.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, queue.PermSharedReportExport)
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
	caseBridge, err := NewFileWorkspaceInvestigateCaseBridge(filepath.Join(dir, "cases.json"), auth)
	if err != nil {
		return nil, err
	}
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
