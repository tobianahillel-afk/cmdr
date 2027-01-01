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
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type subworkflowFixture struct {
	t           *testing.T
	dir         string
	now         time.Time
	clock       func() time.Time
	toolStore   ToolStore
	outStore    *FileToolOutputContractStore
	skillStore  *FileSkillStore
	graphStore  *FileWorkflowGraphStore
	refStore    *FileSubworkflowRefStore
	graphSvc    *WorkflowGraphService
	subSvc      *SubworkflowCompositionService
	handler     http.Handler
	sessions    *VerifiedStudioSessionResolver
	tokFull     string
	tokReadNoV  string
	tokNoWF     string
	tokOtherT   string
	tokOtherE   string
	authFull    AuthContext
	authRead    AuthContext
	authReadNoV AuthContext
	authNoWF    AuthContext
	authMSSP    AuthContext
}

func newSubworkflowFixture(t *testing.T) *subworkflowFixture {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	unified, err := NewFileUnifiedStudioStore(filepath.Join(dir, "catalog.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	callStore, err := NewFileToolCallStore(filepath.Join(dir, "tool-calls.json"))
	if err != nil {
		t.Fatalf("NewFileToolCallStore: %v", err)
	}
	outStore, err := NewFileToolOutputContractStore(filepath.Join(dir, "tool-outputs.json"))
	if err != nil {
		t.Fatalf("NewFileToolOutputContractStore: %v", err)
	}
	skillStore, err := NewFileSkillStore(filepath.Join(dir, "skills.json"))
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	graphStore, err := NewFileWorkflowGraphStore(filepath.Join(dir, "workflow-graphs.json"))
	if err != nil {
		t.Fatalf("NewFileWorkflowGraphStore: %v", err)
	}
	refStore, err := NewFileSubworkflowRefStore(filepath.Join(dir, "subworkflow-refs.json"))
	if err != nil {
		t.Fatalf("NewFileSubworkflowRefStore: %v", err)
	}

	catalogSvc := NewCatalogService(unified.CatalogStore())
	libraryFacade := NewLibraryCatalogFacade(catalogSvc, nil).WithClock(clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(unified).WithClock(clock)
	toolSvc := NewDefaultToolService(unified.ToolStore())
	inputSvc := NewDefaultToolInputService(unified.ToolStore())
	eligSvc := NewEligibilityService(unified.ToolStore(), depSvc).WithClock(clock)
	callSvc := NewToolCallService(callStore, unified.ToolStore(), inputSvc, eligSvc).WithClock(clock)
	outputSvc := NewDefaultToolOutputService(outStore, unified.ToolStore())
	skillSvc := NewSkillService(skillStore, unified.ToolStore()).WithCatalogStore(unified.CatalogStore()).WithToolCallStore(callStore).WithClock(clock)
	graphSvc := NewWorkflowGraphService(graphStore, unified.ToolStore(), skillStore).
		WithCatalogStore(unified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(clock)
	subSvc := NewSubworkflowCompositionService(refStore, graphStore).
		WithCatalogStore(unified.CatalogStore()).
		WithToolStore(unified.ToolStore()).
		WithOutputContractStore(outStore).
		WithSkillStore(skillStore).
		WithToolCallStore(callStore).
		WithClock(clock)

	sessions := NewVerifiedStudioSessionResolver().WithClock(clock)
	authFull := NewAuthContext("designer-024", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	authRead := NewAuthContext("reviewer-024", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	authReadNoV := NewAuthContext("limited-024", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead).
		WithEnvironment("env-prod", "env-prod")
	authNoWF := NewAuthContext("libonly-024", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead).
		WithEnvironment("env-prod", "env-prod")
	authMSSP := NewAuthContext("mssp-024", "tenant-mssp", []string{"tenant-mssp", "tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	authOtherT := NewAuthContext("other-tenant", "tenant-b", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	authOtherE := NewAuthContext("other-env", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead).
		WithEnvironment("env-staging", "env-staging")

	tokFull := "tok-std024-full"
	tokReadNoV := "tok-std024-read-nov"
	tokNoWF := "tok-std024-nowf"
	tokOtherT := "tok-std024-othert"
	tokOtherE := "tok-std024-othere"
	sessions.RegisterSession(tokFull, authFull, now.Add(2*time.Hour))
	sessions.RegisterSession(tokReadNoV, authReadNoV, now.Add(2*time.Hour))
	sessions.RegisterSession(tokNoWF, authNoWF, now.Add(2*time.Hour))
	sessions.RegisterSession(tokOtherT, authOtherT, now.Add(2*time.Hour))
	sessions.RegisterSession(tokOtherE, authOtherE, now.Add(2*time.Hour))

	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:         sessions,
		LibraryFacade:    libraryFacade,
		CatalogSvc:       catalogSvc,
		ToolStore:        unified.ToolStore(),
		ToolSvc:          toolSvc,
		ToolInputSvc:     inputSvc,
		ToolOutputSvc:    outputSvc,
		EligibilitySvc:   eligSvc,
		DependencySvc:    depSvc,
		ToolCallSvc:      callSvc,
		SkillSvc:         skillSvc,
		WorkflowGraphSvc: graphSvc,
		SubworkflowSvc:   subSvc,
		CSRFSecret:       []byte("0123456789abcdef0123456789abcdef-std024"),
		Now:              clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	return &subworkflowFixture{
		t:           t,
		dir:         dir,
		now:         now,
		clock:       clock,
		toolStore:   unified.ToolStore(),
		outStore:    outStore,
		skillStore:  skillStore,
		graphStore:  graphStore,
		refStore:    refStore,
		graphSvc:    graphSvc,
		subSvc:      subSvc,
		handler:     h,
		sessions:    sessions,
		tokFull:     tokFull,
		tokReadNoV:  tokReadNoV,
		tokNoWF:     tokNoWF,
		tokOtherT:   tokOtherT,
		tokOtherE:   tokOtherE,
		authFull:    authFull,
		authRead:    authRead,
		authReadNoV: authReadNoV,
		authNoWF:    authNoWF,
		authMSSP:    authMSSP,
	}
}

func (f *subworkflowFixture) seedWorkflow(wfID, ver string, env string, nodes []WorkflowStepNode, edges []WorkflowDependencyEdge) *WorkflowGraphRecord {
	f.t.Helper()
	auth := f.authFull
	if env != "" && env != auth.EnvironmentID {
		auth = NewAuthContext("designer-env", "tenant-a", []string{"tenant-a"},
			PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
			PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
			WithEnvironment(env, env)
	}
	if len(nodes) == 0 {
		nodes = []WorkflowStepNode{
			{NodeID: "start", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1},
		}
	}
	rec, _, errEnv := f.graphSvc.CreateWorkflowGraph(context.Background(), auth, CreateWorkflowGraphRequest{
		TenantRef:     auth.TenantID,
		EnvironmentID: env,
		WorkflowID:    wfID,
		Name:          wfID,
		DisplayName:   "Workflow " + wfID,
		BaseVersion:   ver,
		Owner:         Owner{OwnerID: "designer-024", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Nodes:         nodes,
		Edges:         edges,
		Reason:        "Seed workflow " + wfID,
	})
	if errEnv != nil {
		f.t.Fatalf("seedWorkflow(%s@%s): %v", wfID, ver, errEnv)
	}
	return rec
}

func (f *subworkflowFixture) doJSON(method, path, tok, csrf string, body any, extraHeaders map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	var reader *strings.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = strings.NewReader(string(raw))
	} else {
		reader = strings.NewReader("")
	}
	var req *http.Request
	if method == http.MethodGet {
		req = httptest.NewRequest(method, "https://cmdr.local"+path, nil)
	} else {
		req = httptest.NewRequest(method, "https://cmdr.local"+path, reader)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://cmdr.local")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *subworkflowFixture) doForm(path, tok string, vals url.Values, extraHeaders map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Origin", "https://cmdr.local")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *subworkflowFixture) fetchCSRF(wfID, tok string) string {
	f.t.Helper()
	rec := f.doJSON(http.MethodGet, "/studio/workflows/"+wfID, tok, "", nil, nil)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("fetchCSRF GET /studio/workflows/%s: %d %s", wfID, rec.Code, rec.Body.String())
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	c, _ := m["csrf_token"].(string)
	return c
}

// extractFormByDataAttr extracts hidden & select default fields from a specific rendered HTML <form data-form="...">
// so browser form tests verify actual rendered HTML contracts (zero hardcoded hidden fields!).
func extractSubworkflowFormValues(t *testing.T, htmlBody, dataForm string) (string, url.Values) {
	t.Helper()
	formRe := regexp.MustCompile(`(?s)<form[^>]*data-form="` + regexp.QuoteMeta(dataForm) + `"[^>]*>(.*?)</form>`)
	m := formRe.FindStringSubmatch(htmlBody)
	if len(m) < 2 {
		t.Fatalf("rendered HTML missing form data-form=%q", dataForm)
	}
	actionRe := regexp.MustCompile(`action="([^"]+)"`)
	am := actionRe.FindStringSubmatch(m[0])
	if len(am) < 2 {
		t.Fatalf("form %q missing action attribute", dataForm)
	}
	vals := url.Values{}
	inputRe := regexp.MustCompile(`<input[^>]*>`)
	nameRe := regexp.MustCompile(`name="([^"]+)"`)
	valRe := regexp.MustCompile(`value="([^"]*)"`)
	for _, tag := range inputRe.FindAllString(m[1], -1) {
		nm := nameRe.FindStringSubmatch(tag)
		if len(nm) < 2 {
			continue
		}
		vm := valRe.FindStringSubmatch(tag)
		v := ""
		if len(vm) >= 2 {
			v = vm[1]
		}
		vals.Set(nm[1], v)
	}
	selectRe := regexp.MustCompile(`(?s)<select[^>]*name="([^"]+)"[^>]*>(.*?)</select>`)
	selOptRe := regexp.MustCompile(`<option[^>]*value="([^"]*)"[^>]*\bselected\b`)
	optRe := regexp.MustCompile(`<option[^>]*value="([^"]*)"`)
	for _, sm := range selectRe.FindAllStringSubmatch(m[1], -1) {
		if som := selOptRe.FindStringSubmatch(sm[2]); len(som) >= 2 {
			vals.Set(sm[1], som[1])
		} else if om := optRe.FindStringSubmatch(sm[2]); len(om) >= 2 {
			vals.Set(sm[1], om[1])
		}
	}
	return am[1], vals
}

// -------------------------------------------------------------------------
// 1. Canonical §25 Given 1, Given 2, Given 3 Acceptance Criteria
// -------------------------------------------------------------------------

func TestCAPSTD024_Given1_2_3_CanonicalAcceptanceCriteria(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// Seed parent & child v1.0.0 Workflows + parent contract declaring case_host
	f.seedWorkflow("wf-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-sub", Kind: WorkflowNodeKindSubworkflow, Label: "Run Triage Subworkflow", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-child", PinnedVersion: "1.0.0"}},
	}, nil)
	f.seedWorkflow("wf-child", "1.0.0", "env-prod", nil, nil)
	if _, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:   "tenant-a",
		WorkflowID:  "wf-parent",
		BaseVersion: "1.0.0",
		Inputs:      []SubworkflowParamSpec{{Name: "case_host", FunctionalType: FunctionalTypeString, Required: true}},
		Outputs:     []SubworkflowParamSpec{{Name: "triage_verdict", FunctionalType: FunctionalTypeString, Required: true}},
		Reason:      "Declare parent v1.0.0 contract",
	}); errEnv != nil {
		t.Fatalf("RegisterWorkflowIOContract wf-parent: %v", errEnv)
	}

	// Register child v1.0.0 I/O contract (required host_id string + output verdict string)
	cRes, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:    "tenant-a",
		WorkflowID:   "wf-child",
		BaseVersion:  "1.0.0",
		Inputs:       []SubworkflowParamSpec{{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true}},
		Outputs:      []SubworkflowParamSpec{{Name: "verdict", FunctionalType: FunctionalTypeString, Required: true}},
		FailureModes: []string{"timeout"},
		Reason:       "Declare child v1.0.0 contract",
	})
	if errEnv != nil || cRes.Contract.Revision != 1 {
		t.Fatalf("RegisterWorkflowIOContract v1.0.0: %v", errEnv)
	}

	// GIVEN 1: Referenced subworkflow version is incompatible -> parent validation blocks readiness
	// and NO alternate version is substituted!
	// Even when a compatible v2.0.0 exists, pinning v1.0.0 against constraint "^2.0.0" OR missing required input
	// MUST block readiness with VersionSubstituted=false and SilentUpgradePerformed=false.
	childV1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-child", "1.0.0")
	_, _, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-child", ExpectedRevision: childV1.Revision, NewBaseVersion: "2.0.0", Reason: "Create child v2.0.0",
	})
	if supErr != nil {
		t.Fatalf("SupersedeWorkflowGraph wf-child -> 2.0.0: %v", supErr)
	}
	if _, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:        "tenant-a",
		WorkflowID:       "wf-child",
		BaseVersion:      "2.0.0",
		ExpectedRevision: 1, // carried over on supersede from v1.0.0
		Inputs: []SubworkflowParamSpec{
			{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "region", FunctionalType: FunctionalTypeString, Required: true}, // breaking addition
		},
		Outputs:      []SubworkflowParamSpec{{Name: "verdict", FunctionalType: FunctionalTypeString, Required: true}},
		FailureModes: []string{"timeout", "quota_exceeded"},
		Reason:       "Declare child v2.0.0 contract",
	}); errEnv != nil {
		t.Fatalf("RegisterWorkflowIOContract v2.0.0: %v", errEnv)
	}

	// Validate incompatible constraint (^2.0.0 while pinned 1.0.0) & missing required host_id
	g1Asm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef:            "tenant-a",
		ParentWorkflowID:     "wf-parent",
		ParentBaseVersion:    "1.0.0",
		ReferencedWorkflowID: "wf-child",
		ConstraintMode:       VersionConstraintModeConstraint,
		PinnedVersion:        "1.0.0",
		VersionConstraint:    "^2.0.0",
		AIEnabled:            false,
	})
	if errEnv != nil {
		t.Fatalf("Given 1 ValidateSubworkflowReference: %v", errEnv)
	}
	if g1Asm.State != SubworkflowStateIncompatible || !g1Asm.ReadinessBlocked || g1Asm.Compatible || g1Asm.VersionSubstituted || g1Asm.SilentUpgradePerformed {
		t.Fatalf("Given 1 failed: state=%s blocked=%v compat=%v sub=%v silent=%v", g1Asm.State, g1Asm.ReadinessBlocked, g1Asm.Compatible, g1Asm.VersionSubstituted, g1Asm.SilentUpgradePerformed)
	}
	if g1Asm.PinnedVersion != "1.0.0" || len(g1Asm.InputFindings) == 0 {
		t.Fatalf("Given 1 must preserve pinned 1.0.0 without substituting 2.0.0 and report missing required host_id: %+v", g1Asm)
	}

	// GIVEN 2: Subworkflow is updated (wf-child superseded to 2.0.0), parent still references exact 1.0.0 ->
	// old exact reference remains reproducible and change/deprecation + breaking delta is visible with zero silent upgrade!
	addRes, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef:            "tenant-a",
		ParentWorkflowID:     "wf-parent",
		ParentBaseVersion:    "1.0.0",
		StepNodeID:           "step-sub",
		ReferencedWorkflowID: "wf-child",
		ConstraintMode:       VersionConstraintModeExact,
		PinnedVersion:        "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "case_host", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_id", Required: true},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "verdict", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "triage_verdict", ParentTargetFunctionalType: FunctionalTypeString},
		},
		FailurePropagation: SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, DefaultPropagate: true},
		Reason:             "Bind exact pinned child v1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("Given 2 AddSubworkflowReference: %v", errEnv)
	}
	if addRes.Assessment.State != SubworkflowStateDeprecatedReference || !addRes.Assessment.UpdateDrift.ReproducibilityPreserved ||
		!addRes.Assessment.UpdateDrift.DeprecatedReference || !addRes.Assessment.UpdateDrift.NewerVersionAvailable ||
		addRes.Assessment.UpdateDrift.LatestAvailableVersion != "2.0.0" || !addRes.Assessment.UpdateDrift.BreakingDriftDetected ||
		addRes.Assessment.UpdateDrift.SilentUpgradePerformed || !addRes.Assessment.UpdateDrift.NoSilentUpgrade {
		t.Fatalf("Given 2 drift visibility mismatch: state=%s drift=%+v", addRes.Assessment.State, addRes.Assessment.UpdateDrift)
	}
	if addRes.Reference.PinnedVersion != "1.0.0" || addRes.Reference.CopyPerformed || addRes.Reference.SilentUpgradePerformed {
		t.Fatalf("Given 2 must preserve pinned 1.0.0 with zero copy/silent upgrade: %+v", addRes.Reference)
	}

	// GIVEN 3: AI is disabled -> manual Library selection + deterministic compatibility checks remain fully available!
	candRes, errEnv := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{
		TenantRef:         "tenant-a",
		ParentWorkflowID:  "wf-parent",
		ParentBaseVersion: "1.0.0",
		Query:             "wf-child",
		IncludeDeprecated: true,
		AIEnabled:         false,
	})
	if errEnv != nil {
		t.Fatalf("Given 3 SelectReusableSubworkflows: %v", errEnv)
	}
	if candRes.AIRequired || candRes.AIUsed || !candRes.DeterministicEvaluated || !candRes.CorePathFunctionalWithAIOff || candRes.TotalVisible != 2 {
		t.Fatalf("Given 3 AI-off selection mismatch: %+v", candRes)
	}
	// Verify JSON MarshalJSON structural locks across assessment & reference
	rawAsm, _ := json.Marshal(addRes.Assessment)
	rawRef, _ := json.Marshal(addRes.Reference)
	for _, needle := range []string{`"copy_performed":false`, `"silent_upgrade_performed":false`, `"version_substituted":false`, `"execution_permissions_inherited":false`, `"runtime_execution_performed":false`, `"is_executable":false`} {
		if !strings.Contains(string(rawAsm), needle) || !strings.Contains(string(rawRef), needle) {
			t.Fatalf("missing locked JSON invariant %s", needle)
		}
	}
}

// -------------------------------------------------------------------------
// 2. All 6 Canonical §14 States, Precedence, SemVer Constraints & Mapping Validation
// -------------------------------------------------------------------------

func TestCAPSTD024_AllSixStates_Constraints_And_IOMappingValidation(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	f.seedWorkflow("wf-main", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-1", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true, OrderHint: 1},
		{NodeID: "step-fb", Kind: WorkflowNodeKindCondition, Label: "Fallback", IsTerminalCandidate: true, OrderHint: 2},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e1", FromNodeID: "step-1", ToNodeID: "step-fb", Kind: WorkflowEdgeKindRequired, Required: true},
	})
	f.seedWorkflow("wf-helper", "1.2.3", "env-prod", nil, nil)

	// SemVer constraint parser checks (all operators + wildcard/secret/control rejection)
	for _, tc := range []struct {
		ver, cons string
		want      bool
	}{
		{"1.2.3", "=1.2.3", true},
		{"1.2.3", "^1.0.0", true},
		{"2.0.0", "^1.0.0", false},
		{"0.2.5", "^0.2.0", true},
		{"0.3.0", "^0.2.0", false},
		{"0.0.4", "^0.0.4", true},
		{"0.0.5", "^0.0.4", false},
		{"1.2.9", "~1.2.0", true},
		{"1.3.0", "~1.2.0", false},
		{"1.2.3", ">=1.0.0 <2.0.0", true},
		{"1.2.3", ">1.2.0, <=1.2.3", true},
		{"1.2.4", ">1.2.0, <=1.2.3", false},
		{"1.2.3", "1.2.3", true},
	} {
		got, err := satisfiesSubworkflowVersionConstraint(tc.ver, tc.cons)
		if err != nil || got != tc.want {
			t.Fatalf("constraint(%s, %q) = (%v, %v), want (%v, nil)", tc.ver, tc.cons, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "*", "1.x", "latest", "any", ">=bad", "<=bad", ">bad", "<bad", "=bad", "^bad", "~bad", "bad", "1.0.0\x00"} {
		if _, err := parseSubworkflowVersionConstraint(bad); err == nil {
			t.Fatalf("expected error for bad constraint %q", bad)
		}
	}

	// State 1: unresolved (missing target workflow version)
	uAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-main", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-does-not-exist", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || uAsm.State != SubworkflowStateUnresolved || !uAsm.ReadinessBlocked || !uAsm.Masked {
		t.Fatalf("expected unresolved, got %+v err=%v", uAsm, errEnv)
	}

	// Missing child I/O contract MUST block readiness as incompatible (CAP-STD-024 §8/§12)
	addRes, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-main", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-helper", ConstraintMode: VersionConstraintModeConstraint,
		PinnedVersion: "1.2.3", VersionConstraint: "^1.0.0",
		Reason: "Link helper before contract",
	})
	if errEnv != nil || addRes.Assessment.State != SubworkflowStateIncompatible || addRes.Assessment.ValidForReview || !addRes.Assessment.ReadinessBlocked {
		t.Fatalf("expected incompatible (unregistered child I/O contract blocks readiness), got %+v err=%v", addRes, errEnv)
	}

	// Register parent (wf-main) and helper (wf-helper) I/O contracts with sensitive input, integer->number widening, sensitive output, failure modes
	if _, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-main", BaseVersion: "1.0.0",
		Inputs:  []SubworkflowParamSpec{{Name: "int_score", FunctionalType: FunctionalTypeInteger, Required: true}},
		Outputs: []SubworkflowParamSpec{{Name: "priv_note", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true}},
		Reason:  "Register parent contract",
	}); errEnv != nil {
		t.Fatalf("RegisterWorkflowIOContract parent: %v", errEnv)
	}
	if _, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-helper", BaseVersion: "1.2.3",
		Inputs: []SubworkflowParamSpec{
			{Name: "score", FunctionalType: FunctionalTypeNumber, Required: true},
			{Name: "api_key_ref", FunctionalType: FunctionalTypeSecretRef, Required: true, Sensitive: true},
		},
		Outputs: []SubworkflowParamSpec{
			{Name: "sensitive_note", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true},
		},
		FailureModes: []string{"timeout", "upstream_err"},
		Reason:       "Register helper contract",
	}); errEnv != nil {
		t.Fatalf("RegisterWorkflowIOContract helper: %v", errEnv)
	}

	// State 2: compatible (both contracts registered & valid mappings, MarkedForReview=false)
	markFalse := false
	compatRes, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: addRes.Reference.ReferenceID, ExpectedRevision: addRes.Reference.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "int_score", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score", Required: true},
			{ParentSourceKind: SubworkflowSourceSecretRef, SecretRefID: "sec-ref-001", ParentFunctionalType: FunctionalTypeSecretRef, TargetSubworkflowInput: "api_key_ref", Required: true, Sensitive: true},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "sensitive_note", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "priv_note", ParentTargetFunctionalType: FunctionalTypeString, Sensitive: true},
		},
		FailurePropagation: &SubworkflowFailurePropagation{
			Mode:             FailurePropagationContainWithFallback,
			DefaultPropagate: false,
			FailureMappings: []SubworkflowFailureMapping{
				{SubworkflowFailureMode: "timeout", ParentOutcomeCode: "retry_fb", PropagateToParent: false, FallbackStepNodeID: "step-fb"},
				{SubworkflowFailureMode: "upstream_err", ParentOutcomeCode: "escalate", PropagateToParent: true},
			},
		},
		MarkedForReview: &markFalse,
		Reason:          "Bind valid mappings before review mark",
	})
	if errEnv != nil || compatRes.Assessment.State != SubworkflowStateCompatible || compatRes.Assessment.ValidForReview || compatRes.Assessment.ReadinessBlocked {
		t.Fatalf("expected compatible before MarkedForReview, got %+v err=%v", compatRes, errEnv)
	}
	addRes.Reference = compatRes.Reference

	// State 3: incompatible — test unknown input, type mismatch, sensitive downgrade, unknown output, sensitive output downgrade,
	// unknown failure mode, missing fallback node, unmapped failure mode in map-explicit!
	badAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-main", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-helper", PinnedVersion: "1.2.3",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "s", ParentFunctionalType: FunctionalTypeBoolean, TargetSubworkflowInput: "score"},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "plain", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "api_key_ref"},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "x", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "unknown_in"},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "sensitive_note", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "pub_note", ParentTargetFunctionalType: FunctionalTypeBoolean, Sensitive: false},
			{SubworkflowOutputName: "unknown_out", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "p", ParentTargetFunctionalType: FunctionalTypeString},
		},
		FailurePropagation: &SubworkflowFailurePropagation{
			Mode:             FailurePropagationContainWithFallback,
			DefaultPropagate: false,
			FailureMappings: []SubworkflowFailureMapping{
				{SubworkflowFailureMode: "timeout", ParentOutcomeCode: "soft_fail", PropagateToParent: false, FallbackStepNodeID: ""},
				{SubworkflowFailureMode: "ghost_mode", ParentOutcomeCode: "x", PropagateToParent: false, FallbackStepNodeID: "missing-node"},
			},
		},
	})
	if errEnv != nil || badAsm.State != SubworkflowStateIncompatible || len(badAsm.InputFindings) < 3 || len(badAsm.ReturnFindings) < 2 || len(badAsm.FailureFindings) < 2 {
		t.Fatalf("expected rich incompatible findings, got %+v err=%v", badAsm, errEnv)
	}

	// State 4: valid-for-review (update reference with valid widening integer->number, opaque secret-ref, sensitive return, valid fallback node, MarkedForReview=true)
	markTrue := true
	updRes, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: addRes.Reference.ReferenceID, ExpectedRevision: addRes.Reference.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "int_score", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score", Required: true},
			{ParentSourceKind: SubworkflowSourceSecretRef, SecretRefID: "sec-ref-001", ParentFunctionalType: FunctionalTypeSecretRef, TargetSubworkflowInput: "api_key_ref", Required: true, Sensitive: true},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "sensitive_note", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "priv_note", ParentTargetFunctionalType: FunctionalTypeString, Sensitive: true},
		},
		FailurePropagation: &SubworkflowFailurePropagation{
			Mode:             FailurePropagationContainWithFallback,
			DefaultPropagate: false,
			FailureMappings: []SubworkflowFailureMapping{
				{SubworkflowFailureMode: "timeout", ParentOutcomeCode: "retry_fb", PropagateToParent: false, FallbackStepNodeID: "step-fb"},
				{SubworkflowFailureMode: "upstream_err", ParentOutcomeCode: "escalate", PropagateToParent: true},
			},
		},
		MarkedForReview: &markTrue,
		Reason:          "Complete mappings and mark for review",
	})
	if errEnv != nil || updRes.Assessment.State != SubworkflowStateValidForReview || !updRes.Assessment.ValidForReview || updRes.Assessment.ReadinessBlocked {
		t.Fatalf("expected valid-for-review, got %+v err=%v", updRes, errEnv)
	}

	// State 5: deprecated-reference -> deprecate helper contract (requires PermCmdrStudioVersionManage) ->
	// blocks readiness until explicitly acknowledged, and even when acknowledged stays deprecated-reference!
	depRes, errEnv := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-helper", BaseVersion: "1.2.3", ExpectedRevision: 1,
		SupersededByVersion: "2.0.0", DeprecationReason: "Replaced by v2.0.0",
	})
	if errEnv != nil || depRes.ImpactedParentReferences != 1 || depRes.SilentUpgradesPerformed != 0 {
		t.Fatalf("DeprecateWorkflowIOContract: %+v err=%v", depRes, errEnv)
	}
	inspDep, errEnv := f.subSvc.InspectSubworkflowReference(ctx, f.authRead, InspectSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: updRes.Reference.ReferenceID,
	})
	if errEnv != nil || inspDep.Assessment.State != SubworkflowStateDeprecatedReference || !inspDep.Assessment.ReadinessBlocked {
		t.Fatalf("expected blocked deprecated-reference, got %+v err=%v", inspDep, errEnv)
	}
	// Acknowledge deprecated explicitly -> ReadinessBlocked becomes false, state remains deprecated-reference
	ackTrue := true
	updAck, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: updRes.Reference.ReferenceID, ExpectedRevision: updRes.Reference.Revision,
		AcknowledgeDeprecated: &ackTrue, Reason: "Acknowledge deprecated until migration window",
	})
	if errEnv != nil || updAck.Assessment.State != SubworkflowStateDeprecatedReference || updAck.Assessment.ReadinessBlocked {
		t.Fatalf("expected acknowledged deprecated-reference unblocked, got %+v err=%v", updAck, errEnv)
	}
	// Restricted-read without PermCmdrStudioVersionRead must mask SupersededByVersion & DeprecationReason!
	inspNoV, errEnv := f.subSvc.InspectSubworkflowReference(ctx, f.authReadNoV, InspectSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: updAck.Reference.ReferenceID,
	})
	if errEnv != nil || !inspNoV.Assessment.RestrictedRead || !inspNoV.Assessment.Masked || inspNoV.Assessment.UpdateDrift.SupersededByVersion != "" {
		t.Fatalf("expected version-detail masking without PermCmdrStudioVersionRead: %+v err=%v", inspNoV, errEnv)
	}

	// Verify enum IsValid helpers
	if SubworkflowReferenceState("bogus").IsValid() || VersionConstraintMode("bogus").IsValid() ||
		SubworkflowSourceKind("bogus").IsValid() || FailurePropagationMode("bogus").IsValid() {
		t.Fatalf("invalid enums must return false")
	}
}

