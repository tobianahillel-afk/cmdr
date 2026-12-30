package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

type capSTD012Fixture struct {
	dir          string
	now          time.Time
	clock        func() time.Time
	skillStore   *FileSkillStore
	unifiedStore *UnifiedStudioStore
	outStore     *FileToolOutputContractStore
	secStore     *platformsettings.FileSecretReferenceStore
	secSvc       *platformsettings.SecretReferenceService
	secAuth      *PlatformSettingsSecretAuthorizer
	skillSvc     *SkillService
	toolSvc      *DefaultToolService
	ioSvc        *SkillIOService
	authManage   AuthContext
	authReadOnly AuthContext
	authEnvB     AuthContext
	authMultiEnv AuthContext
	authTenantB  AuthContext
	authNoSkill  AuthContext
}

func newCAPSTD012Fixture(t *testing.T) *capSTD012Fixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	f := &capSTD012Fixture{
		dir: dir,
		now: now,
	}
	clock := func() time.Time { return f.now }
	f.clock = clock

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
	secStore, err := platformsettings.NewFileSecretReferenceStore(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatalf("NewFileSecretReferenceStore: %v", err)
	}
	govGate := platformsettings.NewDefaultClass2GovernanceGate()
	consPol := platformsettings.NewDefaultConsumerAccessPolicy()
	techAuth := platformsettings.NewDefaultTechnicalOwnerAuthorizer()
	secSvc := platformsettings.NewSecretReferenceService(secStore).
		WithClock(clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithClass2GovernanceGate(govGate).
		WithConsumerAccessPolicy(consPol).
		WithTechnicalOwnerAuthorizer(techAuth)
	secAuth := NewPlatformSettingsSecretAuthorizer(secSvc)

	toolSvc := NewDefaultToolService(unifiedStore.ToolStore())
	skillSvc := NewSkillService(skillStore, unifiedStore.ToolStore()).WithClock(clock)
	ioSvc := NewSkillIOService(skillStore, unifiedStore.ToolStore(), outStore, secAuth).WithClock(clock)

	f.skillStore = skillStore
	f.unifiedStore = unifiedStore
	f.outStore = outStore
	f.secStore = secStore
	f.secSvc = secSvc
	f.secAuth = secAuth
	f.skillSvc = skillSvc
	f.toolSvc = toolSvc
	f.ioSvc = ioSvc
	f.authManage = NewAuthContext("designer-io", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermStudioArtifactManage, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	f.authReadOnly = NewAuthContext("viewer-io", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	f.authEnvB = NewAuthContext("designer-envb", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-staging", "env-staging")
	f.authMultiEnv = NewAuthContext("designer-multi", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod", "env-staging")
	f.authTenantB = NewAuthContext("outsider-io", "tenant-other", []string{"tenant-other"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	f.authNoSkill = NewAuthContext("lib-only", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")

	// Register live Platform Settings secret references (active, expired, revoked, wrong-type)
	setAdmin := platformsettings.NewAuthContext("sec-admin", "tenant-io",
		platformsettings.PermPlatformSettingsTenantRead,
		platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead,
		platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now, "stepup-proof-io")
	for _, act := range []string{
		platformsettings.ActionSecretRegister,
		platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretRevoke,
	} {
		govGate.AllowScope("tenant-io", "env-prod", act)
	}
	consPol.Allow("tenant-io", "env-prod", "cmdr-studio", "", "studio", "validate-binding")
	consPol.Allow("tenant-io", "env-prod", "cmdr-studio", "", "", "validate-binding")

	regSec := func(refID, secType string, exp time.Time) {
		_, errEnv := secSvc.RegisterSecretReference(context.Background(), setAdmin, platformsettings.RegisterSecretReferenceRequest{
			RefID:            refID,
			TenantID:         "tenant-io",
			EnvironmentID:    "env-prod",
			Purpose:          "Opaque " + refID,
			SecretType:       secType,
			OpaqueLocator:    "opaque:" + refID,
			AllowedConsumers: []string{"cmdr-studio"},
			AllowedScopes:    []string{"studio"},
			InitialState:     platformsettings.SecretRefStateActive,
			ExpiresAt:        exp,
			Reason:           "fixture seed",
		})
		if errEnv != nil {
			t.Fatalf("RegisterSecretReference(%s): %v", refID, errEnv)
		}
	}
	regSec("sec-ref-active", "api-key", now.Add(24*time.Hour))
	regSec("sec-ref-wrong-type", "tls-cert", now.Add(24*time.Hour))
	regSec("sec-ref-expired", "api-key", now.Add(5*time.Minute))
	regSec("sec-ref-revoked", "api-key", now.Add(24*time.Hour))
	// Revoke sec-ref-revoked using distinct SoD principal
	setRevoker := platformsettings.NewAuthContext("sec-revoker", "tenant-io",
		platformsettings.PermPlatformSettingsTenantRead,
		platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead,
		platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now, "stepup-rev-io")
	if _, errEnv := secSvc.TransitionSecretReference(
		context.Background(),
		setRevoker,
		platformsettings.TransitionSecretReferenceRequest{
			RefID: "sec-ref-revoked", TenantID: "tenant-io", EnvironmentID: "env-prod",
			ExpectedVersion: 1, TargetState: platformsettings.SecretRefStateRevoked, Reason: "compromised fixture",
		},
	); errEnv != nil {
		t.Fatalf("TransitionSecretReference revoke: %v", errEnv)
	}

	// Seed pinned Tool with InputContract (string, integer, secret-ref, entity-ref, query-asset-ref) and OutputContract
	f.seedTool(t, "tool-enrich", "1.0.0", "env-prod")
	f.seedTool(t, "tool-staging-only", "1.0.0", "env-staging")

	return f
}

func (f *capSTD012Fixture) seedTool(t *testing.T, id, ver, envID string) {
	t.Helper()
	td := &ToolDefinition{
		ID:              id,
		TenantID:        "tenant-io",
		EnvironmentID:   envID,
		Name:            "Tool " + id,
		DisplayName:     "Tool " + id,
		Purpose:         "Deterministic enrichment tool",
		ExecutionNature: ExecutionNatureDeterministic,
		FunctionalState: ToolStateAvailableReference,
		Version:         VersionInfo{VersionID: id + "@" + ver, SemVer: ver, CreatedAt: f.now, IsImmutable: true},
		Owner:           Owner{OwnerID: "owner-sec", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		InputContract: &ToolInputContract{
			ToolID:        id,
			ToolVersion:   ver,
			TenantID:      "tenant-io",
			EnvironmentID: envID,
			Parameters: []InputParameterDefinition{
				{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true},
				{Name: "max_events", FunctionalType: FunctionalTypeNumber, Required: false},
				{
					Name:           "provider_token",
					FunctionalType: FunctionalTypeSecretRef,
					Required:       true,
					IsSensitive:    true,
					SecretRefPolicy: &SecretRefPolicy{
						AllowedSecretTypes: []string{"api-key"},
						RequiredScope:      "studio",
						AllowPlaintext:     false,
					},
				},
				{Name: "case_ref", FunctionalType: FunctionalTypeEntityRef, Required: false},
				{Name: "saved_query", FunctionalType: FunctionalTypeQueryAssetRef, Required: false},
				{Name: "mode", FunctionalType: FunctionalTypeString, Required: false},
			},
		},
		OutputParameters: []Parameter{
			{Name: "risk_score", Type: "integer", Required: true},
			{Name: "enrichment_summary", Type: "string", Required: true},
		},
		CreatedAt: f.now,
		UpdatedAt: f.now,
	}
	if err := f.unifiedStore.ToolStore().Create(context.Background(), td); err != nil {
		t.Fatalf("seed tool %s: %v", id, err)
	}
	if err := f.outStore.Put(context.Background(), ToolOutputContract{
		ToolID:        id,
		ToolVersion:   ver,
		TenantID:      "tenant-io",
		EnvironmentID: envID,
		Fields: []OutputFieldDefinition{
			{Name: "risk_score", FunctionalType: "integer", Required: true},
			{Name: "enrichment_summary", FunctionalType: "string", Required: true},
		},
	}); err != nil {
		t.Fatalf("seed output contract %s: %v", id, err)
	}
}

func (f *capSTD012Fixture) createSkill(t *testing.T, id string, inputs, outputs []Parameter) *SkillDefinition {
	t.Helper()
	sk, errEnv := f.skillSvc.CreateDraftSkill(context.Background(), f.authManage, CreateDraftSkillRequest{
		TenantRef:         "tenant-io",
		EnvironmentID:     "env-prod",
		ID:                id,
		Name:              "Skill " + id,
		DisplayName:       "Skill " + id,
		Purpose:           "Reusable host enrichment capability",
		BehaviorSummary:   "Validates host and maps to pinned enrichment Tool",
		Owner:             Owner{OwnerID: "designer-io", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate", "command"},
		InputSchema:       inputs,
		OutputSchema:      outputs,
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-enrich", PinnedVersion: "1.0.0", Required: true, Purpose: "host enrichment"},
		},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic mapping",
		},
		SemVer: "1.0.0",
		Reason: "seed skill for CAP-STD-012",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill(%s): %v", id, errEnv)
	}
	return sk
}

func TestCAPSTD012_AcceptanceGiven123AndAllSixStates(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")
	ctxRead := attachVerifiedStudioConsumerContext(context.Background(), f.authReadOnly, "env-prod")

	sk := f.createSkill(t, "skill-host-io",
		[]Parameter{
			{Name: "host_id", Type: "string", Required: true, Description: "Target host identifier"},
			{Name: "limit_count", Type: "integer", Required: false, Description: "Optional event limit"},
			{Name: "api_credential", Type: "secret-ref", Required: true, Description: "Settings secret ref"},
			{Name: "case_entity", Type: "entity-ref", Required: false},
			{Name: "query_asset", Type: "query-asset-ref", Required: false},
		},
		[]Parameter{
			{Name: "risk_score", Type: "number", Required: true},
			{Name: "summary", Type: "string", Required: true},
		},
	)

	// Class 0 before mappings: state is canonical "unvalidated", functional-only invariants locked
	v0, errEnv := f.ioSvc.InspectSkillIOContract(ctxRead, f.authReadOnly, InspectSkillIOContractRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("InspectSkillIOContract: %v", errEnv)
	}
	if v0.State != SkillIOStateUnvalidated || !v0.FunctionalContractOnly || !v0.TechnicalFormatDeferred ||
		v0.ToolInvokePermissionsInherited || v0.RawSecretsAllowed || v0.WorkflowBindingAutomatic || v0.IsExecutable {
		t.Fatalf("unexpected initial contract view: %+v", v0)
	}

	// Class 2: Save valid ToolInputMappings (skill-input, literal, entity-ref, asset-ref) & ConsumerOutputMappings
	upd, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef:        "tenant-io",
		EnvironmentID:    "env-prod",
		SkillID:          sk.ID,
		ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "max_events", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "limit_count", Required: false},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "api_credential", Required: true},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "fast", Required: false},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "case_ref", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "case-42", Kind: "case", TenantID: "tenant-io", EnvironmentID: "env-prod"}},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "saved_query", SourceKind: SkillIOMappingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "qry-99", TenantID: "tenant-io", EnvironmentID: "env-prod"}},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "risk_score", ConsumerProduct: "investigate", ConsumerField: "host_risk_score", FunctionalType: "number", SourceToolID: "tool-enrich", SourceToolVersion: "1.0.0", SourceToolOutputField: "risk_score", Required: true},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "host_summary", FunctionalType: "string", SourceToolID: "tool-enrich", SourceToolVersion: "1.0.0", SourceToolOutputField: "enrichment_summary", Required: true},
		},
		Reason: "attach canonical I/O mappings",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft: %v", errEnv)
	}
	if len(upd.Delta.AddedRefs) != 8 || upd.Skill.Revision != sk.Revision+1 {
		t.Fatalf("expected 8 added refs and revision bump, got delta=%+v rev=%d", upd.Delta, upd.Skill.Revision)
	}

	// §25 Given 1: Missing required Skill input -> explicit missing-input failure, ZERO invented defaults!
	resMissing, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef:       "tenant-io",
		EnvironmentID:   "env-prod",
		SkillID:         sk.ID,
		Version:         "1.0.0",
		ConsumerProduct: "investigate",
		Bindings: []InputBinding{
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
		},
		AIEnabled: false,
	})
	if errEnv != nil {
		t.Fatalf("ValidateSkillIOBindings missing: %v", errEnv)
	}
	if resMissing.Valid || resMissing.State != SkillIOStateMissingInput || resMissing.DefaultInvented || len(resMissing.MissingInputs) == 0 {
		t.Fatalf("Given 1 violation: expected missing-input & DefaultInvented=false, got valid=%v state=%s missing=%v issues=%+v", resMissing.Valid, resMissing.State, resMissing.MissingInputs, resMissing.Issues)
	}

	// §25 Given 2 + Valid State: Valid bindings with live Settings SecretReference -> valid, opaque ref only, Settings owner visible, *** masked!
	resValid, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef:         "tenant-io",
		EnvironmentID:     "env-prod",
		SkillID:           sk.ID,
		Version:           "1.0.0",
		ConsumerProduct:   "investigate",
		ConsumerObjectRef: "case-42",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-01.prod"},
			{ParameterName: "limit_count", SourceType: BindingSourceLiteral, Value: 50},
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
		},
		AIEnabled: false,
	})
	if errEnv != nil {
		t.Fatalf("ValidateSkillIOBindings valid: %v", errEnv)
	}
	if !resValid.Valid || resValid.State != SkillIOStateValid || !resValid.SecretAuthorityVerified ||
		resValid.AIUsed || !resValid.DeterministicValidationUsed || !resValid.CorePathFunctionalWithAIOff ||
		resValid.ToolInvokePermissionsInherited || resValid.RawSecretsAllowed {
		t.Fatalf("expected valid deterministic outcome with live secret verification, got %+v", resValid)
	}
	if len(resValid.SecretReferences) != 1 || resValid.SecretReferences[0].Owner != "Settings" ||
		!resValid.SecretReferences[0].IsMasked || resValid.SecretReferences[0].MaskedValue != "***" ||
		resValid.SecretReferences[0].AuthStatus != "authorized" {
		t.Fatalf("Given 2 violation: unexpected secret ref view: %+v", resValid.SecretReferences)
	}
	rawJSON, _ := json.Marshal(resValid)
	if !strings.Contains(string(rawJSON), `"owner":"Settings"`) || !strings.Contains(string(rawJSON), `"masked_value":"***"`) {
		t.Fatalf("serialized JSON missing Settings owner or *** mask: %s", string(rawJSON))
	}

	// Invalid state: wrong literal type & unknown binding
	resInvalid, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: 12345},
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
			{ParameterName: "unknown_field", SourceType: BindingSourceLiteral, Value: "x"},
		},
	})
	if errEnv != nil || resInvalid.Valid || resInvalid.State != SkillIOStateInvalid {
		t.Fatalf("expected invalid state, got res=%+v err=%v", resInvalid, errEnv)
	}

	// Restricted-input state: revoked secret, plaintext raw secret, cross-tenant secret, nil authorizer
	resRevoked, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-01"},
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-revoked", "tenant-io", "env-prod", "api-key")},
		},
	})
	if errEnv != nil || resRevoked.Valid || resRevoked.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input for revoked secret, got %+v err=%v", resRevoked, errEnv)
	}

	syntheticPlain := "Bearer super-secret-fixture-value-0001"
	resPlain, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: syntheticPlain},
			{ParameterName: "api_credential", SourceType: BindingSourceLiteral, Value: syntheticPlain},
		},
	})
	if errEnv != nil || resPlain.Valid || resPlain.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input for plaintext secret, got %+v err=%v", resPlain, errEnv)
	}
	plainJSON, _ := json.Marshal(resPlain)
	if strings.Contains(string(plainJSON), "super-secret-fixture-value-0001") {
		t.Fatalf("raw secret leaked into validation JSON: %s", string(plainJSON))
	}

	// Nil SecretReferenceAuthorizer fails closed with restricted-input!
	ioNoAuth := NewSkillIOService(f.skillStore, f.unifiedStore.ToolStore(), f.outStore, nil).WithClock(f.clock)
	resNilAuth, errEnv := ioNoAuth.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-01"},
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
		},
	})
	if errEnv != nil || resNilAuth.Valid || resNilAuth.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected fail-closed restricted-input with nil authorizer, got %+v err=%v", resNilAuth, errEnv)
	}

	// Incompatible-output state: mismatched Tool output type or undeclared Skill output
	updIncompat, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: upd.Skill.Revision,
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "risk_num", FunctionalType: "integer", SourceToolID: "tool-enrich", SourceToolVersion: "1.0.0", SourceToolOutputField: "enrichment_summary", Required: true},
		},
		Reason: "introduce incompatible output mapping for test",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft incompat: %v", errEnv)
	}
	if updIncompat.Contract.State != SkillIOStateIncompatibleOutput {
		t.Fatalf("expected incompatible-output in post-edit contract, got %s", updIncompat.Contract.State)
	}
	resIncompat, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-01"},
			{ParameterName: "api_credential", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
		},
	})
	if errEnv != nil || resIncompat.Valid || resIncompat.State != SkillIOStateIncompatibleOutput || len(resIncompat.IncompatibleOutputs) == 0 {
		t.Fatalf("expected incompatible-output validation state, got %+v err=%v", resIncompat, errEnv)
	}

	// §25 Given 3: AI-off deterministic mapping suggestions (consumer -> skill -> tool -> output -> consumer)
	sug, errEnv := f.ioSvc.SuggestSkillIOMappings(ctxRead, f.authReadOnly, SuggestSkillIOMappingsRequest{
		TenantRef:       "tenant-io",
		EnvironmentID:   "env-prod",
		SkillID:         sk.ID,
		Version:         "1.0.0",
		ConsumerProduct: "investigate",
		AvailableFields: []string{"host_id:string", "api_credential:secret-ref", "risk_score:number", "case_summary:string", "auto_create_incident:boolean"},
		AIEnabled:       false,
	})
	if errEnv != nil {
		t.Fatalf("SuggestSkillIOMappings: %v", errEnv)
	}
	if !sug.DeterministicOnly || sug.AIUsed || !sug.CorePathFunctionalWithAIOff || !sug.ManualMappingSupported || sug.WorkflowBindingAutomatic || sug.IsExecutable {
		t.Fatalf("Given 3 invariants violated: %+v", sug)
	}
	dirs := make(map[string]int)
	foundSecretSug := false
	for _, sg := range sug.Suggestions {
		dirs[sg.Direction]++
		if sg.TargetRef == "skill.input:api_credential" && sg.RequiresSecretRef && sg.SecretOwner == "Settings" {
			foundSecretSug = true
		}
		if strings.Contains(sg.TargetRef, "auto_create_incident") {
			t.Fatalf("auto-promotion consumer field must never be suggested: %+v", sg)
		}
	}
	if dirs["consumer-to-skill-input"] == 0 || dirs["skill-input-to-tool-input"] == 0 ||
		dirs["tool-output-to-skill-output"] == 0 || dirs["skill-output-to-consumer"] == 0 || !foundSecretSug {
		t.Fatalf("expected all 4 deterministic suggestion directions + secret-ref Settings owner hint, got dirs=%v foundSecret=%v", dirs, foundSecretSug)
	}
}

