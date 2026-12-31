package studiocatalog

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func (h *studioHTTPHandler) serveWorkflowGet(
	w http.ResponseWriter,
	r *http.Request,
	ctx context.Context,
	auth AuthContext,
	p string,
	q url.Values,
	corrID, csrfTok, retPath, noticeCode string,
	offline, wantsJSON bool,
) {
	if h.cfg.WorkflowGraphSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "workflow graph surface not configured", corrID, http.StatusNotFound, false))
		return
	}

	if p == "/studio/workflows" {
		stateFilter := WorkflowGraphState(strings.TrimSpace(q.Get("state")))
		queryFilter := strings.TrimSpace(q.Get("q"))
		res, errEnv := h.cfg.WorkflowGraphSvc.ListWorkflowGraphs(ctx, auth, ListWorkflowGraphsRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: auth.EnvironmentID,
			GraphState:    stateFilter,
			Query:         queryFilter,
			ReturnOrigin:  retPath,
			CorrelationID: corrID,
		})
		if errEnv != nil {
			if wantsJSON {
				writeStudioErrorEnvelope(w, errEnv)
				return
			}
			if errEnv.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
				return
			}
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		eff := res.UIState
		if offline {
			eff = "offline"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id":                         auth.TenantID,
				"environment_id":                    auth.EnvironmentID,
				"workflows":                         res.Graphs,
				"total_visible":                     res.TotalVisible,
				"metrics":                           res.Metrics,
				"ui_state":                          eff,
				"is_executable":                     false,
				"nodes_remain_step_definitions":     true,
				"tool_invoke_permissions_inherited": false,
				"layout_contract_excluded":          true,
				"ai_required":                       false,
				"csrf_token":                        csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioWorkflowsListHTML(auth, res, string(stateFilter), queryFilter, eff, corrID, csrfTok, retPath, noticeCode, offline))
		return
	}

	rest := strings.TrimPrefix(p, "/studio/workflows/")
	parts := strings.Split(rest, "/")
	if len(parts) < 1 || len(parts) > 2 {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid workflow path", corrID, http.StatusBadRequest, false))
		return
	}
	workflowID := parts[0]
	if validateStoreIdentifier(workflowID, "workflow_id") != nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid workflow_id", corrID, http.StatusBadRequest, false))
		return
	}
	verParam := strings.TrimSpace(q.Get("version"))
	if len(parts) == 2 {
		pathVer := strings.TrimSpace(parts[1])
		if !isStrictPinnedSkillSemVer(pathVer) {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid workflow version segment", corrID, http.StatusBadRequest, false))
			return
		}
		if verParam != "" && verParam != pathVer {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "conflicting workflow version in path and query", corrID, http.StatusBadRequest, false))
			return
		}
		verParam = pathVer
	}
	insp, errEnv := h.cfg.WorkflowGraphSvc.InspectWorkflowGraph(ctx, auth, InspectWorkflowGraphRequest{
		TenantRef:     auth.TenantID,
		EnvironmentID: auth.EnvironmentID,
		WorkflowID:    workflowID,
		BaseVersion:   verParam,
		ReturnOrigin:  retPath,
		CorrelationID: corrID,
		SkipAudit:     false,
	})
	if errEnv != nil {
		if wantsJSON {
			writeStudioErrorEnvelope(w, errEnv)
			return
		}
		if errEnv.HTTPStatus == http.StatusForbidden {
			writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", errEnv.Message, errEnv.CorrelationID))
			return
		}
		writeStudioErrorEnvelope(w, errEnv)
		return
	}
	eff := insp.Assessment.UIState
	if offline {
		eff = "offline"
	}
	var subRes *SubworkflowListResult
	if h.cfg.SubworkflowSvc != nil {
		if sr, sErr := h.cfg.SubworkflowSvc.ListSubworkflowReferences(ctx, auth, ListSubworkflowReferencesRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     auth.EnvironmentID,
			ParentWorkflowID:  insp.Graph.WorkflowID,
			ParentBaseVersion: insp.Graph.BaseVersion,
			ReturnOrigin:      retPath,
			CorrelationID:     corrID,
			SkipAudit:         true,
		}); sErr == nil {
			subRes = sr
		}
	}
	if wantsJSON {
		payload := map[string]any{
			"tenant_id":                         auth.TenantID,
			"environment_id":                    auth.EnvironmentID,
			"workflow_graph":                    insp.Graph,
			"versions":                          insp.Versions,
			"assessment":                        insp.Assessment,
			"audit_trail":                       insp.AuditTrail,
			"metrics":                           insp.Metrics,
			"return_origin":                     insp.ReturnOrigin,
			"ui_state":                          eff,
			"is_executable":                     false,
			"nodes_remain_step_definitions":     true,
			"tool_invoke_permissions_inherited": false,
			"layout_contract_excluded":          true,
			"ai_required":                       false,
			"csrf_token":                        csrfTok,
		}
		if subRes != nil {
			payload["subworkflow_references"] = subRes.References
			payload["subworkflow_assessments"] = subRes.Assessments
			payload["subworkflow_consumers"] = subRes.InboundConsumers
			payload["subworkflow_contract"] = subRes.Contract
			payload["subworkflow_metrics"] = subRes.Metrics
		}
		writeStudioJSON(w, http.StatusOK, payload)
		return
	}
	writeStudioHTML(w, http.StatusOK, renderStudioWorkflowDetailHTML(auth, insp, subRes, eff, corrID, csrfTok, retPath, noticeCode, offline))
}

