package studiocatalog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCAPSTD005_Adversarial_NonPromotionGuards(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-np"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}
	base := func() RawTechnicalOutputInput {
		return RawTechnicalOutputInput{
			State:          ToolExecStateComplete,
			StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
			Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-np-1"),
		}
	}

	// Flag auto-promotion rejected.
	in1 := base()
	in1.RequestAutoPromotion = true
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", in1, nil); errEnv == nil || errEnv.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("expected auto-promotion-forbidden for RequestAutoPromotion, got %v", errEnv)
	}
	// ClaimedOutcomeType rejected for Govern Result / Evidence / Finding / Incident.
	for _, claim := range []string{"govern-result", "Evidence", "finding", "auto_incident", "final-verdict"} {
		in2 := base()
		in2.ClaimedOutcomeType = claim
		if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", in2, nil); errEnv == nil || errEnv.Code != ErrorCodeAutoPromotionForbidden {
			t.Fatalf("expected auto-promotion-forbidden for claim %q, got %v", claim, errEnv)
		}
	}
	// Nested promotion directive in map[string]any, map[string]string, and slice rejected; explicit false allowed.
	for _, payload := range []map[string]any{
		{"records": []string{"1.1.1.1"}, "meta": map[string]any{"create_evidence": true}},
		{"records": []string{"1.1.1.1"}, "tags": map[string]string{"auto_promote_to": "incident"}},
		{"records": []any{map[string]any{"create_finding": 1}}},
	} {
		in3 := base()
		in3.StructuredData = payload
		if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", in3, nil); errEnv == nil || errEnv.Code != ErrorCodeAutoPromotionForbidden {
			t.Fatalf("expected auto-promotion-forbidden for nested payload %v, got %v", payload, errEnv)
		}
	}
	inFalse := base()
	inFalse.ClaimedOutcomeType = "technical-only"
	inFalse.StructuredData = map[string]any{"records": []string{"1.1.1.1"}, "create_finding": false, "auto_promote_to": "none", "promote_to_result": nil}
	out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", inFalse, nil)
	if errEnv != nil {
		t.Fatalf("explicit false promotion marker should not reject: %v", errEnv)
	}

	// Tampering outcome struct fields in Go before MarshalJSON / String / GoString cannot forge promotion.
	out.AutoPromoted = true
	out.BusinessOutcomeClaimed = true
	out.ConsumerQualificationRequired = false
	out.QualificationStatus = "govern-result-verified"
	rawJSON, err := json.Marshal(*out)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(rawJSON), `"auto_promoted":false`) || !strings.Contains(string(rawJSON), `"qualification_status":"technical-only-unqualified"`) {
		t.Fatalf("MarshalJSON failed to clamp non-promotion invariants: %s", string(rawJSON))
	}
	if !strings.Contains(out.String(), "auto_promoted=false") || out.GoString() != out.String() {
		t.Fatalf("String/GoString failed non-promotion invariant: %s", out.String())
	}

	// Requalify / AutoCreate on PrepareConsumerOutputLink rejected.
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "govern", TargetObjectRef: "res-1", Outcome: out, RequalifyAs: "Result",
	}); lErr == nil || lErr.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("expected auto-promotion-forbidden on link requalification, got %v", lErr)
	}
	// Artifact claiming promoted business object rejected.
	inArt := base()
	inArt.ArtifactRefs = []OutputArtifactRef{{RefID: "a1", Kind: "govern-result", TenantID: "tenant-alpha", EnvironmentID: "env-dev"}}
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", inArt, nil); errEnv == nil || errEnv.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("expected auto-promotion-forbidden on artifact kind, got %v", errEnv)
	}
}

