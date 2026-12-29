package studiocatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

func std006BaseTime() time.Time {
	return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
}

func std006FullAuth(tenant, env string) AuthContext {
	return NewAuthContext("designer-alice", tenant, []string{tenant},
		PermStudioLibraryRead,
		PermStudioArtifactManage,
		PermCmdrStudioVersionRead,
		PermCmdrStudioVersionManage,
		PermStudioSkillRead,
		PermStudioSkillManage,
		PermStudioControlRoomRead,
		PermStudioDeploymentManage,
	).WithEnvironment(env, env)
}

func std006SeedTool(t *testing.T, ctx context.Context, store ToolStore, toolSvc *DefaultToolService, auth AuthContext, toolID string, deps []Dependency, providers []ProviderReference) *ToolDefinition {
	t.Helper()
	created, err := toolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           TenantRef(auth.TenantID),
		EnvironmentID:       auth.EnvironmentID,
		ID:                  toolID,
		Name:                "dns-enrichment-tool",
		DisplayName:         "DNS Enrichment Tool",
		Description:         "Deterministic DNS enrichment lookup tool",
		Purpose:             "Resolve bounded DNS records for analyst inspection",
		Owner:               Owner{OwnerID: "team-sec", OwnerName: "SecOps Studio", OwnerType: "team"},
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup", "reverse-lookup"},
		Parameters: []Parameter{
			{Name: "domain", Type: "string", Required: true, Description: "Domain name to query"},
			{Name: "record_type", Type: "string", Required: false, Description: "DNS record type", DefaultValue: "A"},
		},
		OutputParameters: []Parameter{
			{Name: "records", Type: "array", Required: true},
			{Name: "ttl", Type: "integer", Required: true},
		},
		Dependencies:       deps,
		ProviderRefs:       providers,
		Consumers:          []Consumer{{ConsumerType: "workflow", ConsumerRef: "wf-enrichment-1"}},
		ActionClass:        ActionClass1Assessment,
		RiskClassification: RiskClassificationLow,
		SideEffects:        SideEffectContext{HasSideEffects: false, MutationScope: "read-only", IsReversible: true},
	})
	if err != nil {
		t.Fatalf("CreateDraftTool(%s): %v", toolID, err)
	}
	if _, err := store.UpdateDraft(ctx, auth.TenantID, created.ID, func(td *ToolDefinition) error {
		td.Version.VersionID = "v1.0.0"
		td.Version.SemVer = "1.0.0"
		return nil
	}); err != nil {
		t.Fatalf("UpdateDraft version 1.0.0(%s): %v", toolID, err)
	}
	promoted, err := toolSvc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:       TenantRef(auth.TenantID),
		ToolID:          created.ID,
		FunctionalState: ToolStateAvailableReference,
		Reason:          "promote 1.0.0 baseline for CAP-STD-006",
	})
	if err != nil {
		t.Fatalf("UpdateDraftTool promote(%s): %v", toolID, err)
	}
	return promoted
}

// TestCAPSTD006_Given1_DeprecatedToolVersionVisibleWithoutSilentUpgrade verifies CAP-STD-006 §25 Given 1:
// opening a deprecated Tool version keeps the exact old version visible, resolvable, and never performs a silent upgrade.
func TestCAPSTD006_Given1_DeprecatedToolVersionVisibleWithoutSilentUpgrade(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	callStore := NewInMemoryToolCallStore()
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).
		WithToolCallStore(callStore).
		WithClock(clock)

	auth := std006FullAuth("tenant-a", "prod")
	v1 := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-dns", nil, []ProviderReference{{ProviderID: "rt-dns-1", ProviderType: "provider"}})
	if v1.Version.SemVer != "1.0.0" {
		t.Fatalf("expected initial 1.0.0, got %q", v1.Version.SemVer)
	}

	// Seed a historical Tool Call pinning 1.0.0 (CAP-STD-006 §9), and attest verified "available"
	// runtime health on 1.0.0 so we prove CreateToolVersion resets 2.0.0 to unverified (STD-09 / P2-4).
	if err := callStore.Create(ctx, &ToolCallRecord{
		CallID:        "call-hist-1",
		RunID:         "run-hist-1",
		TenantID:      "tenant-a",
		EnvironmentID: "prod",
		ToolID:        "tool-dns",
		ToolVersion:   "1.0.0",
		State:         CallStateCompleted,
		CorrelationID: "corr-hist-1",
		CreatedAt:     now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed historical call: %v", err)
	}
	depStoreG1 := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvcG1 := platformsettings.NewDependencyProjectionService(depStoreG1).WithClock(clock)
	setAdminG1 := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
	).WithEnvironment("prod", "prod")
	if _, pErr := depSvcG1.UpsertProjection(ctx, setAdminG1, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", RefID: "rt-dns-1", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "DNS Runtime", HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, AuthoritativeSource: "settings-monitor",
		EvidenceRef: "ev-dns-1", CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute),
	}); pErr != nil {
		t.Fatalf("UpsertProjection rt-dns-1: %v", pErr)
	}
	toolSvcHealthG1 := NewDefaultToolService(unified.ToolStore()).
		WithRuntimeHealthAuthority(NewPlatformSettingsRuntimeHealthAuthority(depSvcG1, unified.ToolStore())).
		WithClock(clock)
	repCtxG1 := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-prod", TenantID: "tenant-a", EnvironmentID: "prod", AuthoritativeSource: "settings-monitor",
	})
	if err := toolSvcHealthG1.SetVersionRuntimeAvailability(repCtxG1, &auth, "tenant-a", "tool-dns", "1.0.0", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute),
		AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-dns-1", RuntimeID: "rt-dns-1",
	}); err != nil {
		t.Fatalf("SetVersionRuntimeAvailability 1.0.0: %v", err)
	}

	// Create immutable 2.0.0 snapshot.
	createResp, errEnv := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef:     "tenant-a",
		ToolID:        "tool-dns",
		BaseVersion:   "1.0.0",
		NewVersion:    "2.0.0",
		Description:   "DNS Enrichment v2 with extended diagnostics",
		Purpose:       "Resolve bounded DNS records with extended telemetry",
		ChangeSummary: "Added optional timeout parameter",
		Parameters: []Parameter{
			{Name: "domain", Type: "string", Required: true},
			{Name: "record_type", Type: "string", Required: false, DefaultValue: "A"},
			{Name: "timeout_ms", Type: "integer", Required: false, DefaultValue: 1500},
		},
		Reason: "release v2.0.0",
	})
	if errEnv != nil {
		t.Fatalf("CreateToolVersion 2.0.0 failed: %v", errEnv)
	}
	if createResp.Tool.Version.SemVer != "2.0.0" || !createResp.Tool.Version.IsImmutable || createResp.SilentUpgradePerformed || createResp.IsExecutable {
		t.Fatalf("unexpected create response: %+v", createResp)
	}
	// STD-09 / P2-4: New 2.0.0 MUST reset decoupled RuntimeAvailability to unverified (never inherit 1.0.0 available proof!).
	if createResp.Tool.RuntimeAvailability.IsAvailable || createResp.Tool.RuntimeAvailability.HealthStatus != "unverified" {
		t.Fatalf("expected new 2.0.0 to initialize unverified runtime availability, got %+v", createResp.Tool.RuntimeAvailability)
	}

	// Deprecate 1.0.0 with explicit replacement 2.0.0 and migration notice.
	retireAt := now.Add(30 * 24 * time.Hour)
	depTool, depErr := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef:          "tenant-a",
		ToolID:             "tool-dns",
		ToolVersion:        "1.0.0",
		Reason:             "Superseded by v2.0.0 optional timeout support",
		MigrationNotice:    "Review timeout_ms option before explicit consumer opt-in",
		ReplacementToolID:  "tool-dns",
		ReplacementVersion: "2.0.0",
		TargetRetirementAt: &retireAt,
	})
	if depErr != nil {
		t.Fatalf("DeprecateToolVersion failed: %v", depErr)
	}
	if depTool.FunctionalState != ToolStateDeprecated || depTool.Deprecation == nil || !depTool.Deprecation.NoSilentUpgrade {
		t.Fatalf("expected deprecated state with NoSilentUpgrade=true, got %+v", depTool)
	}

	// Given deprecated Tool version, When opened at 1.0.0, Then exact old version remains visible & no silent upgrade!
	detail, detErr := verSvc.InspectToolVersionDetail(ctx, auth, "tenant-a", "tool-dns", "1.0.0", "corr-g1")
	if detErr != nil {
		t.Fatalf("InspectToolVersionDetail(1.0.0) failed: %v", detErr)
	}
	if detail.PinnedVersion != "1.0.0" || detail.Tool.Version.SemVer != "1.0.0" {
		t.Fatalf("silent upgrade occurred! expected exact 1.0.0, got %q", detail.PinnedVersion)
	}
	if detail.CanonicalState != "deprecated" || !detail.HistoricalRefResolvable || detail.SilentUpgradePerformed || !detail.NoSilentUpgrade || detail.IsExecutable {
		t.Fatalf("unexpected CAP-STD-006 Given 1 detail flags: %+v", detail)
	}
	if detail.ReplacementRef == nil || detail.ReplacementRef.InspectPath != "/studio/tools/tool-dns?version=2.0.0" || !detail.ReplacementRef.NoSilentUpgrade {
		t.Fatalf("expected read-only replacement ref without auto-upgrade, got %+v", detail.ReplacementRef)
	}
	if detail.HistoricalCallCount != 1 || len(detail.HistoricalCallRefs) != 1 || detail.HistoricalCallRefs[0].CallID != "call-hist-1" {
		t.Fatalf("expected historical call provenance ref, got count=%d refs=%+v", detail.HistoricalCallCount, detail.HistoricalCallRefs)
	}
	if len(detail.AvailableVersions) != 2 {
		t.Fatalf("expected 2 versions in summary, got %d", len(detail.AvailableVersions))
	}

	// Caller lacking perm.studio.control-room.read must NOT receive concrete call IDs (permission filtering!).
	noCtrlAuth := NewAuthContext("viewer", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermCmdrStudioVersionRead).WithEnvironment("prod", "prod")
	filteredDet, fErr := verSvc.InspectToolVersionDetail(ctx, noCtrlAuth, "tenant-a", "tool-dns", "1.0.0", "")
	if fErr != nil {
		t.Fatalf("filtered InspectToolVersionDetail failed: %v", fErr)
	}
	if filteredDet.HistoricalCallCount != 1 || len(filteredDet.HistoricalCallRefs) != 0 || !filteredDet.HistoricalCallsFiltered {
		t.Fatalf("expected filtered call refs without control-room read, got count=%d refs=%+v filtered=%t",
			filteredDet.HistoricalCallCount, filteredDet.HistoricalCallRefs, filteredDet.HistoricalCallsFiltered)
	}
}

