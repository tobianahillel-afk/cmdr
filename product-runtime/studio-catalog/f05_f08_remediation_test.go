package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

type stubForeignOwnerReturnAuth struct {
	allowedTenant string
	allowedRoot   string
	deny          bool
}

func (s *stubForeignOwnerReturnAuth) AuthorizeReturnRoute(_ context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if s.deny || req.TenantRef != s.allowedTenant || req.ProductRoot != s.allowedRoot {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
}

// TestF05_RecursiveVersionedSkillDependencyGraph verifies complete transitive id@version validation:
// simple, chain, diamond (both optional-first -> required-second and required-first), multi-deps,
// optional vs required, deep cycles, versioned acyclic historical graphs, live revocation,
// transitive deprecated warnings, transitive superseded gaps, and AI-off fallback enforcement.
func TestF05_RecursiveVersionedSkillDependencyGraph(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	skillStore, err := NewFileSkillStore(filepath.Join(tmp, "f05-skills.json"))
	if err != nil {
		t.Fatal(err)
	}
	toolStore := NewInMemoryToolStore()
	svc := NewSkillService(skillStore, toolStore)

	designer := NewAuthContext("f05-designer", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")

	putTool := func(id, ver string, state ToolFunctionalState) {
		t.Helper()
		tl := &ToolDefinition{
			ID: id, TenantID: "tenant-a", EnvironmentID: "env-prod",
			Name: id, DisplayName: id, Purpose: "tool " + id,
			Owner:           Owner{OwnerID: "owner-1", OwnerName: "SecOps", OwnerType: "team"},
			Version:         VersionInfo{SemVer: ver, VersionID: id + "@" + ver, IsImmutable: true},
			FunctionalState: state,
			ExecutionNature: ExecutionNatureDeterministic,
		}
		toolStore.mu.Lock()
		toolStore.tools[toolStoreKey{tenantID: "tenant-a", toolID: id}] = tl.Clone()
		toolStore.versions[toolVersionKey{tenantID: "tenant-a", toolID: id, version: ver}] = tl.Clone()
		toolStore.mu.Unlock()
	}

	makeAvailSkill := func(id, ver string, toolDeps []SkillToolDependencyRef, skillDeps []SkillDependencyRef, aiOnly bool) *SkillDefinition {
		t.Helper()
		req := baseSkillDraftReq(id)
		req.SemVer = ver
		req.ToolDependencies = toolDeps
		req.SkillDependencies = skillDeps
		if aiOnly {
			req.Constraints.IsAIPowered = true
			req.Constraints.HasNonAIFallback = false
			req.Constraints.NonAIFallbackDescription = ""
		}
		sk, errEnv := svc.CreateDraftSkill(ctx, designer, req)
		if errEnv != nil {
			t.Fatalf("create %s: %v", id, errEnv)
		}
		if aiOnly {
			// Persist directly as available to test transitive AI-only detection when validating a parent!
			prevRev := sk.Revision
			sk.FunctionalState = SkillStateAvailable
			sk.Version.IsImmutable = true
			sk.Revision++
			if err := skillStore.Update(ctx, sk, prevRev); err != nil {
				t.Fatal(err)
			}
			return sk
		}
		r1, _, e1 := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
			TenantRef: "tenant-a", SkillID: id, ExpectedRevision: sk.Revision, TargetState: SkillStateReviewReady, Reason: "review",
		})
		if e1 != nil {
			t.Fatalf("review-ready %s: %v", id, e1)
		}
		r2, _, e2 := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
			TenantRef: "tenant-a", SkillID: id, ExpectedRevision: r1.Revision, TargetState: SkillStateAvailable, Reason: "available",
		})
		if e2 != nil {
			t.Fatalf("available %s: %v", id, e2)
		}
		return r2
	}

	// 1. Deep chain: A -> B -> C -> tool-leaf@1.0.0 (all available) -> VALID!
	putTool("tool-leaf", "1.0.0", ToolStateAvailableReference)
	skC := makeAvailSkill("sk-chain-c", "1.0.0", []SkillToolDependencyRef{{ToolID: "tool-leaf", PinnedVersion: "1.0.0", Required: true}}, nil, false)
	_ = makeAvailSkill("sk-chain-b", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-chain-c", PinnedVersion: "1.0.0", Required: true}}, false)
	skA := makeAvailSkill("sk-chain-a", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-chain-b", PinnedVersion: "1.0.0", Required: true}}, false)

	vOK, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID, AIEnabled: false})
	if errEnv != nil || !vOK.Valid || vOK.ResolvedState != SkillStateAvailable || vOK.Substituted {
		t.Fatalf("deep chain should validate clean: %v %+v", errEnv, vOK)
	}
	foundTransitiveTool := false
	for _, d := range vOK.Dependencies {
		if d.Kind == "tool" && d.RefID == "tool-leaf" && d.Transitive && d.Depth == 3 && d.EffectiveRequired && d.Status == "resolved" {
			foundTransitiveTool = true
		}
	}
	if !foundTransitiveTool {
		t.Fatalf("expected transitive tool-leaf at depth=3 in dependencies: %+v", vOK.Dependencies)
	}

	// 2. Live revocation of transitive Tool (tool-leaf -> disabled) while B & C remain "available"!
	// Must propagate to A -> ResolvedState=partial, Valid=false, Substituted=false, MissingDependencies=[tool:tool-leaf@1.0.0]!
	putTool("tool-leaf", "1.0.0", ToolStateDisabled)
	vRevTool, errEnv := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID, AIEnabled: false})
	if errEnv != nil || vRevTool.Valid || vRevTool.ResolvedState != SkillStatePartial || vRevTool.Substituted || len(vRevTool.MissingDependencies) != 1 || vRevTool.MissingDependencies[0] != "tool:tool-leaf@1.0.0" {
		t.Fatalf("F05 transitive tool revocation failed: %v %+v", errEnv, vRevTool)
	}
	// Consumer projection must also surface DependencyStatus="partial" live!
	refPart, pErr := svc.ProjectSkillForConsumer(ctx, designer, SkillConsumerProjectionRequest{TenantRef: "tenant-a", SkillID: skA.ID, ConsumerProduct: "studio"})
	if pErr != nil || refPart.DependencyStatus != "partial" {
		t.Fatalf("F05 consumer projection expected partial on transitive tool revocation: %v %+v", pErr, refPart)
	}
	// Transitive deprecated Tool -> warning without silent upgrade (stays valid!).
	putTool("tool-leaf", "1.0.0", ToolStateDeprecated)
	vDepTool, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID, AIEnabled: false})
	if !vDepTool.Valid || vDepTool.Substituted {
		t.Fatalf("transitive deprecated tool should keep Valid=true with warning, got %+v", vDepTool)
	}
	hasDepWarn := false
	for _, iss := range vDepTool.Issues {
		if iss.Code == "deprecated-dependency" && iss.Severity == "warning" {
			hasDepWarn = true
		}
	}
	if !hasDepWarn {
		t.Fatalf("expected deprecated-dependency warning on transitive tool: %+v", vDepTool.Issues)
	}
	// Transitive superseded Tool -> required gap -> partial without silent upgrade!
	putTool("tool-leaf", "1.0.0", ToolStateSuperseded)
	vSupTool, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID, AIEnabled: false})
	if vSupTool.Valid || vSupTool.ResolvedState != SkillStatePartial || vSupTool.Substituted {
		t.Fatalf("transitive superseded required tool must force partial without substitution: %+v", vSupTool)
	}
	putTool("tool-leaf", "1.0.0", ToolStateAvailableReference)

	// 3. Live transitive Skill deprecation (warning, continues recursion) vs supersession (partial) vs revocation (disabled -> partial)!
	skCDep, _, dErr := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skC.ID, ExpectedRevision: skC.Revision, TargetState: SkillStateDeprecated, Reason: "deprecate C",
	})
	if dErr != nil {
		t.Fatal(dErr)
	}
	vDepC, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID})
	if !vDepC.Valid {
		t.Fatalf("deprecated transitive skill with available tool should remain valid with warning: %+v", vDepC)
	}
	// Even under deprecated C, disabling tool-leaf MUST still propagate to A (proves recursion continues through deprecated)!
	putTool("tool-leaf", "1.0.0", ToolStateDisabled)
	vDepCRevTool, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID})
	if vDepCRevTool.Valid || vDepCRevTool.ResolvedState != SkillStatePartial {
		t.Fatalf("deprecated transitive skill must still recurse into tool-leaf: %+v", vDepCRevTool)
	}
	putTool("tool-leaf", "1.0.0", ToolStateAvailableReference)

	// Supersede C by sk-chain-c-new -> A resolves to partial without silent upgrade!
	skCNew := makeAvailSkill("sk-chain-c-new", "1.0.0", nil, nil, false)
	if _, _, sErr := svc.TransitionSkillState(ctx, designer, TransitionSkillStateRequest{
		TenantRef: "tenant-a", SkillID: skCDep.ID, ExpectedRevision: skCDep.Revision,
		TargetState: SkillStateSuperseded, SupersededBySkillID: skCNew.ID, Reason: "superseded",
	}); sErr != nil {
		t.Fatal(sErr)
	}
	vSupC, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skA.ID})
	if vSupC.Valid || vSupC.ResolvedState != SkillStatePartial || vSupC.Substituted {
		t.Fatalf("superseded transitive skill C must force A partial without substitution: %+v", vSupC)
	}

	// 4. Diamond graph with OPTIONAL-first branch -> REQUIRED-second branch to shared failing node D!
	// A -(opt)-> B -(req)-> D(tool-diamond-bad missing)
	// A -(req)-> C -(req)-> D(tool-diamond-bad missing)
	putTool("tool-diamond-bad", "1.0.0", ToolStateAvailableReference)
	_ = makeAvailSkill("sk-dia-d", "1.0.0", []SkillToolDependencyRef{{ToolID: "tool-diamond-bad", PinnedVersion: "1.0.0", Required: true}}, nil, false)
	_ = makeAvailSkill("sk-dia-b", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-dia-d", PinnedVersion: "1.0.0", Required: true}}, false)
	_ = makeAvailSkill("sk-dia-c", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-dia-d", PinnedVersion: "1.0.0", Required: true}}, false)
	skDiaA := makeAvailSkill("sk-dia-a", "1.0.0", nil, []SkillDependencyRef{
		{SkillID: "sk-dia-b", PinnedVersion: "1.0.0", Required: false}, // optional FIRST!
		{SkillID: "sk-dia-c", PinnedVersion: "1.0.0", Required: true},  // required SECOND!
	}, false)
	putTool("tool-diamond-bad", "1.0.0", ToolStateDisabled)
	vDia, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skDiaA.ID})
	if vDia.Valid || vDia.ResolvedState != SkillStatePartial || len(vDia.MissingDependencies) != 1 || vDia.MissingDependencies[0] != "tool:tool-diamond-bad@1.0.0" {
		t.Fatalf("F05 diamond optional-first -> required-second upgrade failed: %+v", vDia)
	}
	// Optional-only missing transitive dep stays Valid=true with warning!
	skOptOnly := makeAvailSkill("sk-opt-only", "1.0.0", nil, []SkillDependencyRef{
		{SkillID: "sk-dia-b", PinnedVersion: "1.0.0", Required: false},
	}, false)
	vOpt, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skOptOnly.ID})
	if !vOpt.Valid || len(vOpt.MissingDependencies) != 0 {
		t.Fatalf("optional-only transitive gap must keep Valid=true: %+v", vOpt)
	}

	// 5. Versioned acyclic historical graph A@2.0.0 -> B@1.0.0 -> A@1.0.0 (VALID!) vs deep cycle X -> Y -> Z -> Y (INVALID cycle-detected!).
	skHistA1 := makeAvailSkill("sk-hist-a", "1.0.0", nil, nil, false)
	_ = makeAvailSkill("sk-hist-b", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-hist-a", PinnedVersion: "1.0.0", Required: true}}, false)
	skHistA2, v2Err := svc.CreateSkillVersion(ctx, designer, CreateSkillVersionRequest{
		TenantRef: "tenant-a", SkillID: skHistA1.ID, ExpectedRevision: skHistA1.Revision, NewSemVer: "2.0.0", Reason: "v2",
	})
	if v2Err != nil {
		t.Fatal(v2Err)
	}
	if _, uErr := svc.UpdateDraftSkill(ctx, designer, UpdateDraftSkillRequest{
		TenantRef: "tenant-a", SkillID: skHistA2.ID, ExpectedRevision: skHistA2.Revision,
		SkillDependencies: []SkillDependencyRef{{SkillID: "sk-hist-b", PinnedVersion: "1.0.0", Required: true}}, Reason: "dep on B@1",
	}); uErr != nil {
		t.Fatal(uErr)
	}
	vAcyc, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skHistA2.ID, Version: "2.0.0"})
	if !vAcyc.Valid || len(vAcyc.CyclePath) != 0 {
		t.Fatalf("versioned acyclic A@2->B@1->A@1 must be valid: %+v", vAcyc)
	}

	// Deep cycle at depth >= 2: X@1 -> Y@1 -> Z@1 -> Y@1.
	skZ := makeAvailSkill("sk-cyc-z", "1.0.0", nil, nil, false)
	skY := makeAvailSkill("sk-cyc-y", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-cyc-z", PinnedVersion: "1.0.0", Required: true}}, false)
	skX := makeAvailSkill("sk-cyc-x", "1.0.0", nil, []SkillDependencyRef{{SkillID: "sk-cyc-y", PinnedVersion: "1.0.0", Required: true}}, false)
	// Inject back-edge Z@1 -> Y@1 in store to test deep cycle detection.
	skZMut := skZ.Clone()
	prevZRev := skZMut.Revision
	skZMut.SkillDependencies = []SkillDependencyRef{{SkillID: skY.ID, PinnedVersion: "1.0.0", Required: true}}
	skZMut.Revision++
	if err := skillStore.Update(ctx, skZMut, prevZRev); err != nil {
		t.Fatal(err)
	}
	vCyc, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skX.ID})
	if vCyc.Valid || len(vCyc.CyclePath) < 3 || vCyc.CyclePath[0] != "sk-cyc-y@1.0.0" || vCyc.CyclePath[len(vCyc.CyclePath)-1] != "sk-cyc-y@1.0.0" {
		t.Fatalf("deep cycle X->Y->Z->Y not caught accurately: %+v", vCyc)
	}

	// 6. Transitive AI-only Skill without non-AI fallback: AIEnabled=false -> partial (CorePathFunctionalWithAIOff stays true since deterministic validation stays functional); AIEnabled=true -> warning!
	_ = makeAvailSkill("sk-ai-only-child", "1.0.0", nil, nil, true)
	reqParentAI := baseSkillDraftReq("sk-ai-parent")
	reqParentAI.SkillDependencies = []SkillDependencyRef{{SkillID: "sk-ai-only-child", PinnedVersion: "1.0.0", Required: true}}
	skAIParent, eAI := svc.CreateDraftSkill(ctx, designer, reqParentAI)
	if eAI != nil {
		t.Fatal(eAI)
	}
	vAIOff, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skAIParent.ID, AIEnabled: false})
	if vAIOff.Valid || vAIOff.ResolvedState != SkillStatePartial || !vAIOff.DeterministicValidationUsed || vAIOff.AIUsed {
		t.Fatalf("transitive AI-only child with AIEnabled=false must fail as partial: %+v", vAIOff)
	}
	vAIOn, _ := svc.ValidateSkillContract(ctx, designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skAIParent.ID, AIEnabled: true})
	hasAIWarn := false
	for _, iss := range vAIOn.Issues {
		if iss.Code == "missing-non-ai-fallback" && iss.Severity == "warning" {
			hasAIWarn = true
		}
	}
	if !vAIOn.Valid || !hasAIWarn {
		t.Fatalf("transitive AI-only child with AIEnabled=true should warn on missing-non-ai-fallback: %+v", vAIOn)
	}
}

