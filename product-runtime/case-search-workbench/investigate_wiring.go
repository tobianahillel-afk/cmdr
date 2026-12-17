package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type scopedRevocationKey struct {
	tenant string
	env    string
	kind   string
	id     string
}

// UnifiedClass2Policy enforces OPEN-013 across all seven Investigate runtime modules
// with live revocable toggle and zero silent bypasses.
type UnifiedClass2Policy struct {
	mu      sync.RWMutex
	denied  bool
	blocked map[string]bool
}

func NewUnifiedClass2Policy() *UnifiedClass2Policy {
	return &UnifiedClass2Policy{blocked: make(map[string]bool)}
}

func (p *UnifiedClass2Policy) SetDenied(v bool) {
	p.mu.Lock()
	p.denied = v
	p.mu.Unlock()
}

func (p *UnifiedClass2Policy) check(ctx context.Context, action string) (bool, string, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, "context-cancelled", context.Canceled
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.denied || p.blocked[action] {
		return false, "open-013-policy-denied", nil
	}
	return true, "open-013-policy-allow", nil
}

func (p *UnifiedClass2Policy) CheckClass2Authority(ctx context.Context, req search.Class2PolicyRequest) (bool, string, error) {
	return p.check(ctx, req.Action)
}

type inspectionPolicyAdapter struct{ base *UnifiedClass2Policy }

func (a inspectionPolicyAdapter) CheckClass2Authority(ctx context.Context, req inspection.Class2PolicyRequest) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

type casePolicyAdapter struct{ base *UnifiedClass2Policy }

func (a casePolicyAdapter) CheckClass2Authority(ctx context.Context, req casequeue.Class2PolicyRequest) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

type timelinePolicyAdapter struct{ base *UnifiedClass2Policy }

func (a timelinePolicyAdapter) CheckClass2Authority(ctx context.Context, req timeline.TimelineClass2Request) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

// StoreCaseAuthority wires investigation-timeline CaseAuthorityPort directly to durable InvestigateCaseStore.
type StoreCaseAuthority struct {
	store   *casequeue.InvestigateCaseStore
	mu      sync.RWMutex
	revoked map[scopedRevocationKey]bool
}

func NewStoreCaseAuthority(store *casequeue.InvestigateCaseStore) *StoreCaseAuthority {
	return &StoreCaseAuthority{
		store:   store,
		revoked: make(map[scopedRevocationKey]bool),
	}
}

func (a *StoreCaseAuthority) RevokeCaseForScope(tenantRef, envRef, caseID string) {
	a.mu.Lock()
	a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: "case", id: caseID}] = true
	a.mu.Unlock()
}

func (a *StoreCaseAuthority) ListCasesForScope(ctx context.Context, tenantRef, environmentRef string) ([]string, error) {
	if a == nil || a.store == nil || ctx == nil || ctx.Err() != nil {
		return nil, errors.New("case authority unavailable")
	}
	list := a.store.ListCases(tenantRef, environmentRef)
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.CaseID)
	}
	return ids, nil
}

func (a *StoreCaseAuthority) AuthorizeCaseRead(ctx context.Context, principal timeline.PrincipalIdentity, caseID string) (string, error) {
	if a == nil || a.store == nil || ctx == nil || ctx.Err() != nil {
		return "deny", nil
	}
	a.mu.RLock()
	revoked := a.revoked[scopedRevocationKey{tenant: principal.TenantRef, env: principal.EnvironmentRef, kind: "case", id: caseID}]
	a.mu.RUnlock()
	if revoked || !principalHasPerm(principal.Permissions, casequeue.PermCaseRead) {
		return "deny", nil
	}
	c, ok := a.store.GetCase(principal.TenantRef, caseID)
	if !ok || c.EnvironmentRef != principal.EnvironmentRef {
		return "deny", nil
	}
	return "allow", nil
}

// StoreSourceAuthority wires investigation-timeline SourceAuthorityPort directly to FileTelemetryEventStore
// and InvestigateCaseStore, strictly enforcing Case/tenant/environment ownership on both resolution and authorization (P1-1).
type StoreSourceAuthority struct {
	events  search.TelemetryEventStore
	cases   *casequeue.InvestigateCaseStore
	mu      sync.RWMutex
	revoked map[scopedRevocationKey]bool
}

func NewStoreSourceAuthority(events search.TelemetryEventStore, cases *casequeue.InvestigateCaseStore) *StoreSourceAuthority {
	return &StoreSourceAuthority{
		events:  events,
		cases:   cases,
		revoked: make(map[scopedRevocationKey]bool),
	}
}