func TestCAPSTD012_DirectSecretRefMappingLifecycleAndSecurityBoundaries(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")
	ctxRead := attachVerifiedStudioConsumerContext(context.Background(), f.authReadOnly, "env-prod")

	sk := f.createSkill(t, "skill-sec-map",
		[]Parameter{{Name: "host_id", Type: "string", Required: true}},
		[]Parameter{{Name: "summary", Type: "string", Required: true}},
	)

	// Direct secret-ref Tool input mapping with active ref -> valid; wrong-type ref -> restricted-input; expired after clock advance -> restricted-input!
	upd, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-expired", "tenant-io", "env-prod", "api-key"), Required: true},
		},
		Reason: "bind direct opaque settings secret ref",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft direct secret: %v", errEnv)
	}
	// Verify String/GoString/MarshalJSON never expose unmasked metadata
	if !strings.Contains(upd.Skill.ToolInputMappings[1].String(), "ToolInvokeInherited:false") ||
		!strings.Contains(upd.Skill.ToolInputMappings[1].GoString(), `MaskedValue:"***"`) {
		t.Fatalf("unexpected ToolInputMapping String(): %s", upd.Skill.ToolInputMappings[1].String())
	}

	// Before expiry (now + 5m): valid!
	resBefore, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-a"}},
	})
	if errEnv != nil || !resBefore.Valid || resBefore.State != SkillIOStateValid || !resBefore.SecretAuthorityVerified {
		t.Fatalf("expected valid before secret expiry, got %+v err=%v", resBefore, errEnv)
	}

	// Advance clock past 5m expiry -> live Settings authorizer reports Expired -> restricted-input!
	f.now = f.now.Add(10 * time.Minute)
	resAfter, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "host-a"}},
	})
	if errEnv != nil || resAfter.Valid || resAfter.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input after secret expiry, got %+v err=%v", resAfter, errEnv)
	}

	// Wrong secret type (tls-cert vs api-key policy) -> restricted-input!
	updWrong, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: upd.Skill.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-wrong-type", "tenant-io", "env-prod", "tls-cert"), Required: true},
		},
		Reason: "wrong secret type test",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft wrong type: %v", errEnv)
	}
	if updWrong.Contract.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input for wrong secret type, got %s", updWrong.Contract.State)
	}

	// Cross-environment Tool mapping: multi-env caller trying to map env-staging tool from env-prod skill -> restricted-input!
	ctxMulti := attachVerifiedStudioConsumerContext(context.Background(), f.authMultiEnv, "env-prod")
	updCrossEnv, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctxMulti, f.authMultiEnv, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: updWrong.Skill.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-staging-only", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
		},
		Reason: "cross env tool mapping check",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft cross env tool: %v", errEnv)
	}
	if updCrossEnv.Contract.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input for cross-env tool mapping, got %s", updCrossEnv.Contract.State)
	}
	// Single-env env-prod viewer must ALSO see restricted-input without leaking staging tool details!
	vRestricted, errEnv := f.ioSvc.InspectSkillIOContract(ctx, f.authReadOnly, InspectSkillIOContractRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
	})
	if errEnv != nil || vRestricted.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input for hidden env tool, got %+v err=%v", vRestricted, errEnv)
	}
}

