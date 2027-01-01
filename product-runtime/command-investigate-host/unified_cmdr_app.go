package commandinvestigatehost

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	"github.com/tobianahillel-afk/cmdr/product-runtime/case-search-workbench/workbench"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
	studiocatalog "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// UnifiedSessionRegistration registers a server-verified session token across the unified
// CMDR composition root while keeping each product's permission boundary strictly independent.
// Command permissions NEVER escalate into Investigate, CMDR Studio, or Platform Settings.
type UnifiedSessionRegistration struct {
	Token                 string
	PrincipalID           string
	TenantID              string
	AuthorizedTenants     []string
	EnvironmentID         string
	AuthorizedEnvs        []string
	ExpiresAt             time.Time
	CommandPermissions    []string
	CommandOwnerDomains   []string
	InvestigatePerms      []string
	InvestigateSources    []string
	InvestigateTeams      []string
	InvestigateSearchOps  []search.Operation
	StudioPermissions     []string
	SettingsPermissions   []string
	SettingsStepUpAt      *time.Time
	SettingsStepUpProofID string
}

// UnifiedCMDRHTTPConfig configures the unified single-origin CMDR HTTP composition handler (F03).
type UnifiedCMDRHTTPConfig struct {
	CSRFSecret                    []byte
	Now                           func() time.Time
	TechnicalOwnerResolver        platformsettings.TechnicalOwnerRequestResolver
	HealthProducerResolver        platformsettings.HealthProducerRequestResolver
	RuntimeReconcilerResolver     studiocatalog.RuntimeReconcilerRequestResolver
	RuntimeHealthReporterResolver studiocatalog.RuntimeHealthReporterRequestResolver
}

// unifiedInvestigateCaseBridge connects Command services directly to the live durable
// Investigate CaseStore/CaseService/CaseAuthority without duplicating Case data and
// without ever translating Command permissions into Investigate permissions.
type unifiedInvestigateCaseBridge struct {
	inv      *workbench.InvestigateWorkspace
	invPerms *WorkspaceCommandAuthorizer
}

func (b *unifiedInvestigateCaseBridge) ReadAuthorizedCaseSummary(ctx context.Context, principal, tenant, env, caseID string) (*queue.LinkedCaseSummary, error) {
	if b == nil || b.inv == nil || b.invPerms == nil || ctx == nil || ctx.Err() != nil {
		return nil, errors.New("investigate case bridge unavailable")
	}
	if !validScopeRef(principal) || !validScopeRef(tenant) || !validScopeRef(env) || strings.TrimSpace(caseID) == "" {
		return nil, nil
	}
	scopeOK, err := b.invPerms.AuthorizeScope(ctx, principal, tenant, env)
	if err != nil || !scopeOK {
		return nil, nil
	}
	canRead, err := b.invPerms.HasPermission(ctx, principal, tenant, env, casequeue.PermCaseRead)
	if err != nil || !canRead {
		return nil, nil
	}
	if b.inv.CaseAuthority != nil && b.inv.CaseAuthority.IsRevoked(tenant, env, caseID) {
		return nil, nil
	}
	rec, ok := b.inv.CaseStore.GetCase(tenant, caseID)
	if !ok || rec.EnvironmentRef != env {
		return nil, nil
	}
	return &queue.LinkedCaseSummary{
		CaseID:       rec.CaseID,
		Status:       string(rec.State),
		LinkSource:   "Shared",
		StatusSource: "Investigate",
	}, nil
}

func (b *unifiedInvestigateCaseBridge) OpenOrLinkCaseFromCommand(ctx context.Context, caller queue.CommandCallerContext, req queue.CommandCaseHandoffRequest) (queue.CommandCaseHandoffResult, error) {
	if b == nil || b.inv == nil || b.invPerms == nil || ctx == nil || ctx.Err() != nil {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandExternalUnavailable
	}
	if caller.TenantRef != req.TenantRef || caller.EnvironmentRef != req.EnvironmentRef {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
	}
	scopeOK, err := b.invPerms.AuthorizeScope(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef)
	if err != nil || !scopeOK {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
	}
	if strings.TrimSpace(req.ExistingCaseID) != "" {
		canRead, pErr := b.invPerms.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, casequeue.PermCaseRead)
		if pErr != nil || !canRead {
			return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
		}
		if b.inv.CaseAuthority != nil && b.inv.CaseAuthority.IsRevoked(req.TenantRef, req.EnvironmentRef, req.ExistingCaseID) {
			return queue.CommandCaseHandoffResult{}, queue.ErrCommandNotFound
		}
		rec, ok := b.inv.CaseStore.GetCase(req.TenantRef, req.ExistingCaseID)
		if !ok || rec.EnvironmentRef != req.EnvironmentRef {
			return queue.CommandCaseHandoffResult{}, queue.ErrCommandNotFound
		}
		return queue.CommandCaseHandoffResult{
			CaseID:          rec.CaseID,
			CaseOwner:       "Investigate",
			CreatedNew:      false,
			IncidentMutated: false,
			OutboxID:        req.OutboxID,
		}, nil
	}
	canCreate, pErr := b.invPerms.HasPermission(ctx, caller.ActorRef, req.TenantRef, req.EnvironmentRef, casequeue.PermCaseCreate)
	if pErr != nil || !canCreate {
		return queue.CommandCaseHandoffResult{}, queue.ErrCommandUnauthorized
	}
	invPerms := b.invPerms.GrantedPermissions(caller.ActorRef, req.TenantRef, req.EnvironmentRef)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Case for " + req.IncidentID
	}
	objective := strings.TrimSpace(req.Objective)
	if objective == "" {
		objective = "Investigate Command incident " + req.IncidentID
	}
	caseCaller := casequeue.CallerContext{
		ActorRef:               caller.ActorRef,
		TenantRef:              req.TenantRef,
		AuthorizedTenants:      []string{req.TenantRef},
		EnvironmentRef:         req.EnvironmentRef,
		AuthorizedEnvironments: []string{req.EnvironmentRef},
		Permissions:            invPerms,
		CorrelationID:          caller.CorrelationID,
	}
	created, cErr := b.inv.Cases.CreateCase(ctx, caseCaller, casequeue.CreateCaseRequest{
		Title:     title,
		Objective: objective,
		Scope:     req.EnvironmentRef,
		Rationale: "Opened from Command incident " + req.IncidentID,
	})
	if cErr != nil {
		return queue.CommandCaseHandoffResult{}, cErr
	}
	return queue.CommandCaseHandoffResult{
		CaseID:          created.CaseID,
		CaseOwner:       "Investigate",
		CreatedNew:      true,
		IncidentMutated: false,
		OutboxID:        req.OutboxID,
	}, nil
}