func TestCAPSTD005_Adversarial_SecretRedactionAndValueReceivers(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-sec"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}
	synthRaw := "SYNTH_SUPER_OPAQUE_VAL_9981"
	synthBearer := "SYNTHBEARERTOKEN9981"
	synthKey := "sk-SYNTHKEYVALUE9981"
	secRef := NewSecretReference("sec-ref-1", "tenant-alpha", "env-dev", "api-key")
	var nilSec *SecretReference
	prov := sampleProvenance("tenant-alpha", "env-dev", "corr-sec-1")
	prov.InputRefs = []string{"password=SYNTH_PW_1", "raw=" + synthRaw}

	out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:      ToolExecStateWarning,
		RawSecrets: []string{synthRaw},
		StructuredData: map[string]any{
			"records":      []string{"ok", "Authorization: Bearer " + synthBearer, synthRaw},
			"auth_hint":    "SYNTH_DECLARED_SENSITIVE",
			"api-token":    "SYNTH_HYPHEN_SECRET",
			"nested_map":   map[string]any{"client_secret": "SYNTH_NESTED_SECRET", "note": "key=" + synthKey, "sec_val": *secRef, "sec_ptr": secRef, "sec_nil": nilSec},
			"string_pairs": map[string]string{"private-key": "SYNTH_PRIV", "info": "token=SYNTH_INLINE_TOK"},
			"any_slice":    []any{synthRaw, 42},
		},
		HumanSummary: "Failed header Bearer " + synthBearer + " and " + synthRaw,
		ArtifactRefs: []OutputArtifactRef{{RefID: "art-secret-id", Kind: "log-bundle", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Restricted: true}},
		Warnings:     []TechnicalWarning{{Code: "W1", Message: "api_key=SYNTH_WARN_KEY " + synthKey}},
		Error:        &ExecutionError{Code: "ERR_AUTH", Message: "rejected " + synthRaw + " password=SYNTH_ERR_PW"},
		Provenance:   prov,
	}, nil)
	if errEnv != nil {
		t.Fatalf("evaluate failed: %v", errEnv)
	}
	blobBytes, err := json.Marshal(*out)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	exp, errEnv := svc.ExplainToolError(ctx, &reader, "tenant-alpha", out, nil)
	if errEnv != nil {
		t.Fatalf("explain failed: %v", errEnv)
	}
	expBytes, _ := json.Marshal(*exp)
	combined := string(blobBytes) + "\n" + out.String() + "\n" + string(expBytes)
	for _, needle := range []string{
		synthRaw, synthBearer, synthKey, "SYNTH_DECLARED_SENSITIVE", "SYNTH_HYPHEN_SECRET",
		"SYNTH_NESTED_SECRET", "SYNTH_PRIV", "SYNTH_INLINE_TOK", "SYNTH_WARN_KEY", "SYNTH_ERR_PW", "SYNTH_PW_1", "art-secret-id",
	} {
		if strings.Contains(combined, needle) {
			t.Fatalf("secret leakage detected for synthetic needle %q in output:\n%s", needle, combined)
		}
	}
}