// -------------------------------------------------------------------------
// 3. Multi-Hop Transitive Recursion, Cross-Version Cycles & Diamond DAG Memoization
// -------------------------------------------------------------------------

func TestCAPSTD024_RecursionDetection_SelfTransitiveCrossVersionAndDiamond(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	f.seedWorkflow("wf-a", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-b", "1.0.0", "env-prod", nil, nil)
	// wf-c has a WorkflowGraphStore Subworkflow step node pointing back to wf-a@1.0.0 (cross-store cycle!)
	f.seedWorkflow("wf-c", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-back", Kind: WorkflowNodeKindSubworkflow, Label: "Back to A", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-a", PinnedVersion: "1.0.0"}},
	}, nil)

	// 1. Direct self-recursion A@1 -> A@1
	selfAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-a", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || selfAsm.State != SubworkflowStateRecursionInvalid || selfAsm.RecursionReport.CycleKind != "self-recursion" || !selfAsm.ReadinessBlocked {
		t.Fatalf("expected self-recursion, got %+v err=%v", selfAsm, errEnv)
	}

	// 2. Self cross-version recursion A@2.0.0 -> A@1.0.0
	a1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-a", "1.0.0")
	_, _, _ = f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-a", ExpectedRevision: a1.Revision, NewBaseVersion: "2.0.0", Reason: "Add v2",
	})
	selfXAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-a", ParentBaseVersion: "2.0.0",
		ReferencedWorkflowID: "wf-a", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || selfXAsm.State != SubworkflowStateRecursionInvalid || selfXAsm.RecursionReport.CycleKind != "self-cross-version-recursion" {
		t.Fatalf("expected self-cross-version-recursion, got %+v err=%v", selfXAsm, errEnv)
	}

	// 3. Multi-hop transitive cycle across BOTH stores: A@2 -> B@1 (SubworkflowRefStore) -> C@1 (SubworkflowRefStore) -> A@1 (WorkflowGraphStore)
	if _, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-b", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-c", PinnedVersion: "1.0.0", Reason: "Link B->C",
	}); errEnv != nil {
		t.Fatalf("add B->C: %v", errEnv)
	}
	transAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-a", ParentBaseVersion: "2.0.0",
		ReferencedWorkflowID: "wf-b", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || transAsm.State != SubworkflowStateRecursionInvalid || transAsm.RecursionReport.CycleKind != "transitive-cross-version-cycle" || len(transAsm.RecursionReport.Cycles) == 0 {
		t.Fatalf("expected transitive-cross-version-cycle, got %+v err=%v", transAsm, errEnv)
	}

	// 4. Exact-version transitive cycle: B@1 -> C@1 -> A@1 -> B@1 (via validate on A@1->B@1)
	exactCyc, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-b", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || exactCyc.State != SubworkflowStateRecursionInvalid || exactCyc.RecursionReport.CycleKind != "transitive-exact-cycle" {
		t.Fatalf("expected transitive-exact-cycle, got %+v err=%v", exactCyc, errEnv)
	}

	// 5. Diamond acyclic DAG memoization (12 layers -> 2^12 paths without memoization, instant with memoAcyclic!)
	for layer := 0; layer <= 12; layer++ {
		if layer == 0 {
			f.seedWorkflow("wf-d-0-a", "1.0.0", "env-prod", nil, nil)
			continue
		}
		f.seedWorkflow("wf-d-"+string(rune('a'+layer))+"-1", "1.0.0", "env-prod", nil, nil)
		f.seedWorkflow("wf-d-"+string(rune('a'+layer))+"-2", "1.0.0", "env-prod", nil, nil)
	}
	for layer := 1; layer < 12; layer++ {
		cur1 := "wf-d-" + string(rune('a'+layer)) + "-1"
		cur2 := "wf-d-" + string(rune('a'+layer)) + "-2"
		nxt1 := "wf-d-" + string(rune('a'+layer+1)) + "-1"
		nxt2 := "wf-d-" + string(rune('a'+layer+1)) + "-2"
		for _, p := range []string{cur1, cur2} {
			for _, nxt := range []string{nxt1, nxt2} {
				if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
					TenantRef: "tenant-a", ParentWorkflowID: p, ParentBaseVersion: "1.0.0",
					ReferencedWorkflowID: nxt, PinnedVersion: "1.0.0", Reason: "diamond edge",
				}); e != nil {
					t.Fatalf("diamond add %s->%s: %v", p, nxt, e)
				}
			}
		}
	}
	diamAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-d-0-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-d-b-1", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || diamAsm.RecursionReport.HasCycle || diamAsm.RecursionReport.TraversalTruncated {
		t.Fatalf("diamond DAG should validate cleanly without truncation: %+v err=%v", diamAsm.RecursionReport, errEnv)
	}
}

// -------------------------------------------------------------------------
// 4. Security, RBAC, Anti-Copy/Auto-Upgrade, Secret Rejection, REQ-PROD-006 & Store Durability
// -------------------------------------------------------------------------

func TestCAPSTD024_SecurityRBAC_Durability_And_REQPROD006(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	f.seedWorkflow("wf-sec-parent", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-sec-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-sec-staging", "1.0.0", "env-staging", nil, nil)

	// 1. Nil-safe permanent 5-verb REQ-PROD-006 guards
	var nilSvc *SubworkflowCompositionService
	for _, err := range []error{
		nilSvc.Invoke(ctx, f.authFull, nil),
		nilSvc.Execute(ctx, f.authFull, nil),
		nilSvc.Run(ctx, f.authFull, nil),
		nilSvc.Call(ctx, f.authFull, nil),
		nilSvc.Trigger(ctx, f.authFull, nil),
	} {
		if err == nil || !strings.Contains(err.Error(), "execution-blocked") {
			t.Fatalf("expected execution-blocked on nil service, got %v", err)
		}
	}

	// 2. RBAC & MSSP active-tenant mutation enforcement
	if _, e := f.subSvc.ListSubworkflowReferences(ctx, f.authNoWF, ListSubworkflowReferencesRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent"}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("missing PermStudioWorkflowRead must return 403, got %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authRead, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0", Reason: "denied",
	}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("missing PermStudioWorkflowManage must return 403, got %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authMSSP, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0", Reason: "mssp denied",
	}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("MSSP cross-tenant mutation must return 403, got %v", e)
	}

	// 3. Anti-copy, anti-auto-upgrade, raw secret & control-rune rejection
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0",
		CopySubworkflow: true, Reason: "forbid copy",
	}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("copy_subworkflow=true must fail 400, got %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0",
		AutoUpgrade: true, Reason: "forbid auto-upgrade",
	}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("auto_upgrade=true must fail 400, got %v", e)
	}
	syntheticSecret := strings.Join([]string{"api", "key", "=sk_", "live_9876543210abcdef"}, "")
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0",
		Reason: syntheticSecret,
	}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("raw secret in reason must fail 400, got %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0",
		Reason: "bad\x00ctrl",
	}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("control rune in reason must fail 400, got %v", e)
	}

	// 4. Cross-environment reference resolves as unresolved/masked (never leaks foreign env)
	xEnvAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-sec-staging", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || xEnvAsm.State != SubworkflowStateUnresolved || !xEnvAsm.Masked {
		t.Fatalf("cross-env target must resolve unresolved/masked, got %+v err=%v", xEnvAsm, errEnv)
	}

	// 5. Durable FileSubworkflowRefStore persistence, CAS conflict, cold restart, superseded immutability, & corrupt snapshot rejection
	addRes, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0", Reason: "Durable ref",
	})
	if errEnv != nil {
		t.Fatalf("AddSubworkflowReference durable: %v", errEnv)
	}
	// Stale CAS revision -> 409
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: addRes.Reference.ReferenceID, ExpectedRevision: 99, Reason: "stale",
	}); e == nil || e.HTTPStatus != http.StatusConflict {
		t.Fatalf("stale expected_revision must return 409, got %v", e)
	}
	// OpenSubworkflowOwner emits verified CAP-SET-004 ContextEnvelope with versioned parent return path
	openRes, errEnv := f.subSvc.OpenSubworkflowOwner(ctx, f.authRead, OpenSubworkflowOwnerRequest{
		TenantRef: "tenant-a", ReferenceID: addRes.Reference.ReferenceID,
	})
	if errEnv != nil || openRes.OwnerSurfaceRoute != "/studio/workflows/wf-sec-child/1.0.0" ||
		openRes.ReturnOrigin != "/studio/workflows/wf-sec-parent/1.0.0" || openRes.ContextEnvelope == nil || !openRes.ContextEnvelope.ProtectedRefsVisible {
		t.Fatalf("OpenSubworkflowOwner mismatch: %+v err=%v", openRes, errEnv)
	}
	// Cold reload FileSubworkflowRefStore from disk
	reloadedStore, err := NewFileSubworkflowRefStore(filepath.Join(f.dir, "subworkflow-refs.json"))
	if err != nil {
		t.Fatalf("cold reload FileSubworkflowRefStore: %v", err)
	}
	gotRef, err := reloadedStore.GetReference(ctx, "tenant-a", addRes.Reference.ReferenceID)
	if err != nil || gotRef.ReferenceHash != addRes.Reference.ReferenceHash {
		t.Fatalf("cold reload lost reference: %+v err=%v", gotRef, err)
	}
	// Verify audit trail & metrics APIs
	aud, errEnv := f.subSvc.GetAuditTrail(ctx, f.authRead, "tenant-a", "wf-sec-parent", "")
	if errEnv != nil || len(aud) == 0 {
		t.Fatalf("GetAuditTrail: len=%d err=%v", len(aud), errEnv)
	}
	met, errEnv := f.subSvc.GetMetrics(ctx, f.authRead, "tenant-a", "")
	if errEnv != nil || met.ActiveReferenceCount != 1 || met.SilentCopyViolationCount != 0 || met.ExactVersionProvenanceRatio != 1.0 {
		t.Fatalf("GetMetrics mismatch: %+v err=%v", met, errEnv)
	}
	// Superseded parent version freezes all Class 2 mutations (immutable-asset-mutation)
	p1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-sec-parent", "1.0.0")
	_, _, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-sec-parent", ExpectedRevision: p1.Revision, NewBaseVersion: "2.0.0", Reason: "Freeze parent v1",
	})
	if supErr != nil {
		t.Fatalf("supersede parent: %v", supErr)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-sec-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-sec-child", PinnedVersion: "1.0.0", Reason: "immutable check",
	}); e == nil || e.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("expected immutable-asset-mutation on superseded parent, got %v", e)
	}
	if _, e := f.subSvc.RemoveSubworkflowReference(ctx, f.authFull, RemoveSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: addRes.Reference.ReferenceID, ExpectedRevision: addRes.Reference.Revision, Reason: "immutable remove",
	}); e == nil || e.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("expected immutable-asset-mutation on remove from superseded parent, got %v", e)
	}
	// Corrupt snapshot tamper test fails closed
	corruptPath := filepath.Join(f.dir, "corrupt-subwf.json")
	if err := os.WriteFile(corruptPath, []byte(`{"schema_version":99,"references":[]}`), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := NewFileSubworkflowRefStore(corruptPath); err == nil {
		t.Fatalf("expected corrupt snapshot rejection")
	}

	// Verify /studio/builder stays SurfaceDomainContract (CTX-02) while all 10 CAP-STD-024 routes are mounted
	reg := StudioRouteRegistry()
	if e, _, ok := reg.Lookup("/studio/builder"); !ok || e.SurfaceKind != "domain-surface-contract" {
		t.Fatalf("/studio/builder must remain SurfaceDomainContract: %+v ok=%v", e, ok)
	}
	for _, rPath := range []string{
		"/studio/workflows/subworkflows/inspect",
		"/studio/workflows/subworkflows/list",
		"/studio/workflows/subworkflows/candidates",
		"/studio/workflows/subworkflows/validate",
		"/studio/workflows/subworkflows/open-ref",
		"/studio/workflows/subworkflows/add",
		"/studio/workflows/subworkflows/update",
		"/studio/workflows/subworkflows/remove",
		"/studio/workflows/subworkflows/contracts/register",
		"/studio/workflows/subworkflows/contracts/deprecate",
	} {
		if e, _, ok := reg.Lookup(rPath); !ok || e.SurfaceKind != "mounted-http" {
			t.Fatalf("expected mounted route %s, got %+v ok=%v", rPath, e, ok)
		}
	}
}

// -------------------------------------------------------------------------
// 5. Mounted HTTP / HTML / PRG CSRF End-to-End (All 10 POST Routes + Offline + Browser Forms)
// -------------------------------------------------------------------------

func TestCAPSTD024_HTTP_HTML_PRG_AllTenRoutesAndOfflineMode(t *testing.T) {
	f := newSubworkflowFixture(t)
	f.seedWorkflow("wf-http-parent", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-http-child", "1.0.0", "env-prod", nil, nil)

	csrf := f.fetchCSRF("wf-http-parent", f.tokFull)

	// 1. All 5 HTTP REQ-PROD-006 verbs on /studio/workflows/subworkflows/{verb} -> 400 execution-blocked
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		rec := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/"+verb, f.tokFull, csrf, map[string]any{}, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "execution-blocked") {
			t.Fatalf("/studio/workflows/subworkflows/%s expected 400 execution-blocked, got %d %s", verb, rec.Code, rec.Body.String())
		}
	}

	// 2. GET /studio/workflows/wf-http-child HTML -> parse ACTUAL rendered contract-register form and submit PRG!
	getChild := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-http-child", nil)
	getChild.Header.Set("Authorization", "Bearer "+f.tokFull)
	getChild.Header.Set("Accept", "text/html")
	recChild := httptest.NewRecorder()
	f.handler.ServeHTTP(recChild, getChild)
	if recChild.Code != http.StatusOK || !strings.Contains(recChild.Body.String(), `data-capability="CAP-STD-024"`) {
		t.Fatalf("GET child HTML missing CAP-STD-024 section: %d", recChild.Code)
	}
	actReg, valsReg := extractSubworkflowFormValues(t, recChild.Body.String(), "subworkflow-contract-register")
	valsReg.Set("io_in_0_name", "host_id")
	valsReg.Set("io_in_0_type", "string")
	valsReg.Set("io_in_0_required", "true")
	valsReg.Set("io_out_0_name", "status")
	valsReg.Set("io_out_0_type", "string")
	valsReg.Set("failure_modes", "timeout,denied")
	valsReg.Set("reason", "Register via browser PRG form")
	rReg := f.doForm(actReg, f.tokFull, valsReg, nil)
	if rReg.Code != http.StatusSeeOther || !strings.Contains(rReg.Header().Get("Location"), "notice=subworkflow-contract-registered") {
		t.Fatalf("PRG contract register expected 303, got %d loc=%s body=%s", rReg.Code, rReg.Header().Get("Location"), rReg.Body.String())
	}

	// 3. GET /studio/workflows/wf-http-parent HTML -> submit rendered candidates form (Class 1, allowed offline!)
	getParent := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-http-parent", nil)
	getParent.Header.Set("Authorization", "Bearer "+f.tokFull)
	getParent.Header.Set("Accept", "text/html")
	recParent := httptest.NewRecorder()
	f.handler.ServeHTTP(recParent, getParent)
	actCand, valsCand := extractSubworkflowFormValues(t, recParent.Body.String(), "subworkflow-candidates")
	valsCand.Set("query", "wf-http-child")
	f.sessions.SetOffline("designer-024", "tenant-a", true)
	rCandOff := f.doForm(actCand, f.tokFull, valsCand, nil)
	if rCandOff.Code != http.StatusOK || !strings.Contains(rCandOff.Body.String(), `data-subworkflow-candidates="true"`) || !strings.Contains(rCandOff.Body.String(), "wf-http-child") {
		t.Fatalf("offline Class 1 candidates form expected 200 HTML, got %d %s", rCandOff.Code, rCandOff.Body.String())
	}

	// 4. Class 2 Add form blocked offline (409), succeeds online (303 PRG) with indexed inmap_/retmap_/failmap_ slots!
	actAdd, valsAdd := extractSubworkflowFormValues(t, recParent.Body.String(), "subworkflow-add")
	valsAdd.Set("referenced_workflow_id", "wf-http-child")
	valsAdd.Set("pinned_version", "1.0.0")
	valsAdd.Set("constraint_mode", "exact")
	valsAdd.Set("inmap_0_source_kind", "workflow-input")
	valsAdd.Set("inmap_0_source_ref", "host")
	valsAdd.Set("inmap_0_type", "string")
	valsAdd.Set("inmap_0_target", "host_id")
	valsAdd.Set("inmap_0_required", "true")
	valsAdd.Set("retmap_0_output", "status")
	valsAdd.Set("retmap_0_output_type", "string")
	valsAdd.Set("retmap_0_parent_ref", "child_status")
	valsAdd.Set("retmap_0_parent_type", "string")
	valsAdd.Set("failmap_0_mode", "timeout")
	valsAdd.Set("failmap_0_outcome", "escalate")
	valsAdd.Set("failmap_0_propagate", "true")
	rAddOff := f.doForm(actAdd, f.tokFull, valsAdd, nil)
	if rAddOff.Code != http.StatusConflict {
		t.Fatalf("offline Class 2 add expected 409, got %d", rAddOff.Code)
	}
	f.sessions.SetOffline("designer-024", "tenant-a", false)
	rAdd := f.doForm(actAdd, f.tokFull, valsAdd, nil)
	if rAdd.Code != http.StatusSeeOther || !strings.Contains(rAdd.Header().Get("Location"), "notice=subworkflow-ref-added") {
		t.Fatalf("PRG subworkflow add expected 303, got %d loc=%s body=%s", rAdd.Code, rAdd.Header().Get("Location"), rAdd.Body.String())
	}

	// 5. Re-fetch parent HTML: verify rendered ref table, owner link with versioned ?return=, & all Class 0/1/2 forms!
	recParent2 := httptest.NewRecorder()
	f.handler.ServeHTTP(recParent2, getParent)
	body2 := recParent2.Body.String()
	if !strings.Contains(body2, `data-subworkflow-owner-link="true"`) || !strings.Contains(body2, `return=%2Fstudio%2Fworkflows%2Fwf-http-parent%2F1.0.0`) {
		t.Fatalf("rendered parent HTML missing versioned owner link return param: %s", body2)
	}
	// Submit inspect, validate, open-ref HTML forms (Class 0/1, offline!)
	f.sessions.SetOffline("designer-024", "tenant-a", true)
	for _, formName := range []string{"subworkflow-inspect", "subworkflow-validate", "subworkflow-open-ref"} {
		act, vals := extractSubworkflowFormValues(t, body2, formName)
		r := f.doForm(act, f.tokFull, vals, nil)
		if r.Code != http.StatusOK {
			t.Fatalf("offline HTML form %s expected 200, got %d %s", formName, r.Code, r.Body.String())
		}
	}
	f.sessions.SetOffline("designer-024", "tenant-a", false)
	// List endpoint JSON + HTML
	rListJSON := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/list", f.tokFull, csrf, map[string]any{
		"parent_workflow_id": "wf-http-parent",
	}, nil)
	if rListJSON.Code != http.StatusOK || !strings.Contains(rListJSON.Body.String(), `"reference_only":true`) {
		t.Fatalf("POST /subworkflows/list JSON expected 200, got %d %s", rListJSON.Code, rListJSON.Body.String())
	}

	// 6. Submit rendered Update form (mark_for_review=true -> valid-for-review), Deprecate contract form, and Remove form!
	actUpd, valsUpd := extractSubworkflowFormValues(t, body2, "subworkflow-update")
	valsUpd.Set("marked_for_review", "true")
	rUpd := f.doForm(actUpd, f.tokFull, valsUpd, nil)
	if rUpd.Code != http.StatusSeeOther || !strings.Contains(rUpd.Header().Get("Location"), "notice=subworkflow-ref-updated") {
		t.Fatalf("PRG subworkflow update expected 303, got %d loc=%s body=%s", rUpd.Code, rUpd.Header().Get("Location"), rUpd.Body.String())
	}
	// Deprecate child contract via rendered HTML form
	recChild2 := httptest.NewRecorder()
	f.handler.ServeHTTP(recChild2, getChild)
	actDep, valsDep := extractSubworkflowFormValues(t, recChild2.Body.String(), "subworkflow-contract-deprecate")
	valsDep.Set("superseded_by_version", "2.0.0")
	rDep := f.doForm(actDep, f.tokFull, valsDep, nil)
	if rDep.Code != http.StatusSeeOther || !strings.Contains(rDep.Header().Get("Location"), "notice=subworkflow-contract-deprecated") {
		t.Fatalf("PRG contract deprecate expected 303, got %d loc=%s body=%s", rDep.Code, rDep.Header().Get("Location"), rDep.Body.String())
	}
	// Remove reference via rendered HTML form
	recParent3 := httptest.NewRecorder()
	f.handler.ServeHTTP(recParent3, getParent)
	actRem, valsRem := extractSubworkflowFormValues(t, recParent3.Body.String(), "subworkflow-remove")
	rRem := f.doForm(actRem, f.tokFull, valsRem, nil)
	if rRem.Code != http.StatusSeeOther || !strings.Contains(rRem.Header().Get("Location"), "notice=subworkflow-ref-removed") {
		t.Fatalf("PRG subworkflow remove expected 303, got %d loc=%s body=%s", rRem.Code, rRem.Header().Get("Location"), rRem.Body.String())
	}
	// Verify child workflow remains completely untouched after remove!
	if gAfter := f.doJSON(http.MethodGet, "/studio/workflows/wf-http-child", f.tokFull, "", nil, nil); gAfter.Code != http.StatusOK {
		t.Fatalf("child workflow must remain untouched after removing parent reference: %d", gAfter.Code)
	}
}

// -------------------------------------------------------------------------
// 6. Store Edge Cases (InMemory + FileSubworkflowRefStore Corruption & Validators)
// -------------------------------------------------------------------------

