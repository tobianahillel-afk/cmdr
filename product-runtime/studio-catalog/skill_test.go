package studiocatalog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func seedToolForSkillTest(t *testing.T, store ToolStore, tenantID, envID, toolID, semver string, state ToolFunctionalState) *ToolDefinition {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	tl := &ToolDefinition{
		ID:                  toolID,
		TenantID:            tenantID,
		EnvironmentID:       envID,
		Name:                "Tool " + toolID,
		DisplayName:         "Tool " + toolID,
		Description:         "Canonical Tool dependency for Skill contract test",
		Purpose:             "Lookup host telemetry safely",
		Owner:               Owner{OwnerID: "owner-1", OwnerName: "Platform Sec", OwnerType: "team", DisplayName: "Platform Sec"},
		ExecutionNature:     ExecutionNatureDeterministic,
		FunctionalState:     state,
		Version:             VersionInfo{VersionID: toolID + "@" + semver, SemVer: semver, CreatedAt: now, IsImmutable: true},
		SupportedOperations: []string{"lookup"},
		ActionClass:         ActionClass1Assessment,
		RiskClassification:  RiskClassificationLow,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if err := store.Create(context.Background(), tl); err != nil {
		t.Fatalf("seed tool %s: %v", toolID, err)
	}
	return tl
}

func seedAvailableToolForSkillTest(t *testing.T, store ToolStore, tenantID, envID, toolID, semver string) *ToolDefinition {
	return seedToolForSkillTest(t, store, tenantID, envID, toolID, semver, ToolStateAvailableReference)
}

func baseSkillDraftReq(id string) CreateDraftSkillRequest {
	return CreateDraftSkillRequest{
		TenantRef:         "tenant-a",
		EnvironmentID:     "env-prod",
		ID:                id,
		Name:              "Alert Triage Contract",
		DisplayName:       "Alert Triage Contract",
		Purpose:           "Standardize triage evidence checklist for Investigate analysts",
		BehaviorSummary:   "Produce deterministic triage rubric with bounded indicators",
		Owner:             Owner{OwnerID: "studio-owner", OwnerName: "Studio Automation Team", OwnerType: "team", DisplayName: "Studio Automation Team"},
		IntendedConsumers: []string{"studio-library", "investigate", "command"},
		InputSchema: []Parameter{
			{Name: "alert_id", Type: "string", Required: true, Description: "Alert identifier"},
			{Name: "api_secret", Type: "secret_ref", Required: false, Description: "Opaque secret ref only"},
		},
		OutputSchema: []Parameter{
			{Name: "triage_summary", Type: "string", Required: true, Description: "Structured summary"},
		},
		Preconditions: []string{"tenant scope verified", "case context active"},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{"perm.studio.skill.read", "no-implicit-tool-invoke"},
			AILimits:                 []string{"advisory-only"},
			IsAIPowered:              true,
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "Deterministic analyst checklist runs identically with AI disabled",
			ExplicitLimitations:      []string{"publishing/deployment deferred to STD-4"},
		},
		SemVer: "1.0.0",
		Reason: "initial skill authoring",
	}
}

func TestCAPSTD010_CreateInspectUpdateVersionAndSevenStateLifecycle(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	skillPath := filepath.Join(tmp, "skills.json")
	now := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)

	store, err := NewFileSkillStore(skillPath)
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	toolStore := NewInMemoryToolStore()
	seedAvailableToolForSkillTest(t, toolStore, "tenant-a", "env-prod", "tool-host-lookup", "1.2.0")

	svc := NewSkillService(store, toolStore).WithClock(func() time.Time { return now })
	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	req := baseSkillDraftReq("sk-triage-01")
	req.ToolDependencies = []SkillToolDependencyRef{
		{ToolID: "tool-host-lookup", PinnedVersion: "1.2.0", Required: true, Purpose: "read-only host context"},
	}

	created, errEnv := svc.CreateDraftSkill(ctx, designer, req)
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill failed: %v", errEnv)
	}
	if created.FunctionalState != SkillStateDraft || created.Revision != 1 || created.IsExecutable || !created.DeploymentDeferredSTD4 {
		t.Fatalf("unexpected created skill state: %+v", created)
	}
	if len(created.ToolDependencies) != 1 || created.ToolDependencies[0].PermissionDisclosure != "tool-invoke-not-inherited" {
		t.Fatalf("expected tool-invoke-not-inherited disclosure: %+v", created.ToolDependencies)
	}

	// Duplicate creation rejected with 409.
	if _, dupErr := svc.CreateDraftSkill(ctx, designer, req); dupErr == nil || dupErr.HTTPStatus != 409 {
		t.Fatalf("expected 409 duplicate create, got %v", dupErr)
	}

	// Update draft with optimistic CAS (stale revision rejected with 409; rev 0 rejected with 400).
	if _, zeroErr := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: 0, Purpose: "bad", Reason: "zero",
	}); zeroErr == nil || zeroErr.HTTPStatus != 400 {
		t.Fatalf("expected 400 on expected_revision=0, got %v", zeroErr)
	}
	if _, staleErr := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: 99, Purpose: "stale", Reason: "stale",
	}); staleErr == nil || staleErr.HTTPStatus != 409 {
		t.Fatalf("expected 409 on stale revision, got %v", staleErr)
	}

	now = now.Add(time.Minute)
	updated, errEnv := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef:        "tenant-a",
		SkillID:          "sk-triage-01",
		ExpectedRevision: created.Revision,
		DisplayName:      "Alert Triage Contract v1",
		Purpose:          "Updated deterministic alert triage checklist",
		BehaviorSummary:  "Deterministic bounded rubric",
		Preconditions:    []string{"tenant verified"},
		Reason:           "refine draft wording",
	})
	if errEnv != nil || updated.Revision != 2 || updated.DisplayName != "Alert Triage Contract v1" {
		t.Fatalf("UpdateDraftSkill failed: %v %+v", errEnv, updated)
	}

	// Invalid direct jump draft -> available rejected server-side (must pass through review-ready).
	if _, _, badJump := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: updated.Revision,
		TargetState: SkillStateAvailable, Reason: "skip review",
	}); badJump == nil || badJump.HTTPStatus != 400 {
		t.Fatalf("expected 400 for invalid draft->available jump, got %v", badJump)
	}

	// Transition draft -> review-ready -> available.
	revReady, valRes, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: updated.Revision,
		TargetState: SkillStateReviewReady, Reason: "ready for studio review",
	})
	if errEnv != nil || revReady.FunctionalState != SkillStateReviewReady || revReady.Version.IsImmutable || valRes == nil || !valRes.Valid {
		t.Fatalf("draft->review-ready failed: %v %+v %+v", errEnv, revReady, valRes)
	}

	// Non-mutable while in review-ready: draft edits rejected with 400 immutable-asset-mutation.
	if _, immErr := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: revReady.Revision,
		Purpose: "mutate immutable", Reason: "should fail",
	}); immErr == nil || immErr.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("expected immutable-asset-mutation, got %v", immErr)
	}

	avail, valRes2, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: revReady.Revision,
		TargetState: SkillStateAvailable, Reason: "approved for reuse",
	})
	if errEnv != nil || avail.FunctionalState != SkillStateAvailable || !avail.Version.IsImmutable || valRes2 == nil || !valRes2.Valid {
		t.Fatalf("review-ready->available failed: %v %+v", errEnv, avail)
	}

	// CreateSkillVersion: lower/equal semver rejected; higher semver 2.0.0 preserves 1.0.0 immutably!
	if _, badVer := svc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: avail.Revision,
		NewSemVer: "1.0.0", Reason: "duplicate version",
	}); badVer == nil || badVer.HTTPStatus != 400 {
		t.Fatalf("expected 400 for non-increasing version, got %v", badVer)
	}
	v2, errEnv := svc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: avail.Revision,
		NewSemVer: "2.0.0", Reason: "next major revision",
	})
	if errEnv != nil || v2.Version.SemVer != "2.0.0" || v2.FunctionalState != SkillStateDraft || v2.Version.IsImmutable {
		t.Fatalf("CreateSkillVersion failed: %v %+v", errEnv, v2)
	}

	// Restart durability + multi-instance reload: historical 1.0.0 remains resolvable and immutable!
	reopened, err := NewFileSkillStore(skillPath)
	if err != nil {
		t.Fatalf("reopen FileSkillStore: %v", err)
	}
	svc2 := NewSkillService(reopened, toolStore)
	v1Hist, errEnv := svc2.InspectSkillVersion(ctx, designer, "tenant-a", "sk-triage-01", "1.0.0", "corr-hist")
	if errEnv != nil || v1Hist.FunctionalState != SkillStateAvailable || !v1Hist.Version.IsImmutable {
		t.Fatalf("historical v1.0.0 must remain available & immutable: %v %+v", errEnv, v1Hist)
	}
	vers, errEnv := svc2.ListSkillVersions(ctx, designer, "tenant-a", "sk-triage-01", "corr-vers")
	if errEnv != nil || len(vers) != 2 || vers[0].Version.SemVer != "1.0.0" || vers[1].Version.SemVer != "2.0.0" {
		t.Fatalf("expected 2 sorted versions, got %v %+v", errEnv, vers)
	}

	// Create replacement skill and exercise deprecated -> superseded -> terminal rejection + disabled -> draft.
	repl, errEnv := svc2.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-triage-v2"))
	if errEnv != nil {
		t.Fatalf("create replacement skill: %v", errEnv)
	}
	// Promote v2 of sk-triage-01 to available -> deprecated -> superseded by sk-triage-v2.
	v2RR, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: v2.Revision,
		TargetState: SkillStateReviewReady, Reason: "review v2",
	})
	if errEnv != nil {
		t.Fatalf("v2 review-ready: %v", errEnv)
	}
	v2Avail, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: v2RR.Revision,
		TargetState: SkillStateAvailable, Reason: "approve v2",
	})
	if errEnv != nil {
		t.Fatalf("v2 available: %v", errEnv)
	}
	v2Dep, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: v2Avail.Revision,
		TargetState: SkillStateDeprecated, Reason: "replaced soon",
	})
	if errEnv != nil || v2Dep.FunctionalState != SkillStateDeprecated {
		t.Fatalf("deprecated failed: %v", errEnv)
	}
	v2Sup, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: v2Dep.Revision,
		TargetState: SkillStateSuperseded, SupersededBySkillID: repl.ID, Reason: "superseded by newer replacement skill",
	})
	if errEnv != nil || v2Sup.FunctionalState != SkillStateSuperseded || v2Sup.SupersededBy != repl.ID {
		t.Fatalf("superseded failed: %v %+v", errEnv, v2Sup)
	}
	// Superseded is terminal for transitions and new versions.
	if _, _, termErr := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: "sk-triage-01", ExpectedRevision: v2Sup.Revision,
		TargetState: SkillStateDraft, Reason: "reopen superseded",
	}); termErr == nil || termErr.HTTPStatus != 400 {
		t.Fatalf("expected 400 reopening superseded skill, got %v", termErr)
	}
	// Disabled -> Draft reopen works on replacement skill.
	replDis, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: repl.ID, ExpectedRevision: repl.Revision,
		TargetState: SkillStateDisabled, Reason: "temporarily disable",
	})
	if errEnv != nil || replDis.FunctionalState != SkillStateDisabled {
		t.Fatalf("disable failed: %v", errEnv)
	}
	replDraft, _, errEnv := svc2.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: repl.ID, ExpectedRevision: replDis.Revision,
		TargetState: SkillStateDraft, Reason: "reopen draft",
	})
	if errEnv != nil || replDraft.FunctionalState != SkillStateDraft {
		t.Fatalf("disabled->draft failed: %v", errEnv)
	}
	listAll, errEnv := svc2.ListSkills(ctx, designer, "tenant-a", "", "corr-list")
	if errEnv != nil || len(listAll) != 2 {
		t.Fatalf("expected 2 skills, got %d (%v)", len(listAll), errEnv)
	}
	listSup, errEnv := svc2.ListSkills(ctx, designer, "tenant-a", SkillStateSuperseded, "corr-list-sup")
	if errEnv != nil || len(listSup) != 1 || listSup[0].ID != "sk-triage-01" {
		t.Fatalf("expected 1 superseded skill, got %+v (%v)", listSup, errEnv)
	}
}

