package studiocatalog

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

type stubExecutionResultAuthority struct {
	allow  bool
	reason string
	err    error
	seen   []ToolCallExecutionReceipt
}

func (s *stubExecutionResultAuthority) VerifyExecutionReceipt(_ context.Context, receipt ToolCallExecutionReceipt) (bool, string, error) {
	s.seen = append(s.seen, receipt)
	return s.allow, s.reason, s.err
}

// TestLot4_STD01_ResultDigestAndAuthorityAttestation verifies STD-01 and R-13:
//   - Authority-issued immutable ExecutionReceipt binds CallID, RunID, ToolID, ToolVersion, Tenant/Env,
//     RuntimeSource, State, InputRefs, ProducedRefs, timestamps, and canonical OutputDigest.
//   - Two different payloads for the same Tool Call cannot both verify; only the attested digest verifies.
//   - Unattested calls (no receipt), missing/mismatched digests, mismatched ProducedRefs, wrong ToolVersion/
//     RuntimeSource/Tenant/RunID/State, and rejected ExecutionResultAuthority all fail closed.
//   - Terminal ExecutionReceipts are immutable and cannot be overwritten.
//   - Post-evaluation tampering of ResultAttested, ReceiptID, or RunID is rejected by PrepareConsumerOutputLink.
func TestLot4_STD01_ResultDigestAndAuthorityAttestation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).
		WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-attest",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "RT Attest",
		HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now, ExpiresAt: now.Add(15 * time.Minute),
		AuthoritativeSource: "settings-ctrl", EvidenceRef: "ev-rt-attest",
	})

	tStore := NewInMemoryToolStore()
	cStore := NewInMemoryStore()
	tool := &ToolDefinition{
		ID: "tool-attest", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Name: "Attested Lookup", Purpose: "Verify result attestation",
		Owner: Owner{OwnerID: "secops", OwnerName: "SecOps"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		SupportedOperations: []string{"lookup"},
		Dependencies:        []Dependency{{Kind: "runtime", RefID: "rt-attest"}},
		ProviderRefs:        []ProviderReference{{ProviderID: "rt-attest", ProviderType: "runtime"}},
		InputContract: &ToolInputContract{
			ToolID: "tool-attest", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{{Name: "host", FunctionalType: FunctionalTypeString, Required: true}},
		},
		RuntimeAvailability: RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			AuthoritativeSource: "settings-ctrl", EvidenceRef: "ev-rt-attest", ToolVersion: "1.0.0",
		},
		CreatedAt: now, UpdatedAt: now,
	}
	tool.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(tool)
	if err := tStore.RegisterVersion(ctx, tool); err != nil {
		t.Fatal(err)
	}

	outContractStore := NewInMemoryToolOutputContractStore()
	if err := outContractStore.Put(ctx, ToolOutputContract{
		ToolID: "tool-attest", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Description: "Attested output contract", SupportsArtifacts: true,
		Fields: []OutputFieldDefinition{{Name: "verdict", FunctionalType: "string", Required: true}},
	}); err != nil {
		t.Fatal(err)
	}

	boundSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithAssetOwners(cStore, tStore).
		WithClock(func() time.Time { return now })
	eligSvc := NewEligibilityService(tStore, boundSvc).WithClock(func() time.Time { return now })
	inputSvc := NewDefaultToolInputService(tStore)
	callStore := NewInMemoryToolCallStore()
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("rt-obs-1", "tenant-a", "env-prod", "rt-attest")
	resultAuth := &stubExecutionResultAuthority{allow: true}

	callSvc := NewToolCallService(callStore, tStore, inputSvc, eligSvc).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(obsAuth).
		WithExecutionResultAuthority(resultAuth)

	verifier := NewCanonicalToolCallProvenanceVerifier(callStore).
		WithClock(func() time.Time { return now }).
		WithExecutionResultAuthority(resultAuth)
	outSvc := NewDefaultToolOutputService(outContractStore, tStore).
		WithToolCallProvenanceVerifier(verifier)

	op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead, PermInvestigateArtifactRead).
		WithEnvironment("env-prod", "env-prod")
	obsCaller := NewAuthContext("rt-obs-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	obsCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "rt-obs-1", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-attest",
	})

	// 1. Prepare + Submit + Reconcile to Completed with attested receipt for payload A.
	callA, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-attest", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "check host",
		Bindings:      []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "srv-01"}},
		RuntimeSource: "rt-attest", ReturnOrigin: "/investigate/cases/case-1", CorrelationID: "corr-std01-a",
	})
	if errEnv != nil || callA.State != CallStateReady {
		t.Fatalf("prepare callA failed: %#v err=%v", callA, errEnv)
	}
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", callA.CallID, "corr-std01-a"); errEnv != nil {
		t.Fatalf("submit callA failed: %v", errEnv)
	}
	payloadA := map[string]any{"verdict": "benign"}
	artifactsA := []OutputArtifactRef{{RefID: "art-a-1", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod", Owner: "rt-attest", ReadOnly: true}}
	digestA, err := computeCanonicalOutputDigest(ToolExecStateComplete, payloadA, "host benign", artifactsA, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	_, errEnv = callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: callA.CallID, RunID: "run-a-01",
		ToolID: "tool-attest", ToolVersion: "1.0.0", EventID: "ev-a-run",
		RuntimeSource: "rt-attest", TargetState: CallStateRunning, ProgressPercent: 50, EventTime: now,
		CorrelationID: "corr-std01-a",
	})
	if errEnv != nil {
		t.Fatalf("running reconcile failed: %v", errEnv)
	}
	now = now.Add(3 * time.Second)
	recDone, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: callA.CallID, RunID: "run-a-01",
		ToolID: "tool-attest", ToolVersion: "1.0.0", EventID: "ev-a-done",
		RuntimeSource: "rt-attest", TargetState: CallStateCompleted, ProgressPercent: 100,
		ProducedRefs: []string{"art-a-1"}, OutputDigest: digestA, ReceiptID: "rcpt-a-01", AuthorityID: "rt-auth-1",
		EventTime: now, CorrelationID: "corr-std01-a",
	})
	if errEnv != nil || recDone.Call.ExecutionReceipt == nil || recDone.Call.ExecutionReceipt.OutputDigest != digestA {
		t.Fatalf("completed reconcile with receipt failed: %#v err=%v", recDone, errEnv)
	}

	// Terminal call receipt is immutable and cannot be overwritten.
	if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: callA.CallID, RunID: "run-a-01",
		EventID: "ev-a-overwrite", RuntimeSource: "rt-attest", TargetState: CallStateCompleted,
		OutputDigest: digestA, ReceiptID: "rcpt-a-02", EventTime: now.Add(time.Second),
	}); errEnv == nil {
		t.Fatal("STD-01: terminal tool call must reject receipt overwrite")
	}

	makeProv := func() ToolCallProvenance {
		return ToolCallProvenance{
			CallID: callA.CallID, RunID: "run-a-01", ToolID: "tool-attest", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
			RuntimeSource: "rt-attest", CorrelationID: "corr-std01-a",
			InputRefs: recDone.Call.InputRefs, StartedAt: recDone.Call.StartedAt, CompletedAt: recDone.Call.CompletedAt,
			FreshnessStatus: "fresh",
		}
	}

	// Positive path: exact attested payload A verifies with ResultAttested=true & ReceiptID="rcpt-a-01".
	outA, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: makeProv(),
	}, nil)
	if errEnv != nil || !outA.ProvenanceVerified || !outA.ResultAttested || outA.ReceiptID != "rcpt-a-01" || outA.RunID != "run-a-01" {
		t.Fatalf("STD-01 positive attested evaluation failed: %#v err=%v", outA, errEnv)
	}

	// Negative 1: Different payload B for the SAME Tool Call fails closed (STD-01 core vulnerability!).
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"verdict": "malicious-forged"},
		HumanSummary: "host benign", ArtifactRefs: artifactsA, Provenance: makeProv(),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: different payload for same CallID must fail closed, got %v", errEnv)
	}

	// Negative 2: Mismatched caller-provided OutputDigest fails closed.
	badDigestProv := makeProv()
	badDigestProv.OutputDigest = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: badDigestProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("STD-01: mismatched output_digest must fail closed, got %v", errEnv)
	}

	// Negative 3: Mismatched ProducedRefs (omitting art-a-1) fails closed.
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: nil, Provenance: makeProv(),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: mismatched produced_refs must fail closed, got %v", errEnv)
	}

	// Negative 4: Wrong RunID, wrong RuntimeSource, wrong State fail closed.
	wrongRunProv := makeProv()
	wrongRunProv.RunID = "run-other"
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: wrongRunProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: wrong run_id must fail closed, got %v", errEnv)
	}
	wrongRTProv := makeProv()
	wrongRTProv.RuntimeSource = "rt-rogue"
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: wrongRTProv,
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: wrong runtime_source must fail closed, got %v", errEnv)
	}
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateFailed, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: makeProv(),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: inconsistent state must fail closed, got %v", errEnv)
	}

	// Negative 5: ExecutionResultAuthority revoking/rejecting receipt fails closed!
	resultAuth.allow = false
	resultAuth.reason = "signature revoked"
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "host benign",
		ArtifactRefs: artifactsA, Provenance: makeProv(),
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: rejected ExecutionResultAuthority must fail closed, got %v", errEnv)
	}
	resultAuth.allow = true

	// Negative 6: Completed call WITHOUT any authority receipt stays unverified (never fabricated positive!).
	callNoRcpt, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-attest", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-2", Reason: "unattested",
		Bindings:      []InputBinding{{ParameterName: "host", SourceType: BindingSourceLiteral, Value: "srv-02"}},
		RuntimeSource: "rt-attest", ReturnOrigin: "/investigate/cases/case-2", CorrelationID: "corr-std01-norcpt",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	_, _ = callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", callNoRcpt.CallID, "corr-std01-norcpt")
	now = now.Add(time.Second)
	if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: callNoRcpt.CallID,
		EventID: "ev-norcpt-run", RuntimeSource: "rt-attest", TargetState: CallStateRunning,
		ProgressPercent: 25, EventTime: now, CorrelationID: "corr-std01-norcpt",
	}); errEnv != nil {
		t.Fatalf("running reconcile (norcpt) failed: %v", errEnv)
	}
	now = now.Add(2 * time.Second)
	doneNoRcpt, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: callNoRcpt.CallID,
		EventID: "ev-norcpt-done", RuntimeSource: "rt-attest", TargetState: CallStateCompleted,
		ProgressPercent: 100, EventTime: now, CorrelationID: "corr-std01-norcpt",
	})
	if errEnv != nil || doneNoRcpt.Call.ExecutionReceipt != nil {
		t.Fatalf("expected unattested completed call without receipt, got %#v err=%v", doneNoRcpt, errEnv)
	}
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-attest", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: payloadA, HumanSummary: "unattested",
		Provenance: ToolCallProvenance{
			CallID: callNoRcpt.CallID, ToolID: "tool-attest", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
			RuntimeSource: "rt-attest", CorrelationID: "corr-std01-norcpt",
			InputRefs: doneNoRcpt.Call.InputRefs, StartedAt: doneNoRcpt.Call.StartedAt, CompletedAt: doneNoRcpt.Call.CompletedAt,
			FreshnessStatus: "fresh",
		},
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-01: unattested call without authority receipt must remain unverified, got %v", errEnv)
	}

	// Negative 7: Post-evaluation tampering of ReceiptID / RunID / ResultAttested fails PrepareConsumerOutputLink seal!
	tampered := *outA
	tampered.ReceiptID = "rcpt-forged"
	if _, lErr := outSvc.PrepareConsumerOutputLink(ctx, &op, ConsumerOutputLinkRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", TargetProduct: "investigate", TargetObjectRef: "case-1", Outcome: &tampered,
	}); lErr == nil || lErr.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("STD-01: tampered ReceiptID must fail consumer link seal, got %v", lErr)
	}
	tampered2 := *outA
	tampered2.RunID = "run-forged"
	if _, lErr := outSvc.PrepareConsumerOutputLink(ctx, &op, ConsumerOutputLinkRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", TargetProduct: "investigate", TargetObjectRef: "case-1", Outcome: &tampered2,
	}); lErr == nil || lErr.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("STD-01: tampered RunID must fail consumer link seal, got %v", lErr)
	}
	tampered3 := *outA
	tampered3.ResultAttested = false
	if _, lErr := outSvc.PrepareConsumerOutputLink(ctx, &op, ConsumerOutputLinkRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", TargetProduct: "investigate", TargetObjectRef: "case-1", Outcome: &tampered3,
	}); lErr == nil || lErr.Code != ErrorCodeOutputDigestMismatch {
		t.Fatalf("STD-01: tampered ResultAttested must fail consumer link seal, got %v", lErr)
	}
}

// TestLot4_STD04_MandatoryDependenciesNeverIgnored verifies STD-04:
// - Nil boundaries with mandatory dep fails closed (runtime-unavailable).
// - Optional dep listed BEFORE mandatory duplicate -> mandatory dominates regardless of order!
// - Blank/invalid/wildcard/secret/unknown-kind mandatory declarations fail closed!
// - Missing/revoked/expired/available dependencies produce exact canonical eligibility states.
func TestLot4_STD04_MandatoryDependenciesNeverIgnored(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("env-prod", "env-prod")

	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-ok", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT OK", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-ok",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-down", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Prov Down", HealthState: platformsettings.DependencyStateUnavailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-down",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-revoked", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Prov Revoked", HealthState: platformsettings.DependencyStateAvailable, Revoked: true,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-rev",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-expired", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Prov Expired", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now.Add(-20 * time.Minute), ExpiresAt: now.Add(-5 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-exp",
	})

	ts := NewInMemoryToolStore()
	seed := func(id string, deps []Dependency, provs []ProviderReference) {
		td := &ToolDefinition{
			ID: id, TenantID: "tenant-a", EnvironmentID: "env-prod", Name: id, Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			Dependencies: deps, ProviderRefs: provs,
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
				AuthoritativeSource: "settings", EvidenceRef: "ev-ok", ToolVersion: "1.0.0",
			},
		}
		td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
		_ = ts.Put(ctx, td)
	}

	seed("t-opt-before-mand", []Dependency{
		{Kind: "provider", RefID: "prov-down", IsOptional: true},
		{Kind: "model-provider", RefID: "prov-down", IsOptional: false}, // same canonical kind:ref, mandatory AFTER optional!
	}, nil)
	seed("t-opt-then-provref", []Dependency{
		{Kind: "provider", RefID: "prov-down", IsOptional: true},
	}, []ProviderReference{{ProviderID: "prov-down", ProviderType: "provider"}})
	seed("t-opt-only-down", []Dependency{
		{Kind: "runtime", RefID: "rt-ok", IsOptional: false},
		{Kind: "provider", RefID: "prov-down", IsOptional: true},
	}, nil)
	seed("t-blank-ref", []Dependency{{Kind: "runtime", RefID: "  ", IsOptional: false}}, nil)
	seed("t-wildcard-ref", []Dependency{{Kind: "runtime", RefID: "*", IsOptional: false}}, nil)
	seed("t-unknown-kind", []Dependency{{Kind: "mystery-service", RefID: "x-1", IsOptional: false}}, nil)
	seed("t-missing", []Dependency{{Kind: "provider", RefID: "prov-nonexistent", IsOptional: false}}, nil)
	seed("t-revoked", []Dependency{{Kind: "provider", RefID: "prov-revoked", IsOptional: false}}, nil)
	seed("t-expired", []Dependency{{Kind: "provider", RefID: "prov-expired", IsOptional: false}}, nil)
	seed("t-healthy", []Dependency{{Kind: "runtime", RefID: "rt-ok", IsOptional: false}}, nil)

	op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).
		WithEnvironment("env-prod", "env-prod")
	bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now })
	eligNilBound := NewEligibilityService(ts, nil).WithClock(func() time.Time { return now })

	// 1. Nil boundary port with mandatory dep fails closed!
	if r, _ := eligNilBound.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-healthy", ToolVersion: "1.0.0",
	}); r.Eligible || r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("STD-04: nil boundary with mandatory dep must fail closed, got %#v", r)
	}
	// 2. Optional BEFORE mandatory duplicate -> mandatory dominates (blocked!).
	for _, id := range []string{"t-opt-before-mand", "t-opt-then-provref", "t-blank-ref", "t-wildcard-ref", "t-unknown-kind", "t-missing", "t-revoked", "t-expired"} {
		r, errEnv := elig.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: id, ToolVersion: "1.0.0",
		})
		if errEnv != nil || r.Eligible || r.State != EligibilityStateRuntimeUnavailable {
			t.Fatalf("STD-04 (%s): expected runtime-unavailable, got %#v err=%v", id, r, errEnv)
		}
	}
	// 3. Optional-only down dep with healthy mandatory dep -> eligible!
	if r, errEnv := elig.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "t-opt-only-down", ToolVersion: "1.0.0",
	}); errEnv != nil || !r.Eligible {
		t.Fatalf("STD-04: optional unavailable dep should not block healthy mandatory dep, got %#v err=%v", r, errEnv)
	}
}

