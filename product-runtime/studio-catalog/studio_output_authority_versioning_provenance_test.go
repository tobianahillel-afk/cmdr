package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type stubToolCallVerifier struct {
	res        ToolCallVerificationResult
	err        error
	echoDigest bool
}

func (s stubToolCallVerifier) VerifyToolCall(_ context.Context, req ToolCallVerificationRequest) (ToolCallVerificationResult, error) {
	res := s.res
	if s.echoDigest && res.ResultAttested && res.AttestedOutputDigest == "" {
		res.AttestedOutputDigest = req.OutputDigest
		res.AttestedProducedRefs = cloneStrings(req.ProducedRefs)
	}
	return res, s.err
}

// TestREM05_AuditF_OutputContractCanonicalAuthorityAndModeSeparation verifies:
//   - Authoritative RegisterOutputContract, InspectToolOutputContract, InspectToolOutputContractVersion,
//     ListToolOutputContractVersions, and store-backed EvaluateTechnicalOutcome require a canonical ToolStore.
//   - Orphan output contracts without a matching parent Tool (exact version, tenant, environment) are rejected.
//   - Standalone ValidateToolOutputContract / DeterministicValidateToolOutputContract and inline caller-draft
//     EvaluateTechnicalOutcome remain clearly separated as caller-draft/draft-preview and cannot be linked.
func TestREM05_AuditF_OutputContractCanonicalAuthorityAndModeSeparation(t *testing.T) {
	ctx := context.Background()
	mgr := NewAuthContext("mgr-f", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead,
	).WithEnvironment("env-dev", "env-dev")
	reader := NewAuthContext("reader-f", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermGovernResultRead,
	).WithEnvironment("env-dev", "env-dev")

	cStore := NewInMemoryToolOutputContractStore()
	contract := sampleOutputContract("tenant-alpha", "env-dev")
	// Seed directly in contract store (simulating an orphan contract without parent Tool).
	if err := cStore.Put(ctx, contract); err != nil {
		t.Fatalf("seed cStore.Put: %v", err)
	}

	// 1. Service with nil ToolStore MUST fail closed on all authoritative operations.
	unwiredSvc := NewDefaultToolOutputService(cStore, nil).WithToolCallProvenanceVerifier(echoToolCallVerifier{})
	newContract := sampleOutputContract("tenant-alpha", "env-dev")
	newContract.ToolVersion = "1.3.0"
	if _, errEnv := unwiredSvc.RegisterOutputContract(ctx, &mgr, newContract, "corr-f-reg"); errEnv == nil || errEnv.HTTPStatus != 500 || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected 500 invalid-output-contract when ToolStore is nil on Register, got %v", errEnv)
	}
	if _, errEnv := unwiredSvc.InspectToolOutputContract(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-f-insp"); errEnv == nil || errEnv.HTTPStatus != 500 || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected 500 invalid-output-contract when ToolStore is nil on Inspect, got %v", errEnv)
	}
	if _, errEnv := unwiredSvc.InspectToolOutputContractVersion(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "1.2.0", "corr-f-insp-v"); errEnv == nil || errEnv.HTTPStatus != 500 || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected 500 invalid-output-contract when ToolStore is nil on InspectVersion, got %v", errEnv)
	}
	if _, errEnv := unwiredSvc.ListToolOutputContractVersions(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-f-list"); errEnv == nil || errEnv.HTTPStatus != 500 || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected 500 invalid-output-contract when ToolStore is nil on ListVersions, got %v", errEnv)
	}
	if _, errEnv := unwiredSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-f-eval"),
	}, nil); errEnv == nil || errEnv.HTTPStatus != 500 || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected 500 invalid-output-contract when ToolStore is nil on store-backed Evaluate, got %v", errEnv)
	}

	// 2. Standalone local validation & inline draft-preview work WITHOUT ToolStore AND are unambiguously marked caller-draft/draft-preview.
	valRes, errEnv := unwiredSvc.ValidateToolOutputContract(ctx, &reader, "tenant-alpha", &contract, "corr-f-val")
	if errEnv != nil || !valRes.Valid || valRes.ContractAuthority != ContractAuthorityCallerDraft || valRes.ValidationMode != ValidationModeDraftPreview {
		t.Fatalf("standalone ValidateToolOutputContract must be explicitly caller-draft/draft-preview, got err=%v res=%+v", errEnv, valRes)
	}
	draftOut, errEnv := unwiredSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-f-draft"),
	}, &contract)
	if errEnv != nil || draftOut.ContractAuthority != ContractAuthorityCallerDraft || draftOut.ValidationMode != ValidationModeDraftPreview || draftOut.ProvenanceVerified {
		t.Fatalf("inline draft-preview must be explicitly caller-draft/draft-preview and unverified, got err=%v out=%+v", errEnv, draftOut)
	}
	if _, linkErr := unwiredSvc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-1", Outcome: draftOut,
	}); linkErr == nil || linkErr.HTTPStatus != 400 {
		t.Fatalf("draft-preview outcome must never be linkable to consuming products, got %v", linkErr)
	}

	// 3. Empty canonical ToolStore rejects orphan contract inspection/listing/evaluation with uniform 404.
	emptyToolStore := NewInMemoryToolStore()
	orphanSvc := NewDefaultToolOutputService(cStore, emptyToolStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})
	if _, errEnv := orphanSvc.InspectToolOutputContract(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-orphan-1"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("orphan contract inspection must return uniform 404, got %v", errEnv)
	}
	if _, errEnv := orphanSvc.ListToolOutputContractVersions(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-orphan-2"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("orphan contract list must return uniform 404, got %v", errEnv)
	}
	if _, errEnv := orphanSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-orphan-3"),
	}, nil); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("orphan contract evaluation must fail closed with uniform 404, got %v", errEnv)
	}
}