func TestCAPSTD024_StoreEdgeCases_InMemoryAndFileCorruption(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)

	makeRef := func(id, parent, stepNode, target string, rev uint64) *SubworkflowReference {
		r := &SubworkflowReference{
			ReferenceID: id, TenantID: "tenant-a", EnvironmentID: "env-prod",
			ParentWorkflowID: parent, ParentBaseVersion: "1.0.0", StepNodeID: stepNode,
			ReferencedWorkflowID: target, ConstraintMode: VersionConstraintModeExact, PinnedVersion: "1.0.0",
			FailurePropagation: SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, DefaultPropagate: true},
			Reason:             "test ref", Revision: rev, CreatedBy: "tester", CreatedAt: now, UpdatedBy: "tester", UpdatedAt: now,
		}
		r.ReferenceHash = computeSubworkflowReferenceHash(r)
		return r
	}
	makeContract := func(wf, ver string, rev uint64) *WorkflowIOContractRecord {
		return &WorkflowIOContractRecord{
			TenantID: "tenant-a", EnvironmentID: "env-prod", WorkflowID: wf, BaseVersion: ver,
			Inputs:         []SubworkflowParamSpec{{Name: "host", FunctionalType: FunctionalTypeString, Required: true}},
			Outputs:        []SubworkflowParamSpec{{Name: "ok", FunctionalType: FunctionalTypeBoolean, Required: true}},
			FailureModes:   []string{"timeout"},
			LifecycleState: LifecycleStateDraft, Revision: rev, CreatedBy: "tester", CreatedAt: now, UpdatedBy: "tester", UpdatedAt: now,
		}
	}

	// 1. InMemorySubworkflowRefStore full CRUD, CAS, step_node_id uniqueness & canceled context
	mem := NewInMemorySubworkflowRefStore()
	r1 := makeRef("ref-1", "wf-p", "step-1", "wf-c", 1)
	if err := mem.CreateReference(canceledCtx, r1); err == nil {
		t.Fatalf("expected canceled ctx error")
	}
	if err := mem.CreateReference(ctx, r1); err != nil {
		t.Fatalf("mem CreateReference: %v", err)
	}
	if err := mem.CreateReference(ctx, r1); err != ErrConcurrencyConflict {
		t.Fatalf("duplicate ref ID expected conflict, got %v", err)
	}
	if err := mem.CreateReference(ctx, makeRef("ref-dup-node", "wf-p", "step-1", "wf-c", 1)); err != ErrConcurrencyConflict {
		t.Fatalf("duplicate step_node_id expected conflict, got %v", err)
	}
	if _, err := mem.GetReference(canceledCtx, "tenant-a", "ref-1"); err == nil {
		t.Fatalf("expected canceled ctx on GetReference")
	}
	if _, err := mem.GetReference(ctx, "tenant-a", "missing"); err != ErrAssetNotFound {
		t.Fatalf("missing ref expected ErrAssetNotFound, got %v", err)
	}
	if got, err := mem.GetReference(ctx, "tenant-a", "ref-1"); err != nil || got.ReferenceID != "ref-1" {
		t.Fatalf("mem GetReference: %+v err=%v", got, err)
	}
	r2 := makeRef("ref-2", "wf-p2", "", "wf-c", 1)
	if err := mem.CreateReference(ctx, r2); err != nil {
		t.Fatalf("mem CreateReference r2: %v", err)
	}
	if list, err := mem.ListReferencesByTenant(ctx, "tenant-a"); err != nil || len(list) != 2 {
		t.Fatalf("mem ListReferencesByTenant: %d %v", len(list), err)
	}
	if _, err := mem.ListReferencesByTenant(canceledCtx, "tenant-a"); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if list, err := mem.ListReferencesByParent(ctx, "tenant-a", "wf-p", "1.0.0"); err != nil || len(list) != 1 {
		t.Fatalf("mem ListReferencesByParent: %d %v", len(list), err)
	}
	if _, err := mem.ListReferencesByParent(canceledCtx, "tenant-a", "wf-p", "1.0.0"); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if list, err := mem.ListConsumersOfSubworkflow(ctx, "tenant-a", "wf-c", "1.0.0"); err != nil || len(list) != 2 {
		t.Fatalf("mem ListConsumersOfSubworkflow: %d %v", len(list), err)
	}
	if _, err := mem.ListConsumersOfSubworkflow(canceledCtx, "tenant-a", "wf-c", "1.0.0"); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	r1Upd := makeRef("ref-1", "wf-p", "step-1", "wf-c", 2)
	if err := mem.UpdateReference(canceledCtx, r1Upd, 1); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if err := mem.UpdateReference(ctx, r1Upd, 0); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict on rev 0")
	}
	if err := mem.UpdateReference(ctx, makeRef("missing", "wf-p", "", "wf-c", 2), 1); err != ErrAssetNotFound {
		t.Fatalf("expected not found")
	}
	if err := mem.UpdateReference(ctx, r1Upd, 99); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict on wrong rev")
	}
	if err := mem.UpdateReference(ctx, r1Upd, 1); err != nil {
		t.Fatalf("mem UpdateReference: %v", err)
	}
	if _, err := mem.RemoveReference(canceledCtx, "tenant-a", "ref-1", 2); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if _, err := mem.RemoveReference(ctx, "tenant-a", "ref-1", 0); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict on rev 0")
	}
	if _, err := mem.RemoveReference(ctx, "tenant-a", "missing", 1); err != ErrAssetNotFound {
		t.Fatalf("expected not found")
	}
	if _, err := mem.RemoveReference(ctx, "tenant-a", "ref-1", 99); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict on wrong rev")
	}
	if rem, err := mem.RemoveReference(ctx, "tenant-a", "ref-1", 2); err != nil || rem.ReferenceID != "ref-1" {
		t.Fatalf("mem RemoveReference: %+v err=%v", rem, err)
	}
	// InMemory contracts
	c1 := makeContract("wf-c", "1.0.0", 1)
	if err := mem.UpsertContract(canceledCtx, c1, 0); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if err := mem.UpsertContract(ctx, c1, 1); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict on new contract with expectedRev=1")
	}
	if err := mem.UpsertContract(ctx, c1, 0); err != nil {
		t.Fatalf("mem UpsertContract create: %v", err)
	}
	c1Upd := makeContract("wf-c", "1.0.0", 2)
	if err := mem.UpsertContract(ctx, c1Upd, 0); err != ErrConcurrencyConflict {
		t.Fatalf("expected conflict updating existing contract with expectedRev=0")
	}
	if err := mem.UpsertContract(ctx, c1Upd, 1); err != nil {
		t.Fatalf("mem UpsertContract update: %v", err)
	}
	if err := mem.UpsertContract(ctx, makeContract("wf-c", "2.0.0", 1), 0); err != nil {
		t.Fatalf("mem UpsertContract v2: %v", err)
	}
	if got, err := mem.GetContract(ctx, "tenant-a", "wf-c", "1.0.0"); err != nil || got.Revision != 2 {
		t.Fatalf("mem GetContract: %+v %v", got, err)
	}
	if _, err := mem.GetContract(canceledCtx, "tenant-a", "wf-c", "1.0.0"); err == nil {
		t.Fatalf("expected canceled ctx")
	}
	if _, err := mem.GetContract(ctx, "tenant-a", "wf-c", "9.9.9"); err != ErrAssetNotFound {
		t.Fatalf("expected not found")
	}
	if cs, err := mem.ListContractsByWorkflow(ctx, "tenant-a", "wf-c"); err != nil || len(cs) != 2 {
		t.Fatalf("mem ListContractsByWorkflow: %d %v", len(cs), err)
	}
	if _, err := mem.ListContractsByWorkflow(canceledCtx, "tenant-a", "wf-c"); err == nil {
		t.Fatalf("expected canceled ctx")
	}

	// 2. FileSubworkflowRefStore edge & corrupt-snapshot checks
	if _, err := NewFileSubworkflowRefStore(""); err == nil {
		t.Fatalf("expected error on empty path")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"empty.json":        "",
		"badjson.json":      "{bad",
		"unknownfield.json": `{"schema_version":1,"extra":true}`,
		"badver.json":       `{"schema_version":2,"references":[],"contracts":[]}`,
		"badref.json":       `{"schema_version":1,"references":[{"reference_id":"../bad"}],"contracts":[]}`,
		"badcontract.json":  `{"schema_version":1,"references":[],"contracts":[{"workflow_id":"../bad"}]}`,
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := NewFileSubworkflowRefStore(p); err == nil {
			t.Fatalf("expected corrupt error for %s", name)
		}
	}
	// Duplicate ref ID, duplicate step_node_id, and duplicate contract on disk reload
	dupRefSnap, _ := json.Marshal(durableSubworkflowSnapshot{SchemaVersion: 1, References: []*SubworkflowReference{r1, r1}})
	pDupRef := filepath.Join(dir, "dupref.json")
	_ = os.WriteFile(pDupRef, dupRefSnap, 0o600)
	if _, err := NewFileSubworkflowRefStore(pDupRef); err == nil {
		t.Fatalf("expected duplicate ref ID error")
	}
	dupNodeSnap, _ := json.Marshal(durableSubworkflowSnapshot{SchemaVersion: 1, References: []*SubworkflowReference{r1, makeRef("ref-other", "wf-p", "step-1", "wf-c", 1)}})
	pDupNode := filepath.Join(dir, "dupnode.json")
	_ = os.WriteFile(pDupNode, dupNodeSnap, 0o600)
	if _, err := NewFileSubworkflowRefStore(pDupNode); err == nil {
		t.Fatalf("expected duplicate step_node_id error")
	}
	dupConSnap, _ := json.Marshal(durableSubworkflowSnapshot{SchemaVersion: 1, Contracts: []*WorkflowIOContractRecord{c1, c1}})
	pDupCon := filepath.Join(dir, "dupcon.json")
	_ = os.WriteFile(pDupCon, dupConSnap, 0o600)
	if _, err := NewFileSubworkflowRefStore(pDupCon); err == nil {
		t.Fatalf("expected duplicate contract error")
	}
	// FileStore CAS/conflict & canceled ctx
	fs, err := NewFileSubworkflowRefStore(filepath.Join(dir, "ok.json"))
	if err != nil {
		t.Fatalf("NewFileSubworkflowRefStore: %v", err)
	}
	if err := fs.CreateReference(ctx, r1); err != nil {
		t.Fatalf("fs CreateReference: %v", err)
	}
	if err := fs.CreateReference(ctx, r1); err != ErrConcurrencyConflict {
		t.Fatalf("fs duplicate ref expected conflict")
	}
	if err := fs.CreateReference(ctx, makeRef("ref-n2", "wf-p", "step-1", "wf-c", 1)); err != ErrConcurrencyConflict {
		t.Fatalf("fs duplicate step_node_id expected conflict")
	}
	if err := fs.UpdateReference(ctx, r1Upd, 0); err != ErrConcurrencyConflict {
		t.Fatalf("fs update rev 0 expected conflict")
	}
	if _, err := fs.RemoveReference(ctx, "tenant-a", "ref-1", 0); err != ErrConcurrencyConflict {
		t.Fatalf("fs remove rev 0 expected conflict")
	}
	if _, err := fs.RemoveReference(ctx, "tenant-a", "missing", 1); err != ErrAssetNotFound {
		t.Fatalf("fs remove missing expected not found")
	}
	if _, err := fs.RemoveReference(ctx, "tenant-a", "ref-1", 99); err != ErrConcurrencyConflict {
		t.Fatalf("fs remove stale expected conflict")
	}
	if err := fs.UpsertContract(ctx, c1, 1); err != ErrConcurrencyConflict {
		t.Fatalf("fs upsert new with rev 1 expected conflict")
	}
	if err := fs.UpsertContract(ctx, c1, 0); err != nil {
		t.Fatalf("fs upsert create: %v", err)
	}
	if err := fs.UpsertContract(ctx, c1Upd, 0); err != ErrConcurrencyConflict {
		t.Fatalf("fs upsert update with rev 0 expected conflict")
	}
	if err := fs.UpsertContract(ctx, c1Upd, 1); err != nil {
		t.Fatalf("fs upsert update: %v", err)
	}
	if err := fs.CreateReference(canceledCtx, r2); err == nil {
		t.Fatalf("expected canceled ctx")
	}

	// 3. Direct validator negative checks (store validators + normalizers)
	if validateSubworkflowReferenceForStore(nil) == nil || validateWorkflowIOContractForStore(nil) == nil {
		t.Fatalf("nil records must fail store validation")
	}
	badRef := makeRef("ref-bad", "wf-p", "", "wf-c", 1)
	badRef.CopyPerformed = true
	if validateSubworkflowReferenceForStore(badRef) == nil {
		t.Fatalf("CopyPerformed=true must fail validation")
	}
	badRef2 := makeRef("ref-bad2", "wf-p", "", "wf-c", 0)
	if validateSubworkflowReferenceForStore(badRef2) == nil {
		t.Fatalf("Revision=0 must fail validation")
	}
	badRef3 := makeRef("ref-bad3", "wf-p", "", "wf-c", 1)
	badRef3.ReturnOrigin = "//evil.example/x"
	if validateSubworkflowReferenceForStore(badRef3) == nil {
		t.Fatalf("unsafe return_origin must fail validation")
	}
	badRef4 := makeRef("ref-bad4", "wf-p", "", "wf-c", 1)
	badRef4.VersionConstraint = "^2.0.0" // exact mode with mismatched constraint
	if validateSubworkflowReferenceForStore(badRef4) == nil {
		t.Fatalf("mismatched exact constraint must fail validation")
	}
	badCon := makeContract("wf-c", "1.0.0", 1)
	badCon.LifecycleState = LifecycleState("bogus")
	if validateWorkflowIOContractForStore(badCon) == nil {
		t.Fatalf("invalid lifecycle_state must fail validation")
	}
	badCon2 := makeContract("wf-c", "1.0.0", 1)
	badCon2.SupersededByVersion = "not-semver"
	if validateWorkflowIOContractForStore(badCon2) == nil {
		t.Fatalf("invalid superseded_by_version must fail validation")
	}
	if _, err := normalizeAndValidateParamSpecs([]SubworkflowParamSpec{{Name: "a", FunctionalType: FunctionalTypeString}, {Name: "a", FunctionalType: FunctionalTypeString}}, "inputs"); err == nil {
		t.Fatalf("duplicate param name must fail")
	}
	if _, err := normalizeAndValidateParamSpecs([]SubworkflowParamSpec{{Name: "a", FunctionalType: FunctionalType("bogus")}}, "inputs"); err == nil {
		t.Fatalf("invalid param functional type must fail")
	}
	if _, err := normalizeAndValidateFailureModes([]string{"../bad"}); err == nil {
		t.Fatalf("invalid failure mode must fail")
	}
	if _, err := normalizeAndValidateInputMappings([]SubworkflowInputMapping{
		{ParentSourceKind: SubworkflowSourceSecretRef, ParentFunctionalType: FunctionalTypeSecretRef, TargetSubworkflowInput: "k"},
	}); err == nil {
		t.Fatalf("secret-ref mapping without secret_ref_id must fail")
	}
	if _, err := normalizeAndValidateInputMappings([]SubworkflowInputMapping{
		{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "a", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "x"},
		{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "b", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "x"},
	}); err == nil {
		t.Fatalf("duplicate target input mapping must fail")
	}
	if _, err := normalizeAndValidateReturnMappings([]SubworkflowReturnMapping{
		{SubworkflowOutputName: "o", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "p", ParentTargetFunctionalType: FunctionalTypeString},
		{SubworkflowOutputName: "o", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "p", ParentTargetFunctionalType: FunctionalTypeString},
	}); err == nil {
		t.Fatalf("duplicate return mapping must fail")
	}
	if _, err := normalizeAndValidateFailurePropagation(SubworkflowFailurePropagation{
		Mode: FailurePropagationMapExplicit,
		FailureMappings: []SubworkflowFailureMapping{
			{SubworkflowFailureMode: "m1", ParentOutcomeCode: "c1"},
			{SubworkflowFailureMode: "m1", ParentOutcomeCode: "c2"},
		},
	}); err == nil {
		t.Fatalf("duplicate failure mapping must fail")
	}
	if (*WorkflowIOContractRecord)(nil).Clone() != nil || (*SubworkflowReference)(nil).Clone() != nil {
		t.Fatalf("nil Clone must return nil")
	}
}

// -------------------------------------------------------------------------
// 7. Service Branch Matrix (Contracts, Drift Diffs, Depth Limit, Step Binding, ReturnAuth)
// -------------------------------------------------------------------------

func TestCAPSTD024_ServiceBranchMatrix_ContractsDriftRecursionAndReturnAuth(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// Seed parent with 1 tool step + 1 subworkflow step pointing to wf-mchild@1.0.0
	f.seedWorkflow("wf-mparent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "n-tool", Kind: WorkflowNodeKindCondition, Label: "Cond", IsStartCandidate: true, OrderHint: 1},
		{NodeID: "n-sub", Kind: WorkflowNodeKindSubworkflow, Label: "Sub", IsTerminalCandidate: true, OrderHint: 2,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-mchild", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{{EdgeID: "e1", FromNodeID: "n-tool", ToNodeID: "n-sub", Kind: WorkflowEdgeKindRequired, Required: true}})
	f.seedWorkflow("wf-mchild", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-mchild-alt", "1.0.0", "env-prod", nil, nil)

	// 1. Store() accessor & nil service guards
	if f.subSvc.Store() == nil || (*SubworkflowCompositionService)(nil).Store() != nil {
		t.Fatalf("Store() accessor mismatch")
	}
	var nilSvc *SubworkflowCompositionService
	if _, e := nilSvc.InspectSubworkflowReference(ctx, f.authRead, InspectSubworkflowReferenceRequest{ReferenceID: "x"}); e == nil {
		t.Fatalf("nil service Inspect must fail")
	}
	if _, e := nilSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{ParentWorkflowID: "x", ReferencedWorkflowID: "y", PinnedVersion: "1.0.0", Reason: "r"}); e == nil {
		t.Fatalf("nil service Add must fail")
	}
	if _, e := f.subSvc.GetAuditTrail(ctx, f.authRead, "tenant-a", "wf-mparent", "bad\x00corr"); e == nil {
		t.Fatalf("control rune corrID must fail")
	}
	if _, e := f.subSvc.GetAuditTrail(ctx, f.authNoWF, "tenant-a", "wf-mparent", ""); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unauthorized GetAuditTrail must fail 403")
	}
	if _, e := f.subSvc.GetMetrics(ctx, f.authNoWF, "tenant-a", ""); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unauthorized GetMetrics must fail 403")
	}

	// 2. Register & update contract (rev 1 -> rev 2), test CAS errors, and diffWorkflowContracts breaking changes
	reg1, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild", BaseVersion: "1.0.0",
		Inputs:       []SubworkflowParamSpec{{Name: "a", FunctionalType: FunctionalTypeString, Required: true}, {Name: "b", FunctionalType: FunctionalTypeInteger}},
		Outputs:      []SubworkflowParamSpec{{Name: "o1", FunctionalType: FunctionalTypeString}, {Name: "o2", FunctionalType: FunctionalTypeBoolean}},
		FailureModes: []string{"timeout", "denied"},
		Reason:       "Create v1 contract",
	})
	if errEnv != nil || reg1.Contract.Revision != 1 {
		t.Fatalf("RegisterWorkflowIOContract v1: %v", errEnv)
	}
	// Missing expected_revision on update -> 409
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild", BaseVersion: "1.0.0", Reason: "no rev",
	}); e == nil || e.HTTPStatus != http.StatusConflict {
		t.Fatalf("update existing contract without rev must 409, got %v", e)
	}
	reg2, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild", BaseVersion: "1.0.0", ExpectedRevision: 1,
		Inputs:       []SubworkflowParamSpec{{Name: "a", FunctionalType: FunctionalTypeString, Required: true}, {Name: "b", FunctionalType: FunctionalTypeInteger}},
		Outputs:      []SubworkflowParamSpec{{Name: "o1", FunctionalType: FunctionalTypeString}, {Name: "o2", FunctionalType: FunctionalTypeBoolean}},
		FailureModes: []string{"timeout", "denied"},
		Reason:       "Update v1 contract to rev 2",
	})
	if errEnv != nil || reg2.Contract.Revision != 2 {
		t.Fatalf("RegisterWorkflowIOContract update rev 2: %v", errEnv)
	}

	// Supersede wf-mchild -> 2.0.0 with removed input b, changed type of a, removed output o2, changed type of o1 -> exercises ALL diffWorkflowContracts branches!
	ch1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-mchild", "1.0.0")
	_, _, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild", ExpectedRevision: ch1.Revision, NewBaseVersion: "2.0.0", Reason: "Bump to v2",
	})
	if supErr != nil {
		t.Fatalf("supersede wf-mchild: %v", supErr)
	}
	if _, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild", BaseVersion: "2.0.0", ExpectedRevision: 1,
		Inputs:  []SubworkflowParamSpec{{Name: "a", FunctionalType: FunctionalTypeInteger, Required: true}, {Name: "c", FunctionalType: FunctionalTypeString, Required: true}},
		Outputs: []SubworkflowParamSpec{{Name: "o1", FunctionalType: FunctionalTypeNumber}},
		Reason:  "Breaking v2 contract",
	}); errEnv != nil {
		t.Fatalf("register v2 contract: %v", errEnv)
	}

	// 3. StepNodeID mismatch checks (wrong kind, wrong ref_id, wrong pinned_version, missing node) + map-explicit unmapped failure
	for _, tc := range []struct {
		name string
		req  ValidateSubworkflowReferenceRequest
	}{
		{"wrong-kind", ValidateSubworkflowReferenceRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0", StepNodeID: "n-tool", ReferencedWorkflowID: "wf-mchild", PinnedVersion: "1.0.0"}},
		{"wrong-ref", ValidateSubworkflowReferenceRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0", StepNodeID: "n-sub", ReferencedWorkflowID: "wf-mchild-alt", PinnedVersion: "1.0.0"}},
		{"wrong-ver", ValidateSubworkflowReferenceRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0", StepNodeID: "n-sub", ReferencedWorkflowID: "wf-mchild", PinnedVersion: "2.0.0"}},
		{"missing-node", ValidateSubworkflowReferenceRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0", StepNodeID: "n-ghost", ReferencedWorkflowID: "wf-mchild", PinnedVersion: "1.0.0"}},
	} {
		asm, e := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, tc.req)
		if e != nil || asm.State != SubworkflowStateUnresolved {
			t.Fatalf("%s expected unresolved, got %+v err=%v", tc.name, asm, e)
		}
	}
	mapExpAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-mchild", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "a", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "a", Required: true}},
		FailurePropagation: &SubworkflowFailurePropagation{
			Mode: FailurePropagationMapExplicit, DefaultPropagate: false,
			FailureMappings: []SubworkflowFailureMapping{{SubworkflowFailureMode: "timeout", ParentOutcomeCode: "t", PropagateToParent: true}},
		},
	})
	if errEnv != nil || mapExpAsm.State != SubworkflowStateIncompatible || len(mapExpAsm.FailureFindings) == 0 {
		t.Fatalf("map-explicit unmapped failure mode must mark incompatible: %+v err=%v", mapExpAsm, errEnv)
	}

	// 4. Add + Update all mutable fields (StepNodeID, ReferencedWorkflowID, ConstraintMode, PinnedVersion, VersionConstraint, Clear* flags) + OpenSubworkflowOwner return_origin validation
	added, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0", StepNodeID: "n-sub",
		ReferencedWorkflowID: "wf-mchild", PinnedVersion: "1.0.0",
		InputMappings:  []SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "a", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "a", Required: true}},
		ReturnMappings: []SubworkflowReturnMapping{{SubworkflowOutputName: "o1", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "p1", ParentTargetFunctionalType: FunctionalTypeString}},
		FailurePropagation: SubworkflowFailurePropagation{
			Mode: FailurePropagationPropagate, DefaultPropagate: true,
			FailureMappings: []SubworkflowFailureMapping{{SubworkflowFailureMode: "timeout", ParentOutcomeCode: "t", PropagateToParent: true}},
		},
		Reason: "Initial add",
	})
	if errEnv != nil {
		t.Fatalf("add ref: %v", errEnv)
	}
	emptyStep := ""
	consStr := ">=1.0.0 <3.0.0"
	upd, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID, ExpectedRevision: added.Reference.Revision,
		StepNodeID: &emptyStep, ReferencedWorkflowID: "wf-mchild-alt", ConstraintMode: VersionConstraintModeConstraint,
		PinnedVersion: "1.0.0", VersionConstraint: &consStr,
		ClearInputMappings: true, ClearReturnMappings: true, ClearFailureMappings: true,
		Reason: "Update all fields & clear mappings",
	})
	if errEnv != nil || upd.Reference.StepNodeID != "" || upd.Reference.ReferencedWorkflowID != "wf-mchild-alt" || len(upd.Reference.InputMappings) != 0 {
		t.Fatalf("UpdateSubworkflowReference all fields: %+v err=%v", upd, errEnv)
	}
	// Update error paths: copy, auto_upgrade, rev=0, missing reason
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: upd.Reference.ReferenceID, ExpectedRevision: 2, CopySubworkflow: true, Reason: "x"}); e == nil {
		t.Fatalf("update copy_subworkflow must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: upd.Reference.ReferenceID, ExpectedRevision: 2, AutoUpgrade: true, Reason: "x"}); e == nil {
		t.Fatalf("update auto_upgrade must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: upd.Reference.ReferenceID, ExpectedRevision: 0, Reason: "x"}); e == nil {
		t.Fatalf("update rev 0 must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: upd.Reference.ReferenceID, ExpectedRevision: 2, Reason: ""}); e == nil {
		t.Fatalf("update blank reason must fail")
	}
	// OpenSubworkflowOwner return_origin checks (valid explicit, unauthorized, unsafe)
	if res, e := f.subSvc.OpenSubworkflowOwner(ctx, f.authRead, OpenSubworkflowOwnerRequest{TenantRef: "tenant-a", ReferenceID: upd.Reference.ReferenceID, ReturnOrigin: "/studio/workflows"}); e != nil || res.ReturnOrigin != "/studio/workflows" {
		t.Fatalf("OpenSubworkflowOwner explicit return: %+v err=%v", res, e)
	}
	if _, e := f.subSvc.OpenSubworkflowOwner(ctx, f.authRead, OpenSubworkflowOwnerRequest{TenantRef: "tenant-a", ReferenceID: upd.Reference.ReferenceID, ReturnOrigin: "//evil.test/x"}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("unsafe return_origin expected 400, got %v", e)
	}
	if _, e := f.subSvc.OpenSubworkflowOwner(ctx, f.authRead, OpenSubworkflowOwnerRequest{TenantRef: "tenant-a", ReferenceID: upd.Reference.ReferenceID, ReturnOrigin: "/settings/secrets"}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unauthorized return_origin expected 403, got %v", e)
	}
	// Deprecate without prior contract (creates fresh deprecated record) + error paths
	if _, e := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authRead, DeprecateWorkflowIOContractRequest{WorkflowID: "wf-mchild-alt", BaseVersion: "1.0.0", DeprecationReason: "denied"}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("deprecate without manage perms expected 403")
	}
	if _, e := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{WorkflowID: "wf-mchild-alt", BaseVersion: "1.0.0", SupersededByVersion: "0.9.0", DeprecationReason: "lower"}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("lower superseded_by_version expected 400")
	}
	depFresh, errEnv := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild-alt", BaseVersion: "1.0.0", DeprecationReason: "Fresh deprecation without prior contract",
	})
	if errEnv != nil || depFresh.Contract.LifecycleState != LifecycleStateDeprecated {
		t.Fatalf("fresh DeprecateWorkflowIOContract failed: %+v err=%v", depFresh, errEnv)
	}
	// Updating a deprecated contract via RegisterWorkflowIOContract must fail immutable-asset-mutation
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-mchild-alt", BaseVersion: "1.0.0", ExpectedRevision: 1, Reason: "blocked",
	}); e == nil || e.Code != ErrorCodeImmutableAssetMutation {
		t.Fatalf("registering over deprecated contract expected immutable-asset-mutation, got %v", e)
	}

	// 5. Depth limit > 16 chain -> depth-limit-exceeded
	for i := 0; i <= 18; i++ {
		f.seedWorkflow("wf-deep-"+string(rune('a'+i)), "1.0.0", "env-prod", nil, nil)
	}
	for i := 0; i < 18; i++ {
		if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
			TenantRef: "tenant-a", ParentWorkflowID: "wf-deep-" + string(rune('a'+i)), ParentBaseVersion: "1.0.0",
			ReferencedWorkflowID: "wf-deep-" + string(rune('a'+i+1)), PinnedVersion: "1.0.0", Reason: "deep chain",
		}); e != nil {
			t.Fatalf("deep chain %d: %v", i, e)
		}
	}
	deepAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-deep-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-deep-b", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || deepAsm.State != SubworkflowStateRecursionInvalid || deepAsm.RecursionReport.CycleKind != "depth-limit-exceeded" || !deepAsm.RecursionReport.TraversalTruncated {
		t.Fatalf("expected depth-limit-exceeded, got %+v err=%v", deepAsm.RecursionReport, errEnv)
	}

	// 6. MarshalJSON invariant verification on ALL remaining DTOs
	for _, obj := range []any{
		SubworkflowInspectResult{Reference: upd.Reference, Assessment: *upd.Assessment},
		SubworkflowListResult{ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0"},
		SubworkflowCandidatesResult{ParentWorkflowID: "wf-mparent", ParentBaseVersion: "1.0.0"},
		SubworkflowMutationResult{Reference: upd.Reference},
		WorkflowIOContractResult{Contract: depFresh.Contract},
		OpenSubworkflowOwnerResult{ReferenceID: upd.Reference.ReferenceID},
		SubworkflowUpdateDrift{PinnedVersion: "1.0.0"},
	} {
		if b, err := json.Marshal(obj); err != nil || len(b) == 0 {
			t.Fatalf("MarshalJSON failed for %T: %v", obj, err)
		}
	}
}

// -------------------------------------------------------------------------
// 8. HTTP JSON/HTML Error Paths & Indexed Form Slots Coverage
// -------------------------------------------------------------------------

