package commandinvestigatehost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

const maxCaseBridgeSnapshotBytes = 1 << 20

func computeHostAdapterDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(strconv.Itoa(len(p))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{'|'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// UnifiedCommandPolicy enforces OPEN-013 across all Command and Timeline mutation services,
// validating required request fields and supporting targeted actor/tenant/capability denials (CMD-01).
type UnifiedCommandPolicy struct {
	mu           sync.RWMutex
	denied       bool
	deniedActors map[string]bool
	deniedCaps   map[string]bool
	deniedTenant map[string]bool
}

func NewUnifiedCommandPolicy() *UnifiedCommandPolicy {
	return &UnifiedCommandPolicy{
		deniedActors: make(map[string]bool),
		deniedCaps:   make(map[string]bool),
		deniedTenant: make(map[string]bool),
	}
}

func (p *UnifiedCommandPolicy) SetDenied(denied bool) {
	p.mu.Lock()
	p.denied = denied
	p.mu.Unlock()
}

func (p *UnifiedCommandPolicy) DenyActor(actor string, denied bool) {
	p.mu.Lock()
	if denied {
		p.deniedActors[actor] = true
	} else {
		delete(p.deniedActors, actor)
	}
	p.mu.Unlock()
}

func (p *UnifiedCommandPolicy) DenyCapability(capID string, denied bool) {
	p.mu.Lock()
	if denied {
		p.deniedCaps[capID] = true
	} else {
		delete(p.deniedCaps, capID)
	}
	p.mu.Unlock()
}

func (p *UnifiedCommandPolicy) DenyTenant(tenant string, denied bool) {
	p.mu.Lock()
	if denied {
		p.deniedTenant[tenant] = true
	} else {
		delete(p.deniedTenant, tenant)
	}
	p.mu.Unlock()
}

func (p *UnifiedCommandPolicy) CheckClass2Authority(ctx context.Context, req queue.CommandClass2PolicyRequest) (bool, string, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, "context-cancelled", errors.New("context cancelled")
	}
	if strings.TrimSpace(req.ActorRef) == "" || strings.TrimSpace(req.TenantRef) == "" ||
		strings.TrimSpace(req.EnvironmentRef) == "" || strings.TrimSpace(req.Capability) == "" ||
		strings.TrimSpace(req.Action) == "" || strings.TrimSpace(req.TargetID) == "" ||
		!req.DeploymentMode.IsValid() {
		return false, "invalid-policy-request", nil
	}
	p.mu.RLock()
	denied := p.denied || p.deniedActors[req.ActorRef] || p.deniedCaps[req.Capability] || p.deniedTenant[req.TenantRef]
	p.mu.RUnlock()
	if denied {
		return false, "policy-denied", nil
	}
	return true, "policy-allowed", nil
}

type timelineCommandPolicyAdapter struct{ base *UnifiedCommandPolicy }

func (a timelineCommandPolicyAdapter) CheckClass2Authority(ctx context.Context, req timeline.TimelineClass2Request) (bool, string, error) {
	return a.base.CheckClass2Authority(ctx, queue.CommandClass2PolicyRequest{
		ActorRef:       req.ActorRef,
		TenantRef:      req.TenantRef,
		EnvironmentRef: req.EnvironmentID,
		Capability:     req.Capability,
		Action:         req.Action,
		TargetID:       req.TargetRef,
		DeploymentMode: queue.DeploymentInternal,
		CorrelationID:  req.CorrelationID,
	})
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

// WorkspaceCommandAuthorizer provides live revocable per-principal permission, scope,
// per-object read checks, and explicit owner-service privilege separation (CMD-01).
type WorkspaceCommandAuthorizer struct {
	mu            sync.RWMutex
	perms         map[wsPrincipalScopeKey]map[string]bool
	denied        map[wsObjectKey]bool
	revokedScopes map[wsPrincipalScopeKey]bool
	ownerDomains  map[wsPrincipalScopeKey]map[string]bool
}

func NewWorkspaceCommandAuthorizer() *WorkspaceCommandAuthorizer {
	return &WorkspaceCommandAuthorizer{
		perms:         make(map[wsPrincipalScopeKey]map[string]bool),
		denied:        make(map[wsObjectKey]bool),
		revokedScopes: make(map[wsPrincipalScopeKey]bool),
		ownerDomains:  make(map[wsPrincipalScopeKey]map[string]bool),
	}
}

func (a *WorkspaceCommandAuthorizer) Grant(principal, tenant, env string, perms ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.perms[k] == nil {
		a.perms[k] = make(map[string]bool)
	}
	delete(a.revokedScopes, k)
	for _, p := range perms {
		a.perms[k][p] = true
	}
}

func (a *WorkspaceCommandAuthorizer) GrantOwnerService(principal, tenant, env string, domains ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.ownerDomains[k] == nil {
		a.ownerDomains[k] = make(map[string]bool)
	}
	for _, d := range domains {
		a.ownerDomains[k][d] = true
	}
}

func (a *WorkspaceCommandAuthorizer) RevokeOwnerService(principal, tenant, env, domain string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.ownerDomains[k] != nil {
		delete(a.ownerDomains[k], domain)
	}
}

func (a *WorkspaceCommandAuthorizer) RevokeScope(principal, tenant, env string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revokedScopes[wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}] = true
}

func (a *WorkspaceCommandAuthorizer) AuthorizeScope(ctx context.Context, principal, tenant, env string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, errors.New("context cancelled")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.revokedScopes[k] {
		return false, nil
	}
	return len(a.perms[k]) > 0, nil
}

func (a *WorkspaceCommandAuthorizer) AuthorizeOwnerServiceOp(ctx context.Context, caller queue.CommandCallerContext, ownerDomain, _, _ string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, errors.New("context cancelled")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	k := wsPrincipalScopeKey{principal: caller.ActorRef, tenant: caller.TenantRef, env: caller.EnvironmentRef}
	if a.revokedScopes[k] {
		return false, nil
	}
	return a.ownerDomains[k][ownerDomain], nil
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
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.revokedScopes[k] {
		return false, nil
	}
	return a.perms[k][perm], nil
}

// GrantedPermissions returns a sorted snapshot of live permissions explicitly granted to
// (principal, tenant, env), or nil if the scope is revoked or ungranted. Never synthesizes
// cross-product permissions.
func (a *WorkspaceCommandAuthorizer) GrantedPermissions(principal, tenant, env string) []string {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.revokedScopes[k] || len(a.perms[k]) == 0 {
		return nil
	}
	out := make([]string, 0, len(a.perms[k]))
	for p, ok := range a.perms[k] {
		if ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func (a *WorkspaceCommandAuthorizer) CanReadObject(ctx context.Context, principal, tenant, env string, kind queue.Kind, id string) (bool, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, errors.New("context cancelled")
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	if a.revokedScopes[k] || a.denied[wsObjectKey{tenant: tenant, env: env, kind: kind, id: id}] {
		return false, nil
	}
	want := queue.PermIncidentRead
	if kind == queue.Task {
		want = queue.PermCommandRead
	}
	return a.perms[k][want], nil
}

// WorkspaceIdentityDirectory is a durable canonical identity and team directory (CMD-07).
type WorkspaceIdentityDirectory struct {
	path       string
	mu         sync.RWMutex
	principals map[wsScopedIDKey]queue.ResolvedCommandPrincipal
	teams      map[wsScopedIDKey]queue.ResolvedCommandTeam
}

type identityDirSnapshot struct {
	SchemaVersion int                              `json:"schema_version"`
	Principals    []queue.ResolvedCommandPrincipal `json:"principals,omitempty"`
	Teams         []queue.ResolvedCommandTeam      `json:"teams,omitempty"`
}

func NewFileWorkspaceIdentityDirectory(path string) (*WorkspaceIdentityDirectory, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("identity directory path must be absolute")
	}
	cleaned := filepath.Clean(path)
	d := &WorkspaceIdentityDirectory{
		path:       cleaned,
		principals: make(map[wsScopedIDKey]queue.ResolvedCommandPrincipal),
		teams:      make(map[wsScopedIDKey]queue.ResolvedCommandTeam),
	}
	if statInfo, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireHostFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := d.reloadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return d, nil
}

func (d *WorkspaceIdentityDirectory) reloadLocked() error {
	raw, exists, err := readBoundedCaseSnapshot(d.path, maxCaseBridgeSnapshotBytes)
	if err != nil {
		return err
	}
	if !exists {
		d.principals = make(map[wsScopedIDKey]queue.ResolvedCommandPrincipal)
		d.teams = make(map[wsScopedIDKey]queue.ResolvedCommandTeam)
		return nil
	}
	var snap identityDirSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return err
	}
	if snap.SchemaVersion != 1 {
		return errors.New("invalid identity directory schema")
	}
	ps := make(map[wsScopedIDKey]queue.ResolvedCommandPrincipal, len(snap.Principals))
	for _, p := range snap.Principals {
		ps[wsScopedIDKey{tenant: p.TenantRef, env: p.EnvironmentRef, id: p.PrincipalRef}] = p
	}
	ts := make(map[wsScopedIDKey]queue.ResolvedCommandTeam, len(snap.Teams))
	for _, t := range snap.Teams {
		ts[wsScopedIDKey{tenant: t.TenantRef, env: t.EnvironmentRef, id: t.TeamRef}] = t
	}
	d.principals = ps
	d.teams = ts
	return nil
}

func (d *WorkspaceIdentityDirectory) persistLocked() error {
	snap := identityDirSnapshot{SchemaVersion: 1}
	for _, p := range d.principals {
		snap.Principals = append(snap.Principals, p)
	}
	sort.Slice(snap.Principals, func(i, j int) bool {
		if snap.Principals[i].TenantRef != snap.Principals[j].TenantRef {
			return snap.Principals[i].TenantRef < snap.Principals[j].TenantRef
		}
		if snap.Principals[i].EnvironmentRef != snap.Principals[j].EnvironmentRef {
			return snap.Principals[i].EnvironmentRef < snap.Principals[j].EnvironmentRef
		}
		return snap.Principals[i].PrincipalRef < snap.Principals[j].PrincipalRef
	})
	for _, t := range d.teams {
		snap.Teams = append(snap.Teams, t)
	}
	sort.Slice(snap.Teams, func(i, j int) bool {
		if snap.Teams[i].TenantRef != snap.Teams[j].TenantRef {
			return snap.Teams[i].TenantRef < snap.Teams[j].TenantRef
		}
		if snap.Teams[i].EnvironmentRef != snap.Teams[j].EnvironmentRef {
			return snap.Teams[i].EnvironmentRef < snap.Teams[j].EnvironmentRef
		}
		return snap.Teams[i].TeamRef < snap.Teams[j].TeamRef
	})
	return writeBoundedCaseSnapshot(d.path, snap, maxCaseBridgeSnapshotBytes)
}

func (d *WorkspaceIdentityDirectory) RegisterPrincipal(p queue.ResolvedCommandPrincipal) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	unlock, err := acquireHostFileLock(context.Background(), d.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := d.reloadLocked(); err != nil {
		return err
	}
	p.Exists = true
	if p.Availability == "" {
		p.Availability = "available"
	}
	k := wsScopedIDKey{tenant: p.TenantRef, env: p.EnvironmentRef, id: p.PrincipalRef}
	prev, had := d.principals[k]
	d.principals[k] = p
	if err := d.persistLocked(); err != nil {
		if had {
			d.principals[k] = prev
		} else {
			delete(d.principals, k)
		}
		return err
	}
	return nil
}

func (d *WorkspaceIdentityDirectory) RegisterTeam(t queue.ResolvedCommandTeam) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	unlock, err := acquireHostFileLock(context.Background(), d.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := d.reloadLocked(); err != nil {
		return err
	}
	t.Exists = true
	k := wsScopedIDKey{tenant: t.TenantRef, env: t.EnvironmentRef, id: t.TeamRef}
	prev, had := d.teams[k]
	d.teams[k] = t
	if err := d.persistLocked(); err != nil {
		if had {
			d.teams[k] = prev
		} else {
			delete(d.teams, k)
		}
		return err
	}
	return nil
}

func (d *WorkspaceIdentityDirectory) ResolvePrincipal(ctx context.Context, tenantRef, envRef, principalRef string) (queue.ResolvedCommandPrincipal, error) {
	if ctx == nil || ctx.Err() != nil {
		return queue.ResolvedCommandPrincipal{}, errors.New("context cancelled")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	unlock, err := acquireHostFileLock(ctx, d.path)
	if err != nil {
		return queue.ResolvedCommandPrincipal{}, err
	}
	defer unlock()
	if err := d.reloadLocked(); err != nil {
		return queue.ResolvedCommandPrincipal{}, err
	}
	p, ok := d.principals[wsScopedIDKey{tenant: tenantRef, env: envRef, id: principalRef}]
	if !ok {
		return queue.ResolvedCommandPrincipal{PrincipalRef: principalRef, TenantRef: tenantRef, EnvironmentRef: envRef, Exists: false}, nil
	}
	p.TeamRefs = append([]string(nil), p.TeamRefs...)
	return p, nil
}

func (d *WorkspaceIdentityDirectory) ResolveTeam(ctx context.Context, tenantRef, envRef, teamRef string) (queue.ResolvedCommandTeam, error) {
	if ctx == nil || ctx.Err() != nil {
		return queue.ResolvedCommandTeam{}, errors.New("context cancelled")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	unlock, err := acquireHostFileLock(ctx, d.path)
	if err != nil {
		return queue.ResolvedCommandTeam{}, err
	}
	defer unlock()
	if err := d.reloadLocked(); err != nil {
		return queue.ResolvedCommandTeam{}, err
	}
	t, ok := d.teams[wsScopedIDKey{tenant: tenantRef, env: envRef, id: teamRef}]
	if !ok {
		return queue.ResolvedCommandTeam{TeamRef: teamRef, TenantRef: tenantRef, EnvironmentRef: envRef, Exists: false}, nil
	}
	t.MemberRefs = append([]string(nil), t.MemberRefs...)
	return t, nil
}

// WorkspaceInvestigateCaseBridge bridges Command Incident->Case handoffs and Investigate Case Timeline authorization
// without transferring Command Incident.read into Investigate Case.read, persisting Case authority & sequence durably.
type WorkspaceInvestigateCaseBridge struct {
	auth            *WorkspaceCommandAuthorizer
	path            string
	mu              sync.RWMutex
	cases           map[wsScopedIDKey]bridgedCase
	idempotencyKeys map[wsScopedIDKey]caseBridgeIdemEntry
	seq             int
}

type bridgedCase struct {
	CaseID      string `json:"case_id"`
	Tenant      string `json:"tenant"`
	Environment string `json:"environment"`
	Status      string `json:"status"`
	Revoked     bool   `json:"revoked,omitempty"`
}

type caseBridgeIdemEntry struct {
	Tenant         string `json:"tenant"`
	Environment    string `json:"environment"`
	IdempotencyKey string `json:"idempotency_key"`
	ActorRef       string `json:"actor_ref,omitempty"`
	PayloadDigest  string `json:"payload_digest,omitempty"`
	CaseID         string `json:"case_id"`
}

type caseBridgeSnapshot struct {
	SchemaVersion   int                   `json:"schema_version"`
	NextSeq         int                   `json:"next_seq"`
	Cases           []bridgedCase         `json:"cases,omitempty"`
	IdempotencyKeys []caseBridgeIdemEntry `json:"idempotency_keys,omitempty"`
}

func NewWorkspaceInvestigateCaseBridge(auth *WorkspaceCommandAuthorizer) *WorkspaceInvestigateCaseBridge {
	return &WorkspaceInvestigateCaseBridge{
		auth:            auth,
		cases:           make(map[wsScopedIDKey]bridgedCase),
		idempotencyKeys: make(map[wsScopedIDKey]caseBridgeIdemEntry),
	}
}

// NewFileWorkspaceInvestigateCaseBridge loads or initializes durable Case authority state and identity allocation.
func NewFileWorkspaceInvestigateCaseBridge(path string, auth *WorkspaceCommandAuthorizer) (*WorkspaceInvestigateCaseBridge, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("case bridge path must be absolute")
	}
	cleaned := filepath.Clean(path)
	b := &WorkspaceInvestigateCaseBridge{
		auth:            auth,
		path:            cleaned,
		cases:           make(map[wsScopedIDKey]bridgedCase),
		idempotencyKeys: make(map[wsScopedIDKey]caseBridgeIdemEntry),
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
		b.idempotencyKeys = make(map[wsScopedIDKey]caseBridgeIdemEntry)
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
	loadedIdem := make(map[wsScopedIDKey]caseBridgeIdemEntry, len(snap.IdempotencyKeys))
	for _, e := range snap.IdempotencyKeys {
		if strings.TrimSpace(e.Tenant) == "" || strings.TrimSpace(e.Environment) == "" || strings.TrimSpace(e.IdempotencyKey) == "" || strings.TrimSpace(e.CaseID) == "" {
			return errors.New("invalid case bridge idempotency entry")
		}
		loadedIdem[wsScopedIDKey{tenant: e.Tenant, env: e.Environment, id: e.IdempotencyKey}] = e
	}
	b.cases = loaded
	b.idempotencyKeys = loadedIdem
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
	for _, entry := range b.idempotencyKeys {
		snap.IdempotencyKeys = append(snap.IdempotencyKeys, entry)
	}
	sort.Slice(snap.IdempotencyKeys, func(i, j int) bool {
		if snap.IdempotencyKeys[i].Tenant != snap.IdempotencyKeys[j].Tenant {
			return snap.IdempotencyKeys[i].Tenant < snap.IdempotencyKeys[j].Tenant
		}
		if snap.IdempotencyKeys[i].Environment != snap.IdempotencyKeys[j].Environment {
			return snap.IdempotencyKeys[i].Environment < snap.IdempotencyKeys[j].Environment
		}
		return snap.IdempotencyKeys[i].IdempotencyKey < snap.IdempotencyKeys[j].IdempotencyKey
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
	if b == nil || b.auth == nil || ctx == nil || ctx.Err() != nil {
		return nil, queue.ErrCommandUnauthorized
	}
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
	if b == nil || b.auth == nil || ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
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
	reqDigest := computeHostAdapterDigest("case-handoff", req.TenantRef, req.EnvironmentRef, caller.ActorRef, req.IncidentID, req.ExistingCaseID, strings.TrimSpace(req.Title), strings.TrimSpace(req.Objective))
	// CMD-04 / P1-5: Durable payload-, actor-, and revocation-bound idempotency check!
	if req.IdempotencyKey != "" {
		ik := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}
		if entry, seen := b.idempotencyKeys[ik]; seen {
			if (entry.ActorRef != "" && entry.ActorRef != caller.ActorRef) || (entry.PayloadDigest != "" && entry.PayloadDigest != reqDigest) {
				return queue.CommandCaseHandoffResult{}, queue.ErrCommandConflict
			}
			cRec, cExists := b.cases[wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: entry.CaseID}]
			if !cExists || cRec.Revoked {
				return queue.CommandCaseHandoffResult{}, queue.ErrCommandNotFound
			}
			return queue.CommandCaseHandoffResult{CaseID: entry.CaseID, CaseOwner: "Investigate", CreatedNew: false, IncidentMutated: false, OutboxID: req.OutboxID}, nil
		}
	}
	cid := req.ExistingCaseID
	created := false
	if cid == "" {
		prevSeq := b.seq
		b.seq++
		cid = fmt.Sprintf("case-cmd-%d", b.seq)
		created = true
		k := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: cid}
		b.cases[k] = bridgedCase{CaseID: cid, Tenant: req.TenantRef, Environment: req.EnvironmentRef, Status: "investigating"}
		var ik wsScopedIDKey
		if req.IdempotencyKey != "" {
			ik = wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}
			b.idempotencyKeys[ik] = caseBridgeIdemEntry{
				Tenant: req.TenantRef, Environment: req.EnvironmentRef, IdempotencyKey: req.IdempotencyKey,
				ActorRef: caller.ActorRef, PayloadDigest: reqDigest, CaseID: cid,
			}
		}
		if err := b.persistLocked(); err != nil {
			delete(b.cases, k)
			if req.IdempotencyKey != "" {
				delete(b.idempotencyKeys, ik)
			}
			b.seq = prevSeq
			return queue.CommandCaseHandoffResult{}, err
		}
	} else {
		k := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: cid}
		existing, exists := b.cases[k]
		if !exists || existing.Revoked {
			return queue.CommandCaseHandoffResult{}, queue.ErrCommandNotFound
		}
		if req.IdempotencyKey != "" {
			ik := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}
			b.idempotencyKeys[ik] = caseBridgeIdemEntry{
				Tenant: req.TenantRef, Environment: req.EnvironmentRef, IdempotencyKey: req.IdempotencyKey,
				ActorRef: caller.ActorRef, PayloadDigest: reqDigest, CaseID: cid,
			}
			if err := b.persistLocked(); err != nil {
				delete(b.idempotencyKeys, ik)
				return queue.CommandCaseHandoffResult{}, err
			}
		}
	}
	return queue.CommandCaseHandoffResult{CaseID: cid, CaseOwner: "Investigate", CreatedNew: created, IncidentMutated: false, OutboxID: req.OutboxID}, nil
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

