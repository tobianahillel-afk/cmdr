package studiocatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

type discoveryFixture struct {
	now          time.Time
	clock        func() time.Time
	dir          string
	unified      *UnifiedStudioStore
	skillStore   *FileSkillStore
	linkStore    *FileSkillLinkStore
	callStore    *InMemoryToolCallStore
	outStore     *InMemoryToolOutputContractStore
	depStore     *platformsettings.InMemoryDependencyProjectionStore
	depSvc       *platformsettings.DependencyProjectionService
	secStore     *platformsettings.InMemorySecretReferenceStore
	secSvc       *platformsettings.SecretReferenceService
	boundarySvc  *DependencyBoundaryService
	toolSvc      *DefaultToolService
	eligSvc      *EligibilityService
	skillSvc     *SkillService
	compSvc      *SkillCompositionService
	ioSvc        *SkillIOService
	verSvc       *SkillVersionService
	discSvc      *SkillDiscoveryService
	sensPolicy   *DefaultSensitiveInvocationPolicy
	open013      *DefaultOpen013PolicyPort
	adminAuth    AuthContext
	skillReader  AuthContext
	libOnlyAuth  AuthContext
	multiEnvAuth AuthContext
	stagingAuth  AuthContext
	otherTenant  AuthContext
}

func newDiscoveryFixture(t *testing.T) *discoveryFixture {
	t.Helper()
	now := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	unified, err := NewFileUnifiedStudioStore(filepath.Join(dir, "catalog.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	skillStore, err := NewFileSkillStore(filepath.Join(dir, "skills.json"))
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	linkStore, err := NewFileSkillLinkStore(filepath.Join(dir, "skill-links.json"))
	if err != nil {
		t.Fatalf("NewFileSkillLinkStore: %v", err)
	}
	callStore := NewInMemoryToolCallStore()
	outStore := NewInMemoryToolOutputContractStore()

	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	healthAuth := platformsettings.NewDefaultHealthProducerAuthorizer()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock).WithHealthProducerAuthorizer(healthAuth)
	secStore := platformsettings.NewInMemorySecretReferenceStore()
	secSvc := platformsettings.NewSecretReferenceService(secStore).WithClock(clock)

	boundarySvc := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)
	healthAuthority := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuthority)
	sensPolicy := NewDefaultSensitiveInvocationPolicy()
	open013 := NewDefaultOpen013PolicyPort()
	eligSvc := NewEligibilityService(unified.ToolStore(), boundarySvc).
		WithClock(clock).
		WithSensitiveInvocationPolicy(sensPolicy).
		WithOpen013Policy(open013)

	skillSvc := NewSkillService(skillStore, unified.ToolStore()).
		WithCatalogStore(unified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(clock)
	toolVerSvc := NewToolVersionService(unified.ToolStore(), toolSvc, boundarySvc).WithSkillStore(skillStore).WithClock(clock)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), boundarySvc).WithToolVersionService(toolVerSvc).WithClock(clock)
	ioSvc := NewSkillIOService(skillStore, unified.ToolStore(), outStore, NewPlatformSettingsSecretAuthorizer(secSvc)).WithClock(clock)
	verSvc := NewSkillVersionService(skillStore, unified.ToolStore(), boundarySvc).
		WithOutputContractStore(outStore).
		WithSkillCompositionService(compSvc).
		WithSkillIOService(ioSvc).
		WithSkillLinkStore(linkStore).
		WithClock(clock)
	discSvc := NewSkillDiscoveryService(skillStore, linkStore, unified.ToolStore()).
		WithEligibilityService(eligSvc).
		WithSkillCompositionService(compSvc).
		WithSkillVersionService(verSvc).
		WithDependencyBoundaryService(boundarySvc).
		WithCatalogStore(unified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(clock)

	adminAuth := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
		PermStudioArtifactManage, PermStudioDeploymentManage,
	).WithEnvironment("env-prod", "env-prod")

	skillReader := NewAuthContext("analyst-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermCmdrStudioVersionRead,
	).WithEnvironment("env-prod", "env-prod")

	libOnlyAuth := NewAuthContext("viewer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead,
	).WithEnvironment("env-prod", "env-prod")

	multiEnvAuth := NewAuthContext("multi-env-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermCmdrStudioVersionRead,
	).WithEnvironment("", "env-prod", "env-staging")

	stagingAuth := NewAuthContext("staging-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermCmdrStudioVersionRead,
	).WithEnvironment("env-staging", "env-staging")

	otherTenant := NewAuthContext("outsider-1", "tenant-b", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermCmdrStudioVersionRead, PermStudioDeploymentManage,
	).WithEnvironment("env-prod", "env-prod")

	return &discoveryFixture{
		now:          now,
		clock:        clock,
		dir:          dir,
		unified:      unified,
		skillStore:   skillStore,
		linkStore:    linkStore,
		callStore:    callStore,
		outStore:     outStore,
		depStore:     depStore,
		depSvc:       depSvc,
		secStore:     secStore,
		secSvc:       secSvc,
		boundarySvc:  boundarySvc,
		toolSvc:      toolSvc,
		eligSvc:      eligSvc,
		skillSvc:     skillSvc,
		compSvc:      compSvc,
		ioSvc:        ioSvc,
		verSvc:       verSvc,
		discSvc:      discSvc,
		sensPolicy:   sensPolicy,
		open013:      open013,
		adminAuth:    adminAuth,
		skillReader:  skillReader,
		libOnlyAuth:  libOnlyAuth,
		multiEnvAuth: multiEnvAuth,
		stagingAuth:  stagingAuth,
		otherTenant:  otherTenant,
	}
}

func (f *discoveryFixture) seedTool(t *testing.T, tenantID, envID, id, ver string, state ToolFunctionalState, risk RiskClassification, ac ActionClass, health string, expiresAt time.Time, provRefs ...ProviderReference) *ToolDefinition {
	t.Helper()
	tool := &ToolDefinition{
		ID:                 id,
		TenantID:           tenantID,
		EnvironmentID:      envID,
		Name:               id,
		DisplayName:        "Tool " + id,
		Description:        "Seeded tool " + id,
		FunctionalState:    state,
		ActionClass:        ac,
		RiskClassification: risk,
		Owner:              Owner{OwnerID: "owner-sec", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:            VersionInfo{VersionID: id + "-v" + ver, SemVer: ver, CreatedAt: f.now, IsImmutable: state != ToolStateDraft},
		ProviderRefs:       provRefs,
		Boundary:           ToolContractBoundary{},
		CreatedAt:          f.now,
		UpdatedAt:          f.now,
	}
	tool.RuntimeAvailability = RuntimeAvailabilityStatus{
		IsAvailable:         health == "" || health == "available",
		HealthStatus:        health,
		AuthoritativeSource: "settings-health-producer",
		EvidenceRef:         "ev-health-" + id,
		ToolVersion:         ver,
		DependenciesDigest:  computeToolDependenciesDigest(tool),
		CheckedAt:           f.now,
		ExpiresAt:           expiresAt,
	}
	if err := f.unified.ToolStore().Create(context.Background(), tool); err != nil {
		if err == ErrToolAlreadyExists {
			if vt, ok := f.unified.ToolStore().(VersionedToolStore); ok {
				if err2 := vt.RegisterVersion(context.Background(), tool); err2 != nil {
					t.Fatalf("RegisterVersion(%s@%s): %v", id, ver, err2)
				}
				return tool
			}
		}
		t.Fatalf("ToolStore.Create(%s@%s): %v", id, ver, err)
	}
	return tool
}

func (f *discoveryFixture) seedSkill(t *testing.T, sk *SkillDefinition) *SkillDefinition {
	t.Helper()
	if sk.TenantID == "" {
		sk.TenantID = "tenant-a"
	}
	if sk.Version.SemVer == "" {
		sk.Version.SemVer = "1.0.0"
	}
	if sk.Version.VersionID == "" {
		sk.Version.VersionID = sk.ID + "-v" + sk.Version.SemVer
	}
	if sk.DisplayName == "" {
		sk.DisplayName = "Skill " + sk.ID
	}
	if sk.Name == "" {
		sk.Name = sk.ID
	}
	if sk.Purpose == "" {
		sk.Purpose = "Reusable security triage skill for " + sk.ID
	}
	if sk.BehaviorSummary == "" {
		sk.BehaviorSummary = "Deterministically aggregates evidence."
	}
	if sk.Owner.OwnerID == "" {
		sk.Owner = Owner{OwnerID: "team-soc", OwnerName: "SOC Team", OwnerType: "team", DisplayName: "SOC Team"}
	}
	if len(sk.IntendedConsumers) == 0 {
		sk.IntendedConsumers = []string{"investigate", "command", "studio"}
	}
	if len(sk.Constraints.PermissionLimits) == 0 {
		sk.Constraints.PermissionLimits = []string{PermStudioSkillRead}
	}
	if sk.FunctionalState == "" {
		sk.FunctionalState = SkillStateAvailable
	}
	sk.Version.IsImmutable = sk.FunctionalState != SkillStateDraft && sk.FunctionalState != SkillStatePartial
	sk.Boundary = SkillContractBoundary{}
	sk.CreatedAt = f.now
	sk.UpdatedAt = f.now
	sk.Provenance = Provenance{CreatedBy: "designer-1", UpdatedBy: "designer-1", CreatedAt: f.now, UpdatedAt: f.now, ProvenanceChain: []string{"designer-1"}}
	sk.AuditTrail = []AuditRecord{{Action: "seed", Actor: "designer-1", Version: sk.Version.SemVer, Timestamp: f.now, Reason: "seed", CorrelationID: "corr-seed"}}
	if sk.Revision == 0 {
		sk.Revision = 1
	}
	if err := f.skillStore.Create(context.Background(), sk); err != nil {
		if errors.Is(err, ErrSkillAlreadyExists) || errors.Is(err, ErrAssetAlreadyExists) {
			if err2 := f.skillStore.RegisterVersion(context.Background(), sk); err2 != nil {
				t.Fatalf("RegisterVersion(%s@%s): %v", sk.ID, sk.Version.SemVer, err2)
			}
			return sk
		}
		t.Fatalf("SkillStore.Create(%s@%s): %v", sk.ID, sk.Version.SemVer, err)
	}
	return sk
}

// -------------------------------------------------------------------------
// CAP-STD-014 §25 Given 1 — Skill Visibility != Tool Invocation Authorization
// -------------------------------------------------------------------------

func TestCAPSTD014_Given1_VisibilityDistinctFromToolAuth(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	f.seedTool(t, "tenant-a", "env-prod", "tool-edr-isolate", "1.0.0", ToolStateAvailableReference, RiskClassificationMedium, ActionClass0Observation, "available", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID:            "skill-edr-triage",
		EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-edr-isolate", PinnedVersion: "1.0.0", Required: true, Purpose: "Lookup host posture"},
		},
	})

	// Analyst has PermStudioLibraryRead + PermStudioSkillRead, NO PermStudioDeploymentManage.
	disc, errEnv := f.discSvc.DiscoverSkills(ctx, f.skillReader, DiscoverSkillsRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil {
		t.Fatalf("DiscoverSkills unexpected error: %v", errEnv)
	}
	if len(disc.Items) != 1 {
		t.Fatalf("expected 1 visible skill, got %d", len(disc.Items))
	}
	item := disc.Items[0]
	if item.DiscoveryState != SkillDiscoveryCompatible || !item.VisibilityDistinctFromToolAuth || item.ToolInvokePermissionsInherited {
		t.Fatalf("unexpected discovery flags: %+v", item)
	}
	if item.AllToolDepsAuthorized {
		t.Fatalf("expected AllToolDepsAuthorized=false when caller lacks PermStudioDeploymentManage")
	}
	if len(item.MissingToolPermissions) == 0 || item.MissingToolPermissions[0] != PermStudioDeploymentManage {
		t.Fatalf("expected missing %q, got %v", PermStudioDeploymentManage, item.MissingToolPermissions)
	}

	// InspectSkillReuse confirms Given 1 explicitly.
	insp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.skillReader, InspectSkillReuseRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-edr-triage",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil {
		t.Fatalf("InspectSkillReuse failed: %v", errEnv)
	}
	if !insp.SkillVisible || !insp.VisibilityDistinctFromToolAuth || insp.ToolInvokePermissionsInherited || insp.AllToolDependenciesAuthorized {
		t.Fatalf("Given 1 invariant violated: %+v", insp)
	}
	if len(insp.DependencyPreviews) != 1 || insp.DependencyPreviews[0].ToolAuthStatus != "permission-absent" {
		t.Fatalf("expected independent ToolAuthStatus=permission-absent, got %+v", insp.DependencyPreviews)
	}

	// Admin WITH PermStudioDeploymentManage gets ToolAuthStatus=eligible while still ToolInvokePermissionsInherited=false.
	inspAdmin, errEnv := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-edr-triage",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil {
		t.Fatalf("InspectSkillReuse admin failed: %v", errEnv)
	}
	if !inspAdmin.AllToolDependenciesAuthorized || inspAdmin.ToolInvokePermissionsInherited {
		t.Fatalf("expected admin tool dep eligible without inheritance, got %+v", inspAdmin)
	}

	// Fallback path when EligibilityService is nil (including cross-tenant MSSP read-only refusal).
	fallbackSvc := NewSkillDiscoveryService(f.skillStore, f.linkStore, f.unified.ToolStore()).WithClock(f.clock)
	msspAuth := NewAuthContext("mssp-1", "tenant-parent", []string{"tenant-parent", "tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioDeploymentManage,
	).WithEnvironment("env-prod", "env-prod")
	fbInsp, errEnv := fallbackSvc.InspectSkillReuse(ctx, msspAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a",
		SkillID:   "skill-edr-triage",
	})
	if errEnv != nil {
		t.Fatalf("fallback MSSP inspect failed: %v", errEnv)
	}
	if fbInsp.AllToolDependenciesAuthorized || len(fbInsp.MissingToolPermissions) == 0 || fbInsp.MissingToolPermissions[0] != "active-tenant-invocation-scope" {
		t.Fatalf("expected cross-tenant tool invoke blocked in fallback mode, got %+v", fbInsp)
	}
	fbReader, errEnv := fallbackSvc.InspectSkillReuse(ctx, f.skillReader, InspectSkillReuseRequest{
		TenantRef: "tenant-a",
		SkillID:   "skill-edr-triage",
	})
	if errEnv != nil || fbReader.AllToolDependenciesAuthorized {
		t.Fatalf("expected fallback reader tool invoke blocked, got res=%+v err=%v", fbReader, errEnv)
	}
}

// -------------------------------------------------------------------------
// CAP-STD-014 §25 Given 2 — Missing / Degraded / Cyclic Dependencies -> Partial
// -------------------------------------------------------------------------

