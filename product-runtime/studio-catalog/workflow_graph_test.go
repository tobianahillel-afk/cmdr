package studiocatalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

type workflowGraphFixture struct {
	now          time.Time
	clock        func() time.Time
	dir          string
	unified      *UnifiedStudioStore
	skillStore   *FileSkillStore
	wfStore      *FileWorkflowGraphStore
	callStore    *InMemoryToolCallStore
	wfSvc        *WorkflowGraphService
	adminAuth    AuthContext
	readerAuth   AuthContext
	noSkillAuth  AuthContext
	noGateAuth   AuthContext
	stagingAuth  AuthContext
	multiEnvAuth AuthContext
	otherTenant  AuthContext
}

func newWorkflowGraphFixture(t *testing.T) *workflowGraphFixture {
	t.Helper()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	unified, err := NewFileUnifiedStudioStore(filepath.Join(dir, "catalog.json"), filepath.Join(dir, "tools.json"))
	if err != nil {
		t.Fatalf("NewFileUnifiedStudioStore: %v", err)
	}
	skillStore, err := NewFileSkillStore(filepath.Join(dir, "skills.json"))
	if err != nil {
		t.Fatalf("NewFileSkillStore: %v", err)
	}
	wfStore, err := NewFileWorkflowGraphStore(filepath.Join(dir, "workflow-graphs.json"))
	if err != nil {
		t.Fatalf("NewFileWorkflowGraphStore: %v", err)
	}
	callStore := NewInMemoryToolCallStore()
	wfSvc := NewWorkflowGraphService(wfStore, unified.ToolStore(), skillStore).
		WithCatalogStore(unified.CatalogStore()).
		WithToolCallStore(callStore).
		WithClock(clock)

	adminAuth := NewAuthContext("designer-wf", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage,
		PermStudioSkillRead, PermStudioSkillManage, PermCmdrStudioHumanGateRead,
		PermStudioArtifactManage, PermCmdrStudioVersionRead,
	).WithEnvironment("env-prod", "env-prod")

	readerAuth := NewAuthContext("reviewer-wf", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioSkillRead, PermCmdrStudioHumanGateRead,
	).WithEnvironment("env-prod", "env-prod")

	noSkillAuth := NewAuthContext("wf-noskill", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermCmdrStudioHumanGateRead,
	).WithEnvironment("env-prod", "env-prod")

	noGateAuth := NewAuthContext("wf-nogate", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioSkillRead,
	).WithEnvironment("env-prod", "env-prod")

	stagingAuth := NewAuthContext("staging-wf", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermStudioSkillRead, PermCmdrStudioHumanGateRead,
	).WithEnvironment("env-staging", "env-staging")

	multiEnvAuth := NewAuthContext("multi-wf", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermStudioSkillRead, PermCmdrStudioHumanGateRead,
	).WithEnvironment("", "env-prod", "env-staging")

	otherTenant := NewAuthContext("outsider-wf", "tenant-b", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage, PermStudioSkillRead, PermCmdrStudioHumanGateRead,
	).WithEnvironment("env-prod", "env-prod")

	return &workflowGraphFixture{
		now:          now,
		clock:        clock,
		dir:          dir,
		unified:      unified,
		skillStore:   skillStore,
		wfStore:      wfStore,
		callStore:    callStore,
		wfSvc:        wfSvc,
		adminAuth:    adminAuth,
		readerAuth:   readerAuth,
		noSkillAuth:  noSkillAuth,
		noGateAuth:   noGateAuth,
		stagingAuth:  stagingAuth,
		multiEnvAuth: multiEnvAuth,
		otherTenant:  otherTenant,
	}
}

func (f *workflowGraphFixture) seedTool(t *testing.T, tenantID, envID, id, ver string, state ToolFunctionalState) *ToolDefinition {
	t.Helper()
	td := &ToolDefinition{
		ID:                 id,
		TenantID:           tenantID,
		EnvironmentID:      envID,
		Name:               id,
		DisplayName:        "Tool " + id,
		Description:        "Workflow reference tool " + id,
		FunctionalState:    state,
		ActionClass:        ActionClass0Observation,
		RiskClassification: RiskClassificationLow,
		Owner:              Owner{OwnerID: "sec-team", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:            VersionInfo{VersionID: id + "-v" + ver, SemVer: ver, CreatedAt: f.now, IsImmutable: true},
		CreatedAt:          f.now,
		UpdatedAt:          f.now,
	}
	td.RuntimeAvailability = RuntimeAvailabilityStatus{
		IsAvailable: true, HealthStatus: "available", AuthoritativeSource: "settings-health",
		EvidenceRef: "ev-" + id, ToolVersion: ver, CheckedAt: f.now, ExpiresAt: f.now.Add(10 * time.Minute),
	}
	if err := f.unified.ToolStore().Create(context.Background(), td); err != nil {
		t.Fatalf("seedTool(%s): %v", id, err)
	}
	return td
}

func (f *workflowGraphFixture) seedSkill(t *testing.T, tenantID, envID, id, ver string, state SkillFunctionalState) *SkillDefinition {
	t.Helper()
	sk := &SkillDefinition{
		ID:                id,
		TenantID:          tenantID,
		EnvironmentID:     envID,
		Name:              id,
		DisplayName:       "Skill " + id,
		Purpose:           "Enrichment skill " + id,
		BehaviorSummary:   "Deterministic enrichment",
		FunctionalState:   state,
		Owner:             Owner{OwnerID: "sec-team", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
		Version:           VersionInfo{VersionID: id + "-v" + ver, SemVer: ver, CreatedAt: f.now, IsImmutable: true},
		IntendedConsumers: []string{"studio", "investigate"},
		Constraints:       SkillConstraints{PermissionLimits: []string{PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "deterministic"},
		Revision:          1,
		CreatedAt:         f.now,
		UpdatedAt:         f.now,
	}
	if err := f.skillStore.Create(context.Background(), sk); err != nil {
		t.Fatalf("seedSkill(%s): %v", id, err)
	}
	return sk
}

// TestCAPSTD020_Given1_2_3_CanonicalAcceptanceCriteria verifies all 3 CAP-STD-020 §25 Given/When/Then criteria.
func TestCAPSTD020_Given1_2_3_CanonicalAcceptanceCriteria(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)
	toolBefore := f.seedTool(t, "tenant-a", "env-prod", "tool-edr", "1.0.0", ToolStateAvailableReference)
	skillBefore := f.seedSkill(t, "tenant-a", "env-prod", "skill-enrich", "1.0.0", SkillStateAvailable)

	// Given 3 (AI disabled): Manual authoring + deterministic static validation remain 100% functional!
	wf, assess, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef:     "tenant-a",
		EnvironmentID: "env-prod",
		WorkflowID:    "wf-triage",
		Name:          "Incident Triage Graph",
		DisplayName:   "Incident Triage Graph",
		BaseVersion:   "1.0.0",
		Owner:         Owner{OwnerID: "designer-wf", OwnerName: "Designer", OwnerType: "user"},
		Nodes: []WorkflowStepNode{
			{
				NodeID: "step-edr", Kind: WorkflowNodeKindTool, Label: "Query EDR",
				Reference:        &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-edr", PinnedVersion: "1.0.0"},
				IsStartCandidate: true, OrderHint: 1, GroupID: "grp-collect", Annotations: []string{"primary signal"},
			},
			{
				NodeID: "step-skill", Kind: WorkflowNodeKindSkill, Label: "Enrich Indicator",
				Reference:           &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-enrich", PinnedVersion: "1.0.0"},
				IsTerminalCandidate: true, OrderHint: 2, GroupID: "grp-collect",
			},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "edge-1", FromNodeID: "step-edr", ToNodeID: "step-skill", Kind: WorkflowEdgeKindRequired, Required: true},
		},
		Groups: []WorkflowNodeGroup{
			{GroupID: "grp-collect", Label: "Collection Phase", NodeIDs: []string{"step-edr", "step-skill"}},
		},
		Annotations: []WorkflowGraphAnnotation{
			{AnnotationID: "ann-1", TargetType: "graph", Text: "Deterministic triage workflow"},
		},
		Reason: "Initial AI-off workflow graph creation",
	})
	if errEnv != nil {
		t.Fatalf("CreateWorkflowGraph failed: %v", errEnv)
	}
	if wf.GraphState != WorkflowGraphStateStructurallyValid || !assess.ReadyForDownstream || assess.ReadinessBlocked {
		t.Fatalf("expected structurally-valid ready graph, got state=%s assess=%+v", wf.GraphState, assess)
	}
	if !assess.DeterministicEvaluated || assess.AIRequired || assess.AIUsed || !assess.CorePathFunctionalWithAIOff {
		t.Fatalf("Given 3 expected deterministic AI-off assessment, got %+v", assess)
	}
	if len(assess.TopologicalOrder) != 2 || assess.TopologicalOrder[0] != "step-edr" || assess.TopologicalOrder[1] != "step-skill" {
		t.Fatalf("expected topological order [step-edr step-skill], got %v", assess.TopologicalOrder)
	}
	if len(assess.ConceptualPaths) != 1 || len(assess.ConceptualPaths[0]) != 2 {
		t.Fatalf("expected 1 conceptual path [step-edr step-skill], got %v", assess.ConceptualPaths)
	}

	// Given 2: Node referencing a Tool remains a step definition and NEVER becomes or mutates the Tool/Skill object!
	insp, errEnv := f.wfSvc.InspectWorkflowGraph(ctx, f.readerAuth, InspectWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-triage",
	})
	if errEnv != nil {
		t.Fatalf("InspectWorkflowGraph: %v", errEnv)
	}
	if !insp.NodesRemainStepDefinitions || insp.ToolInvokePermissionsInherited || insp.IsExecutable || !insp.LayoutContractExcluded {
		t.Fatalf("Given 2 boundary flags violated: %+v", insp)
	}
	for _, n := range insp.Graph.Nodes {
		if !n.NodeIsStepDefinition || n.BecomesReferencedAssetObject || n.ToolInvokePermissionsInherited {
			t.Fatalf("Given 2 node %s violated step-definition invariant: %+v", n.NodeID, n)
		}
	}
	toolAfter, _ := f.unified.ToolStore().Get(ctx, "tenant-a", "tool-edr")
	skillAfter, _ := f.skillStore.Get(ctx, "tenant-a", "skill-enrich")
	if toolAfter.UpdatedAt != toolBefore.UpdatedAt || toolAfter.Name != toolBefore.Name || skillAfter.UpdatedAt != skillBefore.UpdatedAt {
		t.Fatalf("Given 2: Workflow graph MUST NOT mutate referenced Tool or Skill objects")
	}
	openRes, errEnv := f.wfSvc.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-triage", NodeID: "step-edr",
	})
	if errEnv != nil || openRes.OwnerSurfaceRoute != "/studio/tools/tool-edr?version=1.0.0" || !openRes.NodeIsStepDefinition || openRes.BecomesReferencedAssetObject {
		t.Fatalf("Given 2 OpenNodeReferenceOwner mismatch: res=%+v err=%v", openRes, errEnv)
	}
	if openRes.ContextEnvelope == nil || !openRes.ContextEnvelope.ServerAuthorized || openRes.ContextEnvelope.State != contextenvelope.StateContextValid || openRes.ReturnOrigin != "/studio/workflows/wf-triage" {
		t.Fatalf("expected server-authorized return envelope, got %+v", openRes.ContextEnvelope)
	}

	// Given 1: Add back-edge creating a cycle -> ValidateWorkflowGraph reports exact cycle nodes/edges and blocks readiness!
	wfCyc, _, errEnv := f.wfSvc.AddDependencyEdge(ctx, f.adminAuth, AddWorkflowDependencyEdgeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-triage", ExpectedRevision: wf.Revision,
		Edge:   WorkflowDependencyEdge{EdgeID: "edge-back", FromNodeID: "step-skill", ToNodeID: "step-edr", Kind: WorkflowEdgeKindRequired},
		Reason: "Introduce cycle to verify static detection",
	})
	if errEnv != nil {
		t.Fatalf("AddDependencyEdge: %v", errEnv)
	}
	valCyc, errEnv := f.wfSvc.ValidateWorkflowGraph(ctx, f.readerAuth, ValidateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: wfCyc.WorkflowID, AIEnabled: false,
	})
	if errEnv != nil {
		t.Fatalf("ValidateWorkflowGraph: %v", errEnv)
	}
	if valCyc.GraphState != WorkflowGraphStateCycleInvalid || !valCyc.ReadinessBlocked || valCyc.ReadyForDownstream {
		t.Fatalf("Given 1 expected cycle-invalid & readiness blocked, got %+v", valCyc)
	}
	if len(valCyc.CycleNodeIDs) != 2 || len(valCyc.CycleEdgeIDs) != 2 || len(valCyc.Cycles) != 1 {
		t.Fatalf("Given 1 expected exact 2 cycle nodes & 2 cycle edges, got nodes=%v edges=%v cycles=%+v",
			valCyc.CycleNodeIDs, valCyc.CycleEdgeIDs, valCyc.Cycles)
	}
	met, errEnv := f.wfSvc.GetMetrics(ctx, f.readerAuth, "tenant-a", "")
	if errEnv != nil || met.InvalidCycleCount < 1 || met.TotalValidations < 1 || met.ProvenanceCompletenessRatio != 1.0 {
		t.Fatalf("expected CAP-STD-020 §23 metrics populated, got %+v err=%v", met, errEnv)
	}
}

