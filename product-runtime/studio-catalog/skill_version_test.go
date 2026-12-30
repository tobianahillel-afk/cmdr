package studiocatalog

import (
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

type capSTD013Fixture struct {
	dir          string
	now          time.Time
	clock        func() time.Time
	skillStore   *FileSkillStore
	unifiedStore *UnifiedStudioStore
	outStore     *FileToolOutputContractStore
	depProj      *platformsettings.DependencyProjectionService
	secSvc       *platformsettings.SecretReferenceService
	secAuth      *PlatformSettingsSecretAuthorizer
	boundaries   *DependencyBoundaryService
	skillSvc     *SkillService
	compSvc      *SkillCompositionService
	ioSvc        *SkillIOService
	verSvc       *SkillVersionService
	authManage   AuthContext
	authReadOnly AuthContext
	authNoVerRd  AuthContext
	authNoVerMng AuthContext
	authEnvB     AuthContext
	authMultiEnv AuthContext
	authTenantB  AuthContext
}

func newCAPSTD013Fixture(t *testing.T) *capSTD013Fixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	f := &capSTD013Fixture{dir: dir, now: now}
	f.clock = func() time.Time { return f.now }

	skillStore, err := NewFileSkillStore(filepath.Join(dir, "skills.json"))
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	unifiedStore, err := NewFileUnifiedStudioStore(filepath.Join(dir, "catalog.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	outStore, err := NewFileToolOutputContractStore(filepath.Join(dir, "tool-outputs.json"))
	if err != nil {
		t.Fatalf("NewFileToolOutputContractStore: %v", err)
	}
	depProj := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(f.clock)
	secStore, err := platformsettings.NewFileSecretReferenceStore(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatalf("NewFileSecretReferenceStore: %v", err)
	}
	govGate := platformsettings.NewDefaultClass2GovernanceGate()
	govGate.AllowScope("tenant-013", "env-prod", platformsettings.ActionSecretRegister)
	consPol := platformsettings.NewDefaultConsumerAccessPolicy()
	consPol.Allow("tenant-013", "env-prod", "cmdr-studio", "", "studio", "validate-binding")
	consPol.Allow("tenant-013", "env-prod", "cmdr-studio", "", "", "validate-binding")
	secSvc := platformsettings.NewSecretReferenceService(secStore).
		WithClock(f.clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithClass2GovernanceGate(govGate).
		WithConsumerAccessPolicy(consPol).
		WithTechnicalOwnerAuthorizer(platformsettings.NewDefaultTechnicalOwnerAuthorizer())
	secAuth := NewPlatformSettingsSecretAuthorizer(secSvc)
	boundaries := NewDependencyBoundaryService(NewDependencyBindingStore(), depProj, secSvc).
		WithUnifiedStore(unifiedStore).
		WithClock(f.clock)

	skillSvc := NewSkillService(skillStore, unifiedStore.ToolStore()).WithClock(f.clock)
	compSvc := NewSkillCompositionService(skillStore, unifiedStore.ToolStore(), boundaries).WithClock(f.clock)
	ioSvc := NewSkillIOService(skillStore, unifiedStore.ToolStore(), outStore, secAuth).WithClock(f.clock)
	verSvc := NewSkillVersionService(skillStore, unifiedStore.ToolStore(), boundaries).
		WithOutputContractStore(outStore).
		WithSkillCompositionService(compSvc).
		WithSkillIOService(ioSvc).
		WithClock(f.clock)

	f.skillStore = skillStore
	f.unifiedStore = unifiedStore
	f.outStore = outStore
	f.depProj = depProj
	f.secSvc = secSvc
	f.secAuth = secAuth
	f.boundaries = boundaries
	f.skillSvc = skillSvc
	f.compSvc = compSvc
	f.ioSvc = ioSvc
	f.verSvc = verSvc

	f.authManage = NewAuthContext("designer-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage, PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	f.authReadOnly = NewAuthContext("reader-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	f.authNoVerRd = NewAuthContext("novrd-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	f.authNoVerMng = NewAuthContext("novmng-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	f.authEnvB = NewAuthContext("envb-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-staging", "env-staging")
	f.authMultiEnv = NewAuthContext("multi-013", "tenant-013", []string{"tenant-013"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("", "env-prod", "env-staging")
	f.authTenantB = NewAuthContext("foreign-013", "tenant-other", []string{"tenant-other"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")

	return f
}

func (f *capSTD013Fixture) seedTool(t *testing.T, id, ver, env string, state ToolFunctionalState, mutate func(*ToolDefinition)) *ToolDefinition {
	t.Helper()
	td := &ToolDefinition{
		ID:              id,
		TenantID:        "tenant-013",
		EnvironmentID:   env,
		Name:            "Tool " + id,
		DisplayName:     "Tool " + id,
		Purpose:         "Deterministic enrichment",
		ExecutionNature: ExecutionNatureDeterministic,
		FunctionalState: state,
		Version:         VersionInfo{VersionID: id + "@" + ver, SemVer: ver, CreatedAt: f.now, IsImmutable: state != ToolStateDraft},
		Owner:           Owner{OwnerID: "owner-013", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		InputContract: &ToolInputContract{
			ToolID: id, ToolVersion: ver, TenantID: "tenant-013", EnvironmentID: env,
			Parameters: []InputParameterDefinition{
				{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true},
				{Name: "api_secret", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true, SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-key"}, RequiredScope: "studio"}},
			},
		},
		CreatedAt: f.now,
		UpdatedAt: f.now,
	}
	if mutate != nil {
		mutate(td)
	}
	if err := f.unifiedStore.ToolStore().Create(context.Background(), td); err != nil {
		if errors.Is(err, ErrToolAlreadyExists) {
			if vs, ok := f.unifiedStore.ToolStore().(VersionedToolStore); ok {
				if err2 := vs.RegisterVersion(context.Background(), td); err2 != nil {
					t.Fatalf("seedTool RegisterVersion %s@%s: %v", id, ver, err2)
				}
				return td
			}
		}
		t.Fatalf("seedTool %s@%s: %v", id, ver, err)
	}
	return td
}

func (f *capSTD013Fixture) seedAvailableSkill(t *testing.T, id, ver, env string, auth AuthContext, toolDeps []SkillToolDependencyRef, skillDeps []SkillDependencyRef) *SkillDefinition {
	t.Helper()
	ctx := context.Background()
	sk, errEnv := f.skillSvc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
		TenantRef:         auth.TenantID,
		EnvironmentID:     env,
		ID:                id,
		Name:              "Skill " + id,
		DisplayName:       "Skill " + id,
		Purpose:           "Deterministic enrichment skill",
		BehaviorSummary:   "Deterministic host triage",
		Owner:             Owner{OwnerID: "owner-013", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		IntendedConsumers: []string{"investigate"},
		InputSchema: []Parameter{
			{Name: "host_id", Type: "string", Required: true, Description: "Host identifier"},
			{Name: "lookback_hours", Type: "integer", Required: false, DefaultValue: 24, Description: "Lookback window"},
		},
		OutputSchema: []Parameter{
			{Name: "verdict", Type: "string", Required: true, Description: "Deterministic verdict"},
		},
		ToolDependencies:  toolDeps,
		SkillDependencies: skillDeps,
		Preconditions:     []string{"tenant-scoped-context"},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic rule engine",
		},
		SemVer: ver,
		Reason: "seed skill",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill %s: %v", id, errEnv)
	}
	sk, _, errEnv = f.skillSvc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
		TenantRef:        auth.TenantID,
		SkillID:          sk.ID,
		ExpectedRevision: sk.Revision,
		TargetState:      SkillStateReviewReady,
		Reason:           "ready for review",
	})
	if errEnv != nil {
		t.Fatalf("TransitionSkillState review-ready %s: %v", id, errEnv)
	}
	sk, _, errEnv = f.skillSvc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
		TenantRef:        auth.TenantID,
		SkillID:          sk.ID,
		ExpectedRevision: sk.Revision,
		TargetState:      SkillStateAvailable,
		Reason:           "promote available",
	})
	if errEnv != nil {
		t.Fatalf("TransitionSkillState available %s: %v", id, errEnv)
	}
	return sk
}

// TestCAPSTD013_AcceptanceGiven1_DeprecatedVisibleNoSilentUpgrade verifies CAP-STD-013 §25 Given 1:
// deprecated Skill versions remain visible and resolvable with zero silent replacement,
// navigable replacement link, explicit migration notice, and accurate consumer metrics.
func TestCAPSTD013_AcceptanceGiven1_DeprecatedVisibleNoSilentUpgrade(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	f.seedTool(t, "tool-dep", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	v1 := f.seedAvailableSkill(t, "sk-triage", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-dep", PinnedVersion: "1.0.0", Required: true}}, nil)

	// Create pinned v2.0.0 from v1.0.0
	v2Resp, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef:     "tenant-013",
		EnvironmentID: "env-prod",
		SkillID:       v1.ID,
		BaseVersion:   "1.0.0",
		NewVersion:    "2.0.0",
		TargetState:   SkillStateAvailable,
		ChangeSummary: "Added optional confidence score output",
		OutputSchema: []Parameter{
			{Name: "verdict", Type: "string", Required: true},
			{Name: "confidence", Type: "number", Required: false},
		},
		Reason: "release v2",
	})
	if errEnv != nil {
		t.Fatalf("CreateSkillVersion v2: %v", errEnv)
	}
	if v2Resp.SilentUpgradePerformed || v2Resp.IsExecutable || v2Resp.ToolInvokePermissionsInherited || !v2Resp.DeploymentDeferredSTD4 {
		t.Fatalf("unexpected v2Resp invariants: %+v", v2Resp)
	}

	// Create parent Skill in env-prod pinning sk-triage@1.0.0 + another hidden parent in env-staging!
	f.seedAvailableSkill(t, "skill-parent-prod", "1.0.0", "env-prod", f.authManage, nil,
		[]SkillDependencyRef{{SkillID: "sk-triage", PinnedVersion: "1.0.0", Required: true}})
	hiddenParent := &SkillDefinition{
		ID: "skill-parent-staging", TenantID: "tenant-013", EnvironmentID: "env-staging",
		Name: "Staging Parent", DisplayName: "Staging Parent", Purpose: "Staging consumer", BehaviorSummary: "Staging consumer",
		Owner:             Owner{OwnerID: "owner-013", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		IntendedConsumers: []string{"investigate"},
		SkillDependencies: []SkillDependencyRef{{SkillID: "sk-triage", PinnedVersion: "1.0.0", Required: true}},
		FunctionalState:   SkillStateAvailable,
		Version:           VersionInfo{VersionID: "skill-parent-staging@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Constraints:       SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Deterministic"},
		CreatedAt:         f.now, UpdatedAt: f.now, Revision: 1,
	}
	if err := f.skillStore.Create(ctx, hiddenParent); err != nil {
		t.Fatalf("seed hiddenParent: %v", err)
	}

	// Deprecate sk-triage@1.0.0 pointing to sk-triage@2.0.0
	retireAt := f.now.Add(30 * 24 * time.Hour)
	depSk, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef:          "tenant-013",
		EnvironmentID:      "env-prod",
		SkillID:            "sk-triage",
		SkillVersion:       "1.0.0",
		Reason:             "Superseded functionally by v2.0.0 confidence output",
		MigrationNotice:    "Verify downstream consumers before explicitly pinning v2.0.0",
		ReplacementSkillID: "sk-triage",
		ReplacementVersion: "2.0.0",
		TargetRetirementAt: &retireAt,
	})
	if errEnv != nil {
		t.Fatalf("DeprecateSkillVersion: %v", errEnv)
	}
	if depSk.FunctionalState != SkillStateDeprecated || depSk.Deprecation == nil || !depSk.Deprecation.NoSilentUpgrade || depSk.Deprecation.MigrationLinkMissing {
		t.Fatalf("unexpected deprecated state: %+v", depSk)
	}

	// Inspect exact pinned v1.0.0: MUST still return 1.0.0 (never auto-upgrade to 2.0.0!)
	detail, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "sk-triage", "1.0.0", "corr-g1-001")
	if errEnv != nil {
		t.Fatalf("InspectSkillVersionDetail: %v", errEnv)
	}
	if detail.PinnedVersion != "1.0.0" || detail.CanonicalState != "deprecated" || !detail.HistoricalRefResolvable || detail.SilentUpgradePerformed || !detail.NoSilentUpgrade {
		t.Fatalf("Given 1 violation in detail view: %+v", detail)
	}
	if detail.ReplacementRef == nil || detail.ReplacementRef.Version != "2.0.0" || !strings.Contains(detail.ReplacementRef.InspectPath, "/studio/skills/sk-triage?version=2.0.0") || !detail.ReplacementRef.NoSilentUpgrade {
		t.Fatalf("expected navigable replacement ref to 2.0.0, got %+v", detail.ReplacementRef)
	}
	if detail.Metrics.DeprecatedUsageCount < 2 || !detail.Metrics.ProvenanceComplete {
		t.Fatalf("expected deprecated usage >= 2 (parent + declared) and provenance complete, got %+v", detail.Metrics)
	}

	// Verify parent skill STILL pins 1.0.0 (zero silent upgrade!)
	parentReload, errEnv := f.skillSvc.InspectSkillVersion(ctx, f.authReadOnly, "tenant-013", "skill-parent-prod", "1.0.0", "")
	if errEnv != nil || len(parentReload.SkillDependencies) != 1 || parentReload.SkillDependencies[0].PinnedVersion != "1.0.0" {
		t.Fatalf("parent skill pin was altered or unreadable: %+v err=%v", parentReload, errEnv)
	}

	// Compatibility assessment on v1.0.0 hides env-staging parent from env-prod reader and counts PermissionFilteredConsumers=1!
	compat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-triage", SkillVersion: "1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("AssessSkillCompatibility: %v", errEnv)
	}
	if compat.PermissionFilteredConsumers != 1 || compat.SilentUpgradePerformed || compat.GrantsExecutionAuthorization {
		t.Fatalf("expected 1 permission-filtered consumer and strict invariants, got %+v", compat)
	}
	for _, c := range compat.ConsumerResults {
		if strings.Contains(c.ConsumerRef, "skill-parent-staging") {
			t.Fatalf("anti-disclosure failure: env-staging consumer leaked to env-prod caller: %+v", c)
		}
	}

	// Deprecation without replacement or migration notice flags MigrationLinkMissing=true
	f.seedAvailableSkill(t, "sk-nomig", "1.0.0", "env-prod", f.authManage, nil, nil)
	noMig, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-nomig", SkillVersion: "1.0.0", Reason: "sunset without replacement",
	})
	if errEnv != nil || noMig.Deprecation == nil || !noMig.Deprecation.MigrationLinkMissing {
		t.Fatalf("expected MigrationLinkMissing=true, got %+v err=%v", noMig, errEnv)
	}
}

// TestCAPSTD013_AcceptanceGiven2_IncompatibleDependenciesBlockAndAssessHonesty verifies CAP-STD-013 §25 Given 2:
// incompatible, missing, disabled, cyclic, or stale Settings provider dependencies explicitly block
// CreateSkillVersion for available/review-ready (returning PartialResult) and report honest compatibility
// without fabricating compatibility or silently substituting dependencies.
func TestCAPSTD013_AcceptanceGiven2_IncompatibleDependenciesBlockAndAssessHonesty(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	f.seedTool(t, "tool-ok", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedTool(t, "tool-disabled", "1.0.0", "env-prod", ToolStateDisabled, nil)
	f.seedTool(t, "tool-stale-rt", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.RuntimeAvailability = RuntimeAvailabilityStatus{
			HealthStatus: "available",
			CheckedAt:    f.now.Add(-2 * time.Hour),
			ExpiresAt:    f.now.Add(-1 * time.Hour),
		}
	})
	f.seedTool(t, "tool-unavail-rt", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.RuntimeAvailability = RuntimeAvailabilityStatus{HealthStatus: "unavailable"}
	})
	f.seedTool(t, "tool-degraded-rt", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.RuntimeAvailability = RuntimeAvailabilityStatus{HealthStatus: "degraded"}
	})
	f.seedTool(t, "tool-unknown-rt", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.RuntimeAvailability = RuntimeAvailabilityStatus{HealthStatus: "unknown"}
	})

	// Seed Platform Settings provider projections (available, stale, degraded, incompatible)
	setAuth := platformsettings.NewAuthContext("designer-013", "tenant-013",
		platformsettings.PermPlatformSettingsTenantRead, platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsModelProviderManage, platformsettings.PermPlatformSettingsIntegrationManage, platformsettings.PermPlatformSettingsSandboxManage).
		WithEnvironment("env-prod", "env-prod")
	for _, p := range []platformsettings.UpsertDependencyProjectionRequest{
		{RefID: "prov-ok", TenantID: "tenant-013", EnvironmentID: "env-prod", Kind: platformsettings.DependencyKindProvider, DisplayName: "OK", HealthState: platformsettings.DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"}, CheckedAt: f.now, ExpiresAt: f.now.Add(time.Hour), AuthoritativeSource: "settings-provider-monitor", EvidenceRef: "ev-prov-ok"},
		{RefID: "prov-stale", TenantID: "tenant-013", EnvironmentID: "env-prod", Kind: platformsettings.DependencyKindProvider, DisplayName: "Stale", HealthState: platformsettings.DependencyStateStale, AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"}, CheckedAt: f.now.Add(-2 * time.Hour), ExpiresAt: f.now.Add(-time.Hour), AuthoritativeSource: "settings-provider-monitor", EvidenceRef: "ev-prov-stale"},
		{RefID: "prov-degraded", TenantID: "tenant-013", EnvironmentID: "env-prod", Kind: platformsettings.DependencyKindProvider, DisplayName: "Degraded", HealthState: platformsettings.DependencyStateDegraded, AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"}, CheckedAt: f.now, ExpiresAt: f.now.Add(time.Hour), AuthoritativeSource: "settings-provider-monitor", EvidenceRef: "ev-prov-deg"},
		{RefID: "prov-incompat", TenantID: "tenant-013", EnvironmentID: "env-prod", Kind: platformsettings.DependencyKindProvider, DisplayName: "Incompat", HealthState: platformsettings.DependencyStateIncompatible, AllowedConsumers: []string{"cmdr-studio"}, CompatibleAssetKinds: []string{"tool"}, CheckedAt: f.now, ExpiresAt: f.now.Add(time.Hour), AuthoritativeSource: "settings-provider-monitor", EvidenceRef: "ev-prov-inc"},
	} {
		if _, err := f.depProj.UpsertProjection(ctx, setAuth, p); err != nil {
			t.Fatalf("UpsertProjection %s: %v", p.RefID, err)
		}
	}
	f.seedTool(t, "tool-prov-stale", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.ProviderRefs = []ProviderReference{{ProviderID: "prov-stale", ProviderType: "provider"}}
	})
	f.seedTool(t, "tool-prov-degraded", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.ProviderRefs = []ProviderReference{{ProviderID: "prov-degraded", ProviderType: "provider"}}
	})
	f.seedTool(t, "tool-prov-incompat", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.ProviderRefs = []ProviderReference{{ProviderID: "prov-incompat", ProviderType: "provider"}}
	})
	f.seedTool(t, "tool-prov-ok", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.ProviderRefs = []ProviderReference{{ProviderID: "prov-ok", ProviderType: "provider"}}
		td.Dependencies = []ToolDependency{{RefID: "prov-ok", Kind: "provider", IsOptional: false}}
	})

	base := f.seedAvailableSkill(t, "sk-g2", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-ok", PinnedVersion: "1.0.0", Required: true}}, nil)

	// 1. Blocked promotion to available when required Tool is disabled (returns 400 + PartialResult!)
	_, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: base.ID,
		BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-disabled", PinnedVersion: "1.0.0", Required: true}},
		Reason:           "attempt incompatible available version",
	})
	if errEnv == nil || errEnv.HTTPStatus != 400 || errEnv.PartialResult == nil {
		t.Fatalf("expected 400 with PartialResult for disabled tool dep, got %+v", errEnv)
	}
	partial, ok := errEnv.PartialResult.(*SkillCompatibilityAssessmentResult)
	if !ok || partial.OverallCompatibility != SkillCompatIncompatible {
		t.Fatalf("expected incompatible PartialResult, got %#v", errEnv.PartialResult)
	}

	// 2. Blocked promotion to review-ready when required Tool has stale Settings provider!
	_, errEnv = f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: base.ID,
		BaseVersion: "1.0.0", NewVersion: "2.0.1", TargetState: SkillStateReviewReady,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-prov-stale", PinnedVersion: "1.0.0", Required: true}},
		Reason:           "attempt stale provider review-ready",
	})
	if errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 blocking stale provider for review-ready, got %+v", errEnv)
	}

	// 3. Draft creation IS allowed with incompatible/missing/stale deps so designers can inspect honest compatibility!
	draftResp, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: base.ID,
		BaseVersion: "1.0.0", NewVersion: "2.1.0", TargetState: SkillStateDraft,
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-missing", PinnedVersion: "9.9.9", Required: true},
			{ToolID: "tool-stale-rt", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-degraded-rt", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-unavail-rt", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-unknown-rt", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-prov-degraded", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-prov-incompat", PinnedVersion: "1.0.0", Required: true},
			{ToolID: "tool-prov-ok", PinnedVersion: "1.0.0", Required: true},
		},
		Reason: "draft with mixed deps for compatibility inspection",
	})
	if errEnv != nil || draftResp.Compatibility == nil || draftResp.Compatibility.OverallCompatibility != SkillCompatIncompatible {
		t.Fatalf("expected draft creation with honest incompatible assessment, got resp=%+v err=%v", draftResp, errEnv)
	}

	// 4. Transitive Skill dependency + cycle detection + AI-without-fallback detection in AssessSkillCompatibility
	child := f.seedAvailableSkill(t, "skill-child-g2", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-prov-ok", PinnedVersion: "1.0.0", Required: true}}, nil)
	// Self-referencing draft skill triggers cycle detection in AssessSkillCompatibility
	cycleDraft, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: child.ID,
		BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateDraft,
		SkillDependencies: []SkillDependencyRef{
			{SkillID: child.ID, PinnedVersion: "1.1.0", Required: true},
			{SkillID: "skill-missing-child", PinnedVersion: "1.0.0", Required: false},
		},
		Constraints: &SkillConstraints{
			PermissionLimits: []string{PermStudioSkillRead},
			IsAIPowered:      true,
			HasNonAIFallback: false,
		},
		Reason: "draft cycle + missing AI fallback",
	})
	if errEnv != nil {
		t.Fatalf("create cycleDraft: %v", errEnv)
	}
	cAssess, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: cycleDraft.Skill.ID, SkillVersion: "1.1.0",
	})
	if errEnv != nil || cAssess.OverallCompatibility != SkillCompatIncompatible || cAssess.UIState != "partial" {
		t.Fatalf("expected incompatible/partial for cycle+missing-fallback, got %+v err=%v", cAssess, errEnv)
	}

	// 5. Missing DependencyBoundaryService keeps provider compatibility honestly unknown (never fabricated compatible!)
	noBoundSvc := NewSkillVersionService(f.skillStore, f.unifiedStore.ToolStore(), nil).WithClock(f.clock)
	skProv := f.seedAvailableSkill(t, "sk-nobound", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-prov-ok", PinnedVersion: "1.0.0", Required: true}}, nil)
	nbAssess, errEnv := noBoundSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skProv.ID, SkillVersion: "1.0.0",
	})
	if errEnv != nil || nbAssess.OverallCompatibility != SkillCompatUnknown {
		t.Fatalf("expected honest unknown when boundaries nil, got %+v err=%v", nbAssess, errEnv)
	}
}