func TestCAPSTD010_Given1_ToolDependencyNeverInheritsToolInvokePermissions(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	toolStore := NewInMemoryToolStore()
	seedAvailableToolForSkillTest(t, toolStore, "tenant-a", "env-prod", "tool-edr-query", "1.0.0")
	svc := NewSkillService(store, toolStore)

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	req := baseSkillDraftReq("sk-edr-rubric")
	req.ToolDependencies = []SkillToolDependencyRef{
		{ToolID: "tool-edr-query", PinnedVersion: "1.0.0", Required: true, Purpose: "read-only host indicator contract"},
	}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, req); errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}

	// Reader holds ONLY canonical perm.cmdr-studio.skill.read alias + perm.studio.library.read — NO Tool invoke/manage perms!
	investigateReader := NewAuthContext("analyst-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, "perm.cmdr-studio.skill.read").
		WithEnvironment("env-prod", "env-prod")

	inspected, errEnv := svc.InspectSkill(ctx, investigateReader, "tenant-a", "sk-edr-rubric", "corr-g1")
	if errEnv != nil {
		t.Fatalf("reader inspect failed: %v", errEnv)
	}
	if inspected.IsExecutable || inspected.ToolDependencies[0].PermissionDisclosure != "tool-invoke-not-inherited" {
		t.Fatalf("expected non-executable non-inheriting skill: %+v", inspected)
	}

	val, errEnv := svc.ValidateSkillContract(ctx, investigateReader, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-edr-rubric", AIEnabled: false,
	})
	if errEnv != nil || !val.Valid || val.ToolInvokePermissionsInherited || val.IsExecutable {
		t.Fatalf("unexpected validation result: %v %+v", errEnv, val)
	}
	if len(val.Dependencies) != 1 || val.Dependencies[0].ToolInvokeInherited {
		t.Fatalf("tool dependency must never mark ToolInvokeInherited=true: %+v", val.Dependencies)
	}

	// Consumer projection for Investigate enforces ToolInvokePermissionsInherited=false even across JSON marshal!
	ref, errEnv := svc.ProjectSkillForConsumer(ctx, investigateReader, SkillConsumerProjectionRequest{
		TenantRef:         "tenant-a",
		EnvironmentID:     "env-prod",
		SkillID:           "sk-edr-rubric",
		ConsumerProduct:   "investigate",
		ConsumerObjectRef: "case-101",
		ReturnOrigin:      "/investigate/cases",
		AIEnabled:         false,
	})
	if errEnv != nil {
		t.Fatalf("ProjectSkillForConsumer: %v", errEnv)
	}
	if ref.ToolInvokePermissionsInherited || len(ref.InheritedToolInvokePermissions) != 0 || ref.IsExecutable {
		t.Fatalf("consumer ref violated non-inheritance invariant: %+v", ref)
	}
	// Even if a caller mutates struct fields before marshaling, MarshalJSON locks non-inheritance & non-execution!
	ref.ToolInvokePermissionsInherited = true
	ref.InheritedToolInvokePermissions = []string{"perm.studio.artifact.manage"}
	ref.IsExecutable = true
	raw, err := json.Marshal(ref)
	if err != nil {
		t.Fatalf("marshal ref: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ref: %v", err)
	}
	if decoded["tool_invoke_permissions_inherited"] != false || decoded["is_executable"] != false {
		t.Fatalf("MarshalJSON failed to lock non-inheritance: %s", string(raw))
	}
	if perms, _ := decoded["inherited_tool_invoke_permissions"].([]any); len(perms) != 0 {
		t.Fatalf("MarshalJSON leaked inherited tool perms: %s", string(raw))
	}
}

func TestCAPSTD010_Given2_MissingOrIncompatibleDependencyTransitionsToPartialWithoutSubstitution(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	toolStore := NewInMemoryToolStore()
	seedAvailableToolForSkillTest(t, toolStore, "tenant-a", "env-prod", "tool-existing", "2.0.0")
	// Also seed a disabled tool to prove unavailable state is never substituted.
	seedToolForSkillTest(t, toolStore, "tenant-a", "env-prod", "tool-disabled", "1.0.0", ToolStateDisabled)

	svc := NewSkillService(store, toolStore)
	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	// 1. Missing tool dependency -> Partial without substitution & blocks review-ready/available promotion.
	reqMissing := baseSkillDraftReq("sk-missing-dep")
	reqMissing.ToolDependencies = []SkillToolDependencyRef{
		{ToolID: "tool-does-not-exist", PinnedVersion: "1.0.0", Required: true, Purpose: "missing dep"},
		{ToolID: "tool-existing", PinnedVersion: "1.0.0", Required: true, Purpose: "incompatible version"},
		{ToolID: "tool-disabled", PinnedVersion: "1.0.0", Required: true, Purpose: "disabled tool"},
	}
	reqMissing.SkillDependencies = []SkillDependencyRef{
		{SkillID: "sk-nonexistent", PinnedVersion: "1.0.0", Required: true, Purpose: "missing child skill"},
	}
	sk, errEnv := svc.CreateDraftSkill(ctx, designer, reqMissing)
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}
	val, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, AIEnabled: false,
	})
	if errEnv != nil {
		t.Fatalf("ValidateSkillContract: %v", errEnv)
	}
	if val.Valid || val.ResolvedState != SkillStatePartial || val.Substituted {
		t.Fatalf("expected Valid=false, ResolvedState=partial, Substituted=false; got %+v", val)
	}
	if len(val.MissingDependencies) != 4 {
		t.Fatalf("expected 4 missing/incompatible/unavailable deps, got %+v", val.MissingDependencies)
	}

	// Promotion to review-ready must be blocked with partial validation result.
	if _, blockVal, transErr := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		TargetState: SkillStateReviewReady, Reason: "attempt promote with missing dep",
	}); transErr == nil || transErr.HTTPStatus != 400 || blockVal == nil || blockVal.ResolvedState != SkillStatePartial {
		t.Fatalf("expected blocked transition with partial result, got %v %+v", transErr, blockVal)
	}

	// Explicit transition to partial IS permitted and reflects degraded consumer status without substitution.
	partSk, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		TargetState: SkillStatePartial, Reason: "acknowledge missing deps explicitly",
	})
	if errEnv != nil || partSk.FunctionalState != SkillStatePartial {
		t.Fatalf("transition to partial failed: %v", errEnv)
	}
	ref, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: sk.ID, ConsumerProduct: "command",
	})
	if errEnv != nil || ref.DependencyStatus != "partial" || ref.FunctionalState != SkillStatePartial {
		t.Fatalf("expected partial consumer ref, got %v %+v", errEnv, ref)
	}
}