func (a *StoreSourceAuthority) RevokeObject(tenantRef, envRef, kind, objectID string) {
	a.mu.Lock()
	a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: objectID}] = true
	a.mu.Unlock()
}

func caseHasLinkedEvent(c casequeue.CaseRecord, source, eventRef string) bool {
	for _, lnk := range c.EventLinks {
		if lnk.EventRef == eventRef && (source == "" || lnk.SourceRef == source) {
			return true
		}
	}
	return false
}

func expectedSourcePermission(kind string) (string, bool) {
	switch kind {
	case "telemetry-event":
		return search.PermissionTelemetryRead, true
	case "artifact":
		return casequeue.PermArtifactRead, true
	case "evidence":
		return casequeue.PermEvidenceRead, true
	case "hypothesis":
		return casequeue.PermHypothesisRead, true
	case "finding":
		return casequeue.PermFindingRead, true
	default:
		return "", false
	}
}

func (a *StoreSourceAuthority) ResolveSourceIdentity(ctx context.Context, tenantRef, environmentRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	if a == nil || a.cases == nil || a.events == nil || ctx == nil || ctx.Err() != nil {
		return timeline.SourceOwnerIdentity{}, errors.New("source authority unavailable")
	}
	parts := strings.SplitN(sourceRef, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return timeline.SourceOwnerIdentity{}, errors.New("invalid canonical source reference")
	}
	c, caseOK := a.cases.GetCase(tenantRef, caseID)
	if !caseOK || c.EnvironmentRef != environmentRef {
		return timeline.SourceOwnerIdentity{}, errors.New("case unavailable")
	}
	prefix, id := parts[0], parts[1]
	switch prefix {
	case "event":
		sub := strings.SplitN(id, "@", 2)
		if len(sub) != 2 || !caseHasLinkedEvent(c, sub[0], sub[1]) {
			return timeline.SourceOwnerIdentity{}, errors.New("event not linked to case")
		}
		rec, err := a.events.GetEvent(ctx, tenantRef, environmentRef, sub[0], sub[1])
		if err != nil {
			return timeline.SourceOwnerIdentity{}, err
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "telemetry-event", ObjectID: rec.EventRef,
			Tenant: rec.TenantRef, Environment: rec.EnvironmentRef, CaseID: caseID,
		}, nil
	case "artifact":
		art, ok := a.cases.GetArtifact(tenantRef, id)
		if !ok || art.EnvironmentRef != environmentRef || art.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("artifact not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "artifact", ObjectID: art.ArtifactID,
			Tenant: art.TenantRef, Environment: art.EnvironmentRef, CaseID: art.CaseID,
		}, nil
	case "evidence":
		ev, ok := a.cases.GetEvidence(tenantRef, id)
		if !ok || ev.EnvironmentRef != environmentRef || ev.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("evidence not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "evidence", ObjectID: ev.EvidenceID,
			Tenant: ev.TenantRef, Environment: ev.EnvironmentRef, CaseID: ev.CaseID,
		}, nil
	case "hypothesis":
		h, ok := a.cases.GetHypothesis(tenantRef, id)
		if !ok || h.EnvironmentRef != environmentRef || h.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("hypothesis not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "hypothesis", ObjectID: h.HypothesisID,
			Tenant: h.TenantRef, Environment: h.EnvironmentRef, CaseID: h.CaseID,
		}, nil
	case "finding":
		f, ok := a.cases.GetFinding(tenantRef, id)
		if !ok || f.EnvironmentRef != environmentRef || f.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("finding not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "finding", ObjectID: f.FindingID,
			Tenant: f.TenantRef, Environment: f.EnvironmentRef, CaseID: f.CaseID,
		}, nil
	default:
		return timeline.SourceOwnerIdentity{}, errors.New("unsupported source kind")
	}
}