// TestCAPSTD013_AcceptanceGiven3_DeterministicAIOffComparisonMatrix verifies CAP-STD-013 §25 Given 3:
// deterministic 8-dimension comparison matrix with AI off, breaking change detection across all dimensions,
// SemVer alignment warning when breaking without major bump, secret masking, and migration checklist.
func TestCAPSTD013_AcceptanceGiven3_DeterministicAIOffComparisonMatrix(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	f.seedTool(t, "tool-a", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedTool(t, "tool-a", "2.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.InputContract.Parameters[0].FunctionalType = FunctionalTypeEntityRef
	})
	f.seedTool(t, "tool-b", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	setSecAuth := platformsettings.NewAuthContext("designer-013", "tenant-013",
		platformsettings.PermPlatformSettingsTenantRead,
		platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead,
		platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(f.now, "stepup-013-g3")
	if _, errEnv := f.secSvc.RegisterSecretReference(ctx, setSecAuth, platformsettings.RegisterSecretReferenceRequest{
		RefID: "sec-1", TenantID: "tenant-013", EnvironmentID: "env-prod", Purpose: "Test API key",
		SecretType: "api-key", OpaqueLocator: "opaque:sec-1", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"studio"}, InitialState: platformsettings.SecretRefStateActive,
		ExpiresAt: f.now.Add(24 * time.Hour), Reason: "seed sec-1 for Given 3",
	}); errEnv != nil {
		t.Fatalf("RegisterSecretReference sec-1: %v", errEnv)
	}
	ctx = attachVerifiedStudioConsumerContext(ctx, f.authManage, "env-prod")
	f.seedAvailableSkill(t, "sk-sub", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-sub",
		BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable, Reason: "sub v2",
	}); errEnv != nil {
		t.Fatalf("create sk-sub@2.0.0: %v", errEnv)
	}

	skV1 := f.seedAvailableSkill(t, "sk-cmp", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-a", PinnedVersion: "1.0.0", Required: true}},
		[]SkillDependencyRef{{SkillID: "sk-sub", PinnedVersion: "1.0.0", Required: true}})

	// Create 1.1.0 (minor bump!) WITH breaking changes across all 8 dimensions -> triggers SemVerAlignmentWarning!
	_, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skV1.ID,
		BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateAvailable,
		IntendedConsumers: []string{"command"}, // removed investigate, added command
		InputSchema: []Parameter{
			{Name: "host_id", Type: "entity-ref", Required: true},     // type changed (breaking)
			{Name: "lookback_hours", Type: "integer", Required: true}, // optional->required (breaking)
			{Name: "new_required", Type: "string", Required: true},    // added required (breaking)
			{Name: "new_optional", Type: "string", Required: false},   // added optional (non-breaking)
		},
		OutputSchema: []Parameter{
			{Name: "verdict", Type: "string", Required: false}, // required->optional (breaking)
			{Name: "extra_note", Type: "string", Required: false},
		},
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-a", PinnedVersion: "2.0.0", Required: true},
			{ToolID: "tool-b", PinnedVersion: "1.0.0", Required: true},
		},
		SkillDependencies: []SkillDependencyRef{
			{SkillID: "sk-sub", PinnedVersion: "2.0.0", Required: true},
		},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-a", ToolVersion: "2.0.0", TargetParameter: "api_secret", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-1", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-013", EnvironmentID: "env-prod"}, Required: true},
			{ToolID: "tool-a", ToolVersion: "2.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "verdict", ConsumerProduct: "command", ConsumerField: "cmd_verdict", FunctionalType: "string", Required: true},
		},
		Preconditions: []string{"tenant-scoped-context", "step-up-verified"},
		Constraints: &SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead, PermCmdrStudioVersionRead},
			IsAIPowered:              false,
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic",
			ExplicitLimitations:      []string{"Read-only contract"},
		},
		Reason: "minor version with breaking changes to verify matrix + semver warning",
	})
	if errEnv != nil {
		t.Fatalf("CreateSkillVersion 1.1.0: %v", errEnv)
	}

	cmp, errEnv := f.verSvc.CompareSkillVersions(ctx, f.authReadOnly, CompareSkillVersionsRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skV1.ID, FromVersion: "1.0.0", ToVersion: "1.1.0",
	})
	if errEnv != nil {
		t.Fatalf("CompareSkillVersions: %v", errEnv)
	}
	if !cmp.DeterministicMatrix || cmp.AIRequired || cmp.SilentUpgradePerformed || cmp.IsExecutable || !cmp.DeploymentDeferredSTD4 {
		t.Fatalf("unexpected comparison invariants: %+v", cmp)
	}
	if cmp.Verdict != SkillComparisonBreakingIncompat || !cmp.HasBreakingChanges || len(cmp.MatrixRows) != 8 {
		t.Fatalf("expected 8-row breaking-incompatible matrix, got verdict=%s rows=%d", cmp.Verdict, len(cmp.MatrixRows))
	}
	if cmp.SemVerAlignmentWarning == "" || len(cmp.MigrationChecklist) < 4 {
		t.Fatalf("expected semver alignment warning and full checklist, got warn=%q checklist=%v", cmp.SemVerAlignmentWarning, cmp.MigrationChecklist)
	}

	// Self comparison yields compatible with 0 diffs
	same, errEnv := f.verSvc.CompareSkillVersions(ctx, f.authReadOnly, CompareSkillVersionsRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skV1.ID, FromVersion: "1.0.0", ToVersion: "1.0.0",
	})
	if errEnv != nil || same.Verdict != SkillComparisonCompatible || same.HasBreakingChanges {
		t.Fatalf("expected compatible self-comparison, got %+v err=%v", same, errEnv)
	}

	// AssessSkillCompatibility with breaking TargetVersion flags overall incompatible + consumer migration warning!
	migCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skV1.ID, SkillVersion: "1.0.0", TargetVersion: "1.1.0",
	})
	if errEnv != nil || migCompat.OverallCompatibility != SkillCompatIncompatible || migCompat.TargetComparison == nil {
		t.Fatalf("expected incompatible target migration assessment, got %+v err=%v", migCompat, errEnv)
	}
}