func TestCAPSTD010_Given3_AIOffDeterministicDiscoveryValidationAndFallbackParity(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	svc := NewSkillService(store, NewInMemoryToolStore())
	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	// AI-powered Skill WITHOUT non-AI fallback must fail deterministic validation (REQ-AI-002 / §25 Given 3).
	badAI := baseSkillDraftReq("sk-ai-no-fallback")
	badAI.Constraints.IsAIPowered = true
	badAI.Constraints.HasNonAIFallback = false
	badAI.Constraints.NonAIFallbackDescription = ""
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badAI); errEnv != nil {
		t.Fatalf("CreateDraftSkill badAI: %v", errEnv)
	}
	badVal, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-ai-no-fallback", AIEnabled: false,
	})
	if errEnv != nil || badVal.Valid || !badVal.DeterministicValidationUsed || badVal.AIUsed || !badVal.CorePathFunctionalWithAIOff {
		t.Fatalf("expected deterministic validation error for missing non-AI fallback: %v %+v", errEnv, badVal)
	}

	// Deterministic non-AI Skill discovers, validates, and projects cleanly with AIEnabled=false.
	goodDet := baseSkillDraftReq("sk-det-only")
	goodDet.Constraints.IsAIPowered = false
	goodDet.Constraints.HasNonAIFallback = true
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, goodDet); errEnv != nil {
		t.Fatalf("CreateDraftSkill goodDet: %v", errEnv)
	}
	list, errEnv := svc.ListSkills(ctx, designer, "tenant-a", "", "corr-ai-off")
	if errEnv != nil || len(list) != 2 {
		t.Fatalf("discovery failed with AI off: %v %d", errEnv, len(list))
	}
	goodVal, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-det-only", AIEnabled: false,
	})
	if errEnv != nil || !goodVal.Valid || goodVal.AIUsed || !goodVal.CorePathFunctionalWithAIOff {
		t.Fatalf("expected valid deterministic skill with AI off: %v %+v", errEnv, goodVal)
	}
}

