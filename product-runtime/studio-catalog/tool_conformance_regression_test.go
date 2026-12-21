package studiocatalog

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCAPSTD003_A_CreateDraftTool_UnverifiedRuntimeAvailability(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	created, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		EnvironmentID:       "env-dev",
		ID:                  "tool-unverified-draft",
		Name:                "DNS Lookup",
		Purpose:             "Resolve hostnames through an authoritative network tool",
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup"},
		ActionClass:         ActionClass0Observation,
		RiskClassification:  RiskClassificationLow,
	})
	if err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if created.RuntimeAvailability.IsAvailable {
		t.Fatalf("STD-003-A regression: newly created draft tool must not claim IsAvailable=true")
	}
	if created.RuntimeAvailability.HealthStatus != "unverified" {
		t.Fatalf("STD-003-A regression: expected HealthStatus='unverified', got %q", created.RuntimeAvailability.HealthStatus)
	}
	if !created.RuntimeAvailability.CheckedAt.IsZero() {
		t.Fatalf("STD-003-A regression: expected zero CheckedAt before authoritative report, got %v", created.RuntimeAvailability.CheckedAt)
	}

	val := DeterministicValidateToolContract(created, "corr-unverified")
	if !val.Valid {
		t.Fatalf("expected valid contract under decoupled runtime availability, got issues: %+v", val.Issues)
	}
	if val.DecoupledRuntimeStatus != "unverified" {
		t.Fatalf("expected DecoupledRuntimeStatus='unverified', got %q", val.DecoupledRuntimeStatus)
	}
	if !hasIssueCodeWithSeverity(val.Issues, "runtime-availability-unverified", "info") {
		t.Fatalf("expected info diagnostic 'runtime-availability-unverified', got %+v", val.Issues)
	}
}

func TestCAPSTD003_A_DecoupledRuntimeStatus_AndSetRuntimeAvailabilityValidation(t *testing.T) {
	now := time.Now().UTC()
	baseTool := func(status RuntimeAvailabilityStatus) *ToolDefinition {
		return &ToolDefinition{
			ID:                  "tool-health-check",
			TenantID:            "tenant-alpha",
			Name:                "Health Tool",
			Purpose:             "Verify decoupled availability projection",
			ExecutionNature:     ExecutionNatureDeterministic,
			SupportedOperations: []string{"ping"},
			RuntimeAvailability: status,
		}
	}

	cases := []struct {
		name     string
		status   RuntimeAvailabilityStatus
		expected string
	}{
		{"empty health", RuntimeAvailabilityStatus{}, "unverified"},
		{"unverified health", RuntimeAvailabilityStatus{HealthStatus: "unverified"}, "unverified"},
		{"available flag false", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "available", CheckedAt: now}, "unverified"},
		{"available without timestamp", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available"}, "unverified"},
		{"unavailable", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "unavailable", CheckedAt: now}, "unavailable"},
		{"partial", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "partial", CheckedAt: now}, "partial"},
		{"stale", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "stale", CheckedAt: now}, "stale"},
		{"degraded", RuntimeAvailabilityStatus{IsAvailable: false, HealthStatus: "degraded", CheckedAt: now}, "degraded"},
		{"unrecognized value", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "healthy-ish", CheckedAt: now}, "unknown"},
		{"verified timestamped available", RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", CheckedAt: now, AuthoritativeSource: "owner-runtime-1"}, "available"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := DeterministicValidateToolContract(baseTool(tc.status), "corr-"+tc.name)
			if res.DecoupledRuntimeStatus != tc.expected {
				t.Fatalf("expected DecoupledRuntimeStatus=%q, got %q", tc.expected, res.DecoupledRuntimeStatus)
			}
			if !res.Valid {
				t.Fatalf("runtime availability must remain decoupled from contract validity, got issues: %+v", res.Issues)
			}
		})
	}

	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store).WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
		authorized: true, source: "runtime-owner", evidence: "probe-123",
	})
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")
	healthCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "runtime-probe-1", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
	})
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-rt-update",
		Name:                "RT Tool",
		Purpose:             "Test runtime availability validation",
		SupportedOperations: []string{"check"},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}

	invalidStatuses := []RuntimeAvailabilityStatus{
		{HealthStatus: ""},
		{HealthStatus: "bogus"},
		{IsAvailable: true, HealthStatus: "unavailable", CheckedAt: now},
		{IsAvailable: true, HealthStatus: "available"},  // missing CheckedAt
		{IsAvailable: false, HealthStatus: "available"}, // reverse contradictory without timestamp
		{IsAvailable: false, HealthStatus: "available", CheckedAt: now},
	}
	for _, st := range invalidStatuses {
		if err := svc.SetRuntimeAvailability(healthCtx, &auth, "tenant-alpha", "tool-rt-update", st); err == nil {
			t.Fatalf("expected SetRuntimeAvailability to reject %+v", st)
		}
	}

	// Auth, tenant scope, cross-tenant write, permission, and blank ID checks on SetRuntimeAvailability.
	unauth := NewAuthContext("reader-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead)
	if err := svc.SetRuntimeAvailability(ctx, &unauth, "tenant-alpha", "tool-rt-update", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected SetRuntimeAvailability without health reporter identity to fail")
	}
	mssp := NewAuthContext("ops-1", "tenant-alpha", []string{"tenant-alpha", "tenant-bravo"}, PermStudioArtifactManage)
	if err := svc.SetRuntimeAvailability(healthCtx, &mssp, "tenant-bravo", "tool-rt-update", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected cross-tenant SetRuntimeAvailability to fail")
	}
	if err := svc.SetRuntimeAvailability(healthCtx, &auth, "*", "tool-rt-update", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected wildcard tenant SetRuntimeAvailability to fail")
	}
	if err := svc.SetRuntimeAvailability(healthCtx, &auth, "tenant-alpha", "   ", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected blank toolID SetRuntimeAvailability to fail")
	}
	if err := svc.SetRuntimeAvailability(healthCtx, nil, "tenant-alpha", "tool-rt-update", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected nil auth SetRuntimeAvailability to fail")
	}

	if err := svc.SetRuntimeAvailability(healthCtx, &auth, "tenant-alpha", "tool-rt-update", RuntimeAvailabilityStatus{
		IsAvailable:         true,
		HealthStatus:        "available",
		CheckedAt:           now,
		AuthoritativeSource: "runtime-owner",
		EvidenceRef:         "probe-123",
	}); err != nil {
		t.Fatalf("expected valid authoritative availability report to succeed: %v", err)
	}
	if err := svc.SetRuntimeAvailability(healthCtx, &auth, "tenant-alpha", "missing-tool", RuntimeAvailabilityStatus{
		IsAvailable:  false,
		HealthStatus: "unavailable",
	}); err == nil {
		t.Fatal("expected not-found error for missing tool")
	}
}

