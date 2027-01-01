package studiocatalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// -------------------------------------------------------------------------
// CAP-STD-020: Workflow Steps, Nodes and Dependency Graph
// Canonical specification:
//   cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-020-workflow-steps-nodes-and-dependency-graph.md
// Requirements: REQ-PROD-006, REQ-PROD-016, REQ-PROD-019, REQ-OBJ-009, REQ-SEC-001, REQ-AI-002
// Open decisions: none (0 OPEN-*)
// -------------------------------------------------------------------------

// WorkflowGraphState represents all 7 canonical CAP-STD-020 §14 functional states.
type WorkflowGraphState string

const (
	WorkflowGraphStateEmpty                WorkflowGraphState = "empty"
	WorkflowGraphStateIncomplete           WorkflowGraphState = "incomplete"
	WorkflowGraphStateStructurallyValid    WorkflowGraphState = "structurally-valid"
	WorkflowGraphStateCycleInvalid         WorkflowGraphState = "cycle-invalid"
	WorkflowGraphStateUnreachableCandidate WorkflowGraphState = "unreachable-candidate"
	WorkflowGraphStateDisabledPath         WorkflowGraphState = "disabled-path"
	WorkflowGraphStateSuperseded           WorkflowGraphState = "superseded"
)

// IsValid reports whether s is one of the 7 canonical CAP-STD-020 §14 functional states.
func (s WorkflowGraphState) IsValid() bool {
	switch s {
	case WorkflowGraphStateEmpty,
		WorkflowGraphStateIncomplete,
		WorkflowGraphStateStructurallyValid,
		WorkflowGraphStateCycleInvalid,
		WorkflowGraphStateUnreachableCandidate,
		WorkflowGraphStateDisabledPath,
		WorkflowGraphStateSuperseded:
		return true
	default:
		return false
	}
}

// WorkflowNodeKind identifies the typed step definition category within a Workflow graph.
// Per CAP-STD-020 §2/§19/§25 Given 2, a step node remains a step definition referencing
// a Tool/Skill/Human Gate/Subworkflow and NEVER becomes the referenced object itself.
type WorkflowNodeKind string

const (
	WorkflowNodeKindTool        WorkflowNodeKind = "tool"
	WorkflowNodeKindSkill       WorkflowNodeKind = "skill"
	WorkflowNodeKindHumanGate   WorkflowNodeKind = "human-gate"
	WorkflowNodeKindSubworkflow WorkflowNodeKind = "subworkflow"
	WorkflowNodeKindCondition   WorkflowNodeKind = "condition"
)

// IsValid reports whether k is a canonical CAP-STD-020 step node type.
func (k WorkflowNodeKind) IsValid() bool {
	switch k {
	case WorkflowNodeKindTool,
		WorkflowNodeKindSkill,
		WorkflowNodeKindHumanGate,
		WorkflowNodeKindSubworkflow,
		WorkflowNodeKindCondition:
		return true
	default:
		return false
	}
}

// WorkflowEdgeKind identifies directed dependency edge semantics between two step nodes.
type WorkflowEdgeKind string

const (
	WorkflowEdgeKindRequired    WorkflowEdgeKind = "required"
	WorkflowEdgeKindOptional    WorkflowEdgeKind = "optional"
	WorkflowEdgeKindConditional WorkflowEdgeKind = "conditional"
)

// IsValid reports whether k is a canonical dependency edge kind.
func (k WorkflowEdgeKind) IsValid() bool {
	switch k {
	case WorkflowEdgeKindRequired,
		WorkflowEdgeKindOptional,
		WorkflowEdgeKindConditional:
		return true
	default:
		return false
	}
}

// WorkflowStepNodeRef binds a Workflow step node to a referenced canonical asset definition
// without absorbing or mutating that asset's ownership (CAP-STD-020 §2, §9, §19, §25 Given 2).
type WorkflowStepNodeRef struct {
	Kind          WorkflowNodeKind `json:"kind"`
	RefID         string           `json:"ref_id"`
	PinnedVersion string           `json:"pinned_version,omitempty"`
	OwnerProduct  string           `json:"owner_product,omitempty"`
}

