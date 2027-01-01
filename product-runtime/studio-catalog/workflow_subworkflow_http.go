package studiocatalog

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// -------------------------------------------------------------------------
// CAP-STD-024 HTTP / HTML / PRG Handlers & Panels (/studio/workflows/subworkflows/*)
// -------------------------------------------------------------------------

func (h *studioHTTPHandler) serveSubworkflowPost(w http.ResponseWriter, r *http.Request, p string) {
	if h.cfg.SubworkflowSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "subworkflow composition surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
		return
	}

	switch p {
	case "/studio/workflows/subworkflows/inspect":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			ParentWorkflowID  string `json:"parent_workflow_id,omitempty"`
			ParentBaseVersion string `json:"parent_base_version,omitempty"`
			ReferenceID       string `json:"reference_id"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.InspectSubworkflowReference(ctx, auth, InspectSubworkflowReferenceRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			ReferenceID:   in.ReferenceID,
			ReturnOrigin:  in.ReturnOrigin,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backPath := "/studio/workflows/" + url.PathEscape(res.Reference.ParentWorkflowID)
			meta.version = res.Reference.ParentBaseVersion
			backURL := buildStudioRedirectURL(backPath, meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSubworkflowInspectHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/subworkflows/list":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			ParentWorkflowID  string `json:"parent_workflow_id"`
			ParentBaseVersion string `json:"parent_base_version,omitempty"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.ListSubworkflowReferences(ctx, auth, ListSubworkflowReferencesRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     reqEnv,
			ParentWorkflowID:  in.ParentWorkflowID,
			ParentBaseVersion: in.ParentBaseVersion,
			ReturnOrigin:      in.ReturnOrigin,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.ParentBaseVersion
			backURL := buildStudioRedirectURL("/studio/workflows/"+url.PathEscape(res.ParentWorkflowID), meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSubworkflowListInlineHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/subworkflows/candidates":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			ParentWorkflowID  string `json:"parent_workflow_id"`
			ParentBaseVersion string `json:"parent_base_version,omitempty"`
			Query             string `json:"query,omitempty"`
			VersionConstraint string `json:"version_constraint,omitempty"`
			IncludeDeprecated bool   `json:"include_deprecated,omitempty"`
			AIEnabled         bool   `json:"ai_enabled,omitempty"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.SelectReusableSubworkflows(ctx, auth, SelectReusableSubworkflowsRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     reqEnv,
			ParentWorkflowID:  in.ParentWorkflowID,
			ParentBaseVersion: in.ParentBaseVersion,
			Query:             in.Query,
			VersionConstraint: in.VersionConstraint,
			IncludeDeprecated: in.IncludeDeprecated,
			AIEnabled:         in.AIEnabled,
			ReturnOrigin:      in.ReturnOrigin,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.ParentBaseVersion
			backURL := buildStudioRedirectURL("/studio/workflows/"+url.PathEscape(res.ParentWorkflowID), meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSubworkflowCandidatesHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/subworkflows/validate":
		type reqT struct {
			EnvironmentID           string                         `json:"environment_id,omitempty"`
			ReferenceID             string                         `json:"reference_id,omitempty"`
			ParentWorkflowID        string                         `json:"parent_workflow_id,omitempty"`
			ParentBaseVersion       string                         `json:"parent_base_version,omitempty"`
			StepNodeID              string                         `json:"step_node_id,omitempty"`
			ReferencedWorkflowID    string                         `json:"referenced_workflow_id,omitempty"`
			ConstraintMode          VersionConstraintMode          `json:"constraint_mode,omitempty"`
			PinnedVersion           string                         `json:"pinned_version,omitempty"`
			VersionConstraint       string                         `json:"version_constraint,omitempty"`
			InputMappings           []SubworkflowInputMapping      `json:"input_mappings,omitempty"`
			ReturnMappings          []SubworkflowReturnMapping     `json:"return_mappings,omitempty"`
			FailurePropagation      *SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
			FailureMode             FailurePropagationMode         `json:"failure_mode,omitempty"`
			DefaultPropagate        *bool                          `json:"default_propagate,omitempty"`
			PropagatePartialFailure bool                           `json:"propagate_partial_failure,omitempty"`
			EscalationNote          string                         `json:"escalation_note,omitempty"`
			FailureMappings         []SubworkflowFailureMapping    `json:"failure_mappings,omitempty"`
			AcknowledgeDeprecated   bool                           `json:"acknowledge_deprecated,omitempty"`
			MarkedForReview         bool                           `json:"marked_for_review,omitempty"`
			AIEnabled               bool                           `json:"ai_enabled,omitempty"`
			ReturnOrigin            string                         `json:"return_origin,omitempty"`
			CorrelationID           string                         `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		fp := in.FailurePropagation
		if fp == nil && (in.FailureMode != "" || in.DefaultPropagate != nil || in.PropagatePartialFailure || in.EscalationNote != "" || len(in.FailureMappings) > 0) {
			dp := true
			if in.DefaultPropagate != nil {
				dp = *in.DefaultPropagate
			}
			fp = &SubworkflowFailurePropagation{
				Mode:                    in.FailureMode,
				DefaultPropagate:        dp,
				PropagatePartialFailure: in.PropagatePartialFailure,
				EscalationNote:          in.EscalationNote,
				FailureMappings:         in.FailureMappings,
			}
		}
		res, errEnv := h.cfg.SubworkflowSvc.ValidateSubworkflowReference(ctx, auth, ValidateSubworkflowReferenceRequest{
			TenantRef:             auth.TenantID,
			EnvironmentID:         reqEnv,
			ReferenceID:           in.ReferenceID,
			ParentWorkflowID:      in.ParentWorkflowID,
			ParentBaseVersion:     in.ParentBaseVersion,
			StepNodeID:            in.StepNodeID,
			ReferencedWorkflowID:  in.ReferencedWorkflowID,
			ConstraintMode:        in.ConstraintMode,
			PinnedVersion:         in.PinnedVersion,
			VersionConstraint:     in.VersionConstraint,
			InputMappings:         in.InputMappings,
			ReturnMappings:        in.ReturnMappings,
			FailurePropagation:    fp,
			AcknowledgeDeprecated: in.AcknowledgeDeprecated,
			MarkedForReview:       in.MarkedForReview,
			AIEnabled:             in.AIEnabled,
			ReturnOrigin:          in.ReturnOrigin,
			CorrelationID:         in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.ParentBaseVersion
			backURL := buildStudioRedirectURL("/studio/workflows/"+url.PathEscape(res.ParentWorkflowID), meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSubworkflowValidationHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/subworkflows/open-ref":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			ParentWorkflowID  string `json:"parent_workflow_id,omitempty"`
			ParentBaseVersion string `json:"parent_base_version,omitempty"`
			ReferenceID       string `json:"reference_id"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.OpenSubworkflowOwner(ctx, auth, OpenSubworkflowOwnerRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			ReferenceID:   in.ReferenceID,
			ReturnOrigin:  in.ReturnOrigin,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.ParentBaseVersion
			backURL := buildStudioRedirectURL("/studio/workflows/"+url.PathEscape(res.ParentWorkflowID), meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSubworkflowOpenRefHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/workflows/subworkflows/add":
		type reqT struct {
			EnvironmentID           string                         `json:"environment_id,omitempty"`
			ReferenceID             string                         `json:"reference_id,omitempty"`
			ParentWorkflowID        string                         `json:"parent_workflow_id"`
			ParentBaseVersion       string                         `json:"parent_base_version,omitempty"`
			StepNodeID              string                         `json:"step_node_id,omitempty"`
			ReferencedWorkflowID    string                         `json:"referenced_workflow_id"`
			ConstraintMode          VersionConstraintMode          `json:"constraint_mode,omitempty"`
			PinnedVersion           string                         `json:"pinned_version"`
			VersionConstraint       string                         `json:"version_constraint,omitempty"`
			InputMappings           []SubworkflowInputMapping      `json:"input_mappings,omitempty"`
			ReturnMappings          []SubworkflowReturnMapping     `json:"return_mappings,omitempty"`
			FailurePropagation      *SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
			FailureMode             FailurePropagationMode         `json:"failure_mode,omitempty"`
			DefaultPropagate        *bool                          `json:"default_propagate,omitempty"`
			PropagatePartialFailure bool                           `json:"propagate_partial_failure,omitempty"`
			EscalationNote          string                         `json:"escalation_note,omitempty"`
			FailureMappings         []SubworkflowFailureMapping    `json:"failure_mappings,omitempty"`
			AcknowledgeDeprecated   bool                           `json:"acknowledge_deprecated,omitempty"`
			MarkedForReview         bool                           `json:"marked_for_review,omitempty"`
			CopySubworkflow         bool                           `json:"copy_subworkflow,omitempty"`
			AutoUpgrade             bool                           `json:"auto_upgrade,omitempty"`
			Reason                  string                         `json:"reason"`
			ReturnOrigin            string                         `json:"return_origin,omitempty"`
			CorrelationID           string                         `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		var fp SubworkflowFailurePropagation
		if in.FailurePropagation != nil {
			fp = *in.FailurePropagation
		} else if in.FailureMode != "" || in.DefaultPropagate != nil || in.PropagatePartialFailure || in.EscalationNote != "" || len(in.FailureMappings) > 0 {
			dp := true
			if in.DefaultPropagate != nil {
				dp = *in.DefaultPropagate
			}
			fp = SubworkflowFailurePropagation{
				Mode:                    in.FailureMode,
				DefaultPropagate:        dp,
				PropagatePartialFailure: in.PropagatePartialFailure,
				EscalationNote:          in.EscalationNote,
				FailureMappings:         in.FailureMappings,
			}
		}
		res, errEnv := h.cfg.SubworkflowSvc.AddSubworkflowReference(ctx, auth, AddSubworkflowReferenceRequest{
			TenantRef:             auth.TenantID,
			EnvironmentID:         reqEnv,
			ReferenceID:           in.ReferenceID,
			ParentWorkflowID:      in.ParentWorkflowID,
			ParentBaseVersion:     in.ParentBaseVersion,
			StepNodeID:            in.StepNodeID,
			ReferencedWorkflowID:  in.ReferencedWorkflowID,
			ConstraintMode:        in.ConstraintMode,
			PinnedVersion:         in.PinnedVersion,
			VersionConstraint:     in.VersionConstraint,
			InputMappings:         in.InputMappings,
			ReturnMappings:        in.ReturnMappings,
			FailurePropagation:    fp,
			AcknowledgeDeprecated: in.AcknowledgeDeprecated,
			MarkedForReview:       in.MarkedForReview,
			CopySubworkflow:       in.CopySubworkflow,
			AutoUpgrade:           in.AutoUpgrade,
			Reason:                in.Reason,
			ReturnOrigin:          in.ReturnOrigin,
			CorrelationID:         in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.Reference.ParentBaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, res, "/studio/workflows/"+url.PathEscape(res.Reference.ParentWorkflowID), "subworkflow-ref-added")

	case "/studio/workflows/subworkflows/update":
		type reqT struct {
			EnvironmentID           string                         `json:"environment_id,omitempty"`
			ParentWorkflowID        string                         `json:"parent_workflow_id,omitempty"`
			ParentBaseVersion       string                         `json:"parent_base_version,omitempty"`
			ReferenceID             string                         `json:"reference_id"`
			ExpectedRevision        uint64                         `json:"expected_revision"`
			StepNodeID              *string                        `json:"step_node_id,omitempty"`
			ReferencedWorkflowID    string                         `json:"referenced_workflow_id,omitempty"`
			ConstraintMode          VersionConstraintMode          `json:"constraint_mode,omitempty"`
			PinnedVersion           string                         `json:"pinned_version,omitempty"`
			VersionConstraint       *string                        `json:"version_constraint,omitempty"`
			InputMappings           []SubworkflowInputMapping      `json:"input_mappings,omitempty"`
			ClearInputMappings      bool                           `json:"clear_input_mappings,omitempty"`
			ReturnMappings          []SubworkflowReturnMapping     `json:"return_mappings,omitempty"`
			ClearReturnMappings     bool                           `json:"clear_return_mappings,omitempty"`
			FailurePropagation      *SubworkflowFailurePropagation `json:"failure_propagation,omitempty"`
			FailureMode             FailurePropagationMode         `json:"failure_mode,omitempty"`
			DefaultPropagate        *bool                          `json:"default_propagate,omitempty"`
			PropagatePartialFailure *bool                          `json:"propagate_partial_failure,omitempty"`
			EscalationNote          *string                        `json:"escalation_note,omitempty"`
			FailureMappings         []SubworkflowFailureMapping    `json:"failure_mappings,omitempty"`
			ClearFailureMappings    bool                           `json:"clear_failure_mappings,omitempty"`
			AcknowledgeDeprecated   *bool                          `json:"acknowledge_deprecated,omitempty"`
			MarkedForReview         *bool                          `json:"marked_for_review,omitempty"`
			CopySubworkflow         bool                           `json:"copy_subworkflow,omitempty"`
			AutoUpgrade             bool                           `json:"auto_upgrade,omitempty"`
			Reason                  string                         `json:"reason"`
			ReturnOrigin            string                         `json:"return_origin,omitempty"`
			CorrelationID           string                         `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.UpdateSubworkflowReference(ctx, auth, UpdateSubworkflowReferenceRequest{
			TenantRef:               auth.TenantID,
			EnvironmentID:           reqEnv,
			ReferenceID:             in.ReferenceID,
			ExpectedRevision:        in.ExpectedRevision,
			StepNodeID:              in.StepNodeID,
			ReferencedWorkflowID:    in.ReferencedWorkflowID,
			ConstraintMode:          in.ConstraintMode,
			PinnedVersion:           in.PinnedVersion,
			VersionConstraint:       in.VersionConstraint,
			InputMappings:           in.InputMappings,
			ClearInputMappings:      in.ClearInputMappings,
			ReturnMappings:          in.ReturnMappings,
			ClearReturnMappings:     in.ClearReturnMappings,
			FailurePropagation:      in.FailurePropagation,
			FailureMode:             in.FailureMode,
			DefaultPropagate:        in.DefaultPropagate,
			PropagatePartialFailure: in.PropagatePartialFailure,
			EscalationNote:          in.EscalationNote,
			FailureMappings:         in.FailureMappings,
			ClearFailureMappings:    in.ClearFailureMappings,
			AcknowledgeDeprecated:   in.AcknowledgeDeprecated,
			MarkedForReview:         in.MarkedForReview,
			CopySubworkflow:         in.CopySubworkflow,
			AutoUpgrade:             in.AutoUpgrade,
			Reason:                  in.Reason,
			ReturnOrigin:            in.ReturnOrigin,
			CorrelationID:           in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.Reference.ParentBaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, "/studio/workflows/"+url.PathEscape(res.Reference.ParentWorkflowID), "subworkflow-ref-updated")

	case "/studio/workflows/subworkflows/remove":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			ParentWorkflowID  string `json:"parent_workflow_id,omitempty"`
			ParentBaseVersion string `json:"parent_base_version,omitempty"`
			ReferenceID       string `json:"reference_id"`
			ExpectedRevision  uint64 `json:"expected_revision"`
			Reason            string `json:"reason"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.ParentWorkflowID, "parent_workflow_id") == nil {
			fallback = "/studio/workflows/" + url.PathEscape(in.ParentWorkflowID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SubworkflowSvc.RemoveSubworkflowReference(ctx, auth, RemoveSubworkflowReferenceRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    reqEnv,
			ReferenceID:      in.ReferenceID,
			ExpectedRevision: in.ExpectedRevision,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.AuditEvent.ParentBaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, "/studio/workflows/"+url.PathEscape(res.AuditEvent.ParentWorkflowID), "subworkflow-ref-removed")

	case "/studio/workflows/subworkflows/contracts/register":
		type reqT struct {
			EnvironmentID    string                 `json:"environment_id,omitempty"`
			WorkflowID       string                 `json:"workflow_id"`
			BaseVersion      string                 `json:"base_version,omitempty"`
			ExpectedRevision uint64                 `json:"expected_revision,omitempty"`
			Inputs           []SubworkflowParamSpec `json:"inputs,omitempty"`
			Outputs          []SubworkflowParamSpec `json:"outputs,omitempty"`
			FailureModes     []string               `json:"failure_modes,omitempty"`
			Reason           string                 `json:"reason"`
			ReturnOrigin     string                 `json:"return_origin,omitempty"`
			CorrelationID    string                 `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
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
		res, errEnv := h.cfg.SubworkflowSvc.RegisterWorkflowIOContract(ctx, auth, RegisterWorkflowIOContractRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    reqEnv,
			WorkflowID:       in.WorkflowID,
			BaseVersion:      in.BaseVersion,
			ExpectedRevision: in.ExpectedRevision,
			Inputs:           in.Inputs,
			Outputs:          in.Outputs,
			FailureModes:     in.FailureModes,
			Reason:           in.Reason,
			ReturnOrigin:     in.ReturnOrigin,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.Contract.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, "/studio/workflows/"+url.PathEscape(res.Contract.WorkflowID), "subworkflow-contract-registered")

	case "/studio/workflows/subworkflows/contracts/deprecate":
		type reqT struct {
			EnvironmentID       string `json:"environment_id,omitempty"`
			WorkflowID          string `json:"workflow_id"`
			BaseVersion         string `json:"base_version"`
			ExpectedRevision    uint64 `json:"expected_revision,omitempty"`
			SupersededByVersion string `json:"superseded_by_version,omitempty"`
			DeprecationReason   string `json:"deprecation_reason"`
			ReturnOrigin        string `json:"return_origin,omitempty"`
			CorrelationID       string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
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
		res, errEnv := h.cfg.SubworkflowSvc.DeprecateWorkflowIOContract(ctx, auth, DeprecateWorkflowIOContractRequest{
			TenantRef:           auth.TenantID,
			EnvironmentID:       reqEnv,
			WorkflowID:          in.WorkflowID,
			BaseVersion:         in.BaseVersion,
			ExpectedRevision:    in.ExpectedRevision,
			SupersededByVersion: in.SupersededByVersion,
			DeprecationReason:   in.DeprecationReason,
			ReturnOrigin:        in.ReturnOrigin,
			CorrelationID:       in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		meta.version = res.Contract.BaseVersion
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, "/studio/workflows/"+url.PathEscape(res.Contract.WorkflowID), "subworkflow-contract-deprecated")
	}
}

// -------------------------------------------------------------------------
// HTML Rendering (CAP-STD-024 Embedded Workflow Detail Section + Inline Reports)
// -------------------------------------------------------------------------

func renderStudioSubworkflowSectionHTML(
	auth AuthContext,
	g *WorkflowGraphRecord,
	subRes *SubworkflowListResult,
	csrfTok, retPath string,
	offline bool,
) string {
	if g == nil || subRes == nil {
		return ""
	}
	var b strings.Builder
	wfSelfReturn := workflowDetailReturnPath(g.WorkflowID, g.BaseVersion)
	b.WriteString(`<section data-capability="CAP-STD-024" data-subworkflow-section="true" data-reference-only="true" data-no-silent-upgrade="true" data-ai-required="false">`)
	b.WriteString(`<h2>Subworkflow Composition &amp; Reusable Workflow References (CAP-STD-024)</h2>`)
	b.WriteString(`<p>References: ` + fmt.Sprintf("%d", len(subRes.References)) +
		` | Inbound Consumers: ` + fmt.Sprintf("%d", len(subRes.InboundConsumers)) +
		` | Reuse Targets: ` + fmt.Sprintf("%d", subRes.Metrics.SubworkflowReuseCount) +
		` | Exact-Version Ratio: ` + fmt.Sprintf("%.2f", subRes.Metrics.ExactVersionProvenanceRatio) + `</p>`)

	if subRes.Contract != nil {
		b.WriteString(`<div data-workflow-io-contract="true"><p><strong>Workflow I/O Contract:</strong> Lifecycle ` +
			escStudio(string(subRes.Contract.LifecycleState)) +
			` | Rev ` + fmt.Sprintf("%d", subRes.Contract.Revision) +
			` | Inputs: ` + fmt.Sprintf("%d", len(subRes.Contract.Inputs)) +
			` | Outputs: ` + fmt.Sprintf("%d", len(subRes.Contract.Outputs)) +
			` | Failure Modes: ` + escStudio(strings.Join(subRes.Contract.FailureModes, ", ")) + `</p></div>`)
	} else {
		b.WriteString(`<p data-workflow-io-contract="unregistered">No explicit Workflow I/O contract registered for this version yet.</p>`)
	}

	if len(subRes.References) == 0 {
		b.WriteString(`<p data-subworkflow-empty="true">No Subworkflow References configured on this Workflow version.</p>`)
	} else {
		b.WriteString(`<table><thead><tr><th>Reference ID</th><th>Referenced Workflow</th><th>Mode / Constraint</th><th>State</th><th>Readiness Blocked</th><th>Drift / Deprecation</th><th>Rev</th></tr></thead><tbody>`)
		for i, ref := range subRes.References {
			var asm SubworkflowCompatibilityAssessment
			if i < len(subRes.Assessments) {
				asm = subRes.Assessments[i]
			}
			ownerHref := appendStudioReturnParam(workflowDetailReturnPath(ref.ReferencedWorkflowID, ref.PinnedVersion), wfSelfReturn)
			driftTxt := "current"
			if asm.UpdateDrift.DeprecatedReference {
				driftTxt = "deprecated"
				if asm.UpdateDrift.SupersededByVersion != "" {
					driftTxt += " -> " + asm.UpdateDrift.SupersededByVersion
				}
			} else if asm.UpdateDrift.NewerVersionAvailable {
				driftTxt = "newer-available"
				if asm.UpdateDrift.LatestAvailableVersion != "" {
					driftTxt += " (" + asm.UpdateDrift.LatestAvailableVersion + ")"
				}
			}
			modeDisp := string(ref.ConstraintMode)
			if ref.VersionConstraint != "" {
				modeDisp += " (" + ref.VersionConstraint + ")"
			}
			b.WriteString(`<tr data-subworkflow-ref-id="` + escStudio(ref.ReferenceID) + `" data-subworkflow-state="` + escStudio(string(asm.State)) + `">`)
			b.WriteString(`<td>` + escStudio(ref.ReferenceID) + `</td>`)
			b.WriteString(`<td><a data-subworkflow-owner-link="true" href="` + escStudio(ownerHref) + `">` + escStudio(ref.ReferencedWorkflowID) + `@` + escStudio(ref.PinnedVersion) + `</a></td>`)
			b.WriteString(`<td>` + escStudio(modeDisp) + `</td>`)
			b.WriteString(`<td><strong>` + escStudio(string(asm.State)) + `</strong></td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%t", asm.ReadinessBlocked) + `</td>`)
			b.WriteString(`<td>` + escStudio(driftTxt) + `</td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%d", ref.Revision) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table>`)
	}

	if len(subRes.InboundConsumers) > 0 {
		b.WriteString(`<h3>Inbound Subworkflow Consumers (Read-Only)</h3><ul>`)
		for _, c := range subRes.InboundConsumers {
			b.WriteString(`<li>` + escStudio(c.ParentWorkflowID) + `@` + escStudio(c.ParentBaseVersion) + ` (ref ` + escStudio(c.ReferenceID) + `, pinned ` + escStudio(c.PinnedVersion) + `)</li>`)
		}
		b.WriteString(`</ul>`)
	}

	// Class 0 / Class 1 forms (enabled offline)
	b.WriteString(`<h3>Subworkflow Selection &amp; Validation (Class 0/1, Deterministic AI-Off)</h3>`)
	b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/candidates" data-form="subworkflow-candidates">`)
	b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
	b.WriteString(`<input type="hidden" name="parent_workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
	b.WriteString(`<input type="hidden" name="parent_base_version" value="` + escStudio(g.BaseVersion) + `">`)
	b.WriteString(`<label>Search Reusable Workflows <input name="query"></label>`)
	b.WriteString(`<label>Version Constraint <input name="version_constraint" placeholder="^1.0.0"></label>`)
	b.WriteString(`<label>Include Deprecated <select name="include_deprecated"><option value="false">No</option><option value="true">Yes</option></select></label>`)
	b.WriteString(`<button type="submit">Find Reusable Subworkflows (AI Off)</button></form>`)

	if len(subRes.References) > 0 {
		b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/inspect" data-form="subworkflow-inspect">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
		b.WriteString(`<input type="hidden" name="parent_workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
		b.WriteString(`<label>Inspect Reference <select name="reference_id">`)
		for _, ref := range subRes.References {
			b.WriteString(`<option value="` + escStudio(ref.ReferenceID) + `">` + escStudio(ref.ReferenceID) + ` (` + escStudio(ref.ReferencedWorkflowID) + `@` + escStudio(ref.PinnedVersion) + `)</option>`)
		}
		b.WriteString(`</select></label><button type="submit">Inspect Subworkflow Reference</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/validate" data-form="subworkflow-validate">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
		b.WriteString(`<input type="hidden" name="parent_workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
		b.WriteString(`<label>Validate Reference <select name="reference_id">`)
		for _, ref := range subRes.References {
			b.WriteString(`<option value="` + escStudio(ref.ReferenceID) + `">` + escStudio(ref.ReferenceID) + `</option>`)
		}
		b.WriteString(`</select></label><button type="submit">Validate Compatibility &amp; Recursion</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/open-ref" data-form="subworkflow-open-ref">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
		b.WriteString(`<input type="hidden" name="parent_workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
		b.WriteString(`<label>Open Referenced Workflow Owner <select name="reference_id">`)
		for _, ref := range subRes.References {
			b.WriteString(`<option value="` + escStudio(ref.ReferenceID) + `">` + escStudio(ref.ReferenceID) + ` (` + escStudio(ref.ReferencedWorkflowID) + `@` + escStudio(ref.PinnedVersion) + `)</option>`)
		}
		b.WriteString(`</select></label><button type="submit">Open Referenced Workflow Owner</button></form>`)
	}

	// Class 2 forms (disabled offline, hidden when superseded or caller lacks manage)
	if auth.HasPermission(PermStudioWorkflowManage) && g.LifecycleState != LifecycleStateSuperseded {
		dis := studioDisabledAttr(offline)
		writeParentHidden := func() {
			b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
			b.WriteString(`<input type="hidden" name="parent_workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
			b.WriteString(`<input type="hidden" name="parent_base_version" value="` + escStudio(g.BaseVersion) + `">`)
			if g.EnvironmentID != "" {
				b.WriteString(`<input type="hidden" name="environment_id" value="` + escStudio(g.EnvironmentID) + `">`)
			}
		}

		b.WriteString(`<h3>Manage Subworkflow References &amp; Contracts (Class 2)</h3>`)
		b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/add" data-form="subworkflow-add">`)
		writeParentHidden()
		b.WriteString(`<label>Referenced Workflow ID <input name="referenced_workflow_id" required></label>`)
		b.WriteString(`<label>Pinned SemVer <input name="pinned_version" value="1.0.0" required></label>`)
		b.WriteString(`<label>Constraint Mode <select name="constraint_mode"><option value="exact" selected>exact</option><option value="constraint">constraint</option></select></label>`)
		b.WriteString(`<label>Version Constraint <input name="version_constraint" placeholder="optional e.g. ^1.0.0"></label>`)
		b.WriteString(`<label>Step Node ID <input name="step_node_id"></label>`)
		b.WriteString(`<label>Failure Mode <select name="failure_mode"><option value="propagate" selected>propagate</option><option value="map-explicit">map-explicit</option><option value="contain-with-fallback">contain-with-fallback</option></select></label>`)
		b.WriteString(`<label>Default Propagate <select name="default_propagate">` + renderStudioBoolSelectOpts(true) + `</select></label>`)
		b.WriteString(`<label>Propagate Partial Failure <select name="propagate_partial_failure">` + renderStudioBoolSelectOpts(false) + `</select></label>`)
		b.WriteString(`<label>Escalation Note <input name="escalation_note"></label>`)
		renderSubworkflowInputMappingSlotHTML(&b, 0, nil)
		renderSubworkflowReturnMappingSlotHTML(&b, 0, nil)
		renderSubworkflowFailureMappingSlotHTML(&b, 0, nil)
		b.WriteString(`<label>Reason <input name="reason" value="Add subworkflow reference" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Add Subworkflow Reference</button></form>`)

		for _, ref := range subRes.References {
			b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/update" data-form="subworkflow-update">`)
			writeParentHidden()
			b.WriteString(`<input type="hidden" name="reference_id" value="` + escStudio(ref.ReferenceID) + `">`)
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", ref.Revision) + `">`)
			b.WriteString(`<label>Update ` + escStudio(ref.ReferenceID) + ` Pinned Version <input name="pinned_version" value="` + escStudio(ref.PinnedVersion) + `"></label>`)
			ackNoSel, ackYesSel := ` selected`, ``
			if ref.AcknowledgeDeprecated {
				ackNoSel, ackYesSel = ``, ` selected`
			}
			revNoSel, revYesSel := ` selected`, ``
			if ref.MarkedForReview {
				revNoSel, revYesSel = ``, ` selected`
			}
			b.WriteString(`<label>Acknowledge Deprecated <select name="acknowledge_deprecated"><option value="false"` + ackNoSel + `>No</option><option value="true"` + ackYesSel + `>Yes</option></select></label>`)
			b.WriteString(`<label>Marked For Review <select name="marked_for_review"><option value="false"` + revNoSel + `>No</option><option value="true"` + revYesSel + `>Yes</option></select></label>`)
			curFM := ref.FailurePropagation.Mode
			if curFM == "" {
				curFM = FailurePropagationPropagate
			}
			b.WriteString(`<label>Failure Mode <select name="failure_mode">`)
			for _, fmOpt := range []FailurePropagationMode{FailurePropagationPropagate, FailurePropagationMapExplicit, FailurePropagationContainWithFallback} {
				sel := ""
				if fmOpt == curFM {
					sel = " selected"
				}
				b.WriteString(`<option value="` + escStudio(string(fmOpt)) + `"` + sel + `>` + escStudio(string(fmOpt)) + `</option>`)
			}
			b.WriteString(`</select></label>`)
			dpFalseSel, dpTrueSel := ``, ` selected`
			if !ref.FailurePropagation.DefaultPropagate {
				dpFalseSel, dpTrueSel = ` selected`, ``
			}
			b.WriteString(`<label>Default Propagate <select name="default_propagate"><option value="false"` + dpFalseSel + `>false</option><option value="true"` + dpTrueSel + `>true</option></select></label>`)
			b.WriteString(`<label>Propagate Partial Failure <select name="propagate_partial_failure">` + renderStudioBoolSelectOpts(ref.FailurePropagation.PropagatePartialFailure) + `</select></label>`)
			b.WriteString(`<label>Escalation Note <input name="escalation_note" value="` + escStudio(ref.FailurePropagation.EscalationNote) + `"></label>`)
			b.WriteString(`<label>Clear Input Mappings <select name="clear_input_mappings">` + renderStudioBoolSelectOpts(false) + `</select></label>`)
			for i := range ref.InputMappings {
				renderSubworkflowInputMappingSlotHTML(&b, i, &ref.InputMappings[i])
			}
			if len(ref.InputMappings) < 64 {
				renderSubworkflowInputMappingSlotHTML(&b, len(ref.InputMappings), nil)
			}
			b.WriteString(`<label>Clear Return Mappings <select name="clear_return_mappings">` + renderStudioBoolSelectOpts(false) + `</select></label>`)
			for i := range ref.ReturnMappings {
				renderSubworkflowReturnMappingSlotHTML(&b, i, &ref.ReturnMappings[i])
			}
			if len(ref.ReturnMappings) < 64 {
				renderSubworkflowReturnMappingSlotHTML(&b, len(ref.ReturnMappings), nil)
			}
			b.WriteString(`<label>Clear Failure Mappings <select name="clear_failure_mappings">` + renderStudioBoolSelectOpts(false) + `</select></label>`)
			for i := range ref.FailurePropagation.FailureMappings {
				renderSubworkflowFailureMappingSlotHTML(&b, i, &ref.FailurePropagation.FailureMappings[i])
			}
			if len(ref.FailurePropagation.FailureMappings) < 32 {
				renderSubworkflowFailureMappingSlotHTML(&b, len(ref.FailurePropagation.FailureMappings), nil)
			}
			b.WriteString(`<label>Reason <input name="reason" value="Update subworkflow reference" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Update Reference</button></form>`)

			b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/remove" data-form="subworkflow-remove">`)
			writeParentHidden()
			b.WriteString(`<input type="hidden" name="reference_id" value="` + escStudio(ref.ReferenceID) + `">`)
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", ref.Revision) + `">`)
			b.WriteString(`<label>Reason <input name="reason" value="Remove subworkflow reference" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Remove ` + escStudio(ref.ReferenceID) + `</button></form>`)
		}

		var contractRev uint64
		var existingInputs []SubworkflowParamSpec
		var existingOutputs []SubworkflowParamSpec
		var existingFailureModes []string
		if subRes.Contract != nil {
			contractRev = subRes.Contract.Revision
			existingInputs = subRes.Contract.Inputs
			existingOutputs = subRes.Contract.Outputs
			existingFailureModes = subRes.Contract.FailureModes
		}
		b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/contracts/register" data-form="subworkflow-contract-register">`)
		b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
		b.WriteString(`<input type="hidden" name="workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
		b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(g.BaseVersion) + `">`)
		if contractRev > 0 {
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", contractRev) + `">`)
		}
		if g.EnvironmentID != "" {
			b.WriteString(`<input type="hidden" name="environment_id" value="` + escStudio(g.EnvironmentID) + `">`)
		}
		for i := range existingInputs {
			renderSubworkflowContractParamSlotHTML(&b, "io_in", "Input", i, &existingInputs[i], true)
		}
		if len(existingInputs) < 64 {
			renderSubworkflowContractParamSlotHTML(&b, "io_in", "Input", len(existingInputs), nil, true)
		}
		for i := range existingOutputs {
			renderSubworkflowContractParamSlotHTML(&b, "io_out", "Output", i, &existingOutputs[i], false)
		}
		if len(existingOutputs) < 64 {
			renderSubworkflowContractParamSlotHTML(&b, "io_out", "Output", len(existingOutputs), nil, false)
		}
		b.WriteString(`<label>Failure Modes (CSV) <input name="failure_modes" value="` + escStudio(strings.Join(existingFailureModes, ",")) + `" placeholder="timeout,validation_failed"></label>`)
		b.WriteString(`<label>Reason <input name="reason" value="Register workflow I/O contract" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Register Workflow I/O Contract</button></form>`)

		if auth.HasPermission(PermCmdrStudioVersionManage) {
			b.WriteString(`<form method="POST" action="/studio/workflows/subworkflows/contracts/deprecate" data-form="subworkflow-contract-deprecate">`)
			b.WriteString(renderStudioFormHiddenContext(csrfTok, retPath, "", g.BaseVersion, ""))
			b.WriteString(`<input type="hidden" name="workflow_id" value="` + escStudio(g.WorkflowID) + `">`)
			b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(g.BaseVersion) + `">`)
			if contractRev > 0 {
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", contractRev) + `">`)
			}
			if g.EnvironmentID != "" {
				b.WriteString(`<input type="hidden" name="environment_id" value="` + escStudio(g.EnvironmentID) + `">`)
			}
			b.WriteString(`<label>Superseded By SemVer <input name="superseded_by_version" placeholder="optional e.g. 2.0.0"></label>`)
			b.WriteString(`<label>Deprecation Reason <input name="deprecation_reason" value="Deprecate workflow version" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Deprecate Workflow Version</button></form>`)
		}
	}
	b.WriteString(`</section>`)
	return b.String()
}

func renderStudioSubworkflowInspectHTML(auth AuthContext, res *SubworkflowInspectResult, backURL, retPath string) string {
	var b strings.Builder
	ref := res.Reference
	a := res.Assessment
	b.WriteString(renderStudioContextBarHTML(auth, "Subworkflow Reference Inspection (CAP-STD-024)", ref.ReferenceID, retPath))
	b.WriteString(`<main data-capability="CAP-STD-024" data-subworkflow-inspect="true" data-subworkflow-state="` + escStudio(string(a.State)) + `" data-reference-only="true" data-no-silent-upgrade="true">`)
	b.WriteString(`<h1>Subworkflow Reference ` + escStudio(ref.ReferenceID) + ` (` + escStudio(ref.ReferencedWorkflowID) + `@` + escStudio(ref.PinnedVersion) + `)</h1>`)
	b.WriteString(`<p>State: <strong>` + escStudio(string(a.State)) + `</strong> | Compatible: ` + fmt.Sprintf("%t", a.Compatible) +
		` | Readiness Blocked: ` + fmt.Sprintf("%t", a.ReadinessBlocked) +
		` | Valid For Review: ` + fmt.Sprintf("%t", a.ValidForReview) +
		` | Copy Performed: false | Silent Upgrade: false</p>`)
	if a.RecursionReport.HasCycle {
		b.WriteString(`<section data-recursion-cycle="true" role="alert"><h2>Recursion Cycle Detected (` + escStudio(a.RecursionReport.CycleKind) + `)</h2></section>`)
	}
	if a.UpdateDrift.DeprecatedReference || a.UpdateDrift.NewerVersionAvailable {
		b.WriteString(`<section data-update-drift="true"><h2>Version Drift Visibility</h2><p>Pinned: ` +
			escStudio(a.UpdateDrift.PinnedVersion) + ` | Latest: ` + escStudio(a.UpdateDrift.LatestAvailableVersion) +
			` | Superseded By: ` + escStudio(a.UpdateDrift.SupersededByVersion) + `</p></section>`)
	}
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Parent Workflow</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Subworkflow Reference "+ref.ReferenceID, b.String())
}

func renderStudioSubworkflowListInlineHTML(auth AuthContext, res *SubworkflowListResult, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Subworkflow References (CAP-STD-024)", res.ParentWorkflowID+"@"+res.ParentBaseVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-024" data-subworkflow-list="true" data-ui-state="` + escStudio(res.UIState) + `">`)
	b.WriteString(`<h1>Subworkflow References for ` + escStudio(res.ParentWorkflowID) + `@` + escStudio(res.ParentBaseVersion) + `</h1>`)
	b.WriteString(`<p>Total References: ` + fmt.Sprintf("%d", len(res.References)) + ` | Inbound Consumers: ` + fmt.Sprintf("%d", len(res.InboundConsumers)) + `</p>`)
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Parent Workflow</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Subworkflow List", b.String())
}

func renderStudioSubworkflowCandidatesHTML(auth AuthContext, res *SubworkflowCandidatesResult, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Reusable Subworkflow Candidates (CAP-STD-024)", res.ParentWorkflowID+"@"+res.ParentBaseVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-024" data-subworkflow-candidates="true" data-ai-required="false" data-ai-used="false" data-ui-state="` + escStudio(res.UIState) + `">`)
	b.WriteString(`<h1>Reusable Subworkflows (Deterministic AI-Off Library Selection)</h1>`)
	b.WriteString(`<p>Visible Candidates: ` + fmt.Sprintf("%d", res.TotalVisible) + `</p>`)
	if len(res.Candidates) > 0 {
		b.WriteString(`<table><thead><tr><th>Workflow</th><th>Version</th><th>Preliminary State</th><th>Recursion Blocked</th><th>Contract</th></tr></thead><tbody>`)
		for _, c := range res.Candidates {
			b.WriteString(`<tr data-candidate-workflow="` + escStudio(c.WorkflowID) + `"><td>` + escStudio(c.WorkflowID) + `</td><td>` + escStudio(c.BaseVersion) + `</td><td>` + escStudio(string(c.PreliminaryState)) + `</td><td>` + fmt.Sprintf("%t", c.RecursionBlocked) + `</td><td>` + fmt.Sprintf("%t", c.ContractRegistered) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table>`)
	}
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Parent Workflow</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Reusable Subworkflow Candidates", b.String())
}

func renderStudioSubworkflowValidationHTML(auth AuthContext, res *SubworkflowCompatibilityAssessment, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Subworkflow Validation (CAP-STD-024)", res.ReferencedWorkflowID+"@"+res.PinnedVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-024" data-subworkflow-validation="true" data-subworkflow-state="` + escStudio(string(res.State)) + `" data-ai-required="false" data-version-substituted="false">`)
	b.WriteString(`<h1>Subworkflow Compatibility &amp; Recursion Validation</h1>`)
	b.WriteString(`<p>State: <strong>` + escStudio(string(res.State)) + `</strong> | Compatible: ` + fmt.Sprintf("%t", res.Compatible) +
		` | Readiness Blocked: ` + fmt.Sprintf("%t", res.ReadinessBlocked) +
		` | Valid For Review: ` + fmt.Sprintf("%t", res.ValidForReview) +
		` | Version Substituted: false</p>`)
	if len(res.BlockReasons) > 0 {
		b.WriteString(`<ul>`)
		for _, br := range res.BlockReasons {
			b.WriteString(`<li>` + escStudio(br) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Parent Workflow</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Subworkflow Validation", b.String())
}

func renderStudioSubworkflowOpenRefHTML(auth AuthContext, res *OpenSubworkflowOwnerResult, backURL, retPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Referenced Subworkflow Owner (CAP-STD-024)", res.ReferencedWorkflowID+"@"+res.PinnedVersion, retPath))
	b.WriteString(`<main data-capability="CAP-STD-024" data-subworkflow-open-ref="true" data-reference-only="true">`)
	b.WriteString(`<h1>Referenced Subworkflow Owner — ` + escStudio(res.ReferencedWorkflowID) + `@` + escStudio(res.PinnedVersion) + `</h1>`)
	b.WriteString(`<p>Owner Product: ` + escStudio(res.OwnerProduct) + ` | Reference ID: <code>` + escStudio(res.ReferenceID) + `</code></p>`)
	ownerHref := appendStudioReturnParam(res.OwnerSurfaceRoute, res.ReturnOrigin)
	b.WriteString(`<p><a data-subworkflow-owner-surface="true" href="` + escStudio(ownerHref) + `">Open Owner Surface (` + escStudio(res.OwnerSurfaceRoute) + `)</a></p>`)
	b.WriteString(`<p><a href="` + escStudio(backURL) + `">Back to Parent Workflow</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Referenced Subworkflow Owner", b.String())
}

var canonicalSubworkflowParamTypes = []FunctionalType{
	FunctionalTypeString,
	FunctionalTypeInteger,
	FunctionalTypeNumber,
	FunctionalTypeBoolean,
	FunctionalTypeArray,
	FunctionalTypeObject,
	FunctionalTypeSecretRef,
	FunctionalTypeEntityRef,
	FunctionalTypeQueryAssetRef,
	FunctionalTypeEnum,
}

func renderSubworkflowContractParamSlotHTML(b *strings.Builder, prefix, label string, idx int, p *SubworkflowParamSpec, defaultRequired bool) {
	base := fmt.Sprintf("%s_%d", prefix, idx)
	title := fmt.Sprintf("%s %d", label, idx)
	name := ""
	curType := FunctionalTypeString
	required := defaultRequired
	sensitive := false
	hasDefault := false
	desc := ""
	if p != nil {
		name = p.Name
		if norm := NormalizeFunctionalType(string(p.FunctionalType)); norm.IsValid() {
			curType = norm
		}
		required = p.Required
		sensitive = p.Sensitive
		hasDefault = p.HasExplicitDefault
		desc = p.Description
	}
	renderBoolOpts := func(val bool) string {
		if val {
			return `<option value="false">false</option><option value="true" selected>true</option>`
		}
		return `<option value="false" selected>false</option><option value="true">true</option>`
	}
	b.WriteString(`<fieldset data-contract-slot="` + escStudio(base) + `">`)
	b.WriteString(`<label>` + title + ` Name <input name="` + base + `_name" value="` + escStudio(name) + `"></label>`)
	b.WriteString(`<label>` + title + ` Type <select name="` + base + `_type">`)
	for _, ft := range canonicalSubworkflowParamTypes {
		sel := ""
		if ft == curType {
			sel = " selected"
		}
		b.WriteString(`<option value="` + escStudio(string(ft)) + `"` + sel + `>` + escStudio(string(ft)) + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label>` + title + ` Required <select name="` + base + `_required">` + renderBoolOpts(required) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Sensitive <select name="` + base + `_sensitive">` + renderBoolOpts(sensitive) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Has Default <select name="` + base + `_has_default">` + renderBoolOpts(hasDefault) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Description <input name="` + base + `_description" value="` + escStudio(desc) + `"></label>`)
	b.WriteString(`</fieldset>`)
}

var canonicalSubworkflowSourceKinds = []SubworkflowSourceKind{
	SubworkflowSourceWorkflowInput,
	SubworkflowSourceStepOutput,
	SubworkflowSourceVariable,
	SubworkflowSourceSecretRef,
	SubworkflowSourceEntityRef,
}

func renderStudioBoolSelectOpts(val bool) string {
	if val {
		return `<option value="false">false</option><option value="true" selected>true</option>`
	}
	return `<option value="false" selected>false</option><option value="true">true</option>`
}

func renderStudioFuncTypeSelectOpts(cur FunctionalType) string {
	var sb strings.Builder
	norm := NormalizeFunctionalType(string(cur))
	if !norm.IsValid() {
		norm = FunctionalTypeString
	}
	for _, ft := range canonicalSubworkflowParamTypes {
		sel := ""
		if ft == norm {
			sel = " selected"
		}
		sb.WriteString(`<option value="` + escStudio(string(ft)) + `"` + sel + `>` + escStudio(string(ft)) + `</option>`)
	}
	return sb.String()
}

func renderSubworkflowInputMappingSlotHTML(b *strings.Builder, idx int, m *SubworkflowInputMapping) {
	base := fmt.Sprintf("inmap_%d", idx)
	title := fmt.Sprintf("Input Mapping %d", idx)
	srcKind := SubworkflowSourceWorkflowInput
	srcRef, target, secRef, desc := "", "", "", ""
	curType := FunctionalTypeString
	req, sens := false, false
	if m != nil {
		if m.ParentSourceKind.IsValid() {
			srcKind = m.ParentSourceKind
		}
		srcRef = m.ParentSourceRef
		target = m.TargetSubworkflowInput
		secRef = m.SecretRefID
		desc = m.Description
		curType = m.ParentFunctionalType
		req = m.Required
		sens = m.Sensitive
	}
	b.WriteString(`<fieldset data-inmap-slot="` + escStudio(base) + `">`)
	b.WriteString(`<label>` + title + ` Source Kind <select name="` + base + `_source_kind">`)
	for _, sk := range canonicalSubworkflowSourceKinds {
		sel := ""
		if sk == srcKind {
			sel = " selected"
		}
		b.WriteString(`<option value="` + escStudio(string(sk)) + `"` + sel + `>` + escStudio(string(sk)) + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label>` + title + ` Source Ref <input name="` + base + `_source_ref" value="` + escStudio(srcRef) + `"></label>`)
	b.WriteString(`<label>` + title + ` Type <select name="` + base + `_type">` + renderStudioFuncTypeSelectOpts(curType) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Target Input <input name="` + base + `_target" value="` + escStudio(target) + `"></label>`)
	b.WriteString(`<label>` + title + ` Required <select name="` + base + `_required">` + renderStudioBoolSelectOpts(req) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Sensitive <select name="` + base + `_sensitive">` + renderStudioBoolSelectOpts(sens) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Secret Ref ID <input name="` + base + `_secret_ref_id" value="` + escStudio(secRef) + `"></label>`)
	b.WriteString(`<label>` + title + ` Description <input name="` + base + `_description" value="` + escStudio(desc) + `"></label>`)
	b.WriteString(`</fieldset>`)
}

func renderSubworkflowReturnMappingSlotHTML(b *strings.Builder, idx int, m *SubworkflowReturnMapping) {
	base := fmt.Sprintf("retmap_%d", idx)
	title := fmt.Sprintf("Return Mapping %d", idx)
	subOut, parentRef, desc := "", "", ""
	subType, parentType := FunctionalTypeString, FunctionalTypeString
	req, sens := false, false
	if m != nil {
		subOut = m.SubworkflowOutputName
		parentRef = m.ParentTargetRef
		desc = m.Description
		subType = m.SubworkflowFunctionalType
		parentType = m.ParentTargetFunctionalType
		req = m.Required
		sens = m.Sensitive
	}
	b.WriteString(`<fieldset data-retmap-slot="` + escStudio(base) + `">`)
	b.WriteString(`<label>` + title + ` Subworkflow Output <input name="` + base + `_output" value="` + escStudio(subOut) + `"></label>`)
	b.WriteString(`<label>` + title + ` Output Type <select name="` + base + `_output_type">` + renderStudioFuncTypeSelectOpts(subType) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Parent Target Ref <input name="` + base + `_parent_ref" value="` + escStudio(parentRef) + `"></label>`)
	b.WriteString(`<label>` + title + ` Parent Type <select name="` + base + `_parent_type">` + renderStudioFuncTypeSelectOpts(parentType) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Required <select name="` + base + `_required">` + renderStudioBoolSelectOpts(req) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Sensitive <select name="` + base + `_sensitive">` + renderStudioBoolSelectOpts(sens) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Description <input name="` + base + `_description" value="` + escStudio(desc) + `"></label>`)
	b.WriteString(`</fieldset>`)
}

func renderSubworkflowFailureMappingSlotHTML(b *strings.Builder, idx int, m *SubworkflowFailureMapping) {
	base := fmt.Sprintf("failmap_%d", idx)
	title := fmt.Sprintf("Failure Mapping %d", idx)
	mode, outcome, fallback, note := "", "", "", ""
	propagate := true
	if m != nil {
		mode = m.SubworkflowFailureMode
		outcome = m.ParentOutcomeCode
		fallback = m.FallbackStepNodeID
		note = m.Note
		propagate = m.PropagateToParent
	}
	b.WriteString(`<fieldset data-failmap-slot="` + escStudio(base) + `">`)
	b.WriteString(`<label>` + title + ` Failure Mode <input name="` + base + `_mode" value="` + escStudio(mode) + `"></label>`)
	b.WriteString(`<label>` + title + ` Parent Outcome <input name="` + base + `_outcome" value="` + escStudio(outcome) + `"></label>`)
	b.WriteString(`<label>` + title + ` Propagate <select name="` + base + `_propagate">` + renderStudioBoolSelectOpts(propagate) + `</select></label>`)
	b.WriteString(`<label>` + title + ` Fallback Node <input name="` + base + `_fallback_node" value="` + escStudio(fallback) + `"></label>`)
	b.WriteString(`<label>` + title + ` Note <input name="` + base + `_note" value="` + escStudio(note) + `"></label>`)
	b.WriteString(`</fieldset>`)
}
