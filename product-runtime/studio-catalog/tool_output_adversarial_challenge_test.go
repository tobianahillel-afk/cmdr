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
	partialUnscopedProv := func(corr string) ToolCallProvenance {
		p := sampleProvenance("tenant-alpha", "", corr)
		p.ObservedAt = p.CompletedAt
		p.CompletedAt = time.Time{}
		return p
	}
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStatePartial,
		ArtifactRefs: []OutputArtifactRef{
			{RefID: "a1", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-dev"},
			{RefID: "a2", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-prod"},
		},
		Provenance: partialUnscopedProv("c-art-mix"),
	}, &inlineUnscoped); errEnv == nil || errEnv.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked for mixed unscoped artifact envs, got %v", errEnv)
	}
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: cyclic, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-cyc"),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("expected fail-closed auto-promotion-forbidden for cyclic StructuredData, got %v", errEnv)
	}
	// Inline contract toolID mismatch and SupportsArtifacts=false.
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "other-tool", RawTechnicalOutputInput{
		State: ToolExecStatePartial, Provenance: partialUnscopedProv("c-id-mis"),
	}, &inlineUnscoped); errEnv == nil || errEnv.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected invalid-output-contract for inline toolID mismatch, got %v", errEnv)
	}
	noArt := inlineUnscoped.Clone()
	noArt.SupportsArtifacts = false
	if _, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:        ToolExecStatePartial,
		ArtifactRefs: []OutputArtifactRef{{RefID: "a1", Kind: "log", TenantID: "tenant-alpha"}},
		Provenance:   partialUnscopedProv("c-no-art"),
	}, &noArt); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input when supports_artifacts=false, got %v", errEnv)
	}

	// Undeclared partial output still preserves payload with warning issue.
	pProv := partialUnscopedProv("c-undec-part")
	pProv.FreshnessStatus = ""
	undecOut, errEnv := svc.EvaluateTechnicalOutcome(ctx, &unscopedReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStatePartial, StructuredData: map[string]any{"resolver_note": "partial"}, Provenance: pProv,
	}, &inlineUnscoped)
	if errEnv != nil || !undecOut.PartialPreserved || undecOut.Provenance.FreshnessStatus != "unknown" || len(undecOut.ValidationIssues) < 2 {
		t.Fatalf("expected undeclared partial preserved with warning issues, got err=%v out=%+v", errEnv, undecOut)
	}

	// Caller-draft inline outcomes MUST be rejected by PrepareConsumerOutputLink (P1-4).
	if undecOut.ContractAuthority != ContractAuthorityCallerDraft || undecOut.ValidationMode != ValidationModeDraftPreview {
		t.Fatalf("expected caller-draft/draft-preview on inline contract outcome, got %+v", undecOut)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &unscopedReader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", TargetProduct: "studio", TargetObjectRef: "s-1", Outcome: undecOut,
	}); lErr == nil || lErr.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("expected caller-draft outcome rejected by PrepareConsumerOutputLink, got %v", lErr)
	}

	// Canonical outcome for link authorization & input validation checks.
	canonOut, cErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-canon-link"),
	}, nil)
	if cErr != nil || canonOut.ContractAuthority != ContractAuthorityCanonicalStore {
		t.Fatalf("expected canonical-store outcome, got err=%v out=%+v", cErr, canonOut)
	}
	baseDevReader := NewAuthContext("bd", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev", "env-dev")
	for _, prod := range []string{"govern", "investigate", "command"} {
		if _, lErr := svc.PrepareConsumerOutputLink(ctx, &baseDevReader, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: prod, TargetObjectRef: "r-1", Outcome: canonOut,
		}); lErr == nil || lErr.HTTPStatus != 403 {
			t.Fatalf("expected 403 for %s link lacking target permission, got %v", prod, lErr)
		}
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-prod", TargetProduct: "studio", TargetObjectRef: "s-1", Outcome: canonOut,
	}); lErr == nil || lErr.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("expected cross-scope-blocked on cross-env link, got %v", lErr)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "unknown-prod", TargetObjectRef: "s-1", Outcome: canonOut,
	}); lErr == nil || lErr.Code != ErrorCodeInvalidInput {
		t.Fatalf("expected invalid-input on unsupported consumer product, got %v", lErr)
	}
	if _, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "studio", TargetObjectRef: "*", Outcome: canonOut,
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