// AuthorizeSourceRead re-verifies tenant/env binding, canonical kind->permission mapping,
// scoped revocation, AND live object ownership/Case membership (P1-1).
func (a *StoreSourceAuthority) AuthorizeSourceRead(ctx context.Context, principal timeline.PrincipalIdentity, ident timeline.SourceOwnerIdentity, permission string) (string, error) {
	if a == nil || a.cases == nil || a.events == nil || ctx == nil || ctx.Err() != nil {
		return "deny", nil
	}
	if ident.Tenant != principal.TenantRef || ident.Environment != principal.EnvironmentRef {
		return "deny", nil
	}
	wantPerm, supported := expectedSourcePermission(ident.Kind)
	if !supported || permission != wantPerm || !principalHasPerm(principal.Permissions, wantPerm) {
		return "deny", nil
	}
	a.mu.RLock()
	revoked := a.revoked[scopedRevocationKey{tenant: ident.Tenant, env: ident.Environment, kind: ident.Kind, id: ident.ObjectID}]
	a.mu.RUnlock()
	if revoked {
		return "deny", nil
	}
	c, caseOK := a.cases.GetCase(ident.Tenant, ident.CaseID)
	if !caseOK || c.EnvironmentRef != ident.Environment {
		return "deny", nil
	}
	switch ident.Kind {
	case "telemetry-event":
		for _, lnk := range c.EventLinks {
			if lnk.EventRef == ident.ObjectID {
				if _, err := a.events.GetEvent(ctx, ident.Tenant, ident.Environment, lnk.SourceRef, ident.ObjectID); err == nil {
					return "allow", nil
				}
			}
		}
		return "deny", nil
	case "artifact":
		art, ok := a.cases.GetArtifact(ident.Tenant, ident.ObjectID)
		if !ok || art.EnvironmentRef != ident.Environment || art.CaseID != ident.CaseID {
			return "deny", nil
		}
	case "evidence":
		ev, ok := a.cases.GetEvidence(ident.Tenant, ident.ObjectID)
		if !ok || ev.EnvironmentRef != ident.Environment || ev.CaseID != ident.CaseID {
			return "deny", nil
		}
	case "hypothesis":
		h, ok := a.cases.GetHypothesis(ident.Tenant, ident.ObjectID)
		if !ok || h.EnvironmentRef != ident.Environment || h.CaseID != ident.CaseID {
			return "deny", nil
		}
	case "finding":
		f, ok := a.cases.GetFinding(ident.Tenant, ident.ObjectID)
		if !ok || f.EnvironmentRef != ident.Environment || f.CaseID != ident.CaseID {
			return "deny", nil
		}
	}
	return "allow", nil
}

func (a *StoreSourceAuthority) isRevoked(tenantRef, envRef, kind, id string) bool {
	if a == nil {
		return true
	}
	a.mu.RLock()
	rev := a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: id}]
	a.mu.RUnlock()
	return rev
}

// RegisteredExternalSource represents an owner-verified external "result" or "document" source
// registered in the workspace for CAP-INV-107 Evidence creation and qualification.
type RegisteredExternalSource struct {
	TenantRef      string
	EnvironmentRef string
	CaseID         string
	Kind           string // "result" or "document"
	ID             string
	Available      bool
}

// WorkspaceEvidenceSourceResolver resolves and authorizes non-artifact Evidence sources
// ("telemetry-event", "result", "document") live against TelemetryStore, CaseStore, and explicit registries (CAP-INV-107).
type WorkspaceEvidenceSourceResolver struct {
	events   search.TelemetryEventStore
	cases    *casequeue.InvestigateCaseStore
	srcAuth  *StoreSourceAuthority
	mu       sync.RWMutex
	external map[scopedRevocationKey]RegisteredExternalSource
}

func NewWorkspaceEvidenceSourceResolver(events search.TelemetryEventStore, cases *casequeue.InvestigateCaseStore, srcAuth *StoreSourceAuthority) *WorkspaceEvidenceSourceResolver {
	return &WorkspaceEvidenceSourceResolver{
		events:   events,
		cases:    cases,
		srcAuth:  srcAuth,
		external: make(map[scopedRevocationKey]RegisteredExternalSource),
	}
}

func (r *WorkspaceEvidenceSourceResolver) RegisterExternalSource(src RegisteredExternalSource) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.external[scopedRevocationKey{tenant: src.TenantRef, env: src.EnvironmentRef, kind: src.Kind, id: src.ID}] = src
	r.mu.Unlock()
}

func hasCallerPerm(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}