// TestLot4_STD05_BindingsVerifyCanonicalAssetAndFeedEligibility verifies STD-05:
//   - Unwired asset owner store fails closed.
//   - Phantom asset, wrong AssetKind, wrong AssetVersion, inactive/archived/disabled status,
//     cross-env, missing per-kind read/manage perms all fail closed.
//   - ListBindings, ListBindingAudit, RefreshDependencyHealth enforce per-kind read perms.
//   - Stored StudioDependencyBindings actively feed EligibilityService live checks.
func TestLot4_STD05_BindingsVerifyCanonicalAssetAndFeedEligibility(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsModelProviderManage).
		WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-live", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Live Provider", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool", "skill"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-live",
	})

	catStore := NewInMemoryStore()
	toolStore := NewInMemoryToolStore()
	_, _ = catStore.Create(ctx, &Asset{
		ID: "skill-1", TenantID: "tenant-a", EnvironmentID: "env-prod", Type: AssetKindSkill,
		Name: "Skill 1", DisplayName: "Skill 1", LifecycleState: LifecycleStatePublished, FunctionalState: FunctionalStateReady,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		Owner:   Owner{OwnerID: "o", OwnerName: "O"}, CreatedAt: now, UpdatedAt: now,
	})
	_, _ = catStore.Create(ctx, &Asset{
		ID: "skill-archived", TenantID: "tenant-a", EnvironmentID: "env-prod", Type: AssetKindSkill,
		Name: "Archived Skill", DisplayName: "Archived Skill", LifecycleState: LifecycleStateArchived, FunctionalState: FunctionalStateReady,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		Owner:   Owner{OwnerID: "o", OwnerName: "O"}, CreatedAt: now, UpdatedAt: now,
	})
	liveTool := &ToolDefinition{
		ID: "tool-bound-live", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Tool Bound Live", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		RuntimeAvailability: RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			AuthoritativeSource: "settings", EvidenceRef: "ev-live", ToolVersion: "1.0.0",
		},
	}
	liveTool.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(liveTool)
	_ = toolStore.Put(ctx, liveTool)
	_ = toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-disabled-bind", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Disabled", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateDisabled,
	})

	unwiredSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	boundSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).
		WithAssetOwners(catStore, toolStore).
		WithClock(func() time.Time { return now })

	skillMgr := NewAuthContext("skill-mgr", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).WithEnvironment("env-prod", "env-prod")
	toolMgr := NewAuthContext("tool-mgr", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")
	libOnly := NewAuthContext("lib-only", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")

	// 1. Unwired owner store fails closed (503).
	if _, errEnv := unwiredSvc.BindDependencyReference(ctx, toolMgr, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-bound-live", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "unwired check",
	}); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime {
		t.Fatalf("STD-05: unwired owner store must fail closed 503, got %v", errEnv)
	}

	// 2. Phantom asset, wrong version, wrong AssetKind, archived skill, disabled tool, wrong manage perm all rejected!
	for _, tc := range []struct {
		name string
		auth AuthContext
		req  BindDependencyRequest
	}{
		{"phantom_tool", toolMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-ghost", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
		{"wrong_version", toolMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-bound-live", AssetKind: AssetKindTool, AssetVersion: "9.9.9", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
		{"wrong_kind", skillMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "skill-1", AssetKind: AssetKindWorkflow, AssetVersion: "1.0.0", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
		{"archived_skill", skillMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "skill-archived", AssetKind: AssetKindSkill, AssetVersion: "1.0.0", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
		{"disabled_tool", toolMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-disabled-bind", AssetKind: AssetKindTool, AssetVersion: "1.0.0", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
		{"toolMgr_cannot_bind_skill", toolMgr, BindDependencyRequest{TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "skill-1", AssetKind: AssetKindSkill, AssetVersion: "1.0.0", RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "p"}},
	} {
		if _, errEnv := boundSvc.BindDependencyReference(ctx, tc.auth, tc.req); errEnv == nil {
			t.Fatalf("STD-05 (%s): expected failure, got nil", tc.name)
		}
	}

	// 3. Valid bind on skill-1 -> libOnly (lacking PermStudioSkillRead) CANNOT see it in ListBindings/ListBindingAudit or RefreshDependencyHealth!
	skillBind, errEnv := boundSvc.BindDependencyReference(ctx, skillMgr, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "skill-1", AssetKind: AssetKindSkill, AssetVersion: "1.0.0",
		RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "skill provider",
	})
	if errEnv != nil || skillBind == nil {
		t.Fatalf("STD-05: valid skill bind failed: %v", errEnv)
	}
	if list, errEnv := boundSvc.ListBindings(ctx, libOnly, "tenant-a", "skill-1"); errEnv != nil || len(list) != 0 {
		t.Fatalf("STD-05: caller lacking PermStudioSkillRead leaked skill bindings: %#v err=%v", list, errEnv)
	}
	if aud, errEnv := boundSvc.ListBindingAudit(ctx, libOnly, "tenant-a", "skill-1"); errEnv != nil || len(aud) != 0 {
		t.Fatalf("STD-05: caller lacking PermStudioSkillRead leaked skill binding audit: %#v err=%v", aud, errEnv)
	}
	if _, errEnv := boundSvc.RefreshDependencyHealth(ctx, libOnly, RefreshDependencyHealthRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", BindingID: skillBind.BindingID,
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("STD-05: caller lacking PermStudioSkillRead must be denied RefreshDependencyHealth, got %v", errEnv)
	}

	// 4. Bind prov-live to tool-bound-live (which declares NO static Dependencies) -> EligibilityService evaluates bound dep LIVE!
	eligSvc := NewEligibilityService(toolStore, boundSvc).WithClock(func() time.Time { return now })
	if _, errEnv := boundSvc.BindDependencyReference(ctx, toolMgr, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-bound-live", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "prov-live", Kind: StudioDepKindProvider, Purpose: "bound live provider",
	}); errEnv != nil {
		t.Fatalf("tool bind failed: %v", errEnv)
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, toolMgr, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-bound-live", ToolVersion: "1.0.0",
	}); !r.Eligible {
		t.Fatalf("STD-05: tool with healthy bound provider expected eligible, got %#v", r)
	}
	// Now mark prov-live unavailable in Settings -> EligibilityService immediately blocks!
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-live", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Live Provider", HealthState: platformsettings.DependencyStateUnavailable,
		CompatibleAssetKinds: []string{"tool", "skill"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now.Add(time.Second), ExpiresAt: now.Add(10 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-live-2",
	})
	if r, _ := eligSvc.EvaluateEligibility(ctx, toolMgr, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-bound-live", ToolVersion: "1.0.0",
	}); r.Eligible || r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("STD-05: degrading bound Settings dependency must block live eligibility, got %#v", r)
	}
}

// TestLot4_STD06_SecretReverificationBetweenPrepareAndSubmit verifies STD-06:
//   - Revocation, rotation (version bump), expiration, or consumer policy denial occurring AFTER PrepareToolCall (Ready)
//     and BEFORE MarkCallSubmitted (Queued) all fail closed!
func TestLot4_STD06_SecretReverificationBetweenPrepareAndSubmit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, consumerPolicy := newTestStudioSecretService(func() time.Time { return now })
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "edr:read", "validate-binding")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage, platformsettings.PermPlatformSettingsSandboxManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-std06-1")
	setReviewer := platformsettings.NewAuthContext("set-rev", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-std06-2")

	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-sec", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT Sec", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-rt-sec",
	})
	registerSecret := func(refID string, exp time.Time) {
		if _, err := secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: refID, Purpose: "EDR token",
			SecretType: "api-token", OpaqueLocator: "opaque:" + refID,
			AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"edr:read"},
			InitialState: platformsettings.SecretRefStateActive, ExpiresAt: exp,
		}); err != nil {
			t.Fatalf("register secret %s: %v", refID, err)
		}
	}
	registerSecret("sec-revoke", now.Add(20*time.Minute))
	registerSecret("sec-rotate", now.Add(20*time.Minute))
	registerSecret("sec-expire", now.Add(2*time.Minute))

	ts := NewInMemoryToolStore()
	td := &ToolDefinition{
		ID: "tool-sec-sub", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Sec Sub", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-sec"}},
		InputContract: &ToolInputContract{
			ToolID: "tool-sec-sub", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Parameters: []InputParameterDefinition{{
				Name: "cred", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
				SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "edr:read"},
			}},
		},
		RuntimeAvailability: RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			AuthoritativeSource: "settings", EvidenceRef: "ev-rt-sec", ToolVersion: "1.0.0",
		},
	}
	td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
	_ = ts.Put(ctx, td)

	sensPol := NewDefaultSensitiveInvocationPolicy()
	sensPol.AllowOperator("tenant-a", "op-sec")
	bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now }).WithSensitiveInvocationPolicy(sensPol)
	secAuth := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inSvc := NewDefaultToolInputServiceWithAuthorizer(ts, secAuth)
	callStore := NewInMemoryToolCallStore()
	callSvc := NewToolCallService(callStore, ts, inSvc, elig).WithClock(func() time.Time { return now })

	op := NewAuthContext("op-sec", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")

	prep := func(refID string) *ToolCallRecord {
		c, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-sec-sub", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "secret reverify",
			RuntimeSource: "rt-sec", ReturnOrigin: "/investigate/cases/case-1",
			Bindings: []InputBinding{{
				ParameterName: "cred", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
				SecretRef: &SecretReference{RefID: refID, Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"},
			}},
		})
		if errEnv != nil || c.State != CallStateReady || len(c.SecretBindings) != 1 || c.SecretBindings[0].PinnedVersion != 1 {
			t.Fatalf("prepare (%s) failed: %#v err=%v", refID, c, errEnv)
		}
		return c
	}

	// 1. Revoke between Ready and Queued -> MarkCallSubmitted MUST fail closed!
	cRev := prep("sec-revoke")
	if _, err := secretSvc.TransitionSecretReference(ctx, setReviewer, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-revoke", ExpectedVersion: 1,
		TargetState: platformsettings.SecretRefStateRevoked, Reason: "compromised",
	}); err != nil {
		t.Fatal(err)
	}
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cRev.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
		t.Fatalf("STD-06: revoked secret between Ready and Queued must fail closed (stale-reference), got %v", errEnv)
	}

	// 2. Rotate (version bump 1 -> 3) between Ready and Queued -> MarkCallSubmitted MUST fail closed!
	cRot := prep("sec-rotate")
	_, _ = secretSvc.TransitionSecretReference(ctx, setReviewer, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-rotate", ExpectedVersion: 1,
		TargetState: platformsettings.SecretRefStateRotating, Reason: "rotate start",
	})
	_, _ = secretSvc.TransitionSecretReference(ctx, setReviewer, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-rotate", ExpectedVersion: 2,
		TargetState: platformsettings.SecretRefStateActive, Reason: "rotate done",
	})
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cRot.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
		t.Fatalf("STD-06: rotated secret version drift between Ready and Queued must fail closed, got %v", errEnv)
	}

	// 3. Expire between Ready and Queued -> MarkCallSubmitted MUST fail closed!
	cExp := prep("sec-expire")
	now = now.Add(3 * time.Minute)
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cExp.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
		t.Fatalf("STD-06: expired secret between Ready and Queued must fail closed, got %v", errEnv)
	}

	// 4. Unwired secret authorizer at submission time fails closed (503)!
	now = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	registerSecret("sec-unwired", now.Add(20*time.Minute))
	cUnw := prep("sec-unwired")
	callSvcNoSec := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), elig).WithClock(func() time.Time { return now })
	if _, errEnv := callSvcNoSec.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cUnw.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime {
		t.Fatalf("STD-06: unwired secret authorizer at submit must fail closed 503, got %v", errEnv)
	}
}

// TestLot4_STD07_RuntimeReconciliationNoBypassAndObserverAuth verifies STD-07:
// - ReconcileRuntimeStatus rejects Ready -> Queued / Accepted / Running / Completed (no submission bypass!).
// - Missing/unauthorized/revoked RuntimeObserverAuthorizer fails closed (403).
// - Mismatched ToolID, ToolVersion, or conflicting RunID fails closed.
func TestLot4_STD07_RuntimeReconciliationNoBypassAndObserverAuth(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 12, 30, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-obs", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT Obs", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-obs",
	})
	ts := NewInMemoryToolStore()
	td := &ToolDefinition{
		ID: "tool-std07", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "STD07", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-obs"}},
		RuntimeAvailability: RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			AuthoritativeSource: "settings", EvidenceRef: "ev-obs", ToolVersion: "1.0.0",
		},
	}
	td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
	_ = ts.Put(ctx, td)

	bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now })
	callStore := NewInMemoryToolCallStore()
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("obs-legit", "tenant-a", "env-prod", "rt-obs")

	callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), elig).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(obsAuth)
	callSvcNoObs := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), elig).
		WithClock(func() time.Time { return now })

	op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
	obsCaller := NewAuthContext("obs-legit", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	legitCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "obs-legit", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-obs",
	})
	rogueCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "obs-rogue", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-obs",
	})

	readyCall, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-std07", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "bypass check",
		RuntimeSource: "rt-obs", ReturnOrigin: "/investigate/cases/case-1",
	})
	if errEnv != nil || readyCall.State != CallStateReady {
		t.Fatalf("prepare failed: %#v err=%v", readyCall, errEnv)
	}

	// 1. ReconcileRuntimeStatus MUST NOT bypass MarkCallSubmitted from CallStateReady!
	for _, target := range []ToolCallLifecycleState{CallStateQueued, CallStateAccepted, CallStateRunning, CallStateCompleted} {
		if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID,
			EventID: "ev-bypass-" + string(target), RuntimeSource: "rt-obs", TargetState: target, EventTime: now.Add(time.Second),
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("STD-07: Ready -> %s via ReconcileRuntimeStatus must fail closed, got %v", target, errEnv)
		}
	}

	// Submit properly (Ready -> Queued).
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", readyCall.CallID, ""); errEnv != nil {
		t.Fatalf("MarkCallSubmitted failed: %v", errEnv)
	}

	// 2. Unwired RuntimeObserverAuthorizer fails closed!
	if _, errEnv := callSvcNoObs.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID,
		EventID: "ev-noobs", RuntimeSource: "rt-obs", TargetState: CallStateAccepted, EventTime: now.Add(time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("STD-07: unwired RuntimeObserverAuthorizer must fail closed 403, got %v", errEnv)
	}

	// 3. Unauthorized rogue observer fails closed!
	if _, errEnv := callSvc.ReconcileRuntimeStatus(rogueCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID,
		EventID: "ev-rogue", RuntimeSource: "rt-obs", TargetState: CallStateAccepted, EventTime: now.Add(time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("STD-07: unauthorized observer must fail closed 403, got %v", errEnv)
	}

	// 4. Mismatched ToolID / ToolVersion fail closed; conflicting RunID fails closed!
	if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID,
		ToolID: "wrong-tool", EventID: "ev-bad-tool", RuntimeSource: "rt-obs", TargetState: CallStateAccepted, EventTime: now.Add(time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("STD-07: mismatched tool_id must fail closed 400, got %v", errEnv)
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID,
		ToolVersion: "2.0.0", EventID: "ev-bad-ver", RuntimeSource: "rt-obs", TargetState: CallStateAccepted, EventTime: now.Add(time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("STD-07: mismatched tool_version must fail closed 400, got %v", errEnv)
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID, RunID: "run-1",
		ToolID: "tool-std07", ToolVersion: "1.0.0", EventID: "ev-acc-1", RuntimeSource: "rt-obs", TargetState: CallStateAccepted, EventTime: now.Add(time.Second),
	}); errEnv != nil {
		t.Fatalf("legit accept failed: %v", errEnv)
	}
	if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID, RunID: "run-conflicting",
		EventID: "ev-run-conflict", RuntimeSource: "rt-obs", TargetState: CallStateRunning, EventTime: now.Add(2 * time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodeConcurrencyConflict {
		t.Fatalf("STD-07: conflicting run_id must fail closed 409, got %v", errEnv)
	}

	// 5. Revoking observer immediately blocks subsequent reconciliation!
	obsAuth.RevokeObserver("obs-legit", "tenant-a", "env-prod", "rt-obs")
	if _, errEnv := callSvc.ReconcileRuntimeStatus(legitCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: readyCall.CallID, RunID: "run-1",
		EventID: "ev-after-revoke", RuntimeSource: "rt-obs", TargetState: CallStateRunning, EventTime: now.Add(3 * time.Second),
	}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
		t.Fatalf("STD-07: revoked observer must fail closed 403, got %v", errEnv)
	}
}