// Clone returns a deep copy of WorkflowStepNodeRef.
func (r *WorkflowStepNodeRef) Clone() *WorkflowStepNodeRef {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

// WorkflowStepNode represents one typed functional step node in a Workflow graph.
// Explicitly excludes UI geometry/layout coordinates (CAP-STD-020 §4, §18).
type WorkflowStepNode struct {
	NodeID                         string               `json:"node_id"`
	Kind                           WorkflowNodeKind     `json:"kind"`
	Label                          string               `json:"label"`
	Description                    string               `json:"description,omitempty"`
	Reference                      *WorkflowStepNodeRef `json:"reference,omitempty"`
	IsStartCandidate               bool                 `json:"is_start_candidate,omitempty"`
	IsTerminalCandidate            bool                 `json:"is_terminal_candidate,omitempty"`
	Disabled                       bool                 `json:"disabled,omitempty"`
	DisabledReason                 string               `json:"disabled_reason,omitempty"`
	GroupID                        string               `json:"group_id,omitempty"`
	OrderHint                      int                  `json:"order_hint,omitempty"`
	Annotations                    []string             `json:"annotations,omitempty"`
	NodeIsStepDefinition           bool                 `json:"node_is_step_definition"`           // Always true (CAP-STD-020 §25 Given 2)
	BecomesReferencedAssetObject   bool                 `json:"becomes_referenced_asset_object"`   // Always false (CAP-STD-020 §25 Given 2)
	ToolInvokePermissionsInherited bool                 `json:"tool_invoke_permissions_inherited"` // Always false
}

// MarshalJSON locks permanent CAP-STD-020 §2/§19/§25 Given 2 node boundary invariants.
func (n WorkflowStepNode) MarshalJSON() ([]byte, error) {
	type alias WorkflowStepNode
	safe := alias(n)
	safe.NodeIsStepDefinition = true
	safe.BecomesReferencedAssetObject = false
	safe.ToolInvokePermissionsInherited = false
	return json.Marshal(safe)
}

// Clone returns a deep copy of WorkflowStepNode.
func (n WorkflowStepNode) Clone() WorkflowStepNode {
	cp := n
	cp.Reference = n.Reference.Clone()
	if n.Annotations != nil {
		cp.Annotations = append([]string(nil), n.Annotations...)
	}
	cp.NodeIsStepDefinition = true
	cp.BecomesReferencedAssetObject = false
	cp.ToolInvokePermissionsInherited = false
	return cp
}

// WorkflowDependencyEdge represents a directed predecessor -> successor dependency edge.
type WorkflowDependencyEdge struct {
	EdgeID         string           `json:"edge_id"`
	FromNodeID     string           `json:"from_node_id"`
	ToNodeID       string           `json:"to_node_id"`
	Kind           WorkflowEdgeKind `json:"kind"`
	Required       bool             `json:"required"`
	ConditionLabel string           `json:"condition_label,omitempty"` // Descriptive label only; CAP-STD-022 owns expressions
	Disabled       bool             `json:"disabled,omitempty"`
	Annotation     string           `json:"annotation,omitempty"`
}

// WorkflowNodeGroup captures logical/review step grouping with zero UI layout geometry (CAP-STD-020 §4, §11).
type WorkflowNodeGroup struct {
	GroupID     string   `json:"group_id"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	NodeIDs     []string `json:"node_ids,omitempty"`
}

// Clone returns a deep copy of WorkflowNodeGroup.
func (g WorkflowNodeGroup) Clone() WorkflowNodeGroup {
	cp := g
	if g.NodeIDs != nil {
		cp.NodeIDs = append([]string(nil), g.NodeIDs...)
	}
	return cp
}

// WorkflowGraphAnnotation attaches business/review provenance annotations to graph elements.
type WorkflowGraphAnnotation struct {
	AnnotationID string    `json:"annotation_id"`
	TargetType   string    `json:"target_type"` // "graph", "node", "edge", "group"
	TargetRef    string    `json:"target_ref"`
	Text         string    `json:"text"`
	Author       string    `json:"author"`
	CreatedAt    time.Time `json:"created_at"`
}

// WorkflowGraphRecord stores the canonical CAP-STD-020 functional graph projection for a Workflow version.
type WorkflowGraphRecord struct {
	WorkflowID                     string                    `json:"workflow_id"`
	TenantID                       string                    `json:"tenant_id"`
	EnvironmentID                  string                    `json:"environment_id,omitempty"`
	Name                           string                    `json:"name"`
	DisplayName                    string                    `json:"display_name"`
	Description                    string                    `json:"description,omitempty"`
	BaseVersion                    string                    `json:"base_version"`
	LifecycleState                 LifecycleState            `json:"lifecycle_state"` // "draft" (mutable) or "superseded" (immutable)
	GraphState                     WorkflowGraphState        `json:"graph_state"`
	Owner                          Owner                     `json:"owner"`
	SupersededByVersion            string                    `json:"superseded_by_version,omitempty"`
	SupersedesVersion              string                    `json:"supersedes_version,omitempty"`
	Revision                       uint64                    `json:"revision"`
	Nodes                          []WorkflowStepNode        `json:"nodes"`
	Edges                          []WorkflowDependencyEdge  `json:"edges"`
	Groups                         []WorkflowNodeGroup       `json:"groups,omitempty"`
	Annotations                    []WorkflowGraphAnnotation `json:"annotations,omitempty"`
	GraphHash                      string                    `json:"graph_hash"`
	CreatedBy                      string                    `json:"created_by"`
	CreatedAt                      time.Time                 `json:"created_at"`
	UpdatedBy                      string                    `json:"updated_by"`
	UpdatedAt                      time.Time                 `json:"updated_at"`
	GraphIsNotRuntimeScheduler     bool                      `json:"graph_is_not_runtime_scheduler"`    // Always true (CAP-STD-020 §4)
	LayoutContractExcluded         bool                      `json:"layout_contract_excluded"`          // Always true (CAP-STD-020 §4)
	NodesRemainStepDefinitions     bool                      `json:"nodes_remain_step_definitions"`     // Always true (CAP-STD-020 §25 Given 2)
	ToolInvokePermissionsInherited bool                      `json:"tool_invoke_permissions_inherited"` // Always false
	IsExecutable                   bool                      `json:"is_executable"`                     // Always false (REQ-PROD-006)
	DeploymentDeferredSTD4         bool                      `json:"deployment_deferred_std4"`          // Always true
	WorkflowIsNotGovernPlaybook    bool                      `json:"workflow_is_not_govern_playbook"`   // Always true
}

// MarshalJSON enforces permanent CAP-STD-020 non-execution, non-layout, and ownership invariants.
func (r WorkflowGraphRecord) MarshalJSON() ([]byte, error) {
	type alias WorkflowGraphRecord
	safe := alias(r)
	safe.Owner.Normalize()
	if safe.Nodes == nil {
		safe.Nodes = []WorkflowStepNode{}
	}
	if safe.Edges == nil {
		safe.Edges = []WorkflowDependencyEdge{}
	}
	safe.GraphIsNotRuntimeScheduler = true
	safe.LayoutContractExcluded = true
	safe.NodesRemainStepDefinitions = true
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	safe.DeploymentDeferredSTD4 = true
	safe.WorkflowIsNotGovernPlaybook = true
	return json.Marshal(safe)
}

// Clone returns a deep copy of WorkflowGraphRecord.
func (r *WorkflowGraphRecord) Clone() *WorkflowGraphRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Owner.Normalize()
	cp.Nodes = make([]WorkflowStepNode, len(r.Nodes))
	for i, n := range r.Nodes {
		cp.Nodes[i] = n.Clone()
	}
	cp.Edges = make([]WorkflowDependencyEdge, len(r.Edges))
	copy(cp.Edges, r.Edges)
	if r.Groups != nil {
		cp.Groups = make([]WorkflowNodeGroup, len(r.Groups))
		for i, g := range r.Groups {
			cp.Groups[i] = g.Clone()
		}
	}
	if r.Annotations != nil {
		cp.Annotations = make([]WorkflowGraphAnnotation, len(r.Annotations))
		copy(cp.Annotations, r.Annotations)
	}
	cp.GraphIsNotRuntimeScheduler = true
	cp.LayoutContractExcluded = true
	cp.NodesRemainStepDefinitions = true
	cp.ToolInvokePermissionsInherited = false
	cp.IsExecutable = false
	cp.DeploymentDeferredSTD4 = true
	cp.WorkflowIsNotGovernPlaybook = true
	return &cp
}

// WorkflowGraphCycle captures one detected cycle with exact node and edge references (CAP-STD-020 §25 Given 1).
type WorkflowGraphCycle struct {
	CycleID string   `json:"cycle_id"`
	NodeIDs []string `json:"node_ids"`
	EdgeIDs []string `json:"edge_ids"`
}

// WorkflowNodeRefFinding records deterministic reference verification for one step node.
type WorkflowNodeRefFinding struct {
	NodeID                         string           `json:"node_id"`
	Kind                           WorkflowNodeKind `json:"kind"`
	RefID                          string           `json:"ref_id,omitempty"`
	PinnedVersion                  string           `json:"pinned_version,omitempty"`
	OwnerProduct                   string           `json:"owner_product"`
	Status                         string           `json:"status"` // "resolved", "missing", "forbidden", "disabled-target", "self-cycle", "reference-metadata-only", "condition-local"
	Masked                         bool             `json:"masked,omitempty"`
	OwnerRoute                     string           `json:"owner_route,omitempty"`
	NodeIsStepDefinition           bool             `json:"node_is_step_definition"`           // Always true
	BecomesReferencedAssetObject   bool             `json:"becomes_referenced_asset_object"`   // Always false
	ToolInvokePermissionsInherited bool             `json:"tool_invoke_permissions_inherited"` // Always false
	Reason                         string           `json:"reason,omitempty"`
}

// WorkflowGraphValidationAssessment holds deterministic static validation findings (CAP-STD-020 §10, §14, §16, §22, §25).
type WorkflowGraphValidationAssessment struct {
	AssessmentID                   string                   `json:"assessment_id"`
	WorkflowID                     string                   `json:"workflow_id"`
	BaseVersion                    string                   `json:"base_version"`
	TenantID                       string                   `json:"tenant_id"`
	EnvironmentID                  string                   `json:"environment_id,omitempty"`
	GraphHash                      string                   `json:"graph_hash"`
	GraphState                     WorkflowGraphState       `json:"graph_state"`
	UIState                        string                   `json:"ui_state"` // "ready", "empty", "partial", "stale"
	ReadyForDownstream             bool                     `json:"ready_for_downstream"`
	ReadinessBlocked               bool                     `json:"readiness_blocked"`
	BlockReasons                   []string                 `json:"block_reasons,omitempty"`
	StartNodeIDs                   []string                 `json:"start_node_ids"`
	TerminalNodeIDs                []string                 `json:"terminal_node_ids"`
	TopologicalOrder               []string                 `json:"topological_order"`
	ConceptualPaths                [][]string               `json:"conceptual_paths,omitempty"`
	Cycles                         []WorkflowGraphCycle     `json:"cycles,omitempty"`
	CycleNodeIDs                   []string                 `json:"cycle_node_ids,omitempty"`
	CycleEdgeIDs                   []string                 `json:"cycle_edge_ids,omitempty"`
	UnreachableNodeIDs             []string                 `json:"unreachable_node_ids,omitempty"`
	OrphanNodeIDs                  []string                 `json:"orphan_node_ids,omitempty"`
	MissingEndpointEdgeIDs         []string                 `json:"missing_endpoint_edge_ids,omitempty"`
	ConflictingOrderEdgeIDs        []string                 `json:"conflicting_order_edge_ids,omitempty"`
	DisabledNodeIDs                []string                 `json:"disabled_node_ids,omitempty"`
	DisabledPathEdgeIDs            []string                 `json:"disabled_path_edge_ids,omitempty"`
	ReferenceFindings              []WorkflowNodeRefFinding `json:"reference_findings,omitempty"`
	Issues                         []ValidationIssue        `json:"issues,omitempty"`
	ValidationDurationMs           int64                    `json:"validation_duration_ms"`
	DeterministicEvaluated         bool                     `json:"deterministic_evaluated"`           // Always true (REQ-PROD-016)
	AIRequired                     bool                     `json:"ai_required"`                       // Always false
	AIUsed                         bool                     `json:"ai_used"`                           // Always false
	CorePathFunctionalWithAIOff    bool                     `json:"core_path_functional_with_ai_off"`  // Always true
	NodesRemainStepDefinitions     bool                     `json:"nodes_remain_step_definitions"`     // Always true
	ToolInvokePermissionsInherited bool                     `json:"tool_invoke_permissions_inherited"` // Always false
	IsExecutable                   bool                     `json:"is_executable"`                     // Always false (REQ-PROD-006)
	CorrelationID                  string                   `json:"correlation_id"`
	AssessedAt                     time.Time                `json:"assessed_at"`
}

// MarshalJSON locks permanent AI-off, non-execution, and node-definition invariants.
func (a WorkflowGraphValidationAssessment) MarshalJSON() ([]byte, error) {
	type alias WorkflowGraphValidationAssessment
	safe := alias(a)
	if safe.StartNodeIDs == nil {
		safe.StartNodeIDs = []string{}
	}
	if safe.TerminalNodeIDs == nil {
		safe.TerminalNodeIDs = []string{}
	}
	if safe.TopologicalOrder == nil {
		safe.TopologicalOrder = []string{}
	}
	safe.DeterministicEvaluated = true
	safe.AIRequired = false
	safe.AIUsed = false
	safe.CorePathFunctionalWithAIOff = true
	safe.NodesRemainStepDefinitions = true
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// WorkflowGraphEdgeDelta records exact edge changes for CAP-STD-020 §20 audit provenance.
type WorkflowGraphEdgeDelta struct {
	AddedEdges   []string `json:"added_edges,omitempty"`
	RemovedEdges []string `json:"removed_edges,omitempty"`
	UpdatedEdges []string `json:"updated_edges,omitempty"`
}

// WorkflowGraphAuditRecord captures CAP-STD-020 §20 provenance with scrubbed text fields.
type WorkflowGraphAuditRecord struct {
	EventID          string                 `json:"event_id"`
	Action           string                 `json:"action"`
	TenantID         string                 `json:"tenant_id"`
	EnvironmentID    string                 `json:"environment_id,omitempty"`
	WorkflowID       string                 `json:"workflow_id"`
	BaseVersion      string                 `json:"base_version"`
	ActorPrincipalID string                 `json:"actor_principal_id"`
	NodeRefs         []string               `json:"node_refs,omitempty"`
	NodeTypes        []string               `json:"node_types,omitempty"`
	ReferencedAssets []string               `json:"referenced_assets,omitempty"`
	EdgeDelta        WorkflowGraphEdgeDelta `json:"edge_delta"`
	ValidationState  WorkflowGraphState     `json:"validation_state"`
	GraphHash        string                 `json:"graph_hash"`
	Reason           string                 `json:"reason,omitempty"`
	ReturnOrigin     string                 `json:"return_origin,omitempty"`
	CorrelationID    string                 `json:"correlation_id"`
	Timestamp        time.Time              `json:"timestamp"`
}

// WorkflowGraphMetrics captures all 5 canonical CAP-STD-020 §23 metrics partitioned by tenant/environment.
type WorkflowGraphMetrics struct {
	InvalidCycleCount           int     `json:"invalid_cycle_count"`
	UnreachableCandidateCount   int     `json:"unreachable_candidate_count"`
	OrphanRefCount              int     `json:"orphan_ref_count"`
	LastValidationDurationMs    int64   `json:"last_validation_duration_ms"`
	TotalValidations            int     `json:"total_validations"`
	GraphChangeCount            int     `json:"graph_change_count"`
	ProvenanceCompleteCount     int     `json:"provenance_complete_count"`
	ProvenanceCompletenessRatio float64 `json:"provenance_completeness_ratio"`
}

// -------------------------------------------------------------------------
// Requests & Responses
// -------------------------------------------------------------------------

type ListWorkflowGraphsRequest struct {
	TenantRef     string             `json:"tenant_ref"`
	EnvironmentID string             `json:"environment_id,omitempty"`
	GraphState    WorkflowGraphState `json:"graph_state,omitempty"`
	Query         string             `json:"query,omitempty"`
	ReturnOrigin  string             `json:"return_origin,omitempty"`
	CorrelationID string             `json:"correlation_id,omitempty"`
	SkipAudit     bool               `json:"-"`
}

type ListWorkflowGraphsResult struct {
	TenantID       string                 `json:"tenant_id"`
	EnvironmentID  string                 `json:"environment_id,omitempty"`
	Graphs         []*WorkflowGraphRecord `json:"graphs"`
	TotalVisible   int                    `json:"total_visible"`
	UIState        string                 `json:"ui_state"`
	Metrics        WorkflowGraphMetrics   `json:"metrics"`
	ReturnOrigin   string                 `json:"return_origin,omitempty"`
	AIRequired     bool                   `json:"ai_required"`
	IsExecutable   bool                   `json:"is_executable"`
	LayoutExcluded bool                   `json:"layout_excluded"`
	CorrelationID  string                 `json:"correlation_id"`
}

type InspectWorkflowGraphRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	WorkflowID    string `json:"workflow_id"`
	BaseVersion   string `json:"base_version,omitempty"`
	ReturnOrigin  string `json:"return_origin,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
	SkipAudit     bool   `json:"-"`
}

type WorkflowGraphInspectResult struct {
	Graph                          *WorkflowGraphRecord               `json:"graph"`
	Versions                       []string                           `json:"versions"`
	Assessment                     *WorkflowGraphValidationAssessment `json:"assessment"`
	AuditTrail                     []WorkflowGraphAuditRecord         `json:"audit_trail,omitempty"`
	Metrics                        WorkflowGraphMetrics               `json:"metrics"`
	ReturnOrigin                   string                             `json:"return_origin,omitempty"`
	NodesRemainStepDefinitions     bool                               `json:"nodes_remain_step_definitions"`
	ToolInvokePermissionsInherited bool                               `json:"tool_invoke_permissions_inherited"`
	AIRequired                     bool                               `json:"ai_required"`
	IsExecutable                   bool                               `json:"is_executable"`
	LayoutContractExcluded         bool                               `json:"layout_contract_excluded"`
	CorrelationID                  string                             `json:"correlation_id"`
}

func (r WorkflowGraphInspectResult) MarshalJSON() ([]byte, error) {
	type alias WorkflowGraphInspectResult
	safe := alias(r)
	safe.NodesRemainStepDefinitions = true
	safe.ToolInvokePermissionsInherited = false
	safe.AIRequired = false
	safe.IsExecutable = false
	safe.LayoutContractExcluded = true
	return json.Marshal(safe)
}

type ValidateWorkflowGraphRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	WorkflowID    string `json:"workflow_id"`
	BaseVersion   string `json:"base_version,omitempty"`
	AIEnabled     bool   `json:"ai_enabled,omitempty"`
	ReturnOrigin  string `json:"return_origin,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

type CreateWorkflowGraphRequest struct {
	TenantRef     string                    `json:"tenant_ref"`
	EnvironmentID string                    `json:"environment_id,omitempty"`
	WorkflowID    string                    `json:"workflow_id"`
	Name          string                    `json:"name"`
	DisplayName   string                    `json:"display_name,omitempty"`
	Description   string                    `json:"description,omitempty"`
	BaseVersion   string                    `json:"base_version"`
	Owner         Owner                     `json:"owner"`
	Nodes         []WorkflowStepNode        `json:"nodes,omitempty"`
	Edges         []WorkflowDependencyEdge  `json:"edges,omitempty"`
	Groups        []WorkflowNodeGroup       `json:"groups,omitempty"`
	Annotations   []WorkflowGraphAnnotation `json:"annotations,omitempty"`
	Reason        string                    `json:"reason"`
	ReturnOrigin  string                    `json:"return_origin,omitempty"`
	CorrelationID string                    `json:"correlation_id,omitempty"`
}

type UpdateWorkflowGraphRequest struct {
	TenantRef        string                    `json:"tenant_ref"`
	EnvironmentID    string                    `json:"environment_id,omitempty"`
	WorkflowID       string                    `json:"workflow_id"`
	ExpectedRevision uint64                    `json:"expected_revision"`
	DisplayName      string                    `json:"display_name,omitempty"`
	Description      string                    `json:"description,omitempty"`
	Nodes            []WorkflowStepNode        `json:"nodes"`
	Edges            []WorkflowDependencyEdge  `json:"edges"`
	Groups           []WorkflowNodeGroup       `json:"groups,omitempty"`
	Annotations      []WorkflowGraphAnnotation `json:"annotations,omitempty"`
	Reason           string                    `json:"reason"`
	ReturnOrigin     string                    `json:"return_origin,omitempty"`
	CorrelationID    string                    `json:"correlation_id,omitempty"`
}

type AddWorkflowStepNodeRequest struct {
	TenantRef        string           `json:"tenant_ref"`
	EnvironmentID    string           `json:"environment_id,omitempty"`
	WorkflowID       string           `json:"workflow_id"`
	ExpectedRevision uint64           `json:"expected_revision"`
	Node             WorkflowStepNode `json:"node"`
	Reason           string           `json:"reason"`
	ReturnOrigin     string           `json:"return_origin,omitempty"`
	CorrelationID    string           `json:"correlation_id,omitempty"`
}

type RemoveWorkflowStepNodeRequest struct {
	TenantRef        string `json:"tenant_ref"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	WorkflowID       string `json:"workflow_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	NodeID           string `json:"node_id"`
	Reason           string `json:"reason"`
	ReturnOrigin     string `json:"return_origin,omitempty"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

type SetWorkflowNodeDisabledRequest struct {
	TenantRef        string `json:"tenant_ref"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	WorkflowID       string `json:"workflow_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	NodeID           string `json:"node_id"`
	Disabled         bool   `json:"disabled"`
	DisabledReason   string `json:"disabled_reason,omitempty"`
	Reason           string `json:"reason"`
	ReturnOrigin     string `json:"return_origin,omitempty"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

type AddWorkflowDependencyEdgeRequest struct {
	TenantRef        string                 `json:"tenant_ref"`
	EnvironmentID    string                 `json:"environment_id,omitempty"`
	WorkflowID       string                 `json:"workflow_id"`
	ExpectedRevision uint64                 `json:"expected_revision"`
	Edge             WorkflowDependencyEdge `json:"edge"`
	Reason           string                 `json:"reason"`
	ReturnOrigin     string                 `json:"return_origin,omitempty"`
	CorrelationID    string                 `json:"correlation_id,omitempty"`
}

type RemoveWorkflowDependencyEdgeRequest struct {
	TenantRef        string `json:"tenant_ref"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	WorkflowID       string `json:"workflow_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	EdgeID           string `json:"edge_id"`
	Reason           string `json:"reason"`
	ReturnOrigin     string `json:"return_origin,omitempty"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

type StepOrderAssignment struct {
	NodeID    string `json:"node_id"`
	OrderHint int    `json:"order_hint"`
}

type ReorderWorkflowStepsRequest struct {
	TenantRef        string                `json:"tenant_ref"`
	EnvironmentID    string                `json:"environment_id,omitempty"`
	WorkflowID       string                `json:"workflow_id"`
	ExpectedRevision uint64                `json:"expected_revision"`
	Assignments      []StepOrderAssignment `json:"assignments"`
	Reason           string                `json:"reason"`
	ReturnOrigin     string                `json:"return_origin,omitempty"`
	CorrelationID    string                `json:"correlation_id,omitempty"`
}

type SupersedeWorkflowGraphRequest struct {
	TenantRef        string `json:"tenant_ref"`
	EnvironmentID    string `json:"environment_id,omitempty"`
	WorkflowID       string `json:"workflow_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	NewBaseVersion   string `json:"new_base_version"`
	Reason           string `json:"reason"`
	ReturnOrigin     string `json:"return_origin,omitempty"`
	CorrelationID    string `json:"correlation_id,omitempty"`
}

type OpenNodeReferenceOwnerRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	WorkflowID    string `json:"workflow_id"`
	BaseVersion   string `json:"base_version,omitempty"`
	NodeID        string `json:"node_id"`
	ReturnOrigin  string `json:"return_origin,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

type OpenNodeReferenceOwnerResult struct {
	WorkflowID                     string                  `json:"workflow_id"`
	BaseVersion                    string                  `json:"base_version"`
	NodeID                         string                  `json:"node_id"`
	Kind                           WorkflowNodeKind        `json:"kind"`
	RefID                          string                  `json:"ref_id"`
	PinnedVersion                  string                  `json:"pinned_version,omitempty"`
	OwnerProduct                   string                  `json:"owner_product"`
	OwnerSurfaceRoute              string                  `json:"owner_surface_route"`
	ReturnOrigin                   string                  `json:"return_origin"`
	ContextEnvelope                *contextenvelope.Result `json:"context_envelope,omitempty"`
	NodeIsStepDefinition           bool                    `json:"node_is_step_definition"`
	BecomesReferencedAssetObject   bool                    `json:"becomes_referenced_asset_object"`
	ToolInvokePermissionsInherited bool                    `json:"tool_invoke_permissions_inherited"`
	IsExecutable                   bool                    `json:"is_executable"`
	CorrelationID                  string                  `json:"correlation_id"`
}

func (r OpenNodeReferenceOwnerResult) MarshalJSON() ([]byte, error) {
	type alias OpenNodeReferenceOwnerResult
	safe := alias(r)
	safe.NodeIsStepDefinition = true
	safe.BecomesReferencedAssetObject = false
	safe.ToolInvokePermissionsInherited = false
	safe.IsExecutable = false
	return json.Marshal(safe)
}

// -------------------------------------------------------------------------
// Durable Store (InMemoryWorkflowGraphStore & FileWorkflowGraphStore)
// -------------------------------------------------------------------------

// WorkflowGraphStore persists CAP-STD-020 Workflow graph projections and immutable superseded versions.
type WorkflowGraphStore interface {
	Create(ctx context.Context, rec *WorkflowGraphRecord) error
	Get(ctx context.Context, tenantID, workflowID string) (*WorkflowGraphRecord, error)
	GetByVersion(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowGraphRecord, error)
	ListByTenant(ctx context.Context, tenantID string) ([]*WorkflowGraphRecord, error)
	ListVersions(ctx context.Context, tenantID, workflowID string) ([]*WorkflowGraphRecord, error)
	Update(ctx context.Context, rec *WorkflowGraphRecord, expectedRevision uint64) error
	Supersede(ctx context.Context, superseded *WorkflowGraphRecord, nextDraft *WorkflowGraphRecord, expectedRevision uint64) error
}

type workflowGraphKey struct {
	tenantID   string
	workflowID string
}

type workflowGraphVersionKey struct {
	tenantID    string
	workflowID  string
	baseVersion string
}

type durableWorkflowGraphSnapshot struct {
	SchemaVersion int                    `json:"schema_version"`
	Graphs        []*WorkflowGraphRecord `json:"graphs"`
	Versions      []*WorkflowGraphRecord `json:"versions"`
}

func validateWorkflowOwner(o Owner) error {
	for _, field := range []string{o.OwnerID, o.OwnerName, o.OwnerType, o.DisplayName} {
		if hasControlRune(field) || containsPotentialSecretLiteral(field) || looksLikeRawSecret(field) {
			return fmt.Errorf("%w: owner metadata contains forbidden control character or raw secret literal", ErrInvalidInput)
		}
	}
	if o.OwnerID != "" {
		if err := validateStoreIdentifier(o.OwnerID, "owner_id"); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkflowGraphRecordForStore(rec *WorkflowGraphRecord) error {
	if rec == nil {
		return ErrInvalidInput
	}
	if err := validateStoreIdentifier(rec.TenantID, "tenant_id"); err != nil {
		return err
	}
	if err := validateStoreIdentifier(rec.WorkflowID, "workflow_id"); err != nil {
		return err
	}
	if rec.EnvironmentID != "" {
		if err := validateStoreIdentifier(rec.EnvironmentID, "environment_id"); err != nil {
			return err
		}
	}
	if !isStrictPinnedSkillSemVer(rec.BaseVersion) {
		return fmt.Errorf("%w: base_version must be strict SemVer", ErrInvalidInput)
	}
	if !rec.GraphState.IsValid() {
		return fmt.Errorf("%w: invalid graph_state", ErrInvalidInput)
	}
	if rec.Revision == 0 {
		return fmt.Errorf("%w: revision must be >= 1", ErrInvalidInput)
	}
	if strings.TrimSpace(rec.Name) == "" || hasControlRune(rec.Name) || containsPotentialSecretLiteral(rec.Name) {
		return fmt.Errorf("%w: invalid workflow name", ErrInvalidInput)
	}
	if hasControlRune(rec.DisplayName) || containsPotentialSecretLiteral(rec.DisplayName) ||
		hasControlRune(rec.Description) || containsPotentialSecretLiteral(rec.Description) {
		return fmt.Errorf("%w: forbidden control character or raw secret literal in workflow metadata", ErrInvalidInput)
	}
	if err := validateWorkflowOwner(rec.Owner); err != nil {
		return err
	}
	for _, n := range rec.Nodes {
		if err := validateStoreIdentifier(n.NodeID, "node_id"); err != nil {
			return err
		}
		if !n.Kind.IsValid() {
			return fmt.Errorf("%w: invalid node kind", ErrInvalidInput)
		}
		if strings.TrimSpace(n.Label) == "" || hasControlRune(n.Label) || containsPotentialSecretLiteral(n.Label) ||
			hasControlRune(n.Description) || containsPotentialSecretLiteral(n.Description) ||
			hasControlRune(n.DisabledReason) || containsPotentialSecretLiteral(n.DisabledReason) {
			return fmt.Errorf("%w: invalid node text or secret material", ErrInvalidInput)
		}
		if n.GroupID != "" {
			if err := validateStoreIdentifier(n.GroupID, "group_id"); err != nil {
				return err
			}
		}
		if n.Reference != nil {
			if err := validateStoreIdentifier(n.Reference.RefID, "ref_id"); err != nil {
				return err
			}
			if n.Reference.PinnedVersion != "" && !isStrictPinnedSkillSemVer(n.Reference.PinnedVersion) {
				return fmt.Errorf("%w: pinned_version must be strict SemVer", ErrInvalidInput)
			}
			if hasControlRune(n.Reference.OwnerProduct) || containsPotentialSecretLiteral(n.Reference.OwnerProduct) || looksLikeRawSecret(n.Reference.OwnerProduct) {
				return fmt.Errorf("%w: invalid reference owner_product", ErrInvalidInput)
			}
		}
		for _, a := range n.Annotations {
			if hasControlRune(a) || containsPotentialSecretLiteral(a) {
				return fmt.Errorf("%w: invalid node annotation", ErrInvalidInput)
			}
		}
	}
	for _, e := range rec.Edges {
		if err := validateStoreIdentifier(e.EdgeID, "edge_id"); err != nil {
			return err
		}
		if err := validateStoreIdentifier(e.FromNodeID, "from_node_id"); err != nil {
			return err
		}
		if err := validateStoreIdentifier(e.ToNodeID, "to_node_id"); err != nil {
			return err
		}
		if !e.Kind.IsValid() {
			return fmt.Errorf("%w: invalid edge kind", ErrInvalidInput)
		}
		if hasControlRune(e.ConditionLabel) || containsPotentialSecretLiteral(e.ConditionLabel) ||
			hasControlRune(e.Annotation) || containsPotentialSecretLiteral(e.Annotation) {
			return fmt.Errorf("%w: invalid edge text or secret material", ErrInvalidInput)
		}
	}
	for _, g := range rec.Groups {
		if err := validateStoreIdentifier(g.GroupID, "group_id"); err != nil {
			return err
		}
		if strings.TrimSpace(g.Label) == "" || hasControlRune(g.Label) || containsPotentialSecretLiteral(g.Label) ||
			hasControlRune(g.Description) || containsPotentialSecretLiteral(g.Description) {
			return fmt.Errorf("%w: invalid group text", ErrInvalidInput)
		}
		for _, mid := range g.NodeIDs {
			if err := validateStoreIdentifier(mid, "group_node_id"); err != nil {
				return err
			}
		}
	}
	for _, ann := range rec.Annotations {
		if err := validateStoreIdentifier(ann.AnnotationID, "annotation_id"); err != nil {
			return err
		}
		if strings.TrimSpace(ann.Text) == "" || hasControlRune(ann.Text) || containsPotentialSecretLiteral(ann.Text) || looksLikeRawSecret(ann.Text) {
			return fmt.Errorf("%w: invalid graph annotation text", ErrInvalidInput)
		}
		if hasControlRune(ann.TargetType) || containsPotentialSecretLiteral(ann.TargetType) || looksLikeRawSecret(ann.TargetType) ||
			hasControlRune(ann.Author) || containsPotentialSecretLiteral(ann.Author) || looksLikeRawSecret(ann.Author) {
			return fmt.Errorf("%w: invalid graph annotation metadata", ErrInvalidInput)
		}
		if ann.TargetRef != "" {
			if err := validateStoreIdentifier(ann.TargetRef, "annotation_target_ref"); err != nil {
				return err
			}
		}
	}
	return nil
}

// InMemoryWorkflowGraphStore is a thread-safe in-memory CAP-STD-020 store.
type InMemoryWorkflowGraphStore struct {
	mu       sync.RWMutex
	latest   map[workflowGraphKey]*WorkflowGraphRecord
	versions map[workflowGraphVersionKey]*WorkflowGraphRecord
}

// NewInMemoryWorkflowGraphStore creates an empty InMemoryWorkflowGraphStore.
func NewInMemoryWorkflowGraphStore() *InMemoryWorkflowGraphStore {
	return &InMemoryWorkflowGraphStore{
		latest:   make(map[workflowGraphKey]*WorkflowGraphRecord),
		versions: make(map[workflowGraphVersionKey]*WorkflowGraphRecord),
	}
}

func (s *InMemoryWorkflowGraphStore) Create(ctx context.Context, rec *WorkflowGraphRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateWorkflowGraphRecordForStore(rec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := workflowGraphKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID}
	if _, exists := s.latest[k]; exists {
		return ErrAssetAlreadyExists
	}
	vk := workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
	if _, exists := s.versions[vk]; exists {
		return ErrAssetAlreadyExists
	}
	cp := rec.Clone()
	s.latest[k] = cp
	s.versions[vk] = cp.Clone()
	return nil
}

func (s *InMemoryWorkflowGraphStore) Get(ctx context.Context, tenantID, workflowID string) (*WorkflowGraphRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.latest[workflowGraphKey{tenantID: tenantID, workflowID: workflowID}]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return rec.Clone(), nil
}

func (s *InMemoryWorkflowGraphStore) GetByVersion(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowGraphRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil || !isStrictPinnedSkillSemVer(baseVersion) {
		return nil, ErrInvalidIdentifier
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.versions[workflowGraphVersionKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion}]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return rec.Clone(), nil
}

func (s *InMemoryWorkflowGraphStore) ListByTenant(ctx context.Context, tenantID string) ([]*WorkflowGraphRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if validateStoreIdentifier(tenantID, "tenant_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*WorkflowGraphRecord, 0)
	for k, rec := range s.latest {
		if k.tenantID == tenantID {
			out = append(out, rec.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkflowID < out[j].WorkflowID })
	return out, nil
}

func (s *InMemoryWorkflowGraphStore) ListVersions(ctx context.Context, tenantID, workflowID string) ([]*WorkflowGraphRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*WorkflowGraphRecord, 0)
	for vk, rec := range s.versions {
		if vk.tenantID == tenantID && vk.workflowID == workflowID {
			out = append(out, rec.Clone())
		}
	}
	if len(out) == 0 {
		return nil, ErrAssetNotFound
	}
	sort.Slice(out, func(i, j int) bool { return compareStrictSemVer(out[i].BaseVersion, out[j].BaseVersion) < 0 })
	return out, nil
}

func (s *InMemoryWorkflowGraphStore) Update(ctx context.Context, rec *WorkflowGraphRecord, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateWorkflowGraphRecordForStore(rec); err != nil {
		return err
	}
	if expectedRevision == 0 {
		return ErrConcurrencyConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := workflowGraphKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID}
	existing, ok := s.latest[k]
	if !ok {
		return ErrAssetNotFound
	}
	if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded {
		return ErrImmutableAssetMutation
	}
	if existing.BaseVersion != rec.BaseVersion {
		return ErrImmutableAssetMutation
	}
	if existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	cp := rec.Clone()
	cp.Revision = expectedRevision + 1
	s.latest[k] = cp
	s.versions[workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}] = cp.Clone()
	return nil
}

func (s *InMemoryWorkflowGraphStore) Supersede(ctx context.Context, superseded *WorkflowGraphRecord, nextDraft *WorkflowGraphRecord, expectedRevision uint64) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateWorkflowGraphRecordForStore(superseded); err != nil {
		return err
	}
	if err := validateWorkflowGraphRecordForStore(nextDraft); err != nil {
		return err
	}
	if expectedRevision == 0 || superseded.TenantID != nextDraft.TenantID || superseded.WorkflowID != nextDraft.WorkflowID {
		return ErrInvalidInput
	}
	if compareStrictSemVer(nextDraft.BaseVersion, superseded.BaseVersion) <= 0 {
		return fmt.Errorf("%w: new_base_version must be strictly higher than current base_version", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := workflowGraphKey{tenantID: superseded.TenantID, workflowID: superseded.WorkflowID}
	existing, ok := s.latest[k]
	if !ok {
		return ErrAssetNotFound
	}
	if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded || existing.BaseVersion != superseded.BaseVersion {
		return ErrImmutableAssetMutation
	}
	if existing.Revision != expectedRevision {
		return ErrConcurrencyConflict
	}
	nextVK := workflowGraphVersionKey{tenantID: nextDraft.TenantID, workflowID: nextDraft.WorkflowID, baseVersion: nextDraft.BaseVersion}
	if _, dup := s.versions[nextVK]; dup {
		return ErrAssetAlreadyExists
	}
	supCopy := superseded.Clone()
	supCopy.LifecycleState = LifecycleStateSuperseded
	supCopy.GraphState = WorkflowGraphStateSuperseded
	supCopy.SupersededByVersion = nextDraft.BaseVersion
	supCopy.Revision = expectedRevision + 1

	newCopy := nextDraft.Clone()
	newCopy.LifecycleState = LifecycleStateDraft
	newCopy.SupersedesVersion = superseded.BaseVersion
	newCopy.Revision = 1

	s.versions[workflowGraphVersionKey{tenantID: supCopy.TenantID, workflowID: supCopy.WorkflowID, baseVersion: supCopy.BaseVersion}] = supCopy
	s.versions[nextVK] = newCopy.Clone()
	s.latest[k] = newCopy
	return nil
}

// FileWorkflowGraphStore is a multi-instance atomic durable CAP-STD-020 store (`studio/workflow-graphs.json`).
type FileWorkflowGraphStore struct {
	mu           sync.Mutex
	path         string
	maxSnapBytes int
	loaded       bool
	lastDigest   [32]byte
	hasDigest    bool
	latest       map[workflowGraphKey]*WorkflowGraphRecord
	versions     map[workflowGraphVersionKey]*WorkflowGraphRecord
}

// NewFileWorkflowGraphStore opens or initializes a durable FileWorkflowGraphStore.
func NewFileWorkflowGraphStore(path string) (*FileWorkflowGraphStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidInput
	}
	s := &FileWorkflowGraphStore{
		path:         path,
		maxSnapBytes: maxStudioSnapshotBytes,
		latest:       make(map[workflowGraphKey]*WorkflowGraphRecord),
		versions:     make(map[workflowGraphVersionKey]*WorkflowGraphRecord),
	}
	if err := s.withLockedReload(context.Background(), func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileWorkflowGraphStore) snapshotLimit() int {
	if s.maxSnapBytes > 0 {
		return s.maxSnapBytes
	}
	return maxStudioSnapshotBytes
}

func (s *FileWorkflowGraphStore) reloadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.latest = make(map[workflowGraphKey]*WorkflowGraphRecord)
		s.versions = make(map[workflowGraphVersionKey]*WorkflowGraphRecord)
		s.loaded = true
		s.hasDigest = false
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: empty workflow-graphs snapshot", ErrStudioCorruptSnapshot)
	}
	digest := sha256.Sum256(data)
	if s.loaded && s.hasDigest && digest == s.lastDigest {
		return nil
	}
	var snap durableWorkflowGraphSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported workflow-graphs schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	nextLatest := make(map[workflowGraphKey]*WorkflowGraphRecord, len(snap.Graphs))
	nextVersions := make(map[workflowGraphVersionKey]*WorkflowGraphRecord, len(snap.Versions))
	for _, rec := range snap.Versions {
		if err := validateWorkflowGraphRecordForStore(rec); err != nil {
			return fmt.Errorf("%w: invalid workflow graph version record: %v", ErrStudioCorruptSnapshot, err)
		}
		vk := workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
		if _, dup := nextVersions[vk]; dup {
			return fmt.Errorf("%w: duplicate workflow graph version %s@%s", ErrStudioCorruptSnapshot, rec.WorkflowID, rec.BaseVersion)
		}
		nextVersions[vk] = rec.Clone()
	}
	for _, rec := range snap.Graphs {
		if err := validateWorkflowGraphRecordForStore(rec); err != nil {
			return fmt.Errorf("%w: invalid latest workflow graph record: %v", ErrStudioCorruptSnapshot, err)
		}
		k := workflowGraphKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID}
		if _, dup := nextLatest[k]; dup {
			return fmt.Errorf("%w: duplicate latest workflow graph %s", ErrStudioCorruptSnapshot, rec.WorkflowID)
		}
		cp := rec.Clone()
		nextLatest[k] = cp
		vk := workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
		if _, ok := nextVersions[vk]; !ok {
			nextVersions[vk] = cp.Clone()
		}
	}
	s.latest = nextLatest
	s.versions = nextVersions
	s.loaded = true
	s.lastDigest = digest
	s.hasDigest = true
	return nil
}

func (s *FileWorkflowGraphStore) persistLocked(latest map[workflowGraphKey]*WorkflowGraphRecord, versions map[workflowGraphVersionKey]*WorkflowGraphRecord) error {
	graphs := make([]*WorkflowGraphRecord, 0, len(latest))
	for _, rec := range latest {
		graphs = append(graphs, rec.Clone())
	}
	sort.Slice(graphs, func(i, j int) bool {
		if graphs[i].TenantID != graphs[j].TenantID {
			return graphs[i].TenantID < graphs[j].TenantID
		}
		return graphs[i].WorkflowID < graphs[j].WorkflowID
	})
	vers := make([]*WorkflowGraphRecord, 0, len(versions))
	for _, rec := range versions {
		vers = append(vers, rec.Clone())
	}
	sort.Slice(vers, func(i, j int) bool {
		if vers[i].TenantID != vers[j].TenantID {
			return vers[i].TenantID < vers[j].TenantID
		}
		if vers[i].WorkflowID != vers[j].WorkflowID {
			return vers[i].WorkflowID < vers[j].WorkflowID
		}
		return compareStrictSemVer(vers[i].BaseVersion, vers[j].BaseVersion) < 0
	})
	payload, err := json.MarshalIndent(durableWorkflowGraphSnapshot{
		SchemaVersion: 1,
		Graphs:        graphs,
		Versions:      vers,
	}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if err := writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit()); err != nil {
		return err
	}
	s.latest = latest
	s.versions = versions
	s.loaded = true
	s.lastDigest = sha256.Sum256(payload)
	s.hasDigest = true
	return nil
}

func (s *FileWorkflowGraphStore) cloneMapsLocked() (map[workflowGraphKey]*WorkflowGraphRecord, map[workflowGraphVersionKey]*WorkflowGraphRecord) {
	nl := make(map[workflowGraphKey]*WorkflowGraphRecord, len(s.latest))
	for k, v := range s.latest {
		nl[k] = v.Clone()
	}
	nv := make(map[workflowGraphVersionKey]*WorkflowGraphRecord, len(s.versions))
	for k, v := range s.versions {
		nv[k] = v.Clone()
	}
	return nl, nv
}

func (s *FileWorkflowGraphStore) withLockedReload(ctx context.Context, fn func() error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(); err != nil {
		return err
	}
	return fn()
}

func (s *FileWorkflowGraphStore) Create(ctx context.Context, rec *WorkflowGraphRecord) error {
	if err := validateWorkflowGraphRecordForStore(rec); err != nil {
		return err
	}
	return s.withLockedReload(ctx, func() error {
		k := workflowGraphKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID}
		if _, exists := s.latest[k]; exists {
			return ErrAssetAlreadyExists
		}
		vk := workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}
		if _, exists := s.versions[vk]; exists {
			return ErrAssetAlreadyExists
		}
		nl, nv := s.cloneMapsLocked()
		cp := rec.Clone()
		nl[k] = cp
		nv[vk] = cp.Clone()
		return s.persistLocked(nl, nv)
	})
}

func (s *FileWorkflowGraphStore) Get(ctx context.Context, tenantID, workflowID string) (*WorkflowGraphRecord, error) {
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	var out *WorkflowGraphRecord
	err := s.withLockedReload(ctx, func() error {
		rec, ok := s.latest[workflowGraphKey{tenantID: tenantID, workflowID: workflowID}]
		if !ok {
			return ErrAssetNotFound
		}
		out = rec.Clone()
		return nil
	})
	return out, err
}

func (s *FileWorkflowGraphStore) GetByVersion(ctx context.Context, tenantID, workflowID, baseVersion string) (*WorkflowGraphRecord, error) {
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil || !isStrictPinnedSkillSemVer(baseVersion) {
		return nil, ErrInvalidIdentifier
	}
	var out *WorkflowGraphRecord
	err := s.withLockedReload(ctx, func() error {
		rec, ok := s.versions[workflowGraphVersionKey{tenantID: tenantID, workflowID: workflowID, baseVersion: baseVersion}]
		if !ok {
			return ErrAssetNotFound
		}
		out = rec.Clone()
		return nil
	})
	return out, err
}

func (s *FileWorkflowGraphStore) ListByTenant(ctx context.Context, tenantID string) ([]*WorkflowGraphRecord, error) {
	if validateStoreIdentifier(tenantID, "tenant_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	var out []*WorkflowGraphRecord
	err := s.withLockedReload(ctx, func() error {
		out = make([]*WorkflowGraphRecord, 0)
		for k, rec := range s.latest {
			if k.tenantID == tenantID {
				out = append(out, rec.Clone())
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].WorkflowID < out[j].WorkflowID })
		return nil
	})
	return out, err
}

func (s *FileWorkflowGraphStore) ListVersions(ctx context.Context, tenantID, workflowID string) ([]*WorkflowGraphRecord, error) {
	if validateStoreIdentifier(tenantID, "tenant_id") != nil || validateStoreIdentifier(workflowID, "workflow_id") != nil {
		return nil, ErrInvalidIdentifier
	}
	var out []*WorkflowGraphRecord
	err := s.withLockedReload(ctx, func() error {
		out = make([]*WorkflowGraphRecord, 0)
		for vk, rec := range s.versions {
			if vk.tenantID == tenantID && vk.workflowID == workflowID {
				out = append(out, rec.Clone())
			}
		}
		if len(out) == 0 {
			return ErrAssetNotFound
		}
		sort.Slice(out, func(i, j int) bool { return compareStrictSemVer(out[i].BaseVersion, out[j].BaseVersion) < 0 })
		return nil
	})
	return out, err
}

func (s *FileWorkflowGraphStore) Update(ctx context.Context, rec *WorkflowGraphRecord, expectedRevision uint64) error {
	if err := validateWorkflowGraphRecordForStore(rec); err != nil {
		return err
	}
	if expectedRevision == 0 {
		return ErrConcurrencyConflict
	}
	return s.withLockedReload(ctx, func() error {
		k := workflowGraphKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID}
		existing, ok := s.latest[k]
		if !ok {
			return ErrAssetNotFound
		}
		if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded {
			return ErrImmutableAssetMutation
		}
		if existing.BaseVersion != rec.BaseVersion {
			return ErrImmutableAssetMutation
		}
		if existing.Revision != expectedRevision {
			return ErrConcurrencyConflict
		}
		nl, nv := s.cloneMapsLocked()
		cp := rec.Clone()
		cp.Revision = expectedRevision + 1
		nl[k] = cp
		nv[workflowGraphVersionKey{tenantID: rec.TenantID, workflowID: rec.WorkflowID, baseVersion: rec.BaseVersion}] = cp.Clone()
		return s.persistLocked(nl, nv)
	})
}