func TestCAPSTD012_GuardsForbiddenFieldsCASImmutabilityAuditAndDurability(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")

	// Nil-receiver safety across all public methods and all 5 REQ-PROD-006 execution guards!
	var nilSvc *SkillIOService
	for name, err := range map[string]error{
		"invoke":  nilSvc.Invoke(ctx, f.authManage, nil),
		"execute": nilSvc.Execute(ctx, f.authManage, nil),
		"run":     nilSvc.Run(ctx, f.authManage, nil),
		"call":    nilSvc.Call(ctx, f.authManage, nil),
		"trigger": nilSvc.Trigger(ctx, f.authManage, nil),
	} {
		var env *ErrorEnvelope
		if err == nil || !strings.Contains(err.Error(), string(ErrorCodeExecutionBlocked)) {
			t.Fatalf("nilSvc.%s expected execution-blocked, got %v", name, err)
		}
		_ = env
	}
	if _, e := nilSvc.InspectSkillIOContract(ctx, f.authReadOnly, InspectSkillIOContractRequest{TenantRef: "tenant-io", SkillID: "skill-x"}); e == nil {
		t.Fatal("nilSvc.InspectSkillIOContract must fail closed")
	}
	if _, e := nilSvc.ValidateSkillIOBindings(ctx, f.authReadOnly, ValidateSkillIOBindingsRequest{TenantRef: "tenant-io", SkillID: "skill-x"}); e == nil {
		t.Fatal("nilSvc.ValidateSkillIOBindings must fail closed")
	}
	if _, e := nilSvc.SuggestSkillIOMappings(ctx, f.authReadOnly, SuggestSkillIOMappingsRequest{TenantRef: "tenant-io", SkillID: "skill-x"}); e == nil {
		t.Fatal("nilSvc.SuggestSkillIOMappings must fail closed")
	}
	if _, e := nilSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{TenantRef: "tenant-io", SkillID: "skill-x", ExpectedRevision: 1, Reason: "x"}); e == nil {
		t.Fatal("nilSvc.UpdateSkillIOMappingsDraft must fail closed")
	}
	if _, e := nilSvc.ListIOAudit(ctx, f.authReadOnly, "tenant-io", ""); e == nil {
		t.Fatal("nilSvc.ListIOAudit must fail closed")
	}

	// Non-nil 5 execution guards
	for _, err := range []error{
		f.ioSvc.Invoke(ctx, f.authManage, nil),
		f.ioSvc.Execute(ctx, f.authManage, nil),
		f.ioSvc.Run(ctx, f.authManage, nil),
		f.ioSvc.Call(ctx, f.authManage, nil),
		f.ioSvc.Trigger(ctx, f.authManage, nil),
	} {
		if err == nil || !strings.Contains(err.Error(), string(ErrorCodeExecutionBlocked)) {
			t.Fatalf("expected 400 execution-blocked, got %v", err)
		}
	}

	sk := f.createSkill(t, "skill-guards",
		[]Parameter{{Name: "host_id", Type: "string", Required: true}},
		[]Parameter{{Name: "summary", Type: "string", Required: true}},
	)

	// RBAC / Tenant / Environment fail-closed checks
	if _, e := f.ioSvc.InspectSkillIOContract(ctx, f.authNoSkill, InspectSkillIOContractRequest{TenantRef: "tenant-io", SkillID: sk.ID}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("expected 403 without PermStudioSkillRead, got %v", e)
	}
	if _, e := f.ioSvc.InspectSkillIOContract(ctx, f.authTenantB, InspectSkillIOContractRequest{TenantRef: "tenant-io", SkillID: sk.ID}); e == nil || (e.HTTPStatus != 403 && e.HTTPStatus != 404) {
		t.Fatalf("expected cross-tenant rejection, got %v", e)
	}
	if _, e := f.ioSvc.InspectSkillIOContract(ctx, f.authEnvB, InspectSkillIOContractRequest{TenantRef: "tenant-io", EnvironmentID: "env-staging", SkillID: sk.ID}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("expected uniform 404 for cross-env inspection, got %v", e)
	}
	if _, e := f.ioSvc.InspectSkillIOContract(ctx, f.authReadOnly, InspectSkillIOContractRequest{TenantRef: "tenant-io", EnvironmentID: "env-staging", SkillID: sk.ID}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("expected 403 for unauthorized req.EnvironmentID, got %v", e)
	}
	if _, e := f.ioSvc.InspectSkillIOContract(ctx, f.authReadOnly, InspectSkillIOContractRequest{TenantRef: "tenant-io", SkillID: sk.ID, Version: "latest"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 for floating version tag, got %v", e)
	}
	if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authReadOnly, UpdateSkillIOMappingsDraftRequest{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, Reason: "no perm"}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("expected 403 for read-only update, got %v", e)
	}

	// Forbidden §4 fields MUST all fail closed with 400!
	forbCases := []UpdateSkillIOMappingsDraftRequest{
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, JSONSchema: map[string]any{"type": "object"}, Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, RuntimeSerializer: "protobuf", Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, AutoBindWorkflow: true, Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, AllowAutoPromotion: true, Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, RawSecret: "raw-secret-0001", Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{{SkillOutputName: "summary", ConsumerProduct: "command", ConsumerField: "auto_create_incident"}}, Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "secret-val"}}, Reason: "bad"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: sk.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-x", Owner: "Settings", TenantID: "tenant-other"}}}, Reason: "bad"},
	}
	for i, tc := range forbCases {
		if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, tc); e == nil || (e.HTTPStatus != 400 && e.HTTPStatus != 403) {
			t.Fatalf("forbidden case %d expected 400/403, got %v", i, e)
		}
	}

	// CAS conflict check (revision 0 -> 400, stale revision -> 409)
	if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: 0, Reason: "cas0"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 for expected_revision=0, got %v", e)
	}
	if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: 99, Reason: "stale"}); e == nil || e.HTTPStatus != 409 {
		t.Fatalf("expected 409 for stale expected_revision, got %v", e)
	}

	// Valid update + clear flags + cold-restart FileSkillStore reload & ListIOAudit!
	u1, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id", Required: true},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "case_note", Required: true},
		},
		Reason: "durable io update",
	})
	if errEnv != nil {
		t.Fatalf("u1: %v", errEnv)
	}

	// Cold reload FileSkillStore & fresh SkillIOService (empty volatile ring) -> ListIOAudit MUST still find persisted update-skill-io!
	reloadedStore, err := NewFileSkillStore(filepath.Join(f.dir, "skills.json"))
	if err != nil {
		t.Fatalf("reload FileSkillStore: %v", err)
	}
	reloadedIO := NewSkillIOService(reloadedStore, f.unifiedStore.ToolStore(), f.outStore, f.secAuth).WithClock(f.clock)
	audits, errEnv := reloadedIO.ListIOAudit(ctx, f.authReadOnly, "tenant-io", sk.ID)
	if errEnv != nil || len(audits) == 0 || audits[0].Action != "update-skill-io" {
		t.Fatalf("expected persisted update-skill-io audit after cold reload, got %+v err=%v", audits, errEnv)
	}

	// Transition to review-ready -> immutable! Further UpdateSkillIOMappingsDraft MUST return 400!
	skRR, _, trErr := f.skillSvc.TransitionSkillState(ctx, f.authManage, TransitionSkillStateRequest{
		TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: u1.Skill.Revision,
		TargetState: SkillStateReviewReady, Reason: "lock for review",
	})
	if trErr != nil {
		t.Fatalf("TransitionSkillState review-ready: %v", trErr)
	}
	if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: skRR.Revision, ClearToolInputMappings: true, Reason: "should fail immutable",
	}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 on immutable review-ready skill I/O edit, got %v", e)
	}

	// Clear flags test on a fresh draft skill
	skClr := f.createSkill(t, "skill-clear-io",
		[]Parameter{{Name: "host_id", Type: "string", Required: true}},
		[]Parameter{{Name: "summary", Type: "string", Required: true}},
	)
	uClr, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: skClr.ID, ExpectedRevision: skClr.Revision,
		ClearInputSchema: true, ClearOutputSchema: true, ClearToolInputMappings: true, ClearConsumerOutputMappings: true,
		Reason: "clear all io fields",
	})
	if errEnv != nil || len(uClr.Skill.InputSchema) != 0 || len(uClr.Skill.OutputSchema) != 0 {
		t.Fatalf("clear flags failed: %+v err=%v", uClr, errEnv)
	}
}