type customSecretString string

type nestedOutputStruct struct {
	Password   string `json:"password"`
	AuthHint   string `json:"auth_hint"`
	TraceField string `json:"internal_trace"`
	Note       string `json:"note"`
	Ignored    string `json:"-"`
}

type promoStruct struct {
	CreateGovernResult bool `json:"createGovernResult"`
}

func TestCAPSTD005_Adversarial_L2Round1Regressions(t *testing.T) {
	ctx := context.Background()
	svc, _, tStore, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-r1"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}

	// P1-1 + P1-2 + P1-3: Reflection sanitization on nested typed slices/maps/pointers/defined strings/structs,
	// recursive propagation of sensitiveFields & restrictedFields, extended regex patterns, descending rawSecrets sort,
	// auxiliary field scrubbing, and ErrorExplanation.GoString().
	ptrVal := "client_secret=SYNTH_CLIENT_SEC_1 access_token=SYNTH_ACC_TOK_1"
	prov := sampleProvenance("tenant-alpha", "env-dev", "corr-reflect")
	prov.CallID = "call-sk-proj-SYNTHPROJSECRET9981"
	prov.RuntimeSource = "https://svc:SYNTH_URL_PASS@dns.internal"
	out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:      ToolExecStateWarning,
		RawSecrets: []string{"SYNTHPRE", "SYNTHPRE_LONGER_SUFFIX"},
		StructuredData: map[string]any{
			"records":   []string{"ok"},
			"AUTH_HINT": "SYNTH_UPPER_HINT",
			"typed_slice_map": []map[string]any{
				{"auth_hint": "SYNTH_NESTED_DECL_SENS", "internal_trace": "SYNTH_NESTED_RESTRICTED"},
			},
			"typed_str": customSecretString(`{"password":"SYNTH_JSON_PW_1","token":"SYNTH_JSON_TOK_1"}`),
			"str_ptr":   &ptrVal,
			"arr_sec":   [1]string{"SYNTHPRE_LONGER_SUFFIX"},
			"sec_slice": []SecretReference{*NewSecretReference("s-1", "tenant-alpha", "env-dev", "api-key")},
			"struct_val": nestedOutputStruct{
				Password:   "SYNTH_STRUCT_PW",
				AuthHint:   "SYNTH_STRUCT_HINT",
				TraceField: "SYNTH_STRUCT_TRACE",
				Note:       "Authorization: Basic SYNTH_BASIC_B64; Authorization: Token SYNTH_TOK_HDR; db_password=SYNTH_DB_PW",
				Ignored:    "SYNTH_IGNORED_JSON",
			},
		},
		ArtifactRefs: []OutputArtifactRef{
			{RefID: "art-inv-1", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Owner: "Investigate", Restricted: true},
			{RefID: "art-token=SYNTH_ART_TOK", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Owner: "Studio"},
		},
		Warnings: []TechnicalWarning{
			{Code: "technical-output-stale", Message: "already marked stale", Stale: true},
			{Code: "W_sk-proj-SYNTHWARNCODE9", Field: "token=SYNTH_WARN_FIELD", Message: "note"},
		},
		Error:      &ExecutionError{Code: "E_SYNTHPRE_LONGER_SUFFIX", Category: "password=SYNTH_ERR_CAT", Message: "err"},
		Provenance: prov,
	}, nil)
	if errEnv != nil {
		t.Fatalf("evaluate failed: %v", errEnv)
	}
	// P3-4: no duplicate technical-output-stale warning appended.
	staleCount := 0
	for _, w := range out.Warnings {
		if w.Code == "technical-output-stale" {
			staleCount++
		}
	}
	if staleCount != 1 {
		t.Fatalf("P3-4 regression: expected 1 technical-output-stale warning, got %d", staleCount)
	}
	// P1-2 + P3-1: post-emit tampering of MaskedFields, RestrictedFields, AUTH_HINT, internal_trace, ContractAuthority, State clamped in MarshalJSON.
	out.MaskedFields = nil
	out.RestrictedFields = nil
	out.StructuredOutput["AUTH_HINT"] = "SYNTH_TAMPER_SENS"
	out.StructuredOutput["internal_trace"] = "SYNTH_TAMPER_RESTR"
	out.ContractAuthority = ContractAuthorityCallerDraft
	out.State = "forged-state"
	rawJSON, err := json.Marshal(*out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	jsonStr := string(rawJSON)
	if !strings.Contains(jsonStr, `"contract_authority":"canonical-store"`) || !strings.Contains(jsonStr, `"state":"warning"`) {
		t.Fatalf("MarshalJSON failed to clamp authority/state: %s", jsonStr)
	}
	exp, errEnv := svc.ExplainToolError(ctx, &reader, "tenant-alpha", &ToolExecutionOutcome{
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		State:      ToolExecStateFailed,
		Error:      &ExecutionError{Code: "DNS_TIMEOUT", Message: "client_secret=SYNTH_EXP_SEC"},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-exp"),
	}, &ToolOutputContract{
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-bravo", EnvironmentID: "env-dev",
		ErrorCatalog: []ErrorContractDefinition{{Code: "DNS_TIMEOUT", Category: "foreign-leak", Retryable: true}},
	})
	if errEnv != nil || exp.CatalogMatched || exp.Category == "foreign-leak" {
		t.Fatalf("P2-1/P2-5 regression: foreign-tenant error catalog matched in ExplainToolError: err=%v exp=%+v", errEnv, exp)
	}
	combined := jsonStr + "\n" + exp.GoString()
	for _, needle := range []string{
		"SYNTH_CLIENT_SEC_1", "SYNTH_ACC_TOK_1", "SYNTHPROJSECRET9981", "SYNTH_URL_PASS",
		"SYNTH_UPPER_HINT", "SYNTH_NESTED_DECL_SENS", "SYNTH_NESTED_RESTRICTED",
		"SYNTH_JSON_PW_1", "SYNTH_JSON_TOK_1", "LONGER_SUFFIX", "SYNTH_STRUCT_PW",
		"SYNTH_STRUCT_HINT", "SYNTH_STRUCT_TRACE", "SYNTH_BASIC_B64", "SYNTH_TOK_HDR",
		"SYNTH_DB_PW", "SYNTH_IGNORED_JSON", "art-inv-1", "SYNTH_ART_TOK",
		"SYNTHWARNCODE9", "SYNTH_WARN_FIELD", "SYNTH_ERR_CAT", "SYNTH_TAMPER_SENS",
		"SYNTH_TAMPER_RESTR", "SYNTH_EXP_SEC",
	} {
		if strings.Contains(combined, needle) {
			t.Fatalf("P1-1/2/3 regression: leaked %q in:\n%s", needle, combined)
		}
	}

	// P1-1 + P2-3: reflection auto-promotion rejection ([]map, struct, camelCase, non-allowlisted ClaimedOutcomeType, depth overflow).
	for _, badData := range []map[string]any{
		{"records": []string{"ok"}, "items": []map[string]any{{"create_govern_result": true}}},
		{"records": []string{"ok"}, "items": []map[string]string{{"autoPromote": "yes"}}},
		{"records": []string{"ok"}, "p": promoStruct{CreateGovernResult: true}},
	} {
		if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: badData, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-pr"),
		}, nil); e == nil || e.Code != ErrorCodeAutoPromotionForbidden {
			t.Fatalf("P1-1/P2-3 regression: promotion bypass accepted for %#v: %v", badData, e)
		}
	}
	if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, ClaimedOutcomeType: "compliance_pass",
		StructuredData: map[string]any{"records": []string{"ok"}}, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-cl"),
	}, nil); e == nil || e.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("P2-3 regression: non-allowlisted ClaimedOutcomeType accepted: %v", e)
	}
	deep := map[string]any{"leaf": "x"}
	for i := 0; i < maxOutputRecursionDepth+2; i++ {
		deep = map[string]any{"nest": deep}
	}
	if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: deep, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-dp"),
	}, nil); e == nil || e.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("P1-1 regression: excessive nesting depth did not fail closed: %v", e)
	}

	// P1-4: empty toolID rejected when inlineContract is provided.
	inl := sampleOutputContract("tenant-alpha", "env-dev")
	if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "", RawTechnicalOutputInput{
		State: ToolExecStateComplete, Provenance: sampleProvenance("tenant-alpha", "env-dev", "c-empty-id"),
	}, &inl); e == nil || e.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("P1-4 regression: blank toolID accepted with inline contract: %v", e)
	}

	// P1-5 + P2-3 + P3-3 + AUDIT-F/G: permanent A -> B -> A' version immutability on zero-value store
	// backed by versioned canonical ToolStore, while nil ToolStore fails closed (AUDIT-F).
	var zeroStore InMemoryToolOutputContractStore
	noToolSvc := NewDefaultToolOutputService(&zeroStore, nil)
	c1 := sampleOutputContract("tenant-alpha", "env-dev")
	c2 := sampleOutputContract("tenant-alpha", "env-dev")
	c2.ToolVersion = "1.3.0"
	if _, e := noToolSvc.RegisterOutputContract(ctx, &mgr, c1, "c-no-tool"); e == nil || e.HTTPStatus != 500 || e.Code != ErrorCodeInvalidOutputContract {
		t.Fatalf("AUDIT-F regression: expected nil ToolStore RegisterOutputContract to fail closed (500), got %v", e)
	}
	versionedTools := NewInMemoryToolStore()
	if err := versionedTools.RegisterVersion(ctx, &ToolDefinition{
		ID: "tool-dns-lookup", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		Name: "DNS Lookup", Purpose: "Resolve", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "v1.2.0", SemVer: "1.2.0", IsImmutable: true},
	}); err != nil {
		t.Fatalf("RegisterVersion v1.2.0: %v", err)
	}
	if err := versionedTools.RegisterVersion(ctx, &ToolDefinition{
		ID: "tool-dns-lookup", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		Name: "DNS Lookup", Purpose: "Resolve", FunctionalState: ToolStateAvailableReference,
		Version: VersionInfo{VersionID: "v1.3.0", SemVer: "1.3.0", IsImmutable: true},
	}); err != nil {
		t.Fatalf("RegisterVersion v1.3.0: %v", err)
	}
	versionedSvc := NewDefaultToolOutputService(&zeroStore, versionedTools).WithToolCallProvenanceVerifier(echoToolCallVerifier{})
	if _, e := versionedSvc.RegisterOutputContract(ctx, &mgr, c1, "c-v1"); e != nil {
		t.Fatalf("v1 register: %v", e)
	}
	if _, e := versionedSvc.RegisterOutputContract(ctx, &mgr, c2, "c-v2"); e != nil {
		t.Fatalf("v2 register: %v", e)
	}
	if _, e := versionedSvc.RegisterOutputContract(ctx, &mgr, c1, "c-v1-again"); e == nil || e.HTTPStatus != 409 {
		t.Fatalf("P1-5 regression: A->B->A' version overwrite allowed: %v", e)
	}
	for _, unpinned := range []string{"latest", "^1.2.0", "~1.2.0", ">=1.0.0", "1.*", "all"} {
		cu := sampleOutputContract("tenant-alpha", "env-dev")
		cu.ToolVersion = unpinned
		if res := DeterministicValidateToolOutputContract(&cu, "c-up"); res.Valid {
			t.Fatalf("P2-3 regression: unpinned tool_version %q accepted", unpinned)
		}
	}

	// P2-1: ExplainToolError rejects CRLF correlation_id and provenance tenant/env drift.
	badCorrProv := sampleProvenance("tenant-alpha", "env-dev", "corr\r\ninject")
	if _, e := svc.ExplainToolError(ctx, &reader, "tenant-alpha", &ToolExecutionOutcome{
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		State: ToolExecStateFailed, Provenance: badCorrProv,
	}, nil); e == nil || e.Code != ErrorCodeMissingCorrelation {
		t.Fatalf("P2-1 regression: CRLF correlation_id accepted in ExplainToolError: %v", e)
	}
	driftProv := sampleProvenance("tenant-bravo", "env-dev", "corr-ok")
	if _, e := svc.ExplainToolError(ctx, &reader, "tenant-alpha", &ToolExecutionOutcome{
		ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
		State: ToolExecStateFailed, Provenance: driftProv,
	}, nil); e == nil || e.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("P2-1 regression: provenance tenant drift accepted in ExplainToolError: %v", e)
	}

	// P2-2: PrepareConsumerOutputLink rejects correlation mismatch, works on zero-value service (s.now==nil),
	// and ConsumerOutputLinkRef.MarshalJSON clamps read_only/requalified/auto_promoted.
	canonOut, cErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-orig"),
	}, nil)
	if cErr != nil {
		t.Fatalf("canon eval: %v", cErr)
	}
	if _, e := (&DefaultToolOutputService{}).PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "studio", TargetObjectRef: "s-1",
		Outcome: canonOut, CorrelationID: "corr-different",
	}); e == nil || e.Code != ErrorCodeInvalidInput {
		t.Fatalf("P2-2 regression: mismatched request correlation_id accepted: %v", e)
	}
	link, lErr := (&DefaultToolOutputService{}).PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
		TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: "studio", TargetObjectRef: "s-1",
		Outcome: canonOut,
	})
	if lErr != nil {
		t.Fatalf("P2-2 regression: zero-value service link failed: %v", lErr)
	}
	link.ReadOnly = false
	link.Requalified = true
	link.AutoPromoted = true
	link.QualificationStatus = "forged"
	linkJSON, _ := json.Marshal(*link)
	if !strings.Contains(string(linkJSON), `"read_only":true`) || !strings.Contains(string(linkJSON), `"auto_promoted":false`) || link.GoString() != link.String() {
		t.Fatalf("P2-2 regression: ConsumerOutputLinkRef MarshalJSON failed to clamp: %s", string(linkJSON))
	}

	// P2-4 + P3-5: typed-nil required field triggers downgrade to partial; complete+error downgrades to failed with Valid=false; control rune in artifact rejected.
	var typedNilRecords []string
	tnOut, tnErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": typedNilRecords},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-tn"),
	}, nil)
	if tnErr != nil || tnOut.State != ToolExecStatePartial || tnOut.Valid {
		t.Fatalf("P2-4 regression: typed-nil required field accepted as complete: err=%v out=%+v", tnErr, tnOut)
	}
	errOnlyOut, eoErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Error:      &ExecutionError{Code: "DNS_TIMEOUT", Message: "timeout"},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-eo"),
	}, nil)
	if eoErr != nil || errOnlyOut.State != ToolExecStateFailed || errOnlyOut.Valid {
		t.Fatalf("P3-5 regression: complete+error downgrade left Valid=true: err=%v out=%+v", eoErr, errOnlyOut)
	}
	if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:        ToolExecStateComplete,
		ArtifactRefs: []OutputArtifactRef{{RefID: "a1", Kind: "log", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Owner: "Studio\nBad"}},
		Provenance:   sampleProvenance("tenant-alpha", "env-dev", "corr-actrl"),
	}, nil); e == nil || e.Code != ErrorCodeInvalidInput {
		t.Fatalf("P2-4 regression: control rune in artifact owner accepted: %v", e)
	}

	// P2-5: InspectToolOutputContract returns uniform 404 when ToolStore version drifts from registered contract version.
	tStore.mu.Lock()
	drifted := tStore.tools[toolStoreKey{tenantID: "tenant-alpha", toolID: "tool-dns-lookup"}].Clone()
	drifted.Version.SemVer = "2.0.0"
	tStore.tools[toolStoreKey{tenantID: "tenant-alpha", toolID: "tool-dns-lookup"}] = drifted
	tStore.mu.Unlock()
	if _, e := svc.InspectToolOutputContract(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-drift"); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("P2-5 regression: InspectToolOutputContract did not return 404 on ToolStore version drift: %v", e)
	}

	// R2-P1: self-referential pointer cycle under forbidden promotion key fails closed without looping infinitely.
	type loopPtr *loopPtr
	var cyc loopPtr
	cyc = &cyc
	inlC := sampleOutputContract("tenant-alpha", "env-dev")
	if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}, "auto_promote": cyc},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-loop"),
	}, &inlC); e == nil || e.Code != ErrorCodeAutoPromotionForbidden {
		t.Fatalf("R2-P1 regression: cyclic pointer under auto_promote did not fail closed: %v", e)
	}
	// R2-P2: trailing whitespace/punctuation on forbidden promotion key must still be blocked.
	for _, k := range []string{"auto_promote ", "create_govern_result.", "createGovernResult-"} {
		if _, e := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}, k: true},
			Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-trail"),
		}, &inlC); e == nil || e.Code != ErrorCodeAutoPromotionForbidden {
			t.Fatalf("R2-P2 regression: trailing-separator promotion key %q bypassed guard: %v", k, e)
		}
	}
	// R2-P3-1 & R2-P3-4: []byte secret payload scrubbed; ExplainToolError rejects env and version mismatch on contract catalog.
	bOut, bErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}, "blob": []byte("password=SYNTH_BYTES_PW")},
		Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-bytes"),
	}, &inlC)
	if bErr != nil {
		t.Fatalf("[]byte eval failed: %v", bErr)
	}
	if rawB, _ := json.Marshal(*bOut); strings.Contains(string(rawB), "SYNTH_BYTES_PW") {
		t.Fatalf("R2-P3-1 regression: []byte secret leaked: %s", string(rawB))
	}
	for _, mismatch := range []ToolOutputContract{
		{ToolID: "tool-dns-lookup", ToolVersion: "9.9.9", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ErrorCatalog: []ErrorContractDefinition{{Code: "DNS_TIMEOUT", Category: "wrong-ver"}}},
		{ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-prod", ErrorCatalog: []ErrorContractDefinition{{Code: "DNS_TIMEOUT", Category: "wrong-env"}}},
	} {
		if mExp, mErr := svc.ExplainToolError(ctx, &reader, "tenant-alpha", &ToolExecutionOutcome{
			ToolID: "tool-dns-lookup", ToolVersion: "1.2.0", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
			State: ToolExecStateFailed, Error: &ExecutionError{Code: "DNS_TIMEOUT"}, Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-mm"),
		}, &mismatch); mErr != nil || mExp.CatalogMatched {
			t.Fatalf("R2-P3-4 regression: mismatched contract catalog matched: err=%v exp=%+v", mErr, mExp)
		}
	}

	t.Run("CodexPR244Regressions", func(t *testing.T) {
		svc, _, _, mgr, reader := setupOutputTestService(t)
		if _, rErr := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-codex-reg"); rErr != nil {
			t.Fatalf("register codex fixture contract: %v", rErr)
		}
		// Codex P1 (PRRT_kwDOR7G4ec7B-Brq): scrub secrets from structured-output keys (map[string]any, reflect map, collisions) and metadata.
		secA, secB := "OPAQUE_CREDENTIAL_123", "OPAQUE_CREDENTIAL_456"
		keyOut, kErr := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete,
			StructuredData: map[string]any{
				"records":              []string{"ok"},
				secA:                   "v1",
				secB:                   "v2",
				"token_" + secA:        "secret-val",
				"nested_typed_map":     map[string]string{secA: "nv1", secB: "nv2"},
				"sk-proj-SYNTHKEY9999": "inline-key-val",
			},
			RawSecrets: []string{secA, secB},
			Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-codex-keys"),
		}, nil)
		if kErr != nil {
			t.Fatalf("codex key scrub eval failed: %v", kErr)
		}
		keyOut.MaskedFields = append(keyOut.MaskedFields, "Bearer SYNTH_MASKED_META_TOK")
		keyJSON, _ := json.Marshal(*keyOut)
		keyStr := string(keyJSON)
		for _, forbidden := range []string{secA, secB, "SYNTHKEY9999", "SYNTH_MASKED_META_TOK", "secret-val"} {
			if strings.Contains(keyStr, forbidden) {
				t.Fatalf("codex P1 regression: secret %q leaked in serialized output: %s", forbidden, keyStr)
			}
		}
		for _, mf := range keyOut.MaskedFields {
			if strings.Contains(mf, secA) || strings.Contains(mf, secB) {
				t.Fatalf("codex P1 regression: secret leaked in MaskedFields: %v", keyOut.MaskedFields)
			}
		}
		if _, ok := keyOut.StructuredOutput[outputRedactedMarker+"#2"]; !ok {
			t.Fatalf("expected deterministic collision key in StructuredOutput: %v", keyOut.StructuredOutput)
		}
		if redactStringSlice(nil, nil) != nil {
			t.Fatal("expected nil slice preserved by redactStringSlice")
		}

		// Codex P2 (PRRT_kwDOR7G4ec7B-Br-): PrepareConsumerOutputLink, MarshalJSON, and String enforce immutable evaluatedStamp.
		govReader := reader
		govReader.Permissions = make(map[string]bool, len(reader.Permissions)+1)
		for p, v := range reader.Permissions {
			govReader.Permissions[p] = v
		}
		govReader.Permissions[PermGovernResultRead] = true
		origOut, oErr := svc.EvaluateTechnicalOutcome(ctx, &govReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State:          ToolExecStateComplete,
			StructuredData: map[string]any{"records": []string{"ok"}},
			Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-codex-stamp"),
		}, nil)
		if oErr != nil {
			t.Fatalf("codex stamp eval failed: %v", oErr)
		}
		zeroDigest := "sha256:" + strings.Repeat("0", 64)
		for _, tc := range []struct {
			name     string
			mutate   func(*ToolExecutionOutcome)
			reqAuth  AuthContext
			reqTen   TenantRef
			reqEnv   string
			reqCorr  string
			wantCode ErrorCode
		}{
			{
				name: "forged-tool-version-digest",
				mutate: func(o *ToolExecutionOutcome) {
					o.ToolID, o.Provenance.ToolID = "nonexistent-tool", "nonexistent-tool"
					o.ToolVersion, o.Provenance.ToolVersion = "99.0.0", "99.0.0"
					o.Provenance.OutputDigest = zeroDigest
				},
				reqAuth: govReader, reqTen: "tenant-alpha", reqEnv: "env-dev", wantCode: ErrorCodeInvalidOutputContract,
			},
			{
				name:    "forged-call-id",
				mutate:  func(o *ToolExecutionOutcome) { o.Provenance.CallID = "call-forged" },
				reqAuth: govReader, reqTen: "tenant-alpha", reqEnv: "env-dev", wantCode: ErrorCodeInvalidOutputContract,
			},
			{
				name:    "forged-correlation-id",
				mutate:  func(o *ToolExecutionOutcome) { o.Provenance.CorrelationID = "corr-forged" },
				reqAuth: govReader, reqTen: "tenant-alpha", reqEnv: "env-dev", reqCorr: "corr-forged", wantCode: ErrorCodeInvalidOutputContract,
			},
			{
				name:    "forged-state",
				mutate:  func(o *ToolExecutionOutcome) { o.State = ToolExecStatePartial },
				reqAuth: govReader, reqTen: "tenant-alpha", reqEnv: "env-dev", wantCode: ErrorCodeInvalidOutputContract,
			},
			{
				name:    "unsealed-outcome",
				mutate:  func(o *ToolExecutionOutcome) { o.evaluatedStamp.sealed = false },
				reqAuth: govReader, reqTen: "tenant-alpha", reqEnv: "env-dev", wantCode: ErrorCodeInvalidOutputContract,
			},
			{
				name: "forged-tenant",
				mutate: func(o *ToolExecutionOutcome) {
					o.TenantID, o.Provenance.TenantID = "tenant-beta", "tenant-beta"
				},
				reqAuth: AuthContext{
					PrincipalID: "u-beta", TenantID: "tenant-beta", EnvironmentID: "env-dev",
					AuthorizedEnvironments: []string{"env-dev"},
					Permissions:            map[string]bool{PermStudioLibraryRead: true, PermGovernResultRead: true},
				},
				reqTen: "tenant-beta", reqEnv: "env-dev", wantCode: ErrorCodeCrossScopeBlocked,
			},
			{
				name: "forged-environment",
				mutate: func(o *ToolExecutionOutcome) {
					o.EnvironmentID, o.Provenance.EnvironmentID = "env-prod", "env-prod"
				},
				reqAuth: AuthContext{
					PrincipalID: "u-prod", TenantID: "tenant-alpha", EnvironmentID: "env-prod",
					AuthorizedEnvironments: []string{"env-prod"},
					Permissions:            map[string]bool{PermStudioLibraryRead: true, PermGovernResultRead: true},
				},
				reqTen: "tenant-alpha", reqEnv: "env-prod", wantCode: ErrorCodeCrossScopeBlocked,
			},
		} {
			cp := *origOut
			tc.mutate(&cp)
			if _, lErr := svc.PrepareConsumerOutputLink(ctx, &tc.reqAuth, ConsumerOutputLinkRequest{
				TenantRef: tc.reqTen, EnvironmentRef: tc.reqEnv, CorrelationID: tc.reqCorr,
				TargetProduct: "govern", TargetObjectRef: "res-1", Outcome: &cp,
			}); lErr == nil || lErr.Code != tc.wantCode {
				t.Fatalf("codex P2 stamp case %s: got %v want %s", tc.name, lErr, tc.wantCode)
			}
		}
		tamperedEmit := *origOut
		tamperedEmit.ToolID, tamperedEmit.Provenance.ToolID = "nonexistent-tool", "nonexistent-tool"
		tamperedEmit.Provenance.OutputDigest = zeroDigest
		if rawEmit, _ := json.Marshal(tamperedEmit); strings.Contains(string(rawEmit), "nonexistent-tool") || strings.Contains(string(rawEmit), zeroDigest) {
			t.Fatalf("MarshalJSON failed to restore immutable evaluatedStamp: %s", string(rawEmit))
		}
		if strings.Contains(tamperedEmit.String(), "nonexistent-tool") {
			t.Fatalf("String() failed to restore immutable evaluatedStamp: %s", tamperedEmit.String())
		}

		// Codex P2 (PRRT_kwDOR7G4ec7B-BsK): allow distinct existing read-only Govern Result refs when caller holds PermGovernResultRead.
		noGovReader := reader
		noGovReader.Permissions = map[string]bool{PermStudioLibraryRead: true}
		resRef := OutputArtifactRef{RefID: "gov-res-42", Kind: "result", Owner: "Govern", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: true}
		if _, pErr := svc.EvaluateTechnicalOutcome(ctx, &noGovReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}},
			ArtifactRefs: []OutputArtifactRef{resRef}, Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-gov-deny"),
		}, nil); pErr == nil || pErr.Code != ErrorCodePermissionDenied {
			t.Fatalf("expected permission-denied without PermGovernResultRead, got %v", pErr)
		}
		govOut, gErr := svc.EvaluateTechnicalOutcome(ctx, &govReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}},
			ArtifactRefs: []OutputArtifactRef{
				resRef,
				{RefID: "gov-res-secret", Kind: "govern-result", Owner: "Govern", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: true, Restricted: true},
			},
			Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-gov-ok"),
		}, nil)
		if gErr != nil || len(govOut.ArtifactRefs) != 2 || govOut.ArtifactRefs[0].RefID != "gov-res-42" || !govOut.ArtifactRefs[0].ReadOnly || govOut.ArtifactRefs[1].RefID != outputRestrictedMarker {
			t.Fatalf("expected read-only Govern Result refs allowed with restricted masking, err=%v out=%+v", gErr, govOut)
		}
		for _, badRef := range []OutputArtifactRef{
			{RefID: "gov-res-rw", Kind: "result", Owner: "Govern", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: false},
			{RefID: "studio-res", Kind: "result", Owner: "Studio", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: true},
			{RefID: "gov-promote", Kind: "create-result", Owner: "Govern", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: true},
			{RefID: "gov-finding", Kind: "finding", Owner: "Govern", TenantID: "tenant-alpha", EnvironmentID: "env-dev", ReadOnly: true},
		} {
			if _, bErr := svc.EvaluateTechnicalOutcome(ctx, &govReader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
				State: ToolExecStateComplete, StructuredData: map[string]any{"records": []string{"ok"}},
				ArtifactRefs: []OutputArtifactRef{badRef}, Provenance: sampleProvenance("tenant-alpha", "env-dev", "corr-gov-bad"),
			}, nil); bErr == nil || bErr.Code != ErrorCodeAutoPromotionForbidden {
				t.Fatalf("expected auto-promotion-forbidden for %+v, got %v", badRef, bErr)
			}
		}
	})
}