// TestREM05_AuditG_HistoricalVersionResolutionAcrossStudio verifies mandatory AUDIT-G scenarios:
// V1 then V2 creation, explicit V1 lookup after V2, historical Tool Call evaluated against V1 (never V2),
// missing contract, unknown version, incompatible version, retroactive edit denied, across:
// Catalog Assets, Tool Definitions, Tool Input Contracts, and Tool Output Contracts.
func TestREM05_AuditG_HistoricalVersionResolutionAcrossStudio(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	mgr := NewAuthContext("mgr-g", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermStudioArtifactManage,
		PermCmdrStudioVersionRead, PermGovernResultRead,
	).WithEnvironment("env-dev", "env-dev")
	otherEnvAuth := NewAuthContext("reader-prod", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioSkillRead,
	).WithEnvironment("env-prod", "env-prod")

	t.Run("CatalogAssetHistoricalVersions_OpenInspectCompareCloneAndRetroactiveDeny", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)

		v1 := &Asset{
			ID: "skl-ver", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Type: AssetKindSkill,
			Name: "Triage Skill", DisplayName: "Triage v1", Description: "Initial version",
			LifecycleState: LifecycleStatePublished, FunctionalState: FunctionalStateReady,
			RiskClassification: RiskClassificationLow,
			Version:            VersionInfo{VersionID: "ver-1", SemVer: "1.0.0", CreatedAt: now.Add(-time.Hour), IsImmutable: true},
			Parameters:         []Parameter{{Name: "alert_id", Type: "string", Required: true}},
			CreatedAt:          now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
		}
		if _, err := store.RegisterVersion(ctx, v1); err != nil {
			t.Fatalf("RegisterVersion V1: %v", err)
		}
		v2 := v1.Clone()
		v2.DisplayName = "Triage v2"
		v2.RiskClassification = RiskClassificationHigh
		v2.Version = VersionInfo{VersionID: "ver-2", SemVer: "2.0.0", CreatedAt: now, IsImmutable: true}
		v2.Parameters = []Parameter{
			{Name: "alert_id", Type: "string", Required: true},
			{Name: "severity", Type: "string", Required: true},
		}
		if _, err := store.RegisterVersion(ctx, v2); err != nil {
			t.Fatalf("RegisterVersion V2: %v", err)
		}

		// Retroactive V1 overwrite and Delete MUST fail closed with ErrImmutableAssetMutation.
		v1Edit := v1.Clone()
		v1Edit.DisplayName = "Retroactive Tamper"
		if _, err := store.RegisterVersion(ctx, v1Edit); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation on retroactive V1 re-register, got %v", err)
		}
		if err := store.Delete(ctx, "tenant-alpha", "skl-ver"); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation deleting asset with immutable versions, got %v", err)
		}
		// Environment rebinding across versions forbidden.
		v3WrongEnv := v2.Clone()
		v3WrongEnv.EnvironmentID = "env-prod"
		v3WrongEnv.Version = VersionInfo{VersionID: "ver-3", SemVer: "3.0.0"}
		if _, err := store.RegisterVersion(ctx, v3WrongEnv); err == nil {
			t.Fatal("expected environment rebinding across versions to fail")
		}

		// ListVersions returns both V1 and V2 in deterministic order.
		vers, err := store.ListVersions(ctx, "tenant-alpha", "skl-ver")
		if err != nil || len(vers) != 2 || vers[0].Version.SemVer != "1.0.0" || vers[1].Version.SemVer != "2.0.0" {
			t.Fatalf("unexpected ListVersions: err=%v vers=%+v", err, vers)
		}

		// Explicit V1 lookup via Inspect, Open, Compare (V1 vs V2), and ClonePreparation (from V1) after V2 exists!
		inspV1, err := svc.Inspect(ctx, mgr, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-ver", VersionID: "1.0.0"})
		if err != nil || inspV1.Asset.Version.SemVer != "1.0.0" || inspV1.Asset.DisplayName != "Triage v1" {
			t.Fatalf("Inspect V1 failed: err=%v asset=%+v", err, inspV1)
		}
		inspByID, err := svc.Inspect(ctx, mgr, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-ver", VersionID: "ver-1"})
		if err != nil || inspByID.Asset.Version.SemVer != "1.0.0" {
			t.Fatalf("Inspect by VersionID ver-1 failed: err=%v asset=%+v", err, inspByID)
		}
		openV1, err := svc.Open(ctx, mgr, OpenRequest{TenantRef: "tenant-alpha", AssetID: "skl-ver", VersionID: "ver-1", ReturnOrigin: "/studio/library"})
		if err != nil || openV1.VersionID != "ver-1" {
			t.Fatalf("Open V1 failed: err=%v resp=%+v", err, openV1)
		}
		cmpResp, err := svc.Compare(ctx, mgr, CompareRequest{
			TenantRef: "tenant-alpha", BaseAssetID: "skl-ver", BaseVersionID: "1.0.0",
			TargetAssetID: "skl-ver", TargetVersionID: "2.0.0",
		})
		if err != nil || !cmpResp.Diff.RiskClassificationChanged || len(cmpResp.Diff.ParametersAdded) != 1 || cmpResp.Diff.ParametersAdded[0].Name != "severity" {
			t.Fatalf("Compare V1 vs V2 failed: err=%v resp=%+v", err, cmpResp)
		}
		cloneV1, err := svc.ClonePreparation(ctx, mgr, ClonePreparationRequest{
			TenantRef: "tenant-alpha", TargetTenantRef: "tenant-alpha", SourceAssetID: "skl-ver", SourceVersionID: "1.0.0",
		})
		if err != nil || cloneV1.DraftClone.SourceVersion != "1.0.0" || len(cloneV1.DraftClone.PrefilledMetadata.Parameters) != 1 {
			t.Fatalf("ClonePreparation from V1 failed: err=%v resp=%+v", err, cloneV1)
		}

		// Unknown version and foreign environment return uniform 404.
		if _, err := svc.Inspect(ctx, mgr, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-ver", VersionID: "9.9.9"}); err == nil {
			t.Fatal("expected uniform 404 for unknown version")
		}
		if _, err := svc.Inspect(ctx, otherEnvAuth, InspectRequest{TenantRef: "tenant-alpha", AssetID: "skl-ver", VersionID: "1.0.0"}); err == nil {
			t.Fatal("expected uniform 404 for cross-environment V1 lookup")
		}
	})

	t.Run("ToolAndInputAndOutputHistoricalVersions_OldCallEvaluatedAgainstV1NeverV2", func(t *testing.T) {
		tStore := NewInMemoryToolStore()
		cStore := NewInMemoryToolOutputContractStore()
		toolSvc := NewDefaultToolService(tStore)
		inputSvc := NewDefaultToolInputService(tStore)
		outSvc := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})

		// Register Tool V1 (1.0.0) with parameter 'domain' and output field 'legacy_ips' required.
		toolV1 := &ToolDefinition{
			ID: "tool-whois", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			Name: "WHOIS v1", Purpose: "Historical lookup v1",
			FunctionalState:     ToolStateAvailableReference,
			ExecutionNature:     ExecutionNatureDeterministic,
			SupportedOperations: []string{"lookup"},
			Version:             VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", CreatedAt: now.Add(-time.Hour), IsImmutable: true},
			Parameters:          []Parameter{{Name: "domain", Type: "string", Required: true}},
		}
		if err := tStore.RegisterVersion(ctx, toolV1); err != nil {
			t.Fatalf("RegisterVersion toolV1: %v", err)
		}
		cV1 := ToolOutputContract{
			ToolID: "tool-whois", ToolVersion: "1.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			Fields: []OutputFieldDefinition{{Name: "legacy_ips", FunctionalType: "list", Required: true}},
		}
		if _, errEnv := outSvc.RegisterOutputContract(ctx, &mgr, cV1, "corr-g-v1"); errEnv != nil {
			t.Fatalf("RegisterOutputContract V1: %v", errEnv)
		}

		// Register Tool V2 (2.0.0) with breaking schema: parameter 'fqdn' and output field 'structured_records' required.
		toolV2 := toolV1.Clone()
		toolV2.Name = "WHOIS v2"
		toolV2.Version = VersionInfo{VersionID: "v2.0.0", SemVer: "2.0.0", CreatedAt: now, IsImmutable: true}
		toolV2.Parameters = []Parameter{{Name: "fqdn", Type: "string", Required: true}}
		if err := tStore.RegisterVersion(ctx, toolV2); err != nil {
			t.Fatalf("RegisterVersion toolV2: %v", err)
		}

		// Tool V2 exists, but Output Contract V2 is NOT registered yet -> missing contract for V2 fails closed (400 mismatch, NEVER falls back to V1)!
		provV2 := sampleProvenance("tenant-alpha", "env-dev", "corr-g-v2-missing")
		provV2.ToolID = "tool-whois"
		provV2.ToolVersion = "2.0.0"
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-whois", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"structured_records": []string{"a"}}, Provenance: provV2,
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeToolVersionMismatch {
			t.Fatalf("expected tool-version-mismatch when V2 output contract is missing (must never fall back to V1), got %v", errEnv)
		}

		// Register Output Contract V2 (2.0.0).
		cV2 := ToolOutputContract{
			ToolID: "tool-whois", ToolVersion: "2.0.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			Fields: []OutputFieldDefinition{{Name: "structured_records", FunctionalType: "list", Required: true}},
		}
		if _, errEnv := outSvc.RegisterOutputContract(ctx, &mgr, cV2, "corr-g-v2"); errEnv != nil {
			t.Fatalf("RegisterOutputContract V2: %v", errEnv)
		}

		// Retroactive edit of V1 tool or V1 output contract MUST be denied!
		if err := tStore.RegisterVersion(ctx, toolV1); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation on retroactive V1 tool overwrite, got %v", err)
		}
		if err := tStore.Delete(ctx, "tenant-alpha", "tool-whois"); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("expected ErrImmutableAssetMutation deleting immutable versioned tool, got %v", err)
		}
		if _, errEnv := outSvc.RegisterOutputContract(ctx, &mgr, cV1, "corr-g-v1-retro"); errEnv == nil || errEnv.HTTPStatus != 409 {
			t.Fatalf("expected 409 immutable conflict on retroactive V1 output contract overwrite, got %v", errEnv)
		}

		// Explicit V1 inspection after V2 exists!
		inspV1, err := toolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "tool-whois", "1.0.0")
		if err != nil || inspV1.Tool.Version.SemVer != "1.0.0" || inspV1.Tool.Name != "WHOIS v1" {
			t.Fatalf("InspectToolVersion V1 after V2 failed: err=%v resp=%+v", err, inspV1)
		}
		toolVers, err := toolSvc.ListToolVersions(ctx, &mgr, "tenant-alpha", "tool-whois")
		if err != nil || len(toolVers) != 2 || toolVers[0].Version.SemVer != "1.0.0" || toolVers[1].Version.SemVer != "2.0.0" {
			t.Fatalf("ListToolVersions failed: err=%v vers=%+v", err, toolVers)
		}
		outV1, errEnv := outSvc.InspectToolOutputContractVersion(ctx, &mgr, "tenant-alpha", "tool-whois", "1.0.0", "corr-insp-v1")
		if errEnv != nil || outV1.ToolVersion != "1.0.0" || outV1.Fields[0].Name != "legacy_ips" {
			t.Fatalf("InspectToolOutputContractVersion V1 failed: err=%v c=%+v", errEnv, outV1)
		}
		outVers, errEnv := outSvc.ListToolOutputContractVersions(ctx, &mgr, "tenant-alpha", "tool-whois", "corr-list-v")
		if errEnv != nil || len(outVers) != 2 || outVers[0].ToolVersion != "1.0.0" || outVers[1].ToolVersion != "2.0.0" {
			t.Fatalf("ListToolOutputContractVersions failed: err=%v vers=%+v", errEnv, outVers)
		}

		// ToolInputService: validating against historical V1 ('domain') succeeds after V2 ('fqdn') is published!
		inResV1, err := inputSvc.ValidateInputBindings(ctx, &mgr, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-whois", ToolVersion: "1.0.0",
			Bindings: []InputBinding{{ParameterName: "domain", SourceType: BindingSourceLiteral, Value: "example.com"}},
		})
		if err != nil || !inResV1.Valid || inResV1.ToolVersion != "1.0.0" {
			t.Fatalf("ValidateInputBindings against historical V1 failed: err=%v out=%+v", err, inResV1)
		}
		// SuggestInputMapping against explicit V1 suggests 'domain', not 'fqdn'.
		sugV1, err := inputSvc.SuggestInputMapping(ctx, &mgr, &SuggestInputMappingRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-whois", ToolVersion: "1.0.0",
			AvailableFields: []string{"domain", "fqdn"},
		})
		if err != nil || len(sugV1.Suggestions) != 1 || sugV1.Suggestions[0].ParameterName != "domain" {
			t.Fatalf("SuggestInputMapping V1 failed: err=%v resp=%+v", err, sugV1)
		}
		// Unknown version on ValidateInputBindings rejected with 400 (and 404 for foreign env).
		if _, err := inputSvc.ValidateInputBindings(ctx, &mgr, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-whois", ToolVersion: "9.9.9",
		}); err == nil {
			t.Fatal("expected unknown tool version error on ValidateInputBindings")
		}
		if _, err := inputSvc.ValidateInputBindings(ctx, &otherEnvAuth, &ValidateInputBindingsRequest{
			TenantRef: "tenant-alpha", ToolID: "tool-whois", ToolVersion: "9.9.9",
		}); err == nil {
			t.Fatal("expected cross-environment uniform 404 on ValidateInputBindings unknown version")
		}

		// Historical V1 Tool Call MUST be evaluated against V1 ('legacy_ips'), NOT V2 ('structured_records')!
		provV1 := sampleProvenance("tenant-alpha", "env-dev", "corr-old-call-v1")
		provV1.ToolID = "tool-whois"
		provV1.ToolVersion = "1.0.0"
		oldOut, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-whois", RawTechnicalOutputInput{
			State:          ToolExecStateComplete,
			StructuredData: map[string]any{"legacy_ips": []string{"192.0.2.1"}},
			Provenance:     provV1,
		}, nil)
		if errEnv != nil || !oldOut.Valid || oldOut.State != ToolExecStateComplete || oldOut.ToolVersion != "1.0.0" {
			t.Fatalf("historical V1 Tool Call should evaluate cleanly against V1 contract, got err=%v out=%+v", errEnv, oldOut)
		}
		// Conversely, sending V2 payload under V1 provenance fails V1 required field check (downgraded to partial, invalid)!
		badOldOut, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-whois", RawTechnicalOutputInput{
			State:          ToolExecStateComplete,
			StructuredData: map[string]any{"structured_records": []string{"wrong-version-field"}},
			Provenance:     provV1,
		}, nil)
		if errEnv != nil || badOldOut.Valid || badOldOut.State != ToolExecStatePartial {
			t.Fatalf("V1 call missing V1 required field 'legacy_ips' must fail validation, got err=%v out=%+v", errEnv, badOldOut)
		}
		// Unpinned moving alias version rejected.
		if _, err := toolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "tool-whois", "latest"); err == nil {
			t.Fatal("expected unpinned version alias 'latest' rejected")
		}
		if _, errEnv := outSvc.InspectToolOutputContractVersion(ctx, &mgr, "tenant-alpha", "tool-whois", "latest", "corr-alias"); errEnv == nil || errEnv.Code != ErrorCodeToolVersionMismatch {
			t.Fatalf("expected unpinned version alias rejected on output contract inspection, got %v", errEnv)
		}
	})
}