func TestCAPSTD005_Adversarial_IsolationProvenanceAndAntiOracle(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-iso"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}

	// Nil caller, missing manage/read perm, wildcard env, MSSP active-tenant mismatch.
	if _, errEnv := svc.InspectToolOutputContract(ctx, nil, "tenant-alpha", "tool-dns-lookup", "c"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 for nil caller, got %v", errEnv)
	}
	if _, errEnv := svc.RegisterOutputContract(ctx, &reader, sampleOutputContract("tenant-alpha", "env-dev"), "c"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 when non-manager registers contract, got %v", errEnv)
	}
	noPerm := NewAuthContext("np", "tenant-alpha", []string{"tenant-alpha"}).WithEnvironment("env-dev")
	if _, errEnv := svc.InspectToolOutputContract(ctx, &noPerm, "tenant-alpha", "tool-dns-lookup", "c"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 without library read perm, got %v", errEnv)
	}
	wildEnv := reader.WithEnvironment("*")
	if _, errEnv := svc.InspectToolOutputContract(ctx, &wildEnv, "tenant-alpha", "tool-dns-lookup", "c"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for wildcard env, got %v", errEnv)
	}
	wildAuthEnv := reader.WithEnvironment("env-dev", "*")
	if _, errEnv := svc.InspectToolOutputContract(ctx, &wildAuthEnv, "tenant-alpha", "tool-dns-lookup", "c"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for wildcard authorized_environments, got %v", errEnv)
	}
	mssp := NewAuthContext("mssp", "tenant-alpha", []string{"tenant-alpha", "tenant-bravo"}, PermStudioLibraryRead).WithEnvironment("env-dev")
	if _, errEnv := svc.InspectToolOutputContract(ctx, &mssp, "tenant-bravo", "tool-dns-lookup", "c"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for MSSP non-active tenant, got %v", errEnv)
	}

	// Cross-environment Inspect returns uniform 404 (same code as missing tool).
	prodReader := NewAuthContext("a-prod", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-prod")
	eCrossEnv, _ := svc.InspectToolOutputContract(ctx, &prodReader, "tenant-alpha", "tool-dns-lookup", "c1")
	_ = eCrossEnv
	_, errCross := svc.InspectToolOutputContract(ctx, &prodReader, "tenant-alpha", "tool-dns-lookup", "c1")
	_, errMiss := svc.InspectToolOutputContract(ctx, &prodReader, "tenant-alpha", "non-existent", "c2")
	if errCross == nil || errMiss == nil || errCross.HTTPStatus != 404 || errCross.Code != errMiss.Code {
		t.Fatalf("expected uniform 404 anti-oracle, got cross=%v miss=%v", errCross, errMiss)
	}

	// Register mismatched tool version/env against ToolStore rejected.
	wrongVer := sampleOutputContract("tenant-alpha", "env-dev")
	wrongVer.ToolVersion = "9.9.9"
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, wrongVer, "cv"); errEnv == nil || errEnv.Code != ErrorCodeToolVersionMismatch {
		t.Fatalf("expected tool-version-mismatch against ToolStore, got %v", errEnv)
	}
	unscopedMgr := NewAuthContext("m", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioArtifactManage)
	wrongEnv := sampleOutputContract("tenant-alpha", "env-prod")
	if _, errEnv := svc.RegisterOutputContract(ctx, &unscopedMgr, wrongEnv, "ce"); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked against ToolStore env, got %v", errEnv)
	}

	// Missing correlation ID fails explicitly; version mismatch, digest mismatch, bad timestamps, bad state, bad freshness rejected.
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, Provenance: sampleProvenance("tenant-alpha", "env-dev", "   "),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeMissingCorrelation {
		t.Fatalf("expected missing-correlation-id, got %v", errEnv)
	}
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: "unknown-state", Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-st"),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidExecutionState {
		t.Fatalf("expected invalid-execution-state, got %v", errEnv)
	}
	badVerProv := sampleProvenance("tenant-alpha", "env-dev", "c-ver")
	badVerProv.ToolVersion = "2.0.0"
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, Provenance: badVerProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeToolVersionMismatch {
		t.Fatalf("expected tool-version-mismatch, got %v", errEnv)
	}
	badDigProv := sampleProvenance("tenant-alpha", "env-dev", "c-dig")
	badDigProv.OutputDigest = "sha256:" + strings.Repeat("0", 64)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}}, Provenance: badDigProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("expected output-digest-mismatch, got %v", errEnv)
	}
	badTimeProv := sampleProvenance("tenant-alpha", "env-dev", "c-tm")
	badTimeProv.CompletedAt = badTimeProv.StartedAt.Add(-time.Second)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, Provenance: badTimeProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input for inverted timestamps, got %v", errEnv)
	}
	badFreshProv := sampleProvenance("tenant-alpha", "env-dev", "c-fr")
	badFreshProv.FreshnessStatus = "realtime-guaranteed"
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, Provenance: badFreshProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input for bogus freshness_status, got %v", errEnv)
	}
	// Cross-tenant and cross-env artifact rejection + mixed unscoped artifacts + cyclic StructuredData.
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:        ToolExecStateComplete,
		ArtifactRefs: []OutputArtifactRef{{RefID: "a1", Kind: "log", TenantID: "tenant-bravo", EnvironmentID: "env-dev"}},
		Provenance:   sampleProvenance("tenant-alpha", "env-dev", "c-art-t"),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for foreign-tenant artifact, got %v", errEnv)
	}
	inlineUnscoped := sampleOutputContract("tenant-alpha", "")
	inlineUnscoped.SupportsPartial = false
	unscopedReader := NewAuthContext("u", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStatePartial,
		ArtifactRefs: []OutputArtifactRef{
			{RefID: "a1", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-dev"},
			{RefID: "a2", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-prod"},
		},
		Provenance: sampleProvenance("tenant-alpha", "", "c-art-mix"),
	}, &inlineUnscoped); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for mixed unscoped artifact envs, got %v", errEnv)
	}
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: cyclic, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-cyc"),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input for cyclic StructuredData, got %v", errEnv)
	}
	// Inline contract toolID mismatch and SupportsArtifacts=false.
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "other-tool", RawTechnicalOutputInput{
		State: ToolExecStatePartial, Provenance: sampleProvenance("tenant-alpha", "", "c-id-mis"),
	}, &inlineUnscoped); errEnv == nil || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected invalid-output-contract for inline toolID mismatch, got %v", errEnv)
	}
	noArt := inlineUnscoped.Clone()
	noArt.SupportsArtifacts = false
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:        ToolExecStatePartial,
		ArtifactRefs: []OutputArtifactRef{{RefID: "a1", Kind: "log", TenantID: "tenant-alpha"}},
		Provenance:   sampleProvenance("tenant-alpha", "", "c-no-art"),
	}, &noArt); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input when supports_artifacts=false, got %v", errEnv)
	}

	// Undeclared partial output still preserves payload with warning issue.
	pProv := sampleProvenance("tenant-alpha", "", "c-undec-part")
	pProv.FreshnessStatus = ""
	undecOut, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStatePartial, StructuredData: map[string]any{"resolver_note": "partial"}, Provenance: pProv,
	}, &inlineUnscoped)
	if errEnv != nil || !undecOut.PartialPreserved || undecOut.Provenance.FreshnessStatus != "unknown" || len(undecOut.ValidationIssues) < 2 {
		t.Fatalf("expected undeclared partial preserved with warning issues, got err=%v out=%+v", errEnv, undecOut)
	}

	// Cross-tenant/env consumer link, missing consumer permission, unsupported product, typed-nil stores.
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &unscopedReader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", TargetProduct: "govern", TargetObjectRef: "r-1", Outcome: undecOut,
	}); lErr == nil || lErr.HTTPStatus != 403 {
		t.Fatalf("expected 403 when lacking perm.govern.result.read, got %v", lErr)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-prod", TargetProduct: "studio", TargetObjectRef: "s-1", Outcome: undecOut,
	}); lErr == nil || lErr.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked on cross-env link, got %v", lErr)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &unscopedReader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", TargetProduct: "unknown-prod", TargetObjectRef: "s-1", Outcome: undecOut,
	}); lErr == nil || lErr.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input on unsupported consumer product, got %v", lErr)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &unscopedReader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", TargetProduct: "studio", TargetObjectRef: "*", Outcome: undecOut,
	}); lErr == nil || lErr.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input on wildcard target_object_ref, got %v", lErr)
	}
	var typedNilContracts *InMemoryToolOutputContractStore
	var typedNilTools *InMemoryToolStore
	nilSvc := NewDefaultToolOutputService(typedNilContracts, typedNilTools)
	if _, errEnv := nilSvc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "c-nil"); errEnv == nil || errEnv.HTTPStatus != 500 {
		t.Fatalf("expected 500 for nil contract store, got %v", errEnv)
	}
	// Cross-tenant contract in ValidateToolOutputContract flagged.
	foreignContract := sampleOutputContract("tenant-bravo", "env-prod")
	if vRes, errEnv := svc.ValidateToolOutputContract(ctx, &reader, "tenant-alpha", &foreignContract, "c-ft"); errEnv != nil || vRes.Valid {
		t.Fatalf("expected invalid result for cross-tenant/env contract validation, got err=%v res=%+v", errEnv, vRes)
	}
	// Performance budget sanity check (< 5ms per evaluation, matching E10-STD-005A-OUTPUT manifest).
	validIn := RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"records": []string{"93.184.216.34"}},
		Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-perf"),
	}
	start := time.Now()
	const iterations = 50
	for i := 0; i < iterations; i++ {
		if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", validIn, nil); errEnv != nil {
			t.Fatalf("perf iteration %d failed: %v", i, errEnv)
		}
	}
	if avg := time.Since(start) / iterations; avg >= 5*time.Millisecond {
		t.Fatalf("average EvaluateTechnicalOutcome latency %v exceeded 5ms manifest budget", avg)
	}
}
