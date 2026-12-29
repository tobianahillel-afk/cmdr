package studiocatalog

import (
	"bytes"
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

func std011BaseTime() time.Time {
	return time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
}

func std011FullAuth(tenant, env string) AuthContext {
	return NewAuthContext("designer-claire", tenant, []string{tenant},
		PermStudioLibraryRead,
		PermStudioArtifactManage,
		PermStudioSkillRead,
		PermStudioSkillManage,
		PermCmdrStudioVersionRead,
		PermCmdrStudioVersionManage,
	).WithEnvironment(env, env)
}

func std011SeedSkill(t *testing.T, ctx context.Context, svc *SkillService, auth AuthContext, id, semver string, state SkillFunctionalState, toolDeps []SkillToolDependencyRef, skillDeps []SkillDependencyRef, pre []string) *SkillDefinition {
	t.Helper()
	sk, err := svc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
		TenantRef:         auth.TenantID,
		EnvironmentID:     auth.EnvironmentID,
		ID:                id,
		Name:              "skill-" + id,
		DisplayName:       "Skill " + id,
		Purpose:           "Deterministic composition test skill " + id,
		BehaviorSummary:   "Reusable bounded analysis contract",
		Owner:             Owner{OwnerID: "team-sec", OwnerName: "SecOps Studio", DisplayName: "SecOps Studio", OwnerType: "team"},
		IntendedConsumers: []string{"studio-library", "investigate"},
		ToolDependencies:  toolDeps,
		SkillDependencies: skillDeps,
		Preconditions:     pre,
		Constraints:       SkillConstraints{PermissionLimits: []string{"perm.studio.skill.read"}, HasNonAIFallback: true, NonAIFallbackDescription: "manual deterministic table"},
		SemVer:            semver,
		Reason:            "seed " + id,
	})
	if err != nil {
		t.Fatalf("CreateDraftSkill(%s): %v", id, err)
	}
	if state == SkillStateAvailable || state == SkillStateDeprecated || state == SkillStateDisabled {
		sk1, _, err1 := svc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
			TenantRef: auth.TenantID, SkillID: sk.ID, ExpectedRevision: sk.Revision,
			TargetState: SkillStateReviewReady, Reason: "review ready",
		})
		if err1 != nil {
			t.Fatalf("review-ready(%s): %v", id, err1)
		}
		sk2, _, err2 := svc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
			TenantRef: auth.TenantID, SkillID: sk.ID, ExpectedRevision: sk1.Revision,
			TargetState: SkillStateAvailable, Reason: "available",
		})
		if err2 != nil {
			t.Fatalf("available(%s): %v", id, err2)
		}
		sk = sk2
		if state == SkillStateDeprecated || state == SkillStateDisabled {
			sk3, _, err3 := svc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
				TenantRef: auth.TenantID, SkillID: sk.ID, ExpectedRevision: sk.Revision,
				TargetState: state, Reason: "transition " + string(state),
			})
			if err3 != nil {
				t.Fatalf("transition %s(%s): %v", state, id, err3)
			}
			sk = sk3
		}
	}
	return sk
}

// TestCAPSTD011_Given1_MissingRequiredDependencyResolvesPartialWithoutSubstitution verifies CAP-STD-011 §25 Given 1:
// when a required Tool or child Skill dependency is missing, disabled, retired-reference, or version-mismatched,
// composition transitions deterministically to dependency-missing / incompatible / Partial with zero silent substitution.
func TestCAPSTD011_Given1_MissingRequiredDependencyResolvesPartialWithoutSubstitution(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), nil).WithToolVersionService(verSvc).WithClock(clock)

	auth := std011FullAuth("tenant-a", "prod")
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-present", nil, nil)
	if _, e := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-present", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "v2",
	}); e != nil {
		t.Fatalf("CreateToolVersion 2.0.0: %v", e)
	}
	// Retire 1.0.0 so only 2.0.0 is available (MUST NOT silently substitute 2.0.0 for pinned 1.0.0!).
	if _, e := verSvc.RetireToolVersionReference(ctx, auth, ToolVersionLifecycleActionRequest{
		TenantRef: "tenant-a", ToolID: "tool-present", ToolVersion: "1.0.0", Reason: "retire 1.0.0",
	}); e != nil {
		t.Fatalf("RetireToolVersionReference: %v", e)
	}

	// Case 1: Missing required tool -> dependency-missing, UIState=partial, Substituted=false!
	skMissing := std011SeedSkill(t, ctx, skillSvc, auth, "skill-missing", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-does-not-exist", PinnedVersion: "1.0.0", Required: true, Purpose: "primary lookup"}},
		nil, []string{"tenant scope verified"})
	valMiss, errEnv := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skMissing.ID, Version: "1.0.0", AIEnabled: false,
	})
	if errEnv != nil {
		t.Fatalf("ValidateSkillComposition missing: %v", errEnv)
	}
	if valMiss.Valid || valMiss.CompositionState != CompositionStateDependencyMissing || valMiss.UIState != "partial" || valMiss.Substituted || !valMiss.DeterministicValidationUsed || valMiss.AIUsed || !valMiss.CorePathFunctionalWithAIOff {
		t.Fatalf("CAP-STD-011 Given 1 failed on missing tool: %+v", valMiss)
	}
	if len(valMiss.MissingDependencies) != 1 || valMiss.MissingDependencies[0] != "tool:tool-does-not-exist@1.0.0" {
		t.Fatalf("expected missing tool ref, got %+v", valMiss.MissingDependencies)
	}
	if len(valMiss.Graph.Preconditions) != 1 || valMiss.Graph.Preconditions[0].SatisfiedStatus != "missing-dependency-context" {
		t.Fatalf("expected precondition missing-dependency-context, got %+v", valMiss.Graph.Preconditions)
	}

	// Case 2: Pinned to retired-reference tool@1.0.0 while 2.0.0 exists -> dependency-missing (ZERO silent upgrade!).
	skRet := std011SeedSkill(t, ctx, skillSvc, auth, "skill-retired-tool", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-present", PinnedVersion: "1.0.0", Required: true}}, nil, nil)
	valRet, errRet := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skRet.ID, Version: "1.0.0",
	})
	if errRet != nil || valRet.Valid || valRet.CompositionState != CompositionStateDependencyMissing || valRet.Graph.SilentUpgradePerformed || valRet.Substituted {
		t.Fatalf("expected retired-reference pinned tool to fail without silent upgrade: %+v err=%v", valRet, errRet)
	}

	// Case 3: Pinned to non-existent tool@3.0.0 when 2.0.0 exists -> incompatible (no silent fallback to 2.0.0!).
	skVerMis := std011SeedSkill(t, ctx, skillSvc, auth, "skill-ver-mismatch", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-present", PinnedVersion: "3.0.0", Required: true}}, nil, nil)
	valMis, errMis := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skVerMis.ID, Version: "1.0.0",
	})
	if errMis != nil || valMis.Valid || valMis.CompositionState != CompositionStateIncompatible || len(valMis.IncompatibleDependencies) == 0 {
		t.Fatalf("expected incompatible on pinned version mismatch, got %+v err=%v", valMis, errMis)
	}

	// Case 4: Optional missing dependency + valid required 2.0.0 -> partial (NOT complete, NOT missing-error!).
	skOpt := std011SeedSkill(t, ctx, skillSvc, auth, "skill-opt-missing", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{
			{ToolID: "tool-present", PinnedVersion: "2.0.0", Required: true},
			{ToolID: "tool-opt-absent", PinnedVersion: "1.0.0", Required: false},
		}, nil, nil)
	valOpt, errOpt := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skOpt.ID, Version: "1.0.0",
	})
	if errOpt != nil || valOpt.Valid || valOpt.CompositionState != CompositionStatePartial || valOpt.UIState != "partial" {
		t.Fatalf("expected partial when only optional dependency is missing, got %+v err=%v", valOpt, errOpt)
	}
}