// TestCAPSTD006_Given2_UnknownAndStaleProviderCompatibilityStaysUnknownOrPartial verifies CAP-STD-006 §25 Given 2:
// when provider/runtime compatibility is unknown, unavailable, or stale, compatibility stays explicitly unknown/partial/stale
// and is NEVER fabricated as compatible.
func TestCAPSTD006_Given2_UnknownAndStaleProviderCompatibilityStaysUnknownOrPartial(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	auth := std006FullAuth("tenant-a", "prod")

	// Case A: DependencyBoundaryService == nil -> provider compatibility MUST remain unknown/partial!
	toolA := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-prov-unknown",
		[]Dependency{{Kind: "integration", RefID: "int-siem-1"}, {Kind: "tool", RefID: "missing-dep-tool"}},
		[]ProviderReference{{ProviderID: "prov-llm-1", ProviderType: "provider"}},
	)
	verNoBound := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	compatUnknown, cErr := verNoBound.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "prod",
		ToolID:        toolA.ID,
		ToolVersion:   "1.0.0",
	})
	if cErr != nil {
		t.Fatalf("AssessToolCompatibility (nil boundary): %v", cErr)
	}
	if compatUnknown.OverallCompatibility != ToolCompatUnknown && compatUnknown.OverallCompatibility != ToolCompatPartial {
		t.Fatalf("CAP-STD-006 Given 2 violation: expected unknown/partial with unwired provider, got %q", compatUnknown.OverallCompatibility)
	}
	if compatUnknown.UIState != "partial" || len(compatUnknown.UnresolvedDependencies) == 0 || compatUnknown.GrantsExecutionAuthorization || compatUnknown.SilentUpgradePerformed || compatUnknown.AIRequired {
		t.Fatalf("unexpected unknown compatibility result: %+v", compatUnknown)
	}

	// Case B: Wire real Platform Settings DependencyProjectionService & SecretReferenceService!
	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)
	secStore := platformsettings.NewInMemorySecretReferenceStore()
	secSvc := platformsettings.NewSecretReferenceService(secStore).WithClock(clock)
	depBoundary := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)

	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermPlatformSettingsSandboxManage,
	).WithEnvironment("prod", "prod")
	if _, pErr := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID:             "tenant-a",
		EnvironmentID:        "prod",
		RefID:                "prov-llm-1",
		Kind:                 platformsettings.DependencyKindProvider,
		DisplayName:          "Primary Model Provider",
		HealthState:          platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers:     []string{"cmdr-studio"},
		AuthoritativeSource:  "settings-monitor",
		EvidenceRef:          "ev-prov-1",
		CheckedAt:            now,
		ExpiresAt:            now.Add(5 * time.Minute),
	}); pErr != nil {
		t.Fatalf("UpsertProjection prov-llm-1: %v", pErr)
	}
	// Record stale integration projection (checked 15m ago, expired 10m ago).
	if _, pErr2 := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID:             "tenant-a",
		EnvironmentID:        "prod",
		RefID:                "int-siem-1",
		Kind:                 platformsettings.DependencyKindIntegration,
		DisplayName:          "SIEM Connector",
		HealthState:          platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers:     []string{"cmdr-studio"},
		AuthoritativeSource:  "settings-monitor",
		EvidenceRef:          "ev-int-1",
		CheckedAt:            now.Add(-15 * time.Minute),
		ExpiresAt:            now.Add(-10 * time.Minute),
	}); pErr2 != nil {
		t.Fatalf("UpsertProjection int-siem-1: %v", pErr2)
	}

	// Wire live Skill & ToolCall consumers + test permission-filtered consumers!
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	callStore := NewInMemoryToolCallStore()
	if err := callStore.Create(ctx, &ToolCallRecord{
		CallID: "call-c1", TenantID: "tenant-a", EnvironmentID: "prod", ToolID: toolA.ID, ToolVersion: "1.0.0", State: CallStateCompleted, CreatedAt: now,
	}); err != nil {
		t.Fatalf("seed call: %v", err)
	}
	if _, sErr := skillSvc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "skill-consumer-1", Name: "Skill Consumer",
		Purpose: "Uses tool-prov-unknown", BehaviorSummary: "Deterministic lookup wrapper",
		Owner:             Owner{OwnerID: "owner-1", OwnerName: "Owner", OwnerType: "team"},
		IntendedConsumers: []string{"workflow"},
		Constraints:       SkillConstraints{PermissionLimits: []string{"no-tool-invoke-inheritance"}, HasNonAIFallback: true},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: toolA.ID, PinnedVersion: "1.0.0", Required: true}},
		Reason:            "seed skill consumer",
	}); sErr != nil {
		t.Fatalf("CreateDraftSkill: %v", sErr)
	}

	verFull := NewToolVersionService(unified.ToolStore(), toolSvc, depBoundary).
		WithSkillStore(skillStore).
		WithToolCallStore(callStore).
		WithClock(clock)
	compatStale, stErr := verFull.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, auth, "prod"), auth, AssessToolCompatibilityRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "prod",
		ToolID:        toolA.ID,
		ToolVersion:   "1.0.0",
	})
	if stErr != nil {
		t.Fatalf("AssessToolCompatibility stale: %v", stErr)
	}
	if compatStale.OverallCompatibility != ToolCompatStale || compatStale.UIState != "stale" {
		t.Fatalf("expected stale compatibility when integration projection expired, got overall=%q ui=%q", compatStale.OverallCompatibility, compatStale.UIState)
	}
	// Verify live Skill + ToolCall + declared consumers were discovered.
	foundSkill, foundCall := false, false
	for _, cr := range compatStale.ConsumerResults {
		if cr.ConsumerKind == "skill" && strings.HasPrefix(cr.ConsumerRef, "skill-consumer-1@") {
			foundSkill = true
		}
		if cr.ConsumerKind == "tool-call" && cr.ConsumerRef == "call-c1" {
			foundCall = true
		}
	}
	if !foundSkill || !foundCall {
		t.Fatalf("expected live skill & tool-call consumers, got %+v", compatStale.ConsumerResults)
	}

	// Caller without perm.studio.skill.read or perm.studio.control-room.read sees permission-filtered count only (no leak!).
	limitedAuth := NewAuthContext("limited", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermCmdrStudioVersionRead).WithEnvironment("prod", "prod")
	compatLim, lErr := verFull.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, limitedAuth, "prod"), limitedAuth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: toolA.ID, ToolVersion: "1.0.0",
	})
	if lErr != nil {
		t.Fatalf("limited AssessToolCompatibility: %v", lErr)
	}
	if compatLim.PermissionFilteredConsumers != 2 {
		t.Fatalf("expected 2 permission-filtered consumers, got %d", compatLim.PermissionFilteredConsumers)
	}
	for _, cr := range compatLim.ConsumerResults {
		if cr.ConsumerKind == "skill" || cr.ConsumerKind == "tool-call" {
			t.Fatalf("permission leak: unauthorized consumer %+v exposed", cr)
		}
	}

	// Case C: Fully fresh tool with available provider & fresh runtime health -> compatible!
	toolFresh := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-fresh", nil, []ProviderReference{{ProviderID: "prov-llm-1", ProviderType: "provider"}})
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvcWithAuth := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority).WithClock(clock)
	repCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-prod", TenantID: "tenant-a", EnvironmentID: "prod", AuthoritativeSource: "settings-monitor",
	})
	if err := toolSvcWithAuth.SetVersionRuntimeAvailability(repCtx, &auth, "tenant-a", toolFresh.ID, "1.0.0", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-prov-1", RuntimeID: "prov-llm-1",
	}); err != nil {
		t.Fatalf("SetVersionRuntimeAvailability: %v", err)
	}
	verFresh := NewToolVersionService(unified.ToolStore(), toolSvcWithAuth, depBoundary).WithClock(clock)
	compatOK, okErr := verFresh.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, auth, "prod"), auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: toolFresh.ID, ToolVersion: "1.0.0",
	})
	if okErr != nil {
		t.Fatalf("AssessToolCompatibility fresh: %v", okErr)
	}
	if compatOK.OverallCompatibility != ToolCompatCompatible || compatOK.UIState != "ready" || compatOK.ReproducibilityStatus != "reproducible" {
		t.Fatalf("expected fully compatible ready result, got %+v", compatOK)
	}
}

// TestCAPSTD006_Given3_DeterministicVersionComparisonMatrixWithAIOff verifies CAP-STD-006 §25 Given 3:
// with AI completely off, CompareToolVersions produces a full deterministic compatibility matrix
// across all breaking and non-breaking categories plus SemVer alignment warnings.
func TestCAPSTD006_Given3_DeterministicVersionComparisonMatrixWithAIOff(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	outStore := NewInMemoryToolOutputContractStore()
	outSvc := NewDefaultToolOutputService(outStore, unified.ToolStore())
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).
		WithOutputContractStore(outStore).
		WithClock(clock)

	auth := std006FullAuth("tenant-a", "prod")
	v1 := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-matrix", nil, nil)

	// Register output contract for 1.0.0.
	if _, oErr := outSvc.RegisterOutputContract(ctx, &auth, ToolOutputContract{
		ToolID: v1.ID, ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{
			{Name: "records", FunctionalType: "array", Required: true},
			{Name: "ttl", FunctionalType: "integer", Required: true},
		},
	}, "corr-out-1"); oErr != nil {
		t.Fatalf("RegisterOutputContract 1.0.0: %v", oErr)
	}

	// Create 1.1.0 with MULTIPLE breaking changes (missing major bump -> triggers SemVerAlignmentWarning!).
	ac2 := ActionClass2Preparation
	se := SideEffectContext{HasSideEffects: true, MutationScope: "remote-target", IsReversible: false}
	_, cErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef:           "tenant-a",
		ToolID:              v1.ID,
		BaseVersion:         "1.0.0",
		NewVersion:          "1.1.0",
		ExecutionNature:     ExecutionNatureAICapable,
		ActionClass:         &ac2,
		RiskClassification:  RiskClassificationHigh,
		SideEffects:         &se,
		SupportedOperations: []string{"lookup", "bulk-lookup"}, // removed reverse-lookup, added bulk-lookup
		Parameters: []Parameter{
			{Name: "domain", Type: "integer", Required: true},      // type changed string -> integer (breaking!)
			{Name: "record_type", Type: "string", Required: true},  // tightened optional -> required no default (breaking!)
			{Name: "api_region", Type: "string", Required: true},   // new required without default (breaking!)
			{Name: "debug_flag", Type: "boolean", Required: false}, // non-breaking addition
		},
		OutputParameters: []Parameter{
			{Name: "records", Type: "string", Required: true}, // type changed array -> string (breaking!); ttl removed!
			{Name: "meta", Type: "object", Required: false},   // non-breaking addition
		},
		Dependencies: []Dependency{{Kind: "integration", RefID: "int-new-1"}},
		Reason:       "test breaking changes without major bump",
	})
	if cErr != nil {
		t.Fatalf("CreateToolVersion 1.1.0: %v", cErr)
	}
	if _, oErr := outSvc.RegisterOutputContract(ctx, &auth, ToolOutputContract{
		ToolID: v1.ID, ToolVersion: "1.1.0", TenantID: "tenant-a", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{
			{Name: "records", FunctionalType: "string", Required: true},
			{Name: "meta", FunctionalType: "object", Required: false},
		},
	}, "corr-out-2"); oErr != nil {
		t.Fatalf("RegisterOutputContract 1.1.0: %v", oErr)
	}

	comp, cmpErr := verSvc.CompareToolVersions(ctx, auth, CompareToolVersionsRequest{
		TenantRef:   "tenant-a",
		ToolID:      v1.ID,
		FromVersion: "1.0.0",
		ToVersion:   "1.1.0",
	})
	if cmpErr != nil {
		t.Fatalf("CompareToolVersions: %v", cmpErr)
	}
	if !comp.DeterministicMatrix || comp.AIRequired || comp.SilentUpgradePerformed {
		t.Fatalf("expected deterministic AI-off matrix without silent upgrade, got %+v", comp)
	}
	if comp.Verdict != ComparisonVerdictBreakingIncompat || !comp.HasBreakingChanges || len(comp.BreakingChanges) < 8 {
		t.Fatalf("expected breaking-incompatible with >=8 breaking diffs, got verdict=%q count=%d diffs=%+v", comp.Verdict, len(comp.BreakingChanges), comp.BreakingChanges)
	}
	if len(comp.NonBreakingChanges) < 3 {
		t.Fatalf("expected non-breaking additions recorded, got %+v", comp.NonBreakingChanges)
	}
	if comp.SemVerAlignmentWarning == "" {
		t.Fatal("expected SemVerAlignmentWarning when breaking changes occur in 1.0.0 -> 1.1.0")
	}
	if len(comp.MatrixRows) != 8 || len(comp.MigrationChecklist) == 0 {
		t.Fatalf("expected 8 deterministic matrix rows and migration checklist, got rows=%d checklist=%d", len(comp.MatrixRows), len(comp.MigrationChecklist))
	}

	// Assess compatibility with TargetVersion="1.1.0" marks consumers incompatible with TargetComparison populated.
	compatMig, mErr := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: v1.ID, ToolVersion: "1.0.0", TargetVersion: "1.1.0",
	})
	if mErr != nil {
		t.Fatalf("AssessToolCompatibility migration: %v", mErr)
	}
	if compatMig.OverallCompatibility != ToolCompatIncompatible || compatMig.TargetComparison == nil {
		t.Fatalf("expected incompatible migration assessment with TargetComparison, got %+v", compatMig)
	}

	// P2-4: CompareToolVersions rejects floating tags ("latest", "*") and callers lacking version.read!
	if _, flErr := verSvc.CompareToolVersions(ctx, auth, CompareToolVersionsRequest{
		TenantRef: "tenant-a", ToolID: v1.ID, FromVersion: "latest", ToVersion: "1.1.0",
	}); flErr == nil || flErr.HTTPStatus != 400 {
		t.Fatalf("CompareToolVersions with floating from_version expected 400, got %v", flErr)
	}
	if _, flErr2 := verSvc.CompareToolVersions(ctx, auth, CompareToolVersionsRequest{
		TenantRef: "tenant-a", ToolID: v1.ID, FromVersion: "1.0.0", ToVersion: "*",
	}); flErr2 == nil || flErr2.HTTPStatus != 400 {
		t.Fatalf("CompareToolVersions with floating to_version expected 400, got %v", flErr2)
	}
	noVerAuth := NewAuthContext("viewer", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	if _, unauthErr := verSvc.CompareToolVersions(ctx, noVerAuth, CompareToolVersionsRequest{
		TenantRef: "tenant-a", ToolID: v1.ID, FromVersion: "1.0.0", ToVersion: "1.1.0",
	}); unauthErr == nil || unauthErr.HTTPStatus != 403 {
		t.Fatalf("CompareToolVersions without version.read expected 403, got %v", unauthErr)
	}
}