func TestCAPSTD003_B_CreateDraftTool_RejectsDuplicateAndNonDraftOverwrite(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	immutableTool := &ToolDefinition{
		ID:                  "tool-immutable-target",
		TenantID:            "tenant-alpha",
		Name:                "Canonical Immutable Tool",
		Purpose:             "Must never be overwritten via CreateDraftTool or Put",
		FunctionalState:     ToolStateAvailableReference,
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup"},
		Version:             VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0", IsImmutable: true},
	}
	if err := store.Put(ctx, immutableTool); err != nil {
		t.Fatalf("seed immutable tool failed: %v", err)
	}

	// CreateDraftTool with an existing non-draft ID must fail with 409 tool-already-exists.
	_, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-immutable-target",
		Name:                "Attacker Downgraded Draft",
		Purpose:             "Attempt overwrite of immutable tool",
		SupportedOperations: []string{"hijack"},
	})
	env, ok := err.(*ErrorEnvelope)
	if !ok || env.HTTPStatus != 409 || env.Code != ErrorCodeToolAlreadyExists {
		t.Fatalf("STD-003-B regression: expected 409 tool-already-exists, got %v", err)
	}
	stored, _ := store.Get(ctx, "tenant-alpha", "tool-immutable-target")
	if stored.FunctionalState != ToolStateAvailableReference || stored.Name != "Canonical Immutable Tool" {
		t.Fatalf("STD-003-B regression: immutable tool was modified: %+v", stored)
	}

	// Direct store.Put must also refuse overwriting an existing non-draft/immutable tool.
	tampered := immutableTool.Clone()
	tampered.Name = "Tampered via Put"
	if err := store.Put(ctx, tampered); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation from store.Put on immutable tool, got %v", err)
	}

	// Duplicate draft creation must also fail with 409 tool-already-exists.
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-unique-draft",
		Name:                "Original Draft",
		Purpose:             "First writer wins",
		SupportedOperations: []string{"read"},
	}); err != nil {
		t.Fatalf("initial CreateDraftTool failed: %v", err)
	}
	_, err = svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-unique-draft",
		Name:                "Overwrite Draft",
		Purpose:             "Second writer must be rejected",
		SupportedOperations: []string{"read"},
	})
	if env, ok := err.(*ErrorEnvelope); !ok || env.HTTPStatus != 409 || env.Code != ErrorCodeToolAlreadyExists {
		t.Fatalf("expected 409 tool-already-exists for duplicate draft ID, got %v", err)
	}

	// Composite struct key prevents colon-delimited tenant/tool collision ("a" + "b:c" vs "a:b" + "c").
	authA := NewAuthContext("d1", "a", []string{"a"}, PermStudioBuilderRead, PermStudioArtifactManage)
	authAB := NewAuthContext("d2", "a:b", []string{"a:b"}, PermStudioBuilderRead, PermStudioArtifactManage)
	if _, err := svc.CreateDraftTool(ctx, &authA, &CreateDraftToolRequest{
		TenantRef:           "a",
		ID:                  "b:c",
		Name:                "Tool A",
		Purpose:             "Tenant a isolation",
		SupportedOperations: []string{"op"},
	}); err != nil {
		t.Fatalf("create in tenant 'a' failed: %v", err)
	}
	if _, err := svc.CreateDraftTool(ctx, &authAB, &CreateDraftToolRequest{
		TenantRef:           "a:b",
		ID:                  "c",
		Name:                "Tool AB",
		Purpose:             "Tenant a:b isolation",
		SupportedOperations: []string{"op"},
	}); err != nil {
		t.Fatalf("composite key collision between ('a','b:c') and ('a:b','c'): %v", err)
	}
	gotA, _ := store.Get(ctx, "a", "b:c")
	gotAB, _ := store.Get(ctx, "a:b", "c")
	if gotA.Name != "Tool A" || gotAB.Name != "Tool AB" {
		t.Fatalf("tenant/tool key collision detected: gotA=%q gotAB=%q", gotA.Name, gotAB.Name)
	}

	// Concurrent CreateDraftTool with identical ID: exactly one succeeds.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cErr := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
				TenantRef:           "tenant-alpha",
				ID:                  "tool-race-create",
				Name:                "Concurrent Tool",
				Purpose:             "Atomic create uniqueness",
				SupportedOperations: []string{"op"},
			})
			if cErr == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winning concurrent CreateDraftTool, got %d", wins.Load())
	}
}