// TestF06_F07_F08_StudioSkillReturnAuthCompleteUIAndNoSyntheticUIState verifies:
//   - F06: server-authorized ?return= / _return on Studio HTTP + catalog/calls store wiring in SkillService
//   - F07: complete STD-SKL-001 HTML contract readouts, 8-section Inspector, permission-gated forms,
//     valid-next-state <select>, structured slot creation/update, masked secret defaults, no STD-4/Workflow/Agent
//   - F08: 400 Bad Request on ?ui_state= across all Studio GET routes & 0 ui_state entries in StudioRouteRegistry
func TestF06_F07_F08_StudioSkillReturnAuthCompleteUIAndNoSyntheticUIState(t *testing.T) {
	env := newTestStudioHTTPStack(t)
	now := *env.now

	// F08: StudioRouteRegistry must NOT register ui_state anywhere!
	for _, entry := range StudioMountedRoutes() {
		for _, qp := range entry.AllowedQueryParams {
			if qp == "ui_state" {
				t.Fatalf("F08 violation: StudioMountedRoutes(%s) still registers ui_state", entry.Path)
			}
		}
	}

	// Register Designer (with PermStudioSkillManage) and ReadOnly viewer (without PermStudioSkillManage or ControlRoomRead).
	designer := NewAuthContext("f07-designer", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioSkillManage, PermStudioControlRoomRead).
		WithEnvironment("env-prod", "env-prod")
	viewer := NewAuthContext("f07-viewer", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("env-prod", "env-prod")
	tokDes, tokView := "tok-f07-designer", "tok-f07-viewer"
	if err := env.sessions.RegisterSession(tokDes, designer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := env.sessions.RegisterSession(tokView, viewer, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	csrfDes := fetchStudioCSRF(t, env.handler, tokDes)

	// F08: Every Studio GET route rejects ?ui_state= with 400 Bad Request!
	for _, r := range []string{
		"/studio/library?ui_state=empty",
		"/studio/tools?ui_state=stale",
		"/studio/skills?ui_state=loading",
		"/studio/tool-calls?ui_state=offline",
		"/studio/control-room?ui_state=error",
	} {
		rr := doStudioReq(t, env.handler, http.MethodGet, r, tokDes, "", nil, nil)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("F08 %s expected 400, got %d", r, rr.Code)
		}
	}

	// F07: Viewer without PermStudioSkillManage must NOT see Create Draft Skill form on /studio/skills.
	rrListView := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills", tokView, "", nil, nil)
	if rrListView.Code != http.StatusOK || strings.Contains(rrListView.Body.String(), `action="/studio/skills/create"`) ||
		!strings.Contains(rrListView.Body.String(), `data-permission-gate="perm.studio.skill.manage"`) ||
		!strings.Contains(rrListView.Body.String(), `<select name="state">`) {
		t.Fatalf("F07 viewer /studio/skills permission gating failed: %d %s", rrListView.Code, rrListView.Body.String())
	}

	// F06: Viewer without PermStudioControlRoomRead must have ?return=/studio/control-room scrubbed fail-closed!
	rrCtrlScrub := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?return=/studio/control-room", tokView, "", nil, nil)
	if rrCtrlScrub.Code != http.StatusOK || strings.Contains(rrCtrlScrub.Body.String(), `data-return-origin="true"`) {
		t.Fatalf("F06 unauthorized ?return=/studio/control-room leaked to viewer: %s", rrCtrlScrub.Body.String())
	}

	// F07: Create a rich Skill via HTML PRG form with structured slots (input_0_*, output_0_*, tool_dep_0_*, ai_limits, explicit_limitations)!
	createVals := url.Values{
		"_csrf": {csrfDes}, "_ui_flow": {"prg"}, "_return": {"/studio/library"},
		"id": {"sk-f07-rich"}, "name": {"rich-skill"}, "display_name": {"Rich Skill Contract"},
		"semver": {"1.0.0"}, "purpose": {"Complete CAP-STD-010 UI coverage"},
		"behavior_summary": {"Deterministic enrichment contract"},
		"owner_id":         {"team-sec"}, "owner_name": {"SecOps Team"}, "owner_type": {"team"},
		"intended_consumers": {"studio-library,investigate"}, "preconditions": {"case-opened,tenant-verified"},
		"permission_limits": {"perm.studio.skill.read"}, "ai_limits": {"no-autonomous-write"},
		"explicit_limitations": {"read-only-advisory"},
		"is_ai_powered":        {"true"}, "has_non_ai_fallback": {"true"},
		"non_ai_fallback_description": {"Deterministic rule table fallback"},
		"input_0_name":                {"api_token"}, "input_0_type": {"secret_ref"}, "input_0_required": {"true"}, "input_0_description": {"Vault ref"},
		"output_0_name": {"verdict"}, "output_0_type": {"string"}, "output_0_required": {"true"}, "output_0_description": {"Normalized output"},
		"tool_dep_0_tool_id": {"tool-missing-f07"}, "tool_dep_0_pinned_version": {"1.0.0"}, "tool_dep_0_required": {"true"}, "tool_dep_0_purpose": {"Enrichment"},
		"reason": {"create full contract via HTML form"},
	}
	rrCreate := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tokDes,
		"application/x-www-form-urlencoded", []byte(createVals.Encode()), map[string]string{
			"Accept": "text/html", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
		})
	if rrCreate.Code != http.StatusSeeOther || !strings.HasPrefix(rrCreate.Header().Get("Location"), "/studio/skills/sk-f07-rich?") {
		t.Fatalf("F07 rich HTML form create failed: %d loc=%q body=%s", rrCreate.Code, rrCreate.Header().Get("Location"), rrCreate.Body.String())
	}

	// Inspect STD-SKL-001 detail HTML as Designer: verify ALL contract fields, 8 Inspector sections, valid-next-state <select>, and zero STD-4/Workflow/Agent!
	rrDetailDes := doStudioReq(t, env.handler, http.MethodGet, rrCreate.Header().Get("Location"), tokDes, "", nil, map[string]string{"Accept": "text/html"})
	bodyDes := rrDetailDes.Body.String()
	for _, want := range []string{
		`data-component="inspector"`,
		`data-inspector-section="header"`,
		`data-inspector-section="overview"`,
		`data-inspector-section="why"`,
		`data-inspector-section="relations"`,
		`data-inspector-section="evidence"`,
		`data-inspector-section="actions"`,
		`data-inspector-section="activity"`,
		`data-inspector-section="trace"`,
		`api_token`, `verdict`, `tool-missing-f07@1.0.0`,
		`Deterministic rule table fallback`, `no-autonomous-write`, `read-only-advisory`, `case-opened`,
		`data-missing-dependencies="true"`,
		`<select name="target_state" required>`,
		`<option value="review-ready">`,
		`<option value="partial">`,
		`<option value="disabled">`,
		`data-form="skill-update"`,
		`data-form="skill-version"`,
		`data-form="skill-lifecycle"`,
		`data-deployment-deferred="STD-4"`,
	} {
		if !strings.Contains(bodyDes, want) {
			t.Fatalf("F07 designer STD-SKL-001 missing %q", want)
		}
	}
	// Draft skill must NOT offer invalid transitions like "available" or "superseded" in <select name="target_state">!
	if strings.Contains(bodyDes, `<option value="available">`) || strings.Contains(bodyDes, `<option value="superseded">`) {
		t.Fatalf("F07 draft skill offered invalid lifecycle transitions in target_state select")
	}

	// Inspect STD-SKL-001 as read-only Viewer: Class 2 forms MUST be hidden, Class 1 Validate & Consumer-Ref visible!
	rrDetailView := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/sk-f07-rich", tokView, "", nil, map[string]string{"Accept": "text/html"})
	bodyView := rrDetailView.Body.String()
	if strings.Contains(bodyView, `data-form="skill-update"`) || strings.Contains(bodyView, `data-form="skill-version"`) || strings.Contains(bodyView, `data-form="skill-lifecycle"`) {
		t.Fatalf("F07 read-only viewer must not see Class 2 skill manage forms")
	}
	if !strings.Contains(bodyView, `data-form="skill-validate"`) || !strings.Contains(bodyView, `data-permission-gate="perm.studio.skill.manage"`) {
		t.Fatalf("F07 read-only viewer missing Class 1 validate form or permission gate disclosure")
	}

	// Update via flat HTML form fields (owner, ai_limits, explicit_limitations, output_0_*).
	updVals := url.Values{
		"_csrf": {csrfDes}, "_ui_flow": {"prg"},
		"skill_id": {"sk-f07-rich"}, "expected_revision": {"1"},
		"owner_id": {"team-sec-2"}, "owner_name": {"SecOps 2"}, "owner_type": {"team"},
		"ai_limits": {"strict-bounded"}, "explicit_limitations": {"no-exec"},
		"non_ai_fallback_description": {"Updated deterministic fallback"},
		"reason":                      {"update flat form fields"},
	}
	rrUpd := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/update", tokDes,
		"application/x-www-form-urlencoded", []byte(updVals.Encode()), map[string]string{
			"Accept": "text/html", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
		})
	if rrUpd.Code != http.StatusSeeOther || !strings.Contains(rrUpd.Header().Get("Location"), "notice=skill-updated") {
		t.Fatalf("F07 flat form update failed: %d loc=%q body=%s", rrUpd.Code, rrUpd.Header().Get("Location"), rrUpd.Body.String())
	}

	// F06: Wire ReturnRouteAuthorizerResolver on StudioHTTPHandler -> authorized foreign ?return=/command/work-queue and /cmdr pass, denied foreign fails closed!
	foreignReg, _ := contextenvelope.NewRouteRegistry(append(StudioMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/command/work-queue", OwnerModule: "work-queue", Product: "command", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	sh := env.handler.(*studioHTTPHandler)
	sh.cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, a AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubForeignOwnerReturnAuth{allowedTenant: a.TenantID, allowedRoot: "command"}, foreignReg
	}
	rrCmdOK := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?return=/command/work-queue", tokDes, "", nil, nil)
	if rrCmdOK.Code != http.StatusOK || !strings.Contains(rrCmdOK.Body.String(), `href="/command/work-queue"`) {
		t.Fatalf("F06 wired owner-authorized ?return=/command/work-queue failed: %d", rrCmdOK.Code)
	}
	rrHomeOK := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?return=/cmdr", tokDes, "", nil, nil)
	if rrHomeOK.Code != http.StatusOK || !strings.Contains(rrHomeOK.Body.String(), `href="/cmdr"`) {
		t.Fatalf("F06 wired owner-authorized ?return=/cmdr failed: %d", rrHomeOK.Code)
	}
	sh.cfg.ReturnRouteAuthorizerResolver = func(_ context.Context, a AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return &stubForeignOwnerReturnAuth{allowedTenant: a.TenantID, allowedRoot: "command", deny: true}, foreignReg
	}
	rrCmdDeny := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills?return=/command/work-queue", tokDes, "", nil, nil)
	if rrCmdDeny.Code != http.StatusOK || strings.Contains(rrCmdDeny.Body.String(), `href="/command/work-queue"`) {
		t.Fatalf("F06 owner-denied ?return=/command/work-queue must be scrubbed fail-closed")
	}

	// Verify JSON API consumer-ref still works cleanly with live catalog/tool-call stores wired.
	refBody, _ := json.Marshal(map[string]any{
		"_csrf": csrfDes, "skill_id": "sk-f07-rich", "consumer_product": "studio", "return_origin": "/studio/library",
	})
	rrRef := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/consumer-ref", tokDes,
		"application/json", refBody, map[string]string{"Accept": "application/json", "Origin": "https://studio.cmdr.local"})
	if rrRef.Code != http.StatusOK || !strings.Contains(rrRef.Body.String(), `"return_origin":"/studio/library"`) {
		t.Fatalf("F06 studio consumer-ref failed: %d %s", rrRef.Code, rrRef.Body.String())
	}

	// F05/F06/F07 edge cases: skill_dep_N_* slots, malformed slot rejections (400), allowedNextSkillStates across all states,
	// maskSkillParamDefaultHTML, and optional/missing/nil-toolStore validation branches!
	skillDepVals := url.Values{
		"_csrf": {csrfDes}, "_ui_flow": {"prg"},
		"id": {"sk-f07-slots"}, "name": {"slot-skill"}, "purpose": {"Slot test"}, "behavior_summary": {"Det"},
		"owner_id": {"o1"}, "owner_name": {"Owner"}, "intended_consumers": {"investigate"},
		"permission_limits": {"perm.studio.skill.read"},
		"input_0_name":      {"p1"}, "input_0_type": {"string"}, "input_0_required": {"1"}, "input_0_description": {"d"}, "input_0_default_value": {"abc"},
		"input_1_name": {""}, "output_0_name": {""},
		"tool_dep_0_tool_id": {""}, "skill_dep_0_skill_id": {"sk-f07-rich"}, "skill_dep_0_pinned_version": {"1.0.0"}, "skill_dep_0_required": {"false"}, "skill_dep_0_purpose": {"optional ref"},
		"skill_dep_1_skill_id": {""},
		"reason":               {"slot parsing coverage"},
	}
	rrSlotOK := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tokDes,
		"application/x-www-form-urlencoded", []byte(skillDepVals.Encode()), map[string]string{
			"Accept": "text/html", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
		})
	if rrSlotOK.Code != http.StatusSeeOther {
		t.Fatalf("valid skill_dep/input_default slot create failed: %d %s", rrSlotOK.Code, rrSlotOK.Body.String())
	}
	for _, badForm := range []url.Values{
		{"_csrf": {csrfDes}, "input_bad": {"1"}},
		{"_csrf": {csrfDes}, "input_0_bogus": {"1"}},
		{"_csrf": {csrfDes}, "input_0_required": {"maybe"}},
		{"_csrf": {csrfDes}, "tool_dep_bad": {"1"}},
		{"_csrf": {csrfDes}, "tool_dep_0_bogus": {"1"}},
		{"_csrf": {csrfDes}, "tool_dep_0_required": {"maybe"}},
		{"_csrf": {csrfDes}, "skill_dep_bad": {"1"}},
		{"_csrf": {csrfDes}, "skill_dep_0_bogus": {"1"}},
		{"_csrf": {csrfDes}, "skill_dep_0_required": {"maybe"}},
	} {
		rrBadSlot := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tokDes,
			"application/x-www-form-urlencoded", []byte(badForm.Encode()), map[string]string{
				"Accept": "application/json", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
			})
		if rrBadSlot.Code != http.StatusBadRequest {
			t.Fatalf("malformed slot %v expected 400, got %d", badForm, rrBadSlot.Code)
		}
	}
	// allowedNextSkillStates & maskSkillParamDefaultHTML edge coverage.
	if allowedNextSkillStates(nil) != nil {
		t.Fatal("nil skill must have nil next states")
	}
	if len(allowedNextSkillStates(&SkillDefinition{FunctionalState: SkillStateDisabled, Version: VersionInfo{IsImmutable: true}})) != 0 {
		t.Fatal("immutable disabled skill must have 0 next states")
	}
	if len(allowedNextSkillStates(&SkillDefinition{FunctionalState: SkillStateAvailable})) != 4 {
		t.Fatal("available skill should have 4 next states")
	}
	if maskSkillParamDefaultHTML(Parameter{Name: "api_key", Type: "secret_ref", DefaultValue: "raw"}) != "***" ||
		maskSkillParamDefaultHTML(Parameter{Name: "limit", Type: "integer", DefaultValue: 10}) != "10" ||
		maskSkillParamDefaultHTML(Parameter{Name: "empty"}) != "" {
		t.Fatal("maskSkillParamDefaultHTML failed")
	}
	for _, st := range []string{"cycle-detected", "missing", "incompatible-version", "unavailable", "superseded", "deprecated", "resolved", "unknown"} {
		_ = skillDepStatusSeverity(st)
	}
	// Nil toolStore + optional missing/incompatible skill dep + nil/cancelled skillConsumerReturnAuthorizer checks.
	nilToolSvc := NewSkillService(NewInMemorySkillStore(), nil)
	skNilT, _ := nilToolSvc.CreateDraftSkill(context.Background(), designer, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "sk-nilt", Name: "nilt",
		Purpose: "p", BehaviorSummary: "b", Owner: Owner{OwnerID: "o1", OwnerName: "O", OwnerType: "team"},
		IntendedConsumers: []string{"investigate"}, Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}},
		ToolDependencies:  []SkillToolDependencyRef{{ToolID: "t1", PinnedVersion: "1.0.0", Required: false}},
		SkillDependencies: []SkillDependencyRef{{SkillID: "s-missing", PinnedVersion: "1.0.0", Required: false}},
		Reason:            "r",
	})
	if vNilT, _ := nilToolSvc.ValidateSkillContract(context.Background(), designer, ValidateSkillContractRequest{TenantRef: "tenant-a", SkillID: skNilT.ID}); !vNilT.Valid {
		t.Fatalf("optional deps with nil toolStore should keep Valid=true: %+v", vNilT)
	}
	if dec, _ := (&skillConsumerReturnAuthorizer{}).AuthorizeReturnRoute(context.Background(), contextenvelope.ReturnRouteAuthRequest{}); dec.Allowed {
		t.Fatal("nil studioAuth must fail closed")
	}
	if (&skillConsumerReturnAuthorizer{}).RouteRegistry() == nil {
		t.Fatal("fallback RouteRegistry must be non-nil")
	}

	// L2 P2-1: Lossless Update Draft Skill HTML PRG round-trip — preserves non-secret defaults,
	// omits sensitive defaults from HTML while preserving them server-side, renders output_N_*,
	// is_ai_powered/has_non_ai_fallback, and _required selects, and allows clearing optional constraint fields!
	skP21, errEnvP21 := env.skillSvc.CreateDraftSkill(context.Background(), designer, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "sk-p21-roundtrip", Name: "p21-roundtrip",
		Purpose: "Initial purpose", BehaviorSummary: "Initial behavior",
		Owner:             Owner{OwnerID: "o1", OwnerName: "SecOps", OwnerType: "team"},
		IntendedConsumers: []string{"investigate"},
		InputSchema: []Parameter{
			{Name: "limit", Type: "integer", Required: false, Description: "Max rows", DefaultValue: 42},
			{Name: "api_token", Type: "secret-ref", Required: false, Description: "Opaque ref", DefaultValue: "***"},
			{Name: "strict_mode", Type: "boolean", Required: false, Description: "Strict flag", DefaultValue: true},
			{Name: "options", Type: "object", Required: false, Description: "Structured defaults", DefaultValue: map[string]any{"mode": "strict", "retries": 3}},
		},
		OutputSchema: []Parameter{
			{Name: "summary", Type: "string", Required: true, Description: "Summary out", DefaultValue: "none"},
		},
		Constraints: SkillConstraints{
			PermissionLimits:         []string{PermStudioSkillRead},
			AILimits:                 []string{"no-autonomy"},
			ExplicitLimitations:      []string{"read-only"},
			IsAIPowered:              true,
			HasNonAIFallback:         true,
			NonAIFallbackDescription: "deterministic baseline",
		},
		Reason: "create p21 draft",
	})
	if errEnvP21 != nil {
		t.Fatalf("create sk-p21-roundtrip: %v", errEnvP21)
	}
	rrP21Get := doStudioReq(t, env.handler, http.MethodGet, "/studio/skills/"+skP21.ID, tokDes, "", nil, map[string]string{"Accept": "text/html"})
	if rrP21Get.Code != http.StatusOK {
		t.Fatalf("GET p21 detail failed: %d", rrP21Get.Code)
	}
	p21HTML := rrP21Get.Body.String()
	for _, must := range []string{
		`name="input_0_default_value_json" value="42"`,
		`name="input_2_default_value_json" value="true"`,
		`name="input_3_default_value_json" value="{&#34;mode&#34;:&#34;strict&#34;,&#34;retries&#34;:3}"`,
		`name="output_0_name" value="summary"`,
		`name="output_0_default_value_json" value="&#34;none&#34;"`,
		`name="output_1_name"`,
		`name="is_ai_powered"`,
		`name="has_non_ai_fallback"`,
		`name="tool_dep_0_required"`,
		`name="skill_dep_0_required"`,
	} {
		if !strings.Contains(p21HTML, must) {
			t.Fatalf("L2 P2-1: Update Draft Skill HTML missing %q in %s", must, p21HTML)
		}
	}
	if strings.Contains(p21HTML, `name="input_1_default_value`) {
		t.Fatal("L2 P2-1: sensitive secret_ref default_value must NEVER be emitted into HTML hidden input")
	}
	updP21Vals := url.Values{
		"_csrf": {csrfDes}, "_ui_flow": {"prg"},
		"skill_id": {skP21.ID}, "expected_revision": {fmt.Sprintf("%d", skP21.Revision)},
		"purpose": {"Updated purpose"}, "behavior_summary": {"Initial behavior"},
		"permission_limits":           {"perm.studio.skill.read"},
		"ai_limits":                   {""}, // explicitly cleared!
		"explicit_limitations":        {""}, // explicitly cleared!
		"is_ai_powered":               {"false"},
		"has_non_ai_fallback":         {"false"},
		"non_ai_fallback_description": {""}, // explicitly cleared!
		"input_0_name":                {"limit"}, "input_0_type": {"integer"}, "input_0_required": {"false"}, "input_0_description": {"Max rows"}, "input_0_default_value_json": {"42"},
		"input_1_name": {"api_token"}, "input_1_type": {"secret-ref"}, "input_1_required": {"false"}, "input_1_description": {"Opaque ref"},
		"input_2_name": {"strict_mode"}, "input_2_type": {"boolean"}, "input_2_required": {"false"}, "input_2_description": {"Strict flag"}, "input_2_default_value_json": {"true"},
		"input_3_name": {"options"}, "input_3_type": {"object"}, "input_3_required": {"false"}, "input_3_description": {"Structured defaults"}, "input_3_default_value_json": {`{"mode":"strict","retries":3}`},
		"output_0_name": {"summary"}, "output_0_type": {"string"}, "output_0_required": {"true"}, "output_0_description": {"Summary out"}, "output_0_default_value_json": {`"none"`},
		"output_1_name": {"score"}, "output_1_type": {"number"}, "output_1_required": {"false"}, "output_1_description": {"Confidence"},
		"tool_dep_0_tool_id": {"tool-dep-p21"}, "tool_dep_0_pinned_version": {"1.0.0"}, "tool_dep_0_required": {"true"}, "tool_dep_0_purpose": {"required lookup"},
		"reason": {"roundtrip update"},
	}
	rrP21Upd := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/update", tokDes,
		"application/x-www-form-urlencoded", []byte(updP21Vals.Encode()), map[string]string{
			"Accept": "text/html", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
		})
	if rrP21Upd.Code != http.StatusSeeOther {
		t.Fatalf("L2 P2-1 HTML PRG update failed: %d %s", rrP21Upd.Code, rrP21Upd.Body.String())
	}
	gotP21, errEnvUpd := env.skillSvc.InspectSkill(context.Background(), designer, "tenant-a", skP21.ID, "")
	if errEnvUpd != nil {
		t.Fatalf("inspect updated p21: %v", errEnvUpd)
	}
	if len(gotP21.InputSchema) != 4 {
		t.Fatalf("L2 P2-1: expected 4 input params, got %+v", gotP21.InputSchema)
	}
	if numDef, ok := gotP21.InputSchema[0].DefaultValue.(float64); !ok || numDef != 42 {
		t.Fatalf("Codex P2: numeric default 42 must preserve float64(42), got %T(%v)", gotP21.InputSchema[0].DefaultValue, gotP21.InputSchema[0].DefaultValue)
	}
	if gotP21.InputSchema[1].DefaultValue != "***" {
		t.Fatalf("L2 P2-1: expected server-preserved sensitive default '***', got %+v", gotP21.InputSchema[1].DefaultValue)
	}
	if boolDef, ok := gotP21.InputSchema[2].DefaultValue.(bool); !ok || !boolDef {
		t.Fatalf("Codex P2: boolean default true must preserve bool(true), got %T(%v)", gotP21.InputSchema[2].DefaultValue, gotP21.InputSchema[2].DefaultValue)
	}
	if mapDef, ok := gotP21.InputSchema[3].DefaultValue.(map[string]any); !ok || mapDef["mode"] != "strict" || mapDef["retries"] != float64(3) {
		t.Fatalf("Codex P2: structured default must preserve map, got %T(%#v)", gotP21.InputSchema[3].DefaultValue, gotP21.InputSchema[3].DefaultValue)
	}
	for _, badDefForm := range []url.Values{
		{"_csrf": {csrfDes}, "input_0_name": {"x"}, "input_0_type": {"integer"}, "input_0_default_value_json": {"{bad"}},
		{"_csrf": {csrfDes}, "input_0_name": {"x"}, "input_0_type": {"integer"}, "input_0_default_value": {"1"}, "input_0_default_value_json": {"1"}},
		{"_csrf": {csrfDes}, "output_0_name": {"y"}, "output_0_type": {"string"}, "output_0_default_value_json": {"{bad"}},
	} {
		rrBadDef := doStudioReq(t, env.handler, http.MethodPost, "/studio/skills/create", tokDes,
			"application/x-www-form-urlencoded", []byte(badDefForm.Encode()), map[string]string{
				"Accept": "application/json", "Origin": "https://studio.cmdr.local", "Sec-Fetch-Site": "same-origin",
			})
		if rrBadDef.Code != http.StatusBadRequest {
			t.Fatalf("bad default_value_json form %v expected 400, got %d", badDefForm, rrBadDef.Code)
		}
	}
	if len(gotP21.OutputSchema) != 2 || gotP21.OutputSchema[0].DefaultValue != "none" || gotP21.OutputSchema[1].Name != "score" {
		t.Fatalf("L2 P2-1: expected output schema preserved + extended, got %+v", gotP21.OutputSchema)
	}
	if len(gotP21.ToolDependencies) != 1 || !gotP21.ToolDependencies[0].Required {
		t.Fatalf("L2 P2-1: expected required tool dependency persisted, got %+v", gotP21.ToolDependencies)
	}
	if len(gotP21.Constraints.AILimits) != 0 || len(gotP21.Constraints.ExplicitLimitations) != 0 ||
		gotP21.Constraints.IsAIPowered || gotP21.Constraints.HasNonAIFallback || gotP21.Constraints.NonAIFallbackDescription != "" {
		t.Fatalf("L2 P2-1: expected optional constraint fields cleanly cleared, got %+v", gotP21.Constraints)
	}

	// L2 P3-2: Duplicate tool/skill deps OR Required strength, and transitive AI-only child propagates to SkillConsumerReference!
	tdNorm, tdErr := normalizeSkillToolDeps([]SkillToolDependencyRef{
		{ToolID: "t-dup", PinnedVersion: "1.0.0", Required: false},
		{ToolID: "t-dup", PinnedVersion: "1.0.0", Required: true, Purpose: "req wins"},
	})
	if tdErr != nil || len(tdNorm) != 1 || !tdNorm[0].Required || tdNorm[0].Purpose != "req wins" {
		t.Fatalf("L2 P3-2: duplicate tool dep must OR Required: %v %+v", tdErr, tdNorm)
	}
	sdNorm, sdErr := normalizeSkillSkillDeps([]SkillDependencyRef{
		{SkillID: "s-dup", PinnedVersion: "1.0.0", Required: false},
		{SkillID: "s-dup", PinnedVersion: "1.0.0", Required: true, Purpose: "req wins"},
	})
	if sdErr != nil || len(sdNorm) != 1 || !sdNorm[0].Required || sdNorm[0].Purpose != "req wins" {
		t.Fatalf("L2 P3-2: duplicate skill dep must OR Required: %v %+v", sdErr, sdNorm)
	}
	aiChild, _ := env.skillSvc.CreateDraftSkill(context.Background(), designer, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "sk-p32-aichild", Name: "p32-aichild",
		Purpose: "AI child", BehaviorSummary: "AI only",
		Owner: Owner{OwnerID: "o1", OwnerName: "O", OwnerType: "team"}, IntendedConsumers: []string{"investigate"},
		Constraints: SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, IsAIPowered: true, HasNonAIFallback: false},
		Reason:      "ai child",
	})
	// Transition AI child to available in store to verify consumer projection from a deterministic parent.
	aiChild.FunctionalState = SkillStateAvailable
	aiChild.Version.IsImmutable = true
	prevAIRev := aiChild.Revision
	aiChild.Revision++
	_ = env.skillStore.Update(context.Background(), aiChild, prevAIRev)
	aiParent, _ := env.skillSvc.CreateDraftSkill(context.Background(), designer, CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ID: "sk-p32-aiparent", Name: "p32-aiparent",
		Purpose: "Parent", BehaviorSummary: "Calls AI child",
		Owner: Owner{OwnerID: "o1", OwnerName: "O", OwnerType: "team"}, IntendedConsumers: []string{"investigate"},
		SkillDependencies: []SkillDependencyRef{{SkillID: "sk-p32-aichild", PinnedVersion: "1.0.0", Required: true}},
		Constraints:       SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}},
		Reason:            "ai parent",
	})
	refAI, refErr := env.skillSvc.ProjectSkillForConsumer(context.Background(), designer, SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", SkillID: aiParent.ID, ConsumerProduct: "investigate",
	})
	if refErr != nil || !refAI.AIRequired || refAI.NonAIFallbackAvailable {
		t.Fatalf("L2 P3-2: transitive AI-only child must reflect AIRequired=true / NonAIFallbackAvailable=false: %v %+v", refErr, refAI)
	}

	// L2 P1-2: VerifiedStudioSessionResolver.ApplyLiveOverrides reflects live Grant/Revoke and fails closed on nil/invalid auth!
	if _, err := env.sessions.ApplyLiveOverrides(context.Background(), AuthContext{}); err == nil {
		t.Fatal("ApplyLiveOverrides with empty auth must fail closed")
	}
	env.sessions.RevokePermission(designer.PrincipalID, "tenant-a", PermStudioSkillManage)
	liveDes, err := env.sessions.ApplyLiveOverrides(nil, designer)
	if err != nil || liveDes.HasPermission(PermStudioSkillManage) {
		t.Fatalf("ApplyLiveOverrides must strip revoked perm: %v %+v", err, liveDes)
	}
	env.sessions.GrantPermission(designer.PrincipalID, "tenant-a", PermStudioSkillManage)
	liveDes2, err := env.sessions.ApplyLiveOverrides(context.Background(), designer)
	if err != nil || !liveDes2.HasPermission(PermStudioSkillManage) {
		t.Fatalf("ApplyLiveOverrides must apply granted perm: %v %+v", err, liveDes2)
	}

	// Codex P2: ResolveActiveAuthForScope resolves durable active sessions, intersects concurrent sessions, and fails closed on nil/missing!
	if _, ok := (*VerifiedStudioSessionResolver)(nil).ResolveActiveAuthForScope(nil, "f07-designer", "tenant-a", "env-prod"); ok {
		t.Fatal("nil ResolveActiveAuthForScope must fail closed")
	}
	if _, ok := env.sessions.ResolveActiveAuthForScope(nil, "unknown-user", "tenant-a", "env-prod"); ok {
		t.Fatal("missing principal ResolveActiveAuthForScope must fail closed")
	}
	resolvedStd, ok := env.sessions.ResolveActiveAuthForScope(nil, designer.PrincipalID, "tenant-a", "env-prod")
	if !ok || !resolvedStd.HasPermission(PermStudioSkillRead) || !resolvedStd.HasPermission(PermStudioSkillManage) {
		t.Fatalf("ResolveActiveAuthForScope expected active designer perms: ok=%v %+v", ok, resolvedStd)
	}
	narrowDes := NewAuthContext(designer.PrincipalID, "tenant-a", []string{"tenant-a"}, PermStudioSkillRead).WithEnvironment("env-prod", "env-prod")
	if err := env.sessions.RegisterSession("tok-f07-narrow-concurrent", narrowDes, env.now.Add(time.Hour)); err != nil {
		t.Fatalf("register narrow concurrent session: %v", err)
	}
	env.sessions.RevokePermission(designer.PrincipalID, "tenant-a", PermStudioControlRoomRead)
	interStd, ok := env.sessions.ResolveActiveAuthForScope(context.Background(), designer.PrincipalID, "tenant-a", "env-prod")
	if !ok || !interStd.HasPermission(PermStudioSkillRead) || interStd.HasPermission(PermStudioControlRoomRead) {
		t.Fatalf("ResolveActiveAuthForScope intersection/revocation failed: ok=%v %+v", ok, interStd)
	}
	_ = env.sessions.RevokeSession("tok-f07-narrow-concurrent")
}