func (r *WorkspaceEvidenceSourceResolver) ResolveEvidenceSource(ctx context.Context, caller casequeue.CallerContext, caseID, sourceKind, sourceID, origin string) (casequeue.ResolvedEvidenceSource, error) {
	if r == nil || r.cases == nil || r.events == nil || ctx == nil || ctx.Err() != nil {
		return casequeue.ResolvedEvidenceSource{}, nil
	}
	if r.srcAuth != nil && r.srcAuth.isRevoked(caller.TenantRef, caller.EnvironmentRef, sourceKind, sourceID) {
		return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
	}
	switch sourceKind {
	case "telemetry-event":
		if !hasCallerPerm(caller.Permissions, search.PermissionTelemetryRead) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		rest, ok := strings.CutPrefix(origin, "event:")
		srcRef, evID, sep := strings.Cut(rest, "@")
		if !ok || !sep || evID != sourceID || srcRef == "" {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		c, cOK := r.cases.GetCase(caller.TenantRef, caseID)
		if !cOK || c.EnvironmentRef != caller.EnvironmentRef || !caseHasLinkedEvent(c, srcRef, sourceID) {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		if _, err := r.events.GetEvent(ctx, caller.TenantRef, caller.EnvironmentRef, srcRef, sourceID); err != nil {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		available := true
		if fresh, found, err := r.events.GetSourceFreshness(ctx, caller.TenantRef, caller.EnvironmentRef, srcRef); err == nil && found && !fresh.Available {
			available = false
		}
		return casequeue.ResolvedEvidenceSource{
			Exists: true, Allowed: true, Available: available,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID,
		}, nil
	case "result", "document":
		wantPerm := casequeue.PermEvidenceRead
		if sourceKind == "result" {
			wantPerm = "perm.govern.result.read"
		}
		if !hasCallerPerm(caller.Permissions, wantPerm) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		r.mu.RLock()
		ext, ok := r.external[scopedRevocationKey{tenant: caller.TenantRef, env: caller.EnvironmentRef, kind: sourceKind, id: sourceID}]
		r.mu.RUnlock()
		if !ok || (ext.CaseID != "" && ext.CaseID != caseID) {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		return casequeue.ResolvedEvidenceSource{
			Exists: true, Allowed: true, Available: ext.Available,
			TenantRef: ext.TenantRef, EnvironmentRef: ext.EnvironmentRef, CaseID: ext.CaseID,
		}, nil
	default:
		return casequeue.ResolvedEvidenceSource{}, nil
	}
}

// WorkspaceReferenceResolver wires Hunt Management ReferenceOwnerResolver to live SearchJobStore,
// SavedQueryAssetStore, and InvestigateCaseStore with accurate degraded/stale/unavailable state mapping (P1-10).
type WorkspaceReferenceResolver struct {
	jobs    search.SearchJobStore
	execs   search.QueryExecutionStore
	assets  savedquery.SavedQueryAssetStore
	cases   *casequeue.InvestigateCaseStore
	now     func() time.Time
	mu      sync.RWMutex
	revoked map[scopedRevocationKey]bool
}

func NewWorkspaceReferenceResolver(jobs search.SearchJobStore, assets savedquery.SavedQueryAssetStore, cases *casequeue.InvestigateCaseStore) *WorkspaceReferenceResolver {
	return &WorkspaceReferenceResolver{
		jobs:    jobs,
		assets:  assets,
		cases:   cases,
		now:     func() time.Time { return time.Now().UTC() },
		revoked: make(map[scopedRevocationKey]bool),
	}
}

func (r *WorkspaceReferenceResolver) WithExecutionStore(execs search.QueryExecutionStore) *WorkspaceReferenceResolver {
	if r != nil {
		r.execs = execs
	}
	return r
}

func (r *WorkspaceReferenceResolver) RevokeReference(tenantRef, envRef string, kind hunt.ReferenceKind, id string) {
	r.mu.Lock()
	r.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: string(kind), id: id}] = true
	r.mu.Unlock()
}

func (r *WorkspaceReferenceResolver) ResolveReference(ctx context.Context, req hunt.ReferenceResolutionRequest) (hunt.ResolvedReference, error) {
	if r == nil || ctx == nil || ctx.Err() != nil {
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
	r.mu.RLock()
	revoked := r.revoked[scopedRevocationKey{tenant: req.TenantRef, env: req.EnvironmentRef, kind: string(req.Kind), id: req.ID}]
	r.mu.RUnlock()
	if revoked {
		return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
	}
	switch req.Kind {
	case hunt.ReferenceSearchJob:
		job, err := r.jobs.Get(ctx, req.TenantRef, req.ID)
		if err != nil {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		state := hunt.ReferenceUnavailable
		switch job.State {
		case search.JobCompleted:
			state = hunt.ReferenceAvailable
		case search.JobPartial:
			state = hunt.ReferencePartial
		}
		if (state == hunt.ReferenceAvailable || state == hunt.ReferencePartial) && r.execs != nil && job.RunID != "" {
			if execRec, execErr := r.execs.GetExecution(ctx, req.TenantRef, job.RunID); execErr == nil && !execRec.ExpiresAt.IsZero() && !r.now().Before(execRec.ExpiresAt.UTC()) {
				state = hunt.ReferenceStale
			}
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: job.Provenance.TenantRef,
			EnvironmentRef: job.Provenance.EnvironmentRef, State: state,
		}, nil
	case hunt.ReferenceQuery:
		all, err := r.assets.List(ctx, req.TenantRef)
		if err != nil {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		for _, a := range all {
			if a.QueryRef != req.ID {
				continue
			}
			state := hunt.ReferenceAvailable
			switch a.LifecycleState {
			case savedquery.LifecycleIncompatible, savedquery.LifecycleArchived:
				state = hunt.ReferenceUnavailable
			case savedquery.LifecycleDeprecated, savedquery.LifecycleSuperseded:
				state = hunt.ReferenceStale
			}
			return hunt.ResolvedReference{
				Exists: true, Allowed: true, TenantRef: a.TenantRef,
				EnvironmentRef: a.EnvironmentRef, State: state,
			}, nil
		}
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	case hunt.ReferenceHypothesis:
		h, ok := r.cases.GetHypothesis(req.TenantRef, req.ID)
		if !ok {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: h.TenantRef,
			EnvironmentRef: h.EnvironmentRef, State: hunt.ReferenceAvailable,
		}, nil
	case hunt.ReferenceCase:
		c, ok := r.cases.GetCase(req.TenantRef, req.ID)
		if !ok {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: c.TenantRef,
			EnvironmentRef: c.EnvironmentRef, State: hunt.ReferenceAvailable,
		}, nil
	default:
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
}

// InvestigateWorkspace composes all seven Investigate runtime modules over durable disk storage.
type InvestigateWorkspace struct {
	Dir               string
	Policy            *UnifiedClass2Policy
	TelemetryStore    *search.FileTelemetryEventStore
	ExecutionStore    *search.FileQueryExecutionStore
	JobStore          *search.FileSearchJobStore
	Backend           *search.DeterministicQueryBackend
	SearchCoordinator *search.SearchJobCoordinator
	AssetStore        *savedquery.FileSavedQueryAssetStore
	QueryAssets       *savedquery.SavedQueryAssetService
	HuntStore         *hunt.FileHuntStore
	RefResolver       *WorkspaceReferenceResolver
	Hunts             *hunt.HuntService
	CaseStore         *casequeue.InvestigateCaseStore
	Cases             *casequeue.CaseService
	SavedViews        *casequeue.SavedViewService
	Hypotheses        *casequeue.HypothesisService
	ObjectLinks       *casequeue.ObjectLinkService
	Artifacts         *casequeue.ArtifactService
	EvidenceSources   *WorkspaceEvidenceSourceResolver
	Evidence          *casequeue.EvidenceService
	Findings          *casequeue.FindingService
	CaseAuthority     *StoreCaseAuthority
	SourceAuthority   *StoreSourceAuthority
	TimelineStore     *timeline.FileTimelineEntryStore
	TimelineMutations *timeline.TimelineMutationService
}

func NewInvestigateWorkspace(
	dir string,
	opAuth search.OperationAuthorizer,
	schemaCatalog savedquery.SourceSchemaCatalog,
	incidents casequeue.IncidentReadPort,
) (*InvestigateWorkspace, error) {
	if !filepath.IsAbs(dir) || opAuth == nil || schemaCatalog == nil {
		return nil, errors.New("investigate workspace requires absolute dir, authorizer, and schema catalog")
	}
	var firstErr error
	capture := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	telStore, err := search.NewFileTelemetryEventStore(filepath.Join(dir, "telemetry.json"))
	capture(err)
	execStore, err := search.NewFileQueryExecutionStore(filepath.Join(dir, "executions.json"))
	capture(err)
	jobStore, err := search.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	capture(err)
	assetStore, err := savedquery.NewFileSavedQueryAssetStore(filepath.Join(dir, "query-assets.json"))
	capture(err)
	caseStore, err := casequeue.NewFileInvestigateCaseStore(filepath.Join(dir, "cases.json"))
	capture(err)
	huntStore, err := hunt.NewFileHuntStore(filepath.Join(dir, "hunts.json"))
	capture(err)
	tlStore, err := timeline.NewFileTimelineEntryStore(filepath.Join(dir, "timeline.json"))
	capture(err)
	if firstErr != nil {
		return nil, firstErr
	}
	backend, err := search.NewDeterministicQueryBackend(telStore, execStore)
	capture(err)
	orch, err := search.NewAuthorizedOrchestrator(backend, opAuth)
	capture(err)
	coord, err := search.NewSearchJobCoordinator(orch, jobStore)
	capture(err)
	policy := NewUnifiedClass2Policy()
	assetSvc := savedquery.NewSavedQueryAssetService(assetStore, schemaCatalog, policy, coord)
	refResolver := NewWorkspaceReferenceResolver(jobStore, assetStore, caseStore).WithExecutionStore(execStore)
	huntSvc := hunt.NewHuntService(huntStore, policy, refResolver, coord, jobStore, assetSvc).WithExecutionStore(execStore)

	cPol := casePolicyAdapter{base: policy}
	caseSvc, err := casequeue.NewCaseService(caseStore, cPol, incidents)
	capture(err)
	viewSvc, err := casequeue.NewSavedViewService(caseStore, cPol)
	capture(err)
	hypSvc, err := casequeue.NewHypothesisService(caseStore, cPol)
	capture(err)
	linkSvc, err := casequeue.NewObjectLinkService(caseStore, cPol)
	capture(err)
	artSvc, err := casequeue.NewArtifactService(caseStore, cPol)
	capture(err)
	caseAuth := NewStoreCaseAuthority(caseStore)
	srcAuth := NewStoreSourceAuthority(telStore, caseStore)
	evSrcResolver := NewWorkspaceEvidenceSourceResolver(telStore, caseStore, srcAuth)
	evSvc, err := casequeue.NewEvidenceService(caseStore, cPol)
	capture(err)
	evSvc.WithSourceResolver(evSrcResolver)
	fndSvc, err := casequeue.NewFindingService(caseStore, cPol)
	capture(err)
	fndSvc.WithSourceResolver(evSrcResolver)
	tlSvc, err := timeline.NewTimelineMutationService(tlStore, timelinePolicyAdapter{base: policy}, caseAuth, srcAuth)
	capture(err)
	if firstErr != nil {
		return nil, firstErr
	}

	return &InvestigateWorkspace{
		Dir:               dir,
		Policy:            policy,
		TelemetryStore:    telStore,
		ExecutionStore:    execStore,
		JobStore:          jobStore,
		Backend:           backend,
		SearchCoordinator: coord,
		AssetStore:        assetStore,
		QueryAssets:       assetSvc,
		HuntStore:         huntStore,
		RefResolver:       refResolver,
		Hunts:             huntSvc,
		CaseStore:         caseStore,
		Cases:             caseSvc,
		SavedViews:        viewSvc,
		Hypotheses:        hypSvc,
		ObjectLinks:       linkSvc,
		Artifacts:         artSvc,
		EvidenceSources:   evSrcResolver,
		Evidence:          evSvc,
		Findings:          fndSvc,
		CaseAuthority:     caseAuth,
		SourceAuthority:   srcAuth,
		TimelineStore:     tlStore,
		TimelineMutations: tlSvc,
	}, nil
}

// NewInspectionHTTPHandler wires CAP-INV-004 Event Inspection HTTP host to durable SearchJobStore and TelemetryEventStore.
func (w *InvestigateWorkspace) NewInspectionHTTPHandler(
	sessions inspectionhost.SessionResolver,
	searchPol inspectionhost.SearchResultAccessPolicy,
	telPol inspectionhost.TelemetryAccessPolicy,
) (http.Handler, error) {
	searchOwner, err := inspectionhost.NewSearchJobStoreOwner(w.JobStore, searchPol)
	if err != nil {
		return nil, err
	}
	telOwner, err := inspectionhost.NewTelemetryStoreOwner(w.TelemetryStore, telPol)
	if err != nil {
		return nil, err
	}
	return inspectionhost.NewHandler(sessions, searchOwner, telOwner)
}

// NewTimelineHTTPHandlers wires CAP-INV-110 Investigation Timeline HTTP handlers to durable stores & owner ports.
func (w *InvestigateWorkspace) NewTimelineHTTPHandlers(
	auth func(*http.Request) (timeline.PrincipalIdentity, error),
) (timeline.CaseInvestigationHTTPHandlers, error) {
	prov, err := timeline.NewCanonicalTimelineProvider(auth, w.TimelineStore, w.CaseAuthority, w.SourceAuthority)
	if err != nil {
		return timeline.CaseInvestigationHTTPHandlers{}, err
	}
	return timeline.NewCaseInvestigationHTTPHandlers(prov, prov, prov, prov, prov, prov)
}

func principalHasPerm(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}