// GovernExternalBackend is the real authoritative Govern runtime port injected when Govern is deployed (CMD-03).
type GovernExternalBackend interface {
	CreateActionRequest(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error)
}

// SharedExportExternalBackend is the real authoritative Shared Export runtime port injected when Shared Export is deployed (CMD-03).
type SharedExportExternalBackend interface {
	CreateExportJob(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandExportRequest) (queue.CommandExportReceipt, error)
}

type governHandoffSnapshot struct {
	SchemaVersion int                               `json:"schema_version"`
	Results       []queue.AuthorizedGovernResult    `json:"results,omitempty"`
	Receipts      []governPersistedReceipt          `json:"receipts,omitempty"`
	Blocked       []queue.CommandActionRequestInput `json:"blocked_preparations,omitempty"`
}

type governPersistedReceipt struct {
	Tenant         string                           `json:"tenant"`
	Environment    string                           `json:"environment"`
	IdempotencyKey string                           `json:"idempotency_key"`
	ActorRef       string                           `json:"actor_ref,omitempty"`
	PayloadDigest  string                           `json:"payload_digest,omitempty"`
	Receipt        queue.GovernActionRequestReceipt `json:"receipt"`
}

// GovernBoundaryAdapter is the honest, durable Govern boundary for Command Action Requests and Result reads.
// When no authoritative GovernExternalBackend is wired, it NEVER fabricates an ActionRequestID; instead it
// durably records the preparation and returns blocked-no-canonical-owner / ErrCommandExternalUnavailable (CMD-03).
type GovernBoundaryAdapter struct {
	auth     *WorkspaceCommandAuthorizer
	path     string
	backend  GovernExternalBackend
	mu       sync.RWMutex
	flightMu sync.Mutex
	inFlight map[wsScopedIDKey]bool
	results  map[wsScopedIDKey]queue.AuthorizedGovernResult
	receipts map[wsScopedIDKey]governPersistedReceipt
	blocked  []queue.CommandActionRequestInput
}