func (s *FileWorkflowGraphStore) Supersede(ctx context.Context, superseded *WorkflowGraphRecord, nextDraft *WorkflowGraphRecord, expectedRevision uint64) error {
	if err := validateWorkflowGraphRecordForStore(superseded); err != nil {
		return err
	}
	if err := validateWorkflowGraphRecordForStore(nextDraft); err != nil {
		return err
	}
	if expectedRevision == 0 || superseded.TenantID != nextDraft.TenantID || superseded.WorkflowID != nextDraft.WorkflowID {
		return ErrInvalidInput
	}
	if compareStrictSemVer(nextDraft.BaseVersion, superseded.BaseVersion) <= 0 {
		return fmt.Errorf("%w: new_base_version must be strictly higher than current base_version", ErrInvalidInput)
	}
	return s.withLockedReload(ctx, func() error {
		k := workflowGraphKey{tenantID: superseded.TenantID, workflowID: superseded.WorkflowID}
		existing, ok := s.latest[k]
		if !ok {
			return ErrAssetNotFound
		}
		if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded || existing.BaseVersion != superseded.BaseVersion {
			return ErrImmutableAssetMutation
		}
		if existing.Revision != expectedRevision {
			return ErrConcurrencyConflict
		}
		nextVK := workflowGraphVersionKey{tenantID: nextDraft.TenantID, workflowID: nextDraft.WorkflowID, baseVersion: nextDraft.BaseVersion}
		if _, dup := s.versions[nextVK]; dup {
			return ErrAssetAlreadyExists
		}
		nl, nv := s.cloneMapsLocked()
		supCopy := superseded.Clone()
		supCopy.LifecycleState = LifecycleStateSuperseded
		supCopy.GraphState = WorkflowGraphStateSuperseded
		supCopy.SupersededByVersion = nextDraft.BaseVersion
		supCopy.Revision = expectedRevision + 1

		newCopy := nextDraft.Clone()
		newCopy.LifecycleState = LifecycleStateDraft
		newCopy.SupersedesVersion = superseded.BaseVersion
		newCopy.Revision = 1

		nv[workflowGraphVersionKey{tenantID: supCopy.TenantID, workflowID: supCopy.WorkflowID, baseVersion: supCopy.BaseVersion}] = supCopy
		nv[nextVK] = newCopy.Clone()
		nl[k] = newCopy
		return s.persistLocked(nl, nv)
	})
}

// -------------------------------------------------------------------------
// CAP-STD-020 WorkflowGraphService
// -------------------------------------------------------------------------

const maxInMemoryWorkflowGraphAudit = 2048

type workflowGraphMetricKey struct {
	tenantID string
	envID    string
}

// WorkflowGraphService implements CAP-STD-020 (Workflow Steps, Nodes and Dependency Graph).
type WorkflowGraphService struct {
	store          WorkflowGraphStore
	toolStore      ToolStore
	skillStore     SkillStore
	catalogStore   Store
	toolCallStore  ToolCallStore
	subworkflowSvc *SubworkflowCompositionService
	returnResolver SkillReturnAuthorizerResolver
	now            func() time.Time
	seq            uint64

	mu          sync.RWMutex
	supersedeMu sync.Mutex
	audit       []WorkflowGraphAuditRecord
	metrics     map[workflowGraphMetricKey]*WorkflowGraphMetrics
}

// NewWorkflowGraphService creates a CAP-STD-020 WorkflowGraphService.
func NewWorkflowGraphService(store WorkflowGraphStore, toolStore ToolStore, skillStore SkillStore) *WorkflowGraphService {
	if store == nil {
		store = NewInMemoryWorkflowGraphStore()
	}
	return &WorkflowGraphService{
		store:      store,
		toolStore:  toolStore,
		skillStore: skillStore,
		now:        func() time.Time { return time.Now().UTC() },
		metrics:    make(map[workflowGraphMetricKey]*WorkflowGraphMetrics),
	}
}

func (s *WorkflowGraphService) WithCatalogStore(st Store) *WorkflowGraphService {
	if s != nil {
		s.catalogStore = st
	}
	return s
}