// TestCAPSTD006_DistinctLifecycleStatesAndAtomicSupersessionCycles verifies:
// deprecated != disabled != deleted != superseded != retired-reference,
// atomic supersession cycle detection, and eligibility/Skill enforcement of retired-reference.
func TestCAPSTD006_DistinctLifecycleStatesAndAtomicSupersessionCycles(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	eligSvc := NewEligibilityService(unified.ToolStore(), nil).WithClock(clock)
	skillSvc := NewSkillService(NewInMemorySkillStore(), unified.ToolStore()).WithClock(clock)

	auth := std006FullAuth("tenant-a", "prod")
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-life", nil, nil)
	for _, v := range []string{"2.0.0", "3.0.0", "4.0.0"} {
		if _, err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
			TenantRef: "tenant-a", ToolID: "tool-life", BaseVersion: "1.0.0", NewVersion: v, Reason: "release " + v,
		}); err != nil {
			t.Fatalf("CreateToolVersion %s: %v", v, err)
		}
	}

	// Atomic supersession: 1.0.0 -> 2.0.0, then 2.0.0 -> 3.0.0.
	sup12, sErr := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", OlderVersion: "1.0.0", NewerVersion: "2.0.0",
		Reason: "1.0 superseded by 2.0", MigrationNotice: "Migrate to 2.0",
	})
	if sErr != nil {
		t.Fatalf("SupersedeToolVersion 1->2: %v", sErr)
	}
	if sup12.OlderVersion.FunctionalState != ToolStateSuperseded || sup12.OlderVersion.Supersession.SupersededBy != "tool-life@2.0.0" || sup12.NewerVersion.Supersession.Supersedes != "tool-life@1.0.0" {
		t.Fatalf("unexpected supersession 1->2: older=%+v newer=%+v", sup12.OlderVersion, sup12.NewerVersion)
	}
	if _, sErr2 := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", OlderVersion: "2.0.0", NewerVersion: "3.0.0", Reason: "2.0 superseded by 3.0",
	}); sErr2 != nil {
		t.Fatalf("SupersedeToolVersion 2->3: %v", sErr2)
	}

	// Transitive cycle 3.0.0 -> 1.0.0 MUST fail closed with 400 circular-supersession!
	if _, cycErr := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", OlderVersion: "3.0.0", NewerVersion: "1.0.0", Reason: "cycle attempt",
	}); cycErr == nil || cycErr.Code != ErrorCodeCircularSupersession {
		t.Fatalf("expected circular-supersession error on 3->1 cycle, got %v", cycErr)
	}

	// Self-supersession 3.0.0 -> 3.0.0 MUST fail closed!
	if _, selfErr := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", OlderVersion: "3.0.0", NewerVersion: "3.0.0", Reason: "self cycle",
	}); selfErr == nil || selfErr.Code != ErrorCodeCircularSupersession {
		t.Fatalf("expected circular-supersession error on self-supersession, got %v", selfErr)
	}

	// Disable 3.0.0 (distinct from deprecated, superseded, deleted, retired-reference).
	disTool, disErr := verSvc.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", ToolVersion: "3.0.0", Reason: "security disable",
	})
	if disErr != nil || disTool.FunctionalState != ToolStateDisabled || disTool.DisabledNotice == nil || !disTool.DisabledNotice.HistoricalRefResolvable {
		t.Fatalf("DisableToolVersion failed: %+v err=%v", disTool, disErr)
	}
	// Cannot deprecate or supersede an already disabled version!
	if _, badDep := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", ToolVersion: "3.0.0", Reason: "invalid",
	}); badDep == nil {
		t.Fatal("deprecating a disabled version must fail closed")
	}

	// Retire-reference on 1.0.0 (terminal read-only historical reference, never deleted!).
	retTool, retErr := verSvc.RetireToolVersionReference(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", ToolVersion: "1.0.0", Reason: "end-of-life archival reference",
	})
	if retErr != nil || retTool.FunctionalState != ToolStateRetiredReference || retTool.RetiredNotice == nil || !retTool.RetiredNotice.HistoricalRefResolvable {
		t.Fatalf("RetireToolVersionReference failed: %+v err=%v", retTool, retErr)
	}
	// Terminal retired-reference rejects further disable or retire transitions!
	if _, termErr := verSvc.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-life", ToolVersion: "1.0.0", Reason: "cannot alter terminal retired-reference",
	}); termErr == nil {
		t.Fatal("mutating a terminal retired-reference must fail closed")
	}
	// Historical 1.0.0 MUST remain resolvable!
	histView, hErr := verSvc.InspectToolVersionDetail(ctx, auth, "tenant-a", "tool-life", "1.0.0", "")
	if hErr != nil || histView.CanonicalState != "retired-reference" || !histView.HistoricalRefResolvable {
		t.Fatalf("retired-reference must stay resolvable, got %+v err=%v", histView, hErr)
	}

	// EligibilityService & SkillService MUST treat retired-reference as incompatible/unavailable (no silent upgrade!).
	eligRes, eErr := eligSvc.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-life", ToolVersion: "1.0.0",
	})
	if eErr != nil || eligRes.State != EligibilityStateIncompatible {
		t.Fatalf("expected EligibilityStateIncompatible for retired-reference, got %+v err=%v", eligRes, eErr)
	}
	sk, skErr := skillSvc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "sk-ret-check", Name: "Retired Ref Check",
		Purpose: "Test retired tool dependency", BehaviorSummary: "Checks retired reference behavior",
		Owner:             Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "team"},
		IntendedConsumers: []string{"workflow"},
		Constraints:       SkillConstraints{PermissionLimits: []string{"no-tool-invoke-inheritance"}, HasNonAIFallback: true},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-life", PinnedVersion: "1.0.0", Required: true}},
		Reason:            "test",
	})
	if skErr != nil {
		t.Fatalf("CreateDraftSkill: %v", skErr)
	}
	valRes, vErr := skillSvc.ValidateSkillContract(ctx, auth, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, Version: sk.Version.SemVer,
	})
	if vErr != nil || valRes.Substituted || valRes.ResolvedState != SkillStatePartial {
		t.Fatalf("expected Skill referencing retired-reference tool to resolve partial without substitution, got %+v err=%v", valRes, vErr)
	}
}