func TestCAPSTD003_C_StateTransition_ValidationAndImmutabilityAndConcurrency(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	// Incomplete draft (no SupportedOperations).
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-alpha",
		ID:        "tool-incomplete",
		Name:      "Incomplete Tool",
		Purpose:   "Missing operations should block transition",
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}

	for _, target := range []ToolFunctionalState{ToolStateReviewReady, ToolStateAvailableReference} {
		_, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
			TenantRef:       "tenant-alpha",
			ToolID:          "tool-incomplete",
			FunctionalState: target,
		})
		env, ok := err.(*ErrorEnvelope)
		if !ok || env.HTTPStatus != 400 || env.Code != ErrorCodeInvalidContract {
			t.Fatalf("expected 400 invalid-contract when promoting incomplete draft to %q, got %v", target, err)
		}
	}

	// Direct draft -> deprecated / superseded is forbidden.
	for _, target := range []ToolFunctionalState{ToolStateDeprecated, ToolStateSuperseded} {
		_, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
			TenantRef:           "tenant-alpha",
			ToolID:              "tool-incomplete",
			SupportedOperations: []string{"op"},
			FunctionalState:     target,
		})
		env, ok := err.(*ErrorEnvelope)
		if !ok || env.HTTPStatus != 400 || env.Code != ErrorCodeInvalidMetadata {
			t.Fatalf("expected 400 invalid-metadata for direct draft -> %q transition, got %v", target, err)
		}
	}

	// Adding valid operation and promoting to review-ready succeeds and freezes immutability.
	promoted, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ToolID:              "tool-incomplete",
		SupportedOperations: []string{"inspect"},
		FunctionalState:     ToolStateReviewReady,
		Reason:              "Ready for peer review",
	})
	if err != nil {
		t.Fatalf("expected valid promotion to review-ready to succeed, got %v", err)
	}
	if !promoted.Version.IsImmutable {
		t.Fatal("expected Version.IsImmutable=true after leaving draft state")
	}
	lastAudit := promoted.AuditTrail[len(promoted.AuditTrail)-1]
	if lastAudit.Action != "transition_state" ||
		!strings.Contains(lastAudit.OldMetadata, `"functional_state":"draft"`) ||
		!strings.Contains(lastAudit.NewMetadata, `"functional_state":"review-ready"`) {
		t.Fatalf("expected structured JSON transition audit entry, got %+v", lastAudit)
	}
	if !strings.Contains(strings.Join(promoted.Provenance.ProvenanceChain, ","), "state:draft->review-ready") {
		t.Fatalf("expected provenance chain transition entry, got %+v", promoted.Provenance.ProvenanceChain)
	}

	// Subsequent mutation fails with 400 immutable-asset-mutation.
	_, err = svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:   "tenant-alpha",
		ToolID:      "tool-incomplete",
		Description: "Post-freeze edit",
	})
	if env, ok := err.(*ErrorEnvelope); !ok || env.HTTPStatus != 400 || env.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("expected 400 immutable-asset-mutation after promotion, got %v", err)
	}

	// SetRuntimeAvailability continues to work on immutable tools without altering contract fields
	// when invoked by an authorized runtime-health reporter backed by a CAP-STD-015 authority.
	svc.WithRuntimeHealthAuthority(stubRuntimeHealthAuthority{
		authorized: true, source: "runtime-owner", evidence: "probe-immutable-01",
	})
	rtAuth := NewAuthContext("runtime-probe-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead).WithEnvironment("env-dev", "env-dev")
	rtCtx := WithAuthenticatedRuntimeHealthReporter(ctx, AuthenticatedRuntimeHealthReporter{
		ReporterID: "runtime-probe-1", TenantID: "tenant-alpha", EnvironmentID: "env-dev",
	})
	now := time.Now().UTC()
	if err := svc.SetRuntimeAvailability(rtCtx, &rtAuth, "tenant-alpha", "tool-incomplete", RuntimeAvailabilityStatus{
		IsAvailable:         true,
		HealthStatus:        "available",
		CheckedAt:           now,
		AuthoritativeSource: "runtime-owner",
		EvidenceRef:         "probe-immutable-01",
	}); err != nil {
		t.Fatalf("SetRuntimeAvailability on immutable tool should succeed: %v", err)
	}

	// Concurrent UpdateDraftTool with a promotion race stays race-free and immutable afterwards.
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-race-update",
		Name:                "Race Update Tool",
		Purpose:             "Verify atomic UpdateDraft",
		SupportedOperations: []string{"op"},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	var wg sync.WaitGroup
	var promotedCount atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, uErr := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
				TenantRef:       "tenant-alpha",
				ToolID:          "tool-race-update",
				FunctionalState: ToolStateReviewReady,
			})
			if uErr == nil {
				promotedCount.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
				TenantRef:   "tenant-alpha",
				ToolID:      "tool-race-update",
				Description: "concurrent edit",
			})
		}()
	}
	wg.Wait()
	if promotedCount.Load() != 1 {
		t.Fatalf("expected exactly 1 winning concurrent promotion, got %d", promotedCount.Load())
	}
}