// UnifiedCMDRWorkspace is the single durable composition root assembling ALL four CMDR
// products (Command, Investigate, CMDR Studio, Platform Settings) and Shared capabilities
// over live shared stores with strictly independent per-product permission boundaries (F03).
type UnifiedCMDRWorkspace struct {
	Dir string
	Now func() time.Time

	// Shared durable session stores (token digests + restart-durable revocations).
	Sessions         *WorkspaceSessionResolver
	SettingsSessions *platformsettings.VerifiedSettingsSessionResolver
	StudioSessions   *studiocatalog.VerifiedStudioSessionResolver

	// Product 1: Command (live Case bridge points directly to Investigate.CaseStore).
	Command          *CommandInvestigateWorkspace
	LiveCaseBridge   *unifiedInvestigateCaseBridge
	LiveIncidentPort *workbench.CommandStoreIncidentReadAdapter

	// Product 2: Investigate (live Incident port points directly to Command.CommandStore).
	Investigate           *workbench.InvestigateWorkspace
	InvestigateOpAuth     *workbench.WorkspaceOperationAuthorizer
	InvestigateSchema     *workbench.FileSourceSchemaCatalog
	InvestigateAccess     *inspectionhost.CanonicalInspectionAccessPolicy
	InvestigateReadPolicy *search.CanonicalTelemetryReadPolicy
	InvestigatePerms      *WorkspaceCommandAuthorizer

	invMetaMu  sync.RWMutex
	invTeams   map[wsPrincipalScopeKey][]string
	invSources map[wsPrincipalScopeKey][]string

	// Product 3: Platform Settings (CAP-SET-004, CAP-SET-009, Dependency Projections).
	SettingsSecretStore    *platformsettings.FileSecretReferenceStore
	SettingsDepStore       *platformsettings.FileDependencyProjectionStore
	SettingsGovGate        *platformsettings.DefaultClass2GovernanceGate
	SettingsConsumerPolicy *platformsettings.DefaultConsumerAccessPolicy
	SettingsTechAuth       *platformsettings.DefaultTechnicalOwnerAuthorizer
	SettingsHealthAuth     *platformsettings.DefaultHealthProducerAuthorizer
	SettingsSecretsSvc     *platformsettings.SecretReferenceService
	SettingsDepsSvc        *platformsettings.DependencyProjectionService
	SettingsContextSvc     *platformsettings.ContextPreservationService

	// Product 4: CMDR Studio (CAP-STD-001..005, CAP-STD-010, CAP-STD-015 wired live to Platform Settings).
	StudioStore               *studiocatalog.UnifiedStudioStore
	StudioToolCallStore       *studiocatalog.FileToolCallStore
	StudioToolOutputStore     *studiocatalog.FileToolOutputContractStore
	StudioSkillStore          *studiocatalog.FileSkillStore
	StudioSkillLinkStore      *studiocatalog.FileSkillLinkStore
	StudioWorkflowGraphStore  *studiocatalog.FileWorkflowGraphStore
	StudioSubworkflowRefStore *studiocatalog.FileSubworkflowRefStore
	StudioCatalogSvc          *studiocatalog.DefaultCatalogService
	StudioLibraryFacade       *studiocatalog.LibraryCatalogFacade
	StudioDependencySvc       *studiocatalog.DependencyBoundaryService
	StudioHealthAuthority     *studiocatalog.PlatformSettingsRuntimeHealthAuthority
	StudioToolSvc             *studiocatalog.DefaultToolService
	StudioSecretAuthorizer    *studiocatalog.PlatformSettingsSecretAuthorizer
	StudioToolInputSvc        *studiocatalog.DefaultToolInputService
	StudioSensitivePolicy     *studiocatalog.DefaultSensitiveInvocationPolicy
	StudioEligibilitySvc      *studiocatalog.EligibilityService
	StudioObserverAuth        *studiocatalog.DefaultRuntimeObserverAuthorizer
	StudioToolCallSvc         *studiocatalog.ToolCallService
	StudioProvenanceVerifier  *studiocatalog.CanonicalToolCallProvenanceVerifier
	StudioToolOutputSvc       *studiocatalog.DefaultToolOutputService
	StudioToolVersionSvc      *studiocatalog.ToolVersionService
	StudioSkillSvc            *studiocatalog.SkillService
	StudioSkillCompositionSvc *studiocatalog.SkillCompositionService
	StudioSkillIOSvc          *studiocatalog.SkillIOService
	StudioSkillVersionSvc     *studiocatalog.SkillVersionService
	StudioSkillDiscoverySvc   *studiocatalog.SkillDiscoveryService
	StudioWorkflowGraphSvc    *studiocatalog.WorkflowGraphService
	StudioSubworkflowSvc      *studiocatalog.SubworkflowCompositionService
}

// NewUnifiedCMDRWorkspace initializes or reloads the unified durable CMDR application
// workspace in dir (which must be an absolute path).
func NewUnifiedCMDRWorkspace(dir string) (*UnifiedCMDRWorkspace, error) {
	return NewUnifiedCMDRWorkspaceWithClock(dir, nil)
}