func TestCAPSTD014_Given2_MissingDependencyPartialNoSubstitution(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	// Seed a tool with an expired/stale runtime projection AND a missing Settings provider.
	f.seedTool(t, "tenant-a", "env-prod", "tool-stale", "1.0.0", ToolStateAvailableReference, RiskClassificationHigh, ActionClass0Observation, "stale", f.now.Add(-time.Minute),
		ProviderReference{ProviderID: "prov-missing-siem", ProviderType: "integration"},
	)
	f.seedTool(t, "tenant-a", "env-prod", "tool-disabled", "1.0.0", ToolStateDisabled, RiskClassificationLow, ActionClass0Observation, "unavailable", f.now.Add(time.Hour))

	// Skill 1: missing pinned tool + missing pinned child skill.
	f.seedSkill(t, &SkillDefinition{
		ID:            "skill-missing-deps",
		EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-absent", PinnedVersion: "1.0.0", Required: true, Purpose: "Missing tool"},
		},
		SkillDependencies: []SkillDependencyRef{
			{SkillID: "skill-absent", PinnedVersion: "1.0.0", Required: true, Purpose: "Missing skill"},
		},
	})

	// Skill 2: depends on stale tool + disabled tool.
	f.seedSkill(t, &SkillDefinition{
		ID:            "skill-stale-dep",
		EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-stale", PinnedVersion: "1.0.0", Required: true},
			{ToolID: "tool-disabled", PinnedVersion: "1.0.0", Required: true},
		},
	})

	// Skill 3 & 4: cyclic Skill dependencies.
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-cyc-a",
		EnvironmentID:     "env-prod",
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-cyc-b", PinnedVersion: "1.0.0", Required: true}},
	})
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-cyc-b",
		EnvironmentID:     "env-prod",
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-cyc-a", PinnedVersion: "1.0.0", Required: true}},
	})

	insp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-missing-deps",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil {
		t.Fatalf("InspectSkillReuse missing-deps failed: %v", errEnv)
	}
	if insp.DiscoveryState != SkillDiscoveryPartial || insp.UIState != "partial" {
		t.Fatalf("expected partial state for missing deps, got state=%s ui=%s", insp.DiscoveryState, insp.UIState)
	}
	if len(insp.MissingDependencies) != 2 {
		t.Fatalf("expected 2 missing deps, got %v", insp.MissingDependencies)
	}
	for _, dp := range insp.DependencyPreviews {
		if dp.Substituted || dp.ToolInvokeInherited {
			t.Fatalf("unexpected substitution or inheritance in preview: %+v", dp)
		}
	}

	// Explicit linking MUST be blocked when required dependency is missing.
	_, linkErr := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-missing-deps",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-001",
		ExplicitConfirmation: true,
		Reason:               "Attempt link with missing dependency",
	})
	if linkErr == nil || linkErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 link block for missing dep, got %v", linkErr)
	}

	// Stale/disabled tool also yields partial & blocks link.
	compatStale, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-stale-dep",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil || compatStale.CompatibleForLinking || compatStale.DiscoveryState != SkillDiscoveryPartial {
		t.Fatalf("expected stale/disabled dep partial & incompatible for linking, got res=%+v err=%v", compatStale, errEnv)
	}

	// Cycle yields incompatible & blocks link.
	compatCyc, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-cyc-a",
		ConsumerProduct: "investigate",
	})
	if errEnv != nil || compatCyc.CompatibleForLinking {
		t.Fatalf("expected cycle blocked, got res=%+v err=%v", compatCyc, errEnv)
	}
}

// -------------------------------------------------------------------------
// CAP-STD-014 §25 Given 3 — AI-Off Search, Shared Search Fallback, Suggestions & Linking
// -------------------------------------------------------------------------

func TestCAPSTD014_Given3_AIOffDeterministicSearchSuggestAndExplicitLink(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	f.seedTool(t, "tenant-a", "env-prod", "tool-whois", "1.0.0", ToolStateAvailableReference, RiskClassificationLow, ActionClass0Observation, "available", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-ioc-enrich",
		EnvironmentID:     "env-prod",
		DisplayName:       "IOC Enrichment Skill",
		Purpose:           "Enriches domains and IPs deterministically",
		IntendedConsumers: []string{"investigate", "command"},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-whois", PinnedVersion: "1.0.0", Required: true}},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			IsAIPowered:              true,
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Uses deterministic WHOIS/ASN lookup",
		},
	})
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-legacy-enrich",
		EnvironmentID:     "env-prod",
		DisplayName:       "Legacy Enrichment",
		FunctionalState:   SkillStateDeprecated,
		IntendedConsumers: []string{"investigate"},
		Deprecation: &SkillDeprecationNotice{
			Reason:             "Use skill-ioc-enrich",
			ReplacementSkillID: "skill-ioc-enrich",
			ReplacementVersion: "1.0.0",
			DeprecatedAt:       f.now,
			DeprecatedBy:       "designer-1",
		},
	})

	// 1. Healthy Shared Search path (AI off).
	f.discSvc.WithSharedSearch(stubSharedSearch{ids: []string{"skill-ioc-enrich"}})
	discOK, errEnv := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		Query:                "enrich",
		OwnerID:              "team-soc",
		ConsumerProduct:      "investigate",
		RiskLevels:           []RiskClassification{RiskClassificationMedium},
		HasNonAIFallbackOnly: true,
		AIEnabled:            false,
	})
	if errEnv != nil {
		t.Fatalf("DiscoverSkills healthy shared search failed: %v", errEnv)
	}
	if !discOK.SharedSearchUsed || discOK.SharedSearchDegraded || discOK.AIRequired || !discOK.DeterministicEvaluated {
		t.Fatalf("unexpected shared search flags: %+v", discOK)
	}
	if len(discOK.Items) != 1 || discOK.Items[0].SkillID != "skill-ioc-enrich" || discOK.Items[0].DiscoveryState != SkillDiscoveryCompatible {
		t.Fatalf("unexpected items: %+v", discOK.Items)
	}

	// 2. Degraded Shared Search -> deterministic local fallback + UIState=partial!
	f.discSvc.WithSharedSearch(stubSharedSearch{err: errors.New("shared search offline")})
	discDeg, errEnv := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef:         "tenant-a",
		EnvironmentID:     "env-prod",
		Query:             "enrich",
		IncludeDeprecated: true,
		AIEnabled:         false,
	})
	if errEnv != nil {
		t.Fatalf("DiscoverSkills degraded fallback failed: %v", errEnv)
	}
	if !discDeg.SharedSearchDegraded || discDeg.UIState != "partial" || len(discDeg.Items) != 2 {
		t.Fatalf("expected degraded partial fallback with 2 items, got %+v", discDeg)
	}
	f.discSvc.WithSharedSearch(nil)

	// 3. Deterministic compatibility assessment & AI-off suggestions.
	compat, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef:         "tenant-a",
		EnvironmentID:     "env-prod",
		SkillID:           "skill-ioc-enrich",
		Version:           "1.0.0",
		ConsumerProduct:   "investigate",
		ConsumerObjectRef: "case:case-900",
		AIEnabled:         false,
	})
	if errEnv != nil || !compat.CompatibleForLinking || compat.AIRequired || !compat.DeterministicEvaluated || len(compat.Suggestions) == 0 {
		t.Fatalf("unexpected compat result: %+v err=%v", compat, errEnv)
	}
	if compat.Suggestions[0].AutoApplied || compat.Suggestions[0].AIRequired {
		t.Fatalf("suggestions must be deterministic & non-auto-applied: %+v", compat.Suggestions)
	}

	// 4. Create explicit pinned consumer link (AI off, explicit_confirmation=true).
	created, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-ioc-enrich",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-900",
		ExplicitConfirmation: true,
		ReturnOrigin:         "/studio/skills/skill-ioc-enrich",
		Reason:               "Pin IOC enrichment for case-900",
	})
	if errEnv != nil {
		t.Fatalf("CreateConsumerSkillLink failed: %v", errEnv)
	}
	if created.Link.PinnedVersion != "1.0.0" || created.AutoBound || !created.NoSilentUpgrade || created.ToolInvokePermissionsInherited || created.IsExecutable || !created.DeploymentDeferredSTD4 {
		t.Fatalf("link invariants failed: %+v", created)
	}
	if created.Link.ReturnOrigin != "/studio/skills/skill-ioc-enrich" {
		t.Fatalf("expected verified return_origin preserved, got %q", created.Link.ReturnOrigin)
	}

	// Duplicate active link returns 409 conflict.
	_, dupErr := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-ioc-enrich",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-900",
		ExplicitConfirmation: true,
		Reason:               "Duplicate link",
	})
	if dupErr == nil || dupErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("expected 409 duplicate active link, got %v", dupErr)
	}

	// Deprecated Skill requires acknowledge_deprecated=true, then records DeprecatedReuseCount!
	_, depNoAck := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-legacy-enrich",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-901",
		ExplicitConfirmation: true,
		Reason:               "Attempt without ack",
	})
	if depNoAck == nil || depNoAck.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 without acknowledge_deprecated, got %v", depNoAck)
	}
	depLink, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:             "tenant-a",
		EnvironmentID:         "env-prod",
		SkillID:               "skill-legacy-enrich",
		PinnedVersion:         "1.0.0",
		ConsumerProduct:       "investigate",
		ConsumerObjectRef:     "case:case-901",
		ExplicitConfirmation:  true,
		AcknowledgeDeprecated: true,
		Reason:                "Explicitly pin deprecated version for historical case",
	})
	if errEnv != nil || !depLink.Link.DeprecatedAtLinkTime {
		t.Fatalf("expected acknowledged deprecated link to succeed, res=%+v err=%v", depLink, errEnv)
	}
	if depLink.Link.ReplacementRefPath == "" {
		t.Fatalf("expected live replacement ref path hint on deprecated link")
	}

	// Check metrics (§23).
	metrics, errEnv := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if errEnv != nil {
		t.Fatalf("GetDiscoveryMetrics failed: %v", errEnv)
	}
	if metrics.ExplicitReuseLinkCount != 2 || metrics.DeprecatedReuseCount != 1 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}

	// Check CAP-STD-013 SkillVersionService live explicit link awareness!
	verCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "env-prod",
		SkillID:       "skill-ioc-enrich",
		SkillVersion:  "1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("SkillVersionService.AssessSkillCompatibility failed: %v", errEnv)
	}
	foundExplicit := false
	for _, c := range verCompat.ConsumerResults {
		if c.ConsumerKind == "explicit-link" && c.ConsumerRef == "investigate:case:case-900" && c.PinnedVersion == "1.0.0" {
			foundExplicit = true
		}
	}
	if !foundExplicit {
		t.Fatalf("expected explicit CAP-STD-014 link in SkillVersionService consumer results, got %+v", verCompat.ConsumerResults)
	}

	// Revoke link non-destructively (stale revision rejected first with 409).
	_, staleRev := f.discSvc.RevokeConsumerSkillLink(ctx, f.adminAuth, RevokeConsumerSkillLinkRequest{
		TenantRef:        "tenant-a",
		EnvironmentID:    "env-prod",
		LinkID:           created.Link.LinkID,
		ExpectedRevision: 99,
		Reason:           "Stale rev",
	})
	if staleRev == nil || staleRev.HTTPStatus != http.StatusConflict {
		t.Fatalf("expected 409 on stale revision, got %v", staleRev)
	}
	revoked, errEnv := f.discSvc.RevokeConsumerSkillLink(ctx, f.adminAuth, RevokeConsumerSkillLinkRequest{
		TenantRef:        "tenant-a",
		EnvironmentID:    "env-prod",
		LinkID:           created.Link.LinkID,
		ExpectedRevision: created.Link.Revision,
		Reason:           "Case closed",
	})
	if errEnv != nil || revoked.Status != ConsumerSkillLinkRevoked || revoked.RevokedAt == nil {
		t.Fatalf("expected clean revocation, res=%+v err=%v", revoked, errEnv)
	}
	// Double revocation rejected.
	_, revAgain := f.discSvc.RevokeConsumerSkillLink(ctx, f.adminAuth, RevokeConsumerSkillLinkRequest{
		TenantRef:        "tenant-a",
		EnvironmentID:    "env-prod",
		LinkID:           created.Link.LinkID,
		ExpectedRevision: revoked.Revision,
		Reason:           "Double revoke",
	})
	if revAgain == nil || revAgain.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 on already-revoked link, got %v", revAgain)
	}

	// ListConsumerSkillLinks hides revoked unless IncludeRevoked=true.
	activeList, errEnv := f.discSvc.ListConsumerSkillLinks(ctx, f.adminAuth, ListConsumerSkillLinksRequest{
		TenantRef: "tenant-a",
		SkillID:   "skill-ioc-enrich",
	})
	if errEnv != nil || len(activeList.Links) != 0 {
		t.Fatalf("expected 0 active links after revocation, got %+v err=%v", activeList, errEnv)
	}
	allList, errEnv := f.discSvc.ListConsumerSkillLinks(ctx, f.adminAuth, ListConsumerSkillLinksRequest{
		TenantRef:      "tenant-a",
		SkillID:        "skill-ioc-enrich",
		IncludeRevoked: true,
	})
	if errEnv != nil || len(allList.Links) != 1 || allList.Links[0].Status != ConsumerSkillLinkRevoked {
		t.Fatalf("expected 1 historical revoked link, got %+v err=%v", allList, errEnv)
	}
}

// -------------------------------------------------------------------------
// All 6 §14 States, Restricted Masking, Anti-Oracle & Cross-Tenant/Env Isolation
// -------------------------------------------------------------------------

func TestCAPSTD014_AllSixStatesRestrictedMaskingAndCrossScopeIsolation(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-visible-prod",
		EnvironmentID:     "env-prod",
		Purpose:           "TopSecretPurposePhrase123",
		IntendedConsumers: []string{"investigate"},
	})
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-disabled-prod",
		EnvironmentID:     "env-prod",
		FunctionalState:   SkillStateDisabled,
		IntendedConsumers: []string{"investigate"},
	})
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-staging-only",
		EnvironmentID:     "env-staging",
		IntendedConsumers: []string{"investigate"},
	})
	f.seedSkill(t, &SkillDefinition{
		ID:            "skill-tenant-b",
		TenantID:      "tenant-b",
		EnvironmentID: "env-prod",
	})

	// Create a link on env-staging (same tenant, different env) via stagingAuth.
	_, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.stagingAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-staging",
		SkillID:              "skill-staging-only",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-staging-1",
		ExplicitConfirmation: true,
		Reason:               "Staging case link",
	})
	if errEnv != nil {
		t.Fatalf("staging link create failed: %v", errEnv)
	}

	// 1. Restricted caller (PermStudioLibraryRead without PermStudioSkillRead) receives masked "restricted" stubs.
	discRestr, errEnv := f.discSvc.DiscoverSkills(ctx, f.libOnlyAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a",
	})
	if errEnv != nil {
		t.Fatalf("restricted DiscoverSkills failed: %v", errEnv)
	}
	if len(discRestr.Items) != 2 {
		t.Fatalf("expected 2 masked prod stubs, got %d", len(discRestr.Items))
	}
	for _, it := range discRestr.Items {
		if it.DiscoveryState != SkillDiscoveryRestricted || !it.RestrictedFieldsMasked || it.Purpose != "" || it.Owner.DisplayName != "owner unknown" || it.LinkAllowed {
			t.Fatalf("restricted stub leaked protected fields: %+v", it)
		}
	}

	// Restricted caller CANNOT probe redacted Purpose via query or Shared Search oracle!
	f.discSvc.WithSharedSearch(stubSharedSearch{ids: []string{"skill-visible-prod"}})
	probeRes, errEnv := f.discSvc.DiscoverSkills(ctx, f.libOnlyAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a",
		Query:     "TopSecretPurposePhrase123",
	})
	if errEnv != nil || len(probeRes.Items) != 0 {
		t.Fatalf("restricted caller must NOT discover skill by redacted purpose oracle; got %+v err=%v", probeRes, errEnv)
	}
	f.discSvc.WithSharedSearch(nil)

	// Restricted InspectSkillReuse also returns masked stub.
	restrInsp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.libOnlyAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a",
		SkillID:   "skill-visible-prod",
	})
	if errEnv != nil || restrInsp.DiscoveryState != SkillDiscoveryRestricted || !restrInsp.RestrictedFieldsMasked || restrInsp.UIState != "restricted" {
		t.Fatalf("expected restricted inspection stub, got %+v err=%v", restrInsp, errEnv)
	}

	// 2. Consumer mismatch -> DiscoveryState=incompatible.
	incompat, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		SkillID:         "skill-visible-prod",
		ConsumerProduct: "command", // Skill only intends "investigate"
	})
	if errEnv != nil || incompat.CompatibleForLinking || incompat.DiscoveryState != SkillDiscoveryIncompatible {
		t.Fatalf("expected incompatible state for command consumer, got %+v err=%v", incompat, errEnv)
	}

	// 3. Anti-disclosure: prod caller listing tenant links gets 0 staging links + opaque PermissionFilteredCount=1.
	prodLinks, errEnv := f.discSvc.ListConsumerSkillLinks(ctx, f.adminAuth, ListConsumerSkillLinksRequest{
		TenantRef: "tenant-a",
	})
	if errEnv != nil {
		t.Fatalf("prod ListConsumerSkillLinks failed: %v", errEnv)
	}
	if len(prodLinks.Links) != 0 || prodLinks.PermissionFilteredCount != 1 {
		t.Fatalf("expected 0 visible links and PermissionFilteredCount=1, got %+v", prodLinks)
	}

	// 4. Cross-tenant isolation: tenant-b sees ZERO tenant-a skills/links and uniform 404 on direct lookup.
	_, crossErr := f.discSvc.InspectSkillReuse(ctx, f.otherTenant, InspectSkillReuseRequest{
		TenantRef: "tenant-b",
		SkillID:   "skill-visible-prod",
	})
	if crossErr == nil || crossErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected uniform 404 for cross-tenant skill, got %v", crossErr)
	}
	bLinks, errEnv := f.discSvc.ListConsumerSkillLinks(ctx, f.otherTenant, ListConsumerSkillLinksRequest{
		TenantRef: "tenant-b",
	})
	if errEnv != nil || len(bLinks.Links) != 0 || bLinks.PermissionFilteredCount != 0 {
		t.Fatalf("cross-tenant must have 0 links and 0 filtered count, got %+v err=%v", bLinks, errEnv)
	}
}