func TestCAPSTD024_HTTP_ErrorPaths_JSONEndpoints_And_FormSlots(t *testing.T) {
	f := newSubworkflowFixture(t)
	f.seedWorkflow("wf-e-parent", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-e-child", "1.0.0", "env-prod", nil, nil)

	csrf := f.fetchCSRF("wf-e-parent", f.tokFull)

	// 1. JSON paths on all 10 routes (success + env error + service error)
	rReg := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/contracts/register", f.tokFull, csrf, map[string]any{
		"workflow_id": "wf-e-child", "base_version": "1.0.0",
		"inputs":  []map[string]any{{"name": "host", "functional_type": "string", "required": true}},
		"outputs": []map[string]any{{"name": "out", "functional_type": "string"}},
		"reason":  "json register",
	}, nil)
	if rReg.Code != http.StatusOK {
		t.Fatalf("JSON contracts/register: %d %s", rReg.Code, rReg.Body.String())
	}
	rAdd := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/add", f.tokFull, csrf, map[string]any{
		"parent_workflow_id": "wf-e-parent", "parent_base_version": "1.0.0",
		"referenced_workflow_id": "wf-e-child", "pinned_version": "1.0.0",
		"failure_mode": "propagate", "default_propagate": true,
		"input_mappings": []map[string]any{{"parent_source_kind": "workflow-input", "parent_source_ref": "h", "parent_functional_type": "string", "target_subworkflow_input": "host", "required": true}},
		"reason":         "json add",
	}, nil)
	if rAdd.Code != http.StatusCreated {
		t.Fatalf("JSON add: %d %s", rAdd.Code, rAdd.Body.String())
	}
	var addOut struct {
		Reference struct {
			ReferenceID string `json:"reference_id"`
			Revision    uint64 `json:"revision"`
		} `json:"reference"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addOut)
	refID := addOut.Reference.ReferenceID

	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/inspect", f.tokFull, csrf, map[string]any{"reference_id": refID}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON inspect: %d", r.Code)
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/candidates", f.tokFull, csrf, map[string]any{"parent_workflow_id": "wf-e-parent"}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON candidates: %d", r.Code)
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/validate", f.tokFull, csrf, map[string]any{"parent_workflow_id": "wf-e-parent", "referenced_workflow_id": "wf-e-child", "pinned_version": "1.0.0", "failure_mode": "propagate", "default_propagate": true}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON validate: %d", r.Code)
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/open-ref", f.tokFull, csrf, map[string]any{"reference_id": refID}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON open-ref: %d", r.Code)
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/update", f.tokFull, csrf, map[string]any{"reference_id": refID, "expected_revision": 1, "failure_mode": "propagate", "default_propagate": true, "reason": "json update"}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON update: %d %s", r.Code, r.Body.String())
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/contracts/deprecate", f.tokFull, csrf, map[string]any{"workflow_id": "wf-e-child", "base_version": "1.0.0", "expected_revision": 1, "superseded_by_version": "2.0.0", "deprecation_reason": "json dep"}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON deprecate: %d %s", r.Code, r.Body.String())
	}
	// HTML inline list + HTML inspect with drift banner + HTML validate with block reasons
	listVals := url.Values{"_csrf": {csrf}, "_ui_flow": {"prg"}, "parent_workflow_id": {"wf-e-parent"}}
	if r := f.doForm("/studio/workflows/subworkflows/list", f.tokFull, listVals, nil); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-subworkflow-list="true"`) {
		t.Fatalf("HTML list expected 200, got %d %s", r.Code, r.Body.String())
	}
	inspVals := url.Values{"_csrf": {csrf}, "_ui_flow": {"prg"}, "parent_workflow_id": {"wf-e-parent"}, "reference_id": {refID}}
	if r := f.doForm("/studio/workflows/subworkflows/inspect", f.tokFull, inspVals, nil); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-update-drift="true"`) {
		t.Fatalf("HTML inspect drift expected 200, got %d %s", r.Code, r.Body.String())
	}
	valVals := url.Values{"_csrf": {csrf}, "_ui_flow": {"prg"}, "parent_workflow_id": {"wf-e-parent"}, "referenced_workflow_id": {"wf-e-parent"}, "pinned_version": {"1.0.0"}}
	if r := f.doForm("/studio/workflows/subworkflows/validate", f.tokFull, valVals, nil); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `recursion`) {
		t.Fatalf("HTML validate recursion expected 200, got %d %s", r.Code, r.Body.String())
	}
	if r := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/remove", f.tokFull, csrf, map[string]any{"reference_id": refID, "expected_revision": 2, "reason": "json remove"}, nil); r.Code != http.StatusOK {
		t.Fatalf("JSON remove: %d %s", r.Code, r.Body.String())
	}

	// 2. Unauthorized environment_id & missing resource error responses across all 10 routes
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/studio/workflows/subworkflows/inspect", map[string]any{"environment_id": "env-staging", "reference_id": "x"}},
		{"/studio/workflows/subworkflows/list", map[string]any{"environment_id": "env-staging", "parent_workflow_id": "wf-e-parent"}},
		{"/studio/workflows/subworkflows/candidates", map[string]any{"environment_id": "env-staging", "parent_workflow_id": "wf-e-parent"}},
		{"/studio/workflows/subworkflows/validate", map[string]any{"environment_id": "env-staging", "reference_id": "x"}},
		{"/studio/workflows/subworkflows/open-ref", map[string]any{"environment_id": "env-staging", "reference_id": "x"}},
		{"/studio/workflows/subworkflows/add", map[string]any{"environment_id": "env-staging", "parent_workflow_id": "wf-e-parent", "referenced_workflow_id": "wf-e-child", "pinned_version": "1.0.0", "reason": "r"}},
		{"/studio/workflows/subworkflows/update", map[string]any{"environment_id": "env-staging", "reference_id": "x", "expected_revision": 1, "reason": "r"}},
		{"/studio/workflows/subworkflows/remove", map[string]any{"environment_id": "env-staging", "reference_id": "x", "expected_revision": 1, "reason": "r"}},
		{"/studio/workflows/subworkflows/contracts/register", map[string]any{"environment_id": "env-staging", "workflow_id": "wf-e-child", "reason": "r"}},
		{"/studio/workflows/subworkflows/contracts/deprecate", map[string]any{"environment_id": "env-staging", "workflow_id": "wf-e-child", "base_version": "1.0.0", "deprecation_reason": "r"}},
	} {
		if r := f.doJSON(http.MethodPost, tc.path, f.tokFull, csrf, tc.body, nil); r.Code != http.StatusForbidden {
			t.Fatalf("bad env on %s expected 403, got %d", tc.path, r.Code)
		}
	}
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/studio/workflows/subworkflows/inspect", map[string]any{"reference_id": "missing"}},
		{"/studio/workflows/subworkflows/list", map[string]any{"parent_workflow_id": "missing"}},
		{"/studio/workflows/subworkflows/candidates", map[string]any{"parent_workflow_id": "missing"}},
		{"/studio/workflows/subworkflows/validate", map[string]any{"reference_id": "missing"}},
		{"/studio/workflows/subworkflows/open-ref", map[string]any{"reference_id": "missing"}},
		{"/studio/workflows/subworkflows/add", map[string]any{"parent_workflow_id": "missing", "referenced_workflow_id": "wf-e-child", "pinned_version": "1.0.0", "reason": "r"}},
		{"/studio/workflows/subworkflows/update", map[string]any{"reference_id": "missing", "expected_revision": 1, "reason": "r"}},
		{"/studio/workflows/subworkflows/remove", map[string]any{"reference_id": "missing", "expected_revision": 1, "reason": "r"}},
		{"/studio/workflows/subworkflows/contracts/register", map[string]any{"workflow_id": "missing", "reason": "r"}},
		{"/studio/workflows/subworkflows/contracts/deprecate", map[string]any{"workflow_id": "missing", "base_version": "1.0.0", "deprecation_reason": "r"}},
	} {
		if r := f.doJSON(http.MethodPost, tc.path, f.tokFull, csrf, tc.body, nil); r.Code != http.StatusNotFound {
			t.Fatalf("missing resource on %s expected 404, got %d %s", tc.path, r.Code, r.Body.String())
		}
	}

	// 3. Exercise all optional & invalid indexed HTML form slots in http_session.go
	richForm := url.Values{
		"_csrf": {csrf}, "_ui_flow": {"prg"},
		"parent_workflow_id": {"wf-e-parent"}, "referenced_workflow_id": {"wf-e-child"}, "pinned_version": {"1.0.0"}, "reason": {"rich form"},
		"inmap_0_secret_ref_id": {"sec-01"}, "inmap_0_type": {"secret_ref"}, "inmap_0_target": {"k"}, "inmap_0_sensitive": {"true"}, "inmap_0_description": {"key"},
		"retmap_0_output": {"out"}, "retmap_0_output_type": {"string"}, "retmap_0_parent_ref": {"p"}, "retmap_0_parent_type": {"string"}, "retmap_0_required": {"true"}, "retmap_0_sensitive": {"false"}, "retmap_0_description": {"ret"},
		"failmap_0_mode": {"timeout"}, "failmap_0_outcome": {"fb"}, "failmap_0_propagate": {"false"}, "failmap_0_fallback_node": {"start"}, "failmap_0_note": {"note"},
	}
	if r := f.doForm("/studio/workflows/subworkflows/add", f.tokFull, richForm, nil); r.Code != http.StatusSeeOther {
		t.Fatalf("rich indexed form add expected 303, got %d %s", r.Code, r.Body.String())
	}
	richCon := url.Values{
		"_csrf": {csrf}, "_ui_flow": {"prg"}, "workflow_id": {"wf-e-parent"}, "base_version": {"1.0.0"}, "reason": {"rich contract"},
		"io_in_0_name": {"p0"}, "io_in_0_type": {"string"}, "io_in_0_required": {"true"}, "io_in_0_sensitive": {"true"}, "io_in_0_has_default": {"false"}, "io_in_0_description": {"desc"},
		"io_out_0_name": {"o0"}, "io_out_0_type": {"string"}, "io_out_0_required": {"false"}, "io_out_0_sensitive": {"false"}, "io_out_0_has_default": {"true"}, "io_out_0_description": {"odesc"},
	}
	if r := f.doForm("/studio/workflows/subworkflows/contracts/register", f.tokFull, richCon, nil); r.Code != http.StatusSeeOther {
		t.Fatalf("rich contract form expected 303, got %d %s", r.Code, r.Body.String())
	}
	for _, badKV := range [][2]string{
		{"inmap_bad", "x"}, {"inmap_0_unknown", "x"}, {"inmap_0_required", "notbool"}, {"inmap_0_sensitive", "notbool"},
		{"retmap_bad", "x"}, {"retmap_0_unknown", "x"}, {"retmap_0_required", "notbool"}, {"retmap_0_sensitive", "notbool"},
		{"failmap_bad", "x"}, {"failmap_0_unknown", "x"}, {"failmap_0_propagate", "notbool"},
		{"io_in_bad", "x"}, {"io_in_0_unknown", "x"}, {"io_in_0_required", "notbool"}, {"io_in_0_sensitive", "notbool"}, {"io_in_0_has_default", "notbool"},
	} {
		bv := url.Values{"_csrf": {csrf}, "parent_workflow_id": {"wf-e-parent"}, badKV[0]: {badKV[1]}}
		if r := f.doForm("/studio/workflows/subworkflows/add", f.tokFull, bv, nil); r.Code != http.StatusBadRequest {
			t.Fatalf("bad form slot %s=%s expected 400, got %d", badKV[0], badKV[1], r.Code)
		}
	}
}

// -------------------------------------------------------------------------
// 9. Validation Guards, Bounds, Retired Lifecycles & Cross-Scope Matrix
// -------------------------------------------------------------------------

func TestCAPSTD024_ValidationGuards_And_ErrorMatrix(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	f.seedWorkflow("wf-g-parent", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-g-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-g-staging", "1.0.0", "env-staging", nil, nil)

	// 1. requireRead / requireManage error branches (canceled ctx, wrong tenant, wrong env, bad corrID)
	if _, e := f.subSvc.ListSubworkflowReferences(canceledCtx, f.authRead, ListSubworkflowReferencesRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent"}); e == nil {
		t.Fatalf("canceled ctx must fail")
	}
	if _, e := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{TenantRef: "tenant-other", ParentWorkflowID: "wf-g-parent"}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("wrong tenant must fail 403")
	}
	if _, e := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{TenantRef: "tenant-a", EnvironmentID: "env-staging", ParentWorkflowID: "wf-g-parent"}); e == nil || e.HTTPStatus != http.StatusForbidden {
		t.Fatalf("wrong env must fail 403")
	}
	if _, e := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{TenantRef: "tenant-a", ParentWorkflowID: "../bad"}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("bad parent_workflow_id must fail 400")
	}
	if _, e := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReturnOrigin: "//evil.test"}); e == nil || e.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("bad return_origin must fail 400")
	}
	if _, e := f.subSvc.InspectSubworkflowReference(ctx, f.authRead, InspectSubworkflowReferenceRequest{TenantRef: "tenant-a", ReferenceID: "../bad"}); e == nil {
		t.Fatalf("bad reference_id must fail")
	}

	// 2. SelectReusableSubworkflows error & filter branches (invalid ID, bad query, bad constraint, version_constraint filtering, deprecated filtering)
	if _, e := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{TenantRef: "tenant-a", ParentWorkflowID: "../bad"}); e == nil {
		t.Fatalf("bad parent_workflow_id must fail")
	}
	if _, e := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", Query: "bad\x00q"}); e == nil {
		t.Fatalf("control rune query must fail")
	}
	if _, e := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", VersionConstraint: "*"}); e == nil {
		t.Fatalf("wildcard constraint must fail")
	}
	if _, e := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReturnOrigin: "//evil.test"}); e == nil {
		t.Fatalf("bad return_origin must fail")
	}
	if res, e := f.subSvc.SelectReusableSubworkflows(ctx, f.authRead, SelectReusableSubworkflowsRequest{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", VersionConstraint: "^1.0.0", Query: "no-match-xyz"}); e != nil || res.UIState != "empty" {
		t.Fatalf("empty candidate filter mismatch: %+v err=%v", res, e)
	}

	// 3. ValidateSubworkflowReference negative input matrix
	for _, req := range []ValidateSubworkflowReferenceRequest{
		{TenantRef: "tenant-a", ReferenceID: "../bad"},
		{TenantRef: "tenant-a", ParentWorkflowID: "../bad", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "../bad", PinnedVersion: "1.0.0"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-missing", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "not-semver"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintMode("bogus")},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintModeConstraint, VersionConstraint: "*"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintModeExact, VersionConstraint: "^2.0.0"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", StepNodeID: "../bad"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", InputMappings: []SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceKind("bad")}}},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ReturnMappings: []SubworkflowReturnMapping{{SubworkflowOutputName: "../bad"}}},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", FailurePropagation: &SubworkflowFailurePropagation{Mode: FailurePropagationMode("bad")}},
	} {
		if _, e := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, req); e == nil {
			t.Fatalf("expected error for ValidateSubworkflowReference(%+v)", req)
		}
	}

	// 4. AddSubworkflowReference negative input matrix
	for _, req := range []AddSubworkflowReferenceRequest{
		{TenantRef: "tenant-a", ParentWorkflowID: "../bad", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "../bad", PinnedVersion: "1.0.0", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", Reason: ""},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "bad", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintMode("bad"), Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintModeConstraint, VersionConstraint: "*", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ConstraintMode: VersionConstraintModeExact, VersionConstraint: "^2.0.0", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", StepNodeID: "../bad", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ReferenceID: "../bad", Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", InputMappings: []SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceKind("bad")}}, Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ReturnMappings: []SubworkflowReturnMapping{{SubworkflowOutputName: "../bad"}}, Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", FailurePropagation: SubworkflowFailurePropagation{Mode: FailurePropagationMode("bad")}, Reason: "r"},
		{TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", ReturnOrigin: "//evil.test", Reason: "r"},
	} {
		if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, req); e == nil {
			t.Fatalf("expected error for AddSubworkflowReference(%+v)", req)
		}
	}

	// 5. RegisterWorkflowIOContract & DeprecateWorkflowIOContract negative input matrices
	for _, req := range []RegisterWorkflowIOContractRequest{
		{TenantRef: "tenant-a", WorkflowID: "../bad", Reason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", Reason: ""},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", Inputs: []SubworkflowParamSpec{{Name: "../bad", FunctionalType: FunctionalTypeString}}, Reason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", Outputs: []SubworkflowParamSpec{{Name: "../bad", FunctionalType: FunctionalTypeString}}, Reason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", FailureModes: []string{"../bad"}, Reason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", ExpectedRevision: 5, Reason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", ReturnOrigin: "//evil.test", Reason: "r"},
	} {
		if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, req); e == nil {
			t.Fatalf("expected error for RegisterWorkflowIOContract(%+v)", req)
		}
	}
	for _, req := range []DeprecateWorkflowIOContractRequest{
		{TenantRef: "tenant-a", WorkflowID: "../bad", BaseVersion: "1.0.0", DeprecationReason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", BaseVersion: "bad", DeprecationReason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", BaseVersion: "1.0.0", DeprecationReason: ""},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", BaseVersion: "1.0.0", SupersededByVersion: "bad", DeprecationReason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", BaseVersion: "1.0.0", ExpectedRevision: 5, DeprecationReason: "r"},
		{TenantRef: "tenant-a", WorkflowID: "wf-g-child", BaseVersion: "1.0.0", ReturnOrigin: "//evil.test", DeprecationReason: "r"},
	} {
		if _, e := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, req); e == nil {
			t.Fatalf("expected error for DeprecateWorkflowIOContract(%+v)", req)
		}
	}

	// 6. RemoveSubworkflowReference negative input matrix + UpdateSubworkflowReference invalid fields
	added, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-g-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", Reason: "seed",
	})
	if errEnv != nil {
		t.Fatalf("seed ref: %v", errEnv)
	}
	for _, req := range []RemoveSubworkflowReferenceRequest{
		{TenantRef: "tenant-a", ReferenceID: "../bad", ExpectedRevision: 1, Reason: "r"},
		{TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 0, Reason: "r"},
		{TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, Reason: ""},
		{TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, Reason: "bad\x00r"},
		{TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, ReturnOrigin: "//evil.test", Reason: "r"},
	} {
		if _, e := f.subSvc.RemoveSubworkflowReference(ctx, f.authFull, req); e == nil {
			t.Fatalf("expected error for RemoveSubworkflowReference(%+v)", req)
		}
	}
	badStep := "../bad"
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, StepNodeID: &badStep, Reason: "r"}); e == nil {
		t.Fatalf("bad step_node_id on update must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, ReferencedWorkflowID: "../bad", Reason: "r"}); e == nil {
		t.Fatalf("bad referenced_workflow_id on update must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, PinnedVersion: "bad", Reason: "r"}); e == nil {
		t.Fatalf("bad pinned_version on update must fail")
	}
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{ReferenceID: added.Reference.ReferenceID, ExpectedRevision: 1, ConstraintMode: VersionConstraintMode("bad"), Reason: "r"}); e == nil {
		t.Fatalf("bad constraint_mode on update must fail")
	}

	// 7. Store & normalizer direct field error branches (max counts, bad fields, retired contract incompatibility)
	over65 := make([]SubworkflowParamSpec, 65)
	if _, err := normalizeAndValidateParamSpecs(over65, "inputs"); err == nil {
		t.Fatalf(">64 params must fail")
	}
	over33 := make([]string, 33)
	if _, err := normalizeAndValidateFailureModes(over33); err == nil {
		t.Fatalf(">32 failure modes must fail")
	}
	if _, err := normalizeAndValidateInputMappings(make([]SubworkflowInputMapping, 65)); err == nil {
		t.Fatalf(">64 input mappings must fail")
	}
	if _, err := normalizeAndValidateInputMappings([]SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "../bad", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "a"}}); err == nil {
		t.Fatalf("bad parent_source_ref must fail")
	}
	if _, err := normalizeAndValidateInputMappings([]SubworkflowInputMapping{{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "a", ParentFunctionalType: FunctionalType("bad"), TargetSubworkflowInput: "a"}}); err == nil {
		t.Fatalf("bad parent_functional_type must fail")
	}
	if _, err := normalizeAndValidateReturnMappings(make([]SubworkflowReturnMapping, 65)); err == nil {
		t.Fatalf(">64 return mappings must fail")
	}
	if _, err := normalizeAndValidateReturnMappings([]SubworkflowReturnMapping{{SubworkflowOutputName: "o", SubworkflowFunctionalType: FunctionalType("bad"), ParentTargetRef: "p", ParentTargetFunctionalType: FunctionalTypeString}}); err == nil {
		t.Fatalf("bad return functional type must fail")
	}
	if _, err := normalizeAndValidateFailurePropagation(SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, FailureMappings: make([]SubworkflowFailureMapping, 33)}); err == nil {
		t.Fatalf(">32 failure mappings must fail")
	}
	if _, err := normalizeAndValidateFailurePropagation(SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, FailureMappings: []SubworkflowFailureMapping{{SubworkflowFailureMode: "../bad", ParentOutcomeCode: "c"}}}); err == nil {
		t.Fatalf("bad failure mode must fail")
	}
	if _, err := normalizeAndValidateFailurePropagation(SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, FailureMappings: []SubworkflowFailureMapping{{SubworkflowFailureMode: "m", ParentOutcomeCode: "../bad"}}}); err == nil {
		t.Fatalf("bad parent_outcome_code must fail")
	}
	if _, err := normalizeAndValidateFailurePropagation(SubworkflowFailurePropagation{Mode: FailurePropagationPropagate, FailureMappings: []SubworkflowFailureMapping{{SubworkflowFailureMode: "m", ParentOutcomeCode: "c", FallbackStepNodeID: "../bad"}}}); err == nil {
		t.Fatalf("bad fallback_step_node_id must fail")
	}

	// Retired contract in store -> incompatible state
	retiredCon := &WorkflowIOContractRecord{
		TenantID: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-g-child", BaseVersion: "1.0.0",
		LifecycleState: LifecycleStateRetired, Revision: 1, CreatedBy: "t", CreatedAt: f.now, UpdatedBy: "t", UpdatedAt: f.now,
	}
	if err := f.refStore.UpsertContract(ctx, retiredCon, 0); err != nil {
		t.Fatalf("seed retired contract: %v", err)
	}
	retAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: added.Reference.ReferenceID,
	})
	if errEnv != nil || retAsm.State != SubworkflowStateIncompatible || !retAsm.ReadinessBlocked {
		t.Fatalf("retired child contract must yield incompatible, got %+v err=%v", retAsm, errEnv)
	}

	// Inbound consumer cross-env filtering (PermissionFilteredConsumers > 0)
	stagingAuth := NewAuthContext("staging-user", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage).
		WithEnvironment("env-staging", "env-staging")
	if _, e := f.subSvc.AddSubworkflowReference(ctx, stagingAuth, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", ParentWorkflowID: "wf-g-staging", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-g-child", PinnedVersion: "1.0.0", Reason: "staging ref to child",
	}); e != nil {
		t.Fatalf("staging add ref: %v", e)
	}
	listChild, errEnv := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-g-child",
	})
	if errEnv != nil || listChild.PermissionFilteredConsumers < 1 {
		t.Fatalf("expected PermissionFilteredConsumers >= 1 for hidden staging consumer, got %+v err=%v", listChild, errEnv)
	}
	// OpenSubworkflowOwner on staging ref from prod caller -> anti-oracle 404
	if _, e := f.subSvc.OpenSubworkflowOwner(ctx, f.authRead, OpenSubworkflowOwnerRequest{TenantRef: "tenant-a", ReferenceID: "nonexistent"}); e == nil || e.HTTPStatus != http.StatusNotFound {
		t.Fatalf("missing OpenSubworkflowOwner must 404")
	}
}

// -------------------------------------------------------------------------
// 10. L2 Round 1 Remediation Regressions (P1-1, P1-2, P2-1, P3-1)
// -------------------------------------------------------------------------

func TestCAPSTD024_L2Round1RemediationRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// --- P1-1a: Diamond cross-version cycle via memoized shared node ---
	// Graph: P@1 -> A@1 -> {B@1, C@1}; B@1 -> D@1 -> C@2; C@1 -> D@1.
	// B@1 is explored first, memoizing D@1 as reaching {D, C}. When C@1 later visits D@1 while C is on stack,
	// memoization MUST NOT short-circuit and MUST detect transitive-cross-version-cycle C@1 -> D@1 -> C@2.
	for _, id := range []string{"wf-xv-p", "wf-xv-a", "wf-xv-b", "wf-xv-c", "wf-xv-d"} {
		f.seedWorkflow(id, "1.0.0", "env-prod", nil, nil)
	}
	// Add C@1 -> D@1 before superseding C to 2.0.0 (since superseding freezes C@1 as immutable)
	for _, edge := range [][4]string{
		{"wf-xv-a", "1.0.0", "wf-xv-b", "1.0.0"},
		{"wf-xv-a", "1.0.0", "wf-xv-c", "1.0.0"},
		{"wf-xv-b", "1.0.0", "wf-xv-d", "1.0.0"},
		{"wf-xv-c", "1.0.0", "wf-xv-d", "1.0.0"},
	} {
		if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
			TenantRef: "tenant-a", ParentWorkflowID: edge[0], ParentBaseVersion: edge[1],
			ReferencedWorkflowID: edge[2], PinnedVersion: edge[3], Reason: "xv diamond edge",
		}); e != nil {
			t.Fatalf("add %s->%s: %v", edge[0], edge[2], e)
		}
	}
	cV1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-xv-c", "1.0.0")
	if _, _, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-xv-c", ExpectedRevision: cV1.Revision, NewBaseVersion: "2.0.0", Reason: "Seed C@2",
	}); supErr != nil {
		t.Fatalf("supersede wf-xv-c: %v", supErr)
	}
	// Remove carried-over C@2 -> D@1 reference so C@2 is a leaf (testing diamond memo bypass specifically on C@1 -> D@1 -> C@2)
	cV2Refs, _ := f.refStore.ListReferencesByParent(ctx, "tenant-a", "wf-xv-c", "2.0.0")
	for _, r := range cV2Refs {
		if _, e := f.subSvc.RemoveSubworkflowReference(ctx, f.authFull, RemoveSubworkflowReferenceRequest{
			TenantRef: "tenant-a", ReferenceID: r.ReferenceID, ExpectedRevision: r.Revision, Reason: "Make C@2 leaf for diamond cycle test",
		}); e != nil {
			t.Fatalf("remove carried-over C@2 ref: %v", e)
		}
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-xv-d", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-xv-c", PinnedVersion: "2.0.0", Reason: "xv diamond edge D->C@2",
	}); e != nil {
		t.Fatalf("add wf-xv-d->wf-xv-c@2: %v", e)
	}
	xvAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-xv-p", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-xv-a", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || xvAsm.State != SubworkflowStateRecursionInvalid || !xvAsm.ReadinessBlocked ||
		xvAsm.RecursionReport.CycleKind != "transitive-cross-version-cycle" || len(xvAsm.RecursionReport.Cycles) == 0 {
		t.Fatalf("P1-1a expected transitive-cross-version-cycle through memoized shared node, got %+v err=%v", xvAsm, errEnv)
	}

	// --- P1-1b: Shallow-then-deep shared node must still enforce maxSubworkflowRecursionDepth (16) ---
	// Graph: R@1 -> A@1 -> {B@1 (shallow), C0@1 -> C1 -> ... -> C8 (deep)}; both B@1 and C8@1 -> S0@1 -> S1 -> ... -> S9.
	// Via B@1: depth(S0)=3, maxHeight(S0)=9 => 12 <= 16 (cached!).
	// Via C8@1: depth(S0)=11, depth+maxHeight=20 > 16 => MUST fail closed with depth-limit-exceeded!
	for _, id := range []string{"wf-dp-r", "wf-dp-a", "wf-dp-b"} {
		f.seedWorkflow(id, "1.0.0", "env-prod", nil, nil)
	}
	for i := 0; i <= 8; i++ {
		f.seedWorkflow(fmt.Sprintf("wf-dp-c%d", i), "1.0.0", "env-prod", nil, nil)
	}
	for i := 0; i <= 9; i++ {
		f.seedWorkflow(fmt.Sprintf("wf-dp-s%d", i), "1.0.0", "env-prod", nil, nil)
	}
	addDep := func(p, c string) {
		if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
			TenantRef: "tenant-a", ParentWorkflowID: p, ParentBaseVersion: "1.0.0",
			ReferencedWorkflowID: c, PinnedVersion: "1.0.0", Reason: "depth edge",
		}); e != nil {
			t.Fatalf("add %s->%s: %v", p, c, e)
		}
	}
	addDep("wf-dp-a", "wf-dp-b")
	addDep("wf-dp-a", "wf-dp-c0")
	addDep("wf-dp-b", "wf-dp-s0")
	for i := 0; i < 8; i++ {
		addDep(fmt.Sprintf("wf-dp-c%d", i), fmt.Sprintf("wf-dp-c%d", i+1))
	}
	addDep("wf-dp-c8", "wf-dp-s0")
	for i := 0; i < 9; i++ {
		addDep(fmt.Sprintf("wf-dp-s%d", i), fmt.Sprintf("wf-dp-s%d", i+1))
	}
	dpAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-dp-r", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-dp-a", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || dpAsm.State != SubworkflowStateRecursionInvalid || !dpAsm.ReadinessBlocked ||
		dpAsm.RecursionReport.CycleKind != "depth-limit-exceeded" || !dpAsm.RecursionReport.TraversalTruncated {
		t.Fatalf("P1-1b expected depth-limit-exceeded on shallow-then-deep shared node, got %+v err=%v", dpAsm, errEnv)
	}

	// --- P1-1c: Transitive unresolved hop must fail closed (unresolved + ReadinessBlocked) ---
	f.seedWorkflow("wf-tu-p", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-tu-mid", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-tu-mid", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-tu-ghost", PinnedVersion: "1.0.0", Reason: "dangling transitive ref",
	}); e != nil {
		t.Fatalf("add mid->ghost: %v", e)
	}
	tuAsm, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-tu-p", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-tu-mid", PinnedVersion: "1.0.0",
	})
	if errEnv != nil || tuAsm.State != SubworkflowStateUnresolved || !tuAsm.ReadinessBlocked || len(tuAsm.RecursionReport.TransitiveUnresolvedRef) == 0 {
		t.Fatalf("P1-1c expected transitive unresolved hop to fail closed as unresolved, got %+v err=%v", tuAsm, errEnv)
	}

	// --- P1-2: Anti-oracle for cross-env direct target with refs & ImpactedParentReferences filtering ---
	f.seedWorkflow("wf-or-prod", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-or-target", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-or-stg-a", "1.0.0", "env-staging", nil, nil)
	f.seedWorkflow("wf-or-stg-b", "1.0.0", "env-staging", nil, nil)
	stagingAuth := NewAuthContext("staging-admin", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-staging", "env-staging")
	// Give wf-or-stg-a an outgoing stored reference in env-staging, AND a staging parent referencing wf-or-target
	if _, e := f.subSvc.AddSubworkflowReference(ctx, stagingAuth, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", ParentWorkflowID: "wf-or-stg-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-or-stg-b", PinnedVersion: "1.0.0", Reason: "staging internal ref",
	}); e != nil {
		t.Fatalf("seed staging internal ref: %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, stagingAuth, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", ParentWorkflowID: "wf-or-stg-b", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-or-target", PinnedVersion: "1.0.0", Reason: "staging consumer of prod target",
	}); e != nil {
		t.Fatalf("seed staging consumer: %v", e)
	}
	// Anti-oracle check: prod caller validating wf-or-stg-a MUST get identical empty TransitiveUnresolvedRef as nonexistent wf
	orMissing, e1 := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-or-prod", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-or-does-not-exist", PinnedVersion: "1.0.0",
	})
	orForeign, e2 := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-or-prod", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-or-stg-a", PinnedVersion: "1.0.0",
	})
	if e1 != nil || e2 != nil ||
		len(orMissing.RecursionReport.TransitiveUnresolvedRef) != 0 ||
		len(orForeign.RecursionReport.TransitiveUnresolvedRef) != 0 ||
		orMissing.State != orForeign.State ||
		strings.Join(orMissing.BlockReasons, "|") != strings.Join(orForeign.BlockReasons, "|") {
		t.Fatalf("P1-2 anti-oracle violation: missing=%+v foreign=%+v", orMissing, orForeign)
	}
	// ImpactedParentReferences on RegisterWorkflowIOContract & DeprecateWorkflowIOContract must exclude hidden env-staging consumer
	regOr, errEnv := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-or-target", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{{Name: "k", FunctionalType: FunctionalTypeString}}, Reason: "register prod contract",
	})
	if errEnv != nil || regOr.ImpactedParentReferences != 0 {
		t.Fatalf("P1-2 RegisterWorkflowIOContract leaked hidden env-staging consumer: impacted=%d err=%v", regOr.ImpactedParentReferences, errEnv)
	}
	depOr, errEnv := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-or-target", BaseVersion: "1.0.0", ExpectedRevision: regOr.Contract.Revision,
		DeprecationReason: "deprecate prod contract",
	})
	if errEnv != nil || depOr.ImpactedParentReferences != 0 {
		t.Fatalf("P1-2 DeprecateWorkflowIOContract leaked hidden env-staging consumer: impacted=%d err=%v", depOr.ImpactedParentReferences, errEnv)
	}

	// --- P2-1: valid-for-review requires childGraph structurally-valid AND !RestrictedRead ---
	f.seedWorkflow("wf-vr-parent", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-vr-parent", BaseVersion: "1.0.0", Reason: "empty parent contract",
	}); e != nil {
		t.Fatalf("register wf-vr-parent contract: %v", e)
	}
	// Create an empty child workflow (0 nodes => WorkflowGraphStateEmpty)
	if _, _, e := f.graphSvc.CreateWorkflowGraph(ctx, f.authFull, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-vr-empty-child",
		Name: "wf-vr-empty-child", DisplayName: "Empty Child", BaseVersion: "1.0.0",
		Owner: Owner{OwnerID: "designer-024", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Nodes: nil, Reason: "Seed empty child graph",
	}); e != nil {
		t.Fatalf("seed empty child graph: %v", e)
	}
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-vr-empty-child", BaseVersion: "1.0.0", Reason: "empty child contract",
	}); e != nil {
		t.Fatalf("register empty child contract: %v", e)
	}
	vrEmpty, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-vr-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-vr-empty-child", PinnedVersion: "1.0.0",
		MarkedForReview: true, Reason: "empty child review check",
	})
	if errEnv != nil || vrEmpty.Assessment.State != SubworkflowStateIncompatible || !vrEmpty.Assessment.ReadinessBlocked || vrEmpty.Assessment.ValidForReview {
		t.Fatalf("P2-1 / Codex R4 empty child graph MUST block readiness (incompatible) and not reach valid-for-review, got %+v err=%v", vrEmpty.Assessment, errEnv)
	}
	// Disabled-path child (1 active + 1 connected disabled node -> structurally ready disabled-path, not structurally-valid) reaches compatible, NOT valid-for-review!
	f.seedWorkflow("wf-vr-dis-child", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "n-active", Kind: WorkflowNodeKindCondition, Label: "Active", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1},
		{NodeID: "n-off", Kind: WorkflowNodeKindCondition, Label: "Disabled", Disabled: true, OrderHint: 2},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e-act-off", FromNodeID: "n-active", ToNodeID: "n-off", Kind: WorkflowEdgeKindOptional},
	})
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-vr-dis-child", BaseVersion: "1.0.0", Reason: "disabled-path child contract",
	}); e != nil {
		t.Fatalf("register disabled-path child contract: %v", e)
	}
	vrDis, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-vr-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-vr-dis-child", PinnedVersion: "1.0.0",
		MarkedForReview: true, Reason: "disabled-path child review check",
	})
	if errEnv != nil || vrDis.Assessment.State != SubworkflowStateCompatible || vrDis.Assessment.ReadinessBlocked || vrDis.Assessment.ValidForReview {
		t.Fatalf("P2-1 disabled-path child must stay compatible (not valid-for-review), got %+v err=%v", vrDis.Assessment, errEnv)
	}
	// Structurally-valid child reaches valid-for-review for full reader, but stays compatible for caller lacking PermCmdrStudioVersionRead
	f.seedWorkflow("wf-vr-valid-child", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-vr-valid-child", BaseVersion: "1.0.0", Reason: "valid child contract",
	}); e != nil {
		t.Fatalf("register valid child contract: %v", e)
	}
	vrValid, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-vr-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-vr-valid-child", PinnedVersion: "1.0.0",
		MarkedForReview: true, Reason: "valid child review check",
	})
	if errEnv != nil || vrValid.Assessment.State != SubworkflowStateValidForReview || !vrValid.Assessment.ValidForReview {
		t.Fatalf("expected valid-for-review for full reader, got %+v err=%v", vrValid.Assessment, errEnv)
	}
	vrRestricted, errEnv := f.subSvc.InspectSubworkflowReference(ctx, f.authReadNoV, InspectSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: vrValid.Reference.ReferenceID,
	})
	if errEnv != nil || !vrRestricted.Assessment.RestrictedRead || vrRestricted.Assessment.State != SubworkflowStateCompatible || vrRestricted.Assessment.ValidForReview {
		t.Fatalf("P2-1 restricted reader must NOT receive valid-for-review, got %+v err=%v", vrRestricted.Assessment, errEnv)
	}

	// --- P3-1: subworkflow-update HTML form preserves selected state for acknowledge_deprecated & marked_for_review ---
	ackTrue := true
	markTrue := true
	if _, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: vrValid.Reference.ReferenceID, ExpectedRevision: vrValid.Reference.Revision,
		AcknowledgeDeprecated: &ackTrue, MarkedForReview: &markTrue, Reason: "set both flags true",
	}); errEnv != nil {
		t.Fatalf("set both flags true: %v", errEnv)
	}
	getHTML := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-vr-parent", nil)
	getHTML.Header.Set("Authorization", "Bearer "+f.tokFull)
	getHTML.Header.Set("Accept", "text/html")
	recHTML := httptest.NewRecorder()
	f.handler.ServeHTTP(recHTML, getHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET wf-vr-parent HTML: %d", recHTML.Code)
	}
	bodyStr := recHTML.Body.String()
	// Isolate the specific subworkflow-update form for vrValid.Reference.ReferenceID
	updFormRe := regexp.MustCompile(`(?s)<form[^>]*data-form="subworkflow-update"[^>]*>.*?</form>`)
	formHTML := ""
	for _, fm := range updFormRe.FindAllString(bodyStr, -1) {
		if strings.Contains(fm, `name="reference_id" value="`+vrValid.Reference.ReferenceID+`"`) {
			formHTML = fm
			break
		}
	}
	if formHTML == "" {
		t.Fatalf("rendered HTML missing subworkflow-update form for %s", vrValid.Reference.ReferenceID)
	}
	if !strings.Contains(formHTML, `name="acknowledge_deprecated"><option value="false">No</option><option value="true" selected>Yes</option>`) ||
		!strings.Contains(formHTML, `name="marked_for_review"><option value="false">No</option><option value="true" selected>Yes</option>`) {
		t.Fatalf("P3-1 update form did not preserve selected=true options: %s", formHTML)
	}
	// Submit extracted form without touching the selects -> both flags must remain true!
	actUpd, valsUpd := extractSubworkflowFormValues(t, formHTML, "subworkflow-update")
	valsUpd.Set("reason", "Preserve booleans via browser submit")
	recUpd := f.doForm(actUpd, f.tokFull, valsUpd, nil)
	if recUpd.Code != http.StatusSeeOther {
		t.Fatalf("PRG submit update expected 303, got %d %s", recUpd.Code, recUpd.Body.String())
	}
	afterRef, err := f.refStore.GetReference(ctx, "tenant-a", vrValid.Reference.ReferenceID)
	if err != nil || !afterRef.AcknowledgeDeprecated || !afterRef.MarkedForReview {
		t.Fatalf("P3-1 submitting rendered form silently cleared flags: %+v err=%v", afterRef, err)
	}
}

// -------------------------------------------------------------------------
// 11. Codex PR #294 Remediation Regressions (P1 Parent Readiness Gate & P2 Contract Edit Form)
// -------------------------------------------------------------------------

func TestCAPSTD024_CodexPR294RemediationRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// --- Codex P1a: Incompatible stored subworkflow reference blocks parent /studio/workflows/graphs/validate ---
	f.seedWorkflow("wf-cx-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-cx-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-sub", Kind: WorkflowNodeKindSubworkflow, Label: "Invoke Child", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-cx-child", PinnedVersion: "1.0.0"}},
	}, nil)

	// Register parent & child contracts
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:   "tenant-a",
		WorkflowID:  "wf-cx-parent",
		BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "host", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "flag", FunctionalType: FunctionalTypeBoolean, Required: false},
		},
		Reason: "Seed parent contract",
	}); e != nil {
		t.Fatalf("register parent contract: %v", e)
	}
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:   "tenant-a",
		WorkflowID:  "wf-cx-child",
		BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true},
		},
		Outputs: []SubworkflowParamSpec{
			{Name: "verdict", FunctionalType: FunctionalTypeString, Required: true},
		},
		FailureModes: []string{"timeout"},
		Reason:       "Seed child contract with required host_id",
	}); e != nil {
		t.Fatalf("register child contract: %v", e)
	}

	// Even BEFORE an explicit SubworkflowReference exists, the parent's WorkflowNodeKindSubworkflow step node
	// lacks the required host_id mapping -> parent validation MUST block readiness!
	valUnlinked, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cx-parent", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valUnlinked.ReadyForDownstream || !valUnlinked.ReadinessBlocked || valUnlinked.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("Codex P1a (unlinked step node missing required input) must block parent readiness: %+v err=%v", valUnlinked, errEnv)
	}

	// Add stored SubworkflowReference with wrong functional type (boolean instead of string) -> HTTP /studio/workflows/graphs/validate MUST reject readiness!
	addBad, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cx-parent", ParentBaseVersion: "1.0.0",
		StepNodeID: "step-sub", ReferencedWorkflowID: "wf-cx-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "flag", ParentFunctionalType: FunctionalTypeBoolean, TargetSubworkflowInput: "host_id", Required: true},
		},
		Reason: "Add incompatible mapping",
	})
	if errEnv != nil {
		t.Fatalf("add incompatible ref: %v", errEnv)
	}
	csrf := f.fetchCSRF("wf-cx-parent", f.tokFull)
	recBadVal := f.doJSON(http.MethodPost, "/studio/workflows/graphs/validate", f.tokFull, csrf, map[string]any{
		"workflow_id":  "wf-cx-parent",
		"base_version": "1.0.0",
	}, nil)
	if recBadVal.Code != http.StatusOK {
		t.Fatalf("POST /studio/workflows/graphs/validate status=%d body=%s", recBadVal.Code, recBadVal.Body.String())
	}
	var badResp WorkflowGraphValidationAssessment
	if err := json.Unmarshal(recBadVal.Body.Bytes(), &badResp); err != nil {
		t.Fatalf("unmarshal validate response: %v", err)
	}
	if badResp.ReadyForDownstream || !badResp.ReadinessBlocked || badResp.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("Codex P1a HTTP /studio/workflows/graphs/validate approved incompatible subworkflow ref: %+v", badResp)
	}

	// Fix mapping -> parent /studio/workflows/graphs/validate MUST now report ReadyForDownstream=true, structurally-valid!
	updGood, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: addBad.Reference.ReferenceID, ExpectedRevision: addBad.Reference.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "host", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_id", Required: true},
		},
		Reason: "Fix host_id type to string",
	})
	if errEnv != nil {
		t.Fatalf("fix mapping: %v", errEnv)
	}
	recGoodVal := f.doJSON(http.MethodPost, "/studio/workflows/graphs/validate", f.tokFull, csrf, map[string]any{
		"workflow_id":  "wf-cx-parent",
		"base_version": "1.0.0",
	}, nil)
	var goodResp WorkflowGraphValidationAssessment
	_ = json.Unmarshal(recGoodVal.Body.Bytes(), &goodResp)
	if !goodResp.ReadyForDownstream || goodResp.ReadinessBlocked || goodResp.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("Codex P1a expected ReadyForDownstream=true after fixing mapping, got %+v", goodResp)
	}

	// --- Codex P1b: Unacknowledged deprecated subworkflow blocks parent readiness; explicit ack unblocks ---
	if _, e := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cx-child", BaseVersion: "1.0.0", ExpectedRevision: 1,
		DeprecationReason: "Deprecated v1",
	}); e != nil {
		t.Fatalf("deprecate child: %v", e)
	}
	valDep, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cx-parent", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valDep.ReadyForDownstream || !valDep.ReadinessBlocked {
		t.Fatalf("Codex P1b unacknowledged deprecated ref must block parent readiness: %+v err=%v", valDep, errEnv)
	}
	ackTrue := true
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: updGood.Reference.ReferenceID, ExpectedRevision: updGood.Reference.Revision,
		AcknowledgeDeprecated: &ackTrue, Reason: "Acknowledge deprecated child",
	}); e != nil {
		t.Fatalf("ack deprecated: %v", e)
	}
	valAck, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cx-parent", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valAck.ReadyForDownstream || valAck.ReadinessBlocked {
		t.Fatalf("Codex P1b acknowledged deprecated ref should unblock parent readiness: %+v err=%v", valAck, errEnv)
	}

	// --- Codex P1c: Multi-hop transitive recursion cycle blocks parent /studio/workflows/graphs/validate as cycle-invalid ---
	f.seedWorkflow("wf-cyc-p", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-cyc-a", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-cyc-b", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "back-p", Kind: WorkflowNodeKindSubworkflow, Label: "Back to P", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-cyc-p", PinnedVersion: "1.0.0"}},
	}, nil)
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cyc-p", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-cyc-a", PinnedVersion: "1.0.0", Reason: "P->A",
	}); e != nil {
		t.Fatalf("add P->A: %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cyc-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-cyc-b", PinnedVersion: "1.0.0", Reason: "A->B",
	}); e != nil {
		t.Fatalf("add A->B: %v", e)
	}
	recCycVal := f.doJSON(http.MethodPost, "/studio/workflows/graphs/validate", f.tokFull, csrf, map[string]any{
		"workflow_id":  "wf-cyc-p",
		"base_version": "1.0.0",
	}, nil)
	var cycResp WorkflowGraphValidationAssessment
	_ = json.Unmarshal(recCycVal.Body.Bytes(), &cycResp)
	if cycResp.ReadyForDownstream || !cycResp.ReadinessBlocked || cycResp.GraphState != WorkflowGraphStateCycleInvalid || len(cycResp.Cycles) == 0 {
		t.Fatalf("Codex P1c transitive cycle must block parent /studio/workflows/graphs/validate as cycle-invalid: %+v", cycResp)
	}

	// --- Codex P2: Contract edit form preserves all existing multi-param inputs, outputs, attributes & failure modes ---
	f.seedWorkflow("wf-cx-contract", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef:   "tenant-a",
		WorkflowID:  "wf-cx-contract",
		BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "host_id", FunctionalType: FunctionalTypeString, Required: true, Sensitive: false, HasExplicitDefault: false, Description: "Target host identifier"},
			{Name: "api_secret", FunctionalType: FunctionalTypeSecretRef, Required: true, Sensitive: true, HasExplicitDefault: true, Description: "Opaque secret reference"},
		},
		Outputs: []SubworkflowParamSpec{
			{Name: "verdict", FunctionalType: FunctionalTypeEnum, Required: true, Sensitive: false, HasExplicitDefault: false, Description: "Triage outcome"},
			{Name: "raw_trace", FunctionalType: FunctionalTypeObject, Required: false, Sensitive: true, HasExplicitDefault: false, Description: "Sensitive trace payload"},
		},
		FailureModes: []string{"timeout", "denied"},
		Reason:       "Seed multi-parameter contract",
	}); e != nil {
		t.Fatalf("seed multi-param contract: %v", e)
	}

	// Render GET /studio/workflows/wf-cx-contract HTML and extract the live contract edit form
	getCon := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-cx-contract", nil)
	getCon.Header.Set("Authorization", "Bearer "+f.tokFull)
	getCon.Header.Set("Accept", "text/html")
	recCon := httptest.NewRecorder()
	f.handler.ServeHTTP(recCon, getCon)
	if recCon.Code != http.StatusOK {
		t.Fatalf("GET wf-cx-contract HTML: %d", recCon.Code)
	}
	actCon, valsCon := extractSubworkflowFormValues(t, recCon.Body.String(), "subworkflow-contract-register")
	// Stored params & failure modes are normalized in deterministic alphabetical order
	if valsCon.Get("io_in_0_name") != "api_secret" || valsCon.Get("io_in_0_type") != string(FunctionalTypeSecretRef) ||
		valsCon.Get("io_in_0_sensitive") != "true" || valsCon.Get("io_in_0_has_default") != "true" ||
		valsCon.Get("io_in_0_description") != "Opaque secret reference" ||
		valsCon.Get("io_in_1_name") != "host_id" || valsCon.Get("io_in_1_description") != "Target host identifier" ||
		valsCon.Get("io_out_0_name") != "raw_trace" || valsCon.Get("io_out_0_type") != string(FunctionalTypeObject) ||
		valsCon.Get("io_out_0_sensitive") != "true" ||
		valsCon.Get("io_out_1_name") != "verdict" || valsCon.Get("io_out_1_type") != string(FunctionalTypeEnum) ||
		valsCon.Get("failure_modes") != "denied,timeout" {
		t.Fatalf("Codex P2 rendered edit form did not preserve stored contract values: %+v", valsCon)
	}

	// Edit ONLY failure_modes and append a 3rd input in the blank trailing slot (io_in_2_*); do NOT touch slots 0..1!
	valsCon.Set("failure_modes", "timeout,denied,rate_limited")
	valsCon.Set("io_in_2_name", "region")
	valsCon.Set("io_in_2_type", "string")
	valsCon.Set("io_in_2_required", "false")
	valsCon.Set("reason", "Add rate_limited failure mode and optional region input")
	recEdit := f.doForm(actCon, f.tokFull, valsCon, nil)
	if recEdit.Code != http.StatusSeeOther || !strings.Contains(recEdit.Header().Get("Location"), "notice=subworkflow-contract-registered") {
		t.Fatalf("Codex P2 PRG edit expected 303, got %d loc=%s body=%s", recEdit.Code, recEdit.Header().Get("Location"), recEdit.Body.String())
	}
	storedCon, err := f.refStore.GetContract(ctx, "tenant-a", "wf-cx-contract", "1.0.0")
	if err != nil || storedCon == nil {
		t.Fatalf("GetContract after edit: %v", err)
	}
	if storedCon.Revision != 2 || len(storedCon.Inputs) != 3 || len(storedCon.Outputs) != 2 || len(storedCon.FailureModes) != 3 {
		t.Fatalf("Codex P2 partial edit lost fields: rev=%d in=%+v out=%+v fm=%+v", storedCon.Revision, storedCon.Inputs, storedCon.Outputs, storedCon.FailureModes)
	}
	// Verify every preserved attribute on api_secret and raw_trace (note normalizeAndValidateParamSpecs sorts by Name!)
	byIn := map[string]SubworkflowParamSpec{}
	for _, p := range storedCon.Inputs {
		byIn[p.Name] = p
	}
	if sec := byIn["api_secret"]; sec.FunctionalType != FunctionalTypeSecretRef || !sec.Required || !sec.Sensitive || !sec.HasExplicitDefault || sec.Description != "Opaque secret reference" {
		t.Fatalf("Codex P2 api_secret attributes were reset: %+v", sec)
	}
	if h := byIn["host_id"]; h.FunctionalType != FunctionalTypeString || !h.Required || h.Sensitive || h.Description != "Target host identifier" {
		t.Fatalf("Codex P2 host_id attributes were reset: %+v", h)
	}
	if reg := byIn["region"]; reg.FunctionalType != FunctionalTypeString || reg.Required {
		t.Fatalf("Codex P2 appended region input mismatch: %+v", reg)
	}
	byOut := map[string]SubworkflowParamSpec{}
	for _, p := range storedCon.Outputs {
		byOut[p.Name] = p
	}
	if rt := byOut["raw_trace"]; rt.FunctionalType != FunctionalTypeObject || !rt.Sensitive || rt.Description != "Sensitive trace payload" {
		t.Fatalf("Codex P2 raw_trace output attributes were reset: %+v", rt)
	}
	if vd := byOut["verdict"]; vd.FunctionalType != FunctionalTypeEnum || !vd.Required || vd.Description != "Triage outcome" {
		t.Fatalf("Codex P2 verdict output attributes were reset: %+v", vd)
	}
}

// -------------------------------------------------------------------------
// 12. Codex Round 2 Remediation Regressions (Missing Contract Blocking, Parent Contract Validation, Transitive A->B->C)
// -------------------------------------------------------------------------

func TestCAPSTD024_CodexRound2RemediationRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// --- 1. Missing child I/O contract MUST block readiness on both subworkflow & parent validation ---
	f.seedWorkflow("wf-r2-p", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-p", BaseVersion: "1.0.0", Reason: "register parent contract",
	}); e != nil {
		t.Fatalf("register wf-r2-p contract: %v", e)
	}
	f.seedWorkflow("wf-r2-noc", "1.0.0", "env-prod", nil, nil)
	noConAdd, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-r2-p", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-r2-noc", PinnedVersion: "1.0.0", Reason: "ref child without contract",
	})
	if errEnv != nil || noConAdd.Assessment.State != SubworkflowStateIncompatible || noConAdd.Assessment.Compatible || !noConAdd.Assessment.ReadinessBlocked {
		t.Fatalf("R2-P1 missing child contract must yield incompatible + ReadinessBlocked: %+v err=%v", noConAdd, errEnv)
	}
	pValNoCon, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-p", BaseVersion: "1.0.0",
	})
	if errEnv != nil || pValNoCon.ReadyForDownstream || !pValNoCon.ReadinessBlocked {
		t.Fatalf("R2-P1 parent validation must block when child contract is missing: %+v err=%v", pValNoCon, errEnv)
	}
	// Registering empty child contract unblocks both!
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-noc", BaseVersion: "1.0.0", Reason: "register child contract",
	}); e != nil {
		t.Fatalf("register wf-r2-noc contract: %v", e)
	}
	pValWithCon, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-p", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !pValWithCon.ReadyForDownstream || pValWithCon.ReadinessBlocked {
		t.Fatalf("R2-P1 parent validation should unblock once child contract registered: %+v err=%v", pValWithCon, errEnv)
	}

	// --- 2. Validate workflow-input & parent-output mappings against actual parent I/O contract ---
	f.seedWorkflow("wf-r2-parent", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-r2-child", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-child", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "count", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "token", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true},
		},
		Outputs: []SubworkflowParamSpec{
			{Name: "secret_out", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true},
		},
		Reason: "seed child contract",
	}); e != nil {
		t.Fatalf("register wf-r2-child: %v", e)
	}
	// 2a. Parent has NO contract -> workflow-input mapping MUST fail closed (missing-parent-io-contract)
	asmNoParentCon, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-r2-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-r2-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "n", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count", Required: true},
			{ParentSourceKind: SubworkflowSourceSecretRef, SecretRefID: "sec-1", ParentFunctionalType: FunctionalTypeSecretRef, TargetSubworkflowInput: "token", Required: true, Sensitive: true},
		},
	})
	if errEnv != nil || asmNoParentCon.State != SubworkflowStateIncompatible || !asmNoParentCon.ReadinessBlocked {
		t.Fatalf("R2-P2a missing parent contract must block workflow-input mapping: %+v err=%v", asmNoParentCon, errEnv)
	}

	// Register parent contract: `str_in` (string), `num_in` (integer), `plain_in` (string, sensitive=false), `sens_in` (string, sensitive=true); output `pub_out` (string, sensitive=false)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r2-parent", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "str_in", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "num_in", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "plain_in", FunctionalType: FunctionalTypeString, Required: true, Sensitive: false},
			{Name: "sens_in", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true},
		},
		Outputs: []SubworkflowParamSpec{
			{Name: "pub_out", FunctionalType: FunctionalTypeString, Required: true, Sensitive: false},
			{Name: "int_out", FunctionalType: FunctionalTypeInteger, Required: true, Sensitive: true},
		},
		Reason: "seed parent contract",
	}); e != nil {
		t.Fatalf("register wf-r2-parent: %v", e)
	}

	// 2b. Nonexistent parent input OR spoofed type (`str_in` declared string, claimed integer!) OR sensitivity downgrade MUST fail closed!
	asmSpoof, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-r2-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-r2-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "str_in", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count", Required: true},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "plain_in", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "token", Required: true, Sensitive: true},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "secret_out", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "pub_out", ParentTargetFunctionalType: FunctionalTypeString, Sensitive: true},
		},
	})
	if errEnv != nil || asmSpoof.State != SubworkflowStateIncompatible || !asmSpoof.ReadinessBlocked || len(asmSpoof.InputFindings) < 2 || len(asmSpoof.ReturnFindings) < 1 {
		t.Fatalf("R2-P2b spoofed parent input type / sensitivity downgrade / output sensitivity downgrade must fail: %+v err=%v", asmSpoof, errEnv)
	}
	// Unknown parent input + sensitive parent input bound with sensitive=false + parent output type mismatch
	asmUnknown, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-r2-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-r2-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "does_not_exist", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count", Required: true},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "sens_in", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "token", Required: true, Sensitive: false},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "secret_out", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "int_out", ParentTargetFunctionalType: FunctionalTypeString, Sensitive: true},
		},
	})
	if errEnv != nil || asmUnknown.State != SubworkflowStateIncompatible || len(asmUnknown.InputFindings) < 2 || len(asmUnknown.ReturnFindings) < 1 {
		t.Fatalf("R2-P2c unknown parent input / sensitive-parent-input-downgrade / parent-output-type-mismatch must fail: %+v err=%v", asmUnknown, errEnv)
	}
	// Valid exact parent->child bindings succeed!
	asmValid, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-r2-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-r2-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "num_in", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count", Required: true},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "sens_in", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "token", Required: true, Sensitive: true},
		},
	})
	if errEnv != nil || asmValid.State != SubworkflowStateCompatible || asmValid.ReadinessBlocked {
		t.Fatalf("R2-P2d valid parent->child bindings should be compatible: %+v err=%v", asmValid, errEnv)
	}

	// --- 3. Live transitive A -> B -> C child composition evaluation (never relies on stale B.GraphState!) ---
	for _, id := range []string{"wf-tr-a", "wf-tr-b", "wf-tr-c"} {
		f.seedWorkflow(id, "1.0.0", "env-prod", nil, nil)
		if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
			TenantRef: "tenant-a", WorkflowID: id, BaseVersion: "1.0.0",
			Inputs: []SubworkflowParamSpec{{Name: "item_id", FunctionalType: FunctionalTypeString, Required: true}},
			Reason: "seed transitive contract " + id,
		}); e != nil {
			t.Fatalf("register %s: %v", id, e)
		}
	}
	refAB, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-tr-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-tr-b", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "item_id", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "item_id", Required: true},
		},
		Reason: "link A->B",
	})
	if errEnv != nil || refAB.Assessment.ReadinessBlocked {
		t.Fatalf("initial A->B should be compatible: %+v err=%v", refAB, errEnv)
	}
	// Now add an INCOMPATIBLE B -> C reference (missing required item_id!) WITHOUT modifying B's stored WorkflowGraphRecord!
	refBC, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-tr-b", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-tr-c", PinnedVersion: "1.0.0",
		Reason: "link B->C missing required item_id",
	})
	if errEnv != nil || !refBC.Assessment.ReadinessBlocked {
		t.Fatalf("expected B->C incompatible: %+v err=%v", refBC, errEnv)
	}
	// Confirm B's stored GraphState is STILL cached as structurally-valid, yet validating A->B AND A's graph MUST block readiness!
	bStored, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-tr-b", "1.0.0")
	if bStored.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("expected cached B GraphState=structurally-valid, got %s", bStored.GraphState)
	}
	valAB, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: refAB.Reference.ReferenceID,
	})
	if errEnv != nil || valAB.State != SubworkflowStateIncompatible || !valAB.ReadinessBlocked {
		t.Fatalf("R2-P1b ValidateSubworkflowReference(A->B) MUST fail closed when B->C is incompatible: %+v err=%v", valAB, errEnv)
	}
	valAGraph, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tr-a", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valAGraph.ReadyForDownstream || !valAGraph.ReadinessBlocked || valAGraph.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("R2-P1b ValidateWorkflowGraph(A) MUST fail closed when nested B->C is incompatible: %+v err=%v", valAGraph, errEnv)
	}
	// Fix B -> C mapping -> BOTH A->B and A's graph immediately recover to compatible / ReadyForDownstream=true!
	updBC, errEnv := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: refBC.Reference.ReferenceID, ExpectedRevision: refBC.Reference.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "item_id", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "item_id", Required: true},
		},
		Reason: "fix B->C mapping",
	})
	if errEnv != nil || updBC.Assessment.ReadinessBlocked {
		t.Fatalf("expected B->C fixed: %+v err=%v", updBC, errEnv)
	}
	valAGood, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tr-a", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valAGood.ReadyForDownstream || valAGood.ReadinessBlocked || valAGood.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("R2-P1b ValidateWorkflowGraph(A) should unblock after B->C fixed: %+v err=%v", valAGood, errEnv)
	}
	// Deprecating C blocks A transitively until B acknowledges deprecation!
	if _, e := f.subSvc.DeprecateWorkflowIOContract(ctx, f.authFull, DeprecateWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tr-c", BaseVersion: "1.0.0", ExpectedRevision: 1,
		DeprecationReason: "Deprecate C",
	}); e != nil {
		t.Fatalf("deprecate C: %v", e)
	}
	valADep, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tr-a", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valADep.ReadyForDownstream || !valADep.ReadinessBlocked {
		t.Fatalf("R2-P1b unacknowledged deprecated C must transitively block A: %+v err=%v", valADep, errEnv)
	}
	ack := true
	if _, e := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: updBC.Reference.ReferenceID, ExpectedRevision: updBC.Reference.Revision,
		AcknowledgeDeprecated: &ack, Reason: "Ack deprecated C on B->C",
	}); e != nil {
		t.Fatalf("ack B->C deprecated: %v", e)
	}
	valAAck, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tr-a", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valAAck.ReadyForDownstream || valAAck.ReadinessBlocked {
		t.Fatalf("R2-P1b acknowledged B->C deprecation should unblock A: %+v err=%v", valAAck, errEnv)
	}

	// --- 4. Codex R3 P2: Independent per-call-site validation when two step nodes call the same child version ---
	f.seedWorkflow("wf-cs-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-cs-mid", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "call-1", Kind: WorkflowNodeKindSubworkflow, Label: "First Child Call", IsStartCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-cs-child", PinnedVersion: "1.0.0"}},
		{NodeID: "call-2", Kind: WorkflowNodeKindSubworkflow, Label: "Second Child Call", IsTerminalCandidate: true, OrderHint: 2,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-cs-child", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e-c1-c2", FromNodeID: "call-1", ToNodeID: "call-2", Kind: WorkflowEdgeKindRequired, Required: true},
	})
	f.seedWorkflow("wf-cs-top", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "call-mid", Kind: WorkflowNodeKindSubworkflow, Label: "Call Mid", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-cs-mid", PinnedVersion: "1.0.0"}},
	}, nil)
	for _, id := range []string{"wf-cs-child", "wf-cs-mid", "wf-cs-top"} {
		if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
			TenantRef: "tenant-a", WorkflowID: id, BaseVersion: "1.0.0",
			Inputs: []SubworkflowParamSpec{{Name: "item_id", FunctionalType: FunctionalTypeString, Required: true}},
			Reason: "seed call-site contract " + id,
		}); e != nil {
			t.Fatalf("register %s: %v", id, e)
		}
	}
	// Bind top -> mid (call-mid) AND bind ONLY call-1 (leaving call-2 unbound!)
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cs-top", ParentBaseVersion: "1.0.0",
		StepNodeID: "call-mid", ReferencedWorkflowID: "wf-cs-mid", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "item_id", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "item_id", Required: true},
		},
		Reason: "bind top->mid",
	}); e != nil {
		t.Fatalf("bind top->mid: %v", e)
	}
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cs-mid", ParentBaseVersion: "1.0.0",
		StepNodeID: "call-1", ReferencedWorkflowID: "wf-cs-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "item_id", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "item_id", Required: true},
		},
		Reason: "bind only call-1",
	}); e != nil {
		t.Fatalf("bind call-1: %v", e)
	}
	// Both direct parent (wf-cs-mid) AND transitive grandparent (wf-cs-top) MUST block readiness while call-2 is unbound!
	valMidUnbound, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-mid", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valMidUnbound.ReadyForDownstream || !valMidUnbound.ReadinessBlocked {
		t.Fatalf("Codex R3 P2 direct parent MUST block when second call site call-2 is unbound: %+v err=%v", valMidUnbound, errEnv)
	}
	valTopUnbound, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-top", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valTopUnbound.ReadyForDownstream || !valTopUnbound.ReadinessBlocked {
		t.Fatalf("Codex R3 P2 transitive parent MUST block when nested second call site call-2 is unbound: %+v err=%v", valTopUnbound, errEnv)
	}
	// Now bind call-2 validly -> BOTH mid AND top immediately become ready!
	if _, e := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-cs-mid", ParentBaseVersion: "1.0.0",
		StepNodeID: "call-2", ReferencedWorkflowID: "wf-cs-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "item_id", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "item_id", Required: true},
		},
		Reason: "bind call-2",
	}); e != nil {
		t.Fatalf("bind call-2: %v", e)
	}
	valMidBound, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-mid", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valMidBound.ReadyForDownstream || valMidBound.ReadinessBlocked {
		t.Fatalf("Codex R3 P2 direct parent should unblock once call-2 bound: %+v err=%v", valMidBound, errEnv)
	}
	valTopBound, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-top", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valTopBound.ReadyForDownstream || valTopBound.ReadinessBlocked {
		t.Fatalf("Codex R3 P2 transitive parent should unblock once nested call-2 bound: %+v err=%v", valTopBound, errEnv)
	}

	// --- 5. Codex R4 P2 #1: SupersedeWorkflowGraph preserves parent subworkflow references & I/O contract in new draft ---
	midV1, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-cs-mid", "1.0.0")
	supMid, nextMid, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-mid", ExpectedRevision: midV1.Revision,
		NewBaseVersion: "2.0.0", Reason: "Bump parent with subworkflow references to v2",
	})
	if supErr != nil || supMid.BaseVersion != "1.0.0" || nextMid.BaseVersion != "2.0.0" {
		t.Fatalf("Codex R4 supersede wf-cs-mid: sup=%+v next=%+v err=%v", supMid, nextMid, supErr)
	}
	// Old v1.0.0 references & contract remain preserved intact AND v2.0.0 inherits both call-1 and call-2 + parent I/O contract!
	v1Refs, _ := f.refStore.ListReferencesByParent(ctx, "tenant-a", "wf-cs-mid", "1.0.0")
	v2Refs, _ := f.refStore.ListReferencesByParent(ctx, "tenant-a", "wf-cs-mid", "2.0.0")
	v2Con, v2ConErr := f.refStore.GetContract(ctx, "tenant-a", "wf-cs-mid", "2.0.0")
	if len(v1Refs) != 2 || len(v2Refs) != 2 || v2ConErr != nil || v2Con == nil || len(v2Con.Inputs) != 1 || v2Con.Inputs[0].Name != "item_id" {
		t.Fatalf("Codex R4 supersede must preserve v1 refs (%d) and carry over v2 refs (%d) + contract (%+v, err=%v)", len(v1Refs), len(v2Refs), v2Con, v2ConErr)
	}
	// Validate the new v2.0.0 draft directly -> MUST report ReadyForDownstream=true immediately with all mappings intact!
	valMidV2, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-cs-mid", BaseVersion: "2.0.0",
	})
	if errEnv != nil || !valMidV2.ReadyForDownstream || valMidV2.ReadinessBlocked || valMidV2.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("Codex R4 superseded v2.0.0 parent draft should validate ready with carried-over composition: %+v err=%v", valMidV2, errEnv)
	}

	// --- 6. Codex R4 P2 #2: Structurally unready children (empty & unreachable-candidate) block parent readiness ---
	f.seedWorkflow("wf-ur-parent", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-ur-parent", BaseVersion: "1.0.0", Reason: "empty parent contract",
	}); e != nil {
		t.Fatalf("register wf-ur-parent contract: %v", e)
	}
	f.seedWorkflow("wf-ur-child", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "start-ok", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1},
		{NodeID: "orphan-dead", Kind: WorkflowNodeKindCondition, Label: "Unreachable", OrderHint: 2},
	}, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-ur-child", BaseVersion: "1.0.0", Reason: "contract on unreachable child",
	}); e != nil {
		t.Fatalf("register wf-ur-child contract: %v", e)
	}
	urAdd, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-ur-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-ur-child", PinnedVersion: "1.0.0", Reason: "ref unreachable child",
	})
	if errEnv != nil || urAdd.Assessment.State != SubworkflowStateIncompatible || !urAdd.Assessment.ReadinessBlocked {
		t.Fatalf("Codex R4 unreachable-candidate child MUST yield incompatible + ReadinessBlocked: %+v err=%v", urAdd.Assessment, errEnv)
	}
	valUrParent, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-ur-parent", BaseVersion: "1.0.0",
	})
	if errEnv != nil || valUrParent.ReadyForDownstream || !valUrParent.ReadinessBlocked {
		t.Fatalf("Codex R4 parent referencing unreachable-candidate child MUST block readiness: %+v err=%v", valUrParent, errEnv)
	}
}

// -------------------------------------------------------------------------
// 13. Codex Round 5 Remediation Regressions (Atomic Supersede Carry-Over + HTML Mapping Forms)
// -------------------------------------------------------------------------

type faultInjectSubworkflowRefStore struct {
	SubworkflowRefStore
	failCarryOver bool
}

func (s *faultInjectSubworkflowRefStore) CarryOverParentVersion(ctx context.Context, tenantID, workflowID, newBaseVersion string, contract *WorkflowIOContractRecord, refs []*SubworkflowReference) error {
	if s.failCarryOver {
		return fmt.Errorf("injected composition store write failure")
	}
	return s.SubworkflowRefStore.CarryOverParentVersion(ctx, tenantID, workflowID, newBaseVersion, contract, refs)
}

type faultInjectWorkflowGraphStore struct {
	WorkflowGraphStore
	failSupersede   bool
	beforeSupersede func()
}

func (s *faultInjectWorkflowGraphStore) Supersede(ctx context.Context, superseded *WorkflowGraphRecord, nextDraft *WorkflowGraphRecord, expectedRevision uint64) error {
	if s.beforeSupersede != nil {
		fn := s.beforeSupersede
		s.beforeSupersede = nil
		fn()
	}
	if s.failSupersede {
		return fmt.Errorf("injected graph store supersede failure")
	}
	return s.WorkflowGraphStore.Supersede(ctx, superseded, nextDraft, expectedRevision)
}

func TestCAPSTD024_CodexRound5RemediationRegressions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// --- 1. Codex R5 P2 #1: Atomic & recoverable carry-over BEFORE graph supersession ---
	rawGraphStore := NewInMemoryWorkflowGraphStore()
	faultGraphStore := &faultInjectWorkflowGraphStore{WorkflowGraphStore: rawGraphStore}
	rawRefStore := NewInMemorySubworkflowRefStore()
	faultRefStore := &faultInjectSubworkflowRefStore{SubworkflowRefStore: rawRefStore}

	wfSvc := NewWorkflowGraphService(faultGraphStore, nil, nil).WithClock(clock)
	subSvc := NewSubworkflowCompositionService(faultRefStore, faultGraphStore).WithClock(clock)
	wfSvc.WithSubworkflowCompositionService(subSvc)

	auth := NewAuthContext("designer-r5", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")

	// Seed child + parent with 2 references & contracts
	if _, _, e := wfSvc.CreateWorkflowGraph(ctx, auth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r5-child", Name: "wf-r5-child", BaseVersion: "1.0.0",
		Owner: Owner{OwnerID: "designer-r5", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Nodes: []WorkflowStepNode{{NodeID: "s1", Kind: WorkflowNodeKindCondition, Label: "S1", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1}}, Reason: "seed child",
	}); e != nil {
		t.Fatalf("seed child: %v", e)
	}
	if _, _, e := wfSvc.CreateWorkflowGraph(ctx, auth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r5-parent", Name: "wf-r5-parent", BaseVersion: "1.0.0",
		Owner: Owner{OwnerID: "designer-r5", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Nodes: []WorkflowStepNode{
			{NodeID: "call-a", Kind: WorkflowNodeKindSubworkflow, Label: "Call A", IsStartCandidate: true, OrderHint: 1, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r5-child", PinnedVersion: "1.0.0"}},
			{NodeID: "call-b", Kind: WorkflowNodeKindSubworkflow, Label: "Call B", IsTerminalCandidate: true, OrderHint: 2, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r5-child", PinnedVersion: "1.0.0"}},
		},
		Edges:  []WorkflowDependencyEdge{{EdgeID: "e-ab", FromNodeID: "call-a", ToNodeID: "call-b", Kind: WorkflowEdgeKindRequired, Required: true}},
		Reason: "seed parent",
	}); e != nil {
		t.Fatalf("seed parent: %v", e)
	}
	for _, id := range []string{"wf-r5-child", "wf-r5-parent"} {
		if _, e := subSvc.RegisterWorkflowIOContract(ctx, auth, RegisterWorkflowIOContractRequest{
			TenantRef: "tenant-a", WorkflowID: id, BaseVersion: "1.0.0",
			Inputs: []SubworkflowParamSpec{{Name: "k", FunctionalType: FunctionalTypeString, Required: true}}, Reason: "seed contract",
		}); e != nil {
			t.Fatalf("register %s: %v", id, e)
		}
	}
	for _, nid := range []string{"call-a", "call-b"} {
		if _, e := subSvc.AddSubworkflowReference(ctx, auth, AddSubworkflowReferenceRequest{
			TenantRef: "tenant-a", ParentWorkflowID: "wf-r5-parent", ParentBaseVersion: "1.0.0",
			StepNodeID: nid, ReferencedWorkflowID: "wf-r5-child", PinnedVersion: "1.0.0",
			InputMappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "k", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "k", Required: true},
			},
			Reason: "bind " + nid,
		}); e != nil {
			t.Fatalf("bind %s: %v", nid, e)
		}
	}

	// Fault A: inject carry-over failure -> SupersedeWorkflowGraph returns 500, old v1.0.0 remains draft/mutable, v2.0.0 NOT created in graphStore or refStore!
	faultRefStore.failCarryOver = true
	p1, _ := rawGraphStore.GetByVersion(ctx, "tenant-a", "wf-r5-parent", "1.0.0")
	if _, _, supErr := wfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: p1.Revision, NewBaseVersion: "2.0.0", Reason: "fail carry-over",
	}); supErr == nil || supErr.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("expected 500 on injected carry-over failure, got %v", supErr)
	}
	p1AfterFaultA, _ := rawGraphStore.GetByVersion(ctx, "tenant-a", "wf-r5-parent", "1.0.0")
	if p1AfterFaultA.LifecycleState != LifecycleStateDraft {
		t.Fatalf("Fault A must leave v1.0.0 mutable draft, got %s", p1AfterFaultA.LifecycleState)
	}
	if _, v2Exists := rawGraphStore.GetByVersion(ctx, "tenant-a", "wf-r5-parent", "2.0.0"); v2Exists == nil {
		t.Fatalf("Fault A must not create v2.0.0 in graphStore")
	}
	if v2Refs, _ := rawRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-r5-parent", "2.0.0"); len(v2Refs) != 0 {
		t.Fatalf("Fault A must leave 0 stranded v2.0.0 refs, got %d", len(v2Refs))
	}

	// Fault B: carry-over succeeds, then graphStore.Supersede fails -> rollback deletes staged v2.0.0 composition cleanly!
	faultRefStore.failCarryOver = false
	faultGraphStore.failSupersede = true
	if _, _, supErr := wfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: p1.Revision, NewBaseVersion: "2.0.0", Reason: "fail graph supersede",
	}); supErr == nil {
		t.Fatalf("expected error on injected graph supersede failure")
	}
	if v2Refs, _ := rawRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-r5-parent", "2.0.0"); len(v2Refs) != 0 {
		t.Fatalf("Fault B rollback must remove staged v2.0.0 refs, got %d", len(v2Refs))
	}
	if _, conErr := rawRefStore.GetContract(ctx, "tenant-a", "wf-r5-parent", "2.0.0"); conErr == nil {
		t.Fatalf("Fault B rollback must remove staged v2.0.0 contract")
	}

	// Clean retry after clearing both faults -> succeeds completely with 2 carried-over refs + contract & ReadyForDownstream=true!
	faultGraphStore.failSupersede = false
	supOK, nextOK, supErr := wfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: p1.Revision, NewBaseVersion: "2.0.0", Reason: "clean retry supersede",
	})
	if supErr != nil || supOK.LifecycleState != LifecycleStateSuperseded || nextOK.BaseVersion != "2.0.0" {
		t.Fatalf("clean retry supersede failed: sup=%+v next=%+v err=%v", supOK, nextOK, supErr)
	}
	v2RefsOK, _ := rawRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-r5-parent", "2.0.0")
	if len(v2RefsOK) != 2 {
		t.Fatalf("expected 2 carried-over v2.0.0 refs, got %d", len(v2RefsOK))
	}
	valV2, errEnv := wfSvc.ValidateWorkflowGraph(ctx, auth, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", BaseVersion: "2.0.0",
	})
	if errEnv != nil || !valV2.ReadyForDownstream || valV2.ReadinessBlocked {
		t.Fatalf("clean retry v2.0.0 should validate ReadyForDownstream=true: %+v err=%v", valV2, errEnv)
	}

	// L2 Round 7 P2-1a: Concurrent in-process double-submit SupersedeWorkflowGraph (2.0.0 -> 3.0.0)
	// Exactly 1 succeeds, 1 fails cleanly, and winning v3.0.0 keeps BOTH refs + contract intact!
	var wg sync.WaitGroup
	errs := make([]*ErrorEnvelope, 2)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		idx := i
		go func() {
			defer wg.Done()
			_, _, errs[idx] = wfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
				TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: nextOK.Revision, NewBaseVersion: "3.0.0", Reason: "concurrent double submit",
			})
		}()
	}
	wg.Wait()
	succeeded, failed := 0, 0
	for _, e := range errs {
		if e == nil {
			succeeded++
		} else {
			failed++
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Fatalf("L2 P2-1a expected exactly 1 success and 1 failure, got succeeded=%d failed=%d errs=%+v", succeeded, failed, errs)
	}
	v3Refs, _ := rawRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-r5-parent", "3.0.0")
	v3Con, v3ConErr := rawRefStore.GetContract(ctx, "tenant-a", "wf-r5-parent", "3.0.0")
	if len(v3Refs) != 2 || v3ConErr != nil || v3Con == nil {
		t.Fatalf("L2 P2-1a concurrent supersede loser clobbered winning v3.0.0 composition: refs=%d con=%+v err=%v", len(v3Refs), v3Con, v3ConErr)
	}

	// L2 Round 7 P2-1b: Multi-instance / cross-process supersede race (instance 1 commits 4.0.0 right before instance 2's Supersede fails)
	// Instance 2 MUST NOT roll back instance 1's live committed v4.0.0 composition!
	v3Rec, _ := rawGraphStore.GetByVersion(ctx, "tenant-a", "wf-r5-parent", "3.0.0")
	inst2GraphStore := &faultInjectWorkflowGraphStore{WorkflowGraphStore: rawGraphStore}
	inst2WfSvc := NewWorkflowGraphService(inst2GraphStore, nil, nil).WithClock(clock)
	inst2SubSvc := NewSubworkflowCompositionService(rawRefStore, inst2GraphStore).WithClock(clock)
	inst2WfSvc.WithSubworkflowCompositionService(inst2SubSvc)
	inst2GraphStore.beforeSupersede = func() {
		// Simulate instance 1 winning supersede to 4.0.0 while instance 2 is between staging and store.Supersede
		if _, _, e1 := wfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
			TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: v3Rec.Revision, NewBaseVersion: "4.0.0", Reason: "instance 1 wins",
		}); e1 != nil {
			t.Errorf("instance 1 supersede failed: %v", e1)
		}
	}
	if _, _, e2 := inst2WfSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", ExpectedRevision: v3Rec.Revision, NewBaseVersion: "4.0.0", Reason: "instance 2 loses",
	}); e2 == nil {
		t.Fatalf("L2 P2-1b expected instance 2 supersede to fail after instance 1 won")
	}
	v4Refs, _ := rawRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-r5-parent", "4.0.0")
	v4Con, v4ConErr := rawRefStore.GetContract(ctx, "tenant-a", "wf-r5-parent", "4.0.0")
	if len(v4Refs) != 2 || v4ConErr != nil || v4Con == nil {
		t.Fatalf("L2 P2-1b cross-process loser deleted instance 1 committed v4.0.0 composition: refs=%d con=%+v err=%v", len(v4Refs), v4Con, v4ConErr)
	}
	valV4, errEnv := wfSvc.ValidateWorkflowGraph(ctx, auth, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-r5-parent", BaseVersion: "4.0.0",
	})
	if errEnv != nil || !valV4.ReadyForDownstream || valV4.ReadinessBlocked {
		t.Fatalf("L2 P2-1b winning v4.0.0 should remain ReadyForDownstream=true: %+v err=%v", valV4, errEnv)
	}

	// --- 2. Codex R5 P2 #2: Browser HTML add & update forms complete parameterized composition end-to-end ---
	f := newSubworkflowFixture(t)
	f.seedWorkflow("wf-hm-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-hm-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-call", Kind: WorkflowNodeKindSubworkflow, Label: "Call Parameterized Child", IsStartCandidate: true, IsTerminalCandidate: true, OrderHint: 1,
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-hm-child", PinnedVersion: "1.0.0"}},
	}, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-hm-parent", BaseVersion: "1.0.0",
		Inputs:  []SubworkflowParamSpec{{Name: "host_name", FunctionalType: FunctionalTypeString, Required: true}},
		Outputs: []SubworkflowParamSpec{{Name: "triage_out", FunctionalType: FunctionalTypeString, Required: true}},
		Reason:  "parent contract for browser mapping flow",
	}); e != nil {
		t.Fatalf("register parent contract: %v", e)
	}
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-hm-child", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "target_host", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "cred_ref", FunctionalType: FunctionalTypeSecretRef, Required: true, Sensitive: true},
		},
		Outputs:      []SubworkflowParamSpec{{Name: "result", FunctionalType: FunctionalTypeString, Required: true}},
		FailureModes: []string{"timeout"},
		Reason:       "parameterized child contract",
	}); e != nil {
		t.Fatalf("register child contract: %v", e)
	}

	// Step A: Fetch GET /studio/workflows/wf-hm-parent HTML, submit rendered subworkflow-add form with inmap_0 + retmap_0 + failmap_0!
	getHTML1 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-hm-parent", nil)
	getHTML1.Header.Set("Authorization", "Bearer "+f.tokFull)
	getHTML1.Header.Set("Accept", "text/html")
	recHTML1 := httptest.NewRecorder()
	f.handler.ServeHTTP(recHTML1, getHTML1)
	if recHTML1.Code != http.StatusOK {
		t.Fatalf("GET wf-hm-parent HTML: %d", recHTML1.Code)
	}
	actAdd, valsAdd := extractSubworkflowFormValues(t, recHTML1.Body.String(), "subworkflow-add")
	if _, hasIn0 := valsAdd["inmap_0_target"]; !hasIn0 {
		t.Fatalf("Codex R5 P2 subworkflow-add form missing inmap_0_target control: %+v", valsAdd)
	}
	valsAdd.Set("referenced_workflow_id", "wf-hm-child")
	valsAdd.Set("pinned_version", "1.0.0")
	valsAdd.Set("step_node_id", "step-call")
	valsAdd.Set("inmap_0_source_kind", string(SubworkflowSourceWorkflowInput))
	valsAdd.Set("inmap_0_source_ref", "host_name")
	valsAdd.Set("inmap_0_type", string(FunctionalTypeString))
	valsAdd.Set("inmap_0_target", "target_host")
	valsAdd.Set("inmap_0_required", "true")
	valsAdd.Set("retmap_0_output", "result")
	valsAdd.Set("retmap_0_output_type", string(FunctionalTypeString))
	valsAdd.Set("retmap_0_parent_ref", "triage_out")
	valsAdd.Set("retmap_0_parent_type", string(FunctionalTypeString))
	valsAdd.Set("failmap_0_mode", "timeout")
	valsAdd.Set("failmap_0_outcome", "escalate_timeout")
	valsAdd.Set("failmap_0_propagate", "true")
	valsAdd.Set("reason", "Add parameterized reference via HTML form")
	recAdd := f.doForm(actAdd, f.tokFull, valsAdd, nil)
	if recAdd.Code != http.StatusSeeOther || !strings.Contains(recAdd.Header().Get("Location"), "notice=subworkflow-ref-added") {
		t.Fatalf("PRG subworkflow-add expected 303, got %d loc=%s body=%s", recAdd.Code, recAdd.Header().Get("Location"), recAdd.Body.String())
	}

	// Step B: Re-fetch HTML, extract rendered subworkflow-update form -> verify inmap_0, retmap_0, failmap_0 pre-populated,
	// fill ONLY trailing slot inmap_1 for cred_ref (secret-ref) + marked_for_review=true, submit PRG 303 -> valid-for-review & ReadyForDownstream=true!
	getHTML2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-hm-parent", nil)
	getHTML2.Header.Set("Authorization", "Bearer "+f.tokFull)
	getHTML2.Header.Set("Accept", "text/html")
	recHTML2 := httptest.NewRecorder()
	f.handler.ServeHTTP(recHTML2, getHTML2)
	actUpd, valsUpd := extractSubworkflowFormValues(t, recHTML2.Body.String(), "subworkflow-update")
	if valsUpd.Get("inmap_0_target") != "target_host" || valsUpd.Get("inmap_0_source_ref") != "host_name" ||
		valsUpd.Get("retmap_0_output") != "result" || valsUpd.Get("retmap_0_parent_ref") != "triage_out" ||
		valsUpd.Get("failmap_0_mode") != "timeout" || valsUpd.Get("failmap_0_outcome") != "escalate_timeout" {
		t.Fatalf("Codex R5 P2 subworkflow-update form did not preserve existing bindings: %+v", valsUpd)
	}
	valsUpd.Set("inmap_1_source_kind", string(SubworkflowSourceSecretRef))
	valsUpd.Set("inmap_1_secret_ref_id", "sec-browser-001")
	valsUpd.Set("inmap_1_type", string(FunctionalTypeSecretRef))
	valsUpd.Set("inmap_1_target", "cred_ref")
	valsUpd.Set("inmap_1_required", "true")
	valsUpd.Set("inmap_1_sensitive", "true")
	valsUpd.Set("marked_for_review", "true")
	valsUpd.Set("reason", "Complete secret-ref input mapping via HTML update form")
	recUpd := f.doForm(actUpd, f.tokFull, valsUpd, nil)
	if recUpd.Code != http.StatusSeeOther || !strings.Contains(recUpd.Header().Get("Location"), "notice=subworkflow-ref-updated") {
		t.Fatalf("PRG subworkflow-update expected 303, got %d loc=%s body=%s", recUpd.Code, recUpd.Header().Get("Location"), recUpd.Body.String())
	}

	// Verify stored reference preserved BOTH inputs + return + failure mapping, reached valid-for-review, and parent validates ReadyForDownstream=true!
	refsAfter, _ := f.refStore.ListReferencesByParent(ctx, "tenant-a", "wf-hm-parent", "1.0.0")
	if len(refsAfter) != 1 || len(refsAfter[0].InputMappings) != 2 || len(refsAfter[0].ReturnMappings) != 1 || len(refsAfter[0].FailurePropagation.FailureMappings) != 1 {
		t.Fatalf("Codex R5 P2 update form lost mappings: %+v", refsAfter)
	}
	inspAfter, errEnv := f.subSvc.InspectSubworkflowReference(ctx, f.authRead, InspectSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ReferenceID: refsAfter[0].ReferenceID,
	})
	if errEnv != nil || inspAfter.Assessment.State != SubworkflowStateValidForReview || !inspAfter.Assessment.ValidForReview {
		t.Fatalf("Codex R5 P2 browser-completed reference expected valid-for-review, got %+v err=%v", inspAfter, errEnv)
	}
	valParentAfter, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-hm-parent", BaseVersion: "1.0.0",
	})
	if errEnv != nil || !valParentAfter.ReadyForDownstream || valParentAfter.ReadinessBlocked {
		t.Fatalf("Codex R5 P2 parent graph expected ReadyForDownstream=true after HTML mapping edit: %+v err=%v", valParentAfter, errEnv)
	}

	// Verify FileSubworkflowRefStore atomic CarryOverParentVersion + DeleteParentVersionComposition durability & rollback!
	pHM, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-hm-parent", "1.0.0")
	if _, _, supErr := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-hm-parent", ExpectedRevision: pHM.Revision, NewBaseVersion: "2.0.0", Reason: "Durable file-store supersede carry-over",
	}); supErr != nil {
		t.Fatalf("durable file-store supersede: %v", supErr)
	}
	reloadedRefStore, err := NewFileSubworkflowRefStore(filepath.Join(f.dir, "subworkflow-refs.json"))
	if err != nil {
		t.Fatalf("reload FileSubworkflowRefStore: %v", err)
	}
	if v2Refs, _ := reloadedRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-hm-parent", "2.0.0"); len(v2Refs) != 1 {
		t.Fatalf("cold-reloaded FileSubworkflowRefStore expected 1 v2.0.0 ref, got %d", len(v2Refs))
	}
	if err := reloadedRefStore.DeleteParentVersionComposition(ctx, "tenant-a", "wf-hm-parent", "2.0.0"); err != nil {
		t.Fatalf("DeleteParentVersionComposition on FileSubworkflowRefStore: %v", err)
	}
	if v2RefsAfterDel, _ := reloadedRefStore.ListReferencesByParent(ctx, "tenant-a", "wf-hm-parent", "2.0.0"); len(v2RefsAfterDel) != 0 {
		t.Fatalf("expected 0 refs after DeleteParentVersionComposition, got %d", len(v2RefsAfterDel))
	}

	// --- 3. Codex R6 P2 #1: contain-with-fallback + default_propagate=false MUST require coverage for every declared failure mode ---
	unmappedContain, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-hm-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-hm-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "host_name", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "target_host", Required: true},
			{ParentSourceKind: SubworkflowSourceSecretRef, SecretRefID: "sec-browser-001", ParentFunctionalType: FunctionalTypeSecretRef, TargetSubworkflowInput: "cred_ref", Required: true, Sensitive: true},
		},
		FailurePropagation: &SubworkflowFailurePropagation{
			Mode:             FailurePropagationContainWithFallback,
			DefaultPropagate: false,
			FailureMappings:  nil, // omits declared "timeout" failure mode!
		},
	})
	if errEnv != nil || unmappedContain.State != SubworkflowStateIncompatible || !unmappedContain.ReadinessBlocked || len(unmappedContain.FailureFindings) == 0 {
		t.Fatalf("Codex R6 P2 #1 contain-with-fallback with default_propagate=false and omitted failure mode MUST block readiness: %+v err=%v", unmappedContain, errEnv)
	}

	// --- 4. Codex R6 P2 #2: PropagatePartialFailure & EscalationNote preserved across HTML update form AND flat-field JSON update ---
	f.seedWorkflow("wf-fp-child", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-fp-parent", "1.0.0", "env-prod", nil, nil)
	if _, e := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-fp-child", BaseVersion: "1.0.0", FailureModes: []string{"timeout"}, Reason: "fp child",
	}); e != nil {
		t.Fatalf("register wf-fp-child: %v", e)
	}
	fpRef, errEnv := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", ParentWorkflowID: "wf-fp-parent", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-fp-child", PinnedVersion: "1.0.0",
		FailurePropagation: SubworkflowFailurePropagation{
			Mode:                    FailurePropagationPropagate,
			DefaultPropagate:        true,
			PropagatePartialFailure: true,
			EscalationNote:          "Escalate partial failures to SOC Tier-2",
		},
		Reason: "seed rich failure policy",
	})
	if errEnv != nil {
		t.Fatalf("seed fpRef: %v", errEnv)
	}
	// 4a. Browser HTML update form pre-populates & preserves PropagatePartialFailure=true and EscalationNote when marking for review!
	getFP := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-fp-parent", nil)
	getFP.Header.Set("Authorization", "Bearer "+f.tokFull)
	getFP.Header.Set("Accept", "text/html")
	recFP := httptest.NewRecorder()
	f.handler.ServeHTTP(recFP, getFP)
	actFP, valsFP := extractSubworkflowFormValues(t, recFP.Body.String(), "subworkflow-update")
	if valsFP.Get("propagate_partial_failure") != "true" || valsFP.Get("escalation_note") != "Escalate partial failures to SOC Tier-2" {
		t.Fatalf("Codex R6 P2 #2 HTML update form did not prepopulate failure policy fields: %+v", valsFP)
	}
	valsFP.Set("marked_for_review", "true")
	valsFP.Set("reason", "Mark for review via browser form")
	recFPUpd := f.doForm(actFP, f.tokFull, valsFP, nil)
	if recFPUpd.Code != http.StatusSeeOther {
		t.Fatalf("PRG update expected 303, got %d %s", recFPUpd.Code, recFPUpd.Body.String())
	}
	fpAfterHTML, _ := f.refStore.GetReference(ctx, "tenant-a", fpRef.Reference.ReferenceID)
	if !fpAfterHTML.FailurePropagation.PropagatePartialFailure || fpAfterHTML.FailurePropagation.EscalationNote != "Escalate partial failures to SOC Tier-2" || !fpAfterHTML.MarkedForReview {
		t.Fatalf("Codex R6 P2 #2 HTML update reset failure policy fields: %+v", fpAfterHTML.FailurePropagation)
	}
	// 4b. Flat JSON update sending ONLY failure_mode (omitting propagate_partial_failure & escalation_note) MUST also preserve them!
	csrfFP := f.fetchCSRF("wf-fp-parent", f.tokFull)
	recFlatJSON := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/update", f.tokFull, csrfFP, map[string]any{
		"reference_id":      fpRef.Reference.ReferenceID,
		"expected_revision": fpAfterHTML.Revision,
		"failure_mode":      "map-explicit",
		"reason":            "Switch failure_mode without touching omitted policy attributes",
	}, nil)
	if recFlatJSON.Code != http.StatusOK {
		t.Fatalf("flat JSON update expected 200, got %d %s", recFlatJSON.Code, recFlatJSON.Body.String())
	}
	fpAfterJSON, _ := f.refStore.GetReference(ctx, "tenant-a", fpRef.Reference.ReferenceID)
	if fpAfterJSON.FailurePropagation.Mode != FailurePropagationMapExplicit ||
		!fpAfterJSON.FailurePropagation.PropagatePartialFailure ||
		fpAfterJSON.FailurePropagation.EscalationNote != "Escalate partial failures to SOC Tier-2" {
		t.Fatalf("Codex R6 P2 #2 flat JSON update reset omitted failure policy fields: %+v", fpAfterJSON.FailurePropagation)
	}
}

func TestCAPSTD024_CodexRound7StepOutputValidationRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()
	auth := NewAuthContext("designer-r7", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioWorkflowRead,
		PermStudioWorkflowManage, PermCmdrStudioVersionRead, PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	authNoLib := NewAuthContext("nolib-r7", "tenant-a", []string{"tenant-a"},
		PermStudioSkillRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")
	authNoSkill := NewAuthContext("noskill-r7", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermCmdrStudioVersionRead).
		WithEnvironment("env-prod", "env-prod")

	hasFindingCode := func(issues []ValidationIssue, code string) bool {
		for _, is := range issues {
			if is.Code == code {
				return true
			}
		}
		return false
	}

	// Seed Tools (one with explicit ToolOutputContract, one with ToolDefinition.OutputParameters fallback, one disabled)
	seedTool := func(id, ver string, state ToolFunctionalState, outs []Parameter) {
		t.Helper()
		td := &ToolDefinition{
			ID:               id,
			TenantID:         "tenant-a",
			EnvironmentID:    "env-prod",
			Name:             id,
			DisplayName:      id,
			Version:          VersionInfo{SemVer: ver},
			FunctionalState:  state,
			OutputParameters: outs,
		}
		if err := f.toolStore.Put(ctx, td); err != nil {
			t.Fatalf("put tool %s: %v", id, err)
		}
	}
	seedTool("tool-enrich", "1.0.0", ToolStateAvailableReference, nil)
	if err := f.outStore.Put(ctx, ToolOutputContract{
		ToolID:        "tool-enrich",
		ToolVersion:   "1.0.0",
		TenantID:      "tenant-a",
		EnvironmentID: "env-prod",
		Fields: []OutputFieldDefinition{
			{Name: "risk_score", FunctionalType: "integer", Required: true},
			{Name: "session_token", FunctionalType: "string", Required: true, IsSensitive: true},
		},
	}); err != nil {
		t.Fatalf("put ToolOutputContract: %v", err)
	}
	seedTool("tool-fallback", "1.0.0", ToolStateAvailableReference, []Parameter{
		{Name: "hostname", Type: "string", Required: true},
	})
	seedTool("tool-disabled", "1.0.0", ToolStateDisabled, []Parameter{
		{Name: "out_x", Type: "string"},
	})
	seedTool("tool-nocontract", "1.0.0", ToolStateAvailableReference, nil)

	// Seed Skills (active with OutputSchema + sensitive mapping, active without OutputSchema, disabled)
	seedSkill := func(id, ver string, state SkillFunctionalState, outs []Parameter, outMaps []SkillConsumerOutputMapping) {
		t.Helper()
		sk := &SkillDefinition{
			ID:                     id,
			TenantID:               "tenant-a",
			EnvironmentID:          "env-prod",
			Name:                   id,
			DisplayName:            id,
			Version:                VersionInfo{SemVer: ver},
			FunctionalState:        state,
			Revision:               1,
			OutputSchema:           outs,
			ConsumerOutputMappings: outMaps,
		}
		if err := f.skillStore.Create(ctx, sk); err != nil {
			t.Fatalf("create skill %s: %v", id, err)
		}
	}
	seedSkill("skill-triage", "1.0.0", SkillStateAvailable,
		[]Parameter{
			{Name: "verdict_summary", Type: "string", Required: true},
			{Name: "analyst_note", Type: "string", Required: false},
		},
		[]SkillConsumerOutputMapping{
			{SkillOutputName: "analyst_note", ConsumerProduct: "Investigate", ConsumerField: "case_note", FunctionalType: "string", IsSensitive: true},
		},
	)
	seedSkill("skill-empty-out", "1.0.0", SkillStateAvailable, nil, nil)
	seedSkill("skill-disabled", "1.0.0", SkillStateDisabled, []Parameter{{Name: "v", Type: "string"}}, nil)

	// Seed Upstream Subworkflow, Target Subworkflow, and Parent Workflow Graph with rich upstream/downstream DAG
	f.seedWorkflow("wf-r7-upstream", "1.0.0", "env-prod", nil, nil)
	f.seedWorkflow("wf-r7-target", "1.0.0", "env-prod", nil, nil)
	seedContract := func(wfID, ver string, ins, outs []SubworkflowParamSpec, fms []string) {
		t.Helper()
		if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, auth, RegisterWorkflowIOContractRequest{
			TenantRef:     "tenant-a",
			EnvironmentID: "env-prod",
			WorkflowID:    wfID,
			BaseVersion:   ver,
			Inputs:        ins,
			Outputs:       outs,
			FailureModes:  fms,
			Reason:        "Seed R7 I/O contract",
		}); errE != nil {
			t.Fatalf("RegisterWorkflowIOContract(%s@%s): %v", wfID, ver, errE)
		}
	}
	seedContract("wf-r7-upstream", "1.0.0",
		[]SubworkflowParamSpec{{Name: "in_x", FunctionalType: FunctionalTypeString, Required: true}},
		[]SubworkflowParamSpec{
			{Name: "enriched_count", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "secret_ticket", FunctionalType: FunctionalTypeString, Sensitive: true},
		},
		[]string{"timeout"},
	)
	seedContract("wf-r7-target", "1.0.0",
		[]SubworkflowParamSpec{
			{Name: "score_in", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "summary_in", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "count_in", FunctionalType: FunctionalTypeInteger, Required: true},
			{Name: "host_in", FunctionalType: FunctionalTypeString, Required: true},
			{Name: "secret_in", FunctionalType: FunctionalTypeString, Required: true, Sensitive: true},
		},
		[]SubworkflowParamSpec{{Name: "final_verdict", FunctionalType: FunctionalTypeString}},
		[]string{"timeout"},
	)

	if _, _, errEnv := f.graphSvc.CreateWorkflowGraph(ctx, auth, CreateWorkflowGraphRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "env-prod",
		WorkflowID:    "wf-r7-parent",
		Name:          "R7 Parent",
		DisplayName:   "R7 Parent",
		BaseVersion:   "1.0.0",
		Owner:         Owner{OwnerID: "designer-r7", OwnerName: "Designer R7", OwnerType: "user", DisplayName: "Designer R7"},
		Nodes: []WorkflowStepNode{
			{NodeID: "step-tool", Kind: WorkflowNodeKindTool, Label: "Enrich Tool", IsStartCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-enrich", PinnedVersion: "1.0.0"}},
			{NodeID: "step-tool-fb", Kind: WorkflowNodeKindTool, Label: "Fallback Tool", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-fallback", PinnedVersion: "1.0.0"}},
			{NodeID: "step-skill", Kind: WorkflowNodeKindSkill, Label: "Triage Skill", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-triage", PinnedVersion: "1.0.0"}},
			{NodeID: "step-up-sub", Kind: WorkflowNodeKindSubworkflow, Label: "Upstream Sub", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r7-upstream", PinnedVersion: "1.0.0"}},
			{NodeID: "step-cond", Kind: WorkflowNodeKindCondition, Label: "Branch Gate"},
			{NodeID: "step-disabled", Kind: WorkflowNodeKindTool, Label: "Disabled Step", Disabled: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-fallback", PinnedVersion: "1.0.0"}},
			{NodeID: "step-tool-dis", Kind: WorkflowNodeKindTool, Label: "Disabled Tool Ref", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-disabled", PinnedVersion: "1.0.0"}},
			{NodeID: "step-tool-nc", Kind: WorkflowNodeKindTool, Label: "NoContract Tool", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-nocontract", PinnedVersion: "1.0.0"}},
			{NodeID: "step-skill-empty", Kind: WorkflowNodeKindSkill, Label: "EmptyOut Skill", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-empty-out", PinnedVersion: "1.0.0"}},
			{NodeID: "step-skill-dis", Kind: WorkflowNodeKindSkill, Label: "Disabled Skill Ref", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-disabled", PinnedVersion: "1.0.0"}},
			{NodeID: "step-target", Kind: WorkflowNodeKindSubworkflow, Label: "Target Sub", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r7-target", PinnedVersion: "1.0.0"}},
			{NodeID: "step-after", Kind: WorkflowNodeKindTool, Label: "Downstream Tool", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-fallback", PinnedVersion: "1.0.0"}},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "e1", FromNodeID: "step-tool", ToNodeID: "step-tool-fb", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e2", FromNodeID: "step-tool-fb", ToNodeID: "step-skill", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e3", FromNodeID: "step-skill", ToNodeID: "step-up-sub", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e4", FromNodeID: "step-up-sub", ToNodeID: "step-cond", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e5", FromNodeID: "step-cond", ToNodeID: "step-target", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e6", FromNodeID: "step-target", ToNodeID: "step-after", Kind: WorkflowEdgeKindRequired, Required: true},
			{EdgeID: "e7", FromNodeID: "step-tool-dis", ToNodeID: "step-target", Kind: WorkflowEdgeKindOptional},
			{EdgeID: "e8", FromNodeID: "step-tool-nc", ToNodeID: "step-target", Kind: WorkflowEdgeKindOptional},
			{EdgeID: "e9", FromNodeID: "step-skill-empty", ToNodeID: "step-target", Kind: WorkflowEdgeKindOptional},
			{EdgeID: "e10", FromNodeID: "step-skill-dis", ToNodeID: "step-target", Kind: WorkflowEdgeKindOptional},
		},
		Reason: "Seed R7 parent graph",
	}); errEnv != nil {
		t.Fatalf("CreateWorkflowGraph wf-r7-parent: %v", errEnv)
	}
	seedContract("wf-r7-parent", "1.0.0", nil, nil, nil)

	// 1. Valid step-output bindings across ToolOutputContract, ToolDefinition.OutputParameters fallback, Skill.OutputSchema, and Upstream Subworkflow Contract -> COMPATIBLE!
	validMappings := []SubworkflowInputMapping{
		{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.risk_score", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in", Required: true},
		{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill.verdict_summary", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in", Required: true},
		{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-up-sub.enriched_count", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count_in", Required: true},
		{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool-fb.hostname", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in", Required: true},
		{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.session_token", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "secret_in", Required: true, Sensitive: true},
	}
	asmValid, errEnv := f.subSvc.ValidateSubworkflowReference(ctx, auth, ValidateSubworkflowReferenceRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		ParentWorkflowID:     "wf-r7-parent",
		ParentBaseVersion:    "1.0.0",
		StepNodeID:           "step-target",
		ReferencedWorkflowID: "wf-r7-target",
		PinnedVersion:        "1.0.0",
		InputMappings:        validMappings,
	})
	if errEnv != nil || asmValid.State != SubworkflowStateCompatible || asmValid.ReadinessBlocked {
		t.Fatalf("expected valid upstream step-output bindings to be compatible, got state=%v blocked=%v findings=%+v err=%v", asmValid.State, asmValid.ReadinessBlocked, asmValid.InputFindings, errEnv)
	}

	// 2. Nonexistent step-output MUST fail closed AND NOT satisfy required child input (both subworkflow validation AND parent /studio/workflows/graphs/validate blocked!)
	addBadRef, errEnv := f.subSvc.AddSubworkflowReference(ctx, auth, AddSubworkflowReferenceRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		ParentWorkflowID:     "wf-r7-parent",
		ParentBaseVersion:    "1.0.0",
		StepNodeID:           "step-target",
		ReferencedWorkflowID: "wf-r7-target",
		PinnedVersion:        "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-nonexistent.risk_score", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in", Required: true},
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill.verdict_summary", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in", Required: true},
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-up-sub.enriched_count", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count_in", Required: true},
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool-fb.hostname", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in", Required: true},
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.session_token", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "secret_in", Required: true, Sensitive: true},
		},
		Reason: "Add reference with nonexistent step-output source",
	})
	if errEnv != nil {
		t.Fatalf("AddSubworkflowReference: %v", errEnv)
	}
	if addBadRef.Assessment.State != SubworkflowStateIncompatible || !addBadRef.Assessment.ReadinessBlocked ||
		!hasFindingCode(addBadRef.Assessment.InputFindings, "unknown-parent-step-node") ||
		!hasFindingCode(addBadRef.Assessment.InputFindings, "missing-required-subworkflow-input") {
		t.Fatalf("Codex R7 P2: nonexistent step-output must fail closed and leave required input unbound, got state=%v blocked=%v findings=%+v",
			addBadRef.Assessment.State, addBadRef.Assessment.ReadinessBlocked, addBadRef.Assessment.InputFindings)
	}
	parentGraphVal, errEnv := f.graphSvc.ValidateWorkflowGraph(ctx, auth, ValidateWorkflowGraphRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "env-prod",
		WorkflowID:    "wf-r7-parent",
		BaseVersion:   "1.0.0",
	})
	if errEnv != nil || !parentGraphVal.ReadinessBlocked {
		t.Fatalf("Codex R7 P2: parent graph readiness MUST be blocked when subworkflow has nonexistent step-output, got blocked=%v err=%v", parentGraphVal.ReadinessBlocked, errEnv)
	}

	// 3. Matrix of adversarial step-output rejection cases (syntax, disabled, self, downstream, condition, type spoof, sensitivity downgrade, unknown outputs, missing contracts, RBAC)
	cases := []struct {
		name      string
		caller    AuthContext
		mappings  []SubworkflowInputMapping
		wantCodes []string
	}{
		{
			name:   "invalid-format-no-dot",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "nodotstep", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in"},
			},
			wantCodes: []string{"invalid-step-output-ref", "missing-required-subworkflow-input"},
		},
		{
			name:   "disabled-parent-step",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-disabled.hostname", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in"},
			},
			wantCodes: []string{"disabled-parent-step-node"},
		},
		{
			name:   "self-step-output",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-target.final_verdict", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
			},
			wantCodes: []string{"self-step-output-source"},
		},
		{
			name:   "downstream-not-upstream",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-after.hostname", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in"},
			},
			wantCodes: []string{"step-output-not-upstream"},
		},
		{
			name:   "unsupported-condition-kind",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-cond.branch", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
			},
			wantCodes: []string{"unsupported-step-output-source"},
		},
		{
			name:   "tool-type-spoof-and-sensitive-downgrade-and-unknown-field",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.risk_score", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.session_token", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "secret_in", Sensitive: false},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.missing_field", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in"},
			},
			wantCodes: []string{"step-output-type-mismatch", "input-type-mismatch", "sensitive-step-output-downgrade", "unknown-step-output"},
		},
		{
			name:   "tool-disabled-and-missing-contract-and-fallback-unknown",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool-dis.out_x", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool-nc.any_out", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool-fb.missing_fb", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in"},
			},
			wantCodes: []string{"disabled-step-output-source", "missing-step-output-contract", "unknown-step-output"},
		},
		{
			name:   "skill-unknown-empty-disabled-and-sensitive-downgrade",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill.no_such_out", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill.analyst_note", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "secret_in", Sensitive: false},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill-empty.v", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "host_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill-dis.v", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in"},
			},
			wantCodes: []string{"unknown-step-output", "sensitive-step-output-downgrade", "missing-step-output-contract", "disabled-step-output-source"},
		},
		{
			name:   "subworkflow-unknown-and-sensitive-downgrade",
			caller: auth,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-up-sub.no_such_out", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "count_in"},
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-up-sub.secret_ticket", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "secret_in", Sensitive: false},
			},
			wantCodes: []string{"unknown-step-output", "sensitive-step-output-downgrade"},
		},
		{
			name:   "rbac-no-skill-read-blocks-skill-step-output",
			caller: authNoSkill,
			mappings: []SubworkflowInputMapping{
				{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-skill.verdict_summary", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "summary_in"},
			},
			wantCodes: []string{"forbidden-step-output-source"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asm, errE := f.subSvc.ValidateSubworkflowReference(ctx, tc.caller, ValidateSubworkflowReferenceRequest{
				TenantRef:            "tenant-a",
				EnvironmentID:        "env-prod",
				ParentWorkflowID:     "wf-r7-parent",
				ParentBaseVersion:    "1.0.0",
				StepNodeID:           "step-target",
				ReferencedWorkflowID: "wf-r7-target",
				PinnedVersion:        "1.0.0",
				InputMappings:        tc.mappings,
			})
			if errE != nil {
				t.Fatalf("unexpected error: %v", errE)
			}
			if asm.State != SubworkflowStateIncompatible || !asm.ReadinessBlocked {
				t.Fatalf("expected incompatible+blocked, got state=%v blocked=%v findings=%+v", asm.State, asm.ReadinessBlocked, asm.InputFindings)
			}
			for _, want := range tc.wantCodes {
				if !hasFindingCode(asm.InputFindings, want) {
					t.Fatalf("expected finding code %q in %+v", want, asm.InputFindings)
				}
			}
		})
	}

	// 4. Service entry RBAC rejects callers lacking PermStudioLibraryRead, and defense-in-depth helper guards nil parent / missing perms.
	if _, errE := f.subSvc.ValidateSubworkflowReference(ctx, authNoLib, ValidateSubworkflowReferenceRequest{
		TenantRef:            "tenant-a",
		EnvironmentID:        "env-prod",
		ParentWorkflowID:     "wf-r7-parent",
		ParentBaseVersion:    "1.0.0",
		StepNodeID:           "step-target",
		ReferencedWorkflowID: "wf-r7-target",
		PinnedVersion:        "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-tool.risk_score", ParentFunctionalType: FunctionalTypeInteger, TargetSubworkflowInput: "score_in"},
		},
	}); errE == nil || errE.Code != ErrorCodePermissionDenied {
		t.Fatalf("expected permission-denied for authNoLib, got %v", errE)
	}
	parentRec, _ := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-r7-parent", "1.0.0")
	probeRef := &SubworkflowReference{StepNodeID: "step-target"}
	if _, _, _, code, _ := f.subSvc.resolveParentStepOutput(ctx, auth, "tenant-a", "env-prod", nil, probeRef, "step-tool.risk_score"); code != "missing-parent-workflow-graph" {
		t.Fatalf("expected missing-parent-workflow-graph, got %q", code)
	}
	if _, _, _, code, _ := f.subSvc.resolveParentStepOutput(ctx, authNoLib, "tenant-a", "env-prod", parentRec, probeRef, "step-tool.risk_score"); code != "forbidden-step-output-source" {
		t.Fatalf("expected forbidden-step-output-source for tool without library read, got %q", code)
	}
	if _, _, _, code, _ := f.subSvc.resolveParentStepOutput(ctx, f.authNoWF, "tenant-a", "env-prod", parentRec, probeRef, "step-up-sub.enriched_count"); code != "forbidden-step-output-source" {
		t.Fatalf("expected forbidden-step-output-source for subworkflow without workflow read, got %q", code)
	}
}

func TestCAPSTD024_CodexRound8SupersedeStateAndClearMappingRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	// 1. Codex R8 P2 #1: Superseding a structurally valid parent whose carried-over composition is
	// incompatible MUST persist GraphState=incomplete into the graph store so ListWorkflowGraphs
	// (including GraphState filters and UIState="partial") matches the supersede response.
	f.seedWorkflow("wf-r8-child", "1.0.0", "env-prod", nil, nil)
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r8-child", BaseVersion: "1.0.0",
		Inputs:       []SubworkflowParamSpec{{Name: "opt_in", FunctionalType: FunctionalTypeString, Required: false}},
		Outputs:      []SubworkflowParamSpec{{Name: "out_val", FunctionalType: FunctionalTypeString}},
		FailureModes: []string{"timeout"},
		Reason:       "Seed child contract",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract child: %v", errE)
	}
	parentV1 := f.seedWorkflow("wf-r8-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "start", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true},
		{NodeID: "call-child", Kind: WorkflowNodeKindSubworkflow, Label: "Call Child", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r8-child", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e1", FromNodeID: "start", ToNodeID: "call-child", Kind: WorkflowEdgeKindRequired, Required: true},
	})
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r8-parent", BaseVersion: "1.0.0",
		Inputs:       []SubworkflowParamSpec{{Name: "parent_in", FunctionalType: FunctionalTypeString}},
		Outputs:      []SubworkflowParamSpec{{Name: "parent_out", FunctionalType: FunctionalTypeString}},
		FailureModes: []string{"timeout"},
		Reason:       "Seed parent contract",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract parent: %v", errE)
	}
	// Add an INCOMPATIBLE reference (obsolete/unknown input, output, and failure mappings) on parent v1.
	badRef, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r8-parent", ParentBaseVersion: "1.0.0", StepNodeID: "call-child",
		ReferencedWorkflowID: "wf-r8-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "parent_in", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "obsolete_input"},
		},
		ReturnMappings: []SubworkflowReturnMapping{
			{SubworkflowOutputName: "obsolete_output", SubworkflowFunctionalType: FunctionalTypeString, ParentTargetRef: "parent_out", ParentTargetFunctionalType: FunctionalTypeString},
		},
		FailurePropagation: SubworkflowFailurePropagation{
			Mode:             FailurePropagationPropagate,
			DefaultPropagate: true,
			FailureMappings: []SubworkflowFailureMapping{
				{SubworkflowFailureMode: "obsolete_failure", ParentOutcomeCode: "parent_err", PropagateToParent: true},
			},
		},
		Reason: "Seed incompatible reference for supersede & clear-last-mapping tests",
	})
	if errE != nil || badRef.Assessment.State != SubworkflowStateIncompatible || !badRef.Assessment.ReadinessBlocked {
		t.Fatalf("expected incompatible reference, got %+v err=%v", badRef, errE)
	}
	supV1, nextV2, errE := f.graphSvc.SupersedeWorkflowGraph(ctx, f.authFull, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r8-parent",
		NewBaseVersion: "2.0.0", ExpectedRevision: parentV1.Revision,
		Reason: "Supersede with carried-over incompatible composition",
	})
	if errE != nil || supV1.GraphState != WorkflowGraphStateSuperseded || nextV2.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("expected superseded v1 and incomplete v2 response, got sup=%+v next=%+v err=%v", supV1, nextV2, errE)
	}
	storedV2, sErr := f.graphStore.GetByVersion(ctx, "tenant-a", "wf-r8-parent", "2.0.0")
	if sErr != nil || storedV2.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("Codex R8 P2 #1: stored successor GraphState must be persisted as incomplete, got %v err=%v", storedV2.GraphState, sErr)
	}
	listInc, errE := f.graphSvc.ListWorkflowGraphs(ctx, f.authRead, ListWorkflowGraphsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", GraphState: WorkflowGraphStateIncomplete, Query: "wf-r8-parent",
	})
	if errE != nil || len(listInc.Graphs) != 1 || listInc.Graphs[0].BaseVersion != "2.0.0" || listInc.UIState != "partial" {
		t.Fatalf("Codex R8 P2 #1: ListWorkflowGraphs(incomplete) must include wf-r8-parent@2.0.0 with partial UIState, got %+v err=%v", listInc, errE)
	}
	listValid, errE := f.graphSvc.ListWorkflowGraphs(ctx, f.authRead, ListWorkflowGraphsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", GraphState: WorkflowGraphStateStructurallyValid, Query: "wf-r8-parent",
	})
	if errE != nil || len(listValid.Graphs) != 0 {
		t.Fatalf("Codex R8 P2 #1: ListWorkflowGraphs(structurally-valid) must NOT include incompatible wf-r8-parent@2.0.0, got %+v err=%v", listValid, errE)
	}

	// 2. Codex R8 P2 #2: Browser editor clearing the LAST input, return, and failure mappings by
	// emptying slot inputs MUST clear all three lists and unblock compatibility!
	v2Refs, errE := f.subSvc.ListSubworkflowReferences(ctx, f.authRead, ListSubworkflowReferencesRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ParentWorkflowID: "wf-r8-parent", ParentBaseVersion: "2.0.0",
	})
	if errE != nil || len(v2Refs.References) != 1 {
		t.Fatalf("expected 1 carried-over reference on v2, got %+v err=%v", v2Refs, errE)
	}
	v2RefID := v2Refs.References[0].ReferenceID
	recDet := httptest.NewRecorder()
	reqDet := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-r8-parent/2.0.0", nil)
	reqDet.Header.Set("Authorization", "Bearer "+f.tokFull)
	reqDet.Header.Set("Accept", "text/html")
	f.handler.ServeHTTP(recDet, reqDet)
	if recDet.Code != http.StatusOK {
		t.Fatalf("GET detail v2 expected 200, got %d", recDet.Code)
	}
	actClear, valsClear := extractSubworkflowFormValues(t, recDet.Body.String(), "subworkflow-update")
	if valsClear.Get("clear_input_mappings") != "false" || valsClear.Get("clear_return_mappings") != "false" || valsClear.Get("clear_failure_mappings") != "false" {
		t.Fatalf("expected explicit clear_*_mappings controls in update form, got %v", valsClear)
	}
	// Empty every field of the last rendered input/return/failure slot (keeping clear_*_mappings=false to prove slot clearing works directly!)
	valsClear.Set("inmap_0_source_ref", "")
	valsClear.Set("inmap_0_target", "")
	valsClear.Set("inmap_0_secret_ref_id", "")
	valsClear.Set("retmap_0_output", "")
	valsClear.Set("retmap_0_parent_ref", "")
	valsClear.Set("failmap_0_mode", "")
	valsClear.Set("failmap_0_outcome", "")
	valsClear.Set("reason", "Clear obsolete last input/return/failure mappings from browser editor")
	recCleared := f.doForm(actClear, f.tokFull, valsClear, nil)
	if recCleared.Code != http.StatusSeeOther {
		t.Fatalf("PRG clear-last-mapping expected 303, got %d %s", recCleared.Code, recCleared.Body.String())
	}
	afterClear, gErr := f.refStore.GetReference(ctx, "tenant-a", v2RefID)
	if gErr != nil || len(afterClear.InputMappings) != 0 || len(afterClear.ReturnMappings) != 0 || len(afterClear.FailurePropagation.FailureMappings) != 0 {
		t.Fatalf("Codex R8 P2 #2: clearing last slots in browser form must remove all mappings, got in=%d ret=%d fail=%d err=%v",
			len(afterClear.InputMappings), len(afterClear.ReturnMappings), len(afterClear.FailurePropagation.FailureMappings), gErr)
	}
	asmAfterClear, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: v2RefID,
	})
	if errE != nil || asmAfterClear.State != SubworkflowStateCompatible || asmAfterClear.ReadinessBlocked {
		t.Fatalf("Codex R8 P2 #2: clearing obsolete mappings must unblock compatibility, got state=%v blocked=%v err=%v", asmAfterClear.State, asmAfterClear.ReadinessBlocked, errE)
	}
	// Verify omitted mapping lists in partial JSON update still preserve populated mappings, while explicit empty [] clears them.
	if _, errE := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: v2RefID, ExpectedRevision: afterClear.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "parent_in", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "opt_in"},
		},
		Reason: "Re-add one optional input mapping",
	}); errE != nil {
		t.Fatalf("re-add mapping: %v", errE)
	}
	refPop, _ := f.refStore.GetReference(ctx, "tenant-a", v2RefID)
	csrfR8 := f.fetchCSRF("wf-r8-parent", f.tokFull)
	recOmit := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/update", f.tokFull, csrfR8, map[string]any{
		"reference_id":      v2RefID,
		"expected_revision": refPop.Revision,
		"marked_for_review": true,
		"reason":            "Omitted input_mappings must preserve existing mapping",
	}, nil)
	if recOmit.Code != http.StatusOK {
		t.Fatalf("JSON omitted update expected 200, got %d %s", recOmit.Code, recOmit.Body.String())
	}
	refAfterOmit, _ := f.refStore.GetReference(ctx, "tenant-a", v2RefID)
	if len(refAfterOmit.InputMappings) != 1 {
		t.Fatalf("omitted input_mappings must preserve existing mapping, got %d", len(refAfterOmit.InputMappings))
	}
	recEmptyJSON := f.doJSON(http.MethodPost, "/studio/workflows/subworkflows/update", f.tokFull, csrfR8, map[string]any{
		"reference_id":      v2RefID,
		"expected_revision": refAfterOmit.Revision,
		"input_mappings":    []any{},
		"reason":            "Explicit empty input_mappings [] must clear mapping",
	}, nil)
	if recEmptyJSON.Code != http.StatusOK {
		t.Fatalf("JSON empty [] update expected 200, got %d %s", recEmptyJSON.Code, recEmptyJSON.Body.String())
	}
	refAfterEmpty, _ := f.refStore.GetReference(ctx, "tenant-a", v2RefID)
	if len(refAfterEmpty.InputMappings) != 0 {
		t.Fatalf("explicit empty input_mappings [] must clear mapping, got %d", len(refAfterEmpty.InputMappings))
	}
}

func TestCAPSTD024_CodexRound9ParentIOContractRequiredRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	hasFinding := func(issues []ValidationIssue, code string) bool {
		for _, is := range issues {
			if is.Code == code {
				return true
			}
		}
		return false
	}

	// Seed a child workflow with an intentionally EMPTY registered I/O contract (zero inputs/outputs)
	// and a parent workflow with NO registered I/O contract yet.
	f.seedWorkflow("wf-r9-empty-child", "1.0.0", "env-prod", nil, nil)
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-empty-child", BaseVersion: "1.0.0",
		Reason: "Register intentionally empty child I/O contract",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract child: %v", errE)
	}
	f.seedWorkflow("wf-r9-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "start", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true},
		{NodeID: "call-empty", Kind: WorkflowNodeKindSubworkflow, Label: "Call Empty Child", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r9-empty-child", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e1", FromNodeID: "start", ToNodeID: "call-empty", Kind: WorkflowEdgeKindRequired, Required: true},
	})

	// 1. Without a registered parent I/O contract, even a zero-input child MUST fail closed!
	addNoParentContract, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r9-parent", ParentBaseVersion: "1.0.0", StepNodeID: "call-empty",
		ReferencedWorkflowID: "wf-r9-empty-child", PinnedVersion: "1.0.0",
		Reason: "Bind zero-input child before parent I/O contract exists",
	})
	if errE != nil {
		t.Fatalf("AddSubworkflowReference: %v", errE)
	}
	if addNoParentContract.Assessment.State != SubworkflowStateIncompatible ||
		addNoParentContract.Assessment.Compatible ||
		!addNoParentContract.Assessment.ReadinessBlocked ||
		addNoParentContract.Assessment.ParentContractRegistered ||
		!hasFinding(addNoParentContract.Assessment.InputFindings, "missing-parent-io-contract") {
		t.Fatalf("Codex R9 P2: missing parent I/O contract must block even zero-input child, got %+v", addNoParentContract.Assessment)
	}
	parentValBlocked, errE := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-parent", BaseVersion: "1.0.0",
	})
	if errE != nil || !parentValBlocked.ReadinessBlocked || parentValBlocked.ReadyForDownstream {
		t.Fatalf("Codex R9 P2: parent graph readiness MUST be blocked when parent I/O contract is absent, got %+v err=%v", parentValBlocked, errE)
	}

	// 2. Registering an intentionally EMPTY parent I/O contract satisfies CAP-STD-024 §8/§12 and unblocks readiness!
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-parent", BaseVersion: "1.0.0",
		Reason: "Register intentionally empty parent I/O contract",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract empty parent: %v", errE)
	}
	asmUnblocked, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: addNoParentContract.Reference.ReferenceID,
	})
	if errE != nil || asmUnblocked.State != SubworkflowStateCompatible || !asmUnblocked.Compatible || asmUnblocked.ReadinessBlocked || !asmUnblocked.ParentContractRegistered {
		t.Fatalf("Codex R9 P2: registered empty parent I/O contract must unblock zero-input child, got %+v err=%v", asmUnblocked, errE)
	}
	parentValReady, errE := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-parent", BaseVersion: "1.0.0",
	})
	if errE != nil || parentValReady.ReadinessBlocked || !parentValReady.ReadyForDownstream {
		t.Fatalf("Codex R9 P2: parent graph readiness MUST unblock after registering empty parent I/O contract, got %+v err=%v", parentValReady, errE)
	}

	// 3. Step-output-only mapping without parent I/O contract MUST ALSO fail closed, and unblock once empty parent contract is registered!
	if err := f.toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-r9", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "tool-r9", DisplayName: "tool-r9",
		Version: VersionInfo{SemVer: "1.0.0"}, FunctionalState: ToolStateAvailableReference,
		OutputParameters: []Parameter{{Name: "host", Type: "string", Required: true}},
	}); err != nil {
		t.Fatalf("put tool-r9: %v", err)
	}
	f.seedWorkflow("wf-r9-step-child", "1.0.0", "env-prod", nil, nil)
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-step-child", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{{Name: "target_host", FunctionalType: FunctionalTypeString, Required: true}},
		Reason: "Register step-child I/O contract",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract step-child: %v", errE)
	}
	f.seedWorkflow("wf-r9-step-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-t", Kind: WorkflowNodeKindTool, Label: "Tool", IsStartCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-r9", PinnedVersion: "1.0.0"}},
		{NodeID: "step-s", Kind: WorkflowNodeKindSubworkflow, Label: "Sub", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r9-step-child", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{
		{EdgeID: "es1", FromNodeID: "step-t", ToNodeID: "step-s", Kind: WorkflowEdgeKindRequired, Required: true},
	})
	asmStepBlocked, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authFull, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r9-step-parent", ParentBaseVersion: "1.0.0", StepNodeID: "step-s",
		ReferencedWorkflowID: "wf-r9-step-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-t.host", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "target_host", Required: true},
		},
	})
	if errE != nil || asmStepBlocked.State != SubworkflowStateIncompatible || !asmStepBlocked.ReadinessBlocked || !hasFinding(asmStepBlocked.InputFindings, "missing-parent-io-contract") {
		t.Fatalf("Codex R9 P2: step-output mapping without parent I/O contract must fail closed, got %+v err=%v", asmStepBlocked, errE)
	}
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r9-step-parent", BaseVersion: "1.0.0",
		Reason: "Register intentionally empty parent contract for step-output parent",
	}); errE != nil {
		t.Fatalf("RegisterWorkflowIOContract step-parent: %v", errE)
	}
	asmStepOK, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authFull, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r9-step-parent", ParentBaseVersion: "1.0.0", StepNodeID: "step-s",
		ReferencedWorkflowID: "wf-r9-step-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-t.host", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "target_host", Required: true},
		},
	})
	if errE != nil || asmStepOK.State != SubworkflowStateCompatible || asmStepOK.ReadinessBlocked || !asmStepOK.ParentContractRegistered {
		t.Fatalf("Codex R9 P2: step-output mapping with registered empty parent contract must succeed, got %+v err=%v", asmStepOK, errE)
	}
}

func TestCAPSTD024_CodexRound10OptionalSourceAndEdgeStackRegressions(t *testing.T) {
	f := newSubworkflowFixture(t)
	ctx := context.Background()

	hasFinding := func(issues []ValidationIssue, code string) bool {
		for _, is := range issues {
			if is.Code == code {
				return true
			}
		}
		return false
	}

	// --- 1. Codex R10 P2: Optional parent workflow-input / optional step-output MUST NOT satisfy required child input without default ---
	if err := f.toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-r10-opt", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "tool-r10-opt", DisplayName: "tool-r10-opt",
		Version: VersionInfo{SemVer: "1.0.0"}, FunctionalState: ToolStateAvailableReference,
		OutputParameters: []Parameter{
			{Name: "maybe_out", Type: "string", Required: false},
			{Name: "sure_out", Type: "string", Required: true},
		},
	}); err != nil {
		t.Fatalf("put tool-r10-opt: %v", err)
	}
	f.seedWorkflow("wf-r10-child", "1.0.0", "env-prod", nil, nil)
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r10-child", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "must_in", FunctionalType: FunctionalTypeString, Required: true, HasExplicitDefault: false},
			{Name: "must_with_default", FunctionalType: FunctionalTypeString, Required: true, HasExplicitDefault: true},
			{Name: "opt_in", FunctionalType: FunctionalTypeString, Required: false},
		},
		Reason: "Seed R10 child contract",
	}); errE != nil {
		t.Fatalf("register wf-r10-child: %v", errE)
	}
	f.seedWorkflow("wf-r10-parent", "1.0.0", "env-prod", []WorkflowStepNode{
		{NodeID: "step-t", Kind: WorkflowNodeKindTool, Label: "Tool", IsStartCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-r10-opt", PinnedVersion: "1.0.0"}},
		{NodeID: "step-sub", Kind: WorkflowNodeKindSubworkflow, Label: "Sub", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-r10-child", PinnedVersion: "1.0.0"}},
	}, []WorkflowDependencyEdge{
		{EdgeID: "e1", FromNodeID: "step-t", ToNodeID: "step-sub", Kind: WorkflowEdgeKindRequired, Required: true},
	})
	if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r10-parent", BaseVersion: "1.0.0",
		Inputs: []SubworkflowParamSpec{
			{Name: "maybe", FunctionalType: FunctionalTypeString, Required: false, HasExplicitDefault: false},
			{Name: "maybe_defaulted", FunctionalType: FunctionalTypeString, Required: false, HasExplicitDefault: true},
			{Name: "sure", FunctionalType: FunctionalTypeString, Required: true},
		},
		Reason: "Seed R10 parent contract",
	}); errE != nil {
		t.Fatalf("register wf-r10-parent: %v", errE)
	}

	// 1a. Optional workflow-input `maybe` -> required child input `must_in` MUST fail closed and block parent readiness!
	addOptWF, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r10-parent", ParentBaseVersion: "1.0.0", StepNodeID: "step-sub",
		ReferencedWorkflowID: "wf-r10-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "maybe", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "must_in", Required: true},
		},
		Reason: "Bind optional parent input to required child input",
	})
	if errE != nil {
		t.Fatalf("AddSubworkflowReference opt workflow-input: %v", errE)
	}
	if addOptWF.Assessment.State != SubworkflowStateIncompatible || addOptWF.Assessment.Compatible || !addOptWF.Assessment.ReadinessBlocked ||
		!hasFinding(addOptWF.Assessment.InputFindings, "optional-source-for-required-input") ||
		!hasFinding(addOptWF.Assessment.InputFindings, "missing-required-subworkflow-input") {
		t.Fatalf("Codex R10 P2: optional workflow-input must not satisfy required child input, got %+v", addOptWF.Assessment)
	}
	valParentOpt, errE := f.graphSvc.ValidateWorkflowGraph(ctx, f.authRead, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-r10-parent", BaseVersion: "1.0.0",
	})
	if errE != nil || !valParentOpt.ReadinessBlocked || valParentOpt.ReadyForDownstream {
		t.Fatalf("Codex R10 P2: parent graph readiness MUST block when optional workflow-input feeds required child input, got %+v err=%v", valParentOpt, errE)
	}

	// 1b. Optional step-output `step-t.maybe_out` -> required child input `must_in` MUST ALSO fail closed!
	asmOptStep, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authFull, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r10-parent", ParentBaseVersion: "1.0.0", StepNodeID: "step-sub",
		ReferencedWorkflowID: "wf-r10-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-t.maybe_out", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "must_in", Required: true},
		},
	})
	if errE != nil || asmOptStep.State != SubworkflowStateIncompatible || !asmOptStep.ReadinessBlocked ||
		!hasFinding(asmOptStep.InputFindings, "optional-source-for-required-input") ||
		!hasFinding(asmOptStep.InputFindings, "missing-required-subworkflow-input") {
		t.Fatalf("Codex R10 P2: optional step-output must not satisfy required child input, got %+v err=%v", asmOptStep, errE)
	}

	// 1c. Optional workflow-input WITH explicit default -> required `must_in`, AND optional `maybe` -> `must_with_default` & `opt_in` -> COMPATIBLE!
	updDefaulted, errE := f.subSvc.UpdateSubworkflowReference(ctx, f.authFull, UpdateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ReferenceID: addOptWF.Reference.ReferenceID, ExpectedRevision: addOptWF.Reference.Revision,
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "maybe_defaulted", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "must_in", Required: true},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "maybe", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "must_with_default"},
			{ParentSourceKind: SubworkflowSourceWorkflowInput, ParentSourceRef: "maybe", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "opt_in"},
		},
		Reason: "Bind defaulted/optional compatible sources",
	})
	if errE != nil || updDefaulted.Assessment.State != SubworkflowStateCompatible || !updDefaulted.Assessment.Compatible || updDefaulted.Assessment.ReadinessBlocked {
		t.Fatalf("Codex R10 P2: defaulted source & optional targets should be compatible, got %+v err=%v", updDefaulted, errE)
	}
	// 1d. Required step-output `step-t.sure_out` -> required `must_in` -> COMPATIBLE!
	asmSureStep, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authFull, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod",
		ParentWorkflowID: "wf-r10-parent", ParentBaseVersion: "1.0.0", StepNodeID: "step-sub",
		ReferencedWorkflowID: "wf-r10-child", PinnedVersion: "1.0.0",
		InputMappings: []SubworkflowInputMapping{
			{ParentSourceKind: SubworkflowSourceStepOutput, ParentSourceRef: "step-t.sure_out", ParentFunctionalType: FunctionalTypeString, TargetSubworkflowInput: "must_in", Required: true},
		},
	})
	if errE != nil || asmSureStep.State != SubworkflowStateCompatible || asmSureStep.ReadinessBlocked {
		t.Fatalf("Codex R10 P2: guaranteed step-output should satisfy required child input, got %+v err=%v", asmSureStep, errE)
	}

	// --- 2. Codex R10 P3: DFS edge stack unwind must NOT contaminate OffendingReferenceIDs / OffendingNodeIDs with prior acyclic sibling branches ---
	// Graph: A -> B; B -> C (acyclic, sorted alphabetically BEFORE D!); B -> D -> B (cycle).
	for _, id := range []string{"wf-stk-a", "wf-stk-b", "wf-stk-c", "wf-stk-d"} {
		if id == "wf-stk-b" {
			f.seedWorkflow(id, "1.0.0", "env-prod", []WorkflowStepNode{
				{NodeID: "node-b-to-c", Kind: WorkflowNodeKindSubworkflow, Label: "Call C", IsStartCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-stk-c", PinnedVersion: "1.0.0"}},
				{NodeID: "node-b-to-d", Kind: WorkflowNodeKindSubworkflow, Label: "Call D", IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-stk-d", PinnedVersion: "1.0.0"}},
			}, []WorkflowDependencyEdge{
				{EdgeID: "eb1", FromNodeID: "node-b-to-c", ToNodeID: "node-b-to-d", Kind: WorkflowEdgeKindRequired, Required: true},
			})
		} else if id == "wf-stk-d" {
			f.seedWorkflow(id, "1.0.0", "env-prod", []WorkflowStepNode{
				{NodeID: "node-d-to-b", Kind: WorkflowNodeKindSubworkflow, Label: "Call B", IsStartCandidate: true, IsTerminalCandidate: true, Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-stk-b", PinnedVersion: "1.0.0"}},
			}, nil)
		} else {
			f.seedWorkflow(id, "1.0.0", "env-prod", nil, nil)
		}
		if _, errE := f.subSvc.RegisterWorkflowIOContract(ctx, f.authFull, RegisterWorkflowIOContractRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: id, BaseVersion: "1.0.0", Reason: "empty contract " + id,
		}); errE != nil {
			t.Fatalf("register %s: %v", id, errE)
		}
	}
	refBC, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: "ref-b-to-c",
		ParentWorkflowID: "wf-stk-b", ParentBaseVersion: "1.0.0", StepNodeID: "node-b-to-c",
		ReferencedWorkflowID: "wf-stk-c", PinnedVersion: "1.0.0", Reason: "acyclic sibling B->C",
	})
	if errE != nil {
		t.Fatalf("add ref-b-to-c: %v", errE)
	}
	refBD, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: "ref-b-to-d",
		ParentWorkflowID: "wf-stk-b", ParentBaseVersion: "1.0.0", StepNodeID: "node-b-to-d",
		ReferencedWorkflowID: "wf-stk-d", PinnedVersion: "1.0.0", Reason: "cyclic edge B->D",
	})
	if errE != nil {
		t.Fatalf("add ref-b-to-d: %v", errE)
	}
	refDB, errE := f.subSvc.AddSubworkflowReference(ctx, f.authFull, AddSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: "ref-d-to-b",
		ParentWorkflowID: "wf-stk-d", ParentBaseVersion: "1.0.0", StepNodeID: "node-d-to-b",
		ReferencedWorkflowID: "wf-stk-b", PinnedVersion: "1.0.0", Reason: "back edge D->B",
	})
	if errE != nil {
		t.Fatalf("add ref-d-to-b: %v", errE)
	}
	_ = refBC
	_ = refBD
	_ = refDB

	asmCyc, errE := f.subSvc.ValidateSubworkflowReference(ctx, f.authRead, ValidateSubworkflowReferenceRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReferenceID: "ref-a-to-b",
		ParentWorkflowID: "wf-stk-a", ParentBaseVersion: "1.0.0",
		ReferencedWorkflowID: "wf-stk-b", PinnedVersion: "1.0.0",
	})
	if errE != nil || asmCyc.State != SubworkflowStateRecursionInvalid || !asmCyc.RecursionReport.HasCycle || len(asmCyc.RecursionReport.Cycles) == 0 {
		t.Fatalf("expected recursion-invalid cycle for A->B->D->B, got %+v err=%v", asmCyc, errE)
	}
	for _, cyc := range asmCyc.RecursionReport.Cycles {
		for _, rid := range cyc.OffendingReferenceIDs {
			if rid == "ref-b-to-c" || rid == "ref-a-to-b" {
				t.Fatalf("Codex R10 P3: unrelated ref %q leaked into OffendingReferenceIDs: %+v", rid, cyc)
			}
		}
		for _, nid := range cyc.OffendingNodeIDs {
			if nid == "node-b-to-c" {
				t.Fatalf("Codex R10 P3: unrelated sibling node %q leaked into OffendingNodeIDs: %+v", nid, cyc)
			}
		}
		if strings.Join(cyc.OffendingReferenceIDs, ",") != "ref-b-to-d,ref-d-to-b" {
			t.Fatalf("Codex R10 P3: expected exact participating cycle refs [ref-b-to-d ref-d-to-b], got %+v", cyc.OffendingReferenceIDs)
		}
		if strings.Join(cyc.OffendingNodeIDs, ",") != "node-b-to-d,node-d-to-b" {
			t.Fatalf("Codex R10 P3: expected exact participating cycle nodes [node-b-to-d node-d-to-b], got %+v", cyc.OffendingNodeIDs)
		}
	}
}