func (s *WorkflowGraphService) WithToolCallStore(st ToolCallStore) *WorkflowGraphService {
	if s != nil {
		s.toolCallStore = st
	}
	return s
}

func (s *WorkflowGraphService) WithSubworkflowCompositionService(sw *SubworkflowCompositionService) *WorkflowGraphService {
	if s != nil {
		s.subworkflowSvc = sw
		if sw != nil {
			sw.WithLiveStructuralGraphEvalFunc(func(ctx context.Context, auth AuthContext, rec *WorkflowGraphRecord, corrID string) (WorkflowGraphState, bool) {
				asm := s.evaluateGraphInternal(ctx, auth, rec, corrID, false)
				return asm.GraphState, asm.ReadinessBlocked
			})
		}
	}
	return s
}

func (s *WorkflowGraphService) WithConsumerReturnAuthorizerResolver(fn SkillReturnAuthorizerResolver) *WorkflowGraphService {
	if s != nil {
		s.returnResolver = fn
	}
	return s
}

func (s *WorkflowGraphService) WithClock(fn func() time.Time) *WorkflowGraphService {
	if s != nil && fn != nil {
		s.now = fn
	}
	return s
}

// Store returns the underlying WorkflowGraphStore for return-route re-authorization.
func (s *WorkflowGraphService) Store() WorkflowGraphStore {
	if s == nil {
		return nil
	}
	return s.store
}

func (s *WorkflowGraphService) nowUTC() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *WorkflowGraphService) nextID(prefix string) string {
	if s == nil {
		return GenerateCorrelationID()
	}
	return generateStudioUniqueID(prefix, &s.seq)
}

func (s *WorkflowGraphService) resolveCorr(raw string) (string, *ErrorEnvelope) {
	if strings.TrimSpace(raw) == "" {
		return s.nextID("corr-wf"), nil
	}
	if hasControlRune(raw) || containsPotentialSecretLiteral(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "correlation_id contains forbidden control runes or secret material", s.nextID("corr-wf"), http.StatusBadRequest, false)
	}
	tr := strings.TrimSpace(raw)
	if err := validateStoreIdentifier(tr, "correlation_id"); err != nil {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", s.nextID("corr-wf"), http.StatusBadRequest, false)
	}
	return tr, nil
}

// Permanent nil-safe REQ-PROD-006 5-verb execution blocks.
func (s *WorkflowGraphService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("invoke", GenerateCorrelationID())
}
func (s *WorkflowGraphService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("execute", GenerateCorrelationID())
}
func (s *WorkflowGraphService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("run", GenerateCorrelationID())
}
func (s *WorkflowGraphService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("call", GenerateCorrelationID())
}
func (s *WorkflowGraphService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewExecutionBlockedError("trigger", GenerateCorrelationID())
}

func (s *WorkflowGraphService) metricBucketLocked(tenantID, envID string) *WorkflowGraphMetrics {
	k := workflowGraphMetricKey{tenantID: strings.TrimSpace(tenantID), envID: strings.TrimSpace(envID)}
	b := s.metrics[k]
	if b == nil {
		b = &WorkflowGraphMetrics{}
		s.metrics[k] = b
	}
	return b
}

func (s *WorkflowGraphService) recordValidationMetrics(tenantID, envID string, assessment *WorkflowGraphValidationAssessment) {
	if s == nil || assessment == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.metricBucketLocked(tenantID, envID)
	b.TotalValidations++
	b.LastValidationDurationMs = assessment.ValidationDurationMs
	if len(assessment.Cycles) > 0 || len(assessment.CycleNodeIDs) > 0 {
		b.InvalidCycleCount++
	}
	b.UnreachableCandidateCount += len(assessment.UnreachableNodeIDs)
	b.OrphanRefCount += len(assessment.OrphanNodeIDs) + len(assessment.MissingEndpointEdgeIDs)
}

func (s *WorkflowGraphService) recordChangeMetrics(tenantID, envID string, provenanceComplete bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.metricBucketLocked(tenantID, envID)
	b.GraphChangeCount++
	if provenanceComplete {
		b.ProvenanceCompleteCount++
	}
	if b.GraphChangeCount > 0 {
		b.ProvenanceCompletenessRatio = float64(b.ProvenanceCompleteCount) / float64(b.GraphChangeCount)
	}
}

func (s *WorkflowGraphService) appendAudit(rec WorkflowGraphAuditRecord) {
	if s == nil {
		return
	}
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	rec.CorrelationID = sanitizeAuditCorrelationID(rec.CorrelationID)
	if rec.Reason != "" {
		rec.Reason = scrubAuditText(rec.Reason)
	}
	if rec.ReturnOrigin != "" && !isSyntacticallySafeStudioReturnPath(rec.ReturnOrigin) {
		rec.ReturnOrigin = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audit) >= maxInMemoryWorkflowGraphAudit {
		s.audit = append([]WorkflowGraphAuditRecord(nil), s.audit[1:]...)
	}
	s.audit = append(s.audit, rec)
}

func (s *WorkflowGraphService) buildAuditForGraph(
	action string,
	auth AuthContext,
	envID string,
	g *WorkflowGraphRecord,
	delta WorkflowGraphEdgeDelta,
	reason, retOrigin, corrID string,
) WorkflowGraphAuditRecord {
	nodeRefs := make([]string, 0, len(g.Nodes))
	nodeTypes := make([]string, 0, len(g.Nodes))
	refAssets := make([]string, 0)
	for _, n := range g.Nodes {
		nodeRefs = append(nodeRefs, n.NodeID)
		nodeTypes = append(nodeTypes, string(n.Kind))
		if n.Reference != nil && n.Reference.RefID != "" {
			ref := string(n.Reference.Kind) + ":" + n.Reference.RefID
			if n.Reference.PinnedVersion != "" {
				ref += "@" + n.Reference.PinnedVersion
			}
			refAssets = append(refAssets, ref)
		}
	}
	sort.Strings(nodeRefs)
	sort.Strings(refAssets)
	effEnv := strings.TrimSpace(envID)
	if effEnv == "" {
		effEnv = strings.TrimSpace(g.EnvironmentID)
	}
	return WorkflowGraphAuditRecord{
		EventID:          s.nextID("aud-wf"),
		Action:           action,
		TenantID:         g.TenantID,
		EnvironmentID:    effEnv,
		WorkflowID:       g.WorkflowID,
		BaseVersion:      g.BaseVersion,
		ActorPrincipalID: auth.PrincipalID,
		NodeRefs:         nodeRefs,
		NodeTypes:        nodeTypes,
		ReferencedAssets: refAssets,
		EdgeDelta:        delta,
		ValidationState:  g.GraphState,
		GraphHash:        g.GraphHash,
		Reason:           reason,
		ReturnOrigin:     retOrigin,
		CorrelationID:    corrID,
		Timestamp:        s.nowUTC(),
	}
}

func computeWorkflowGraphHash(nodes []WorkflowStepNode, edges []WorkflowDependencyEdge, groups []WorkflowNodeGroup) string {
	sn := make([]WorkflowStepNode, len(nodes))
	for i, n := range nodes {
		sn[i] = n.Clone()
	}
	sort.Slice(sn, func(i, j int) bool { return sn[i].NodeID < sn[j].NodeID })
	se := make([]WorkflowDependencyEdge, len(edges))
	copy(se, edges)
	sort.Slice(se, func(i, j int) bool { return se[i].EdgeID < se[j].EdgeID })
	sg := make([]WorkflowNodeGroup, len(groups))
	for i, g := range groups {
		sg[i] = g.Clone()
		sort.Strings(sg[i].NodeIDs)
	}
	sort.Slice(sg, func(i, j int) bool { return sg[i].GroupID < sg[j].GroupID })
	b, _ := json.Marshal(struct {
		N []WorkflowStepNode       `json:"n"`
		E []WorkflowDependencyEdge `json:"e"`
		G []WorkflowNodeGroup      `json:"g"`
	}{N: sn, E: se, G: sg})
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func computeEdgeDelta(before, after []WorkflowDependencyEdge) WorkflowGraphEdgeDelta {
	bm := make(map[string]WorkflowDependencyEdge, len(before))
	for _, e := range before {
		bm[e.EdgeID] = e
	}
	am := make(map[string]WorkflowDependencyEdge, len(after))
	for _, e := range after {
		am[e.EdgeID] = e
	}
	var d WorkflowGraphEdgeDelta
	for id, ae := range am {
		be, ok := bm[id]
		if !ok {
			d.AddedEdges = append(d.AddedEdges, id)
		} else if be != ae {
			d.UpdatedEdges = append(d.UpdatedEdges, id)
		}
	}
	for id := range bm {
		if _, ok := am[id]; !ok {
			d.RemovedEdges = append(d.RemovedEdges, id)
		}
	}
	sort.Strings(d.AddedEdges)
	sort.Strings(d.RemovedEdges)
	sort.Strings(d.UpdatedEdges)
	return d
}

func (s *WorkflowGraphService) authorizeReturnOrigin(ctx context.Context, auth AuthContext, envID, rawReturn, corrID string) (string, *ErrorEnvelope) {
	ret := strings.TrimSpace(rawReturn)
	if ret == "" {
		return "", nil
	}
	if !isSyntacticallySafeStudioReturnPath(ret) || hasControlRune(ret) || containsPotentialSecretLiteral(ret) {
		return "", NewError(ErrorCodeInvalidInput, "invalid return_origin", corrID, http.StatusBadRequest, false)
	}
	stdAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).
		WithSkillStore(s.skillStore).
		WithWorkflowGraphStore(s.store)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.returnResolver != nil {
		fAuth, fReg := s.returnResolver(ctx, auth, envID)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	retAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  stdAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	env := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        "Studio",
		DestinationProduct:   "Studio",
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: auth.TenantID,
		EnvironmentRef:       envID,
		EnvironmentTenantRef: auth.TenantID,
		ReturnOrigin:         ret,
	}, stdAuth, retAuth, reg)
	if env.Error != "" {
		return "", NewError(ErrorCodeInvalidInput, "invalid return_origin", corrID, http.StatusBadRequest, false)
	}
	if !env.ProtectedRefsVisible || env.State != contextenvelope.StateContextValid || env.ReturnOrigin != ret {
		return "", NewError(ErrorCodePermissionDenied, "return_origin is not authorized for caller", corrID, http.StatusForbidden, false)
	}
	return env.ReturnOrigin, nil
}

func sanitizeAndValidateNodeInput(raw WorkflowStepNode, corrID string) (WorkflowStepNode, *ErrorEnvelope) {
	n := raw.Clone()
	n.NodeID = strings.TrimSpace(n.NodeID)
	n.Label = strings.TrimSpace(n.Label)
	n.Description = strings.TrimSpace(n.Description)
	n.DisabledReason = strings.TrimSpace(n.DisabledReason)
	n.GroupID = strings.TrimSpace(n.GroupID)
	if err := validateStoreIdentifier(n.NodeID, "node_id"); err != nil {
		return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "invalid node_id", corrID, http.StatusBadRequest, false)
	}
	if !n.Kind.IsValid() {
		return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid node kind %q", n.Kind), corrID, http.StatusBadRequest, false)
	}
	if n.Label == "" || hasControlRune(n.Label) || containsPotentialSecretLiteral(n.Label) || looksLikeRawSecret(n.Label) {
		return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "node label is required and must not contain control runes or secrets", corrID, http.StatusBadRequest, false)
	}
	if hasControlRune(n.Description) || containsPotentialSecretLiteral(n.Description) || looksLikeRawSecret(n.Description) ||
		hasControlRune(n.DisabledReason) || containsPotentialSecretLiteral(n.DisabledReason) || looksLikeRawSecret(n.DisabledReason) {
		return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "node description or disabled_reason contains forbidden control runes or raw secrets", corrID, http.StatusBadRequest, false)
	}
	if n.GroupID != "" {
		if err := validateStoreIdentifier(n.GroupID, "group_id"); err != nil {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "invalid group_id", corrID, http.StatusBadRequest, false)
		}
	}
	if n.OrderHint < 0 || n.OrderHint > 100000 {
		return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "order_hint must be within 0..100000", corrID, http.StatusBadRequest, false)
	}
	for i, ann := range n.Annotations {
		tr := strings.TrimSpace(ann)
		if hasControlRune(tr) || containsPotentialSecretLiteral(tr) || looksLikeRawSecret(tr) {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "node annotation contains forbidden control runes or secrets", corrID, http.StatusBadRequest, false)
		}
		n.Annotations[i] = tr
	}
	if n.Reference != nil {
		if n.Reference.Kind == "" {
			n.Reference.Kind = n.Kind
		}
		if n.Reference.Kind != n.Kind {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "node reference kind must match node kind", corrID, http.StatusBadRequest, false)
		}
		n.Reference.RefID = strings.TrimSpace(n.Reference.RefID)
		n.Reference.PinnedVersion = strings.TrimSpace(n.Reference.PinnedVersion)
		if err := validateStoreIdentifier(n.Reference.RefID, "ref_id"); err != nil {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "invalid node reference ref_id", corrID, http.StatusBadRequest, false)
		}
		if n.Reference.PinnedVersion != "" && !isStrictPinnedSkillSemVer(n.Reference.PinnedVersion) {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "node reference pinned_version must be strict SemVer", corrID, http.StatusBadRequest, false)
		}
		if strings.TrimSpace(n.Reference.OwnerProduct) == "" {
			n.Reference.OwnerProduct = "CMDR Studio"
		}
		if hasControlRune(n.Reference.OwnerProduct) || containsPotentialSecretLiteral(n.Reference.OwnerProduct) {
			return WorkflowStepNode{}, NewError(ErrorCodeInvalidInput, "invalid reference owner_product", corrID, http.StatusBadRequest, false)
		}
	}
	n.NodeIsStepDefinition = true
	n.BecomesReferencedAssetObject = false
	n.ToolInvokePermissionsInherited = false
	return n, nil
}

func sanitizeAndValidateEdgeInput(raw WorkflowDependencyEdge, corrID string) (WorkflowDependencyEdge, *ErrorEnvelope) {
	e := raw
	e.EdgeID = strings.TrimSpace(e.EdgeID)
	e.FromNodeID = strings.TrimSpace(e.FromNodeID)
	e.ToNodeID = strings.TrimSpace(e.ToNodeID)
	e.ConditionLabel = strings.TrimSpace(e.ConditionLabel)
	e.Annotation = strings.TrimSpace(e.Annotation)
	if err := validateStoreIdentifier(e.EdgeID, "edge_id"); err != nil {
		return WorkflowDependencyEdge{}, NewError(ErrorCodeInvalidInput, "invalid edge_id", corrID, http.StatusBadRequest, false)
	}
	if e.Kind == "" {
		if e.Required {
			e.Kind = WorkflowEdgeKindRequired
		} else {
			e.Kind = WorkflowEdgeKindOptional
		}
	}
	if !e.Kind.IsValid() {
		return WorkflowDependencyEdge{}, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid edge kind %q", e.Kind), corrID, http.StatusBadRequest, false)
	}
	e.Required = e.Kind == WorkflowEdgeKindRequired
	if err := validateStoreIdentifier(e.FromNodeID, "from_node_id"); err != nil {
		return WorkflowDependencyEdge{}, NewError(ErrorCodeInvalidInput, "invalid from_node_id", corrID, http.StatusBadRequest, false)
	}
	if err := validateStoreIdentifier(e.ToNodeID, "to_node_id"); err != nil {
		return WorkflowDependencyEdge{}, NewError(ErrorCodeInvalidInput, "invalid to_node_id", corrID, http.StatusBadRequest, false)
	}
	if hasControlRune(e.ConditionLabel) || containsPotentialSecretLiteral(e.ConditionLabel) || looksLikeRawSecret(e.ConditionLabel) ||
		hasControlRune(e.Annotation) || containsPotentialSecretLiteral(e.Annotation) || looksLikeRawSecret(e.Annotation) {
		return WorkflowDependencyEdge{}, NewError(ErrorCodeInvalidInput, "edge condition_label or annotation contains forbidden control runes or raw secrets", corrID, http.StatusBadRequest, false)
	}
	return e, nil
}