func TestCAPSTD010_AdversarialBoundaryCycleTenantAntiOracleSecretAndExecutionBlock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	skillPath := filepath.Join(tmp, "skills-adv.json")
	store, err := NewFileSkillStore(skillPath)
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	svc := NewSkillService(store, NewInMemoryToolStore())

	designerA := NewAuthContext("designer-a", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	readerB := NewAuthContext("reader-b", "tenant-b", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	readerStaging := NewAuthContext("reader-stg", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-staging", "env-staging")
	noSkillRead := NewAuthContext("lib-only", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")

	// 1. Anti-Tool / Anti-Workflow / Anti-Agent boundary violations rejected.
	for _, tc := range []struct {
		name     string
		boundary SkillContractBoundary
	}{
		{"wrong-kind-agent", SkillContractBoundary{ObjectKind: "automation-agent"}},
		{"direct-exec", SkillContractBoundary{DirectRuntimeExecution: true}},
		{"workflow-graph", SkillContractBoundary{WorkflowOrchestrationGraph: true}},
		{"agent-loop", SkillContractBoundary{AutonomousAgentLoop: true}},
		{"subagents", SkillContractBoundary{SpawnsSubagents: true}},
		{"inherit-tool-invoke", SkillContractBoundary{InheritsToolInvokePermissions: true}},
	} {
		req := baseSkillDraftReq("sk-bad-" + tc.name)
		req.Boundary = tc.boundary
		if _, bErr := svc.CreateDraftSkill(ctx, designerA, req); bErr == nil || bErr.HTTPStatus != 400 {
			t.Fatalf("boundary case %s should fail 400, got %v", tc.name, bErr)
		}
	}

	// 2. Plaintext secret literal rejected in defaults & purpose.
	secReq := baseSkillDraftReq("sk-secret-leak")
	secReq.InputSchema = []Parameter{{Name: "api_token", Type: "secret_ref", DefaultValue: "super-sensitive-plaintext"}}
	if _, sErr := svc.CreateDraftSkill(ctx, designerA, secReq); sErr == nil || sErr.HTTPStatus != 400 {
		t.Fatalf("expected 400 on secret default, got %v", sErr)
	}
	secPurpose := baseSkillDraftReq("sk-secret-purpose")
	secPurpose.Purpose = "Use bearer xyz123 directly"
	if _, sErr := svc.CreateDraftSkill(ctx, designerA, secPurpose); sErr == nil || sErr.HTTPStatus != 400 {
		t.Fatalf("expected 400 on secret literal in purpose, got %v", sErr)
	}

	// 3. Direct self-cycle rejected on create; transitive A -> B -> A cycle caught by DFS validation!
	selfCycle := baseSkillDraftReq("sk-self")
	selfCycle.SkillDependencies = []SkillDependencyRef{{SkillID: "sk-self", PinnedVersion: "1.0.0", Required: true}}
	if _, cErr := svc.CreateDraftSkill(ctx, designerA, selfCycle); cErr == nil || cErr.HTTPStatus != 400 {
		t.Fatalf("expected 400 on self-cycle, got %v", cErr)
	}
	skA, errEnv := svc.CreateDraftSkill(ctx, designerA, baseSkillDraftReq("sk-cycle-a"))
	if errEnv != nil {
		t.Fatalf("create sk-cycle-a: %v", errEnv)
	}
	reqB := baseSkillDraftReq("sk-cycle-b")
	reqB.SkillDependencies = []SkillDependencyRef{{SkillID: "sk-cycle-a", PinnedVersion: "1.0.0", Required: true}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designerA, reqB); errEnv != nil {
		t.Fatalf("create sk-cycle-b: %v", errEnv)
	}
	if _, errEnv := svc.UpdateDraftSkill(ctx, designerA, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: skA.ID, ExpectedRevision: skA.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: "sk-cycle-b", PinnedVersion: "1.0.0", Required: true}},
		Reason:            "introduce transitive cycle",
	}); errEnv != nil {
		t.Fatalf("update sk-cycle-a for cycle test: %v", errEnv)
	}
	cycleVal, errEnv := svc.ValidateSkillContract(ctx, designerA, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-cycle-a", AIEnabled: false,
	})
	if errEnv != nil || cycleVal.Valid || len(cycleVal.CyclePath) < 3 {
		t.Fatalf("expected transitive cycle detection, got %v %+v", errEnv, cycleVal)
	}

	// 4. Cross-tenant & cross-env anti-oracle 404 + missing permission 403 + cross-tenant mutation 403.
	if _, errEnv := svc.InspectSkill(ctx, readerB, "tenant-b", "sk-cycle-a", "corr-xt"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 anti-oracle across tenants, got %v", errEnv)
	}
	if _, errEnv := svc.InspectSkill(ctx, readerStaging, "tenant-a", "sk-cycle-a", "corr-xe"); errEnv == nil || errEnv.HTTPStatus != 404 {
		t.Fatalf("expected 404 anti-oracle across environments, got %v", errEnv)
	}
	if _, errEnv := svc.InspectSkill(ctx, noSkillRead, "tenant-a", "sk-cycle-a", "corr-np"); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 without perm.studio.skill.read, got %v", errEnv)
	}
	msspAuth := NewAuthContext("mssp-1", "tenant-b", []string{"tenant-b", "tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	if _, errEnv := svc.CreateDraftSkill(ctx, msspAuth, baseSkillDraftReq("sk-mssp-mut")); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 cross-tenant mutation outside active tenant, got %v", errEnv)
	}

	// 5. Permanent REQ-PROD-006 5-verb execution block.
	for _, verbErr := range []error{
		svc.Invoke(ctx, designerA, nil),
		svc.Execute(ctx, designerA, nil),
		svc.Run(ctx, designerA, nil),
		svc.Call(ctx, designerA, nil),
		svc.Trigger(ctx, designerA, nil),
	} {
		if !errors.Is(verbErr, ErrExecutionBlocked) {
			t.Fatalf("expected ErrExecutionBlocked, got %v", verbErr)
		}
	}

	// 6. Corrupt snapshot rejection on FileSkillStore reload (fail-closed).
	corruptPath := filepath.Join(tmp, "corrupt-skills.json")
	if err := os.WriteFile(corruptPath, []byte(`{"schema_version":1,"skills":[{"id":"bad"}],"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSkillStore(corruptPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot on unknown field, got %v", err)
	}
	emptyPath := filepath.Join(tmp, "empty-skills.json")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSkillStore(emptyPath); !errors.Is(err, ErrStudioCorruptSnapshot) {
		t.Fatalf("expected ErrStudioCorruptSnapshot on empty file, got %v", err)
	}
}

func TestCAPSTD010_ConsumerProjectionAndReturnRouteAuthorizer(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	toolStore := NewInMemoryToolStore()
	svc := NewSkillService(store, toolStore)

	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	sk, errEnv := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-consumer-01"))
	if errEnv != nil {
		t.Fatalf("create skill: %v", errEnv)
	}

	// Unsafe return origin rejected fail-closed.
	if _, badRet := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ConsumerProduct: "investigate", ReturnOrigin: "https://evil.invalid/steal",
	}); badRet == nil || badRet.HTTPStatus != 400 {
		t.Fatalf("expected 400 on unsafe return_origin, got %v", badRet)
	}

	// F06: Unwired foreign return_origin fails closed (scrubbed to empty); wired owner-backed authorizer allows authorized foreign route!
	refUnwired, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: sk.ID,
		ConsumerProduct: "command", ConsumerObjectRef: "inc-42", ReturnOrigin: "/command/work-queue",
	})
	if errEnv != nil || refUnwired.ReturnOrigin != "" || refUnwired.ContextEnvelope == nil || refUnwired.ContextEnvelope.ReturnOrigin != "" {
		t.Fatalf("F06 expected unwired foreign return_origin scrubbed fail-closed, got %v %+v", errEnv, refUnwired)
	}
	ownerReg, regErr := contextenvelope.NewRouteRegistry(append(StudioMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/command/work-queue", OwnerModule: "work-queue", Product: "command", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
		contextenvelope.RouteEntry{Path: "/investigate/cases", OwnerModule: "case-search-workbench", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	if regErr != nil {
		t.Fatal(regErr)
	}
	svc.WithConsumerReturnAuthorizerResolver(func(_ context.Context, a AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubForeignOwnerReturnAuth{allowedTenant: a.TenantID, allowedRoot: "command"}, ownerReg
	})
	ref, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: sk.ID,
		ConsumerProduct: "command", ConsumerObjectRef: "inc-42", ReturnOrigin: "/command/work-queue",
	})
	if errEnv != nil || ref.ConsumerProduct != "command" || ref.ReturnOrigin != "/command/work-queue" || ref.ContextEnvelope == nil || ref.AutoUpgraded {
		t.Fatalf("unexpected consumer projection: %v %+v", errEnv, ref)
	}

	// StudioReturnRouteAuthorizer with SkillStore authorizes active Skill and rejects disabled/cross-env Skills!
	authz := NewStudioReturnRouteAuthorizer(designer, nil, toolStore, nil).WithSkillStore(store)
	decOK, err := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ProductRoot: "studio", Collection: "skills", EmbeddedObjectRefs: []string{sk.ID},
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	})
	if err != nil || !decOK.Allowed {
		t.Fatalf("expected authorized /studio/skills/%s return route, got %+v (%v)", sk.ID, decOK, err)
	}
	// Disable skill -> return route fails closed to /studio/skills.
	if _, _, dErr := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: sk.Revision,
		TargetState: SkillStateDisabled, Reason: "disable for return-route test",
	}); dErr != nil {
		t.Fatalf("disable skill: %v", dErr)
	}
	decDisabled, err := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ProductRoot: "studio", Collection: "skills", EmbeddedObjectRefs: []string{sk.ID},
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	})
	if err != nil || decDisabled.Allowed || decDisabled.SafeFallbackRoute != "/studio/skills" {
		t.Fatalf("expected disabled skill return route denied with fallback /studio/skills, got %+v", decDisabled)
	}
	// Also disabled skill consumer projection fails closed with 404.
	if _, projDis := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", SkillID: sk.ID, ConsumerProduct: "investigate",
	}); projDis == nil || projDis.HTTPStatus != 404 {
		t.Fatalf("expected 404 projecting disabled skill, got %v", projDis)
	}

	// Verify StudioMountedRoutes registers /studio/skills cleanly.
	entry, _, found := StudioRouteRegistry().Lookup("/studio/skills/" + sk.ID)
	if !found || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || !strings.EqualFold(entry.Path, "/studio/skills") {
		t.Fatalf("expected /studio/skills mounted in StudioRouteRegistry, got %+v found=%v", entry, found)
	}
}

func TestCAPSTD010_ComprehensiveValidationStoreAndEdgeCaseCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Validate store guards: invalid paths, canceled contexts, invalid records, and corrupt snapshots.
	if _, err := NewFileSkillStore("   "); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on blank store path, got %v", err)
	}
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "edge-skills.json")
	fstore, err := NewFileSkillStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := fstore.Create(canceledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on FileSkillStore.Create, got %v", err)
	}
	if _, err := fstore.Get(canceledCtx, "tenant-a", "sk"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Get, got %v", err)
	}
	if _, err := fstore.GetByVersion(canceledCtx, "tenant-a", "sk", "1.0.0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on GetByVersion, got %v", err)
	}
	if _, err := fstore.List(canceledCtx, "tenant-a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on List, got %v", err)
	}
	if _, err := fstore.ListVersions(canceledCtx, "tenant-a", "sk"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on ListVersions, got %v", err)
	}
	if err := fstore.Update(canceledCtx, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on Update, got %v", err)
	}
	if err := fstore.CreateVersion(canceledCtx, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on CreateVersion, got %v", err)
	}

	var nilStore *FileSkillStore
	if err := nilStore.Create(ctx, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on nil FileSkillStore, got %v", err)
	}
	if _, err := nilStore.Get(ctx, "t", "s"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound on nil Get, got %v", err)
	}
	if _, err := nilStore.GetByVersion(ctx, "t", "s", "1.0.0"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound on nil GetByVersion, got %v", err)
	}
	if _, err := nilStore.List(ctx, "t"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound on nil List, got %v", err)
	}
	if _, err := nilStore.ListVersions(ctx, "t", "s"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound on nil ListVersions, got %v", err)
	}
	if err := nilStore.Update(ctx, nil, 1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on nil Update, got %v", err)
	}
	if err := nilStore.CreateVersion(ctx, nil, 1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on nil CreateVersion, got %v", err)
	}

	// Corrupt snapshot variants on disk.
	corruptCases := []struct {
		name string
		body string
	}{
		{"bad-schema-ver", `{"schema_version":99,"skills":[],"versions":[]}`},
		{"dup-skill", `{"schema_version":1,"skills":[{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1},{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}],"versions":[]}`},
		{"orphan-ver", `{"schema_version":1,"skills":[],"versions":[{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}]}`},
		{"dup-ver", `{"schema_version":1,"skills":[{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}],"versions":[{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1},{"id":"sk-1","tenant_id":"tenant-a","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}]}`},
		{"conflict-ver", `{"schema_version":1,"skills":[{"id":"sk-1","tenant_id":"tenant-a","name":"A","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}],"versions":[{"id":"sk-1","tenant_id":"tenant-a","name":"B","functional_state":"draft","version":{"semver":"1.0.0"},"revision":1}]}`},
		{"bad-state", `{"schema_version":1,"skills":[{"id":"sk-1","tenant_id":"tenant-a","functional_state":"deployed","version":{"semver":"1.0.0"},"revision":1}],"versions":[]}`},
	}
	for _, cc := range corruptCases {
		cp := filepath.Join(tmp, cc.name+".json")
		if err := os.WriteFile(cp, []byte(cc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileSkillStore(cp); !errors.Is(err, ErrStudioCorruptSnapshot) {
			t.Fatalf("corrupt case %s: expected ErrStudioCorruptSnapshot, got %v", cc.name, err)
		}
	}

	// 2. Service validation, full UpdateDraftSkill field coverage, Skill-to-Skill dependencies, and auth error branches.
	toolStore := NewInMemoryToolStore()
	seedAvailableToolForSkillTest(t, toolStore, "tenant-a", "env-prod", "tool-v1", "1.0.0")
	svc := NewSkillService(fstore, toolStore)
	designer := NewAuthContext("designer-1", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	noLib := NewAuthContext("no-lib", "tenant-a", []string{"tenant-a"}, PermStudioSkillRead).WithEnvironment("env-prod", "env-prod")
	noManage := NewAuthContext("no-mgr", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("env-prod", "env-prod")

	if _, errEnv := svc.InspectSkill(ctx, noLib, "tenant-a", "sk-1", ""); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 missing library.read, got %v", errEnv)
	}
	if _, errEnv := svc.CreateDraftSkill(ctx, noManage, baseSkillDraftReq("sk-denied")); errEnv == nil || errEnv.HTTPStatus != 403 {
		t.Fatalf("expected 403 missing skill.manage, got %v", errEnv)
	}

	// Invalid create inputs (bad ID, bad semver, duplicate params, missing param type, bad consumers, bad tool/skill deps).
	badID := baseSkillDraftReq("*")
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badID); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 wildcard skill_id, got %v", errEnv)
	}
	badVer := baseSkillDraftReq("sk-bad-ver")
	badVer.SemVer = "not-semver"
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badVer); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 bad semver, got %v", errEnv)
	}
	dupParam := baseSkillDraftReq("sk-dup-param")
	dupParam.InputSchema = []Parameter{{Name: "x", Type: "string"}, {Name: "x", Type: "string"}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, dupParam); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 duplicate param, got %v", errEnv)
	}
	badParamType := baseSkillDraftReq("sk-bad-ptype")
	badParamType.InputSchema = []Parameter{{Name: "x", Type: ""}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badParamType); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 empty param type, got %v", errEnv)
	}
	badSecretDefault := baseSkillDraftReq("sk-sec-def")
	badSecretDefault.InputSchema = []Parameter{{Name: "note", Type: "string", DefaultValue: "password=leaked"}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badSecretDefault); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 secret literal in default, got %v", errEnv)
	}
	badCons := baseSkillDraftReq("sk-no-cons")
	badCons.IntendedConsumers = nil
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badCons); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 missing consumers, got %v", errEnv)
	}
	badLimits := baseSkillDraftReq("sk-no-limits")
	badLimits.Constraints.PermissionLimits = nil
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badLimits); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 missing permission_limits, got %v", errEnv)
	}
	badToolDep := baseSkillDraftReq("sk-bad-td")
	badToolDep.ToolDependencies = []SkillToolDependencyRef{{ToolID: "tool-v1", PinnedVersion: "latest"}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badToolDep); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 unpinned tool dep version, got %v", errEnv)
	}
	badSkillDep := baseSkillDraftReq("sk-bad-sd")
	badSkillDep.SkillDependencies = []SkillDependencyRef{{SkillID: "sk-other", PinnedVersion: "bad"}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, badSkillDep); errEnv == nil || errEnv.HTTPStatus != 400 {
		t.Fatalf("expected 400 bad skill dep version, got %v", errEnv)
	}

	// Create helper child skill and promote to available; then parent skill referencing child skill + full UpdateDraftSkill.
	child, errEnv := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-child-avail"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	childRR, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: child.ID, ExpectedRevision: child.Revision, TargetState: SkillStateReviewReady, Reason: "review",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	if _, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: child.ID, ExpectedRevision: childRR.Revision, TargetState: SkillStateAvailable, Reason: "avail",
	}); errEnv != nil {
		t.Fatal(errEnv)
	}
	// Create an unavailable (draft) child skill to test unavailable skill dependency branch.
	draftChild, errEnv := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-child-draft"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}

	parent, errEnv := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-parent"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	ownerNew := Owner{OwnerID: "owner-2", OwnerName: "SecOps 2", OwnerType: "team", DisplayName: "SecOps 2"}
	newConstraints := SkillConstraints{
		PermissionLimits:         []string{"perm.studio.skill.read"},
		AILimits:                 []string{"none"},
		IsAIPowered:              false,
		HasNonAIFallback:         true,
		NonAIFallbackDescription: "deterministic",
		ExplicitLimitations:      []string{"std4"},
	}
	newBoundary := SkillContractBoundary{ObjectKind: "skill"}
	parentUpd, errEnv := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef:         "tenant-a",
		SkillID:           parent.ID,
		ExpectedRevision:  parent.Revision,
		Name:              "Parent Updated",
		DisplayName:       "Parent Updated",
		Purpose:           "Updated purpose",
		BehaviorSummary:   "Updated behavior",
		Owner:             &ownerNew,
		IntendedConsumers: []string{"studio-library", "investigate"},
		InputSchema:       []Parameter{{Name: "case_id", Type: "string", Required: true}},
		OutputSchema:      []Parameter{{Name: "notes", Type: "string", Required: true}},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "tool-v1", PinnedVersion: "1.0.0", Required: true}},
		SkillDependencies: []SkillDependencyRef{
			{SkillID: child.ID, PinnedVersion: "1.0.0", Required: true},
			{SkillID: child.ID, PinnedVersion: "9.9.9", Required: true},      // incompatible version
			{SkillID: draftChild.ID, PinnedVersion: "1.0.0", Required: true}, // unavailable draft state
		},
		Preconditions: []string{"verified scope"},
		Constraints:   &newConstraints,
		Boundary:      &newBoundary,
		Reason:        "exercise all update fields",
	})
	if errEnv != nil || parentUpd.Revision != 2 {
		t.Fatalf("full UpdateDraftSkill failed: %v %+v", errEnv, parentUpd)
	}

	// Validate parent: child@1.0.0 resolved, child@9.9.9 incompatible-version, draftChild unavailable!
	valParent, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: parent.ID, Version: "1.0.0", AIEnabled: false,
	})
	if errEnv != nil || valParent.Valid || valParent.ResolvedState != SkillStatePartial || len(valParent.MissingDependencies) != 2 {
		t.Fatalf("expected 2 missing/incompatible/unavailable skill deps, got %v %+v", errEnv, valParent)
	}

	// Unknown owner fails validation structurally.
	unkOwner := baseSkillDraftReq("sk-unk-owner")
	unkOwner.Owner = Owner{}
	if _, errEnv := svc.CreateDraftSkill(ctx, designer, unkOwner); errEnv != nil {
		t.Fatal(errEnv)
	}
	valUnk, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-unk-owner",
	})
	if errEnv != nil || valUnk.Valid {
		t.Fatalf("expected invalid validation when owner is unknown, got %v %+v", errEnv, valUnk)
	}

	// Nil toolStore degrades tool dependency cleanly to missing/partial without panic.
	svcNoTool := NewSkillService(fstore, nil)
	valNoTool, errEnv := svcNoTool.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: parent.ID,
	})
	if errEnv != nil || valNoTool.ResolvedState != SkillStatePartial {
		t.Fatalf("expected partial with nil toolStore, got %v %+v", errEnv, valNoTool)
	}

	// Studio consumer product + unknown consumer product + invalid state filter + bad version inspect.
	if refStudio, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", SkillID: child.ID, Version: "1.0.0", ConsumerProduct: "studio",
	}); errEnv != nil || refStudio.ConsumerProduct != "studio" {
		t.Fatalf("expected studio consumer projection, got %v %+v", errEnv, refStudio)
	}
	if _, badProd := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", SkillID: child.ID, ConsumerProduct: "unknown-prod",
	}); badProd == nil || badProd.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid consumer_product, got %v", badProd)
	}
	if _, badFilter := svc.ListSkills(ctx, designer, "tenant-a", SkillFunctionalState("bogus"), ""); badFilter == nil || badFilter.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid state filter, got %v", badFilter)
	}
	if _, badVerInsp := svc.InspectSkillVersion(ctx, designer, "tenant-a", child.ID, "not-semver", ""); badVerInsp == nil || badVerInsp.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid version inspect, got %v", badVerInsp)
	}
	// Deprecated consumer warning check.
	childLatest, _ := svc.InspectSkill(ctx, designer, "tenant-a", child.ID, "")
	childDep, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: child.ID, ExpectedRevision: childLatest.Revision, TargetState: SkillStateDeprecated, Reason: "deprecate",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	refDep, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", SkillID: childDep.ID, ConsumerProduct: "investigate",
	})
	if errEnv != nil || !strings.Contains(refDep.DeprecationWarning, "deprecated") {
		t.Fatalf("expected deprecation warning in consumer projection, got %v %+v", errEnv, refDep)
	}
}

