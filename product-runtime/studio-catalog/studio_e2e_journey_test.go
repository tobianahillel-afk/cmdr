package studiocatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

type stubSharedSearch struct {
	ids []string
	err error
}

func (s stubSharedSearch) SearchAssetIDs(_ context.Context, _, _ string) ([]string, error) {
	return s.ids, s.err
}

type stubGovernAuthority struct {
	res GovernAuthorityCheckResult
	err error
}

func (g stubGovernAuthority) VerifyAuthorityRef(_ context.Context, _ GovernAuthorityCheckRequest) (GovernAuthorityCheckResult, error) {
	return g.res, g.err
}

type stubOpen013Policy struct {
	allow bool
	msg   string
	err   error
}

func (p stubOpen013Policy) CheckClass2Authority(_ context.Context, _ Open013PolicyRequest) (bool, string, error) {
	return p.allow, p.msg, p.err
}

// TestStudioEndToEndAIFreeJourney certifies the complete §27 AI-free Studio chain using
// ONLY real CMDR production services and durable file-backed stores (zero mocks for CMDR services, zero AI):
//
//	Studio Library (CAP-STD-001) -> Tool creation (CAP-STD-003) -> Metadata validation & audit (CAP-STD-002)
//	-> Immutable versioning (CAP-STD-003) -> Settings dependency & Secret Reference binding (CAP-SET-009 / CAP-STD-015)
//	-> Runtime availability via real Settings authority (CAP-STD-003/015) -> Input validation (CAP-STD-004)
//	-> Execution Eligibility (CAP-STD-007) -> Tool Call preparation (CAP-STD-008) -> Lifecycle reconciliation (CAP-STD-009)
//	-> Authoritative Technical Output via real CanonicalToolCallProvenanceVerifier (CAP-STD-005 AUDIT-K)
//	-> Cross-Product Handoff (CAP-STD-016) -> Durable disk reopen verification!
func TestStudioEndToEndAIFreeJourney(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	tmp := t.TempDir()

	// 1. Real durable Platform Settings services (CAP-SET-009 + Settings Dependency Projections).
	secretPath := filepath.Join(tmp, "settings-secrets.json")
	depPath := filepath.Join(tmp, "settings-deps.json")
	secretStore, err := platformsettings.NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	depStore, err := platformsettings.NewFileDependencyProjectionStore(depPath)
	if err != nil {
		t.Fatal(err)
	}
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	for _, act := range []string{
		platformsettings.ActionSecretRegister, platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretStartRotation, platformsettings.ActionSecretCompleteRotation,
		platformsettings.ActionSecretRevoke, platformsettings.ActionSecretExpire,
		platformsettings.ActionSecretExternalRotate, platformsettings.ActionSecretExternalRevoke,
		platformsettings.ActionSecretRecordExternalOutcome,
	} {
		gate.AllowScope("tenant-a", "env-prod", act)
	}
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-dependency")
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-binding")
	secretSvc := platformsettings.NewSecretReferenceService(secretStore).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(func() time.Time { return now })

	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-e2e")

	if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-edr-api",
		Purpose: "EDR host lookup credential reference", SecretType: "api-token",
		OpaqueLocator: "opaque:edr-prod-01", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"edr:read"}, InitialState: platformsettings.SecretRefStateActive,
		ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-det-worker",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "Deterministic Runtime Worker",
		HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now.Add(-10 * time.Second),
		ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings-health-ctrl",
		EvidenceRef: "ev-rt-e2e-01", Message: "healthy",
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Real durable UnifiedStudioStore eliminating Tool <-> Studio Library Catalog divergence!
	catPath := filepath.Join(tmp, "studio-catalog.json")
	toolPath := filepath.Join(tmp, "studio-tools.json")
	callPath := filepath.Join(tmp, "studio-tool-calls.json")
	unified, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatal(err)
	}
	callStore, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatal(err)
	}

	catalogSvc := NewCatalogService(unified.CatalogStore())
	libraryFacade := NewLibraryCatalogFacade(catalogSvc, stubSharedSearch{ids: []string{"tool-edr-lookup"}}).WithClock(func() time.Time { return now })
	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithUnifiedStore(unified).
		WithClock(func() time.Time { return now })
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority)
	secretAuthorizer := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inputSvc := NewDefaultToolInputServiceWithAuthorizer(unified.ToolStore(), secretAuthorizer)
	sensPolicy := NewDefaultSensitiveInvocationPolicy()
	sensPolicy.AllowOperator("tenant-a", "analyst-1")
	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).
		WithClock(func() time.Time { return now }).
		WithSensitiveInvocationPolicy(sensPolicy)
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("runtime-owner-1", "tenant-a", "env-prod", "rt-det-worker")
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(obsAuth)

	outContractStore := NewInMemoryToolOutputContractStore()
	realProvenanceVerifier := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(func() time.Time { return now })
	outputSvc := NewDefaultToolOutputService(outContractStore, unified.ToolStore()).
		WithToolCallProvenanceVerifier(realProvenanceVerifier)

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	healthReporter := NewAuthContext("health-ctrl", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	healthCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-ctrl", TenantID: "tenant-a", EnvironmentID: "env-prod",
	})
	operator := NewAuthContext("analyst-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	runtimeReconciler := NewAuthContext("runtime-owner-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	reconcileCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "runtime-owner-1", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-det-worker",
	})

	// 3. Create deterministic Tool (CAP-STD-003) -> IMMEDIATELY visible in Studio Library (CAP-STD-001)!
	createdTool, err := toolSvc.CreateDraftTool(ctx, &designer, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-edr-lookup",
		Name: "edr-host-lookup", Purpose: "Deterministic EDR host alert lookup without AI",
		Owner: Owner{OwnerID: "team-secops", OwnerName: "SecOps"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup-host"},
		ProviderRefs:        []ProviderReference{{ProviderID: "rt-det-worker", ProviderType: "runtime-host"}},
		Dependencies:        []Dependency{{Kind: "runtime", RefID: "rt-det-worker"}},
		ActionClass:         ActionClass0Observation, RiskClassification: RiskClassificationLow,
	})
	if err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}

	// Verify CAP-STD-001 Studio Library sees the newly created Tool with IsExecutable=false & owner-surface navigation!
	libView, errEnv := libraryFacade.DiscoverLibraryAssets(ctx, designer, LibraryCatalogQuery{
		TenantRef: "tenant-a", Query: "edr", KindFilter: AssetKindTool,
		ReturnOrigin: "/investigate/cases/case-42", Filters: map[string]string{"kind": "tool"},
	})
	if errEnv != nil || libView.TotalVisible != 1 || libView.Items[0].ID != "tool-edr-lookup" || libView.IsExecutable || !libView.SharedSearchUsed {
		t.Fatalf("CAP-STD-001 unified discovery failed: view=%#v err=%v", libView, errEnv)
	}
	navLink, errEnv := libraryFacade.OpenOwningSurface(ctx, designer, "tenant-a", "tool-edr-lookup", "/investigate/cases/case-42", map[string]string{"kind": "tool"}, "corr-nav-1")
	if errEnv != nil || navLink.AssetID != "tool-edr-lookup" || navLink.ReturnOrigin != "/investigate/cases/case-42" || navLink.IsExecutable {
		t.Fatalf("CAP-STD-001 owner navigation failed: %#v err=%v", navLink, errEnv)
	}

	// 4. Validate metadata (CAP-STD-002) & deterministic Tool contract (CAP-STD-003) without AI.
	valMeta, err := catalogSvc.ValidateMetadata(ctx, designer, ValidateMetadataRequest{
		TenantRef: "tenant-a", AssetID: "tool-edr-lookup",
	})
	if err != nil || !valMeta.Validation.Valid {
		t.Fatalf("CAP-STD-002 metadata validation failed: %#v err=%v", valMeta, err)
	}
	valTool, err := toolSvc.ValidateToolContract(ctx, &designer, &ValidateToolContractRequest{
		TenantRef: "tenant-a", ToolID: "tool-edr-lookup",
	})
	if err != nil || !valTool.Valid {
		t.Fatalf("CAP-STD-003 deterministic validation failed: %#v err=%v", valTool, err)
	}

	// Attach pinned CAP-STD-004 input contract & transition to immutable available-reference version 1.0.0.
	toolVer := createdTool.Clone()
	toolVer.Version = VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}
	toolVer.FunctionalState = ToolStateAvailableReference
	toolVer.InputContract = &ToolInputContract{
		ToolID: "tool-edr-lookup", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{Name: "hostname", FunctionalType: FunctionalTypeString, Required: true},
			{
				Name: "edr_cred", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
				SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "edr:read"},
			},
		},
	}
	if err := unified.ToolStore().RegisterVersion(ctx, toolVer); err != nil {
		t.Fatalf("RegisterVersion failed: %v", err)
	}

	// 5. Bind Settings dependencies (CAP-STD-015) and update runtime health via real Settings authority (CAP-STD-003/015).
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-edr-lookup", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "rt-det-worker", Kind: StudioDepKindRuntime, Purpose: "deterministic execution runtime",
	}); errEnv != nil {
		t.Fatalf("CAP-STD-015 runtime bind failed: %v", errEnv)
	}
	if _, errEnv := boundarySvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-edr-lookup", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "sec-edr-api", Kind: StudioDepKindSecretReference, Purpose: "opaque EDR token ref",
		ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}); errEnv != nil {
		t.Fatalf("CAP-STD-015 secret ref bind failed: %v", errEnv)
	}
	if err := toolSvc.SetRuntimeAvailability(healthCtx, &healthReporter, "tenant-a", "tool-edr-lookup", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-rt-e2e-01",
	}); err != nil {
		t.Fatalf("CAP-STD-003/015 SetRuntimeAvailability failed: %v", err)
	}
	// Sync updated runtime availability onto pinned v1.0.0 record in versioned store as well.
	latestTool, _ := unified.ToolStore().Get(ctx, "tenant-a", "tool-edr-lookup")
	if latestTool == nil || !latestTool.RuntimeAvailability.IsAvailable {
		t.Fatalf("expected runtime availability persisted on tool: %#v", latestTool)
	}

	// 6. Register CAP-STD-005 versioned output contract for tool-edr-lookup@1.0.0.
	if err := outContractStore.Put(ctx, ToolOutputContract{
		ToolID: "tool-edr-lookup", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Description: "EDR host lookup output contract", SupportsArtifacts: true,
		Fields: []OutputFieldDefinition{
			{Name: "host_status", FunctionalType: "string", Required: true},
			{Name: "alert_count", FunctionalType: "integer", Required: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 7. Prepare CAP-STD-008 Tool Call (internally enforces CAP-STD-007 eligibility + CAP-STD-004 input validation + CAP-SET-009 secret check!).
	bindings := []InputBinding{
		{ParameterName: "hostname", SourceType: BindingSourceLiteral, Value: "wkst-prod-01"},
		{
			ParameterName: "edr_cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
			SecretRef: &SecretReference{
				RefID: "sec-edr-api", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod",
				SecretType: "api-token", IsMasked: true, MaskedValue: "***",
			},
		},
	}
	preparedCall, errEnv := callSvc.PrepareToolCall(ctx, operator, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-42",
		Reason: "Enrich suspicious host during triage", Targets: []string{"host:wkst-prod-01"},
		Bindings: bindings, RuntimeSource: "rt-det-worker", RuntimeProviderRefs: []string{"rt-det-worker"},
		ReturnOrigin: "/investigate/cases/case-42", CorrelationID: "corr-e2e-studio-1",
		RequireAvailableReference: true,
	})
	if errEnv != nil || preparedCall.State != CallStateReady || preparedCall.RequestState != CallReqStateReady ||
		preparedCall.MaskedSecretDisplay != "***" || preparedCall.IsAutomationRun || preparedCall.IsResponseRun ||
		preparedCall.IsGenericJob || !preparedCall.Open015BridgeDeferred {
		t.Fatalf("CAP-STD-008 PrepareToolCall failed: call=%#v err=%v", preparedCall, errEnv)
	}

	// 8. Submit handoff (ready -> queued) & reconcile CAP-STD-009 runtime lifecycle (queued -> accepted -> running -> completed).
	queuedCall, errEnv := callSvc.MarkCallSubmitted(ctx, operator, "tenant-a", "env-prod", preparedCall.CallID, "corr-e2e-studio-1")
	if errEnv != nil || queuedCall.State != CallStateQueued {
		t.Fatalf("MarkCallSubmitted failed: %#v err=%v", queuedCall, errEnv)
	}
	e2eArtifacts := []OutputArtifactRef{
		{RefID: "artifact:edr-snapshot-01", Kind: "edr-snapshot", TenantID: "tenant-a", EnvironmentID: "env-prod", Owner: "rt-det-worker", ReadOnly: true},
	}
	e2eStructured := map[string]any{"host_status": "clean", "alert_count": 0}
	e2eSummary := "EDR lookup completed cleanly with 0 active alerts"
	e2eDigest, err := computeCanonicalOutputDigest(ToolExecStateComplete, e2eStructured, e2eSummary, e2eArtifacts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		evID   string
		state  ToolCallLifecycleState
		pct    int
		refs   []string
		digest string
		tOff   time.Duration
	}{
		{"ev-rt-1", CallStateAccepted, 10, nil, "", 1 * time.Second},
		{"ev-rt-2", CallStateRunning, 50, nil, "", 2 * time.Second},
		{"ev-rt-3", CallStateCompleted, 100, []string{"artifact:edr-snapshot-01"}, e2eDigest, 5 * time.Second},
	} {
		now = now.Add(step.tOff)
		res, errEnv := callSvc.ReconcileRuntimeStatus(reconcileCtx, runtimeReconciler, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: preparedCall.CallID, RunID: "run-e2e-01",
			ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
			EventID: step.evID, RuntimeSource: "rt-det-worker", TargetState: step.state,
			ProgressPercent: step.pct, ProducedRefs: step.refs, OutputDigest: step.digest, EventTime: now,
			Message: "runtime progressed to " + string(step.state), CorrelationID: "corr-e2e-studio-1",
		})
		if errEnv != nil || res.Call.State != step.state || res.DuplicateIgnored {
			t.Fatalf("CAP-STD-009 reconcile %s failed: %#v err=%v", step.state, res, errEnv)
		}
	}
	// Duplicate event is absorbed idempotently without mutating terminal state.
	dupRes, errEnv := callSvc.ReconcileRuntimeStatus(reconcileCtx, runtimeReconciler, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: preparedCall.CallID, RunID: "run-e2e-01",
		EventID: "ev-rt-3", RuntimeSource: "rt-det-worker", TargetState: CallStateCompleted,
		EventTime: now, CorrelationID: "corr-e2e-studio-1",
	})
	if errEnv != nil || !dupRes.DuplicateIgnored {
		t.Fatalf("duplicate event must be absorbed idempotently: %#v err=%v", dupRes, errEnv)
	}

	// 9. Evaluate authoritative CAP-STD-005 technical output via REAL CanonicalToolCallProvenanceVerifier (zero stubs!).
	inspCall, errEnv := callSvc.InspectToolCall(ctx, operator, "tenant-a", preparedCall.CallID)
	if errEnv != nil || inspCall.IsStale || inspCall.Call.State != CallStateCompleted ||
		inspCall.Call.AutoCreatedEvidence || inspCall.Call.AutoCreatedGovernResult ||
		inspCall.Call.AutoCreatedFinding || inspCall.Call.AutoCreatedIncident {
		t.Fatalf("CAP-STD-009 inspect mismatch: %#v err=%v", inspCall, errEnv)
	}
	outOutcome, outErr := outputSvc.EvaluateTechnicalOutcome(ctx, &operator, "tenant-a", "tool-edr-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: e2eStructured,
		HumanSummary:   e2eSummary,
		ArtifactRefs:   e2eArtifacts,
		Provenance: ToolCallProvenance{
			CallID: preparedCall.CallID, RunID: "run-e2e-01", ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod",
			CallerPrincipalID: operator.PrincipalID, RuntimeSource: "rt-det-worker",
			CorrelationID: "corr-e2e-studio-1", InputRefs: inspCall.Call.InputRefs,
			StartedAt: inspCall.Call.StartedAt, CompletedAt: inspCall.Call.CompletedAt,
			FreshnessStatus: "fresh",
		},
	}, nil)
	if outErr != nil || !outOutcome.Valid || !outOutcome.ProvenanceVerified || outOutcome.State != ToolExecStateComplete ||
		outOutcome.AutoPromoted || outOutcome.BusinessOutcomeClaimed || !outOutcome.ConsumerQualificationRequired {
		t.Fatalf("CAP-STD-005 authoritative output evaluation failed: outcome=%#v err=%v", outOutcome, outErr)
	}

	// Forged / non-existent CallID fails closed against real CanonicalToolCallProvenanceVerifier (403 unverified-tool-call)!
	if _, forgedErr := outputSvc.EvaluateTechnicalOutcome(ctx, &operator, "tenant-a", "tool-edr-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"host_status": "clean", "alert_count": 0},
		HumanSummary:   "Forged outcome",
		Provenance: ToolCallProvenance{
			CallID: "call-forged-999", ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod",
			CallerPrincipalID: operator.PrincipalID, RuntimeSource: "rt-det-worker",
			CorrelationID: "corr-e2e-studio-1", InputRefs: inspCall.Call.InputRefs,
			StartedAt: inspCall.Call.StartedAt, CompletedAt: inspCall.Call.CompletedAt,
			FreshnessStatus: "fresh",
		},
	}, nil); forgedErr == nil {
		t.Fatal("forged Tool Call MUST fail closed against real CanonicalToolCallProvenanceVerifier")
	}

	// 10. Prepare CAP-STD-016 cross-product handoff to Investigate (no auto-Evidence/Result, return-origin intact).
	handoff, errEnv := callSvc.PrepareCrossProductHandoff(ctx, operator, "tenant-a", preparedCall.CallID, "investigate")
	if errEnv != nil || handoff.State != HandoffStateComplete || handoff.ReturnOrigin != "/investigate/cases/case-42" ||
		!handoff.OwnershipUnchanged || handoff.AutoQualifiedAsEvidence || handoff.AutoQualifiedAsGovernResult || handoff.ImplicitApprovalGranted {
		t.Fatalf("CAP-STD-016 handoff failed: %#v err=%v", handoff, errEnv)
	}

	// 11. Durable restart check: reopen ALL 5 file-backed stores from disk and verify zero data loss!
	reopenedUnified, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatalf("reopen UnifiedStudioStore failed: %v", err)
	}
	reopenedCalls, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatalf("reopen FileToolCallStore failed: %v", err)
	}
	if _, err := platformsettings.NewFileSecretReferenceStore(secretPath); err != nil {
		t.Fatalf("reopen FileSecretReferenceStore failed: %v", err)
	}
	if _, err := platformsettings.NewFileDependencyProjectionStore(depPath); err != nil {
		t.Fatalf("reopen FileDependencyProjectionStore failed: %v", err)
	}
	if gotCat, _ := reopenedUnified.CatalogStore().Get(ctx, "tenant-a", "tool-edr-lookup"); gotCat == nil || gotCat.Type != AssetKindTool {
		t.Fatalf("reopened catalog missing unified tool projection: %#v", gotCat)
	}
	if gotTool, _ := reopenedUnified.ToolStore().GetByVersion(ctx, "tenant-a", "tool-edr-lookup", "1.0.0"); gotTool == nil {
		t.Fatal("reopened tool store missing pinned v1.0.0")
	}
	if gotCall, err := reopenedCalls.Get(ctx, "tenant-a", preparedCall.CallID); err != nil || gotCall.State != CallStateCompleted || len(gotCall.StatusHistory) < 5 {
		t.Fatalf("reopened tool call store mismatch: %#v err=%v", gotCall, err)
	}
	// Codex P1 regression: recreating ToolCallService over a reopened FileToolCallStore AND sharing a store
	// across multiple service instances MUST generate unique CallIDs without ErrToolCallAlreadyExists collisions!
	reopenedInputSvc := NewDefaultToolInputServiceWithAuthorizer(reopenedUnified.ToolStore(), secretAuthorizer)
	reopenedEligSvc := NewEligibilityService(reopenedUnified.ToolStore(), boundarySvc).
		WithClock(func() time.Time { return now }).
		WithSensitiveInvocationPolicy(sensPolicy)
	restartedCallSvcA := NewToolCallService(reopenedCalls, reopenedUnified.ToolStore(), reopenedInputSvc, reopenedEligSvc).WithClock(func() time.Time { return now })
	restartedCallSvcB := NewToolCallService(reopenedCalls, reopenedUnified.ToolStore(), reopenedInputSvc, reopenedEligSvc).WithClock(func() time.Time { return now })
	secondCall, errEnv := restartedCallSvcA.PrepareToolCall(ctx, operator, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-42",
		Reason: "Post-restart follow-up lookup", Targets: []string{"host:wkst-prod-01"},
		Bindings: bindings, RuntimeSource: "rt-det-worker", RuntimeProviderRefs: []string{"rt-det-worker"},
		ReturnOrigin: "/investigate/cases/case-42", CorrelationID: "corr-e2e-studio-restart-1",
		RequireAvailableReference: true,
	})
	if errEnv != nil || secondCall.CallID == preparedCall.CallID || secondCall.State != CallStateReady {
		t.Fatalf("post-restart PrepareToolCall collided or failed: first=%q second=%#v err=%v", preparedCall.CallID, secondCall, errEnv)
	}
	thirdCall, errEnv := restartedCallSvcB.PrepareToolCall(ctx, operator, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-42",
		Reason: "Second service instance sharing store", Targets: []string{"host:wkst-prod-01"},
		Bindings: bindings, RuntimeSource: "rt-det-worker", RuntimeProviderRefs: []string{"rt-det-worker"},
		ReturnOrigin: "/investigate/cases/case-42", CorrelationID: "corr-e2e-studio-restart-2",
		RequireAvailableReference: true,
	})
	if errEnv != nil || thirdCall.CallID == preparedCall.CallID || thirdCall.CallID == secondCall.CallID || thirdCall.State != CallStateReady {
		t.Fatalf("shared-store second ToolCallService collided or failed: third=%#v err=%v", thirdCall, errEnv)
	}
}