// TestCAPSTD011_Given2_ToolPermissionDistinctAndRestrictedMetadataMasked verifies CAP-STD-011 §25 Given 2 & §15:
// inspecting a Skill referencing Tools NEVER inherits Tool invocation permissions, and restricted/cross-env
// or version-read-restricted dependency metadata is strictly masked.
func TestCAPSTD011_Given2_ToolPermissionDistinctAndRestrictedMetadataMasked(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), nil).WithToolVersionService(verSvc).WithClock(clock)

	prodAuth := std011FullAuth("tenant-a", "prod")
	stagingAuth := std011FullAuth("tenant-a", "staging")
	// Seed a prod Tool (deprecated with replacement 2.0.0) and a staging-only Tool & Skill (secret names!)
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, prodAuth, "tool-prod", nil, nil)
	if _, e := verSvc.CreateToolVersion(ctx, prodAuth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-prod", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "v2",
	}); e != nil {
		t.Fatalf("create tool-prod 2.0.0: %v", e)
	}
	if _, e := verSvc.DeprecateToolVersion(ctx, prodAuth, DeprecateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-prod", ToolVersion: "1.0.0", ReplacementVersion: "2.0.0", Reason: "dep 1.0",
	}); e != nil {
		t.Fatalf("deprecate tool-prod 1.0.0: %v", e)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, stagingAuth, "tool-staging-private", nil, nil)
	_ = std011SeedSkill(t, ctx, skillSvc, stagingAuth, "skill-staging-private", "1.0.0", SkillStateAvailable, nil, nil, nil)

	// Parent Skill in prod references prod deprecated tool (optional), staging tool (optional), and staging skill (required)!
	skParent := std011SeedSkill(t, ctx, skillSvc, prodAuth, "skill-mask-parent", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{
			{ToolID: "tool-prod", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-staging-private", PinnedVersion: "1.0.0", Required: false},
		},
		[]SkillDependencyRef{
			{SkillID: "skill-staging-private", PinnedVersion: "1.0.0", Required: true},
		}, nil)

	// Reader holding ONLY library.read + skill.read (NO version.read, NO tool invoke, prod-only env!):
	skillOnlyReader := NewAuthContext("analyst-bob", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead,
	).WithEnvironment("prod", "prod")

	graph, gErr := compSvc.InspectSkillCompositionGraph(ctx, skillOnlyReader, InspectSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skParent.ID, Version: "1.0.0",
	})
	if gErr != nil {
		t.Fatalf("InspectSkillCompositionGraph: %v", gErr)
	}
	// JSON serialization MUST lock ToolInvokePermissionsInherited=false, empty list, IsExecutable=false!
	raw, _ := json.Marshal(graph)
	rawStr := string(raw)
	if graph.ToolInvokePermissionsInherited || len(graph.InheritedToolInvokePermissions) != 0 || graph.IsExecutable {
		t.Fatalf("CAP-STD-011 Given 2 violation: Tool invoke permission inherited or executable: %+v", graph)
	}
	if !strings.Contains(rawStr, `"tool_invoke_permissions_inherited":false`) || !strings.Contains(rawStr, `"inherited_tool_invoke_permissions":[]`) {
		t.Fatalf("MarshalJSON failed to lock non-inheritance invariants: %s", rawStr)
	}
	// Required cross-env staging skill -> CompositionStateBlocked + masked "[RESTRICTED]", NEVER leaks "Skill sk-staging-secret"!
	if graph.CompositionState != CompositionStateBlocked || graph.MaskedDependencyCount < 3 {
		t.Fatalf("expected blocked + >=3 masked deps (staging tool, staging skill, version-read-gated replacement), got state=%q masked=%d", graph.CompositionState, graph.MaskedDependencyCount)
	}
	if strings.Contains(rawStr, "Skill skill-staging-private") || strings.Contains(rawStr, "DNS Enrichment Tool") && strings.Contains(rawStr, `"tool-staging-private","display_name":"DNS Enrichment Tool"`) {
		t.Fatalf("metadata leak: restricted cross-env dependency display name leaked: %s", rawStr)
	}
	for _, inc := range graph.Incompatibilities {
		if inc.RefID == "tool-prod" && inc.ReplacementRef != nil {
			t.Fatalf("caller lacking version.read must not receive replacement migration metadata: %+v", inc)
		}
	}
	// Caller WITH version.read DOES see read-only replacement ref on deprecated tool-prod@1.0.0 (no silent upgrade!).
	graphFull, gFullErr := compSvc.InspectSkillCompositionGraph(ctx, prodAuth, InspectSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skParent.ID, Version: "1.0.0",
	})
	if gFullErr != nil {
		t.Fatalf("InspectSkillCompositionGraph full: %v", gFullErr)
	}
	foundRep := false
	for _, inc := range graphFull.Incompatibilities {
		if inc.RefID == "tool-prod" && inc.ReplacementRef != nil && inc.ReplacementRef.Version == "2.0.0" && inc.ReplacementRef.NoSilentUpgrade {
			foundRep = true
		}
	}
	if !foundRep {
		t.Fatalf("expected read-only ReplacementRef for version.read caller, got %+v", graphFull.Incompatibilities)
	}
}

// TestCAPSTD011_Given3_CompositionIsNotOrchestrationAndCycleDetection verifies CAP-STD-011 §25 Given 3,
// recursive diamond/transitive graph resolution, cycle-candidate detection, and anti-orchestration guards.
func TestCAPSTD011_Given3_CompositionIsNotOrchestrationAndCycleDetection(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), nil).WithClock(clock)

	auth := std011FullAuth("tenant-a", "prod")
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-leaf", nil, nil)

	// Build diamond DAG: root -> child-opt (optional) -> leaf-skill -> tool-leaf, AND root -> child-req (required) -> leaf-skill!
	leaf := std011SeedSkill(t, ctx, skillSvc, auth, "skill-leaf", "1.0.0", SkillStateAvailable,
		[]SkillToolDependencyRef{{ToolID: "tool-leaf", PinnedVersion: "1.0.0", Required: true}}, nil, []string{"input valid"})
	childOpt := std011SeedSkill(t, ctx, skillSvc, auth, "skill-mid-opt", "1.0.0", SkillStateAvailable, nil,
		[]SkillDependencyRef{{SkillID: leaf.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	childReq := std011SeedSkill(t, ctx, skillSvc, auth, "skill-mid-req", "1.0.0", SkillStateAvailable, nil,
		[]SkillDependencyRef{{SkillID: leaf.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	root := std011SeedSkill(t, ctx, skillSvc, auth, "skill-root-dag", "1.0.0", SkillStateDraft, nil,
		[]SkillDependencyRef{
			{SkillID: childOpt.ID, PinnedVersion: "1.0.0", Required: false},
			{SkillID: childReq.ID, PinnedVersion: "1.0.0", Required: true},
		}, []string{"tenant scope verified"})

	valOK, vErr := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: root.ID, Version: "1.0.0", AIEnabled: false,
	})
	if vErr != nil {
		t.Fatalf("ValidateSkillComposition DAG: %v", vErr)
	}
	if !valOK.Valid || valOK.CompositionState != CompositionStateComplete || valOK.UIState != "ready" || !valOK.CompositionIsNotOrchestration || !valOK.WorkflowOrchestrationForbidden || valOK.ToolInvokePermissionsInherited {
		t.Fatalf("expected complete acyclic composition != orchestration, got %+v", valOK)
	}
	// Verify leaf-skill & tool-leaf upgraded to EffectiveRequired=true through diamond!
	foundLeafReq, foundToolReq := false, false
	for _, nd := range valOK.Graph.Nodes {
		if nd.NodeID == "skill:skill-leaf@1.0.0" && nd.EffectiveRequired && nd.Transitive {
			foundLeafReq = true
		}
		if nd.NodeID == "tool:tool-leaf@1.0.0" && nd.EffectiveRequired && nd.Transitive {
			foundToolReq = true
		}
	}
	if !foundLeafReq || !foundToolReq {
		t.Fatalf("diamond effective_required upgrade failed: %+v", valOK.Graph.Nodes)
	}
	rawVal, _ := json.Marshal(valOK)
	if !strings.Contains(string(rawVal), `"composition_is_not_orchestration":true`) || !strings.Contains(string(rawVal), `"workflow_orchestration_forbidden":true`) {
		t.Fatalf("MarshalJSON failed to lock non-orchestration flags: %s", string(rawVal))
	}

	// Reject ALL forbidden Workflow orchestration attempts in UpdateSkillCompositionDraft (CAP-STD-011 §4, §25 Given 3)!
	orchReqs := []UpdateSkillCompositionDraftRequest{
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Branches: []string{"if:true->skill-mid-req"}, Reason: "branch"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Retries: map[string]any{"max": 3}, Reason: "retries"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Scheduler: "cron(0 * * * *)", Reason: "sched"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, ControlFlow: "if-else", Reason: "cf"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, ExecutionOrder: []string{"a", "b"}, Reason: "order"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Parallelism: 4, Reason: "par"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, ErrorFallbackGraph: "on_error->skill-leaf", Reason: "fb"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Boundary: &SkillContractBoundary{WorkflowOrchestrationGraph: true}, Reason: "boundary"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Preconditions: []string{"retry_policy: exponential"}, Reason: "pre-orch"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-leaf", PinnedVersion: "1.0.0", Purpose: "branch_on: status"}}, Reason: "td-orch"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, SkillDependencies: []SkillDependencyRef{{SkillID: "skill-leaf", PinnedVersion: "1.0.0", Purpose: "cron_schedule: hourly"}}, Reason: "sd-orch"},
		{TenantRef: "tenant-a", SkillID: root.ID, ExpectedRevision: root.Revision, Constraints: &SkillConstraints{ExplicitLimitations: []string{"workflow_graph: linear"}}, Reason: "lim-orch"},
	}
	for i, req := range orchReqs {
		if _, oErr := compSvc.UpdateSkillCompositionDraft(ctx, auth, req); oErr == nil || oErr.HTTPStatus != 400 {
			t.Fatalf("CAP-STD-011 Given 3 orchestration rejection case %d expected 400, got %v", i, oErr)
		}
	}

	// Cycle-candidate detection: skill-cyc-a@1.0.0 -> skill-cyc-b@1.0.0 -> skill-cyc-a@1.0.0!
	cycA := std011SeedSkill(t, ctx, skillSvc, auth, "skill-cyc-a", "1.0.0", SkillStateDraft, nil, nil, nil)
	cycB := std011SeedSkill(t, ctx, skillSvc, auth, "skill-cyc-b", "1.0.0", SkillStateDraft, nil,
		[]SkillDependencyRef{{SkillID: cycA.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	// Direct self-dependency rejected immediately with 400 circular-supersession!
	if _, selfErr := compSvc.UpdateSkillCompositionDraft(ctx, auth, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", SkillID: cycA.ID, ExpectedRevision: cycA.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: cycA.ID, PinnedVersion: "1.0.0", Required: true}},
		Reason:            "self cycle",
	}); selfErr == nil || selfErr.Code != ErrorCodeCircularSupersession {
		t.Fatalf("direct self-cycle expected circular-supersession, got %v", selfErr)
	}
	// Transitive cycle rejected when RejectCycleCandidates=true!
	if _, rejErr := compSvc.UpdateSkillCompositionDraft(ctx, auth, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", SkillID: cycA.ID, ExpectedRevision: cycA.Revision,
		SkillDependencies:     []SkillDependencyRef{{SkillID: cycB.ID, PinnedVersion: "1.0.0", Required: true}},
		RejectCycleCandidates: true,
		Reason:                "reject transitive cycle",
	}); rejErr == nil || rejErr.Code != ErrorCodeCircularSupersession {
		t.Fatalf("transitive cycle with RejectCycleCandidates expected circular-supersession, got %v", rejErr)
	}
	// Recording draft cycle candidate (RejectCycleCandidates=false) surfaces CompositionStateCycleCandidate explicitly!
	updCyc, uErr := compSvc.UpdateSkillCompositionDraft(ctx, auth, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", SkillID: cycA.ID, ExpectedRevision: cycA.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: cycB.ID, PinnedVersion: "1.0.0", Required: true}},
		Reason:            "record cycle candidate for review",
	})
	if uErr != nil || updCyc.Validation.CompositionState != CompositionStateCycleCandidate || len(updCyc.Validation.CycleCandidatePaths) == 0 {
		t.Fatalf("expected cycle-candidate state and paths, got %+v err=%v", updCyc, uErr)
	}
}

// TestCAPSTD011_SettingsProviderFreshnessStaleIncompatibleAndUnauthorized verifies CAP-STD-011 §8, §18, §22:
// Settings provider freshness (available, degraded, stale, incompatible, unauthorized-masked, unknown)
// propagates honestly into SkillCompatibilityContext without fabricating compatibility.
func TestCAPSTD011_SettingsProviderFreshnessStaleIncompatibleAndUnauthorized(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)

	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	gate.AllowScope("tenant-a", "prod", platformsettings.ActionSecretRegister)
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-binding")
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-dependency")
	secSvc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).
		WithClock(clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depBoundary := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)

	auth := std011FullAuth("tenant-a", "prod")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("prod", "prod")

	upsertProv := func(refID string, state platformsettings.DependencyHealthState, comp []string, consumers []string, checked, exp time.Time) {
		if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
			TenantID: "tenant-a", EnvironmentID: "prod", RefID: refID, Kind: platformsettings.DependencyKindProvider,
			DisplayName: refID, HealthState: state, CompatibleAssetKinds: comp, AllowedConsumers: consumers,
			AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-" + refID, CheckedAt: checked, ExpiresAt: exp,
		}); err != nil {
			t.Fatalf("UpsertProjection %s: %v", refID, err)
		}
	}
	upsertProv("prov-fresh", platformsettings.DependencyStateAvailable, []string{"tool"}, []string{"cmdr-studio"}, now, now.Add(10*time.Minute))
	upsertProv("prov-stale", platformsettings.DependencyStateAvailable, []string{"tool"}, []string{"cmdr-studio"}, now.Add(-20*time.Minute), now.Add(-10*time.Minute))
	upsertProv("prov-deg", platformsettings.DependencyStateDegraded, []string{"tool"}, []string{"cmdr-studio"}, now, now.Add(10*time.Minute))
	upsertProv("prov-incomp", platformsettings.DependencyStateAvailable, []string{"workflow"}, []string{"cmdr-studio"}, now, now.Add(10*time.Minute))
	upsertProv("prov-unauth", platformsettings.DependencyStateAvailable, []string{"tool"}, []string{"command"}, now, now.Add(10*time.Minute)) // studio not allowed!

	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "t-fresh", nil, []ProviderReference{{ProviderID: "prov-fresh", ProviderType: "provider"}})
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "t-stale", nil, []ProviderReference{{ProviderID: "prov-stale", ProviderType: "provider"}})
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "t-deg", nil, []ProviderReference{{ProviderID: "prov-deg", ProviderType: "provider"}})
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "t-incomp", nil, []ProviderReference{{ProviderID: "prov-incomp", ProviderType: "provider"}})
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "t-unauth", nil, []ProviderReference{{ProviderID: "prov-unauth", ProviderType: "provider"}})

	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), depBoundary).WithClock(clock)
	cCtx := attachVerifiedStudioConsumerContext(ctx, auth, "prod")

	cases := []struct {
		id, toolID string
		wantState  SkillCompositionState
		wantUI     string
		wantProv   string
		wantMasked bool
	}{
		{"skill-p-fresh", "t-fresh", CompositionStateComplete, "ready", "fresh", false},
		{"skill-p-stale", "t-stale", CompositionStatePartial, "stale", "stale", false},
		{"skill-p-deg", "t-deg", CompositionStatePartial, "partial", "degraded", false},
		{"skill-p-incomp", "t-incomp", CompositionStateIncompatible, "partial", "incompatible", false},
		{"skill-p-unauth", "t-unauth", CompositionStateBlocked, "partial", "unauthorized", true},
	}
	for _, tc := range cases {
		sk := std011SeedSkill(t, ctx, skillSvc, auth, tc.id, "1.0.0", SkillStateDraft,
			[]SkillToolDependencyRef{{ToolID: tc.toolID, PinnedVersion: "1.0.0", Required: true}}, nil, []string{"provider fresh"})
		res, errEnv := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{
			TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: sk.ID, Version: "1.0.0",
		})
		if errEnv != nil {
			t.Fatalf("case %s error: %v", tc.id, errEnv)
		}
		if res.CompositionState != tc.wantState || res.UIState != tc.wantUI || res.Graph.CompatibilityContext.OverallStatus != tc.wantProv {
			t.Fatalf("case %s mismatch: got state=%q ui=%q prov=%q, want state=%q ui=%q prov=%q",
				tc.id, res.CompositionState, res.UIState, res.Graph.CompatibilityContext.OverallStatus, tc.wantState, tc.wantUI, tc.wantProv)
		}
		if tc.wantMasked && (res.Graph.MaskedDependencyCount == 0 || !res.Graph.CompatibilityContext.Providers[0].Masked || res.Graph.CompatibilityContext.Providers[0].CheckedAt != nil) {
			t.Fatalf("case %s expected masked unauthorized provider without timestamps: %+v", tc.id, res.Graph.CompatibilityContext.Providers)
		}
	}

	// Unwired nil boundary with declared provider -> explicit "unknown" (NEVER fabricated fresh!)
	compNil := NewSkillCompositionService(skillStore, unified.ToolStore(), nil).WithClock(clock)
	resUnk, uErr := compNil.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: "skill-p-fresh", Version: "1.0.0",
	})
	if uErr != nil || resUnk.CompositionState != CompositionStatePartial || resUnk.Graph.CompatibilityContext.OverallStatus != "unknown" {
		t.Fatalf("nil boundary with declared provider must yield partial/unknown, got %+v err=%v", resUnk, uErr)
	}
}