// TestLot4_STD08_PartialAndPreRuntimeTimestampLifecycle verifies STD-08:
// - Partial verifies end-to-end with StartedAt + ObservedAt + zero CompletedAt + attested receipt.
// - Partial transitions cleanly to Completed, Failed, and Cancelled.
// - Expired/stale Partial fails closed; fabricated CompletedAt on Partial or Pre-runtime refusal fails closed!
func TestLot4_STD08_PartialAndPreRuntimeTimestampLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-part", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT Part", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-part",
	})
	ts := NewInMemoryToolStore()
	td := &ToolDefinition{
		ID: "tool-std08", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "STD08", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-part"}},
		RuntimeAvailability: RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			AuthoritativeSource: "settings", EvidenceRef: "ev-part", ToolVersion: "1.0.0",
		},
	}
	td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
	_ = ts.Put(ctx, td)

	outStore := NewInMemoryToolOutputContractStore()
	_ = outStore.Put(ctx, ToolOutputContract{
		ToolID: "tool-std08", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Description: "Partial contract", SupportsPartial: true,
		Fields: []OutputFieldDefinition{{Name: "chunk", FunctionalType: "string", Required: true}},
	})

	bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now })
	callStore := NewInMemoryToolCallStore()
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("obs-part", "tenant-a", "env-prod", "rt-part")
	callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), elig).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(obsAuth)
	verifier := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(func() time.Time { return now })
	outSvc := NewDefaultToolOutputService(outStore, ts).WithToolCallProvenanceVerifier(verifier)

	op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
	readerOnly := NewAuthContext("reader-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	obsCaller := NewAuthContext("obs-part", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	obsCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "obs-part", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-part",
	})

	// Helper to prepare, submit, and move to Partial with attested receipt.
	makePartialCall := func(corr string) (*ToolCallRecord, map[string]any, []TechnicalWarning) {
		c, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-std08", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-1", Reason: "partial test",
			RuntimeSource: "rt-part", ReturnOrigin: "/investigate/cases/case-1", CorrelationID: corr,
		})
		if errEnv != nil {
			t.Fatal(errEnv)
		}
		_, _ = callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", c.CallID, corr)
		now = now.Add(time.Second)
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c.CallID, RunID: "run-" + corr,
			EventID: "ev-run-" + corr, RuntimeSource: "rt-part", TargetState: CallStateRunning,
			ProgressPercent: 20, EventTime: now, FreshnessTTL: 2 * time.Minute, CorrelationID: corr,
		}); errEnv != nil {
			t.Fatalf("reconcile running (%s): %v", corr, errEnv)
		}
		partData := map[string]any{"chunk": "page-1"}
		partWarns := []TechnicalWarning{{Code: "PARTIAL_BATCH", Message: "1 of 2 pages"}}
		partDigest, err := computeCanonicalOutputDigest(ToolExecStatePartial, partData, "partial chunk 1", nil, partWarns, nil)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Second)
		res, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c.CallID, RunID: "run-" + corr,
			EventID: "ev-part-" + corr, RuntimeSource: "rt-part", TargetState: CallStatePartial,
			ProgressPercent: 50, OutputDigest: partDigest, ReceiptID: "rcpt-part-" + corr,
			EventTime: now, FreshnessTTL: 2 * time.Minute, CorrelationID: corr,
		})
		if errEnv != nil {
			t.Fatalf("reconcile partial (%s): %v", corr, errEnv)
		}
		return res.Call, partData, partWarns
	}

	// 1. Partial verifies end-to-end with StartedAt + ObservedAt + zero CompletedAt!
	c1, partData, partWarns := makePartialCall("corr-p1")
	outPart, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-std08", RawTechnicalOutputInput{
		State: ToolExecStatePartial, StructuredData: partData, HumanSummary: "partial chunk 1", Warnings: partWarns,
		Provenance: ToolCallProvenance{
			CallID: c1.CallID, RunID: "run-corr-p1", ToolID: "tool-std08", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
			RuntimeSource: "rt-part", CorrelationID: "corr-p1", InputRefs: c1.InputRefs,
			StartedAt: c1.StartedAt, ObservedAt: c1.LastRuntimeEventAt, FreshnessStatus: "fresh",
		},
	}, nil)
	if errEnv != nil || !outPart.ProvenanceVerified || !outPart.ResultAttested || outPart.State != ToolExecStatePartial ||
		!outPart.PartialPreserved || !outPart.Provenance.CompletedAt.IsZero() || !outPart.Provenance.ObservedAt.Equal(c1.LastRuntimeEventAt) {
		t.Fatalf("STD-08 partial verification failed: %#v err=%v", outPart, errEnv)
	}

	// 2. Partial -> Completed verifies cleanly with terminal CompletedAt!
	compData := map[string]any{"chunk": "page-1+page-2"}
	compDigest, _ := computeCanonicalOutputDigest(ToolExecStateComplete, compData, "complete", nil, nil, nil)
	now = now.Add(3 * time.Second)
	c1Done, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c1.CallID, RunID: "run-corr-p1",
		EventID: "ev-comp-p1", RuntimeSource: "rt-part", TargetState: CallStateCompleted,
		ProgressPercent: 100, OutputDigest: compDigest, ReceiptID: "rcpt-comp-p1", EventTime: now, CorrelationID: "corr-p1",
	})
	if errEnv != nil || c1Done.Call.State != CallStateCompleted {
		t.Fatalf("Partial -> Completed failed: %#v err=%v", c1Done, errEnv)
	}
	outComp, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-std08", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: compData, HumanSummary: "complete",
		Provenance: ToolCallProvenance{
			CallID: c1.CallID, RunID: "run-corr-p1", ToolID: "tool-std08", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
			RuntimeSource: "rt-part", CorrelationID: "corr-p1", InputRefs: c1Done.Call.InputRefs,
			StartedAt: c1Done.Call.StartedAt, CompletedAt: c1Done.Call.CompletedAt, FreshnessStatus: "fresh",
		},
	}, nil)
	if errEnv != nil || !outComp.ProvenanceVerified || outComp.State != ToolExecStateComplete {
		t.Fatalf("STD-08 Partial->Completed evaluation failed: %#v err=%v", outComp, errEnv)
	}

	// 3. Partial -> Failed and Partial -> Cancelled transitions!
	c2, _, _ := makePartialCall("corr-p2")
	now = now.Add(2 * time.Second)
	if r, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c2.CallID, RunID: "run-corr-p2",
		EventID: "ev-fail-p2", RuntimeSource: "rt-part", TargetState: CallStateFailed, EventTime: now, CorrelationID: "corr-p2",
	}); errEnv != nil || r.Call.State != CallStateFailed {
		t.Fatalf("Partial -> Failed failed: %#v err=%v", r, errEnv)
	}
	c3, _, _ := makePartialCall("corr-p3")
	now = now.Add(2 * time.Second)
	if r, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c3.CallID, RunID: "run-corr-p3",
		EventID: "ev-canc-p3", RuntimeSource: "rt-part", TargetState: CallStateCancelled, EventTime: now, CorrelationID: "corr-p3",
	}); errEnv != nil || r.Call.State != CallStateCancelled {
		t.Fatalf("Partial -> Cancelled failed: %#v err=%v", r, errEnv)
	}

	// 4. Stale / expired Partial fails closed!
	cStale, staleData, staleWarns := makePartialCall("corr-stale")
	now = now.Add(3 * time.Minute)
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-std08", RawTechnicalOutputInput{
		State: ToolExecStatePartial, StructuredData: staleData, HumanSummary: "partial chunk 1", Warnings: staleWarns,
		Provenance: ToolCallProvenance{
			CallID: cStale.CallID, RunID: "run-corr-stale", ToolID: "tool-std08", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
			RuntimeSource: "rt-part", CorrelationID: "corr-stale", InputRefs: cStale.InputRefs,
			StartedAt: cStale.StartedAt, ObservedAt: cStale.LastRuntimeEventAt, FreshnessStatus: "fresh",
		},
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("STD-08: stale expired partial must fail closed, got %v", errEnv)
	}

	// 5. Pre-runtime refusal (PermissionBlocked) verifies with ObservedAt and zero CompletedAt, never fabricating CompletedAt!
	refusedCall, errEnv := callSvc.PrepareToolCall(ctx, readerOnly, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-std08", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-refused", Reason: "no deploy perm",
		RuntimeSource: "rt-part", ReturnOrigin: "/investigate/cases/case-refused", CorrelationID: "corr-refused",
	})
	if errEnv != nil || refusedCall.State != CallStatePermissionBlocked {
		t.Fatalf("expected permission-blocked call, got %#v err=%v", refusedCall, errEnv)
	}
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &readerOnly, "tenant-a", "tool-std08", RawTechnicalOutputInput{
		State: ToolExecStatePermissionBlocked, HumanSummary: "blocked pre-runtime",
		Provenance: ToolCallProvenance{
			CallID: refusedCall.CallID, ToolID: "tool-std08", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "reader-1",
			RuntimeSource: "rt-part", CorrelationID: "corr-refused",
			ObservedAt: now, CompletedAt: now, FreshnessStatus: "fresh",
		},
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
		t.Fatalf("STD-08: fabricated CompletedAt on pre-runtime refusal must fail closed, got %v", errEnv)
	}
	refusedOut, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &readerOnly, "tenant-a", "tool-std08", RawTechnicalOutputInput{
		State: ToolExecStatePermissionBlocked, HumanSummary: "blocked pre-runtime",
		Provenance: ToolCallProvenance{
			CallID: refusedCall.CallID, ToolID: "tool-std08", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "reader-1",
			RuntimeSource: "rt-part", CorrelationID: "corr-refused",
			ObservedAt: now, FreshnessStatus: "fresh",
		},
	}, nil)
	if errEnv != nil || !refusedOut.ProvenanceVerified || refusedOut.ResultAttested || !refusedOut.Provenance.CompletedAt.IsZero() {
		t.Fatalf("STD-08/P1-1: pre-runtime refusal with ObservedAt should verify as unexecuted (ProvenanceVerified=true, ResultAttested=false) without CompletedAt, got %#v err=%v", refusedOut, errEnv)
	}
	// P1-1: Unexecuted pre-runtime refusals MUST NOT be linkable as executed consumer outputs!
	if _, errEnv := outSvc.PrepareConsumerOutputLink(ctx, &readerOnly, ConsumerOutputLinkRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", TargetProduct: "investigate", TargetObjectRef: "case-refused", Outcome: refusedOut, CorrelationID: "corr-refused",
	}); errEnv == nil {
		t.Fatal("P1-1: PrepareConsumerOutputLink must reject unexecuted pre-runtime refusal (ResultAttested=false)")
	}
}