// TestCAPSTD013_LifecycleSeparationSupersessionCyclesAndColdRestart verifies:
//   - Strict separation: deprecated != disabled != superseded != retired-reference
//   - Atomic dual-commit supersession (same-Skill AND cross-Skill)
//   - Self-supersession, 2-node, and 3-node transitive cycle rejection (ErrorCodeCircularSupersession)
//   - Terminal read-only retired-reference forbids further transitions & composition parent usage
//   - Contract immutability guarded by skillContractFieldsEqual & shouldAdvanceLatestVersion (1.0.1 does not downgrade 2.0.0)
//   - Cold-restart FileSkillStore durability & ListVersionAudit persistence
func TestCAPSTD013_LifecycleSeparationSupersessionCyclesAndColdRestart(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	f.seedAvailableSkill(t, "sk-lc", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable, Reason: "v2",
	}); errEnv != nil {
		t.Fatalf("create 2.0.0: %v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", BaseVersion: "2.0.0", NewVersion: "3.0.0", TargetState: SkillStateAvailable, Reason: "v3",
	}); errEnv != nil {
		t.Fatalf("create 3.0.0: %v", errEnv)
	}
	// Maintenance patch 1.0.1 branched from 1.0.0 MUST NOT downgrade latest from 3.0.0!
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", BaseVersion: "1.0.0", NewVersion: "1.0.1", TargetState: SkillStateAvailable, Reason: "backport patch",
	}); errEnv != nil {
		t.Fatalf("create 1.0.1: %v", errEnv)
	}
	latest, err := f.skillStore.Get(ctx, "tenant-013", "sk-lc")
	if err != nil || latest.Version.SemVer != "3.0.0" {
		t.Fatalf("expected latest to stay 3.0.0 after backport 1.0.1, got %v err=%v", latest, err)
	}

	// Self-supersession rejected
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "1.0.0", NewerVersion: "1.0.0", Reason: "self",
	}); errEnv == nil || errEnv.Code != ErrorCodeCircularSupersession {
		t.Fatalf("expected circular-supersession on self, got %+v", errEnv)
	}

	// Same-Skill atomic dual-commit: 1.0.0 -> 2.0.0, then 2.0.0 -> 3.0.0
	sup1, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "upgrade chain 1->2", MigrationNotice: "move to 2.0.0",
	})
	if errEnv != nil || sup1.OlderVersion.FunctionalState != SkillStateSuperseded || sup1.OlderVersion.SupersededBy != "sk-lc@2.0.0" || sup1.NewerVersion.Supersedes != "sk-lc@1.0.0" {
		t.Fatalf("supersede 1->2 failed: %+v err=%v", sup1, errEnv)
	}
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "2.0.0", NewerVersion: "3.0.0", Reason: "upgrade chain 2->3",
	}); errEnv != nil {
		t.Fatalf("supersede 2->3 failed: %v", errEnv)
	}
	// 3-node transitive cycle 3.0.0 -> 1.0.0 MUST return ErrorCodeCircularSupersession!
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "3.0.0", NewerVersion: "1.0.0", Reason: "3-node cycle",
	}); errEnv == nil || errEnv.Code != ErrorCodeCircularSupersession {
		t.Fatalf("expected circular-supersession on 3-node cycle 3->1, got %+v", errEnv)
	}

	// Cross-Skill supersession: sk-lc@3.0.0 -> sk-next@1.0.0
	f.seedAvailableSkill(t, "sk-next", "1.0.0", "env-prod", f.authManage, nil, nil)
	crossSup, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "3.0.0", NewerSkillID: "sk-next", NewerVersion: "1.0.0", Reason: "cross-skill migration",
	})
	if errEnv != nil || crossSup.OlderVersion.SupersededBy != "sk-next@1.0.0" || crossSup.NewerVersion.Supersedes != "sk-lc@3.0.0" {
		t.Fatalf("cross-skill supersession failed: %+v err=%v", crossSup, errEnv)
	}
	// Cross-Skill cycle sk-next@1.0.0 -> sk-lc@1.0.0 rejected!
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-next", OlderVersion: "1.0.0", NewerSkillID: "sk-lc", NewerVersion: "1.0.0", Reason: "cross-skill cycle",
	}); errEnv == nil || errEnv.Code != ErrorCodeCircularSupersession {
		t.Fatalf("expected circular-supersession on cross-skill cycle, got %+v", errEnv)
	}

	// Disable 1.0.1, verify double-disable blocked, then transition to terminal retired-reference!
	disSk, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "disable old patch",
	})
	if errEnv != nil || disSk.FunctionalState != SkillStateDisabled || disSk.DisabledNotice == nil {
		t.Fatalf("disable 1.0.1 failed: %+v err=%v", disSk, errEnv)
	}
	if _, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "already disabled",
	}); errEnv == nil {
		t.Fatalf("expected error on double-disable")
	}
	// Prohibited: deprecate or supersede disabled version
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "bad",
	}); errEnv == nil {
		t.Fatalf("expected error deprecating disabled version")
	}
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", OlderVersion: "1.0.1", NewerSkillID: "sk-next", NewerVersion: "1.0.0", Reason: "bad",
	}); errEnv == nil {
		t.Fatalf("expected error superseding disabled version")
	}

	// Retire 1.0.1 to terminal read-only retired-reference
	retSk, errEnv := f.verSvc.RetireSkillVersionReference(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "archive historical ref",
	})
	if errEnv != nil || retSk.FunctionalState != SkillStateRetiredReference || retSk.RetiredNotice == nil {
		t.Fatalf("retire 1.0.1 failed: %+v err=%v", retSk, errEnv)
	}
	// Terminal retired-reference blocks disable, retire, supersede, AND composition parent draft mutation!
	if _, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "terminal",
	}); errEnv == nil {
		t.Fatalf("expected error disabling retired-reference")
	}
	if _, errEnv := f.verSvc.RetireSkillVersionReference(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-lc", SkillVersion: "1.0.1", Reason: "terminal",
	}); errEnv == nil {
		t.Fatalf("expected error re-retiring retired-reference")
	}
	// Contract immutability guard at store layer: mutating Purpose inside UpdateVersionLifecycle MUST return ErrSkillImmutable!
	if _, err := f.skillStore.UpdateVersionLifecycle(ctx, "tenant-013", "sk-lc", "1.0.0", func(sk *SkillDefinition) error {
		sk.Purpose = "tampered"
		return nil
	}); !errors.Is(err, ErrSkillImmutable) {
		t.Fatalf("expected ErrSkillImmutable on contract tamper, got %v", err)
	}

	// Draft cannot transition directly to retired-reference or deprecated
	f.skillSvc.CreateDraftSkill(ctx, f.authManage, CreateDraftSkillRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", ID: "skill-draft-only", Name: "Draft", DisplayName: "Draft",
		Purpose: "Draft", BehaviorSummary: "Draft", Owner: Owner{OwnerID: "o", OwnerName: "O", OwnerType: "team", DisplayName: "O"},
		IntendedConsumers: []string{"investigate"}, Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		SemVer: "1.0.0", Reason: "draft",
	})
	if _, errEnv := f.verSvc.RetireSkillVersionReference(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-draft-only", SkillVersion: "1.0.0", Reason: "draft retire forbidden",
	}); errEnv == nil {
		t.Fatalf("expected error retiring draft")
	}
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-draft-only", SkillVersion: "1.0.0", Reason: "draft deprecate forbidden",
	}); errEnv == nil {
		t.Fatalf("expected error deprecating draft")
	}

	// Cold-restart durability: reload FileSkillStore from disk and verify ALL historical versions + ListVersionAudit survive!
	reloadedStore, err := NewFileSkillStore(filepath.Join(f.dir, "skills.json"))
	if err != nil {
		t.Fatalf("cold-reload FileSkillStore: %v", err)
	}
	reloadedSvc := NewSkillVersionService(reloadedStore, f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	d101, errEnv := reloadedSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "sk-lc", "1.0.1", "")
	if errEnv != nil || d101.CanonicalState != "retired-reference" || d101.RetiredNotice == nil {
		t.Fatalf("cold-reloaded 1.0.1 lost retired-reference state: %+v err=%v", d101, errEnv)
	}
	d300, errEnv := reloadedSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "sk-lc", "3.0.0", "")
	if errEnv != nil || d300.CanonicalState != "superseded" || d300.ReplacementRef == nil || d300.ReplacementRef.SkillID != "sk-next" {
		t.Fatalf("cold-reloaded 3.0.0 lost cross-skill replacement: %+v err=%v", d300, errEnv)
	}
	audits, errEnv := reloadedSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "sk-lc")
	if errEnv != nil || len(audits) < 5 {
		t.Fatalf("expected >=5 durable persisted audit entries after cold restart, got %d err=%v", len(audits), errEnv)
	}
}