// TestCAPSTD011_SecurityDurabilityAuditAndExecutionBlocked tests RBAC, tenant/env isolation,
// CAS concurrency & immutability, secret/control-rune/floating-tag rejection, cold-restart durable
// FileSkillStore persistence + ListCompositionAudit recovery, bounded audit ring, and all 5 REQ-PROD-006 verbs.
func TestCAPSTD011_SecurityDurabilityAuditAndExecutionBlocked(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	dir := t.TempDir()
	unified, err := NewFileUnifiedStudioStore(filepath.Join(dir, "cat.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	skillPath := filepath.Join(dir, "skills.json")
	fStore, err := NewFileSkillStore(skillPath)
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	skillSvc := NewSkillService(fStore, unified.ToolStore()).WithClock(clock)
	compSvc := NewSkillCompositionService(fStore, unified.ToolStore(), nil).WithClock(clock)

	authA := std011FullAuth("tenant-a", "prod")
	authB := std011FullAuth("tenant-b", "prod")
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authA, "tool-dur", nil, nil)
	sk := std011SeedSkill(t, ctx, skillSvc, authA, "skill-dur", "1.0.0", SkillStateDraft, nil, nil, []string{"initial pre"})

	// 1. RBAC & Tenant Isolation (403 without skill.read / skill.manage; 404 anti-oracle cross-tenant)
	libOnly := NewAuthContext("viewer", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, libOnly, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: sk.ID}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("Inspect without skill.read expected 403, got %v", e)
	}
	if _, e := compSvc.ValidateSkillComposition(ctx, libOnly, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: sk.ID}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("Validate without skill.read expected 403, got %v", e)
	}
	readOnly := NewAuthContext("reader", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("prod", "prod")
	if _, e := compSvc.UpdateSkillCompositionDraft(ctx, readOnly, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, Reason: "no manage"}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("Update without skill.manage expected 403, got %v", e)
	}
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, authB, InspectSkillCompositionRequest{TenantRef: "tenant-b", SkillID: sk.ID}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("cross-tenant Inspect expected 404 anti-oracle, got %v", e)
	}
	if _, e := compSvc.ListCompositionAudit(ctx, authB, "tenant-a", sk.ID); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("cross-tenant ListCompositionAudit expected 403, got %v", e)
	}

	// 2. Negative validation: CAS expected_revision==0 (400), stale revision (409), floating tag, bad SemVer, duplicate dep, raw secret, control rune!
	if _, e := compSvc.UpdateSkillCompositionDraft(ctx, authA, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 0, Reason: "zero rev"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected_revision=0 expected 400, got %v", e)
	}
	if _, e := compSvc.UpdateSkillCompositionDraft(ctx, authA, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 99, Reason: "stale rev"}); e == nil || e.HTTPStatus != 409 {
		t.Fatalf("stale revision expected 409, got %v", e)
	}
	badReqs := []UpdateSkillCompositionDraftRequest{
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-dur", PinnedVersion: "latest"}}, Reason: "float"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-dur", PinnedVersion: "1.0.0-rc&bad"}}, Reason: "bad sv"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-dur", PinnedVersion: "1.0.0"}, {ToolID: "tool-dur", PinnedVersion: "1.0.0"}}, Reason: "dup"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, SkillDependencies: []SkillDependencyRef{{SkillID: "sk-x", PinnedVersion: "*"}}, Reason: "float sk"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, Preconditions: []string{"Bearer sk-live-secret-token-123456"}, Reason: "secret"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision, Reason: "bad\x00ctrl"},
	}
	for i, br := range badReqs {
		if _, e := compSvc.UpdateSkillCompositionDraft(ctx, authA, br); e == nil || e.HTTPStatus != 400 {
			t.Fatalf("bad composition request %d expected 400, got %v", i, e)
		}
	}

	// 3. Valid Class 2 UpdateSkillCompositionDraft -> add tool-dur@1.0.0 -> persist durably to disk!
	upd1, u1Err := compSvc.UpdateSkillCompositionDraft(ctx, authA, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-dur", PinnedVersion: "1.0.0", Required: true, Purpose: "primary enrichment"}},
		Preconditions:    []string{"tenant verified", "entity normalized"},
		Reason:           "attach durable tool dependency",
	})
	if u1Err != nil || !upd1.Validation.Valid || len(upd1.Delta.AddedRefs) != 1 || upd1.Skill.Revision != sk.Revision+1 {
		t.Fatalf("UpdateSkillCompositionDraft add failed: %+v err=%v", upd1, u1Err)
	}
	// Change Required true->false to verify ChangedRefs delta!
	upd2, u2Err := compSvc.UpdateSkillCompositionDraft(ctx, authA, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: sk.ID, ExpectedRevision: upd1.Skill.Revision,
		ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-dur", PinnedVersion: "1.0.0", Required: false, Purpose: "optional enrichment"}},
		Reason:           "relax tool dependency to optional",
	})
	if u2Err != nil || len(upd2.Delta.ChangedRefs) != 1 {
		t.Fatalf("UpdateSkillCompositionDraft change failed: %+v err=%v", upd2, u2Err)
	}
	// Promote skill to available (immutable) -> composition edits MUST fail closed with 400!
	skRev, _, _ := skillSvc.TransitionSkillState(ctx, authA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: upd2.Skill.Revision, TargetState: SkillStateReviewReady, Reason: "rr",
	})
	skAvail, _, _ := skillSvc.TransitionSkillState(ctx, authA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skRev.Revision, TargetState: SkillStateAvailable, Reason: "avail",
	})
	if _, immErr := compSvc.UpdateSkillCompositionDraft(ctx, authA, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skAvail.Revision, ClearToolDependencies: true, Reason: "mutate immutable",
	}); immErr == nil || immErr.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("mutating immutable available skill composition expected immutable-asset-mutation, got %v", immErr)
	}

	// 4. Cold reload from disk into brand-new SkillCompositionService -> ListCompositionAudit MUST recover durable Class 2 records including ValidationState & deltas!
	fStore2, err := NewFileSkillStore(skillPath)
	if err != nil {
		t.Fatalf("reopen FileSkillStore: %v", err)
	}
	u2, err := NewFileUnifiedStudioStore(filepath.Join(dir, "cat.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("reopen FileUnifiedStudioStore: %v", err)
	}
	compReload := NewSkillCompositionService(fStore2, u2.ToolStore(), nil).WithClock(clock)
	auds, aErr := compReload.ListCompositionAudit(ctx, authA, "tenant-a", sk.ID)
	if aErr != nil || len(auds) < 2 {
		t.Fatalf("cold reload ListCompositionAudit expected >=2 persisted records, got %d err=%v", len(auds), aErr)
	}
	if auds[0].ValidationState != string(CompositionStateComplete) || len(auds[0].AddedRefs) != 1 || len(auds[1].ChangedRefs) != 1 {
		t.Fatalf("persisted audit delta/state lost on cold reload: %+v", auds)
	}

	// 5. All 5 REQ-PROD-006 execution verbs permanently return 400 execution-blocked!
	for name, fn := range map[string]func(context.Context, AuthContext, any) error{
		"Invoke": compReload.Invoke, "Execute": compReload.Execute, "Run": compReload.Run, "Call": compReload.Call, "Trigger": compReload.Trigger,
	} {
		if err := fn(ctx, authA, nil); err == nil || !strings.Contains(err.Error(), "execution-blocked") {
			t.Fatalf("SkillCompositionService.%s expected execution-blocked, got %v", name, err)
		}
	}

	// 6. Bounded volatile audit ring stays capped at maxInMemoryCompositionAudit!
	for i := 0; i < maxInMemoryCompositionAudit+15; i++ {
		compReload.appendAudit(SkillCompositionAuditRecord{Action: "inspect-composition", TenantID: "tenant-a", SkillID: sk.ID})
	}
	compReload.mu.RLock()
	ringLen := len(compReload.audit)
	compReload.mu.RUnlock()
	if ringLen != maxInMemoryCompositionAudit {
		t.Fatalf("expected bounded audit ring %d, got %d", maxInMemoryCompositionAudit, ringLen)
	}
}