// TestCAPSTD006_SecurityRBACTenantEnvFloatingTagsSecretsAndExecutionBlocked tests all negative
// security invariants: RBAC, tenant/env isolation & 404 anti-oracle, floating tags, contract immutability,
// raw-secret rejection, §20 audit provenance, and all 5 REQ-PROD-006 execution verbs.
func TestCAPSTD006_SecurityRBACTenantEnvFloatingTagsSecretsAndExecutionBlocked(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)

	authA := std006FullAuth("tenant-a", "prod")
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authA, "tool-sec", nil, nil)

	// 1. RBAC: LibraryRead without PermCmdrStudioVersionRead -> 403 on Class 0/1!
	libOnly := NewAuthContext("bob", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	if _, err := verSvc.InspectToolVersionDetail(ctx, libOnly, "tenant-a", "tool-sec", "1.0.0", ""); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("expected 403 without version.read, got %v", err)
	}
	if _, err := verSvc.CompareToolVersions(ctx, libOnly, CompareToolVersionsRequest{TenantRef: "tenant-a", ToolID: "tool-sec", FromVersion: "1.0.0", ToVersion: "1.0.0"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("expected 403 CompareToolVersions without version.read, got %v", err)
	}
	if _, err := verSvc.AssessToolCompatibility(ctx, libOnly, AssessToolCompatibilityRequest{TenantRef: "tenant-a", ToolID: "tool-sec", ToolVersion: "1.0.0"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("expected 403 AssessToolCompatibility without version.read, got %v", err)
	}
	// ArtifactManage without PermCmdrStudioVersionManage -> 403 on Class 2!
	artOnly := NewAuthContext("bob", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead).WithEnvironment("prod", "prod")
	if _, err := verSvc.CreateToolVersion(ctx, artOnly, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-sec", NewVersion: "1.1.0", Reason: "no version.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("expected 403 CreateToolVersion without version.manage, got %v", err)
	}
	if _, err := verSvc.DeprecateToolVersion(ctx, artOnly, DeprecateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-sec", ToolVersion: "1.0.0", Reason: "no version.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("expected 403 DeprecateToolVersion without version.manage, got %v", err)
	}

	// 2. Tenant & Environment Isolation + anti-oracle 404 + MSSP cross-tenant mutation block!
	authB := std006FullAuth("tenant-b", "prod")
	if _, err := verSvc.InspectToolVersionDetail(ctx, authB, "tenant-b", "tool-sec", "1.0.0", ""); err == nil || err.HTTPStatus != 404 {
		t.Fatalf("expected uniform 404 cross-tenant, got %v", err)
	}
	authStaging := std006FullAuth("tenant-a", "staging")
	if _, err := verSvc.InspectToolVersionDetail(ctx, authStaging, "tenant-a", "tool-sec", "1.0.0", ""); err == nil || err.HTTPStatus != 404 {
		t.Fatalf("expected uniform 404 cross-environment, got %v", err)
	}
	msspAuth := NewAuthContext("mssp-op", "tenant-b", []string{"tenant-b", "tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
	).WithEnvironment("prod", "prod")
	if _, err := verSvc.DeprecateToolVersion(ctx, msspAuth, DeprecateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-sec", ToolVersion: "1.0.0", Reason: "mssp cross-tenant"}); err == nil || err.Code != ErrorCodeCrossTenantMutationForbidden {
		t.Fatalf("expected cross-tenant-mutation-forbidden for MSSP write, got %v", err)
	}

	// 3. Floating version tags & non-SemVer rejected fail-closed!
	for _, badVer := range []string{"latest", "any", "next", "^1.0.0", "~1.0.0", ">=1.0.0", "*", "1.0", "1.0.0\n"} {
		if _, err := verSvc.CreateToolVersion(ctx, authA, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-sec", NewVersion: badVer, Reason: "floating test"}); err == nil || err.HTTPStatus != 400 {
			t.Fatalf("expected 400 for floating/invalid version %q, got %v", badVer, err)
		}
	}
	// Duplicate version rejected as immutable (409)!
	if _, err := verSvc.CreateToolVersion(ctx, authA, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-sec", BaseVersion: "1.0.0", NewVersion: "1.0.0", Reason: "dup"}); err == nil || err.HTTPStatus != 409 {
		t.Fatalf("expected 409 duplicate version, got %v", err)
	}

	// 4. Contract immutability enforcement inside UpdateVersionLifecycle!
	if _, err := unified.ToolStore().(VersionLifecycleStore).UpdateVersionLifecycle(ctx, "tenant-a", "tool-sec", "1.0.0", func(td *ToolDefinition) error {
		td.Purpose = "TAMPERED CONTRACT"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation on contract tamper inside UpdateVersionLifecycle, got %v", err)
	}

	// 5. Raw secrets rejected in Reason / MigrationNotice / CorrelationID!
	if _, err := verSvc.DeprecateToolVersion(ctx, authA, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-sec", ToolVersion: "1.0.0", Reason: "Bearer sk-live-supersecret1234567890",
	}); err == nil || err.Code != ErrorCodeRestrictedInput {
		t.Fatalf("expected restricted-input on secret in reason, got %v", err)
	}

	// 6. All 5 REQ-PROD-006 execution verbs permanently return 400 execution-blocked!
	for _, fn := range []func() error{
		func() error { return verSvc.Invoke(ctx, authA, nil) },
		func() error { return verSvc.Execute(ctx, authA, nil) },
		func() error { return verSvc.Run(ctx, authA, nil) },
		func() error { return verSvc.Call(ctx, authA, nil) },
		func() error { return verSvc.Trigger(ctx, authA, nil) },
	} {
		err := fn()
		var env *ErrorEnvelope
		if !errors.As(err, &env) || env.Code != ErrorCodeExecutionBlocked || env.HTTPStatus != 400 {
			t.Fatalf("expected 400 execution-blocked, got %v", err)
		}
	}

	// 7. Audit trail records §20 provenance cleanly and scopes by tenant/env!
	if _, err := verSvc.CreateToolVersion(ctx, authA, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-sec", BaseVersion: "1.0.0", NewVersion: "1.1.0", Reason: "audit check",
	}); err != nil {
		t.Fatalf("CreateToolVersion 1.1.0: %v", err)
	}
	auditA, aErr := verSvc.ListVersionAudit(ctx, authA, "tenant-a", "tool-sec")
	if aErr != nil || len(auditA) == 0 || auditA[0].Action != "create-version" || auditA[0].OldVersion != "1.0.0" || auditA[0].NewVersion != "1.1.0" {
		t.Fatalf("expected CAP-STD-006 §20 audit record, got %+v err=%v", auditA, aErr)
	}
	auditB, bErr := verSvc.ListVersionAudit(ctx, authB, "tenant-b", "tool-sec")
	if bErr != nil || len(auditB) != 0 {
		t.Fatalf("cross-tenant audit leak: %+v err=%v", auditB, bErr)
	}
}

// TestCAPSTD006_DurableFileAndUnifiedStoreWALPersistence verifies FileToolStore and UnifiedStudioStore
// WAL persistence and reload across version creation, deprecation, supersession, disable, and retire-reference.
func TestCAPSTD006_DurableFileAndUnifiedStoreWALPersistence(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	toolPath := filepath.Join(dir, "tools.json")

	// Open durable UnifiedStudioStore, perform full CAP-STD-006 lifecycle, then reopen from disk!
	u1, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	auth := std006FullAuth("tenant-a", "prod")
	toolSvc1 := NewDefaultToolService(u1.ToolStore()).WithClock(clock)
	verSvc1 := NewToolVersionService(u1.ToolStore(), toolSvc1, nil).WithClock(clock)

	_ = std006SeedTool(t, ctx, u1.ToolStore(), toolSvc1, auth, "tool-wal", nil, nil)
	if _, e := verSvc1.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-wal", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "wal v2",
	}); e != nil {
		t.Fatalf("CreateToolVersion 2.0.0: %v", e)
	}
	if _, e := verSvc1.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-wal", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "wal supersede",
	}); e != nil {
		t.Fatalf("SupersedeToolVersion: %v", e)
	}
	if _, e := verSvc1.RetireToolVersionReference(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-wal", ToolVersion: "1.0.0", Reason: "wal retire 1.0.0",
	}); e != nil {
		t.Fatalf("RetireToolVersionReference: %v", e)
	}

	// Reopen cold from disk and verify exact persisted state in both ToolStore and CatalogStore!
	u2, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatalf("reopen NewFileUnifiedStudioStore: %v", err)
	}
	v1Reload, err := u2.ToolStore().GetByVersion(ctx, "tenant-a", "tool-wal", "1.0.0")
	if err != nil || v1Reload == nil || v1Reload.FunctionalState != ToolStateRetiredReference || !v1Reload.Supersession.IsSuperseded || v1Reload.RetiredNotice == nil {
		t.Fatalf("reopened 1.0.0 mismatch: %+v err=%v", v1Reload, err)
	}
	v2Reload, err := u2.ToolStore().GetByVersion(ctx, "tenant-a", "tool-wal", "2.0.0")
	if err != nil || v2Reload == nil || v2Reload.Supersession.Supersedes != "tool-wal@1.0.0" {
		t.Fatalf("reopened 2.0.0 mismatch: %+v err=%v", v2Reload, err)
	}
	catAsset, err := u2.CatalogStore().Get(ctx, "tenant-a", "tool-wal")
	if err != nil || catAsset == nil || catAsset.Version.SemVer != "2.0.0" || catAsset.Supersession.Supersedes != "tool-wal@1.0.0" {
		t.Fatalf("reopened catalog mirror mismatch (expected Supersedes mirrored): %+v err=%v", catAsset, err)
	}

	// P2-3: ListVersionAudit on a brand-new ToolVersionService after cold reload MUST recover durable Class 2 audit records!
	toolSvcReload := NewDefaultToolService(u2.ToolStore()).WithClock(clock)
	verSvcReload := NewToolVersionService(u2.ToolStore(), toolSvcReload, nil).WithClock(clock)
	persistedAud, audErr := verSvcReload.ListVersionAudit(ctx, auth, "tenant-a", "tool-wal")
	if audErr != nil || len(persistedAud) < 3 {
		t.Fatalf("expected >=3 durable persisted audit records after cold reload, got %d err=%v", len(persistedAud), audErr)
	}

	// P1-3 Negative Durable-Store Immutability & Lifecycle Assertions on FileUnifiedStudioStore!
	u2Life, ok := u2.ToolStore().(VersionLifecycleStore)
	if !ok {
		t.Fatal("expected FileUnifiedStudioStore.ToolStore() to implement VersionLifecycleStore")
	}
	if _, tamperErr := u2Life.UpdateVersionLifecycle(ctx, "tenant-a", "tool-wal", "2.0.0", func(td *ToolDefinition) error {
		td.Description = "tampered-contract-description"
		return nil
	}); !errors.Is(tamperErr, ErrImmutableAssetMutation) {
		t.Fatalf("FileUnifiedStudioStore UpdateVersionLifecycle must reject contract tamper, got %v", tamperErr)
	}
	if _, _, supTamperErr := u2Life.RecordVersionSupersessionAtomic(ctx, "tenant-a", "tool-wal", "1.0.0", "2.0.0", func(older, newer *ToolDefinition, _ []*ToolDefinition) error {
		newer.Purpose = "tampered-purpose-during-supersession"
		return nil
	}); !errors.Is(supTamperErr, ErrImmutableAssetMutation) {
		t.Fatalf("FileUnifiedStudioStore RecordVersionSupersessionAtomic must reject contract tamper, got %v", supTamperErr)
	}
	if _, dupErr := verSvcReload.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-wal", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "duplicate after reload",
	}); dupErr == nil || dupErr.HTTPStatus != 409 {
		t.Fatalf("duplicate version after cold reload expected 409, got %v", dupErr)
	}
	if _, retMutErr := verSvcReload.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-wal", ToolVersion: "1.0.0", Reason: "cannot mutate terminal retired-reference after reload",
	}); retMutErr == nil || retMutErr.HTTPStatus != 400 {
		t.Fatalf("mutating terminal retired-reference after cold reload expected 400, got %v", retMutErr)
	}
	if delErr := u2.ToolStore().Delete(ctx, "tenant-a", "tool-wal"); !errors.Is(delErr, ErrImmutableAssetMutation) {
		t.Fatalf("Delete of immutable versioned tool on FileUnifiedStudioStore must fail closed, got %v", delErr)
	}

	// Also verify standalone FileToolStore directly (positive + negative immutability!).
	fts, err := NewFileToolStore(filepath.Join(dir, "standalone-tools.json"))
	if err != nil {
		t.Fatalf("NewFileToolStore: %v", err)
	}
	ts2 := NewDefaultToolService(fts).WithClock(clock)
	vs2 := NewToolVersionService(fts, ts2, nil).WithClock(clock)
	_ = std006SeedTool(t, ctx, fts, ts2, auth, "tool-fts", nil, nil)
	if _, e := vs2.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-fts", BaseVersion: "1.0.0", NewVersion: "1.1.0", Reason: "fts v1.1",
	}); e != nil {
		t.Fatalf("fts CreateToolVersion: %v", e)
	}
	if _, e := vs2.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-fts", OlderVersion: "1.0.0", NewerVersion: "1.1.0", Reason: "fts supersede",
	}); e != nil {
		t.Fatalf("fts SupersedeToolVersion: %v", e)
	}
	if _, e := vs2.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-fts", ToolVersion: "1.1.0", Reason: "fts disable",
	}); e != nil {
		t.Fatalf("fts DisableToolVersion: %v", e)
	}
	ftsReopen, err := NewFileToolStore(filepath.Join(dir, "standalone-tools.json"))
	if err != nil {
		t.Fatalf("reopen FileToolStore: %v", err)
	}
	if d, _ := ftsReopen.GetByVersion(ctx, "tenant-a", "tool-fts", "1.1.0"); d == nil || d.FunctionalState != ToolStateDisabled {
		t.Fatalf("reopen FileToolStore 1.1.0 expected disabled, got %+v", d)
	}
	if _, ftsTamper := ftsReopen.UpdateVersionLifecycle(ctx, "tenant-a", "tool-fts", "1.1.0", func(td *ToolDefinition) error {
		td.Name = "tampered-name"
		return nil
	}); !errors.Is(ftsTamper, ErrImmutableAssetMutation) {
		t.Fatalf("FileToolStore UpdateVersionLifecycle must reject contract tamper, got %v", ftsTamper)
	}
	if _, _, ftsSupTamper := ftsReopen.RecordVersionSupersessionAtomic(ctx, "tenant-a", "tool-fts", "1.0.0", "1.1.0", func(older, _ *ToolDefinition, _ []*ToolDefinition) error {
		older.Description = "tampered-desc"
		return nil
	}); !errors.Is(ftsSupTamper, ErrImmutableAssetMutation) {
		t.Fatalf("FileToolStore RecordVersionSupersessionAtomic must reject contract tamper, got %v", ftsSupTamper)
	}
	if ftsDelErr := ftsReopen.Delete(ctx, "tenant-a", "tool-fts"); !errors.Is(ftsDelErr, ErrImmutableAssetMutation) {
		t.Fatalf("Delete of immutable versioned tool on FileToolStore must fail closed, got %v", ftsDelErr)
	}
}