// TestREM09_AuditK_AuthoritativeToolCallProvenanceAndHardening verifies:
//   - Unwired ToolCallProvenanceVerifier fails closed (403 unverified-tool-call) on authoritative EvaluateTechnicalOutcome.
//   - Nonexistent call, verifier error, unverified verdict, or ANY canonical attribute mismatch
//     (tool_id, tool_version, tenant_id, environment_id, caller, runtime_source, correlation_id, input_refs, call_id, control-rune trace_ref)
//     fails closed with 403 unverified-tool-call.
//   - Valid verified call stamps ProvenanceVerified=true & TraceRef (propagated to ConsumerOutputLinkRef) while preserving non-promotion.
//   - Post-evaluation payload tampering is rejected by PrepareConsumerOutputLink (payloadDigest seal).
//   - RestrictedFields reports only restricted fields actually masked (not unmasked/absent declared fields).
//   - Pre-trim edge control runes in provenance fields are rejected.
func TestREM09_AuditK_AuthoritativeToolCallProvenanceAndHardening(t *testing.T) {
	ctx := context.Background()
	svc, cStore, tStore, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-k-reg"); errEnv != nil {
		t.Fatalf("RegisterOutputContract: %v", errEnv)
	}

	baseInput := func(corr string) RawTechnicalOutputInput {
		return RawTechnicalOutputInput{
			State: ToolExecStateComplete,
			StructuredData: map[string]any{
				"records":        []string{"93.184.216.34"},
				"internal_trace": "restricted-payload",
			},
			HumanSummary: "DNS lookup completed",
			Provenance:   sampleProvenance("tenant-alpha", "env-dev", corr),
		}
	}

	// 1. Unwired verifier MUST fail closed (403 unverified-tool-call); fabricated results cannot be authoritative.
	unwiredSvc := NewDefaultToolOutputService(cStore, tStore)
	if _, errEnv := unwiredSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", baseInput("corr-k-unwired"), nil); errEnv == nil || errEnv.HTTPStatus != 403 || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("expected 403 unverified-tool-call when ToolCallProvenanceVerifier is unwired, got %v", errEnv)
	}

	// 2. Verifier error, nonexistent call, or Verified=false MUST fail closed with 403 unverified-tool-call.
	for _, tc := range []struct {
		name string
		stub stubToolCallVerifier
	}{
		{"verifier_error", stubToolCallVerifier{err: errors.New("cap-std-009 owner unavailable")}},
		{"call_not_found", stubToolCallVerifier{res: ToolCallVerificationResult{Verified: false, CallExists: false, Reason: "call-001 not found"}}},
		{"not_verified_blank_reason", stubToolCallVerifier{res: ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "\n\t  "}}},
	} {
		s := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(tc.stub)
		_, errEnv := s.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", baseInput("corr-k-"+tc.name), nil)
		if errEnv == nil || errEnv.HTTPStatus != 403 || errEnv.Code != ErrorCodeUnverifiedToolCall || strings.TrimSpace(errEnv.Message) == "" {
			t.Fatalf("%s: expected 403 unverified-tool-call with non-empty message, got %v", tc.name, errEnv)
		}
	}

	// 3. Any canonical attribute mismatch returned by CAP-STD-008/009 owner MUST fail closed!
	matchingRes := func(corr string) ToolCallVerificationResult {
		return ToolCallVerificationResult{
			Verified: true, CallExists: true, ResultAttested: true, ReceiptID: "rcpt-call-001", CallID: "call-001",
			ToolID: "tool-dns-lookup", ToolVersion: "1.2.0",
			TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			CallerPrincipalID: "analyst-1", RuntimeSource: "dns-runtime-owner",
			CorrelationID: corr, InputRefs: []string{"query=example.com"},
			TraceRef: "trace-shared-001",
		}
	}
	mismatches := []struct {
		name   string
		mutate func(*ToolCallVerificationResult)
	}{
		{"call_id_mismatch", func(r *ToolCallVerificationResult) { r.CallID = "call-999" }},
		{"tool_id_mismatch", func(r *ToolCallVerificationResult) { r.ToolID = "other-tool" }},
		{"tool_version_mismatch", func(r *ToolCallVerificationResult) { r.ToolVersion = "1.0.0" }},
		{"tenant_mismatch", func(r *ToolCallVerificationResult) { r.TenantID = "tenant-bravo" }},
		{"env_mismatch", func(r *ToolCallVerificationResult) { r.EnvironmentID = "env-prod" }},
		{"caller_mismatch", func(r *ToolCallVerificationResult) { r.CallerPrincipalID = "impersonated-user" }},
		{"runtime_mismatch", func(r *ToolCallVerificationResult) { r.RuntimeSource = "rogue-runtime" }},
		{"corr_mismatch", func(r *ToolCallVerificationResult) { r.CorrelationID = "corr-other" }},
		{"input_refs_mismatch", func(r *ToolCallVerificationResult) { r.InputRefs = []string{"query=evil.example"} }},
		{"trace_ref_control_rune", func(r *ToolCallVerificationResult) { r.TraceRef = "trace-1\ninjected" }},
	}
	for _, tc := range mismatches {
		corr := "corr-k-" + tc.name
		res := matchingRes(corr)
		tc.mutate(&res)
		s := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(stubToolCallVerifier{res: res, echoDigest: true})
		if _, errEnv := s.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", baseInput(corr), nil); errEnv == nil || errEnv.HTTPStatus != 403 || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("%s: expected 403 unverified-tool-call, got %v", tc.name, errEnv)
		}
	}

	// 4. Verified canonical call succeeds, stamps ProvenanceVerified + TraceRef, preserves non-promotion,
	//    and catches post-evaluation payload tampering in PrepareConsumerOutputLink!
	okCorr := "corr-k-verified"
	verSvc := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(stubToolCallVerifier{res: matchingRes(okCorr), echoDigest: true})
	out, errEnv := verSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", baseInput(okCorr), nil)
	if errEnv != nil {
		t.Fatalf("verified EvaluateTechnicalOutcome failed: %v", errEnv)
	}
	if !out.ProvenanceVerified || out.TraceRef != "trace-shared-001" || out.AutoPromoted || out.QualificationStatus != TechnicalQualificationUnqualified {
		t.Fatalf("unexpected verified outcome flags: %+v", out)
	}
	// RestrictedFields reports 'internal_trace' for reader (without PermCmdrStudioVersionRead).
	if len(out.RestrictedFields) != 1 || out.RestrictedFields[0] != "internal_trace" {
		t.Fatalf("expected RestrictedFields=[internal_trace] for restricted reader, got %v", out.RestrictedFields)
	}
	// When caller IS authorized to read restricted fields (mgr + IncludeRestricted=true), RestrictedFields MUST be empty!
	inUnmasked := baseInput("corr-k-unmasked")
	inUnmasked.IncludeRestricted = true
	inUnmasked.Provenance.CallerPrincipalID = "mgr-1"
	unmaskedRes := matchingRes("corr-k-unmasked")
	unmaskedRes.CallerPrincipalID = "mgr-1"
	unmaskedSvc := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(stubToolCallVerifier{res: unmaskedRes, echoDigest: true})
	outUnmasked, errEnv := unmaskedSvc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-dns-lookup", inUnmasked, nil)
	if errEnv != nil {
		t.Fatalf("unmasked EvaluateTechnicalOutcome failed: %v", errEnv)
	}
	if len(outUnmasked.RestrictedFields) != 0 {
		t.Fatalf("bug fix regression: RestrictedFields should be empty when restricted field was unmasked, got %v", outUnmasked.RestrictedFields)
	}

	// Consumer link succeeds and carries TraceRef (strictly read-only, non-promoted).
	link, linkErr := verSvc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-42", Outcome: out,
	})
	if linkErr != nil || link.TraceRef != "trace-shared-001" || link.AutoPromoted || !link.ReadOnly {
		t.Fatalf("PrepareConsumerOutputLink failed: err=%v link=%+v", linkErr, link)
	}

	// Post-evaluation payload tampering MUST be rejected by PrepareConsumerOutputLink!
	tampered := *out
	tampered.HumanSummary = "Tampered summary claiming incident"
	if _, tErr := verSvc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-42", Outcome: &tampered,
	}); tErr == nil || tErr.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("expected output-digest-mismatch on post-evaluation HumanSummary tampering, got %v", tErr)
	}
	// MarshalJSON clamps forged ProvenanceVerified=true on unsealed outcome back to false.
	forgedUnsealed := ToolExecutionOutcome{ProvenanceVerified: true, TraceRef: "forged-trace"}
	rawBytes, _ := json.Marshal(forgedUnsealed)
	if !strings.Contains(string(rawBytes), `"provenance_verified":false`) || strings.Contains(string(rawBytes), "forged-trace") {
		t.Fatalf("MarshalJSON failed to clamp unsealed ProvenanceVerified/TraceRef: %s", string(rawBytes))
	}

	// 5. Pre-trim edge control runes in provenance fields MUST be rejected.
	ctrlIn := baseInput("corr-k-ctrl")
	ctrlIn.Provenance.CallID = "call-001\n"
	if _, errEnv := verSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", ctrlIn, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input for trailing newline in CallID, got %v", errEnv)
	}
	ctrlRefIn := baseInput("corr-k-ctrl-ref")
	ctrlRefIn.Provenance.InputRefs = []string{"query=ok\r"}
	if _, errEnv := verSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", ctrlRefIn, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input for control rune in InputRefs, got %v", errEnv)
	}

	// 6. Typed-nil ToolCallProvenanceVerifier fails closed (403 unverified-tool-call).
	var typedNilVerifier *stubToolCallVerifier
	typedNilSvc := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(typedNilVerifier)
	if _, errEnv := typedNilSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", baseInput("corr-k-typed-nil"), nil); errEnv == nil || errEnv.HTTPStatus != 403 || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("expected typed-nil verifier to fail closed (403), got %v", errEnv)
	}
}