func (h *studioHTTPHandler) serveWorkflowPost(w http.ResponseWriter, r *http.Request, p string) {
	if h.cfg.WorkflowGraphSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "workflow graph surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
		return
	}

	switch p {
	case "/studio/workflows/graphs/validate":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			WorkflowID    string `json:"workflow_id"`
			BaseVersion   string `json:"base_version,omitempty"`
			AIEnabled     bool   `json:"ai_enabled,omitempty"`
			ReturnOrigin  string `json:"return_origin,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.WorkflowGraphSvc.ValidateWorkflowGraph(ctx, auth, ValidateWorkflowGraphRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			WorkflowID:    in.WorkflowID,
			BaseVersion:   in.BaseVersion,
			AIEnabled:     in.AIEnabled,
			ReturnOrigin:  in.ReturnOrigin,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backURL := buildStudioRedirectURL(fallback, meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioWorkflowValidationHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/graphs/open-ref":
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			WorkflowID    string `json:"workflow_id"`
			BaseVersion   string `json:"base_version,omitempty"`
			NodeID        string `json:"node_id"`
			ReturnOrigin  string `json:"return_origin,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.WorkflowGraphSvc.OpenNodeReferenceOwner(ctx, auth, OpenNodeReferenceOwnerRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			WorkflowID:    in.WorkflowID,
			BaseVersion:   in.BaseVersion,
			NodeID:        in.NodeID,
			ReturnOrigin:  in.ReturnOrigin,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backURL := buildStudioRedirectURL(fallback, meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioWorkflowOpenRefHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/graphs/create":
		type reqT struct {
			EnvironmentID string                    `json:"environment_id,omitempty"`
			WorkflowID    string                    `json:"workflow_id"`
			Name          string                    `json:"name"`
			DisplayName   string                    `json:"display_name,omitempty"`
			Description   string                    `json:"description,omitempty"`
			BaseVersion   string                    `json:"base_version,omitempty"`
			Owner         *Owner                    `json:"owner,omitempty"`
			OwnerID       string                    `json:"owner_id,omitempty"`
			OwnerName     string                    `json:"owner_name,omitempty"`
			OwnerType     string                    `json:"owner_type,omitempty"`
			Nodes         []WorkflowStepNode        `json:"nodes,omitempty"`
			Edges         []WorkflowDependencyEdge  `json:"edges,omitempty"`
			Groups        []WorkflowNodeGroup       `json:"groups,omitempty"`
			Annotations   []WorkflowGraphAnnotation `json:"annotations,omitempty"`
			Reason        string                    `json:"reason"`
			ReturnOrigin  string                    `json:"return_origin,omitempty"`
			CorrelationID string                    `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, "/studio/workflows")
			return
		}
		var owner Owner
		if in.Owner != nil {
			owner = *in.Owner
		} else if strings.TrimSpace(in.OwnerID) != "" {
			owner = Owner{
				OwnerID:     strings.TrimSpace(in.OwnerID),
				OwnerName:   strings.TrimSpace(in.OwnerName),
				OwnerType:   strings.TrimSpace(in.OwnerType),
				DisplayName: strings.TrimSpace(in.OwnerName),
			}
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.CreateWorkflowGraph(ctx, auth, CreateWorkflowGraphRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: envID,
			WorkflowID:    in.WorkflowID,
			Name:          in.Name,
			DisplayName:   in.DisplayName,
			Description:   in.Description,
			BaseVersion:   in.BaseVersion,
			Owner:         owner,
			Nodes:         in.Nodes,
			Edges:         in.Edges,
			Groups:        in.Groups,
			Annotations:   in.Annotations,
			Reason:        in.Reason,
			ReturnOrigin:  in.ReturnOrigin,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/workflows")
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-graph-created")

	case "/studio/workflows/graphs/update":
		type reqT struct {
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
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.UpdateWorkflowGraph(ctx, auth, UpdateWorkflowGraphRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			DisplayName:      in.DisplayName,
			Description:      in.Description,
			Nodes:            in.Nodes,
			Edges:            in.Edges,
			Groups:           in.Groups,
			Annotations:      in.Annotations,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-graph-updated")

	case "/studio/workflows/graphs/nodes/add":
		type reqT struct {
			EnvironmentID       string            `json:"environment_id,omitempty"`
			WorkflowID          string            `json:"workflow_id"`
			ExpectedRevision    uint64            `json:"expected_revision"`
			Node                *WorkflowStepNode `json:"node,omitempty"`
			NodeID              string            `json:"node_id,omitempty"`
			Kind                WorkflowNodeKind  `json:"kind,omitempty"`
			Label               string            `json:"label,omitempty"`
			Description         string            `json:"description,omitempty"`
			RefID               string            `json:"ref_id,omitempty"`
			PinnedVersion       string            `json:"pinned_version,omitempty"`
			IsStartCandidate    bool              `json:"is_start_candidate,omitempty"`
			IsTerminalCandidate bool              `json:"is_terminal_candidate,omitempty"`
			Disabled            bool              `json:"disabled,omitempty"`
			DisabledReason      string            `json:"disabled_reason,omitempty"`
			GroupID             string            `json:"group_id,omitempty"`
			OrderHint           int               `json:"order_hint,omitempty"`
			Annotations         []string          `json:"annotations,omitempty"`
			Reason              string            `json:"reason"`
			ReturnOrigin        string            `json:"return_origin,omitempty"`
			CorrelationID       string            `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		var node WorkflowStepNode
		if in.Node != nil {
			node = *in.Node
		} else {
			node = WorkflowStepNode{
				NodeID:              in.NodeID,
				Kind:                in.Kind,
				Label:               in.Label,
				Description:         in.Description,
				IsStartCandidate:    in.IsStartCandidate,
				IsTerminalCandidate: in.IsTerminalCandidate,
				Disabled:            in.Disabled,
				DisabledReason:      in.DisabledReason,
				GroupID:             in.GroupID,
				OrderHint:           in.OrderHint,
				Annotations:         in.Annotations,
			}
			if strings.TrimSpace(in.RefID) != "" {
				node.Reference = &WorkflowStepNodeRef{
					Kind:          in.Kind,
					RefID:         strings.TrimSpace(in.RefID),
					PinnedVersion: strings.TrimSpace(in.PinnedVersion),
					OwnerProduct:  "CMDR Studio",
				}
			}
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.AddStepNode(ctx, auth, AddWorkflowStepNodeRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			Node:             node,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-node-added")

	case "/studio/workflows/graphs/nodes/remove":
		type reqT struct {
			EnvironmentID    string `json:"environment_id,omitempty"`
			WorkflowID       string `json:"workflow_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			NodeID           string `json:"node_id"`
			Reason           string `json:"reason"`
			ReturnOrigin     string `json:"return_origin,omitempty"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.RemoveStepNode(ctx, auth, RemoveWorkflowStepNodeRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			NodeID:           in.NodeID,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-node-removed")

	case "/studio/workflows/graphs/nodes/disable":
		type reqT struct {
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
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.SetNodeDisabled(ctx, auth, SetWorkflowNodeDisabledRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			NodeID:           in.NodeID,
			Disabled:         in.Disabled,
			DisabledReason:   in.DisabledReason,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-node-disabled")

	case "/studio/workflows/graphs/edges/add":
		type reqT struct {
			EnvironmentID    string                  `json:"environment_id,omitempty"`
			WorkflowID       string                  `json:"workflow_id"`
			ExpectedRevision uint64                  `json:"expected_revision"`
			Edge             *WorkflowDependencyEdge `json:"edge,omitempty"`
			EdgeID           string                  `json:"edge_id,omitempty"`
			FromNodeID       string                  `json:"from_node_id,omitempty"`
			ToNodeID         string                  `json:"to_node_id,omitempty"`
			Kind             WorkflowEdgeKind        `json:"kind,omitempty"`
			Required         bool                    `json:"required,omitempty"`
			ConditionLabel   string                  `json:"condition_label,omitempty"`
			Disabled         bool                    `json:"disabled,omitempty"`
			Annotation       string                  `json:"annotation,omitempty"`
			Reason           string                  `json:"reason"`
			ReturnOrigin     string                  `json:"return_origin,omitempty"`
			CorrelationID    string                  `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		var edge WorkflowDependencyEdge
		if in.Edge != nil {
			edge = *in.Edge
		} else {
			edge = WorkflowDependencyEdge{
				EdgeID:         in.EdgeID,
				FromNodeID:     in.FromNodeID,
				ToNodeID:       in.ToNodeID,
				Kind:           in.Kind,
				Required:       in.Required,
				ConditionLabel: in.ConditionLabel,
				Disabled:       in.Disabled,
				Annotation:     in.Annotation,
			}
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.AddDependencyEdge(ctx, auth, AddWorkflowDependencyEdgeRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			Edge:             edge,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-edge-added")

	case "/studio/workflows/graphs/edges/remove":
		type reqT struct {
			EnvironmentID    string `json:"environment_id,omitempty"`
			WorkflowID       string `json:"workflow_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			EdgeID           string `json:"edge_id"`
			Reason           string `json:"reason"`
			ReturnOrigin     string `json:"return_origin,omitempty"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.RemoveDependencyEdge(ctx, auth, RemoveWorkflowDependencyEdgeRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			EdgeID:           in.EdgeID,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-edge-removed")

	case "/studio/workflows/graphs/reorder":
		type reqT struct {
			EnvironmentID    string                `json:"environment_id,omitempty"`
			WorkflowID       string                `json:"workflow_id"`
			ExpectedRevision uint64                `json:"expected_revision"`
			Assignments      []StepOrderAssignment `json:"assignments,omitempty"`
			NodeID           string                `json:"node_id,omitempty"`
			OrderHint        int                   `json:"order_hint,omitempty"`
			Reason           string                `json:"reason"`
			ReturnOrigin     string                `json:"return_origin,omitempty"`
			CorrelationID    string                `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		assignments := in.Assignments
		if len(assignments) == 0 && strings.TrimSpace(in.NodeID) != "" {
			assignments = []StepOrderAssignment{{NodeID: strings.TrimSpace(in.NodeID), OrderHint: in.OrderHint}}
		}
		rec, assessment, errEnv := h.cfg.WorkflowGraphSvc.ReorderSteps(ctx, auth, ReorderWorkflowStepsRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			Assignments:      assignments,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = rec.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"workflow_graph": rec,
			"assessment":     assessment,
		}, "/studio/workflows/"+url.PathEscape(rec.WorkflowID), "workflow-graph-reordered")

	case "/studio/workflows/graphs/supersede":
		type reqT struct {
			EnvironmentID    string `json:"environment_id,omitempty"`
			WorkflowID       string `json:"workflow_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			NewBaseVersion   string `json:"new_base_version"`
			Reason           string `json:"reason"`
			ReturnOrigin     string `json:"return_origin,omitempty"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := "/studio/workflows"
		if validateStoreIdentifier(in.WorkflowID, "workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.WorkflowID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		sup, next, errEnv := h.cfg.WorkflowGraphSvc.SupersedeWorkflowGraph(ctx, auth, SupersedeWorkflowGraphRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    envID,
			WorkflowID:       in.WorkflowID,
			ExpectedRevision: in.ExpectedRevision,
			NewBaseVersion:   in.NewBaseVersion,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = next.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"superseded_graph": sup,
			"next_draft":       next,
		}, "/studio/workflows/"+url.PathEscape(next.WorkflowID), "workflow-graph-superseded")
	}
}

// -------------------------------------------------------------------------
// HTML Rendering (STD-WFL-001 Workflow Graph List, Detail & Validation Views)
// -------------------------------------------------------------------------

func renderStudioWorkflowsListHTML(
	auth AuthContext,
	res *ListWorkflowGraphsResult,
	stateFilter, queryFilter, uiState, corrID, csrfTok, retPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Workflows (STD-WFL-001)", "", retPath))
	b.WriteString(`<main data-capability="CAP-STD-020" data-ui-state="` + escStudio(uiState) + `" data-ai-required="false" data-is-executable="false" data-layout-excluded="true">`)
	b.WriteString(`<h1>CMDR Studio — Workflow Steps, Nodes &amp; Dependency Graphs (CAP-STD-020)</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	if offline {
		b.WriteString(`<section data-offline-banner="true" role="status"><p>Offline mode active: read-only inspection &amp; static graph validation remain available; Class 2 edits are blocked.</p></section>`)
	}
	b.WriteString(`<form method="GET" action="/studio/workflows" aria-label="Filter Workflow Graphs">`)
	b.WriteString(`<label>Search <input name="q" value="` + escStudio(queryFilter) + `"></label>`)
	b.WriteString(`<label>Graph State <select name="state"><option value="">All</option>`)
	for _, st := range []WorkflowGraphState{
		WorkflowGraphStateEmpty, WorkflowGraphStateIncomplete, WorkflowGraphStateStructurallyValid,
		WorkflowGraphStateCycleInvalid, WorkflowGraphStateUnreachableCandidate,
		WorkflowGraphStateDisabledPath, WorkflowGraphStateSuperseded,
	} {
		sel := ""
		if string(st) == stateFilter {
			sel = " selected"
		}
		b.WriteString(`<option value="` + escStudio(string(st)) + `"` + sel + `>` + escStudio(string(st)) + `</option>`)
	}
	b.WriteString(`</select></label>`)
	if retPath != "" {
		b.WriteString(`<input type="hidden" name="return" value="` + escStudio(retPath) + `">`)
	}
	b.WriteString(`<button type="submit">Filter</button></form>`)

	if res != nil {
		b.WriteString(`<section aria-label="Workflow Graph Metrics">`)
		b.WriteString(`<p>Visible Graphs: ` + fmt.Sprintf("%d", res.TotalVisible) +
			` | Invalid Cycles Detected: ` + fmt.Sprintf("%d", res.Metrics.InvalidCycleCount) +
			` | Unreachable Candidates: ` + fmt.Sprintf("%d", res.Metrics.UnreachableCandidateCount) +
			` | Orphan Refs: ` + fmt.Sprintf("%d", res.Metrics.OrphanRefCount) +
			` | Validations: ` + fmt.Sprintf("%d", res.Metrics.TotalValidations) + `</p></section>`)
		if len(res.Graphs) == 0 {
			b.WriteString(`<p data-empty="true">No Workflow graphs match the current filter.</p>`)
		} else {
			b.WriteString(`<table><thead><tr><th>Workflow</th><th>Base Version</th><th>Graph State</th><th>Nodes / Edges</th><th>Owner</th><th>Revision</th></tr></thead><tbody>`)
			for _, g := range res.Graphs {
				if g == nil {
					continue
				}
				href := "/studio/workflows/" + url.PathEscape(g.WorkflowID)
				if retPath != "" {
					href += "?return=" + url.QueryEscape(retPath)
				}
				b.WriteString(`<tr data-graph-state="` + escStudio(string(g.GraphState)) + `">`)
				b.WriteString(`<td><a href="` + escStudio(href) + `">` + escStudio(g.DisplayName) + ` (` + escStudio(g.WorkflowID) + `)</a></td>`)
				b.WriteString(`<td>` + escStudio(g.BaseVersion) + `</td>`)
				b.WriteString(`<td>` + escStudio(string(g.GraphState)) + `</td>`)
				b.WriteString(`<td>` + fmt.Sprintf("%d nodes / %d edges", len(g.Nodes), len(g.Edges)) + `</td>`)
				b.WriteString(`<td>` + escStudio(g.Owner.DisplayName) + `</td>`)
				b.WriteString(`<td>` + fmt.Sprintf("%d", g.Revision) + `</td>`)
				b.WriteString(`</tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
	}

	if auth.HasPermission(PermStudioWorkflowManage) {
		dis := studioDisabledAttr(offline)
		b.WriteString(`<h2>Create Draft Workflow Graph (AI-Off Manual Authoring)</h2>`)
		b.WriteString(`<form method="POST" action="/studio/workflows/graphs/create" data-form="workflow-graph-create">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", "", ""))
		if auth.EnvironmentID != "" {
			b.WriteString(`<input type="hidden" name="environment_id" value="` + escStudio(auth.EnvironmentID) + `">`)
		}
		b.WriteString(`<label>Workflow ID <input name="workflow_id" required></label>`)
		b.WriteString(`<label>Name <input name="name" required></label>`)
		b.WriteString(`<label>Display Name <input name="display_name"></label>`)
		b.WriteString(`<label>Base SemVer <input name="base_version" value="1.0.0"></label>`)
		b.WriteString(`<label>Owner ID <input name="owner_id" value="` + escStudio(auth.PrincipalID) + `"></label>`)
		b.WriteString(`<label>Owner Name <input name="owner_name" value="` + escStudio(auth.PrincipalID) + `"></label>`)
		b.WriteString(`<label>Owner Type <select name="owner_type"><option value="user">user</option><option value="team">team</option></select></label>`)
		b.WriteString(`<label>Reason <input name="reason" value="Create draft workflow graph" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Create Workflow Graph</button></form>`)
	}
	b.WriteString(`<p><small>correlation_id: ` + escStudio(corrID) + ` | deterministic-ai-off: true | layout-excluded: true</small></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Workflows (CAP-STD-020)", b.String())
}

func renderStudioWorkflowDetailHTML(
	auth AuthContext,
	insp *WorkflowGraphInspectResult,
	subRes *SubworkflowListResult,
	uiState, corrID, csrfTok, retPath, noticeCode string,
	offline bool,
) string {
	g := insp.Graph
	a := insp.Assessment
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Workflow Detail (STD-WFL-001)", g.WorkflowID+"@"+g.BaseVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-020" data-workflow-id="` + escStudio(g.WorkflowID) + `" data-graph-state="` + escStudio(string(a.GraphState)) + `" data-ui-state="` + escStudio(uiState) + `" data-nodes-remain-step-definitions="true" data-is-executable="false">`)
	b.WriteString(`<h1>` + escStudio(g.DisplayName) + ` (` + escStudio(g.WorkflowID) + `@` + escStudio(g.BaseVersion) + `)</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(`<section aria-label="Graph Summary">`)
	b.WriteString(`<p>State: <strong>` + escStudio(string(a.GraphState)) + `</strong> | Lifecycle: ` + escStudio(string(g.LifecycleState)) +
		` | Revision: ` + fmt.Sprintf("%d", g.Revision) +
		` | Ready: ` + fmt.Sprintf("%t", a.ReadyForDownstream) +
		` | Readiness Blocked: ` + fmt.Sprintf("%t", a.ReadinessBlocked) +
		` | Graph Hash: <code>` + escStudio(g.GraphHash) + `</code></p>`)
	b.WriteString(`<p>Start Nodes: ` + escStudio(strings.Join(a.StartNodeIDs, ", ")) +
		` | Terminal Nodes: ` + escStudio(strings.Join(a.TerminalNodeIDs, ", ")) +
		` | Topological Order: ` + escStudio(strings.Join(a.TopologicalOrder, " -> ")) + `</p>`)
	if len(insp.Versions) > 1 {
		b.WriteString(`<p>Versions: `)
		for i, v := range insp.Versions {
			if i > 0 {
				b.WriteString(` | `)
			}
			href := "/studio/workflows/" + url.PathEscape(g.WorkflowID) + "?version=" + url.QueryEscape(v)
			if retPath != "" {
				href += "&return=" + url.QueryEscape(retPath)
			}
			b.WriteString(`<a href="` + escStudio(href) + `">` + escStudio(v) + `</a>`)
		}
		b.WriteString(`</p>`)
	}
	b.WriteString(`</section>`)

	if len(a.Cycles) > 0 || len(a.CycleNodeIDs) > 0 {
		b.WriteString(`<section data-cycle-findings="true" role="alert"><h2>Cycle Findings (Readiness Blocked)</h2>`)
		b.WriteString(`<p>Cycle Nodes: ` + escStudio(strings.Join(a.CycleNodeIDs, ", ")) + ` | Cycle Edges: ` + escStudio(strings.Join(a.CycleEdgeIDs, ", ")) + `</p></section>`)
	}
	if len(a.UnreachableNodeIDs) > 0 || len(a.OrphanNodeIDs) > 0 || len(a.MissingEndpointEdgeIDs) > 0 || len(a.ConflictingOrderEdgeIDs) > 0 {
		b.WriteString(`<section data-structural-findings="true"><h2>Structural Findings</h2><ul>`)
		if len(a.UnreachableNodeIDs) > 0 {
			b.WriteString(`<li>Unreachable candidates: ` + escStudio(strings.Join(a.UnreachableNodeIDs, ", ")) + `</li>`)
		}
		if len(a.OrphanNodeIDs) > 0 {
			b.WriteString(`<li>Orphan nodes: ` + escStudio(strings.Join(a.OrphanNodeIDs, ", ")) + `</li>`)
		}
		if len(a.MissingEndpointEdgeIDs) > 0 {
			b.WriteString(`<li>Missing-endpoint edges: ` + escStudio(strings.Join(a.MissingEndpointEdgeIDs, ", ")) + `</li>`)
		}
		if len(a.ConflictingOrderEdgeIDs) > 0 {
			b.WriteString(`<li>Conflicting-order edges: ` + escStudio(strings.Join(a.ConflictingOrderEdgeIDs, ", ")) + `</li>`)
		}
		b.WriteString(`</ul></section>`)
	}

	b.WriteString(`<h2>Step Nodes (Step Definitions — Referenced Assets Retain Ownership)</h2>`)
	b.WriteString(`<table><thead><tr><th>Node ID</th><th>Kind</th><th>Label</th><th>Referenced Asset</th><th>Order Hint</th><th>Disabled</th><th>Status</th></tr></thead><tbody>`)
	refByNode := make(map[string]WorkflowNodeRefFinding, len(a.ReferenceFindings))
	for _, rf := range a.ReferenceFindings {
		refByNode[rf.NodeID] = rf
	}
	wfSelfReturn := workflowDetailReturnPath(g.WorkflowID, g.BaseVersion)
	for _, n := range g.Nodes {
		rf := refByNode[n.NodeID]
		refDisp := "local"
		if n.Reference != nil {
			refDisp = string(n.Reference.Kind) + ":" + n.Reference.RefID
			if n.Reference.PinnedVersion != "" {
				refDisp += "@" + n.Reference.PinnedVersion
			}
		}
		b.WriteString(`<tr data-node-id="` + escStudio(n.NodeID) + `" data-step-definition="true">`)
		b.WriteString(`<td>` + escStudio(n.NodeID) + `</td><td>` + escStudio(string(n.Kind)) + `</td><td>` + escStudio(n.Label) + `</td>`)
		if rf.OwnerRoute != "" && rf.Status != "forbidden" {
			ownerHref := appendStudioReturnParam(rf.OwnerRoute, wfSelfReturn)
			b.WriteString(`<td><a data-node-owner-link="true" href="` + escStudio(ownerHref) + `">` + escStudio(refDisp) + `</a></td>`)
		} else {
			b.WriteString(`<td>` + escStudio(refDisp) + `</td>`)
		}
		b.WriteString(`<td>` + fmt.Sprintf("%d", n.OrderHint) + `</td><td>` + fmt.Sprintf("%t", n.Disabled) + `</td><td>` + escStudio(rf.Status) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table>`)

	b.WriteString(`<h2>Dependency Edges</h2><table><thead><tr><th>Edge ID</th><th>From</th><th>To</th><th>Kind</th><th>Required</th><th>Disabled</th></tr></thead><tbody>`)
	for _, e := range g.Edges {
		b.WriteString(`<tr data-edge-id="` + escStudio(e.EdgeID) + `"><td>` + escStudio(e.EdgeID) + `</td><td>` + escStudio(e.FromNodeID) + `</td><td>` + escStudio(e.ToNodeID) + `</td><td>` + escStudio(string(e.Kind)) + `</td><td>` + fmt.Sprintf("%t", e.Required) + `</td><td>` + fmt.Sprintf("%t", e.Disabled) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table>`)

	// Class 1 static validation & owner-reference navigation forms (always allowed offline & with read perms)
	b.WriteString(`<h2>Static Graph Validation (Class 1, Deterministic AI-Off)</h2>`)
	b.WriteString(`<form method="POST" action="/studio/workflows/graphs/validate" data-form="workflow-graph-validate">`)
	b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
	b.WriteString(`<input type="hidden" name="workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
	b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(g.BaseVersion) + `">`)
	b.WriteString(`<button type="submit">Run Static Graph Validation</button></form>`)
	if len(g.Nodes) > 0 {
		b.WriteString(`<form method="POST" action="/studio/workflows/graphs/open-ref" data-form="workflow-node-open-ref">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
		b.WriteString(`<input type="hidden" name="workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
		b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(g.BaseVersion) + `">`)
		b.WriteString(`<label>Inspect Referenced Asset Owner <select name="node_id">`)
		for _, n := range g.Nodes {
			b.WriteString(`<option value="` + escStudio(n.NodeID) + `">` + escStudio(n.NodeID) + ` (` + escStudio(string(n.Kind)) + `)</option>`)
		}
		b.WriteString(`</select></label><button type="submit">Open Referenced Asset Owner</button></form>`)
	}

	if auth.HasPermission(PermStudioWorkflowManage) && g.LifecycleState != LifecycleStateSuperseded {
		dis := studioDisabledAttr(offline)
		writeDraftHidden := func() {
			b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
			b.WriteString(`<input type="hidden" name="workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", g.Revision) + `">`)
			if g.EnvironmentID != "" {
				b.WriteString(`<input type="hidden" name="environment_id" value="` + escStudio(g.EnvironmentID) + `">`)
			}
		}
		b.WriteString(`<h2>Edit Draft Graph (Class 2, AI-Off Manual Editing)</h2>`)
		b.WriteString(`<form method="POST" action="/studio/workflows/graphs/nodes/add" data-form="workflow-node-add">`)
		writeDraftHidden()
		b.WriteString(`<label>Node ID <input name="node_id" required></label>`)
		b.WriteString(`<label>Kind <select name="kind"><option value="tool">tool</option><option value="skill">skill</option><option value="human-gate">human-gate</option><option value="subworkflow">subworkflow</option><option value="condition">condition</option></select></label>`)
		b.WriteString(`<label>Label <input name="label" required></label>`)
		b.WriteString(`<label>Ref ID <input name="ref_id"></label>`)
		b.WriteString(`<label>Pinned Version <input name="pinned_version"></label>`)
		b.WriteString(`<label>Order Hint <input name="order_hint" value="1"></label>`)
		b.WriteString(`<label>Reason <input name="reason" value="Add step node" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Add Step Node</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/workflows/graphs/edges/add" data-form="workflow-edge-add">`)
		writeDraftHidden()
		b.WriteString(`<label>Edge ID <input name="edge_id" required></label>`)
		b.WriteString(`<label>From Node <input name="from_node_id" required></label>`)
		b.WriteString(`<label>To Node <input name="to_node_id" required></label>`)
		b.WriteString(`<label>Kind <select name="kind"><option value="required">required</option><option value="optional">optional</option><option value="conditional">conditional</option></select></label>`)
		b.WriteString(`<label>Reason <input name="reason" value="Add dependency edge" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Add Dependency Edge</button></form>`)

		if len(g.Nodes) > 0 {
			b.WriteString(`<form method="POST" action="/studio/workflows/graphs/nodes/disable" data-form="workflow-node-disable">`)
			writeDraftHidden()
			b.WriteString(`<label>Node <select name="node_id">`)
			for _, n := range g.Nodes {
				b.WriteString(`<option value="` + escStudio(n.NodeID) + `">` + escStudio(n.NodeID) + `</option>`)
			}
			b.WriteString(`</select></label>`)
			b.WriteString(`<label>Disabled <select name="disabled"><option value="true">Disable</option><option value="false">Re-enable</option></select></label>`)
			b.WriteString(`<label>Disabled Reason <input name="disabled_reason"></label>`)
			b.WriteString(`<label>Reason <input name="reason" value="Update step disabled state" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Update Step Disabled State</button></form>`)

			b.WriteString(`<form method="POST" action="/studio/workflows/graphs/reorder" data-form="workflow-graph-reorder">`)
			writeDraftHidden()
			b.WriteString(`<label>Node <select name="node_id">`)
			for _, n := range g.Nodes {
				b.WriteString(`<option value="` + escStudio(n.NodeID) + `">` + escStudio(n.NodeID) + `</option>`)
			}
			b.WriteString(`</select></label>`)
			b.WriteString(`<label>Order Hint <input name="order_hint" value="1" required></label>`)
			b.WriteString(`<label>Reason <input name="reason" value="Reorder step node" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Reorder Step</button></form>`)

			b.WriteString(`<form method="POST" action="/studio/workflows/graphs/nodes/remove" data-form="workflow-node-remove">`)
			writeDraftHidden()
			b.WriteString(`<label>Remove Node <select name="node_id">`)
			for _, n := range g.Nodes {
				b.WriteString(`<option value="` + escStudio(n.NodeID) + `">` + escStudio(n.NodeID) + `</option>`)
			}
			b.WriteString(`</select></label>`)
			b.WriteString(`<label>Reason <input name="reason" value="Remove step node" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Remove Step Node</button></form>`)
		}

		if len(g.Edges) > 0 {
			b.WriteString(`<form method="POST" action="/studio/workflows/graphs/edges/remove" data-form="workflow-edge-remove">`)
			writeDraftHidden()
			b.WriteString(`<label>Remove Edge <select name="edge_id">`)
			for _, e := range g.Edges {
				b.WriteString(`<option value="` + escStudio(e.EdgeID) + `">` + escStudio(e.EdgeID) + ` (` + escStudio(e.FromNodeID) + ` -&gt; ` + escStudio(e.ToNodeID) + `)</option>`)
			}
			b.WriteString(`</select></label>`)
			b.WriteString(`<label>Reason <input name="reason" value="Remove dependency edge" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Remove Dependency Edge</button></form>`)
		}

		b.WriteString(`<form method="POST" action="/studio/workflows/graphs/supersede" data-form="workflow-graph-supersede">`)
		writeDraftHidden()
		b.WriteString(`<label>New Base SemVer <input name="new_base_version" required></label>`)
		b.WriteString(`<label>Reason <input name="reason" value="Supersede workflow graph version" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Supersede Workflow Graph</button></form>`)
	}
	b.WriteString(renderStudioSubworkflowSectionHTML(auth, g, subRes, csrfTok, retPath, offline))
	b.WriteString(`<p><small>correlation_id: ` + escStudio(corrID) + ` | audit records: ` + fmt.Sprintf("%d", len(insp.AuditTrail)) + `</small></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Workflow "+g.WorkflowID, b.String())
}

func renderStudioWorkflowValidationHTML(auth AuthContext, res *WorkflowGraphValidationAssessment, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Workflow Graph Validation (CAP-STD-020)", res.WorkflowID+"@"+res.BaseVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-020" data-validation-report="true" data-graph-state="` + escStudio(string(res.GraphState)) + `" data-ai-required="false" data-is-executable="false">`)
	b.WriteString(`<h1>Static Workflow Graph Validation — ` + escStudio(res.WorkflowID) + `@` + escStudio(res.BaseVersion) + `</h1>`)
	b.WriteString(`<p>State: <strong>` + escStudio(string(res.GraphState)) + `</strong> | Ready: ` + fmt.Sprintf("%t", res.ReadyForDownstream) +
		` | Blocked: ` + fmt.Sprintf("%t", res.ReadinessBlocked) + ` | Duration: ` + fmt.Sprintf("%d", res.ValidationDurationMs) + `ms</p>`)
	if len(res.CycleNodeIDs) > 0 || len(res.CycleEdgeIDs) > 0 {
		b.WriteString(`<section data-cycle-findings="true" role="alert"><h2>Cycles Detected</h2><p>Nodes: ` + escStudio(strings.Join(res.CycleNodeIDs, ", ")) +
			` | Edges: ` + escStudio(strings.Join(res.CycleEdgeIDs, ", ")) + `</p></section>`)
	}
	if len(res.BlockReasons) > 0 {
		b.WriteString(`<ul>`)
		for _, r := range res.BlockReasons {
			b.WriteString(`<li>` + escStudio(r) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Workflow Graph</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Workflow Validation", b.String())
}

func appendStudioReturnParam(route, returnOrigin string) string {
	ret := strings.TrimSpace(returnOrigin)
	if route == "" || !isSyntacticallySafeStudioReturnPath(ret) {
		return route
	}
	sep := "?"
	if strings.Contains(route, "?") {
		sep = "&"
	}
	return route + sep + "return=" + url.QueryEscape(ret)
}

func renderStudioWorkflowOpenRefHTML(auth AuthContext, res *OpenNodeReferenceOwnerResult, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Open Node Reference Owner (CAP-STD-020)", res.WorkflowID+"#"+res.NodeID, retPath))
	b.WriteString(`<main data-capability="CAP-STD-020" data-open-ref="true" data-node-is-step-definition="true">`)
	b.WriteString(`<h1>Node Reference Owner — ` + escStudio(res.NodeID) + ` (` + escStudio(string(res.Kind)) + `)</h1>`)
	b.WriteString(`<p>Referenced Asset: <code>` + escStudio(res.RefID) + `</code> (` + escStudio(res.PinnedVersion) + `) | Owner Product: ` + escStudio(res.OwnerProduct) + `</p>`)
	ownerHref := appendStudioReturnParam(res.OwnerSurfaceRoute, res.ReturnOrigin)
	b.WriteString(`<p><a data-owner-surface="true" href="` + escStudio(ownerHref) + `">Open Owner Surface (` + escStudio(res.OwnerSurfaceRoute) + `)</a></p>`)
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Workflow Graph</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Node Reference Owner", b.String())
}