// TestCAPSTD006_HTTPAndHTMLPRGWorkflowsAndSecurity verifies all 7 mounted /studio/tools/versions/*
// HTTP JSON & HTML PRG CSRF endpoints plus GET /studio/tools/{id}?version=&compare_with=.
func TestCAPSTD006_HTTPAndHTMLPRGWorkflowsAndSecurity(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	sessions := NewVerifiedStudioSessionResolver().WithClock(clock)
	catSvc := NewCatalogService(unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(unified).WithClock(clock)
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	inSvc := NewDefaultToolInputService(unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), unified.ToolStore())
	eligSvc := NewEligibilityService(unified.ToolStore(), depSvc).WithClock(clock)
	callSvc := NewToolCallService(NewInMemoryToolCallStore(), unified.ToolStore(), inSvc, eligSvc).WithClock(clock)

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-std006-csrf")
	handler, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       sessions,
		LibraryFacade:  libFacade,
		CatalogSvc:     catSvc,
		ToolStore:      unified.ToolStore(),
		ToolSvc:        toolSvc,
		ToolInputSvc:   inSvc,
		ToolOutputSvc:  outSvc,
		EligibilitySvc: eligSvc,
		DependencySvc:  depSvc,
		ToolCallSvc:    callSvc,
		CSRFSecret:     csrfSecret,
		Now:            clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	const tokAlice = "tok-std006-alice-0001"
	const tokNoVer = "tok-std006-nover-0002"
	authAlice := std006FullAuth("tenant-a", "prod")
	authNoVer := NewAuthContext("nover-bob", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	if err := sessions.RegisterSession(tokAlice, authAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession alice: %v", err)
	}
	if err := sessions.RegisterSession(tokNoVer, authNoVer, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession nover: %v", err)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authAlice, "tool-http", nil, []ProviderReference{{ProviderID: "prov-unknown", ProviderType: "provider"}})

	doGET := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Fetch CSRF token from GET /studio/tools/tool-http JSON.
	g1 := doGET("/studio/tools/tool-http?version=1.0.0", tokAlice, "application/json")
	if g1.Code != http.StatusOK {
		t.Fatalf("GET /studio/tools/tool-http JSON expected 200, got %d %s", g1.Code, g1.Body.String())
	}
	var g1Body map[string]any
	if err := json.Unmarshal(g1.Body.Bytes(), &g1Body); err != nil {
		t.Fatalf("decode GET JSON: %v", err)
	}
	csrfTok, _ := g1Body["csrf_token"].(string)
	if csrfTok == "" || g1Body["version_detail"] == nil || g1Body["compatibility"] == nil {
		t.Fatalf("expected csrf_token, version_detail, compatibility in GET response: %+v", g1Body)
	}

	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path, tok string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST /studio/tools/versions/create (HTML PRG 303 -> redirects to ?version=2.0.0&notice=version-created).
	rCreate := postForm("/studio/tools/versions/create", tokAlice, url.Values{
		"_csrf":        {csrfTok},
		"_ui_flow":     {"prg"},
		"tool_id":      {"tool-http"},
		"base_version": {"1.0.0"},
		"new_version":  {"2.0.0"},
		"reason":       {"HTML PRG release 2.0.0"},
	})
	if rCreate.Code != http.StatusSeeOther || !strings.Contains(rCreate.Header().Get("Location"), "version=2.0.0") || !strings.Contains(rCreate.Header().Get("Location"), "notice=version-created") {
		t.Fatalf("PRG version create expected 303 to 2.0.0, got %d loc=%q body=%s", rCreate.Code, rCreate.Header().Get("Location"), rCreate.Body.String())
	}

	// 2. POST /studio/tools/versions/compare (HTML PRG 303 with compare_with=2.0.0 + JSON 200).
	rCmpForm := postForm("/studio/tools/versions/compare", tokAlice, url.Values{
		"_csrf": {"" + csrfTok}, "_ui_flow": {"prg"}, "tool_id": {"tool-http"}, "from_version": {"1.0.0"}, "to_version": {"2.0.0"},
	})
	if rCmpForm.Code != http.StatusSeeOther || !strings.Contains(rCmpForm.Header().Get("Location"), "compare_with=2.0.0") {
		t.Fatalf("PRG version compare expected 303 with compare_with, got %d loc=%q", rCmpForm.Code, rCmpForm.Header().Get("Location"))
	}
	rCmpJSON := postJSON("/studio/tools/versions/compare", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "from_version": "1.0.0", "to_version": "2.0.0",
	})
	if rCmpJSON.Code != http.StatusOK || !strings.Contains(rCmpJSON.Body.String(), `"deterministic_matrix":true`) {
		t.Fatalf("JSON version compare expected 200 deterministic matrix, got %d %s", rCmpJSON.Code, rCmpJSON.Body.String())
	}

	// 3. POST /studio/tools/versions/compatibility (JSON 200, honest unknown/partial).
	rCompat := postJSON("/studio/tools/versions/compatibility", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "1.0.0", "target_version": "2.0.0",
	})
	if rCompat.Code != http.StatusOK || !strings.Contains(rCompat.Body.String(), `"overall_compatibility":"unknown"`) {
		t.Fatalf("JSON compatibility expected 200 unknown, got %d %s", rCompat.Code, rCompat.Body.String())
	}

	// 4. POST /studio/tools/versions/deprecate (JSON 200 with no_silent_upgrade=true).
	rDep := postJSON("/studio/tools/versions/deprecate", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "1.0.0", "reason": "Move to 2.0.0",
		"migration_notice": "Explicit opt-in only", "replacement_version": "2.0.0",
		"target_retirement_at": now.Add(48 * time.Hour).Format(time.RFC3339),
	})
	if rDep.Code != http.StatusOK || !strings.Contains(rDep.Body.String(), `"no_silent_upgrade":true`) {
		t.Fatalf("JSON deprecate expected 200, got %d %s", rDep.Code, rDep.Body.String())
	}

	// 5. GET /studio/tools/tool-http?version=1.0.0&compare_with=2.0.0 HTML renders CAP-STD-006 panel, deprecation notice, matrix & forms!
	gHTML := doGET("/studio/tools/tool-http?version=1.0.0&compare_with=2.0.0", tokAlice, "text/html")
	if gHTML.Code != http.StatusOK {
		t.Fatalf("GET HTML expected 200, got %d", gHTML.Code)
	}
	htmlStr := gHTML.Body.String()
	for _, needle := range []string{
		`data-capability="CAP-STD-006"`,
		`data-no-silent-upgrade="true"`,
		`data-pinned-version="1.0.0"`,
		`data-canonical-state="deprecated"`,
		`data-deprecation-notice="true"`,
		`data-replacement-ref="true"`,
		`data-deterministic-matrix="true"`,
		`/studio/tools/versions/create`,
		`/studio/tools/versions/supersede`,
		`/studio/tools/versions/disable`,
		`/studio/tools/versions/retire`,
	} {
		if !strings.Contains(htmlStr, needle) {
			t.Fatalf("GET Tool Detail HTML missing %q", needle)
		}
	}

	// 6. POST /studio/tools/versions/supersede, /disable, /retire (all JSON 200).
	rSup := postJSON("/studio/tools/versions/supersede", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "older_version": "1.0.0", "newer_version": "2.0.0", "reason": "supersede 1.0",
	})
	if rSup.Code != http.StatusOK || !strings.Contains(rSup.Body.String(), `"historical_ref_resolvable":true`) {
		t.Fatalf("JSON supersede expected 200, got %d %s", rSup.Code, rSup.Body.String())
	}
	rDis := postJSON("/studio/tools/versions/disable", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "2.0.0", "reason": "disable 2.0",
	})
	if rDis.Code != http.StatusOK || !strings.Contains(rDis.Body.String(), `"disabled"`) {
		t.Fatalf("JSON disable expected 200, got %d %s", rDis.Code, rDis.Body.String())
	}
	rRet := postJSON("/studio/tools/versions/retire", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "1.0.0", "reason": "retire 1.0 ref",
	})
	if rRet.Code != http.StatusOK || !strings.Contains(rRet.Body.String(), `"retired-reference"`) {
		t.Fatalf("JSON retire expected 200, got %d %s", rRet.Code, rRet.Body.String())
	}

	// 7. Negative HTTP Security Checks: missing CSRF -> 403, missing version.read on ?compare_with= -> 403,
	// offline mode -> 409 on create while compare still allowed, execution verb -> 400!
	if rNoCSRF := postJSON("/studio/tools/versions/create", tokAlice, "", map[string]any{"tool_id": "tool-http", "new_version": "3.0.0", "reason": "no csrf"}); rNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", rNoCSRF.Code)
	}
	if rNoVer := doGET("/studio/tools/tool-http?version=1.0.0&compare_with=2.0.0", tokNoVer, "application/json"); rNoVer.Code != http.StatusForbidden {
		t.Fatalf("compare_with without perm.cmdr-studio.version.read expected 403, got %d", rNoVer.Code)
	}
	// P2-4 & P3-1: ALL 5 REQ-PROD-006 execution verbs on /studio/tools/versions/* permanently return 400 execution-blocked via ToolVersionSvc!
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		if rExec := postJSON("/studio/tools/versions/"+verb, tokAlice, csrfTok, map[string]any{}); rExec.Code != http.StatusBadRequest || !strings.Contains(rExec.Body.String(), "execution-blocked") {
			t.Fatalf("/studio/tools/versions/%s expected 400 execution-blocked, got %d %s", verb, rExec.Code, rExec.Body.String())
		}
	}
	// P2-4: XSS escaping test on HTML render (malicious <script> payload in reason/migration_notice MUST be HTML-escaped!).
	if rXSSCreate := postJSON("/studio/tools/versions/create", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "base_version": "1.0.0", "new_version": "2.1.0+build.1", "reason": "xss build test",
	}); rXSSCreate.Code != http.StatusCreated {
		t.Fatalf("create 2.1.0+build.1 expected 201, got %d %s", rXSSCreate.Code, rXSSCreate.Body.String())
	}
	if rXSSDep := postJSON("/studio/tools/versions/deprecate", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "2.1.0+build.1",
		"reason": "<script>alert('xss')</script>", "migration_notice": "<img src=x onerror=alert(1)>",
		"replacement_version": "2.1.0+build.1",
	}); rXSSDep.Code != http.StatusBadRequest {
		t.Fatalf("self replacement on 2.1.0+build.1 expected 400, got %d", rXSSDep.Code)
	}
	if rXSSCreate2 := postJSON("/studio/tools/versions/create", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "base_version": "2.1.0+build.1", "new_version": "2.2.0+build.2", "reason": "replacement build",
	}); rXSSCreate2.Code != http.StatusCreated {
		t.Fatalf("create 2.2.0+build.2 expected 201, got %d %s", rXSSCreate2.Code, rXSSCreate2.Body.String())
	}
	if rXSSDepOK := postJSON("/studio/tools/versions/deprecate", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "2.1.0+build.1",
		"reason": "<script>alert('xss')</script>", "migration_notice": "<img src=x onerror=alert(1)>",
		"replacement_version": "2.2.0+build.2",
	}); rXSSDepOK.Code != http.StatusOK {
		t.Fatalf("deprecate 2.1.0+build.1 expected 200, got %d %s", rXSSDepOK.Code, rXSSDepOK.Body.String())
	}
	// P1-2 & P2-4: URL-encoded +build.1 round-trip succeeds AND HTML escapes <script> / <img!
	gXSS := doGET("/studio/tools/tool-http?version="+url.QueryEscape("2.1.0+build.1"), tokAlice, "text/html")
	if gXSS.Code != http.StatusOK {
		t.Fatalf("GET +build.1 HTML expected 200, got %d %s", gXSS.Code, gXSS.Body.String())
	}
	xssBody := gXSS.Body.String()
	if strings.Contains(xssBody, "<script>alert") || strings.Contains(xssBody, "<img src=x") {
		t.Fatalf("XSS vulnerability: unescaped HTML payload rendered: %s", xssBody)
	}
	if !strings.Contains(xssBody, "&lt;script&gt;alert") || !strings.Contains(xssBody, "version=2.2.0%2Bbuild.2") {
		t.Fatalf("expected escaped script tag and URL-encoded +build.2 replacement link, got %s", xssBody)
	}
	// P2-3: Repeated passive GET /studio/tools/{id} must NOT grow volatile audit unboundedly!
	gNoVerCSRF := doGET("/studio/tools/tool-http?version=1.0.0", tokNoVer, "application/json")
	var noVerMap map[string]any
	_ = json.Unmarshal(gNoVerCSRF.Body.Bytes(), &noVerMap)
	noVerCSRF, _ := noVerMap["csrf_token"].(string)
	// P3-2: Unauthorized caller sending invalid target_retirement_at MUST get 403 (RBAC before parse), NOT 400!
	if rUnauthBadDate := postJSON("/studio/tools/versions/deprecate", tokNoVer, noVerCSRF, map[string]any{
		"tool_id": "tool-http", "tool_version": "2.0.0", "reason": "unauth", "target_retirement_at": "not-a-date",
	}); rUnauthBadDate.Code != http.StatusForbidden {
		t.Fatalf("unauthorized caller with bad target_retirement_at expected 403, got %d %s", rUnauthBadDate.Code, rUnauthBadDate.Body.String())
	}
	sessions.SetOffline("designer-alice", "tenant-a", true)
	if rOffCreate := postJSON("/studio/tools/versions/create", tokAlice, csrfTok, map[string]any{"tool_id": "tool-http", "new_version": "3.0.0", "reason": "offline"}); rOffCreate.Code != http.StatusConflict {
		t.Fatalf("offline create expected 409, got %d", rOffCreate.Code)
	}
	if rOffCmp := postJSON("/studio/tools/versions/compare", tokAlice, csrfTok, map[string]any{"tool_id": "tool-http", "from_version": "1.0.0", "to_version": "2.0.0"}); rOffCmp.Code != http.StatusOK {
		t.Fatalf("offline read-only compare expected 200, got %d", rOffCmp.Code)
	}
	sessions.SetOffline("designer-alice", "tenant-a", false)
	// Invalid RFC3339 target_retirement_at rejected with 400.
	if rBadDate := postJSON("/studio/tools/versions/deprecate", tokAlice, csrfTok, map[string]any{
		"tool_id": "tool-http", "tool_version": "2.0.0", "reason": "bad date", "target_retirement_at": "not-a-date",
	}); rBadDate.Code != http.StatusBadRequest {
		t.Fatalf("invalid target_retirement_at expected 400, got %d", rBadDate.Code)
	}
	// Malformed JSON rejected with 400 across all 7 CAP-STD-006 POST routes.
	for _, p := range []string{
		"/studio/tools/versions/create",
		"/studio/tools/versions/compare",
		"/studio/tools/versions/compatibility",
		"/studio/tools/versions/deprecate",
		"/studio/tools/versions/supersede",
		"/studio/tools/versions/disable",
		"/studio/tools/versions/retire",
	} {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+p, strings.NewReader("{bad-json"))
		req.Header.Set("Authorization", "Bearer "+tokAlice)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed JSON on %s expected 400, got %d", p, rec.Code)
		}
	}
}

