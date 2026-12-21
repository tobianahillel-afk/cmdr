package studiocatalog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sampleOutputContract(tenant, env string) ToolOutputContract {
	return ToolOutputContract{
		ToolID:            "tool-dns-lookup",
		ToolVersion:       "1.2.0",
		TenantID:          tenant,
		EnvironmentID:     env,
		Description:       "Bounded DNS lookup technical output contract",
		SupportsPartial:   true,
		SupportsArtifacts: true,
		Fields: []OutputFieldDefinition{
			{Name: "records", FunctionalType: "list", Required: true},
			{Name: "resolver_note", FunctionalType: "string", Required: false},
			{Name: "auth_hint", FunctionalType: "string", Required: false, IsSensitive: true},
			{Name: "internal_trace", FunctionalType: "string", Required: false, Restricted: true},
		},
		ErrorCatalog: []ErrorContractDefinition{
			{Code: "DNS_TIMEOUT", Category: "timeout", Description: "Upstream resolver timed out", Retryable: true, DefaultState: ToolExecStateTimeout},
			{Code: "DNS_NXDOMAIN", Category: "lookup", Description: "Domain record absent", Retryable: false, DefaultState: ToolExecStateComplete},
		},
	}
}

func sampleProvenance(tenant, env, corr string) ToolCallProvenance {
	start := time.Date(2026, 12, 9, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	return ToolCallProvenance{
		ToolID:            "tool-dns-lookup",
		ToolVersion:       "1.2.0",
		CallID:            "call-001",
		CorrelationID:     corr,
		CallerPrincipalID: "analyst-1",
		TenantID:          tenant,
		EnvironmentID:     env,
		RuntimeSource:     "dns-runtime-owner",
		InputRefs:         []string{"query=example.com"},
		StartedAt:         start,
		CompletedAt:       start.Add(25 * time.Millisecond),
		FreshnessStatus:   "fresh",
	}
}

// echoToolCallVerifier is a test-only CAP-STD-008/009 ToolCallProvenanceVerifier stub used
// by existing CAP-STD-005 contract/redaction/isolation tests; dedicated AUDIT-K tests exercise
// unwired fail-closed denial, missing calls, and every attribute mismatch.
type echoToolCallVerifier struct{}

func (echoToolCallVerifier) VerifyToolCall(_ context.Context, req ToolCallVerificationRequest) (ToolCallVerificationResult, error) {
	return ToolCallVerificationResult{
		Verified:             true,
		CallExists:           true,
		ResultAttested:       true,
		AttestedOutputDigest: req.OutputDigest,
		AttestedProducedRefs: cloneStrings(req.ProducedRefs),
		ReceiptID:            "rcpt-" + req.CallID,
		RunID:                req.RunID,
		CallID:               req.CallID,
		ToolID:               req.ToolID,
		ToolVersion:          req.ToolVersion,
		TenantID:             req.TenantID,
		EnvironmentID:        req.EnvironmentID,
		CallerPrincipalID:    req.CallerPrincipalID,
		RuntimeSource:        req.RuntimeSource,
		CorrelationID:        req.CorrelationID,
		InputRefs:            cloneStrings(req.InputRefs),
		TraceRef:             "trace-" + req.CallID,
		ObservedAt:           req.ObservedAt,
	}, nil
}

func setupOutputTestService(t *testing.T) (*DefaultToolOutputService, *InMemoryToolOutputContractStore, *InMemoryToolStore, AuthContext, AuthContext) {
	t.Helper()
	ctx := context.Background()
	cStore := NewInMemoryToolOutputContractStore()
	tStore := NewInMemoryToolStore()
	if err := tStore.Put(ctx, &ToolDefinition{
		ID:              "tool-dns-lookup",
		TenantID:        "tenant-alpha",
		EnvironmentID:   "env-dev",
		Name:            "DNS Lookup",
		Purpose:         "Resolve records",
		FunctionalState: ToolStateAvailableReference,
		Version:         VersionInfo{SemVer: "1.2.0", IsImmutable: true},
	}); err != nil {
		t.Fatalf("tStore.Put: %v", err)
	}
	svc := NewDefaultToolOutputService(cStore, tStore).WithToolCallProvenanceVerifier(echoToolCallVerifier{})
	mgr := NewAuthContext("mgr-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead).WithEnvironment("env-dev", "env-dev")
	reader := NewAuthContext("analyst-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermInvestigateArtifactRead, PermGovernResultRead, PermCommandRead).WithEnvironment("env-dev", "env-dev")
	return svc, cStore, tStore, mgr, reader
}

func TestCAPSTD005_RegisterInspectAndValidateContract(t *testing.T) {
	ctx := context.Background()
	svc, cStore, _, mgr, reader := setupOutputTestService(t)

	contract := sampleOutputContract("tenant-alpha", "env-dev")
	stored, errEnv := svc.RegisterOutputContract(ctx, &mgr, contract, "corr-reg-1")
	if errEnv != nil {
		t.Fatalf("RegisterOutputContract failed: %v", errEnv)
	}
	// Mutating caller contract and returned clone must not corrupt store.
	contract.Fields[0].Name = "mutated"
	stored.Fields[0].Name = "mutated-return"

	inspected, errEnv := svc.InspectToolOutputContract(ctx, &reader, "tenant-alpha", "tool-dns-lookup", "corr-insp-1")
	if errEnv != nil || inspected.Fields[0].Name != "records" {
		t.Fatalf("InspectToolOutputContract failed or aliased: err=%v contract=%+v", errEnv, inspected)
	}

	// Duplicate registration of same pinned version is immutable (409).
	if _, dupErr := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-reg-dup"); dupErr == nil || dupErr.HTTPStatus != 409 {
		t.Fatalf("expected 409 immutable conflict on duplicate version, got %v", dupErr)
	}

	// Store direct validation checks.
	if err := cStore.Put(ctx, ToolOutputContract{TenantID: "*", ToolID: "x", ToolVersion: "1.0.0"}); err == nil {
		t.Fatal("expected wildcard tenant rejection in store.Put")
	}
	if _, err := cStore.Get(ctx, "", "tool-dns-lookup"); err == nil {
		t.Fatal("expected not-found for blank tenant in store.Get")
	}

	// Authorized Class 1 ValidateToolOutputContract (deterministic, AI-free).
	valRes, errEnv := svc.ValidateToolOutputContract(ctx, &reader, "tenant-alpha", inspected, "")
	if errEnv != nil || !valRes.Valid || !valRes.DeterministicOnly || !valRes.AIIndependent || valRes.CorrelationID == "" {
		t.Fatalf("unexpected ValidateToolOutputContract result: err=%v res=%+v", errEnv, valRes)
	}
	if nilRes := DeterministicValidateToolOutputContract(nil, "corr-nil"); nilRes.Valid {
		t.Fatal("expected nil contract to fail deterministic validation")
	}

	// Contract validation catches blank/wildcard/duplicate/promotion/invalid-state fields.
	bad := ToolOutputContract{
		ToolID:              "*",
		ToolVersion:         "",
		TenantID:            "all",
		EnvironmentID:       "*",
		AllowAutoPromotion:  true,
		AutoPromotionTarget: "govern-result",
		Fields: []OutputFieldDefinition{
			{Name: "", FunctionalType: "string"},
			{Name: "dup", FunctionalType: ""},
			{Name: "DUP", FunctionalType: "string"},
			{Name: "create_govern_result", FunctionalType: "bool"},
		},
		ErrorCatalog: []ErrorContractDefinition{
			{Code: ""},
			{Code: "E1", DefaultState: "bogus"},
			{Code: "E1"},
		},
	}
	badRes := DeterministicValidateToolOutputContract(&bad, "corr-bad")
	if badRes.Valid || len(badRes.Issues) < 8 {
		t.Fatalf("expected comprehensive validation issues, got %+v", badRes)
	}
}

func TestCAPSTD005_AllEightCanonicalExecutionStates(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-s"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}
	allStates := []ToolExecutionState{
		ToolExecStateComplete,
		ToolExecStatePartial,
		ToolExecStateWarning,
		ToolExecStateFailed,
		ToolExecStateTimeout,
		ToolExecStateUnsupported,
		ToolExecStatePermissionBlocked,
		ToolExecStateRuntimeUnavailable,
	}
	for _, st := range allStates {
		t.Run(string(st), func(t *testing.T) {
			if !st.IsValid() {
				t.Fatalf("expected state %q to be valid", st)
			}
			prov := sampleProvenance("tenant-alpha", "env-dev", "corr-state-"+string(st))
			switch st {
			case ToolExecStatePartial:
				prov.ObservedAt = prov.CompletedAt
				prov.CompletedAt = time.Time{}
			case ToolExecStateUnsupported, ToolExecStatePermissionBlocked, ToolExecStateRuntimeUnavailable:
				prov.ObservedAt = prov.CompletedAt
				prov.StartedAt = time.Time{}
				prov.CompletedAt = time.Time{}
			}
			in := RawTechnicalOutputInput{
				State:          st,
				StructuredData: map[string]any{"records": []any{"93.184.216.34"}, "resolver_note": "ok", "internal_trace": "trace-secret-path"},
				HumanSummary:   "Completed call in state " + string(st),
				Provenance:     prov,
			}
			out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", in, nil)
			if errEnv != nil {
				t.Fatalf("state %s failed: %v", st, errEnv)
			}
			if out.State != st || out.AutoPromoted || out.BusinessOutcomeClaimed || !out.ConsumerQualificationRequired || out.QualificationStatus != TechnicalQualificationUnqualified {
				t.Fatalf("unexpected semantic outcome for %s: %+v", st, out)
			}
			switch st {
			case ToolExecStatePartial:
				if out.Provenance.StartedAt.Location() != time.UTC || out.Provenance.ObservedAt.Location() != time.UTC || !out.Provenance.CompletedAt.IsZero() {
					t.Fatalf("expected UTC started_at/observed_at and zero completed_at for %s", st)
				}
			case ToolExecStateUnsupported, ToolExecStatePermissionBlocked, ToolExecStateRuntimeUnavailable:
				if out.Provenance.ObservedAt.Location() != time.UTC || !out.Provenance.CompletedAt.IsZero() {
					t.Fatalf("expected UTC observed_at and zero completed_at for %s", st)
				}
			default:
				if out.Provenance.StartedAt.Location() != time.UTC || out.Provenance.CompletedAt.Location() != time.UTC {
					t.Fatalf("expected UTC provenance timestamps for %s", st)
				}
			}
			if !outputDigestPattern.MatchString(out.Provenance.OutputDigest) {
				t.Fatalf("expected sha256 output_digest, got %q", out.Provenance.OutputDigest)
			}
			if out.StructuredOutput["internal_trace"] != outputRestrictedMarker {
				t.Fatalf("expected restricted field masked for standard reader, got %v", out.StructuredOutput["internal_trace"])
			}
			exp, expErr := svc.ExplainToolError(ctx, &reader, "tenant-alpha", out, nil)
			if expErr != nil || !exp.DeterministicOnly || !exp.AIIndependent || exp.AutoPromoted || exp.QualificationStatus != TechnicalQualificationUnqualified {
				t.Fatalf("ExplainToolError failed for %s: err=%v exp=%+v", st, expErr, exp)
			}
			if _, err := json.Marshal(*exp); err != nil || !strings.Contains(exp.String(), string(st)) {
				t.Fatalf("ExplainToolError serialization failed for %s", st)
			}
		})
	}
	if ToolExecutionState("promoted").IsValid() {
		t.Fatal("non-canonical state must be invalid")
	}
}

func TestCAPSTD005_PartialWarningStaleAndDowngradePreservation(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, _ := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-p"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}

	// Partial output + warning preserved verbatim; correlation preserved; NEVER upgraded to complete.
	partialProv := sampleProvenance("tenant-alpha", "env-dev", "corr-partial-1")
	partialProv.ObservedAt = partialProv.CompletedAt
	partialProv.CompletedAt = time.Time{}
	out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:             ToolExecStatePartial,
		StructuredData:    map[string]any{"records": []string{"1.1.1.1"}, "internal_trace": "visible-to-version-reader"},
		HumanSummary:      "1 of 2 resolvers replied",
		Warnings:          []TechnicalWarning{{Code: "RESOLVER_SLOW", Message: "Secondary timed out", Stale: true}},
		IncludeRestricted: true,
		ArtifactRefs: []OutputArtifactRef{
			{RefID: "art-1", Kind: "raw-dns-packet", TenantID: "tenant-alpha", EnvironmentID: "env-dev", Owner: "", SHA256: "abc", Restricted: true, ReadOnly: false},
		},
		Provenance: partialProv,
	}, nil)
	if errEnv != nil {
		t.Fatalf("unexpected error: %v", errEnv)
	}
	if out.State != ToolExecStatePartial || !out.PartialPreserved || !out.Stale || len(out.Warnings) != 2 || out.Provenance.CorrelationID != "corr-partial-1" {
		t.Fatalf("partial/warning/stale not preserved: %+v", out)
	}
	if out.StructuredOutput["internal_trace"] != "visible-to-version-reader" || !out.ArtifactRefs[0].ReadOnly || out.ArtifactRefs[0].Owner != "unknown" {
		t.Fatalf("expected restricted access for version reader and normalized read-only artifact: %+v", out)
	}

	// Complete downgraded to partial on missing required field, to warning on stale, to failed on error/parse failure.
	missOut, errEnv := svc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"resolver_note": "only note"},
		Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-down-partial"),
	}, nil)
	if errEnv != nil || missOut.State != ToolExecStatePartial || missOut.Valid {
		t.Fatalf("expected downgrade complete->partial with Valid=false, got err=%v out=%+v", errEnv, missOut)
	}

	warnOut, errEnv := svc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Stale:          true,
		Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-down-warn"),
	}, nil)
	if errEnv != nil || warnOut.State != ToolExecStateWarning || !warnOut.Stale {
		t.Fatalf("expected downgrade complete->warning when stale, got err=%v out=%+v", errEnv, warnOut)
	}

	failOut, errEnv := svc.EvaluateTechnicalOutcome(ctx, &mgr, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		ParseFailed:    true,
		Error:          &ExecutionError{Code: "DNS_TIMEOUT", Message: ""},
		Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-down-fail"),
	}, nil)
	if errEnv != nil || failOut.State != ToolExecStateFailed || failOut.Valid || !failOut.Error.CatalogMatched || !failOut.Error.Retryable {
		t.Fatalf("expected downgrade complete->failed with catalog match, got err=%v out=%+v", errEnv, failOut)
	}
	contract := sampleOutputContract("tenant-alpha", "env-dev")
	exp, errEnv := svc.ExplainToolError(ctx, &mgr, "tenant-alpha", failOut, &contract)
	if errEnv != nil || !exp.CatalogMatched || !exp.Retryable || exp.Category != "timeout" || !strings.Contains(exp.Summary, "timed out") {
		t.Fatalf("expected deterministic catalog explanation, got err=%v exp=%+v", errEnv, exp)
	}
}

