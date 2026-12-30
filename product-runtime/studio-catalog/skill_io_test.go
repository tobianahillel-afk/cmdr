package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	if rSugForm.Code != http.StatusOK || !strings.Contains(rSugForm.Body.String(), `data-io-suggestions="true"`) ||
		!strings.Contains(rSugForm.Body.String(), `skill.input:host_id`) || !strings.Contains(rSugForm.Body.String(), `data-auto-applied="false"`) {
		t.Fatalf("HTML /io/suggest expected 200 with deterministic suggestions table, got %d %s", rSugForm.Code, rSugForm.Body.String())
	}

	// Browser HTML /io/validate MUST render request-specific validation failures (missing-input, issues, state) directly without redirecting away!
	rValFormFail := postForm("/studio/skills/io/validate", tokViewer, url.Values{
		"_csrf":            {csrfViewer},
		"_ui_flow":         {"prg"},
		"skill_id":         {sk.ID},
		"version":          {"1.0.0"},
		"consumer_product": {"investigate"},
	})
	if rValFormFail.Code != http.StatusOK || !strings.Contains(rValFormFail.Body.String(), `data-io-validation-result="true"`) ||
		!strings.Contains(rValFormFail.Body.String(), `data-io-valid="false"`) ||
		!strings.Contains(rValFormFail.Body.String(), `data-io-missing-inputs="true"`) ||
		!strings.Contains(rValFormFail.Body.String(), `data-io-issues="true"`) ||
		!strings.Contains(rValFormFail.Body.String(), `host_id`) {
		t.Fatalf("HTML /io/validate failure expected 200 with explicit missing-input issues, got %d %s", rValFormFail.Code, rValFormFail.Body.String())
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

func TestCAPSTD012_L2AdversarialRemediations(t *testing.T) {
	f := newCAPSTD012Fixture(t)
	ctx := context.Background()
	ctxManage := attachVerifiedStudioConsumerContext(ctx, f.authManage, "env-prod")
	ctxRead := attachVerifiedStudioConsumerContext(ctx, f.authReadOnly, "env-prod")

	// Seed a constrained Tool with non-heuristic sensitive/secret parameters, required-with-default,
	// AllowedValues/constraints, and EntityScope so every P0/P1/P2/P3 vector is exercised live.
	constrainedTool := &ToolDefinition{
		ID: "tool-strict-io", Name: "strict-io", DisplayName: "Strict IO Tool",
		Purpose:  "Constrained Tool for CAP-STD-012 L2 adversarial regression tests",
		TenantID: "tenant-io", EnvironmentID: "env-prod",
		ExecutionNature: ExecutionNatureDeterministic, FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "tool-strict-io@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Owner:   Owner{OwnerID: "designer-io", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		InputContract: &ToolInputContract{
			ToolID: "tool-strict-io", ToolVersion: "1.0.0",
			TenantID: "tenant-io", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{
				{
					Name: "mode_choice", FunctionalType: FunctionalTypeString, Required: true,
					AllowedValues: []any{"fast", "deep"},
					Constraints:   &InputConstraint{MinLength: intPtrIO(4), MaxLength: intPtrIO(8)},
				},
				{
					Name: "auth_header", FunctionalType: FunctionalTypeSecretRef, Required: true,
					IsSensitive: true,
					SecretRefPolicy: &SecretRefPolicy{
						AllowPlaintext: false, RequiredScope: "studio", AllowedSecretTypes: []string{"api-key"},
					},
				},
				{
					Name: "vault_material", FunctionalType: FunctionalTypeString, Required: false,
					IsSensitive: true,
				},
				{
					Name: "req_with_default", FunctionalType: FunctionalTypeString, Required: true,
					DefaultValue: "should-never-be-invented",
				},
				{
					Name: "target_entity", FunctionalType: FunctionalTypeEntityRef, Required: false,
					EntityScope: &EntityScope{
						TargetKind: "host", ExpectedTenant: "tenant-io", ExpectedEnvironment: "env-prod",
					},
				},
				{
					Name: "target_query", FunctionalType: FunctionalTypeQueryAssetRef, Required: false,
					EntityScope: &EntityScope{
						ExpectedTenant: "tenant-io", ExpectedEnvironment: "env-prod",
					},
				},
				{
					Name: "max_hits", FunctionalType: FunctionalTypeInteger, Required: false,
				},
			},
		},
		OutputParameters: []Parameter{{Name: "result_text", Type: "string", Required: true}},
		CreatedAt:        f.now, UpdatedAt: f.now,
	}
	if err := f.unifiedStore.ToolStore().Create(ctx, constrainedTool); err != nil {
		t.Fatalf("seed constrainedTool: %v", err)
	}

	// Create a draft Skill wired to tool-strict-io.
	sk, errEnv := f.skillSvc.CreateDraftSkill(ctx, f.authManage, CreateDraftSkillRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", ID: "skill-strict-io",
		Name: "strict-io-skill", DisplayName: "Strict IO Skill",
		Purpose: "Adversarial regression coverage", BehaviorSummary: "Deterministic validation",
		Owner: Owner{OwnerID: "designer-io", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		InputSchema: []Parameter{
			{Name: "mode_choice", Type: "string", Required: true},
			{Name: "auth_header", Type: "secret-ref", Required: true},
			{Name: "opt_for_req", Type: "string", Required: false},
			{Name: "raw_string_to_secret", Type: "string", Required: false},
		},
		OutputSchema: []Parameter{{Name: "result_text", Type: "string", Required: true}},
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-strict-io", PinnedVersion: "1.0.0", Required: true},
		},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic mapping",
		},
		IntendedConsumers: []string{"investigate"},
		SemVer:            "1.0.0",
		Reason:            "seed strict skill",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}

	// P0-1: Raw secret detection MUST NOT be bypassed when binding.SourceType is omitted ("") or non-"literal" ("context").
	for _, srcType := range []BindingSourceType{"", BindingSourceType("context")} {
		p0Res, p0Err := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
			TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
			Bindings: []InputBinding{
				{ParameterName: "mode_choice", SourceType: srcType, Value: "Bearer super-secret-fixture-value-0001"},
				{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
					RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
				}},
			},
		})
		if p0Err != nil {
			t.Fatalf("P0-1 (%q) ValidateSkillIOBindings unexpected error: %v", srcType, p0Err)
		}
		if p0Res.Valid || p0Res.State != SkillIOStateRestrictedInput {
			t.Fatalf("P0-1 (%q): expected invalid restricted-input, got valid=%t state=%s", srcType, p0Res.Valid, p0Res.State)
		}
		rawP0, _ := json.Marshal(p0Res)
		if strings.Contains(string(rawP0), "super-secret-fixture-value-0001") {
			t.Fatalf("P0-1 (%q): raw secret echoed in ValidateSkillIOBindings response: %s", srcType, string(rawP0))
		}
	}

	// P0-1 + reference payload secret scan: raw secret placed inside an entity/asset ref or invalid source_type on string param.
	refSecRes, refSecErr := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "mode_choice", SourceType: BindingSourceEntityRef, EntityRef: &EntityReference{RefID: "Bearer ref-secret-leak-9999", Kind: "host"}},
			{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
		},
	})
	if refSecErr != nil || refSecRes.Valid || refSecRes.State != SkillIOStateRestrictedInput {
		t.Fatalf("P0-1 ref secret: expected restricted-input, got res=%+v err=%v", refSecRes, refSecErr)
	}
	if raw, _ := json.Marshal(refSecRes); strings.Contains(string(raw), "ref-secret-leak-9999") {
		t.Fatalf("P0-1 ref secret echoed: %s", string(raw))
	}

	// P1-1 Vector A: UpdateSkillIOMappingsDraft MUST reject literal mapping targeting non-heuristic
	// sensitive or secret-ref Tool parameters ("auth_header" / "vault_material") BEFORE persisting!
	for _, sensitiveTarget := range []string{"auth_header", "vault_material"} {
		_, p1aErr := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
			TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
			ToolInputMappings: []SkillToolInputMapping{{
				ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: sensitiveTarget,
				SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "raw-hmac-value-987654321",
			}},
			Reason: "attempt plaintext literal into non-heuristic sensitive tool param",
		})
		if p1aErr == nil || p1aErr.HTTPStatus != 400 || p1aErr.Code != ErrorCodeRestrictedInput {
			t.Fatalf("P1-1A (%s): expected 400 restricted-input, got %v", sensitiveTarget, p1aErr)
		}
	}
	// Verify disk persistence remained untouched (no raw-hmac-value-987654321 stored)
	diskBytes, rErr := os.ReadFile(filepath.Join(f.dir, "skills.json"))
	if rErr != nil || strings.Contains(string(diskBytes), "raw-hmac-value-987654321") {
		t.Fatalf("P1-1A: raw secret persisted to skills.json! err=%v", rErr)
	}

	// P2-3 Part 1: Reject extraneous LiteralValue on skill-input/entity-ref/asset-ref AND control/secret in SecretType/EntityRef.Kind.
	badMappings := []SkillToolInputMapping{
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", LiteralValue: "extra-lit"},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", LiteralValue: "Bearer extra-sec-12345"},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_entity", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "ent-1", Kind: "host"}, LiteralValue: "extra"},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_entity", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "ent-1", Kind: "host\nbad"}},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_entity", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{RefID: "ent-1", Kind: "Bearer leak-in-kind-9999"}},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_query", SourceKind: SkillIOMappingSourceAssetRef, QueryAssetRef: &QueryAssetReference{AssetID: "qa-1"}, LiteralValue: "extra"},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-ref-active", Owner: "Settings", SecretType: "api\nkey"}},
		{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{RefID: "sec-ref-active", Owner: "Settings", SecretType: "Bearer leak-in-sectype-9999"}},
	}
	for idx, bm := range badMappings {
		if _, bErr := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
			TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
			ToolInputMappings: []SkillToolInputMapping{bm}, Reason: "bad mapping test",
		}); bErr == nil || bErr.HTTPStatus != 400 {
			t.Fatalf("P2-3 badMapping[%d]: expected 400, got %v", idx, bErr)
		}
	}

	// P1-1 Vector B: Skill input misdeclared as "string" mapped into Tool's "vault_material" (IsSensitive: true)
	// AND "auth_header" (secret-ref): ValidateSkillIOBindings MUST mask raw_string_to_secret to "***" in ValidatedBindings & MaskedParameters!
	up1, up1Err := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "raw_string_to_secret", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "req_with_default", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "opt_for_req", Required: false},
		},
		Reason: "wire misdeclared string->secret-ref and omitted optional->required-with-default",
	})
	if up1Err != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft up1: %v", up1Err)
	}
	sk = up1.Skill

	p1bRes, p1bErr := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "mode_choice", SourceType: BindingSourceLiteral, Value: "fast"},
			{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
			{ParameterName: "raw_string_to_secret", SourceType: BindingSourceLiteral, Value: "opaque-unstructured-sensitive-9988"},
		},
	})
	if p1bErr != nil {
		t.Fatalf("P1-1B ValidateSkillIOBindings: %v", p1bErr)
	}
	if p1bRes.Valid || p1bRes.State != SkillIOStateRestrictedInput {
		t.Fatalf("P1-1B: expected invalid restricted-input, got valid=%t state=%s", p1bRes.Valid, p1bRes.State)
	}
	rawP1B, _ := json.Marshal(p1bRes)
	if strings.Contains(string(rawP1B), "opaque-unstructured-sensitive-9988") {
		t.Fatalf("P1-1B: plaintext value mapped to secret-ref tool parameter echoed in response: %s", string(rawP1B))
	}
	foundMasked := false
	for _, mp := range p1bRes.MaskedParameters {
		if mp == "raw_string_to_secret" {
			foundMasked = true
		}
	}
	if !foundMasked {
		t.Fatalf("P1-1B: expected raw_string_to_secret in MaskedParameters, got %v", p1bRes.MaskedParameters)
	}

	// P1-2: Required Tool parameter with non-nil DefaultValue ("req_with_default") MUST fail with missing-input
	// both when mapped from an omitted optional Skill input AND when completely unmapped!
	foundMissingDefault := false
	for _, iss := range p1bRes.Issues {
		if iss.State == SkillIOStateMissingInput && iss.Field == "opt_for_req" {
			foundMissingDefault = true
		}
	}
	if !foundMissingDefault {
		t.Fatalf("P1-2 (mapped omitted optional -> required Tool param with DefaultValue): expected missing-input issue, got %+v", p1bRes.Issues)
	}

	// Now wire valid auth_header & mode_choice, but leave req_with_default COMPLETELY UNMAPPED -> MUST fail missing-input!
	up2, up2Err := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "auth_header", Required: true},
		},
		Reason: "unmapped required-with-default test",
	})
	if up2Err != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft up2: %v", up2Err)
	}
	sk = up2.Skill
	p12Res, p12Err := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "mode_choice", SourceType: BindingSourceLiteral, Value: "fast"},
			{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
		},
	})
	if p12Err != nil || p12Res.Valid || p12Res.State != SkillIOStateMissingInput {
		t.Fatalf("P1-2 (unmapped required Tool param with DefaultValue): expected missing-input, got valid=%t state=%s err=%v", p12Res.Valid, p12Res.State, p12Err)
	}

	// P2-1: Enforce target Tool AllowedValues/Constraints on SkillInput mapping, EntityScope on entity-ref & asset-ref, and direct SecretRef.IsStale!
	up3, up3Err := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod", IsStale: true,
			}, Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "req_with_default", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "explicit-val", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_entity", SourceKind: SkillIOMappingSourceEntityRef, EntityRef: &EntityReference{
				RefID: "ent-bad-kind", Kind: "user", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "target_query", SourceKind: SkillIOMappingSourceAssetRef, QueryAssetRef: &QueryAssetReference{
				AssetID: "qa-missing-scope", // missing ExpectedTenant / ExpectedEnvironment
			}},
		},
		Reason: "exercise P2-1 constraints, EntityScope, and IsStale",
	})
	if up3Err != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft up3: %v", up3Err)
	}
	sk = up3.Skill

	// Supply disallowed AllowedValues ("turbo") on clean single binding + check stale secret-ref, bad entity kind, bad asset scope!
	p21Res, p21Err := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "mode_choice", SourceType: BindingSourceLiteral, Value: "turbo"},
			{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
		},
	})
	if p21Err != nil || p21Res.Valid || p21Res.State != SkillIOStateRestrictedInput {
		t.Fatalf("P2-1: expected restricted-input, got res=%+v err=%v", p21Res, p21Err)
	}
	var sawStale, sawBadAllowed, sawBadKind, sawBadAssetScope bool
	for _, iss := range p21Res.Issues {
		if iss.Code == string(ErrorCodeStaleReference) {
			sawStale = true
		}
		if iss.Field == "mode_choice" && iss.MappingRef == "tool:tool-strict-io@1.0.0.mode_choice" {
			sawBadAllowed = true
		}
		if iss.MappingRef == "tool:tool-strict-io@1.0.0.target_entity" && iss.State == SkillIOStateInvalid {
			sawBadKind = true
		}
		if iss.MappingRef == "tool:tool-strict-io@1.0.0.target_query" && iss.Code == string(ErrorCodeCrossScopeBlocked) {
			sawBadAssetScope = true
		}
	}
	if !sawStale || !sawBadAllowed || !sawBadKind || !sawBadAssetScope {
		t.Fatalf("P2-1 missing expected issues: stale=%t allowed=%t kind=%t assetScope=%t issues=%+v", sawStale, sawBadAllowed, sawBadKind, sawBadAssetScope, p21Res.Issues)
	}

	// P2-3 Part 2: duplicate, unknown, and blank bindings MUST emit exactly 1 issue each (zero duplicates from DeterministicValidateInputBindings)
	p23Res, p23Err := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, Version: "1.0.0",
		Bindings: []InputBinding{
			{ParameterName: "mode_choice", SourceType: BindingSourceLiteral, Value: "fast"},
			{ParameterName: "mode_choice", SourceType: BindingSourceLiteral, Value: "deep"}, // duplicate
			{ParameterName: "ghost_param", SourceType: BindingSourceLiteral, Value: "x"},    // unknown
			{ParameterName: "", SourceType: BindingSourceLiteral, Value: "y"},               // blank
			{ParameterName: "auth_header", SourceType: BindingSourceSecretRef, SecretRef: &SecretReference{
				RefID: "sec-ref-active", Owner: "Settings", SecretType: "api-key", TenantID: "tenant-io", EnvironmentID: "env-prod",
			}},
		},
	})
	if p23Err != nil || p23Res.Valid {
		t.Fatalf("P2-3: expected invalid result, got res=%+v err=%v", p23Res, p23Err)
	}
	dupCount, unknownCount, blankCount := 0, 0, 0
	for _, iss := range p23Res.Issues {
		if iss.Code == "duplicate-input-binding" {
			dupCount++
		}
		if iss.Code == "unknown-skill-input" {
			unknownCount++
		}
		if iss.Code == "invalid-binding-name" {
			blankCount++
		}
	}
	if dupCount != 1 || unknownCount != 1 || blankCount != 1 {
		t.Fatalf("P2-3: expected exactly 1 issue each for dup/unknown/blank, got dup=%d unknown=%d blank=%d issues=%+v", dupCount, unknownCount, blankCount, p23Res.Issues)
	}

	// P2-2: HTML form round-trip MUST preserve typed non-string LiteralValue (integer max_hits=42),
	// preserve IsSensitive on preserved tool_map_* & out_map_*, and expose secret_type / entity_ref_id / entity_kind / query_asset_id inputs!
	up4, up4Err := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "mode_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "mode_choice", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "auth_header", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "auth_header", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "req_with_default", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: "explicit-ok", Required: true},
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "max_hits", SourceKind: SkillIOMappingSourceLiteral, LiteralValue: float64(42), Required: false},
		},
		ConsumerOutputMappings: []SkillConsumerOutputMapping{
			{SkillOutputName: "result_text", ConsumerProduct: "investigate", ConsumerField: "summary_note", FunctionalType: "string", SourceToolID: "tool-strict-io", SourceToolVersion: "1.0.0", SourceToolOutputField: "result_text", Required: true, IsSensitive: true},
		},
		Reason: "seed typed integer literal & sensitive output mapping for HTML round-trip",
	})
	if up4Err != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft up4: %v", up4Err)
	}
	sk = up4.Skill

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	tokManage := "tok-l2-manage"
	tokMulti := "tok-l2-multi"
	authMultiUnpinned := NewAuthContext("viewer-multi", "tenant-io", []string{"tenant-io"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("", "env-prod", "env-staging")
	_ = sessions.RegisterSession(tokManage, f.authManage, f.now.Add(time.Hour))
	_ = sessions.RegisterSession(tokMulti, authMultiUnpinned, f.now.Add(time.Hour))

	catalogSvc := NewCatalogService(f.unifiedStore.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(f.clock)
	depSvc := NewDependencyBoundaryService(nil, nil, f.secSvc).WithUnifiedStore(f.unifiedStore).WithClock(f.clock)
	inSvc := NewDefaultToolInputServiceWithAuthorizer(f.unifiedStore.ToolStore(), f.secAuth)
	outSvc := NewDefaultToolOutputService(f.outStore, f.unifiedStore.ToolStore())
	eligSvc := NewEligibilityService(f.unifiedStore.ToolStore(), depSvc).WithClock(f.clock)
	callStore := NewInMemoryToolCallStore()
	callSvc := NewToolCallService(callStore, f.unifiedStore.ToolStore(), inSvc, eligSvc).WithClock(f.clock)

	h, hErr := NewStudioHTTPHandler(StudioHTTPConfig{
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
		SkillIOSvc:     f.ioSvc,
		CSRFSecret:     []byte("0123456789abcdef0123456789abcdef-std012-l2"),
		Now:            f.clock,
	})
	if hErr != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", hErr)
	}

	getJSON := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-strict-io", nil)
	getJSON.Header.Set("Authorization", "Bearer "+tokManage)
	getJSON.Header.Set("Accept", "application/json")
	getJSONRec := httptest.NewRecorder()
	h.ServeHTTP(getJSONRec, getJSON)
	if getJSONRec.Code != http.StatusOK {
		t.Fatalf("GET skill JSON failed: %d", getJSONRec.Code)
	}
	var jsonPayload map[string]any
	_ = json.Unmarshal(getJSONRec.Body.Bytes(), &jsonPayload)
	csrfTok, _ := jsonPayload["csrf_token"].(string)

	getReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-strict-io", nil)
	getReq.Header.Set("Authorization", "Bearer "+tokManage)
	getReq.Header.Set("Accept", "text/html")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET skill HTML failed: %d", getRec.Code)
	}
	htmlBody := getRec.Body.String()
	for _, needle := range []string{
		`name="tool_map_3_literal_value_json" value="42"`,
		`name="tool_map_0_is_sensitive"`,
		`name="out_map_0_is_sensitive" value="true"`,
		`name="tool_map_4_secret_type"`,
		`name="tool_map_4_entity_ref_id"`,
		`name="tool_map_4_entity_kind"`,
		`name="tool_map_4_query_asset_id"`,
	} {
		if !strings.Contains(htmlBody, needle) {
			t.Fatalf("P2-2 HTML missing %q", needle)
		}
	}
	// Submit the HTML form preserving literal_value_json=42 + out_map_0_is_sensitive=true + adding an entity-ref mapping!
	formVals := url.Values{
		"_csrf":                              {csrfTok},
		"_ui_flow":                           {"prg"},
		"_return":                            {"/studio/skills/skill-strict-io"},
		"skill_id":                           {"skill-strict-io"},
		"expected_revision":                  {fmt.Sprintf("%d", sk.Revision)},
		"tool_map_0_tool_id":                 {"tool-strict-io"},
		"tool_map_0_tool_version":            {"1.0.0"},
		"tool_map_0_target_parameter":        {"mode_choice"},
		"tool_map_0_source_kind":             {"skill-input"},
		"tool_map_0_skill_input_name":        {"mode_choice"},
		"tool_map_0_required":                {"true"},
		"tool_map_0_is_sensitive":            {"false"},
		"tool_map_1_tool_id":                 {"tool-strict-io"},
		"tool_map_1_tool_version":            {"1.0.0"},
		"tool_map_1_target_parameter":        {"auth_header"},
		"tool_map_1_source_kind":             {"skill-input"},
		"tool_map_1_skill_input_name":        {"auth_header"},
		"tool_map_1_required":                {"true"},
		"tool_map_1_is_sensitive":            {"false"},
		"tool_map_2_tool_id":                 {"tool-strict-io"},
		"tool_map_2_tool_version":            {"1.0.0"},
		"tool_map_2_target_parameter":        {"req_with_default"},
		"tool_map_2_source_kind":             {"literal"},
		"tool_map_2_literal_value":           {"explicit-ok"},
		"tool_map_2_required":                {"true"},
		"tool_map_3_tool_id":                 {"tool-strict-io"},
		"tool_map_3_tool_version":            {"1.0.0"},
		"tool_map_3_target_parameter":        {"max_hits"},
		"tool_map_3_source_kind":             {"literal"},
		"tool_map_3_literal_value_json":      {"42"},
		"tool_map_3_required":                {"false"},
		"tool_map_4_tool_id":                 {"tool-strict-io"},
		"tool_map_4_tool_version":            {"1.0.0"},
		"tool_map_4_target_parameter":        {"target_entity"},
		"tool_map_4_source_kind":             {"entity-ref"},
		"tool_map_4_entity_ref_id":           {"ent-host-42"},
		"tool_map_4_entity_kind":             {"host"},
		"tool_map_4_required":                {"false"},
		"out_map_0_skill_output_name":        {"result_text"},
		"out_map_0_consumer_product":         {"investigate"},
		"out_map_0_consumer_field":           {"summary_note"},
		"out_map_0_functional_type":          {"string"},
		"out_map_0_source_tool_id":           {"tool-strict-io"},
		"out_map_0_source_tool_version":      {"1.0.0"},
		"out_map_0_source_tool_output_field": {"result_text"},
		"out_map_0_required":                 {"true"},
		"out_map_0_is_sensitive":             {"true"},
		"reason":                             {"preserve typed integer literal and sensitive output mapping"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/io/update", strings.NewReader(formVals.Encode()))
	postReq.Header.Set("Authorization", "Bearer "+tokManage)
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", "https://cmdr.local")
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther {
		t.Fatalf("P2-2 HTML form round-trip expected 303, got %d body=%s", postRec.Code, postRec.Body.String())
	}
	reloaded, _ := f.skillStore.GetByVersion(ctx, "tenant-io", "skill-strict-io", "1.0.0")
	if reloaded == nil || len(reloaded.ToolInputMappings) != 5 || len(reloaded.ConsumerOutputMappings) != 1 {
		t.Fatalf("P2-2 reloaded unexpected mappings: %+v", reloaded)
	}
	if _, isNum := reloaded.ToolInputMappings[3].LiteralValue.(float64); !isNum {
		t.Fatalf("P2-2 typed integer literal corrupted to %T (%v)", reloaded.ToolInputMappings[3].LiteralValue, reloaded.ToolInputMappings[3].LiteralValue)
	}
	if !reloaded.ConsumerOutputMappings[0].IsSensitive {
		t.Fatal("P2-2 out_map_0_is_sensitive was dropped on round-trip")
	}

	// Malformed literal_value_json / dual literal_value+literal_value_json / bad is_sensitive -> 400
	for _, badForm := range []url.Values{
		{"_csrf": {csrfTok}, "tool_map_0_tool_id": {"tool-strict-io"}, "tool_map_0_source_kind": {"literal"}, "tool_map_0_literal_value_json": {"{bad-json"}},
		{"_csrf": {csrfTok}, "tool_map_0_tool_id": {"tool-strict-io"}, "tool_map_0_source_kind": {"literal"}, "tool_map_0_literal_value": {"a"}, "tool_map_0_literal_value_json": {"42"}},
		{"_csrf": {csrfTok}, "tool_map_0_tool_id": {"tool-strict-io"}, "tool_map_0_source_kind": {"secret-ref"}, "tool_map_0_secret_ref_id": {"sec-ref-active"}, "tool_map_0_literal_value_json": {"42"}},
		{"_csrf": {csrfTok}, "tool_map_0_tool_id": {"tool-strict-io"}, "tool_map_0_is_sensitive": {"maybe"}},
	} {
		bReq := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/io/update", strings.NewReader(badForm.Encode()))
		bReq.Header.Set("Authorization", "Bearer "+tokManage)
		bReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		bReq.Header.Set("Origin", "https://cmdr.local")
		bRec := httptest.NewRecorder()
		h.ServeHTTP(bRec, bReq)
		if bRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad form %v, got %d", badForm, bRec.Code)
		}
	}

	// P3-1: Multi-environment caller (auth.EnvironmentID="env-prod", AuthorizedEnvironments=["env-prod","env-staging"])
	// viewing an "env-staging" Skill MUST get hydrated io_contract in GET /studio/skills/{id}!
	stgSk, stgErr := f.skillSvc.CreateDraftSkill(ctx, f.authEnvB, CreateDraftSkillRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-staging", ID: "skill-stg-io",
		Name: "staging-skill", DisplayName: "Staging Skill",
		Purpose: "Multi-env hydration check", BehaviorSummary: "Staging behavior",
		Owner:             Owner{OwnerID: "designer-multi", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate"},
		InputSchema:       []Parameter{{Name: "host_id", Type: "string", Required: true}},
		OutputSchema:      []Parameter{{Name: "summary", Type: "string", Required: true}},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic staging mapping",
		},
		SemVer: "1.0.0",
		Reason: "seed staging skill",
	})
	if stgErr != nil || stgSk == nil {
		t.Fatalf("CreateDraftSkill staging: %v", stgErr)
	}
	stgReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-stg-io", nil)
	stgReq.Header.Set("Authorization", "Bearer "+tokMulti)
	stgReq.Header.Set("Accept", "application/json")
	stgRec := httptest.NewRecorder()
	h.ServeHTTP(stgRec, stgReq)
	if stgRec.Code != http.StatusOK {
		t.Fatalf("P3-1 GET staging skill expected 200, got %d body=%s", stgRec.Code, stgRec.Body.String())
	}
	var stgBody map[string]any
	if err := json.Unmarshal(stgRec.Body.Bytes(), &stgBody); err != nil || stgBody["io_contract"] == nil {
		t.Fatalf("P3-1 multi-env GET staging skill dropped io_contract! body=%s err=%v", stgRec.Body.String(), err)
	}

	// --- PR #286 Codex Remediation Regressions ---
	// Codex P1: Reject Skill input DefaultValue when that non-sensitive-named input ("payload") maps to
	// a sensitive Tool parameter ("vault_material" with IsSensitive: true) BEFORE persisting!
	cxSk, cxErr := f.skillSvc.CreateDraftSkill(ctx, f.authManage, CreateDraftSkillRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", ID: "skill-codex-io",
		Name: "codex-io-skill", DisplayName: "Codex IO Skill",
		Purpose: "Codex regression tests", BehaviorSummary: "Deterministic contract checks",
		Owner:             Owner{OwnerID: "designer-io", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate"},
		InputSchema: []Parameter{
			{Name: "payload", Type: "string", Required: false},
			{Name: "opt_mode", Type: "string", Required: false, DefaultValue: "bad-mode"},
		},
		OutputSchema: []Parameter{{Name: "result_text", Type: "string", Required: true}},
		ToolDependencies: []SkillToolDependencyRef{
			{ToolID: "tool-strict-io", PinnedVersion: "1.0.0", Required: true},
		},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic mapping",
		},
		SemVer: "1.0.0",
		Reason: "seed codex skill",
	})
	if cxErr != nil {
		t.Fatalf("CreateDraftSkill codex: %v", cxErr)
	}
	// Attempting to save plaintext DefaultValue on "payload" mapped to sensitive "vault_material" MUST fail 400 restricted-input BEFORE saving!
	if _, e := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: cxSk.ID, ExpectedRevision: cxSk.Revision,
		InputSchema: []Parameter{
			{Name: "payload", Type: "string", Required: false, DefaultValue: "unstructured-vault-secret-5555"},
			{Name: "opt_mode", Type: "string", Required: false, DefaultValue: "bad-mode"},
		},
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-strict-io", ToolVersion: "1.0.0", TargetParameter: "vault_material", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "payload"},
		},
		Reason: "attempt plaintext default feeding sensitive tool param",
	}); e == nil || e.HTTPStatus != 400 || e.Code != ErrorCodeRestrictedInput {
		t.Fatalf("Codex P1: expected 400 restricted-input for default feeding sensitive Tool param, got %v", e)
	}
	if diskAfter, _ := os.ReadFile(filepath.Join(f.dir, "skills.json")); strings.Contains(string(diskAfter), "unstructured-vault-secret-5555") {
		t.Fatal("Codex P1: plaintext default persisted to skills.json!")
	}

	// Codex P2 (optional default against mapped Tool constraints):
	// Map optional Skill input "opt_mode" (DefaultValue: "bad-mode") into optional constrained Tool param
	// "opt_choice" allowing only ["fast", "deep"] — omitting "opt_mode" MUST fail validation against Tool AllowedValues!
	optTool := &ToolDefinition{
		ID: "tool-opt-constrained", Name: "opt-constrained", DisplayName: "Optional Constrained Tool",
		Purpose:  "Optional constrained parameter validation",
		TenantID: "tenant-io", EnvironmentID: "env-prod",
		ExecutionNature: ExecutionNatureDeterministic, FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "tool-opt-constrained@1.0.0", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		Owner:   Owner{OwnerID: "designer-io", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		InputContract: &ToolInputContract{
			ToolID: "tool-opt-constrained", ToolVersion: "1.0.0", TenantID: "tenant-io", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{
				{Name: "opt_choice", FunctionalType: FunctionalTypeString, Required: false, AllowedValues: []any{"fast", "deep"}},
			},
		},
		OutputParameters: []Parameter{{Name: "result_text", Type: "string", Required: true}},
		CreatedAt:        f.now, UpdatedAt: f.now,
	}
	if err := f.unifiedStore.ToolStore().Create(ctx, optTool); err != nil {
		t.Fatalf("seed optTool: %v", err)
	}
	cxUp, cxUpErr := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: cxSk.ID, ExpectedRevision: cxSk.Revision,
		ToolInputMappings: []SkillToolInputMapping{
			{ToolID: "tool-opt-constrained", ToolVersion: "1.0.0", TargetParameter: "opt_choice", SourceKind: SkillIOMappingSourceSkillInput, SkillInputName: "opt_mode"},
		},
		Reason: "map optional defaulted Skill input to constrained optional Tool param",
	})
	if cxUpErr != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft codex opt: %v", cxUpErr)
	}
	cxSk = cxUp.Skill
	// Omit opt_mode completely -> effective default "bad-mode" MUST be validated against AllowedValues ["fast","deep"] and FAIL as invalid!
	cxValBad, cxValBadErr := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: cxSk.ID, Version: "1.0.0",
		Bindings: []InputBinding{},
	})
	if cxValBadErr != nil || cxValBad.Valid || cxValBad.State != SkillIOStateInvalid {
		t.Fatalf("Codex P2: omitted optional input with disallowed default 'bad-mode' MUST fail as invalid, got valid=%t state=%s err=%v", cxValBad.Valid, cxValBad.State, cxValBadErr)
	}
	// Update default to valid "fast" -> omitting opt_mode now PASSES!
	cxUpOK, cxUpOKErr := f.ioSvc.UpdateSkillIOMappingsDraft(ctxManage, f.authManage, UpdateSkillIOMappingsDraftRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: cxSk.ID, ExpectedRevision: cxSk.Revision,
		InputSchema: []Parameter{
			{Name: "payload", Type: "string", Required: false},
			{Name: "opt_mode", Type: "string", Required: false, DefaultValue: "fast"},
		},
		Reason: "update optional default to allowed value fast",
	})
	if cxUpOKErr != nil {
		t.Fatalf("UpdateSkillIOMappingsDraft codex ok: %v", cxUpOKErr)
	}
	cxValOK, cxValOKErr := f.ioSvc.ValidateSkillIOBindings(ctxRead, f.authReadOnly, ValidateSkillIOBindingsRequest{
		TenantRef: "tenant-io", EnvironmentID: "env-prod", SkillID: cxUpOK.Skill.ID, Version: "1.0.0",
		Bindings: []InputBinding{},
	})
	if cxValOKErr != nil || !cxValOK.Valid || cxValOK.State != SkillIOStateValid {
		t.Fatalf("Codex P2: omitted optional input with valid default 'fast' MUST pass, got valid=%t state=%s issues=%+v err=%v", cxValOK.Valid, cxValOK.State, cxValOK.Issues, cxValOKErr)
	}

	// Render HTML helpers nil safety & restricted/incompatible sections coverage
	_ = renderStudioSkillIOValidationHTML(f.authReadOnly, nil, "/studio/skills", "")
	_ = renderStudioSkillIOSuggestionsHTML(f.authReadOnly, nil, "/studio/skills", "")
	_ = renderStudioSkillIOSuggestionsHTML(f.authReadOnly, &SkillIOMappingSuggestionResult{SkillID: "s", SkillVersion: "1.0.0", ConsumerProduct: "investigate"}, "/studio/skills", "")
	_ = renderStudioSkillIOValidationHTML(f.authReadOnly, &SkillIOValidationResult{
		SkillID: "s", SkillVersion: "1.0.0", Valid: false, State: SkillIOStateRestrictedInput,
		MissingInputs: []string{"m1"}, RestrictedInputs: []string{"r1"}, IncompatibleOutputs: []string{"ic1"},
		Issues: []SkillIOIssue{{Field: "r1", Code: "restricted-input", State: SkillIOStateRestrictedInput, Message: "blocked"}},
		ValidatedBindings: []ValidatedBinding{
			{ParameterName: "api_key", FunctionalType: FunctionalTypeSecretRef, IsMasked: true, MaskedValue: "***", Owner: "Settings", ValidationState: ValidationStateRestrictedInput},
			{ParameterName: "host_id", FunctionalType: FunctionalTypeString, MaskedValue: "host-1", ValidationState: ValidationStateValid},
		},
		ValidatedToolMappings: []SkillValidatedToolMapping{{ToolID: "t1", ToolVersion: "1.0.0", TargetParameter: "p1", SourceKind: SkillIOMappingSourceSkillInput, Valid: false, State: SkillIOStateRestrictedInput}},
	}, "/studio/skills", "")
}

func intPtrIO(v int) *int { return &v }