// NewUnifiedCMDRWorkspaceWithClock initializes or reloads the unified CMDR workspace with an injectable clock.
func NewUnifiedCMDRWorkspaceWithClock(dir string, nowFn func() time.Time) (*UnifiedCMDRWorkspace, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("unified CMDR workspace requires an absolute directory path")
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	cleanDir := filepath.Clean(dir)
	cmdDir := filepath.Join(cleanDir, "command")
	invDir := filepath.Join(cleanDir, "investigate")
	setDir := filepath.Join(cleanDir, "settings")
	stdDir := filepath.Join(cleanDir, "studio")
	sessDir := filepath.Join(cleanDir, "sessions")
	var initErr error
	captureInit := func(err error) {
		if initErr == nil && err != nil {
			initErr = err
		}
	}
	for _, sub := range []string{cmdDir, invDir, setDir, stdDir, sessDir} {
		captureInit(os.MkdirAll(sub, 0o700))
	}
	if initErr != nil {
		return nil, initErr
	}

	// 1. Shared durable session resolvers.
	sessions, err := NewDurableWorkspaceSessionResolver(filepath.Join(sessDir, "core-sessions.json"))
	captureInit(err)
	setSessions, err := platformsettings.NewDurableVerifiedSettingsSessionResolver(filepath.Join(sessDir, "settings-sessions.json"))
	captureInit(err)
	stdSessions, err := studiocatalog.NewDurableVerifiedStudioSessionResolver(filepath.Join(sessDir, "studio-sessions.json"))
	captureInit(err)
	cmdWS, err := NewCommandInvestigateWorkspace(cmdDir)
	captureInit(err)
	schemaCat, err := workbench.NewFileSourceSchemaCatalog(filepath.Join(invDir, "schema.json"))
	captureInit(err)
	secStore, err := platformsettings.NewFileSecretReferenceStore(filepath.Join(setDir, "secrets.json"))
	captureInit(err)
	depStore, err := platformsettings.NewFileDependencyProjectionStore(filepath.Join(setDir, "dependencies.json"))
	captureInit(err)
	stdUnified, err := studiocatalog.NewFileUnifiedStudioStore(filepath.Join(stdDir, "catalog.json"), filepath.Join(stdDir, "tools.json"))
	captureInit(err)
	callStore, err := studiocatalog.NewFileToolCallStore(filepath.Join(stdDir, "tool-calls.json"))
	captureInit(err)
	outStore, err := studiocatalog.NewFileToolOutputContractStore(filepath.Join(stdDir, "tool-outputs.json"))
	captureInit(err)
	skillStore, err := studiocatalog.NewFileSkillStore(filepath.Join(stdDir, "skills.json"))
	captureInit(err)
	skillLinkStore, err := studiocatalog.NewFileSkillLinkStore(filepath.Join(stdDir, "skill-links.json"))
	captureInit(err)
	workflowGraphStore, err := studiocatalog.NewFileWorkflowGraphStore(filepath.Join(stdDir, "workflow-graphs.json"))
	captureInit(err)
	subworkflowRefStore, err := studiocatalog.NewFileSubworkflowRefStore(filepath.Join(stdDir, "subworkflow-refs.json"))
	captureInit(err)
	if initErr != nil {
		return nil, initErr
	}
	sessions.WithClock(nowFn)
	setSessions.WithClock(nowFn)
	stdSessions.WithClock(nowFn)

	// 2. Wire Command + Investigate live bidirectional stores.
	opAuth := workbench.NewWorkspaceOperationAuthorizer()
	invAccess := inspectionhost.NewCanonicalInspectionAccessPolicy()
	invReadPol := search.NewCanonicalTelemetryReadPolicy()
	invPerms := NewWorkspaceCommandAuthorizer()

	liveCaseBridge := &unifiedInvestigateCaseBridge{invPerms: invPerms}
	liveCmdOwner, err := queue.NewCanonicalCommandOwner(cmdWS.CommandStore, cmdWS.Auth, liveCaseBridge)
	captureInit(err)
	cmdWS.CommandOwner = liveCmdOwner
	cmdWS.QueueSvc, err = queue.NewCommandQueueService(cmdWS.CommandStore, liveCmdOwner, cmdWS.Policy)
	captureInit(err)
	cmdWS.AssignmentSvc, err = queue.NewAssignmentService(cmdWS.CommandStore, cmdWS.Policy)
	captureInit(err)
	cmdWS.OwnershipSvc, err = queue.NewOwnershipService(cmdWS.CommandStore, cmdWS.Policy)
	captureInit(err)
	cmdWS.PrioritySvc, err = queue.NewPriorityService(cmdWS.CommandStore, cmdWS.Policy)
	captureInit(err)
	cmdWS.SLASvc, err = queue.NewSLAService(cmdWS.CommandStore, cmdWS.Policy)
	captureInit(err)
	cmdWS.IncidentSvc, err = queue.NewIncidentService(cmdWS.CommandStore, cmdWS.Policy, liveCaseBridge, cmdWS.Govern)
	captureInit(err)
	cmdWS.TaskSvc, err = queue.NewTaskService(cmdWS.CommandStore, cmdWS.Policy)
	captureInit(err)
	cmdWS.BulkSvc, err = queue.NewBulkService(cmdWS.CommandStore, liveCmdOwner, cmdWS.Policy, cmdWS.Export)
	captureInit(err)
	cmdWS.EscalationSvc, err = queue.NewEscalationService(cmdWS.CommandStore, cmdWS.Policy, liveCaseBridge, cmdWS.Govern)
	captureInit(err)
	incPort, err := workbench.NewCommandStoreIncidentReadAdapter(cmdWS.CommandStore, liveCmdOwner)
	captureInit(err)
	invWS, err := workbench.NewInvestigateWorkspace(invDir, opAuth, schemaCat, incPort)
	captureInit(err)
	if initErr != nil {
		return nil, initErr
	}
	cmdWS.QueueSvc.WithAuthorizer(liveCmdOwner)
	cmdWS.AssignmentSvc.WithAuthorizer(liveCmdOwner).WithIdentityResolver(cmdWS.IdentityDir)
	cmdWS.OwnershipSvc.WithAuthorizer(liveCmdOwner).WithOwnerServiceAuthorizer(cmdWS.Auth).WithIdentityResolver(cmdWS.IdentityDir)
	cmdWS.PrioritySvc.WithAuthorizer(liveCmdOwner)
	cmdWS.SLASvc.WithAuthorizer(liveCmdOwner).WithOwnerServiceAuthorizer(cmdWS.Auth).WithIdentityResolver(cmdWS.IdentityDir)
	cmdWS.IncidentSvc.WithAuthorizer(liveCmdOwner).WithOwnerServiceAuthorizer(cmdWS.Auth).WithGovernResultOwner(cmdWS.Govern)
	cmdWS.TaskSvc.WithAuthorizer(liveCmdOwner).WithOwnerServiceAuthorizer(cmdWS.Auth).WithIdentityResolver(cmdWS.IdentityDir).WithGovernResultOwner(cmdWS.Govern)
	cmdWS.BulkSvc.WithIdentityResolver(cmdWS.IdentityDir)
	cmdWS.EscalationSvc.WithAuthorizer(liveCmdOwner).WithIdentityResolver(cmdWS.IdentityDir)
	liveCaseBridge.inv = invWS
	cmdWS.TimelineStore = invWS.TimelineStore
	cmdWS.TimelineMutations = invWS.TimelineMutations

	// 3. Platform Settings services.
	govGate := platformsettings.NewDefaultClass2GovernanceGate()
	consumerPol := platformsettings.NewDefaultConsumerAccessPolicy()
	techAuth := platformsettings.NewDefaultTechnicalOwnerAuthorizer()
	healthAuth := platformsettings.NewDefaultHealthProducerAuthorizer()
	secSvc := platformsettings.NewSecretReferenceService(secStore).
		WithClock(nowFn).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithClass2GovernanceGate(govGate).
		WithConsumerAccessPolicy(consumerPol).
		WithTechnicalOwnerAuthorizer(techAuth)
	depSvc := platformsettings.NewDependencyProjectionService(depStore).
		WithClock(nowFn).
		WithHealthProducerAuthorizer(healthAuth)
	ctxSvc := platformsettings.NewContextPreservationService(secStore, depStore)

	// 4. CMDR Studio services wired LIVE to Platform Settings SecretsSvc & DepsSvc!
	catalogSvc := studiocatalog.NewCatalogService(stdUnified.CatalogStore())
	libraryFacade := studiocatalog.NewLibraryCatalogFacade(catalogSvc, nil).WithClock(nowFn)
	depBoundarySvc := studiocatalog.NewDependencyBoundaryService(nil, depSvc, secSvc).
		WithUnifiedStore(stdUnified).
		WithClock(nowFn)
	healthAuthority := studiocatalog.NewPlatformSettingsRuntimeHealthAuthority(depSvc, stdUnified.ToolStore())
	toolSvc := studiocatalog.NewDefaultToolService(stdUnified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority)
	secAuthorizer := studiocatalog.NewPlatformSettingsSecretAuthorizer(secSvc)
	inputSvc := studiocatalog.NewDefaultToolInputServiceWithAuthorizer(stdUnified.ToolStore(), secAuthorizer)
	sensPolicy := studiocatalog.NewDefaultSensitiveInvocationPolicy()
	eligSvc := studiocatalog.NewEligibilityService(stdUnified.ToolStore(), depBoundarySvc).
		WithClock(nowFn).
		WithSensitiveInvocationPolicy(sensPolicy)
	obsAuth := studiocatalog.NewDefaultRuntimeObserverAuthorizer()
	callSvc := studiocatalog.NewToolCallService(callStore, stdUnified.ToolStore(), inputSvc, eligSvc).
		WithClock(nowFn).
		WithRuntimeObserverAuthorizer(obsAuth)
	provVerifier := studiocatalog.NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(nowFn)
	outputSvc := studiocatalog.NewDefaultToolOutputService(outStore, stdUnified.ToolStore()).
		WithToolCallProvenanceVerifier(provVerifier)
	skillSvc := studiocatalog.NewSkillService(skillStore, stdUnified.ToolStore()).
		WithCatalogStore(stdUnified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(nowFn)
	workflowGraphSvc := studiocatalog.NewWorkflowGraphService(workflowGraphStore, stdUnified.ToolStore(), skillStore).
		WithCatalogStore(stdUnified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(nowFn)
	subworkflowSvc := studiocatalog.NewSubworkflowCompositionService(subworkflowRefStore, workflowGraphStore).
		WithCatalogStore(stdUnified.CatalogStore()).
		WithToolStore(stdUnified.ToolStore()).
		WithOutputContractStore(outStore).
		WithSkillStore(skillStore).
		WithToolCallStore(callStore).
		WithClock(nowFn)
	workflowGraphSvc.WithSubworkflowCompositionService(subworkflowSvc)
	toolVersionSvc := studiocatalog.NewToolVersionService(stdUnified.ToolStore(), toolSvc, depBoundarySvc).
		WithToolCallStore(callStore).
		WithOutputContractStore(outStore).
		WithSkillStore(skillStore).
		WithClock(nowFn)
	skillCompSvc := studiocatalog.NewSkillCompositionService(skillStore, stdUnified.ToolStore(), depBoundarySvc).
		WithToolVersionService(toolVersionSvc).
		WithClock(nowFn)
	skillIOSvc := studiocatalog.NewSkillIOService(skillStore, stdUnified.ToolStore(), outStore, secAuthorizer).
		WithClock(nowFn)
	skillVersionSvc := studiocatalog.NewSkillVersionService(skillStore, stdUnified.ToolStore(), depBoundarySvc).
		WithOutputContractStore(outStore).
		WithSkillCompositionService(skillCompSvc).
		WithSkillIOService(skillIOSvc).
		WithSkillLinkStore(skillLinkStore).
		WithClock(nowFn)
	skillDiscoverySvc := studiocatalog.NewSkillDiscoveryService(skillStore, skillLinkStore, stdUnified.ToolStore()).
		WithEligibilityService(eligSvc).
		WithSkillCompositionService(skillCompSvc).
		WithSkillVersionService(skillVersionSvc).
		WithDependencyBoundaryService(depBoundarySvc).
		WithCatalogStore(stdUnified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(nowFn)

	ws := &UnifiedCMDRWorkspace{
		Dir:                       cleanDir,
		Now:                       nowFn,
		Sessions:                  sessions,
		SettingsSessions:          setSessions,
		StudioSessions:            stdSessions,
		Command:                   cmdWS,
		LiveCaseBridge:            liveCaseBridge,
		LiveIncidentPort:          incPort,
		Investigate:               invWS,
		InvestigateOpAuth:         opAuth,
		InvestigateSchema:         schemaCat,
		InvestigateAccess:         invAccess,
		InvestigateReadPolicy:     invReadPol,
		InvestigatePerms:          invPerms,
		invTeams:                  make(map[wsPrincipalScopeKey][]string),
		invSources:                make(map[wsPrincipalScopeKey][]string),
		SettingsSecretStore:       secStore,
		SettingsDepStore:          depStore,
		SettingsGovGate:           govGate,
		SettingsConsumerPolicy:    consumerPol,
		SettingsTechAuth:          techAuth,
		SettingsHealthAuth:        healthAuth,
		SettingsSecretsSvc:        secSvc,
		SettingsDepsSvc:           depSvc,
		SettingsContextSvc:        ctxSvc,
		StudioStore:               stdUnified,
		StudioToolCallStore:       callStore,
		StudioToolOutputStore:     outStore,
		StudioSkillStore:          skillStore,
		StudioSkillLinkStore:      skillLinkStore,
		StudioWorkflowGraphStore:  workflowGraphStore,
		StudioSubworkflowRefStore: subworkflowRefStore,
		StudioCatalogSvc:          catalogSvc,
		StudioLibraryFacade:       libraryFacade,
		StudioDependencySvc:       depBoundarySvc,
		StudioHealthAuthority:     healthAuthority,
		StudioToolSvc:             toolSvc,
		StudioSecretAuthorizer:    secAuthorizer,
		StudioToolInputSvc:        inputSvc,
		StudioSensitivePolicy:     sensPolicy,
		StudioEligibilitySvc:      eligSvc,
		StudioObserverAuth:        obsAuth,
		StudioToolCallSvc:         callSvc,
		StudioProvenanceVerifier:  provVerifier,
		StudioToolOutputSvc:       outputSvc,
		StudioToolVersionSvc:      toolVersionSvc,
		StudioSkillSvc:            skillSvc,
		StudioSkillCompositionSvc: skillCompSvc,
		StudioSkillIOSvc:          skillIOSvc,
		StudioSkillVersionSvc:     skillVersionSvc,
		StudioSkillDiscoverySvc:   skillDiscoverySvc,
		StudioWorkflowGraphSvc:    workflowGraphSvc,
		StudioSubworkflowSvc:      subworkflowSvc,
	}
	returnAuthResolver := func(ctx context.Context, auth studiocatalog.AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		env := strings.TrimSpace(envRef)
		if env == "" {
			env = auth.EnvironmentID
		}
		return ws.newScopeReturnAuthorizer(ctx, auth.PrincipalID, auth.TenantID, env, &auth, nil), unifiedCMDRRegistry
	}
	skillSvc.WithConsumerReturnAuthorizerResolver(returnAuthResolver)
	skillDiscoverySvc.WithConsumerReturnAuthorizerResolver(returnAuthResolver)
	workflowGraphSvc.WithConsumerReturnAuthorizerResolver(returnAuthResolver)
	subworkflowSvc.WithConsumerReturnAuthorizerResolver(returnAuthResolver)
	return ws, nil
}

// RegisterUnifiedSession binds one opaque server-side session token across the unified
// CMDR application while keeping Command, Investigate, Studio, and Platform Settings
// permission sets completely isolated from one another.
func (u *UnifiedCMDRWorkspace) RegisterUnifiedSession(reg UnifiedSessionRegistration) error {
	if u == nil || !validScopeRef(reg.PrincipalID) || !validScopeRef(reg.TenantID) || !validScopeRef(reg.EnvironmentID) {
		return errors.New("unified session registration requires valid principal, tenant, and environment")
	}
	if reg.ExpiresAt.IsZero() {
		reg.ExpiresAt = u.Now().Add(time.Hour)
	}
	authTenants := reg.AuthorizedTenants
	if len(authTenants) == 0 {
		authTenants = []string{reg.TenantID}
	}
	for _, t := range authTenants {
		if !validScopeRef(t) {
			return errors.New("invalid authorized tenant ref")
		}
	}
	authEnvs := reg.AuthorizedEnvs
	if len(authEnvs) == 0 {
		authEnvs = []string{reg.EnvironmentID}
	}
	for _, e := range authEnvs {
		if !validScopeRef(e) {
			return errors.New("invalid authorized environment ref")
		}
	}

	// Build product auth contexts & register all three durable session stores BEFORE mutating
	// in-memory permission registries; on any partial failure, atomically roll back (revoke)
	// every already-committed session store so half-registered live tokens never survive (L2 P1-2).
	stdAuth := studiocatalog.NewAuthContext(reg.PrincipalID, reg.TenantID, authTenants, reg.StudioPermissions...).
		WithEnvironment(reg.EnvironmentID, authEnvs...)
	setAuth := platformsettings.NewAuthContext(reg.PrincipalID, reg.TenantID, reg.SettingsPermissions...).
		WithEnvironment(reg.EnvironmentID, authEnvs...)
	if reg.SettingsStepUpAt != nil && reg.SettingsStepUpProofID != "" {
		setAuth = setAuth.WithStepUp(*reg.SettingsStepUpAt, reg.SettingsStepUpProofID)
	}

	if err := u.Sessions.RegisterSession(reg.Token, queue.SessionScope{
		Principal:   reg.PrincipalID,
		Tenant:      reg.TenantID,
		Environment: reg.EnvironmentID,
	}, reg.ExpiresAt); err != nil {
		return err
	}
	if err := u.StudioSessions.RegisterSession(reg.Token, stdAuth, reg.ExpiresAt); err != nil {
		_ = u.Sessions.RevokeSessionErr(reg.Token)
		return err
	}
	if err := u.SettingsSessions.RegisterSession(reg.Token, setAuth, reg.ExpiresAt); err != nil {
		_ = u.StudioSessions.RevokeSession(reg.Token)
		_ = u.Sessions.RevokeSessionErr(reg.Token)
		return err
	}

	// All 3 durable session stores committed cleanly — now bind isolated per-product permissions.
	if len(reg.CommandPermissions) > 0 {
		u.Command.Auth.Grant(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, reg.CommandPermissions...)
	}
	if len(reg.CommandOwnerDomains) > 0 {
		u.Command.Auth.GrantOwnerService(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, reg.CommandOwnerDomains...)
	}

	k := wsPrincipalScopeKey{principal: reg.PrincipalID, tenant: reg.TenantID, env: reg.EnvironmentID}
	u.invMetaMu.Lock()
	u.invTeams[k] = append([]string(nil), reg.InvestigateTeams...)
	u.invSources[k] = append([]string(nil), reg.InvestigateSources...)
	u.invMetaMu.Unlock()
	if len(reg.InvestigatePerms) > 0 {
		u.InvestigatePerms.Grant(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, reg.InvestigatePerms...)
		u.InvestigateAccess.Grant(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, reg.InvestigatePerms...)
		hasSearch := false
		hasTel := false
		for _, p := range reg.InvestigatePerms {
			if p == search.PermissionSearchExecute || p == search.PermissionSearchJobRead {
				hasSearch = true
			}
			if p == search.PermissionTelemetryRead {
				hasTel = true
			}
		}
		if hasSearch || hasTel {
			u.InvestigateReadPolicy.GrantScope(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, hasSearch, hasTel, hasTel, hasSearch, hasTel)
		}
	}
	if len(reg.InvestigateSearchOps) > 0 {
		u.InvestigateOpAuth.GrantOperation(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, reg.InvestigateSearchOps...)
	}
	for _, src := range reg.InvestigateSources {
		u.InvestigateOpAuth.AllowSource(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, src)
		u.InvestigateAccess.AllowSource(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, src)
		u.InvestigateReadPolicy.GrantSource(reg.PrincipalID, reg.TenantID, reg.EnvironmentID, src)
	}

	if reg.SettingsStepUpAt != nil && reg.SettingsStepUpProofID != "" {
		u.SettingsSessions.SetStepUp(reg.PrincipalID, reg.TenantID, true, *reg.SettingsStepUpAt, reg.SettingsStepUpProofID)
	}
	return nil
}

// RevokeUnifiedSession permanently revokes a session token across ALL product session stores
// and propagates any persistence failure from the core, Studio, or Settings session stores (L2 P1-2).
func (u *UnifiedCMDRWorkspace) RevokeUnifiedSession(token string) error {
	if u == nil {
		return errors.New("workspace unavailable")
	}
	var firstErr error
	capture := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	capture(u.Sessions.RevokeSessionErr(token))
	capture(u.StudioSessions.RevokeSession(token))
	capture(u.SettingsSessions.RevokeSession(token))
	return firstErr
}

// unifiedInvestigateSessionBridge resolves both inspectionhost.Session and
// workbench.InvestigateCallerScope strictly from UnifiedCMDRWorkspace's durable
// core session store and isolated Investigate permission authority.
type unifiedInvestigateSessionBridge struct {
	u *UnifiedCMDRWorkspace
}

func (b *unifiedInvestigateSessionBridge) ResolveInspectionSession(r *http.Request) (context.Context, inspectionhost.Session, error) {
	if b == nil || b.u == nil || r == nil {
		return nil, inspectionhost.Session{}, ErrSessionUnauthorized
	}
	scope, err := b.u.Sessions.ResolveSession(r.Context(), r)
	if err != nil {
		return nil, inspectionhost.Session{}, err
	}
	return r.Context(), inspectionhost.Session{
		Principal:              scope.Principal,
		Tenant:                 scope.Tenant,
		Environment:            scope.Environment,
		AuthorizedEnvironments: []string{scope.Environment},
	}, nil
}

func (b *unifiedInvestigateSessionBridge) ResolveInvestigateCaller(r *http.Request) (context.Context, workbench.InvestigateCallerScope, error) {
	if b == nil || b.u == nil || r == nil {
		return nil, workbench.InvestigateCallerScope{}, ErrSessionUnauthorized
	}
	scope, err := b.u.Sessions.ResolveSession(r.Context(), r)
	if err != nil {
		return nil, workbench.InvestigateCallerScope{}, err
	}
	k := wsPrincipalScopeKey{principal: scope.Principal, tenant: scope.Tenant, env: scope.Environment}
	b.u.invMetaMu.RLock()
	teams := append([]string(nil), b.u.invTeams[k]...)
	sources := append([]string(nil), b.u.invSources[k]...)
	b.u.invMetaMu.RUnlock()
	perms := b.u.InvestigatePerms.GrantedPermissions(scope.Principal, scope.Tenant, scope.Environment)
	return r.Context(), workbench.InvestigateCallerScope{
		PrincipalID:            scope.Principal,
		TenantRef:              scope.Tenant,
		AuthorizedTenants:      []string{scope.Tenant},
		EnvironmentRef:         scope.Environment,
		AuthorizedEnvironments: []string{scope.Environment},
		AuthorizedSources:      sources,
		Teams:                  teams,
		Permissions:            perms,
		SourceAuthorizer:       b.u.InvestigateOpAuth,
		LiveAuthorizer:         b.u.InvestigatePerms,
	}, nil
}

// UnifiedCMDRRouteRegistry returns the canonical unified cross-product RouteRegistry
// combining Command, Investigate, CMDR Studio, and Platform Settings with exact
// mounted HTTP route metadata and deduplicated shared routes (F03 / CTX-02).
func UnifiedCMDRRouteRegistry() *contextenvelope.RouteRegistry {
	seen := make(map[string]bool)
	var entries []contextenvelope.RouteEntry
	appendUnique := func(list []contextenvelope.RouteEntry) {
		for _, e := range list {
			if seen[e.Path] {
				continue
			}
			seen[e.Path] = true
			entries = append(entries, e)
		}
	}
	appendUnique(CommandInvestigateMountedRoutes())
	appendUnique([]contextenvelope.RouteEntry{{
		Path:                "/investigate/timeline/source-navigation",
		OwnerModule:         "command-investigate-host",
		Product:             "investigate",
		SurfaceKind:         contextenvelope.SurfaceMountedHTTP,
		Methods:             []string{"GET"},
		AllowedQueryParams:  []string{"case_id", "entry_id", "kind", "q", "from", "to", "limit", "offset"},
		RequiredPermissions: []string{queue.PermInvestigateCaseRead, "perm.shared-capabilities.timeline-entry.read"},
	}})
	appendUnique(workbench.InvestigateRouteRegistry().Entries())
	appendUnique(studiocatalog.StudioMountedRoutes())
	appendUnique(platformsettings.SettingsMountedRoutes())

	reg, err := contextenvelope.NewRouteRegistry(entries...)
	if err != nil {
		panic("invalid UnifiedCMDRRouteRegistry: " + err.Error())
	}
	return reg
}

var unifiedCMDRRegistry = UnifiedCMDRRouteRegistry()

// UnifiedCMDRReturnAuthorizer implements cross-product contextenvelope.ReturnRouteAuthorizer,
// DestinationContextAuthorizer, and RouteRegistryProvider by delegating each destination
// product strictly to that product's OWN live authorizer (fail-closed, zero permission leakage).
type UnifiedCMDRReturnAuthorizer struct {
	u         *UnifiedCMDRWorkspace
	principal string
	tenant    string
	env       string
	cmdAuth   *CommandInvestigateReturnAuthorizer
	invAuth   *workbench.InvestigateReturnRouteAuthorizer
	stdAuth   *studiocatalog.StudioReturnRouteAuthorizer
	setAuth   *platformsettings.SettingsReturnRouteAuthorizer
}

// NewUnifiedCMDRReturnAuthorizer constructs a fail-closed cross-product return & destination
// authorizer bound to the principal's isolated live authorities across all four CMDR products.
func (u *UnifiedCMDRWorkspace) NewUnifiedCMDRReturnAuthorizer(
	principal, tenant, env string,
	studioAuth studiocatalog.AuthContext,
	settingsAuth platformsettings.AuthContext,
) *UnifiedCMDRReturnAuthorizer {
	k := wsPrincipalScopeKey{principal: principal, tenant: tenant, env: env}
	u.invMetaMu.RLock()
	teams := append([]string(nil), u.invTeams[k]...)
	sources := append([]string(nil), u.invSources[k]...)
	u.invMetaMu.RUnlock()
	invCaller := workbench.InvestigateCallerScope{
		PrincipalID:            principal,
		TenantRef:              tenant,
		AuthorizedTenants:      []string{tenant},
		EnvironmentRef:         env,
		AuthorizedEnvironments: []string{env},
		AuthorizedSources:      sources,
		Teams:                  teams,
		Permissions:            u.InvestigatePerms.GrantedPermissions(principal, tenant, env),
		SourceAuthorizer:       u.InvestigateOpAuth,
		LiveAuthorizer:         u.InvestigatePerms,
	}
	return &UnifiedCMDRReturnAuthorizer{
		u:         u,
		principal: principal,
		tenant:    tenant,
		env:       env,
		cmdAuth:   NewCommandInvestigateReturnAuthorizer(principal, tenant, env, u.Command.Auth, u.Command.CommandStore, u.Command.CommandOwner, u.Command.CaseBridge),
		invAuth:   workbench.NewInvestigateReturnRouteAuthorizer(invCaller, u.Investigate),
		stdAuth:   studiocatalog.NewStudioReturnRouteAuthorizer(studioAuth, u.StudioStore.CatalogStore(), u.StudioStore.ToolStore(), u.StudioToolCallStore).WithSkillStore(u.StudioSkillStore).WithWorkflowGraphStore(u.StudioWorkflowGraphStore),
		setAuth:   platformsettings.NewSettingsReturnRouteAuthorizer(settingsAuth, u.SettingsSecretStore, u.SettingsDepStore),
	}
}

// RouteRegistry implements contextenvelope.RouteRegistryProvider.
func (a *UnifiedCMDRReturnAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return unifiedCMDRRegistry
}

// AuthorizeDestinationContext delegates destination product authorization strictly to
// that product's own live authorizer (fail-closed on unknown product or unauthorized scope).
func (a *UnifiedCMDRReturnAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	switch strings.ToLower(strings.TrimSpace(req.DestinationProduct)) {
	case "command":
		return a.cmdAuth.AuthorizeDestinationContext(ctx, req)
	case "investigate":
		return a.invAuth.AuthorizeDestinationContext(ctx, req)
	case "studio", "cmdr studio", "cmdr-studio":
		return a.stdAuth.AuthorizeDestinationContext(ctx, req)
	case "settings", "platform settings", "platform-settings":
		return a.setAuth.AuthorizeDestinationContext(ctx, req)
	default:
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
}

func unifiedRouteAllowsGET(entry contextenvelope.RouteEntry) bool {
	for _, m := range entry.Methods {
		if strings.EqualFold(m, http.MethodGet) {
			return true
		}
	}
	return false
}

// AuthorizeReturnRoute delegates return-route authorization strictly to the product
// owning the registered GET-navigable destination path, enforcing canonical parsing of
// ProductRoot, Collection, and EmbeddedObjectRefs without accepting caller contradictions (L2 P1-1).
func (a *UnifiedCMDRReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	entry, _, ok := unifiedCMDRRegistry.Lookup(req.ReturnOrigin)
	if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !unifiedRouteAllowsGET(entry) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	root, collection, refs, parsedOK := contextenvelope.ExtractReturnRouteRefs(req.ReturnOrigin)
	if !parsedOK {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot != "" && req.ProductRoot != root {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.Collection != "" && req.Collection != collection {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if len(req.EmbeddedObjectRefs) > 0 {
		if len(req.EmbeddedObjectRefs) != len(refs) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		for i := range refs {
			if req.EmbeddedObjectRefs[i] != refs[i] {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
			}
		}
	}
	canonicalReq := req
	canonicalReq.ProductRoot = root
	canonicalReq.Collection = collection
	canonicalReq.EmbeddedObjectRefs = append([]string(nil), refs...)

	switch entry.Product {
	case "command":
		return a.cmdAuth.AuthorizeReturnRoute(ctx, canonicalReq)
	case "investigate":
		if canonicalReq.Collection == "timeline" || canonicalReq.ProductRoot == "case-timeline" {
			if a.u == nil || a.u.InvestigatePerms == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			hasTLRead, tErr := a.u.InvestigatePerms.HasPermission(ctx, a.principal, canonicalReq.TenantRef, canonicalReq.EnvironmentRef, "perm.shared-capabilities.timeline-entry.read")
			if tErr != nil || !hasTLRead {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
		}
		return a.invAuth.AuthorizeReturnRoute(ctx, canonicalReq)
	case "studio":
		return a.stdAuth.AuthorizeReturnRoute(ctx, canonicalReq)
	case "settings":
		return a.setAuth.AuthorizeReturnRoute(ctx, canonicalReq)
	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
}

func (u *UnifiedCMDRWorkspace) newScopeReturnAuthorizer(
	ctx context.Context,
	principal, tenant, env string,
	overrideStudio *studiocatalog.AuthContext,
	overrideSettings *platformsettings.AuthContext,
) *UnifiedCMDRReturnAuthorizer {
	var stdAuth studiocatalog.AuthContext
	if overrideStudio != nil {
		stdAuth = *overrideStudio
	} else if u.StudioSessions != nil {
		if liveStd, ok := u.StudioSessions.ResolveActiveAuthForScope(ctx, principal, tenant, env); ok {
			stdAuth = liveStd
		}
	}
	var setAuth platformsettings.AuthContext
	if overrideSettings != nil {
		setAuth = *overrideSettings
	} else if u.SettingsSessions != nil {
		if liveSet, ok := u.SettingsSessions.ResolveActiveAuthForScope(ctx, principal, tenant, env); ok {
			setAuth = liveSet
		}
	}
	return u.NewUnifiedCMDRReturnAuthorizer(principal, tenant, env, stdAuth, setAuth)
}

func (u *UnifiedCMDRWorkspace) authorizeUnifiedReturnPath(
	ctx context.Context,
	principal, tenant, env, raw string,
	overrideStudio *studiocatalog.AuthContext,
	overrideSettings *platformsettings.AuthContext,
) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.Contains(raw, "..") || strings.ContainsAny(raw, "\r\n\x00\\?") || len(raw) > 256 {
		return "", false
	}
	if raw == "/cmdr" {
		if validScopeRef(principal) && validScopeRef(tenant) && validScopeRef(env) {
			return "/cmdr", true
		}
		return "", false
	}
	entry, _, ok := unifiedCMDRRegistry.Lookup(raw)
	if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !unifiedRouteAllowsGET(entry) {
		return "", false
	}
	prodRoot, col, refs, refOK := contextenvelope.ExtractReturnRouteRefs(raw)
	if !refOK {
		return "", false
	}
	authz := u.newScopeReturnAuthorizer(ctx, principal, tenant, env, overrideStudio, overrideSettings)
	dec, err := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin:       raw,
		ProductRoot:        prodRoot,
		Collection:         col,
		EmbeddedObjectRefs: refs,
		TenantRef:          tenant,
		EnvironmentRef:     env,
	})
	if err != nil || !dec.Allowed {
		return "", false
	}
	return raw, true
}

// NewUnifiedCMDRHTTPHandler composes ALL four CMDR products (Command, Investigate,
// CMDR Studio, Platform Settings) plus the unified authenticated `/` Application Shell
// behind a single same-origin HTTP handler over live shared durable stores (F03).
func (u *UnifiedCMDRWorkspace) NewUnifiedCMDRHTTPHandler(cfg UnifiedCMDRHTTPConfig) (http.Handler, error) {
	if u == nil {
		return nil, errors.New("unified CMDR workspace is required")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("unified CMDR HTTP handler requires CSRF secret >= 32 bytes")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = u.Now
	}

	invBridge := &unifiedInvestigateSessionBridge{u: u}
	tlAuthFn := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		_, caller, err := invBridge.ResolveInvestigateCaller(r)
		if err != nil {
			return timeline.PrincipalIdentity{}, err
		}
		return timeline.PrincipalIdentity{
			ActorRef:               caller.PrincipalID,
			TenantRef:              caller.TenantRef,
			AuthorizedTenants:      append([]string(nil), caller.AuthorizedTenants...),
			EnvironmentRef:         caller.EnvironmentRef,
			AuthorizedEnvironments: append([]string(nil), caller.AuthorizedEnvironments...),
			Permissions:            append([]string(nil), caller.Permissions...),
			CorrelationID:          "unified-tl-" + caller.PrincipalID,
		}, nil
	}

	var buildErr error
	capture := func(err error) {
		if buildErr == nil && err != nil {
			buildErr = err
		}
	}
	cmdRetAuth := func(ctx context.Context, caller queue.CommandCallerContext, raw string) (string, bool) {
		return u.authorizeUnifiedReturnPath(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, raw, nil, nil)
	}
	tlRetAuth := func(ctx context.Context, p timeline.PrincipalIdentity, raw string) (string, bool) {
		return u.authorizeUnifiedReturnPath(ctx, p.ActorRef, p.TenantRef, p.EnvironmentRef, raw, nil, nil)
	}
	cmdHandler, err := u.Command.NewSameOriginInteractiveHTTPHandlerWithReturnAuthorizers(u.Sessions, tlAuthFn, cfg.CSRFSecret, cmdRetAuth, tlRetAuth)
	capture(err)
	sharedTLProv, err := timeline.NewCanonicalTimelineProvider(tlAuthFn, u.Investigate.TimelineStore, u.Investigate.CaseAuthority, u.Investigate.SourceAuthority)
	capture(err)
	sharedTLHandlers, err := timeline.NewCaseInvestigationHTTPHandlers(sharedTLProv, sharedTLProv, sharedTLProv, sharedTLProv, sharedTLProv, sharedTLProv)
	capture(err)
	invHandler, err := u.Investigate.NewFullInvestigateHTTPHandler(workbench.FullInvestigateHTTPConfig{
		Sessions:        invBridge,
		InvestigateAuth: invBridge,
		AccessPolicy:    u.InvestigateAccess,
		ReadPolicy:      u.InvestigateReadPolicy,
		ReturnRouteAuthorizerResolver: func(ctx context.Context, caller workbench.InvestigateCallerScope) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			return u.newScopeReturnAuthorizer(ctx, caller.PrincipalID, caller.TenantRef, caller.EnvironmentRef, nil, nil), unifiedCMDRRegistry
		},
		CSRFSecret: cfg.CSRFSecret,
		Now:        nowFn,
	})
	capture(err)
	studioHandler, err := studiocatalog.NewStudioHTTPHandler(studiocatalog.StudioHTTPConfig{
		Sessions:            u.StudioSessions,
		LibraryFacade:       u.StudioLibraryFacade,
		CatalogSvc:          u.StudioCatalogSvc,
		ToolStore:           u.StudioStore.ToolStore(),
		ToolSvc:             u.StudioToolSvc,
		ToolInputSvc:        u.StudioToolInputSvc,
		ToolOutputSvc:       u.StudioToolOutputSvc,
		EligibilitySvc:      u.StudioEligibilitySvc,
		DependencySvc:       u.StudioDependencySvc,
		ToolCallSvc:         u.StudioToolCallSvc,
		ToolVersionSvc:      u.StudioToolVersionSvc,
		SkillSvc:            u.StudioSkillSvc,
		SkillCompositionSvc: u.StudioSkillCompositionSvc,
		SkillIOSvc:          u.StudioSkillIOSvc,
		SkillVersionSvc:     u.StudioSkillVersionSvc,
		SkillDiscoverySvc:   u.StudioSkillDiscoverySvc,
		WorkflowGraphSvc:    u.StudioWorkflowGraphSvc,
		SubworkflowSvc:      u.StudioSubworkflowSvc,
		ReturnRouteAuthorizerResolver: func(ctx context.Context, auth studiocatalog.AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			env := strings.TrimSpace(envRef)
			if env == "" {
				env = auth.EnvironmentID
			}
			return u.newScopeReturnAuthorizer(ctx, auth.PrincipalID, auth.TenantID, env, &auth, nil), unifiedCMDRRegistry
		},
		RuntimeReconcilerResolver:     cfg.RuntimeReconcilerResolver,
		RuntimeHealthReporterResolver: cfg.RuntimeHealthReporterResolver,
		CSRFSecret:                    cfg.CSRFSecret,
		Now:                           nowFn,
	})
	capture(err)
	settingsHandler, err := platformsettings.NewSettingsHTTPHandler(platformsettings.SettingsHTTPConfig{
		Sessions:        u.SettingsSessions,
		ContextSvc:      u.SettingsContextSvc,
		SecretsSvc:      u.SettingsSecretsSvc,
		DependenciesSvc: u.SettingsDepsSvc,
		ReturnRouteAuthorizerResolver: func(ctx context.Context, auth platformsettings.AuthContext, envRef string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			env := strings.TrimSpace(envRef)
			if env == "" {
				env = auth.EnvironmentID
			}
			return u.newScopeReturnAuthorizer(ctx, auth.PrincipalID, auth.TenantID, env, nil, &auth), unifiedCMDRRegistry
		},
		TechnicalOwnerResolver: cfg.TechnicalOwnerResolver,
		HealthProducerResolver: cfg.HealthProducerResolver,
		CSRFSecret:             cfg.CSRFSecret,
		Now:                    nowFn,
	})
	capture(err)
	if buildErr != nil {
		return nil, buildErr
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		if r == nil || r.URL == nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/" || p == "/cmdr":
			u.serveUnifiedHome(w, r)
		case p == "/case-timeline":
			sharedTLHandlers.Timeline.ServeHTTP(w, r)
		case p == "/case-source-navigation" || p == "/investigate/timeline/source-navigation":
			sharedTLHandlers.Navigate.ServeHTTP(w, r)
		case p == "/command" || strings.HasPrefix(p, "/command/"):
			cmdHandler.ServeHTTP(w, r)
		case p == "/investigate" || strings.HasPrefix(p, "/investigate/"):
			invHandler.ServeHTTP(w, r)
		case p == "/studio" || strings.HasPrefix(p, "/studio/"):
			studioHandler.ServeHTTP(w, r)
		case p == "/settings" || strings.HasPrefix(p, "/settings/"):
			settingsHandler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}), nil
}

type unifiedHomeProductSummary struct {
	Product string   `json:"product"`
	Links   []string `json:"links"`
}

func (u *UnifiedCMDRWorkspace) serveUnifiedHome(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL != nil && r.URL.RawQuery != "" {
		http.Error(w, "unexpected query parameters", http.StatusBadRequest)
		return
	}
	scope, err := u.Sessions.ResolveSession(r.Context(), r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	products := make([]unifiedHomeProductSummary, 0, 4)

	// Command navigation links (strictly gated on Command.Auth).
	cmdPerms := u.Command.Auth.GrantedPermissions(scope.Principal, scope.Tenant, scope.Environment)
	if len(cmdPerms) > 0 {
		cmdLinks := []string{"/command/work-queue", "/command/incidents", "/command/tasks", "/command/bulk", "/command/escalations"}
		products = append(products, unifiedHomeProductSummary{Product: "Command", Links: cmdLinks})
	}
	// Investigate navigation links (strictly gated on InvestigatePerms).
	invPerms := u.InvestigatePerms.GrantedPermissions(scope.Principal, scope.Tenant, scope.Environment)
	if len(invPerms) > 0 {
		invLinks := []string{"/investigate/event-search", "/investigate/cases", "/investigate/hunts", "/investigate/saved-queries", "/investigate/timeline", "/case-timeline"}
		products = append(products, unifiedHomeProductSummary{Product: "Investigate", Links: invLinks})
	}
	// CMDR Studio navigation links (strictly gated on StudioSessions).
	if _, stdAuth, sErr := u.StudioSessions.ResolveStudioSession(r); sErr == nil &&
		(stdAuth.HasPermission(studiocatalog.PermStudioLibraryRead) ||
			stdAuth.HasPermission(studiocatalog.PermStudioControlRoomRead) ||
			stdAuth.HasPermission(studiocatalog.PermStudioSkillRead) ||
			stdAuth.HasPermission(studiocatalog.PermStudioWorkflowRead)) {
		stdLinks := []string{"/studio/library", "/studio/tools", "/studio/skills", "/studio/workflows", "/studio/tool-calls", "/studio/control-room"}
		products = append(products, unifiedHomeProductSummary{Product: "CMDR Studio", Links: stdLinks})
	}
	// Platform Settings navigation links (strictly gated on SettingsSessions with >= 1 active true perm).
	if _, setAuth, sErr := u.SettingsSessions.ResolveSettingsSession(r); sErr == nil {
		hasSetPerm := false
		for _, allowed := range setAuth.Permissions {
			if allowed {
				hasSetPerm = true
				break
			}
		}
		if hasSetPerm {
			setLinks := []string{"/settings/context", "/settings/secrets", "/settings/dependencies"}
			products = append(products, unifiedHomeProductSummary{Product: "Platform Settings", Links: setLinks})
		}
	}

	sort.Slice(products, func(i, j int) bool { return products[i].Product < products[j].Product })
	acc := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(acc, "application/json") && !strings.Contains(acc, "text/html") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"application": "CMDR",
			"principal":   scope.Principal,
			"tenant":      scope.Tenant,
			"environment": scope.Environment,
			"products":    products,
			"routes":      len(unifiedCMDRRegistry.Entries()),
		})
		return
	}

	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR — Unified Application</title></head><body>`)
	sb.WriteString(`<header role="region" aria-label="CMDR Context Bar" data-cmdr-shell="unified">`)
	sb.WriteString(`<span data-context="application">CMDR</span> `)
	sb.WriteString(`<span data-context="principal">` + html.EscapeString(scope.Principal) + `</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(scope.Tenant) + `</span> `)
	sb.WriteString(`<span data-context="environment">` + html.EscapeString(scope.Environment) + `</span>`)
	sb.WriteString(`</header><main><h1>CMDR Unified Application</h1>`)
	if len(products) == 0 {
		sb.WriteString(`<section data-ui-state="empty" role="status">No product surfaces are authorized for your current scope.</section>`)
	} else {
		sb.WriteString(`<nav aria-label="CMDR Products">`)
		for _, prod := range products {
			sb.WriteString(`<section data-product="` + html.EscapeString(strings.ToLower(strings.ReplaceAll(prod.Product, " ", "-"))) + `">`)
			sb.WriteString(`<h2>` + html.EscapeString(prod.Product) + `</h2><ul>`)
			for _, link := range prod.Links {
				sb.WriteString(`<li><a href="` + html.EscapeString(link) + `">` + html.EscapeString(link) + `</a></li>`)
			}
			sb.WriteString(`</ul></section>`)
		}
		sb.WriteString(`</nav>`)
	}
	sb.WriteString(`</main></body></html>`)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sb.String()))
}