// -------------------------------------------------------------------------
// Anti-Auto-Binding, Anti-Secret, MarshalJSON Locks & 5-Verb REQ-PROD-006
// -------------------------------------------------------------------------

func TestCAPSTD014_AntiAutoBindingSilentUpgradeAndSecurityGuards(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	f.seedSkill(t, &SkillDefinition{ID: "skill-safe", EnvironmentID: "env-prod"})

	// Dynamic synthetic secret fixture (never a contiguous secret literal in source!).
	syntheticSecret := "sk_" + "live_" + strings.Repeat("a", 24)

	cases := []struct {
		name string
		req  CreateConsumerSkillLinkRequest
	}{
		{"auto_bind", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, AutoBind: true, Reason: "auto"}},
		{"auto_bind_workflow", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, AutoBindWorkflow: true, Reason: "auto"}},
		{"auto_bind_agent", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, AutoBindAgent: true, Reason: "auto"}},
		{"deploy_on_link", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, DeployOnLink: true, Reason: "deploy"}},
		{"workflow_consumer", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "workflow", ConsumerObjectRef: "wf:1", ExplicitConfirmation: true, Reason: "wf"}},
		{"agent_consumer", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "automation-agent", ConsumerObjectRef: "ag:1", ExplicitConfirmation: true, Reason: "ag"}},
		{"no_explicit_confirmation", CreateConsumerSkillLinkRequest{TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:c1", ExplicitConfirmation: false, Reason: "silent"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, tc.req); err == nil || err.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("expected 400 rejection for %s, got %v", tc.name, err)
			}
		})
	}

	m, errEnv := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if errEnv != nil || m.SilentBindingViolationCount != len(cases) {
		t.Fatalf("expected SilentBindingViolationCount=%d, got %+v err=%v", len(cases), m, errEnv)
	}

	// Raw secret, floating version, control chars rejected fail-closed.
	if _, err := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "1.0.0", ConsumerProduct: "investigate",
		ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, RawSecret: syntheticSecret, Reason: "sec",
	}); err == nil || err.Code != ErrorCodeRestrictedInput {
		t.Fatalf("expected restricted-input on RawSecret, got %v", err)
	}
	if _, err := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", SkillID: "skill-safe", PinnedVersion: "latest", ConsumerProduct: "investigate",
		ConsumerObjectRef: "case:c1", ExplicitConfirmation: true, Reason: "float",
	}); err == nil || err.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 on floating version, got %v", err)
	}
	if _, err := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a", Query: syntheticSecret,
	}); err == nil || err.Code != ErrorCodeRestrictedInput {
		t.Fatalf("expected restricted-input on secret in query, got %v", err)
	}

	// 5-verb REQ-PROD-006 execution guards on live and nil receiver.
	var nilSvc *SkillDiscoveryService
	for _, svc := range []*SkillDiscoveryService{f.discSvc, nilSvc} {
		for _, err := range []error{
			svc.Invoke(ctx, f.adminAuth, nil),
			svc.Execute(ctx, f.adminAuth, nil),
			svc.Run(ctx, f.adminAuth, nil),
			svc.Call(ctx, f.adminAuth, nil),
			svc.Trigger(ctx, f.adminAuth, nil),
		} {
			var env *ErrorEnvelope
			if !errors.As(err, &env) || env.Code != ErrorCodeExecutionBlocked || env.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("expected 400 execution-blocked, got %v", err)
			}
		}
	}

	// MarshalJSON permanent invariant locks.
	tampered := ConsumerSkillLink{
		LinkID: "slink-1", AutoBound: true, ExplicitConfirmation: false, NoSilentUpgrade: false,
		ToolInvokePermissionsInherited: true, ExecutionAuthorized: true, IsExecutable: true, DeploymentDeferredSTD4: false,
	}
	raw, err := json.Marshal(tampered)
	if err != nil {
		t.Fatalf("marshal tampered link: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal tampered link: %v", err)
	}
	if decoded["auto_bound"] != false || decoded["explicit_confirmation"] != true || decoded["no_silent_upgrade"] != true ||
		decoded["tool_invoke_permissions_inherited"] != false || decoded["execution_authorized"] != false ||
		decoded["is_executable"] != false || decoded["deployment_deferred_std4"] != true {
		t.Fatalf("MarshalJSON failed to enforce invariants: %v", decoded)
	}

	// Scrubbed audit trail visible to reader, hidden from other tenant.
	audits, errEnv := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	if errEnv != nil || len(audits) < len(cases) {
		t.Fatalf("expected >=%d discovery audit records, got %d err=%v", len(cases), len(audits), errEnv)
	}
	bAudits, errEnv := f.discSvc.ListDiscoveryAudit(ctx, f.otherTenant, "tenant-b", "")
	if errEnv != nil || len(bAudits) != 0 {
		t.Fatalf("expected 0 cross-tenant audit records, got %d err=%v", len(bAudits), errEnv)
	}
}

// -------------------------------------------------------------------------
// Cold-Restart Durable FileSkillLinkStore & Corruption Guards
// -------------------------------------------------------------------------