// TestLot4_STD09_VersionBoundRuntimeHealthAndExpiryAlignment verifies STD-09 and R-04:
// - Tool v1.0.0 (dep rt-v1) vs v2.0.0 (dep rt-v2): health proof is bound strictly to exact pinned version & dependencies digest.
// - Updating v2.0.0 NEVER propagates to v1.0.0.
// - Caller clock cannot extend ExpiresAt past Settings authoritative ExpiresAt.
// - ToolService display projections and EligibilityService enforce identical expiration rules.
func TestLot4_STD09_VersionBoundRuntimeHealthAndExpiryAlignment(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)

	depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
	secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
	setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")

	shortExp := now.Add(90 * time.Second)
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-v1", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT V1", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now.Add(-10 * time.Second), ExpiresAt: shortExp, AuthoritativeSource: "settings", EvidenceRef: "ev-v1",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-v2", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "RT V2", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now.Add(-5 * time.Second), ExpiresAt: now.Add(4 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-v2",
	})

	ts := NewInMemoryToolStore()
	v1 := &ToolDefinition{
		ID: "tool-ver", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Tool Ver", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		SupportedOperations: []string{"op"}, Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-v1"}},
		RuntimeAvailability: unverifiedRuntimeAvailability(),
	}
	v2 := &ToolDefinition{
		ID: "tool-ver", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Tool Ver", Purpose: "p",
		Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
		Version:         VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now.Add(time.Second), IsImmutable: true},
		FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		SupportedOperations: []string{"op"}, Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-v2"}},
		RuntimeAvailability: unverifiedRuntimeAvailability(),
	}
	_ = ts.RegisterVersion(ctx, v1)
	_ = ts.RegisterVersion(ctx, v2)

	healthAuth := NewPlatformSettingsRuntimeHealthAuthority(depSvc, ts)
	toolSvc := NewDefaultToolService(ts).WithRuntimeHealthAuthority(healthAuth).WithClock(func() time.Time { return now })
	boundSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
	eligSvc := NewEligibilityService(ts, boundSvc).WithClock(func() time.Time { return now })

	repAuth := NewAuthContext("rep-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	repCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "rep-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
	})
	op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage).WithEnvironment("env-prod", "env-prod")

	// Update ONLY v2.0.0 -> v1.0.0 MUST stay unverified!
	if err := toolSvc.SetRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-ver", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-v2",
	}); err != nil {
		t.Fatalf("SetRuntimeAvailability v2 failed: %v", err)
	}
	inspV1, err := toolSvc.InspectToolVersion(ctx, &op, "tenant-a", "tool-ver", "1.0.0")
	if err != nil || inspV1.RuntimeAvailability.IsAvailable {
		t.Fatalf("STD-09: v2 health update leaked to v1: %#v err=%v", inspV1, err)
	}
	inspV2, err := toolSvc.InspectToolVersion(ctx, &op, "tenant-a", "tool-ver", "2.0.0")
	if err != nil || !inspV2.RuntimeAvailability.IsAvailable || inspV2.RuntimeAvailability.ToolVersion != "2.0.0" {
		t.Fatalf("STD-09: v2 should be available with pinned ToolVersion=2.0.0, got %#v err=%v", inspV2, err)
	}

	// Update v1.0.0 explicitly via SetVersionRuntimeAvailability with caller attempting to extend ExpiresAt to +10h ->
	// authoritative Settings shortExp (90s) MUST win!
	if err := toolSvc.SetVersionRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-ver", "1.0.0", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(10 * time.Hour), EvidenceRef: "ev-v1",
	}); err != nil {
		t.Fatalf("SetVersionRuntimeAvailability v1 failed: %v", err)
	}
	storedV1, _ := ts.GetByVersion(ctx, "tenant-a", "tool-ver", "1.0.0")
	if !storedV1.RuntimeAvailability.ExpiresAt.Equal(shortExp) {
		t.Fatalf("STD-09: caller clock extended ExpiresAt past Settings authoritative bound: got %v want %v", storedV1.RuntimeAvailability.ExpiresAt, shortExp)
	}
	// EligibilityService and evaluateToolRuntimeHealthProof agree at t=now (valid) and t=shortExp+1s (expired)!
	if r, _ := eligSvc.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ver", ToolVersion: "1.0.0",
	}); !r.Eligible {
		t.Fatalf("STD-09: v1 should be eligible before shortExp, got %#v", r)
	}
	now = shortExp.Add(time.Second)
	if _, ok := evaluateToolRuntimeHealthProof(storedV1, storedV1.RuntimeAvailability, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("STD-09: proof must be stale after authoritative shortExp")
	}
	if r, _ := eligSvc.EvaluateEligibility(ctx, op, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-ver", ToolVersion: "1.0.0",
	}); r.Eligible || r.State != EligibilityStateRuntimeUnavailable {
		t.Fatalf("STD-09: EligibilityService must agree proof expired after shortExp, got %#v", r)
	}

	// DependenciesDigest mismatch invalidates proof immediately!
	mutatedV1 := storedV1.Clone()
	mutatedV1.Dependencies = append(mutatedV1.Dependencies, Dependency{Kind: "provider", RefID: "new-dep"})
	if _, ok := evaluateToolRuntimeHealthProof(mutatedV1, mutatedV1.RuntimeAvailability, shortExp.Add(-10*time.Second), DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("STD-09: proof must be invalidated when tool dependencies change")
	}
}

// TestLot4_Section71_LosslessStructuredAuditDiffsAndStoreValidation verifies §71 and R-03:
// - AssignOwner JSON audit diff includes owner_type and display_name.
// - Tags/operations/limitations containing commas & semicolons are serialized losslessly as JSON arrays.
// - Secret-like values carry explicit structured {"masked":true,"value":"..."} markers.
// - unifiedToolStoreView.UpdateDraft rejects invalid tool records.
func TestLot4_Section71_LosslessStructuredAuditDiffsAndStoreValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)

	unified := NewInMemoryUnifiedStudioStore()
	catSvc := NewCatalogService(unified.CatalogStore())
	toolSvc := NewDefaultToolService(unified.ToolStore())

	auth := NewAuthContext("author-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermStudioArtifactManage,
	).WithEnvironment("env-dev", "env-dev")

	// 1. AssignOwner captures full OwnerType and DisplayName in JSON!
	_, _ = unified.CatalogStore().Create(ctx, &Asset{
		ID: "sk-audit", TenantID: "tenant-a", EnvironmentID: "env-dev", Type: AssetKindSkill,
		Name: "Audit Skill", DisplayName: "Audit Skill", LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStateDraft,
		Version:   VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now},
		Owner:     Owner{OwnerID: "owner-old", OwnerName: "Old Team", OwnerType: "team", DisplayName: "Old Display; Team, A"},
		CreatedAt: now, UpdatedAt: now,
	})
	respOwn, err := catSvc.AssignOwner(ctx, auth, AssignOwnerRequest{
		TenantRef: "tenant-a", AssetID: "sk-audit",
		NewOwner: Owner{OwnerID: "owner-new", OwnerName: "New User", OwnerType: "user", DisplayName: "Alice, Sec; Ops"},
		Reason:   "Transfer ownership",
	})
	if err != nil {
		t.Fatalf("AssignOwner failed: %v", err)
	}
	ownRec := respOwn.Asset.AuditTrail[len(respOwn.Asset.AuditTrail)-1]
	var oldOwn, newOwn map[string]any
	if err := json.Unmarshal([]byte(ownRec.OldMetadata), &oldOwn); err != nil {
		t.Fatalf("OldMetadata not valid JSON: %v (%s)", err, ownRec.OldMetadata)
	}
	if err := json.Unmarshal([]byte(ownRec.NewMetadata), &newOwn); err != nil {
		t.Fatalf("NewMetadata not valid JSON: %v (%s)", err, ownRec.NewMetadata)
	}
	if oldOwn["owner_type"] != "team" || oldOwn["display_name"] != "Old Display; Team, A" ||
		newOwn["owner_type"] != "user" || newOwn["display_name"] != "Alice, Sec; Ops" {
		t.Fatalf("§71: owner audit diff lost owner_type or display_name: old=%v new=%v", oldOwn, newOwn)
	}

	// 2. Tags containing commas and semicolons stay lossless JSON arrays, and secrets use explicit masked object!
	respMeta, err := catSvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
		TenantRef: "tenant-a", AssetID: "sk-audit",
		Tags:        []string{"tier,1;critical", "ops;a,b"},
		Description: "Contains api_key=sk-synthetic1234567890",
	})
	if err != nil {
		t.Fatalf("UpdateDraftMetadata failed: %v", err)
	}
	metaRec := respMeta.Asset.AuditTrail[len(respMeta.Asset.AuditTrail)-1]
	var newMeta map[string]any
	if err := json.Unmarshal([]byte(metaRec.NewMetadata), &newMeta); err != nil {
		t.Fatalf("NewMetadata not valid JSON: %v", err)
	}
	tagsRaw, ok := newMeta["tags"].([]any)
	if !ok || len(tagsRaw) != 2 || tagsRaw[0] != "tier,1;critical" || tagsRaw[1] != "ops;a,b" {
		t.Fatalf("§71: tags with commas/semicolons corrupted: %#v", newMeta["tags"])
	}
	descMasked, ok := newMeta["description"].(map[string]any)
	if !ok || descMasked["masked"] != true || strings.Contains(descMasked["value"].(string), "sk-synthetic1234567890") {
		t.Fatalf("§71: secret description must use explicit masked object without leak, got %#v", newMeta["description"])
	}

	// 3. unifiedToolStoreView.UpdateDraft rejects invalid tool records!
	if _, err := toolSvc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-dev", ID: "tool-val-draft",
		Name: "Valid Tool", Purpose: "p", ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"op;1,2"},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if _, err := unified.ToolStore().UpdateDraft(ctx, "tenant-a", "tool-val-draft", func(td *ToolDefinition) error {
		td.FunctionalState = ToolFunctionalState("bogus-state")
		return nil
	}); err == nil {
		t.Fatal("§71/R-03: unifiedToolStoreView.UpdateDraft must reject invalid tool record mutations")
	}

	// 4. Exercise audit_diff.go + evaluateToolRuntimeHealthProof edge paths cleanly.
	if o, n, err := buildStructuredMetadataAuditDiff(nil, nil); err != nil || o != "" || n != "" {
		t.Fatalf("nil metadata diff mismatch: %q %q %v", o, n, err)
	}
	if o, n, err := buildStructuredDraftToolAuditDiff(nil, nil); err != nil || o != "" || n != "" {
		t.Fatalf("nil draft tool diff mismatch: %q %q %v", o, n, err)
	}
	if d := computeToolDependenciesDigest(nil); d != "" {
		t.Fatalf("nil tool digest expected empty, got %q", d)
	}
	if scrubbed, ok := scrubAuditValue("raw\x00ctrl").(string); !ok || strings.Contains(scrubbed, "\x00") {
		t.Fatalf("control rune must be stripped cleanly, got %#v", scrubbed)
	}
	if masked, ok := scrubAuditValue("gh" + "p_syntheticAuditRaw123456").(map[string]any); !ok || masked["masked"] != true {
		t.Fatalf("raw token must produce structured masked marker, got %#v", masked)
	}
	if _, ok := evaluateToolRuntimeHealthProof(nil, RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "degraded"}, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("contradictory runtime availability must fail closed")
	}
	if _, ok := evaluateToolRuntimeHealthProof(nil, RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: time.Time{}}, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("zero CheckedAt must fail closed")
	}
	if _, ok := evaluateToolRuntimeHealthProof(nil, RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(10 * time.Minute)}, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("future CheckedAt must fail closed")
	}
	if _, ok := evaluateToolRuntimeHealthProof(nil, RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now.Add(-10 * time.Minute)}, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("expired zero-ExpiresAt proof must fail closed")
	}
	if _, ok := evaluateToolRuntimeHealthProof(&ToolDefinition{Version: VersionInfo{SemVer: "2.0.0"}}, RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(2 * time.Minute), ToolVersion: "1.0.0",
	}, now, DefaultRuntimeHealthMaxAge); ok {
		t.Fatal("ToolVersion mismatch must fail closed")
	}
	// Exercise DefaultRuntimeObserverAuthorizer nil/wildcard/mismatch branches.
	var nilObs *DefaultRuntimeObserverAuthorizer
	if ok, _, _ := nilObs.AuthorizeRuntimeObserver(ctx, AuthenticatedRuntimeReconciler{}, &ToolCallRecord{}); ok {
		t.Fatal("nil observer authorizer must fail closed")
	}
	obs := NewDefaultRuntimeObserverAuthorizer()
	obs.AuthorizeObserver("*", "tenant-a", "env-prod", "rt-1")
	if ok, _, _ := obs.AuthorizeRuntimeObserver(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "*", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1"}, &ToolCallRecord{TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1"}); ok {
		t.Fatal("wildcard observer must fail closed")
	}
	if ok, _, _ := obs.AuthorizeRuntimeObserver(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "o1", TenantID: "tenant-b", EnvironmentID: "env-prod", RuntimeSource: "rt-1"}, &ToolCallRecord{TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1"}); ok {
		t.Fatal("tenant mismatch observer must fail closed")
	}
	if ok, _, _ := obs.AuthorizeRuntimeObserver(ctx, AuthenticatedRuntimeReconciler{ReconcilerID: "o1", TenantID: "tenant-a", EnvironmentID: "env-dev", RuntimeSource: "rt-1"}, &ToolCallRecord{TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-1"}); ok {
		t.Fatal("env mismatch observer must fail closed")
	}
}