func NewGovernBoundaryAdapter(auth *WorkspaceCommandAuthorizer) *GovernBoundaryAdapter {
	return &GovernBoundaryAdapter{
		auth:     auth,
		inFlight: make(map[wsScopedIDKey]bool),
		results:  make(map[wsScopedIDKey]queue.AuthorizedGovernResult),
		receipts: make(map[wsScopedIDKey]governPersistedReceipt),
	}
}

func (g *GovernBoundaryAdapter) acquireFlight(tenant, env, key string) (func(), bool) {
	if key == "" {
		return func() {}, true
	}
	g.flightMu.Lock()
	defer g.flightMu.Unlock()
	if g.inFlight == nil {
		g.inFlight = make(map[wsScopedIDKey]bool)
	}
	fk := wsScopedIDKey{tenant: tenant, env: env, id: key}
	if g.inFlight[fk] {
		return nil, false
	}
	g.inFlight[fk] = true
	return func() {
		g.flightMu.Lock()
		delete(g.inFlight, fk)
		g.flightMu.Unlock()
	}, true
}

func NewFileGovernBoundaryAdapter(path string, auth *WorkspaceCommandAuthorizer) (*GovernBoundaryAdapter, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("govern boundary path must be absolute")
	}
	g := NewGovernBoundaryAdapter(auth)
	g.path = filepath.Clean(path)
	if statInfo, statErr := os.Lstat(filepath.Dir(g.path)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireHostFileLock(context.Background(), g.path)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := g.reloadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return g, nil
}