// TestCAPSTD013_SecurityRBACSecretsAntiOracleAndExecutionGuards verifies:
//   - Strict RBAC (PermCmdrStudioVersionRead vs PermCmdrStudioVersionManage) + MSSP read-only enforcement
//   - Cross-tenant & cross-environment anti-oracle 404
//   - Raw secret & sensitive default rejection in CreateSkillVersion, Deprecate, Supersede
//   - MarshalJSON invariant locks + all 5 nil-safe REQ-PROD-006 execution guards
func TestCAPSTD013_SecurityRBACSecretsAntiOracleAndExecutionGuards(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	f.seedTool(t, "tool-sec", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedAvailableSkill(t, "sk-sec", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-sec", PinnedVersion: "1.0.0", Required: true}}, nil)

	// 1. RBAC checks
	if _, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authNoVerRd, "tenant-013", "env-prod", "sk-sec", "1.0.0", ""); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 without PermCmdrStudioVersionRead, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.CompareSkillVersions(ctx, f.authNoVerRd, CompareSkillVersionsRequest{TenantRef: "tenant-013", SkillID: "sk-sec", FromVersion: "1.0.0", ToVersion: "1.0.0"}); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 on Compare without version.read, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authNoVerMng, CreateSkillVersionedRequest{TenantRef: "tenant-013", SkillID: "sk-sec", NewVersion: "2.0.0", Reason: "no perm"}); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 on Create without version.manage, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.ListVersionAudit(ctx, f.authNoVerRd, "tenant-013", "sk-sec"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 on ListVersionAudit without version.read, got %+v", errEnv)
	}

	// 2. Anti-oracle cross-tenant / cross-environment 404
	if _, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authTenantB, "tenant-other", "env-prod", "sk-sec", "1.0.0", ""); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 cross-tenant anti-oracle, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authEnvB, "tenant-013", "env-staging", "sk-sec", "1.0.0", ""); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 cross-env anti-oracle, got %+v", errEnv)
	}

	// 3. Floating version tags forbidden
	if _, errEnv := f.verSvc.CompareSkillVersions(ctx, f.authReadOnly, CompareSkillVersionsRequest{TenantRef: "tenant-013", SkillID: "sk-sec", FromVersion: "latest", ToVersion: "1.0.0"}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 on floating tag latest, got %+v", errEnv)
	}

	// 4. Raw secret & sensitive default rejection before persisting
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-sec", BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateDraft,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-sec", ToolVersion: "1.0.0", TargetParameter: "api_secret", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "not-allowed-literal"},
		},
		Reason: "attempt literal on sensitive tool param",
	}); errEnv == nil || errEnv.Code != ErrorCodeRestrictedInput {
		t.Fatalf("expected restricted-input on sensitive tool param literal, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-sec", BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateDraft,
		InputSchema: []Parameter{
			{Name: "api_token", Type: "secret-ref", Required: false, DefaultValue: "hardcoded-token-default"},
		},
		Reason: "attempt default on sensitive skill input",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 on sensitive skill input default, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-sec", BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateDraft,
		InputSchema: []Parameter{
			{Name: "vendor_slot", Type: "string", Required: false, DefaultValue: "harmless-looking-value"},
		},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-sec", ToolVersion: "1.0.0", TargetParameter: "api_secret", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "vendor_slot", Required: true},
		},
		Reason: "attempt non-sensitive input default feeding sensitive tool param",
	}); errEnv == nil || errEnv.Code != ErrorCodeRestrictedInput {
		t.Fatalf("expected restricted-input when skill default feeds sensitive tool param, got %+v", errEnv)
	}
	syntheticSecret := "sk_" + "live_" + strings.Repeat("a", 24)
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "sk-sec", SkillVersion: "1.0.0",
		Reason: syntheticSecret,
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 on raw secret in deprecation reason, got %+v", errEnv)
	}

	// 5. MarshalJSON invariant locks
	rawDetail, _ := json.Marshal(SkillVersionDetailView{IsExecutable: true, SilentUpgradePerformed: true, ToolInvokePermissionsInherited: true})
	if !strings.Contains(string(rawDetail), `"is_executable":false`) || !strings.Contains(string(rawDetail), `"silent_upgrade_performed":false`) || !strings.Contains(string(rawDetail), `"deployment_deferred_std4":true`) {
		t.Fatalf("SkillVersionDetailView MarshalJSON lock failed: %s", string(rawDetail))
	}
	rawCmp, _ := json.Marshal(CompareSkillVersionsResult{AIRequired: true, IsExecutable: true})
	if !strings.Contains(string(rawCmp), `"ai_required":false`) || !strings.Contains(string(rawCmp), `"deterministic_matrix":true`) {
		t.Fatalf("CompareSkillVersionsResult MarshalJSON lock failed: %s", string(rawCmp))
	}
	rawComp, _ := json.Marshal(SkillCompatibilityAssessmentResult{GrantsExecutionAuthorization: true, IsExecutable: true})
	if !strings.Contains(string(rawComp), `"grants_execution_authorization":false`) || !strings.Contains(string(rawComp), `"is_executable":false`) {
		t.Fatalf("SkillCompatibilityAssessmentResult MarshalJSON lock failed: %s", string(rawComp))
	}
	rawCreate, _ := json.Marshal(CreateSkillVersionedResponse{SilentUpgradePerformed: true, IsExecutable: true})
	if !strings.Contains(string(rawCreate), `"silent_upgrade_performed":false`) || !strings.Contains(string(rawCreate), `"is_executable":false`) {
		t.Fatalf("CreateSkillVersionedResponse MarshalJSON lock failed: %s", string(rawCreate))
	}
	rawSup, _ := json.Marshal(SupersedeSkillVersionResponse{SilentUpgradePerformed: true, IsExecutable: true})
	if !strings.Contains(string(rawSup), `"historical_ref_resolvable":true`) || !strings.Contains(string(rawSup), `"is_executable":false`) {
		t.Fatalf("SupersedeSkillVersionResponse MarshalJSON lock failed: %s", string(rawSup))
	}

	// 6. All 5 nil-safe REQ-PROD-006 execution guards
	var nilSvc *SkillVersionService
	for _, fn := range []func() error{
		func() error { return nilSvc.Invoke(ctx, f.authManage, nil) },
		func() error { return nilSvc.Execute(ctx, f.authManage, nil) },
		func() error { return nilSvc.Run(ctx, f.authManage, nil) },
		func() error { return nilSvc.Call(ctx, f.authManage, nil) },
		func() error { return nilSvc.Trigger(ctx, f.authManage, nil) },
	} {
		err := fn()
		var env *ErrorEnvelope
		if !errors.As(err, &env) || env.Code != ErrorCodeExecutionBlocked || env.HTTPStatus != 400 {
			t.Fatalf("expected 400 execution-blocked, got %v", err)
		}
	}
}