// TestCAPSTD011_HTTPAndHTMLPRGWorkflowsAndSecurity verifies GET /studio/skills/{id} composition hydration,
// all 3 mounted POST /studio/skills/composition/{inspect,validate,update} JSON + HTML PRG CSRF endpoints,
// XSS escaping, offline read/write policy, malformed JSON, and all 5 REQ-PROD-006 HTTP execution verbs.
func TestCAPSTD011_HTTPAndHTMLPRGWorkflowsAndSecurity(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	sessions := NewVerifiedStudioSessionResolver().WithClock(clock)
	catSvc := NewCatalogService(unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(unified).WithClock(clock)
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	inSvc := NewDefaultToolInputService(unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), unified.ToolStore())
	eligSvc := NewEligibilityService(unified.ToolStore(), depSvc).WithClock(clock)
	callSvc := NewToolCallService(NewInMemoryToolCallStore(), unified.ToolStore(), inSvc, eligSvc).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-std011-csrf")
	handler, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:       sessions,
		LibraryFacade:  libFacade,
		CatalogSvc:     catSvc,
		ToolStore:      unified.ToolStore(),
		ToolSvc:        toolSvc,
		ToolInputSvc:   inSvc,
		ToolOutputSvc:  outSvc,
		EligibilitySvc: eligSvc,
		DependencySvc:  depSvc,
		ToolCallSvc:    callSvc,
		SkillSvc:       skillSvc,
		CSRFSecret:     csrfSecret,
		Now:            clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	const tokClaire = "tok-std011-claire-0001"
	const tokNoManage = "tok-std011-viewer-0002"
	authClaire := std011FullAuth("tenant-a", "prod")
	authViewer := NewAuthContext("viewer-dan", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("prod", "prod")
	_ = sessions.RegisterSession(tokClaire, authClaire, now.Add(time.Hour))
	_ = sessions.RegisterSession(tokNoManage, authViewer, now.Add(time.Hour))

	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authClaire, "tool-http-11", nil, nil)
	sk := std011SeedSkill(t, ctx, skillSvc, authClaire, "sk-http-11", "1.0.0", SkillStateDraft, nil, nil, []string{"initial scope"})

	doGET := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path, tok string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /studio/skills/sk-http-11 JSON hydrates composition_graph + CSRF token.
	g1 := doGET("/studio/skills/sk-http-11?version=1.0.0", tokClaire, "application/json")
	if g1.Code != http.StatusOK {
		t.Fatalf("GET JSON expected 200, got %d %s", g1.Code, g1.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g1.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)
	if csrfTok == "" || gm["composition_graph"] == nil || gm["composition_is_not_orchestration"] != true {
		t.Fatalf("expected csrf_token & composition_graph in GET JSON: %+v", gm)
	}

	// 2. POST /studio/skills/composition/update (JSON) attaching tool-http-11@1.0.0 + XSS test precondition!
	rUpd := postJSON("/studio/skills/composition/update", tokClaire, csrfTok, map[string]any{
		"skill_id":          "sk-http-11",
		"expected_revision": sk.Revision,
		"tool_dependencies": []map[string]any{{"tool_id": "tool-http-11", "pinned_version": "1.0.0", "required": true, "purpose": "http dep"}},
		"preconditions":     []string{"<script>alert('xss')</script>"},
		"reason":            "attach tool via HTTP",
	})
	if rUpd.Code != http.StatusOK || !strings.Contains(rUpd.Body.String(), `"composition_is_not_orchestration":true`) {
		t.Fatalf("POST /composition/update expected 200, got %d %s", rUpd.Code, rUpd.Body.String())
	}

	// 3. POST /studio/skills/composition/inspect & /validate (JSON + HTML PRG 303)!
	rIns := postJSON("/studio/skills/composition/inspect", tokClaire, csrfTok, map[string]any{"skill_id": "sk-http-11", "version": "1.0.0"})
	if rIns.Code != http.StatusOK || !strings.Contains(rIns.Body.String(), `"composition_state":"complete"`) {
		t.Fatalf("POST /composition/inspect expected 200 complete, got %d %s", rIns.Code, rIns.Body.String())
	}
	rVal := postJSON("/studio/skills/composition/validate", tokClaire, csrfTok, map[string]any{"skill_id": "sk-http-11", "version": "1.0.0", "ai_enabled": false})
	if rVal.Code != http.StatusOK || !strings.Contains(rVal.Body.String(), `"valid":true`) {
		t.Fatalf("POST /composition/validate expected 200 valid, got %d %s", rVal.Code, rVal.Body.String())
	}
	// HTML PRG 303 workflow on /studio/skills/composition/validate and /update
	fVal := postForm("/studio/skills/composition/validate", tokClaire, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"sk-http-11"}, "version": {"1.0.0"},
	})
	if fVal.Code != http.StatusSeeOther || !strings.Contains(fVal.Header().Get("Location"), "notice=skill-composition-validated") {
		t.Fatalf("HTML PRG validate expected 303 notice=skill-composition-validated, got %d loc=%s", fVal.Code, fVal.Header().Get("Location"))
	}
	fUpd := postForm("/studio/skills/composition/update", tokClaire, url.Values{
		"_csrf": {csrfTok}, "_ui_flow": {"prg"}, "skill_id": {"sk-http-11"}, "expected_revision": {"2"},
		"preconditions": {"<script>alert('xss')</script>, safe check"}, "reason": {"prg update"},
	})
	if fUpd.Code != http.StatusSeeOther || !strings.Contains(fUpd.Header().Get("Location"), "notice=skill-composition-updated") {
		t.Fatalf("HTML PRG update expected 303 notice=skill-composition-updated, got %d loc=%s body=%s", fUpd.Code, fUpd.Header().Get("Location"), fUpd.Body.String())
	}

	// 4. GET /studio/skills/sk-http-11 HTML renders CAP-STD-011 section AND escapes <script>!
	gHTML := doGET("/studio/skills/sk-http-11?version=1.0.0&notice=skill-composition-updated", tokClaire, "text/html")
	if gHTML.Code != http.StatusOK {
		t.Fatalf("GET HTML expected 200, got %d", gHTML.Code)
	}
	body := gHTML.Body.String()
	if !strings.Contains(body, `data-capability="CAP-STD-011"`) || !strings.Contains(body, `data-composition-not-orchestration="true"`) || !strings.Contains(body, `data-tool-invoke-inherited="false"`) {
		t.Fatalf("GET HTML missing CAP-STD-011 markers: %s", body)
	}
	if strings.Contains(body, "<script>alert") || !strings.Contains(body, "&lt;script&gt;alert") {
		t.Fatalf("XSS payload not properly escaped in Skill HTML: %s", body)
	}

	// 5. Negative HTTP security checks: missing CSRF -> 403, missing skill.manage -> 403, orchestration payload -> 400,
	// offline mode -> 409 on update while inspect/validate return 200, all 5 execution verbs -> 400, malformed JSON -> 400!
	if r := postJSON("/studio/skills/composition/update", tokClaire, "", map[string]any{"skill_id": "sk-http-11"}); r.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", r.Code)
	}
	gViewer := doGET("/studio/skills/sk-http-11?version=1.0.0", tokNoManage, "application/json")
	var vm map[string]any
	_ = json.Unmarshal(gViewer.Body.Bytes(), &vm)
	vCSRF, _ := vm["csrf_token"].(string)
	if r := postJSON("/studio/skills/composition/update", tokNoManage, vCSRF, map[string]any{
		"skill_id": "sk-http-11", "expected_revision": 3, "reason": "no manage",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("update without skill.manage expected 403, got %d", r.Code)
	}
	if r := postJSON("/studio/skills/composition/update", tokClaire, csrfTok, map[string]any{
		"skill_id": "sk-http-11", "expected_revision": 3, "branches": []string{"a->b"}, "reason": "orchestration",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("workflow orchestration payload expected 400, got %d", r.Code)
	}
	sessions.SetOffline("designer-claire", "tenant-a", true)
	if r := postJSON("/studio/skills/composition/update", tokClaire, csrfTok, map[string]any{"skill_id": "sk-http-11", "expected_revision": 3, "reason": "offline"}); r.Code != http.StatusConflict {
		t.Fatalf("offline update expected 409, got %d", r.Code)
	}
	if r := postJSON("/studio/skills/composition/validate", tokClaire, csrfTok, map[string]any{"skill_id": "sk-http-11", "version": "1.0.0"}); r.Code != http.StatusOK {
		t.Fatalf("offline read-only validate expected 200, got %d", r.Code)
	}
	sessions.SetOffline("designer-claire", "tenant-a", false)
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		if r := postJSON("/studio/skills/composition/"+verb, tokClaire, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
			t.Fatalf("/studio/skills/composition/%s expected 400 execution-blocked, got %d %s", verb, r.Code, r.Body.String())
		}
	}
	for _, p := range []string{"/studio/skills/composition/inspect", "/studio/skills/composition/validate", "/studio/skills/composition/update"} {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+p, strings.NewReader("{bad"))
		req.Header.Set("Authorization", "Bearer "+tokClaire)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed JSON on %s expected 400, got %d", p, rec.Code)
		}
	}
}