func TestCAPSTD010_ServiceAndStoreDefensiveBranches(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. InMemorySkillStore direct error & record-validation guards.
	mem := NewInMemorySkillStore()
	if err := validateSkillStoreRecord(nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on nil record")
	}
	if err := validateSkillStoreRecord(&SkillDefinition{TenantID: "*", ID: "sk-1", FunctionalState: SkillStateDraft, Version: VersionInfo{SemVer: "1.0.0"}, Revision: 1}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on wildcard tenant")
	}
	if err := validateSkillStoreRecord(&SkillDefinition{TenantID: "tenant-a", ID: "*", FunctionalState: SkillStateDraft, Version: VersionInfo{SemVer: "1.0.0"}, Revision: 1}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on wildcard id")
	}
	if err := validateSkillStoreRecord(&SkillDefinition{TenantID: "tenant-a", ID: "sk-1", EnvironmentID: "*", FunctionalState: SkillStateDraft, Version: VersionInfo{SemVer: "1.0.0"}, Revision: 1}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on wildcard env")
	}
	if err := validateSkillStoreRecord(&SkillDefinition{TenantID: "tenant-a", ID: "sk-1", FunctionalState: SkillStateDraft, Version: VersionInfo{SemVer: "1.0.0"}, Revision: 0}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on rev 0")
	}
	if err := mem.Create(canceledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled Create")
	}
	if _, err := mem.Get(canceledCtx, "t", "s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled Get")
	}
	if _, err := mem.GetByVersion(canceledCtx, "t", "s", "1.0.0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled GetByVersion")
	}
	if _, err := mem.List(canceledCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled List")
	}
	if _, err := mem.ListVersions(canceledCtx, "t", "s"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ListVersions")
	}
	if _, err := mem.ListVersions(ctx, "t", "missing"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound ListVersions")
	}
	validRec := &SkillDefinition{TenantID: "tenant-a", ID: "sk-mem", FunctionalState: SkillStateDraft, Version: VersionInfo{SemVer: "1.0.0"}, Revision: 1}
	if err := mem.Update(canceledCtx, validRec, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled Update")
	}
	if err := mem.Update(ctx, validRec, 1); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound Update")
	}
	if err := mem.CreateVersion(canceledCtx, validRec, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled CreateVersion")
	}
	if err := mem.CreateVersion(ctx, validRec, 1); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("expected ErrSkillNotFound CreateVersion")
	}
	if err := mem.Create(ctx, validRec); err != nil {
		t.Fatal(err)
	}
	wrongVer := validRec.Clone()
	wrongVer.Version.SemVer = "2.0.0"
	if err := mem.Update(ctx, wrongVer, 1); !errors.Is(err, ErrSkillImmutable) {
		t.Fatalf("expected ErrSkillImmutable changing version via Update, got %v", err)
	}
	if err := mem.Update(ctx, validRec, 99); !errors.Is(err, ErrConcurrencyConflict) {
		t.Fatalf("expected ErrConcurrencyConflict Update")
	}
	if err := mem.CreateVersion(ctx, validRec, 99); !errors.Is(err, ErrConcurrencyConflict) {
		t.Fatalf("expected ErrConcurrencyConflict CreateVersion")
	}
	if err := mem.CreateVersion(ctx, validRec, 1); !errors.Is(err, ErrSkillVersionExists) {
		t.Fatalf("expected ErrSkillVersionExists CreateVersion")
	}

	// 2. Nil store service guards across all methods.
	nilSvc := NewSkillService(nil, nil)
	designer := NewAuthContext("d1", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).WithEnvironment("env-prod", "env-prod")
	if _, e := nilSvc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-1")); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store create")
	}
	if _, e := nilSvc.InspectSkill(ctx, designer, "tenant-a", "sk-1", ""); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store inspect")
	}
	if _, e := nilSvc.InspectSkillVersion(ctx, designer, "tenant-a", "sk-1", "1.0.0", ""); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store inspect version")
	}
	if _, e := nilSvc.ListSkills(ctx, designer, "tenant-a", "", ""); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store list")
	}
	if _, e := nilSvc.ListSkillVersions(ctx, designer, "tenant-a", "sk-1", ""); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store list versions")
	}
	if _, e := nilSvc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{TenantRef: "tenant-a", SkillID: "sk-1", ExpectedRevision: 1, Reason: "r"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store update")
	}
	if _, e := nilSvc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{TenantRef: "tenant-a", SkillID: "sk-1", ExpectedRevision: 1, NewSemVer: "2.0.0", Reason: "r"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store create version")
	}
	if _, e := nilSvc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: "sk-1"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store validate")
	}
	if _, _, e := nilSvc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: "sk-1", ExpectedRevision: 1, TargetState: SkillStateDisabled, Reason: "r"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store transition")
	}
	if _, e := nilSvc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: "sk-1", ConsumerProduct: "investigate"}); e == nil || e.HTTPStatus != 500 {
		t.Fatalf("expected 500 nil store project")
	}

	// 3. Exhaustive UpdateDraftSkill, CreateSkillVersion, TransitionSkillState, Inspect/List/Project invalid-input paths.
	svc := NewSkillService(mem, NewInMemoryToolStore())
	sk, errEnv := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-def"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	otherEnvReader := NewAuthContext("r-stg", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("env-staging", "env-staging")
	if _, e := svc.InspectSkill(ctx, designer, "tenant-a", "bad/id", ""); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid id inspect")
	}
	if _, e := svc.InspectSkillVersion(ctx, otherEnvReader, "tenant-a", sk.ID, "1.0.0", ""); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("expected 404 cross-env inspect version")
	}
	if _, e := svc.ListSkillVersions(ctx, designer, "tenant-a", "bad/id", ""); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid id list versions")
	}
	if _, e := svc.ListSkillVersions(ctx, otherEnvReader, "tenant-a", sk.ID, ""); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("expected 404 cross-env list versions")
	}
	if _, e := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: "bad/id"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid id validate")
	}
	if _, e := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: sk.ID, Version: "not-semver"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid version validate")
	}
	if _, e := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: "bad/id", ConsumerProduct: "investigate"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid id project")
	}
	if _, e := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: sk.ID, ConsumerProduct: "investigate", ConsumerObjectRef: "bad\x00ref"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 control rune consumer ref")
	}
	if _, e := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: sk.ID, Version: "bad", ConsumerProduct: "investigate"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 invalid version project")
	}

	// UpdateDraftSkill validation matrix.
	badUpdates := []UpdateDraftSkillRequest{
		{TenantRef: "tenant-a", SkillID: "bad/id", ExpectedRevision: 1, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Reason: ""},
		{TenantRef: "tenant-a", SkillID: "missing", ExpectedRevision: 1, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Name: "bad\x00name", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, DisplayName: "bad\x00disp", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Purpose: "bearer leaked", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, BehaviorSummary: "password=leaked", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, IntendedConsumers: []string{}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, InputSchema: []Parameter{{Name: ""}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, OutputSchema: []Parameter{{Name: "a", Type: ""}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, ToolDependencies: []SkillToolDependencyRef{{ToolID: "t", PinnedVersion: "latest"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, SkillDependencies: []SkillDependencyRef{{SkillID: "s", PinnedVersion: "bad"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, SkillDependencies: []SkillDependencyRef{{SkillID: sk.ID, PinnedVersion: "1.0.0"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Preconditions: []string{"bad\x00pre"}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Constraints: &SkillConstraints{}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Constraints: &SkillConstraints{PermissionLimits: []string{"p"}, AILimits: []string{"bad\x00"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Constraints: &SkillConstraints{PermissionLimits: []string{"p"}, ExplicitLimitations: []string{"bad\x00"}}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Constraints: &SkillConstraints{PermissionLimits: []string{"p"}, NonAIFallbackDescription: "bad\x00"}, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, Boundary: &SkillContractBoundary{AutonomousAgentLoop: true}, Reason: "r"},
	}
	for i, req := range badUpdates {
		if _, e := svc.UpdateDraftSkill(ctx, designer, req); e == nil {
			t.Fatalf("badUpdate[%d] unexpectedly succeeded", i)
		}
	}

	// CreateSkillVersion and TransitionSkillState validation matrices.
	for i, req := range []CreateSkillVersionRequest{
		{TenantRef: "tenant-a", SkillID: "bad/id", ExpectedRevision: 1, NewSemVer: "2.0.0", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 0, NewSemVer: "2.0.0", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, NewSemVer: "bad", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, NewSemVer: "2.0.0", Reason: ""},
		{TenantRef: "tenant-a", SkillID: "missing", ExpectedRevision: 1, NewSemVer: "2.0.0", Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 99, NewSemVer: "2.0.0", Reason: "r"},
	} {
		if _, e := svc.CreateSkillVersion(ctx, designer, req); e == nil {
			t.Fatalf("badCreateVersion[%d] unexpectedly succeeded", i)
		}
	}
	for i, req := range []TransitionSkillStateRequest{
		{TenantRef: "tenant-a", SkillID: "bad/id", ExpectedRevision: 1, TargetState: SkillStateDisabled, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 0, TargetState: SkillStateDisabled, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, TargetState: SkillFunctionalState("bogus"), Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, TargetState: SkillStateDisabled, Reason: ""},
		{TenantRef: "tenant-a", SkillID: "missing", ExpectedRevision: 1, TargetState: SkillStateDisabled, Reason: "r"},
		{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 99, TargetState: SkillStateDisabled, Reason: "r"},
	} {
		if _, _, e := svc.TransitionSkillState(ctx, designer, req); e == nil {
			t.Fatalf("badTransition[%d] unexpectedly succeeded", i)
		}
	}

	// Supersession error cases (self, missing replacement) + Superseded consumer projection warning.
	skRR, _, _ := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: 1, TargetState: SkillStateReviewReady, Reason: "r"})
	skAv, _, _ := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skRR.Revision, TargetState: SkillStateAvailable, Reason: "r"})
	if _, _, e := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skAv.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: sk.ID, Reason: "self"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 self-supersession, got %v", e)
	}
	if _, _, e := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skAv.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: "sk-missing", Reason: "missing"}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("expected 404 missing superseding skill, got %v", e)
	}
	repl, _ := svc.CreateDraftSkill(ctx, designer, baseSkillDraftReq("sk-def-repl"))
	skSup, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: sk.ID, ExpectedRevision: skAv.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: repl.ID, Reason: "replace"})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	if _, e := svc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{TenantRef: "tenant-a", SkillID: skSup.ID, ExpectedRevision: skSup.Revision, NewSemVer: "2.0.0", Reason: "superseded"}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("expected 400 versioning superseded skill, got %v", e)
	}
	refSup, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: skSup.ID, ConsumerProduct: "command"})
	if errEnv != nil || !strings.Contains(refSup.DeprecationWarning, "superseded") {
		t.Fatalf("expected superseded warning in consumer projection, got %v %+v", errEnv, refSup)
	}
}