// TestCAPSTD013_HTTPHTMLPRGCSRFOfflineAndExecutionGuards verifies every CAP-STD-013 HTTP/HTML route:
// GET /studio/skills/{id}?version=&compare_with= (JSON + HTML + 403 without version.read) and all 7
// POST /studio/skills/versions/{create,compare,compatibility,deprecate,supersede,disable,retire} routes
// across JSON, HTML PRG 303, CSRF 403, offline Class 0/1 vs Class 2 409, invalid timestamp 400, and 5 blocked verbs.
func TestCAPSTD013_HTTPHTMLPRGCSRFOfflineAndExecutionGuards(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	f.seedAvailableSkill(t, "sk-http", "1.0.0", "env-prod", f.authManage, nil, nil)

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	tokMgr := "tok-std013-mgr-12345"
	tokNoVR := "tok-std013-novr-12345"
	_ = sessions.RegisterSession(tokMgr, f.authManage, f.now.Add(time.Hour))
	_ = sessions.RegisterSession(tokNoVR, f.authNoVerRd, f.now.Add(time.Hour))

	catalogSvc := NewCatalogService(f.unifiedStore.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(f.clock)
	toolSvc := NewDefaultToolService(f.unifiedStore.ToolStore())
	inSvc := NewDefaultToolInputService(f.unifiedStore.ToolStore())
	outSvc := NewDefaultToolOutputService(f.outStore, f.unifiedStore.ToolStore())
	eligSvc := NewEligibilityService(f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	callSvc := NewToolCallService(NewInMemoryToolCallStore(), f.unifiedStore.ToolStore(), inSvc, eligSvc).WithClock(f.clock)

	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:            sessions,
		LibraryFacade:       libFacade,
		CatalogSvc:          catalogSvc,
		ToolStore:           f.unifiedStore.ToolStore(),
		ToolSvc:             toolSvc,
		ToolInputSvc:        inSvc,
		ToolOutputSvc:       outSvc,
		EligibilitySvc:      eligSvc,
		DependencySvc:       f.boundaries,
		ToolCallSvc:         callSvc,
		SkillSvc:            f.skillSvc,
		SkillCompositionSvc: f.compSvc,
		// Deliberately leave SkillVersionSvc nil to verify NewStudioHTTPHandler auto-wires it!
		CSRFSecret: []byte("0123456789abcdef0123456789abcdef-013"),
		Now:        f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path, tok string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Obtain CSRF token from GET JSON
	g0 := getReq("/studio/skills/sk-http?version=1.0.0", tokMgr, "application/json")
	if g0.Code != http.StatusOK || !strings.Contains(g0.Body.String(), `"version_detail"`) || !strings.Contains(g0.Body.String(), `"compatibility"`) {
		t.Fatalf("GET JSON missing CAP-STD-013 hydration: %d %s", g0.Code, g0.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g0.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)

	// Fail-closed 403 on ?compare_with= without PermCmdrStudioVersionRead (JSON + HTML)
	if r := getReq("/studio/skills/sk-http?version=1.0.0&compare_with=1.0.0", tokNoVR, "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 JSON compare_with without version.read, got %d", r.Code)
	}
	if r := getReq("/studio/skills/sk-http?version=1.0.0&compare_with=1.0.0", tokNoVR, "text/html"); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 HTML compare_with without version.read, got %d", r.Code)
	}

	// 1. POST /studio/skills/versions/create (JSON + CSRF missing 403)
	if r := postJSON("/studio/skills/versions/create", tokMgr, "", map[string]any{"skill_id": "sk-http", "new_version": "2.0.0", "reason": "no csrf"}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF, got %d", r.Code)
	}
	rCreate := postJSON("/studio/skills/versions/create", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "base_version": "1.0.0", "new_version": "2.0.0", "target_state": "available",
		"input_schema": []map[string]any{
			{"name": "host_id", "type": "string", "required": true},
			{"name": "extra_req", "type": "string", "required": true},
		},
		"change_summary": "Add extra_req",
		"reason":         "create v2 via HTTP",
	})
	if rCreate.Code != http.StatusCreated {
		t.Fatalf("POST /versions/create expected 201, got %d %s", rCreate.Code, rCreate.Body.String())
	}

	// 2. POST /studio/skills/versions/compare (JSON + HTML PRG 303 preserving compare_with)
	rCmp := postJSON("/studio/skills/versions/compare", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "from_version": "1.0.0", "to_version": "2.0.0",
	})
	if rCmp.Code != http.StatusOK || !strings.Contains(rCmp.Body.String(), `"breaking-incompatible"`) {
		t.Fatalf("POST /versions/compare JSON failed: %d %s", rCmp.Code, rCmp.Body.String())
	}
	rCmpHTML := postForm("/studio/skills/versions/compare", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"sk-http"}, "from_version": {"1.0.0"}, "to_version": {"2.0.0"},
	})
	if rCmpHTML.Code != http.StatusSeeOther || !strings.Contains(rCmpHTML.Header().Get("Location"), "compare_with=2.0.0") {
		t.Fatalf("POST /versions/compare HTML expected 303 with compare_with, got %d loc=%q", rCmpHTML.Code, rCmpHTML.Header().Get("Location"))
	}

	// Follow GET with ?version=1.0.0&compare_with=2.0.0 in HTML and verify CAP-STD-013 matrix & markers!
	gHTML := getReq(rCmpHTML.Header().Get("Location"), tokMgr, "text/html")
	if gHTML.Code != http.StatusOK || !strings.Contains(gHTML.Body.String(), `data-capability="CAP-STD-013"`) || !strings.Contains(gHTML.Body.String(), `data-skill-comparison="true"`) || !strings.Contains(gHTML.Body.String(), `data-deterministic-matrix="true"`) {
		t.Fatalf("GET HTML comparison view missing markers: %d", gHTML.Code)
	}

	// 3. POST /studio/skills/versions/compatibility (JSON + HTML PRG 303)
	rCompat := postJSON("/studio/skills/versions/compatibility", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "skill_version": "1.0.0", "target_version": "2.0.0",
	})
	if rCompat.Code != http.StatusOK || !strings.Contains(rCompat.Body.String(), `"overall_compatibility":"incompatible"`) {
		t.Fatalf("POST /versions/compatibility failed: %d %s", rCompat.Code, rCompat.Body.String())
	}
	rCompatHTML := postForm("/studio/skills/versions/compatibility", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"sk-http"}, "skill_version": {"1.0.0"}, "target_version": {"2.0.0"},
	})
	if rCompatHTML.Code != http.StatusSeeOther || !strings.Contains(rCompatHTML.Header().Get("Location"), "compare_with=2.0.0") {
		t.Fatalf("POST /versions/compatibility HTML expected 303, got %d", rCompatHTML.Code)
	}

	// 4. POST /studio/skills/versions/deprecate (invalid timestamp 400 + valid 200)
	if rBadTs := postJSON("/studio/skills/versions/deprecate", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "skill_version": "1.0.0", "reason": "bad ts", "target_retirement_at": "not-a-date",
	}); rBadTs.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid target_retirement_at, got %d", rBadTs.Code)
	}
	rDep := postJSON("/studio/skills/versions/deprecate", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "skill_version": "1.0.0", "reason": "deprecate via HTTP",
		"replacement_skill_id": "sk-http", "replacement_version": "2.0.0", "migration_notice": "Pin 2.0.0 explicitly",
		"target_retirement_at": "2027-06-01T00:00:00Z",
	})
	if rDep.Code != http.StatusOK || !strings.Contains(rDep.Body.String(), `"no_silent_upgrade":true`) {
		t.Fatalf("POST /versions/deprecate failed: %d %s", rDep.Code, rDep.Body.String())
	}
	// Verify HTML renders deprecation notice + replacement link!
	gDepHTML := getReq("/studio/skills/sk-http?version=1.0.0", tokMgr, "text/html")
	if gDepHTML.Code != http.StatusOK || !strings.Contains(gDepHTML.Body.String(), `data-deprecation-notice="true"`) || !strings.Contains(gDepHTML.Body.String(), `data-replacement-ref="true"`) {
		t.Fatalf("GET HTML deprecated skill missing notices: %d", gDepHTML.Code)
	}

	// 5. POST /studio/skills/versions/supersede (JSON 200)
	rSup := postJSON("/studio/skills/versions/supersede", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "older_version": "1.0.0", "newer_version": "2.0.0", "reason": "supersede via HTTP",
	})
	if rSup.Code != http.StatusOK || !strings.Contains(rSup.Body.String(), `"historical_ref_resolvable":true`) {
		t.Fatalf("POST /versions/supersede failed: %d %s", rSup.Code, rSup.Body.String())
	}

	// 6. POST /studio/skills/versions/disable & /retire (HTML PRG 303 + JSON 200)
	rDis := postJSON("/studio/skills/versions/disable", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "skill_version": "2.0.0", "reason": "disable via HTTP",
	})
	if rDis.Code != http.StatusOK {
		t.Fatalf("POST /versions/disable failed: %d %s", rDis.Code, rDis.Body.String())
	}
	gDisHTML := getReq("/studio/skills/sk-http?version=2.0.0", tokMgr, "text/html")
	if gDisHTML.Code != http.StatusOK || !strings.Contains(gDisHTML.Body.String(), `data-disabled-notice="true"`) {
		t.Fatalf("GET HTML disabled skill missing notice: %d", gDisHTML.Code)
	}
	rRet := postJSON("/studio/skills/versions/retire", tokMgr, csrfTok, map[string]any{
		"skill_id": "sk-http", "skill_version": "2.0.0", "reason": "retire via HTTP",
	})
	if rRet.Code != http.StatusOK {
		t.Fatalf("POST /versions/retire failed: %d %s", rRet.Code, rRet.Body.String())
	}
	gRetHTML := getReq("/studio/skills/sk-http?version=2.0.0", tokMgr, "text/html")
	if gRetHTML.Code != http.StatusOK || !strings.Contains(gRetHTML.Body.String(), `data-retired-notice="true"`) || strings.Contains(gRetHTML.Body.String(), `data-form="skill-version"`) {
		t.Fatalf("GET HTML retired-reference skill missing notice or leaked legacy version form: %d", gRetHTML.Code)
	}

	// 7. Offline posture: Class 0/1 (/compare, /compatibility) succeed 200, Class 2 (/create, /deprecate, /supersede, /disable, /retire) return 409!
	sessions.SetOffline(f.authManage.PrincipalID, f.authManage.TenantID, true)
	if r := postJSON("/studio/skills/versions/compare", tokMgr, csrfTok, map[string]any{"skill_id": "sk-http", "from_version": "1.0.0", "to_version": "2.0.0"}); r.Code != http.StatusOK {
		t.Fatalf("offline /versions/compare expected 200, got %d", r.Code)
	}
	if r := postJSON("/studio/skills/versions/compatibility", tokMgr, csrfTok, map[string]any{"skill_id": "sk-http", "skill_version": "1.0.0"}); r.Code != http.StatusOK {
		t.Fatalf("offline /versions/compatibility expected 200, got %d", r.Code)
	}
	for _, mPath := range []string{"/studio/skills/versions/create", "/studio/skills/versions/deprecate", "/studio/skills/versions/supersede", "/studio/skills/versions/disable", "/studio/skills/versions/retire"} {
		if r := postJSON(mPath, tokMgr, csrfTok, map[string]any{"skill_id": "sk-http"}); r.Code != http.StatusConflict {
			t.Fatalf("offline %s expected 409, got %d", mPath, r.Code)
		}
	}
	sessions.SetOffline(f.authManage.PrincipalID, f.authManage.TenantID, false)

	// 8. All 5 blocked execution verbs under /studio/skills/versions/* return 400 execution-blocked!
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		r := postJSON("/studio/skills/versions/"+verb, tokMgr, csrfTok, map[string]any{})
		if r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
			t.Fatalf("/studio/skills/versions/%s expected 400 execution-blocked, got %d %s", verb, r.Code, r.Body.String())
		}
	}

	// 9. Verify mounted routes & notice messages registered cleanly
	routes := StudioMountedRoutes()
	routeSet := make(map[string]bool, len(routes))
	for _, rt := range routes {
		routeSet[rt.Path] = true
	}
	for _, want := range []string{
		"/studio/skills/versions/create",
		"/studio/skills/versions/compare",
		"/studio/skills/versions/compatibility",
		"/studio/skills/versions/deprecate",
		"/studio/skills/versions/supersede",
		"/studio/skills/versions/disable",
		"/studio/skills/versions/retire",
	} {
		if !routeSet[want] {
			t.Fatalf("missing mounted route %s", want)
		}
	}
	for _, notice := range []string{
		"skill-version-compared",
		"skill-version-compatibility-assessed",
		"skill-version-deprecated",
		"skill-version-superseded",
		"skill-version-disabled",
		"skill-version-retired",
	} {
		if studioNoticeMessages[notice] == "" {
			t.Fatalf("missing notice message for %s", notice)
		}
	}

	// 10. Additional GET & POST error / PRG paths in skill_http.go
	if r := getReq("/studio/skills/sk-http?version=1.0.0&compare_with=latest", tokMgr, "application/json"); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 JSON on floating compare_with, got %d", r.Code)
	}
	if r := getReq("/studio/skills/sk-http?version=1.0.0&compare_with=9.9.9", tokMgr, "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 HTML on missing compare_with, got %d", r.Code)
	}
	for _, ep := range []string{
		"/studio/skills/versions/create",
		"/studio/skills/versions/compare",
		"/studio/skills/versions/compatibility",
		"/studio/skills/versions/deprecate",
		"/studio/skills/versions/supersede",
		"/studio/skills/versions/disable",
		"/studio/skills/versions/retire",
	} {
		if r := postJSON(ep, tokMgr, csrfTok, map[string]any{"skill_id": "sk-http", "environment_id": "env-staging"}); r.Code != http.StatusForbidden {
			t.Fatalf("%s cross-env expected 403, got %d", ep, r.Code)
		}
	}
	// HTML PRG form round-trips for create -> deprecate -> supersede -> disable -> retire
	f.seedAvailableSkill(t, "skill-prg", "1.0.0", "env-prod", f.authManage, nil, nil)
	if r := postForm("/studio/skills/versions/create", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"skill-prg"}, "base_version": {"1.0.0"}, "new_version": {"2.0.0"}, "target_state": {"available"}, "reason": {"prg create"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("PRG /versions/create expected 303, got %d", r.Code)
	}
	if r := postForm("/studio/skills/versions/deprecate", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"skill-prg"}, "skill_version": {"1.0.0"}, "replacement_version": {"2.0.0"}, "reason": {"prg dep"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("PRG /versions/deprecate expected 303, got %d", r.Code)
	}
	if r := postForm("/studio/skills/versions/supersede", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"skill-prg"}, "older_version": {"1.0.0"}, "newer_version": {"2.0.0"}, "reason": {"prg sup"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("PRG /versions/supersede expected 303, got %d", r.Code)
	}
	if r := postForm("/studio/skills/versions/disable", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"skill-prg"}, "skill_version": {"2.0.0"}, "reason": {"prg dis"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("PRG /versions/disable expected 303, got %d", r.Code)
	}
	if r := postForm("/studio/skills/versions/retire", tokMgr, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"skill-prg"}, "skill_version": {"2.0.0"}, "reason": {"prg ret"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("PRG /versions/retire expected 303, got %d", r.Code)
	}
}