func (g *GovernBoundaryAdapter) SetBackend(backend GovernExternalBackend) {
	g.mu.Lock()
	g.backend = backend
	g.mu.Unlock()
}

func (g *GovernBoundaryAdapter) reloadLocked() error {
	if g.path == "" {
		return nil
	}
	raw, exists, err := readBoundedCaseSnapshot(g.path, maxCaseBridgeSnapshotBytes)
	if err != nil {
		return err
	}
	if !exists {
		g.results = make(map[wsScopedIDKey]queue.AuthorizedGovernResult)
		g.receipts = make(map[wsScopedIDKey]governPersistedReceipt)
		g.blocked = nil
		return nil
	}
	var snap governHandoffSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return err
	}
	if snap.SchemaVersion != 1 {
		return errors.New("invalid govern handoff snapshot schema")
	}
	resMap := make(map[wsScopedIDKey]queue.AuthorizedGovernResult, len(snap.Results))
	for _, r := range snap.Results {
		resMap[wsScopedIDKey{tenant: r.Tenant, env: r.Environment, id: r.ID}] = r
	}
	recMap := make(map[wsScopedIDKey]governPersistedReceipt, len(snap.Receipts))
	for _, r := range snap.Receipts {
		recMap[wsScopedIDKey{tenant: r.Tenant, env: r.Environment, id: r.IdempotencyKey}] = r
	}
	g.results = resMap
	g.receipts = recMap
	g.blocked = append([]queue.CommandActionRequestInput(nil), snap.Blocked...)
	return nil
}