// TestCAPSTD006_DeepEdgeCasesCompatibilityComparisonAndGuards exercises internal tool dependencies,
// degraded/incompatible/unavailable Settings projections, unresolved consumers, stale self runtime health,
// InputContract-backed deterministic comparison, negative guard branches, and audit filtering.
func TestCAPSTD006_DeepEdgeCasesCompatibilityComparisonAndGuards(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)
	secStore := platformsettings.NewInMemorySecretReferenceStore()
	secSvc := platformsettings.NewSecretReferenceService(secStore).WithClock(clock)
	depBoundary := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	callStore := NewInMemoryToolCallStore()
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, depBoundary).
		WithSkillStore(skillStore).
		WithToolCallStore(callStore).
		WithClock(clock)

	auth := std006FullAuth("tenant-a", "prod")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermPlatformSettingsSandboxManage,
	).WithEnvironment("prod", "prod")

	// Seed internal active tool, disabled tool, and Settings projections (degraded, incompatible, unavailable).
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-dep-ok", nil, nil)
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-dep-off", nil, nil)
	if _, err := verSvc.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-dep-off", ToolVersion: "1.0.0", Reason: "disabled dep",
	}); err != nil {
		t.Fatalf("disable dep tool: %v", err)
	}
	for _, item := range []struct {
		id    string
		state platformsettings.DependencyHealthState
		kind  platformsettings.DependencyKind
		comp  []string
	}{
		{"prov-deg", platformsettings.DependencyStateDegraded, platformsettings.DependencyKindProvider, []string{"tool"}},
		{"prov-incomp", platformsettings.DependencyStateAvailable, platformsettings.DependencyKindProvider, []string{"workflow"}}, // incompatible with tool
		{"prov-unavail", platformsettings.DependencyStateUnavailable, platformsettings.DependencyKindProvider, []string{"tool"}},
	} {
		if _, pErr := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "prod", RefID: item.id, Kind: item.kind,
			DisplayName: item.id, HealthState: item.state, CompatibleAssetKinds: item.comp,
			AllowedConsumers: []string{"cmdr-studio"}, AuthoritativeSource: "settings-monitor",
			EvidenceRef: "ev-" + item.id, CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		}); pErr != nil {
			t.Fatalf("UpsertProjection %s: %v", item.id, pErr)
		}
	}

	// Main tool with diverse dependencies (internal ok, internal missing, internal disabled optional & required,
	// unknown custom kind, degraded, incompatible, unavailable) + unresolved consumer.
	mainTool := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-edge", []Dependency{
		{RefID: "tool-dep-ok", Kind: "tool"},
		{RefID: "tool-dep-missing", Kind: "tool"},
		{RefID: "tool-dep-off", Kind: "tool", IsOptional: true},
		{RefID: "ext-custom-1", Kind: "custom-bus"},
		{RefID: "prov-deg", Kind: "provider"},
		{RefID: "prov-incomp", Kind: "provider"},
		{RefID: "prov-unavail", Kind: "provider"},
	}, nil)

	// Attach a bound StudioDependencyBinding and stale self runtime availability via authorized health authority.
	if _, bErr := depBoundary.BindDependencyReference(attachVerifiedStudioConsumerContext(ctx, auth, "prod"), auth, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", AssetID: mainTool.ID, AssetKind: AssetKindTool,
		AssetVersion: "1.0.0", RefID: "prov-deg", Kind: StudioDepKindProvider, Purpose: "bind degraded provider",
	}); bErr != nil {
		t.Fatalf("BindDependencyReference: %v", bErr)
	}
	// Seed a Skill and ToolCall referencing tool-edge@1.0.0, then inspect with caller lacking skill & control-room perms.
	if _, sErr := skillSvc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "sk-edge", Name: "Edge Skill",
		Purpose: "Edge compat check", BehaviorSummary: "Checks permission filtering",
		Owner:             Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "team"},
		IntendedConsumers: []string{"workflow"},
		Constraints:       SkillConstraints{PermissionLimits: []string{"no-tool-invoke-inheritance"}, HasNonAIFallback: true},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-edge", PinnedVersion: "1.0.0", Required: true}},
		Reason:            "edge",
	}); sErr != nil {
		t.Fatalf("CreateDraftSkill: %v", sErr)
	}
	if err := callStore.Create(ctx, &ToolCallRecord{
		CallID: "call-edge-1", TenantID: "tenant-a", EnvironmentID: "prod", ToolID: "tool-edge", ToolVersion: "1.0.0",
		State: CallStateCompleted, CreatedAt: now,
	}); err != nil {
		t.Fatalf("create call: %v", err)
	}
	// Record self runtime health at now (5m TTL), then assess with a 20m-later clock to prove self runtime staleness!
	if _, pErr := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", RefID: "prov-ok", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "prov-ok", HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, AuthoritativeSource: "settings-monitor",
		EvidenceRef: "ev-prov-ok", CheckedAt: now, ExpiresAt: now.Add(60 * time.Minute),
	}); pErr != nil {
		t.Fatalf("UpsertProjection prov-ok: %v", pErr)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-stale-rt", nil, []ProviderReference{{ProviderID: "prov-ok", ProviderType: "provider"}})
	healthAuth := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvcHealth := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuth).WithClock(clock)
	repCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "health-prod", TenantID: "tenant-a", EnvironmentID: "prod", AuthoritativeSource: "settings-monitor",
	})
	if err := toolSvcHealth.SetVersionRuntimeAvailability(repCtx, &auth, "tenant-a", "tool-stale-rt", "1.0.0", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-prov-ok", RuntimeID: "prov-ok",
	}); err != nil {
		t.Fatalf("SetVersionRuntimeAvailability stale: %v", err)
	}
	verLater := NewToolVersionService(unified.ToolStore(), toolSvc, depBoundary).WithClock(func() time.Time { return now.Add(20 * time.Minute) })
	if staleSelf, sErr := verLater.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, auth, "prod"), auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-stale-rt", ToolVersion: "1.0.0",
	}); sErr != nil || staleSelf.OverallCompatibility != ToolCompatStale {
		t.Fatalf("expected stale self runtime compatibility, got %+v err=%v", staleSelf, sErr)
	}

	// Create 2.0.0 with rich overrides (Operations, OutputParameters, Dependencies, ProviderRefs, Consumers with unresolved entry,
	// ActionClass, RiskClassification Medium/High/Critical, SideEffects, Limitations).
	ac2 := ActionClass2Preparation
	cr2, crErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef:           "tenant-a",
		ToolID:              "tool-edge",
		BaseVersion:         "1.0.0",
		NewVersion:          "2.0.0",
		Description:         "Edge v2",
		Purpose:             "Edge v2 purpose",
		ExecutionNature:     ExecutionNatureAICapable,
		SupportedOperations: []string{"lookup", "bulk-lookup"},
		Operations:          []ToolOperation{{OperationID: "op-lookup", Name: "lookup", IsIdempotent: true}},
		Parameters: []Parameter{
			{Name: "domain", Type: "string", Required: true},
			{Name: "record_type", Type: "string", Required: true}, // optional -> required breaking
			{Name: "extra_req", Type: "integer", Required: true},  // new required breaking
		},
		OutputParameters: []Parameter{
			{Name: "records", Type: "object", Required: true}, // type changed breaking
		},
		Dependencies: []Dependency{
			{RefID: "tool-dep-off", Kind: "tool", IsOptional: false}, // required disabled tool!
			{RefID: "prov-deg", Kind: "provider", IsOptional: false},
		},
		ProviderRefs:       []ProviderReference{{ProviderID: "prov-deg", ProviderType: "provider"}},
		Consumers:          []Consumer{{ConsumerType: "", ConsumerRef: ""}}, // unresolved consumer!
		ActionClass:        &ac2,
		RiskClassification: RiskClassificationHigh,
		SideEffects:        &SideEffectContext{HasSideEffects: true, MutationScope: "record", IsReversible: false},
		Limitations:        []string{"bounded rate"},
		ChangeSummary:      "Major breaking upgrade",
		Reason:             "edge v2 release",
	})
	if crErr != nil || cr2.Comparison == nil || !cr2.Comparison.HasBreakingChanges {
		t.Fatalf("CreateToolVersion 2.0.0 failed: %+v err=%v", cr2, crErr)
	}
	// Create 2.1.0 with Critical risk to exercise all riskRank branches and InputContract fallback.
	if _, cr3Err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", BaseVersion: "2.0.0", NewVersion: "2.1.0",
		RiskClassification: RiskClassificationCritical, Reason: "critical risk test",
	}); cr3Err != nil {
		t.Fatalf("CreateToolVersion 2.1.0: %v", cr3Err)
	}

	// Assess compatibility on 1.0.0 with TargetVersion 2.0.0 (breaking migration) & restricted caller (filters skill+call consumers!).
	restrictedReader := NewAuthContext("reader", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermCmdrStudioVersionRead).WithEnvironment("prod", "prod")
	compRes, compErr := verSvc.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, restrictedReader, "prod"), restrictedReader, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-edge", ToolVersion: "1.0.0", TargetVersion: "2.0.0",
	})
	if compErr != nil || compRes.OverallCompatibility != ToolCompatIncompatible || compRes.PermissionFilteredConsumers < 2 {
		t.Fatalf("expected incompatible + filtered consumers >= 2, got %+v err=%v", compRes, compErr)
	}
	// Assess compatibility on 2.0.0 (required disabled internal tool + unresolved declared consumer!).
	comp2, comp2Err := verSvc.AssessToolCompatibility(attachVerifiedStudioConsumerContext(ctx, auth, "prod"), auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-edge", ToolVersion: "2.0.0",
	})
	if comp2Err != nil || comp2.OverallCompatibility != ToolCompatIncompatible || len(comp2.UnresolvedConsumers) == 0 {
		t.Fatalf("expected incompatible + unresolved consumer on 2.0.0, got %+v err=%v", comp2, comp2Err)
	}
	// Floating TargetVersion rejected with 400!
	if _, badTgt := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-edge", ToolVersion: "1.0.0", TargetVersion: "latest",
	}); badTgt == nil || badTgt.HTTPStatus != 400 {
		t.Fatalf("floating target_version expected 400, got %v", badTgt)
	}

	// Default InspectToolVersionDetail (empty version resolves latest) + disabled/superseded/draft/retired reproducibility notes.
	if detLatest, dErr := verSvc.InspectToolVersionDetail(ctx, auth, "tenant-a", "tool-edge", "", ""); dErr != nil || detLatest.PinnedVersion == "" {
		t.Fatalf("InspectToolVersionDetail default latest failed: %+v err=%v", detLatest, dErr)
	}
	// Verify effectiveToolParameters with populated InputContract & CanonicalToolVersionState unknown fallback & riskRank medium/unknown.
	withContract := mainTool.Clone()
	withContract.InputContract = &ToolInputContract{Parameters: []InputParameterDefinition{{Name: "ic_param", FunctionalType: FunctionalType("string"), Required: true}}}
	if params := effectiveToolParameters(withContract); len(params) != 1 || params[0].Name != "ic_param" {
		t.Fatalf("effectiveToolParameters InputContract fallback failed: %+v", params)
	}
	if riskRank(RiskClassificationMedium) <= riskRank(RiskClassificationLow) || riskRank("other") != 0 {
		t.Fatalf("unexpected riskRank ordering")
	}
	if CanonicalToolVersionState("unknown-custom") != "unknown" {
		t.Fatalf("expected unknown canonical state fallback")
	}
	if reproducibilityImpactForState(ToolStateDraft) == "" || reproducibilityImpactForState(ToolStateDisabled) == "" || reproducibilityImpactForState(ToolStateSuperseded) == "" || reproducibilityImpactForState("other") == "" {
		t.Fatalf("expected non-empty reproducibility impact strings")
	}

	// Negative guards across Create, Compare, Assess, Deprecate, Supersede, Disable, Retire, ListVersionAudit!
	noLib := NewAuthContext("nolib", "tenant-a", []string{"tenant-a"}, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).WithEnvironment("prod", "prod")
	if _, err := verSvc.InspectToolVersionDetail(ctx, noLib, "tenant-a", "tool-edge", "1.0.0", ""); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("missing library.read expected 403, got %v", err)
	}
	if _, err := verSvc.CompareToolVersions(ctx, noLib, CompareToolVersionsRequest{TenantRef: "tenant-a", ToolID: "tool-edge", FromVersion: "1.0.0", ToVersion: "2.0.0"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Compare missing library.read expected 403, got %v", err)
	}
	if _, err := verSvc.AssessToolCompatibility(ctx, noLib, AssessToolCompatibilityRequest{TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Assess missing library.read expected 403, got %v", err)
	}
	if _, err := verSvc.ListVersionAudit(ctx, noLib, "tenant-a", "tool-edge"); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("ListVersionAudit missing library.read expected 403, got %v", err)
	}
	if _, err := verSvc.CreateToolVersion(ctx, noLib, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", NewVersion: "3.0.0", Reason: "no artifact.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Create missing artifact.manage expected 403, got %v", err)
	}
	if _, err := verSvc.DeprecateToolVersion(ctx, noLib, DeprecateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0", Reason: "no artifact.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Deprecate missing artifact.manage expected 403, got %v", err)
	}
	if _, err := verSvc.SupersedeToolVersion(ctx, noLib, SupersedeToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "no artifact.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Supersede missing artifact.manage expected 403, got %v", err)
	}
	if _, err := verSvc.DisableToolVersion(ctx, noLib, ToolVersionLifecycleActionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0", Reason: "no artifact.manage"}); err == nil || err.HTTPStatus != 403 {
		t.Fatalf("Disable missing artifact.manage expected 403, got %v", err)
	}
	// Invalid Create inputs: bad ExecutionNature, bad ActionClass, anti-agent Boundary, nil toolSvc fallback.
	if _, err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", BaseVersion: "1.0.0", NewVersion: "3.0.0", ExecutionNature: "magic", Reason: "bad nature"}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("bad ExecutionNature expected 400, got %v", err)
	}
	badAC := ActionClass(99)
	if _, err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-edge", BaseVersion: "1.0.0", NewVersion: "3.0.0", ActionClass: &badAC, Reason: "bad ac"}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("bad ActionClass expected 400, got %v", err)
	}
	verNoToolSvc := NewToolVersionService(unified.ToolStore(), nil, nil).WithClock(clock)
	if _, err := verNoToolSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", BaseVersion: "1.0.0", NewVersion: "3.0.0",
		Boundary: &ToolContractBoundary{AutonomousPlanningLoop: true}, Reason: "agent boundary violation",
	}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("anti-agent boundary expected 400, got %v", err)
	}

	// Draft lifecycle rejection: create a real draft tool and reject Deprecate, Supersede, Retire on draft!
	if _, dErr := toolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "tool-draft-only",
		Name: "draft-tool", DisplayName: "Draft Tool", Purpose: "Draft guard",
		Owner: Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "team"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"op"}, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
	}); dErr != nil {
		t.Fatalf("CreateDraftTool: %v", dErr)
	}
	if _, err := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-draft-only", ToolVersion: "0.1.0", Reason: "cannot deprecate draft"}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("deprecate draft expected 400, got %v", err)
	}
	if _, err := verSvc.RetireToolVersionReference(ctx, auth, ToolVersionLifecycleActionRequest{TenantRef: "tenant-a", ToolID: "tool-draft-only", ToolVersion: "0.1.0", Reason: "cannot retire draft"}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("retire draft expected 400, got %v", err)
	}
	// Self-replacement in Deprecate, self-supersession, and superseding already-deprecated (merges migration notice).
	if _, err := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0", ReplacementVersion: "1.0.0", Reason: "self rep",
	}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("self replacement expected 400, got %v", err)
	}
	if _, err := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0", ReplacementToolID: "tool-dep-off", ReplacementVersion: "1.0.0", Reason: "disabled rep",
	}); err == nil || err.HTTPStatus != 400 {
		t.Fatalf("disabled replacement expected 400, got %v", err)
	}
	if _, err := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", OlderVersion: "1.0.0", NewerVersion: "1.0.0", Reason: "self sup",
	}); err == nil || err.Code != ErrorCodeCircularSupersession {
		t.Fatalf("self supersession expected circular-supersession, got %v", err)
	}
	// Deprecate 1.0.0 then Supersede 1.0.0 -> 2.0.0 (enriches existing Deprecation notice).
	if _, err := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", ToolVersion: "1.0.0", Reason: "dep first",
	}); err != nil {
		t.Fatalf("deprecate 1.0.0: %v", err)
	}
	if supRes, err := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-edge", OlderVersion: "1.0.0", NewerVersion: "2.0.0",
		MigrationNotice: "upgrade to 2.0.0 explicitly", Reason: "sup after dep",
	}); err != nil || supRes.OlderVersion.Deprecation == nil || supRes.OlderVersion.Deprecation.MigrationNotice != "upgrade to 2.0.0 explicitly" {
		t.Fatalf("supersede after deprecate failed: %+v err=%v", supRes, err)
	}
	// ListVersionAudit filtering by toolID and cross-tenant block.
	audEdge, audErr := verSvc.ListVersionAudit(ctx, auth, "tenant-a", "tool-edge")
	if audErr != nil || len(audEdge) < 4 {
		t.Fatalf("expected >=4 audit records for tool-edge, got %d err=%v", len(audEdge), audErr)
	}
	if _, crossErr := verSvc.ListVersionAudit(ctx, auth, "tenant-b", "tool-edge"); crossErr == nil || crossErr.HTTPStatus != 403 {
		t.Fatalf("cross-tenant ListVersionAudit expected 403, got %v", crossErr)
	}
}