func sanitizeGraphElements(
	nodes []WorkflowStepNode,
	edges []WorkflowDependencyEdge,
	groups []WorkflowNodeGroup,
	anns []WorkflowGraphAnnotation,
	actor string,
	now time.Time,
	corrID string,
) ([]WorkflowStepNode, []WorkflowDependencyEdge, []WorkflowNodeGroup, []WorkflowGraphAnnotation, *ErrorEnvelope) {
	if len(nodes) > 256 || len(edges) > 1024 || len(groups) > 64 || len(anns) > 256 {
		return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "workflow graph exceeds bounded size limits", corrID, http.StatusBadRequest, false)
	}
	seenNodes := make(map[string]bool, len(nodes))
	cleanNodes := make([]WorkflowStepNode, 0, len(nodes))
	for _, raw := range nodes {
		n, errEnv := sanitizeAndValidateNodeInput(raw, corrID)
		if errEnv != nil {
			return nil, nil, nil, nil, errEnv
		}
		if seenNodes[n.NodeID] {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate node_id %q", n.NodeID), corrID, http.StatusBadRequest, false)
		}
		seenNodes[n.NodeID] = true
		cleanNodes = append(cleanNodes, n)
	}
	sort.Slice(cleanNodes, func(i, j int) bool {
		if cleanNodes[i].OrderHint != cleanNodes[j].OrderHint {
			return cleanNodes[i].OrderHint < cleanNodes[j].OrderHint
		}
		return cleanNodes[i].NodeID < cleanNodes[j].NodeID
	})

	seenEdges := make(map[string]bool, len(edges))
	cleanEdges := make([]WorkflowDependencyEdge, 0, len(edges))
	for _, raw := range edges {
		e, errEnv := sanitizeAndValidateEdgeInput(raw, corrID)
		if errEnv != nil {
			return nil, nil, nil, nil, errEnv
		}
		if seenEdges[e.EdgeID] {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate edge_id %q", e.EdgeID), corrID, http.StatusBadRequest, false)
		}
		seenEdges[e.EdgeID] = true
		cleanEdges = append(cleanEdges, e)
	}
	sort.Slice(cleanEdges, func(i, j int) bool { return cleanEdges[i].EdgeID < cleanEdges[j].EdgeID })

	seenGroups := make(map[string]bool, len(groups))
	cleanGroups := make([]WorkflowNodeGroup, 0, len(groups))
	for _, raw := range groups {
		g := raw.Clone()
		g.GroupID = strings.TrimSpace(g.GroupID)
		g.Label = strings.TrimSpace(g.Label)
		g.Description = strings.TrimSpace(g.Description)
		if err := validateStoreIdentifier(g.GroupID, "group_id"); err != nil {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "invalid group_id", corrID, http.StatusBadRequest, false)
		}
		if seenGroups[g.GroupID] {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate group_id %q", g.GroupID), corrID, http.StatusBadRequest, false)
		}
		if g.Label == "" || hasControlRune(g.Label) || containsPotentialSecretLiteral(g.Label) || looksLikeRawSecret(g.Label) ||
			hasControlRune(g.Description) || containsPotentialSecretLiteral(g.Description) || looksLikeRawSecret(g.Description) {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "invalid group label or description", corrID, http.StatusBadRequest, false)
		}
		seenGroups[g.GroupID] = true
		cleanMember := make([]string, 0, len(g.NodeIDs))
		for _, mid := range g.NodeIDs {
			tr := strings.TrimSpace(mid)
			if tr != "" {
				if err := validateStoreIdentifier(tr, "node_id"); err != nil {
					return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "invalid group member node_id", corrID, http.StatusBadRequest, false)
				}
				cleanMember = append(cleanMember, tr)
			}
		}
		sort.Strings(cleanMember)
		g.NodeIDs = cleanMember
		cleanGroups = append(cleanGroups, g)
	}
	sort.Slice(cleanGroups, func(i, j int) bool { return cleanGroups[i].GroupID < cleanGroups[j].GroupID })

	seenAnns := make(map[string]bool, len(anns))
	cleanAnns := make([]WorkflowGraphAnnotation, 0, len(anns))
	for i, raw := range anns {
		a := raw
		a.AnnotationID = strings.TrimSpace(a.AnnotationID)
		if a.AnnotationID == "" {
			a.AnnotationID = "ann-" + strconv.Itoa(i+1)
		}
		if err := validateStoreIdentifier(a.AnnotationID, "annotation_id"); err != nil {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "invalid annotation_id", corrID, http.StatusBadRequest, false)
		}
		if seenAnns[a.AnnotationID] {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate annotation_id %q", a.AnnotationID), corrID, http.StatusBadRequest, false)
		}
		seenAnns[a.AnnotationID] = true
		a.TargetType = strings.ToLower(strings.TrimSpace(a.TargetType))
		switch a.TargetType {
		case "graph", "node", "edge", "group":
		default:
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "annotation target_type must be graph, node, edge, or group", corrID, http.StatusBadRequest, false)
		}
		a.TargetRef = strings.TrimSpace(a.TargetRef)
		if a.TargetType != "graph" && validateStoreIdentifier(a.TargetRef, "target_ref") != nil {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "invalid annotation target_ref", corrID, http.StatusBadRequest, false)
		}
		a.Text = strings.TrimSpace(a.Text)
		if a.Text == "" || hasControlRune(a.Text) || containsPotentialSecretLiteral(a.Text) || looksLikeRawSecret(a.Text) {
			return nil, nil, nil, nil, NewError(ErrorCodeInvalidInput, "annotation text is required and must not contain control runes or secrets", corrID, http.StatusBadRequest, false)
		}
		if strings.TrimSpace(a.Author) == "" {
			a.Author = sanitizeAuditActor(actor)
		}
		if a.CreatedAt.IsZero() {
			a.CreatedAt = now
		}
		cleanAnns = append(cleanAnns, a)
	}
	return cleanNodes, cleanEdges, cleanGroups, cleanAnns, nil
}

// -------------------------------------------------------------------------
// Deterministic Static Graph Validation Engine (AI-Off, Tarjan SCC + Kahn + BFS)
// -------------------------------------------------------------------------

func (s *WorkflowGraphService) evaluateGraphStatic(
	ctx context.Context,
	auth AuthContext,
	rec *WorkflowGraphRecord,
	corrID string,
) *WorkflowGraphValidationAssessment {
	return s.evaluateGraphInternal(ctx, auth, rec, corrID, true)
}