func (g *GovernBoundaryAdapter) persistLocked() error {
	if g.path == "" {
		return nil
	}
	snap := governHandoffSnapshot{SchemaVersion: 1, Blocked: append([]queue.CommandActionRequestInput(nil), g.blocked...)}
	for _, r := range g.results {
		snap.Results = append(snap.Results, r)
	}
	sort.Slice(snap.Results, func(i, j int) bool {
		if snap.Results[i].Tenant != snap.Results[j].Tenant {
			return snap.Results[i].Tenant < snap.Results[j].Tenant
		}
		if snap.Results[i].Environment != snap.Results[j].Environment {
			return snap.Results[i].Environment < snap.Results[j].Environment
		}
		return snap.Results[i].ID < snap.Results[j].ID
	})
	for _, rec := range g.receipts {
		snap.Receipts = append(snap.Receipts, rec)
	}
	sort.Slice(snap.Receipts, func(i, j int) bool {
		if snap.Receipts[i].Tenant != snap.Receipts[j].Tenant {
			return snap.Receipts[i].Tenant < snap.Receipts[j].Tenant
		}
		if snap.Receipts[i].Environment != snap.Receipts[j].Environment {
			return snap.Receipts[i].Environment < snap.Receipts[j].Environment
		}
		return snap.Receipts[i].IdempotencyKey < snap.Receipts[j].IdempotencyKey
	})
	return writeBoundedCaseSnapshot(g.path, snap, maxCaseBridgeSnapshotBytes)
}

func (g *GovernBoundaryAdapter) RegisterResult(res queue.AuthorizedGovernResult) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.path != "" {
		unlock, err := acquireHostFileLock(context.Background(), g.path)
		if err == nil {
			defer unlock()
			_ = g.reloadLocked()
		}
	}
	g.results[wsScopedIDKey{tenant: res.Tenant, env: res.Environment, id: res.ID}] = res
	_ = g.persistLocked()
}

func (g *GovernBoundaryAdapter) appendBlockedDedupLocked(req queue.CommandActionRequestInput) {
	for _, existing := range g.blocked {
		if existing.TenantRef == req.TenantRef && existing.EnvironmentRef == req.EnvironmentRef &&
			existing.IdempotencyKey != "" && existing.IdempotencyKey == req.IdempotencyKey {
			return
		}
	}
	const maxBlockedRecords = 256
	if len(g.blocked) >= maxBlockedRecords {
		g.blocked = append(g.blocked[1:], req)
		return
	}
	g.blocked = append(g.blocked, req)
}