func TestCAP_STD_007_008_009_SecurityNegativeAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 23, 30, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermPlatformSettingsSecretRefManage,
	).WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-1", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT1", HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings", EvidenceRef: "ev-1",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-unauth", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Restricted", HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"govern"}, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings", EvidenceRef: "ev-2",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-wf", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "WF", HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"workflow"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings", EvidenceRef: "ev-3",
	})

	unified := NewInMemoryUnifiedStudioStore()
	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })

	// Helper to register tool directly in unified store.
	putTool := func(id string, ac ActionClass, risk RiskClassification, state ToolFunctionalState, avail bool, deps []Dependency) {
		t.Helper()
		td := &ToolDefinition{
			ID: id, TenantID: "tenant-a", EnvironmentID: "env-prod", Name: id, Purpose: "test",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v-1.0.0", SemVer: "1.0.0", CreatedAt: now},
			FunctionalState: state, ActionClass: ac, RiskClassification: risk, Dependencies: deps,
			InputContract: &ToolInputContract{
				ToolID: id, ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			},
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: avail, HealthStatus: func() string {
					if avail {
						return "available"
					}
					return "unavailable"
				}(), CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			},
			CreatedAt: now, UpdatedAt: now,
		}
		if err := unified.ToolStore().Put(ctx, td); err != nil {
			t.Fatal(err)
		}
	}

	putTool("tool-ok", ActionClass0Observation, RiskClassificationLow, ToolStateAvailableReference, true, []Dependency{{Kind: "runtime", RefID: "rt-1"}})
	putTool("tool-high-risk", ActionClass3Effect, RiskClassificationHigh, ToolStateAvailableReference, true, []Dependency{{Kind: "runtime", RefID: "rt-1"}})
	putTool("tool-class2", ActionClass2Preparation, RiskClassificationMedium, ToolStateAvailableReference, true, []Dependency{{Kind: "runtime", RefID: "rt-1"}})
	putTool("tool-rt-down", ActionClass0Observation, RiskClassificationLow, ToolStateAvailableReference, false, []Dependency{{Kind: "runtime", RefID: "rt-1"}})
	putTool("tool-disabled", ActionClass0Observation, RiskClassificationLow, ToolStateDisabled, true, []Dependency{{Kind: "runtime", RefID: "rt-1"}})
	putTool("tool-unauth-dep", ActionClass0Observation, RiskClassificationLow, ToolStateAvailableReference, true, []Dependency{{Kind: "provider", RefID: "prov-unauth"}})
	putTool("tool-incompat-dep", ActionClass0Observation, RiskClassificationLow, ToolStateAvailableReference, true, []Dependency{{Kind: "provider", RefID: "prov-wf"}})

	readerOnly := NewAuthContext("r1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	invoker := NewAuthContext("inv1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
	sensInvoker := NewAuthContext("sinv1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")
	devReader := NewAuthContext("dev1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioControlRoomRead).WithEnvironment("env-dev", "env-dev")
	msspAuth := NewAuthContext("mssp1", "tenant-mssp", []string{"tenant-mssp", "tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("none", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	recCtxRT1 := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "reconciler-rt-1", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1",
	})

	sensPolicy := NewDefaultSensitiveInvocationPolicy()
	sensPolicy.AllowOperator("tenant-a", "sinv1")
	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).
		WithClock(func() time.Time { return now }).
		WithSensitiveInvocationPolicy(sensPolicy).
		WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-gov-1", ExpiresAt: now.Add(time.Hour)}}).
		WithOpen013Policy(stubOpen013Policy{allow: false, msg: "OPEN-013 blocks default Class 2"})

	// 1. All 7 CAP-STD-007 states & negative paths:
	if !EligibilityStateEligible.IsValid() || ExecutionEligibilityState("bogus").IsValid() {
		t.Fatal("eligibility enum check failed")
	}
	// Visible in library, invoke denied -> permission-blocked with MetadataVisible=true!
	resPerm, errEnv := eligSvc.EvaluateEligibility(ctx, readerOnly, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0"})
	if errEnv != nil || resPerm.State != EligibilityStatePermissionBlocked || !resPerm.MetadataVisible || resPerm.Eligible || resPerm.GrantsPermission {
		t.Fatalf("expected permission-blocked with visible metadata, got %#v err=%v", resPerm, errEnv)
	}
	// MSSP cross-tenant invocation -> permission-blocked (ADR-0008).
	resMSSP, errEnv := eligSvc.EvaluateEligibility(ctx, msspAuth, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0"})
	if errEnv != nil || resMSSP.State != EligibilityStatePermissionBlocked {
		t.Fatalf("MSSP cross-tenant eligibility must be permission-blocked: %#v err=%v", resMSSP, errEnv)
	}
	// Sensitive/high-risk tool without sensitive invoke -> permission-blocked; with sensitive invoke & NO Govern ref -> governance-required (never auto-creates Decision!).
	resSens, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-high-risk", ToolVersion: "1.0.0"})
	if resSens.State != EligibilityStatePermissionBlocked {
		t.Fatalf("expected sensitive permission-blocked, got %#v", resSens)
	}
	resGovMissing, _ := eligSvc.EvaluateEligibility(ctx, sensInvoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-high-risk", ToolVersion: "1.0.0"})
	if resGovMissing.State != EligibilityStateGovernanceRequired || resGovMissing.GovernDecisionAutoCreated || resGovMissing.RequiredExternalAuthority != "Govern" {
		t.Fatalf("expected governance-required without auto Decision, got %#v", resGovMissing)
	}
	resGovOK, _ := eligSvc.EvaluateEligibility(ctx, sensInvoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-high-risk", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-gov-1"})
	if resGovOK.State != EligibilityStateEligible || resGovOK.VerifiedGovernAuthorityRef != "dec-gov-1" {
		t.Fatalf("expected eligible with verified Govern ref, got %#v", resGovOK)
	}
	// OPEN-013 Class 2 policy denial -> governance-required.
	resOpen013, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-class2", ToolVersion: "1.0.0"})
	if resOpen013.State != EligibilityStateGovernanceRequired {
		t.Fatalf("expected OPEN-013 governance-required, got %#v", resOpen013)
	}
	// Runtime down / disabled / unauthorized dep / incompatible dep:
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-rt-down", ToolVersion: "1.0.0"}); r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("expected runtime-unavailable, got %#v", r)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-disabled", ToolVersion: "1.0.0"}); r.State != EligibilityStateIncompatible {
		t.Fatalf("expected incompatible for disabled tool, got %#v", r)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-unauth-dep", ToolVersion: "1.0.0"}); r.State != EligibilityStatePermissionBlocked {
		t.Fatalf("expected permission-blocked for unauthorized dep, got %#v", r)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, invoker, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-incompat-dep", ToolVersion: "1.0.0"}); r.State != EligibilityStateIncompatible {
		t.Fatalf("expected incompatible for workflow-only dep, got %#v", r)
	}
	// Env-dev caller MUST NOT see env-prod eligibility audit records!
	devEligAudit, errEnv := eligSvc.ListEligibilityAudit(ctx, devReader, "tenant-a", "")
	if errEnv != nil || len(devEligAudit) != 0 {
		t.Fatalf("env-dev leaked env-prod eligibility audits: %#v err=%v", devEligAudit, errEnv)
	}
	prodEligAudit, errEnv := eligSvc.ListEligibilityAudit(ctx, readerOnly, "tenant-a", "tool-ok")
	if errEnv != nil || len(prodEligAudit) == 0 {
		t.Fatalf("expected env-prod eligibility audit, got len=%d err=%v", len(prodEligAudit), errEnv)
	}

	// 2. CAP-STD-008/009/016 negative, cancel, staleness, out-of-order, and REQ-PROD-006 checks!
	callStore := NewInMemoryToolCallStore()
	inputSvc := NewDefaultToolInputService(unified.ToolStore())
	negObsAuth := NewDefaultRuntimeObserverAuthorizer()
	negObsAuth.AuthorizeObserver("reconciler-rt-1", "tenant-a", "env-prod", "rt-1")
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(negObsAuth)

	// Blocked return-origin (external URL / percent-encoding / Unicode Cf / unallowlisted route / query injection / raw secret) rejected!
	rawTok := "gh" + "p_syntheticLeak1234567890"
	for _, badOrigin := range []string{
		"", "https://evil.example/cb", "/investigate?leak=1", "/investigate#frag", "/investigate/../b",
		"/investigate/" + rawTok, "/%2e%2e/secret", "/%2f/evil.com", "/studio/%0d%0aSet-Cookie:x=1",
		"/unlisted/route", "/studio//evil", "/studio/./x", "/studio/\u202ebidi", "/studio/a<script>", "/studio/@evil",
	} {
		if _, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "test", RuntimeSource: "rt-1", ReturnOrigin: badOrigin,
		}); errEnv == nil {
			t.Fatalf("bad return_origin %q must be rejected", badOrigin)
		}
	}
	// Non-eligible prepare records permission-blocked & runtime-unavailable calls cleanly.
	permBlockedCall, errEnv := callSvc.PrepareToolCall(ctx, readerOnly, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "probe", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
	})
	if errEnv != nil || permBlockedCall.State != CallStatePermissionBlocked {
		t.Fatalf("expected permission-blocked call record, got %#v err=%v", permBlockedCall, errEnv)
	}
	// Pre-dispatch cancel transitions ready -> cancelled immediately!
	readyCall, errEnv := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-2", Reason: "cancel me", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-2",
	})
	if errEnv != nil || readyCall.State != CallStateReady {
		t.Fatalf("expected ready call, got %#v err=%v", readyCall, errEnv)
	}
	cancelledCall, errEnv := callSvc.RequestCancel(ctx, invoker, CancelToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID, Reason: "operator aborted",
	})
	if errEnv != nil || cancelledCall.State != CallStateCancelled || !cancelledCall.CancelRequested {
		t.Fatalf("pre-dispatch cancel failed: %#v err=%v", cancelledCall, errEnv)
	}
	// In-flight cancel marks cancel_requested=true WITHOUT fabricating terminal cancelled!
	liveCall, _ := callSvc.PrepareToolCall(ctx, invoker, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ok", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-3", Reason: "live", RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-3",
	})
	_, _ = callSvc.MarkCallSubmitted(ctx, invoker, "tenant-a", "env-prod", liveCall.CallID, "")
	_, _ = callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID,
		EventID: "ev-run", RuntimeSource: "rt-1", TargetState: CallStateRunning, ProgressPercent: 30, EventTime: now.Add(time.Second),
	})
	// Wrong runtime source & out-of-order event rejected!
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID,
		EventID: "ev-spoof", RuntimeSource: "rogue-rt", TargetState: CallStateCompleted, EventTime: now.Add(2 * time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("spoofed runtime_source must be rejected: %v", errEnv)
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(recCtxRT1, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID,
		EventID: "ev-old", RuntimeSource: "rt-1", TargetState: CallStatePartial, EventTime: now,
	}); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
		t.Fatalf("out-of-order event must fail with stale-reference: %v", errEnv)
	}
	inFlightCancel, errEnv := callSvc.RequestCancel(ctx, invoker, CancelToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID, Reason: "stop running call",
	})
	if errEnv != nil || !inFlightCancel.CancelRequested || inFlightCancel.State != CallStateRunning {
		t.Fatalf("in-flight cancel must NOT fabricate terminal cancelled: %#v err=%v", inFlightCancel, errEnv)
	}
	// Advance clock past freshness TTL -> InspectToolCall marks IsStale=true WITHOUT fabricating completion,
	// and CAP-STD-016 handoff marks HandoffStateStale!
	now = now.Add(15 * time.Minute)
	staleView, errEnv := callSvc.InspectToolCall(ctx, invoker, "tenant-a", liveCall.CallID)
	if errEnv != nil || !staleView.IsStale || staleView.LastKnownState != CallStateRunning {
		t.Fatalf("expected stale non-fabricated view: %#v err=%v", staleView, errEnv)
	}
	stalePkg, errEnv := callSvc.PrepareCrossProductHandoff(ctx, invoker, "tenant-a", liveCall.CallID, "govern")
	if errEnv != nil || stalePkg.State != HandoffStateStale || stalePkg.ImplicitApprovalGranted {
		t.Fatalf("expected stale CAP-STD-016 handoff: %#v err=%v", stalePkg, errEnv)
	}
	// Cross-env isolation on InspectToolCall and ListToolCalls:
	if _, errEnv := callSvc.InspectToolCall(ctx, devReader, "tenant-a", liveCall.CallID); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
		t.Fatalf("cross-env InspectToolCall must return 404, got %v", errEnv)
	}
	if devCalls, errEnv := callSvc.ListToolCalls(ctx, devReader, "tenant-a"); errEnv != nil || len(devCalls) != 0 {
		t.Fatalf("cross-env ListToolCalls leaked env-prod calls: %#v err=%v", devCalls, errEnv)
	}
	if _, errEnv := callSvc.InspectToolCall(ctx, noPerm, "tenant-a", liveCall.CallID); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("no-perm inspect must fail 403: %v", errEnv)
	}

	// All 5 REQ-PROD-006 execution verbs on EligibilityService & ToolCallService return 400 execution-blocked!
	for _, fn := range []func(context.Context, AuthContext, any) error{
		eligSvc.Invoke, eligSvc.Execute, eligSvc.Run, eligSvc.Call, eligSvc.Trigger,
		callSvc.Invoke, callSvc.Execute, callSvc.Run, callSvc.Call, callSvc.Trigger,
	} {
		if err := fn(ctx, invoker, nil); err == nil || !strings.Contains(err.Error(), string(ErrorCodeExecutionBlocked)) {
			t.Fatalf("REQ-PROD-006 verb must fail with 400 execution-blocked, got %v", err)
		}
	}

	// 3. LibraryCatalogFacade Shared Search fallback -> FunctionalStatePartial + File store corrupt/truncated/oversized guards!
	catSvc := NewCatalogService(unified.CatalogStore())
	degradedFacade := NewLibraryCatalogFacade(catSvc, stubSharedSearch{err: errors.New("search offline")}).WithClock(func() time.Time { return now })
	partialView, errEnv := degradedFacade.DiscoverLibraryAssets(ctx, readerOnly, LibraryCatalogQuery{
		TenantRef: "tenant-a", Query: "tool-ok",
	})
	if errEnv != nil || partialView.State != FunctionalStatePartial || partialView.SharedSearchUsed || partialView.TotalVisible != 1 {
		t.Fatalf("Shared Search outage must fall back cleanly with FunctionalStatePartial: %#v err=%v", partialView, errEnv)
	}

	tmp := t.TempDir()
	emptyPath := filepath.Join(tmp, "empty.json")
	_ = os.WriteFile(emptyPath, nil, 0o600)
	if _, err := NewFileCatalogStore(emptyPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("empty catalog snapshot must fail closed: %v", err)
	}
	if _, err := NewFileToolStore(emptyPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("empty tool snapshot must fail closed: %v", err)
	}
	if _, err := NewFileToolCallStore(emptyPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("empty tool-call snapshot must fail closed: %v", err)
	}
	// CanonicalToolCallProvenanceVerifier nil/mismatch negative tests:
	var nilVer *CanonicalToolCallProvenanceVerifier
	if r, _ := nilVer.VerifyToolCall(ctx, ToolCallVerificationRequest{}); r.Verified {
		t.Fatal("nil verifier must fail closed")
	}
	ver := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(func() time.Time { return now })
	if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: permBlockedCall.CallID,
		ToolID: "tool-ok", ToolVersion: "1.0.0", CallerPrincipalID: "r1", RuntimeSource: "rt-1", CorrelationID: permBlockedCall.CorrelationID,
	}); r.Verified {
		t.Fatal("non-running/blocked call must not verify as executed")
	}
}