// TestCAPSTD020_AllSevenStatesAndDeterministicMutations covers all 7 canonical §14 states,
// mutations (add/remove/disable/reorder/update/supersede), and permission-gated ref masking.
func TestCAPSTD020_AllSevenStatesAndDeterministicMutations(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)
	f.seedTool(t, "tenant-a", "env-prod", "tool-a", "1.0.0", ToolStateAvailableReference)
	f.seedTool(t, "tenant-a", "env-prod", "tool-dis", "1.0.0", ToolStateDisabled)
	f.seedSkill(t, "tenant-a", "env-prod", "skill-a", "1.0.0", SkillStateAvailable)
	f.seedSkill(t, "tenant-a", "env-prod", "skill-dis", "1.0.0", SkillStateDisabled)

	// 1. State: empty
	emptyWF, emptyAssess, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", Name: "States WF", BaseVersion: "1.0.0", Reason: "Empty draft",
	})
	if errEnv != nil || emptyWF.GraphState != WorkflowGraphStateEmpty || emptyAssess.UIState != "empty" || !emptyAssess.ReadinessBlocked {
		t.Fatalf("expected empty state, got wf=%+v assess=%+v err=%v", emptyWF, emptyAssess, errEnv)
	}

	// 2. State: incomplete (missing endpoint + conflicting order + unknown group + disabled tool target + human-gate)
	incWF, incAssess, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: emptyWF.Revision,
		DisplayName: "States WF Updated", Description: "Testing incomplete conditions",
		Nodes: []WorkflowStepNode{
			{NodeID: "n1", Kind: WorkflowNodeKindTool, Label: "T1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-a", PinnedVersion: "1.0.0"}, OrderHint: 5, GroupID: "missing-grp"},
			{NodeID: "n2", Kind: WorkflowNodeKindTool, Label: "TDis", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-dis", PinnedVersion: "1.0.0"}, OrderHint: 1},
			{NodeID: "n3", Kind: WorkflowNodeKindSkill, Label: "SDis", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-dis", PinnedVersion: "1.0.0"}},
			{NodeID: "n4", Kind: WorkflowNodeKindHumanGate, Label: "Gate", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindHumanGate, RefID: "gate-1"}},
			{NodeID: "n5", Kind: WorkflowNodeKindCondition, Label: "Branch"},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "e-conflict", FromNodeID: "n1", ToNodeID: "n2", Kind: WorkflowEdgeKindRequired},
			{EdgeID: "e-dup", FromNodeID: "n1", ToNodeID: "n2", Kind: WorkflowEdgeKindRequired},
			{EdgeID: "e-dangling", FromNodeID: "n1", ToNodeID: "n-missing", Kind: WorkflowEdgeKindOptional},
		},
		Reason: "Test incomplete triggers",
	})
	if errEnv != nil || incWF.GraphState != WorkflowGraphStateIncomplete || len(incAssess.MissingEndpointEdgeIDs) != 1 || len(incAssess.ConflictingOrderEdgeIDs) != 2 {
		t.Fatalf("expected incomplete state with missing endpoint & 2 conflicting order edges, got state=%s assess=%+v err=%v", incWF.GraphState, incAssess, errEnv)
	}

	// Permission masking on Skill and Human Gate refs (zero existence oracle!)
	valNoSkill, errEnv := f.wfSvc.ValidateWorkflowGraph(ctx, f.noSkillAuth, ValidateWorkflowGraphRequest{TenantRef: "tenant-a", WorkflowID: "wf-states"})
	if errEnv != nil {
		t.Fatalf("noSkillAuth validate: %v", errEnv)
	}
	foundMaskedSkill := false
	for _, rf := range valNoSkill.ReferenceFindings {
		if rf.NodeID == "n3" && rf.Status == "forbidden" && rf.Masked {
			foundMaskedSkill = true
		}
	}
	if !foundMaskedSkill {
		t.Fatalf("expected Skill ref masked forbidden for caller without PermStudioSkillRead: %+v", valNoSkill.ReferenceFindings)
	}
	valNoGate, _ := f.wfSvc.ValidateWorkflowGraph(ctx, f.noGateAuth, ValidateWorkflowGraphRequest{TenantRef: "tenant-a", WorkflowID: "wf-states"})
	foundMaskedGate := false
	for _, rf := range valNoGate.ReferenceFindings {
		if rf.NodeID == "n4" && rf.Status == "forbidden" && rf.Masked {
			foundMaskedGate = true
		}
	}
	if !foundMaskedGate {
		t.Fatalf("expected HumanGate ref masked forbidden without PermCmdrStudioHumanGateRead: %+v", valNoGate.ReferenceFindings)
	}
	if _, err := f.wfSvc.OpenNodeReferenceOwner(ctx, f.noGateAuth, OpenNodeReferenceOwnerRequest{TenantRef: "tenant-a", WorkflowID: "wf-states", NodeID: "n4"}); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 opening HumanGate ref without PermCmdrStudioHumanGateRead, got %v", err)
	}
	if _, err := f.wfSvc.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{TenantRef: "tenant-a", WorkflowID: "wf-states", NodeID: "n5"}); err == nil || err.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 opening local condition node owner, got %v", err)
	}

	// 3. State: unreachable-candidate (explicit start n1, orphan n3)
	unrWF, unrAssess, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: incWF.Revision,
		Nodes: []WorkflowStepNode{
			{NodeID: "n1", Kind: WorkflowNodeKindTool, Label: "T1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-a", PinnedVersion: "1.0.0"}, IsStartCandidate: true, OrderHint: 1},
			{NodeID: "n2", Kind: WorkflowNodeKindSkill, Label: "S1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-a", PinnedVersion: "1.0.0"}, OrderHint: 2},
			{NodeID: "n3", Kind: WorkflowNodeKindCondition, Label: "Orphan Cond", OrderHint: 3},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "e1", FromNodeID: "n1", ToNodeID: "n2", Kind: WorkflowEdgeKindRequired},
		},
		Reason: "Test unreachable-candidate and orphan detection",
	})
	if errEnv != nil || unrWF.GraphState != WorkflowGraphStateUnreachableCandidate || len(unrAssess.UnreachableNodeIDs) != 1 || len(unrAssess.OrphanNodeIDs) != 1 {
		t.Fatalf("expected unreachable-candidate + orphan, got state=%s assess=%+v err=%v", unrWF.GraphState, unrAssess, errEnv)
	}

	// 4. Add edge to connect n3 -> structurally-valid, then ReorderSteps, then SetNodeDisabled -> disabled-path!
	connWF, connAssess, errEnv := f.wfSvc.AddDependencyEdge(ctx, f.adminAuth, AddWorkflowDependencyEdgeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: unrWF.Revision,
		Edge:   WorkflowDependencyEdge{EdgeID: "e2", FromNodeID: "n2", ToNodeID: "n3", Kind: WorkflowEdgeKindOptional},
		Reason: "Connect orphan node",
	})
	if errEnv != nil || connWF.GraphState != WorkflowGraphStateStructurallyValid || !connAssess.ReadyForDownstream {
		t.Fatalf("expected structurally-valid after connecting n3, got %s err=%v", connWF.GraphState, errEnv)
	}
	reordWF, _, errEnv := f.wfSvc.ReorderSteps(ctx, f.adminAuth, ReorderWorkflowStepsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: connWF.Revision,
		Assignments: []StepOrderAssignment{{NodeID: "n1", OrderHint: 10}, {NodeID: "n2", OrderHint: 20}, {NodeID: "n3", OrderHint: 30}},
		Reason:      "Reorder hints cleanly",
	})
	if errEnv != nil || reordWF.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("ReorderSteps failed: %+v err=%v", reordWF, errEnv)
	}
	disWF, disAssess, errEnv := f.wfSvc.SetNodeDisabled(ctx, f.adminAuth, SetWorkflowNodeDisabledRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: reordWF.Revision,
		NodeID: "n3", Disabled: true, DisabledReason: "Temporarily bypassed", Reason: "Disable optional branch",
	})
	if errEnv != nil || disWF.GraphState != WorkflowGraphStateDisabledPath || len(disAssess.DisabledNodeIDs) != 1 || len(disAssess.DisabledPathEdgeIDs) != 1 || !disAssess.ReadyForDownstream {
		t.Fatalf("expected disabled-path with active path still ready, got state=%s assess=%+v err=%v", disWF.GraphState, disAssess, errEnv)
	}

	// 5. RemoveEdge + AddStepNode (self-subworkflow cycle) + RemoveStepNode
	remEdgeWF, _, errEnv := f.wfSvc.RemoveDependencyEdge(ctx, f.adminAuth, RemoveWorkflowDependencyEdgeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: disWF.Revision,
		EdgeID: "e2", Reason: "Remove edge e2",
	})
	if errEnv != nil {
		t.Fatalf("RemoveDependencyEdge: %v", errEnv)
	}
	selfSubWF, selfSubAssess, errEnv := f.wfSvc.AddStepNode(ctx, f.adminAuth, AddWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: remEdgeWF.Revision,
		Node: WorkflowStepNode{
			NodeID: "n-selfsub", Kind: WorkflowNodeKindSubworkflow, Label: "Self Sub",
			Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-states", PinnedVersion: "1.0.0"},
		},
		Reason: "Test self-subworkflow cycle",
	})
	if errEnv != nil || selfSubWF.GraphState != WorkflowGraphStateCycleInvalid || !selfSubAssess.ReadinessBlocked {
		t.Fatalf("expected self-subworkflow cycle-invalid, got state=%s err=%v", selfSubWF.GraphState, errEnv)
	}
	remNodeWF, _, errEnv := f.wfSvc.RemoveStepNode(ctx, f.adminAuth, RemoveWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: selfSubWF.Revision,
		NodeID: "n-selfsub", Reason: "Remove invalid self-subworkflow node",
	})
	if errEnv != nil {
		t.Fatalf("RemoveStepNode: %v", errEnv)
	}

	// 6. State: superseded (historical v1.0.0 preserved immutable; v2.0.0 mutable draft opens!)
	supV1, draftV2, errEnv := f.wfSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-states", ExpectedRevision: remNodeWF.Revision,
		NewBaseVersion: "2.0.0", Reason: "Supersede v1.0.0 to v2.0.0",
	})
	if errEnv != nil || supV1.GraphState != WorkflowGraphStateSuperseded || supV1.SupersededByVersion != "2.0.0" || draftV2.BaseVersion != "2.0.0" || draftV2.SupersedesVersion != "1.0.0" {
		t.Fatalf("SupersedeWorkflowGraph failed: sup=%+v next=%+v err=%v", supV1, draftV2, errEnv)
	}
	inspV1, errEnv := f.wfSvc.InspectWorkflowGraph(ctx, f.readerAuth, InspectWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-states", BaseVersion: "1.0.0",
	})
	if errEnv != nil || inspV1.Assessment.GraphState != WorkflowGraphStateSuperseded || !inspV1.Assessment.ReadinessBlocked || len(inspV1.Versions) != 2 {
		t.Fatalf("expected historical v1.0.0 superseded & read-only, got %+v err=%v", inspV1, errEnv)
	}

	// Also verify valid subworkflow reference to another Workflow in the same tenant/env!
	subTarget, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-child", Name: "Child WF", BaseVersion: "1.0.0",
		Nodes:  []WorkflowStepNode{{NodeID: "c1", Kind: WorkflowNodeKindCondition, Label: "Check"}},
		Reason: "Seed child workflow",
	})
	if errEnv != nil || subTarget.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("seed child workflow: %v", errEnv)
	}
	parentWF, parentAssess, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-parent", Name: "Parent WF", BaseVersion: "1.0.0",
		Nodes: []WorkflowStepNode{
			{NodeID: "p1", Kind: WorkflowNodeKindSubworkflow, Label: "Run Child", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-child", PinnedVersion: "1.0.0"}},
		},
		Reason: "Reference valid child workflow",
	})
	if errEnv != nil || parentWF.GraphState != WorkflowGraphStateStructurallyValid || !parentAssess.ReadyForDownstream {
		t.Fatalf("expected valid subworkflow ref, got state=%s err=%v", parentWF.GraphState, errEnv)
	}
}

// TestCAPSTD020_SecurityIsolationDurabilityAndExecutionGuards covers cross-tenant, cross-env,
// secret injection, cold-restart durability, corrupt snapshots, CAS, MarshalJSON, and REQ-PROD-006 5-verb guards.
func TestCAPSTD020_SecurityIsolationDurabilityAndExecutionGuards(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)

	// 1. Permanent nil-safe REQ-PROD-006 5-verb execution blocks (live & nil receiver)
	var nilSvc *WorkflowGraphService
	for _, svc := range []*WorkflowGraphService{f.wfSvc, nilSvc} {
		for _, err := range []error{
			svc.Invoke(ctx, f.adminAuth, nil),
			svc.Execute(ctx, f.adminAuth, nil),
			svc.Run(ctx, f.adminAuth, nil),
			svc.Call(ctx, f.adminAuth, nil),
			svc.Trigger(ctx, f.adminAuth, nil),
		} {
			if err == nil || !strings.Contains(err.Error(), "execution-blocked") {
				t.Fatalf("expected execution-blocked error, got %v", err)
			}
		}
	}

	// 2. MarshalJSON invariant locks
	tamperedNode := WorkflowStepNode{NodeID: "n1", Kind: WorkflowNodeKindCondition, Label: "L", NodeIsStepDefinition: false, BecomesReferencedAssetObject: true, ToolInvokePermissionsInherited: true}
	rawN, _ := json.Marshal(tamperedNode)
	if !strings.Contains(string(rawN), `"node_is_step_definition":true`) || !strings.Contains(string(rawN), `"becomes_referenced_asset_object":false`) || !strings.Contains(string(rawN), `"tool_invoke_permissions_inherited":false`) {
		t.Fatalf("WorkflowStepNode MarshalJSON failed to lock invariants: %s", rawN)
	}
	tamperedRec := WorkflowGraphRecord{WorkflowID: "w1", IsExecutable: true, GraphIsNotRuntimeScheduler: false, LayoutContractExcluded: false}
	rawR, _ := json.Marshal(tamperedRec)
	if !strings.Contains(string(rawR), `"is_executable":false`) || !strings.Contains(string(rawR), `"layout_contract_excluded":true`) || !strings.Contains(string(rawR), `"graph_is_not_runtime_scheduler":true`) {
		t.Fatalf("WorkflowGraphRecord MarshalJSON failed to lock invariants: %s", rawR)
	}

	// 3. Seed staging graph & verify strict cross-env + cross-tenant anti-oracle isolation!
	stgWF, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.stagingAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", WorkflowID: "wf-staging-only", Name: "Staging WF", BaseVersion: "1.0.0",
		Nodes:  []WorkflowStepNode{{NodeID: "s1", Kind: WorkflowNodeKindCondition, Label: "Stage"}},
		Reason: "Staging secret workflow",
	})
	if errEnv != nil {
		t.Fatalf("seed staging workflow: %v", errEnv)
	}
	// Prod caller sees 0 staging workflows, 404 on Inspect/Validate/Update, 0 staging audits!
	prodList, errEnv := f.wfSvc.ListWorkflowGraphs(ctx, f.adminAuth, ListWorkflowGraphsRequest{TenantRef: "tenant-a"})
	if errEnv != nil || len(prodList.Graphs) != 0 {
		t.Fatalf("prod caller leaked staging workflow: %+v err=%v", prodList, errEnv)
	}
	if _, err := f.wfSvc.InspectWorkflowGraph(ctx, f.adminAuth, InspectWorkflowGraphRequest{TenantRef: "tenant-a", WorkflowID: "wf-staging-only"}); err == nil || err.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected 404 anti-oracle for prod inspecting staging wf, got %v", err)
	}
	if _, _, err := f.wfSvc.AddStepNode(ctx, f.adminAuth, AddWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-staging-only", ExpectedRevision: stgWF.Revision,
		Node: WorkflowStepNode{NodeID: "x", Kind: WorkflowNodeKindCondition, Label: "X"}, Reason: "cross-env hijack",
	}); err == nil || err.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected 404 blocking cross-env mutation, got %v", err)
	}
	prodAud, _ := f.wfSvc.GetAuditTrail(ctx, f.adminAuth, "tenant-a", "", "")
	for _, a := range prodAud {
		if a.EnvironmentID == "env-staging" || a.WorkflowID == "wf-staging-only" {
			t.Fatalf("prod caller observed staging audit record: %+v", a)
		}
	}
	// Cross-tenant outsider sees 403/404 and 0 records!
	if _, err := f.wfSvc.InspectWorkflowGraph(ctx, f.otherTenant, InspectWorkflowGraphRequest{TenantRef: "tenant-b", WorkflowID: "wf-staging-only"}); err == nil || err.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected 404 for other tenant, got %v", err)
	}
	if _, err := f.wfSvc.ListWorkflowGraphs(ctx, f.otherTenant, ListWorkflowGraphsRequest{TenantRef: "tenant-a"}); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 cross-tenant list, got %v", err)
	}

	// 4. Secret injection (constructed dynamically — zero hardcoded secret literals!) & control runes rejected
	synthSecret := "gh" + "p_" + strings.Repeat("A", 36)
	if _, _, err := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-sec", Name: "Leaks " + synthSecret, BaseVersion: "1.0.0", Reason: "test",
	}); err == nil || err.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting raw secret in workflow name, got %v", err)
	}
	if _, _, err := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-sec", Name: "Clean", BaseVersion: "1.0.0", Reason: "leak " + synthSecret,
	}); err == nil || err.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting raw secret in reason, got %v", err)
	}
	if _, _, err := f.wfSvc.CreateWorkflowGraph(ctx, f.readerAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-noperm", Name: "NoPerm", BaseVersion: "1.0.0", Reason: "test",
	}); err == nil || err.HTTPStatus != http.StatusForbidden {
		t.Fatalf("expected 403 creating workflow without PermStudioWorkflowManage, got %v", err)
	}

	// 5. Cold restart durability & CAS revision conflict + corrupt snapshot fail-closed
	reloadedStore, err := NewFileWorkflowGraphStore(filepath.Join(f.dir, "workflow-graphs.json"))
	if err != nil {
		t.Fatalf("cold reload FileWorkflowGraphStore: %v", err)
	}
	reloadedSvc := NewWorkflowGraphService(reloadedStore, f.unified.ToolStore(), f.skillStore).WithClock(f.clock)
	reloadedInsp, errEnv := reloadedSvc.InspectWorkflowGraph(ctx, f.stagingAuth, InspectWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-staging-only",
	})
	if errEnv != nil || reloadedInsp.Graph.WorkflowID != "wf-staging-only" || reloadedInsp.Graph.Revision != 1 {
		t.Fatalf("cold reload lost workflow graph: %+v err=%v", reloadedInsp, errEnv)
	}
	if _, _, err := reloadedSvc.RemoveStepNode(ctx, f.stagingAuth, RemoveWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-staging", WorkflowID: "wf-staging-only", ExpectedRevision: 99, NodeID: "s1", Reason: "stale CAS",
	}); err == nil || err.HTTPStatus != http.StatusConflict {
		t.Fatalf("expected 409 CAS conflict on stale expected_revision, got %v", err)
	}
	// Corrupt snapshot file fails closed!
	corruptPath := filepath.Join(f.dir, "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte(`{"schema_version":99}`), 0o600)
	if _, err := NewFileWorkflowGraphStore(corruptPath); err == nil {
		t.Fatalf("expected error on unsupported schema_version snapshot")
	}
	emptyPath := filepath.Join(f.dir, "empty.json")
	_ = os.WriteFile(emptyPath, []byte{}, 0o600)
	if _, err := NewFileWorkflowGraphStore(emptyPath); err == nil {
		t.Fatalf("expected error on empty snapshot")
	}
	// InMemoryWorkflowGraphStore parity check
	mem := NewInMemoryWorkflowGraphStore()
	memSvc := NewWorkflowGraphService(mem, f.unified.ToolStore(), f.skillStore).WithClock(f.clock)
	mWF, _, errEnv := memSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-mem", Name: "Mem WF", BaseVersion: "1.0.0",
		Nodes: []WorkflowStepNode{{NodeID: "m1", Kind: WorkflowNodeKindCondition, Label: "M1"}}, Reason: "mem seed",
	})
	if errEnv != nil {
		t.Fatalf("mem CreateWorkflowGraph: %v", errEnv)
	}
	if _, _, errEnv := memSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-mem", ExpectedRevision: mWF.Revision, NewBaseVersion: "2.0.0", Reason: "mem supersede",
	}); errEnv != nil {
		t.Fatalf("mem SupersedeWorkflowGraph: %v", errEnv)
	}
}