func (g *GovernBoundaryAdapter) SubmitActionRequest(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandActionRequestInput) (queue.GovernActionRequestReceipt, error) {
	if g == nil || g.auth == nil || ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandUnauthorized
	}
	hasPerm, err := g.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, queue.PermGovernActionRequestCreate)
	if err != nil || !hasPerm {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandUnauthorized
	}
	releaseFlight, acquired := g.acquireFlight(req.TenantRef, req.EnvironmentRef, req.IdempotencyKey)
	if !acquired {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandConflict
	}
	defer releaseFlight()

	reqDigest := computeHostAdapterDigest("govern-action-req", req.TenantRef, req.EnvironmentRef, caller.ActorRef, req.IncidentID, req.EscalationID, req.ProposedAction, strings.TrimSpace(req.TargetScope))

	g.mu.Lock()
	backend := g.backend
	if g.path != "" {
		unlock, lErr := acquireHostFileLock(ctx, g.path)
		if lErr != nil {
			g.mu.Unlock()
			return queue.GovernActionRequestReceipt{}, lErr
		}
		if err := g.reloadLocked(); err != nil {
			unlock()
			g.mu.Unlock()
			return queue.GovernActionRequestReceipt{}, err
		}
		if req.IdempotencyKey != "" {
			if cached, ok := g.receipts[wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}]; ok {
				unlock()
				g.mu.Unlock()
				if (cached.ActorRef != "" && cached.ActorRef != caller.ActorRef) || (cached.PayloadDigest != "" && cached.PayloadDigest != reqDigest) {
					return queue.GovernActionRequestReceipt{}, queue.ErrCommandConflict
				}
				return cached.Receipt, nil
			}
		}
		if backend == nil {
			g.appendBlockedDedupLocked(req)
			_ = g.persistLocked()
			unlock()
			g.mu.Unlock()
			return queue.GovernActionRequestReceipt{
				State:                       "blocked-no-canonical-owner",
				DecisionCreated:             false,
				ExecutionTriggered:          false,
				AuthoritativeOwnerConfirmed: false,
				OutboxID:                    req.OutboxID,
				IdempotencyKey:              req.IdempotencyKey,
			}, queue.ErrCommandExternalUnavailable
		}
		unlock()
	} else {
		if req.IdempotencyKey != "" {
			if cached, ok := g.receipts[wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}]; ok {
				g.mu.Unlock()
				if (cached.ActorRef != "" && cached.ActorRef != caller.ActorRef) || (cached.PayloadDigest != "" && cached.PayloadDigest != reqDigest) {
					return queue.GovernActionRequestReceipt{}, queue.ErrCommandConflict
				}
				return cached.Receipt, nil
			}
		}
		if backend == nil {
			g.appendBlockedDedupLocked(req)
			g.mu.Unlock()
			return queue.GovernActionRequestReceipt{
				State:                       "blocked-no-canonical-owner",
				DecisionCreated:             false,
				ExecutionTriggered:          false,
				AuthoritativeOwnerConfirmed: false,
				OutboxID:                    req.OutboxID,
				IdempotencyKey:              req.IdempotencyKey,
			}, queue.ErrCommandExternalUnavailable
		}
	}
	g.mu.Unlock()

	// Call authoritative GovernExternalBackend outside lock (serialized per IdempotencyKey via acquireFlight)!
	rec, err := backend.CreateActionRequest(ctx, caller, req)
	if err != nil {
		return rec, err
	}
	if rec.DecisionCreated || rec.ExecutionTriggered {
		return queue.GovernActionRequestReceipt{}, queue.ErrCommandGovernBoundary
	}
	if !rec.AuthoritativeOwnerConfirmed || strings.TrimSpace(rec.ActionRequestID) == "" {
		return rec, queue.ErrCommandExternalUnavailable
	}
	rec.OutboxID = req.OutboxID
	rec.IdempotencyKey = req.IdempotencyKey

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.path != "" {
		unlock, lErr := acquireHostFileLock(ctx, g.path)
		if lErr != nil {
			return queue.GovernActionRequestReceipt{}, lErr
		}
		defer unlock()
		if err := g.reloadLocked(); err != nil {
			return queue.GovernActionRequestReceipt{}, err
		}
	}
	if req.IdempotencyKey != "" {
		rk := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}
		g.receipts[rk] = governPersistedReceipt{
			Tenant: req.TenantRef, Environment: req.EnvironmentRef, IdempotencyKey: req.IdempotencyKey,
			ActorRef: caller.ActorRef, PayloadDigest: reqDigest, Receipt: rec,
		}
	}
	if err := g.persistLocked(); err != nil {
		return queue.GovernActionRequestReceipt{}, err
	}
	return rec, nil
}