func (s *WorkflowGraphService) evaluateGraphInternal(
	ctx context.Context,
	auth AuthContext,
	rec *WorkflowGraphRecord,
	corrID string,
	includeSubworkflowComposition bool,
) *WorkflowGraphValidationAssessment {
	started := time.Now()
	now := s.nowUTC()
	out := &WorkflowGraphValidationAssessment{
		AssessmentID:                   s.nextID("val-wf"),
		WorkflowID:                     rec.WorkflowID,
		BaseVersion:                    rec.BaseVersion,
		TenantID:                       rec.TenantID,
		EnvironmentID:                  rec.EnvironmentID,
		GraphHash:                      rec.GraphHash,
		StartNodeIDs:                   []string{},
		TerminalNodeIDs:                []string{},
		TopologicalOrder:               []string{},
		DeterministicEvaluated:         true,
		AIRequired:                     false,
		AIUsed:                         false,
		CorePathFunctionalWithAIOff:    true,
		NodesRemainStepDefinitions:     true,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		CorrelationID:                  corrID,
		AssessedAt:                     now,
	}

	addIssue := func(field, code, sev, msg string) {
		out.Issues = append(out.Issues, ValidationIssue{
			Field:    field,
			Code:     code,
			Severity: ValidationSeverity(sev),
			Message:  msg,
		})
	}

	if len(rec.Nodes) == 0 && len(rec.Edges) == 0 {
		if rec.LifecycleState == LifecycleStateSuperseded || rec.GraphState == WorkflowGraphStateSuperseded {
			out.GraphState = WorkflowGraphStateSuperseded
			out.UIState = "stale"
			out.ReadinessBlocked = true
			out.BlockReasons = []string{"Workflow graph version is superseded and read-only."}
		} else {
			out.GraphState = WorkflowGraphStateEmpty
			out.UIState = "empty"
			out.ReadinessBlocked = true
			out.BlockReasons = []string{"Workflow graph is empty (no step nodes defined)."}
		}
		out.ValidationDurationMs = time.Since(started).Milliseconds()
		return out
	}

	nodeByID := make(map[string]WorkflowStepNode, len(rec.Nodes))
	sortedNodeIDs := make([]string, 0, len(rec.Nodes))
	for _, n := range rec.Nodes {
		nodeByID[n.NodeID] = n
		sortedNodeIDs = append(sortedNodeIDs, n.NodeID)
	}
	sort.Strings(sortedNodeIDs)

	hasIncomplete := false
	hasSelfSubworkflowCycle := false

	// 1. Validate group memberships & referenced asset boundaries (existence-oracle safe!).
	groupIDs := make(map[string]bool, len(rec.Groups))
	for _, g := range rec.Groups {
		groupIDs[g.GroupID] = true
		for _, mid := range g.NodeIDs {
			if _, ok := nodeByID[mid]; !ok {
				hasIncomplete = true
				addIssue("groups."+g.GroupID, "missing-group-member", "error", fmt.Sprintf("Group %q references missing node %q", g.GroupID, mid))
			}
		}
	}

	flaggedSubwfNodes := make(map[string]bool)
	for _, nid := range sortedNodeIDs {
		n := nodeByID[nid]
		if n.GroupID != "" && !groupIDs[n.GroupID] {
			hasIncomplete = true
			addIssue("nodes."+nid, "unknown-group", "error", fmt.Sprintf("Node %q references undeclared group %q", nid, n.GroupID))
		}
		if n.Disabled {
			out.DisabledNodeIDs = append(out.DisabledNodeIDs, nid)
		}
		finding, refIncomplete, refSelfCycle := s.verifyStepNodeReference(ctx, auth, rec, n)
		out.ReferenceFindings = append(out.ReferenceFindings, finding)
		if refIncomplete {
			hasIncomplete = true
			addIssue("nodes."+nid, finding.Status, "error", finding.Reason)
			if n.Kind == WorkflowNodeKindSubworkflow {
				flaggedSubwfNodes[nid] = true
			}
		}
		if refSelfCycle {
			hasSelfSubworkflowCycle = true
			out.CycleNodeIDs = append(out.CycleNodeIDs, nid)
			out.Cycles = append(out.Cycles, WorkflowGraphCycle{
				CycleID: "cycle-subworkflow-" + nid,
				NodeIDs: []string{nid},
				EdgeIDs: []string{},
			})
			addIssue("nodes."+nid, "self-subworkflow-cycle", "error", finding.Reason)
			if n.Kind == WorkflowNodeKindSubworkflow {
				flaggedSubwfNodes[nid] = true
			}
		}
	}

	// 1b. Incorporate CAP-STD-024 subworkflow composition readiness failures (incompatible I/O/contracts,
	// transitive/cross-version recursion cycles, unresolved refs, unacknowledged deprecations) into parent readiness.
	var subwfCycleReasons []string
	var subwfIncompleteReasons []string
	if includeSubworkflowComposition && s.subworkflowSvc != nil && rec.LifecycleState != LifecycleStateSuperseded && rec.GraphState != WorkflowGraphStateSuperseded {
		subAsms, subErr := s.subworkflowSvc.evaluateParentCompositionForGraph(ctx, auth, rec, flaggedSubwfNodes, corrID)
		if subErr != nil {
			hasIncomplete = true
			msg := fmt.Sprintf("Failed to evaluate subworkflow composition readiness: %v", subErr)
			addIssue("subworkflows", "subworkflow-store-error", "error", msg)
			subwfIncompleteReasons = append(subwfIncompleteReasons, msg)
		} else {
			for _, sa := range subAsms {
				if !sa.ReadinessBlocked {
					continue
				}
				key := sa.ReferenceID
				if key == "" {
					key = sa.StepNodeID
				}
				if key == "" {
					key = sa.ReferencedWorkflowID
				}
				detail := strings.Join(sa.BlockReasons, "; ")
				if detail == "" {
					detail = fmt.Sprintf("subworkflow state %q blocks readiness", sa.State)
				}
				msg := fmt.Sprintf("Subworkflow reference %s (%s@%s) is %s: %s", key, sa.ReferencedWorkflowID, sa.PinnedVersion, sa.State, detail)
				if sa.State == SubworkflowStateRecursionInvalid {
					hasSelfSubworkflowCycle = true
					var cycNodes []string
					if sa.StepNodeID != "" {
						if _, ok := nodeByID[sa.StepNodeID]; ok {
							out.CycleNodeIDs = append(out.CycleNodeIDs, sa.StepNodeID)
							cycNodes = append(cycNodes, sa.StepNodeID)
						}
					}
					if len(cycNodes) == 0 && len(sa.RecursionReport.Cycles) > 0 {
						cycNodes = append([]string(nil), sa.RecursionReport.Cycles[0].WorkflowVersionChain...)
					}
					out.Cycles = append(out.Cycles, WorkflowGraphCycle{
						CycleID: "cycle-subworkflow-composition-" + key,
						NodeIDs: cycNodes,
						EdgeIDs: []string{},
					})
					addIssue("subworkflows."+key, "subworkflow-recursion-invalid", "error", msg)
					subwfCycleReasons = append(subwfCycleReasons, msg)
				} else {
					hasIncomplete = true
					addIssue("subworkflows."+key, "subworkflow-"+string(sa.State), "error", msg)
					subwfIncompleteReasons = append(subwfIncompleteReasons, msg)
				}
			}
		}
	}

	// 2. Validate edge endpoints, duplicates, disabled paths, and conflicting order hints.
	type edgeTuple struct {
		from string
		to   string
		kind WorkflowEdgeKind
	}
	seenTuples := make(map[edgeTuple]bool, len(rec.Edges))
	validEdges := make([]WorkflowDependencyEdge, 0, len(rec.Edges))
	inDegAll := make(map[string]int, len(rec.Nodes))
	outDegAll := make(map[string]int, len(rec.Nodes))
	for _, e := range rec.Edges {
		fromN, okFrom := nodeByID[e.FromNodeID]
		toN, okTo := nodeByID[e.ToNodeID]
		if !okFrom || !okTo {
			out.MissingEndpointEdgeIDs = append(out.MissingEndpointEdgeIDs, e.EdgeID)
			hasIncomplete = true
			addIssue("edges."+e.EdgeID, "missing-endpoint", "error", fmt.Sprintf("Edge %q references missing endpoint (%q -> %q)", e.EdgeID, e.FromNodeID, e.ToNodeID))
			continue
		}
		tp := edgeTuple{from: e.FromNodeID, to: e.ToNodeID, kind: e.Kind}
		if seenTuples[tp] {
			hasIncomplete = true
			addIssue("edges."+e.EdgeID, "duplicate-edge", "error", fmt.Sprintf("Duplicate dependency edge (%s -> %s, %s)", e.FromNodeID, e.ToNodeID, e.Kind))
		}
		seenTuples[tp] = true
		validEdges = append(validEdges, e)
		outDegAll[e.FromNodeID]++
		inDegAll[e.ToNodeID]++

		if e.Disabled || fromN.Disabled || toN.Disabled {
			out.DisabledPathEdgeIDs = append(out.DisabledPathEdgeIDs, e.EdgeID)
		} else if fromN.OrderHint > 0 && toN.OrderHint > 0 && fromN.OrderHint > toN.OrderHint {
			out.ConflictingOrderEdgeIDs = append(out.ConflictingOrderEdgeIDs, e.EdgeID)
			hasIncomplete = true
			addIssue("edges."+e.EdgeID, "conflicting-order", "error",
				fmt.Sprintf("Edge %q (%s order_hint=%d -> %s order_hint=%d) contradicts explicit ordering semantics",
					e.EdgeID, e.FromNodeID, fromN.OrderHint, e.ToNodeID, toN.OrderHint))
		}
	}
	sort.Strings(out.MissingEndpointEdgeIDs)
	sort.Strings(out.ConflictingOrderEdgeIDs)
	sort.Strings(out.DisabledNodeIDs)
	sort.Strings(out.DisabledPathEdgeIDs)

	// 3. Deterministic Tarjan SCC for exact cycle node IDs & exact cycle edge IDs (CAP-STD-020 §25 Given 1).
	adjAll := make(map[string][]WorkflowDependencyEdge, len(rec.Nodes))
	for _, e := range validEdges {
		adjAll[e.FromNodeID] = append(adjAll[e.FromNodeID], e)
	}
	for k := range adjAll {
		sort.Slice(adjAll[k], func(i, j int) bool {
			if adjAll[k][i].ToNodeID != adjAll[k][j].ToNodeID {
				return adjAll[k][i].ToNodeID < adjAll[k][j].ToNodeID
			}
			return adjAll[k][i].EdgeID < adjAll[k][j].EdgeID
		})
	}
	sccs := tarjanSCCs(sortedNodeIDs, adjAll)
	cycleNodeSet := make(map[string]bool)
	cycleEdgeSet := make(map[string]bool)
	for _, nid := range out.CycleNodeIDs {
		cycleNodeSet[nid] = true
	}
	cycleIdx := 0
	for _, scc := range sccs {
		inSCC := make(map[string]bool, len(scc))
		for _, nid := range scc {
			inSCC[nid] = true
		}
		var internalEdges []string
		for _, nid := range scc {
			for _, e := range adjAll[nid] {
				if inSCC[e.ToNodeID] {
					internalEdges = append(internalEdges, e.EdgeID)
				}
			}
		}
		sort.Strings(internalEdges)
		if len(scc) > 1 || len(internalEdges) > 0 {
			cycleIdx++
			sort.Strings(scc)
			out.Cycles = append(out.Cycles, WorkflowGraphCycle{
				CycleID: "cycle-" + strconv.Itoa(cycleIdx),
				NodeIDs: scc,
				EdgeIDs: internalEdges,
			})
			for _, nid := range scc {
				cycleNodeSet[nid] = true
			}
			for _, eid := range internalEdges {
				cycleEdgeSet[eid] = true
			}
			addIssue("graph.cycles", "cycle-invalid", "error",
				fmt.Sprintf("Invalid cycle detected involving nodes %v and edges %v (blocks readiness)", scc, internalEdges))
		}
	}
	if len(cycleNodeSet) > 0 || len(cycleEdgeSet) > 0 {
		out.CycleNodeIDs = sortedKeys(cycleNodeSet)
		out.CycleEdgeIDs = sortedKeys(cycleEdgeSet)
	}

	// 4. Deterministic Kahn topological ordering (when acyclic).
	if len(out.CycleNodeIDs) == 0 && len(out.CycleEdgeIDs) == 0 && !hasSelfSubworkflowCycle {
		out.TopologicalOrder = kahnTopologicalOrder(sortedNodeIDs, nodeByID, validEdges)
	}

	// 5. Conceptual Start / Terminal nodes, active reachability BFS, and orphan detection.
	activeNodes := make(map[string]bool, len(rec.Nodes))
	activeInDeg := make(map[string]int, len(rec.Nodes))
	activeOutDeg := make(map[string]int, len(rec.Nodes))
	activeAdj := make(map[string][]string, len(rec.Nodes))
	for _, nid := range sortedNodeIDs {
		if !nodeByID[nid].Disabled {
			activeNodes[nid] = true
		}
	}
	for _, e := range validEdges {
		if !e.Disabled && activeNodes[e.FromNodeID] && activeNodes[e.ToNodeID] {
			activeAdj[e.FromNodeID] = append(activeAdj[e.FromNodeID], e.ToNodeID)
			activeOutDeg[e.FromNodeID]++
			activeInDeg[e.ToNodeID]++
		}
	}
	for k := range activeAdj {
		sort.Strings(activeAdj[k])
	}

	startSet := make(map[string]bool)
	termSet := make(map[string]bool)
	for _, nid := range sortedNodeIDs {
		if !activeNodes[nid] {
			continue
		}
		n := nodeByID[nid]
		if n.IsStartCandidate || activeInDeg[nid] == 0 {
			startSet[nid] = true
		}
		if n.IsTerminalCandidate || activeOutDeg[nid] == 0 {
			termSet[nid] = true
		}
	}
	out.StartNodeIDs = sortedKeys(startSet)
	out.TerminalNodeIDs = sortedKeys(termSet)

	// Detect explicit start/terminal starvation when active nodes exist (e.g., all nodes in a cycle or all nodes disabled).
	if len(activeNodes) > 0 && (len(out.StartNodeIDs) == 0 || len(out.TerminalNodeIDs) == 0) {
		hasIncomplete = true
		addIssue("graph.paths", "missing-start-or-terminal", "error", "Active workflow graph lacks a conceptual start or terminal node")
	}

	// Deterministic BFS from StartNodeIDs on active subgraph -> unreachable candidates.
	// Note: a node with in-degree 0 in a multi-node graph where explicit start candidates are declared
	// OR a disconnected active component when an explicit start is declared must be surfaced cleanly.
	explicitStarts := make([]string, 0)
	for _, nid := range sortedNodeIDs {
		if activeNodes[nid] && nodeByID[nid].IsStartCandidate {
			explicitStarts = append(explicitStarts, nid)
		}
	}
	bfsSeeds := out.StartNodeIDs
	if len(explicitStarts) > 0 {
		// When the designer explicitly marks start candidate(s), non-start roots are reachability candidates!
		bfsSeeds = explicitStarts
		out.StartNodeIDs = explicitStarts
	}
	visited := make(map[string]bool, len(activeNodes))
	queue := append([]string(nil), bfsSeeds...)
	for _, sID := range bfsSeeds {
		visited[sID] = true
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, nxt := range activeAdj[curr] {
			if !visited[nxt] {
				visited[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	for _, nid := range sortedNodeIDs {
		if activeNodes[nid] && !visited[nid] {
			out.UnreachableNodeIDs = append(out.UnreachableNodeIDs, nid)
			addIssue("nodes."+nid, "unreachable-candidate", "warning", fmt.Sprintf("Step node %q is unreachable from conceptual start nodes %v", nid, bfsSeeds))
		}
	}
	// Orphan nodes: disconnected nodes with total in-degree 0 & out-degree 0 in a graph with >1 node.
	if len(rec.Nodes) > 1 {
		for _, nid := range sortedNodeIDs {
			n := nodeByID[nid]
			if inDegAll[nid] == 0 && outDegAll[nid] == 0 && !(n.IsStartCandidate && n.IsTerminalCandidate) {
				out.OrphanNodeIDs = append(out.OrphanNodeIDs, nid)
				addIssue("nodes."+nid, "orphan-node", "warning", fmt.Sprintf("Step node %q is an orphan (0 incoming and 0 outgoing dependency edges)", nid))
			}
		}
	}

	// Bounded conceptual start->terminal paths on acyclic active subgraph (up to 16 paths, max depth 32).
	if len(out.CycleNodeIDs) == 0 && len(out.CycleEdgeIDs) == 0 && len(out.StartNodeIDs) > 0 {
		out.ConceptualPaths = enumerateConceptualPaths(out.StartNodeIDs, termSet, activeAdj, 16, 32)
	}

	// 6. Canonical §14 State Precedence & Readiness Gate.
	switch {
	case rec.LifecycleState == LifecycleStateSuperseded || rec.GraphState == WorkflowGraphStateSuperseded:
		out.GraphState = WorkflowGraphStateSuperseded
		out.UIState = "stale"
		out.ReadinessBlocked = true
		out.BlockReasons = append(out.BlockReasons, "Workflow graph version is superseded and preserved read-only.")
	case len(out.CycleNodeIDs) > 0 || len(out.CycleEdgeIDs) > 0 || hasSelfSubworkflowCycle:
		out.GraphState = WorkflowGraphStateCycleInvalid
		out.UIState = "partial"
		out.ReadinessBlocked = true
		out.BlockReasons = append(out.BlockReasons, fmt.Sprintf("Invalid cycle detected across nodes %v and edges %v.", out.CycleNodeIDs, out.CycleEdgeIDs))
		out.BlockReasons = append(out.BlockReasons, subwfCycleReasons...)
	case hasIncomplete:
		out.GraphState = WorkflowGraphStateIncomplete
		out.UIState = "partial"
		out.ReadinessBlocked = true
		out.BlockReasons = append(out.BlockReasons, "Workflow graph has missing endpoints, unresolved/forbidden references, or conflicting ordering.")
		out.BlockReasons = append(out.BlockReasons, subwfIncompleteReasons...)
	case len(out.UnreachableNodeIDs) > 0 || len(out.OrphanNodeIDs) > 0:
		out.GraphState = WorkflowGraphStateUnreachableCandidate
		out.UIState = "partial"
		out.ReadinessBlocked = true
		out.BlockReasons = append(out.BlockReasons, fmt.Sprintf("Graph contains unreachable (%v) or orphan (%v) step candidates.", out.UnreachableNodeIDs, out.OrphanNodeIDs))
	case len(out.DisabledNodeIDs) > 0 || len(out.DisabledPathEdgeIDs) > 0:
		out.GraphState = WorkflowGraphStateDisabledPath
		out.UIState = "partial"
		if len(activeNodes) == 0 {
			out.ReadinessBlocked = true
			out.BlockReasons = append(out.BlockReasons, "All workflow step nodes are disabled.")
		} else {
			out.ReadyForDownstream = true
			out.ReadinessBlocked = false
		}
	default:
		out.GraphState = WorkflowGraphStateStructurallyValid
		out.UIState = "ready"
		out.ReadyForDownstream = true
		out.ReadinessBlocked = false
	}

	out.ValidationDurationMs = time.Since(started).Milliseconds()
	return out
}

func (s *WorkflowGraphService) verifyStepNodeReference(
	ctx context.Context,
	auth AuthContext,
	rec *WorkflowGraphRecord,
	n WorkflowStepNode,
) (WorkflowNodeRefFinding, bool, bool) {
	base := WorkflowNodeRefFinding{
		NodeID:                         n.NodeID,
		Kind:                           n.Kind,
		OwnerProduct:                   "CMDR Studio",
		NodeIsStepDefinition:           true,
		BecomesReferencedAssetObject:   false,
		ToolInvokePermissionsInherited: false,
	}
	if n.Kind == WorkflowNodeKindCondition {
		base.Status = "condition-local"
		base.Reason = "Conditional branching node definition (expression evaluation owned by CAP-STD-022)."
		return base, false, false
	}
	if n.Reference == nil || strings.TrimSpace(n.Reference.RefID) == "" {
		base.Status = "missing"
		base.Reason = fmt.Sprintf("Step node %q (%s) requires an explicit canonical asset reference", n.NodeID, n.Kind)
		return base, true, false
	}
	base.RefID = n.Reference.RefID
	base.PinnedVersion = n.Reference.PinnedVersion
	if n.Reference.OwnerProduct != "" {
		base.OwnerProduct = n.Reference.OwnerProduct
	}

	switch n.Kind {
	case WorkflowNodeKindTool:
		if !auth.HasPermission(PermStudioLibraryRead) {
			base.Status = "forbidden"
			base.Masked = true
			base.Reason = "Caller lacks perm.studio.library.read for referenced Tool metadata"
			return base, true, false
		}
		if n.Reference.PinnedVersion == "" {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Tool step node %q requires a pinned SemVer version", n.NodeID)
			return base, true, false
		}
		td, err := s.lookupPinnedTool(ctx, rec.TenantID, n.Reference.RefID, n.Reference.PinnedVersion)
		if err != nil || td == nil || (td.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, td.EnvironmentID)) ||
			(rec.EnvironmentID != "" && td.EnvironmentID != "" && td.EnvironmentID != rec.EnvironmentID) {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Referenced Tool %s@%s not found in authorized tenant/environment scope", n.Reference.RefID, n.Reference.PinnedVersion)
			return base, true, false
		}
		if td.FunctionalState == ToolStateDisabled || td.FunctionalState == ToolStateRetiredReference {
			base.Status = "disabled-target"
			base.OwnerRoute = "/studio/tools/" + td.ID + "?version=" + td.Version.SemVer
			base.Reason = fmt.Sprintf("Referenced Tool %s@%s is %s", td.ID, td.Version.SemVer, td.FunctionalState)
			return base, true, false
		}
		base.Status = "resolved"
		base.OwnerRoute = "/studio/tools/" + td.ID + "?version=" + td.Version.SemVer
		base.Reason = "Referenced Tool verified; step node remains a step definition and does not inherit Tool invoke permissions."
		return base, false, false

	case WorkflowNodeKindSkill:
		if !auth.HasPermission(PermStudioSkillRead) {
			base.Status = "forbidden"
			base.Masked = true
			base.Reason = "Caller lacks perm.studio.skill.read for referenced Skill metadata"
			return base, true, false
		}
		if n.Reference.PinnedVersion == "" {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Skill step node %q requires a pinned SemVer version", n.NodeID)
			return base, true, false
		}
		if s.skillStore == nil {
			base.Status = "missing"
			base.Reason = "Skill store is unavailable to verify referenced Skill"
			return base, true, false
		}
		sk, err := s.skillStore.GetByVersion(ctx, rec.TenantID, n.Reference.RefID, n.Reference.PinnedVersion)
		if err != nil || sk == nil || (sk.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, sk.EnvironmentID)) ||
			(rec.EnvironmentID != "" && sk.EnvironmentID != "" && sk.EnvironmentID != rec.EnvironmentID) {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Referenced Skill %s@%s not found in authorized tenant/environment scope", n.Reference.RefID, n.Reference.PinnedVersion)
			return base, true, false
		}
		if sk.FunctionalState == SkillStateDisabled || sk.FunctionalState == SkillStateRetiredReference {
			base.Status = "disabled-target"
			base.OwnerRoute = "/studio/skills/" + sk.ID + "?version=" + sk.Version.SemVer
			base.Reason = fmt.Sprintf("Referenced Skill %s@%s is %s", sk.ID, sk.Version.SemVer, sk.FunctionalState)
			return base, true, false
		}
		base.Status = "resolved"
		base.OwnerRoute = "/studio/skills/" + sk.ID + "?version=" + sk.Version.SemVer
		base.Reason = "Referenced Skill verified; step node remains a step definition and retains independent Skill ownership."
		return base, false, false

	case WorkflowNodeKindSubworkflow:
		if !auth.HasPermission(PermStudioWorkflowRead) {
			base.Status = "forbidden"
			base.Masked = true
			base.Reason = "Caller lacks perm.studio.workflow.read for referenced Subworkflow metadata"
			return base, true, false
		}
		if n.Reference.RefID == rec.WorkflowID {
			base.Status = "self-cycle"
			base.Reason = fmt.Sprintf("Subworkflow step node %q recursively references its own Workflow %q", n.NodeID, rec.WorkflowID)
			return base, false, true
		}
		if n.Reference.PinnedVersion == "" {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Subworkflow step node %q requires a pinned SemVer base_version", n.NodeID)
			return base, true, false
		}
		sub, err := s.store.GetByVersion(ctx, rec.TenantID, n.Reference.RefID, n.Reference.PinnedVersion)
		if err != nil || sub == nil || (sub.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, sub.EnvironmentID)) ||
			(rec.EnvironmentID != "" && sub.EnvironmentID != "" && sub.EnvironmentID != rec.EnvironmentID) {
			base.Status = "missing"
			base.Reason = fmt.Sprintf("Referenced Subworkflow %s@%s not found in authorized tenant/environment scope", n.Reference.RefID, n.Reference.PinnedVersion)
			return base, true, false
		}
		base.Status = "resolved"
		base.OwnerRoute = "/studio/workflows/" + sub.WorkflowID + "?version=" + sub.BaseVersion
		base.Reason = "Referenced Subworkflow version verified (full subworkflow composition semantics owned by CAP-STD-024)."
		return base, false, false

	case WorkflowNodeKindHumanGate:
		if !auth.HasPermission(PermCmdrStudioHumanGateRead) {
			base.Status = "forbidden"
			base.Masked = true
			base.Reason = "Caller lacks perm.cmdr-studio.human-gate.read for referenced Human Gate step"
			return base, true, false
		}
		base.Status = "reference-metadata-only"
		base.OwnerRoute = "/studio/library"
		base.Reason = "Human Gate step reference recorded; live Govern approval boundary is owned by CAP-STD-029."
		return base, false, false
	}
	return base, false, false
}

func (s *WorkflowGraphService) lookupPinnedTool(ctx context.Context, tenantID, toolID, ver string) (*ToolDefinition, error) {
	if s.toolStore == nil {
		return nil, ErrAssetNotFound
	}
	if vt, ok := s.toolStore.(VersionedToolStore); ok {
		return vt.GetByVersion(ctx, tenantID, toolID, ver)
	}
	td, err := s.toolStore.Get(ctx, tenantID, toolID)
	if err != nil || td == nil || td.Version.SemVer != ver {
		return nil, ErrAssetNotFound
	}
	return td, nil
}

func tarjanSCCs(sortedNodes []string, adj map[string][]WorkflowDependencyEdge) [][]string {
	var (
		index    = 0
		indices  = make(map[string]int, len(sortedNodes))
		lowlink  = make(map[string]int, len(sortedNodes))
		onStack  = make(map[string]bool, len(sortedNodes))
		stack    []string
		out      [][]string
		strongCo func(v string)
	)
	strongCo = func(v string) {
		index++
		indices[v] = index
		lowlink[v] = index
		stack = append(stack, v)
		onStack[v] = true
		for _, e := range adj[v] {
			w := e.ToNodeID
			if indices[w] == 0 {
				strongCo(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] {
				if indices[w] < lowlink[v] {
					lowlink[v] = indices[w]
				}
			}
		}
		if lowlink[v] == indices[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			out = append(out, comp)
		}
	}
	for _, v := range sortedNodes {
		if indices[v] == 0 {
			strongCo(v)
		}
	}
	return out
}

func kahnTopologicalOrder(sortedNodes []string, nodeByID map[string]WorkflowStepNode, edges []WorkflowDependencyEdge) []string {
	inDeg := make(map[string]int, len(sortedNodes))
	adj := make(map[string][]string, len(sortedNodes))
	for _, e := range edges {
		adj[e.FromNodeID] = append(adj[e.FromNodeID], e.ToNodeID)
		inDeg[e.ToNodeID]++
	}
	ready := make([]string, 0, len(sortedNodes))
	for _, nid := range sortedNodes {
		if inDeg[nid] == 0 {
			ready = append(ready, nid)
		}
	}
	sortReady := func() {
		sort.Slice(ready, func(i, j int) bool {
			hi, hj := nodeByID[ready[i]].OrderHint, nodeByID[ready[j]].OrderHint
			if hi != hj {
				return hi < hj
			}
			return ready[i] < ready[j]
		})
	}
	sortReady()
	order := make([]string, 0, len(sortedNodes))
	for len(ready) > 0 {
		curr := ready[0]
		ready = ready[1:]
		order = append(order, curr)
		for _, nxt := range adj[curr] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
		sortReady()
	}
	return order
}

const maxConceptualPathVisits = 4096

func enumerateConceptualPaths(starts []string, terminals map[string]bool, adj map[string][]string, maxPaths, maxDepth int) [][]string {
	if maxPaths <= 0 || maxDepth <= 0 || len(starts) == 0 {
		return nil
	}
	// Precompute shortest distance from every node to any terminal/sink node via reverse BFS
	// so branches that cannot reach a terminal within remaining maxDepth are pruned in O(V+E).
	revAdj := make(map[string][]string, len(adj))
	allNodes := make(map[string]bool, len(adj)+len(starts))
	for _, st := range starts {
		allNodes[st] = true
	}
	for u, nexts := range adj {
		allNodes[u] = true
		for _, v := range nexts {
			allNodes[v] = true
			revAdj[v] = append(revAdj[v], u)
		}
	}
	minDistToTerm := make(map[string]int, len(allNodes))
	queue := make([]string, 0, len(allNodes))
	for nid := range allNodes {
		if terminals[nid] || len(adj[nid]) == 0 {
			minDistToTerm[nid] = 0
			queue = append(queue, nid)
		}
	}
	for head := 0; head < len(queue); head++ {
		curr := queue[head]
		d := minDistToTerm[curr]
		for _, prev := range revAdj[curr] {
			if _, ok := minDistToTerm[prev]; !ok {
				minDistToTerm[prev] = d + 1
				queue = append(queue, prev)
			}
		}
	}

	var paths [][]string
	visits := 0
	var dfs func(curr string, path []string, seen map[string]bool)
	dfs = func(curr string, path []string, seen map[string]bool) {
		if len(paths) >= maxPaths || len(path) > maxDepth || visits >= maxConceptualPathVisits {
			return
		}
		visits++
		minRem, canReachTerm := minDistToTerm[curr]
		if !canReachTerm || len(path)+minRem > maxDepth {
			return
		}
		nexts := adj[curr]
		if terminals[curr] || len(nexts) == 0 {
			cp := append([]string(nil), path...)
			paths = append(paths, cp)
			if len(nexts) == 0 {
				return
			}
		}
		for _, nxt := range nexts {
			if seen[nxt] || len(paths) >= maxPaths || visits >= maxConceptualPathVisits {
				continue
			}
			nxtMin, nxtCan := minDistToTerm[nxt]
			if !nxtCan || len(path)+1+nxtMin > maxDepth {
				continue
			}
			seen[nxt] = true
			dfs(nxt, append(path, nxt), seen)
			delete(seen, nxt)
		}
	}
	for _, st := range starts {
		if len(paths) >= maxPaths || visits >= maxConceptualPathVisits {
			break
		}
		dfs(st, []string{st}, map[string]bool{st: true})
	}
	return paths
}

func compareStrictSemVer(a, b string) int {
	svA, errA := parseStrictSemVer(strings.TrimSpace(a))
	svB, errB := parseStrictSemVer(strings.TrimSpace(b))
	if errA == nil && errB == nil {
		return compareSemVer(svA, svB)
	}
	return compareVersionStrings(a, b)
}

// -------------------------------------------------------------------------
// Service Operations (Class 0, Class 1, Class 2)
// -------------------------------------------------------------------------

func (s *WorkflowGraphService) requireRead(auth AuthContext, tenantRef, corrID string) *ErrorEnvelope {
	if s == nil {
		return NewError(ErrorCodeInvalidInput, "workflow graph service is uninitialized", corrID, http.StatusInternalServerError, false)
	}
	if errEnv := ValidateTenantScope(auth, tenantRef, corrID); errEnv != nil {
		return errEnv
	}
	if errEnv := ValidateEnvironmentContext(auth, corrID); errEnv != nil {
		return errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) || !auth.HasPermission(PermStudioWorkflowRead) {
		return NewPermissionDeniedError("perm.studio.library.read and perm.studio.workflow.read are required", corrID)
	}
	return nil
}

func (s *WorkflowGraphService) requireManage(auth AuthContext, tenantRef, reqEnv, corrID string) (string, *ErrorEnvelope) {
	if s == nil {
		return "", NewError(ErrorCodeInvalidInput, "workflow graph service is uninitialized", corrID, http.StatusInternalServerError, false)
	}
	if errEnv := ValidateTenantScope(auth, tenantRef, corrID); errEnv != nil {
		return "", errEnv
	}
	if errEnv := ValidateEnvironmentContext(auth, corrID); errEnv != nil {
		return "", errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, tenantRef, corrID); errEnv != nil {
		return "", errEnv
	}
	if !auth.HasPermission(PermStudioWorkflowManage) {
		return "", NewPermissionDeniedError("perm.studio.workflow.manage is required for Workflow graph edits", corrID)
	}
	envID, envErr := resolveMutationEnvironment(auth, reqEnv, corrID)
	if envErr != nil {
		return "", envErr
	}
	return envID, nil
}

func (s *WorkflowGraphService) loadVisibleGraph(ctx context.Context, auth AuthContext, tenantRef, workflowID, baseVersion, corrID string) (*WorkflowGraphRecord, *ErrorEnvelope) {
	if err := validateStoreIdentifier(workflowID, "workflow_id"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid workflow_id", corrID, http.StatusBadRequest, false)
	}
	var (
		rec *WorkflowGraphRecord
		err error
	)
	if strings.TrimSpace(baseVersion) != "" {
		if !isStrictPinnedSkillSemVer(strings.TrimSpace(baseVersion)) {
			return nil, NewError(ErrorCodeInvalidInput, "base_version must be strict SemVer", corrID, http.StatusBadRequest, false)
		}
		rec, err = s.store.GetByVersion(ctx, tenantRef, workflowID, strings.TrimSpace(baseVersion))
	} else {
		rec, err = s.store.Get(ctx, tenantRef, workflowID)
	}
	if err != nil || rec == nil {
		if errors.Is(err, ErrStudioCorruptSnapshot) || errors.Is(err, ErrStudioSnapshotTooLarge) {
			return nil, NewError(ErrorCodeInvalidInput, "workflow graph snapshot is corrupt or exceeds size limit", corrID, http.StatusInternalServerError, false)
		}
		return nil, NewAssetNotFoundError(workflowID, tenantRef, corrID)
	}
	if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
		return nil, NewAssetNotFoundError(workflowID, tenantRef, corrID)
	}
	return rec, nil
}

// ListWorkflowGraphs lists caller-visible Workflow graph projections (Class 0).
func (s *WorkflowGraphService) ListWorkflowGraphs(ctx context.Context, auth AuthContext, req ListWorkflowGraphsRequest) (*ListWorkflowGraphsResult, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, errEnv
	}
	if errEnv := s.requireRead(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	reqEnv := strings.TrimSpace(req.EnvironmentID)
	if reqEnv != "" {
		if err := validateStoreIdentifier(reqEnv, "environment_id"); err != nil {
			return nil, NewError(ErrorCodeInvalidInput, "invalid environment_id", corr, http.StatusBadRequest, false)
		}
		if !EnvironmentVisibleToCaller(auth, reqEnv) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is outside caller scope", corr, http.StatusForbidden, false)
		}
	}
	if req.GraphState != "" && !req.GraphState.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid graph_state filter", corr, http.StatusBadRequest, false)
	}
	if hasControlRune(req.Query) || containsPotentialSecretLiteral(req.Query) || looksLikeRawSecret(req.Query) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid query filter", corr, http.StatusBadRequest, false)
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, reqEnv, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, retErr
	}
	all, err := s.store.ListByTenant(ctx, req.TenantRef)
	if err != nil {
		return nil, NewError(ErrorCodeInvalidInput, "failed to list workflow graphs", corr, http.StatusInternalServerError, false)
	}
	qLower := strings.ToLower(strings.TrimSpace(req.Query))
	visible := make([]*WorkflowGraphRecord, 0, len(all))
	hasPartial := false
	for _, g := range all {
		if g == nil {
			continue
		}
		if g.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, g.EnvironmentID) {
			continue
		}
		if reqEnv != "" && g.EnvironmentID != "" && g.EnvironmentID != reqEnv {
			continue
		}
		if req.GraphState != "" && g.GraphState != req.GraphState {
			continue
		}
		if qLower != "" {
			if !strings.Contains(strings.ToLower(g.WorkflowID), qLower) &&
				!strings.Contains(strings.ToLower(g.Name), qLower) &&
				!strings.Contains(strings.ToLower(g.DisplayName), qLower) {
				continue
			}
		}
		if g.GraphState == WorkflowGraphStateCycleInvalid || g.GraphState == WorkflowGraphStateIncomplete ||
			g.GraphState == WorkflowGraphStateUnreachableCandidate || g.GraphState == WorkflowGraphStateDisabledPath {
			hasPartial = true
		}
		visible = append(visible, g)
	}
	uiState := "ready"
	if len(visible) == 0 {
		uiState = "empty"
	} else if hasPartial {
		uiState = "partial"
	}
	metrics, _ := s.GetMetrics(ctx, auth, req.TenantRef, corr)
	return &ListWorkflowGraphsResult{
		TenantID:       req.TenantRef,
		EnvironmentID:  reqEnv,
		Graphs:         visible,
		TotalVisible:   len(visible),
		UIState:        uiState,
		Metrics:        metrics,
		ReturnOrigin:   retOrigin,
		AIRequired:     false,
		IsExecutable:   false,
		LayoutExcluded: true,
		CorrelationID:  corr,
	}, nil
}