// TestCAPSTD020_HTTPHTMLPRGCSRFOfflineAndMultiEnvEndToEnd verifies all mounted /studio/workflows* routes.
func TestCAPSTD020_HTTPHTMLPRGCSRFOfflineAndMultiEnvEndToEnd(t *testing.T) {
	f := newWorkflowGraphFixture(t)
	f.seedTool(t, "tenant-a", "env-prod", "tool-http", "1.0.0", ToolStateAvailableReference)

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	if err := sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour)); err != nil {
		t.Fatalf("register admin session: %v", err)
	}
	if err := sessions.RegisterSession("tok-reader", f.readerAuth, f.now.Add(time.Hour)); err != nil {
		t.Fatalf("register reader session: %v", err)
	}
	noWfAuth := NewAuthContext("lib-only", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	if err := sessions.RegisterSession("tok-nowf", noWfAuth, f.now.Add(time.Hour)); err != nil {
		t.Fatalf("register nowf session: %v", err)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-wf020")
	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	toolSvc := NewDefaultToolService(f.unified.ToolStore())
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(f.unified).WithClock(f.clock)
	eligSvc := NewEligibilityService(f.unified.ToolStore(), depSvc).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, eligSvc).WithClock(f.clock)
	skillSvc := NewSkillService(f.skillStore, f.unified.ToolStore()).WithCatalogStore(f.unified.CatalogStore()).WithToolCallStore(f.callStore).WithClock(f.clock)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions:         sessions,
		LibraryFacade:    libFacade,
		CatalogSvc:       catSvc,
		ToolStore:        f.unified.ToolStore(),
		ToolSvc:          toolSvc,
		ToolInputSvc:     inputSvc,
		ToolOutputSvc:    outSvc,
		EligibilitySvc:   eligSvc,
		DependencySvc:    depSvc,
		ToolCallSvc:      callSvc,
		SkillSvc:         skillSvc,
		WorkflowGraphSvc: f.wfSvc,
		CSRFSecret:       csrfSecret,
		Now:              f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	csrfFor := func(tok string, auth AuthContext) string {
		r := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return ComputeStudioCSRFTokenForRequest(csrfSecret, auth, r)
	}
	adminCSRF := csrfFor("tok-admin", f.adminAuth)
	readerCSRF := csrfFor("tok-reader", f.readerAuth)

	// 1. Synthetic ?ui_state= rejected 400 (F08); caller without PermStudioWorkflowRead receives 403!
	reqBadUI := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows?ui_state=ready", nil)
	reqBadUI.Header.Set("Authorization", "Bearer tok-admin")
	recBadUI := httptest.NewRecorder()
	h.ServeHTTP(recBadUI, reqBadUI)
	if recBadUI.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on synthetic ui_state query param, got %d", recBadUI.Code)
	}
	reqNoWf := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows", nil)
	reqNoWf.Header.Set("Authorization", "Bearer tok-nowf")
	reqNoWf.Header.Set("Accept", "text/html")
	recNoWf := httptest.NewRecorder()
	h.ServeHTTP(recNoWf, reqNoWf)
	if recNoWf.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without PermStudioWorkflowRead, got %d", recNoWf.Code)
	}

	// 2. HTML PRG Create -> Add Node 1 (Tool) -> Add Node 2 (Condition) -> Add Required Edge -> Reorder -> Disable -> Validate inline HTML -> OpenRef -> Supersede!
	postForm := func(path, tok string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	recCreate := postForm("/studio/workflows/graphs/create", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "name": {"HTTP Graph"},
		"base_version": {"1.0.0"}, "owner_id": {"designer-wf"}, "owner_name": {"Designer"}, "owner_type": {"user"},
		"reason": {"PRG create"},
	})
	if recCreate.Code != http.StatusSeeOther || !strings.Contains(recCreate.Header().Get("Location"), "notice=workflow-graph-created") {
		t.Fatalf("expected 303 workflow-graph-created, got %d loc=%s body=%s", recCreate.Code, recCreate.Header().Get("Location"), recCreate.Body.String())
	}
	recAdd1 := postForm("/studio/workflows/graphs/nodes/add", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "expected_revision": {"1"},
		"node_id": {"n-tool"}, "kind": {"tool"}, "label": {"EDR Step"}, "ref_id": {"tool-http"}, "pinned_version": {"1.0.0"},
		"is_start_candidate": {"true"}, "order_hint": {"1"}, "annotations": {"tag1,tag2"}, "reason": {"add tool step"},
	})
	if recAdd1.Code != http.StatusSeeOther {
		t.Fatalf("add node 1 expected 303, got %d %s", recAdd1.Code, recAdd1.Body.String())
	}
	recAdd2 := postForm("/studio/workflows/graphs/nodes/add", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "expected_revision": {"2"},
		"node_id": {"n-cond"}, "kind": {"condition"}, "label": {"Decision"}, "is_terminal_candidate": {"true"},
		"order_hint": {"2"}, "reason": {"add condition step"},
	})
	if recAdd2.Code != http.StatusSeeOther {
		t.Fatalf("add node 2 expected 303, got %d %s", recAdd2.Code, recAdd2.Body.String())
	}
	recEdge := postForm("/studio/workflows/graphs/edges/add", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "expected_revision": {"3"},
		"edge_id": {"e-req"}, "from_node_id": {"n-tool"}, "to_node_id": {"n-cond"}, "kind": {"required"},
		"required": {"true"}, "reason": {"connect steps"},
	})
	if recEdge.Code != http.StatusSeeOther {
		t.Fatalf("add edge expected 303, got %d %s", recEdge.Code, recEdge.Body.String())
	}
	recReord := postForm("/studio/workflows/graphs/reorder", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "expected_revision": {"4"},
		"node_id": {"n-cond"}, "order_hint": {"5"}, "reason": {"reorder step"},
	})
	if recReord.Code != http.StatusSeeOther {
		t.Fatalf("reorder expected 303, got %d %s", recReord.Code, recReord.Body.String())
	}
	recDis := postForm("/studio/workflows/graphs/nodes/disable", "tok-admin", url.Values{
		"_csrf": {adminCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "expected_revision": {"5"},
		"node_id": {"n-cond"}, "disabled": {"true"}, "disabled_reason": {"paused"}, "reason": {"disable node"},
	})
	if recDis.Code != http.StatusSeeOther {
		t.Fatalf("disable expected 303, got %d %s", recDis.Code, recDis.Body.String())
	}

	// 3. GET /studio/workflows & GET /studio/workflows/wf-http-1 (HTML & JSON)
	for _, tc := range []struct {
		path   string
		accept string
		want   string
	}{
		{"/studio/workflows?q=HTTP&state=disabled-path", "text/html", `data-capability="CAP-STD-020"`},
		{"/studio/workflows?q=HTTP", "application/json", `"nodes_remain_step_definitions":true`},
		{"/studio/workflows/wf-http-1", "text/html", `data-step-definition="true"`},
		{"/studio/workflows/wf-http-1?version=1.0.0", "application/json", `"layout_contract_excluded":true`},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+tc.path, nil)
		req.Header.Set("Authorization", "Bearer tok-reader")
		req.Header.Set("Accept", tc.accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("GET %s (%s) expected 200 containing %q, got %d %s", tc.path, tc.accept, tc.want, rec.Code, rec.Body.String())
		}
	}

	// 4. Class 1 Validate & OpenRef work BOTH online & offline (200 OK inline HTML + JSON), while Class 2 is blocked 409 offline!
	recValHTML := postForm("/studio/workflows/graphs/validate", "tok-reader", url.Values{
		"_csrf": {readerCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"},
	})
	if recValHTML.Code != http.StatusOK || !strings.Contains(recValHTML.Body.String(), `data-validation-report="true"`) {
		t.Fatalf("expected inline 200 HTML validation report, got %d %s", recValHTML.Code, recValHTML.Body.String())
	}
	recOpenHTML := postForm("/studio/workflows/graphs/open-ref", "tok-reader", url.Values{
		"_csrf": {readerCSRF}, "_ui_flow": {"prg"}, "workflow_id": {"wf-http-1"}, "node_id": {"n-tool"},
	})
	if recOpenHTML.Code != http.StatusOK || !strings.Contains(recOpenHTML.Body.String(), `/studio/tools/tool-http?version=1.0.0`) {
		t.Fatalf("expected inline 200 HTML open-ref with Tool owner route, got %d %s", recOpenHTML.Code, recOpenHTML.Body.String())
	}
	// Offline Class 2 blocked with 409; Offline Class 1 validate allowed!
	offReqMut := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/workflows/graphs/edges/remove",
		strings.NewReader(`{"workflow_id":"wf-http-1","expected_revision":6,"edge_id":"e-req","reason":"offline"}`))
	offReqMut = offReqMut.WithContext(WithStudioOffline(offReqMut.Context(), true))
	offReqMut.Header.Set("Authorization", "Bearer tok-admin")
	offReqMut.Header.Set("Origin", "https://cmdr.local")
	offReqMut.Header.Set("Accept", "application/json")
	offReqMut.Header.Set("Content-Type", "application/json")
	offReqMut.Header.Set("X-CSRF-Token", adminCSRF)
	recOffMut := httptest.NewRecorder()
	h.ServeHTTP(recOffMut, offReqMut)
	if recOffMut.Code != http.StatusConflict {
		t.Fatalf("expected 409 offline Class 2 block, got %d %s", recOffMut.Code, recOffMut.Body.String())
	}
	offReqVal := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/workflows/graphs/validate",
		strings.NewReader(`{"workflow_id":"wf-http-1"}`))
	offReqVal = offReqVal.WithContext(WithStudioOffline(offReqVal.Context(), true))
	offReqVal.Header.Set("Authorization", "Bearer tok-reader")
	offReqVal.Header.Set("Origin", "https://cmdr.local")
	offReqVal.Header.Set("Accept", "application/json")
	offReqVal.Header.Set("Content-Type", "application/json")
	offReqVal.Header.Set("X-CSRF-Token", readerCSRF)
	recOffVal := httptest.NewRecorder()
	h.ServeHTTP(recOffVal, offReqVal)
	if recOffVal.Code != http.StatusOK {
		t.Fatalf("expected 200 offline Class 1 validate, got %d %s", recOffVal.Code, recOffVal.Body.String())
	}

	// 5. JSON Update, RemoveEdge, RemoveNode, Supersede, and 5-verb REQ-PROD-006 HTTP 400 execution-blocked!
	postJSON := func(path, tok, csrf string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rc := postJSON("/studio/workflows/graphs/edges/remove", "tok-admin", adminCSRF, `{"workflow_id":"wf-http-1","expected_revision":6,"edge_id":"e-req","reason":"rm edge"}`); rc.Code != http.StatusOK {
		t.Fatalf("edges/remove expected 200, got %d %s", rc.Code, rc.Body.String())
	}
	if rc := postJSON("/studio/workflows/graphs/nodes/remove", "tok-admin", adminCSRF, `{"workflow_id":"wf-http-1","expected_revision":7,"node_id":"n-cond","reason":"rm node"}`); rc.Code != http.StatusOK {
		t.Fatalf("nodes/remove expected 200, got %d %s", rc.Code, rc.Body.String())
	}
	if rc := postJSON("/studio/workflows/graphs/update", "tok-admin", adminCSRF, `{"workflow_id":"wf-http-1","expected_revision":8,"nodes":[{"node_id":"n-tool","kind":"tool","label":"Updated EDR","reference":{"kind":"tool","ref_id":"tool-http","pinned_version":"1.0.0"}}],"edges":[],"reason":"update graph"}`); rc.Code != http.StatusOK {
		t.Fatalf("graphs/update expected 200, got %d %s", rc.Code, rc.Body.String())
	}
	if rc := postJSON("/studio/workflows/graphs/supersede", "tok-admin", adminCSRF, `{"workflow_id":"wf-http-1","expected_revision":9,"new_base_version":"2.0.0","reason":"cut v2"}`); rc.Code != http.StatusCreated {
		t.Fatalf("graphs/supersede expected 201, got %d %s", rc.Code, rc.Body.String())
	}
	for _, verb := range []string{"invoke", "execute", "run", "call", "trigger"} {
		rc := postJSON("/studio/workflows/graphs/"+verb, "tok-admin", adminCSRF, `{}`)
		if rc.Code != http.StatusBadRequest || !strings.Contains(rc.Body.String(), "execution-blocked") {
			t.Fatalf("expected 400 execution-blocked on /studio/workflows/graphs/%s, got %d %s", verb, rc.Code, rc.Body.String())
		}
	}
}