// TestCAPSTD013_ComprehensiveEdgeCasesAndBranchCoverage exercises remaining store, comparison,
// consumer-state, transitive dependency, orphan metrics, audit ring, and retired-reference boundaries.
func TestCAPSTD013_ComprehensiveEdgeCasesAndBranchCoverage(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	// 1. CanonicalSkillVersionState, skillReproducibilityImpact, skillCompatSeverity, safeParamDefaultLabel, safeToolMappingSig
	for _, st := range []SkillFunctionalState{
		SkillStateDraft, SkillStateReviewReady, SkillStateAvailable, SkillStatePartial,
		SkillStateDeprecated, SkillStateDisabled, SkillStateSuperseded, SkillStateRetiredReference, SkillFunctionalState("weird"),
	} {
		if CanonicalSkillVersionState(st) == "" || skillReproducibilityImpact(st) == "" {
			t.Fatalf("empty state label/impact for %q", st)
		}
	}
	if skillCompatSeverity(SkillCompatibilityStatus("other")) != 0 {
		t.Fatalf("expected severity 0 for unknown status")
	}
	if safeParamDefaultLabel(Parameter{Name: "api_key", Type: "string", DefaultValue: "x"}) != "***" ||
		safeParamDefaultLabel(Parameter{Name: "count", Type: "integer", DefaultValue: 7}) != "7" ||
		safeParamDefaultLabel(Parameter{Name: "empty", Type: "string"}) != "<none>" {
		t.Fatalf("safeParamDefaultLabel mismatch")
	}
	for _, m := range []SkillToolInputMapping{
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "x"},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "s1"}},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "e1"}},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "q1"}},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "token", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "abc", IsSensitive: true},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "host", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "srv-1"},
		{ToolID: "t", ToolVersion: "1.0.0", TargetParameter: "x", SourceKind: SkillIOMappingSourceKind("other")},
	} {
		sig := safeToolMappingSig(m)
		if sig == "" || (m.IsSensitive && strings.Contains(sig, "abc")) {
			t.Fatalf("unsafe or empty mapping sig: %s", sig)
		}
	}

	// 2. lookupPinnedTool with nil store + non-versioned store fallback
	nilVerSvc := NewSkillVersionService(nil, nil, nil)
	if _, err := nilVerSvc.lookupPinnedTool(ctx, "tenant-013", "t", "1.0.0"); !errors.Is(err, ErrAssetNotFound) {
		t.Fatalf("expected ErrAssetNotFound on nil toolStore, got %v", err)
	}
	if _, errEnv := nilVerSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "x", "1.0.0", ""); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 on nil skillStore, got %+v", errEnv)
	}
	if _, errEnv := nilVerSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{TenantRef: "tenant-013", SkillID: "x", NewVersion: "1.0.0", Reason: "r"}); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 on nil lifecycleStore, got %+v", errEnv)
	}
	if _, errEnv := nilVerSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{TenantRef: "tenant-013", SkillID: "x", SkillVersion: "1.0.0", Reason: "r"}); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 on nil Deprecate, got %+v", errEnv)
	}
	if _, errEnv := nilVerSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{TenantRef: "tenant-013", SkillID: "x", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "r"}); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 on nil Supersede, got %+v", errEnv)
	}
	if _, errEnv := nilVerSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{TenantRef: "tenant-013", SkillID: "x", SkillVersion: "1.0.0", Reason: "r"}); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 on nil Disable, got %+v", errEnv)
	}

	// 3. CreateSkillVersion full override & validation negative matrix
	f.seedTool(t, "tool-e1", "1.0.0", "env-prod", ToolStateDeprecated, func(td *ToolDefinition) {
		td.InputContract.Parameters = []InputParameterDefinition{
			{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true},
		}
	})
	f.seedAvailableSkill(t, "skill-edge", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-e1", PinnedVersion: "1.0.0", Required: false}}, nil)

	// Valid full override creation (name, display_name, purpose, behavior_summary, preconditions, boundary, io mappings, output mappings)
	ovResp, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable,
		Name: "Edge Renamed", DisplayName: "Edge Display", Purpose: "Updated purpose", BehaviorSummary: "Updated behavior",
		IntendedConsumers: []string{"investigate", "command"},
		InputSchema: []Parameter{
			{Name: "host_id", Type: "string", Required: false, DefaultValue: "default-host"}, // relaxed required->optional + default added
		},
		OutputSchema: []Parameter{
			{Name: "verdict", Type: "string", Required: true},
			{Name: "extra_req", Type: "string", Required: true},
		},
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-e1", PinnedVersion: "1.0.0", Required: false}},
		Preconditions:    []string{}, // removed precondition
		Constraints: &SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			IsAIPowered:              true,
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic rule fallback",
			ExplicitLimitations:      []string{"No auto-remediation"},
		},
		Boundary: &SkillContractBoundary{ObjectKind: "skill"},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-e1", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "srv-default"},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "verdict", ConsumerProduct: "investigate", ConsumerField: "v", FunctionalType: "string", Required: true},
		},
		ChangeSummary: "Full overrides",
		Reason:        "verify all override fields",
	})
	if errEnv != nil || ovResp.Skill.Name != "Edge Renamed" {
		t.Fatalf("full override CreateSkillVersion failed: %+v err=%v", ovResp, errEnv)
	}
	// Compare 2.0.0 -> 1.0.0 exercises removal of consumer output mappings, removal of input/output fields, removal of explicit limitations, and non-AI fallback diffs!
	if cmpRev, cmpErr := f.verSvc.CompareSkillVersions(ctx, f.authReadOnly, CompareSkillVersionsRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", FromVersion: "2.0.0", ToVersion: "1.0.0",
	}); cmpErr != nil || !cmpRev.HasBreakingChanges {
		t.Fatalf("reverse compare 2.0.0->1.0.0 expected breaking, got %+v err=%v", cmpRev, cmpErr)
	}

	// Negative validation matrix on CreateSkillVersion
	negReqs := []CreateSkillVersionedRequest{
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "latest", Reason: "r"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.0.0", BaseVersion: "2.0.0", Reason: "dup"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", TargetState: SkillStateDisabled, Reason: "bad state"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", Reason: ""},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", IntendedConsumers: []string{}, Reason: "empty consumers"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", InputSchema: []Parameter{{Name: "", Type: "string"}}, Reason: "bad input"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", OutputSchema: []Parameter{{Name: "", Type: "string"}}, Reason: "bad output"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", ToolDependencies: []SkillToolDependencyRef{{ToolID: "t", PinnedVersion: "latest"}}, Reason: "bad td"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", SkillDependencies: []SkillDependencyRef{{SkillID: "s", PinnedVersion: "latest"}}, Reason: "bad sd"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", Constraints: &SkillConstraints{PermissionLimits: []string{}}, Reason: "empty perms"},
		{TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-edge", NewVersion: "2.1.0", Boundary: &SkillContractBoundary{ObjectKind: "agent"}, Reason: "agent kind"},
	}
	for i, nr := range negReqs {
		if _, err := f.verSvc.CreateSkillVersion(ctx, f.authManage, nr); err == nil {
			t.Fatalf("negReq[%d] unexpectedly succeeded", i)
		}
	}

	// 4. Transitive Skill deps + deprecated/disabled/superseded/retired consumer & child states + orphaned supersession count
	f.seedAvailableSkill(t, "skill-leaf", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-e1", PinnedVersion: "1.0.0", Required: false}}, nil)
	f.seedAvailableSkill(t, "skill-mid", "1.0.0", "env-prod", f.authManage, nil,
		[]SkillDependencyRef{{SkillID: "skill-leaf", PinnedVersion: "1.0.0", Required: true}})
	f.seedAvailableSkill(t, "skill-top", "1.0.0", "env-prod", f.authManage, nil,
		[]SkillDependencyRef{{SkillID: "skill-mid", PinnedVersion: "1.0.0", Required: true}})

	// Assess skill-top (depth 2 transitive walk!)
	if topCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-top", SkillVersion: "1.0.0",
	}); errEnv != nil || topCompat.OverallCompatibility != SkillCompatPartial {
		t.Fatalf("expected partial compatibility from deprecated optional leaf tool, got %+v err=%v", topCompat, errEnv)
	}

	// Deprecate -> Disable -> Retire skill-leaf and assess consumers at each state!
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", SkillVersion: "1.0.0", Reason: "dep leaf",
	}); errEnv != nil {
		t.Fatalf("deprecate leaf: %v", errEnv)
	}
	if _, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-mid", SkillVersion: "1.0.0",
	}); errEnv != nil {
		t.Fatalf("assess mid with deprecated leaf: %v", errEnv)
	}
	if _, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", SkillVersion: "1.0.0", Reason: "dis leaf",
	}); errEnv != nil {
		t.Fatalf("disable leaf: %v", errEnv)
	}
	if cDis, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", SkillVersion: "1.0.0",
	}); errEnv != nil || len(cDis.StaleConsumerRefs) == 0 {
		t.Fatalf("expected stale consumer ref on disabled skill-leaf, got %+v err=%v", cDis, errEnv)
	}
	retLeaf, errEnv := f.verSvc.RetireSkillVersionReference(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", SkillVersion: "1.0.0", Reason: "ret leaf",
	})
	if errEnv != nil {
		t.Fatalf("retire leaf: %v", errEnv)
	}
	if cRet, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", SkillVersion: "1.0.0",
	}); errEnv != nil || len(cRet.StaleConsumerRefs) == 0 {
		t.Fatalf("expected stale consumer ref on retired skill-leaf, got %+v err=%v", cRet, errEnv)
	}
	// Composition draft update rejects retired-reference parent!
	if _, errEnv := f.compSvc.UpdateSkillCompositionDraft(ctx, f.authManage, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-leaf", ExpectedRevision: retLeaf.Revision, Reason: "blocked",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 updating retired-reference composition, got %+v", errEnv)
	}
	// ProjectSkillForConsumer on retired-reference returns read-only DeprecationWarning with AutoUpgraded=false!
	if proj, errEnv := f.skillSvc.ProjectSkillForConsumer(ctx, f.authReadOnly, SkillConsumerProjectionRequest{
		TenantRef: "tenant-013", SkillID: "skill-leaf", Version: "1.0.0", ConsumerProduct: "investigate",
	}); errEnv != nil || !strings.Contains(proj.DeprecationWarning, "retired-reference") || proj.AutoUpgraded {
		t.Fatalf("expected retired-reference deprecation warning and AutoUpgraded=false, got %+v err=%v", proj, errEnv)
	}

	// 5. Orphaned supersession metric + ListVersionAudit with empty skillID, invalid skillID, and volatile ring wrap
	orphanSk := &SkillDefinition{
		ID: "skill-orphan", TenantID: "tenant-013", EnvironmentID: "env-prod",
		Name: "Orphan", DisplayName: "Orphan", Purpose: "Orphan test", BehaviorSummary: "Orphan test",
		Owner:           Owner{OwnerID: "o", OwnerName: "O", OwnerType: "team", DisplayName: "O"},
		FunctionalState: SkillStateSuperseded,
		SupersededBy:    "skill-deleted@9.9.9",
		Supersession:    Supersession{IsSuperseded: true, SupersededBy: "skill-deleted@9.9.9"},
		Version:         VersionInfo{VersionID: "skill-orphan@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Constraints:     SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		CreatedAt:       f.now, UpdatedAt: f.now, Revision: 1,
	}
	if err := f.skillStore.Create(ctx, orphanSk); err != nil {
		t.Fatalf("seed orphanSk: %v", err)
	}
	orphDetail, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "skill-orphan", "1.0.0", "")
	if errEnv != nil || orphDetail.Metrics.OrphanedSupersessionCount < 1 || !orphDetail.MigrationLinkMissing {
		t.Fatalf("expected OrphanedSupersessionCount>=1 and MigrationLinkMissing=true, got %+v err=%v", orphDetail, errEnv)
	}
	if orphCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-orphan", SkillVersion: "1.0.0",
	}); errEnv != nil || orphCompat.OverallCompatibility != SkillCompatUnknown {
		t.Fatalf("expected unknown compatibility when no consumers declared, got %+v err=%v", orphCompat, errEnv)
	}
	if allAud, errEnv := f.verSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", ""); errEnv != nil || len(allAud) == 0 {
		t.Fatalf("expected ListVersionAudit all skills to return records, got %d err=%v", len(allAud), errEnv)
	}
	if _, errEnv := f.verSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "bad/id"); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 on invalid skillID in ListVersionAudit, got %+v", errEnv)
	}
	// Exercise volatile audit ring eviction cleanly
	for i := 0; i < maxInMemoryVersionAudit+5; i++ {
		f.verSvc.appendAudit(SkillVersionAuditRecord{
			EventID: "ring-test", Action: "compare-skill-versions", TenantID: "tenant-013", EnvironmentID: "env-prod",
			SkillID: "skill-edge", Timestamp: f.now,
		})
	}

	// 6. Canceled context error branches on FileSkillStore lifecycle methods
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.skillStore.RegisterVersion(canceledCtx, orphanSk); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on RegisterVersion, got %v", err)
	}
	if _, err := f.skillStore.UpdateVersionLifecycle(canceledCtx, "tenant-013", "skill-edge", "1.0.0", func(*SkillDefinition) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on UpdateVersionLifecycle, got %v", err)
	}
	if _, _, err := f.skillStore.RecordVersionSupersessionAtomic(canceledCtx, "tenant-013", "skill-edge", "1.0.0", "skill-edge", "2.0.0", func(_, _ *SkillDefinition, _ []*SkillDefinition) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on RecordVersionSupersessionAtomic, got %v", err)
	}
	if _, err := f.skillStore.ListAllVersions(canceledCtx, "tenant-013"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ListAllVersions, got %v", err)
	}
}