// TestLot4_Section75_StudioSettingsDurableEndToEndJourney exercises the COMPLETE §75 durable
// Studio + Settings integration journey including restart recovery and every required negative case,
// while strictly respecting REQ-PROD-006 (no invented real execution).
func TestLot4_Section75_StudioSettingsDurableEndToEndJourney(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	secretPath := filepath.Join(tmp, "secrets.json")
	depPath := filepath.Join(tmp, "deps.json")
	catPath := filepath.Join(tmp, "catalog.json")
	toolPath := filepath.Join(tmp, "tools.json")
	callPath := filepath.Join(tmp, "calls.json")

	// Open durable stores.
	secretStore, err := platformsettings.NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	depStore, err := platformsettings.NewFileDependencyProjectionStore(depPath)
	if err != nil {
		t.Fatal(err)
	}
	unified, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatal(err)
	}
	callStore, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatal(err)
	}

	gate := platformsettings.NewDefaultClass2GovernanceGate()
	for _, act := range []string{
		platformsettings.ActionSecretRegister, platformsettings.ActionSecretRevoke,
	} {
		gate.AllowScope("tenant-a", "env-prod", act)
	}
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-dependency")
	consumerPolicy.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-binding")
	secretSvc := platformsettings.NewSecretReferenceService(secretStore).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(func() time.Time { return now })

	setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsModelProviderManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-75-1")
	setRev := platformsettings.NewAuthContext("set-rev", "tenant-a",
		platformsettings.PermPlatformSettingsSecretRefManage,
	).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-75-2")

	// Seed Settings projections: healthy mandatory rt-prod, unavailable optional prov-opt-down, active secret sec-siem.
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-prod", Kind: platformsettings.DependencyKindRuntime,
		DisplayName: "Prod Runtime", HealthState: platformsettings.DependencyStateAvailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings-ctrl", EvidenceRef: "ev-rt-prod",
	})
	_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "prov-opt-down", Kind: platformsettings.DependencyKindProvider,
		DisplayName: "Optional Enricher", HealthState: platformsettings.DependencyStateUnavailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		CheckedAt: now, ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings-ctrl", EvidenceRef: "ev-opt-down",
	})
	_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-siem", Purpose: "SIEM query token",
		SecretType: "api-token", OpaqueLocator: "opaque:siem-prod",
		AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"siem:read"},
		InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(30 * time.Minute),
	})

	boundSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithUnifiedStore(unified).WithClock(func() time.Time { return now })
	healthAuth := NewPlatformSettingsRuntimeHealthAuthority(depSvc, unified.ToolStore())
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithRuntimeHealthAuthority(healthAuth).WithClock(func() time.Time { return now })
	secAuth := NewPlatformSettingsSecretAuthorizer(secretSvc)
	inputSvc := NewDefaultToolInputServiceWithAuthorizer(unified.ToolStore(), secAuth)
	sensPol := NewDefaultSensitiveInvocationPolicy()
	sensPol.AllowOperator("tenant-a", "analyst-75")
	eligSvc := NewEligibilityService(unified.ToolStore(), boundSvc).
		WithClock(func() time.Time { return now }).
		WithSensitiveInvocationPolicy(sensPol)
	obsAuth := NewDefaultRuntimeObserverAuthorizer()
	obsAuth.AuthorizeObserver("obs-prod", "tenant-a", "env-prod", "rt-prod")
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).
		WithClock(func() time.Time { return now }).
		WithRuntimeObserverAuthorizer(obsAuth)
	outStore := NewInMemoryToolOutputContractStore()
	verifier := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(func() time.Time { return now })
	outSvc := NewDefaultToolOutputService(outStore, unified.ToolStore()).WithToolCallProvenanceVerifier(verifier)

	designer := NewAuthContext("des-75", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).WithEnvironment("env-prod", "env-prod")
	analyst := NewAuthContext("analyst-75", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead, PermInvestigateArtifactRead, PermGovernResultRead, PermCommandRead).WithEnvironment("env-prod", "env-prod")
	repAuth := NewAuthContext("rep-75", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	repCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "rep-75", TenantID: "tenant-a", EnvironmentID: "env-prod",
	})
	obsCaller := NewAuthContext("obs-prod", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	obsCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
		ReconcilerID: "obs-prod", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-prod",
	})

	// 1. Asset -> Tool v1.0.0 (mandatory rt-prod + unavailable optional prov-opt-down + secret ref) + v2.0.0 (Class 3 requiring Govern).
	draft, err := toolSvc.CreateDraftTool(ctx, &designer, &CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "tool-siem-75",
		Name: "SIEM Lookup", Purpose: "Query SIEM alerts deterministically",
		Owner: Owner{OwnerID: "secops", OwnerName: "SecOps", OwnerType: "team"}, ExecutionNature: ExecutionNatureDeterministic,
		SupportedOperations: []string{"search_alerts"},
		Dependencies: []Dependency{
			{Kind: "runtime", RefID: "rt-prod", IsOptional: false},
			{Kind: "provider", RefID: "prov-opt-down", IsOptional: true},
		},
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
	})
	if err != nil {
		t.Fatal(err)
	}
	v1 := draft.Clone()
	v1.Version = VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true}
	v1.FunctionalState = ToolStateAvailableReference
	v1.InputContract = &ToolInputContract{
		ToolID: "tool-siem-75", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Parameters: []InputParameterDefinition{
			{Name: "query", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "siem_tok", FunctionalType: FunctionalTypeSecretRef, Required: true, IsSensitive: true,
				SecretRefPolicy: &SecretRefPolicy{AllowedSecretTypes: []string{"api-token"}, RequiredScope: "siem:read"}},
		},
	}
	if err := unified.ToolStore().RegisterVersion(ctx, v1); err != nil {
		t.Fatal(err)
	}
	// Bind real canonical Tool v1.0.0 to rt-prod & sec-siem, and set v1.0.0 runtime health!
	if _, errEnv := boundSvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-siem-75", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "rt-prod", Kind: StudioDepKindRuntime, Purpose: "mandatory runtime",
	}); errEnv != nil {
		t.Fatalf("bind rt-prod: %v", errEnv)
	}
	if _, errEnv := boundSvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-siem-75", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "sec-siem", Kind: StudioDepKindSecretReference, Purpose: "SIEM cred",
		ExpectedSecretType: "api-token", RequiredScope: "siem:read",
	}); errEnv != nil {
		t.Fatalf("bind sec-siem: %v", errEnv)
	}
	if err := toolSvc.SetVersionRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-siem-75", "1.0.0", RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-rt-prod",
	}); err != nil {
		t.Fatalf("SetVersionRuntimeAvailability v1: %v", err)
	}
	// Register v2.0.0 (Class 3 -> governance-required, unverified runtime -> independent from v1!).
	v2 := v1.Clone()
	v2.Version = VersionInfo{VersionID: "v2", SemVer: "2.0.0", CreatedAt: now.Add(time.Second), IsImmutable: true}
	v2.ActionClass = ActionClass3Effect
	v2.RiskClassification = RiskClassificationHigh
	v2.RuntimeAvailability = unverifiedRuntimeAvailability()
	if err := unified.ToolStore().RegisterVersion(ctx, v2); err != nil {
		t.Fatal(err)
	}
	// Register output contract for v1.0.0.
	if err := outStore.Put(ctx, ToolOutputContract{
		ToolID: "tool-siem-75", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Description: "SIEM output", SupportsPartial: true, SupportsArtifacts: true,
		Fields: []OutputFieldDefinition{{Name: "hits", FunctionalType: "integer", Required: true}},
	}); err != nil {
		t.Fatal(err)
	}

	// Negative A (Version change + Governance refusal): v2.0.0 without Govern Decision returns governance-required!
	if r, _ := eligSvc.EvaluateEligibility(ctx, analyst, EvaluateEligibilityRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-siem-75", ToolVersion: "2.0.0",
	}); r.Eligible || r.State != EligibilityStateGovernanceRequired {
		t.Fatalf("§75 governance refusal for v2 failed: %#v", r)
	}

	// 2. Positive full journey on v1.0.0 (optional dep unavailable does NOT block!):
	bindings := []InputBinding{
		{ParameterName: "query", SourceType: BindingSourceLiteral, Value: "src_ip:10.0.0.5"},
		{ParameterName: "siem_tok", SourceType: BindingSourceSecretRef, TenantID: "tenant-a", EnvironmentID: "env-prod",
			SecretRef: &SecretReference{RefID: "sec-siem", Owner: "Settings", TenantID: "tenant-a", EnvironmentID: "env-prod", SecretType: "api-token", IsMasked: true, MaskedValue: "***"}},
	}
	call1, errEnv := callSvc.PrepareToolCall(ctx, analyst, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-siem-75", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-75", Reason: "SIEM enrichment",
		Bindings: bindings, RuntimeSource: "rt-prod", ReturnOrigin: "/investigate/cases/case-75",
		CorrelationID: "corr-75-ok", RequireAvailableReference: true,
	})
	if errEnv != nil || call1.State != CallStateReady {
		t.Fatalf("§75 prepare call1 failed: %#v err=%v", call1, errEnv)
	}
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, analyst, "tenant-a", "env-prod", call1.CallID, "corr-75-ok"); errEnv != nil {
		t.Fatalf("§75 submit call1 failed: %v", errEnv)
	}
	// Partial observation (via Running -> Partial) -> Partial output verified -> Completed observation -> Complete output verified -> Consumer handoff!
	now = now.Add(time.Second)
	if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: call1.CallID, RunID: "run-75-1",
		EventID: "ev-75-run", RuntimeSource: "rt-prod", TargetState: CallStateRunning,
		ProgressPercent: 10, EventTime: now, CorrelationID: "corr-75-ok",
	}); errEnv != nil {
		t.Fatalf("§75 running reconcile: %v", errEnv)
	}
	partData := map[string]any{"hits": 3}
	partDig, _ := computeCanonicalOutputDigest(ToolExecStatePartial, partData, "partial hits", nil, nil, nil)
	now = now.Add(2 * time.Second)
	partRec, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: call1.CallID, RunID: "run-75-1",
		EventID: "ev-75-part", RuntimeSource: "rt-prod", TargetState: CallStatePartial,
		ProgressPercent: 40, OutputDigest: partDig, ReceiptID: "rcpt-75-part", EventTime: now, CorrelationID: "corr-75-ok",
	})
	if errEnv != nil {
		t.Fatalf("§75 partial reconcile: %v", errEnv)
	}
	partOut, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &analyst, "tenant-a", "tool-siem-75", RawTechnicalOutputInput{
		State: ToolExecStatePartial, StructuredData: partData, HumanSummary: "partial hits",
		Provenance: ToolCallProvenance{
			CallID: call1.CallID, RunID: "run-75-1", ToolID: "tool-siem-75", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "analyst-75",
			RuntimeSource: "rt-prod", CorrelationID: "corr-75-ok", InputRefs: partRec.Call.InputRefs,
			StartedAt: partRec.Call.StartedAt, ObservedAt: partRec.Call.LastRuntimeEventAt, FreshnessStatus: "fresh",
		},
	}, nil)
	if errEnv != nil || !partOut.ProvenanceVerified || !partOut.ResultAttested {
		t.Fatalf("§75 partial output verify failed: %#v err=%v", partOut, errEnv)
	}

	compData := map[string]any{"hits": 7}
	compArt := []OutputArtifactRef{{RefID: "art-75-1", Kind: "query-log", TenantID: "tenant-a", EnvironmentID: "env-prod", Owner: "rt-prod", ReadOnly: true}}
	compDig, _ := computeCanonicalOutputDigest(ToolExecStateComplete, compData, "7 SIEM hits", compArt, nil, nil)
	now = now.Add(3 * time.Second)
	compRec, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: call1.CallID, RunID: "run-75-1",
		EventID: "ev-75-done", RuntimeSource: "rt-prod", TargetState: CallStateCompleted,
		ProgressPercent: 100, ProducedRefs: []string{"art-75-1"}, OutputDigest: compDig, ReceiptID: "rcpt-75-done",
		EventTime: now, CorrelationID: "corr-75-ok",
	})
	if errEnv != nil {
		t.Fatalf("§75 complete reconcile: %v", errEnv)
	}
	compOut, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &analyst, "tenant-a", "tool-siem-75", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: compData, HumanSummary: "7 SIEM hits", ArtifactRefs: compArt,
		Provenance: ToolCallProvenance{
			CallID: call1.CallID, RunID: "run-75-1", ToolID: "tool-siem-75", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "analyst-75",
			RuntimeSource: "rt-prod", CorrelationID: "corr-75-ok", InputRefs: compRec.Call.InputRefs,
			StartedAt: compRec.Call.StartedAt, CompletedAt: compRec.Call.CompletedAt, FreshnessStatus: "fresh",
		},
	}, nil)
	if errEnv != nil || !compOut.ProvenanceVerified || !compOut.ResultAttested || compOut.AutoPromoted {
		t.Fatalf("§75 complete output verify failed: %#v err=%v", compOut, errEnv)
	}
	// Incompatible/tampered result rejected!
	if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &analyst, "tenant-a", "tool-siem-75", RawTechnicalOutputInput{
		State: ToolExecStateComplete, StructuredData: map[string]any{"hits": 999}, HumanSummary: "tampered", ArtifactRefs: compArt,
		Provenance: ToolCallProvenance{
			CallID: call1.CallID, RunID: "run-75-1", ToolID: "tool-siem-75", ToolVersion: "1.0.0",
			TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "analyst-75",
			RuntimeSource: "rt-prod", CorrelationID: "corr-75-ok", InputRefs: compRec.Call.InputRefs,
			StartedAt: compRec.Call.StartedAt, CompletedAt: compRec.Call.CompletedAt, FreshnessStatus: "fresh",
		},
	}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
		t.Fatalf("§75 tampered result must fail closed, got %v", errEnv)
	}
	// Consumer handoffs (Investigate & Govern) are read-only and non-promoted.
	for _, prod := range []string{"investigate", "govern"} {
		link, lErr := outSvc.PrepareConsumerOutputLink(ctx, &analyst, ConsumerOutputLinkRequest{
			TenantRef: "tenant-a", EnvironmentRef: "env-prod", TargetProduct: prod, TargetObjectRef: "case-75", Outcome: compOut,
		})
		if lErr != nil || !link.ReadOnly || link.AutoPromoted || link.Requalified {
			t.Fatalf("§75 consumer link (%s) failed: %#v err=%v", prod, link, lErr)
		}
	}
	// REQ-PROD-006: execution verbs permanently blocked!
	if err := toolSvc.Invoke(ctx, &analyst, "tool-siem-75", nil); err == nil || !strings.Contains(err.Error(), string(ErrorCodeExecutionBlocked)) {
		t.Fatalf("REQ-PROD-006: Invoke must remain permanently blocked, got %v", err)
	}

	// Negative B (Secret revoked between prepare & submit):
	callRev, errEnv := callSvc.PrepareToolCall(ctx, analyst, PrepareToolCallRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-siem-75", ToolVersion: "1.0.0",
		CallerProduct: "investigate", CallerObjectRef: "case-75b", Reason: "revoke mid-flight",
		Bindings: bindings, RuntimeSource: "rt-prod", ReturnOrigin: "/investigate/cases/case-75b",
	})
	if errEnv != nil || callRev.State != CallStateReady {
		t.Fatalf("prepare callRev failed: %#v err=%v", callRev, errEnv)
	}
	if _, err := secretSvc.TransitionSecretReference(ctx, setRev, platformsettings.TransitionSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-siem", ExpectedVersion: 1,
		TargetState: platformsettings.SecretRefStateRevoked, Reason: "revoked in §75 test",
	}); err != nil {
		t.Fatal(err)
	}
	if _, errEnv := callSvc.MarkCallSubmitted(ctx, analyst, "tenant-a", "env-prod", callRev.CallID, ""); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
		t.Fatalf("§75: revoked secret must block MarkCallSubmitted, got %v", errEnv)
	}

	// 3. Restart / Reopen ALL durable file stores from disk and verify intact recovery!
	reopenedUnified, err := NewFileUnifiedStudioStore(catPath, toolPath)
	if err != nil {
		t.Fatalf("reopen FileUnifiedStudioStore: %v", err)
	}
	reopenedCalls, err := NewFileToolCallStore(callPath)
	if err != nil {
		t.Fatalf("reopen FileToolCallStore: %v", err)
	}
	reopenedSecrets, err := platformsettings.NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatalf("reopen FileSecretReferenceStore: %v", err)
	}
	reopenedDeps, err := platformsettings.NewFileDependencyProjectionStore(depPath)
	if err != nil {
		t.Fatalf("reopen FileDependencyProjectionStore: %v", err)
	}

	gotV1, err := reopenedUnified.ToolStore().GetByVersion(ctx, "tenant-a", "tool-siem-75", "1.0.0")
	if err != nil || gotV1 == nil || !gotV1.RuntimeAvailability.IsAvailable {
		t.Fatalf("§75 restart: v1 tool availability lost: %#v err=%v", gotV1, err)
	}
	gotCall1, err := reopenedCalls.Get(ctx, "tenant-a", call1.CallID)
	if err != nil || gotCall1.State != CallStateCompleted || gotCall1.ExecutionReceipt == nil || gotCall1.ExecutionReceipt.OutputDigest != compDig {
		t.Fatalf("§75 restart: completed call + execution receipt lost: %#v err=%v", gotCall1, err)
	}
	gotSec, err := reopenedSecrets.Get(ctx, "tenant-a", "sec-siem")
	if err != nil || gotSec.State != platformsettings.SecretRefStateRevoked {
		t.Fatalf("§75 restart: revoked secret state lost: %#v err=%v", gotSec, err)
	}
	gotDep, err := reopenedDeps.Get(ctx, "tenant-a", "rt-prod")
	if err != nil || gotDep.HealthState != platformsettings.DependencyStateAvailable {
		t.Fatalf("§75 restart: runtime projection lost: %#v err=%v", gotDep, err)
	}
}

// nonVersionedOnlyToolStore implements VersionedToolStore WITHOUT ToolVersionAvailabilityStore.
type nonVersionedOnlyToolStore struct {
	inner *InMemoryToolStore
}

func (s *nonVersionedOnlyToolStore) Get(ctx context.Context, tenantID, toolID string) (*ToolDefinition, error) {
	return s.inner.Get(ctx, tenantID, toolID)
}
func (s *nonVersionedOnlyToolStore) Create(ctx context.Context, tool *ToolDefinition) error {
	return s.inner.Create(ctx, tool)
}
func (s *nonVersionedOnlyToolStore) GetByVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	return s.inner.GetByVersion(ctx, tenantID, toolID, version)
}
func (s *nonVersionedOnlyToolStore) List(ctx context.Context, tenantID string) ([]*ToolDefinition, error) {
	return s.inner.List(ctx, tenantID)
}
func (s *nonVersionedOnlyToolStore) ListVersions(ctx context.Context, tenantID, toolID string) ([]*ToolDefinition, error) {
	return s.inner.ListVersions(ctx, tenantID, toolID)
}
func (s *nonVersionedOnlyToolStore) Put(ctx context.Context, tool *ToolDefinition) error {
	return s.inner.Put(ctx, tool)
}
func (s *nonVersionedOnlyToolStore) Delete(ctx context.Context, tenantID, toolID string) error {
	return s.inner.Delete(ctx, tenantID, toolID)
}
func (s *nonVersionedOnlyToolStore) UpdateDraft(ctx context.Context, tenantID, toolID string, fn func(*ToolDefinition) error) (*ToolDefinition, error) {
	return s.inner.UpdateDraft(ctx, tenantID, toolID, fn)
}
func (s *nonVersionedOnlyToolStore) UpdateRuntimeAvailability(ctx context.Context, tenantID, toolID string, status RuntimeAvailabilityStatus) error {
	return s.inner.UpdateRuntimeAvailability(ctx, tenantID, toolID, status)
}
func (s *nonVersionedOnlyToolStore) RegisterVersion(ctx context.Context, tool *ToolDefinition) error {
	return s.inner.RegisterVersion(ctx, tool)
}

type stubVersionZeroSecretAuthorizer struct {
	tenantID string
	envID    string
	version  uint64
}