func TestCAPSTD012_HTTPHTMLPRGCSRFOfflineAndPreservation(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	sk := f.createSkill(t, "skill-http-io",
		[]Parameter{
			{Name: "host_id", Type: "string", Required: true},
			{Name: "api_credential", Type: "secret-ref", Required: true},
		},
		[]Parameter{
			{Name: "summary", Type: "string", Required: true},
		},
	)

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	tokManage := "tok-std012-manage-12345"
	tokViewer := "tok-std012-viewer-12345"
	_ = sessions.RegisterSession(tokManage, f.authManage, f.now.Add(time.Hour))
	_ = sessions.RegisterSession(tokViewer, f.authReadOnly, f.now.Add(time.Hour))

	catalogSvc := NewCatalogService(f.unifiedStore.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(f.clock)
	depSvc := NewDependencyBoundaryService(nil, nil, f.secSvc).WithUnifiedStore(f.unifiedStore).WithClock(f.clock)
	inSvc := NewDefaultToolInputServiceWithAuthorizer(f.unifiedStore.ToolStore(), f.secAuth)
	outSvc := NewDefaultToolOutputService(f.outStore, f.unifiedStore.ToolStore())
	eligSvc := NewEligibilityService(f.unifiedStore.ToolStore(), depSvc).WithClock(f.clock)
	callStore := NewInMemoryToolCallStore()
	callSvc := NewToolCallService(callStore, f.unifiedStore.ToolStore(), inSvc, eligSvc).WithClock(f.clock)

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-std012")
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       sessions,
		LibraryFacade:  libFacade,
		CatalogSvc:     catalogSvc,
		ToolStore:      f.unifiedStore.ToolStore(),
		ToolSvc:        f.toolSvc,
		ToolInputSvc:   inSvc,
		ToolOutputSvc:  outSvc,
		EligibilitySvc: eligSvc,
		DependencySvc:  depSvc,
		ToolCallSvc:    callSvc,
		SkillSvc:       f.skillSvc,
		// Deliberately leave SkillIOSvc nil to verify NewStudioHTTPHandler auto-wires it!
		CSRFSecret: csrfSecret,
		Now:        f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	get := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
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

	// 1. GET /studio/skills/{id} JSON + HTML hydrate io_contract & CAP-STD-012 section
	gJSON := get("/studio/skills/"+sk.ID+"?version=1.0.0", tokManage, "application/json")
	if gJSON.Code != http.StatusOK {
		t.Fatalf("GET skill JSON: %d %s", gJSON.Code, gJSON.Body.String())
	}
	var payload map[string]any
	_ = json.Unmarshal(gJSON.Body.Bytes(), &payload)
	csrfManage, _ := payload["csrf_token"].(string)
	if payload["io_contract"] == nil || payload["raw_secrets_allowed"] != false {
		t.Fatalf("GET skill JSON missing io_contract: %s", gJSON.Body.String())
	}

	gViewer := get("/studio/skills/"+sk.ID+"?version=1.0.0", tokViewer, "application/json")
	var vPayload map[string]any
	_ = json.Unmarshal(gViewer.Body.Bytes(), &vPayload)
	csrfViewer, _ := vPayload["csrf_token"].(string)

	// 2. All 5 REQ-PROD-006 execution verbs on /studio/skills/io/{verb} -> 400 execution-blocked!
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		rec := postJSON("/studio/skills/io/"+verb, tokManage, csrfManage, map[string]any{})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "execution-blocked") {
			t.Fatalf("verb %s expected 400 execution-blocked, got %d %s", verb, rec.Code, rec.Body.String())
		}
	}

	// 3. CSRF rejection on /studio/skills/io/update
	if rec := postJSON("/studio/skills/io/update", tokManage, "bad-csrf", map[string]any{"skill_id": sk.ID}); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for bad CSRF, got %d", rec.Code)
	}

	// 4. HTML PRG form POST /studio/skills/io/update adds first mapping, then second form POST preserves first mapping!
	form1 := url.Values{
		"_csrf":                              {csrfManage},
		"_ui_flow":                           {"prg"},
		"skill_id":                           {sk.ID},
		"expected_revision":                  {fmt.Sprintf("%d", sk.Revision)},
		"tool_map_0_tool_id":                 {"tool-enrich"},
		"tool_map_0_tool_version":            {"1.0.0"},
		"tool_map_0_target_parameter":        {"host_id"},
		"tool_map_0_source_kind":             {"skill-input"},
		"tool_map_0_skill_input_name":        {"host_id"},
		"tool_map_0_required":                {"true"},
		"out_map_0_skill_output_name":        {"summary"},
		"out_map_0_consumer_product":         {"investigate"},
		"out_map_0_consumer_field":           {"case_summary"},
		"out_map_0_source_tool_id":           {"tool-enrich"},
		"out_map_0_source_tool_version":      {"1.0.0"},
		"out_map_0_source_tool_output_field": {"enrichment_summary"},
		"out_map_0_required":                 {"true"},
		"reason":                             {"prg first mapping"},
	}
	rForm1 := postForm("/studio/skills/io/update", tokManage, form1)
	if rForm1.Code != http.StatusSeeOther || !strings.Contains(rForm1.Header().Get("Location"), "notice=skill-io-updated") {
		t.Fatalf("PRG form1 expected 303 skill-io-updated, got %d loc=%s body=%s", rForm1.Code, rForm1.Header().Get("Location"), rForm1.Body.String())
	}

	// GET HTML after first update MUST render hidden tool_map_0_* and out_map_0_* + add slots tool_map_1_* and out_map_1_*!
	gHTML := get("/studio/skills/"+sk.ID+"?version=1.0.0", tokManage, "text/html")
	htmlStr := gHTML.Body.String()
	if gHTML.Code != http.StatusOK || !strings.Contains(htmlStr, `data-capability="CAP-STD-012"`) ||
		!strings.Contains(htmlStr, `name="tool_map_0_tool_id" value="tool-enrich"`) ||
		!strings.Contains(htmlStr, `name="tool_map_1_tool_id"`) ||
		!strings.Contains(htmlStr, `name="out_map_0_consumer_field" value="case_summary"`) ||
		!strings.Contains(htmlStr, `name="out_map_1_consumer_field"`) {
		t.Fatalf("GET HTML missing CAP-STD-012 hidden preservation fields: %d %s", gHTML.Code, htmlStr)
	}

	// Second PRG submit preserves tool_map_0 and adds tool_map_1 (secret-ref)
	form2 := url.Values{
		"_csrf":                              {csrfManage},
		"_ui_flow":                           {"prg"},
		"skill_id":                           {sk.ID},
		"expected_revision":                  {fmt.Sprintf("%d", sk.Revision+1)},
		"tool_map_0_tool_id":                 {"tool-enrich"},
		"tool_map_0_tool_version":            {"1.0.0"},
		"tool_map_0_target_parameter":        {"host_id"},
		"tool_map_0_source_kind":             {"skill-input"},
		"tool_map_0_skill_input_name":        {"host_id"},
		"tool_map_0_required":                {"true"},
		"tool_map_1_tool_id":                 {"tool-enrich"},
		"tool_map_1_tool_version":            {"1.0.0"},
		"tool_map_1_target_parameter":        {"provider_token"},
		"tool_map_1_source_kind":             {"secret-ref"},
		"tool_map_1_secret_ref_id":           {"sec-ref-active"},
		"tool_map_1_secret_type":             {"api-key"},
		"tool_map_1_required":                {"true"},
		"out_map_0_skill_output_name":        {"summary"},
		"out_map_0_consumer_product":         {"investigate"},
		"out_map_0_consumer_field":           {"case_summary"},
		"out_map_0_source_tool_id":           {"tool-enrich"},
		"out_map_0_source_tool_version":      {"1.0.0"},
		"out_map_0_source_tool_output_field": {"enrichment_summary"},
		"out_map_0_required":                 {"true"},
		"reason":                             {"prg preserve + add secret ref"},
	}
	rForm2 := postForm("/studio/skills/io/update", tokManage, form2)
	if rForm2.Code != http.StatusSeeOther {
		t.Fatalf("PRG form2 expected 303, got %d %s", rForm2.Code, rForm2.Body.String())
	}

	// Reject raw literal_value on secret-ref tool_map form slot!
	formBadSec := url.Values{
		"_csrf":                       {csrfManage},
		"_ui_flow":                    {"prg"},
		"skill_id":                    {sk.ID},
		"expected_revision":           {fmt.Sprintf("%d", sk.Revision+2)},
		"tool_map_0_tool_id":          {"tool-enrich"},
		"tool_map_0_tool_version":     {"1.0.0"},
		"tool_map_0_target_parameter": {"provider_token"},
		"tool_map_0_source_kind":      {"secret-ref"},
		"tool_map_0_secret_ref_id":    {"sec-ref-active"},
		"tool_map_0_literal_value":    {"raw-secret-nope"},
		"reason":                      {"bad secret literal"},
	}
	if rec := postForm("/studio/skills/io/update", tokManage, formBadSec); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when secret-ref form slot includes literal_value, got %d", rec.Code)
	}

	// 5. Inspect, Validate (PRG & JSON), Suggest (PRG & JSON)
	rInsp := postJSON("/studio/skills/io/inspect", tokViewer, csrfViewer, map[string]any{"skill_id": sk.ID, "version": "1.0.0"})
	if rInsp.Code != http.StatusOK || !strings.Contains(rInsp.Body.String(), `"sec-ref-active"`) || !strings.Contains(rInsp.Body.String(), `"owner":"Settings"`) {
		t.Fatalf("POST /io/inspect unexpected: %d %s", rInsp.Code, rInsp.Body.String())
	}

	rVal := postJSON("/studio/skills/io/validate", tokViewer, csrfViewer, map[string]any{
		"skill_id":         sk.ID,
		"version":          "1.0.0",
		"consumer_product": "investigate",
		"bindings": []map[string]any{
			{"parameter_name": "host_id", "source_type": "literal", "value": "host-prod-9"},
			{"parameter_name": "api_credential", "source_type": "secret-ref", "secret_ref": map[string]any{"ref_id": "sec-ref-active", "owner": "Settings", "secret_type": "api-key"}},
		},
	})
	if rVal.Code != http.StatusOK || !strings.Contains(rVal.Body.String(), `"valid":true`) || !strings.Contains(rVal.Body.String(), `"state":"valid"`) {
		t.Fatalf("POST /io/validate expected valid=true, got %d %s", rVal.Code, rVal.Body.String())
	}

	rSugForm := postForm("/studio/skills/io/suggest", tokViewer, url.Values{
		"_csrf":            {csrfViewer},
		"_ui_flow":         {"prg"},
		"skill_id":         {sk.ID},
		"version":          {"1.0.0"},
		"consumer_product": {"investigate"},
		"available_fields": {"host_id,summary"},
	})
	if rSugForm.Code != http.StatusSeeOther || !strings.Contains(rSugForm.Header().Get("Location"), "notice=skill-io-suggested") {
		t.Fatalf("PRG /io/suggest expected 303 skill-io-suggested, got %d %s", rSugForm.Code, rSugForm.Body.String())
	}

	// 6. Exercise entity-ref, asset-ref, literal, out_map_* description/is_sensitive/functional_type form decoding,
	// HTML rendering of all mapping kinds + secret refs + issues, and HTTP error paths on /studio/skills/io/*!
	formAllKinds := url.Values{
		"_csrf":                              {csrfManage},
		"_ui_flow":                           {"prg"},
		"skill_id":                           {sk.ID},
		"expected_revision":                  {fmt.Sprintf("%d", sk.Revision+2)},
		"tool_map_0_tool_id":                 {"tool-enrich"},
		"tool_map_0_tool_version":            {"1.0.0"},
		"tool_map_0_target_parameter":        {"host_id"},
		"tool_map_0_source_kind":             {"skill-input"},
		"tool_map_0_skill_input_name":        {"host_id"},
		"tool_map_0_required":                {"true"},
		"tool_map_0_description":             {"host input map"},
		"tool_map_1_tool_id":                 {"tool-enrich"},
		"tool_map_1_tool_version":            {"1.0.0"},
		"tool_map_1_target_parameter":        {"provider_token"},
		"tool_map_1_source_kind":             {"secret-ref"},
		"tool_map_1_secret_ref_id":           {"sec-ref-active"},
		"tool_map_1_secret_type":             {"api-key"},
		"tool_map_1_required":                {"true"},
		"tool_map_2_tool_id":                 {"tool-enrich"},
		"tool_map_2_tool_version":            {"1.0.0"},
		"tool_map_2_target_parameter":        {"case_ref"},
		"tool_map_2_source_kind":             {"entity-ref"},
		"tool_map_2_entity_ref_id":           {"case-77"},
		"tool_map_2_entity_kind":             {"case"},
		"tool_map_2_required":                {"false"},
		"tool_map_3_tool_id":                 {"tool-enrich"},
		"tool_map_3_tool_version":            {"1.0.0"},
		"tool_map_3_target_parameter":        {"saved_query"},
		"tool_map_3_source_kind":             {"asset-ref"},
		"tool_map_3_query_asset_id":          {"qry-88"},
		"tool_map_3_required":                {"false"},
		"tool_map_4_tool_id":                 {"tool-enrich"},
		"tool_map_4_tool_version":            {"1.0.0"},
		"tool_map_4_target_parameter":        {"mode"},
		"tool_map_4_source_kind":             {"literal"},
		"tool_map_4_literal_value":           {"strict"},
		"tool_map_4_required":                {"false"},
		"tool_map_5_tool_id":                 {"tool-missing-for-issue"},
		"tool_map_5_tool_version":            {"1.0.0"},
		"tool_map_5_target_parameter":        {"x"},
		"tool_map_5_source_kind":             {"skill-input"},
		"tool_map_5_skill_input_name":        {"host_id"},
		"tool_map_5_required":                {"false"},
		"out_map_0_skill_output_name":        {"summary"},
		"out_map_0_consumer_product":         {"investigate"},
		"out_map_0_consumer_field":           {"case_summary"},
		"out_map_0_functional_type":          {"string"},
		"out_map_0_source_tool_id":           {"tool-enrich"},
		"out_map_0_source_tool_version":      {"1.0.0"},
		"out_map_0_source_tool_output_field": {"enrichment_summary"},
		"out_map_0_required":                 {"true"},
		"out_map_0_is_sensitive":             {"false"},
		"out_map_0_description":              {"summary output"},
		"reason":                             {"prg all mapping kinds + issues rendering"},
	}
	if rec := postForm("/studio/skills/io/update", tokManage, formAllKinds); rec.Code != http.StatusSeeOther {
		t.Fatalf("PRG formAllKinds expected 303, got %d %s", rec.Code, rec.Body.String())
	}
	gHTMLAll := get("/studio/skills/"+sk.ID+"?version=1.0.0", tokManage, "text/html")
	bodyAll := gHTMLAll.Body.String()
	if gHTMLAll.Code != http.StatusOK || !strings.Contains(bodyAll, `data-io-issues="true"`) ||
		!strings.Contains(bodyAll, `entity:case-77`) || !strings.Contains(bodyAll, `asset:qry-88`) ||
		!strings.Contains(bodyAll, `Settings:sec-ref-active (***)`) || !strings.Contains(bodyAll, `name="tool_map_4_literal_value" value="strict"`) {
		t.Fatalf("GET HTML after all-kinds update missing expected sections: %d %s", gHTMLAll.Code, bodyAll)
	}

	// Bad form slots & error paths on /studio/skills/io/*
	for _, badVals := range []url.Values{
		{"_csrf": {csrfManage}, "tool_map_0_unknown_field": {"x"}},
		{"_csrf": {csrfManage}, "tool_map_bad_tool_id": {"x"}},
		{"_csrf": {csrfManage}, "tool_map_0_required": {"notabool"}},
		{"_csrf": {csrfManage}, "tool_map_0_tool_id": {"t"}, "tool_map_0_source_kind": {"entity-ref"}},
		{"_csrf": {csrfManage}, "tool_map_0_tool_id": {"t"}, "tool_map_0_source_kind": {"asset-ref"}},
		{"_csrf": {csrfManage}, "out_map_0_unknown_field": {"x"}},
		{"_csrf": {csrfManage}, "out_map_bad_consumer_field": {"x"}},
		{"_csrf": {csrfManage}, "out_map_0_required": {"notabool"}},
		{"_csrf": {csrfManage}, "out_map_0_is_sensitive": {"notabool"}},
	} {
		if rec := postForm("/studio/skills/io/update", tokManage, badVals); rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for malformed form %v, got %d", badVals, rec.Code)
		}
	}
	for _, ep := range []string{"/studio/skills/io/inspect", "/studio/skills/io/validate", "/studio/skills/io/suggest", "/studio/skills/io/update"} {
		if rec := postJSON(ep, tokManage, csrfManage, map[string]any{"skill_id": sk.ID, "environment_id": "env-unauthorized"}); rec.Code != http.StatusForbidden {
			t.Fatalf("%s cross-env expected 403, got %d %s", ep, rec.Code, rec.Body.String())
		}
		if rec := postJSON(ep, tokManage, csrfManage, map[string]any{"skill_id": "nonexistent-skill-io"}); rec.Code != http.StatusNotFound && rec.Code != http.StatusBadRequest {
			t.Fatalf("%s nonexistent skill expected 404/400, got %d %s", ep, rec.Code, rec.Body.String())
		}
	}

	// 7. Offline mode: Class 1 inspect/validate/suggest STILL ALLOWED, Class 2 update BLOCKED with 409!
	sessions.SetOffline(f.authManage.PrincipalID, f.authManage.TenantID, true)
	if rec := postJSON("/studio/skills/io/validate", tokManage, csrfManage, map[string]any{"skill_id": sk.ID}); rec.Code != http.StatusOK {
		t.Fatalf("offline Class 1 /io/validate should stay allowed, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/studio/skills/io/update", tokManage, csrfManage, map[string]any{"skill_id": sk.ID, "expected_revision": sk.Revision + 3, "reason": "offline blocked"}); rec.Code != http.StatusConflict {
		t.Fatalf("offline Class 2 /io/update expected 409, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestCAPSTD012_EdgeCasesOutputFallbackAndBoundedAudit(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")

	// Seed a tool WITHOUT a separate ToolOutputContract entry to exercise ToolDefinition.OutputParameters fallback!
	tdFallback := &ToolDefinition{
		ID: "tool-out-fallback", TenantID: "tenant-io", EnvironmentID: "env-prod",
		Name: "Fallback Tool", DisplayName: "Fallback Tool", Purpose: "Output fallback test",
		ExecutionNature: ExecutionNatureDeterministic, FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "tool-out-fallback@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Owner:   Owner{OwnerID: "owner-sec", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		Parameters: []Parameter{
			{Name: "target_host", Type: "string", Required: true},
			{Name: "unused_req", Type: "string", Required: true},
		},
		OutputParameters: []Parameter{
			{Name: "verdict_text", Type: "string", Required: true},
		},
		CreatedAt: f.now, UpdatedAt: f.now,
	}
	if err := f.unifiedStore.ToolStore().Create(ctx, tdFallback); err != nil {
		t.Fatalf("create fallback tool: %v", err)
	}

	sk := f.createSkill(t, "skill-fallback-edge",
		[]Parameter{{Name: "target_host", Type: "string", Required: true}},
		[]Parameter{{Name: "verdict_text", Type: "string", Required: true}},
	)
	// Map target_host ONLY (leaving unused_req unmapped!) + map output via fallback ToolDefinition.OutputParameters!
	u, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-out-fallback", ToolVersion: "1.0.0", TargetParameter: "target_host", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "target_host", Required: true},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "verdict_text", ConsumerProduct: "investigate", ConsumerField: "note_text", SourceToolID: "tool-out-fallback", SourceToolVersion: "1.0.0", SourceToolOutputField: "verdict_text", Required: true},
		},
		Reason: "exercise unmapped required tool param and output fallback",
	})
	if errEnv != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft fallback: %v", errEnv)
	}
	if u.Contract.State != SkillIOStateMissingInput {
		t.Fatalf("expected missing-input for unmapped required tool parameter unused_req, got %s issues=%+v", u.Contract.State, u.Contract.Issues)
	}

	// Verify state helper IsValid and mapping source kind IsValid
	if !SkillIOStateUnvalidated.IsValid() || !SkillIOStateIncompatibleOutput.IsValid() || SkillIOState("bogus").IsValid() {
		t.Fatal("SkillIOState.IsValid failed")
	}
	if !SkillIOMappingSourceSkillInput.IsValid() || SkillIOMappingSourceKind("bogus").IsValid() {
		t.Fatal("SkillIOMappingSourceKind.IsValid failed")
	}

	// Exercise bounded volatile audit ring eviction (cap maxInMemorySkillIOAudit = 2048)
	for i := 0; i < maxInMemorySkillIOAudit+5; i++ {
		f.ioSvc.appendAudit(SkillIOAuditRecord{
			EventID: fmt.Sprintf("ev-%d", i), Action: "inspect-skill-io", TenantID: "tenant-io",
			EnvironmentID: "env-prod", SkillID: sk.ID, SkillVersion: "1.0.0",
			ActorPrincipalID: "viewer-io", Reason: "ring test", Timestamp: f.now,
		})
	}
	f.ioSvc.mu.RLock()
	ringLen := len(f.ioSvc.audit)
	f.ioSvc.mu.RUnlock()
	if ringLen != maxInMemorySkillIOAudit {
		t.Fatalf("expected bounded audit ring len=%d, got %d", maxInMemorySkillIOAudit, ringLen)
	}
}