func TestCAPSTD010_L2Round1SecurityAndLifecycleRegressions(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	toolStore := NewInMemoryToolStore()
	svc := NewSkillService(store, toolStore)

	designerA := NewAuthContext("designer-a", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	designerMultiEnv := NewAuthContext("designer-multi", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithAuthorizedEnvironments("env-prod", "env-staging")

	// P1-1 Repro A/B/C/D/E/F: return-route authorization, AUDIT-L cross-tenant scrubbing, invalid principal fail-closed, req.EnvironmentID enforcement.
	skProd, errEnv := svc.CreateDraftSkill(ctx, designerA, baseSkillDraftReq("sk-p11-prod"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	skDis, errEnv := svc.CreateDraftSkill(ctx, designerA, baseSkillDraftReq("sk-p11-disabled"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	if _, _, errEnv := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skDis.ID, ExpectedRevision: skDis.Revision, TargetState: SkillStateDisabled, Reason: "disable",
	}); errEnv != nil {
		t.Fatal(errEnv)
	}
	// Repro A: Unauthorized /studio/control-room & disabled /studio/skills/sk-p11-disabled must NOT echo back verbatim!
	refUnauth, errEnv := svc.ProjectSkillForConsumer(ctx, designerA, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skProd.ID,
		ConsumerProduct: "studio", ReturnOrigin: "/studio/control-room",
	})
	if errEnv != nil {
		t.Fatalf("unexpected error on fallback return route: %v", errEnv)
	}
	if refUnauth.ReturnOrigin == "/studio/control-room" || refUnauth.ReturnOrigin != refUnauth.ContextEnvelope.ReturnOrigin {
		t.Fatalf("P1-1 Repro A failed: unauthorized return origin leaked: ref=%q env=%q", refUnauth.ReturnOrigin, refUnauth.ContextEnvelope.ReturnOrigin)
	}
	refDisRet, errEnv := svc.ProjectSkillForConsumer(ctx, designerA, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skProd.ID,
		ConsumerProduct: "studio", ReturnOrigin: "/studio/skills/" + skDis.ID,
	})
	if errEnv != nil {
		t.Fatalf("unexpected error on disabled return route: %v", errEnv)
	}
	if strings.Contains(refDisRet.ReturnOrigin, skDis.ID) || refDisRet.ReturnOrigin != refDisRet.ContextEnvelope.ReturnOrigin {
		t.Fatalf("P1-1 Repro A disabled route leaked: ref=%q env=%q", refDisRet.ReturnOrigin, refDisRet.ContextEnvelope.ReturnOrigin)
	}
	// Repro B: MSSP cross-tenant projection scrubs ReturnOrigin cleanly in BOTH ref and ContextEnvelope.
	designerB := NewAuthContext("designer-b", "tenant-b", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	reqB := baseSkillDraftReq("sk-p11-tenantb")
	reqB.TenantRef = "tenant-b"
	if _, errEnv := svc.CreateDraftSkill(ctx, designerB, reqB); errEnv != nil {
		t.Fatal(errEnv)
	}
	msspA := NewAuthContext("mssp-a", "tenant-a", []string{"tenant-a", "tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	refMSSP, errEnv := svc.ProjectSkillForConsumer(ctx, msspA, SkillConsumerProjectionRequest{
		TenantRef: "tenant-b", EnvironmentID: "env-prod", SkillID: "sk-p11-tenantb",
		ConsumerProduct: "studio", ReturnOrigin: "/studio/skills/" + skProd.ID,
	})
	if errEnv != nil {
		t.Fatalf("MSSP read projection failed: %v", errEnv)
	}
	if refMSSP.ReturnOrigin != "" || refMSSP.ContextEnvelope.ReturnOrigin != "" {
		t.Fatalf("P1-1 Repro B cross-tenant return origin leak: ref=%q env=%q", refMSSP.ReturnOrigin, refMSSP.ContextEnvelope.ReturnOrigin)
	}
	// Repro C: Invalid principal ("*") fails closed with 403.
	badPrincipal := NewAuthContext("*", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("env-prod", "env-prod")
	if _, e := svc.ProjectSkillForConsumer(ctx, badPrincipal, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skProd.ID, ConsumerProduct: "studio",
	}); e == nil || e.HTTPStatus != 403 {
		t.Fatalf("P1-1 Repro C expected 403 for wildcard principal, got %v", e)
	}
	// Repro D: Same-tenant Investigate collection return origin requires owner-backed authorizer (F06) and aligns BOTH ref.ReturnOrigin and ContextEnvelope.ReturnOrigin!
	invOwnerReg, _ := contextenvelope.NewRouteRegistry(append(StudioMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/investigate/cases", OwnerModule: "case-search-workbench", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	svc.WithConsumerReturnAuthorizerResolver(func(_ context.Context, a AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubForeignOwnerReturnAuth{allowedTenant: a.TenantID, allowedRoot: "investigate"}, invOwnerReg
	})
	refInv, errEnv := svc.ProjectSkillForConsumer(ctx, designerA, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skProd.ID,
		ConsumerProduct: "investigate", ReturnOrigin: "/investigate/cases",
	})
	if errEnv != nil || refInv.ReturnOrigin != "/investigate/cases" || refInv.ContextEnvelope.ReturnOrigin != "/investigate/cases" {
		t.Fatalf("P1-1 Repro D split-brain return origin: ref=%q env=%q (%v)", refInv.ReturnOrigin, refInv.ContextEnvelope.ReturnOrigin, errEnv)
	}
	svc.WithConsumerReturnAuthorizerResolver(nil)
	// Repro E: Unauthorized req.EnvironmentID fails closed 403 cross-scope-blocked.
	if _, e := svc.ProjectSkillForConsumer(ctx, designerA, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", SkillID: skProd.ID, ConsumerProduct: "investigate",
	}); e == nil || e.HTTPStatus != 403 || e.Code != ErrorCodeCrossScopeBlocked {
		t.Fatalf("P1-1 Repro E expected 403 cross-scope-blocked, got %v", e)
	}
	// Repro F: Multi-env caller requesting env-staging for an env-prod Skill receives uniform 404 anti-oracle!
	if _, e := svc.ProjectSkillForConsumer(ctx, designerMultiEnv, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", SkillID: skProd.ID, ConsumerProduct: "investigate",
	}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("P1-1 Repro F expected 404 anti-oracle for mismatched env, got %v", e)
	}

	// P1-3: Non-string Parameter.DefaultValue, canonical secret patterns (JWT, cred URL), owner/desc/correlationID rejection.
	nonStrObj := baseSkillDraftReq("sk-p13-obj")
	nonStrObj.InputSchema = []Parameter{{Name: "config", Type: "object", DefaultValue: map[string]any{"auth": "Bearer sk-live-secret123456"}}}
	if _, e := svc.CreateDraftSkill(ctx, designerA, nonStrObj); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for secret inside map DefaultValue, got %v", e)
	}
	nonStrSlice := baseSkillDraftReq("sk-p13-slice")
	nonStrSlice.InputSchema = []Parameter{{Name: "args", Type: "array", DefaultValue: []any{"https://user:pass@internal.example/api"}}}
	if _, e := svc.CreateDraftSkill(ctx, designerA, nonStrSlice); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for cred URL inside slice DefaultValue, got %v", e)
	}
	nonStrSecretRef := baseSkillDraftReq("sk-p13-secref")
	nonStrSecretRef.InputSchema = []Parameter{{Name: "api_token", Type: "secret_ref", DefaultValue: map[string]any{"raw": "plaintext-secret"}}}
	if _, e := svc.CreateDraftSkill(ctx, designerA, nonStrSecretRef); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for non-string default on secret_ref, got %v", e)
	}
	jwtName := baseSkillDraftReq("sk-p13-jwt")
	jwtName.Name = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturevalue12345"
	if _, e := svc.CreateDraftSkill(ctx, designerA, jwtName); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for JWT literal in Name, got %v", e)
	}
	badOwner := baseSkillDraftReq("sk-p13-owner")
	badOwner.Owner = Owner{OwnerID: "owner-1", OwnerName: "token=secretvalue12345", OwnerType: "user"}
	if _, e := svc.CreateDraftSkill(ctx, designerA, badOwner); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for secret in Owner, got %v", e)
	}
	badDesc := baseSkillDraftReq("sk-p13-desc")
	badDesc.InputSchema = []Parameter{{Name: "host", Type: "string", Description: "use password: supersecret"}}
	if _, e := svc.CreateDraftSkill(ctx, designerA, badDesc); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for secret in Parameter.Description, got %v", e)
	}
	badCorr := baseSkillDraftReq("sk-p13-corr")
	badCorr.CorrelationID = "corr\r\ninject"
	if _, e := svc.CreateDraftSkill(ctx, designerA, badCorr); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P1-3 expected 400 for control rune in CorrelationID, got %v", e)
	}

	// P2-1: 3-node supersession cycle & superseded/cross-env replacement rejection.
	promoteAvail := func(id, env string) *SkillDefinition {
		req := baseSkillDraftReq(id)
		req.EnvironmentID = env
		auth := designerMultiEnv
		sk, e := svc.CreateDraftSkill(ctx, auth, req)
		if e != nil {
			t.Fatalf("create %s: %v", id, e)
		}
		rr, _, e := svc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: id, ExpectedRevision: sk.Revision, TargetState: SkillStateReviewReady, Reason: "r"})
		if e != nil {
			t.Fatalf("rr %s: %v", id, e)
		}
		av, _, e := svc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: id, ExpectedRevision: rr.Revision, TargetState: SkillStateAvailable, Reason: "a"})
		if e != nil {
			t.Fatalf("av %s: %v", id, e)
		}
		return av
	}
	s1 := promoteAvail("sk-sup-1", "env-prod")
	s2 := promoteAvail("sk-sup-2", "env-prod")
	s3 := promoteAvail("sk-sup-3", "env-prod")
	sStg := promoteAvail("sk-sup-stg", "env-staging")
	// Cross-env replacement rejected with 404 anti-oracle!
	if _, _, e := svc.TransitionSkillState(ctx, designerMultiEnv, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: s1.ID, ExpectedRevision: s1.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: sStg.ID, Reason: "cross-env",
	}); e == nil || e.HTTPStatus != 404 {
		t.Fatalf("P2-1 expected 404 cross-env supersession, got %v", e)
	}
	// s1 -> s2 -> s3; then s3 -> s1 must be rejected as circular (and superseded replacement rejected)!
	if _, _, e := svc.TransitionSkillState(ctx, designerMultiEnv, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: s1.ID, ExpectedRevision: s1.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: s2.ID, Reason: "1->2",
	}); e != nil {
		t.Fatal(e)
	}
	if _, _, e := svc.TransitionSkillState(ctx, designerMultiEnv, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: s2.ID, ExpectedRevision: s2.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: s3.ID, Reason: "2->3",
	}); e != nil {
		t.Fatal(e)
	}
	if _, _, e := svc.TransitionSkillState(ctx, designerMultiEnv, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: s3.ID, ExpectedRevision: s3.Revision, TargetState: SkillStateSuperseded, SupersededBySkillID: s1.ID, Reason: "3->1 cycle",
	}); e == nil || e.HTTPStatus != 400 {
		t.Fatalf("P2-1 expected 400 rejecting 3-node cycle / superseded replacement, got %v", e)
	}

	// P2-2: review-ready -> draft returns candidate to editable draft; available -> disabled -> draft is blocked (requires CreateSkillVersion).
	cand, errEnv := svc.CreateDraftSkill(ctx, designerA, baseSkillDraftReq("sk-p22-cand"))
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	candRR, _, errEnv := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: cand.Revision, TargetState: SkillStateReviewReady, Reason: "review",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	candBack, _, errEnv := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candRR.Revision, TargetState: SkillStateDraft, Reason: "rework draft",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	candEdited, errEnv := svc.UpdateDraftSkill(ctx, designerA, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candBack.Revision, Purpose: "Reworked cleanly after review", Reason: "edit after rework",
	})
	if errEnv != nil || candEdited.Purpose != "Reworked cleanly after review" {
		t.Fatalf("P2-2 review-ready -> draft must remain editable, got %v", errEnv)
	}
	// Now promote to available (freezes IsImmutable=true) -> disabled -> attempting disabled -> draft MUST fail with immutable-asset-mutation!
	candRR2, _, _ := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candEdited.Revision, TargetState: SkillStateReviewReady, Reason: "r2"})
	candAv, _, _ := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candRR2.Revision, TargetState: SkillStateAvailable, Reason: "av"})
	candDis, _, _ := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candAv.Revision, TargetState: SkillStateDisabled, Reason: "dis"})
	if _, _, immErr := svc.TransitionSkillState(ctx, designerA, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: cand.ID, ExpectedRevision: candDis.Revision, TargetState: SkillStateDraft, Reason: "illegal regression",
	}); immErr == nil || immErr.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("P2-2 expected immutable-asset-mutation on available->disabled->draft, got %v", immErr)
	}

	// P2-3: Multi-env caller cannot satisfy env-prod Skill with an env-staging Tool or Skill dependency!
	seedAvailableToolForSkillTest(t, toolStore, "tenant-a", "env-staging", "tool-stg-only", "1.0.0")
	reqCrossDep := baseSkillDraftReq("sk-p23-prod")
	reqCrossDep.EnvironmentID = "env-prod"
	reqCrossDep.ToolDependencies = []SkillToolDependencyRef{{ToolID: "tool-stg-only", PinnedVersion: "1.0.0", Required: true}}
	reqCrossDep.SkillDependencies = []SkillDependencyRef{{SkillID: sStg.ID, PinnedVersion: "1.0.0", Required: true}}
	if _, errEnv := svc.CreateDraftSkill(ctx, designerMultiEnv, reqCrossDep); errEnv != nil {
		t.Fatal(errEnv)
	}
	valCross, errEnv := svc.ValidateSkillContract(ctx, designerMultiEnv, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: "sk-p23-prod",
	})
	if errEnv != nil || valCross.Valid || valCross.ResolvedState != SkillStatePartial || len(valCross.MissingDependencies) != 2 {
		t.Fatalf("P2-3 expected cross-env deps treated as missing/partial, got %v %+v", errEnv, valCross)
	}

	// P3-4: Verify dependency status reports "cycle-detected" when participating in a cycle.
	cA, _ := svc.CreateDraftSkill(ctx, designerA, baseSkillDraftReq("sk-p34-a"))
	reqCB := baseSkillDraftReq("sk-p34-b")
	reqCB.SkillDependencies = []SkillDependencyRef{{SkillID: cA.ID, PinnedVersion: "1.0.0", Required: true}}
	_, _ = svc.CreateDraftSkill(ctx, designerA, reqCB)
	_, _ = svc.UpdateDraftSkill(ctx, designerA, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: cA.ID, ExpectedRevision: cA.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: "sk-p34-b", PinnedVersion: "1.0.0", Required: true}}, Reason: "cycle",
	})
	valP34, _ := svc.ValidateSkillContract(ctx, designerA, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: cA.ID})
	if valP34.Valid || len(valP34.Dependencies) != 1 || valP34.Dependencies[0].Status != "cycle-detected" {
		t.Fatalf("P3-4 expected cycle-detected dependency status, got %+v", valP34)
	}
}