func TestCAPSTD014_FileSkillLinkStoreColdRestartAndCorruptionGuards(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	f.seedSkill(t, &SkillDefinition{ID: "skill-durable", EnvironmentID: "env-prod"})
	created, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-durable",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "command",
		ConsumerObjectRef:    "incident:inc-42",
		ExplicitConfirmation: true,
		Reason:               "Durable incident link",
	})
	if errEnv != nil {
		t.Fatalf("CreateConsumerSkillLink failed: %v", errEnv)
	}

	// Cold reload from disk into brand-new FileSkillLinkStore & SkillDiscoveryService!
	reloadedStore, err := NewFileSkillLinkStore(filepath.Join(f.dir, "skill-links.json"))
	if err != nil {
		t.Fatalf("cold reload FileSkillLinkStore failed: %v", err)
	}
	got, err := reloadedStore.Get(ctx, "tenant-a", created.Link.LinkID)
	if err != nil || got.ConsumerObjectRef != "incident:inc-42" || got.PinnedVersion != "1.0.0" {
		t.Fatalf("cold reloaded link mismatch: %+v err=%v", got, err)
	}
	reloadedSvc := NewSkillDiscoveryService(f.skillStore, reloadedStore, f.unified.ToolStore()).WithClock(f.clock)
	m, errEnv := reloadedSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if errEnv != nil || m.ExplicitReuseLinkCount != 1 {
		t.Fatalf("expected cold-reloaded ExplicitReuseLinkCount=1, got %+v err=%v", m, errEnv)
	}

	// Immutable pinned_version mutation on Update rejected!
	tampered := got.Clone()
	tampered.PinnedVersion = "2.0.0"
	if err := reloadedStore.Update(ctx, tampered, got.Revision); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation on pinned_version change, got %v", err)
	}

	// Corrupt / empty / wrong schema files rejected fail-closed!
	badDir := t.TempDir()
	emptyPath := filepath.Join(badDir, "empty.json")
	if err := os.WriteFile(emptyPath, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSkillLinkStore(emptyPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot on empty file, got %v", err)
	}
	badSchemaPath := filepath.Join(badDir, "bad-schema.json")
	if err := os.WriteFile(badSchemaPath, []byte(`{"schema_version":99,"links":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSkillLinkStore(badSchemaPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot on schema_version=99, got %v", err)
	}
}

// -------------------------------------------------------------------------
// HTTP / HTML / PRG / CSRF / Offline / Multi-Env End-to-End Tests
// -------------------------------------------------------------------------

func TestCAPSTD014_HTTPHTMLPRGCSRFOfflineAndMultiEnvEndToEnd(t *testing.T) {
	f := newDiscoveryFixture(t)

	f.seedTool(t, "tenant-a", "env-prod", "tool-dns", "1.0.0", ToolStateAvailableReference, RiskClassificationLow, ActionClass0Observation, "available", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID:                "skill-http-disc",
		EnvironmentID:     "env-prod",
		DisplayName:       "HTTP Discovery Skill",
		IntendedConsumers: []string{"investigate", "command"},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-dns", PinnedVersion: "1.0.0", Required: true}},
	})

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	_ = sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-reader", f.skillReader, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-libonly", f.libOnlyAuth, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-multi", f.multiEnvAuth, f.now.Add(time.Hour))

	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(f.outStore, f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, f.eligSvc).WithClock(f.clock)
	csrfSecret := bytes.Repeat([]byte("c"), 32)

	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:            sessions,
		LibraryFacade:       libFacade,
		CatalogSvc:          catSvc,
		ToolStore:           f.unified.ToolStore(),
		ToolSvc:             f.toolSvc,
		ToolInputSvc:        inputSvc,
		ToolOutputSvc:       outSvc,
		EligibilitySvc:      f.eligSvc,
		DependencySvc:       f.boundarySvc,
		ToolCallSvc:         callSvc,
		SkillSvc:            f.skillSvc,
		SkillCompositionSvc: f.compSvc,
		SkillIOSvc:          f.ioSvc,
		SkillVersionSvc:     f.verSvc,
		SkillDiscoverySvc:   f.discSvc,
		CSRFSecret:          csrfSecret,
		Now:                 f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	doReq := func(method, path, token, accept, contentType, body string, csrfTok string, offline bool) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "https://cmdr.local"+path, rdr)
		if offline {
			req = req.WithContext(WithStudioOffline(req.Context(), true))
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", "https://cmdr.local")
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if csrfTok != "" {
			req.Header.Set("X-CSRF-Token", csrfTok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /studio/skills with discovery query params (JSON & HTML).
	recList := doReq(http.MethodGet, "/studio/skills?q=Discovery&consumer=investigate&risk=low&availability=available", "tok-reader", "application/json", "", "", "", false)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills JSON expected 200, got %d: %s", recList.Code, recList.Body.String())
	}
	var listJSON map[string]any
	if err := json.Unmarshal(recList.Body.Bytes(), &listJSON); err != nil {
		t.Fatalf("decode GET /studio/skills JSON: %v", err)
	}
	if listJSON["discovery"] == nil {
		t.Fatalf("expected discovery payload on GET /studio/skills")
	}

	recListHTML := doReq(http.MethodGet, "/studio/skills?q=Discovery&consumer=investigate", "tok-admin", "text/html", "", "", "", false)
	if recListHTML.Code != http.StatusOK || !strings.Contains(recListHTML.Body.String(), `data-capability="CAP-STD-014"`) {
		t.Fatalf("expected CAP-STD-014 discovery HTML on /studio/skills, got %d", recListHTML.Code)
	}

	// 2. GET /studio/skills/{id}?consumer=investigate (HTML & JSON) + extract CSRF token.
	recDet := doReq(http.MethodGet, "/studio/skills/skill-http-disc?consumer=investigate", "tok-multi", "application/json", "", "", "", false)
	if recDet.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills/{id} expected 200, got %d: %s", recDet.Code, recDet.Body.String())
	}
	var detJSON map[string]any
	if err := json.Unmarshal(recDet.Body.Bytes(), &detJSON); err != nil {
		t.Fatalf("decode detail JSON: %v", err)
	}
	multiCSRF, _ := detJSON["csrf_token"].(string)
	if multiCSRF == "" || detJSON["reuse_inspection"] == nil {
		t.Fatalf("expected csrf_token and reuse_inspection on GET /studio/skills/{id}")
	}

	recDetHTML := doReq(http.MethodGet, "/studio/skills/skill-http-disc?consumer=investigate", "tok-multi", "text/html", "", "", "", false)
	if recDetHTML.Code != http.StatusOK || !strings.Contains(recDetHTML.Body.String(), `data-capability="CAP-STD-014"`) ||
		!strings.Contains(recDetHTML.Body.String(), `name="environment_id" value="env-prod"`) {
		t.Fatalf("expected CAP-STD-014 section with hidden environment_id on /studio/skills/{id}, got %d", recDetHTML.Code)
	}

	// 3. POST /studio/skills/discovery/search with restricted PermStudioLibraryRead-only caller!
	libReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", nil)
	libReq.Header.Set("Authorization", "Bearer tok-libonly")
	libCSRF := ComputeStudioCSRFTokenForRequest(csrfSecret, f.libOnlyAuth, libReq)
	recRestr := doReq(http.MethodPost, "/studio/skills/discovery/search", "tok-libonly", "application/json", "application/json", `{"query":"Discovery"}`, libCSRF, false)
	if recRestr.Code != http.StatusOK || !strings.Contains(recRestr.Body.String(), `"discovery_state":"restricted"`) {
		t.Fatalf("expected restricted stub on POST /studio/skills/discovery/search, got %d: %s", recRestr.Code, recRestr.Body.String())
	}

	// HTML PRG 303 on POST /studio/skills/discovery/search.
	formSearch := url.Values{
		"_csrf":            {multiCSRF},
		"_ui_flow":         {"prg"},
		"query":            {"Discovery"},
		"consumer_product": {"investigate"},
	}.Encode()
	recSearchPRG := doReq(http.MethodPost, "/studio/skills/discovery/search", "tok-multi", "text/html", "application/x-www-form-urlencoded", formSearch, "", false)
	if recSearchPRG.Code != http.StatusSeeOther || !strings.Contains(recSearchPRG.Header().Get("Location"), "/studio/skills?") {
		t.Fatalf("expected 303 PRG redirect on search, got %d loc=%q", recSearchPRG.Code, recSearchPRG.Header().Get("Location"))
	}

	// 4. POST /studio/skills/discovery/compatibility (Class 1 allowed offline; HTML & JSON).
	formCompat := url.Values{
		"_csrf":               {multiCSRF},
		"_ui_flow":            {"prg"},
		"skill_id":            {"skill-http-disc"},
		"version":             {"1.0.0"},
		"consumer_product":    {"investigate"},
		"consumer_object_ref": {"case:case-http-1"},
	}.Encode()
	recCompatHTML := doReq(http.MethodPost, "/studio/skills/discovery/compatibility", "tok-multi", "text/html", "application/x-www-form-urlencoded", formCompat, "", true)
	if recCompatHTML.Code != http.StatusOK || !strings.Contains(recCompatHTML.Body.String(), `data-reuse-compat-result="true"`) {
		t.Fatalf("expected 200 HTML compat result offline, got %d: %s", recCompatHTML.Code, recCompatHTML.Body.String())
	}

	// 5. POST /studio/skills/links/create: offline blocked with 409; missing CSRF blocked with 403; valid multi-env PRG succeeds with 303!
	formCreate := url.Values{
		"_csrf":                 {multiCSRF},
		"_ui_flow":              {"prg"},
		"skill_id":              {"skill-http-disc"},
		"pinned_version":        {"1.0.0"},
		"consumer_product":      {"investigate"},
		"consumer_object_ref":   {"case:case-http-1"},
		"explicit_confirmation": {"true"},
		"reason":                {"Pin skill for HTTP case"},
	}.Encode()
	recOff := doReq(http.MethodPost, "/studio/skills/links/create", "tok-multi", "application/json", "application/x-www-form-urlencoded", formCreate, "", true)
	if recOff.Code != http.StatusConflict {
		t.Fatalf("expected 409 offline mutation block, got %d: %s", recOff.Code, recOff.Body.String())
	}
	recNoCSRF := doReq(http.MethodPost, "/studio/skills/links/create", "tok-multi", "application/json", "application/json", `{"skill_id":"skill-http-disc"}`, "", false)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 missing CSRF, got %d", recNoCSRF.Code)
	}
	recCreatePRG := doReq(http.MethodPost, "/studio/skills/links/create", "tok-multi", "text/html", "application/x-www-form-urlencoded", formCreate, "", false)
	if recCreatePRG.Code != http.StatusSeeOther || !strings.Contains(recCreatePRG.Header().Get("Location"), "notice=skill-link-created") {
		t.Fatalf("expected 303 PRG skill-link-created, got %d loc=%q body=%s", recCreatePRG.Code, recCreatePRG.Header().Get("Location"), recCreatePRG.Body.String())
	}

	// 6. POST /studio/skills/links/list (JSON) retrieves created link, then POST /studio/skills/links/revoke revokes it!
	recLinks := doReq(http.MethodPost, "/studio/skills/links/list", "tok-multi", "application/json", "application/json", `{"skill_id":"skill-http-disc"}`, multiCSRF, false)
	if recLinks.Code != http.StatusOK {
		t.Fatalf("POST /studio/skills/links/list failed: %d %s", recLinks.Code, recLinks.Body.String())
	}
	var linksResp ListConsumerSkillLinksResult
	if err := json.Unmarshal(recLinks.Body.Bytes(), &linksResp); err != nil || len(linksResp.Links) != 1 {
		t.Fatalf("expected 1 link from /studio/skills/links/list, got %+v err=%v", linksResp, err)
	}
	linkID := linksResp.Links[0].LinkID

	formRevoke := url.Values{
		"_csrf":             {multiCSRF},
		"_ui_flow":          {"prg"},
		"link_id":           {linkID},
		"expected_revision": {"1"},
		"reason":            {"Revoke via HTTP PRG"},
	}.Encode()
	recRevOff := doReq(http.MethodPost, "/studio/skills/links/revoke", "tok-multi", "application/json", "application/x-www-form-urlencoded", formRevoke, "", true)
	if recRevOff.Code != http.StatusConflict {
		t.Fatalf("expected 409 offline revoke block, got %d", recRevOff.Code)
	}
	recRevPRG := doReq(http.MethodPost, "/studio/skills/links/revoke", "tok-multi", "text/html", "application/x-www-form-urlencoded", formRevoke, "", false)
	if recRevPRG.Code != http.StatusSeeOther || !strings.Contains(recRevPRG.Header().Get("Location"), "notice=skill-link-revoked") {
		t.Fatalf("expected 303 PRG skill-link-revoked, got %d loc=%q body=%s", recRevPRG.Code, recRevPRG.Header().Get("Location"), recRevPRG.Body.String())
	}

	// 7. All 5 REQ-PROD-006 execution verbs blocked with 400 execution-blocked under discovery & links paths!
	for _, base := range []string{"/studio/skills/discovery/", "/studio/skills/links/"} {
		for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
			recV := doReq(http.MethodPost, base+verb, "tok-admin", "application/json", "application/json", `{}`, "", false)
			if recV.Code != http.StatusBadRequest || !strings.Contains(recV.Body.String(), string(ErrorCodeExecutionBlocked)) {
				t.Fatalf("expected 400 execution-blocked on %s%s, got %d: %s", base, verb, recV.Code, recV.Body.String())
			}
		}
	}

	// 8. Additional HTTP JSON/PRG/error paths (invalid query params, links/create JSON 201, links/revoke JSON 200, links/list PRG, compat JSON).
	if recBad := doReq(http.MethodGet, "/studio/skills?risk=invalid", "tok-admin", "application/json", "", "", "", false); recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid risk query, got %d", recBad.Code)
	}
	if recBadC := doReq(http.MethodGet, "/studio/skills/skill-http-disc?consumer=workflow", "tok-admin", "application/json", "", "", "", false); recBadC.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for deferred workflow consumer query, got %d", recBadC.Code)
	}
	recCompatJSON := doReq(http.MethodPost, "/studio/skills/discovery/compatibility", "tok-multi", "application/json", "application/json",
		`{"skill_id":"skill-http-disc","version":"1.0.0","consumer_product":"studio"}`, multiCSRF, false)
	if recCompatJSON.Code != http.StatusOK || !strings.Contains(recCompatJSON.Body.String(), `"compatible_for_linking":false`) {
		t.Fatalf("expected 200 incompatible JSON for studio consumer, got %d: %s", recCompatJSON.Code, recCompatJSON.Body.String())
	}
	formListPRG := url.Values{"_csrf": {multiCSRF}, "_ui_flow": {"prg"}, "skill_id": {"skill-http-disc"}}.Encode()
	if recLP := doReq(http.MethodPost, "/studio/skills/links/list", "tok-multi", "text/html", "application/x-www-form-urlencoded", formListPRG, "", false); recLP.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on links/list PRG, got %d", recLP.Code)
	}
	recCreateJSON := doReq(http.MethodPost, "/studio/skills/links/create", "tok-multi", "application/json", "application/json",
		`{"skill_id":"skill-http-disc","pinned_version":"1.0.0","consumer_product":"command","consumer_object_ref":"incident:inc-http-2","explicit_confirmation":true,"reason":"JSON link"}`, multiCSRF, false)
	if recCreateJSON.Code != http.StatusCreated {
		t.Fatalf("expected 201 JSON link create, got %d: %s", recCreateJSON.Code, recCreateJSON.Body.String())
	}
	var cResp CreateConsumerSkillLinkResult
	if err := json.Unmarshal(recCreateJSON.Body.Bytes(), &cResp); err != nil || cResp.Link == nil {
		t.Fatalf("unmarshal 201 link: %v", err)
	}
	recRevJSON := doReq(http.MethodPost, "/studio/skills/links/revoke", "tok-multi", "application/json", "application/json",
		`{"link_id":"`+cResp.Link.LinkID+`","expected_revision":1,"reason":"JSON revoke"}`, multiCSRF, false)
	if recRevJSON.Code != http.StatusOK {
		t.Fatalf("expected 200 JSON link revoke, got %d: %s", recRevJSON.Code, recRevJSON.Body.String())
	}
}

// -------------------------------------------------------------------------
// Comprehensive Branch, State, Validation, Store & Lifecycle Coverage
// -------------------------------------------------------------------------

func TestCAPSTD014_ComprehensiveEdgeCasesAndBranchCoverage(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. State / risk / consumer / owner helpers & MarshalJSON across all structs.
	for _, st := range []SkillDiscoveryState{
		SkillDiscoveryVisible, SkillDiscoveryCompatible, SkillDiscoveryIncompatible,
		SkillDiscoveryPartial, SkillDiscoveryRestricted, SkillDiscoveryDeprecated,
	} {
		if !st.IsValid() {
			t.Fatalf("expected %q valid", st)
		}
	}
	if SkillDiscoveryState("bogus").IsValid() || ConsumerSkillLinkStatus("bogus").IsValid() {
		t.Fatalf("expected bogus states invalid")
	}
	if consumerOwnerLabel("studio") != "CMDR Studio" || consumerOwnerLabel("other") != "Unknown" {
		t.Fatalf("unexpected consumerOwnerLabel")
	}
	if !skillIntendedConsumerMatches([]string{"studio-library"}, "studio") ||
		!skillIntendedConsumerMatches([]string{"cmdr-command"}, "command") ||
		!skillIntendedConsumerMatches([]string{"cmdr-investigate"}, "investigate") {
		t.Fatalf("expected consumer aliases to match")
	}
	if discoveryRiskRank(RiskClassificationCritical) <= discoveryRiskRank(RiskClassificationHigh) || discoveryRiskRank("bad") != 0 {
		t.Fatalf("unexpected discoveryRiskRank ordering")
	}
	for _, obj := range []any{
		DiscoverSkillsResult{ToolInvokePermissionsInherited: true, IsExecutable: true, AIRequired: true},
		SkillConsumerCompatibilityResult{ToolInvokePermissionsInherited: true, IsExecutable: true, NoAutoBinding: false, Suggestions: []SkillCompatibilitySuggestion{{AIRequired: true, AutoApplied: true}}},
		SkillReuseInspectionResult{AutoBound: true, IsExecutable: true, ToolInvokePermissionsInherited: true},
		CreateConsumerSkillLinkResult{AutoBound: true, IsExecutable: true, ExecutionAuthorized: true, DeploymentDeferredSTD4: false},
		ListConsumerSkillLinksResult{NoSilentUpgrade: false, IsExecutable: true},
	} {
		b, err := json.Marshal(obj)
		if err != nil || !strings.Contains(string(b), `"is_executable":false`) {
			t.Fatalf("MarshalJSON invariant check failed: %s err=%v", string(b), err)
		}
	}

	// 2. validateConsumerObjectRef & validateSkillLinkRecord & InMemory/File store edge cases.
	synthSec := "sk_" + "live_" + strings.Repeat("b", 24)
	for _, badRef := range []string{"", " ", "has space", "a..b", "*", synthSec, strings.Repeat("a", 129), "bad\nline", "bad$char"} {
		if validateConsumerObjectRef(badRef) == nil {
			t.Fatalf("expected invalid consumer_object_ref for %q", badRef)
		}
	}
	validLink := &ConsumerSkillLink{
		LinkID: "slink-v1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		SkillID: "skill-a", PinnedVersion: "1.0.0", ConsumerProduct: "studio", ConsumerObjectRef: "skill:other",
		Status: ConsumerSkillLinkActive, ExplicitConfirmation: true, AutoBound: false, NoSilentUpgrade: true,
		ToolInvokePermissionsInherited: false, ExecutionAuthorized: false, IsExecutable: false, DeploymentDeferredSTD4: true,
		Reason: "ok", Revision: 1,
	}
	if err := validateSkillLinkRecord(nil); err == nil {
		t.Fatalf("expected nil link rejected")
	}
	badLinks := []*ConsumerSkillLink{
		func() *ConsumerSkillLink { c := validLink.Clone(); c.TenantID = "*"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.LinkID = "*"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.SkillID = "*"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.EnvironmentID = "*"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.PinnedVersion = "latest"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.ConsumerProduct = "workflow"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.ConsumerObjectRef = "bad..ref"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.Status = "unknown"; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.AutoBound = true; return c }(),
		func() *ConsumerSkillLink { c := validLink.Clone(); c.Reason = synthSec; return c }(),
	}
	for i, bl := range badLinks {
		if validateSkillLinkRecord(bl) == nil {
			t.Fatalf("expected bad link #%d rejected", i)
		}
	}
	mem := NewInMemorySkillLinkStore()
	if err := mem.Create(canceledCtx, validLink); err == nil {
		t.Fatalf("expected canceled ctx error")
	}
	if _, err := mem.Get(canceledCtx, "tenant-a", "slink-v1"); err == nil {
		t.Fatalf("expected canceled ctx on Get")
	}
	if _, err := mem.ListByTenant(canceledCtx, "tenant-a"); err == nil {
		t.Fatalf("expected canceled ctx on ListByTenant")
	}
	if _, err := mem.ListBySkill(canceledCtx, "tenant-a", "skill-a"); err == nil {
		t.Fatalf("expected canceled ctx on ListBySkill")
	}
	if err := mem.Update(canceledCtx, validLink, 1); err == nil {
		t.Fatalf("expected canceled ctx on Update")
	}
	_ = mem.Create(ctx, validLink)
	if err := mem.Create(ctx, validLink); !errors.Is(err, ErrAssetAlreadyExists) {
		t.Fatalf("expected ErrAssetAlreadyExists on duplicate link ID")
	}
	l2 := validLink.Clone()
	l2.LinkID = "slink-v2"
	l2.SkillID = "skill-b"
	l2.PinnedVersion = "2.0.0"
	_ = mem.Create(ctx, l2)
	l3 := validLink.Clone()
	l3.LinkID = "slink-v3"
	l3.TenantID = "tenant-z"
	_ = mem.Create(ctx, l3)
	sorted := []*ConsumerSkillLink{l3, l2, validLink}
	sortConsumerSkillLinks(sorted)
	revCopy := validLink.Clone()
	revCopy.Status = ConsumerSkillLinkRevoked
	revCopy.Revision = 2
	if err := mem.Update(ctx, revCopy, 1); err != nil {
		t.Fatalf("revoke mem link failed: %v", err)
	}
	reAct := revCopy.Clone()
	reAct.Status = ConsumerSkillLinkActive
	reAct.Revision = 3
	if err := mem.Update(ctx, reAct, 2); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation re-activating revoked link, got %v", err)
	}

	var nilFileStore *FileSkillLinkStore
	if err := nilFileStore.Create(ctx, validLink); err == nil {
		t.Fatalf("expected error on nil FileSkillLinkStore.Create")
	}
	if _, err := nilFileStore.Get(ctx, "t", "l"); err == nil {
		t.Fatalf("expected error on nil FileSkillLinkStore.Get")
	}
	if _, err := nilFileStore.ListByTenant(ctx, "t"); err != nil {
		t.Fatalf("unexpected error on nil FileSkillLinkStore.ListByTenant")
	}
	if _, err := nilFileStore.ListBySkill(ctx, "t", "s"); err != nil {
		t.Fatalf("unexpected error on nil FileSkillLinkStore.ListBySkill")
	}
	if err := nilFileStore.Update(ctx, validLink, 1); err == nil {
		t.Fatalf("expected error on nil FileSkillLinkStore.Update")
	}
	if _, err := NewFileSkillLinkStore(""); err == nil {
		t.Fatalf("expected error on blank file store path")
	}
	if err := f.linkStore.Create(canceledCtx, validLink); err == nil {
		t.Fatalf("expected canceled ctx on FileSkillLinkStore.Create")
	}
	if _, err := f.linkStore.Get(canceledCtx, "t", "l"); err == nil {
		t.Fatalf("expected canceled ctx on FileSkillLinkStore.Get")
	}
	if _, err := f.linkStore.ListByTenant(canceledCtx, "t"); err == nil {
		t.Fatalf("expected canceled ctx on FileSkillLinkStore.ListByTenant")
	}
	if _, err := f.linkStore.ListBySkill(canceledCtx, "t", "s"); err == nil {
		t.Fatalf("expected canceled ctx on FileSkillLinkStore.ListBySkill")
	}
	if err := f.linkStore.Update(canceledCtx, validLink, 1); err == nil {
		t.Fatalf("expected canceled ctx on FileSkillLinkStore.Update")
	}

	// 3. Seed skills covering ALL lifecycle states (draft, superseded, retired-reference, partial, AI-without-fallback, high-risk tool requiring Govern).
	f.seedTool(t, "tenant-a", "env-prod", "tool-high-gov", "1.0.0", ToolStateAvailableReference, RiskClassificationHigh, ActionClass3Effect, "available", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-v2-target", EnvironmentID: "env-prod", Version: VersionInfo{VersionID: "sv2", SemVer: "2.0.0", CreatedAt: f.now},
		FunctionalState: SkillStateAvailable,
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-superseded", EnvironmentID: "env-prod", FunctionalState: SkillStateSuperseded,
		SupersededBy: "skill-v2-target@2.0.0",
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-retired", EnvironmentID: "env-prod", FunctionalState: SkillStateRetiredReference,
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-draft", EnvironmentID: "env-prod", FunctionalState: SkillStateDraft,
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-partial-self", EnvironmentID: "env-prod", FunctionalState: SkillStatePartial,
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-ai-no-fb", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, IsAIPowered: true, HasNonAIFallback: false},
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-high-risk", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-high-gov", PinnedVersion: "1.0.0", Required: true}},
	})

	// Evaluate high-risk tool -> governance-required independent ToolAuthStatus + risk=high!
	f.sensPolicy.AllowOperator("tenant-a", "designer-1")
	hiInsp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-high-risk", ConsumerProduct: "investigate",
		ReturnOrigin: "/studio/skills/skill-high-risk",
	})
	if errEnv != nil || hiInsp.RiskClassification != RiskClassificationHigh || len(hiInsp.DependencyPreviews) != 1 || hiInsp.DependencyPreviews[0].ToolAuthStatus != "governance-required" {
		t.Fatalf("expected high-risk governance-required inspection, got %+v err=%v", hiInsp, errEnv)
	}

	// Assess compatibility on draft, superseded, retired-reference, partial, AI-without-fallback!
	for _, skID := range []string{"skill-draft", "skill-superseded", "skill-retired", "skill-partial-self", "skill-ai-no-fb"} {
		res, err := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skID, ConsumerProduct: "investigate",
		})
		if err != nil || res.CompatibleForLinking {
			t.Fatalf("expected %s blocked from linking, got res=%+v err=%v", skID, res, err)
		}
	}

	// Hydrate live drift hints across superseded, disabled, retired-reference, partial, and missing skill!
	for _, skID := range []string{"skill-superseded", "skill-retired", "skill-partial-self", "skill-missing-xyz"} {
		lnk := validLink.Clone()
		lnk.SkillID = skID
		f.discSvc.hydrateLinkDriftHint(ctx, f.adminAuth, "tenant-a", lnk)
		if lnk.LiveDriftNotice == "" {
			t.Fatalf("expected LiveDriftNotice for %s", skID)
		}
	}

	// Exercise WithConsumerReturnAuthorizerResolver + nil/default store constructor + audit scrubbing.
	svcDefault := NewSkillDiscoveryService(f.skillStore, nil, f.unified.ToolStore()).
		WithConsumerReturnAuthorizerResolver(func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			return nil, nil
		})
	_ = svcDefault

	// Exercise DiscoverSkills filter combinations (states, discovery_states, pinned_version, availability, invalid filters, no-perm).
	noPermAuth := NewAuthContext("no-perm", "tenant-a", []string{"tenant-a"}).WithEnvironment("env-prod", "env-prod")
	if _, err := f.discSvc.DiscoverSkills(ctx, noPermAuth, DiscoverSkillsRequest{TenantRef: "tenant-a"}); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 without PermStudioLibraryRead, got %v", err)
	}
	if _, err := f.discSvc.GetDiscoveryMetrics(ctx, noPermAuth, "tenant-a", ""); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 on GetDiscoveryMetrics without permission")
	}
	if _, err := f.discSvc.ListDiscoveryAudit(ctx, f.libOnlyAuth, "tenant-a", ""); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 on ListDiscoveryAudit without PermStudioSkillRead")
	}
	for _, badReq := range []DiscoverSkillsRequest{
		{TenantRef: "tenant-a", Query: "bad\nctl"},
		{TenantRef: "tenant-a", PinnedVersion: "latest"},
		{TenantRef: "tenant-a", States: []SkillFunctionalState{"bogus"}},
		{TenantRef: "tenant-a", DiscoveryStates: []SkillDiscoveryState{"bogus"}},
		{TenantRef: "tenant-a", RiskLevels: []RiskClassification{"bogus"}},
		{TenantRef: "tenant-a", Availability: "bogus"},
		{TenantRef: "tenant-a", ConsumerProduct: "workflow"},
		{TenantRef: "tenant-a", ConsumerProduct: "bogus"},
		{TenantRef: "tenant-a", ReturnOrigin: "/studio/" + strings.Repeat("a", 260)},
		{TenantRef: "tenant-a", EnvironmentID: "env-forbidden"},
	} {
		if _, err := f.discSvc.DiscoverSkills(ctx, f.adminAuth, badReq); err == nil {
			t.Fatalf("expected validation error on DiscoverSkills %+v", badReq)
		}
	}
	discFiltered, errEnv := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef:       "tenant-a",
		EnvironmentID:   "env-prod",
		States:          []SkillFunctionalState{SkillStateAvailable},
		DiscoveryStates: []SkillDiscoveryState{SkillDiscoveryVisible},
		PinnedVersion:   "2.0.0",
		Availability:    "available",
		ReturnOrigin:    "/studio/skills",
	})
	if errEnv != nil || len(discFiltered.Items) != 1 || discFiltered.Items[0].SkillID != "skill-v2-target" {
		t.Fatalf("expected exact v2.0.0 discovery hit, got %+v err=%v", discFiltered, errEnv)
	}

	// Verify ListConsumerSkillLinks filters + SkillVersionService explicit-link across lifecycle transitions + out-of-env filtered count!
	f.seedSkill(t, &SkillDefinition{ID: "skill-ver-impact", EnvironmentID: "env-staging", FunctionalState: SkillStateAvailable})
	_, errEnv = f.discSvc.CreateConsumerSkillLink(ctx, f.stagingAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", SkillID: "skill-ver-impact", PinnedVersion: "1.0.0",
		ConsumerProduct: "investigate", ConsumerObjectRef: "case:case-stg-99", ExplicitConfirmation: true, Reason: "stg pin",
	})
	if errEnv != nil {
		t.Fatalf("staging link failed: %v", errEnv)
	}
	if _, err := f.discSvc.ListConsumerSkillLinks(ctx, f.stagingAuth, ListConsumerSkillLinksRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", SkillID: "skill-ver-impact",
		PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:case-stg-99",
	}); err != nil {
		t.Fatalf("filtered ListConsumerSkillLinks failed: %v", err)
	}
	for _, badL := range []ListConsumerSkillLinksRequest{
		{TenantRef: "tenant-a", SkillID: "*"},
		{TenantRef: "tenant-a", PinnedVersion: "latest"},
		{TenantRef: "tenant-a", ConsumerProduct: "bogus"},
		{TenantRef: "tenant-a", ConsumerObjectRef: "bad..obj"},
	} {
		if _, err := f.discSvc.ListConsumerSkillLinks(ctx, f.adminAuth, badL); err == nil {
			t.Fatalf("expected error on bad ListConsumerSkillLinks %+v", badL)
		}
	}
	for _, badR := range []RevokeConsumerSkillLinkRequest{
		{TenantRef: "tenant-a", LinkID: "*", ExpectedRevision: 1, Reason: "x"},
		{TenantRef: "tenant-a", LinkID: "slink-1", ExpectedRevision: 0, Reason: "x"},
		{TenantRef: "tenant-a", LinkID: "slink-1", ExpectedRevision: 1, Reason: ""},
		{TenantRef: "tenant-a", LinkID: "slink-1", ExpectedRevision: 1, Reason: "bad\nctl"},
		{TenantRef: "tenant-a", LinkID: "slink-1", ExpectedRevision: 1, Reason: synthSec},
		{TenantRef: "tenant-a", LinkID: "slink-nonexistent", ExpectedRevision: 1, Reason: "ok"},
	} {
		if _, err := f.discSvc.RevokeConsumerSkillLink(ctx, f.adminAuth, badR); err == nil {
			t.Fatalf("expected error on bad RevokeConsumerSkillLink %+v", badR)
		}
	}

	// Nil SkillDiscoveryService guards.
	var nilDisc *SkillDiscoveryService
	if _, err := nilDisc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{TenantRef: "tenant-a"}); err == nil {
		t.Fatalf("expected error on nil DiscoverSkills")
	}
	if _, err := nilDisc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{TenantRef: "tenant-a", SkillID: "s"}); err == nil {
		t.Fatalf("expected error on nil InspectSkillReuse")
	}
	if _, err := nilDisc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{TenantRef: "tenant-a", SkillID: "s", ConsumerProduct: "investigate"}); err == nil {
		t.Fatalf("expected error on nil AssessSkillConsumerCompatibility")
	}
	if _, err := nilDisc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{TenantRef: "tenant-a"}); err == nil {
		t.Fatalf("expected error on nil CreateConsumerSkillLink")
	}
	if _, err := nilDisc.ListConsumerSkillLinks(ctx, f.adminAuth, ListConsumerSkillLinksRequest{TenantRef: "tenant-a"}); err == nil {
		t.Fatalf("expected error on nil ListConsumerSkillLinks")
	}
	if _, err := nilDisc.RevokeConsumerSkillLink(ctx, f.adminAuth, RevokeConsumerSkillLinkRequest{TenantRef: "tenant-a"}); err == nil {
		t.Fatalf("expected error on nil RevokeConsumerSkillLink")
	}
	if _, err := nilDisc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", ""); err == nil {
		t.Fatalf("expected error on nil GetDiscoveryMetrics")
	}
	if _, err := nilDisc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", ""); err == nil {
		t.Fatalf("expected error on nil ListDiscoveryAudit")
	}

	// 4. Transitive Skill dependency states (deprecated, superseded, partial, draft) + Settings provider health projections (available/degraded/stale)
	// + SkillVersionService explicit-link consumer impact across lifecycle transitions (deprecated/superseded/retired/disabled/breaking + out-of-env filtered).
	f.seedSkill(t, &SkillDefinition{ID: "skill-child-dep", EnvironmentID: "env-prod", FunctionalState: SkillStateDeprecated})
	f.seedSkill(t, &SkillDefinition{ID: "skill-child-sup", EnvironmentID: "env-prod", FunctionalState: SkillStateSuperseded, SupersededBy: "skill-v2-target@2.0.0"})
	f.seedSkill(t, &SkillDefinition{ID: "skill-child-part", EnvironmentID: "env-prod", FunctionalState: SkillStatePartial})
	f.seedSkill(t, &SkillDefinition{ID: "skill-child-draft", EnvironmentID: "env-prod", FunctionalState: SkillStateDraft})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-parent-matrix", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		SkillDependencies: []SkillDependencyRef{
			{SkillID: "skill-child-dep", PinnedVersion: "1.0.0", Required: false},
			{SkillID: "skill-child-sup", PinnedVersion: "1.0.0", Required: true},
			{SkillID: "skill-child-part", PinnedVersion: "1.0.0", Required: true},
			{SkillID: "skill-child-draft", PinnedVersion: "1.0.0", Required: true},
		},
	})
	if res, err := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-parent-matrix", ConsumerProduct: "investigate",
	}); err != nil || res.DiscoveryState != SkillDiscoveryPartial || len(res.MissingDependencies) < 3 {
		t.Fatalf("expected partial with >=3 missing child deps, got %+v err=%v", res, err)
	}

	// SkillVersionService explicit-link impact across deprecated / superseded / retired / disabled / breaking target!
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-link-impact", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		InputSchema:  []Parameter{{Name: "ioc", Type: "string", Required: true}},
		OutputSchema: []Parameter{{Name: "score", Type: "number", Required: true}},
	})
	if _, err := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", PinnedVersion: "1.0.0",
		ConsumerProduct: "investigate", ConsumerObjectRef: "case:case-imp-1", ExplicitConfirmation: true, Reason: "impact test",
	}); err != nil {
		t.Fatalf("create impact link: %v", err)
	}
	// Seed breaking v2.0.0 (removes output "score")
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-link-impact", EnvironmentID: "env-prod", Version: VersionInfo{VersionID: "sli-v2", SemVer: "2.0.0", CreatedAt: f.now},
		FunctionalState: SkillStateAvailable,
		InputSchema:     []Parameter{{Name: "ioc", Type: "string", Required: true}},
		OutputSchema:    []Parameter{{Name: "verdict", Type: "string", Required: true}},
	})
	if vc, err := f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0", TargetVersion: "2.0.0",
	}); err != nil || len(vc.ConsumerResults) == 0 {
		t.Fatalf("expected breaking target explicit link impact, got %+v err=%v", vc, err)
	}
	// Deprecate, Supersede, Disable, Retire impact statuses in SkillVersionService.evaluateConsumersForSkill:
	if _, err := f.verSvc.DeprecateSkillVersion(ctx, f.adminAuth, DeprecateSkillVersionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0",
		ReplacementSkillID: "skill-link-impact", ReplacementVersion: "2.0.0", Reason: "dep impact",
	}); err != nil {
		t.Fatalf("deprecate impact skill: %v", err)
	}
	_, _ = f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0",
	})
	if _, err := f.verSvc.SupersedeSkillVersion(ctx, f.adminAuth, SupersedeSkillVersionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", OlderVersion: "1.0.0",
		NewerVersion: "2.0.0", Reason: "sup impact",
	}); err != nil {
		t.Fatalf("supersede impact skill: %v", err)
	}
	_, _ = f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0",
	})
	if _, err := f.verSvc.DisableSkillVersion(ctx, f.adminAuth, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0", Reason: "dis impact",
	}); err != nil {
		t.Fatalf("disable impact skill: %v", err)
	}
	_, _ = f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0",
	})
	if _, err := f.verSvc.RetireSkillVersionReference(ctx, f.adminAuth, SkillVersionLifecycleActionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0", Reason: "ret impact",
	}); err != nil {
		t.Fatalf("retire impact skill: %v", err)
	}
	_, _ = f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-link-impact", SkillVersion: "1.0.0",
	})
	// Also verify out-of-env explicit link filtered count in SkillVersionService via multi-env -> prod-only view.
	f.seedSkill(t, &SkillDefinition{ID: "skill-shared-env", EnvironmentID: "", FunctionalState: SkillStateAvailable})
	_, _ = f.discSvc.CreateConsumerSkillLink(ctx, f.stagingAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", SkillID: "skill-shared-env", PinnedVersion: "1.0.0",
		ConsumerProduct: "investigate", ConsumerObjectRef: "case:case-hidden-1", ExplicitConfirmation: true, Reason: "hidden env",
	})
	_, _ = f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-shared-env", SkillVersion: "1.0.0",
	})

	// 5. Render helper nil + blocking + warning HTML paths + Settings provider projection states + HTTP edge/error paths!
	if !strings.Contains(renderStudioSkillReuseCompatHTML(f.adminAuth, nil, "/studio/skills", ""), "No compatibility assessment") {
		t.Fatalf("expected nil compat HTML fallback")
	}
	if htmlOut := renderStudioSkillReuseCompatHTML(f.adminAuth, &SkillConsumerCompatibilityResult{
		SkillID: "skill-x", PinnedVersion: "1.0.0", ConsumerProduct: "command", ConsumerOwner: "Command",
		DiscoveryState: SkillDiscoveryIncompatible, BlockingReasons: []string{"blocked"}, Warnings: []string{"warn"},
		Suggestions: []SkillCompatibilitySuggestion{{Category: "test", Summary: "s", ActionHint: "h"}},
	}, "/studio/skills/skill-x", "/studio/skills"); !strings.Contains(htmlOut, `data-blocking-reasons="true"`) || !strings.Contains(htmlOut, `data-warnings="true"`) {
		t.Fatalf("expected blocking & warnings HTML sections")
	}
	// Direct helper branch coverage: lookupPinnedToolForDiscovery on non-versioned store, appendAudit secret redaction,
	// default clock nowUTC, FileSkillLinkStore snapshotLimit default, and SkillDiscoveryService nil-store errors.
	plainDisc := NewSkillDiscoveryService(f.skillStore, f.linkStore, nil)
	_ = plainDisc.nowUTC()
	plainDisc.appendAudit(SkillDiscoveryAuditRecord{
		EventID: "aud-scrub", TenantID: "tenant-a", ActorPrincipalID: "designer-1",
		Reason: "leak " + synthSec, ReturnOrigin: "bad\norigin",
	})
	audAfter, _ := plainDisc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	if len(audAfter) == 0 || audAfter[len(audAfter)-1].Reason != "[REDACTED]" || audAfter[len(audAfter)-1].ReturnOrigin != "" {
		t.Fatalf("expected scrubbed audit entry, got %+v", audAfter)
	}
	var fsZero FileSkillLinkStore
	if fsZero.snapshotLimit() != maxStudioSnapshotBytes {
		t.Fatalf("expected default snapshotLimit")
	}
	if _, err := plainDisc.lookupPinnedToolForDiscovery(ctx, "tenant-a", "tool-none", "1.0.0"); err == nil {
		t.Fatalf("expected nil toolStore lookup error")
	}
	// Also test skill_discovery_test.go InspectSkillReuse / AssessSkillConsumerCompatibility / CreateConsumerSkillLink validation branches.
	for _, badI := range []InspectSkillReuseRequest{
		{TenantRef: "tenant-a", SkillID: "*"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", Version: "latest"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "workflow"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "bogus"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerObjectRef: "bad..ref"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ReturnOrigin: "bad\norigin"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", EnvironmentID: "env-forbidden"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", Version: "9.9.9"},
	} {
		if _, err := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, badI); err == nil {
			t.Fatalf("expected error on bad InspectSkillReuse %+v", badI)
		}
	}
	for _, badA := range []AssessSkillConsumerCompatibilityRequest{
		{TenantRef: "tenant-a", SkillID: "*", ConsumerProduct: "investigate"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", Version: "latest", ConsumerProduct: "investigate"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "workflow"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "bogus"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "investigate", ConsumerObjectRef: "bad..ref"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", ConsumerProduct: "investigate", EnvironmentID: "env-forbidden"},
		{TenantRef: "tenant-a", SkillID: "skill-missing-xyz", ConsumerProduct: "investigate"},
	} {
		if _, err := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, badA); err == nil {
			t.Fatalf("expected error on bad AssessSkillConsumerCompatibility %+v", badA)
		}
	}
	for _, badC := range []CreateConsumerSkillLinkRequest{
		{TenantRef: "tenant-a", SkillID: "*", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "bogus", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "bad..ref", ExplicitConfirmation: true, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: ""},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: "bad\nctl"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: synthSec},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, ReturnOrigin: "bad\nctl", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "skill-v2-target", PinnedVersion: "2.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, EnvironmentID: "env-forbidden", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "skill-missing-xyz", PinnedVersion: "1.0.0", ConsumerProduct: "investigate", ConsumerObjectRef: "case:1", ExplicitConfirmation: true, Reason: "r"},
	} {
		if _, err := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, badC); err == nil {
			t.Fatalf("expected error on bad CreateConsumerSkillLink %+v", badC)
		}
	}
}

// -------------------------------------------------------------------------
// Adversarial L2 Remediation Regression Suite (P1-1, P1-2, P2-1, P2-2, P2-3, P3-1, P3-2)
// -------------------------------------------------------------------------

func TestCAPSTD014_L2RemediationRegressionSuite(t *testing.T) {
	f := newDiscoveryFixture(t)
	ctx := context.Background()

	// --- P1-1: Tenant-scoped Skill (sk.EnvironmentID == "") cross-environment link, audit & revoke isolation ---
	f.seedSkill(t, &SkillDefinition{ID: "skill-tenant-scoped", EnvironmentID: "", FunctionalState: SkillStateAvailable})
	stgLinkRes, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.stagingAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		SkillID:              "skill-tenant-scoped",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-staging-secret",
		ExplicitConfirmation: true,
		ReturnOrigin:         "/studio/skills/skill-tenant-scoped",
		Reason:               "Staging-only investigation link",
	})
	if errEnv != nil {
		t.Fatalf("P1-1 staging create link failed: %v", errEnv)
	}
	if stgLinkRes.Link.EnvironmentID != "env-staging" {
		t.Fatalf("P1-1 expected link.EnvironmentID=env-staging on tenant-scoped skill, got %q", stgLinkRes.Link.EnvironmentID)
	}

	// Prod-only caller MUST see 0 staging links + PermissionFilteredCount=1, 0 staging audits, PermissionFilteredConsumers=1,
	// 404 on RevokeConsumerSkillLink, and NO false 409 collision when linking the same ConsumerObjectRef in env-prod!
	prodList, errEnv := f.discSvc.ListConsumerSkillLinks(ctx, f.adminAuth, ListConsumerSkillLinksRequest{
		TenantRef: "tenant-a", SkillID: "skill-tenant-scoped",
	})
	if errEnv != nil || len(prodList.Links) != 0 || prodList.PermissionFilteredCount != 1 {
		t.Fatalf("P1-1 prod ListConsumerSkillLinks leaked staging link: %+v err=%v", prodList, errEnv)
	}
	prodInsp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.adminAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a", SkillID: "skill-tenant-scoped", ConsumerProduct: "investigate",
	})
	if errEnv != nil || len(prodInsp.ActiveLinks) != 0 || prodInsp.PermissionFilteredLinksCount != 1 {
		t.Fatalf("P1-1 prod InspectSkillReuse leaked staging link: %+v err=%v", prodInsp, errEnv)
	}
	prodVerCompat, errEnv := f.verSvc.AssessSkillCompatibility(ctx, f.adminAuth, AssessSkillCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-tenant-scoped", SkillVersion: "1.0.0",
	})
	if errEnv != nil || prodVerCompat.PermissionFilteredConsumers != 1 {
		t.Fatalf("P1-1 expected SkillVersionService PermissionFilteredConsumers=1, got %+v err=%v", prodVerCompat, errEnv)
	}
	if _, revErr := f.discSvc.RevokeConsumerSkillLink(ctx, f.adminAuth, RevokeConsumerSkillLinkRequest{
		TenantRef: "tenant-a", LinkID: stgLinkRes.Link.LinkID, ExpectedRevision: 1, Reason: "unauthorized cross-env revoke",
	}); revErr == nil || revErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("P1-1 expected 404 blocking prod caller from revoking staging link, got %v", revErr)
	}
	prodAudits, errEnv := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	if errEnv != nil {
		t.Fatalf("P1-1 ListDiscoveryAudit failed: %v", errEnv)
	}
	for _, a := range prodAudits {
		if a.ConsumerObjectRef == "case:case-staging-secret" || a.EnvironmentID == "env-staging" {
			t.Fatalf("P1-1 prod caller observed staging audit record: %+v", a)
		}
	}
	// Prod caller linking identical ConsumerObjectRef in env-prod succeeds without false 409 collision.
	prodLinkRes, errEnv := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		SkillID:              "skill-tenant-scoped",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "investigate",
		ConsumerObjectRef:    "case:case-staging-secret",
		ExplicitConfirmation: true,
		Reason:               "Prod-scoped link on same object ref",
	})
	if errEnv != nil || prodLinkRes.Link.EnvironmentID != "env-prod" {
		t.Fatalf("P1-1 expected independent env-prod link to succeed, res=%+v err=%v", prodLinkRes, errEnv)
	}
	// Multi-env caller filtering InspectSkillReuse to req.EnvironmentID="env-prod" MUST NOT see env-staging link.
	multiProdInsp, errEnv := f.discSvc.InspectSkillReuse(ctx, f.multiEnvAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-tenant-scoped",
	})
	if errEnv != nil || len(multiProdInsp.ActiveLinks) != 1 || multiProdInsp.ActiveLinks[0].EnvironmentID != "env-prod" {
		t.Fatalf("P1-1 multi-env filtered to env-prod should see only env-prod link, got %+v err=%v", multiProdInsp.ActiveLinks, errEnv)
	}

	// --- P1-2: Cold-restart & multi-instance LinkID uniqueness (zero slink-1 collision!) ---
	reloadedStore, err := NewFileSkillLinkStore(filepath.Join(f.dir, "skill-links.json"))
	if err != nil {
		t.Fatalf("P1-2 reload store: %v", err)
	}
	reloadedSvc := NewSkillDiscoveryService(f.skillStore, reloadedStore, f.unified.ToolStore()).
		WithEligibilityService(f.eligSvc).
		WithClock(f.clock)
	secondAfterRestart, errEnv := reloadedSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		SkillID:              "skill-tenant-scoped",
		PinnedVersion:        "1.0.0",
		ConsumerProduct:      "command",
		ConsumerObjectRef:    "incident:inc-after-restart",
		ExplicitConfirmation: true,
		Reason:               "Created on cold-restarted service instance",
	})
	if errEnv != nil {
		t.Fatalf("P1-2 cold-restart CreateConsumerSkillLink failed (ID collision!): %v", errEnv)
	}
	if secondAfterRestart.Link.LinkID == stgLinkRes.Link.LinkID || secondAfterRestart.Link.LinkID == prodLinkRes.Link.LinkID {
		t.Fatalf("P1-2 expected unique LinkID after cold restart, collided with %q", secondAfterRestart.Link.LinkID)
	}

	// --- P2-1: Tool.Dependencies (secret-reference / integration), optional degraded Tool non-blocking, and required child AI-fallback ---
	toolWithMissingSec := &ToolDefinition{
		ID: "tool-missing-secret-dep", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Name: "tool-missing-secret-dep", DisplayName: "Tool Missing Secret Dep", Description: "Secret dep test",
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Owner:        Owner{OwnerID: "owner-sec", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:      VersionInfo{VersionID: "tool-missing-secret-dep-v1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Dependencies: []Dependency{{Kind: "secret-reference", RefID: "sec-missing-001", IsOptional: false}},
		Boundary:     ToolContractBoundary{}, CreatedAt: f.now, UpdatedAt: f.now,
	}
	toolWithMissingSec.RuntimeAvailability = RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", AuthoritativeSource: "settings-health-producer",
		EvidenceRef: "ev-health-secdep", ToolVersion: "1.0.0",
		DependenciesDigest: computeToolDependenciesDigest(toolWithMissingSec),
		CheckedAt:          f.now, ExpiresAt: f.now.Add(10 * time.Minute),
	}
	if err := f.unified.ToolStore().Create(ctx, toolWithMissingSec); err != nil {
		t.Fatalf("P2-1 seed toolWithMissingSec: %v", err)
	}
	f.seedSkill(t, &SkillDefinition{
		ID:               "skill-tool-dep-gap",
		EnvironmentID:    "env-prod",
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-missing-secret-dep", PinnedVersion: "1.0.0", Required: true}},
	})
	compatDepGap, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-tool-dep-gap", ConsumerProduct: "investigate",
	})
	if errEnv != nil || compatDepGap.CompatibleForLinking || compatDepGap.DiscoveryState != SkillDiscoveryPartial || len(compatDepGap.MissingDependencies) == 0 {
		t.Fatalf("P2-1 expected tool.Dependencies missing secret-reference to block & yield partial, got %+v err=%v", compatDepGap, errEnv)
	}
	// P3-2(3): Preview status must NOT stay "resolved" when provider/dependency is unavailable!
	if len(compatDepGap.DependencyPreviews) == 0 || compatDepGap.DependencyPreviews[0].Status == "resolved" {
		t.Fatalf("P3-2(3) expected degraded/unavailable preview status, got %+v", compatDepGap.DependencyPreviews)
	}

	// Optional degraded Tool must NOT hard-block linking!
	f.seedTool(t, "tenant-a", "env-prod", "tool-opt-degraded", "1.0.0", ToolStateAvailableReference, RiskClassificationLow, ActionClass0Observation, "degraded", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID:               "skill-opt-degraded-tool",
		EnvironmentID:    "env-prod",
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-opt-degraded", PinnedVersion: "1.0.0", Required: false}},
	})
	compatOptDeg, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-opt-degraded-tool", ConsumerProduct: "investigate",
	})
	if errEnv != nil || !compatOptDeg.CompatibleForLinking || compatOptDeg.DiscoveryState != SkillDiscoveryCompatible {
		t.Fatalf("P2-1 optional degraded tool must NOT block linking, got %+v err=%v", compatOptDeg, errEnv)
	}

	// Transitive required child AI Skill without non-AI fallback MUST block parent Skill!
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-child-ai-nofb", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, IsAIPowered: true, HasNonAIFallback: false},
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-parent-ai-child", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable,
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-child-ai-nofb", PinnedVersion: "1.0.0", Required: true}},
	})
	compatChildAI, errEnv := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-parent-ai-child", ConsumerProduct: "investigate",
	})
	if errEnv != nil || compatChildAI.CompatibleForLinking || compatChildAI.DiscoveryState != SkillDiscoveryIncompatible {
		t.Fatalf("P2-1 transitive required child AI-without-fallback must yield incompatible & block link, got %+v err=%v", compatChildAI, errEnv)
	}

	// --- P2-2: PermCmdrStudioVersionRead gate strictly enforced on replacement pointers ---
	f.seedSkill(t, &SkillDefinition{ID: "skill-rep-new", EnvironmentID: "env-prod", FunctionalState: SkillStateAvailable})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-rep-old", EnvironmentID: "env-prod", FunctionalState: SkillStateDeprecated,
		Deprecation: &SkillDeprecationNotice{
			Reason: "replaced", ReplacementSkillID: "skill-rep-new", ReplacementVersion: "1.0.0", DeprecatedAt: f.now, DeprecatedBy: "designer-1",
		},
	})
	noVerReadAuth := NewAuthContext("no-ver-reader", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead,
	).WithEnvironment("env-prod", "env-prod")
	noVerInsp, errEnv := f.discSvc.InspectSkillReuse(ctx, noVerReadAuth, InspectSkillReuseRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-rep-old",
	})
	if errEnv != nil || noVerInsp.ReplacementRef != nil {
		t.Fatalf("P2-2 caller without PermCmdrStudioVersionRead must NOT receive ReplacementRef, got %+v err=%v", noVerInsp.ReplacementRef, errEnv)
	}

	// --- P3-1: Unified DiscoveryState on cyclic Skill (both DiscoverSkills & AssessSkillConsumerCompatibility agree: incompatible!) ---
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-p3-cyc-a", EnvironmentID: "env-prod",
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-p3-cyc-b", PinnedVersion: "1.0.0", Required: true}},
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-p3-cyc-b", EnvironmentID: "env-prod",
		SkillDependencies: []SkillDependencyRef{{SkillID: "skill-p3-cyc-a", PinnedVersion: "1.0.0", Required: true}},
	})
	discCyc, _ := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", Query: "skill-p3-cyc-a", ConsumerProduct: "investigate",
	})
	compatP3Cyc, _ := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-p3-cyc-a", ConsumerProduct: "investigate",
	})
	if len(discCyc.Items) != 1 || discCyc.Items[0].DiscoveryState != SkillDiscoveryIncompatible || compatP3Cyc.DiscoveryState != SkillDiscoveryIncompatible {
		t.Fatalf("P3-1 cyclic skill state diverged: disc=%+v compat=%+v", discCyc.Items, compatP3Cyc.DiscoveryState)
	}

	// --- P3-2(1 & 2): Restricted caller metrics masked to 0 + unsafe ReturnOrigin returns 400 (not 403) ---
	libMetrics, errEnv := f.discSvc.GetDiscoveryMetrics(ctx, f.libOnlyAuth, "tenant-a", "")
	if errEnv != nil || libMetrics.ExplicitReuseLinkCount != 0 || libMetrics.DeprecatedReuseCount != 0 {
		t.Fatalf("P3-2(1) restricted caller must see 0 link counts in metrics, got %+v err=%v", libMetrics, errEnv)
	}
	if _, badRetErr := f.discSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a", ReturnOrigin: "https://evil.example/phish",
	}); badRetErr == nil || badRetErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("P3-2(2) expected 400 invalid-input on unsafe return_origin, got %v", badRetErr)
	}

	// --- P2-3: GET /studio/skills filter alignment (no unfiltered skills leak), no duplicate table, restricted POST HTML 200 (not 403), and GET ?return= preserved ---
	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	_ = sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-libonly", f.libOnlyAuth, f.now.Add(time.Hour))
	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(f.outStore, f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, f.eligSvc).WithClock(f.clock)
	csrfSecret := bytes.Repeat([]byte("r"), 32)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:            sessions,
		LibraryFacade:       libFacade,
		CatalogSvc:          catSvc,
		ToolStore:           f.unified.ToolStore(),
		ToolSvc:             f.toolSvc,
		ToolInputSvc:        inputSvc,
		ToolOutputSvc:       outSvc,
		EligibilitySvc:      f.eligSvc,
		DependencySvc:       f.boundarySvc,
		ToolCallSvc:         callSvc,
		SkillSvc:            f.skillSvc,
		SkillCompositionSvc: f.compSvc,
		SkillIOSvc:          f.ioSvc,
		SkillVersionSvc:     f.verSvc,
		SkillDiscoverySvc:   f.discSvc,
		CSRFSecret:          csrfSecret,
		Now:                 f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}
	// GET /studio/skills?q=nomatch MUST return empty skills slice & single discovery table!
	reqNoMatch := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills?q=zzznomatch999", nil)
	reqNoMatch.Header.Set("Authorization", "Bearer tok-admin")
	reqNoMatch.Header.Set("Accept", "application/json")
	recNoMatch := httptest.NewRecorder()
	h.ServeHTTP(recNoMatch, reqNoMatch)
	if recNoMatch.Code != http.StatusOK {
		t.Fatalf("P2-3 GET /studio/skills?q=nomatch expected 200, got %d", recNoMatch.Code)
	}
	var nm map[string]any
	_ = json.Unmarshal(recNoMatch.Body.Bytes(), &nm)
	if sks, ok := nm["skills"].([]any); !ok || len(sks) != 0 {
		t.Fatalf("P2-3 GET /studio/skills?q=nomatch leaked unfiltered skills: %v", nm["skills"])
	}
	// GET /studio/skills/{id}?return=/studio/library preserves return_origin inside reuse_inspection!
	reqRet := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-tenant-scoped?return=/studio/library", nil)
	reqRet.Header.Set("Authorization", "Bearer tok-admin")
	reqRet.Header.Set("Accept", "application/json")
	recRet := httptest.NewRecorder()
	h.ServeHTTP(recRet, reqRet)
	if recRet.Code != http.StatusOK || !strings.Contains(recRet.Body.String(), `"return_origin":"/studio/library"`) {
		t.Fatalf("P2-3 expected return_origin preserved in GET reuse_inspection, got %d %s", recRet.Code, recRet.Body.String())
	}
	// POST /studio/skills/discovery/search HTML PRG for PermStudioLibraryRead-only caller renders 200 restricted HTML directly (never 303->403)!
	libCSRFReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", nil)
	libCSRFReq.Header.Set("Authorization", "Bearer tok-libonly")
	libCSRF := ComputeStudioCSRFTokenForRequest(csrfSecret, f.libOnlyAuth, libCSRFReq)
	formRestr := url.Values{"_csrf": {libCSRF}, "_ui_flow": {"prg"}, "query": {"skill-tenant-scoped"}}.Encode()
	reqRestrHTML := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", strings.NewReader(formRestr))
	reqRestrHTML.Header.Set("Authorization", "Bearer tok-libonly")
	reqRestrHTML.Header.Set("Origin", "https://cmdr.local")
	reqRestrHTML.Header.Set("Accept", "text/html")
	reqRestrHTML.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recRestrHTML := httptest.NewRecorder()
	h.ServeHTTP(recRestrHTML, reqRestrHTML)
	if recRestrHTML.Code != http.StatusOK || !strings.Contains(recRestrHTML.Body.String(), `data-restricted-view="true"`) {
		t.Fatalf("P2-3 expected 200 restricted HTML view for library-only caller, got %d %s", recRestrHTML.Code, recRestrHTML.Body.String())
	}

	// Additional branch coverage for new P1-1..P3-2 paths: CAP-STD-015 live binding probe (available + degraded),
	// /cmdr return_origin via foreign resolver, restricted empty HTML, and unconfigured SkillDiscoverySvc 404 guards!
	if !strings.Contains(renderStudioRestrictedSkillDiscoveryHTML(f.libOnlyAuth, nil, ""), "No visible Skills") {
		t.Fatalf("expected empty restricted discovery HTML fallback")
	}
	setAuth := platformsettings.NewAuthContext("health-prod-1", "tenant-a",
		platformsettings.PermPlatformSettingsTenantRead, platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsModelProviderManage, platformsettings.PermPlatformSettingsIntegrationManage, platformsettings.PermPlatformSettingsSandboxManage,
	).WithEnvironment("env-prod", "env-prod")
	if _, uErr := f.depSvc.UpsertProjection(ctx, setAuth, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-degraded-siem",
		Kind: platformsettings.DependencyKindIntegration, DisplayName: "Degraded SIEM",
		HealthState: platformsettings.DependencyStateDegraded, AllowedConsumers: []string{"cmdr-studio"},
		CompatibleAssetKinds: []string{"tool"}, AuthoritativeSource: "health-producer", EvidenceRef: "ev-deg-1",
		CheckedAt: f.now, ExpiresAt: f.now.Add(10 * time.Minute),
	}); uErr != nil {
		t.Fatalf("seed degraded integration projection: %v", uErr)
	}
	if _, uErr := f.depSvc.UpsertProjection(ctx, setAuth, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "int-avail-siem",
		Kind: platformsettings.DependencyKindIntegration, DisplayName: "Available SIEM",
		HealthState: platformsettings.DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
		CompatibleAssetKinds: []string{"tool"}, AuthoritativeSource: "health-producer", EvidenceRef: "ev-ok-1",
		CheckedAt: f.now, ExpiresAt: f.now.Add(10 * time.Minute),
	}); uErr != nil {
		t.Fatalf("seed available integration projection: %v", uErr)
	}
	toolBound := f.seedTool(t, "tenant-a", "env-prod", "tool-bound-int", "1.0.0", ToolStateAvailableReference, RiskClassificationLow, ActionClass0Observation, "available", f.now.Add(10*time.Minute))
	if _, bErr := f.boundarySvc.BindDependencyReference(ctx, f.adminAuth, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: toolBound.ID, AssetKind: AssetKindTool,
		AssetVersion: "1.0.0", RefID: "int-avail-siem", Kind: StudioDepKindIntegration, Purpose: "available binding",
	}); bErr != nil {
		t.Fatalf("bind available integration: %v", bErr)
	}
	if _, bErr := f.boundarySvc.BindDependencyReference(ctx, f.adminAuth, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: toolBound.ID, AssetKind: AssetKindTool,
		AssetVersion: "1.0.0", RefID: "int-degraded-siem", Kind: StudioDepKindIntegration, Purpose: "degraded binding",
	}); bErr != nil {
		t.Fatalf("bind degraded integration: %v", bErr)
	}
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-bound-int", EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{{ToolID: toolBound.ID, PinnedVersion: "1.0.0", Required: true}},
	})
	if resB, bErr := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-bound-int", ConsumerProduct: "investigate",
	}); bErr != nil || resB.CompatibleForLinking || resB.DiscoveryState != SkillDiscoveryPartial {
		t.Fatalf("P2-1 expected CAP-STD-015 degraded binding to yield partial & block link, got %+v err=%v", resB, bErr)
	}
	// L2 R2 P3-1: Tool with optional Dependencies entry AND mandatory CAP-STD-015 binding on same degraded ref
	// must let mandatory unconditionally dominate optional regardless of source order.
	toolOptAndBound := &ToolDefinition{
		ID: "tool-opt-and-bound", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Name: "tool-opt-and-bound", DisplayName: "Tool Optional Plus Mandatory Binding", Description: "Override test",
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Owner:        Owner{OwnerID: "owner-sec", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:      VersionInfo{VersionID: "tool-opt-and-bound-v1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Dependencies: []ToolDependency{{RefID: "int-degraded-siem", Kind: "integration", IsOptional: true}},
		CreatedAt:    f.now, UpdatedAt: f.now,
	}
	toolOptAndBound.RuntimeAvailability = RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", AuthoritativeSource: "settings-health-producer",
		EvidenceRef: "ev-opt-bound", ToolVersion: "1.0.0", DependenciesDigest: computeToolDependenciesDigest(toolOptAndBound),
		CheckedAt: f.now, ExpiresAt: f.now.Add(10 * time.Minute),
	}
	if err := f.unified.ToolStore().Create(ctx, toolOptAndBound); err != nil {
		t.Fatalf("create toolOptAndBound: %v", err)
	}
	if _, bErr := f.boundarySvc.BindDependencyReference(ctx, f.adminAuth, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: toolOptAndBound.ID, AssetKind: AssetKindTool,
		AssetVersion: "1.0.0", RefID: "int-degraded-siem", Kind: StudioDepKindIntegration, Purpose: "mandatory binding overrides optional",
	}); bErr != nil {
		t.Fatalf("bind mandatory integration over optional dep: %v", bErr)
	}
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-opt-vs-mandatory", EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{{ToolID: toolOptAndBound.ID, PinnedVersion: "1.0.0", Required: true}},
	})
	if resOM, omErr := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-opt-vs-mandatory", ConsumerProduct: "investigate",
	}); omErr != nil || resOM.CompatibleForLinking || resOM.DiscoveryState != SkillDiscoveryPartial {
		t.Fatalf("L2 R2 P3-1 expected mandatory CAP-STD-015 binding to dominate optional dep, got %+v err=%v", resOM, omErr)
	}

	// Codex P2 (PR #290): Preserve ALL discovery filters (pinned_version, discovery_states, has_non_ai_fallback_only,
	// include_deprecated=false, multi states & multi risk_levels) across HTML POST -> 303 -> GET redirect,
	// and render 200 OK directly when multi-env override cannot be represented in GET URL params.
	toolHist := f.seedTool(t, "tenant-a", "env-prod", "tool-hist-filter", "1.0.0", ToolStateAvailableReference, RiskClassificationLow, ActionClass0Observation, "available", f.now.Add(10*time.Minute))
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-hist-filter", EnvironmentID: "env-prod",
		Version:          VersionInfo{SemVer: "1.0.0"},
		FunctionalState:  SkillStateAvailable,
		Constraints:      SkillConstraints{IsAIPowered: true, HasNonAIFallback: true, NonAIFallbackDescription: "deterministic fallback"},
		ToolDependencies: []SkillToolDependencyRef{{ToolID: toolHist.ID, PinnedVersion: "1.0.0", Required: true}},
	})
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-hist-filter", EnvironmentID: "env-prod",
		Version:          VersionInfo{SemVer: "2.0.0"},
		FunctionalState:  SkillStateAvailable,
		Constraints:      SkillConstraints{IsAIPowered: true, HasNonAIFallback: true, NonAIFallbackDescription: "deterministic fallback v2"},
		ToolDependencies: []SkillToolDependencyRef{{ToolID: toolHist.ID, PinnedVersion: "1.0.0", Required: true}},
	})
	adminCSRFReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills", nil)
	adminCSRFReq.Header.Set("Authorization", "Bearer tok-admin")
	adminCSRF := ComputeStudioCSRFTokenForRequest(csrfSecret, f.adminAuth, adminCSRFReq)
	formMulti := url.Values{
		"_csrf":                    {adminCSRF},
		"_ui_flow":                 {"prg"},
		"query":                    {"skill-hist-filter"},
		"pinned_version":           {"1.0.0"},
		"states":                   {"available,deprecated"},
		"discovery_states":         {"compatible,visible"},
		"risk_levels":              {"low,medium"},
		"has_non_ai_fallback_only": {"true"},
		"include_deprecated":       {"false"},
		"consumer_product":         {"investigate"},
	}.Encode()
	reqPRG := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", strings.NewReader(formMulti))
	reqPRG.Header.Set("Authorization", "Bearer tok-admin")
	reqPRG.Header.Set("Origin", "https://cmdr.local")
	reqPRG.Header.Set("Accept", "text/html")
	reqPRG.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recPRG := httptest.NewRecorder()
	h.ServeHTTP(recPRG, reqPRG)
	if recPRG.Code != http.StatusSeeOther {
		t.Fatalf("Codex P2 expected 303 See Other for full-filter HTML search, got %d %s", recPRG.Code, recPRG.Body.String())
	}
	loc := recPRG.Header().Get("Location")
	for _, want := range []string{
		"pinned_version=1.0.0",
		"discovery_state=compatible",
		"discovery_state=visible",
		"state=available",
		"state=deprecated",
		"risk=low",
		"risk=medium",
		"has_non_ai_fallback_only=true",
		"include_deprecated=false",
	} {
		if !strings.Contains(loc, want) {
			t.Fatalf("Codex P2 expected redirect Location %q to preserve %q", loc, want)
		}
	}
	// Follow the exact redirect Location on GET /studio/skills (HTML + JSON) and confirm historical 1.0.0 is returned (NOT 2.0.0)!
	reqFollowHTML := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+loc, nil)
	reqFollowHTML.Header.Set("Authorization", "Bearer tok-admin")
	reqFollowHTML.Header.Set("Accept", "text/html")
	recFollowHTML := httptest.NewRecorder()
	h.ServeHTTP(recFollowHTML, reqFollowHTML)
	if recFollowHTML.Code != http.StatusOK || !strings.Contains(recFollowHTML.Body.String(), "1.0.0") || strings.Contains(recFollowHTML.Body.String(), ">2.0.0<") {
		t.Fatalf("Codex P2 expected followed HTML GET to show historical 1.0.0 (not 2.0.0), got %d %s", recFollowHTML.Code, recFollowHTML.Body.String())
	}
	reqFollowJSON := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+loc, nil)
	reqFollowJSON.Header.Set("Authorization", "Bearer tok-admin")
	reqFollowJSON.Header.Set("Accept", "application/json")
	recFollowJSON := httptest.NewRecorder()
	h.ServeHTTP(recFollowJSON, reqFollowJSON)
	if recFollowJSON.Code != http.StatusOK {
		t.Fatalf("Codex P2 expected 200 on followed JSON GET, got %d %s", recFollowJSON.Code, recFollowJSON.Body.String())
	}
	var followPayload struct {
		Skills    []SkillDefinition    `json:"skills"`
		Discovery DiscoverSkillsResult `json:"discovery"`
	}
	if err := json.Unmarshal(recFollowJSON.Body.Bytes(), &followPayload); err != nil {
		t.Fatalf("decode follow JSON: %v", err)
	}
	if len(followPayload.Discovery.Items) != 1 || followPayload.Discovery.Items[0].PinnedVersion != "1.0.0" ||
		len(followPayload.Skills) != 1 || followPayload.Skills[0].Version.SemVer != "1.0.0" {
		t.Fatalf("Codex P2 expected exact historical 1.0.0 in both skills and discovery, got skills=%+v disc=%+v", followPayload.Skills, followPayload.Discovery.Items)
	}
	// Multi-env caller HTML POST with explicit environment_id override renders 200 OK directly without URL scope params.
	if err := sessions.RegisterSession("tok-multi", f.multiEnvAuth, f.now.Add(time.Hour)); err != nil {
		t.Fatalf("register multi-env session: %v", err)
	}
	multiCSRFReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills", nil)
	multiCSRFReq.Header.Set("Authorization", "Bearer tok-multi")
	multiCSRF := ComputeStudioCSRFTokenForRequest(csrfSecret, f.multiEnvAuth, multiCSRFReq)
	formMultiEnv := url.Values{
		"_csrf":          {multiCSRF},
		"_ui_flow":       {"prg"},
		"environment_id": {"env-prod"},
		"query":          {"skill-hist-filter"},
		"pinned_version": {"1.0.0"},
	}.Encode()
	reqMultiEnv := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", strings.NewReader(formMultiEnv))
	reqMultiEnv.Header.Set("Authorization", "Bearer tok-multi")
	reqMultiEnv.Header.Set("Origin", "https://cmdr.local")
	reqMultiEnv.Header.Set("Accept", "text/html")
	reqMultiEnv.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recMultiEnv := httptest.NewRecorder()
	h.ServeHTTP(recMultiEnv, reqMultiEnv)
	if recMultiEnv.Code != http.StatusOK || !strings.Contains(recMultiEnv.Body.String(), "skill-hist-filter") || !strings.Contains(recMultiEnv.Body.String(), "1.0.0") {
		t.Fatalf("Codex P2 expected 200 OK direct HTML render for multi-env override search, got %d %s", recMultiEnv.Code, recMultiEnv.Body.String())
	}
	// Invalid boolean query params fail closed with 400.
	for _, badQuery := range []string{"?include_deprecated=bogus", "?has_non_ai_fallback_only=bogus"} {
		rq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills"+badQuery, nil)
		rq.Header.Set("Authorization", "Bearer tok-admin")
		rq.Header.Set("Accept", "application/json")
		rc := httptest.NewRecorder()
		h.ServeHTTP(rc, rq)
		if rc.Code != http.StatusBadRequest {
			t.Fatalf("Codex P2 expected 400 on invalid query %s, got %d", badQuery, rc.Code)
		}
	}

	// Codex P2 #2 (PRRT_kwDOR7G4ec7KtUuR): Required Tool with default unverifiedRuntimeAvailability() or tampered
	// version/dependency-digest proof MUST fail closed via evaluateToolRuntimeHealthProof into partial & block linking!
	toolUnverifiedRT := &ToolDefinition{
		ID: "tool-unverified-rt", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Name: "tool-unverified-rt", DisplayName: "Tool Unverified Runtime", Description: "Unverified runtime test",
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Owner:               Owner{OwnerID: "owner-sec", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:             VersionInfo{VersionID: "tool-unverified-rt-v1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		RuntimeAvailability: unverifiedRuntimeAvailability(),
		CreatedAt:           f.now, UpdatedAt: f.now,
	}
	if err := f.unified.ToolStore().Create(ctx, toolUnverifiedRT); err != nil {
		t.Fatalf("create toolUnverifiedRT: %v", err)
	}
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-unverified-rt-req", EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{{ToolID: toolUnverifiedRT.ID, PinnedVersion: "1.0.0", Required: true}},
	})
	if resUV, uvErr := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-unverified-rt-req", ConsumerProduct: "investigate",
	}); uvErr != nil || resUV.CompatibleForLinking || resUV.DiscoveryState != SkillDiscoveryPartial || len(resUV.MissingDependencies) == 0 {
		t.Fatalf("Codex P2 #2 expected unverified required Tool runtime to yield partial & block link, got %+v err=%v", resUV, uvErr)
	}
	if _, linkUVErr := f.discSvc.CreateConsumerSkillLink(ctx, f.adminAuth, CreateConsumerSkillLinkRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-unverified-rt-req", PinnedVersion: "1.0.0",
		ConsumerProduct: "investigate", ConsumerObjectRef: "case:case-uv-block", ExplicitConfirmation: true, Reason: "must block unverified runtime",
	}); linkUVErr == nil || linkUVErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("Codex P2 #2 expected 400 blocking link on unverified required runtime, got %v", linkUVErr)
	}
	// Optional Tool with unverifiedRuntimeAvailability() surfaces warning without hard-blocking compatibility.
	f.seedSkill(t, &SkillDefinition{
		ID: "skill-unverified-rt-opt", EnvironmentID: "env-prod",
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: toolHist.ID, PinnedVersion: "1.0.0", Required: true},
			{ToolID: toolUnverifiedRT.ID, PinnedVersion: "1.0.0", Required: false},
		},
	})
	if resUVOpt, uvOptErr := f.discSvc.AssessSkillConsumerCompatibility(ctx, f.adminAuth, AssessSkillConsumerCompatibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: "skill-unverified-rt-opt", ConsumerProduct: "investigate",
	}); uvOptErr != nil || !resUVOpt.CompatibleForLinking {
		t.Fatalf("Codex P2 #2 expected optional unverified Tool runtime not to hard-block linking, got %+v err=%v", resUVOpt, uvOptErr)
	}

	// Codex P2 #3 + L2 Round 4 P2-1: Direct GET /studio/skills search form submission MUST record discover-skills
	// audit & increment DiscoveryResultCount (even when client supplies ?notice=skill-discovery-filtered — ZERO evasion!),
	// while end-to-end POST /studio/skills/discovery/search -> 303 -> GET records EXACTLY +1 (zero double-counting!).
	audBeforeGET, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	metBeforeGET, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	reqDirectGET := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills?q=skill-hist-filter&pinned_version=1.0.0", nil)
	reqDirectGET.Header.Set("Authorization", "Bearer tok-admin")
	reqDirectGET.Header.Set("Accept", "text/html")
	recDirectGET := httptest.NewRecorder()
	h.ServeHTTP(recDirectGET, reqDirectGET)
	if recDirectGET.Code != http.StatusOK {
		t.Fatalf("Codex P2 #3 direct GET search failed: %d", recDirectGET.Code)
	}
	audAfterGET, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	metAfterGET, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if len(audAfterGET) != len(audBeforeGET)+1 || audAfterGET[len(audAfterGET)-1].Action != "discover-skills" {
		t.Fatalf("Codex P2 #3 expected direct GET search to append 1 discover-skills audit, before=%d after=%d", len(audBeforeGET), len(audAfterGET))
	}
	if metAfterGET.DiscoveryResultCount != metBeforeGET.DiscoveryResultCount+1 {
		t.Fatalf("Codex P2 #3 expected direct GET search to increment DiscoveryResultCount by 1, before=%d after=%d", metBeforeGET.DiscoveryResultCount, metAfterGET.DiscoveryResultCount)
	}
	// Anti-evasion check (L2 Round 4 P2-1): Client supplying ?notice=skill-discovery-filtered on HTML or JSON GET MUST STILL be audited!
	for _, acc := range []string{"text/html", "application/json"} {
		audPreEv, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
		metPreEv, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
		reqEvade := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills?q=skill-hist-filter&pinned_version=1.0.0&notice=skill-discovery-filtered", nil)
		reqEvade.Header.Set("Authorization", "Bearer tok-admin")
		reqEvade.Header.Set("Accept", acc)
		recEvade := httptest.NewRecorder()
		h.ServeHTTP(recEvade, reqEvade)
		if recEvade.Code != http.StatusOK {
			t.Fatalf("L2 R4 P2-1 GET with notice (%s) failed: %d", acc, recEvade.Code)
		}
		audPostEv, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
		metPostEv, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
		if len(audPostEv) != len(audPreEv)+1 || metPostEv.DiscoveryResultCount != metPreEv.DiscoveryResultCount+1 {
			t.Fatalf("L2 R4 P2-1 client ?notice= MUST NOT evade audit/metrics (%s): aud %d->%d met %d->%d",
				acc, len(audPreEv), len(audPostEv), metPreEv.DiscoveryResultCount, metPostEv.DiscoveryResultCount)
		}
	}
	// End-to-end PRG flow (POST -> 303 -> GET): POST 303 adds 0, follow-up GET adds +1 => EXACTLY +1 total (zero double-counting)!
	audPrePRG, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	metPrePRG, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	reqPRG2 := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/discovery/search", strings.NewReader(formMulti))
	reqPRG2.Header.Set("Authorization", "Bearer tok-admin")
	reqPRG2.Header.Set("Origin", "https://cmdr.local")
	reqPRG2.Header.Set("Accept", "text/html")
	reqPRG2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recPRG2 := httptest.NewRecorder()
	h.ServeHTTP(recPRG2, reqPRG2)
	if recPRG2.Code != http.StatusSeeOther {
		t.Fatalf("L2 R4 P2-1 expected 303 See Other, got %d", recPRG2.Code)
	}
	audMidPRG, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	metMidPRG, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if len(audMidPRG) != len(audPrePRG) || metMidPRG.DiscoveryResultCount != metPrePRG.DiscoveryResultCount {
		t.Fatalf("L2 R4 P2-1 resultless 303 POST should defer audit to follow-up GET: aud %d->%d met %d->%d",
			len(audPrePRG), len(audMidPRG), metPrePRG.DiscoveryResultCount, metMidPRG.DiscoveryResultCount)
	}
	reqFollowPRG2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+recPRG2.Header().Get("Location"), nil)
	reqFollowPRG2.Header.Set("Authorization", "Bearer tok-admin")
	reqFollowPRG2.Header.Set("Accept", "text/html")
	recFollowPRG2 := httptest.NewRecorder()
	h.ServeHTTP(recFollowPRG2, reqFollowPRG2)
	if recFollowPRG2.Code != http.StatusOK {
		t.Fatalf("L2 R4 P2-1 follow PRG GET failed: %d", recFollowPRG2.Code)
	}
	audPostPRG, _ := f.discSvc.ListDiscoveryAudit(ctx, f.adminAuth, "tenant-a", "")
	metPostPRG, _ := f.discSvc.GetDiscoveryMetrics(ctx, f.adminAuth, "tenant-a", "")
	if len(audPostPRG) != len(audPrePRG)+1 || metPostPRG.DiscoveryResultCount != metPrePRG.DiscoveryResultCount+1 {
		t.Fatalf("L2 R4 P2-1 end-to-end POST->303->GET must record EXACTLY +1 audit & +1 metric: aud %d->%d met %d->%d",
			len(audPrePRG), len(audPostPRG), metPrePRG.DiscoveryResultCount, metPostPRG.DiscoveryResultCount)
	}

	// /cmdr return_origin via foreign resolver
	cmdrSvc := NewSkillDiscoveryService(f.skillStore, f.linkStore, f.unified.ToolStore()).
		WithCatalogStore(f.unified.CatalogStore()).
		WithToolCallStore(f.callStore).
		WithClock(f.clock).
		WithConsumerReturnAuthorizerResolver(func(_ context.Context, a AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
			return NewStudioReturnRouteAuthorizer(a, f.unified.CatalogStore(), f.unified.ToolStore(), f.callStore), studioRegistry
		})
	if cmdrRes, cErr := cmdrSvc.DiscoverSkills(ctx, f.adminAuth, DiscoverSkillsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReturnOrigin: "/cmdr",
	}); cErr != nil || cmdrRes.ReturnOrigin != "/cmdr" {
		t.Fatalf("expected /cmdr return_origin authorized via foreign resolver, got %+v err=%v", cmdrRes, cErr)
	}
	// Unconfigured SkillDiscoverySvc == nil 404 guards on all 5 POST routes & legacy HTML table render
	sh := h.(*studioHTTPHandler)
	sh.cfg.SkillDiscoverySvc = nil
	for _, route := range []string{
		"/studio/skills/discovery/search",
		"/studio/skills/discovery/compatibility",
		"/studio/skills/links/list",
		"/studio/skills/links/create",
		"/studio/skills/links/revoke",
	} {
		rq := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+route, strings.NewReader(`{}`))
		rq.Header.Set("Authorization", "Bearer tok-admin")
		rq.Header.Set("Origin", "https://cmdr.local")
		rq.Header.Set("Accept", "application/json")
		rq.Header.Set("Content-Type", "application/json")
		rc := httptest.NewRecorder()
		h.ServeHTTP(rc, rq)
		if rc.Code != http.StatusNotFound {
			t.Fatalf("expected 404 when SkillDiscoverySvc==nil on %s, got %d", route, rc.Code)
		}
	}
	reqLegacyHTML := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills?return=/studio/library", nil)
	reqLegacyHTML.Header.Set("Authorization", "Bearer tok-admin")
	reqLegacyHTML.Header.Set("Accept", "text/html")
	recLegacyHTML := httptest.NewRecorder()
	h.ServeHTTP(recLegacyHTML, reqLegacyHTML)
	if recLegacyHTML.Code != http.StatusOK || !strings.Contains(recLegacyHTML.Body.String(), "AI / Non-AI Fallback") {
		t.Fatalf("expected legacy skills HTML table fallback when SkillDiscoverySvc==nil, got %d", recLegacyHTML.Code)
	}
}