func TestCAPSTD012_MappingValidationAndHTTPExhaustiveCoverage(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := attachVerifiedStudioConsumerContext(context.Background(), f.authManage, "env-prod")
	ctxRead := attachVerifiedStudioConsumerContext(context.Background(), f.authReadOnly, "env-prod")
	ctxMulti := attachVerifiedStudioConsumerContext(context.Background(), f.authMultiEnv, "env-prod")

	// Seed a tool with NO ToolOutputContract in env-staging to test ToolDefinition output fallback cross-env & restricted paths.
	if err := f.unifiedStore.ToolStore().Create(ctx, &ToolDefinition{
		ID: "tool-staging-out-fb", TenantID: "tenant-io", EnvironmentID: "env-staging",
		Name: "Staging FB", DisplayName: "Staging FB", Purpose: "Cross-env output fallback",
		ExecutionNature: ExecutionNatureDeterministic, FunctionalState: ToolStateAvailableReference,
		Version:          VersionInfo{VersionID: "tool-staging-out-fb@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Owner:            Owner{OwnerID: "owner-sec", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		OutputParameters: []Parameter{{Name: "out_text", Type: "string", Required: true}},
		CreatedAt:        f.now, UpdatedAt: f.now,
	}); err != nil {
		t.Fatalf("seed tool-staging-out-fb: %v", err)
	}

	sk := f.createSkill(t, "skill-exhaustive-io",
		[]Parameter{
			{Name: "host_id", Type: "string", Required: true},
			{Name: "flag_opt", Type: "boolean", Required: false},
			{Name: "secret_in", Type: "secret-ref", Required: false},
			{Name: "enum_in", Type: "enum", Required: false},
		},
		[]Parameter{
			{Name: "summary", Type: "string", Required: true},
			{Name: "bool_out", Type: "boolean", Required: false},
		},
	)

	// 1. Exercise all ToolInputMappings error branches in evaluateMappingsAndOutputs
	uBadMaps, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-missing", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "no_such_param", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "host_id"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "undeclared_in"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "max_events", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "flag_opt"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "secret_in"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "case_ref", SourceKind: SkillIOMappingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "qa-1", TenantID: "tenant-io", EnvironmentID: "env-prod"}},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "saved_query", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "ent-1", Kind: "case", TenantID: "tenant-io", EnvironmentID: "env-prod"}},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "undeclared_out", ConsumerProduct: "investigate", ConsumerField: "f1"},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f2", SourceToolID: "tool-missing", SourceToolVersion: "1.0.0", SourceToolOutputField: "x"},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f3", SourceToolID: "tool-enrich", SourceToolVersion: "1.0.0", SourceToolOutputField: "no_such_field"},
			{SkillOutputName: "bool_out", ConsumerProduct: "investigate", ConsumerField: "f4", SourceToolID: "tool-enrich", SourceToolVersion: "1.0.0", SourceToolOutputField: "risk_score"},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f5", SourceToolID: "tool-staging-only", SourceToolVersion: "1.0.0", SourceToolOutputField: "enrichment_summary"},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f6", SourceToolID: "tool-staging-out-fb", SourceToolVersion: "1.0.0", SourceToolOutputField: "out_text"},
		},
		Reason: "exercise error mapping branches",
	})
	if errEnv != nil {
		t.Fatalf("uBadMaps: %v", errEnv)
	}
	if uBadMaps.Contract.State != SkillIOStateRestrictedInput || len(uBadMaps.Contract.Issues) < 10 {
		t.Fatalf("expected restricted-input with >=10 issues, got state=%s issues=%d", uBadMaps.Contract.State, len(uBadMaps.Contract.Issues))
	}

	// Inspect with multi-env caller to hit cross-env dependencyEnvCompatible branches on both ToolOutputContract and ToolDefinition fallback!
	vMulti, errEnv := f.ioSvc.InspectSkillIOContract(ctxMulti, f.authMultiEnv, InspectSkillIOContractRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
	})
	if errEnv != nil || vMulti.State != SkillIOStateRestrictedInput {
		t.Fatalf("multi-env inspect expected restricted-input, got %+v err=%v", vMulti, errEnv)
	}

	// 2. Exercise secret-ref mapped to non-secret Tool param, literal type failure, and failed mapped secret_in propagation
	uBad2, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: uBadMaps.Skill.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "host_id", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-active", "tenant-io", "env-prod", "api-key")},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "max_events", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "not-a-number"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "secret_in", Required: true},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "enum_in"},
		},
		ClearConsumerOutputMappings: true,
		Reason:                      "exercise literal fail and secret propagation",
	})
	if errEnv != nil {
		t.Fatalf("uBad2: %v", errEnv)
	}
	resBad2, errEnv := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "", SourceType: BindingSourceLiteral, Value: "x"},
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "h1"},
			{ParameterName: "host_id", SourceType: BindingSourceLiteral, Value: "h2"},
			{ParameterName: "secret_in", SourceType: BindingSourceSecretRef, SecretRef: NewSecretReference("sec-ref-revoked", "tenant-io", "env-prod", "api-key")},
			{ParameterName: "enum_in", SourceType: BindingSourceLiteral, Value: "fast"},
		},
	})
	if errEnv != nil || resBad2.Valid || resBad2.State != SkillIOStateRestrictedInput {
		t.Fatalf("expected restricted-input on resBad2, got %+v err=%v", resBad2, errEnv)
	}

	// 3. Exercise UpdateSkillIOMappingsDraft validation errors (input_schema, output_schema, duplicates, bad kinds, bad refs, bad corrID)
	badUpdates := []UpdateSkillIOMappingsDraftRequest{
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, CorrelationID: "bad\nid", Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, Reason: ""},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, Reason: "Bearer raw-secret-token-001"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, InputSchema: []Parameter{{Name: "", Type: "string"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, OutputSchema: []Parameter{{Name: "", Type: "string"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "*", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "a"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "latest", TargetParameter: "p", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "a"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "a"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "p", SourceKind: SkillIOMappingSourceKind("bogus")}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "a"},
			{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "b"},
		}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: ""}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "provider_token", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "s1", Owner: "Foreign"}}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "case_ref", SourceKind: SkillIOMappingSourceEntityRef}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "saved_query", SourceKind: SkillIOMappingSourceAssetRef}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ToolInputMappings: []SkillToolInputMapping{{ToolID: "tool-enrich", ToolVersion: "1.0.0", TargetParameter: "mode", SourceKind: SkillIOMappingSourceLiteral}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f", AutoPromoted: true}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{{SkillOutputName: "", ConsumerProduct: "investigate", ConsumerField: "f"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f", FunctionalType: "not-a-type"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f", SourceToolID: "tool-enrich", SourceToolVersion: "latest", SourceToolOutputField: "x"}}, Reason: "r"},
		{TenantRef: "tenant-io", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision, ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f"},
			{SkillOutputName: "summary", ConsumerProduct: "investigate", ConsumerField: "f"},
		}, Reason: "r"},
	}
	for i, req := range badUpdates {
		if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, req); e == nil {
			t.Fatalf("badUpdate[%d] unexpectedly succeeded", i)
		}
	}

	// Valid InputSchema + OutputSchema update + MarshalJSON of SuggestSkillIOMappings + ListIOAudit across all skills
	uSchemas, errEnv := f.ioSvc.UpdateSkillIOMappingsDraft(ctx, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: uBad2.Skill.Revision,
		InputSchema:  []Parameter{{Name: "host_id", Type: "string", Required: true}},
		OutputSchema: []Parameter{{Name: "summary", Type: "string", Required: true}},
		Reason:       "update schemas cleanly",
	})
	if errEnv != nil || len(uSchemas.Skill.InputSchema) != 1 {
		t.Fatalf("uSchemas failed: %v", errEnv)
	}

	sugRes, errEnv := f.ioSvc.SuggestSkillIOMappings(ctxRead, f.authReadOnly, SuggestSkillIOMappingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID,
		ConsumerProduct: "investigate", AvailableFields: []string{"host_id", "summary"},
	})
	if errEnv != nil {
		t.Fatalf("SuggestSkillIOMappings: %v", errEnv)
	}
	rawSug, mErr := json.Marshal(sugRes)
	if mErr != nil || !strings.Contains(string(rawSug), `"deterministic_only":true`) || !strings.Contains(string(rawSug), `"ai_used":false`) {
		t.Fatalf("SuggestSkillIOMappings MarshalJSON unexpected: %s err=%v", string(rawSug), mErr)
	}

	// Reject raw secrets in SuggestSkillIOMappings available_fields & ValidateSkillIOBindings consumer_product
	if _, e := f.ioSvc.SuggestSkillIOMappings(ctxRead, f.authReadOnly, SuggestSkillIOMappingsRequest{
		TenantRef: "tenant-io", SkillID: sk.ID, AvailableFields: []string{"Bearer raw-secret-token-0001"},
	}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 for raw secret in available_fields, got %v", e)
	}
	if _, e := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", SkillID: sk.ID, ConsumerProduct: "bad\nprod",
	}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 for control rune in consumer_product, got %v", e)
	}

	// ListIOAudit with empty skillID (all tenant skills) & without SkillRead permission -> 403
	allAudits, errEnv := f.ioSvc.ListIOAudit(ctxRead, f.authReadOnly, "tenant-io", "")
	if errEnv != nil || len(allAudits) == 0 {
		t.Fatalf("ListIOAudit(all) expected non-empty, got %d err=%v", len(allAudits), errEnv)
	}
	if _, e := f.ioSvc.ListIOAudit(ctxRead, f.authNoSkill, "tenant-io", ""); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("ListIOAudit without SkillRead expected 403, got %v", e)
	}

	// Test verifySecretRefLive defensive branches directly (nil secret, wrong owner, cross-tenant, cross-env)
	if _, iss := f.ioSvc.verifySecretRefLive(ctxRead, f.authReadOnly, "tenant-io", "env-prod", "p", "t", nil, nil); iss == nil {
		t.Fatal("nil secret must fail")
	}
	if _, iss := f.ioSvc.verifySecretRefLive(ctxRead, f.authReadOnly, "tenant-io", "env-prod", "p", "t", &SecretReference{RefID: "r1", Owner: "Foreign"}, nil); iss == nil {
		t.Fatal("foreign owner must fail")
	}
	if _, iss := f.ioSvc.verifySecretRefLive(ctxRead, f.authReadOnly, "tenant-io", "env-prod", "p", "t", &SecretReference{RefID: "r1", Owner: "Settings", TenantID: "tenant-other"}, nil); iss == nil {
		t.Fatal("cross-tenant secret must fail")
	}
	if _, iss := f.ioSvc.verifySecretRefLive(ctxRead, f.authReadOnly, "tenant-io", "env-prod", "p", "t", &SecretReference{RefID: "r1", Owner: "Settings", TenantID: "tenant-io", EnvironmentID: "env-staging"}, nil); iss == nil {
		t.Fatal("cross-env secret must fail")
	}

	// Test non-versioned ToolStore / ToolOutputContractStore fallback paths & default clock
	defaultSvc := NewSkillIOService(f.skillStore, nil, nil, nil)
	_ = defaultSvc.nowUTC()
	if _, err := defaultSvc.lookupPinnedTool(ctx, "tenant-io", "tool-enrich", "1.0.0"); err == nil {
		t.Fatal("nil toolStore expected error")
	}
	if _, err := defaultSvc.lookupPinnedToolOutputContract(ctx, "tenant-io", "tool-enrich", "1.0.0"); err == nil {
		t.Fatal("nil outputContracts expected error")
	}
	// Test ioTypesCompatible additional branches
	if !ioTypesCompatible(FunctionalTypeInteger, FunctionalTypeNumber) || !ioTypesCompatible(FunctionalTypeEnum, FunctionalTypeString) ||
		ioTypesCompatible(FunctionalTypeSecretRef, FunctionalTypeString) || ioTypesCompatible(FunctionalTypeEntityRef, FunctionalTypeString) {
		t.Fatal("ioTypesCompatible invariants failed")
	}
	// Test sanitize helpers on nil pointers
	sanitizeSkillToolInputMapping(nil)
	sanitizeSkillConsumerOutputMapping(nil)
}