func TestCAPSTD005_PrepareConsumerOutputLinkAndBlockedExecutionVerbs(t *testing.T) {
	ctx := context.Background()
	svc, _, _, mgr, reader := setupOutputTestService(t)
	if _, errEnv := svc.RegisterOutputContract(ctx, &mgr, sampleOutputContract("tenant-alpha", "env-dev"), "corr-l"); errEnv != nil {
		t.Fatalf("register: %v", errEnv)
	}
	out, errEnv := svc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-alpha", "tool-dns-lookup", RawTechnicalOutputInput{
		State:          ToolExecStateComplete,
		StructuredData: map[string]any{"records": []string{"1.1.1.1"}},
		Provenance:     sampleProvenance("tenant-alpha", "env-dev", "corr-link-1"),
	}, nil)
	if errEnv != nil {
		t.Fatalf("evaluate: %v", errEnv)
	}
	for prod, wantOwner := range map[string]string{
		"investigate": "Investigate",
		"govern":      "Govern",
		"command":     "Command",
		"studio":      "CMDR Studio",
	} {
		link, lErr := svc.PrepareConsumerOutputLink(ctx, &reader, ConsumerOutputLinkRequest{
			TenantRef: "tenant-alpha", EnvironmentRef: "env-dev", TargetProduct: prod, TargetObjectRef: "obj-42", Outcome: out,
		})
		if lErr != nil || !link.ReadOnly || link.Requalified || link.AutoPromoted || link.ActionClass != ActionClass2Preparation ||
			link.ConsumerQualificationOwner != wantOwner || link.QualificationStatus != TechnicalQualificationUnqualified {
			t.Fatalf("PrepareConsumerOutputLink(%s) failed: err=%v link=%+v", prod, lErr, link)
		}
	}

	// All 5 execution verbs permanently blocked with 400 execution-blocked (REQ-PROD-006).
	for name, envErr := range map[string]*ErrorEnvelope{
		"Invoke":  svc.Invoke(ctx, &reader, "tool-dns-lookup", "c1"),
		"Execute": svc.Execute(ctx, &reader, "tool-dns-lookup", "c2"),
		"Run":     svc.Run(ctx, &reader, "tool-dns-lookup", "c3"),
		"Call":    svc.Call(ctx, &reader, "tool-dns-lookup", "c4"),
		"Trigger": svc.Trigger(ctx, &reader, "tool-dns-lookup", "c5"),
	} {
		if envErr == nil || envErr.HTTPStatus != 400 || envErr.Code != ErrorCodeExecutionBlocked {
			t.Fatalf("execution verb %s must return 400 execution-blocked, got %v", name, envErr)
		}
	}
}