func TestCAPSTD003_C_StructuralAntiAgentBoundary(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	badBoundaries := []struct {
		name     string
		boundary ToolContractBoundary
	}{
		{"object kind agent", ToolContractBoundary{ObjectKind: "agent"}},
		{"object kind workflow", ToolContractBoundary{ObjectKind: "workflow"}},
		{"object kind skill", ToolContractBoundary{ObjectKind: "skill"}},
		{"autonomous planning loop", ToolContractBoundary{AutonomousPlanningLoop: true}},
		{"self directed goal prompt", ToolContractBoundary{SelfDirectedGoalPrompt: true}},
		{"spawns subagents", ToolContractBoundary{SpawnsSubagents: true}},
		{"multi agent team role", ToolContractBoundary{MultiAgentTeamRole: true}},
		{"unbounded retry loop", ToolContractBoundary{UnboundedRetryLoop: true}},
	}

	for _, tc := range badBoundaries {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
				TenantRef:           "tenant-alpha",
				ID:                  "tool-bad-" + strings.ReplaceAll(tc.name, " ", "-"),
				Name:                "Clean Benign Name",
				Purpose:             "Benign purpose without keywords",
				Boundary:            tc.boundary,
				SupportedOperations: []string{"lookup"},
			})
			if env, ok := err.(*ErrorEnvelope); !ok || env.HTTPStatus != 400 || env.Code != ErrorCodeInvalidContract {
				t.Fatalf("expected 400 invalid-contract for %s, got %v", tc.name, err)
			}
			res := DeterministicValidateToolContract(&ToolDefinition{
				ID:                  "tool-direct",
				TenantID:            "tenant-alpha",
				Name:                "Clean Name",
				Purpose:             "Clean purpose",
				ExecutionNature:     ExecutionNatureAICapable,
				Boundary:            tc.boundary,
				SupportedOperations: []string{"lookup"},
			}, "corr-boundary")
			if res.Valid || res.NonAgentConfirmed {
				t.Fatalf("expected DeterministicValidateToolContract to reject %s, got valid=%v nonAgent=%v", tc.name, res.Valid, res.NonAgentConfirmed)
			}
		})
	}

	// UpdateDraftTool also rejects introducing a structural agent boundary violation.
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-boundary-update",
		Name:                "Benign Tool",
		Purpose:             "Initially valid",
		SupportedOperations: []string{"lookup"},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef: "tenant-alpha",
		ToolID:    "tool-boundary-update",
		Boundary:  &ToolContractBoundary{SpawnsSubagents: true},
	}); err == nil {
		t.Fatal("expected UpdateDraftTool to reject structural agent capability flag")
	}

	// Keyword hidden inside operation description is caught by defense-in-depth scan.
	opRes := DeterministicValidateToolContract(&ToolDefinition{
		ID:              "tool-op-keyword",
		TenantID:        "tenant-alpha",
		Name:            "Classifier",
		Purpose:         "Classify alerts",
		ExecutionNature: ExecutionNatureAICapable,
		Operations: []ToolOperation{
			{
				OperationID: "op-1",
				Name:        "classify",
				Description: "Triggers subagent_spawn when confidence is low",
			},
		},
	}, "corr-op-kw")
	if opRes.Valid || opRes.NonAgentConfirmed {
		t.Fatalf("expected agent keyword in operation description to fail validation")
	}
}