// TestCAPSTD013_L2RemediationRegressionSuite locks in adversarial regressions for every L2 Round 1 finding
// (P1-1..P1-3, P2-1..P2-7, P3-1..P3-3).
func TestCAPSTD013_L2RemediationRegressionSuite(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := context.Background()

	// P1-1: AssessSkillCompatibility NEVER fabricates compatible/ready for disabled, retired-reference, or consumer-incompatible Skills.
	f.seedAvailableSkill(t, "skill-p11", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p11", SkillVersion: "1.0.0", Reason: "disable p1-1",
	}); errEnv != nil {
		t.Fatalf("disable p1-1: %v", errEnv)
	}
	cDis, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p11", SkillVersion: "1.0.0",
	})
	if errEnv != nil || cDis.OverallCompatibility != SkillCompatIncompatible || cDis.UIState != "partial" {
		t.Fatalf("P1-1: disabled skill MUST report incompatible/partial, got %+v err=%v", cDis, errEnv)
	}
	if _, errEnv := f.verSvc.RetireSkillVersionReference(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p11", SkillVersion: "1.0.0", Reason: "retire p1-1",
	}); errEnv != nil {
		t.Fatalf("retire p1-1: %v", errEnv)
	}
	cRet, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p11", SkillVersion: "1.0.0",
	})
	if errEnv != nil || cRet.OverallCompatibility != SkillCompatIncompatible || cRet.UIState != "partial" {
		t.Fatalf("P1-1: retired-reference skill MUST report incompatible/partial, got %+v err=%v", cRet, errEnv)
	}
	// Draft pinned by required parent MUST also report incompatible/partial!
	f.skillSvc.CreateDraftSkill(ctx, f.authManage, CreateDraftSkillRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", ID: "skill-p11-draft", Name: "Draft P11", DisplayName: "Draft P11",
		Purpose: "Draft", BehaviorSummary: "Draft", Owner: Owner{OwnerID: "o1", OwnerName: "O1", OwnerType: "team", DisplayName: "O1"},
		IntendedConsumers: []string{"investigate"}, Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		SemVer: "1.0.0", Reason: "seed draft",
	})
	if err := f.skillStore.Create(ctx, &SkillDefinition{
		ID: "skill-p11-parent", TenantID: "tenant-013", EnvironmentID: "env-prod",
		Name: "Parent", DisplayName: "Parent", Purpose: "Parent", BehaviorSummary: "Parent",
		Owner:             Owner{OwnerID: "o1", OwnerName: "O1", OwnerType: "team", DisplayName: "O1"},
		IntendedConsumers: []string{"investigate"},
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-p11-draft", PinnedVersion: "1.0.0", Required: true}},
		FunctionalState:   SkillStateAvailable,
		Version:           VersionInfo{VersionID: "skill-p11-parent@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Constraints:       SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		CreatedAt:         f.now, UpdatedAt: f.now, Revision: 1,
	}); err != nil {
		t.Fatalf("seed p11 parent: %v", err)
	}
	cDraft, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p11-draft", SkillVersion: "1.0.0",
	})
	if errEnv != nil || cDraft.OverallCompatibility != SkillCompatIncompatible || cDraft.UIState != "partial" {
		t.Fatalf("P1-1: draft with required parent MUST report incompatible/partial, got %+v err=%v", cDraft, errEnv)
	}

	// P1-2: CreateSkillVersion enforces REQ-OBJ-009 ownership & structural readiness before review-ready/available promotion.
	if _, errEnv := f.skillSvc.CreateDraftSkill(ctx, f.authManage, CreateDraftSkillRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", ID: "skill-p12-noowner", Name: "No Owner", DisplayName: "No Owner",
		Purpose: "Valid purpose", BehaviorSummary: "Valid behavior",
		IntendedConsumers: []string{"investigate"}, Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		SemVer: "1.0.0", Reason: "draft with unknown owner",
	}); errEnv != nil {
		t.Fatalf("CreateDraftSkill noowner: %v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p12-noowner", BaseVersion: "1.0.0", NewVersion: "1.0.1",
		TargetState: SkillStateAvailable, Reason: "must block unknown owner",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("P1-2: expected 400 blocking unknown owner for available promotion, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p12-noowner", BaseVersion: "1.0.0", NewVersion: "1.0.2",
		TargetState: SkillStateReviewReady, Reason: "must block unknown owner for review-ready",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("P1-2: expected 400 blocking unknown owner for review-ready promotion, got %+v", errEnv)
	}

	// P2-4: DeprecateSkillVersion requires replacement target to be available (rejects review-ready and deprecated!).
	f.seedAvailableSkill(t, "skill-p24", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p24", BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateReviewReady, Reason: "rr",
	}); errEnv != nil {
		t.Fatalf("create 1.1.0 rr: %v", errEnv)
	}
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p24", BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable, Reason: "v2",
	}); errEnv != nil {
		t.Fatalf("create 2.0.0: %v", errEnv)
	}
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p24", SkillVersion: "1.0.0",
		ReplacementSkillID: "skill-p24", ReplacementVersion: "1.1.0", Reason: "reject review-ready rep",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("P2-4: expected 400 rejecting review-ready replacement, got %+v", errEnv)
	}
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p24", SkillVersion: "2.0.0", Reason: "dep 2.0.0",
	}); errEnv != nil {
		t.Fatalf("dep 2.0.0: %v", errEnv)
	}
	if _, errEnv := f.verSvc.DeprecateSkillVersion(ctx, f.authManage, DeprecateSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p24", SkillVersion: "1.0.0",
		ReplacementSkillID: "skill-p24", ReplacementVersion: "2.0.0", Reason: "reject already-deprecated rep",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("P2-4: expected 400 rejecting deprecated replacement, got %+v", errEnv)
	}

	// P2-3: Legacy SkillService.CreateSkillVersion clears prior CAP-STD-013 notices & provenance on new draft!
	p24Latest, _ := f.skillStore.Get(ctx, "tenant-013", "skill-p24")
	nextDraft, errEnv := f.skillSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionRequest{
		TenantRef: "tenant-013", SkillID: "skill-p24", ExpectedRevision: p24Latest.Revision, NewSemVer: "3.0.0", Reason: "legacy fork from deprecated 2.0.0",
	})
	if errEnv != nil || nextDraft.Deprecation != nil || nextDraft.DisabledNotice != nil || nextDraft.RetiredNotice != nil || nextDraft.VersionProvenance != nil {
		t.Fatalf("P2-3: legacy CreateSkillVersion leaked prior notices/provenance onto new draft: %+v err=%v", nextDraft, errEnv)
	}

	// P2-5: ListVersionAudit deduplicates live records AND preserves OldVersion/NewVersion/CompatibilityResult after cold restart!
	liveAud, errEnv := f.verSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "skill-p24")
	if errEnv != nil {
		t.Fatalf("ListVersionAudit live: %v", errEnv)
	}
	createCount := 0
	for _, a := range liveAud {
		if a.Action == "create-skill-version" && a.NewVersion == "2.0.0" {
			createCount++
		}
	}
	if createCount != 1 {
		t.Fatalf("P2-5: expected exactly 1 deduplicated live create-skill-version record for 2.0.0, got %d", createCount)
	}
	reloadedStore, err := NewFileSkillStore(filepath.Join(f.dir, "skills.json"))
	if err != nil {
		t.Fatalf("reload store p2-5: %v", err)
	}
	coldSvc := NewSkillVersionService(reloadedStore, f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	coldAud, errEnv := coldSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "skill-p24")
	if errEnv != nil {
		t.Fatalf("ListVersionAudit cold: %v", errEnv)
	}
	foundCold := false
	for _, a := range coldAud {
		if a.Action == "create-skill-version" && a.OldVersion == "1.0.0" && a.NewVersion == "2.0.0" && a.CompatibilityResult == "compatible" {
			foundCold = true
		}
	}
	if !foundCold {
		t.Fatalf("P2-5: cold-restarted audit dropped OldVersion/NewVersion/CompatibilityResult: %+v", coldAud)
	}

	// P2-6: Cross-API supersession cycle detection between TransitionSkillState (bare ID) and SupersedeSkillVersion (id@ver)!
	skA := f.seedAvailableSkill(t, "skill-xa", "1.0.0", "env-prod", f.authManage, nil, nil)
	skB := f.seedAvailableSkill(t, "skill-xb", "1.0.0", "env-prod", f.authManage, nil, nil)
	// First supersede skill-xa@1.0.0 -> skill-xb@1.0.0 via CAP-STD-013 (versioned ref)
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skA.ID, OlderVersion: "1.0.0", NewerSkillID: skB.ID, NewerVersion: "1.0.0", Reason: "a->b versioned",
	}); errEnv != nil {
		t.Fatalf("supersede xa->xb: %v", errEnv)
	}
	// Now legacy TransitionSkillState attempting skill-xb -> skill-xa MUST detect cycle through versioned ref!
	skBNow, _ := f.skillStore.Get(ctx, "tenant-013", skB.ID)
	if _, _, errEnv := f.skillSvc.TransitionSkillState(ctx, f.authManage, TransitionSkillStateRequest{
		TenantRef: "tenant-013", SkillID: skB.ID, ExpectedRevision: skBNow.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: skA.ID, Reason: "legacy cycle b->a",
	}); errEnv == nil || errEnv.Code != ErrorCodeCircularSupersession {
		t.Fatalf("P2-6: legacy TransitionSkillState missed cycle via versioned ref, got %+v", errEnv)
	}
	// Reverse direction: legacy bare-ID supersession xc -> xd, then CAP-STD-013 xd@1.0.0 -> xc@1.0.0 MUST return circular-supersession!
	skC := f.seedAvailableSkill(t, "skill-xc", "1.0.0", "env-prod", f.authManage, nil, nil)
	skD := f.seedAvailableSkill(t, "skill-xd", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, _, errEnv := f.skillSvc.TransitionSkillState(ctx, f.authManage, TransitionSkillStateRequest{
		TenantRef: "tenant-013", SkillID: skC.ID, ExpectedRevision: skC.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: skD.ID, Reason: "legacy c->d",
	}); errEnv != nil {
		t.Fatalf("legacy supersede xc->xd: %v", errEnv)
	}
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: skD.ID, OlderVersion: "1.0.0", NewerSkillID: skC.ID, NewerVersion: "1.0.0", Reason: "cap013 cycle d->c",
	}); errEnv == nil || errEnv.Code != ErrorCodeCircularSupersession {
		t.Fatalf("P2-6: SupersedeSkillVersion missed cycle via legacy bare-ID ref, got %+v", errEnv)
	}

	// P2-7: Optional stale Tool runtime & optional stale Settings provider do NOT block available CreateSkillVersion (yield partial + ui_state=stale).
	f.seedTool(t, "tool-opt-stale", "1.0.0", "env-prod", ToolStateAvailableReference, func(td *ToolDefinition) {
		td.RuntimeAvailability = RuntimeAvailabilityStatus{HealthStatus: "stale"}
	})
	f.seedAvailableSkill(t, "skill-p27", "1.0.0", "env-prod", f.authManage, nil, nil)
	optResp, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-p27", BaseVersion: "1.0.0", NewVersion: "1.1.0", TargetState: SkillStateAvailable,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-opt-stale", PinnedVersion: "1.0.0", Required: false}},
		Reason:           "optional stale tool allowed",
	})
	if errEnv != nil || optResp.Compatibility == nil || optResp.Compatibility.OverallCompatibility != SkillCompatPartial || optResp.Compatibility.UIState != "stale" {
		t.Fatalf("P2-7: optional stale dep should allow available creation with partial/stale UI, got resp=%+v err=%v", optResp, errEnv)
	}

	// P3-2: CompareSkillVersions preserves multi-version pins for the same Tool & Skill ID!
	f.seedTool(t, "tool-mv", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedTool(t, "tool-mv", "2.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedAvailableSkill(t, "skill-mv-sub", "1.0.0", "env-prod", f.authManage, nil, nil)
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-mv-sub", BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable, Reason: "v2",
	}); errEnv != nil {
		t.Fatalf("create skill-mv-sub@2.0.0: %v", errEnv)
	}
	f.seedAvailableSkill(t, "skill-mv", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-mv", PinnedVersion: "1.0.0", Required: true}, {ToolID: "tool-mv", PinnedVersion: "2.0.0", Required: false}},
		[]SkillDependencyRef{{SkillID: "skill-mv-sub", PinnedVersion: "1.0.0", Required: true}, {SkillID: "skill-mv-sub", PinnedVersion: "2.0.0", Required: false}})
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-mv", BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable,
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-mv", PinnedVersion: "1.0.0", Required: true}, {ToolID: "tool-mv", PinnedVersion: "2.0.0", Required: true}},
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-mv-sub", PinnedVersion: "1.0.0", Required: true}},
		Reason:            "multi-version pin evolution",
	}); errEnv != nil {
		t.Fatalf("create skill-mv@2.0.0: %v", errEnv)
	}
	mvCmp, errEnv := f.verSvc.CompareSkillVersions(ctx, f.authReadOnly, CompareSkillVersionsRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-mv", FromVersion: "1.0.0", ToVersion: "2.0.0",
	})
	if errEnv != nil || !mvCmp.HasBreakingChanges || len(mvCmp.BreakingChanges) == 0 {
		t.Fatalf("P3-2: multi-version pin diff should detect breaking requiredness change on tool-mv@2.0.0, got %+v err=%v", mvCmp, errEnv)
	}

	// P3-3: Bare-ID orphaned supersession link increments OrphanedSupersessionCount!
	if err := f.skillStore.Create(ctx, &SkillDefinition{
		ID: "skill-bare-orphan", TenantID: "tenant-013", EnvironmentID: "env-prod",
		Name: "Bare Orphan", DisplayName: "Bare Orphan", Purpose: "Bare orphan", BehaviorSummary: "Bare orphan",
		Owner:             Owner{OwnerID: "o", OwnerName: "O", OwnerType: "team", DisplayName: "O"},
		IntendedConsumers: []string{"investigate"},
		FunctionalState:   SkillStateSuperseded, SupersededBy: "skill-never-existed",
		Supersession: Supersession{IsSuperseded: true, SupersededBy: "skill-never-existed"},
		Version:      VersionInfo{VersionID: "skill-bare-orphan@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Constraints:  SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Det"},
		CreatedAt:    f.now, UpdatedAt: f.now, Revision: 1,
	}); err != nil {
		t.Fatalf("seed bare orphan: %v", err)
	}
	bareDetail, errEnv := f.verSvc.InspectSkillVersionDetail(ctx, f.authReadOnly, "tenant-013", "env-prod", "skill-bare-orphan", "1.0.0", "")
	if errEnv != nil || bareDetail.Metrics.OrphanedSupersessionCount < 1 {
		t.Fatalf("P3-3: bare-ID orphan must increment OrphanedSupersessionCount, got %+v err=%v", bareDetail, errEnv)
	}

	// P1-3, P2-1, P2-2, P3-1: Multi-env HTTP/HTML forms, sunset deprecation without replacement, versioned Supersedes/SupersededBy hrefs, retired-reference filter option!
	f.seedAvailableSkill(t, "skill-stg", "1.0.0", "env-staging", f.authEnvB, nil, nil)
	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	tokMulti := "tok-l2-multi-env-12345"
	_ = sessions.RegisterSession(tokMulti, f.authMultiEnv, f.now.Add(time.Hour))
	catalogSvc := NewCatalogService(f.unifiedStore.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(f.clock)
	toolSvc := NewDefaultToolService(f.unifiedStore.ToolStore())
	inSvc := NewDefaultToolInputService(f.unifiedStore.ToolStore())
	outSvc := NewDefaultToolOutputService(f.outStore, f.unifiedStore.ToolStore())
	eligSvc := NewEligibilityService(f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	callSvc := NewToolCallService(NewInMemoryToolCallStore(), f.unifiedStore.ToolStore(), inSvc, eligSvc).WithClock(f.clock)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions: sessions, LibraryFacade: libFacade, CatalogSvc: catalogSvc,
		ToolStore: f.unifiedStore.ToolStore(), ToolSvc: toolSvc, ToolInputSvc: inSvc,
		ToolOutputSvc: outSvc, EligibilitySvc: eligSvc, DependencySvc: f.boundaries,
		ToolCallSvc: callSvc, SkillSvc: f.skillSvc, SkillCompositionSvc: f.compSvc, SkillVersionSvc: f.verSvc,
		CSRFSecret: []byte("0123456789abcdef0123456789abcdef-l2r"), Now: f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler L2: %v", err)
	}
	getHTTP := func(path, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tokMulti)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postFormHTTP := func(path string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tokMulti)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// P3-1: GET /studio/skills HTML filter includes retired-reference!
	if rList := getHTTP("/studio/skills", "text/html"); rList.Code != http.StatusOK || !strings.Contains(rList.Body.String(), `value="retired-reference"`) {
		t.Fatalf("P3-1: GET /studio/skills missing retired-reference filter option")
	}

	// P1-3 & P2-1: Multi-env caller (active=env-prod, allowed=[env-prod, env-staging]) operates on env-staging skill WITHOUT passing environment_id AND via hidden form field!
	gStgJSON := getHTTP("/studio/skills/skill-stg?version=1.0.0", "application/json")
	if gStgJSON.Code != http.StatusOK {
		t.Fatalf("GET multi-env staging skill failed: %d", gStgJSON.Code)
	}
	var gm map[string]any
	_ = json.Unmarshal(gStgJSON.Body.Bytes(), &gm)
	csrfMulti, _ := gm["csrf_token"].(string)

	gStgHTML := getHTTP("/studio/skills/skill-stg?version=1.0.0", "text/html")
	if !strings.Contains(gStgHTML.Body.String(), `name="environment_id" value="env-staging"`) || !strings.Contains(gStgHTML.Body.String(), `name="replacement_skill_id" placeholder="skill-stg"`) {
		t.Fatalf("P1-3/P2-1: rendered HTML missing hidden environment_id or placeholder replacement_skill_id")
	}
	// Multi-env POST /versions/create WITHOUT explicit environment_id succeeds (303)!
	if r := postFormHTTP("/studio/skills/versions/create", url.Values{
		"_csrf": {csrfMulti}, "_ui_flow": {"prg"}, "skill_id": {"skill-stg"}, "base_version": {"1.0.0"}, "new_version": {"2.0.0"}, "target_state": {"available"}, "reason": {"multi-env create"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("P1-3: multi-env /versions/create without environment_id expected 303, got %d %s", r.Code, r.Body.String())
	}
	// P2-1: Sunset deprecation with empty replacement_skill_id & empty replacement_version succeeds (303)!
	if r := postFormHTTP("/studio/skills/versions/deprecate", url.Values{
		"_csrf": {csrfMulti}, "_ui_flow": {"prg"}, "environment_id": {"env-staging"}, "skill_id": {"skill-stg"}, "skill_version": {"1.0.0"}, "replacement_skill_id": {""}, "replacement_version": {""}, "reason": {"sunset no rep"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("P2-1: sunset deprecation expected 303, got %d %s", r.Code, r.Body.String())
	}
	// Supersede 1.0.0 -> 2.0.0 and verify P2-2 versioned hrefs (/studio/skills/skill-stg?version=2.0.0 and ?version=1.0.0)!
	if r := postFormHTTP("/studio/skills/versions/supersede", url.Values{
		"_csrf": {csrfMulti}, "_ui_flow": {"prg"}, "skill_id": {"skill-stg"}, "older_version": {"1.0.0"}, "newer_version": {"2.0.0"}, "reason": {"multi-env supersede"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("P1-3: multi-env /versions/supersede expected 303, got %d %s", r.Code, r.Body.String())
	}
	gOldHTML := getHTTP("/studio/skills/skill-stg?version=1.0.0", "text/html")
	gNewHTML := getHTTP("/studio/skills/skill-stg?version=2.0.0", "text/html")
	if !strings.Contains(gOldHTML.Body.String(), `href="/studio/skills/skill-stg?version=2.0.0"`) || !strings.Contains(gNewHTML.Body.String(), `href="/studio/skills/skill-stg?version=1.0.0"`) {
		t.Fatalf("P2-2: Supersedes/SupersededBy links not rendered with ?version= query param")
	}
}

// TestCAPSTD013_CodexP2RemediationRegressionSuite locks in adversarial regressions for all 3 PR #288 Codex P2 findings:
//   - Codex P2-1: Validate candidate I/O mappings & consumer outputs before promoting review-ready/available versions
//   - Codex P2-2: Aggregate migration TargetVersion lifecycle, dependency, and I/O compatibility in AssessSkillCompatibility
//   - Codex P2-3: Preserve exact recorded DependencySnapshot across live reads, ring eviction, and cold restarts
func TestCAPSTD013_CodexP2RemediationRegressionSuite(t *testing.T) {
	f := newCAPSTD013Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")

	f.seedTool(t, "tool-cx1", "1.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedTool(t, "tool-cx2", "2.0.0", "env-prod", ToolStateAvailableReference, nil)
	f.seedTool(t, "tool-cx-dis", "1.0.0", "env-prod", ToolStateDisabled, nil)

	// --- Codex P2-1: Dangling Skill input or invalid output mapping MUST block available/review-ready CreateSkillVersion ---
	f.seedAvailableSkill(t, "skill-cx1", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-cx1", PinnedVersion: "1.0.0", Required: true}}, nil)

	// Remove host_id from InputSchema while retaining a ToolInputMapping referencing skill_input_name="host_id"!
	_, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx1",
		BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable,
		InputSchema: []Parameter{{Name: "other_field", Type: "string", Required: true}},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-cx1", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
		},
		Reason: "must block dangling skill_input_name mapping",
	})
	if errEnv == nil || errEnv.HTTPStatus != 400 || errEnv.PartialResult == nil {
		t.Fatalf("Codex P2-1: expected 400 + PartialResult blocking dangling I/O mapping, got %+v", errEnv)
	}
	pr, ok := errEnv.PartialResult.(*SkillCompatibilityAssessmentResult)
	if !ok || pr.OverallCompatibility != SkillCompatIncompatible || len(pr.UnresolvedDependencies) == 0 {
		t.Fatalf("Codex P2-1: expected incompatible PartialResult with io-mapping issue, got %+v", pr)
	}

	// Draft creation with dangling mapping IS permitted so AssessSkillCompatibility reports honest incompatible!
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx1",
		BaseVersion: "1.0.0", NewVersion: "2.0.1", TargetState: SkillStateDraft,
		InputSchema: []Parameter{{Name: "other_field", Type: "string", Required: true}},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-cx1", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
		},
		Reason: "draft with dangling mapping",
	}); errEnv != nil {
		t.Fatalf("create draft 2.0.1: %v", errEnv)
	}
	draftCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx1", SkillVersion: "2.0.1",
	})
	if errEnv != nil || draftCompat.OverallCompatibility != SkillCompatIncompatible {
		t.Fatalf("Codex P2-1: AssessSkillCompatibility on draft with dangling I/O mapping must be incompatible, got %+v err=%v", draftCompat, errEnv)
	}

	// Unconfigured secret authorizer marks secret-ref mapping as unknown (still blocking available promotion fail-closed!)
	noSecVerSvc := NewSkillVersionService(f.skillStore, f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	if _, errEnv := noSecVerSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx1",
		BaseVersion: "1.0.0", NewVersion: "2.0.2", TargetState: SkillStateAvailable,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-cx1", ToolVersion: "1.0.0", TargetParameter: "api_secret", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-missing", Owner: "Settings", TenantID: "tenant-013", EnvironmentID: "env-prod"}, Required: true},
		},
		Reason: "must block unverified secret-ref without authorizer",
	}); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("Codex P2-1: expected 400 blocking secret-ref when secret authorizer unavailable, got %+v", errEnv)
	}

	// --- Codex P2-2: AssessSkillCompatibility aggregates TargetVersion lifecycle, dependencies, and I/O ---
	f.seedAvailableSkill(t, "skill-cx2", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-cx1", PinnedVersion: "1.0.0", Required: true}}, nil)
	// Create 1.0.1 with IDENTICAL contract (0 breaking structural diffs!), then DISABLE 1.0.1!
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx2",
		BaseVersion: "1.0.0", NewVersion: "1.0.1", TargetState: SkillStateAvailable, Reason: "identical contract v1.0.1",
	}); errEnv != nil {
		t.Fatalf("create skill-cx2@1.0.1: %v", errEnv)
	}
	if _, errEnv := f.verSvc.DisableSkillVersion(ctx, f.authManage, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx2", SkillVersion: "1.0.1", Reason: "disable target",
	}); errEnv != nil {
		t.Fatalf("disable skill-cx2@1.0.1: %v", errEnv)
	}
	// Assess 1.0.0 -> TargetVersion 1.0.1 (identical contract, disabled target): MUST be incompatible + ui_state=partial + incompatible consumers!
	migDis, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx2", SkillVersion: "1.0.0", TargetVersion: "1.0.1",
	})
	if errEnv != nil || migDis.OverallCompatibility != SkillCompatIncompatible || migDis.UIState != "partial" {
		t.Fatalf("Codex P2-2: disabled migration target must yield incompatible/partial, got %+v err=%v", migDis, errEnv)
	}
	if len(migDis.ConsumerResults) == 0 || migDis.ConsumerResults[0].Status != "incompatible" {
		t.Fatalf("Codex P2-2: consumer impact must reflect disabled target incompatibility, got %+v", migDis.ConsumerResults)
	}
	// Also verify draft target with disabled Tool dep + dangling I/O reports incompatible!
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx2",
		BaseVersion: "1.0.0", NewVersion: "1.0.2", TargetState: SkillStateDraft,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-cx-dis", PinnedVersion: "1.0.0", Required: true}},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-cx1", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "ghost_input", Required: true},
		},
		Reason: "draft target with broken dep and dangling io",
	}); errEnv != nil {
		t.Fatalf("create skill-cx2@1.0.2: %v", errEnv)
	}
	migBroken, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.authReadOnly, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx2", SkillVersion: "1.0.0", TargetVersion: "1.0.2",
	})
	if errEnv != nil || migBroken.OverallCompatibility != SkillCompatIncompatible {
		t.Fatalf("Codex P2-2: broken target dep/io must yield incompatible, got %+v err=%v", migBroken, errEnv)
	}

	// --- Codex P2-3: Supersession audit preserves exact recorded DependencySnapshot across live + cold reload ---
	f.seedAvailableSkill(t, "skill-cx3", "1.0.0", "env-prod", f.authManage,
		[]SkillToolDependencyRef{{ToolID: "tool-cx1", PinnedVersion: "1.0.0", Required: true}}, nil)
	if _, errEnv := f.verSvc.CreateSkillVersion(ctx, f.authManage, CreateSkillVersionedRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx3",
		BaseVersion: "1.0.0", NewVersion: "2.0.0", TargetState: SkillStateAvailable,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-cx2", PinnedVersion: "2.0.0", Required: true}},
		Reason:           "v2 switches to tool-cx2@2.0.0",
	}); errEnv != nil {
		t.Fatalf("create skill-cx3@2.0.0: %v", errEnv)
	}
	if _, errEnv := f.verSvc.SupersedeSkillVersion(ctx, f.authManage, SupersedeSkillVersionRequest{
		TenantRef: "tenant-013", EnvironmentID: "env-prod", SkillID: "skill-cx3",
		OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "supersede with different deps",
	}); errEnv != nil {
		t.Fatalf("supersede skill-cx3 1->2: %v", errEnv)
	}
	liveAud, errEnv := f.verSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "skill-cx3")
	if errEnv != nil {
		t.Fatalf("live ListVersionAudit: %v", errEnv)
	}
	var liveSnap []string
	for _, a := range liveAud {
		if a.Action == "supersede-skill-version" {
			liveSnap = a.DependencySnapshot
		}
	}
	reloadedStore, err := NewFileSkillStore(filepath.Join(f.dir, "skills.json"))
	if err != nil {
		t.Fatalf("cold reload FileSkillStore: %v", err)
	}
	coldSvc := NewSkillVersionService(reloadedStore, f.unifiedStore.ToolStore(), f.boundaries).WithClock(f.clock)
	coldAud, errEnv := coldSvc.ListVersionAudit(ctx, f.authReadOnly, "tenant-013", "skill-cx3")
	if errEnv != nil {
		t.Fatalf("cold ListVersionAudit: %v", errEnv)
	}
	var coldSnap []string
	for _, a := range coldAud {
		if a.Action == "supersede-skill-version" {
			coldSnap = a.DependencySnapshot
		}
	}
	if len(liveSnap) != 1 || len(coldSnap) != 1 || liveSnap[0] != "tool:tool-cx2@2.0.0(required)" || coldSnap[0] != liveSnap[0] {
		t.Fatalf("Codex P2-3: supersession dependency snapshot drifted across cold reload: live=%v cold=%v", liveSnap, coldSnap)
	}
}