type legacyOnlyToolStore struct {
	inner *InMemoryToolStore
}

func (l legacyOnlyToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	return l.inner.Get(ctx, tenantID, toolID)
}
func (l legacyOnlyToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	return l.inner.Create(ctx, tool)
}
func (l legacyOnlyToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, mutate func(*ToolDefinition) error) (*ToolDefinition, error) {
	return l.inner.UpdateDraft(ctx, tenantID, toolID, mutate)
}
func (l legacyOnlyToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	return l.inner.UpdateRuntimeAvailability(ctx, tenantID, toolID, status)
}
func (l legacyOnlyToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	return l.inner.Put(ctx, tool)
}
func (l legacyOnlyToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	return l.inner.Delete(ctx, tenantID, toolID)
}
func (l legacyOnlyToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	return l.inner.List(ctx, tenantID)
}

type legacyOnlyAssetStore struct {
	inner *InMemoryStore
}

func (l legacyOnlyAssetStore) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	return l.inner.Get(ctx, tenantID, assetID)
}
func (l legacyOnlyAssetStore) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	return l.inner.List(ctx, tenantID)
}
func (l legacyOnlyAssetStore) Put(ctx context.Context, asset *Asset) error {
	return l.inner.Put(ctx, asset)
}
func (l legacyOnlyAssetStore) Delete(ctx context.Context, tenantID, assetID string) error {
	return l.inner.Delete(ctx, tenantID, assetID)
}
func (l legacyOnlyAssetStore) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	return l.inner.GetAllAssetsAcrossTenants(ctx)
}

type legacyOnlyOutputStore struct {
	inner *InMemoryToolOutputContractStore
}

func (l legacyOnlyOutputStore) Put(ctx context.Context, c ToolOutputContract) error {
	return l.inner.Put(ctx, c)
}
func (l legacyOnlyOutputStore) Get(ctx context.Context, tenantID, toolID string) (*ToolOutputContract, error) {
	return l.inner.Get(ctx, tenantID, toolID)
}