// TestCAPSTD020_BranchCoverageStoresValidationAndHTTP thoroughly exercises InMemory & File store edge cases,
// Subworkflow/Tool/Skill/HumanGate/Condition reference verification, return_origin authorization,
// MarshalJSON invariant locks, mutation guards, and HTML/PRG error/detail/cycle/offline rendering.
func TestCAPSTD020_BranchCoverageStoresValidationAndHTTP(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)
	synthSecret := "gh" + "p_" + strings.Repeat("A", 36)

	// 1. Enum validation & MarshalJSON invariant locks.
	if WorkflowNodeKind("bogus").IsValid() || WorkflowEdgeKind("bogus").IsValid() || WorkflowGraphState("bogus").IsValid() {
		t.Fatalf("bogus enum values must fail IsValid")
	}
	inspJSON, err := json.Marshal(WorkflowGraphInspectResult{
		IsExecutable: true, NodesRemainStepDefinitions: false,
		ToolInvokePermissionsInherited: true, LayoutContractExcluded: false, AIRequired: true,
	})
	if err != nil || !strings.Contains(string(inspJSON), `"is_executable":false`) ||
		!strings.Contains(string(inspJSON), `"nodes_remain_step_definitions":true`) ||
		!strings.Contains(string(inspJSON), `"tool_invoke_permissions_inherited":false`) ||
		!strings.Contains(string(inspJSON), `"layout_contract_excluded":true`) ||
		!strings.Contains(string(inspJSON), `"ai_required":false`) {
		t.Fatalf("WorkflowGraphInspectResult MarshalJSON failed invariant lock: %s (%v)", string(inspJSON), err)
	}
	openJSON, err := json.Marshal(OpenNodeReferenceOwnerResult{
		WorkflowID: "wf-x", NodeID: "n1", IsExecutable: true, NodeIsStepDefinition: false,
		BecomesReferencedAssetObject: true, ToolInvokePermissionsInherited: true,
	})
	if err != nil || !strings.Contains(string(openJSON), `"is_executable":false`) ||
		!strings.Contains(string(openJSON), `"node_is_step_definition":true`) ||
		!strings.Contains(string(openJSON), `"becomes_referenced_asset_object":false`) ||
		!strings.Contains(string(openJSON), `"tool_invoke_permissions_inherited":false`) {
		t.Fatalf("OpenNodeReferenceOwnerResult MarshalJSON failed invariant lock: %s (%v)", string(openJSON), err)
	}

	// 2. InMemoryWorkflowGraphStore full CRUD + error branches + validateWorkflowGraphRecordForStore.
	mem := NewInMemoryWorkflowGraphStore()
	if err := mem.Create(ctx, nil); err == nil {
		t.Fatalf("expected error on nil record")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := mem.Create(canceledCtx, &WorkflowGraphRecord{}); err == nil {
		t.Fatalf("expected canceled ctx error")
	}
	if _, err := mem.Get(canceledCtx, "tenant-a", "wf-1"); err == nil {
		t.Fatalf("expected canceled ctx error on Get")
	}
	if _, err := mem.GetByVersion(ctx, "../bad", "wf-1", "1.0.0"); err == nil {
		t.Fatalf("expected ErrInvalidIdentifier on GetByVersion")
	}
	if _, err := mem.ListByTenant(ctx, "../bad"); err == nil {
		t.Fatalf("expected ErrInvalidIdentifier on ListByTenant")
	}
	if _, err := mem.ListVersions(ctx, "tenant-a", "missing"); err == nil {
		t.Fatalf("expected ErrAssetNotFound on ListVersions")
	}
	if err := mem.Update(ctx, &WorkflowGraphRecord{
		WorkflowID: "wf-m", TenantID: "tenant-a", Name: "M", BaseVersion: "1.0.0",
		LifecycleState: LifecycleStateDraft, GraphState: WorkflowGraphStateEmpty, Revision: 1,
	}, 0); err == nil {
		t.Fatalf("expected ErrConcurrencyConflict on rev 0")
	}
	baseRec := &WorkflowGraphRecord{
		WorkflowID: "wf-m", TenantID: "tenant-a", EnvironmentID: "env-prod", Name: "MemWF", DisplayName: "MemWF",
		BaseVersion: "1.0.0", LifecycleState: LifecycleStateDraft, GraphState: WorkflowGraphStateEmpty, Revision: 1,
		Nodes: []WorkflowStepNode{}, Edges: []WorkflowDependencyEdge{}, Groups: []WorkflowNodeGroup{}, Annotations: []WorkflowGraphAnnotation{},
	}
	if err := mem.Create(ctx, baseRec); err != nil {
		t.Fatalf("mem.Create: %v", err)
	}
	if err := mem.Create(ctx, baseRec); err == nil {
		t.Fatalf("duplicate mem.Create expected ErrAssetAlreadyExists")
	}
	if got, err := mem.GetByVersion(ctx, "tenant-a", "wf-m", "1.0.0"); err != nil || got.WorkflowID != "wf-m" {
		t.Fatalf("mem.GetByVersion: %v", err)
	}
	if _, err := mem.GetByVersion(ctx, "tenant-a", "wf-m", "9.9.9"); err == nil {
		t.Fatalf("missing version expected ErrAssetNotFound")
	}
	if list, err := mem.ListByTenant(ctx, "tenant-a"); err != nil || len(list) != 1 {
		t.Fatalf("mem.ListByTenant: len=%d err=%v", len(list), err)
	}
	if vers, err := mem.ListVersions(ctx, "tenant-a", "wf-m"); err != nil || len(vers) != 1 {
		t.Fatalf("mem.ListVersions: len=%d err=%v", len(vers), err)
	}
	upd := baseRec.Clone()
	upd.DisplayName = "MemWF Updated"
	if err := mem.Update(ctx, upd, 99); err == nil {
		t.Fatalf("stale rev expected ErrConcurrencyConflict")
	}
	if err := mem.Update(ctx, upd, 1); err != nil {
		t.Fatalf("mem.Update: %v", err)
	}
	supRec := upd.Clone()
	supRec.LifecycleState = LifecycleStateSuperseded
	supRec.GraphState = WorkflowGraphStateSuperseded
	nextRec := upd.Clone()
	nextRec.BaseVersion = "2.0.0"
	nextRec.LifecycleState = LifecycleStateDraft
	if err := mem.Supersede(ctx, supRec, supRec.Clone(), 2); err == nil {
		t.Fatalf("non-increasing semver Supersede expected error")
	}
	if err := mem.Supersede(ctx, supRec, nextRec, 99); err == nil {
		t.Fatalf("stale rev Supersede expected ErrConcurrencyConflict")
	}
	if err := mem.Supersede(ctx, supRec, nextRec, 2); err != nil {
		t.Fatalf("mem.Supersede: %v", err)
	}
	if vers, err := mem.ListVersions(ctx, "tenant-a", "wf-m"); err != nil || len(vers) != 2 {
		t.Fatalf("expected 2 versions after supersede, got %d (%v)", len(vers), err)
	}
	// Invalid record fields rejected by validateWorkflowGraphRecordForStore
	for _, bad := range []*WorkflowGraphRecord{
		{WorkflowID: "../bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "not-semver", GraphState: WorkflowGraphStateEmpty},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: "bogus"},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Nodes: []WorkflowStepNode{{NodeID: "../bad", Kind: WorkflowNodeKindCondition, Label: "L"}}},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Edges: []WorkflowDependencyEdge{{EdgeID: "e1", FromNodeID: "a", ToNodeID: "b", Kind: "bogus"}}},
	} {
		if err := mem.Create(ctx, bad); err == nil {
			t.Fatalf("expected store validation rejection for %+v", bad)
		}
	}

	// 3. FileWorkflowGraphStore error branches (empty path, corrupt JSON, bad schema_version, oversized).
	if _, err := NewFileWorkflowGraphStore("  "); err == nil {
		t.Fatalf("empty path expected error")
	}
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	_ = os.WriteFile(corruptPath, []byte{}, 0o600)
	if _, err := NewFileWorkflowGraphStore(corruptPath); err == nil {
		t.Fatalf("empty snapshot file expected ErrStudioCorruptSnapshot")
	}
	_ = os.WriteFile(corruptPath, []byte(`{"schema_version":99,"graphs":[],"versions":[]}`), 0o600)
	if _, err := NewFileWorkflowGraphStore(corruptPath); err == nil {
		t.Fatalf("unsupported schema_version expected error")
	}
	_ = os.WriteFile(corruptPath, []byte(`{bad json`), 0o600)
	if _, err := NewFileWorkflowGraphStore(corruptPath); err == nil {
		t.Fatalf("malformed json expected error")
	}
	fsSmall, err := NewFileWorkflowGraphStore(filepath.Join(t.TempDir(), "small.json"))
	if err != nil {
		t.Fatalf("NewFileWorkflowGraphStore: %v", err)
	}
	fsSmall.maxSnapBytes = 16
	if err := fsSmall.Create(ctx, baseRec); err == nil {
		t.Fatalf("oversized write expected ErrStudioSnapshotTooLarge")
	}
	if _, err := f.wfStore.GetByVersion(ctx, "tenant-a", "missing-wf", "1.0.0"); err == nil {
		t.Fatalf("file GetByVersion missing expected ErrAssetNotFound")
	}
	if _, err := f.wfStore.ListVersions(ctx, "tenant-a", "missing-wf"); err == nil {
		t.Fatalf("file ListVersions missing expected ErrAssetNotFound")
	}

	// 4. Service nil-store default, Store(), nowUTC(), non-versioned ToolStore, Subworkflow refs, & return_origin auth!
	plainToolStore := NewInMemoryToolStore()
	_ = plainToolStore.Create(ctx, &ToolDefinition{
		ID: "tool-plain", TenantID: "tenant-a", EnvironmentID: "env-prod",
		Name: "Plain Tool", DisplayName: "Plain Tool", FunctionalState: ToolStateAvailableReference,
		ActionClass: ActionClass0Observation, RiskClassification: RiskClassificationLow,
		Version:   VersionInfo{VersionID: "tp-1", SemVer: "1.0.0", CreatedAt: f.now, IsImmutable: true},
		CreatedAt: f.now, UpdatedAt: f.now,
	})
	svcPlain := NewWorkflowGraphService(nil, plainToolStore, nil)
	if svcPlain.Store() == nil || svcPlain.nowUTC().IsZero() {
		t.Fatalf("default WorkflowGraphService must initialize in-memory store and wall clock")
	}
	// Seed a target subworkflow and a parent workflow referencing tool-plain, missing skill (nil store), valid subworkflow, self-cycle subworkflow, human-gate, and condition!
	subWF, _, errEnv := svcPlain.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-child", Name: "Child WF",
		Nodes:  []WorkflowStepNode{{NodeID: "c1", Kind: WorkflowNodeKindCondition, Label: "Child Check"}},
		Reason: "Seed child subworkflow",
	})
	if errEnv != nil || subWF.WorkflowID != "wf-child" {
		t.Fatalf("create child wf: %v", errEnv)
	}
	parentWF, parentAssess, errEnv := svcPlain.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-parent", Name: "Parent WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "p-tool", Kind: WorkflowNodeKindTool, Label: "Plain Tool", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-plain", PinnedVersion: "1.0.0"}, OrderHint: 1},
			{NodeID: "p-tool-missver", Kind: WorkflowNodeKindTool, Label: "Missing Ver", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-plain", PinnedVersion: "9.9.9"}, OrderHint: 2},
			{NodeID: "p-skill-nil", Kind: WorkflowNodeKindSkill, Label: "Nil Skill Store", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "sk-x", PinnedVersion: "1.0.0"}, OrderHint: 3},
			{NodeID: "p-sub-ok", Kind: WorkflowNodeKindSubworkflow, Label: "Child SubWF", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-child", PinnedVersion: "1.0.0"}, OrderHint: 4},
			{NodeID: "p-sub-miss", Kind: WorkflowNodeKindSubworkflow, Label: "Missing SubWF", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-nope", PinnedVersion: "1.0.0"}, OrderHint: 5},
			{NodeID: "p-sub-self", Kind: WorkflowNodeKindSubworkflow, Label: "Self SubWF", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-parent", PinnedVersion: "1.0.0"}, OrderHint: 6},
			{NodeID: "p-cond", Kind: WorkflowNodeKindCondition, Label: "Branch", OrderHint: 7},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "ep-1", FromNodeID: "p-tool", ToNodeID: "p-sub-ok", Kind: WorkflowEdgeKindRequired},
		},
		ReturnOrigin: "/studio/workflows",
		Reason:       "Exercise all ref verification branches",
	})
	if errEnv != nil || parentAssess.GraphState != WorkflowGraphStateCycleInvalid {
		t.Fatalf("expected self-subworkflow cycle-invalid, got state=%v err=%v", parentAssess, errEnv)
	}
	// OpenNodeReferenceOwner: valid subworkflow -> /studio/workflows/wf-child?version=1.0.0; condition -> 400; missing -> 404; forbidden -> 403!
	openSub, errEnv := svcPlain.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: parentWF.WorkflowID, NodeID: "p-sub-ok", ReturnOrigin: "/studio/workflows/wf-parent",
	})
	if errEnv != nil || openSub.OwnerSurfaceRoute != "/studio/workflows/wf-child?version=1.0.0" || openSub.ReturnOrigin != "/studio/workflows/wf-parent" {
		t.Fatalf("OpenNodeReferenceOwner subworkflow mismatch: %+v (%v)", openSub, errEnv)
	}
	if _, errEnv := svcPlain.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: parentWF.WorkflowID, NodeID: "p-cond",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("condition node OpenNodeReferenceOwner expected 400, got %v", errEnv)
	}
	if _, errEnv := svcPlain.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: parentWF.WorkflowID, NodeID: "p-sub-miss",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("missing ref OpenNodeReferenceOwner expected 404, got %v", errEnv)
	}
	if _, errEnv := svcPlain.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: parentWF.WorkflowID, NodeID: "no-such-node",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("missing node OpenNodeReferenceOwner expected 404, got %v", errEnv)
	}

	// 5. ReturnOrigin authorization: unsafe URL, unauthorized foreign route, & cross-product resolver!
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-badret", Name: "BadRet",
		ReturnOrigin: "//evil.example/steal", Reason: "test unsafe return",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("unsafe return_origin expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-unauthret", Name: "UnauthRet",
		ReturnOrigin: "/studio/workflows/nonexistent-wf", Reason: "test unauthorized return",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusForbidden {
		t.Fatalf("unauthorized return_origin expected 403, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-sec", Name: "Sec " + synthSecret,
		Reason: "reject synthetic secret",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("synthetic secret in name expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-badcorr", Name: "BadCorr",
		CorrelationID: "bad\ncorr", Reason: "reject bad corr",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("control rune in correlation_id expected 400, got %v", errEnv)
	}

	// 6. Sanitization & mutation guard errors (duplicate node/edge/group, self-edge, bad reorder, remove missing, supersede downgrade).
	f.seedTool(t, "tenant-a", "env-prod", "tool-bc", "1.0.0", ToolStateAvailableReference)
	wfBC, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", Name: "BranchCov WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "b1", Kind: WorkflowNodeKindTool, Label: "B1", GroupID: "grp-1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-bc", PinnedVersion: "1.0.0"}, OrderHint: 1},
			{NodeID: "b2", Kind: WorkflowNodeKindCondition, Label: "B2", GroupID: "grp-1", OrderHint: 2},
		},
		Edges:  []WorkflowDependencyEdge{{EdgeID: "eb1", FromNodeID: "b1", ToNodeID: "b2", Kind: WorkflowEdgeKindRequired}},
		Groups: []WorkflowNodeGroup{{GroupID: "grp-1", Label: "Stage 1", NodeIDs: []string{"b1", "b2"}}},
		Reason: "Create branch coverage graph",
	})
	if errEnv != nil {
		t.Fatalf("create wf-bc: %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.AddStepNode(ctx, f.adminAuth, AddWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		Node: WorkflowStepNode{NodeID: "b1", Kind: WorkflowNodeKindCondition, Label: "Dup"}, Reason: "dup node",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusConflict {
		t.Fatalf("duplicate node expected 409, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.AddDependencyEdge(ctx, f.adminAuth, AddWorkflowDependencyEdgeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		Edge: WorkflowDependencyEdge{EdgeID: "eb1", FromNodeID: "b1", ToNodeID: "b2", Kind: WorkflowEdgeKindRequired}, Reason: "dup edge",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusConflict {
		t.Fatalf("duplicate edge expected 409, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.RemoveStepNode(ctx, f.adminAuth, RemoveWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		NodeID: "missing-node", Reason: "rm missing",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("remove missing node expected 404, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.RemoveDependencyEdge(ctx, f.adminAuth, RemoveWorkflowDependencyEdgeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		EdgeID: "missing-edge", Reason: "rm missing",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("remove missing edge expected 404, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.SetNodeDisabled(ctx, f.adminAuth, SetWorkflowNodeDisabledRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		NodeID: "missing-node", Disabled: true, Reason: "disable missing",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("disable missing node expected 404, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.SetNodeDisabled(ctx, f.adminAuth, SetWorkflowNodeDisabledRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		NodeID: "b2", Disabled: true, DisabledReason: synthSecret, Reason: "reject secret reason",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("secret disabled_reason expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.ReorderSteps(ctx, f.adminAuth, ReorderWorkflowStepsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		Assignments: nil, Reason: "empty reorder",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("empty reorder expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.ReorderSteps(ctx, f.adminAuth, ReorderWorkflowStepsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		Assignments: []StepOrderAssignment{{NodeID: "b1", OrderHint: 1}, {NodeID: "b1", OrderHint: 2}}, Reason: "dup reorder",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("dup reorder expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.ReorderSteps(ctx, f.adminAuth, ReorderWorkflowStepsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		Assignments: []StepOrderAssignment{{NodeID: "missing-node", OrderHint: 1}}, Reason: "missing reorder",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusNotFound {
		t.Fatalf("missing node reorder expected 404, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		NewBaseVersion: "1.0.0", Reason: "non-increasing semver",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("same-version supersede expected 400, got %v", errEnv)
	}
	// RemoveStepNode cleans group membership & incident edges cleanly!
	wfBC2, _, errEnv := f.wfSvc.RemoveStepNode(ctx, f.adminAuth, RemoveWorkflowStepNodeRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC.Revision,
		NodeID: "b2", Reason: "remove grouped node",
	})
	if errEnv != nil || len(wfBC2.Edges) != 0 || len(wfBC2.Groups[0].NodeIDs) != 1 {
		t.Fatalf("RemoveStepNode did not clean incident edges/groups: %+v (%v)", wfBC2, errEnv)
	}
	// Re-enable disabled node clears DisabledReason
	wfBC3, _, errEnv := f.wfSvc.SetNodeDisabled(ctx, f.adminAuth, SetWorkflowNodeDisabledRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC2.Revision,
		NodeID: "b1", Disabled: true, DisabledReason: "Pause temporarily", Reason: "disable",
	})
	if errEnv != nil {
		t.Fatalf("disable b1: %v", errEnv)
	}
	wfBC4, _, errEnv := f.wfSvc.SetNodeDisabled(ctx, f.adminAuth, SetWorkflowNodeDisabledRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC3.Revision,
		NodeID: "b1", Disabled: false, Reason: "re-enable",
	})
	if errEnv != nil || wfBC4.Nodes[0].Disabled || wfBC4.Nodes[0].DisabledReason != "" {
		t.Fatalf("re-enable b1 expected cleared DisabledReason: %+v (%v)", wfBC4, errEnv)
	}

	// 7. Rich HTML GET & PRG POST form flows covering cycles, structural findings, versions, offline, and 403/400 HTML pages!
	// Add a cycle + unreachable + dangling edge graph to render ALL HTML detail & validation alert branches!
	wfHTML, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-html-rich", Name: "Rich HTML WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "h1", Kind: WorkflowNodeKindTool, Label: "H1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-bc", PinnedVersion: "1.0.0"}, OrderHint: 5},
			{NodeID: "h2", Kind: WorkflowNodeKindCondition, Label: "H2", OrderHint: 1},
			{NodeID: "h3", Kind: WorkflowNodeKindCondition, Label: "H3 Orphan"},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "eh1", FromNodeID: "h1", ToNodeID: "h2", Kind: WorkflowEdgeKindRequired},
			{EdgeID: "eh2", FromNodeID: "h2", ToNodeID: "h1", Kind: WorkflowEdgeKindRequired},
			{EdgeID: "eh3", FromNodeID: "h1", ToNodeID: "h-missing", Kind: WorkflowEdgeKindOptional},
		},
		Reason: "Seed rich cycle/structural HTML view",
	})
	if errEnv != nil {
		t.Fatalf("create wf-html-rich: %v", errEnv)
	}
	_, wfHTMLv2, errEnv := f.wfSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: wfHTML.WorkflowID, ExpectedRevision: wfHTML.Revision,
		NewBaseVersion: "2.0.0", Reason: "Enable multi-version switcher HTML",
	})
	if errEnv != nil || wfHTMLv2.BaseVersion != "2.0.0" {
		t.Fatalf("supersede wf-html-rich: %v", errEnv)
	}

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	_ = sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour))
	noWfAuth := NewAuthContext("no-wf", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("env-prod", "env-prod")
	_ = sessions.RegisterSession("tok-nowf", noWfAuth, f.now.Add(time.Hour))

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-bc020")
	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(f.unified).WithClock(f.clock)
	eligSvc := NewEligibilityService(f.unified.ToolStore(), depSvc).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, eligSvc).WithClock(f.clock)
	skillSvc := NewSkillService(f.skillStore, f.unified.ToolStore()).WithCatalogStore(f.unified.CatalogStore()).WithToolCallStore(f.callStore).WithClock(f.clock)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions: sessions, LibraryFacade: libFacade, CatalogSvc: catSvc, ToolStore: f.unified.ToolStore(),
		ToolSvc: NewDefaultToolService(f.unified.ToolStore()), ToolInputSvc: inputSvc, ToolOutputSvc: outSvc,
		EligibilitySvc: eligSvc, DependencySvc: depSvc, ToolCallSvc: callSvc, SkillSvc: skillSvc,
		WorkflowGraphSvc: f.wfSvc, CSRFSecret: csrfSecret, Now: f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}
	reqCSRF := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows", nil)
	reqCSRF.Header.Set("Authorization", "Bearer tok-admin")
	adminCSRF := ComputeStudioCSRFTokenForRequest(csrfSecret, f.adminAuth, reqCSRF)

	getHTML := func(path, tok string, offline bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		if offline {
			req = req.WithContext(WithStudioOffline(req.Context(), true))
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postForm := func(path string, vals url.Values) *httptest.ResponseRecorder {
		vals.Set("_csrf", adminCSRF)
		vals.Set("_ui_flow", "prg")
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer tok-admin")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// HTML list (filtered + offline + notice + empty filter + 403 HTML denied)
	if r := getHTML("/studio/workflows?state=cycle-invalid&q=Rich&return=/studio/workflows&notice=workflow-graph-created", "tok-admin", true); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-offline-banner="true"`) {
		t.Fatalf("filtered offline HTML list failed: %d", r.Code)
	}
	if r := getHTML("/studio/workflows?q=nomatch999", "tok-admin", false); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-empty="true"`) {
		t.Fatalf("empty HTML list failed: %d", r.Code)
	}
	if r := getHTML("/studio/workflows", "tok-nowf", false); r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "Permission Denied") {
		t.Fatalf("HTML 403 list denied expected 403, got %d", r.Code)
	}
	if r := getHTML("/studio/workflows/wf-html-rich", "tok-nowf", false); r.Code != http.StatusForbidden {
		t.Fatalf("HTML 403 detail denied expected 403, got %d", r.Code)
	}
	if r := getHTML("/studio/workflows/bad*id", "tok-admin", false); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid workflow_id expected 400, got %d", r.Code)
	}
	// Rich HTML detail renders versions, cycles, structural findings, step links, & edit forms!
	if r := getHTML("/studio/workflows/wf-html-rich?return=/studio/workflows", "tok-admin", false); r.Code != http.StatusOK ||
		!strings.Contains(r.Body.String(), `data-cycle-findings="true"`) ||
		!strings.Contains(r.Body.String(), `data-structural-findings="true"`) ||
		!strings.Contains(r.Body.String(), `?version=1.0.0`) {
		t.Fatalf("rich detail HTML missing sections: %d %s", r.Code, r.Body.String())
	}
	// Inline 200 OK HTML validate with cycle findings & block reasons!
	if r := postForm("/studio/workflows/graphs/validate", url.Values{"workflow_id": {"wf-html-rich"}}); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-cycle-findings="true"`) {
		t.Fatalf("HTML validate with cycle findings expected 200, got %d %s", r.Code, r.Body.String())
	}
	// Form PRG flows for disable, remove-edge, remove-node, reorder, supersede, and error redirect!
	if r := postForm("/studio/workflows/graphs/nodes/disable", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"1"}, "node_id": {"h3"}, "disabled": {"true"}, "disabled_reason": {"paused"}, "reason": {"prg disable"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("HTML form nodes/disable expected 303, got %d %s", r.Code, r.Body.String())
	}
	if r := postForm("/studio/workflows/graphs/edges/remove", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"2"}, "edge_id": {"eh3"}, "reason": {"prg rm edge"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("HTML form edges/remove expected 303, got %d %s", r.Code, r.Body.String())
	}
	if r := postForm("/studio/workflows/graphs/nodes/remove", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"3"}, "node_id": {"h3"}, "reason": {"prg rm node"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("HTML form nodes/remove expected 303, got %d %s", r.Code, r.Body.String())
	}
	if r := postForm("/studio/workflows/graphs/supersede", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"4"}, "new_base_version": {"3.0.0"}, "reason": {"prg supersede"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("HTML form supersede expected 303, got %d %s", r.Code, r.Body.String())
	}
	if r := getHTML("/studio/workflows/does-not-exist", "tok-admin", false); r.Code != http.StatusNotFound {
		t.Fatalf("missing workflow_id expected 404, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/validate", url.Values{"workflow_id": {"missing-wf"}}); r.Code != http.StatusNotFound {
		t.Fatalf("HTML validate missing workflow expected 404, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/open-ref", url.Values{"workflow_id": {"wf-html-rich"}, "node_id": {"h2"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("HTML open-ref condition node expected 400, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/create", url.Values{
		"workflow_id": {"wf-html-rich"}, "name": {"Dup"}, "reason": {"dup"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form duplicate create expected 409, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/nodes/add", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"99"}, "node_id": {"nx"}, "kind": {"condition"}, "label": {"NX"}, "reason": {"stale"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form stale nodes/add expected 409, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/edges/add", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"99"}, "edge_id": {"ex"}, "from_node_id": {"h1"}, "to_node_id": {"h2"}, "kind": {"required"}, "reason": {"stale"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form stale edges/add expected 409, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/reorder", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"99"}, "node_id": {"h1"}, "order_hint": {"1"}, "reason": {"stale"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form stale reorder expected 409, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/supersede", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"99"}, "new_base_version": {"4.0.0"}, "reason": {"stale"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form stale supersede expected 409, got %d", r.Code)
	}
	if r := postForm("/studio/workflows/graphs/update", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"99"}, "reason": {"stale"},
	}); r.Code != http.StatusConflict {
		t.Fatalf("HTML form stale update expected 409, got %d", r.Code)
	}

	// 8. Additional FileWorkflowGraphStore error branches & cross-env / missing reference findings.
	if err := f.wfStore.Update(ctx, wfHTMLv2.Clone(), 99); err == nil {
		t.Fatalf("file Update stale expected ErrConcurrencyConflict")
	}
	if err := f.wfStore.Supersede(ctx, wfHTMLv2.Clone(), wfHTMLv2.Clone(), 1); err == nil {
		t.Fatalf("file Supersede non-increasing semver expected error")
	}
	if err := f.wfStore.Update(ctx, &WorkflowGraphRecord{
		WorkflowID: "no-such", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0",
		LifecycleState: LifecycleStateDraft, GraphState: WorkflowGraphStateEmpty, Revision: 1,
	}, 1); err == nil {
		t.Fatalf("file Update missing expected ErrAssetNotFound")
	}
	f.seedTool(t, "tenant-a", "env-staging", "tool-stg-only", "1.0.0", ToolStateAvailableReference)
	f.seedSkill(t, "tenant-a", "env-staging", "skill-stg-only", "1.0.0", SkillStateAvailable)
	if _, assessMiss, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-ref-checks", Name: "RefChecks",
		Nodes: []WorkflowStepNode{
			{NodeID: "rt1", Kind: WorkflowNodeKindTool, Label: "NoVer Tool", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-bc"}},
			{NodeID: "rt2", Kind: WorkflowNodeKindTool, Label: "CrossEnv Tool", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-stg-only", PinnedVersion: "1.0.0"}},
			{NodeID: "rs1", Kind: WorkflowNodeKindSkill, Label: "NoVer Skill", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-stg-only"}},
			{NodeID: "rs2", Kind: WorkflowNodeKindSkill, Label: "CrossEnv Skill", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "skill-stg-only", PinnedVersion: "1.0.0"}},
			{NodeID: "rw1", Kind: WorkflowNodeKindSubworkflow, Label: "NoVer SubWF", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSubworkflow, RefID: "wf-bc"}},
		},
		Reason: "Verify missing & cross-env ref checks",
	}); errEnv != nil || assessMiss.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("expected incomplete graph on missing/cross-env refs, got %+v (%v)", assessMiss, errEnv)
	}
	// Incomplete draft node without Reference is permitted and flagged GraphStateIncomplete (CAP-STD-020 §14).
	if wfNoRef, assessNoRef, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-noref-draft", Name: "NoRefDraft",
		Nodes: []WorkflowStepNode{{NodeID: "x1", Kind: WorkflowNodeKindTool, Label: "NoRef"}}, Reason: "draft without ref",
	}); errEnv != nil || wfNoRef.GraphState != WorkflowGraphStateIncomplete || !assessNoRef.ReadinessBlocked {
		t.Fatalf("expected incomplete draft graph for tool without ref, got wf=%+v assess=%+v err=%v", wfNoRef, assessNoRef, errEnv)
	}
	for _, badNodes := range [][]WorkflowStepNode{
		{{NodeID: "x1", Kind: WorkflowNodeKindTool, Label: "KindMismatch", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindSkill, RefID: "s1"}}},
		{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "HasSecret " + synthSecret}},
		{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "Dup"}, {NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "Dup2"}},
		{{NodeID: "x1", Kind: WorkflowNodeKind("bogus"), Label: "BadKind"}},
		{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: ""}},
	} {
		if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
			TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bad-node", Name: "BadNode",
			Nodes: badNodes, Reason: "test invalid nodes",
		}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("expected 400 invalid node input for %+v, got %v", badNodes, errEnv)
		}
	}
	if wfSelf, assessSelf, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-self-edge", Name: "SelfEdge",
		Nodes:  []WorkflowStepNode{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "X1"}},
		Edges:  []WorkflowDependencyEdge{{EdgeID: "e-self", FromNodeID: "x1", ToNodeID: "x1", Kind: WorkflowEdgeKindRequired}},
		Reason: "test self edge cycle detection",
	}); errEnv != nil || wfSelf.GraphState != WorkflowGraphStateCycleInvalid || len(assessSelf.CycleNodeIDs) != 1 || len(assessSelf.CycleEdgeIDs) != 1 {
		t.Fatalf("expected cycle-invalid self-edge detection, got wf=%+v assess=%+v err=%v", wfSelf, assessSelf, errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bad-edge-kind", Name: "BadEdgeKind",
		Nodes:  []WorkflowStepNode{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "X1"}, {NodeID: "x2", Kind: WorkflowNodeKindCondition, Label: "X2"}},
		Edges:  []WorkflowDependencyEdge{{EdgeID: "e-bad", FromNodeID: "x1", ToNodeID: "x2", Kind: WorkflowEdgeKind("bogus")}},
		Reason: "test bogus edge kind",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 bogus edge kind rejection, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bad-edge-dup", Name: "BadEdgeDup",
		Nodes:  []WorkflowStepNode{{NodeID: "x1", Kind: WorkflowNodeKindCondition, Label: "X1"}, {NodeID: "x2", Kind: WorkflowNodeKindCondition, Label: "X2"}},
		Edges:  []WorkflowDependencyEdge{{EdgeID: "e1", FromNodeID: "x1", ToNodeID: "x2", Kind: WorkflowEdgeKindRequired}, {EdgeID: "e1", FromNodeID: "x1", ToNodeID: "x2", Kind: WorkflowEdgeKindOptional}},
		Reason: "test dup edge id",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 duplicate edge id rejection, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bad-ann", Name: "BadAnn",
		Annotations: []WorkflowGraphAnnotation{{AnnotationID: "a1", Text: "secret " + synthSecret}},
		Reason:      "test secret annotation",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 secret annotation rejection, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bad-grp", Name: "BadGrp",
		Groups: []WorkflowNodeGroup{{GroupID: "g1", Label: "L1"}, {GroupID: "g1", Label: "L2"}},
		Reason: "test dup group",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 duplicate group rejection, got %v", errEnv)
	}

	// 9. UpdateWorkflowGraph / SupersedeWorkflowGraph / GetAuditTrail / GetMetrics guard & nil-receiver paths + cross-product ReturnAuthorizerResolver.
	if _, _, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: 0, Reason: "zero rev",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusConflict {
		t.Fatalf("UpdateWorkflowGraph rev=0 expected 409, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC4.Revision,
		DisplayName: "Bad " + synthSecret, Reason: "secret display name",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("UpdateWorkflowGraph secret display_name expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: wfBC4.Revision,
		Description: "Bad " + synthSecret, Reason: "secret description",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("UpdateWorkflowGraph secret description expected 400, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-bc", ExpectedRevision: 0, NewBaseVersion: "2.0.0", Reason: "zero rev",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusConflict {
		t.Fatalf("SupersedeWorkflowGraph rev=0 expected 409, got %v", errEnv)
	}
	if _, errEnv := f.wfSvc.GetAuditTrail(ctx, f.otherTenant, "tenant-a", "wf-bc", ""); errEnv == nil || errEnv.HTTPStatus != http.StatusForbidden {
		t.Fatalf("cross-tenant GetAuditTrail expected 403, got %v", errEnv)
	}
	if _, errEnv := f.wfSvc.GetMetrics(ctx, f.otherTenant, "tenant-a", "env-prod"); errEnv == nil || errEnv.HTTPStatus != http.StatusForbidden {
		t.Fatalf("cross-tenant GetMetrics expected 403, got %v", errEnv)
	}
	var nilSvc *WorkflowGraphService
	if _, errEnv := nilSvc.ListWorkflowGraphs(ctx, f.readerAuth, ListWorkflowGraphsRequest{TenantRef: "tenant-a"}); errEnv == nil {
		t.Fatalf("nil WorkflowGraphService ListWorkflowGraphs expected error")
	}
	if _, _, errEnv := nilSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{TenantRef: "tenant-a", WorkflowID: "wf-nil", Name: "Nil", Reason: "nil"}); errEnv == nil {
		t.Fatalf("nil WorkflowGraphService CreateWorkflowGraph expected error")
	}
	// Cross-product ReturnAuthorizerResolver branch (authorizeReturnOrigin + OpenNodeReferenceOwner)
	invReg, _ := contextenvelope.NewRouteRegistry(append(StudioMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/investigate/cases", OwnerModule: "case-search-workbench", Product: "investigate", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}},
	)...)
	f.wfSvc.WithConsumerReturnAuthorizerResolver(func(_ context.Context, _ AuthContext, _ string) (contextenvelope.ReturnRouteAuthorizer, *contextenvelope.RouteRegistry) {
		return stubAllowReturnAuth{}, invReg
	})
	if resList, errEnv := f.wfSvc.ListWorkflowGraphs(ctx, f.readerAuth, ListWorkflowGraphsRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", ReturnOrigin: "/investigate/cases",
	}); errEnv != nil || resList == nil {
		t.Fatalf("ListWorkflowGraphs with resolver-authorized return_origin failed: %v", errEnv)
	}
	if openRes, errEnv := f.wfSvc.OpenNodeReferenceOwner(ctx, f.readerAuth, OpenNodeReferenceOwnerRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-bc", NodeID: "b1", ReturnOrigin: "/investigate/cases",
	}); errEnv != nil || openRes.ReturnOrigin != "/investigate/cases" {
		t.Fatalf("OpenNodeReferenceOwner with resolver return_origin failed: %+v (%v)", openRes, errEnv)
	}

	// 10. mapWorkflowStoreMutationErr, non-versioned ToolStore fallback, extra store/JSON HTTP error paths!
	for _, tc := range []struct {
		err  error
		code int
	}{
		{ErrConcurrencyConflict, http.StatusConflict},
		{ErrImmutableAssetMutation, http.StatusBadRequest},
		{ErrAssetAlreadyExists, http.StatusConflict},
		{ErrAssetNotFound, http.StatusNotFound},
		{ErrInvalidInput, http.StatusBadRequest},
	} {
		if env := mapWorkflowStoreMutationErr(tc.err, "wf-x", "tenant-a", "corr-1"); env == nil || env.HTTPStatus != tc.code {
			t.Fatalf("mapWorkflowStoreMutationErr(%v) expected %d, got %+v", tc.err, tc.code, env)
		}
	}
	svcNonVerTool := NewWorkflowGraphService(NewInMemoryWorkflowGraphStore(), nonVersionedToolStore{ToolStore: plainToolStore}, nil)
	if _, aNV, errEnv := svcNonVerTool.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-nv", Name: "NonVerTool",
		Nodes:  []WorkflowStepNode{{NodeID: "nv1", Kind: WorkflowNodeKindTool, Label: "NV", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-plain", PinnedVersion: "1.0.0"}}},
		Reason: "exercise non-versioned tool store fallback",
	}); errEnv != nil || aNV.GraphState != WorkflowGraphStateStructurallyValid {
		t.Fatalf("non-versioned ToolStore fallback expected structurally-valid, got %+v (%v)", aNV, errEnv)
	}
	svcNilTool := NewWorkflowGraphService(NewInMemoryWorkflowGraphStore(), nil, nil)
	if _, aNT, errEnv := svcNilTool.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-nt", Name: "NilTool",
		Nodes:  []WorkflowStepNode{{NodeID: "nt1", Kind: WorkflowNodeKindTool, Label: "NT", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-plain", PinnedVersion: "1.0.0"}}},
		Reason: "exercise nil tool store",
	}); errEnv != nil || aNT.GraphState != WorkflowGraphStateIncomplete {
		t.Fatalf("nil ToolStore expected incomplete, got %+v (%v)", aNT, errEnv)
	}
	for _, bad := range []*WorkflowGraphRecord{
		{WorkflowID: "wf-b", TenantID: "../bad", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty},
		{WorkflowID: "wf-b", TenantID: "tenant-a", EnvironmentID: "../bad", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Nodes: []WorkflowStepNode{{NodeID: "n1", Kind: "bogus", Label: "L"}}},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Nodes: []WorkflowStepNode{{NodeID: "n1", Kind: WorkflowNodeKindTool, Label: "L", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "../bad"}}}},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Edges: []WorkflowDependencyEdge{{EdgeID: "../bad", FromNodeID: "a", ToNodeID: "b", Kind: WorkflowEdgeKindRequired}}},
		{WorkflowID: "wf-b", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Groups: []WorkflowNodeGroup{{GroupID: "../bad", Label: "G"}}},
	} {
		if err := mem.Create(ctx, bad); err == nil {
			t.Fatalf("expected validateWorkflowGraphRecordForStore rejection for %+v", bad)
		}
	}
	// JSON GET 403/404 + HTML form reorder success (303) + invalid env_id 403 on POST
	for _, tc := range []struct {
		path string
		tok  string
		want int
	}{
		{"/studio/workflows", "tok-nowf", http.StatusForbidden},
		{"/studio/workflows/wf-html-rich", "tok-nowf", http.StatusForbidden},
		{"/studio/workflows/missing-json", "tok-admin", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("JSON GET %s expected %d, got %d", tc.path, tc.want, rec.Code)
		}
	}
	if r := postForm("/studio/workflows/graphs/reorder", url.Values{
		"workflow_id": {"wf-html-rich"}, "expected_revision": {"1"}, "node_id": {"h1"}, "order_hint": {"1"}, "reason": {"prg reorder ok"},
	}); r.Code != http.StatusSeeOther {
		t.Fatalf("HTML form reorder success expected 303, got %d %s", r.Code, r.Body.String())
	}
	if r := postForm("/studio/workflows/graphs/create", url.Values{
		"workflow_id": {"wf-badenv"}, "environment_id": {"env-unauthorized"}, "name": {"BadEnv"}, "reason": {"bad env"},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("HTML form unauthorized env_id expected 403, got %d", r.Code)
	}
}

// TestCAPSTD020_L2ReviewRegressions adds dedicated adversarial regressions for all L2 Round 1 findings:
// P1-1 (rendered HTML form hidden inputs), P1-2 (live HTTP ?return=/studio/workflows/{id} round-trip),
// P2-1 (safeStudioFallback never returns 403 /studio/workflows), P2-2 (Owner & disk reload validation),
// and P3-1 (UpdateWorkflowGraph effEnv return_origin + Supersede BaseVersion mismatch guard).
func TestCAPSTD020_L2ReviewRegressions(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)
	synthSecret := "gh" + "p_" + strings.Repeat("Z", 36)
	f.seedTool(t, "tenant-a", "env-prod", "tool-l2", "1.0.0", ToolStateAvailableReference)

	wf, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-l2-form", Name: "L2 Form WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "s1", Kind: WorkflowNodeKindTool, Label: "Step 1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-l2", PinnedVersion: "1.0.0"}, OrderHint: 1},
		},
		Reason: "Seed L2 regression graph",
	})
	if errEnv != nil {
		t.Fatalf("CreateWorkflowGraph: %v", errEnv)
	}

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	_ = sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-staging", f.stagingAuth, f.now.Add(time.Hour))
	_ = sessions.RegisterSession("tok-other", f.otherTenant, f.now.Add(time.Hour))

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-l2020")
	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(f.unified).WithClock(f.clock)
	eligSvc := NewEligibilityService(f.unified.ToolStore(), depSvc).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, eligSvc).WithClock(f.clock)
	skillSvc := NewSkillService(f.skillStore, f.unified.ToolStore()).WithCatalogStore(f.unified.CatalogStore()).WithToolCallStore(f.callStore).WithClock(f.clock)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions: sessions, LibraryFacade: libFacade, CatalogSvc: catSvc, ToolStore: f.unified.ToolStore(),
		ToolSvc: NewDefaultToolService(f.unified.ToolStore()), ToolInputSvc: inputSvc, ToolOutputSvc: outSvc,
		EligibilitySvc: eligSvc, DependencySvc: depSvc, ToolCallSvc: callSvc, SkillSvc: skillSvc,
		WorkflowGraphSvc: f.wfSvc, CSRFSecret: csrfSecret, Now: f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}

	// Helper extracting ALL rendered <input type="hidden" name="..." value="..."> pairs inside a specific form tag!
	extractFormHidden := func(htmlBody, dataForm string) url.Values {
		t.Helper()
		marker := `data-form="` + dataForm + `">`
		start := strings.Index(htmlBody, marker)
		if start < 0 {
			t.Fatalf("form %q not found in HTML", dataForm)
		}
		seg := htmlBody[start:]
		end := strings.Index(seg, "</form>")
		if end < 0 {
			t.Fatalf("closing </form> not found for %q", dataForm)
		}
		seg = seg[:end]
		vals := url.Values{}
		const prefix = `<input type="hidden" name="`
		for {
			idx := strings.Index(seg, prefix)
			if idx < 0 {
				break
			}
			seg = seg[idx+len(prefix):]
			nameEnd := strings.Index(seg, `" value="`)
			if nameEnd < 0 {
				break
			}
			name := seg[:nameEnd]
			seg = seg[nameEnd+len(`" value="`):]
			valEnd := strings.Index(seg, `">`)
			if valEnd < 0 {
				break
			}
			val := seg[:valEnd]
			vals.Set(name, val)
			seg = seg[valEnd+2:]
		}
		return vals
	}
	getDetailHTML := func(path, tok string) string {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	submitRendered := func(action string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+action, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer tok-admin")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// P1-1: Submit exact rendered hidden fields from GET /studio/workflows/wf-l2-form for validate, add-node, and add-edge!
	html1 := getDetailHTML("/studio/workflows/wf-l2-form?return=/studio/workflows", "tok-admin")
	for _, formName := range []string{"workflow-graph-validate", "workflow-node-add", "workflow-edge-add"} {
		hidden := extractFormHidden(html1, formName)
		if k := hidden.Get("_kind"); k != "" {
			t.Fatalf("P1-1 regression: form %q rendered invalid hidden _kind=%q", formName, k)
		}
	}
	valHidden := extractFormHidden(html1, "workflow-graph-validate")
	if r := submitRendered("/studio/workflows/graphs/validate", valHidden); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `data-validation-report="true"`) {
		t.Fatalf("P1-1 rendered validate form failed: %d %s", r.Code, r.Body.String())
	}
	addNodeVals := extractFormHidden(html1, "workflow-node-add")
	addNodeVals.Set("node_id", "s2")
	addNodeVals.Set("kind", "condition")
	addNodeVals.Set("label", "Step 2")
	addNodeVals.Set("order_hint", "2")
	addNodeVals.Set("reason", "Add step via rendered HTML form")
	if r := submitRendered("/studio/workflows/graphs/nodes/add", addNodeVals); r.Code != http.StatusSeeOther {
		t.Fatalf("P1-1 rendered add-node form expected 303, got %d %s", r.Code, r.Body.String())
	}
	html2 := getDetailHTML("/studio/workflows/wf-l2-form?return=/studio/workflows", "tok-admin")
	addEdgeVals := extractFormHidden(html2, "workflow-edge-add")
	addEdgeVals.Set("edge_id", "e-12")
	addEdgeVals.Set("from_node_id", "s1")
	addEdgeVals.Set("to_node_id", "s2")
	addEdgeVals.Set("kind", "required")
	addEdgeVals.Set("reason", "Add edge via rendered HTML form")
	if r := submitRendered("/studio/workflows/graphs/edges/add", addEdgeVals); r.Code != http.StatusSeeOther {
		t.Fatalf("P1-1 rendered add-edge form expected 303, got %d %s", r.Code, r.Body.String())
	}

	// P1-2: Live HTTP ?return=/studio/workflows/{wf_id} round-trip preserved for authorized caller & scrubbed for missing/cross-env/cross-tenant!
	toolOK := getDetailHTML("/studio/tools/tool-l2?version=1.0.0&return=/studio/workflows/wf-l2-form", "tok-admin")
	if !strings.Contains(toolOK, `data-return-origin="true"`) || !strings.Contains(toolOK, `/studio/workflows/wf-l2-form`) {
		t.Fatalf("P1-2 expected authorized ?return=/studio/workflows/wf-l2-form preserved on /studio/tools/tool-l2: %s", toolOK)
	}
	toolMissing := getDetailHTML("/studio/tools/tool-l2?version=1.0.0&return=/studio/workflows/wf-does-not-exist", "tok-admin")
	if strings.Contains(toolMissing, `wf-does-not-exist`) {
		t.Fatalf("P1-2 missing workflow return_origin must be stripped: %s", toolMissing)
	}
	f.seedTool(t, "tenant-a", "env-staging", "tool-l2-stg", "1.0.0", ToolStateAvailableReference)
	toolCrossEnv := getDetailHTML("/studio/tools/tool-l2-stg?version=1.0.0&return=/studio/workflows/wf-l2-form", "tok-staging")
	if strings.Contains(toolCrossEnv, `wf-l2-form`) {
		t.Fatalf("P1-2 cross-env workflow return_origin must be stripped: %s", toolCrossEnv)
	}
	f.seedTool(t, "tenant-b", "env-prod", "tool-l2-b", "1.0.0", ToolStateAvailableReference)
	toolCrossTenant := getDetailHTML("/studio/tools/tool-l2-b?version=1.0.0&return=/studio/workflows/wf-l2-form", "tok-other")
	if strings.Contains(toolCrossTenant, `wf-l2-form`) {
		t.Fatalf("P1-2 cross-tenant workflow return_origin must be stripped: %s", toolCrossTenant)
	}

	// P2-1: safeStudioFallback NEVER returns /studio/workflows to a caller lacking PermStudioLibraryRead!
	wfOnlyAuth := NewAuthContext("wf-only", "tenant-a", []string{"tenant-a"}, PermStudioWorkflowRead).WithEnvironment("env-prod", "env-prod")
	ra := NewStudioReturnRouteAuthorizer(wfOnlyAuth, f.unified.CatalogStore(), f.unified.ToolStore(), f.callStore).WithWorkflowGraphStore(f.wfStore)
	dec, err := ra.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/studio/workflows/wf-l2-form", ProductRoot: "studio", Collection: "workflows",
		EmbeddedObjectRefs: []string{"wf-l2-form"}, TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	})
	if err != nil || dec.Allowed || dec.SafeFallbackRoute != "" {
		t.Fatalf("P2-1 PermStudioWorkflowRead-only caller must get Allowed=false & SafeFallbackRoute=\"\", got %+v (%v)", dec, err)
	}

	// P2-2: Reject raw secrets & control runes in Owner (CreateWorkflowGraph + disk reload) and corrupt edge/group/annotation/ref fields!
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-sec-owner", Name: "OwnerSec",
		Owner:  Owner{OwnerID: "owner-1", OwnerName: "Leaked " + synthSecret, OwnerType: "user"},
		Reason: "reject secret owner",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("P2-2 expected 400 on secret in Owner, got %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-ctrl-owner", Name: "OwnerCtrl",
		Owner:  Owner{OwnerID: "owner-1", DisplayName: "bad\nline", OwnerType: "user"},
		Reason: "reject ctrl rune owner",
	}); errEnv == nil || errEnv.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("P2-2 expected 400 on control rune in Owner, got %v", errEnv)
	}
	for _, bad := range []*WorkflowGraphRecord{
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Owner: Owner{OwnerID: "../bad"}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Owner: Owner{OwnerName: synthSecret}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Nodes: []WorkflowStepNode{{NodeID: "n1", Kind: WorkflowNodeKindTool, Label: "L", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "t1", OwnerProduct: synthSecret}}}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Edges: []WorkflowDependencyEdge{{EdgeID: "e1", FromNodeID: "../bad", ToNodeID: "n2", Kind: WorkflowEdgeKindRequired}}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Edges: []WorkflowDependencyEdge{{EdgeID: "e1", FromNodeID: "n1", ToNodeID: "../bad", Kind: WorkflowEdgeKindRequired}}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Groups: []WorkflowNodeGroup{{GroupID: "g1", Label: "G", NodeIDs: []string{"../bad"}}}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Annotations: []WorkflowGraphAnnotation{{AnnotationID: "a1", Text: "ok", Author: synthSecret}}},
		{WorkflowID: "wf-bad", TenantID: "tenant-a", Name: "X", BaseVersion: "1.0.0", GraphState: WorkflowGraphStateEmpty, Revision: 1, Annotations: []WorkflowGraphAnnotation{{AnnotationID: "a1", Text: "ok", TargetRef: "../bad"}}},
	} {
		if err := validateWorkflowGraphRecordForStore(bad); err == nil {
			t.Fatalf("P2-2 expected validateWorkflowGraphRecordForStore rejection for %+v", bad)
		}
	}

	// P3-1: UpdateWorkflowGraph uses effEnv for authorizeReturnOrigin (tenant-scoped graph + env-scoped caller) & Supersede checks BaseVersion!
	tenantScopedAuth := NewAuthContext("tenant-mgr", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioWorkflowRead, PermStudioWorkflowManage)
	wfTenant, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, tenantScopedAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", WorkflowID: "wf-tenant-scoped", Name: "TenantScopedWF",
		Nodes: []WorkflowStepNode{{NodeID: "t1", Kind: WorkflowNodeKindCondition, Label: "T1"}}, Reason: "seed tenant-scoped",
	})
	if errEnv != nil || wfTenant.EnvironmentID != "" {
		t.Fatalf("seed tenant-scoped wf: %+v (%v)", wfTenant, errEnv)
	}
	if _, _, errEnv := f.wfSvc.UpdateWorkflowGraph(ctx, f.adminAuth, UpdateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-tenant-scoped", ExpectedRevision: wfTenant.Revision,
		Nodes:        []WorkflowStepNode{{NodeID: "t1", Kind: WorkflowNodeKindCondition, Label: "T1 Updated"}},
		ReturnOrigin: "/studio/workflows/" + wf.WorkflowID,
		Reason:       "P3-1 update tenant-scoped wf with env-prod return origin",
	}); errEnv != nil {
		t.Fatalf("P3-1 UpdateWorkflowGraph with effEnv return_origin failed: %v", errEnv)
	}
	// Supersede BaseVersion mismatch guard on BOTH InMemory and File stores!
	for _, st := range []struct {
		name  string
		store WorkflowGraphStore
	}{
		{"inmem", NewInMemoryWorkflowGraphStore()},
		{"file", f.wfStore},
	} {
		rec := &WorkflowGraphRecord{
			WorkflowID: "wf-sup-guard-" + st.name, TenantID: "tenant-a", EnvironmentID: "env-prod",
			Name: "SupGuard", BaseVersion: "1.0.0", LifecycleState: LifecycleStateDraft, GraphState: WorkflowGraphStateEmpty, Revision: 1,
		}
		if err := st.store.Create(ctx, rec); err != nil {
			t.Fatalf("%s create: %v", st.name, err)
		}
		wrongSup := rec.Clone()
		wrongSup.BaseVersion = "0.9.0"
		next := rec.Clone()
		next.BaseVersion = "2.0.0"
		if err := st.store.Supersede(ctx, wrongSup, next, 1); err != ErrImmutableAssetMutation {
			t.Fatalf("P3-1 %s Supersede BaseVersion mismatch expected ErrImmutableAssetMutation, got %v", st.name, err)
		}
	}
}