// InspectWorkflowGraph inspects a Workflow graph version and returns deterministic static assessment (Class 0).
func (s *WorkflowGraphService) InspectWorkflowGraph(ctx context.Context, auth AuthContext, req InspectWorkflowGraphRequest) (*WorkflowGraphInspectResult, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, errEnv
	}
	if errEnv := s.requireRead(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	rec, errEnv := s.loadVisibleGraph(ctx, auth, req.TenantRef, req.WorkflowID, req.BaseVersion, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	effEnv := rec.EnvironmentID
	if effEnv == "" {
		effEnv = auth.EnvironmentID
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, retErr
	}
	assessment := s.evaluateGraphStatic(ctx, auth, rec, corr)
	vers, _ := s.store.ListVersions(ctx, req.TenantRef, req.WorkflowID)
	verList := make([]string, 0, len(vers))
	for _, v := range vers {
		if v != nil && (v.EnvironmentID == "" || EnvironmentVisibleToCaller(auth, v.EnvironmentID)) {
			verList = append(verList, v.BaseVersion)
		}
	}
	if !req.SkipAudit {
		s.appendAudit(s.buildAuditForGraph("inspect-graph", auth, effEnv, rec, WorkflowGraphEdgeDelta{}, "Inspected Workflow graph", retOrigin, corr))
	}
	auditTrail, _ := s.GetAuditTrail(ctx, auth, req.TenantRef, req.WorkflowID, corr)
	metrics, _ := s.GetMetrics(ctx, auth, req.TenantRef, corr)
	return &WorkflowGraphInspectResult{
		Graph:                          rec,
		Versions:                       verList,
		Assessment:                     assessment,
		AuditTrail:                     auditTrail,
		Metrics:                        metrics,
		ReturnOrigin:                   retOrigin,
		NodesRemainStepDefinitions:     true,
		ToolInvokePermissionsInherited: false,
		AIRequired:                     false,
		IsExecutable:                   false,
		LayoutContractExcluded:         true,
		CorrelationID:                  corr,
	}, nil
}

// ValidateWorkflowGraph executes deterministic AI-off static graph validation (Class 1, CAP-STD-020 §12, §25).
func (s *WorkflowGraphService) ValidateWorkflowGraph(ctx context.Context, auth AuthContext, req ValidateWorkflowGraphRequest) (*WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, errEnv
	}
	if errEnv := s.requireRead(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	rec, errEnv := s.loadVisibleGraph(ctx, auth, req.TenantRef, req.WorkflowID, req.BaseVersion, corr)
	if errEnv != nil {
		return nil, errEnv
	}
	effEnv := rec.EnvironmentID
	if effEnv == "" {
		effEnv = auth.EnvironmentID
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, retErr
	}
	assessment := s.evaluateGraphStatic(ctx, auth, rec, corr)
	s.recordValidationMetrics(req.TenantRef, effEnv, assessment)
	auditRec := s.buildAuditForGraph("validate-graph", auth, effEnv, rec, WorkflowGraphEdgeDelta{}, "Static deterministic graph validation", retOrigin, corr)
	auditRec.ValidationState = assessment.GraphState
	s.appendAudit(auditRec)
	return assessment, nil
}

// CreateWorkflowGraph creates a new draft Workflow graph projection (Class 2).
func (s *WorkflowGraphService) CreateWorkflowGraph(ctx context.Context, auth AuthContext, req CreateWorkflowGraphRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	envID, errEnv := s.requireManage(auth, req.TenantRef, req.EnvironmentID, corr)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	wfID := strings.TrimSpace(req.WorkflowID)
	if err := validateStoreIdentifier(wfID, "workflow_id"); err != nil {
		return nil, nil, NewError(ErrorCodeInvalidInput, "invalid workflow_id", corr, http.StatusBadRequest, false)
	}
	baseVer := strings.TrimSpace(req.BaseVersion)
	if baseVer == "" {
		baseVer = "1.0.0"
	}
	if !isStrictPinnedSkillSemVer(baseVer) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "base_version must be strict SemVer", corr, http.StatusBadRequest, false)
	}
	name := strings.TrimSpace(req.Name)
	display := strings.TrimSpace(req.DisplayName)
	if display == "" {
		display = name
	}
	desc := strings.TrimSpace(req.Description)
	reason := strings.TrimSpace(req.Reason)
	if name == "" || hasControlRune(name) || containsPotentialSecretLiteral(name) || looksLikeRawSecret(name) ||
		hasControlRune(display) || containsPotentialSecretLiteral(display) || looksLikeRawSecret(display) ||
		hasControlRune(desc) || containsPotentialSecretLiteral(desc) || looksLikeRawSecret(desc) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "workflow name/display_name/description is invalid or contains secret material", corr, http.StatusBadRequest, false)
	}
	if reason == "" || hasControlRune(reason) || containsPotentialSecretLiteral(reason) || looksLikeRawSecret(reason) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "mutation reason is required and must not contain control runes or raw secrets", corr, http.StatusBadRequest, false)
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, envID, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, nil, retErr
	}
	now := s.nowUTC()
	nodes, edges, groups, anns, elemErr := sanitizeGraphElements(req.Nodes, req.Edges, req.Groups, req.Annotations, auth.PrincipalID, now, corr)
	if elemErr != nil {
		return nil, nil, elemErr
	}
	if err := validateWorkflowOwner(req.Owner); err != nil {
		return nil, nil, NewError(ErrorCodeInvalidInput, "owner metadata is invalid or contains secret material", corr, http.StatusBadRequest, false)
	}
	owner := req.Owner
	owner.Normalize()
	if err := validateWorkflowOwner(owner); err != nil {
		return nil, nil, NewError(ErrorCodeInvalidInput, "owner metadata is invalid or contains secret material", corr, http.StatusBadRequest, false)
	}
	rec := &WorkflowGraphRecord{
		WorkflowID:     wfID,
		TenantID:       req.TenantRef,
		EnvironmentID:  envID,
		Name:           name,
		DisplayName:    display,
		Description:    desc,
		BaseVersion:    baseVer,
		LifecycleState: LifecycleStateDraft,
		Owner:          owner,
		Revision:       1,
		Nodes:          nodes,
		Edges:          edges,
		Groups:         groups,
		Annotations:    anns,
		GraphHash:      computeWorkflowGraphHash(nodes, edges, groups),
		CreatedBy:      sanitizeAuditActor(auth.PrincipalID),
		CreatedAt:      now,
		UpdatedBy:      sanitizeAuditActor(auth.PrincipalID),
		UpdatedAt:      now,
	}
	assessment := s.evaluateGraphStatic(ctx, auth, rec, corr)
	rec.GraphState = assessment.GraphState
	if err := s.store.Create(ctx, rec); err != nil {
		if errors.Is(err, ErrAssetAlreadyExists) {
			return nil, nil, NewAssetAlreadyExistsError("workflow graph already exists", corr)
		}
		return nil, nil, NewError(ErrorCodeInvalidInput, "failed to create workflow graph", corr, http.StatusInternalServerError, false)
	}
	delta := computeEdgeDelta(nil, rec.Edges)
	s.recordValidationMetrics(req.TenantRef, envID, assessment)
	s.recordChangeMetrics(req.TenantRef, envID, true)
	s.appendAudit(s.buildAuditForGraph("create-graph", auth, envID, rec, delta, reason, retOrigin, corr))
	return rec.Clone(), assessment, nil
}

// UpdateWorkflowGraph replaces the draft graph nodes, edges, groups, and annotations with CAS (Class 2).
func (s *WorkflowGraphService) UpdateWorkflowGraph(ctx context.Context, auth AuthContext, req UpdateWorkflowGraphRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	envID, errEnv := s.requireManage(auth, req.TenantRef, req.EnvironmentID, corr)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(reason) || containsPotentialSecretLiteral(reason) || looksLikeRawSecret(reason) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "mutation reason is required and must be safe text", corr, http.StatusBadRequest, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, nil, NewConcurrencyConflictError("expected_revision is required for Workflow graph update", corr)
	}
	existing, loadErr := s.loadVisibleGraph(ctx, auth, req.TenantRef, req.WorkflowID, "", corr)
	if loadErr != nil {
		return nil, nil, loadErr
	}
	if existing.EnvironmentID != "" && envID != "" && existing.EnvironmentID != envID {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked, "target workflow graph belongs to a different environment", corr, http.StatusForbidden, false)
	}
	if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded {
		return nil, nil, NewImmutableAssetMutationError(existing.WorkflowID, string(existing.LifecycleState), corr)
	}
	effEnv := existing.EnvironmentID
	if effEnv == "" {
		effEnv = envID
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, nil, retErr
	}
	now := s.nowUTC()
	nodes, edges, groups, anns, elemErr := sanitizeGraphElements(req.Nodes, req.Edges, req.Groups, req.Annotations, auth.PrincipalID, now, corr)
	if elemErr != nil {
		return nil, nil, elemErr
	}
	updated := existing.Clone()
	if strings.TrimSpace(req.DisplayName) != "" {
		if hasControlRune(req.DisplayName) || containsPotentialSecretLiteral(req.DisplayName) || looksLikeRawSecret(req.DisplayName) {
			return nil, nil, NewError(ErrorCodeInvalidInput, "invalid display_name", corr, http.StatusBadRequest, false)
		}
		updated.DisplayName = strings.TrimSpace(req.DisplayName)
	}
	if req.Description != "" {
		if hasControlRune(req.Description) || containsPotentialSecretLiteral(req.Description) || looksLikeRawSecret(req.Description) {
			return nil, nil, NewError(ErrorCodeInvalidInput, "invalid description", corr, http.StatusBadRequest, false)
		}
		updated.Description = strings.TrimSpace(req.Description)
	}
	updated.Nodes = nodes
	updated.Edges = edges
	updated.Groups = groups
	updated.Annotations = anns
	updated.GraphHash = computeWorkflowGraphHash(nodes, edges, groups)
	updated.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	updated.UpdatedAt = now
	assessment := s.evaluateGraphStatic(ctx, auth, updated, corr)
	updated.GraphState = assessment.GraphState
	if err := s.store.Update(ctx, updated, req.ExpectedRevision); err != nil {
		return nil, nil, mapWorkflowStoreMutationErr(err, updated.WorkflowID, req.TenantRef, corr)
	}
	updated.Revision = req.ExpectedRevision + 1
	delta := computeEdgeDelta(existing.Edges, updated.Edges)
	s.recordValidationMetrics(req.TenantRef, effEnv, assessment)
	s.recordChangeMetrics(req.TenantRef, effEnv, true)
	s.appendAudit(s.buildAuditForGraph("update-graph", auth, effEnv, updated, delta, reason, retOrigin, corr))
	return updated.Clone(), assessment, nil
}

func mapWorkflowStoreMutationErr(err error, workflowID, tenantRef, corrID string) *ErrorEnvelope {
	switch {
	case errors.Is(err, ErrConcurrencyConflict):
		return NewConcurrencyConflictError(workflowID, corrID)
	case errors.Is(err, ErrImmutableAssetMutation):
		return NewImmutableAssetMutationError(workflowID, string(LifecycleStateSuperseded), corrID)
	case errors.Is(err, ErrAssetAlreadyExists):
		return NewAssetAlreadyExistsError(workflowID, corrID)
	case errors.Is(err, ErrAssetNotFound):
		return NewAssetNotFoundError(workflowID, tenantRef, corrID)
	default:
		return NewError(ErrorCodeInvalidInput, "workflow graph persistence failed", corrID, http.StatusBadRequest, false)
	}
}

func (s *WorkflowGraphService) mutateDraftGraph(
	ctx context.Context,
	auth AuthContext,
	tenantRef, reqEnv, workflowID string,
	expectedRevision uint64,
	action, reason, rawReturn, rawCorr string,
	transform func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope,
) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(rawCorr)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	envID, errEnv := s.requireManage(auth, tenantRef, reqEnv, corr)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" || hasControlRune(cleanReason) || containsPotentialSecretLiteral(cleanReason) || looksLikeRawSecret(cleanReason) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "mutation reason is required and must be safe text", corr, http.StatusBadRequest, false)
	}
	if expectedRevision == 0 {
		return nil, nil, NewConcurrencyConflictError("expected_revision is required for Workflow graph mutations", corr)
	}
	existing, loadErr := s.loadVisibleGraph(ctx, auth, tenantRef, workflowID, "", corr)
	if loadErr != nil {
		return nil, nil, loadErr
	}
	if existing.EnvironmentID != "" && envID != "" && existing.EnvironmentID != envID {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked, "target workflow graph belongs to a different environment", corr, http.StatusForbidden, false)
	}
	if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded {
		return nil, nil, NewImmutableAssetMutationError(existing.WorkflowID, string(existing.LifecycleState), corr)
	}
	effEnv := existing.EnvironmentID
	if effEnv == "" {
		effEnv = envID
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, rawReturn, corr)
	if retErr != nil {
		return nil, nil, retErr
	}
	draft := existing.Clone()
	if tErr := transform(draft, corr); tErr != nil {
		return nil, nil, tErr
	}
	now := s.nowUTC()
	nodes, edges, groups, anns, elemErr := sanitizeGraphElements(draft.Nodes, draft.Edges, draft.Groups, draft.Annotations, auth.PrincipalID, now, corr)
	if elemErr != nil {
		return nil, nil, elemErr
	}
	draft.Nodes = nodes
	draft.Edges = edges
	draft.Groups = groups
	draft.Annotations = anns
	draft.GraphHash = computeWorkflowGraphHash(nodes, edges, groups)
	draft.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	draft.UpdatedAt = now
	assessment := s.evaluateGraphStatic(ctx, auth, draft, corr)
	draft.GraphState = assessment.GraphState
	if err := s.store.Update(ctx, draft, expectedRevision); err != nil {
		return nil, nil, mapWorkflowStoreMutationErr(err, draft.WorkflowID, tenantRef, corr)
	}
	draft.Revision = expectedRevision + 1
	delta := computeEdgeDelta(existing.Edges, draft.Edges)
	s.recordValidationMetrics(tenantRef, effEnv, assessment)
	s.recordChangeMetrics(tenantRef, effEnv, true)
	s.appendAudit(s.buildAuditForGraph(action, auth, effEnv, draft, delta, cleanReason, retOrigin, corr))
	return draft.Clone(), assessment, nil
}

// AddStepNode adds one typed step node to a draft Workflow graph (Class 2).
func (s *WorkflowGraphService) AddStepNode(ctx context.Context, auth AuthContext, req AddWorkflowStepNodeRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "add-node", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			n, errEnv := sanitizeAndValidateNodeInput(req.Node, corr)
			if errEnv != nil {
				return errEnv
			}
			for _, ex := range draft.Nodes {
				if ex.NodeID == n.NodeID {
					return NewAssetAlreadyExistsError(fmt.Sprintf("step node %q already exists", n.NodeID), corr)
				}
			}
			draft.Nodes = append(draft.Nodes, n)
			return nil
		})
}