func TestCAPSTD003_C_DeepCopyIsolation_IngestCloneAndToAsset(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	defaultMap := map[string]any{"mode": "strict"}
	params := []Parameter{{Name: "opts", Type: "object", DefaultValue: defaultMap}}
	ops := []string{"format"}
	req := &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-deepcopy",
		Name:                "Formatter",
		Purpose:             "Format strings deterministically",
		SupportedOperations: ops,
		Parameters:          params,
	}
	created, err := svc.CreateDraftTool(ctx, &auth, req)
	if err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	// Mutate request inputs after create.
	defaultMap["mode"] = "mutated-req"
	ops[0] = "mutated-op"

	// Mutate ToAsset projection.
	asset := created.ToAsset()
	asset.Parameters[0].DefaultValue.(map[string]any)["mode"] = "mutated-asset"
	asset.Parameters[0].Name = "tampered"

	// Mutate returned struct.
	created.Parameters[0].DefaultValue.(map[string]any)["mode"] = "mutated-return"
	created.SupportedOperations[0] = "tampered-return"

	stored, err := store.Get(ctx, "tenant-alpha", "tool-deepcopy")
	if err != nil || stored == nil {
		t.Fatalf("store.Get failed: %v", err)
	}
	if stored.SupportedOperations[0] != "format" {
		t.Fatalf("stored SupportedOperations mutated: %v", stored.SupportedOperations)
	}
	if stored.Parameters[0].Name != "opts" {
		t.Fatalf("stored Parameter.Name mutated: %v", stored.Parameters[0].Name)
	}
	if got := stored.Parameters[0].DefaultValue.(map[string]any)["mode"]; got != "strict" {
		t.Fatalf("stored Parameter.DefaultValue mutated: %q", got)
	}
}

func TestCAPSTD003_C_UpdateDraftTool_AllFieldsAndStoreGuards(t *testing.T) {
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioBuilderRead, PermStudioArtifactManage).WithEnvironment("env-dev", "env-dev")

	// Store nil and missing-key guards.
	if err := store.Create(ctx, nil); err == nil {
		t.Fatal("expected store.Create(nil) to fail")
	}
	if err := store.Put(ctx, nil); err == nil {
		t.Fatal("expected store.Put(nil) to fail")
	}
	if _, err := store.UpdateDraft(ctx, "tenant-alpha", "x", nil); err == nil {
		t.Fatal("expected store.UpdateDraft with nil callback to fail")
	}
	if err := store.UpdateRuntimeAvailability(ctx, "tenant-alpha", "x", RuntimeAvailabilityStatus{HealthStatus: "invalid"}); err == nil {
		t.Fatal("expected store.UpdateRuntimeAvailability with invalid health status to fail")
	}
	var nilTool *ToolDefinition
	if nilTool.ToAsset() != nil || nilTool.Clone() != nil {
		t.Fatal("expected nil ToolDefinition Clone/ToAsset to return nil")
	}

	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ID:                  "tool-full-fields",
		Name:                "Initial Name",
		Purpose:             "Initial Purpose",
		Boundary:            ToolContractBoundary{ObjectKind: "TOOL"},
		SupportedOperations: []string{"op1"},
		Operations: []ToolOperation{{
			OperationID:      "op1",
			Name:             "op1",
			Parameters:       []Parameter{{Name: "in", Type: "string", DefaultValue: []string{"a"}}},
			OutputParameters: []Parameter{{Name: "out", Type: "string"}},
		}},
		Dependencies: []Dependency{{Kind: "integration", RefID: "dep-1"}},
		ProviderRefs: []ProviderReference{{ProviderID: "prov-1", ProviderType: "integration"}},
		Consumers:    []Consumer{{ConsumerType: "workflow", ConsumerRef: "wf-investigate"}},
		Limitations:  []string{"lim-1"},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}

	ac := ActionClass1Assessment
	se := SideEffectContext{HasSideEffects: false, MutationScope: "read-only", IsReversible: true}
	owner := Owner{OwnerID: "owner-2", OwnerName: "SecOps", OwnerType: "team"}
	opParams := []Parameter{{Name: "p", Type: "string", DefaultValue: map[string]any{"k": "v"}}}
	updated, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:           "tenant-alpha",
		ToolID:              "tool-full-fields",
		Name:                "Updated Name",
		DisplayName:         "Updated Display",
		Description:         "Updated Description",
		Purpose:             "Updated Purpose",
		Owner:               &owner,
		ExecutionNature:     ExecutionNatureAICapable,
		Boundary:            &ToolContractBoundary{ObjectKind: "tool"},
		SupportedOperations: []string{"op2"},
		Operations: []ToolOperation{{
			OperationID: "op2",
			Name:        "op2",
			Description: "Clean deterministic op",
			Parameters:  opParams,
		}},
		Parameters:         opParams,
		OutputParameters:   []Parameter{{Name: "res", Type: "object"}},
		Dependencies:       []Dependency{{Kind: "integration", RefID: "dep-2"}},
		ProviderRefs:       []ProviderReference{{ProviderID: "prov-2", ProviderType: "model-provider"}},
		Consumers:          []Consumer{{ConsumerType: "workflow", ConsumerRef: "wf-command"}},
		ActionClass:        &ac,
		RiskClassification: RiskClassificationMedium,
		SideEffects:        &se,
		Limitations:        []string{"lim-2"},
		FunctionalState:    ToolStateAvailableReference,
		Reason:             "Promote complete definition",
	})
	if err != nil {
		t.Fatalf("UpdateDraftTool full fields failed: %v", err)
	}
	if updated.Name != "Updated Name" || updated.DisplayName != "Updated Display" || !updated.Version.IsImmutable {
		t.Fatalf("unexpected updated tool state: %+v", updated)
	}
	// Mutating request default map must not leak into store.
	opParams[0].DefaultValue.(map[string]any)["k"] = "tampered"
	stored, _ := store.Get(ctx, "tenant-alpha", "tool-full-fields")
	if stored.Parameters[0].DefaultValue.(map[string]any)["k"] != "v" {
		t.Fatalf("request mutation leaked into updated stored tool")
	}

	// Invalid execution nature rejected on draft update; missing tool returns 404.
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-alpha",
		ID:        "tool-exec-nature",
		Name:      "Exec Tool",
		Purpose:   "Check invalid execution nature",
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:       "tenant-alpha",
		ToolID:          "tool-exec-nature",
		ExecutionNature: "autonomous",
	}); err == nil {
		t.Fatal("expected invalid execution nature on UpdateDraftTool to fail")
	}
	// Blank boundary object_kind normalizes to "tool".
	bUpd, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef: "tenant-alpha",
		ToolID:    "tool-exec-nature",
		Boundary:  &ToolContractBoundary{},
	})
	if err != nil || bUpd.Boundary.ObjectKind != string(AssetKindTool) {
		t.Fatalf("expected blank boundary.object_kind to normalize to 'tool', got err=%v kind=%q", err, bUpd.Boundary.ObjectKind)
	}
	// Transition to disabled freezes immutability without requiring full contract completeness.
	disUpd, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef:       "tenant-alpha",
		ToolID:          "tool-exec-nature",
		FunctionalState: ToolStateDisabled,
	})
	if err != nil || !disUpd.Version.IsImmutable || disUpd.FunctionalState != ToolStateDisabled {
		t.Fatalf("expected transition draft->disabled to succeed and freeze immutability, got err=%v tool=%+v", err, disUpd)
	}
}