func (s *stubVersionZeroSecretAuthorizer) VerifySecretReference(_ context.Context, req SecretReferenceCheckRequest) (SecretReferenceCheckResult, error) {
	return SecretReferenceCheckResult{
		Exists:        true,
		Authorized:    true,
		TenantID:      s.tenantID,
		EnvironmentID: s.envID,
		SecretType:    req.SecretType,
		Version:       s.version,
	}, nil
}

type lot4FutureClockHealthAuthority struct {
	res RuntimeHealthVerificationResult
}

func (s *lot4FutureClockHealthAuthority) VerifyRuntimeHealthReport(_ context.Context, _ RuntimeHealthVerificationRequest) (RuntimeHealthVerificationResult, error) {
	return s.res, nil
}

// TestLot4_L2Round1_AdversarialSecurityAndIntegrityRegressions explicitly tests every finding raised
// in Lot 4 L2 Round 1 (P1-1..P1-4, P2-1..P2-5, P3-1..P3-4) with adversarial negative cases.
func TestLot4_L2Round1_AdversarialSecurityAndIntegrityRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)

	t.Run("P1-1_P1-2_P2-1_P3-2_PreRuntimeRefusal_ReceiptIntegrity_MarshalSeal_RunID", func(t *testing.T) {
		depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		secretSvc, secPol := newTestStudioSecretService(func() time.Time { return now })
		secPol.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-dependency")
		secPol.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-binding")
		setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
		_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-adv", Kind: platformsettings.DependencyKindRuntime,
			DisplayName: "RT Adv", HealthState: platformsettings.DependencyStateAvailable,
			CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
			CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-adv",
		})
		ts := NewInMemoryToolStore()
		td := &ToolDefinition{
			ID: "tool-adv", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Adv Tool", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-adv"}},
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
				AuthoritativeSource: "settings", EvidenceRef: "ev-adv", ToolVersion: "1.0.0", RuntimeID: "rt-adv",
			},
		}
		td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
		_ = ts.Put(ctx, td)

		outStore := NewInMemoryToolOutputContractStore()
		_ = outStore.Put(ctx, ToolOutputContract{
			ToolID: "tool-adv", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Description: "Adv contract", SupportsPartial: true, SupportsArtifacts: true,
			Fields: []OutputFieldDefinition{{Name: "k", FunctionalType: "string", Required: false}},
		})

		bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
		elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now })
		callStore := NewInMemoryToolCallStore()
		obsAuth := NewDefaultRuntimeObserverAuthorizer()
		obsAuth.AuthorizeObserver("obs-adv", "tenant-a", "env-prod", "rt-adv")
		callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputService(ts), elig).
			WithClock(func() time.Time { return now }).
			WithRuntimeObserverAuthorizer(obsAuth)
		verifier := NewCanonicalToolCallProvenanceVerifier(callStore).WithClock(func() time.Time { return now })
		outSvc := NewDefaultToolOutputService(outStore, ts).WithToolCallProvenanceVerifier(verifier)

		op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
		reader := NewAuthContext("reader-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		obsCaller := NewAuthContext("obs-adv", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		obsCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
			ReconcilerID: "obs-adv", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-adv",
		})

		// P1-1a: Pre-runtime refusal with fabricated StructuredData, ArtifactRefs, or ReceiptID MUST FAIL CLOSED.
		refCall, errEnv := callSvc.PrepareToolCall(ctx, reader, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-adv", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-adv", Reason: "blocked",
			RuntimeSource: "rt-adv", ReturnOrigin: "/investigate/cases/case-adv", CorrelationID: "corr-ref-adv",
		})
		if errEnv != nil || refCall.State != CallStatePermissionBlocked {
			t.Fatalf("expected permission-blocked call, got %#v err=%v", refCall, errEnv)
		}
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStatePermissionBlocked, HumanSummary: "fake data",
			StructuredData: map[string]any{"k": "fabricated"},
			Provenance: ToolCallProvenance{
				CallID: refCall.CallID, ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "reader-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-ref-adv", ObservedAt: now,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("P1-1: pre-runtime refusal with fabricated structured_data must fail closed, got %v", errEnv)
		}
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStatePermissionBlocked, HumanSummary: "fake art",
			ArtifactRefs: []OutputArtifactRef{{RefID: "art-fake", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod"}},
			Provenance: ToolCallProvenance{
				CallID: refCall.CallID, ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "reader-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-ref-adv", ObservedAt: now,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("P1-1: pre-runtime refusal with fabricated artifact_refs must fail closed, got %v", errEnv)
		}
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &reader, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStatePermissionBlocked, HumanSummary: "fake rcpt",
			Provenance: ToolCallProvenance{
				CallID: refCall.CallID, ReceiptID: "rcpt-fake", ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "reader-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-ref-adv", ObservedAt: now,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("P1-1: pre-runtime refusal with forged receipt_id must fail closed, got %v", errEnv)
		}

		// P1-1b: Post-handoff Queued -> RuntimeUnavailable sets CompletedAt != 0 and MUST require ExecutionReceipt (cannot bypass via pre-runtime path).
		cPost, _ := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-adv", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-post", Reason: "post handoff",
			RuntimeSource: "rt-adv", ReturnOrigin: "/investigate/cases/case-post", CorrelationID: "corr-post",
		})
		_, _ = callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cPost.CallID, "corr-post")
		now = now.Add(time.Second)
		cPostUnavail, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cPost.CallID, EventID: "ev-post-unavail",
			RuntimeSource: "rt-adv", TargetState: CallStateRuntimeUnavailable, EventTime: now, CorrelationID: "corr-post",
		})
		if errEnv != nil || cPostUnavail.Call.CompletedAt.IsZero() {
			t.Fatalf("expected post-handoff runtime-unavailable with CompletedAt, got %#v err=%v", cPostUnavail, errEnv)
		}
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStateRuntimeUnavailable, HumanSummary: "unattested post handoff",
			Provenance: ToolCallProvenance{
				CallID: cPost.CallID, ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-post", CompletedAt: cPostUnavail.Call.CompletedAt,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("P1-1: post-handoff RuntimeUnavailable without ExecutionReceipt must fail closed, got %v", errEnv)
		}

		// P1-2 & P3-2: Prepare & submit call, verify non-outcome receipt rejected, untrimmed digest rejected,
		// mismatched AuthorityID without resultAuth rejected, omitted RunID after RunID bound rejected,
		// mismatched timestamps/ProducedRefs/InputRefs on explicit ExecutionReceipt rejected,
		// forged caller RunID/ReceiptID rejected!
		cRec, _ := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-adv", ToolVersion: "1.0.0",
			CallerProduct: "investigate", CallerObjectRef: "case-rec", Reason: "receipt checks",
			RuntimeSource: "rt-adv", ReturnOrigin: "/investigate/cases/case-rec", CorrelationID: "corr-rec",
		})
		_, _ = callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", cRec.CallID, "corr-rec")
		now = now.Add(time.Second)
		validDig, _ := computeCanonicalOutputDigest(ToolExecStateComplete, map[string]any{"k": "ok"}, "done", []OutputArtifactRef{{RefID: "art-1", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod"}}, nil, nil)
		// Non-outcome state Running with OutputDigest -> rejected (P1-2).
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-run-bad-rcpt", RuntimeSource: "rt-adv", TargetState: CallStateRunning,
			OutputDigest: validDig, EventTime: now, CorrelationID: "corr-rec",
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-2: receipt on Running state must fail closed, got %v", errEnv)
		}
		// Legit Running binds RunID="run-rec".
		runRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-run-ok", RuntimeSource: "rt-adv", TargetState: CallStateRunning,
			EventTime: now, CorrelationID: "corr-rec",
		})
		if errEnv != nil {
			t.Fatalf("legit running reconcile failed: %v", errEnv)
		}
		now = now.Add(2 * time.Second)
		// P3-2: Omitting RunID once call has RunID="run-rec" MUST fail closed 409!
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "",
			EventID: "ev-omit-run", RuntimeSource: "rt-adv", TargetState: CallStateRunning,
			EventTime: now, CorrelationID: "corr-rec",
		}); errEnv == nil || errEnv.Code != ErrorCodeConcurrencyConflict {
			t.Fatalf("P3-2: omitted RunID after RunID bound must fail closed 409, got %v", errEnv)
		}
		// P1-2: Untrimmed OutputDigest rejected.
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-untrim", RuntimeSource: "rt-adv", TargetState: CallStateCompleted,
			OutputDigest: " " + validDig + " ", ProducedRefs: []string{"art-1"}, EventTime: now, CorrelationID: "corr-rec",
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-2: untrimmed OutputDigest must fail closed, got %v", errEnv)
		}
		// P1-2: Spoofed AuthorityID when resultAuth == nil must fail closed 403.
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-spoof-auth", RuntimeSource: "rt-adv", TargetState: CallStateCompleted,
			OutputDigest: validDig, AuthorityID: "spoofed-authority", ProducedRefs: []string{"art-1"}, EventTime: now, CorrelationID: "corr-rec",
		}); errEnv == nil || errEnv.Code != ErrorCodePermissionDenied {
			t.Fatalf("P1-2: spoofed AuthorityID with nil resultAuth must fail closed 403, got %v", errEnv)
		}
		// P1-2: Explicit ExecutionReceipt omitting ProducedRefs when call has ProducedRefs=["art-1"] must fail closed.
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-omit-refs", RuntimeSource: "rt-adv", TargetState: CallStateCompleted,
			ProducedRefs: []string{"art-1"}, EventTime: now, CorrelationID: "corr-rec",
			ExecutionReceipt: &ToolCallExecutionReceipt{
				ReceiptID: "rcpt-bad-refs", AuthorityID: "obs-adv", CallID: cRec.CallID, RunID: "run-rec",
				ToolID: "tool-adv", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
				RuntimeSource: "rt-adv", State: CallStateCompleted, OutputDigest: validDig,
				InputRefs: cRec.InputRefs, ProducedRefs: nil,
				StartedAt: runRes.Call.StartedAt, ObservedAt: now, CompletedAt: now, IssuedAt: now,
			},
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-2: explicit receipt omitting ProducedRefs must fail closed, got %v", errEnv)
		}
		// P1-2: Explicit ExecutionReceipt with mismatched ObservedAt must fail closed.
		if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-bad-ts", RuntimeSource: "rt-adv", TargetState: CallStateCompleted,
			ProducedRefs: []string{"art-1"}, EventTime: now, CorrelationID: "corr-rec",
			ExecutionReceipt: &ToolCallExecutionReceipt{
				ReceiptID: "rcpt-bad-ts", AuthorityID: "obs-adv", CallID: cRec.CallID, RunID: "run-rec",
				ToolID: "tool-adv", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
				RuntimeSource: "rt-adv", State: CallStateCompleted, OutputDigest: validDig,
				InputRefs: cRec.InputRefs, ProducedRefs: []string{"art-1"},
				StartedAt: runRes.Call.StartedAt, ObservedAt: now.Add(-time.Second), CompletedAt: now, IssuedAt: now,
			},
		}); errEnv == nil || errEnv.Code != ErrorCodeInvalidInput {
			t.Fatalf("P1-2: explicit receipt with mismatched ObservedAt must fail closed, got %v", errEnv)
		}

		// Valid completion with symmetric receipt!
		doneRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cRec.CallID, RunID: "run-rec",
			EventID: "ev-done-ok", RuntimeSource: "rt-adv", TargetState: CallStateCompleted,
			OutputDigest: validDig, ReceiptID: "rcpt-real-1", ProducedRefs: []string{"art-1"}, EventTime: now, CorrelationID: "corr-rec",
		})
		if errEnv != nil {
			t.Fatalf("valid completion failed: %v", errEnv)
		}
		// P1-2: Forged ReceiptID or RunID in EvaluateTechnicalOutcome must fail closed!
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"k": "ok"}, HumanSummary: "done",
			ArtifactRefs: []OutputArtifactRef{{RefID: "art-1", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod"}},
			Provenance: ToolCallProvenance{
				CallID: cRec.CallID, RunID: "run-rec", ReceiptID: "rcpt-forged", ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-rec", InputRefs: doneRes.Call.InputRefs,
				StartedAt: doneRes.Call.StartedAt, CompletedAt: doneRes.Call.CompletedAt,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("P1-2: forged ReceiptID must fail closed, got %v", errEnv)
		}
		// P1-2: Untrimmed OutputDigest in EvaluateTechnicalOutcome must fail closed!
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"k": "ok"}, HumanSummary: "done",
			ArtifactRefs: []OutputArtifactRef{{RefID: "art-1", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod"}},
			Provenance: ToolCallProvenance{
				CallID: cRec.CallID, RunID: "run-rec", OutputDigest: " " + validDig, ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-rec", InputRefs: doneRes.Call.InputRefs,
				StartedAt: doneRes.Call.StartedAt, CompletedAt: doneRes.Call.CompletedAt,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeOutputDigestMismatch {
			t.Fatalf("P1-2: untrimmed OutputDigest in EvaluateTechnicalOutcome must fail closed, got %v", errEnv)
		}
		// Valid outcome -> verify intact JSON marshal preserves ObservedAt/ExpiresAt/ProjectionVersion/ReceiptID/RunID,
		// AND tampered outcome clears ResultAttested/ReceiptID/RunID in JSON! (P2-1)
		outOK, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-adv", RawTechnicalOutputInput{
			State: ToolExecStateComplete, StructuredData: map[string]any{"k": "ok"}, HumanSummary: "done",
			ArtifactRefs: []OutputArtifactRef{{RefID: "art-1", Kind: "log", TenantID: "tenant-a", EnvironmentID: "env-prod"}},
			Provenance: ToolCallProvenance{
				CallID: cRec.CallID, RunID: "run-rec", ReceiptID: "rcpt-real-1", ToolID: "tool-adv", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
				RuntimeSource: "rt-adv", CorrelationID: "corr-rec", InputRefs: doneRes.Call.InputRefs,
				StartedAt: doneRes.Call.StartedAt, CompletedAt: doneRes.Call.CompletedAt,
			},
		}, nil)
		if errEnv != nil || !outOK.ResultAttested || outOK.ReceiptID != "rcpt-real-1" || outOK.RunID != "run-rec" {
			t.Fatalf("valid outcome evaluation failed: %#v err=%v", outOK, errEnv)
		}
		intactBytes, err := json.Marshal(outOK)
		if err != nil {
			t.Fatal(err)
		}
		var intactMap map[string]any
		_ = json.Unmarshal(intactBytes, &intactMap)
		provMap, _ := intactMap["provenance"].(map[string]any)
		if intactMap["result_attested"] != true || intactMap["receipt_id"] != "rcpt-real-1" || intactMap["run_id"] != "run-rec" ||
			provMap["observed_at"] == nil || provMap["projection_version"] == nil {
			t.Fatalf("P2-1: intact marshal dropped sealed attestation/provenance fields: %s", string(intactBytes))
		}
		// Tamper with sealed outcome in memory -> MarshalJSON MUST clear result_attested/receipt_id/run_id!
		tampered := *outOK
		tampered.HumanSummary = "tampered summary"
		tampBytes, err := json.Marshal(&tampered)
		if err != nil {
			t.Fatal(err)
		}
		var tampMap map[string]any
		_ = json.Unmarshal(tampBytes, &tampMap)
		if tampMap["result_attested"] == true || tampMap["provenance_verified"] == true || tampMap["receipt_id"] != nil || tampMap["run_id"] != nil {
			t.Fatalf("P2-1: tampered marshal failed to clear result_attested/receipt_id/run_id: %s", string(tampBytes))
		}
	})

	t.Run("P1-3_P1-4_P2-2_P3-1_VersionIDAlias_MultiBinding_AntiOracle_ToolDep", func(t *testing.T) {
		depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		secretSvc, secPol := newTestStudioSecretService(func() time.Time { return now })
		secPol.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-dependency")
		secPol.Allow("tenant-a", "env-prod", studioConsumerProduct, "", "siem:read", "validate-binding")
		setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a",
			platformsettings.PermPlatformSettingsSandboxManage, platformsettings.PermPlatformSettingsSecretRefManage,
		).WithEnvironment("env-prod", "env-prod").WithStepUp(now.Add(-time.Minute), "su-p13")
		_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-p13", Kind: platformsettings.DependencyKindRuntime,
			DisplayName: "RT P13", HealthState: platformsettings.DependencyStateAvailable,
			CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
			CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-p13",
		})
		_, _ = secretSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-multi", Purpose: "Multi scope test",
			SecretType: "api-token", OpaqueLocator: "opaque:multi",
			AllowedConsumers: []string{"cmdr-studio"}, AllowedScopes: []string{"siem:read"},
			InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(30 * time.Minute),
		})
		unified := NewInMemoryUnifiedStudioStore()
		// Canonical parent tool + dependency sub-tool (disabled for P3-1).
		subTool := &ToolDefinition{
			ID: "tool-dep-sub", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Sub Tool", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateDisabled, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		}
		_ = unified.ToolStore().RegisterVersion(ctx, subTool)
		mainTool := &ToolDefinition{
			ID: "tool-p13", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Main P13", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "ver-id-1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-p13"}},
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
				AuthoritativeSource: "settings", EvidenceRef: "ev-p13", ToolVersion: "1.0.0", RuntimeID: "rt-p13",
			},
		}
		mainTool.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(mainTool)
		_ = unified.ToolStore().RegisterVersion(ctx, mainTool)
		// Also create a Skill in env-dev so a caller without skill.read gets uniform 404 (P2-2).
		_, _ = unified.CatalogStore().Create(ctx, &Asset{
			ID: "sk-hidden", TenantID: "tenant-a", EnvironmentID: "env-dev", Type: AssetKindSkill,
			Name: "Hidden Skill", DisplayName: "Hidden Skill", LifecycleState: LifecycleStateDraft, FunctionalState: FunctionalStateDraft,
			Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now}, Owner: Owner{OwnerID: "o", OwnerName: "O"},
			CreatedAt: now, UpdatedAt: now,
		})

		boundStore := NewDependencyBindingStore()
		boundSvc := NewDependencyBoundaryService(boundStore, depSvc, secretSvc).WithUnifiedStore(unified).WithClock(func() time.Time { return now })
		eligSvc := NewEligibilityService(unified.ToolStore(), boundSvc).WithClock(func() time.Time { return now })

		designer := NewAuthContext("des-1", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioArtifactManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage, PermStudioDeploymentManage,
		).WithEnvironment("env-prod", "env-prod")
		noSkillReader := NewAuthContext("no-skill", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioArtifactManage,
		).WithEnvironment("env-prod", "env-prod")

		// P2-2a: Probing a Skill ID ("sk-hidden") by supplying AssetKind=Tool or AssetKind=Workflow WITHOUT PermStudioSkillRead must return uniform 404 (no cross-kind/env existence oracle!).
		if _, errEnv := boundSvc.BindDependencyReference(ctx, noSkillReader, BindDependencyRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "sk-hidden", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
			RefID: "rt-p13", Kind: StudioDepKindRuntime, Purpose: "cross-kind probe tool",
		}); errEnv == nil || errEnv.HTTPStatus != 404 {
			t.Fatalf("P2-2: cross-kind unauthorized bind probe (tool) must return uniform 404, got %v", errEnv)
		}
		workflowBinder := NewAuthContext("wf-binder", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermStudioArtifactManage,
		).WithEnvironment("env-prod", "env-prod")
		if _, errEnv := boundSvc.BindDependencyReference(ctx, workflowBinder, BindDependencyRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "sk-hidden", AssetKind: AssetKindWorkflow, AssetVersion: "1.0.0",
			RefID: "rt-p13", Kind: StudioDepKindRuntime, Purpose: "cross-kind catalog probe",
		}); errEnv == nil || errEnv.HTTPStatus != 404 {
			t.Fatalf("P2-2: cross-kind catalog unauthorized bind probe (workflow->skill) must return uniform 404, got %v", errEnv)
		}
		// P2-2b: Blank AssetKind binding in store MUST fail closed (filtered out in ListBindings/ListBindingAudit).
		_ = boundStore.createWithAudit(&StudioDependencyBinding{
			BindingID: "bnd-blank", TenantID: "tenant-a", EnvironmentID: "env-prod",
			AssetID: "tool-p13", AssetKind: "", AssetVersion: "1.0.0",
			RefID: "rt-p13", Kind: StudioDepKindRuntime, Purpose: "corrupt",
		}, DependencyBindingAuditRecord{
			EventID: "ev-blank", TenantID: "tenant-a", EnvironmentID: "env-prod",
			AssetID: "tool-p13", AssetKind: "", RefID: "rt-p13", Kind: StudioDepKindRuntime,
		})
		if list, errEnv := boundSvc.ListBindings(ctx, designer, "tenant-a", "tool-p13"); errEnv != nil || len(list) != 0 {
			t.Fatalf("P2-2: blank AssetKind binding must be excluded fail-closed, got %#v err=%v", list, errEnv)
		}
		if audits, errEnv := boundSvc.ListBindingAudit(ctx, designer, "tenant-a", "tool-p13"); errEnv != nil || len(audits) != 0 {
			t.Fatalf("P2-2: blank AssetKind audit must be excluded fail-closed, got %#v err=%v", audits, errEnv)
		}
		// P2-2c: Typed-nil unified store guard fails closed cleanly (503 unavailable-runtime) without panic.
		var typedNilUnified *UnifiedStudioStore
		nilBoundSvc := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithUnifiedStore(typedNilUnified).WithClock(func() time.Time { return now })
		if _, errEnv := nilBoundSvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-p13", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
			RefID: "rt-p13", Kind: StudioDepKindRuntime, Purpose: "nil store test",
		}); errEnv == nil || errEnv.Code != ErrorCodeUnavailableRuntime || errEnv.HTTPStatus != 503 {
			t.Fatalf("P2-2: typed-nil unified store must fail closed 503 unavailable-runtime without panic, got %v", errEnv)
		}

		// P1-3: Bind via VersionID ("ver-id-1") -> stored binding MUST normalize to canonical SemVer ("1.0.0"),
		// and EligibilityService MUST enforce it even when evaluated via VersionID "ver-id-1" or SemVer "1.0.0"!
		b1, errEnv := boundSvc.BindDependencyReference(ctx, designer, BindDependencyRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", AssetID: "tool-p13", AssetKind: AssetKindTool, AssetVersion: "ver-id-1",
			RefID: "sec-multi", Kind: StudioDepKindSecretReference, Purpose: "read scope",
			ExpectedSecretType: "api-token", RequiredScope: "siem:read",
		})
		if errEnv != nil || b1.AssetVersion != "1.0.0" {
			t.Fatalf("P1-3: binding via VersionID must normalize to canonical SemVer 1.0.0, got %#v err=%v", b1, errEnv)
		}
		// P1-4: Add a SECOND binding on the SAME (SecretRef, "sec-multi") requiring an unauthorized scope "edr:write"!
		// EligibilityService MUST check BOTH bindings independently and BLOCK!
		_ = boundStore.createWithAudit(&StudioDependencyBinding{
			BindingID: "bnd-second-scope", TenantID: "tenant-a", EnvironmentID: "env-prod",
			AssetID: "tool-p13", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
			RefID: "sec-multi", Kind: StudioDepKindSecretReference, Purpose: "second scope",
			ExpectedSecretType: "api-token", RequiredScope: "edr:write",
		}, DependencyBindingAuditRecord{
			EventID: "ev-second-scope", TenantID: "tenant-a", EnvironmentID: "env-prod",
			AssetID: "tool-p13", AssetKind: AssetKindTool, RefID: "sec-multi", Kind: StudioDepKindSecretReference,
		})
		if res, _ := eligSvc.EvaluateEligibility(ctx, designer, EvaluateEligibilityRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-p13", ToolVersion: "ver-id-1",
		}); res.Eligible {
			t.Fatalf("P1-3/P1-4: second binding with unauthorized scope 'edr:write' must block eligibility even via VersionID, got %#v", res)
		}

		// P3-1: Mandatory internal kind="tool" dependency pointing to disabled sub-tool MUST block eligibility!
		toolWithSubDep := mainTool.Clone()
		toolWithSubDep.ID = "tool-with-sub"
		toolWithSubDep.Dependencies = []Dependency{
			{Kind: "runtime", RefID: "rt-p13"},
			{Kind: "tool", RefID: "tool-dep-sub", IsOptional: false},
		}
		toolWithSubDep.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(toolWithSubDep)
		_ = unified.ToolStore().RegisterVersion(ctx, toolWithSubDep)
		if res, _ := eligSvc.EvaluateEligibility(ctx, designer, EvaluateEligibilityRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-with-sub", ToolVersion: "1.0.0",
		}); res.Eligible || res.State != EligibilityStateIncompatible {
			t.Fatalf("P3-1: mandatory disabled internal tool dependency must block eligibility as incompatible, got %#v", res)
		}
	})

	t.Run("P2-3_P2-4_P2-5_P3-3_NonVersionedStore_VersionZeroSecret_AuditHyphen_RuntimeID", func(t *testing.T) {
		// P2-3a: SetVersionRuntimeAvailability on non-versioned ToolStore for a non-latest version MUST fail closed (never overwrite latest!).
		mem := NewInMemoryToolStore()
		v1 := &ToolDefinition{
			ID: "tool-nv", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "NV", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1-alias", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-nv"}},
		}
		v2 := v1.Clone()
		v2.Version = VersionInfo{VersionID: "v2-alias", SemVer: "2.0.0", CreatedAt: now.Add(time.Second), IsImmutable: true}
		_ = mem.RegisterVersion(ctx, v1)
		_ = mem.RegisterVersion(ctx, v2)

		repAuth := NewAuthContext("rep-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		repCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
			ReporterID: "rep-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		})
		nvSvc := NewDefaultToolService(&nonVersionedOnlyToolStore{inner: mem}).WithClock(func() time.Time { return now })
		if err := nvSvc.SetVersionRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-nv", "1.0.0", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-nv",
		}); err == nil {
			t.Fatal("P2-3: SetVersionRuntimeAvailability must fail closed on non-versioned store for historical version")
		}
		// P2-3b: VersionID alias ("v1-alias") works cleanly on versioned InMemoryToolStore with wired Settings authority!
		depSvcNV := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		setAdmNV := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
		_, _ = depSvcNV.UpsertProjection(ctx, setAdmNV, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-nv", Kind: platformsettings.DependencyKindRuntime,
			DisplayName: "RT NV", HealthState: platformsettings.DependencyStateAvailable,
			CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
			CheckedAt: now, ExpiresAt: now.Add(15 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-nv",
		})
		vSvc := NewDefaultToolService(mem).WithRuntimeHealthAuthority(NewPlatformSettingsRuntimeHealthAuthority(depSvcNV, mem)).WithClock(func() time.Time { return now })
		if err := vSvc.SetVersionRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-nv", "v1-alias", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-nv",
		}); err != nil {
			t.Fatalf("P2-3: SetVersionRuntimeAvailability via VersionID alias failed: %v", err)
		}
		if gotV1, err := mem.GetByVersion(ctx, "tenant-a", "tool-nv", "1.0.0"); err != nil || !gotV1.RuntimeAvailability.IsAvailable {
			t.Fatalf("P2-3: SemVer lookup 1.0.0 did not reflect VersionID alias update: %#v err=%v", gotV1, err)
		}
		if gotV2, err := mem.GetByVersion(ctx, "tenant-a", "tool-nv", "2.0.0"); err != nil || gotV2.RuntimeAvailability.IsAvailable {
			t.Fatalf("P2-3: v1-alias update must not leak to v2.0.0: %#v err=%v", gotV2, err)
		}
		// P2-3c: Post-authority future CheckedAt MUST be rejected!
		futureAuth := &lot4FutureClockHealthAuthority{
			res: RuntimeHealthVerificationResult{
				Authorized:          true,
				AuthoritativeSource: "settings",
				EvidenceRef:         "ev-fut",
				CheckedAt:           now.Add(5 * time.Minute),
				ExpiresAt:           now.Add(10 * time.Minute),
				RuntimeID:           "rt-nv",
				DependenciesDigest:  computeToolDependenciesDigest(v2),
			},
		}
		futSvc := NewDefaultToolService(mem).WithRuntimeHealthAuthority(futureAuth).WithClock(func() time.Time { return now })
		if err := futSvc.SetVersionRuntimeAvailability(repCtx, &repAuth, "tenant-a", "tool-nv", "2.0.0", RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, EvidenceRef: "ev-fut",
		}); err == nil {
			t.Fatal("P2-3: authority-returned future CheckedAt must fail closed")
		}
		// P3-3a: evaluateToolRuntimeHealthProof rejects RuntimeID not bound in tool dependencies!
		if _, ok := evaluateToolRuntimeHealthProof(v1, RuntimeAvailabilityStatus{
			IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(2 * time.Minute),
			ToolVersion: "1.0.0", RuntimeID: "rt-unbound-foreign", DependenciesDigest: computeToolDependenciesDigest(v1),
		}, now, DefaultRuntimeHealthMaxAge); ok {
			t.Fatal("P3-3: evaluateToolRuntimeHealthProof must reject RuntimeID not bound in tool dependencies")
		}
		// P3-3b: PlatformSettingsRuntimeHealthAuthority rejects mismatched req.Status.ToolVersion even when rt-nv is healthy and req.ToolVersion is supplied!
		healthAuth := NewPlatformSettingsRuntimeHealthAuthority(depSvcNV, mem)
		if res, _ := healthAuth.VerifyRuntimeHealthReport(ctx, RuntimeHealthVerificationRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-nv", ToolVersion: "1.0.0",
			Status: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", ToolVersion: "2.0.0", CheckedAt: now},
		}); res.Authorized || !strings.Contains(res.Reason, "tool_version") {
			t.Fatalf("P3-3: PlatformSettingsRuntimeHealthAuthority must reject mismatched Status.ToolVersion specifically, got %#v", res)
		}

		// P2-4: MarkCallSubmitted fails closed when PinnedVersion > 0 and SecretAuthorizer returns Version == 0,
		// AND fails closed when SecretRefIDs contains an ID absent from SecretBindings!
		ts := NewInMemoryToolStore()
		td := &ToolDefinition{
			ID: "tool-p24", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "P24", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(5 * time.Minute),
				AuthoritativeSource: "settings", EvidenceRef: "ev-p24", ToolVersion: "1.0.0",
			},
		}
		td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
		_ = ts.Put(ctx, td)
		zeroVerAuth := &stubVersionZeroSecretAuthorizer{tenantID: "tenant-a", envID: "env-prod", version: 0}
		callStore := NewInMemoryToolCallStore()
		sensPol24 := NewDefaultSensitiveInvocationPolicy()
		sensPol24.AllowOperator("tenant-a", "op-1")
		callSvc := NewToolCallService(callStore, ts, NewDefaultToolInputServiceWithAuthorizer(ts, zeroVerAuth), NewEligibilityService(ts, nil).WithClock(func() time.Time { return now }).WithSensitiveInvocationPolicy(sensPol24)).
			WithClock(func() time.Time { return now })
		op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
		_ = callStore.Create(ctx, &ToolCallRecord{
			CallID: "call-p24-v0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "tool-p24", ToolVersion: "1.0.0", InitiatorPrincipalID: "op-1",
			RuntimeSource: "rt-1", CorrelationID: "corr-p24", ReturnOrigin: "/investigate",
			State: CallStateReady, Version: 1, CreatedAt: now, UpdatedAt: now,
			SecretRefIDs: []string{"sec-1"},
			SecretBindings: []ToolCallSecretBinding{{
				ParameterName: "tok", RefID: "sec-1", EnvironmentID: "env-prod", SecretType: "api-token", PinnedVersion: 2,
			}},
		})
		if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", "call-p24-v0", "corr-p24"); errEnv == nil || errEnv.Code != ErrorCodeStaleReference {
			t.Fatalf("P2-4: Version==0 response for PinnedVersion=2 must fail closed 409, got %v", errEnv)
		}
		_ = callStore.Create(ctx, &ToolCallRecord{
			CallID: "call-p24-mismatch", TenantID: "tenant-a", EnvironmentID: "env-prod",
			ToolID: "tool-p24", ToolVersion: "1.0.0", InitiatorPrincipalID: "op-1",
			RuntimeSource: "rt-1", CorrelationID: "corr-p24b", ReturnOrigin: "/investigate",
			State: CallStateReady, Version: 1, CreatedAt: now, UpdatedAt: now,
			SecretRefIDs: []string{"sec-1", "sec-missing"},
			SecretBindings: []ToolCallSecretBinding{
				{ParameterName: "tok1", RefID: "sec-1", EnvironmentID: "env-prod", SecretType: "api-token", PinnedVersion: 0},
				{ParameterName: "tok2", RefID: "sec-1", EnvironmentID: "env-prod", SecretType: "api-token", PinnedVersion: 0},
			},
		})
		if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", "call-p24-mismatch", "corr-p24b"); errEnv == nil || errEnv.Code != ErrorCodeRestrictedInput {
			t.Fatalf("P2-4: missing SecretBinding ID despite equal slice length must fail closed 403, got %v", errEnv)
		}

		// P2-5: Hyphenated "secret-ref" masks DefaultValue as {"masked":true}, and whitespace-padded benign string is NOT masked!
		oldT := &ToolDefinition{
			Parameters: []ToolParameter{{Name: "p_sec", Type: "secret-ref", DefaultValue: "opaque:old"}},
		}
		newT := &ToolDefinition{
			Parameters: []ToolParameter{{Name: "p_sec", Type: "secret-ref", DefaultValue: "opaque:new"}},
		}
		_, newJSON, err := buildStructuredDraftToolAuditDiff(oldT, newT)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(newJSON, `"masked":true`) || strings.Contains(newJSON, "opaque:new") {
			t.Fatalf("P2-5: hyphenated secret-ref DefaultValue must be structured-masked, got %s", newJSON)
		}
		if plain, ok := scrubAuditValue("  hello world  ").(string); !ok || plain != "  hello world  " {
			t.Fatalf("P2-5: benign whitespace-padded string must stay plain string without false masked marker, got %#v", scrubAuditValue("  hello world  "))
		}
	})

	t.Run("Codex_P1_DurableFileToolCallStore_PartialToTerminalAndHeartbeatClearsObsoleteReceipt", func(t *testing.T) {
		tmp := t.TempDir()
		callPath := filepath.Join(tmp, "durable_partial_calls.json")
		fileCallStore, err := NewFileToolCallStore(callPath)
		if err != nil {
			t.Fatal(err)
		}
		depSvc := platformsettings.NewDependencyProjectionService(platformsettings.NewInMemoryDependencyProjectionStore()).WithClock(func() time.Time { return now })
		secretSvc, _ := newTestStudioSecretService(func() time.Time { return now })
		setAdmin := platformsettings.NewAuthContext("set-adm", "tenant-a", platformsettings.PermPlatformSettingsSandboxManage).WithEnvironment("env-prod", "env-prod")
		_, _ = depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "rt-dur", Kind: platformsettings.DependencyKindRuntime,
			DisplayName: "RT Durable", HealthState: platformsettings.DependencyStateAvailable,
			CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
			CheckedAt: now, ExpiresAt: now.Add(30 * time.Minute), AuthoritativeSource: "settings", EvidenceRef: "ev-dur",
		})
		ts := NewInMemoryToolStore()
		td := &ToolDefinition{
			ID: "tool-dur", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "Durable Partial", Purpose: "p",
			Owner: Owner{OwnerID: "o", OwnerName: "O"}, ExecutionNature: ExecutionNatureDeterministic,
			Version:         VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
			FunctionalState: ToolStateAvailableReference, ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
			Dependencies: []Dependency{{Kind: "runtime", RefID: "rt-dur"}},
			RuntimeAvailability: RuntimeAvailabilityStatus{
				IsAvailable: true, HealthStatus: "available", CheckedAt: now, ExpiresAt: now.Add(10 * time.Minute),
				AuthoritativeSource: "settings", EvidenceRef: "ev-dur", ToolVersion: "1.0.0", RuntimeID: "rt-dur",
			},
		}
		td.RuntimeAvailability.DependenciesDigest = computeToolDependenciesDigest(td)
		_ = ts.Put(ctx, td)

		bound := NewDependencyBoundaryService(nil, depSvc, secretSvc).WithClock(func() time.Time { return now })
		elig := NewEligibilityService(ts, bound).WithClock(func() time.Time { return now })
		obsAuth := NewDefaultRuntimeObserverAuthorizer()
		obsAuth.AuthorizeObserver("obs-dur", "tenant-a", "env-prod", "rt-dur")
		callSvc := NewToolCallService(fileCallStore, ts, NewDefaultToolInputService(ts), elig).
			WithClock(func() time.Time { return now }).
			WithRuntimeObserverAuthorizer(obsAuth)
		outStore := NewInMemoryToolOutputContractStore()
		_ = outStore.Put(ctx, ToolOutputContract{
			ToolID: "tool-dur", ToolVersion: "1.0.0", TenantID: "tenant-a", EnvironmentID: "env-prod",
			Description: "Durable contract", SupportsPartial: true,
			Fields: []OutputFieldDefinition{{Name: "chunk", FunctionalType: "string", Required: false}},
		})
		outSvc := NewDefaultToolOutputService(outStore, ts).WithToolCallProvenanceVerifier(NewCanonicalToolCallProvenanceVerifier(fileCallStore).WithClock(func() time.Time { return now }))

		op := NewAuthContext("op-1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioDeploymentManage, PermStudioControlRoomRead).WithEnvironment("env-prod", "env-prod")
		obsCaller := NewAuthContext("obs-dur", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
		obsCtx := WithAuthenticatedRuntimeReconciler(ctx, AuthenticatedRuntimeReconciler{
			ReconcilerID: "obs-dur", TenantID: "tenant-a", EnvironmentID: "env-prod", RuntimeSource: "rt-dur",
		})

		preparePartial := func(corr string) *ToolCallRecord {
			c, errEnv := callSvc.PrepareToolCall(ctx, op, PrepareToolCallRequest{
				TenantRef: "tenant-a", EnvironmentID: "env-prod", ToolID: "tool-dur", ToolVersion: "1.0.0",
				CallerProduct: "investigate", CallerObjectRef: "case-dur", Reason: "durable partial test",
				RuntimeSource: "rt-dur", ReturnOrigin: "/investigate/cases/case-dur", CorrelationID: corr,
			})
			if errEnv != nil {
				t.Fatalf("prepare (%s): %v", corr, errEnv)
			}
			if _, errEnv := callSvc.MarkCallSubmitted(ctx, op, "tenant-a", "env-prod", c.CallID, corr); errEnv != nil {
				t.Fatalf("submit (%s): %v", corr, errEnv)
			}
			now = now.Add(time.Second)
			if _, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
				TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c.CallID, RunID: "run-" + corr,
				EventID: "ev-run-" + corr, RuntimeSource: "rt-dur", TargetState: CallStateRunning,
				EventTime: now, CorrelationID: corr,
			}); errEnv != nil {
				t.Fatalf("running (%s): %v", corr, errEnv)
			}
			partDig, _ := computeCanonicalOutputDigest(ToolExecStatePartial, map[string]any{"chunk": "p1"}, "partial", nil, nil, nil)
			now = now.Add(time.Second)
			res, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
				TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: c.CallID, RunID: "run-" + corr,
				EventID: "ev-part-" + corr, RuntimeSource: "rt-dur", TargetState: CallStatePartial,
				ProgressPercent: 40, OutputDigest: partDig, ReceiptID: "rcpt-part-" + corr,
				EventTime: now, CorrelationID: corr,
			})
			if errEnv != nil || res.Call.ExecutionReceipt == nil {
				t.Fatalf("partial (%s): %#v err=%v", corr, res, errEnv)
			}
			return res.Call
		}

		// 1. Durable Partial -> Failed without new receipt succeeds, clears obsolete partial receipt, records provenance, and survives reopen!
		cFail := preparePartial("corr-dfail")
		now = now.Add(2 * time.Second)
		failRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cFail.CallID, RunID: "run-corr-dfail",
			EventID: "ev-fail-dur", RuntimeSource: "rt-dur", TargetState: CallStateFailed,
			EventTime: now, CorrelationID: "corr-dfail",
		})
		if errEnv != nil || failRes.Call.State != CallStateFailed || failRes.Call.ExecutionReceipt != nil {
			t.Fatalf("Codex P1: durable Partial->Failed must succeed and clear obsolete partial receipt, got %#v err=%v", failRes, errEnv)
		}
		// Stale partial outcome MUST NOT verify after call failed without new terminal receipt!
		if _, errEnv := outSvc.EvaluateTechnicalOutcome(ctx, &op, "tenant-a", "tool-dur", RawTechnicalOutputInput{
			State: ToolExecStateFailed, StructuredData: map[string]any{"chunk": "p1"}, HumanSummary: "partial",
			Provenance: ToolCallProvenance{
				CallID: cFail.CallID, RunID: "run-corr-dfail", ToolID: "tool-dur", ToolVersion: "1.0.0",
				TenantID: "tenant-a", EnvironmentID: "env-prod", CallerPrincipalID: "op-1",
				RuntimeSource: "rt-dur", CorrelationID: "corr-dfail", InputRefs: failRes.Call.InputRefs,
				StartedAt: failRes.Call.StartedAt, CompletedAt: failRes.Call.CompletedAt,
			},
		}, nil); errEnv == nil || errEnv.Code != ErrorCodeUnverifiedToolCall {
			t.Fatalf("Codex P1: failed call with cleared partial receipt must fail closed without new terminal receipt, got %v", errEnv)
		}

		// 2. Durable Partial -> Cancelled (which forbids attaching a receipt) MUST succeed cleanly on FileToolCallStore!
		cCanc := preparePartial("corr-dcanc")
		now = now.Add(2 * time.Second)
		cancRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cCanc.CallID, RunID: "run-corr-dcanc",
			EventID: "ev-canc-dur", RuntimeSource: "rt-dur", TargetState: CallStateCancelled,
			EventTime: now, CorrelationID: "corr-dcanc",
		})
		if errEnv != nil || cancRes.Call.State != CallStateCancelled || cancRes.Call.ExecutionReceipt != nil {
			t.Fatalf("Codex P1: durable Partial->Cancelled must succeed and clear obsolete partial receipt, got %#v err=%v", cancRes, errEnv)
		}

		// 3. Durable Partial -> Partial heartbeat (no new receipt) -> Completed (with terminal receipt) succeeds!
		cComp := preparePartial("corr-dcomp")
		now = now.Add(2 * time.Second)
		hbRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cComp.CallID, RunID: "run-corr-dcomp",
			EventID: "ev-hb-dur", RuntimeSource: "rt-dur", TargetState: CallStatePartial,
			ProgressPercent: 75, EventTime: now, CorrelationID: "corr-dcomp",
		})
		if errEnv != nil || hbRes.Call.State != CallStatePartial || hbRes.Call.ExecutionReceipt != nil {
			t.Fatalf("Codex P1: durable Partial->Partial heartbeat without receipt must clear stale partial receipt, got %#v err=%v", hbRes, errEnv)
		}
		compDig, _ := computeCanonicalOutputDigest(ToolExecStateComplete, map[string]any{"chunk": "final"}, "done", nil, nil, nil)
		now = now.Add(2 * time.Second)
		compRes, errEnv := callSvc.ReconcileRuntimeStatus(obsCtx, obsCaller, ReconcileRuntimeStatusRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", CallID: cComp.CallID, RunID: "run-corr-dcomp",
			EventID: "ev-comp-dur", RuntimeSource: "rt-dur", TargetState: CallStateCompleted,
			OutputDigest: compDig, ReceiptID: "rcpt-comp-dur", EventTime: now, CorrelationID: "corr-dcomp",
		})
		if errEnv != nil || compRes.Call.State != CallStateCompleted || compRes.Call.ExecutionReceipt == nil || compRes.Call.ExecutionReceipt.ReceiptID != "rcpt-comp-dur" {
			t.Fatalf("Codex P1: durable Partial->Completed with replacement receipt failed: %#v err=%v", compRes, errEnv)
		}

		// 4. Reopen FileToolCallStore from disk and verify ALL three calls pass snapshot invariant validation!
		reopened, err := NewFileToolCallStore(callPath)
		if err != nil {
			t.Fatalf("Codex P1: reopened FileToolCallStore failed snapshot validation: %v", err)
		}
		if r, err := reopened.Get(ctx, "tenant-a", cFail.CallID); err != nil || r.State != CallStateFailed || r.ExecutionReceipt != nil {
			t.Fatalf("reopened failed call mismatch: %#v err=%v", r, err)
		}
		if r, err := reopened.Get(ctx, "tenant-a", cCanc.CallID); err != nil || r.State != CallStateCancelled || r.ExecutionReceipt != nil {
			t.Fatalf("reopened cancelled call mismatch: %#v err=%v", r, err)
		}
		if r, err := reopened.Get(ctx, "tenant-a", cComp.CallID); err != nil || r.State != CallStateCompleted || r.ExecutionReceipt == nil {
			t.Fatalf("reopened completed call mismatch: %#v err=%v", r, err)
		}
	})

	t.Run("Codex_P2_RuntimeObserverGrantKeyNoDelimiterCollision", func(t *testing.T) {
		obs := NewDefaultRuntimeObserverAuthorizer()
		// Register (obs, tenant-a, prod|x, rt) — MUST NOT collide with (obs, tenant-a, prod, x|rt)!
		obs.AuthorizeObserver("obs-1", "tenant-a", "prod|x", "rt")
		okExact, _, err := obs.AuthorizeRuntimeObserver(ctx,
			AuthenticatedRuntimeReconciler{ReconcilerID: "obs-1", TenantID: "tenant-a", EnvironmentID: "prod|x", RuntimeSource: "rt"},
			&ToolCallRecord{TenantID: "tenant-a", EnvironmentID: "prod|x", RuntimeSource: "rt"},
		)
		if err != nil || !okExact {
			t.Fatalf("exact registered tuple must be authorized: ok=%v err=%v", okExact, err)
		}
		okCollision, _, err := obs.AuthorizeRuntimeObserver(ctx,
			AuthenticatedRuntimeReconciler{ReconcilerID: "obs-1", TenantID: "tenant-a", EnvironmentID: "prod", RuntimeSource: "x|rt"},
			&ToolCallRecord{TenantID: "tenant-a", EnvironmentID: "prod", RuntimeSource: "x|rt"},
		)
		if err != nil || okCollision {
			t.Fatalf("Codex P2: pipe-delimiter collision tuple (prod, x|rt) must NEVER match (prod|x, rt): ok=%v err=%v", okCollision, err)
		}
	})
}
