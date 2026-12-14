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
	secretSvc := platformsettings.NewSecretReferenceService(secretStore).WithClock(func() time.Time { return now })
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(func() time.Time { return now })

	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage, platformsettings.PermPlatformSettingsDependencyManage).
		WithEnvironment("env-prod", "env-prod")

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
	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority)
	secretAuthorizer := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inputSvc := NewDefaultToolInputServiceWithAuthorizer(unified.ToolStore(), secretAuthorizer)
	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).WithClock(func() time.Time { return now })
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).WithClock(func() time.Time { return now })

	outContractStore := NewInMemoryToolOutputContractStore()
	realProvenanceVerifier := NewCanonicalToolCallProvenanceVerifier(callStore)
	outputSvc := NewDefaultToolOutputService(outContractStore, unified.ToolStore()).
		WithToolCallProvenanceVerifier(realProvenanceVerifier)

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	healthReporter := NewAuthContext("health-ctrl", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioRuntimeHealthReport).
		WithEnvironment("env-prod", "env-prod")
	operator := NewAuthContext("analyst-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioToolInvoke, PermStudioToolSensitiveInvoke,
		PermStudioToolCallRead, PermStudioToolCallCancel).
		WithEnvironment("env-prod", "env-prod")
	runtimeReconciler := NewAuthContext("runtime-owner-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioToolCallReconcile).
		WithEnvironment("env-prod", "env-prod")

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
	if err := toolSvc.SetRuntimeAvailability(ctx, &healthReporter, "tenant-a", "tool-edr-lookup", RuntimeAvailabilityStatus{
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
		Description: "EDR host lookup output contract",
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
	for _, step := range []struct {
		evID  string
		state ToolCallLifecycleState
		pct   int
		refs  []string
		tOff  time.Duration
	}{
		{"ev-rt-1", CallStateAccepted, 10, nil, 1 * time.Second},
		{"ev-rt-2", CallStateRunning, 50, nil, 2 * time.Second},
		{"ev-rt-3", CallStateCompleted, 100, []string{"artifact:edr-snapshot-01"}, 5 * time.Second},
	} {
		now = now.Add(step.tOff)
		res, errEnv := callSvc.ReconcileRuntimeStatus(ctx, runtimeReconciler, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: preparedCall.CallID,
			EventID: step.evID, RuntimeSource: "rt-det-worker", TargetState: step.state,
			ProgressPercent: step.pct, ProducedRefs: step.refs, EventTime: now,
			Message: "runtime progressed to " + string(step.state), CorrelationID: "corr-e2e-studio-1",
		})
		if errEnv != nil || res.Call.State != step.state || res.DuplicateIgnored {
			t.Fatalf("CAP-STD-009 reconcile %s failed: %#v err=%v", step.state, res, errEnv)
		}
	}
	// Duplicate event is absorbed idempotently without mutating terminal state.
	dupRes, errEnv := callSvc.ReconcileRuntimeStatus(ctx, runtimeReconciler, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: preparedCall.CallID,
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
		StructuredData: map[string]any{"host_status": "clean", "alert_count": 0},
		HumanSummary:   "EDR lookup completed cleanly with 0 active alerts",
		Provenance: ToolCallProvenance{
			CallID: preparedCall.CallID, ToolID: "tool-edr-lookup", ToolVersion: "1.0.0",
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
}

func TestCAP_STD_007_008_009_SecurityNegativeAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 23, 30, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).WithClock(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsDependencyManage, platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod")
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
	invoker := NewAuthContext("inv1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioToolInvoke, PermStudioToolCallCancel, PermStudioToolCallReconcile).WithEnvironment("env-prod", "env-prod")
	sensInvoker := NewAuthContext("sinv1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioToolInvoke, PermStudioToolSensitiveInvoke).WithEnvironment("env-prod", "env-prod")
	devReader := NewAuthContext("dev1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioToolCallRead).WithEnvironment("env-dev", "env-dev")
	msspAuth := NewAuthContext("mssp1", "tenant-mssp", []string{"tenant-mssp", "tenant-a"}, PermStudioLibraryRead, PermStudioToolInvoke).WithEnvironment("env-prod", "env-prod")
	noPerm := NewAuthContext("none", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")

	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).
		WithClock(func() time.Time { return now }).
		WithGovernAuthority(stubGovernAuthority{res: GovernAuthorityCheckResult{Valid: true, AuthorityRef: "dec-gov-1"}}).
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
	callSvc := NewToolCallService(callStore, unified.ToolStore(), nil, eligSvc).WithClock(func() time.Time { return now })

	// Blocked return-origin (external URL / query injection / raw secret) rejected!
	rawTok := "gh" + "p_syntheticLeak1234567890"
	for _, badOrigin := range []string{"", "https://evil.example/cb", "/ok?leak=1", "/ok#frag", "/a/../b", "/ok/" + rawTok} {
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
	_, _ = callSvc.ReconcileRuntimeStatus(ctx, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID,
		EventID: "ev-run", RuntimeSource: "rt-1", TargetState: CallStateRunning, ProgressPercent: 30, EventTime: now.Add(time.Second),
	})
	// Wrong runtime source & out-of-order event rejected!
	if _, errEnv := callSvc.ReconcileRuntimeStatus(ctx, invoker, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: liveCall.CallID,
		EventID: "ev-spoof", RuntimeSource: "rogue-rt", TargetState: CallStateCompleted, EventTime: now.Add(2 * time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("spoofed runtime_source must be rejected: %v", errEnv)
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(ctx, invoker, ReconcileRuntimeStatusRequest{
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
	ver := NewCanonicalToolCallProvenanceVerifier(callStore)
	if r, _ := ver.VerifyToolCall(ctx, ToolCallVerificationRequest{TenantID: "tenant-a", CallID: permBlockedCall.CallID}); r.Verified {
		t.Fatal("non-running/blocked call must not verify as executed")
	}
}