func TestCAPSTD003_L2Hardening_DeleteRebindBlankOpsAgentNormalizationAndCoverage(t *testing.T) {
	defaultSvc := NewDefaultToolService(nil)
	ctx := context.Background()
	auth := NewAuthContext("designer-1", "tenant-alpha", []string{"tenant-alpha"}, PermStudioLibraryRead, PermStudioBuilderRead, PermStudioArtifactManage)

	// Store Delete blocks immutable/non-draft delete-and-recreate bypass.
	store := NewInMemoryToolStore()
	svc := NewDefaultToolService(store)
	frozen := &ToolDefinition{
		ID:                  "tool-frozen",
		TenantID:            "tenant-alpha",
		Name:                "Frozen",
		Purpose:             "Immutable",
		FunctionalState:     ToolStateAvailableReference,
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"read"},
	}
	if err := store.Put(ctx, frozen); err != nil {
		t.Fatalf("seed frozen tool failed: %v", err)
	}
	if err := store.Delete(ctx, "tenant-alpha", "tool-frozen"); !errors.Is(err, ErrImmutableAssetMutation) {
		t.Fatalf("expected ErrImmutableAssetMutation deleting non-draft tool, got %v", err)
	}

	// Blank tenantID/toolID rejected across store mutators.
	if err := store.Create(ctx, &ToolDefinition{TenantID: " ", ID: "x"}); err == nil {
		t.Fatal("expected store.Create with blank tenant to fail")
	}
	if err := store.Put(ctx, &ToolDefinition{TenantID: "t", ID: " "}); err == nil {
		t.Fatal("expected store.Put with blank id to fail")
	}
	if _, err := store.UpdateDraft(ctx, " ", "x", func(d *ToolDefinition) error { return nil }); err == nil {
		t.Fatal("expected store.UpdateDraft with blank tenant to fail")
	}
	if err := store.UpdateRuntimeAvailability(ctx, "t", " ", RuntimeAvailabilityStatus{HealthStatus: "unavailable"}); err == nil {
		t.Fatal("expected store.UpdateRuntimeAvailability with blank id to fail")
	}

	// UpdateDraft forbids rebinding TenantID/ID and enforces IsImmutable on leaving draft.
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef:  "tenant-alpha",
		ID:         "tool-rebind",
		Name:       "Rebind Test",
		Purpose:    "Test key stability",
		Operations: []ToolOperation{{OperationID: "op-1", Name: "run_read"}},
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if _, err := store.UpdateDraft(ctx, "tenant-alpha", "tool-rebind", func(d *ToolDefinition) error {
		d.TenantID = "tenant-bravo"
		return nil
	}); err == nil {
		t.Fatal("expected store.UpdateDraft to reject tenant rebinding")
	}
	if listBravo, _ := store.List(ctx, "tenant-bravo"); len(listBravo) != 0 {
		t.Fatalf("cross-tenant injection detected: %+v", listBravo)
	}
	autoImm, err := store.UpdateDraft(ctx, "tenant-alpha", "tool-rebind", func(d *ToolDefinition) error {
		d.FunctionalState = ToolStateReviewReady
		d.Version.IsImmutable = false
		return nil
	})
	if err != nil || !autoImm.Version.IsImmutable {
		t.Fatalf("expected store.UpdateDraft to mark IsImmutable=true when exiting draft, got err=%v tool=%+v", err, autoImm)
	}

	// Blank/whitespace operations fail CHK-OPERATIONS-SCOPE.
	blankOpRes := DeterministicValidateToolContract(&ToolDefinition{
		ID:                  "tool-blank-ops",
		TenantID:            "tenant-alpha",
		Name:                "Blank Ops",
		Purpose:             "Should fail",
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"   "},
		Operations:          []ToolOperation{{OperationID: "", Name: " "}},
	}, "")
	if blankOpRes.Valid {
		t.Fatal("expected blank/whitespace operations to fail validation")
	}

	// Anti-agent separator/camelCase/invisible-char normalization and extended field scan (while allowing "wazuh-agent").
	evasionCases := []struct {
		name string
		tool *ToolDefinition
	}{
		{"hyphen planning-loop", &ToolDefinition{ID: "t1", Name: "n", Purpose: "uses planning-loop", ExecutionNature: ExecutionNatureAICapable, SupportedOperations: []string{"op"}}},
		{"camelCase goalPrompt in param", &ToolDefinition{ID: "t2", Name: "n", Purpose: "p", ExecutionNature: ExecutionNatureAICapable, SupportedOperations: []string{"op"}, Parameters: []Parameter{{Name: "goalPrompt", Type: "string"}}}},
		{"space sub-agent spawn in default", &ToolDefinition{ID: "t3", Name: "n", Purpose: "p", ExecutionNature: ExecutionNatureAICapable, SupportedOperations: []string{"op"}, Parameters: []Parameter{{Name: "cfg", Type: "string", DefaultValue: "sub-agent spawn"}}}},
		{"zero-width joiner in output param", &ToolDefinition{ID: "t4", Name: "n", Purpose: "p", ExecutionNature: ExecutionNatureAICapable, SupportedOperations: []string{"op"}, OutputParameters: []Parameter{{Name: "out", Type: "string", Description: "sub\u200bagent_spawn"}}}},
		{"input contract parameter description", &ToolDefinition{ID: "t5", Name: "n", Purpose: "p", ExecutionNature: ExecutionNatureAICapable, SupportedOperations: []string{"op"}, InputContract: &ToolInputContract{Parameters: []InputParameterDefinition{{Name: "mode", Description: "self-directed"}}}}},
	}
	for _, tc := range evasionCases {
		t.Run(tc.name, func(t *testing.T) {
			res := DeterministicValidateToolContract(tc.tool, "corr-ev")
			if res.Valid || res.NonAgentConfirmed {
				t.Fatalf("expected anti-agent boundary to reject %s", tc.name)
			}
		})
	}
	benign := DeterministicValidateToolContract(&ToolDefinition{
		ID:                  "tool-wazuh-agent-info",
		Name:                "Wazuh Agent Lookup",
		Purpose:             "Query telemetry metadata for a wazuh-agent host",
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"lookup"},
	}, "corr-benign")
	if !benign.Valid || !benign.NonAgentConfirmed {
		t.Fatalf("benign wazuh-agent tool should not trigger false positive: %+v", benign.Issues)
	}
	// Adjacent metadata fields must be scanned independently (Codex P2: ID "agent" + Name "Team Metrics" must NOT synthesize "agent_team").
	crossFieldBenign := DeterministicValidateToolContract(&ToolDefinition{
		ID:                  "agent",
		Name:                "Team Metrics",
		Purpose:             "Count records deterministically",
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"count"},
	}, "corr-cross-field")
	if !crossFieldBenign.Valid || !crossFieldBenign.NonAgentConfirmed {
		t.Fatalf("adjacent fields ('agent' + 'Team Metrics') must not trigger false-positive cross-field phrase: %+v", crossFieldBenign.Issues)
	}

	// Nil tool and invalid functional state handled fail-closed.
	if res := DeterministicValidateToolContract(nil, ""); res.Valid {
		t.Fatal("expected nil tool validation to return invalid")
	}
	if res := DeterministicValidateToolContract(&ToolDefinition{
		ID: "t-pub", Name: "Pub", Purpose: "Invalid state", FunctionalState: "published",
		ExecutionNature: ExecutionNatureDeterministic, SupportedOperations: []string{"op"},
	}, "corr-pub"); res.Valid {
		t.Fatal("expected FunctionalState='published' to fail DeterministicValidateToolContract")
	}

	// Invalid parameters, action class, high-risk side effects warning, and blank dependency fields.
	badContract := DeterministicValidateToolContract(&ToolDefinition{
		ID: "t-bad", Name: "Bad", Purpose: "Check rules",
		ExecutionNature:     ExecutionNatureDeterministic,
		SupportedOperations: []string{"op"},
		Operations:          []ToolOperation{{OperationID: "o1", Name: "op", Parameters: []Parameter{{Name: "", Type: ""}}}},
		Parameters:          []Parameter{{Name: "", Type: ""}},
		ActionClass:         ActionClass(99),
		RiskClassification:  RiskClassificationHigh,
		Dependencies:        []Dependency{{Kind: "", RefID: ""}},
	}, "corr-bad")
	if badContract.Valid {
		t.Fatal("expected invalid parameters/action_class/dependencies to fail")
	}

	// ProviderRefs contradictory availability rejected on create and update.
	badProv := []ProviderReference{{ProviderID: "p1", ProviderType: "integration", Availability: RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "unavailable"}}}
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-alpha", ID: "t-bad-prov", Name: "BadProv", Purpose: "p", ProviderRefs: badProv,
	}); err == nil {
		t.Fatal("expected contradictory provider availability on create to fail")
	}
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{
		TenantRef: "tenant-alpha", ID: "t-upd-prov", Name: "UpdProv", Purpose: "p",
	}); err != nil {
		t.Fatalf("CreateDraftTool failed: %v", err)
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{
		TenantRef: "tenant-alpha", ToolID: "t-upd-prov", ProviderRefs: badProv,
	}); err == nil {
		t.Fatal("expected contradictory provider availability on update to fail")
	}

	// Nil/blank service edge paths (ensuring error envelopes and full contract branch coverage).
	if _, err := defaultSvc.ValidateToolContract(ctx, &auth, nil); err == nil {
		t.Fatal("expected nil ValidateToolContract request to fail")
	}
	if _, err := defaultSvc.ValidateToolContract(ctx, nil, &ValidateToolContractRequest{TenantRef: "tenant-alpha"}); err == nil {
		t.Fatal("expected nil auth ValidateToolContract to fail")
	}
	if _, err := svc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{TenantRef: "tenant-alpha"}); err == nil {
		t.Fatal("expected empty ValidateToolContract request to fail")
	}
	if _, err := svc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", ToolID: "missing"}); err == nil {
		t.Fatal("expected missing ToolID ValidateToolContract to fail")
	}
	if _, err := svc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{TenantRef: "tenant-alpha", ToolID: "tool-frozen"}); err != nil {
		t.Fatalf("expected stored ToolID ValidateToolContract to succeed, got %v", err)
	}
	if _, err := svc.ValidateToolContract(ctx, &auth, &ValidateToolContractRequest{
		TenantRef: "tenant-alpha",
		Tool:      &ToolDefinition{ID: "t-x", TenantID: "tenant-bravo"},
	}); err == nil {
		t.Fatal("expected inline tool tenant mismatch to fail closed")
	}
	if _, err := svc.CreateDraftTool(ctx, &auth, nil); err == nil {
		t.Fatal("expected nil CreateDraftTool request to fail")
	}
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{TenantRef: "tenant-alpha", Name: "", Purpose: "p"}); err == nil {
		t.Fatal("expected blank name CreateDraftTool to fail")
	}
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{TenantRef: "tenant-alpha", Name: "n", Purpose: ""}); err == nil {
		t.Fatal("expected blank purpose CreateDraftTool to fail")
	}
	if _, err := svc.CreateDraftTool(ctx, &auth, &CreateDraftToolRequest{TenantRef: "tenant-alpha", Name: "n", Purpose: "p", ExecutionNature: "bogus"}); err == nil {
		t.Fatal("expected invalid execution nature CreateDraftTool to fail")
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, nil); err == nil {
		t.Fatal("expected nil UpdateDraftTool request to fail")
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{TenantRef: "tenant-alpha", ToolID: "  "}); err == nil {
		t.Fatal("expected blank toolID UpdateDraftTool to fail")
	}
	if _, err := svc.UpdateDraftTool(ctx, &auth, &UpdateDraftToolRequest{TenantRef: "tenant-alpha", ToolID: "nonexistent"}); err == nil {
		t.Fatal("expected missing toolID UpdateDraftTool to fail")
	}
}

func hasIssueCodeWithSeverity(issues []ValidationIssue, code, severity string) bool {
	for _, iss := range issues {
		if iss.Code == code && string(iss.Severity) == severity {
			return true
		}
	}
	return false
}