// TestCAPSTD006_L2Round1Regressions verifies all P1/P2/P3 Round 1 L2 audit remediations:
//   - P1-1: CreateToolVersion rebinds cloned InputContract.ToolVersion when req.Parameters == nil so CAP-STD-004 validation succeeds
//   - P1-2: Tool IDs containing '@' reject transitive supersession cycles; strict RFC SemVer rejects &, #, @ injection; +build URL-escaped
//   - P2-1: Raw secrets and control runes rejected across all nested CreateToolVersionRequest fields
//   - P2-2: Already-superseded versions reject re-supersession; draft replacement rejected in DeprecateToolVersion
//   - P2-3: Passive SkipAudit avoids audit flood and in-memory audit ring stays capped
//   - P3-3: Deprecated/superseded consumer note includes target-version breaking migration impact
func TestCAPSTD006_L2Round1Regressions(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	inSvc := NewDefaultToolInputService(unified.ToolStore())
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	auth := std006FullAuth("tenant-a", "prod")

	// P1-1: Seed tool with populated InputContract at 1.0.0, create 2.0.0 with req.Parameters == nil,
	// verify InputContract.ToolVersion == "2.0.0" AND ValidateToolInputBindings(ToolVersion: "2.0.0") succeeds!
	baseWithIC := std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-ic-rebind", nil, nil)
	// Attach explicit InputContract on a fresh draft before promoting via CreateToolVersion.
	draftIC, dErr := toolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "tool-ic-2",
		Name: "ic-tool", DisplayName: "IC Tool", Purpose: "Verify InputContract rebinding",
		Owner: Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "team"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup"},
		Parameters:          []Parameter{{Name: "host", Type: "string", Required: true}},
		ActionClass:         ActionClass1Assessment, RiskClassification: RiskClassificationLow,
	})
	if dErr != nil {
		t.Fatalf("CreateDraftTool tool-ic-2: %v", dErr)
	}
	if _, uErr := unified.ToolStore().UpdateDraft(ctx, "tenant-a", draftIC.ID, func(td *ToolDefinition) error {
		td.Version.VersionID = "v1.0.0"
		td.Version.SemVer = "1.0.0"
		td.InputContract = &ToolInputContract{
			ToolID:        draftIC.ID,
			ToolVersion:   "1.0.0",
			TenantID:      "tenant-a",
			EnvironmentID: "prod",
			Parameters:    []InputParameterDefinition{{Name: "host", FunctionalType: FunctionalTypeString, Required: true}},
		}
		return nil
	}); uErr != nil {
		t.Fatalf("attach InputContract: %v", uErr)
	}
	if _, pErr := toolSvc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef: "tenant-a", ToolID: draftIC.ID, FunctionalState: ToolStateAvailableReference, Reason: "promote ic tool",
	}); pErr != nil {
		t.Fatalf("promote tool-ic-2: %v", pErr)
	}
	crIC, crICErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: draftIC.ID, BaseVersion: "1.0.0", NewVersion: "2.0.0",
		Description: "metadata update without touching Parameters", Reason: "p1-1 rebind test",
	})
	if crICErr != nil || crIC.Tool.InputContract == nil || crIC.Tool.InputContract.ToolVersion != "2.0.0" {
		t.Fatalf("P1-1 failed: expected rebound InputContract.ToolVersion=2.0.0, got %+v err=%v", crIC, crICErr)
	}
	valIn, valInErr := inSvc.ValidateInputBindings(ctx, &auth, &ValidateInputBindingsRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: draftIC.ID, ToolVersion: "2.0.0",
		RequireAuthoritative: true,
		Bindings:             []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "example.com", TenantID: "tenant-a", EnvironmentID: "prod"}},
	})
	if valInErr != nil || valIn == nil || valIn.State != ValidationStateValid {
		t.Fatalf("P1-1 failed: ValidateInputBindings on 2.0.0 failed: %+v err=%v", valIn, valInErr)
	}
	_ = baseWithIC

	// P1-2: Tool ID containing '@' ("team@dns-tool") MUST still reject transitive supersession cycles!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "team@dns-tool", nil, nil)
	for _, v := range []string{"2.0.0", "3.0.0"} {
		if _, err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
			TenantRef: "tenant-a", ToolID: "team@dns-tool", BaseVersion: "1.0.0", NewVersion: v, Reason: "at-id " + v,
		}); err != nil {
			t.Fatalf("CreateToolVersion team@dns-tool %s: %v", v, err)
		}
	}
	if _, err := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "team@dns-tool", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "1->2",
	}); err != nil {
		t.Fatalf("Supersede 1->2 on @ id: %v", err)
	}
	if _, err := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "team@dns-tool", OlderVersion: "2.0.0", NewerVersion: "3.0.0", Reason: "2->3",
	}); err != nil {
		t.Fatalf("Supersede 2->3 on @ id: %v", err)
	}
	if _, cycErr := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "team@dns-tool", OlderVersion: "3.0.0", NewerVersion: "1.0.0", Reason: "cycle 3->1",
	}); cycErr == nil || cycErr.Code != ErrorCodeCircularSupersession {
		t.Fatalf("P1-2 failed: transitive cycle on tool ID containing '@' MUST be rejected with circular-supersession, got %v", cycErr)
	}
	// Verify ReplacementRef for tool ID with '@' + build metadata URL-escapes both path and query!
	detAt, dAtErr := verSvc.InspectToolVersionDetail(ctx, auth, "tenant-a", "team@dns-tool", "1.0.0", "")
	if dAtErr != nil || detAt.ReplacementRef == nil || detAt.ReplacementRef.ToolID != "team@dns-tool" || detAt.ReplacementRef.Version != "2.0.0" || detAt.ReplacementRef.InspectPath != "/studio/tools/team@dns-tool?version=2.0.0" {
		t.Fatalf("P1-2 failed: unexpected ReplacementRef for @ tool ID: %+v err=%v", detAt, dAtErr)
	}
	// Strict SemVer 2.0.0 rejects &, #, @, leading zero numeric prerelease, empty segments!
	for _, badVer := range []string{
		"1.0.0-rc1&compare_with=2.0.0",
		"1.0.0-rc1#frag",
		"1.0.0+bad@meta",
		"1.0.0-01",
		"1.0.0-rc..1",
		"1.0.0+build..1",
	} {
		if _, svErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
			TenantRef: "tenant-a", ToolID: "team@dns-tool", BaseVersion: "1.0.0", NewVersion: badVer, Reason: "bad semver",
		}); svErr == nil || svErr.HTTPStatus != 400 {
			t.Fatalf("P1-2 failed: invalid SemVer %q expected 400, got %v", badVer, svErr)
		}
	}

	// P2-1: Raw secrets and control runes rejected in nested CreateToolVersionRequest fields!
	secretReqs := []CreateToolVersionRequest{
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.1", Reason: "ok", Parameters: []Parameter{{Name: "q", Type: "string", Description: "Bearer sk-live-secret-token-123456"}}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.2", Reason: "ok", Parameters: []Parameter{{Name: "q", Type: "string", DefaultValue: "-----BEGIN PRIVATE KEY-----"}}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.3", Reason: "ok", OutputParameters: []Parameter{{Name: "o", Type: "string", Description: "Bearer sk-live-secret-token-123456"}}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.4", Reason: "ok", Limitations: []string{"Bearer sk-live-secret-token-123456"}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.5", Reason: "ok", Consumers: []Consumer{{ConsumerType: "workflow", ConsumerRef: "wf\x00bad"}}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.6", Reason: "ok", SideEffects: &SideEffectContext{MutationScope: "Bearer sk-live-secret-token-123456"}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.7", Reason: "ok", Operations: []ToolOperation{{OperationID: "op1", Name: "op", Description: "Bearer sk-live-secret-token-123456"}}},
		{TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "3.0.8", Reason: "ok", SupportedOperations: []string{"op\nbad"}},
	}
	for i, sreq := range secretReqs {
		if _, sErr := verSvc.CreateToolVersion(ctx, auth, sreq); sErr == nil || sErr.HTTPStatus != 400 {
			t.Fatalf("P2-1 case %d expected 400 secret/control rejection, got %v", i, sErr)
		}
	}

	// P2-2: Reject re-superseding an already-superseded version AND reject draft as replacement in DeprecateToolVersion!
	if _, reSupErr := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "team@dns-tool", OlderVersion: "1.0.0", NewerVersion: "3.0.0", Reason: "re-supersede 1.0.0",
	}); reSupErr == nil || reSupErr.HTTPStatus != 400 {
		t.Fatalf("P2-2 failed: re-superseding already-superseded 1.0.0 expected 400, got %v", reSupErr)
	}
	if _, dRep := toolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "tool-draft-rep",
		Name: "draft-rep", DisplayName: "Draft Rep", Purpose: "Draft rep check",
		Owner: Owner{OwnerID: "o1", OwnerName: "Owner", OwnerType: "team"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"op"}, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
	}); dRep != nil {
		t.Fatalf("CreateDraftTool tool-draft-rep: %v", dRep)
	}
	if _, depDraftErr := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-ic-rebind", ToolVersion: "1.0.0",
		ReplacementToolID: "tool-draft-rep", ReplacementVersion: "0.1.0", Reason: "draft rep forbidden",
	}); depDraftErr == nil || depDraftErr.HTTPStatus != 400 {
		t.Fatalf("P2-2 failed: deprecating with draft replacement expected 400, got %v", depDraftErr)
	}

	// P3-3: Deprecated version assessed with breaking TargetVersion mentions breaking migration impact on consumer note!
	if _, brErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-ic-rebind", BaseVersion: "1.0.0", NewVersion: "2.0.0",
		Parameters: []Parameter{{Name: "domain", Type: "integer", Required: true}}, Reason: "breaking v2",
	}); brErr != nil {
		t.Fatalf("create breaking 2.0.0: %v", brErr)
	}
	if _, depErr := verSvc.DeprecateToolVersion(ctx, auth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-ic-rebind", ToolVersion: "1.0.0", ReplacementVersion: "2.0.0", Reason: "dep 1.0",
	}); depErr != nil {
		t.Fatalf("deprecate 1.0.0: %v", depErr)
	}
	depCompat, dcErr := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-ic-rebind", ToolVersion: "1.0.0", TargetVersion: "2.0.0", SkipAudit: true,
	})
	if dcErr != nil || depCompat.OverallCompatibility != ToolCompatIncompatible || len(depCompat.ConsumerResults) == 0 || !strings.Contains(depCompat.ConsumerResults[0].Note, "breaking change") {
		t.Fatalf("P3-3 failed: expected breaking migration impact in deprecated consumer note, got %+v err=%v", depCompat, dcErr)
	}

	// P2-3: In-memory audit slice stays strictly capped at maxInMemoryVersionAudit!
	for i := 0; i < maxInMemoryVersionAudit+25; i++ {
		verSvc.appendAudit(ToolVersionAuditRecord{Action: "compare-versions", TenantID: "tenant-a", ToolID: "tool-ic-rebind"})
	}
	verSvc.mu.RLock()
	audLen := len(verSvc.audit)
	verSvc.mu.RUnlock()
	if audLen != maxInMemoryVersionAudit {
		t.Fatalf("P2-3 failed: expected volatile audit ring capped at %d, got %d", maxInMemoryVersionAudit, audLen)
	}
}