// TestCAPSTD011_LifecycleEdgeCasesBoundsAndAuditCoverage exercises superseded/deprecated/missing/
// version-mismatched child skills & tools, AI-off fallback rules, parent disabled/boundary violations,
// tool runtime availability & declared dependency bindings, clear flags, validation negatives,
// depth bounds, and tenant-wide/filtered durable audit retrieval.
func TestCAPSTD011_LifecycleEdgeCasesBoundsAndAuditCoverage(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)

	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	gate.AllowScope("tenant-a", "prod", platformsettings.ActionSecretRegister)
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-binding")
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-dependency")
	secSvc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).
		WithClock(clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depBoundary := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)

	// Exercise default NewSkillCompositionService clock (without WithClock) too.
	compDefault := NewSkillCompositionService(skillStore, unified.ToolStore(), depBoundary).WithToolVersionService(verSvc)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), depBoundary).WithToolVersionService(verSvc).WithClock(clock)

	auth := std011FullAuth("tenant-a", "prod")
	stagingAuth := std011FullAuth("tenant-a", "staging")
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a",
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationManage,
	).WithEnvironment("prod", "prod")
	if _, err := depSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", RefID: "int-unavail", Kind: platformsettings.DependencyKindIntegration,
		DisplayName: "Down Integration", HealthState: platformsettings.DependencyStateUnavailable,
		CompatibleAssetKinds: []string{"tool"}, AllowedConsumers: []string{"cmdr-studio"},
		AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-unavail", CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("UpsertProjection int-unavail: %v", err)
	}

	// 1. Seed superseded Tool (1.0.0 -> superseded by 2.0.0) and Tool with RuntimeAvailability stale + Dependency binding.
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-sup", nil, nil)
	if _, e := verSvc.CreateToolVersion(ctx, auth, CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-sup", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "v2",
	}); e != nil {
		t.Fatalf("CreateToolVersion tool-sup: %v", e)
	}
	if _, e := verSvc.SupersedeToolVersion(ctx, auth, SupersedeToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-sup", OlderVersion: "1.0.0", NewerVersion: "2.0.0", Reason: "sup 1.0",
	}); e != nil {
		t.Fatalf("SupersedeToolVersion tool-sup: %v", e)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, auth, "tool-stale-rt",
		[]Dependency{{Kind: "integration", RefID: "int-unavail"}}, nil)
	if err := unified.ToolStore().UpdateRuntimeAvailability(ctx, "tenant-a", "tool-stale-rt", RuntimeAvailabilityStatus{
		HealthStatus: "available", IsAvailable: true,
		CheckedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Hour),
		AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-rt-stale",
		ToolVersion: "1.0.0", RuntimeID: "rt-1", ProofVersion: 1,
	}); err != nil {
		t.Fatalf("set RuntimeAvailability stale: %v", err)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, stagingAuth, "tool-staging-req", nil, nil)

	// 2. Seed child Skills in deprecated, superseded, disabled, draft, and staging-restricted states.
	childDep := std011SeedSkill(t, ctx, skillSvc, auth, "skill-child-dep", "1.0.0", SkillStateDeprecated, nil, nil, nil)
	childRepl := std011SeedSkill(t, ctx, skillSvc, auth, "skill-child-repl", "1.0.0", SkillStateAvailable, nil, nil, nil)
	childSupBase := std011SeedSkill(t, ctx, skillSvc, auth, "skill-child-sup", "1.0.0", SkillStateAvailable, nil, nil, nil)
	childSup, _, supErr := skillSvc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: childSupBase.ID, ExpectedRevision: childSupBase.Revision,
		TargetState: SkillStateSuperseded, SupersededBySkillID: childRepl.ID, Reason: "superseded",
	})
	if supErr != nil {
		t.Fatalf("supersede child: %v", supErr)
	}
	childDis := std011SeedSkill(t, ctx, skillSvc, auth, "skill-child-dis", "1.0.0", SkillStateDisabled, nil, nil, nil)
	childStg := std011SeedSkill(t, ctx, skillSvc, stagingAuth, "skill-child-stg", "1.0.0", SkillStateAvailable, nil, nil, nil)

	// 3. Test superseded Tool (required -> incompatible; optional -> partial), stale runtime & integration dep -> partial/stale.
	skSupReq := std011SeedSkill(t, ctx, skillSvc, auth, "skill-ref-sup-req", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-sup", PinnedVersion: "1.0.0", Required: true}}, nil, nil)
	cCtx := attachVerifiedStudioConsumerContext(ctx, auth, "prod")
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skSupReq.ID}); e != nil || r.CompositionState != CompositionStateIncompatible {
		t.Fatalf("required superseded tool expected incompatible, got %+v err=%v", r, e)
	}
	skSupOpt := std011SeedSkill(t, ctx, skillSvc, auth, "skill-ref-sup-opt", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{
			{ToolID: "tool-sup", PinnedVersion: "1.0.0", Required: false},
			{ToolID: "tool-stale-rt", PinnedVersion: "1.0.0", Required: true},
		}, nil, nil)
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skSupOpt.ID}); e != nil || r.CompositionState != CompositionStatePartial || r.Graph.CompatibilityContext.OverallStatus != "stale" || len(r.StaleContextRefs) != 1 {
		t.Fatalf("optional superseded + stale runtime expected partial with stale context, got %+v err=%v", r, e)
	}
	// Required cross-env restricted tool -> blocked!
	skStgTool := std011SeedSkill(t, ctx, skillSvc, auth, "skill-ref-stg-tool", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-staging-req", PinnedVersion: "1.0.0", Required: true}}, nil, nil)
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skStgTool.ID}); e != nil || r.CompositionState != CompositionStateBlocked {
		t.Fatalf("required restricted staging tool expected blocked, got %+v err=%v", r, e)
	}

	// 4. Child Skill states: deprecated (partial), superseded (required->incompatible, optional->partial),
	// disabled (required->dependency-missing, optional->partial), version mismatch (required->incompatible, optional->partial),
	// missing (required->dependency-missing, optional->partial), optional restricted child (partial, masked).
	childMatrix := []struct {
		id        string
		deps      []SkillDependencyRef
		wantState SkillCompositionState
	}{
		{"skill-m-dep", []SkillDependencyRef{{SkillID: childDep.ID, PinnedVersion: "1.0.0", Required: true}}, CompositionStatePartial},
		{"skill-m-sup-r", []SkillDependencyRef{{SkillID: childSup.ID, PinnedVersion: "1.0.0", Required: true}}, CompositionStateIncompatible},
		{"skill-m-sup-o", []SkillDependencyRef{{SkillID: childSup.ID, PinnedVersion: "1.0.0", Required: false}}, CompositionStatePartial},
		{"skill-m-dis-r", []SkillDependencyRef{{SkillID: childDis.ID, PinnedVersion: "1.0.0", Required: true}}, CompositionStateDependencyMissing},
		{"skill-m-dis-o", []SkillDependencyRef{{SkillID: childDis.ID, PinnedVersion: "1.0.0", Required: false}}, CompositionStatePartial},
		{"skill-m-ver-r", []SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "9.9.9", Required: true}}, CompositionStateIncompatible},
		{"skill-m-ver-o", []SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "9.9.9", Required: false}}, CompositionStatePartial},
		{"skill-m-mis-r", []SkillDependencyRef{{SkillID: "skill-nonexistent", PinnedVersion: "1.0.0", Required: true}}, CompositionStateDependencyMissing},
		{"skill-m-mis-o", []SkillDependencyRef{{SkillID: "skill-nonexistent", PinnedVersion: "1.0.0", Required: false}}, CompositionStatePartial},
		{"skill-m-stg-o", []SkillDependencyRef{{SkillID: childStg.ID, PinnedVersion: "1.0.0", Required: false}}, CompositionStatePartial},
	}
	for _, tc := range childMatrix {
		sk := std011SeedSkill(t, ctx, skillSvc, auth, tc.id, "1.0.0", SkillStateDraft, nil, tc.deps, nil)
		r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: sk.ID})
		if e != nil || r.CompositionState != tc.wantState {
			t.Fatalf("matrix %s expected %q, got %+v err=%v", tc.id, tc.wantState, r, e)
		}
	}

	// 5. Parent disabled, parent AI-off undocumented fallback, parent AI without fallback, and corrupted boundary directly in store!
	if r, e := compDefault.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: childDis.ID}); e != nil || r.CompositionState != CompositionStateBlocked {
		t.Fatalf("disabled parent expected blocked, got %+v err=%v", r, e)
	}
	aiBlank := &SkillDefinition{
		ID: "skill-ai-blank", Name: "ai-blank", DisplayName: "AI Blank", TenantID: "tenant-a", EnvironmentID: "prod",
		Purpose: "p", BehaviorSummary: "b", Owner: Owner{OwnerName: "FallbackOwner"},
		IntendedConsumers: []string{"investigate"}, FunctionalState: SkillStateDraft,
		Version: VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0"}, Revision: 1,
		Constraints: SkillConstraints{IsAIPowered: true, HasNonAIFallback: true, NonAIFallbackDescription: ""},
		CreatedAt:   now, UpdatedAt: now,
	}
	_ = skillStore.Create(ctx, aiBlank)
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: aiBlank.ID, AIEnabled: false}); e != nil || r.CompositionState != CompositionStatePartial {
		t.Fatalf("AI-off blank fallback expected partial, got %+v err=%v", r, e)
	}
	aiNoFb := aiBlank.Clone()
	aiNoFb.ID = "skill-ai-nofb"
	aiNoFb.Owner = Owner{OwnerID: "owner-id-only"}
	aiNoFb.Constraints.HasNonAIFallback = false
	_ = skillStore.Create(ctx, aiNoFb)
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: aiNoFb.ID, AIEnabled: false}); e != nil || r.CompositionState != CompositionStateIncompatible {
		t.Fatalf("AI missing fallback expected incompatible, got %+v err=%v", r, e)
	}
	badBound := aiBlank.Clone()
	badBound.ID = "skill-bad-bound"
	badBound.Owner = Owner{}
	badBound.Boundary.WorkflowOrchestrationGraph = true
	badBound.ToolDependencies = []SkillToolDependencyRef{{ToolID: "tool-sup", PinnedVersion: "latest", Required: true}}
	badBound.SkillDependencies = []SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "latest", Required: true}}
	_ = skillStore.Create(ctx, badBound)
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: badBound.ID}); e != nil || r.CompositionState != CompositionStateBlocked {
		t.Fatalf("corrupted boundary expected blocked, got %+v err=%v", r, e)
	}

	// 6. Depth limit bound (> maxCompositionGraphDepth) -> blocked with composition-depth-exceeded!
	prevID := ""
	for i := 0; i <= maxCompositionGraphDepth+1; i++ {
		id := fmt.Sprintf("skill-chain-%02d", i)
		var sDeps []SkillDependencyRef
		if prevID != "" {
			sDeps = []SkillDependencyRef{{SkillID: prevID, PinnedVersion: "1.0.0", Required: true}}
		}
		_ = std011SeedSkill(t, ctx, skillSvc, auth, id, "1.0.0", SkillStateDraft, nil, sDeps, nil)
		prevID = id
	}
	if r, e := compSvc.ValidateSkillComposition(cCtx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: prevID}); e != nil || r.CompositionState != CompositionStateBlocked {
		t.Fatalf("depth > %d expected blocked, got %+v err=%v", maxCompositionGraphDepth, r, e)
	}

	// 7. UpdateSkillCompositionDraft clear flags, validation negatives (constraints secrets/ctrl, blank reason, bad IDs, bad corrID, bad version),
	// and tenant-wide + filtered ListCompositionAudit including RemovedRefs!
	skClear := std011SeedSkill(t, ctx, skillSvc, auth, "skill-clear-ops", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-sup", PinnedVersion: "2.0.0", Required: true}},
		[]SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "1.0.0", Required: true}},
		[]string{"pre-1"})
	negUpdates := []UpdateSkillCompositionDraftRequest{
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, Reason: ""},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, CorrelationID: "bad\x00corr", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: "../escape", ExpectedRevision: skClear.Revision, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "../escape", PinnedVersion: "1.0.0"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, ToolDependencies: []SkillToolDependencyRef{{ToolID: "tool-sup", PinnedVersion: "2.0.0", Purpose: "Bearer sk-secret-token-1234567890"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, SkillDependencies: []SkillDependencyRef{{SkillID: "../escape", PinnedVersion: "1.0.0"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, SkillDependencies: []SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "1.0.0"}, {SkillID: childRepl.ID, PinnedVersion: "1.0.0"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, SkillDependencies: []SkillDependencyRef{{SkillID: childRepl.ID, PinnedVersion: "1.0.0", Purpose: "Bearer sk-secret-token-1234567890"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, Constraints: &SkillConstraints{PermissionLimits: []string{"bad\x00"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, Constraints: &SkillConstraints{AILimits: []string{"Bearer sk-secret-token-1234567890"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, Constraints: &SkillConstraints{ExplicitLimitations: []string{"bad\x00"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: skClear.ID, ExpectedRevision: skClear.Revision, Constraints: &SkillConstraints{NonAIFallbackDescription: "Bearer sk-secret-token-1234567890"}, Reason: "r"},
	}
	for i, req := range negUpdates {
		if _, e := compSvc.UpdateSkillCompositionDraft(ctx, auth, req); e == nil || e.HTTPStatus != 400 {
			t.Fatalf("negUpdate %d expected 400, got %v", i, e)
		}
	}
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, auth, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skClear.ID, Version: "9.9.9"}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("Inspect missing version expected 404, got %v", e)
	}
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, auth, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: "../escape"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("Inspect invalid skill_id expected 400, got %v", e)
	}
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, auth, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skClear.ID, Version: "latest"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("Inspect floating version expected 400, got %v", e)
	}
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, auth, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skClear.ID, CorrelationID: "bad\x00"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("Inspect invalid correlation_id expected 400, got %v", e)
	}
	if _, e := compSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skClear.ID, CorrelationID: "bad\x00"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("Validate invalid correlation_id expected 400, got %v", e)
	}
	updClr, clrErr := compSvc.UpdateSkillCompositionDraft(ctx, auth, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skClear.ID, ExpectedRevision: skClear.Revision,
		ClearToolDependencies: true, ClearSkillDeps: true, ClearPreconditions: true,
		Constraints: &SkillConstraints{PermissionLimits: []string{"perm.studio.skill.read"}, HasNonAIFallback: true, NonAIFallbackDescription: "cleared"},
		Boundary:    &SkillContractBoundary{},
		Reason:      "clear all dependencies cleanly",
	})
	if clrErr != nil || len(updClr.Delta.RemovedRefs) != 2 || len(updClr.Skill.ToolDependencies) != 0 || len(updClr.Skill.SkillDependencies) != 0 || len(updClr.Skill.Preconditions) != 0 {
		t.Fatalf("clear flags failed: %+v err=%v", updClr, clrErr)
	}
	// Query both filtered and tenant-wide ListCompositionAudit from live service AND fresh cold-reloaded service!
	if audAll, aErr := compSvc.ListCompositionAudit(ctx, auth, "tenant-a", ""); aErr != nil || len(audAll) == 0 {
		t.Fatalf("tenant-wide ListCompositionAudit failed: %d err=%v", len(audAll), aErr)
	}
	compCold := NewSkillCompositionService(skillStore, unified.ToolStore(), depBoundary).WithClock(clock)
	if audCold, aErr := compCold.ListCompositionAudit(ctx, auth, "tenant-a", ""); aErr != nil || len(audCold) == 0 {
		t.Fatalf("cold tenant-wide ListCompositionAudit failed: %d err=%v", len(audCold), aErr)
	}
}

// TestCAPSTD011_L2Round1RemediationRegressions proves every Round 1 Normative/L2 finding (P1-1..P1-3,
// P2-1..P2-3, P3-1..P3-4): req.EnvironmentID validation & parent precedence, multi-env dependencyEnvCompatible,
// nil-receiver fail-closed safety, non-stale attested Tool RuntimeAvailability failures, diamond deduplication
// & exact MaskedDependencyCount, CAP-STD-015 binding precedence over Dependency declarations, CorrelationID
// store-identifier enforcement, child AI-off fallback parity, and PermissionLimits normalization.
func TestCAPSTD011_L2Round1RemediationRegressions(t *testing.T) {
	ctx := context.Background()
	now := std011BaseTime()
	clock := func() time.Time { return now }

	// 1. P1-3: Nil receiver MUST fail closed across all public methods and execution guards without panicking.
	var nilSvc *SkillCompositionService
	authProd := std011FullAuth("tenant-a", "prod")
	if _, e := nilSvc.InspectSkillCompositionGraph(ctx, authProd, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: "skill-x"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("nil Inspect expected 500, got %v", e)
	}
	if _, e := nilSvc.ValidateSkillComposition(ctx, authProd, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: "skill-x"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("nil Validate expected 500, got %v", e)
	}
	if _, e := nilSvc.UpdateSkillCompositionDraft(ctx, authProd, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", SkillID: "skill-x", ExpectedRevision: 1, Reason: "r"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("nil Update expected 500, got %v", e)
	}
	if _, e := nilSvc.ListCompositionAudit(ctx, authProd, "tenant-a", "skill-x"); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("nil ListCompositionAudit expected 500, got %v", e)
	}
	nilSvc.appendAudit(SkillCompositionAuditRecord{Action: "inspect-composition"})
	for _, fn := range []func(context.Context, AuthContext, any) error{nilSvc.Invoke, nilSvc.Execute, nilSvc.Run, nilSvc.Call, nilSvc.Trigger} {
		if err := fn(ctx, authProd, nil); err == nil || !strings.Contains(err.Error(), "execution-blocked") {
			t.Fatalf("nil execution guard expected execution-blocked, got %v", err)
		}
	}

	unified := NewInMemoryUnifiedStudioStore()
	toolSvc := NewDefaultToolService(unified.ToolStore()).WithClock(clock)
	verSvc := NewToolVersionService(unified.ToolStore(), toolSvc, nil).WithClock(clock)
	skillStore := NewInMemorySkillStore()
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithClock(clock)
	depStore := platformsettings.NewInMemoryDependencyProjectionStore()
	depSvc := platformsettings.NewDependencyProjectionService(depStore).WithClock(clock)
	gate := platformsettings.NewDefaultClass2GovernanceGate()
	gate.AllowScope("tenant-a", "prod", platformsettings.ActionSecretRegister)
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-binding")
	consumerPolicy.Allow("tenant-a", "prod", studioConsumerProduct, "", "read", "validate-dependency")
	secSvc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).
		WithClock(clock).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(gate).
		WithConsumerAccessPolicy(consumerPolicy)
	depBoundary := NewDependencyBoundaryService(nil, depSvc, secSvc).WithUnifiedStore(unified).WithClock(clock)
	compSvc := NewSkillCompositionService(skillStore, unified.ToolStore(), depBoundary).WithToolVersionService(verSvc).WithClock(clock)

	authStaging := std011FullAuth("tenant-a", "staging")
	multiEnvAuth := NewAuthContext("multi-env-designer", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioArtifactManage, PermStudioSkillRead, PermStudioSkillManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage,
	).WithEnvironment("", "prod", "staging")

	skProd := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-l2-prod", "1.0.0", SkillStateDraft, nil, nil, nil)

	// 2. P1-1: Direct service req.EnvironmentID validation (403 on unauthorized/wildcard/ctrl) & 404 anti-oracle mismatch!
	for _, badEnv := range []string{"staging", "*", "prod\x00"} {
		if _, e := compSvc.InspectSkillCompositionGraph(ctx, authProd, InspectSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: badEnv, SkillID: skProd.ID}); e == nil || e.HTTPStatus != 403 {
			t.Fatalf("Inspect unauthorized req.EnvironmentID=%q expected 403, got %v", badEnv, e)
		}
		if _, e := compSvc.ValidateSkillComposition(ctx, authProd, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: badEnv, SkillID: skProd.ID}); e == nil || e.HTTPStatus != 403 {
			t.Fatalf("Validate unauthorized req.EnvironmentID=%q expected 403, got %v", badEnv, e)
		}
		if _, e := compSvc.UpdateSkillCompositionDraft(ctx, authProd, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", EnvironmentID: badEnv, SkillID: skProd.ID, ExpectedRevision: skProd.Revision, Reason: "r"}); e == nil || e.HTTPStatus != 403 {
			t.Fatalf("Update unauthorized req.EnvironmentID=%q expected 403, got %v", badEnv, e)
		}
	}
	// Multi-env caller requesting staging for a prod Skill -> uniform 404 anti-oracle (NEVER overrides parent.EnvironmentID!).
	if _, e := compSvc.InspectSkillCompositionGraph(ctx, multiEnvAuth, InspectSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "staging", SkillID: skProd.ID}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("multi-env mismatch Inspect expected 404, got %v", e)
	}
	if _, e := compSvc.ValidateSkillComposition(ctx, multiEnvAuth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", EnvironmentID: "staging", SkillID: skProd.ID}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("multi-env mismatch Validate expected 404, got %v", e)
	}
	if _, e := compSvc.UpdateSkillCompositionDraft(ctx, multiEnvAuth, UpdateSkillCompositionDraftRequest{TenantRef: "tenant-a", EnvironmentID: "staging", SkillID: skProd.ID, ExpectedRevision: skProd.Revision, Reason: "r"}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("multi-env mismatch Update expected 404, got %v", e)
	}

	// 3. P1-2: Multi-env caller MUST NOT resolve cross-environment staging Tool or staging child Skill inside a prod parent Skill!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authStaging, "tool-l2-stg", nil, nil)
	skStgChild := std011SeedSkill(t, ctx, skillSvc, authStaging, "skill-l2-stg-child", "1.0.0", SkillStateAvailable, nil, nil, nil)
	skCross := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-l2-cross-env", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-l2-stg", PinnedVersion: "1.0.0", Required: true}},
		[]SkillDependencyRef{{SkillID: skStgChild.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	resCross, cErr := compSvc.ValidateSkillComposition(ctx, multiEnvAuth, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skCross.ID})
	if cErr != nil || resCross.Valid || resCross.CompositionState != CompositionStateBlocked {
		t.Fatalf("P1-2 multi-env cross-env deps must be blocked, got %+v err=%v", resCross, cErr)
	}
	for _, nd := range resCross.Graph.Nodes {
		if (nd.RefID == "tool-l2-stg" || nd.RefID == skStgChild.ID) && nd.Status != "cross-env-incompatible" {
			t.Fatalf("P1-2 expected cross-env-incompatible node status, got %+v", nd)
		}
	}

	// 4. P2-1: Non-stale attested Tool RuntimeAvailability failures (degraded, unavailable, version-mismatch unverified) MUST propagate!
	rtCases := []struct {
		toolID, wantProv string
		rt               RuntimeAvailabilityStatus
	}{
		{"tool-rt-deg", "degraded", RuntimeAvailabilityStatus{HealthStatus: "degraded", CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-d", ToolVersion: "1.0.0", RuntimeID: "rt-1", ProofVersion: 1}},
		{"tool-rt-unavail", "unavailable", RuntimeAvailabilityStatus{HealthStatus: "unavailable", CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-u", ToolVersion: "1.0.0", RuntimeID: "rt-1", ProofVersion: 1}},
		{"tool-rt-mismatch", "unknown", RuntimeAvailabilityStatus{HealthStatus: "available", IsAvailable: true, CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "settings-monitor", EvidenceRef: "ev-m", ToolVersion: "9.9.9", RuntimeID: "rt-1", ProofVersion: 1}},
	}
	cCtx := attachVerifiedStudioConsumerContext(ctx, authProd, "prod")
	for _, tc := range rtCases {
		_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authProd, tc.toolID, nil, nil)
		if err := unified.ToolStore().UpdateRuntimeAvailability(ctx, "tenant-a", tc.toolID, tc.rt); err != nil {
			t.Fatalf("UpdateRuntimeAvailability %s: %v", tc.toolID, err)
		}
		sk := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-"+tc.toolID, "1.0.0", SkillStateDraft,
			[]SkillToolDependencyRef{{ToolID: tc.toolID, PinnedVersion: "1.0.0", Required: true}}, nil, nil)
		res, e := compSvc.ValidateSkillComposition(cCtx, authProd, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: sk.ID})
		if e != nil || res.Valid || res.CompositionState != CompositionStatePartial || res.Graph.CompatibilityContext.OverallStatus != tc.wantProv {
			t.Fatalf("P2-1 case %s expected partial/%s, got state=%q prov=%q err=%v", tc.toolID, tc.wantProv, res.CompositionState, res.Graph.CompatibilityContext.OverallStatus, e)
		}
	}

	// 5. P2-2 & P3-3: Diamond re-walk (optional -> required) MUST NOT duplicate edges/incompatibilities or double-count MaskedDependencyCount!
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authProd, "tool-l2-dep-leaf", nil, nil)
	_, _ = verSvc.CreateToolVersion(ctx, authProd, CreateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-l2-dep-leaf", BaseVersion: "1.0.0", NewVersion: "2.0.0", Reason: "v2"})
	_, _ = verSvc.DeprecateToolVersion(ctx, authProd, DeprecateToolVersionRequest{TenantRef: "tenant-a", ToolID: "tool-l2-dep-leaf", ToolVersion: "1.0.0", ReplacementVersion: "2.0.0", Reason: "dep"})
	leafD := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-d-leaf", "1.0.0", SkillStateAvailable,
		[]SkillToolDependencyRef{{ToolID: "tool-l2-dep-leaf", PinnedVersion: "1.0.0", Required: true}}, nil, nil)
	midOpt := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-d-opt", "1.0.0", SkillStateAvailable, nil,
		[]SkillDependencyRef{{SkillID: leafD.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	midReq := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-d-req", "1.0.0", SkillStateAvailable, nil,
		[]SkillDependencyRef{{SkillID: leafD.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	rootD := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-d-root", "1.0.0", SkillStateDraft, nil,
		[]SkillDependencyRef{
			{SkillID: midOpt.ID, PinnedVersion: "1.0.0", Required: false},
			{SkillID: midReq.ID, PinnedVersion: "1.0.0", Required: true},
		}, nil)
	noVerReader := NewAuthContext("no-ver", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("prod", "prod")
	gD, gDErr := compSvc.InspectSkillCompositionGraph(cCtx, noVerReader, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: rootD.ID})
	if gDErr != nil {
		t.Fatalf("diamond inspect: %v", gDErr)
	}
	// Exactly 1 edge leafD -> tool-l2-dep-leaf, 1 incompatibility for tool-l2-dep-leaf, MaskedDependencyCount == 1, and in-scope Tool node.Masked == false (P3-3)!
	leafToolEdges, depIncomp := 0, 0
	for _, ed := range gD.Edges {
		if ed.FromNodeID == "skill:skill-d-leaf@1.0.0" && ed.ToNodeID == "tool:tool-l2-dep-leaf@1.0.0" {
			leafToolEdges++
			if !ed.EffectiveRequired {
				t.Fatalf("P2-2 diamond edge failed to upgrade EffectiveRequired: %+v", ed)
			}
		}
	}
	for _, inc := range gD.Incompatibilities {
		if inc.RefID == "tool-l2-dep-leaf" {
			depIncomp++
		}
	}
	if leafToolEdges != 1 || depIncomp != 1 || gD.MaskedDependencyCount != 1 {
		t.Fatalf("P2-2 diamond deduplication failed: edges=%d incomp=%d masked=%d", leafToolEdges, depIncomp, gD.MaskedDependencyCount)
	}
	for _, nd := range gD.Nodes {
		if nd.RefID == "tool-l2-dep-leaf" && (nd.Masked || nd.InspectPath == "" || nd.MaskReason == "") {
			t.Fatalf("P3-3 in-scope deprecated Tool should keep InspectPath with MaskReason and Masked=false: %+v", nd)
		}
	}

	// 6. P2-3: CorrelationID charset rejected if not a valid store identifier, AND CAP-STD-015 binding ExpectedSecretType takes precedence over bare Dependency!
	if _, e := compSvc.InspectSkillCompositionGraph(cCtx, authProd, InspectSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skProd.ID, CorrelationID: "req:trace/1"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P2-3 invalid correlation_id charset expected 400, got %v", e)
	}
	setAdmin := platformsettings.NewAuthContext("set-admin", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("prod", "prod").WithStepUp(now.Add(-time.Minute), "su-std011-1")
	if _, rErr := secSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", RefID: "sec-api-key", Purpose: "API Key binding test",
		SecretType: "api-token", OpaqueLocator: "opaque:prod-api-01", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"read"}, InitialState: platformsettings.SecretRefStateActive, ExpiresAt: now.Add(2 * time.Hour),
	}); rErr != nil {
		t.Fatalf("RegisterSecretReference: %v", rErr)
	}
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authProd, "tool-sec-bind",
		[]Dependency{{Kind: "secret-reference", RefID: "sec-api-key"}}, nil)
	if _, bErr := depBoundary.BindDependencyReference(cCtx, authProd, BindDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", AssetID: "tool-sec-bind", AssetKind: AssetKindTool, AssetVersion: "1.0.0",
		RefID: "sec-api-key", Kind: StudioDepKindSecretReference, Purpose: "strict oauth binding",
		ExpectedSecretType: "api-token", RequiredScope: "read",
	}); bErr != nil {
		t.Fatalf("BindDependencyReference: %v", bErr)
	}
	// Tighten binding ExpectedSecretType in store (simulating secret rotation/type drift) so ValidateDependencyAvailability rejects mismatch!
	depBoundary.store.mu.Lock()
	for _, b := range depBoundary.store.bindings {
		if b.AssetID == "tool-sec-bind" && b.RefID == "sec-api-key" {
			b.ExpectedSecretType = "oauth-token"
		}
	}
	depBoundary.store.mu.Unlock()
	skSec := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-sec-bind", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-sec-bind", PinnedVersion: "1.0.0", Required: true}}, nil, nil)
	resSec, sErr := compSvc.ValidateSkillComposition(cCtx, authProd, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skSec.ID})
	if sErr != nil || resSec.CompositionState != CompositionStateIncompatible {
		t.Fatalf("P2-3 binding ExpectedSecretType mismatch must yield incompatible (not dropped by bare Dependency), got %+v err=%v", resSec, sErr)
	}

	// 7. P3-1 & P3-4: Child AI-powered skill with missing fallback rejected even when AIEnabled=true, AND empty PermissionLimits rejected!
	childAIBad := &SkillDefinition{
		ID: "skill-child-ai-bad", Name: "child-ai-bad", DisplayName: "Child AI Bad", TenantID: "tenant-a", EnvironmentID: "prod",
		Purpose: "p", BehaviorSummary: "b", Owner: Owner{OwnerID: "o1", OwnerName: "O1", OwnerType: "team"},
		IntendedConsumers: []string{"investigate"}, FunctionalState: SkillStateAvailable,
		Version: VersionInfo{VersionID: "v1.0.0", SemVer: "1.0.0"}, Revision: 1,
		Constraints: SkillConstraints{PermissionLimits: []string{"perm.studio.skill.read"}, IsAIPowered: true, HasNonAIFallback: false},
		CreatedAt:   now, UpdatedAt: now,
	}
	_ = skillStore.Create(ctx, childAIBad)
	skParAI := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-par-ai", "1.0.0", SkillStateDraft, nil,
		[]SkillDependencyRef{{SkillID: childAIBad.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	if r, e := compSvc.ValidateSkillComposition(cCtx, authProd, ValidateSkillCompositionRequest{TenantRef: "tenant-a", SkillID: skParAI.ID, AIEnabled: true}); e != nil || r.CompositionState != CompositionStateIncompatible {
		t.Fatalf("P3-1 child AI missing fallback with AIEnabled=true expected incompatible, got %+v err=%v", r, e)
	}
	if _, e := compSvc.UpdateSkillCompositionDraft(cCtx, authProd, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", SkillID: skProd.ID, ExpectedRevision: skProd.Revision,
		Constraints: &SkillConstraints{PermissionLimits: []string{"  ", ""}}, Reason: "empty perms",
	}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P3-4 empty PermissionLimits expected 400, got %v", e)
	}

	// 8. Codex PR #284 P2-2: RejectCycleCandidates MUST reject a transitive cycle even when an unrelated
	// restricted/cross-env required dependency causes aggregate CompositionStateBlocked!
	cycBlockedA := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-cb-a", "1.0.0", SkillStateDraft, nil, nil, nil)
	cycBlockedB := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-cb-b", "1.0.0", SkillStateDraft, nil,
		[]SkillDependencyRef{{SkillID: cycBlockedA.ID, PinnedVersion: "1.0.0", Required: true}}, nil)
	if _, e := compSvc.UpdateSkillCompositionDraft(ctx, authProd, UpdateSkillCompositionDraftRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: cycBlockedA.ID, ExpectedRevision: cycBlockedA.Revision,
		ToolDependencies:      []SkillToolDependencyRef{{ToolID: "tool-l2-stg", PinnedVersion: "1.0.0", Required: true}},
		SkillDependencies:     []SkillDependencyRef{{SkillID: cycBlockedB.ID, PinnedVersion: "1.0.0", Required: true}},
		RejectCycleCandidates: true,
		Reason:                "cycle coexisting with restricted blocked tool must still be rejected",
	}); e == nil || e.Code != ErrorCodeCircularSupersession {
		t.Fatalf("Codex P2-2: RejectCycleCandidates must fail closed with circular-supersession even under blocked aggregate state, got %v", e)
	}

	// 9. Codex PR #284 P2-1: CAP-STD-011 HTML form preserves existing Tool/Skill dependencies via hidden inputs
	// before rendering the next indexed Add slot so appending a new dependency never discards existing ones!
	sessions := NewVerifiedStudioSessionResolver().WithClock(clock)
	catSvc := NewCatalogService(unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(clock)
	inSvc := NewDefaultToolInputService(unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), unified.ToolStore())
	eligSvc := NewEligibilityService(unified.ToolStore(), depBoundary).WithClock(clock)
	callSvc := NewToolCallService(NewInMemoryToolCallStore(), unified.ToolStore(), inSvc, eligSvc).WithClock(clock)
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-codex-p2")
	h, hErr := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions: sessions, LibraryFacade: libFacade, CatalogSvc: catSvc, ToolStore: unified.ToolStore(),
		ToolSvc: toolSvc, ToolInputSvc: inSvc, ToolOutputSvc: outSvc, EligibilitySvc: eligSvc,
		DependencySvc: depBoundary, ToolCallSvc: callSvc, SkillSvc: skillSvc, SkillCompositionSvc: compSvc,
		CSRFSecret: csrfSecret, Now: clock,
	})
	if hErr != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", hErr)
	}
	const tokCodex = "tok-codex-p2-0001"
	_ = sessions.RegisterSession(tokCodex, authProd, now.Add(time.Hour))
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authProd, "tool-keep-1", nil, nil)
	_ = std006SeedTool(t, ctx, unified.ToolStore(), toolSvc, authProd, "tool-add-2", nil, nil)
	skKeep := std011SeedSkill(t, ctx, skillSvc, authProd, "skill-html-keep", "1.0.0", SkillStateDraft,
		[]SkillToolDependencyRef{{ToolID: "tool-keep-1", PinnedVersion: "1.0.0", Required: true, Purpose: "keep me"}}, nil, nil)
	reqHTML := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-html-keep?version=1.0.0", nil)
	reqHTML.Header.Set("Authorization", "Bearer "+tokCodex)
	reqHTML.Header.Set("Accept", "text/html")
	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET HTML skill-html-keep expected 200, got %d", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	idxForm := strings.Index(htmlBody, `data-form="skill-composition-update"`)
	if idxForm < 0 {
		t.Fatalf("missing skill-composition-update form in HTML")
	}
	compForm := htmlBody[idxForm:]
	if end := strings.Index(compForm, `</form>`); end > 0 {
		compForm = compForm[:end]
	}
	if !strings.Contains(compForm, `name="tool_dep_0_tool_id" value="tool-keep-1"`) || !strings.Contains(compForm, `name="tool_dep_1_tool_id"`) {
		t.Fatalf("Codex P2-1: skill-composition-update form must preserve existing tool_dep_0 and expose add slot tool_dep_1, got: %s", compForm)
	}
	reqJSON := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-html-keep?version=1.0.0", nil)
	reqJSON.Header.Set("Authorization", "Bearer "+tokCodex)
	reqJSON.Header.Set("Accept", "application/json")
	recJSON := httptest.NewRecorder()
	h.ServeHTTP(recJSON, reqJSON)
	var jmap map[string]any
	_ = json.Unmarshal(recJSON.Body.Bytes(), &jmap)
	csrfVal, _ := jmap["csrf_token"].(string)
	vals := url.Values{
		"_csrf": {csrfVal}, "_ui_flow": {"prg"}, "skill_id": {skKeep.ID}, "expected_revision": {"1"},
		"tool_dep_0_tool_id": {"tool-keep-1"}, "tool_dep_0_pinned_version": {"1.0.0"}, "tool_dep_0_required": {"true"}, "tool_dep_0_purpose": {"keep me"},
		"tool_dep_1_tool_id": {"tool-add-2"}, "tool_dep_1_pinned_version": {"1.0.0"}, "tool_dep_1_required": {"true"}, "tool_dep_1_purpose": {"second dep"},
		"reason": {"append second tool without losing first"},
	}
	reqPost := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/composition/update", strings.NewReader(vals.Encode()))
	reqPost.Header.Set("Authorization", "Bearer "+tokCodex)
	reqPost.Header.Set("Origin", "https://cmdr.local")
	reqPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqPost.Header.Set("Accept", "text/html")
	recPost := httptest.NewRecorder()
	h.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusSeeOther {
		t.Fatalf("PRG append expected 303, got %d %s", recPost.Code, recPost.Body.String())
	}
	after, _ := skillStore.GetByVersion(ctx, "tenant-a", skKeep.ID, "1.0.0")
	if after == nil || len(after.ToolDependencies) != 2 {
		t.Fatalf("Codex P2-1: expected 2 preserved ToolDependencies after HTML append, got %+v", after)
	}
}