// TestREM0509_VersionedStoreAndFallbackEdgePaths covers validation, immutability collision,
// legacy non-versioned store fallbacks, and authorization negative branches across AUDIT-F/G/K.
func TestREM0509_VersionedStoreAndFallbackEdgePaths(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	mgr := NewAuthContext("mgr-e", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioArtifactManage,
	).WithEnvironment("env-dev", "env-dev")
	noPerm := NewAuthContext("no-perm", "tenant-alpha", []string{"tenant-alpha"}).WithEnvironment("env-dev", "env-dev")

	// 1. InMemoryStore zero-value + validation + collision + legacy fallback.
	var zAssetStore InMemoryStore
	if got, _ := zAssetStore.GetByVersion(ctx, "", "a", "1.0.0"); got != nil {
		t.Fatal("expected nil on blank tenant GetByVersion")
	}
	if _, err := zAssetStore.ListVersions(ctx, "", "a"); err == nil {
		t.Fatal("expected error on blank tenant ListVersions")
	}
	if _, err := zAssetStore.ListVersions(ctx, "tenant-alpha", ""); err == nil {
		t.Fatal("expected error on blank asset ListVersions")
	}
	if _, err := zAssetStore.RegisterVersion(ctx, nil); err == nil {
		t.Fatal("expected error on nil RegisterVersion")
	}
	if _, err := zAssetStore.RegisterVersion(ctx, &Asset{ID: "a1", TenantID: "tenant-alpha", Type: AssetKindSkill, Version: VersionInfo{SemVer: "latest"}}); err == nil {
		t.Fatal("expected error on unpinned SemVer RegisterVersion")
	}
	if _, err := zAssetStore.RegisterVersion(ctx, &Asset{ID: "a1", TenantID: "tenant-alpha", Type: AssetKindSkill, Version: VersionInfo{SemVer: "1.0.0", VersionID: "../bad"}}); err == nil {
		t.Fatal("expected error on invalid VersionID RegisterVersion")
	}
	v1Asset := &Asset{
		ID: "a1", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Type: AssetKindSkill,
		Name: "S", DisplayName: "S", LifecycleState: LifecycleStatePublished,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", IsImmutable: true}, CreatedAt: now, UpdatedAt: now,
	}
	if _, err := zAssetStore.RegisterVersion(ctx, v1Asset); err != nil {
		t.Fatalf("RegisterVersion v1Asset: %v", err)
	}
	// Duplicate VersionID with different SemVer rejected.
	dupVerID := v1Asset.Clone()
	dupVerID.Version.SemVer = "1.1.0"
	if _, err := zAssetStore.RegisterVersion(ctx, dupVerID); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation on duplicate VersionID, got %v", err)
	}
	// Draft asset version colliding with immutable V1 on Put/CAS/Update rejected.
	v2Draft := v1Asset.Clone()
	v2Draft.LifecycleState = LifecycleStateDraft
	v2Draft.Version = VersionInfo{VersionID: "v2-draft", SemVer: "2.0.0-draft", IsImmutable: false}
	createdDraft, err := zAssetStore.RegisterVersion(ctx, v2Draft)
	if err != nil {
		t.Fatalf("RegisterVersion v2Draft: %v", err)
	}
	collideDraft := createdDraft.Clone()
	collideDraft.Version.SemVer = "1.0.0"
	if err := zAssetStore.Put(ctx, collideDraft); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected Put colliding with immutable V1 to fail, got %v", err)
	}
	if _, err := zAssetStore.CompareAndSwap(ctx, createdDraft.Revision, collideDraft); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected CAS colliding with immutable V1 to fail, got %v", err)
	}
	if _, err := zAssetStore.Update(ctx, "tenant-alpha", "a1", 0, false, func(a *Asset) error {
		a.Version.SemVer = "1.0.0"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected Update colliding with immutable V1 to fail, got %v", err)
	}
	// Legacy non-versioned Store fallback in DefaultCatalogService.
	legacyCatSvc := NewCatalogService(legacyOnlyAssetStore{inner: &zAssetStore})
	if resp, err := legacyCatSvc.Inspect(ctx, mgr, InspectRequest{TenantRef: "tenant-alpha", AssetID: "a1", VersionID: "2.0.0-draft"}); err != nil || resp.Asset.Version.SemVer != "2.0.0-draft" {
		t.Fatalf("legacy Store matching version failed: err=%v resp=%+v", err, resp)
	}
	if _, err := legacyCatSvc.Inspect(ctx, mgr, InspectRequest{TenantRef: "tenant-alpha", AssetID: "a1", VersionID: "9.9.9"}); err == nil {
		t.Fatal("legacy Store non-matching version should return 404")
	}

	// 2. InMemoryToolStore zero-value + validation + collision + service errors + legacy fallback.
	var zToolStore InMemoryToolStore
	if got, _ := zToolStore.GetByVersion(ctx, "", "t", "1.0.0"); got != nil {
		t.Fatal("expected nil on blank tenant tool GetByVersion")
	}
	if _, err := zToolStore.ListVersions(ctx, "", "t"); err == nil {
		t.Fatal("expected error on blank tenant tool ListVersions")
	}
	if _, err := zToolStore.ListVersions(ctx, "tenant-alpha", ""); err == nil {
		t.Fatal("expected error on blank tool ID ListVersions")
	}
	for _, bad := range []*ToolDefinition{
		nil,
		{TenantID: "", ID: "t1", Version: VersionInfo{SemVer: "1.0.0"}},
		{TenantID: "tenant-alpha", ID: "", Version: VersionInfo{SemVer: "1.0.0"}},
		{TenantID: "tenant-alpha", ID: "t1", EnvironmentID: "../bad", Version: VersionInfo{SemVer: "1.0.0"}},
		{TenantID: "tenant-alpha", ID: "t1", Version: VersionInfo{SemVer: "latest"}},
		{TenantID: "tenant-alpha", ID: "t1", Version: VersionInfo{SemVer: "1.0.0", VersionID: "../bad"}},
	} {
		if err := zToolStore.RegisterVersion(ctx, bad); err == nil {
			t.Fatalf("expected invalid RegisterVersion to fail for %+v", bad)
		}
	}
	tV1 := &ToolDefinition{
		ID: "t1", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Name: "T1", Purpose: "P",
		FunctionalState: ToolStateAvailableReference, Version: VersionInfo{VersionID: "tv1", SemVer: "1.0.0", IsImmutable: true},
	}
	if err := zToolStore.RegisterVersion(ctx, tV1); err != nil {
		t.Fatalf("RegisterVersion tV1: %v", err)
	}
	tWrongEnv := tV1.Clone()
	tWrongEnv.EnvironmentID = "env-prod"
	tWrongEnv.Version = VersionInfo{VersionID: "tv2", SemVer: "2.0.0"}
	if err := zToolStore.RegisterVersion(ctx, tWrongEnv); err == nil {
		t.Fatal("expected tool RegisterVersion environment rebinding error")
	}
	tDupVID := tV1.Clone()
	tDupVID.Version.SemVer = "1.1.0"
	if err := zToolStore.RegisterVersion(ctx, tDupVID); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation on duplicate tool VersionID, got %v", err)
	}
	tDraft := tV1.Clone()
	tDraft.FunctionalState = ToolStateDraft
	tDraft.Version = VersionInfo{VersionID: "tv2-draft", SemVer: "2.0.0-draft", IsImmutable: false}
	if err := zToolStore.RegisterVersion(ctx, tDraft); err != nil {
		t.Fatalf("RegisterVersion tDraft: %v", err)
	}
	if _, err := zToolStore.UpdateDraft(ctx, "tenant-alpha", "t1", func(td *ToolDefinition) error {
		td.Version.SemVer = "1.0.0"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected UpdateDraft colliding with immutable V1 tool to fail, got %v", err)
	}
	// ToolService InspectToolVersion & ListToolVersions negative paths + legacy store fallback.
	toolSvc := NewDefaultToolService(&zToolStore)
	if _, err := toolSvc.InspectToolVersion(ctx, &noPerm, "tenant-alpha", "t1", "1.0.0"); err == nil {
		t.Fatal("expected permission denied on InspectToolVersion")
	}
	if _, err := toolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "", "1.0.0"); err == nil {
		t.Fatal("expected missing tool_id on InspectToolVersion")
	}
	if _, err := toolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "t1", "9.9.9"); err == nil {
		t.Fatal("expected 404 on unknown tool version")
	}
	if _, err := toolSvc.ListToolVersions(ctx, &noPerm, "tenant-alpha", "t1"); err == nil {
		t.Fatal("expected permission denied on ListToolVersions")
	}
	if _, err := toolSvc.ListToolVersions(ctx, &mgr, "tenant-alpha", ""); err == nil {
		t.Fatal("expected missing tool_id on ListToolVersions")
	}
	if _, err := toolSvc.ListToolVersions(ctx, &mgr, "tenant-alpha", "missing-tool"); err == nil {
		t.Fatal("expected 404 on missing tool ListToolVersions")
	}
	legacyToolSvc := NewDefaultToolService(legacyOnlyToolStore{inner: &zToolStore})
	if resp, err := legacyToolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "t1", "2.0.0-draft"); err != nil || resp.Tool.Version.SemVer != "2.0.0-draft" {
		t.Fatalf("legacy ToolStore InspectToolVersion failed: err=%v resp=%+v", err, resp)
	}
	if vers, err := legacyToolSvc.ListToolVersions(ctx, &mgr, "tenant-alpha", "t1"); err != nil || len(vers) != 1 {
		t.Fatalf("legacy ToolStore ListToolVersions failed: err=%v vers=%+v", err, vers)
	}
	legacyInputSvc := NewDefaultToolInputService(legacyOnlyToolStore{inner: &zToolStore})
	if _, err := legacyInputSvc.SuggestInputMapping(ctx, &mgr, &SuggestInputMappingRequest{
		TenantRef: "tenant-alpha", ToolID: "t1", ToolVersion: "9.9.9", AvailableFields: []string{"x"},
	}); err != nil {
		t.Fatalf("legacy SuggestInputMapping unexpected error: %v", err)
	}

	// 3. InMemoryToolOutputContractStore nil/validation/env-rebind + legacy store fallback.
	var nilOutStore *InMemoryToolOutputContractStore
	if _, err := nilOutStore.GetByVersion(ctx, "tenant-alpha", "t1", "1.0.0"); !errors.Is(err, ErrOutputContractNotFound) {
		t.Fatalf("expected ErrOutputContractNotFound on nil GetByVersion, got %v", err)
	}
	if _, err := nilOutStore.ListVersions(ctx, "tenant-alpha", "t1"); !errors.Is(err, ErrOutputContractNotFound) {
		t.Fatalf("expected ErrOutputContractNotFound on nil ListVersions, got %v", err)
	}
	outStore := NewInMemoryToolOutputContractStore()
	if _, err := outStore.GetByVersion(ctx, "", "t1", "1.0.0"); !errors.Is(err, ErrOutputContractNotFound) {
		t.Fatalf("expected ErrOutputContractNotFound on blank tenant GetByVersion, got %v", err)
	}
	if _, err := outStore.ListVersions(ctx, "", "t1"); !errors.Is(err, ErrOutputContractNotFound) {
		t.Fatalf("expected ErrOutputContractNotFound on blank tenant ListVersions, got %v", err)
	}
	c1 := sampleOutputContract("tenant-alpha", "env-dev")
	c1.ToolID = "t1"
	c1.ToolVersion = "1.0.0"
	if err := outStore.Put(ctx, c1); err != nil {
		t.Fatalf("outStore.Put c1: %v", err)
	}
	cRebind := c1
	cRebind.ToolVersion = "2.0.0"
	cRebind.EnvironmentID = "env-prod"
	if err := outStore.Put(ctx, cRebind); !errors.Is(err, ErrInvalidOutputContract) {
		t.Fatalf("expected ErrInvalidOutputContract on output contract environment rebinding, got %v", err)
	}
	legacyOutSvc := NewDefaultToolOutputService(legacyOnlyOutputStore{inner: outStore}, legacyOnlyToolStore{inner: &zToolStore})
	if _, errEnv := legacyOutSvc.ListToolOutputContractVersions(ctx, &noPerm, "tenant-alpha", "t1", "c-np"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 on unauthorized ListToolOutputContractVersions, got %v", errEnv)
	}
	if _, errEnv := legacyOutSvc.ListToolOutputContractVersions(ctx, &mgr, "tenant-alpha", "", "c-blank"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 on blank toolID ListToolOutputContractVersions, got %v", errEnv)
	}
	if _, errEnv := legacyOutSvc.InspectToolOutputContractVersion(ctx, &mgr, "tenant-alpha", "t1", "9.9.9", "c-miss"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 on legacy non-matching version InspectToolOutputContractVersion, got %v", errEnv)
	}
}

type mismatchedIDOutputStore struct {
	contract ToolOutputContract
}

func (m mismatchedIDOutputStore) Put(_ context.Context, _ ToolOutputContract) error { return nil }
func (m mismatchedIDOutputStore) Get(_ context.Context, _, _ string) (*ToolOutputContract, error) {
	cp := m.contract.Clone()
	return &cp, nil
}
func (m mismatchedIDOutputStore) GetByVersion(_ context.Context, _, _, _ string) (*ToolOutputContract, error) {
	cp := m.contract.Clone()
	return &cp, nil
}
func (m mismatchedIDOutputStore) ListVersions(_ context.Context, _, _ string) ([]*ToolOutputContract, error) {
	cp := m.contract.Clone()
	return []*ToolOutputContract{&cp}, nil
}