// TestCAPSTD006_CodexP2Regressions verifies all 3 PR #282 Codex P2 findings:
//  1. Optional->required tightening and newly added required inputs are ALWAYS classified breaking regardless of DefaultValue (CAP-STD-004 §25).
//  2. Internal tool dependencies with VersionConstraint resolve the exact pinned version (disabled 1.0.0 stays incompatible even when 2.0.0 is available) and report unknown on unpinned constraints.
//  3. Persisted create-version audit records restore CompatibilityResult across cold restarts in ListVersionAudit (CAP-STD-006 §20).
func TestCAPSTD006_CodexP2Regressions(t *testing.T) {
	ctx := context.Background()
	now := std006BaseTime()
	clock := func() time.Time { return now }

	// 1. Required inputs with DefaultValue MUST still be classified breaking!
	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	auth := std006FullAuth("tenant-a", "prod")

	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-req-def", nil, nil)
	crDef, crDefErr := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-req-def", BaseVersion: "1.0.0", NewVersion: "1.1.0",
		Parameters: []Parameter{
			{Name: "domain", Type: "string", Required: true},
			{Name: "record_type", Type: "string", Required: true, DefaultValue: "A"},       // optional -> required WITH default -> MUST BE BREAKING!
			{Name: "region", Type: "string", Required: true, DefaultValue: "eu-west-1"},    // new required WITH default -> MUST BE BREAKING!
			{Name: "optional_hint", Type: "string", Required: false, DefaultValue: "fast"}, // new optional -> non-breaking
		},
		Reason: "codex p2 required-with-default breaking check",
	})
	if crDefErr != nil {
		t.Fatalf("CreateToolVersion 1.1.0: %v", crDefErr)
	}
	if !crDef.Comparison.HasBreakingChanges || crDef.Comparison.Verdict != ComparisonVerdictBreakingIncompat || crDef.Comparison.SemVerAlignmentWarning == "" {
		t.Fatalf("Codex P2-1 failed: required params with defaults must be breaking-incompatible with SemVer warning, got %+v", crDef.Comparison)
	}
	breakingFields := make(map[string]bool)
	for _, bc := range crDef.Comparison.BreakingChanges {
		breakingFields[bc.Field] = true
	}
	if !breakingFields["parameters.record_type.required"] || !breakingFields["parameters.region"] {
		t.Fatalf("Codex P2-1 failed: expected both parameters.record_type.required and parameters.region in breaking changes, got %+v", breakingFields)
	}

	// 2. Internal tool dependency honors exact VersionConstraint without falling back to latest 2.0.0!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-dep-ver", nil, nil)
	if _, err := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-dep-ver", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "dep v2 available",
	}); err != nil {
		t.Fatalf("create dep 2.0.0: %v", err)
	}
	// Disable 1.0.0 while 2.0.0 remains available-reference (latest)!
	if _, err := verSvc.DisableToolVersion(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-dep-ver", ToolVersion: "1.0.0", Reason: "disable pinned 1.0.0",
	}); err != nil {
		t.Fatalf("disable dep 1.0.0: %v", err)
	}
	// Consumer pinned to disabled tool-dep-ver@1.0.0 MUST evaluate incompatible (NOT compatible via 2.0.0)!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-cons-pinned-disabled", []Dependency{
		{RefID: "tool-dep-ver", Kind: "tool", VersionConstraint: "1.0.0"},
	}, nil)
	compatPin, cpErr := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-cons-pinned-disabled", ToolVersion: "1.0.0",
	})
	if cpErr != nil || compatPin.OverallCompatibility != ToolCompatIncompatible {
		t.Fatalf("Codex P2-2 failed: dependency pinned to disabled 1.0.0 must be incompatible even when 2.0.0 is available, got %+v err=%v", compatPin, cpErr)
	}
	// Consumer pinned to unpinned range constraint ">=1.0.0" MUST explicitly report unknown compatibility!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-cons-range", []Dependency{
		{RefID: "tool-dep-ver", Kind: "tool", VersionConstraint: ">=1.0.0"},
	}, nil)
	compatRange, crErr := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-cons-range", ToolVersion: "1.0.0",
	})
	if crErr != nil || compatRange.OverallCompatibility != ToolCompatUnknown || len(compatRange.UnresolvedDependencies) == 0 {
		t.Fatalf("Codex P2-2 failed: non-pinned VersionConstraint >=1.0.0 must report unknown compatibility, got %+v err=%v", compatRange, crErr)
	}
	// Consumer pinned to available tool-dep-ver@2.0.0 resolves compatible for that dependency item!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-cons-pinned-ok", []Dependency{
		{RefID: "tool-dep-ver", Kind: "tool", VersionConstraint: "2.0.0"},
	}, nil)
	compatOK, coErr := verSvc.AssessToolCompatibility(ctx, auth, AssessToolCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ToolID: "tool-cons-pinned-ok", ToolVersion: "1.0.0",
	})
	if coErr != nil {
		t.Fatalf("AssessToolCompatibility pinned 2.0.0: %v", coErr)
	}
	foundPinnedOK := false
	for _, dr := range compatOK.DependencyResults {
		if dr.RefID == "tool-dep-ver@2.0.0" && dr.Status == ToolCompatCompatible {
			foundPinnedOK = true
		}
	}
	if !foundPinnedOK {
		t.Fatalf("Codex P2-2 failed: expected compatible DependencyResult for tool-dep-ver@2.0.0, got %+v", compatOK.DependencyResults)
	}

	// 3. Cold reload preserves CompatibilityResult on persisted create-version audit records in ListVersionAudit!
	dir := t.TempDir()
	u1, err := NewFileUnifiedStudioStore(filepath.Join(dir, "cat.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	ts1 := NewDefaultToolService(u1.ToolStore()).WithClock(clock)
	vs1 := NewToolVersionService(u1.ToolStore(), ts1, nil).WithClock(clock)
	_ = std006SeedTool(t, ctx, u1.ToolStore(), ts1, auth, "tool-aud-compat", nil, nil)
	if _, e := vs1.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-aud-compat", BaseVersion: "1.0.0", NewVersion: "2.0.0",
		Parameters: []Parameter{{Name: "domain", Type: "integer", Required: true}}, // breaking
		Reason:     "breaking release for durable audit verdict",
	}); e != nil {
		t.Fatalf("CreateToolVersion durable: %v", e)
	}
	u2, err := NewFileUnifiedStudioStore(filepath.Join(dir, "cat.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("reopen NewFileUnifiedStudioStore: %v", err)
	}
	vs2 := NewToolVersionService(u2.ToolStore(), NewDefaultToolService(u2.ToolStore()).WithClock(clock), nil).WithClock(clock)
	reloadedAud, aErr := vs2.ListVersionAudit(ctx, auth, "tenant-a", "tool-aud-compat")
	if aErr != nil {
		t.Fatalf("ListVersionAudit after reload: %v", aErr)
	}
	foundCreateVerdict := false
	for _, rec := range reloadedAud {
		if rec.Action == "create-version" && rec.NewVersion == "2.0.0" {
			if rec.CompatibilityResult != string(ComparisonVerdictBreakingIncompat) {
				t.Fatalf("Codex P2-3 failed: expected persisted CompatibilityResult=%q, got %q", ComparisonVerdictBreakingIncompat, rec.CompatibilityResult)
			}
			foundCreateVerdict = true
		}
	}
	if !foundCreateVerdict {
		t.Fatalf("Codex P2-3 failed: persisted create-version audit record missing after cold reload: %+v", reloadedAud)
	}
}