func (g *GovernBoundaryAdapter) ReadAuthorizedGovernResult(ctx context.Context, principal, tenant, env, resultID string) (*queue.AuthorizedGovernResult, error) {
	if g == nil || g.auth == nil || ctx == nil || ctx.Err() != nil {
		return nil, queue.ErrCommandUnauthorized
	}
	hasPerm, err := g.auth.HasPermission(ctx, principal, tenant, env, queue.PermGovernResultRead)
	if err != nil || !hasPerm {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.path != "" {
		unlock, lErr := acquireHostFileLock(ctx, g.path)
		if lErr != nil {
			return nil, lErr
		}
		defer unlock()
		if err := g.reloadLocked(); err != nil {
			return nil, err
		}
	}
	res, ok := g.results[wsScopedIDKey{tenant: tenant, env: env, id: resultID}]
	if !ok {
		return nil, nil
	}
	cp := res
	return &cp, nil
}

type exportPersistedReceipt struct {
	Tenant         string                     `json:"tenant"`
	Environment    string                     `json:"environment"`
	IdempotencyKey string                     `json:"idempotency_key"`
	ActorRef       string                     `json:"actor_ref,omitempty"`
	PayloadDigest  string                     `json:"payload_digest,omitempty"`
	Receipt        queue.CommandExportReceipt `json:"receipt"`
}

type exportHandoffSnapshot struct {
	SchemaVersion int                      `json:"schema_version"`
	Receipts      []exportPersistedReceipt `json:"receipts,omitempty"`
}

// WorkspaceSharedExportAdapter delegates Command bulk exports to Shared Capabilities.
// When no authoritative SharedExportExternalBackend is wired, it NEVER fabricates an ExportJobID;
// instead it returns blocked-no-canonical-owner / ErrCommandExternalUnavailable (CMD-03).
type WorkspaceSharedExportAdapter struct {
	auth     *WorkspaceCommandAuthorizer
	path     string
	backend  SharedExportExternalBackend
	mu       sync.Mutex
	flightMu sync.Mutex
	inFlight map[wsScopedIDKey]bool
	receipts map[wsScopedIDKey]exportPersistedReceipt
}

func NewFileWorkspaceSharedExportAdapter(path string, auth *WorkspaceCommandAuthorizer) (*WorkspaceSharedExportAdapter, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("shared export adapter path must be absolute")
	}
	e := &WorkspaceSharedExportAdapter{
		auth:     auth,
		path:     filepath.Clean(path),
		inFlight: make(map[wsScopedIDKey]bool),
		receipts: make(map[wsScopedIDKey]exportPersistedReceipt),
	}
	if statInfo, statErr := os.Lstat(filepath.Dir(e.path)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireHostFileLock(context.Background(), e.path)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if err := e.reloadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	return e, nil
}

func (e *WorkspaceSharedExportAdapter) acquireFlight(tenant, env, key string) (func(), bool) {
	if key == "" {
		return func() {}, true
	}
	e.flightMu.Lock()
	defer e.flightMu.Unlock()
	if e.inFlight == nil {
		e.inFlight = make(map[wsScopedIDKey]bool)
	}
	fk := wsScopedIDKey{tenant: tenant, env: env, id: key}
	if e.inFlight[fk] {
		return nil, false
	}
	e.inFlight[fk] = true
	return func() {
		e.flightMu.Lock()
		delete(e.inFlight, fk)
		e.flightMu.Unlock()
	}, true
}

func (e *WorkspaceSharedExportAdapter) SetBackend(backend SharedExportExternalBackend) {
	e.mu.Lock()
	e.backend = backend
	e.mu.Unlock()
}

func (e *WorkspaceSharedExportAdapter) reloadLocked() error {
	if e.path == "" {
		return nil
	}
	raw, exists, err := readBoundedCaseSnapshot(e.path, maxCaseBridgeSnapshotBytes)
	if err != nil {
		return err
	}
	if !exists {
		e.receipts = make(map[wsScopedIDKey]exportPersistedReceipt)
		return nil
	}
	var snap exportHandoffSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return err
	}
	if snap.SchemaVersion != 1 {
		return errors.New("invalid export handoff snapshot schema")
	}
	m := make(map[wsScopedIDKey]exportPersistedReceipt, len(snap.Receipts))
	for _, r := range snap.Receipts {
		m[wsScopedIDKey{tenant: r.Tenant, env: r.Environment, id: r.IdempotencyKey}] = r
	}
	e.receipts = m
	return nil
}

func (e *WorkspaceSharedExportAdapter) persistLocked() error {
	if e.path == "" {
		return nil
	}
	snap := exportHandoffSnapshot{SchemaVersion: 1}
	for _, r := range e.receipts {
		snap.Receipts = append(snap.Receipts, r)
	}
	sort.Slice(snap.Receipts, func(i, j int) bool {
		if snap.Receipts[i].Tenant != snap.Receipts[j].Tenant {
			return snap.Receipts[i].Tenant < snap.Receipts[j].Tenant
		}
		if snap.Receipts[i].Environment != snap.Receipts[j].Environment {
			return snap.Receipts[i].Environment < snap.Receipts[j].Environment
		}
		return snap.Receipts[i].IdempotencyKey < snap.Receipts[j].IdempotencyKey
	})
	return writeBoundedCaseSnapshot(e.path, snap, maxCaseBridgeSnapshotBytes)
}