// TestCAPSTD020_CodexP1P2Regressions covers both PR #292 Codex review findings:
//   - Codex P1 (PRRT_kwDOR7G4ec7K3jHG): bounded O(V+E) work on deep branching diamond DAGs exceeding maxDepth=32.
//   - Codex P2 (PRRT_kwDOR7G4ec7K3jHK): owner-surface links (both inline detail and OpenNodeReferenceOwner)
//     carry authorized workflow+version return context (/studio/workflows/{id}/{base_version}) end-to-end.
func TestCAPSTD020_CodexP1P2Regressions(t *testing.T) {
	ctx := context.Background()
	f := newWorkflowGraphFixture(t)

	// 1. Codex P1: 40-layer branching diamond DAG (82 nodes, 160 edges -> 2^40 conceptual paths,
	// terminal at depth 41 > maxDepth=32) MUST validate fast and deterministically without exponential blowup!
	const layers = 40
	nodes := make([]WorkflowStepNode, 0, 2*layers+2)
	edges := make([]WorkflowDependencyEdge, 0, 4*layers)
	nodes = append(nodes, WorkflowStepNode{NodeID: "start", Kind: WorkflowNodeKindCondition, Label: "Start", IsStartCandidate: true})
	for i := 0; i < layers; i++ {
		aID := "L" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "a"
		bID := "L" + string(rune('0'+i/10)) + string(rune('0'+i%10)) + "b"
		nodes = append(nodes,
			WorkflowStepNode{NodeID: aID, Kind: WorkflowNodeKindCondition, Label: aID},
			WorkflowStepNode{NodeID: bID, Kind: WorkflowNodeKindCondition, Label: bID},
		)
		if i == 0 {
			edges = append(edges,
				WorkflowDependencyEdge{EdgeID: "e-s-a", FromNodeID: "start", ToNodeID: aID, Kind: WorkflowEdgeKindRequired},
				WorkflowDependencyEdge{EdgeID: "e-s-b", FromNodeID: "start", ToNodeID: bID, Kind: WorkflowEdgeKindRequired},
			)
		} else {
			pA := "L" + string(rune('0'+(i-1)/10)) + string(rune('0'+(i-1)%10)) + "a"
			pB := "L" + string(rune('0'+(i-1)/10)) + string(rune('0'+(i-1)%10)) + "b"
			edges = append(edges,
				WorkflowDependencyEdge{EdgeID: "e-" + pA + "-" + aID, FromNodeID: pA, ToNodeID: aID, Kind: WorkflowEdgeKindRequired},
				WorkflowDependencyEdge{EdgeID: "e-" + pA + "-" + bID, FromNodeID: pA, ToNodeID: bID, Kind: WorkflowEdgeKindRequired},
				WorkflowDependencyEdge{EdgeID: "e-" + pB + "-" + aID, FromNodeID: pB, ToNodeID: aID, Kind: WorkflowEdgeKindRequired},
				WorkflowDependencyEdge{EdgeID: "e-" + pB + "-" + bID, FromNodeID: pB, ToNodeID: bID, Kind: WorkflowEdgeKindRequired},
			)
		}
	}
	lastA := "L39a"
	lastB := "L39b"
	nodes = append(nodes, WorkflowStepNode{NodeID: "end", Kind: WorkflowNodeKindCondition, Label: "End", IsTerminalCandidate: true})
	edges = append(edges,
		WorkflowDependencyEdge{EdgeID: "e-la-end", FromNodeID: lastA, ToNodeID: "end", Kind: WorkflowEdgeKindRequired},
		WorkflowDependencyEdge{EdgeID: "e-lb-end", FromNodeID: lastB, ToNodeID: "end", Kind: WorkflowEdgeKindRequired},
	)
	started := time.Now()
	wfDeep, assessDeep, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-deep-diamond", Name: "Deep Diamond DAG",
		Nodes: nodes, Edges: edges, Reason: "Codex P1 exponential traversal regression",
	})
	elapsed := time.Since(started)
	if errEnv != nil || wfDeep.GraphState != WorkflowGraphStateStructurallyValid || !assessDeep.ReadyForDownstream {
		t.Fatalf("Codex P1 deep diamond DAG expected structurally-valid, got state=%v err=%v", assessDeep, errEnv)
	}
	if elapsed > time.Second {
		t.Fatalf("Codex P1 deep diamond DAG took %v (expected bounded <1s)", elapsed)
	}
	// Shallow branching DAG (10 layers <= 32, 2^10=1024 paths) caps cleanly at 16 conceptual paths!
	adjShallow := map[string][]string{"s": {"a0", "b0"}}
	for i := 0; i < 9; i++ {
		cA := "a" + string(rune('0'+i))
		cB := "b" + string(rune('0'+i))
		nA := "a" + string(rune('0'+i+1))
		nB := "b" + string(rune('0'+i+1))
		adjShallow[cA] = []string{nA, nB}
		adjShallow[cB] = []string{nA, nB}
	}
	adjShallow["a9"] = []string{"t"}
	adjShallow["b9"] = []string{"t"}
	shallowPaths := enumerateConceptualPaths([]string{"s"}, map[string]bool{"t": true}, adjShallow, 16, 32)
	if len(shallowPaths) != 16 {
		t.Fatalf("expected 16 capped conceptual paths for shallow diamond, got %d", len(shallowPaths))
	}

	// 2. Codex P2: Carry workflow+version return context into BOTH inline detail owner links & Open Owner Surface!
	f.seedTool(t, "tenant-a", "env-prod", "tool-codex", "1.0.0", ToolStateAvailableReference)
	wf1, _, errEnv := f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-codex-ret", Name: "Codex Return WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "n-tool", Kind: WorkflowNodeKindTool, Label: "Codex Tool Step",
				Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-codex", PinnedVersion: "1.0.0"}},
		},
		Reason: "Seed Codex P2 v1.0.0",
	})
	if errEnv != nil {
		t.Fatalf("seed wf-codex-ret: %v", errEnv)
	}
	if _, _, errEnv := f.wfSvc.SupersedeWorkflowGraph(ctx, f.adminAuth, SupersedeWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: wf1.WorkflowID, ExpectedRevision: wf1.Revision,
		NewBaseVersion: "2.0.0", Reason: "Cut v2.0.0 so v1.0.0 is historical",
	}); errEnv != nil {
		t.Fatalf("supersede wf-codex-ret: %v", errEnv)
	}

	sessions := NewVerifiedStudioSessionResolver().WithClock(f.clock)
	_ = sessions.RegisterSession("tok-admin", f.adminAuth, f.now.Add(time.Hour))
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-cx020")
	catSvc := NewCatalogService(f.unified.CatalogStore())
	libFacade := NewLibraryCatalogFacade(catSvc, nil).WithClock(f.clock)
	depSvc := NewDependencyBoundaryService(nil, nil, nil).WithUnifiedStore(f.unified).WithClock(f.clock)
	eligSvc := NewEligibilityService(f.unified.ToolStore(), depSvc).WithClock(f.clock)
	inputSvc := NewDefaultToolInputService(f.unified.ToolStore())
	outSvc := NewDefaultToolOutputService(NewInMemoryToolOutputContractStore(), f.unified.ToolStore())
	callSvc := NewToolCallService(f.callStore, f.unified.ToolStore(), inputSvc, eligSvc).WithClock(f.clock)
	skillSvc := NewSkillService(f.skillStore, f.unified.ToolStore()).WithCatalogStore(f.unified.CatalogStore()).WithToolCallStore(f.callStore).WithClock(f.clock)
	h, err := NewStudioHTTPHandler(StudioHTTPConfig{
		Sessions: sessions, LibraryFacade: libFacade, CatalogSvc: catSvc, ToolStore: f.unified.ToolStore(),
		ToolSvc: NewDefaultToolService(f.unified.ToolStore()), ToolInputSvc: inputSvc, ToolOutputSvc: outSvc,
		EligibilitySvc: eligSvc, DependencySvc: depSvc, ToolCallSvc: callSvc, SkillSvc: skillSvc,
		WorkflowGraphSvc: f.wfSvc, CSRFSecret: csrfSecret, Now: f.clock,
	})
	if err != nil {
		t.Fatalf("NewStudioHTTPHandler: %v", err)
	}
	getHTML := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer tok-admin")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	extractHref := func(body, marker string) string {
		t.Helper()
		idx := strings.Index(body, marker)
		if idx < 0 {
			t.Fatalf("marker %q not found in HTML: %s", marker, body)
		}
		seg := body[idx+len(marker):]
		end := strings.Index(seg, `"`)
		if end < 0 {
			t.Fatalf("unterminated href after %q", marker)
		}
		return strings.ReplaceAll(seg[:end], "&amp;", "&")
	}

	// 2a. Inspect historical v1.0.0 -> inline node owner link carries return=/studio/workflows/wf-codex-ret/1.0.0!
	detailV1 := getHTML("/studio/workflows/wf-codex-ret?version=1.0.0")
	if detailV1.Code != http.StatusOK {
		t.Fatalf("GET v1.0.0 detail expected 200, got %d %s", detailV1.Code, detailV1.Body.String())
	}
	inlineHref := extractHref(detailV1.Body.String(), `data-node-owner-link="true" href="`)
	wantRetEnc := "return=%2Fstudio%2Fworkflows%2Fwf-codex-ret%2F1.0.0"
	if !strings.Contains(inlineHref, "/studio/tools/tool-codex?version=1.0.0") || !strings.Contains(inlineHref, wantRetEnc) {
		t.Fatalf("Codex P2 inline owner link missing return context: %q", inlineHref)
	}

	// 2b. POST /studio/workflows/graphs/open-ref for v1.0.0 -> Open Owner Surface link carries same return context!
	reqCSRF := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows", nil)
	reqCSRF.Header.Set("Authorization", "Bearer tok-admin")
	csrfTok := ComputeStudioCSRFTokenForRequest(csrfSecret, f.adminAuth, reqCSRF)
	vals := url.Values{
		"_csrf":        {csrfTok},
		"_ui_flow":     {"prg"},
		"workflow_id":  {"wf-codex-ret"},
		"base_version": {"1.0.0"},
		"node_id":      {"n-tool"},
	}
	reqOpen := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/workflows/graphs/open-ref", strings.NewReader(vals.Encode()))
	reqOpen.Header.Set("Authorization", "Bearer tok-admin")
	reqOpen.Header.Set("Origin", "https://cmdr.local")
	reqOpen.Header.Set("Accept", "text/html")
	reqOpen.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recOpen := httptest.NewRecorder()
	h.ServeHTTP(recOpen, reqOpen)
	if recOpen.Code != http.StatusOK {
		t.Fatalf("POST open-ref expected 200, got %d %s", recOpen.Code, recOpen.Body.String())
	}
	openSurfaceHref := extractHref(recOpen.Body.String(), `data-owner-surface="true" href="`)
	if openSurfaceHref != inlineHref {
		t.Fatalf("Codex P2 open-ref href %q != inline href %q", openSurfaceHref, inlineHref)
	}

	// 2c. Follow the owner-surface link to /studio/tools/tool-codex -> renders data-return-origin="true" back to v1.0.0!
	toolPage := getHTML(openSurfaceHref)
	if toolPage.Code != http.StatusOK || !strings.Contains(toolPage.Body.String(), `data-return-origin="true"`) ||
		!strings.Contains(toolPage.Body.String(), `href="/studio/workflows/wf-codex-ret/1.0.0"`) {
		t.Fatalf("Codex P2 destination tool page lost workflow version return link: %d %s", toolPage.Code, toolPage.Body.String())
	}

	// 2d. Follow the return link back to GET /studio/workflows/wf-codex-ret/1.0.0 -> renders exact historical 1.0.0!
	backPage := getHTML("/studio/workflows/wf-codex-ret/1.0.0")
	if backPage.Code != http.StatusOK || !strings.Contains(backPage.Body.String(), "wf-codex-ret@1.0.0") ||
		!strings.Contains(backPage.Body.String(), `data-graph-state="superseded"`) {
		t.Fatalf("Codex P2 return link did not restore exact historical 1.0.0 workflow: %d %s", backPage.Code, backPage.Body.String())
	}

	// 2e. Negative: nonexistent version /studio/workflows/wf-codex-ret/9.9.9 MUST be stripped as unauthorized return!
	badRetPage := getHTML("/studio/tools/tool-codex?version=1.0.0&return=%2Fstudio%2Fworkflows%2Fwf-codex-ret%2F9.9.9")
	if badRetPage.Code != http.StatusOK || strings.Contains(badRetPage.Body.String(), "9.9.9") {
		t.Fatalf("Codex P2 nonexistent workflow version return must be stripped: %d %s", badRetPage.Code, badRetPage.Body.String())
	}
	if r := getHTML("/studio/workflows/wf-codex-ret/1.0.0?version=2.0.0"); r.Code != http.StatusBadRequest {
		t.Fatalf("conflicting path and query version expected 400, got %d", r.Code)
	}
	if r := getHTML("/studio/workflows/wf-codex-ret/not-semver"); r.Code != http.StatusBadRequest {
		t.Fatalf("non-semver path version expected 400, got %d", r.Code)
	}

	// 3. Codex P2 #2 (PRRT_kwDOR7G4ec7K3-7y): Corrective browser UI forms (remove edge to fix cycle, disable node,
	// reorder step, remove node, supersede draft, and read-only open-ref) work end-to-end with RBAC & offline guards!
	_ = sessions.RegisterSession("tok-reader", f.readerAuth, f.now.Add(time.Hour))
	_, _, errEnv = f.wfSvc.CreateWorkflowGraph(ctx, f.adminAuth, CreateWorkflowGraphRequest{
		TenantRef: "tenant-a", EnvironmentID: "env-prod", WorkflowID: "wf-codex-repair", Name: "Repair Cycle WF",
		Nodes: []WorkflowStepNode{
			{NodeID: "r1", Kind: WorkflowNodeKindTool, Label: "R1", Reference: &WorkflowStepNodeRef{Kind: WorkflowNodeKindTool, RefID: "tool-codex", PinnedVersion: "1.0.0"}, OrderHint: 1},
			{NodeID: "r2", Kind: WorkflowNodeKindCondition, Label: "R2", OrderHint: 2},
		},
		Edges: []WorkflowDependencyEdge{
			{EdgeID: "er-fwd", FromNodeID: "r1", ToNodeID: "r2", Kind: WorkflowEdgeKindRequired},
			{EdgeID: "er-cyc", FromNodeID: "r2", ToNodeID: "r1", Kind: WorkflowEdgeKindRequired},
		},
		Reason: "Seed cyclic draft for browser corrective editing",
	})
	if errEnv != nil {
		t.Fatalf("seed wf-codex-repair: %v", errEnv)
	}
	extractHidden := func(body, dataForm string) url.Values {
		t.Helper()
		marker := `data-form="` + dataForm + `">`
		start := strings.Index(body, marker)
		if start < 0 {
			t.Fatalf("form %q missing from detail HTML", dataForm)
		}
		seg := body[start:]
		end := strings.Index(seg, "</form>")
		if end < 0 {
			t.Fatalf("unclosed form %q", dataForm)
		}
		seg = seg[:end]
		vals := url.Values{}
		const pfx = `<input type="hidden" name="`
		for {
			i := strings.Index(seg, pfx)
			if i < 0 {
				break
			}
			seg = seg[i+len(pfx):]
			ne := strings.Index(seg, `" value="`)
			if ne < 0 {
				break
			}
			name := seg[:ne]
			seg = seg[ne+len(`" value="`):]
			ve := strings.Index(seg, `">`)
			if ve < 0 {
				break
			}
			vals.Set(name, seg[:ve])
			seg = seg[ve+2:]
		}
		return vals
	}
	submitForm := func(action string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+action, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer tok-admin")
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 3a. Read-only caller sees validate + open-ref ONLY (ZERO corrective Class 2 forms!).
	reqRO := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-codex-repair", nil)
	reqRO.Header.Set("Authorization", "Bearer tok-reader")
	reqRO.Header.Set("Accept", "text/html")
	recRO := httptest.NewRecorder()
	h.ServeHTTP(recRO, reqRO)
	if recRO.Code != http.StatusOK || !strings.Contains(recRO.Body.String(), `data-form="workflow-node-open-ref"`) ||
		strings.Contains(recRO.Body.String(), `data-form="workflow-edge-remove"`) ||
		strings.Contains(recRO.Body.String(), `data-form="workflow-node-remove"`) {
		t.Fatalf("read-only caller must see open-ref but ZERO Class 2 corrective forms: %d", recRO.Code)
	}
	// 3b. Offline designer sees disabled buttons on corrective forms!
	reqOff := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-codex-repair", nil)
	reqOff = reqOff.WithContext(WithStudioOffline(reqOff.Context(), true))
	reqOff.Header.Set("Authorization", "Bearer tok-admin")
	reqOff.Header.Set("Accept", "text/html")
	recOff := httptest.NewRecorder()
	h.ServeHTTP(recOff, reqOff)
	if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `<button type="submit" disabled>Remove Dependency Edge</button>`) {
		t.Fatalf("offline designer must see disabled corrective buttons: %d", recOff.Code)
	}

	// 3c. Repair cycle in browser: submit rendered edge-remove -> graph becomes structurally-valid!
	hRepair1 := getHTML("/studio/workflows/wf-codex-repair")
	vRmEdge := extractHidden(hRepair1.Body.String(), "workflow-edge-remove")
	vRmEdge.Set("edge_id", "er-cyc")
	vRmEdge.Set("reason", "Break cycle via browser UI")
	if r := submitForm("/studio/workflows/graphs/edges/remove", vRmEdge); r.Code != http.StatusSeeOther {
		t.Fatalf("rendered workflow-edge-remove expected 303, got %d %s", r.Code, r.Body.String())
	}
	hRepair2 := getHTML("/studio/workflows/wf-codex-repair")
	if !strings.Contains(hRepair2.Body.String(), `data-graph-state="structurally-valid"`) {
		t.Fatalf("expected structurally-valid after removing cycle edge, got: %s", hRepair2.Body.String())
	}
	// 3d. Submit rendered node-disable -> graph transitions to disabled-path!
	vDis := extractHidden(hRepair2.Body.String(), "workflow-node-disable")
	vDis.Set("node_id", "r2")
	vDis.Set("disabled", "true")
	vDis.Set("disabled_reason", "Paused in browser")
	vDis.Set("reason", "Disable node via browser UI")
	if r := submitForm("/studio/workflows/graphs/nodes/disable", vDis); r.Code != http.StatusSeeOther {
		t.Fatalf("rendered workflow-node-disable expected 303, got %d %s", r.Code, r.Body.String())
	}
	hRepair3 := getHTML("/studio/workflows/wf-codex-repair")
	if !strings.Contains(hRepair3.Body.String(), `data-graph-state="disabled-path"`) {
		t.Fatalf("expected disabled-path after disabling r2, got: %s", hRepair3.Body.String())
	}
	// 3e. Submit rendered reorder -> 303!
	vReord := extractHidden(hRepair3.Body.String(), "workflow-graph-reorder")
	vReord.Set("node_id", "r1")
	vReord.Set("order_hint", "1")
	vReord.Set("reason", "Reorder via browser UI")
	if r := submitForm("/studio/workflows/graphs/reorder", vReord); r.Code != http.StatusSeeOther {
		t.Fatalf("rendered workflow-graph-reorder expected 303, got %d %s", r.Code, r.Body.String())
	}
	// 3f. Submit rendered node-remove -> 303!
	hRepair4 := getHTML("/studio/workflows/wf-codex-repair")
	vRmNode := extractHidden(hRepair4.Body.String(), "workflow-node-remove")
	vRmNode.Set("node_id", "r2")
	vRmNode.Set("reason", "Remove node via browser UI")
	if r := submitForm("/studio/workflows/graphs/nodes/remove", vRmNode); r.Code != http.StatusSeeOther {
		t.Fatalf("rendered workflow-node-remove expected 303, got %d %s", r.Code, r.Body.String())
	}
	// 3g. Submit rendered supersede -> 303!
	hRepair5 := getHTML("/studio/workflows/wf-codex-repair")
	vSup := extractHidden(hRepair5.Body.String(), "workflow-graph-supersede")
	vSup.Set("new_base_version", "2.0.0")
	vSup.Set("reason", "Supersede via browser UI")
	if r := submitForm("/studio/workflows/graphs/supersede", vSup); r.Code != http.StatusSeeOther {
		t.Fatalf("rendered workflow-graph-supersede expected 303, got %d %s", r.Code, r.Body.String())
	}
}

type nonVersionedToolStore struct{ ToolStore }

type stubAllowReturnAuth struct{}

func (stubAllowReturnAuth) AuthorizeReturnRoute(_ context.Context, _ contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
}
