package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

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
	store       *casequeue.InvestigateCaseStore
	mu          sync.RWMutex
	revokedUser map[string]bool
	revokedCase map[string]bool
}

func NewStoreCaseAuthority(store *casequeue.InvestigateCaseStore) *StoreCaseAuthority {
	return &StoreCaseAuthority{
		store:       store,
		revokedUser: make(map[string]bool),
		revokedCase: make(map[string]bool),
	}
}

func (a *StoreCaseAuthority) RevokeCaseForAll(caseID string) {
	a.mu.Lock()
	a.revokedCase[caseID] = true
	a.mu.Unlock()
}

func (a *StoreCaseAuthority) ListCasesForScope(_ context.Context, tenantRef, environmentRef string) ([]string, error) {
	list := a.store.ListCases(tenantRef, environmentRef)
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.CaseID)
	}
	return ids, nil
}

func (a *StoreCaseAuthority) AuthorizeCaseRead(_ context.Context, principal timeline.PrincipalIdentity, caseID string) (string, error) {
	a.mu.RLock()
	revoked := a.revokedUser[principal.ActorRef] || a.revokedCase[caseID]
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
// and InvestigateCaseStore for telemetry-event, artifact, evidence, hypothesis, and finding sources.
type StoreSourceAuthority struct {
	events       search.TelemetryEventStore
	cases        *casequeue.InvestigateCaseStore
	mu           sync.RWMutex
	revokedObjID map[string]bool
}

func NewStoreSourceAuthority(events search.TelemetryEventStore, cases *casequeue.InvestigateCaseStore) *StoreSourceAuthority {
	return &StoreSourceAuthority{
		events:       events,
		cases:        cases,
		revokedObjID: make(map[string]bool),
	}
}

func (a *StoreSourceAuthority) RevokeObject(objectID string) {
	a.mu.Lock()
	a.revokedObjID[objectID] = true
	a.mu.Unlock()
}

func (a *StoreSourceAuthority) ResolveSourceIdentity(ctx context.Context, tenantRef, environmentRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	parts := strings.SplitN(sourceRef, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return timeline.SourceOwnerIdentity{}, errors.New("invalid canonical source reference")
	}
	prefix, id := parts[0], parts[1]
	switch prefix {
	case "event":
		sub := strings.SplitN(id, "@", 2)
		if len(sub) != 2 {
			return timeline.SourceOwnerIdentity{}, errors.New("invalid event source reference")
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

func (a *StoreSourceAuthority) AuthorizeSourceRead(_ context.Context, principal timeline.PrincipalIdentity, ident timeline.SourceOwnerIdentity, permission string) (string, error) {
	a.mu.RLock()
	revoked := a.revokedObjID[ident.ObjectID]
	a.mu.RUnlock()
	if revoked || !principalHasPerm(principal.Permissions, permission) {
		return "deny", nil
	}
	return "allow", nil
}

// WorkspaceReferenceResolver wires Hunt Management ReferenceOwnerResolver to live SearchJobStore,
// SavedQueryAssetStore, and InvestigateCaseStore.
type WorkspaceReferenceResolver struct {
	jobs      search.SearchJobStore
	assets    savedquery.SavedQueryAssetStore
	cases     *casequeue.InvestigateCaseStore
	mu        sync.RWMutex
	revokedID map[string]bool
}

func NewWorkspaceReferenceResolver(jobs search.SearchJobStore, assets savedquery.SavedQueryAssetStore, cases *casequeue.InvestigateCaseStore) *WorkspaceReferenceResolver {
	return &WorkspaceReferenceResolver{jobs: jobs, assets: assets, cases: cases, revokedID: make(map[string]bool)}
}

func (r *WorkspaceReferenceResolver) RevokeReference(id string) {
	r.mu.Lock()
	r.revokedID[id] = true
	r.mu.Unlock()
}

func (r *WorkspaceReferenceResolver) ResolveReference(ctx context.Context, req hunt.ReferenceResolutionRequest) (hunt.ResolvedReference, error) {
	r.mu.RLock()
	revoked := r.revokedID[req.ID]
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
		state := hunt.ReferenceAvailable
		if job.State == search.JobPartial {
			state = hunt.ReferencePartial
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
			if a.QueryRef == req.ID {
				return hunt.ResolvedReference{
					Exists: true, Allowed: true, TenantRef: a.TenantRef,
					EnvironmentRef: a.EnvironmentRef, State: hunt.ReferenceAvailable,
				}, nil
			}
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
	backend, _ := search.NewDeterministicQueryBackend(telStore, execStore)
	orch, _ := search.NewAuthorizedOrchestrator(backend, opAuth)
	coord, _ := search.NewSearchJobCoordinator(orch, jobStore)
	policy := NewUnifiedClass2Policy()
	assetSvc := savedquery.NewSavedQueryAssetService(assetStore, schemaCatalog, policy, coord)
	refResolver := NewWorkspaceReferenceResolver(jobStore, assetStore, caseStore)
	huntSvc := hunt.NewHuntService(huntStore, policy, refResolver, coord, jobStore, assetSvc).WithExecutionStore(execStore)

	cPol := casePolicyAdapter{base: policy}
	caseSvc, _ := casequeue.NewCaseService(caseStore, cPol, incidents)
	viewSvc, _ := casequeue.NewSavedViewService(caseStore, cPol)
	hypSvc, _ := casequeue.NewHypothesisService(caseStore, cPol)
	linkSvc, _ := casequeue.NewObjectLinkService(caseStore, cPol)
	artSvc, _ := casequeue.NewArtifactService(caseStore, cPol)
	evSvc, _ := casequeue.NewEvidenceService(caseStore, cPol)
	fndSvc, _ := casequeue.NewFindingService(caseStore, cPol)
	caseAuth := NewStoreCaseAuthority(caseStore)
	srcAuth := NewStoreSourceAuthority(telStore, caseStore)
	tlSvc, _ := timeline.NewTimelineMutationService(tlStore, timelinePolicyAdapter{base: policy}, caseAuth, srcAuth)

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