// RemoveStepNode removes a step node and cleans up incident edges & group references atomically (Class 2).
func (s *WorkflowGraphService) RemoveStepNode(ctx context.Context, auth AuthContext, req RemoveWorkflowStepNodeRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "remove-node", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			target := strings.TrimSpace(req.NodeID)
			if validateStoreIdentifier(target, "node_id") != nil {
				return NewError(ErrorCodeInvalidInput, "invalid node_id", corr, http.StatusBadRequest, false)
			}
			found := false
			keptNodes := make([]WorkflowStepNode, 0, len(draft.Nodes))
			for _, n := range draft.Nodes {
				if n.NodeID == target {
					found = true
					continue
				}
				keptNodes = append(keptNodes, n)
			}
			if !found {
				return NewAssetNotFoundError(target, req.TenantRef, corr)
			}
			keptEdges := make([]WorkflowDependencyEdge, 0, len(draft.Edges))
			for _, e := range draft.Edges {
				if e.FromNodeID == target || e.ToNodeID == target {
					continue
				}
				keptEdges = append(keptEdges, e)
			}
			for i := range draft.Groups {
				members := make([]string, 0, len(draft.Groups[i].NodeIDs))
				for _, m := range draft.Groups[i].NodeIDs {
					if m != target {
						members = append(members, m)
					}
				}
				draft.Groups[i].NodeIDs = members
			}
			draft.Nodes = keptNodes
			draft.Edges = keptEdges
			return nil
		})
}

// SetNodeDisabled toggles disabled status on a step node without deleting it (Class 2).
func (s *WorkflowGraphService) SetNodeDisabled(ctx context.Context, auth AuthContext, req SetWorkflowNodeDisabledRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "set-node-disabled", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			target := strings.TrimSpace(req.NodeID)
			if validateStoreIdentifier(target, "node_id") != nil {
				return NewError(ErrorCodeInvalidInput, "invalid node_id", corr, http.StatusBadRequest, false)
			}
			dr := strings.TrimSpace(req.DisabledReason)
			if hasControlRune(dr) || containsPotentialSecretLiteral(dr) || looksLikeRawSecret(dr) {
				return NewError(ErrorCodeInvalidInput, "invalid disabled_reason", corr, http.StatusBadRequest, false)
			}
			for i := range draft.Nodes {
				if draft.Nodes[i].NodeID == target {
					draft.Nodes[i].Disabled = req.Disabled
					if req.Disabled {
						draft.Nodes[i].DisabledReason = dr
					} else {
						draft.Nodes[i].DisabledReason = ""
					}
					return nil
				}
			}
			return NewAssetNotFoundError(target, req.TenantRef, corr)
		})
}

// AddDependencyEdge adds a directed dependency edge between step nodes (Class 2).
func (s *WorkflowGraphService) AddDependencyEdge(ctx context.Context, auth AuthContext, req AddWorkflowDependencyEdgeRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "add-edge", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			e, errEnv := sanitizeAndValidateEdgeInput(req.Edge, corr)
			if errEnv != nil {
				return errEnv
			}
			for _, ex := range draft.Edges {
				if ex.EdgeID == e.EdgeID {
					return NewAssetAlreadyExistsError(fmt.Sprintf("dependency edge %q already exists", e.EdgeID), corr)
				}
			}
			draft.Edges = append(draft.Edges, e)
			return nil
		})
}

// RemoveDependencyEdge removes a directed dependency edge from a draft Workflow graph (Class 2).
func (s *WorkflowGraphService) RemoveDependencyEdge(ctx context.Context, auth AuthContext, req RemoveWorkflowDependencyEdgeRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "remove-edge", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			target := strings.TrimSpace(req.EdgeID)
			if validateStoreIdentifier(target, "edge_id") != nil {
				return NewError(ErrorCodeInvalidInput, "invalid edge_id", corr, http.StatusBadRequest, false)
			}
			found := false
			kept := make([]WorkflowDependencyEdge, 0, len(draft.Edges))
			for _, e := range draft.Edges {
				if e.EdgeID == target {
					found = true
					continue
				}
				kept = append(kept, e)
			}
			if !found {
				return NewAssetNotFoundError(target, req.TenantRef, corr)
			}
			draft.Edges = kept
			return nil
		})
}

// ReorderSteps updates explicit step OrderHints deterministically and checks conflicts against dependency edges (Class 2).
func (s *WorkflowGraphService) ReorderSteps(ctx context.Context, auth AuthContext, req ReorderWorkflowStepsRequest) (*WorkflowGraphRecord, *WorkflowGraphValidationAssessment, *ErrorEnvelope) {
	return s.mutateDraftGraph(ctx, auth, req.TenantRef, req.EnvironmentID, req.WorkflowID, req.ExpectedRevision, "reorder-steps", req.Reason, req.ReturnOrigin, req.CorrelationID,
		func(draft *WorkflowGraphRecord, corr string) *ErrorEnvelope {
			if len(req.Assignments) == 0 {
				return NewError(ErrorCodeInvalidInput, "at least one step order assignment is required", corr, http.StatusBadRequest, false)
			}
			idxByID := make(map[string]int, len(draft.Nodes))
			for i, n := range draft.Nodes {
				idxByID[n.NodeID] = i
			}
			seen := make(map[string]bool, len(req.Assignments))
			for _, a := range req.Assignments {
				nid := strings.TrimSpace(a.NodeID)
				if validateStoreIdentifier(nid, "node_id") != nil {
					return NewError(ErrorCodeInvalidInput, "invalid node_id in reorder assignments", corr, http.StatusBadRequest, false)
				}
				if seen[nid] {
					return NewError(ErrorCodeInvalidInput, fmt.Sprintf("duplicate node_id %q in reorder assignments", nid), corr, http.StatusBadRequest, false)
				}
				if a.OrderHint < 0 || a.OrderHint > 100000 {
					return NewError(ErrorCodeInvalidInput, "order_hint must be within 0..100000", corr, http.StatusBadRequest, false)
				}
				idx, ok := idxByID[nid]
				if !ok {
					return NewAssetNotFoundError(nid, req.TenantRef, corr)
				}
				seen[nid] = true
				draft.Nodes[idx].OrderHint = a.OrderHint
			}
			return nil
		})
}

// SupersedeWorkflowGraph freezes the current graph snapshot as superseded (read-only) and opens a higher SemVer draft (Class 2).
func (s *WorkflowGraphService) SupersedeWorkflowGraph(ctx context.Context, auth AuthContext, req SupersedeWorkflowGraphRequest) (*WorkflowGraphRecord, *WorkflowGraphRecord, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	envID, errEnv := s.requireManage(auth, req.TenantRef, req.EnvironmentID, corr)
	if errEnv != nil {
		return nil, nil, errEnv
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || hasControlRune(reason) || containsPotentialSecretLiteral(reason) || looksLikeRawSecret(reason) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "supersession reason is required and must be safe text", corr, http.StatusBadRequest, false)
	}
	newVer := strings.TrimSpace(req.NewBaseVersion)
	if !isStrictPinnedSkillSemVer(newVer) {
		return nil, nil, NewError(ErrorCodeInvalidInput, "new_base_version must be strict SemVer", corr, http.StatusBadRequest, false)
	}
	if req.ExpectedRevision == 0 {
		return nil, nil, NewConcurrencyConflictError("expected_revision is required for supersession", corr)
	}
	s.supersedeMu.Lock()
	defer s.supersedeMu.Unlock()

	existing, loadErr := s.loadVisibleGraph(ctx, auth, req.TenantRef, req.WorkflowID, "", corr)
	if loadErr != nil {
		return nil, nil, loadErr
	}
	if existing.EnvironmentID != "" && envID != "" && existing.EnvironmentID != envID {
		return nil, nil, NewError(ErrorCodeCrossScopeBlocked, "target workflow graph belongs to a different environment", corr, http.StatusForbidden, false)
	}
	if existing.LifecycleState == LifecycleStateSuperseded || existing.GraphState == WorkflowGraphStateSuperseded {
		return nil, nil, NewImmutableAssetMutationError(existing.WorkflowID, string(existing.LifecycleState), corr)
	}
	if compareStrictSemVer(newVer, existing.BaseVersion) <= 0 {
		return nil, nil, NewError(ErrorCodeInvalidInput, "new_base_version must be strictly greater than current base_version", corr, http.StatusBadRequest, false)
	}
	if existing.Revision != req.ExpectedRevision {
		return nil, nil, NewConcurrencyConflictError("expected_revision mismatch for supersession", corr)
	}
	if _, dupErr := s.store.GetByVersion(ctx, existing.TenantID, existing.WorkflowID, newVer); dupErr == nil {
		return nil, nil, NewAssetAlreadyExistsError("target workflow base_version already exists", corr)
	}
	effEnv := existing.EnvironmentID
	if effEnv == "" {
		effEnv = envID
	}
	retOrigin, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corr)
	if retErr != nil {
		return nil, nil, retErr
	}
	now := s.nowUTC()
	sup := existing.Clone()
	sup.LifecycleState = LifecycleStateSuperseded
	sup.GraphState = WorkflowGraphStateSuperseded
	sup.SupersededByVersion = newVer
	sup.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	sup.UpdatedAt = now

	next := existing.Clone()
	next.BaseVersion = newVer
	next.LifecycleState = LifecycleStateDraft
	next.SupersedesVersion = existing.BaseVersion
	next.SupersededByVersion = ""
	next.Revision = 1
	next.CreatedBy = sanitizeAuditActor(auth.PrincipalID)
	next.CreatedAt = now
	next.UpdatedBy = sanitizeAuditActor(auth.PrincipalID)
	next.UpdatedAt = now
	structAssessment := s.evaluateGraphInternal(ctx, auth, next, corr, false)
	next.GraphState = structAssessment.GraphState

	// CAP-STD-024 §19: atomically stage parent-owned subworkflow references and I/O contract for
	// newVer BEFORE committing graph supersession, so a composition-store write failure leaves
	// oldVer mutable and allows a clean idempotent retry with zero stranded/partial state.
	stagedComposition := false
	if s.subworkflowSvc != nil {
		staged, err := s.subworkflowSvc.carryOverCompositionOnSupersede(ctx, auth, existing.TenantID, effEnv, existing.WorkflowID, existing.BaseVersion, next.BaseVersion, now)
		if err != nil {
			return nil, nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("failed to carry over subworkflow composition before supersession: %v", err), corr, http.StatusInternalServerError, true)
		}
		stagedComposition = staged
		// Persist the composition-aware GraphState on the successor draft before s.store.Supersede
		// so stored projections (ListWorkflowGraphs/state filters/UIState) match the supersede response.
		next.GraphState = s.evaluateGraphStatic(ctx, auth, next, corr).GraphState
	}

	if err := s.store.Supersede(ctx, sup, next, req.ExpectedRevision); err != nil {
		if stagedComposition && s.subworkflowSvc != nil {
			if _, checkErr := s.store.GetByVersion(ctx, existing.TenantID, existing.WorkflowID, next.BaseVersion); errors.Is(checkErr, ErrAssetNotFound) {
				_ = s.subworkflowSvc.rollbackCompositionForVersion(ctx, existing.TenantID, existing.WorkflowID, next.BaseVersion)
			}
		}
		return nil, nil, mapWorkflowStoreMutationErr(err, existing.WorkflowID, req.TenantRef, corr)
	}
	sup.Revision = req.ExpectedRevision + 1

	s.recordChangeMetrics(req.TenantRef, effEnv, true)
	s.appendAudit(s.buildAuditForGraph("supersede-graph", auth, effEnv, next, WorkflowGraphEdgeDelta{}, reason, retOrigin, corr))
	return sup.Clone(), next.Clone(), nil
}

func isPathSafeWorkflowVersionSegment(v string) bool {
	if v == "" || !isStrictPinnedSkillSemVer(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func workflowDetailReturnPath(workflowID, baseVersion string) string {
	base := "/studio/workflows/" + workflowID
	if isPathSafeWorkflowVersionSegment(baseVersion) {
		return base + "/" + baseVersion
	}
	return base
}

// OpenNodeReferenceOwner resolves the canonical owner surface route and CAP-SET-004 ContextEnvelope
// for a step node's referenced Tool/Skill/Subworkflow/Human Gate without mutating that asset (CAP-STD-020 §17).
func (s *WorkflowGraphService) OpenNodeReferenceOwner(ctx context.Context, auth AuthContext, req OpenNodeReferenceOwnerRequest) (*OpenNodeReferenceOwnerResult, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(req.CorrelationID)
	if errEnv != nil {
		return nil, errEnv
	}
	if errEnv := s.requireRead(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	rec, loadErr := s.loadVisibleGraph(ctx, auth, req.TenantRef, req.WorkflowID, req.BaseVersion, corr)
	if loadErr != nil {
		return nil, loadErr
	}
	nodeID := strings.TrimSpace(req.NodeID)
	if validateStoreIdentifier(nodeID, "node_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid node_id", corr, http.StatusBadRequest, false)
	}
	var target *WorkflowStepNode
	for i := range rec.Nodes {
		if rec.Nodes[i].NodeID == nodeID {
			target = &rec.Nodes[i]
			break
		}
	}
	if target == nil {
		return nil, NewAssetNotFoundError(nodeID, req.TenantRef, corr)
	}
	finding, _, _ := s.verifyStepNodeReference(ctx, auth, rec, *target)
	if finding.Status == "forbidden" {
		return nil, NewPermissionDeniedError(finding.Reason, corr)
	}
	if finding.Status == "condition-local" {
		return nil, NewError(ErrorCodeInvalidInput, "condition step node has no external asset owner surface", corr, http.StatusBadRequest, false)
	}
	if finding.Status == "missing" || finding.Status == "self-cycle" || finding.OwnerRoute == "" {
		return nil, NewAssetNotFoundError(finding.RefID, req.TenantRef, corr)
	}
	effEnv := rec.EnvironmentID
	if effEnv == "" {
		effEnv = auth.EnvironmentID
	}
	defaultRet := "/studio/workflows/" + rec.WorkflowID
	if strings.TrimSpace(req.BaseVersion) != "" || rec.LifecycleState == LifecycleStateSuperseded {
		defaultRet = workflowDetailReturnPath(rec.WorkflowID, rec.BaseVersion)
	}
	retOrigin := defaultRet
	if strings.TrimSpace(req.ReturnOrigin) != "" {
		validatedRet, retErr := s.authorizeReturnOrigin(ctx, auth, effEnv, req.ReturnOrigin, corr)
		if retErr != nil {
			return nil, retErr
		}
		retOrigin = validatedRet
	}
	stdAuth := NewStudioReturnRouteAuthorizer(auth, s.catalogStore, s.toolStore, s.toolCallStore).
		WithSkillStore(s.skillStore).
		WithWorkflowGraphStore(s.store)
	var foreignAuth contextenvelope.ReturnRouteAuthorizer
	reg := studioRegistry
	if s.returnResolver != nil {
		fAuth, fReg := s.returnResolver(ctx, auth, effEnv)
		foreignAuth = fAuth
		if fReg != nil {
			reg = fReg
		}
	}
	retAuth := &skillConsumerReturnAuthorizer{
		studioAuth:  stdAuth,
		foreignAuth: foreignAuth,
		reg:         reg,
		auth:        auth,
	}
	env := contextenvelope.ProjectServerAuthorized(ctx, contextenvelope.Input{
		SourceProduct:        "Studio",
		DestinationProduct:   finding.OwnerProduct,
		SourceTenantRef:      auth.TenantID,
		DestinationTenantRef: rec.TenantID,
		EnvironmentRef:       effEnv,
		EnvironmentTenantRef: rec.TenantID,
		ReturnOrigin:         retOrigin,
	}, stdAuth, retAuth, reg)
	if env.Error != "" {
		return nil, NewError(ErrorCodeInvalidInput, "context envelope rejected owner navigation parameters", corr, http.StatusBadRequest, false)
	}
	if !env.ProtectedRefsVisible {
		return nil, NewPermissionDeniedError("owner navigation context not authorized", corr)
	}
	return &OpenNodeReferenceOwnerResult{
		WorkflowID:                     rec.WorkflowID,
		BaseVersion:                    rec.BaseVersion,
		NodeID:                         target.NodeID,
		Kind:                           target.Kind,
		RefID:                          finding.RefID,
		PinnedVersion:                  finding.PinnedVersion,
		OwnerProduct:                   finding.OwnerProduct,
		OwnerSurfaceRoute:              finding.OwnerRoute,
		ReturnOrigin:                   env.ReturnOrigin,
		ContextEnvelope:                &env,
		NodeIsStepDefinition:           true,
		BecomesReferencedAssetObject:   false,
		ToolInvokePermissionsInherited: false,
		IsExecutable:                   false,
		CorrelationID:                  corr,
	}, nil
}

// GetAuditTrail returns tenant- and environment-filtered scrubbed CAP-STD-020 §20 audit records.
func (s *WorkflowGraphService) GetAuditTrail(ctx context.Context, auth AuthContext, tenantRef, workflowID, corrID string) ([]WorkflowGraphAuditRecord, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(corrID)
	if errEnv != nil {
		return nil, errEnv
	}
	if errEnv := s.requireRead(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	wfFilter := strings.TrimSpace(workflowID)
	if wfFilter != "" && validateStoreIdentifier(wfFilter, "workflow_id") != nil {
		return nil, NewError(ErrorCodeInvalidInput, "invalid workflow_id", corr, http.StatusBadRequest, false)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]WorkflowGraphAuditRecord, 0)
	for _, r := range s.audit {
		if r.TenantID != tenantRef {
			continue
		}
		if r.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, r.EnvironmentID) {
			continue
		}
		if wfFilter != "" && r.WorkflowID != wfFilter {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// GetMetrics returns tenant- and environment-partitioned CAP-STD-020 §23 metrics.
func (s *WorkflowGraphService) GetMetrics(ctx context.Context, auth AuthContext, tenantRef, corrID string) (WorkflowGraphMetrics, *ErrorEnvelope) {
	corr, errEnv := s.resolveCorr(corrID)
	if errEnv != nil {
		return WorkflowGraphMetrics{}, errEnv
	}
	if errEnv := s.requireRead(auth, tenantRef, corr); errEnv != nil {
		return WorkflowGraphMetrics{}, errEnv
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var agg WorkflowGraphMetrics
	for k, b := range s.metrics {
		if k.tenantID != tenantRef {
			continue
		}
		if k.envID != "" && !EnvironmentVisibleToCaller(auth, k.envID) {
			continue
		}
		agg.InvalidCycleCount += b.InvalidCycleCount
		agg.UnreachableCandidateCount += b.UnreachableCandidateCount
		agg.OrphanRefCount += b.OrphanRefCount
		agg.TotalValidations += b.TotalValidations
		agg.GraphChangeCount += b.GraphChangeCount
		agg.ProvenanceCompleteCount += b.ProvenanceCompleteCount
		if b.LastValidationDurationMs > agg.LastValidationDurationMs {
			agg.LastValidationDurationMs = b.LastValidationDurationMs
		}
	}
	if agg.GraphChangeCount > 0 {
		agg.ProvenanceCompletenessRatio = float64(agg.ProvenanceCompleteCount) / float64(agg.GraphChangeCount)
	}
	return agg, nil
}