func (e *WorkspaceSharedExportAdapter) PrepareExportJob(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandExportRequest) (queue.CommandExportReceipt, error) {
	if e == nil || e.auth == nil || ctx == nil || ctx.Err() != nil || caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.CommandExportReceipt{}, queue.ErrCommandUnauthorized
	}
	hasPerm, err := e.auth.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, queue.PermSharedReportExport)
	if err != nil || !hasPerm {
		return queue.CommandExportReceipt{}, queue.ErrCommandUnauthorized
	}
	releaseFlight, acquired := e.acquireFlight(req.TenantRef, req.EnvironmentRef, req.IdempotencyKey)
	if !acquired {
		return queue.CommandExportReceipt{}, queue.ErrCommandConflict
	}
	defer releaseFlight()

	refs := append([]string(nil), req.ItemRefs...)
	sort.Strings(refs)
	reqDigest := computeHostAdapterDigest("shared-export-job", req.TenantRef, req.EnvironmentRef, caller.ActorRef, req.Format, strings.Join(refs, ","))

	e.mu.Lock()
	backend := e.backend
	if e.receipts == nil {
		e.receipts = make(map[wsScopedIDKey]exportPersistedReceipt)
	}
	if e.path != "" {
		unlock, lErr := acquireHostFileLock(ctx, e.path)
		if lErr != nil {
			e.mu.Unlock()
			return queue.CommandExportReceipt{}, lErr
		}
		if err := e.reloadLocked(); err != nil {
			unlock()
			e.mu.Unlock()
			return queue.CommandExportReceipt{}, err
		}
		unlock()
	}
	if req.IdempotencyKey != "" {
		if cached, ok := e.receipts[wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}]; ok {
			e.mu.Unlock()
			if (cached.ActorRef != "" && cached.ActorRef != caller.ActorRef) || (cached.PayloadDigest != "" && cached.PayloadDigest != reqDigest) {
				return queue.CommandExportReceipt{}, queue.ErrCommandConflict
			}
			return cached.Receipt, nil
		}
	}
	e.mu.Unlock()

	if backend == nil {
		return queue.CommandExportReceipt{
			OwnerModule:                 "Shared",
			Status:                      "blocked-no-canonical-owner",
			ExportEngineOwned:           false,
			AuthoritativeOwnerConfirmed: false,
			OutboxID:                    req.OutboxID,
			IdempotencyKey:              req.IdempotencyKey,
			ItemCount:                   len(req.ItemRefs),
		}, queue.ErrCommandExternalUnavailable
	}
	rec, err := backend.CreateExportJob(ctx, caller, req)
	if err != nil {
		return rec, err
	}
	if rec.ExportEngineOwned || !rec.AuthoritativeOwnerConfirmed || strings.TrimSpace(rec.ExportJobID) == "" {
		return rec, queue.ErrCommandExternalUnavailable
	}
	rec.OutboxID = req.OutboxID
	rec.IdempotencyKey = req.IdempotencyKey

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.path != "" {
		unlock, lErr := acquireHostFileLock(ctx, e.path)
		if lErr != nil {
			return queue.CommandExportReceipt{}, lErr
		}
		defer unlock()
		if err := e.reloadLocked(); err != nil {
			return queue.CommandExportReceipt{}, err
		}
	}
	if req.IdempotencyKey != "" {
		rk := wsScopedIDKey{tenant: req.TenantRef, env: req.EnvironmentRef, id: req.IdempotencyKey}
		e.receipts[rk] = exportPersistedReceipt{
			Tenant: req.TenantRef, Environment: req.EnvironmentRef, IdempotencyKey: req.IdempotencyKey,
			ActorRef: caller.ActorRef, PayloadDigest: reqDigest, Receipt: rec,
		}
	}
	if err := e.persistLocked(); err != nil {
		return queue.CommandExportReceipt{}, err
	}
	return rec, nil
}

// CommandInvestigateWorkspace wires durable Command services, CanonicalCommandOwner (all 10 read ports),
// durable Identity Directory, durable Investigation Timeline, honest Govern & Shared Export boundaries,
// and the same-origin HTTP router (CMD-01..CMD-10).
type CommandInvestigateWorkspace struct {
	Dir               string
	Policy            *UnifiedCommandPolicy
	Auth              *WorkspaceCommandAuthorizer
	IdentityDir       *WorkspaceIdentityDirectory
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
	idDir, err := NewFileWorkspaceIdentityDirectory(filepath.Join(dir, "identities.json"))
	if err != nil {
		return nil, err
	}
	caseBridge, err := NewFileWorkspaceInvestigateCaseBridge(filepath.Join(dir, "cases.json"), auth)
	if err != nil {
		return nil, err
	}
	gov, err := NewFileGovernBoundaryAdapter(filepath.Join(dir, "govern_handoffs.json"), auth)
	if err != nil {
		return nil, err
	}
	exp, err := NewFileWorkspaceSharedExportAdapter(filepath.Join(dir, "export_handoffs.json"), auth)
	if err != nil {
		return nil, err
	}

	cmdOwner, err := queue.NewCanonicalCommandOwner(cmdStore, auth, caseBridge)
	if err != nil {
		return nil, err
	}
	// CMD-01: Wire live cmdOwner (unified live RBAC + live scope + object revocations), auth (owner-service separation),
	// durable idDir (CMD-07), and live govResultOwner (CMD-10) into ALL 9 Command services!
	qSvc, _ := queue.NewCommandQueueService(cmdStore, cmdOwner, pol)
	qSvc.WithAuthorizer(cmdOwner)
	asgnSvc, _ := queue.NewAssignmentService(cmdStore, pol)
	asgnSvc.WithAuthorizer(cmdOwner).WithIdentityResolver(idDir)
	ownSvc, _ := queue.NewOwnershipService(cmdStore, pol)
	ownSvc.WithAuthorizer(cmdOwner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idDir)
	prioSvc, _ := queue.NewPriorityService(cmdStore, pol)
	prioSvc.WithAuthorizer(cmdOwner)
	slaSvc, _ := queue.NewSLAService(cmdStore, pol)
	slaSvc.WithAuthorizer(cmdOwner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idDir)
	incSvc, _ := queue.NewIncidentService(cmdStore, pol, caseBridge, gov)
	incSvc.WithAuthorizer(cmdOwner).WithOwnerServiceAuthorizer(auth).WithGovernResultOwner(gov)
	tskSvc, _ := queue.NewTaskService(cmdStore, pol)
	tskSvc.WithAuthorizer(cmdOwner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idDir).WithGovernResultOwner(gov)
	bulkSvc, _ := queue.NewBulkService(cmdStore, cmdOwner, pol, exp)
	bulkSvc.WithIdentityResolver(idDir)
	escSvc, _ := queue.NewEscalationService(cmdStore, pol, caseBridge, gov)
	escSvc.WithAuthorizer(cmdOwner).WithIdentityResolver(idDir)

	srcBridge := &WorkspaceTimelineSourceBridge{auth: auth, cases: caseBridge}
	tlSvc, err := timeline.NewTimelineMutationService(tlStore, timelineCommandPolicyAdapter{base: pol}, caseBridge, srcBridge)
	if err != nil {
		return nil, err
	}
	return &CommandInvestigateWorkspace{
		Dir: dir, Policy: pol, Auth: auth, IdentityDir: idDir, CaseBridge: caseBridge, Govern: gov, Export: exp,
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