// TestREM0509_L2Round1AdversarialRegressions locks down every P1/P2/P3 finding from independent L2 Round 1.
func TestREM0509_L2Round1AdversarialRegressions(t *testing.T) {
	ctx := context.Background()
	mgr := NewAuthContext("mgr-l2r1", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermGovernResultRead,
	).WithEnvironment("env-dev", "env-dev")
	reader := NewAuthContext("reader-l2r1", "tenant-alpha", []string{"tenant-alpha"},
		PermStudioLibraryRead, PermGovernResultRead,
	).WithEnvironment("env-dev", "env-dev")
	noPerm := NewAuthContext("noperm-l2r1", "tenant-alpha", []string{"tenant-alpha"}).WithEnvironment("env-dev", "env-dev")

	// P1-1: Verifier returning nil InputRefs for a zero-input call must reject forged non-empty prov.InputRefs,
	// and blank verRes.CallID must always be rejected.
	svc, _, _, _, _ := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-l2r1-reg"); errEnv != nil {
		t.Fatalf("RegisterOutputContract: %v", errEnv)
	}
	provWithInputs := sampleProvenance("tenant-alpha", "env-dev", "corr-p1-1")
	provWithInputs.InputRefs = []string{"forged-input-ref"}
	nilInputVerifier := stubToolCallVerifier{res: ToolCallVerificationResult{
		Verified: true, CallExists: true, CallID: provWithInputs.CallID,
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		CallerPrincipalID: provWithInputs.CallerPrincipalID, RuntimeSource: provWithInputs.RuntimeSource,
		CorrelationID: "corr-p1-1", InputRefs: nil, TraceRef: "trace-p1-1",
	}}
	svc.WithToolCallProvenanceVerifier(nilInputVerifier)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: provWithInputs,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("P1-1 regression: nil verifier InputRefs must reject non-empty prov.InputRefs, got %v", errEnv)
	}
	blankCallIDVerifier := stubToolCallVerifier{res: ToolCallVerificationResult{
		Verified: true, CallExists: true, CallID: "",
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		CallerPrincipalID: provWithInputs.CallerPrincipalID, RuntimeSource: provWithInputs.RuntimeSource,
		CorrelationID: "corr-p1-1", InputRefs: []string{"forged-input-ref"}, TraceRef: "trace-p1-1",
	}}
	svc.WithToolCallProvenanceVerifier(blankCallIDVerifier)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: provWithInputs,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("P1-1 regression: blank verifier CallID must be rejected, got %v", errEnv)
	}

	// P3-1: Verifier rejection Reason containing a raw secret must be redacted using sortedSecrets.
	synthRawSec := "SYNTH_RAW_" + "VERIFIER_SECRET_9911"
	secretReasonVerifier := stubToolCallVerifier{res: ToolCallVerificationResult{
		Verified: false, CallExists: false,
		Reason: "owner rejected token " + synthRawSec + " Authorization: Bearer " + synthRawSec,
	}}
	svc.WithToolCallProvenanceVerifier(secretReasonVerifier)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		RawSecrets: []string{synthRawSec},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-p3-1"),
	}, nil); errEnv == nil || strings.Contains(errEnv.Message, synthRawSec) {
		t.Fatalf("P3-1 regression: verifier rejection reason leaked raw secret: %+v", errEnv)
	}

	// P1-2: Full outcome + provenance sealing in both PrepareConsumerOutputLink AND MarshalJSON.
	svc.WithToolCallProvenanceVerifier(echoToolCallVerifier{})
	makeIntactOutcome := func() *ToolExecutionOutcome {
		p := sampleProvenance("tenant-alpha", "env-dev", "corr-p1-2")
		p.InputRefs = []string{"inp-canonical-1"}
		out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, HumanSummary: "intact summary",
			StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
			Provenance:     p,
		}, nil)
		if errEnv != nil {
			t.Fatalf("EvaluateTechnicalOutcome intact: %v", errEnv)
		}
		return out
	}
	intact := makeIntactOutcome()
	rawIntact, err := json.Marshal(*intact)
	if err != nil {
		t.Fatalf("marshal intact: %v", err)
	}
	if !strings.Contains(string(rawIntact), `"provenance_verified":true`) || !strings.Contains(string(rawIntact), `"trace_ref":"trace-`) {
		t.Fatalf("intact outcome must preserve provenance_verified=true and trace_ref in JSON: %s", rawIntact)
	}
	tamperCases := []struct {
		name   string
		mutate func(*ToolExecutionOutcome)
	}{
		{"human_summary", func(o *ToolExecutionOutcome) { o.HumanSummary = "forged summary" }},
		{"valid_flag", func(o *ToolExecutionOutcome) { o.Valid = false }},
		{"stale_flag", func(o *ToolExecutionOutcome) { o.Stale = true }},
		{"partial_preserved", func(o *ToolExecutionOutcome) { o.PartialPreserved = true }},
		{"validation_issues", func(o *ToolExecutionOutcome) { o.ValidationIssues = []OutputValidationIssue{{Code: "forged"}} }},
		{"masked_fields", func(o *ToolExecutionOutcome) { o.MaskedFields = []string{"forged"} }},
		{"restricted_fields", func(o *ToolExecutionOutcome) { o.RestrictedFields = []string{"forged"} }},
		{"caller_principal", func(o *ToolExecutionOutcome) { o.Provenance.CallerPrincipalID = "forged-actor" }},
		{"runtime_source", func(o *ToolExecutionOutcome) { o.Provenance.RuntimeSource = "forged-runtime" }},
		{"input_refs", func(o *ToolExecutionOutcome) { o.Provenance.InputRefs = []string{"forged-input"} }},
		{"started_at", func(o *ToolExecutionOutcome) { o.Provenance.StartedAt = o.Provenance.StartedAt.Add(-time.Minute) }},
		{"completed_at", func(o *ToolExecutionOutcome) { o.Provenance.CompletedAt = o.Provenance.CompletedAt.Add(time.Minute) }},
		{"freshness_status", func(o *ToolExecutionOutcome) { o.Provenance.FreshnessStatus = "stale" }},
		{"trace_ref", func(o *ToolExecutionOutcome) { o.TraceRef = "forged-trace" }},
	}
	for _, tc := range tamperCases {
		t.Run("P1-2_tamper_"+tc.name, func(t *testing.T) {
			o := makeIntactOutcome()
			tc.mutate(o)
			if _, linkErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
				TenantRef: "tenant-alpha", EnvironmentRef: "env-dev",
				TargetProduct: "govern", TargetObjectRef: "res-p1-2", Outcome: o,
			}); linkErr == nil || linkErr.Code != ErrorCodeOutputDigestMismatch {
				t.Fatalf("P1-2 regression (%s): tampered outcome linked unexpectedly: %v", tc.name, linkErr)
			}
			b, mErr := json.Marshal(*o)
			if mErr != nil {
				t.Fatalf("marshal tampered (%s): %v", tc.name, mErr)
			}
			js := string(b)
			if !strings.Contains(js, `"provenance_verified":false`) || strings.Contains(js, `"trace_ref"`) {
				t.Fatalf("P1-2 regression (%s): MarshalJSON emitted provenance_verified=true or trace_ref on tampered outcome: %s", tc.name, js)
			}
			if strings.Contains(js, "forged-actor") || strings.Contains(js, "forged-runtime") || strings.Contains(js, "forged-input") {
				t.Fatalf("P1-2 regression (%s): MarshalJSON leaked forged provenance attribute: %s", tc.name, js)
			}
		})
	}

	// P1-4: Untrimmed control runes in CorrelationID must fail closed in Evaluate, Explain, and PrepareConsumerOutputLink.
	for _, badCorr := range []string{"corr-ctrl\n", "\rcorr-ctrl", "corr-ctrl\t"} {
		badProv := sampleProvenance("tenant-alpha", "env-dev", badCorr)
		if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
			Provenance: badProv,
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeMissingCorrelation {
			t.Fatalf("P1-4 regression: EvaluateTechnicalOutcome accepted control-rune correlation %q: %v", badCorr, errEnv)
		}
		badOut := makeIntactOutcome()
		badOut.Provenance.CorrelationID = badCorr
		if _, errEnv := svc.ExplainToolError(ctx, &reader, "tenant-alpha", badOut, nil); errEnv == nil || errEnv.Code != ErrorCodeMissingCorrelation {
			t.Fatalf("P1-4 regression: ExplainToolError accepted control-rune correlation %q: %v", badCorr, errEnv)
		}
		if _, errEnv := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-1",
			Outcome: badOut,
		}); errEnv == nil || errEnv.Code != ErrorCodeMissingCorrelation {
			t.Fatalf("P1-4 regression: PrepareConsumerOutputLink accepted control-rune outcome correlation %q: %v", badCorr, errEnv)
		}
		goodOut := makeIntactOutcome()
		if _, errEnv := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-1",
			CorrelationID: badCorr, Outcome: goodOut,
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-4 regression: PrepareConsumerOutputLink accepted control-rune request correlation %q: %v", badCorr, errEnv)
		}
	}

	// P1-3 + P1-5 + P2-2 + P3-1: Cross-field & draft-vs-draft version collision, out-of-order SemVer latest non-regression,
	// SemVer-ordered ListVersions ("10.0.0" > "2.0.0"), and "" -> "env-prod" environment rebinding rejection.
	aStore := NewInMemoryStore()
	aV2 := &Asset{
		ID: "ast-order", TenantID: "tenant-alpha", EnvironmentID: "",
		Type: AssetKindSkill, Name: "Order Asset", LifecycleState: LifecycleStatePublished,
		Version: VersionInfo{VersionID: "2.0.0-vid", SemVer: "2.0.0", IsImmutable: true},
	}
	if _, err := aStore.RegisterVersion(ctx, aV2); err != nil {
		t.Fatalf("register asset v2: %v", err)
	}
	// P2-2: "" -> "env-prod" rebinding across versions must be rejected.
	aRebind := aV2.Clone()
	aRebind.EnvironmentID = "env-prod"
	aRebind.Version = VersionInfo{VersionID: "3.0.0-vid", SemVer: "3.0.0", IsImmutable: true}
	if _, err := aStore.RegisterVersion(ctx, aRebind); err == nil {
		t.Fatal("P2-2 regression: asset '' -> 'env-prod' environment rebinding must fail")
	}
	// P1-3: Cross-field collision (candidate SemVer == prior VersionID, or candidate VersionID == prior SemVer).
	aCross1 := aV2.Clone()
	aCross1.Version = VersionInfo{VersionID: "v-new", SemVer: "2.0.0-vid", IsImmutable: true}
	if _, err := aStore.RegisterVersion(ctx, aCross1); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: asset cross-field SemVer==prior.VersionID collision must fail, got %v", err)
	}
	aCross2 := aV2.Clone()
	aCross2.Version = VersionInfo{VersionID: "2.0.0", SemVer: "2.1.0", IsImmutable: true}
	if _, err := aStore.RegisterVersion(ctx, aCross2); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: asset cross-field VersionID==prior.SemVer collision must fail, got %v", err)
	}
	// P1-5: Backfilling historical 1.0.0 after 2.0.0 must NOT regress latest pointer!
	aV1 := aV2.Clone()
	aV1.Version = VersionInfo{VersionID: "1.0.0-vid", SemVer: "1.0.0", IsImmutable: true}
	if _, err := aStore.RegisterVersion(ctx, aV1); err != nil {
		t.Fatalf("register historical asset v1: %v", err)
	}
	latestA, _ := aStore.Get(ctx, "tenant-alpha", "ast-order")
	if latestA == nil || latestA.Version.SemVer != "2.0.0" {
		t.Fatalf("P1-5 regression: backfilling 1.0.0 regressed asset latest pointer to %+v", latestA)
	}
	// Register 10.0.0 draft + another draft 11.0.0 to test draft-vs-draft collision & SemVer sorting.
	aV10 := aV2.Clone()
	aV10.LifecycleState = LifecycleStateDraft
	aV10.Version = VersionInfo{VersionID: "10.0.0-vid", SemVer: "10.0.0", IsImmutable: false}
	if _, err := aStore.RegisterVersion(ctx, aV10); err != nil {
		t.Fatalf("register asset v10 draft: %v", err)
	}
	aV11 := aV2.Clone()
	aV11.LifecycleState = LifecycleStateDraft
	aV11.Version = VersionInfo{VersionID: "11.0.0-vid", SemVer: "11.0.0", IsImmutable: false}
	if _, err := aStore.RegisterVersion(ctx, aV11); err != nil {
		t.Fatalf("register asset v11 draft: %v", err)
	}
	// P1-3: Mutating draft 11.0.0 to collide with draft 10.0.0 (by SemVer OR cross-field VersionID) must fail!
	if _, err := aStore.Update(ctx, "tenant-alpha", "ast-order", 0, false, func(a *Asset) error {
		a.Version.SemVer = "10.0.0"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: draft-vs-draft SemVer collision in Asset.Update must fail, got %v", err)
	}
	if _, err := aStore.Update(ctx, "tenant-alpha", "ast-order", 0, false, func(a *Asset) error {
		a.Version.VersionID = "10.0.0"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: draft-vs-draft cross-field VersionID==prior.SemVer collision in Asset.Update must fail, got %v", err)
	}
	aList, err := aStore.ListVersions(ctx, "tenant-alpha", "ast-order")
	if err != nil || len(aList) != 4 || aList[0].Version.SemVer != "1.0.0" || aList[1].Version.SemVer != "2.0.0" || aList[2].Version.SemVer != "10.0.0" || aList[3].Version.SemVer != "11.0.0" {
		t.Fatalf("P3-1 regression: Asset ListVersions must sort by SemVer (1.0.0, 2.0.0, 10.0.0, 11.0.0), got err=%v list=%+v", err, aList)
	}

	// Same P1-3, P1-5, P2-2, P3-1 guarantees for InMemoryToolStore and InMemoryToolOutputContractStore.
	tStore := NewInMemoryToolStore()
	cStore := NewInMemoryToolOutputContractStore()
	tV2 := &ToolDefinition{
		ID: "tool-ord", TenantID: "tenant-alpha", EnvironmentID: "",
		Name: "Order Tool", Purpose: "p", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "2.0.0-tid", SemVer: "2.0.0", IsImmutable: true},
	}
	if err := tStore.RegisterVersion(ctx, tV2); err != nil {
		t.Fatalf("register tool v2: %v", err)
	}
	tRebind := tV2.Clone()
	tRebind.EnvironmentID = "env-dev"
	tRebind.Version = VersionInfo{VersionID: "3.0.0-tid", SemVer: "3.0.0", IsImmutable: true}
	if err := tStore.RegisterVersion(ctx, tRebind); err == nil {
		t.Fatal("P2-2 regression: tool '' -> 'env-dev' environment rebinding must fail")
	}
	tCross := tV2.Clone()
	tCross.Version = VersionInfo{VersionID: "2.0.0", SemVer: "2.1.0", IsImmutable: true}
	if err := tStore.RegisterVersion(ctx, tCross); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: tool cross-field collision must fail, got %v", err)
	}
	tV1 := tV2.Clone()
	tV1.Version = VersionInfo{VersionID: "1.0.0-tid", SemVer: "1.0.0", IsImmutable: true}
	if err := tStore.RegisterVersion(ctx, tV1); err != nil {
		t.Fatalf("register historical tool v1: %v", err)
	}
	latestT, _ := tStore.Get(ctx, "tenant-alpha", "tool-ord")
	if latestT == nil || latestT.Version.SemVer != "2.0.0" {
		t.Fatalf("P1-5 regression: backfilling tool 1.0.0 regressed latest pointer to %+v", latestT)
	}
	tV10 := tV2.Clone()
	tV10.FunctionalState = ToolStateDraft
	tV10.Version = VersionInfo{VersionID: "10.0.0-tid", SemVer: "10.0.0", IsImmutable: false}
	if err := tStore.RegisterVersion(ctx, tV10); err != nil {
		t.Fatalf("register tool v10 draft: %v", err)
	}
	tV11 := tV2.Clone()
	tV11.FunctionalState = ToolStateDraft
	tV11.Version = VersionInfo{VersionID: "11.0.0-tid", SemVer: "11.0.0", IsImmutable: false}
	if err := tStore.RegisterVersion(ctx, tV11); err != nil {
		t.Fatalf("register tool v11 draft: %v", err)
	}
	if _, err := tStore.UpdateDraft(ctx, "tenant-alpha", "tool-ord", func(td *ToolDefinition) error {
		td.Version.VersionID = "10.0.0"
		return nil
	}); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("P1-3 regression: draft-vs-draft cross-field collision in Tool.UpdateDraft must fail, got %v", err)
	}
	tList, err := tStore.ListVersions(ctx, "tenant-alpha", "tool-ord")
	if err != nil || len(tList) != 4 || tList[0].Version.SemVer != "1.0.0" || tList[1].Version.SemVer != "2.0.0" || tList[2].Version.SemVer != "10.0.0" || tList[3].Version.SemVer != "11.0.0" {
		t.Fatalf("P3-1 regression: Tool ListVersions must sort by SemVer, got err=%v list=%+v", err, tList)
	}

	cV2 := sampleOutputContract("tenant-alpha", "")
	cV2.ToolID = "tool-ord"
	cV2.ToolVersion = "2.0.0"
	if err := cStore.Put(ctx, cV2); err != nil {
		t.Fatalf("cStore.Put v2: %v", err)
	}
	cRebind := cV2
	cRebind.EnvironmentID = "env-dev"
	cRebind.ToolVersion = "3.0.0"
	if err := cStore.Put(ctx, cRebind); !errors.Is(err, ErrInvalidOutputContract) {
		t.Fatalf("P2-2 regression: output contract '' -> 'env-dev' rebinding must fail, got %v", err)
	}
	cV1 := cV2
	cV1.ToolVersion = "1.0.0"
	if err := cStore.Put(ctx, cV1); err != nil {
		t.Fatalf("cStore.Put historical v1: %v", err)
	}
	cV10 := cV2
	cV10.ToolVersion = "10.0.0"
	if err := cStore.Put(ctx, cV10); err != nil {
		t.Fatalf("cStore.Put v10: %v", err)
	}
	latestC, _ := cStore.Get(ctx, "tenant-alpha", "tool-ord")
	if latestC == nil || latestC.ToolVersion != "10.0.0" {
		t.Fatalf("P1-5 regression: expected output contract latest to advance to 10.0.0 and not regress to 1.0.0, got %+v", latestC)
	}
	// Backfilling 1.5.0 after 10.0.0 must keep latest at 10.0.0.
	cV15 := cV2
	cV15.ToolVersion = "1.5.0"
	if err := cStore.Put(ctx, cV15); err != nil {
		t.Fatalf("cStore.Put historical v1.5: %v", err)
	}
	latestC2, _ := cStore.Get(ctx, "tenant-alpha", "tool-ord")
	if latestC2 == nil || latestC2.ToolVersion != "10.0.0" {
		t.Fatalf("P1-5 regression: backfilling 1.5.0 regressed contract latest to %+v", latestC2)
	}
	cList, err := cStore.ListVersions(ctx, "tenant-alpha", "tool-ord")
	if err != nil || len(cList) != 4 || cList[0].ToolVersion != "1.0.0" || cList[1].ToolVersion != "1.5.0" || cList[2].ToolVersion != "2.0.0" || cList[3].ToolVersion != "10.0.0" {
		t.Fatalf("P3-1 regression: OutputContract ListVersions must sort by SemVer, got err=%v list=%+v", err, cList)
	}

	// P2-1 + P2-2 + P3-1: Auth before version validation, control-rune & path-traversal rejection in isPinnedToolVersion,
	// uniform 404 on invalid toolID in ListToolVersions, and mismatched ToolID filtering.
	if _, errEnv := svc.InspectToolOutputContractVersion(ctx, &noPerm, "tenant-alpha", "tool-dns-lookup", "latest", "c-auth-first"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("P2-1 regression: unauthorized caller with invalid toolVersion must receive 403 before 400, got %v", errEnv)
	}
	if _, errEnv := svc.InspectToolOutputContractVersion(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "1.2.0\n", "c-ctrl-ver"); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("P2-1 regression: raw control rune in toolVersion must be rejected with 400, got %v", errEnv)
	}
	toolSvc := NewDefaultToolService(tStore)
	if _, err := toolSvc.InspectToolVersion(ctx, &mgr, "tenant-alpha", "tool-ord", "2.0.0\n"); err == nil {
		t.Fatal("P2-1 regression: InspectToolVersion must reject raw control rune in version")
	}
	if _, err := toolSvc.ListToolVersions(ctx, &mgr, "tenant-alpha", "bad/tool\x00"); err == nil {
		t.Fatal("P2-1 regression: invalid toolID in ListToolVersions must fail")
	} else if errEnv, ok := err.(*ErrorEnvelope); !ok || errEnv.HTTPStatus != 404 {
		t.Fatalf("P2-1 regression: invalid toolID in ListToolVersions must return uniform 404 (not 500), got %+v", err)
	}
	for _, badVer := range []string{"1.0.0\n", "1.0.0/../../etc", "1.0.0\\x", "1..0", strings.Repeat("a", maxStoreIdentifierLen+1)} {
		if isPinnedToolVersion(badVer) {
			t.Fatalf("P2-2 regression: isPinnedToolVersion accepted unsafe version %q", badVer)
		}
	}
	// P3-1: Misbehaving store returning mismatched ToolID must be filtered out with uniform 404.
	wrongContract := sampleOutputContract("tenant-alpha", "env-dev")
	wrongContract.ToolID = "other-tool"
	mismatchSvc := NewDefaultToolOutputService(mismatchedIDOutputStore{contract: wrongContract}, tStore)
	if _, errEnv := mismatchSvc.InspectToolOutputContract(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "c-mm-1"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("P3-1 regression: mismatched contract.ToolID must return 404, got %v", errEnv)
	}
	if _, errEnv := mismatchSvc.ListToolOutputContractVersions(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "c-mm-2"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("P3-1 regression: mismatched contract.ToolID in List must return 404, got %v", errEnv)
	}

	// Codex P2 #1: Canonical provenance must be verified BEFORE display redaction so legitimate calls whose
	// normalized InputRefs/RuntimeSource match built-in or RawSecrets redaction patterns verify against the owner,
	// while the emitted ToolExecutionOutcome and JSON strictly redact the sensitive values.
	synthProvVal := "SYNTH_CANONICAL_" + "TOK_VAL_7711"
	canonicalInputRef := "input-ref-token=" + synthProvVal
	canonicalRuntime := "worker-token=" + synthProvVal
	var observedReq ToolCallVerificationRequest
	exactOwnerVerifier := stubFuncToolCallVerifier(func(_ context.Context, req ToolCallVerificationRequest) (ToolCallVerificationResult, error) {
		observedReq = req
		if req.RuntimeSource != canonicalRuntime || len(req.InputRefs) != 1 || req.InputRefs[0] != canonicalInputRef {
			return ToolCallVerificationResult{Verified: false, CallExists: false, Reason: "redacted provenance reached verifier"}, nil
		}
		return ToolCallVerificationResult{
			Verified: true, CallExists: true, ResultAttested: true, AttestedOutputDigest: req.OutputDigest, ReceiptID: "rcpt-canonical", CallID: req.CallID,
			ToolID: req.ToolID, ToolVersion: req.ToolVersion, TenantID: req.TenantID, EnvironmentID: req.EnvironmentID,
			CallerPrincipalID: req.CallerPrincipalID, RuntimeSource: canonicalRuntime,
			CorrelationID: req.CorrelationID, InputRefs: []string{canonicalInputRef}, TraceRef: "trace-canonical-unredacted",
		}, nil
	})
	svc.WithToolCallProvenanceVerifier(exactOwnerVerifier)
	pCanon := sampleProvenance("tenant-alpha", "env-dev", "corr-codex-p2-1")
	pCanon.RuntimeSource = canonicalRuntime
	pCanon.InputRefs = []string{canonicalInputRef}
	outCanon, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		RawSecrets: []string{synthProvVal},
		Provenance: pCanon,
	}, nil)
	if errEnv != nil || !outCanon.ProvenanceVerified {
		t.Fatalf("Codex P2 #1 regression: verifier must receive canonical unredacted provenance, got err=%v observed=%+v", errEnv, observedReq)
	}
	canonJSON, mErr := json.Marshal(*outCanon)
	if mErr != nil {
		t.Fatalf("marshal outCanon: %v", mErr)
	}
	if strings.Contains(string(canonJSON), synthProvVal) || strings.Contains(outCanon.Provenance.RuntimeSource, synthProvVal) || strings.Contains(outCanon.Provenance.InputRefs[0], synthProvVal) {
		t.Fatalf("Codex P2 #1 regression: emitted outcome or JSON leaked unredacted provenance secret: %s", canonJSON)
	}
	if _, linkErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-codex-1", Outcome: outCanon,
	}); linkErr != nil {
		t.Fatalf("Codex P2 #1 regression: sealed redacted outcome must remain linkable: %v", linkErr)
	}

	// Codex P2 #2: compareVersionStrings must define a strict transitive total order across mixed SemVer and opaque
	// pinned identifiers (e.g., 2.0.0, 10.0.0, 15-release, 1.0.0+a, 1.0.0+b, alpha-1).
	mixedVersions := []string{"10.0.0", "15-release", "2.0.0", "1.0.0+b", "1.0.0+a", "alpha-1", "1.0.0-rc.1"}
	for _, a := range mixedVersions {
		if compareVersionStrings(a, a) != 0 {
			t.Fatalf("Codex P2 #2 regression: compareVersionStrings(%q, %q) != 0", a, a)
		}
		for _, b := range mixedVersions {
			ab := compareVersionStrings(a, b)
			ba := compareVersionStrings(b, a)
			if ab != -ba {
				t.Fatalf("Codex P2 #2 regression: asymmetry for (%q, %q): %d vs %d", a, b, ab, ba)
			}
			for _, c := range mixedVersions {
				bc := compareVersionStrings(b, c)
				ac := compareVersionStrings(a, c)
				if ab < 0 && bc < 0 && ac >= 0 {
					t.Fatalf("Codex P2 #2 regression: non-transitive cycle %q < %q < %q but cmp(%q,%q)=%d", a, b, c, a, c, ac)
				}
			}
		}
	}
	// Verify deterministic ListVersions across mixed opaque & SemVer entries on OutputContractStore.
	mixStore := NewInMemoryToolOutputContractStore()
	for _, ver := range []string{"2.0.0", "15-release", "10.0.0", "alpha-1"} {
		mc := sampleOutputContract("tenant-alpha", "env-dev")
		mc.ToolID = "tool-mix"
		mc.ToolVersion = ver
		if err := mixStore.Put(ctx, mc); err != nil {
			t.Fatalf("mixStore.Put(%s): %v", ver, err)
		}
	}
	mixList, err := mixStore.ListVersions(ctx, "tenant-alpha", "tool-mix")
	if err != nil || len(mixList) != 4 ||
		mixList[0].ToolVersion != "15-release" || mixList[1].ToolVersion != "alpha-1" ||
		mixList[2].ToolVersion != "2.0.0" || mixList[3].ToolVersion != "10.0.0" {
		t.Fatalf("Codex P2 #2 regression: expected deterministic total order [15-release, alpha-1, 2.0.0, 10.0.0], got err=%v list=%+v", err, mixList)
	}
}

type stubFuncToolCallVerifier func(context.Context, ToolCallVerificationRequest) (ToolCallVerificationResult, error)

func (f stubFuncToolCallVerifier) VerifyToolCall(ctx context.Context, req ToolCallVerificationRequest) (ToolCallVerificationResult, error) {
	return f(ctx, req)
}