func TestCAPSTD010_CodexP2VersionedGraphAndSkillReturnContext(t *testing.T) {
	ctx := context.Background()
	store := NewInMemorySkillStore()
	toolStore := NewInMemoryToolStore()
	svc := NewSkillService(store, toolStore)

	designer := NewAuthContext("designer-codex", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	// Codex P2 #1: Acyclic versioned graph A@2.0.0 -> B@1.0.0 -> A@1.0.0 (where A@1.0.0 has no deps) MUST validate cleanly and promote to available!
	reqA := baseSkillDraftReq("skill-ver-a")
	reqA.Purpose = "Regional enrichment for Slovakia and EU hosts" // Also verifies benign "akia" substring is not false-positived!
	skA1, errEnv := svc.CreateDraftSkill(ctx, designer, reqA)
	if errEnv != nil {
		t.Fatalf("create skill-ver-a v1: %v", errEnv)
	}
	skA1RR, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skA1.ID, ExpectedRevision: skA1.Revision, TargetState: SkillStateReviewReady, Reason: "review a1",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	skA1Av, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skA1.ID, ExpectedRevision: skA1RR.Revision, TargetState: SkillStateAvailable, Reason: "avail a1",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}

	reqB := baseSkillDraftReq("skill-ver-b")
	reqB.SkillDependencies = []SkillDependencyRef{{SkillID: skA1.ID, PinnedVersion: "1.0.0", Required: true}}
	skB1, errEnv := svc.CreateDraftSkill(ctx, designer, reqB)
	if errEnv != nil {
		t.Fatalf("create skill-ver-b v1: %v", errEnv)
	}
	skB1RR, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skB1.ID, ExpectedRevision: skB1.Revision, TargetState: SkillStateReviewReady, Reason: "review b1",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	if _, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skB1.ID, ExpectedRevision: skB1RR.Revision, TargetState: SkillStateAvailable, Reason: "avail b1",
	}); errEnv != nil {
		t.Fatal(errEnv)
	}

	// Create A@2.0.0 depending on B@1.0.0 (which depends on A@1.0.0) -> strictly acyclic!
	skA2, errEnv := svc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{
		TenantRef: "tenant-a", SkillID: skA1.ID, ExpectedRevision: skA1Av.Revision, NewSemVer: "2.0.0", Reason: "v2",
	})
	if errEnv != nil {
		t.Fatal(errEnv)
	}
	skA2Upd, errEnv := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: skA2.ID, ExpectedRevision: skA2.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: skB1.ID, PinnedVersion: "1.0.0", Required: true}},
		Reason:            "depend on B@1.0.0 which pins A@1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("update A@2.0.0 failed: %v", errEnv)
	}
	valA2, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{
		TenantRef: "tenant-a", SkillID: skA2Upd.ID, Version: "2.0.0",
	})
	if errEnv != nil || !valA2.Valid || len(valA2.CyclePath) != 0 {
		t.Fatalf("Codex P2 #1 failed: A@2.0.0 -> B@1.0.0 -> A@1.0.0 must be acyclic and valid, got %v %+v", errEnv, valA2)
	}
	skA2RR, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skA2Upd.ID, ExpectedRevision: skA2Upd.Revision, TargetState: SkillStateReviewReady, Reason: "review a2",
	})
	if errEnv != nil {
		t.Fatalf("promote A@2.0.0 to review-ready failed: %v", errEnv)
	}
	if _, _, errEnv := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skA2Upd.ID, ExpectedRevision: skA2RR.Revision, TargetState: SkillStateAvailable, Reason: "avail a2",
	}); errEnv != nil {
		t.Fatalf("promote A@2.0.0 to available failed: %v", errEnv)
	}

	// Codex P2 #2: Thread SkillStore through ProjectStudioContext, ProjectStudioCrossProductContext, and EvaluateStudioReturn!
	ref, errEnv := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: skA1.ID,
		ConsumerProduct: "studio", ReturnOrigin: "/studio/skills/" + skB1.ID,
	})
	if errEnv != nil || ref.ReturnOrigin != "/studio/skills/"+skB1.ID || ref.ContextEnvelope == nil {
		t.Fatalf("ProjectSkillForConsumer failed: %v %+v", errEnv, ref)
	}
	evalOK := EvaluateStudioReturn(ctx, designer, nil, toolStore, nil, *ref.ContextEnvelope, store)
	if !evalOK.Allowed || evalOK.ReturnOrigin != "/studio/skills/"+skB1.ID {
		t.Fatalf("Codex P2 #2 failed: EvaluateStudioReturn with SkillStore rejected valid skill route: %+v", evalOK)
	}

	projCtx := ProjectStudioContext(ctx, designer, nil, toolStore, nil, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/studio/skills/" + skB1.ID,
	}, store)
	if !projCtx.ProtectedRefsVisible || projCtx.ReturnOrigin != "/studio/skills/"+skB1.ID {
		t.Fatalf("ProjectStudioContext with SkillStore rejected valid skill route: %+v", projCtx)
	}

	destAuth := NewStudioReturnRouteAuthorizer(designer, nil, toolStore, nil).WithSkillStore(store)
	crossProj := ProjectStudioCrossProductContext(ctx, designer, nil, toolStore, nil, destAuth, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Studio",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "env-prod", EnvironmentTenantRef: "tenant-a",
		ReturnOrigin: "/studio/skills/" + skB1.ID,
	}, store)
	if !crossProj.ProtectedRefsVisible || crossProj.ReturnOrigin != "/studio/skills/"+skB1.ID {
		t.Fatalf("ProjectStudioCrossProductContext with SkillStore rejected valid skill route: %+v", crossProj)
	}

	// Negative check: revoking perm.studio.skill.read immediately fails closed on EvaluateStudioReturn!
	noSkillRead := NewAuthContext("designer-codex", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	evalRevoked := EvaluateStudioReturn(ctx, noSkillRead, nil, toolStore, nil, *ref.ContextEnvelope, store)
	if evalRevoked.Allowed || evalRevoked.ReturnOrigin == "/studio/skills/"+skB1.ID {
		t.Fatalf("EvaluateStudioReturn must fail closed after skill.read revocation: %+v", evalRevoked)
	}
}