type countingSharedSearch struct {
	calls int
	ids   []string
	err   error
}

func (c *countingSharedSearch) SearchAssetIDs(_ context.Context, _, _ string) ([]string, error) {
	c.calls++
	return c.ids, c.err
}

// TestL2Round1PR255SecurityRegressions provides reproducible adversarial regression proof for
// all 12 L2 Round 1 findings (P0-1, P0-2, P1-1..P1-6, P2-1..P2-3, P3-1) across auth.go,
// tool.go, tool_output.go, eligibility.go, unified_store.go, and tool_call.go.
func TestL2Round1PR255SecurityRegressions(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Now().UTC().Truncate(time.Second)
	rawTok := "gh" + "p_syntheticL2Reg1234567890"

	// -------------------------------------------------------------------------
	// NEW-01 (auth.go): Canonical dual-namespace deployment alias works, while invented non-catalog aliases fail closed
	// -------------------------------------------------------------------------
	for _, pair := range [][2]string{
		{PermStudioDeploymentManage, "perm.cmdr-studio.deployment.manage"},
		{PermStudioSkillRead, "perm.cmdr-studio.skill.read"},
		{PermStudioWorkflowManage, "perm.cmdr-studio.workflow.manage"},
	} {
		aAlias := NewAuthContext("alias-u", "tenant-a", []string{"tenant-a"}, pair[1])
		if !aAlias.HasPermission(pair[0]) {
			t.Fatalf("alias %q must satisfy canonical %q", pair[1], pair[0])
		}
		aCanon := NewAuthContext("canon-u", "tenant-a", []string{"tenant-a"}, pair[0])
		if !aCanon.HasPermission(pair[1]) {
			t.Fatalf("canonical %q must satisfy alias %q", pair[0], pair[1])
		}
	}

	// -------------------------------------------------------------------------
	// P0-1 & P1-1: CanonicalToolCallProvenanceVerifier stale/in-flight/state-mismatch,
	// timestamp spoofing, untrimmed/blank fields, and cross-env oracle elimination!
	// -------------------------------------------------------------------------
	t.Run("P0-1_P1-1_ProvenanceVerifierHardeningAndCrossEnvOracle", func(t *testing.T) {
		cs := NewInMemoryToolCallStore()
		ver := NewCanonicalToolCallProvenanceVerifier(cs).WithClock(func() time.Time { return now })
		// Running call (not outcome-bearing) & stale partial call & failed call & completed call.
		baseStart := now.Add(-20 * time.Second)
		baseComp := now.Add(-5 * time.Second)
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-run", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-1", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c1", State: CallStateRunning, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart, FreshnessExpiresAt: now.Add(5 * time.Minute),
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-stale-part", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-2", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c2", State: CallStatePartial, Version: 1,
			CreatedAt: now.Add(-10 * time.Minute), StartedAt: now.Add(-9 * time.Minute), FreshnessExpiresAt: now.Add(-1 * time.Minute),
		})
		partObs := now.Add(-2 * time.Second)
		partDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-fresh-part", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-2b", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c2b", State: CallStatePartial, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart, LastRuntimeEventAt: partObs, FreshnessExpiresAt: now.Add(5 * time.Minute),
			ExecutionReceipt: &ToolCallExecutionReceipt{
				ReceiptID: "rcpt-part-1", AuthorityID: "rt-auth-1", CallID: "c-fresh-part",
				ToolID: "t1", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
				RuntimeSource: "rt-1", State: CallStatePartial, OutputDigest: partDigest,
				InputRefs: []string{"param:h"}, StartedAt: baseStart, ObservedAt: partObs, IssuedAt: partObs,
			},
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-fail", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-3", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c3", State: CallStateFailed, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart, CompletedAt: baseComp,
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-to", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-4", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c4", State: CallStateTimeout, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart, CompletedAt: baseComp,
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-done", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-5", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c5", State: CallStateCompleted, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart, CompletedAt: baseComp,
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-incomplete", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-6", State: CallStateCompleted, Version: 1,
		})
		_ = cs.Create(ctx, &ToolCallRecord{
			CallID: "c-no-comp", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t1", ToolVersion: "1.0.0", InitiatorPrincipalID: "op1",
			RuntimeSource: "rt-1", CorrelationID: "corr-7", InputRefs: []string{"param:h"},
			ReturnOrigin: "/investigate/cases/c7", State: CallStateCompleted, Version: 1,
			CreatedAt: now.Add(-30 * time.Second), StartedAt: baseStart,
		})

		// P1-1: Cross-env probe on BOTH non-executed (running) & executed (completed) calls MUST match non-existent response identically!
		missingRes, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-dev", CallID: "does-not-exist",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-1",
		})
		crossEnvRun, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-dev", CallID: "c-run",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-1",
		})
		crossEnvDone, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-dev", CallID: "c-done",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-5",
		})
		if crossEnvRun.CallExists || crossEnvDone.CallExists || crossEnvRun.Reason != missingRes.Reason || crossEnvDone.Reason != missingRes.Reason {
			t.Fatalf("P1-1 cross-env oracle leak: missing=%#v run=%#v done=%#v", missingRes, crossEnvRun, crossEnvDone)
		}

		// P0-1: Untrimmed / control-rune / incomplete record rejected.
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: " tenant-a ", EnvironmentID: "env-prod", CallID: "c-done",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-5",
		}); r.Verified {
			t.Fatal("untrimmed TenantID must be rejected")
		}
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-incomplete",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-6",
		}); r.Verified {
			t.Fatal("incomplete canonical record must be rejected")
		}

		// P0-1: Running call, stale partial call, and failed/timeout/partial claiming ToolExecStateComplete MUST be rejected!
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-run",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-1",
			InputRefs: []string{"param:h"}, ExecutionState: ToolExecStateComplete, StartedAt: baseStart, CompletedAt: baseComp,
		}); r.Verified {
			t.Fatal("P0-1: still-running call MUST NOT verify as complete outcome")
		}
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-stale-part",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-2",
			InputRefs: []string{"param:h"}, ExecutionState: ToolExecStatePartial, StartedAt: now.Add(-9 * time.Minute),
		}); r.Verified {
			t.Fatal("P0-1: stale partial call MUST NOT verify")
		}
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-fresh-part",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-2b",
			InputRefs: []string{"param:h"}, ExecutionState: ToolExecStateComplete, StartedAt: baseStart,
		}); r.Verified {
			t.Fatal("P0-1: partial call MUST NOT verify as complete")
		}
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-fresh-part",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-2b",
			InputRefs: []string{"param:h"}, ExecutionState: ToolExecStatePartial, StartedAt: baseStart, CompletedAt: baseComp,
		}); r.Verified {
			t.Fatal("P0-1: non-terminal partial call MUST NOT accept fabricated CompletedAt")
		}
		if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: "c-fresh-part",
			ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: "corr-2b",
			InputRefs: []string{"param:h"}, OutputDigest: partDigest, ExecutionState: ToolExecStatePartial, StartedAt: baseStart, ObservedAt: partObs,
		}); !r.Verified || !r.ResultAttested {
			t.Fatalf("valid fresh partial call with ObservedAt, attested receipt, and zero CompletedAt should verify: %#v", r)
		}
		for _, tc := range []struct {
			id, corr string
			st       ToolExecutionState
		}{
			{"c-fail", "corr-3", ToolExecStateComplete},
			{"c-to", "corr-4", ToolExecStateComplete},
			{"c-done", "corr-5", ToolExecStateFailed},
		} {
			if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: tc.id,
				ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: tc.corr,
				InputRefs: []string{"param:h"}, ExecutionState: tc.st, StartedAt: baseStart, CompletedAt: baseComp,
			}); r.Verified {
				t.Fatalf("P0-1: mismatched ExecutionState %s on %s must fail", tc.st, tc.id)
			}
		}
		// P0-1: Timestamp spoofing (zero StartedAt, future StartedAt, backdated StartedAt, mismatched StartedAt,
		// zero CompletedAt on terminal, CompletedAt < StartedAt, future CompletedAt, mismatched CompletedAt, missing canonical CompletedAt).
		for _, badTS := range []struct {
			name string
			id   string
			corr string
			s, c time.Time
		}{
			{"zero-start", "c-done", "corr-5", time.Time{}, baseComp},
			{"future-start", "c-done", "corr-5", now.Add(10 * time.Minute), now.Add(11 * time.Minute)},
			{"backdated-start", "c-done", "corr-5", now.Add(-1 * time.Hour), baseComp},
			{"wrong-start", "c-done", "corr-5", baseStart.Add(2 * time.Second), baseComp},
			{"zero-comp-term", "c-done", "corr-5", baseStart, time.Time{}},
			{"comp-before-start", "c-done", "corr-5", baseStart, baseStart.Add(-1 * time.Second)},
			{"future-comp", "c-done", "corr-5", baseStart, now.Add(10 * time.Minute)},
			{"wrong-comp", "c-done", "corr-5", baseStart, baseComp.Add(-1 * time.Second)},
			{"missing-rec-comp", "c-no-comp", "corr-7", baseStart, baseComp},
		} {
			if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallID: badTS.id,
				ToolID: "t1", ToolVersion: "1.0.0", CallerPrincipalID: "op1", RuntimeSource: "rt-1", CorrelationID: badTS.corr,
				InputRefs: []string{"param:h"}, ExecutionState: ToolExecStateComplete, StartedAt: badTS.s, CompletedAt: badTS.c,
			}); r.Verified {
				t.Fatalf("P0-1 timestamp spoof %q must be rejected", badTS.name)
			}
		}
	})

	// -------------------------------------------------------------------------
	// P0-2, P1-2, P2-1, P2-3, P3-1 (ToolCallService):
	// nil inputs 503, raw secret in value/EntityRef/QueryAssetRef, ValidationStateInvalid->rejected,
	// InvocationReady=false->rejected, SecretAuthorityVerified=false->permission-blocked,
	// secret env propagation to rec.EnvironmentID, RuntimeSource mismatch,
	// MarkCallSubmitted freshness expiry + sensitive-invoke + re-eligibility,
	// strict dedicated perms (no LibraryRead/HealthReport/ArtifactManage fallback),
	// MSSP PrepareCrossProductHandoff blocked, CallStateUnsupported->HandoffStateBlocked,
	// trimmed TenantRef, bounded FreshnessTTL, StartedAt on accepted->failed, idempotent RequestCancel!
	// -------------------------------------------------------------------------
	t.Run("P0-2_P1-2_P2-1_P2-3_P3-1_ToolCallHardening", func(t *testing.T) {
		secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
		consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "read", "validate-binding")
		setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).WithEnvironment("env-prod", "env-prod")
		_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-prod-only", Purpose: "p", SecretType: "api-token",
			OpaqueLocator: "opaque:prod", AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"read"},
			InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(time.Hour),
		})
		ts := NewInMemoryToolStore()
		// Tenant-scoped tool (EnvironmentID == "") with a secret parameter & declared rt-declared!
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-sec-ten", TenantID: "tenant-a", EnvironmentID: "", Name: "t-sec-ten", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			ProviderRefs: []ProviderReference{{ProviderID: "rt-declared", ProviderType: "runtime"}},
			InputContract: &ToolInputContract{
				ToolID: "t-sec-ten", ToolVersion: "1.0.0", TenantID: "tenant-a",
				Parameters: []InputParameterDefinition{
					{Name: "count", FunctionalType: FunctionalTypeInteger, Required: true},
					{Name: "cred", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
						SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "read"}},
				},
			},
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})
		// Draft tool (InvocationReady == false)
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-draft-inv", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-draft-inv", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			InputContract:       &ToolInputContract{ToolID: "t-draft-inv", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod"},
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})

		depSvcP02 := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		setDepAdm := platformsettings.NewAuthContext("set-dep-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage)
		_, _ = depSvcP02.UpsertProjection(ctx, setDepAdm, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "", RefID: "rt-declared", Kind: platformsettings.DependencyKindRuntime,
			DisplayName: "RT Declared", HealthState: platformsettings.DependencyStateAvailable,
			CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
			CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings", EvidenceRef: "ev-p02-rt",
		})
		boundP02 := NewDependencyBoundaryService(nil, depSvcP02, secretSvc).WithClock(func() time.Time { return now })

		sensPol := NewDefaultSensitiveInvocationPolicy()
		sensPol.AllowOperator("tenant-a", "op-multi")
		elig := NewEligibilityService(ts, boundP02).WithClock(func() time.Time { return now }).WithSensitiveInvocationPolicy(sensPol)
		inWithAuth := NewDefaultToolInputServiceWithAuthorizer(ts, NewPlatformSettingsSecretAuthorizer(secretSvc))
		inNoAuth := NewDefaultToolInputService(ts) // SecretAuthorityVerified == false
		callStore := NewInMemoryToolCallStore()
		p02ObsAuth := NewDefaultRuntimeObserverAuthorizer()
		p02ObsAuth.AuthorizeObserver("rt-declared-svc", "tenant-a", "env-prod", "rt-declared")
		cs := NewToolCallService(callStore, ts, inWithAuth, elig).
			WithClock(func() time.Time { return now }).
			WithRuntimeObserverAuthorizer(p02ObsAuth)
		csNoSecAuth := NewToolCallService(NewInMemoryToolCallStore(), ts, inNoAuth, elig).WithClock(func() time.Time { return now })

		multiOp := NewAuthContext("op-multi", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).
			WithEnvironment("", "env-prod", "env-dev")
		nonSensOp := NewAuthContext("op-nosens", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).
			WithEnvironment("env-prod", "env-prod")
		devOp := NewAuthContext("op-dev", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioControlRoomRead).
			WithEnvironment("env-dev", "env-dev")
		libOnly := NewAuthContext("lib-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		healthOnly := NewAuthContext("health-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		healthOnlyCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
			ReporterID: "health-only", TenantID: "tenant-a", EnvironmentID: "env-prod",
		})
		authorOnly := NewAuthContext("author-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage).WithEnvironment("env-prod", "env-prod")
		msspOp := NewAuthContext("mssp-op", "tenant-mssp", []string{"tenant-mssp", "tenant-a"}, PermStudioLibraryRead, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
		recDeclaredCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
			ReconcilerID: "rt-declared-svc", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-declared",
		})

		// P0-2: raw secret in Value, EntityRef, QueryAssetRef rejected upfront!
		for _, badB := range []InputBinding{
			{ParameterName: "count", SourceType: BindingSourceLiteral, Value: rawTok},
			{ParameterName: "ent", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: rawTok}},
			{ParameterName: "qa", SourceType: BindingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: rawTok}},
		} {
			if _, errEnv := cs.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
				TenantRef: "tenant-a", ToolID: "t-sec-ten", ToolVersion: "1.0.0",
				CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r",
				RuntimeSource: "rt-declared", ReturnOrigin: "/investigate/cases/case-1", Bindings: []InputBinding{badB},
			}); errEnv == nil {
				t.Fatalf("P0-2: raw secret binding %#v must be rejected", badB)
			}
		}

		// P1-2: Undeclared RuntimeSource rejected!
		if _, errEnv := cs.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
			TenantRef: "tenant-a", ToolID: "t-sec-ten", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "r",
			RuntimeSource: "rt-rogue-unregistered", ReturnOrigin: "/investigate/cases/case-1",
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-2: rogue RuntimeSource must fail 400, got %v", errEnv)
		}

		// P0-2: Invalid input type (string for integer) -> CallStateRejected (NOT validation-pending!).
		invTypeCall, errEnv := cs.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
			TenantRef: "tenant-a", ToolID: "t-sec-ten", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "bad type",
			RuntimeSource: "rt-declared", ReturnOrigin: "/investigate/cases/case-1",
			Bindings: []InputBinding{
				{ParameterName: "count", SourceType: BindingSourceLiteral, Value: "not-an-int"},
				{ParameterName: "cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
					SecretRef: &SecretReference{RefID: "sec-prod-only", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"}},
			},
		})
		if errEnv != nil || invTypeCall.State != CallStateRejected {
			t.Fatalf("P0-2: ValidationStateInvalid must map to CallStateRejected, got %#v err=%v", invTypeCall, errEnv)
		}

		// P0-2: Draft tool (InvocationReady=false) -> CallStateRejected!
		draftCall, errEnv := cs.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-draft-inv", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "draft test",
			RuntimeSource: "rt-1", ReturnOrigin: "/investigate/cases/case-1",
		})
		if errEnv != nil || draftCall.State != CallStateRejected {
			t.Fatalf("P0-2: draft tool (InvocationReady=false) must map to CallStateRejected, got %#v err=%v", draftCall, errEnv)
		}

		// P0-2: Unverified secret authority -> CallStatePermissionBlocked!
		unverSecCall, errEnv := csNoSecAuth.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
			TenantRef: "tenant-a", ToolID: "t-sec-ten", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "unverified secret",
			RuntimeSource: "rt-declared", ReturnOrigin: "/investigate/cases/case-1",
			Bindings: []InputBinding{
				{ParameterName: "count", SourceType: BindingSourceLiteral, Value: 42},
				{ParameterName: "cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
					SecretRef: &SecretReference{RefID: "sec-prod-only", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"}},
			},
		})
		if errEnv != nil || unverSecCall.State != CallStatePermissionBlocked {
			t.Fatalf("P0-2: unverified secret authority must block call, got %#v err=%v", unverSecCall, errEnv)
		}

		// P0-2 + P2-3: Valid secret-bound call on tenant-scoped tool with UNTRIMMED TenantRef " tenant-a "
		// MUST propagate rec.EnvironmentID = "env-prod" so env-dev callers CANNOT inspect/list it!
		secCall, errEnv := cs.PrepareToolCall(ctx, multiOp, PrepareToolCallRequest{
			TenantRef: " tenant-a ", ToolID: "t-sec-ten", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "secret env prop",
			RuntimeSource: "rt-declared", ReturnOrigin: "/investigate/cases/case-1",
			Bindings: []InputBinding{
				{ParameterName: "count", SourceType: BindingSourceLiteral, Value: 7},
				{ParameterName: "cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
					SecretRef: &SecretReference{RefID: "sec-prod-only", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"}},
			},
		})
		if errEnv != nil || secCall.State != CallStateReady || secCall.EnvironmentID != "env-prod" || !secCall.RequiresSensitiveInvoke {
			t.Fatalf("P0-2: expected env-prod propagated ready call, got %#v err=%v", secCall, errEnv)
		}
		if _, errEnv := cs.InspectToolCall(ctx, devOp, "tenant-a", secCall.CallID); errEnv == nil || errEnv.Code != ErrorCodeAssetNotFound {
			t.Fatalf("P0-2: env-dev caller must NOT see env-prod secret-bound call: %v", errEnv)
		}
		// P2-3: Untrimmed TenantRef works cleanly on InspectToolCall and ListToolCalls!
		if v, errEnv := cs.InspectToolCall(ctx, multiOp, " tenant-a ", secCall.CallID); errEnv != nil || v.Call.CallID != secCall.CallID {
			t.Fatalf("P2-3: trimmed TenantRef inspect failed: %#v err=%v", v, errEnv)
		}
		if l, errEnv := cs.ListToolCalls(ctx, multiOp, " tenant-a "); errEnv != nil || len(l) == 0 {
			t.Fatalf("P2-3: trimmed TenantRef list failed: len=%d err=%v", len(l), errEnv)
		}

		// P1-2: Caller WITHOUT PermStudioToolSensitiveInvoke MUST NOT submit sensitive call!
		if _, errEnv := cs.MarkCallSubmitted(ctx, nonSensOp, "tenant-a", "env-prod", secCall.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P1-2: non-sensitive caller must be blocked from submitting sensitive call, got %v", errEnv)
		}

		// P2-1: Dedicated permission enforcement (no LibraryRead, HealthReport, ArtifactManage fallbacks) + MSSP handoff block!
		if _, errEnv := cs.InspectToolCall(ctx, libOnly, "tenant-a", secCall.CallID); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P2-1: LibraryRead-only must NOT inspect tool calls: %v", errEnv)
		}
		if _, errEnv := cs.ListToolCalls(ctx, libOnly, "tenant-a"); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P2-1: LibraryRead-only must NOT list tool calls: %v", errEnv)
		}
		if _, errEnv := cs.PrepareCrossProductHandoff(ctx, libOnly, "tenant-a", secCall.CallID, "investigate"); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P2-1: LibraryRead-only must NOT prepare handoff: %v", errEnv)
		}
		if _, errEnv := cs.PrepareCrossProductHandoff(ctx, msspOp, "tenant-a", secCall.CallID, "investigate"); errEnv == nil || errEnv.Code != ErrorCodeCrossTenantMutationForbidden {
			t.Fatalf("P2-1: MSSP caller must NOT prepare cross-tenant handoff: %v", errEnv)
		}
		if _, errEnv := cs.ReconcileRuntimeStatus(healthOnlyCtx, healthOnly, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID,
			EventID: "ev-h", RuntimeSource: "rt-declared", TargetState: CallStateCompleted, EventTime: now,
		}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P2-1: RuntimeHealthReporter-only must NOT reconcile calls: %v", errEnv)
		}
		if _, errEnv := cs.RequestCancel(ctx, authorOnly, CancelToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID, Reason: "author try",
		}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P2-1: ArtifactManage-only must NOT cancel calls: %v", errEnv)
		}

		// P1-2: Stale prepared call MUST fail MarkCallSubmitted with stale-reference!
		staleSubmitSvc := NewToolCallService(callStore, ts, inWithAuth, elig).WithClock(func() time.Time { return now.Add(10 * time.Minute) })
		if _, errEnv := staleSubmitSvc.MarkCallSubmitted(ctx, multiOp, "tenant-a", "env-prod", secCall.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
			t.Fatalf("P1-2: expired ready call must fail MarkCallSubmitted with stale-reference, got %v", errEnv)
		}

		// P1-2: Runtime going down between Prepare and Submit MUST block MarkCallSubmitted via re-eligibility!
		_ = ts.UpdateRuntimeAvailability(ctx, "tenant-a", "t-sec-ten", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now, ExpiresAt: now.Add(time.Hour)})
		if _, errEnv := cs.MarkCallSubmitted(ctx, multiOp, "tenant-a", "env-prod", secCall.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P1-2: MarkCallSubmitted must block when tool becomes unavailable, got %v", errEnv)
		}
		// Restore runtime availability, submit, and test P3-1 (unbounded TTL, idempotent cancel, StartedAt on accepted->failed) & P2-1 (unsupported->blocked)!
		_ = ts.UpdateRuntimeAvailability(ctx, "tenant-a", "t-sec-ten", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)})
		if _, errEnv := cs.MarkCallSubmitted(ctx, multiOp, "tenant-a", "env-prod", secCall.CallID, ""); errEnv != nil {
			t.Fatalf("submit after restore failed: %v", errEnv)
		}
		if _, errEnv := cs.ReconcileRuntimeStatus(recDeclaredCtx, multiOp, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID,
			EventID: "ev-ttl", RuntimeSource: "rt-declared", TargetState: CallStateAccepted, FreshnessTTL: 24 * time.Hour, EventTime: now,
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P3-1: unbounded FreshnessTTL > 1h must be rejected: %v", errEnv)
		}
		if _, errEnv := cs.ReconcileRuntimeStatus(recDeclaredCtx, multiOp, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID,
			EventID: "ev-acc", RuntimeSource: "rt-declared", TargetState: CallStateAccepted, FreshnessTTL: 10 * time.Minute, EventTime: now,
		}); errEnv != nil {
			t.Fatalf("accept failed: %v", errEnv)
		}
		// P3-1: Repeated RequestCancel on in-flight call is idempotent (preserves version/history)!
		c1, errEnv := cs.RequestCancel(ctx, multiOp, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID, Reason: "first"})
		if errEnv != nil || !c1.CancelRequested {
			t.Fatalf("first cancel failed: %v", errEnv)
		}
		c2, errEnv := cs.RequestCancel(ctx, multiOp, CancelToolCallRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID, Reason: "repeat"})
		if errEnv != nil || c2.Version != c1.Version || len(c2.StatusHistory) != len(c1.StatusHistory) {
			t.Fatalf("P3-1: repeated RequestCancel must be idempotent: c1=%d/%d c2=%d/%d", c1.Version, len(c1.StatusHistory), c2.Version, len(c2.StatusHistory))
		}
		// P3-1: accepted -> failed sets StartedAt as well as CompletedAt!
		failRes, errEnv := cs.ReconcileRuntimeStatus(recDeclaredCtx, multiOp, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: secCall.CallID,
			EventID: "ev-fail-direct", RuntimeSource: "rt-declared", TargetState: CallStateFailed, EventTime: now.Add(time.Second),
		})
		if errEnv != nil || failRes.Call.StartedAt.IsZero() || failRes.Call.CompletedAt.IsZero() {
			t.Fatalf("P3-1: accepted->failed must populate StartedAt and CompletedAt: %#v err=%v", failRes, errEnv)
		}
		// P2-1: CallStateUnsupported maps to HandoffStateBlocked!
		_ = callStore.Create(ctx, &ToolCallRecord{
			CallID: "c-unsup", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "t-sec-ten", ToolVersion: "1.0.0", RuntimeSource: "rt-declared",
			ReturnOrigin: "/investigate/cases/c-unsup", State: CallStateUnsupported, Version: 1,
		})
		if pkg, errEnv := cs.PrepareCrossProductHandoff(ctx, multiOp, "tenant-a", "c-unsup", "investigate"); errEnv != nil || pkg.State != HandoffStateBlocked {
			t.Fatalf("P2-1: CallStateUnsupported must produce HandoffStateBlocked, got %#v err=%v", pkg, errEnv)
		}
	})

	// -------------------------------------------------------------------------
	// P1-3, P1-4, P1-5, P2-2, P3-1 (UnifiedStudioStore, LibraryCatalogFacade, File stores)
	// -------------------------------------------------------------------------
	t.Run("P1-3_P1-5_P2-2_P3-1_UnifiedStoreAndLibraryFacadeHardening", func(t *testing.T) {
		tmp := t.TempDir()
		u, err := NewFileUnifiedStudioStore(filepath.Join(tmp, "cat.json"), filepath.Join(tmp, "tool.json"))
		if err != nil {
			t.Fatal(err)
		}
		// P3-1: ToolToCatalogAsset preserves explicit DisplayName & Description.
		aProj := ToolToCatalogAsset(&ToolDefinition{
			ID: "t-disp", TenantID: "tenant-a", Name: "raw-name", DisplayName: "Friendly Tool",
			Purpose: "short purpose", Description: "Detailed Description", FunctionalState: ToolStateAvailableReference,
		})
		if aProj.DisplayName != "Friendly Tool" || aProj.Description != "Detailed Description" {
			t.Fatalf("P3-1: ToolToCatalogAsset dropped DisplayName/Description: %#v", aProj)
		}

		// P1-5: UpdateRuntimeAvailability propagates across ALL pinned versions (v1.0.0 AND v2.0.0) in both InMemoryToolStore & FileToolStore!
		tV1 := &ToolDefinition{
			ID: "t-ver-rt", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-ver-rt", Purpose: "p",
			Owner: Owner{OwnerID: "o1", OwnerName: "O1"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:             VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState:     ToolStateAvailableReference,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
			CreatedAt:           now, UpdatedAt: now,
		}
		if err := u.ToolStore().RegisterVersion(ctx, tV1); err != nil {
			t.Fatal(err)
		}
		tV2 := tV1.Clone()
		tV2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now.Add(time.Second), IsImmutable: true}
		if err := u.ToolStore().RegisterVersion(ctx, tV2); err != nil {
			t.Fatal(err)
		}
		// Add a CAP-STD-002 audit record & superseded flag via CatalogStore and verify UpdateRuntimeAvailability does NOT clobber them!
		catCur, _ := u.CatalogStore().Get(ctx, "tenant-a", "t-ver-rt")
		_, err = u.CatalogStore().Update(ctx, "tenant-a", "t-ver-rt", catCur.Revision, true, func(a *Asset) error {
			a.LifecycleState = LifecycleStateSuperseded
			a.Supersession = Supersession{IsSuperseded: true, SupersededBy: "t-newer"}
			a.AuditTrail = append(a.AuditTrail, AuditRecord{Action: "assign-owner", Actor: "gov-admin", Timestamp: now})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// STD-09: UpdateRuntimeAvailability updates ONLY the targeted latest version (v2.0.0) and MUST NOT
		// broadcast across distinct pinned versions (v1.0.0 remains unaffected until explicitly updated via UpdateVersionRuntimeAvailability)!
		if err := u.ToolStore().UpdateRuntimeAvailability(ctx, "tenant-a", "t-ver-rt", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now.Add(2 * time.Second), ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		gotV1, _ := u.ToolStore().GetByVersion(ctx, "tenant-a", "t-ver-rt", "1.0.0")
		gotV2, _ := u.ToolStore().GetByVersion(ctx, "tenant-a", "t-ver-rt", "2.0.0")
		if !gotV1.RuntimeAvailability.IsAvailable || gotV2.RuntimeAvailability.IsAvailable {
			t.Fatalf("STD-09: UpdateRuntimeAvailability must NOT broadcast across versions (want v1=true v2=false), got v1=%v v2=%v", gotV1.RuntimeAvailability.IsAvailable, gotV2.RuntimeAvailability.IsAvailable)
		}
		if err := u.ToolStore().(VersionedRuntimeAvailabilityStore).UpdateVersionRuntimeAvailability(ctx, "tenant-a", "t-ver-rt", "1.0.0", RuntimeAvailabilityStatus{
			IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now.Add(3 * time.Second), ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		gotV1After, _ := u.ToolStore().GetByVersion(ctx, "tenant-a", "t-ver-rt", "1.0.0")
		if gotV1After.RuntimeAvailability.IsAvailable {
			t.Fatalf("STD-09: UpdateVersionRuntimeAvailability failed to update v1.0.0")
		}
		gotCat, _ := u.CatalogStore().Get(ctx, "tenant-a", "t-ver-rt")
		if gotCat.LifecycleState != LifecycleStateSuperseded || !gotCat.Supersession.IsSuperseded || len(gotCat.AuditTrail) == 0 {
			t.Fatalf("P1-5: catalog superseded state or audit trail was clobbered: %#v", gotCat)
		}

		// P1-5: Non-tool catalog collision rejected on Put & RegisterVersion, and tool rollback works when mirror fails!
		_, _ = u.CatalogStore().Create(ctx, &Asset{
			ID: "wf-lock", TenantID: "tenant-a", Type: AssetKindWorkflow, Name: "wf-lock",
			LifecycleState: LifecycleStateDraft, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
			Owner: Owner{OwnerID: "o", OwnerName: "O"},
		})
		if err := u.ToolStore().Put(ctx, &ToolDefinition{
			ID: "wf-lock", TenantID: "tenant-a", Name: "wf-lock", Purpose: "p",
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateDraft,
		}); !errors.Is(err, ErrAssetAlreadyExists) {
			t.Fatalf("P1-5: Put non-tool collision must fail ErrAssetAlreadyExists, got %v", err)
		}
		if err := u.ToolStore().RegisterVersion(ctx, &ToolDefinition{
			ID: "wf-lock", TenantID: "tenant-a", Name: "wf-lock", Purpose: "p",
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference,
		}); !errors.Is(err, ErrAssetAlreadyExists) {
			t.Fatalf("P1-5: RegisterVersion non-tool collision must fail ErrAssetAlreadyExists, got %v", err)
		}
		// Force catalog snapshot limit failure during Create -> tool store MUST roll back cleanly (zero divergence)!
		u.catalog.(*FileCatalogStore).maxSnapshotBytes = 32
		if err := u.ToolStore().Create(ctx, &ToolDefinition{
			ID: "t-rollback", TenantID: "tenant-a", Name: "t-rollback", Purpose: "p",
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}, FunctionalState: ToolStateAvailableReference,
		}); !errors.Is(err, ErrStudioSnapshotTooLarge) {
			t.Fatalf("P1-5: expected catalog persist failure, got %v", err)
		}
		if leaked, _ := u.ToolStore().Get(ctx, "tenant-a", "t-rollback"); leaked != nil {
			t.Fatalf("P1-5: failed mirror leaked zombie tool into tool store: %#v", leaked)
		}
		u.catalog.(*FileCatalogStore).maxSnapshotBytes = maxStudioSnapshotBytes

		// P1-3: SharedSearchPort MUST NOT be called when auth/tenant/query validation fails!
		spySearch := &countingSharedSearch{ids: []string{"t-ver-rt"}}
		fac := NewLibraryCatalogFacade(NewCatalogService(u.CatalogStore()), spySearch).WithClock(func() time.Time { return now })
		noPerm := NewAuthContext("np", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
		otherTenant := NewAuthContext("other", "tenant-b", []string{"tenant-b"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		validReader := NewAuthContext("ok-r", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		_, _ = fac.DiscoverLibraryAssets(ctx, noPerm, LibraryCatalogQuery{TenantRef: "tenant-a", Query: "edr"})
		_, _ = fac.DiscoverLibraryAssets(ctx, otherTenant, LibraryCatalogQuery{TenantRef: "tenant-a", Query: "edr"})
		_, _ = fac.DiscoverLibraryAssets(ctx, validReader, LibraryCatalogQuery{TenantRef: "tenant-a", Query: rawTok})
		if spySearch.calls != 0 {
			t.Fatalf("P1-3: SharedSearchPort invoked %d times before auth/query checks!", spySearch.calls)
		}

		// P2-2: Snapshot conflict (latest vs versions) & FileToolCallStore corrupt env/version/invariant/return_origin + ctx.Err()!
		conflictCat := filepath.Join(tmp, "conflict-cat.json")
		_ = os.WriteFile(conflictCat, []byte(`{"schema_version":1,"assets":[{"id":"a1","tenant_id":"t1","type":"skill","name":"n1","version":{"semver":"1.0.0"}}],"versions":[{"id":"a1","tenant_id":"t1","type":"skill","name":"n2-different","version":{"semver":"1.0.0"}}]}`), 0o600)
		if _, err := NewFileCatalogStore(conflictCat); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("P2-2: conflicting catalog latest vs versions must fail closed: %v", err)
		}
		conflictTool := filepath.Join(tmp, "conflict-tool.json")
		_ = os.WriteFile(conflictTool, []byte(`{"schema_version":1,"tools":[{"id":"tl1","tenant_id":"t1","name":"n1","version":{"semver":"1.0.0"}}],"versions":[{"id":"tl1","tenant_id":"t1","name":"n2-diff","version":{"semver":"1.0.0"}}]}`), 0o600)
		if _, err := NewFileToolStore(conflictTool); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("P2-2: conflicting tool latest vs versions must fail closed: %v", err)
		}
		for name, body := range map[string]string{
			"bad-env.json":  `{"schema_version":1,"calls":[{"call_id":"c1","tenant_id":"t1","environment_id":"*","tool_id":"tl1","tool_version":"1.0.0","runtime_source":"rt","return_origin":"/studio/x","state":"ready","version":1}]}`,
			"bad-ver0.json": `{"schema_version":1,"calls":[{"call_id":"c1","tenant_id":"t1","tool_id":"tl1","tool_version":"1.0.0","runtime_source":"rt","return_origin":"/studio/x","state":"ready","version":0}]}`,
			"bad-orig.json": `{"schema_version":1,"calls":[{"call_id":"c1","tenant_id":"t1","tool_id":"tl1","tool_version":"1.0.0","runtime_source":"rt","return_origin":"https://evil.test","state":"ready","version":1}]}`,
			"bad-inv.json":  `{"schema_version":1,"calls":[{"call_id":"c1","tenant_id":"t1","tool_id":"tl1","tool_version":"1.0.0","runtime_source":"rt","return_origin":"/studio/x","state":"ready","version":1,"is_automation_run":true}]}`,
		} {
			p := filepath.Join(tmp, name)
			_ = os.WriteFile(p, []byte(body), 0o600)
			if _, err := NewFileToolCallStore(p); !errors.Is(err, ErrStudioCorruptSnapshot) {
				t.Fatalf("P2-2: corrupt tool call snapshot %s must fail closed: %v", name, err)
			}
		}
		if _, err := u.catalog.Get(canceledCtx, "tenant-a", "t-ver-rt"); !errors.Is(err, context.Canceled) {
			t.Fatalf("P2-2: FileCatalogStore must honor canceled ctx: %v", err)
		}
		if _, err := u.tools.Get(canceledCtx, "tenant-a", "t-ver-rt"); !errors.Is(err, context.Canceled) {
			t.Fatalf("P2-2: FileToolStore must honor canceled ctx: %v", err)
		}
	})

	// -------------------------------------------------------------------------
	// P1-6 & P3-1 (EligibilityService): Expired Govern ExpiresAt, Govern Ref mismatch,
	// fail-closed OPEN-013 when nil, zero/future RuntimeAvailability timestamps,
	// ProviderRefs validation, strict dependency state allowlist, invalid FunctionalState,
	// rejected GovernAuthorityRef logged in EligibilityAuditRecord!
	// -------------------------------------------------------------------------
	t.Run("P1-6_P3-1_EligibilityFailClosedAndAuditProvenance", func(t *testing.T) {
		depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		secretSvc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).WithClock(func() time.Time { return now })
		boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
		ts := NewInMemoryToolStore()
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-c2-unwired", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-c2", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass2Preparation, RiskClassification: RiskClassificationMedium,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-gov", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-gov", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass3Effect, RiskClassification: RiskClassificationHigh,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-zero-exp", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-zero-exp", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now},
		})
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-future-rt", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-future-rt", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(10 * time.Minute), ExpiresAt: now.Add(time.Hour)},
		})
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-bad-state", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-bad-state", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolFunctionalState("bogus-state"),
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})
		_ = ts.Put(ctx, &ToolDefinition{
			ID: "t-prov-unreg", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "t-prov-unreg", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, FunctionalState: ToolStateAvailableReference,
			ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			ProviderRefs:        []ProviderReference{{ProviderID: "prov-missing", ProviderType: "provider"}},
			RuntimeAvailability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		})

		op := NewAuthContext("op", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")
		opSensPol := NewDefaultSensitiveInvocationPolicy()
		opSensPol.AllowOperator("tenant-a", "op")
		// 1. Fail-closed OPEN-013 when s.open013 == nil!
		eligUnwired := NewEligibilityService(ts, boundarySvc).WithClock(func() time.Time { return now }).WithSensitiveInvocationPolicy(opSensPol)
		if r, errEnv := eligUnwired.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: " tenant-a ", EnvironmentID: "env-prod", ToolID: "t-c2-unwired", ToolVersion: "1.0.0"}); errEnv != nil || r.State != EligibilityStateGovernanceRequired || r.RequiredExternalAuthority != "OPEN-013-Class2-Policy" {
			t.Fatalf("P1-6: unwired OPEN-013 must fail closed governance-required: %#v err=%v", r, errEnv)
		}
		// 2. Expired Govern ExpiresAt & mismatched AuthorityRef -> governance-required AND rejected GovernAuthorityRef logged in audit (P3-1)!
		eligExpGov := NewEligibilityService(ts, nil).WithClock(func() time.Time { return now }).
			WithSensitiveInvocationPolicy(opSensPol).
			WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-expired", ExpiresAt: now.Add(-1 * time.Second)}})
		if r, _ := eligExpGov.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-gov", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-expired"}); r.State != EligibilityStateGovernanceRequired {
			t.Fatalf("P1-6: expired Govern ExpiresAt must fail governance-required: %#v", r)
		}
		auds, _ := eligExpGov.ListEligibilityAudit(ctx, op, " tenant-a ", "t-gov")
		if len(auds) == 0 || auds[0].GovernAuthorityRef != "dec-expired" {
			t.Fatalf("P3-1: rejected GovernAuthorityRef must be preserved in audit: %#v", auds)
		}
		eligMismatchGov := NewEligibilityService(ts, nil).WithClock(func() time.Time { return now }).
			WithSensitiveInvocationPolicy(opSensPol).
			WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-other", ExpiresAt: now.Add(time.Hour)}})
		if r, _ := eligMismatchGov.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-gov", ToolVersion: "1.0.0", GovernAuthorityRef: "dec-requested"}); r.State != EligibilityStateGovernanceRequired {
			t.Fatalf("P1-6: mismatched Govern AuthorityRef must fail governance-required: %#v", r)
		}
		// 3. Zero ExpiresAt, future CheckedAt, bogus FunctionalState, unregistered ProviderRefs!
		if r, _ := eligUnwired.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-zero-exp", ToolVersion: "1.0.0"}); r.State != EligibilityStateRuntimeUnavailable {
			t.Fatalf("P1-6: zero runtime ExpiresAt must fail runtime-unavailable: %#v", r)
		}
		if r, _ := eligUnwired.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-future-rt", ToolVersion: "1.0.0"}); r.State != EligibilityStateRuntimeUnavailable {
			t.Fatalf("P1-6: future CheckedAt must fail runtime-unavailable: %#v", r)
		}
		if r, _ := eligUnwired.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-bad-state", ToolVersion: "1.0.0"}); r.State != EligibilityStateIncompatible {
			t.Fatalf("P1-6: invalid FunctionalState must fail incompatible: %#v", r)
		}
		if r, _ := eligUnwired.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-prov-unreg", ToolVersion: "1.0.0"}); r.State != EligibilityStateRuntimeUnavailable {
			t.Fatalf("P1-6: unregistered ProviderRef must fail runtime-unavailable: %#v", r)
		}
	})
}
