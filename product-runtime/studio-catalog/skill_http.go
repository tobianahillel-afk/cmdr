package studiocatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (h *studioHTTPHandler) serveSkillGet(
	w http.ResponseWriter,
	r *http.Request,
	ctx context.Context,
	auth AuthContext,
	p string,
	q url.Values,
	corrID, csrfTok, retPath, noticeCode string,
	offline, wantsJSON bool,
) {
	if h.cfg.SkillSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill surface not configured", corrID, http.StatusNotFound, false))
		return
	}

	if p == "/studio/skills" {
		var stateFilters []SkillFunctionalState
		for _, raw := range q["state"] {
			if st := strings.TrimSpace(raw); st != "" {
				stateFilters = append(stateFilters, SkillFunctionalState(st))
			}
		}
		var stateFilter SkillFunctionalState
		if len(stateFilters) == 1 {
			stateFilter = stateFilters[0]
		}
		var discStateFilters []SkillDiscoveryState
		for _, raw := range q["discovery_state"] {
			if ds := strings.TrimSpace(raw); ds != "" {
				discStateFilters = append(discStateFilters, SkillDiscoveryState(strings.ToLower(ds)))
			}
		}
		var riskFilters []RiskClassification
		for _, raw := range q["risk"] {
			if rk := strings.TrimSpace(raw); rk != "" {
				riskFilters = append(riskFilters, RiskClassification(strings.ToLower(rk)))
			}
		}
		riskFilter := ""
		if len(riskFilters) == 1 {
			riskFilter = string(riskFilters[0])
		}
		queryFilter := strings.TrimSpace(q.Get("q"))
		ownerFilter := strings.TrimSpace(q.Get("owner"))
		consumerFilter := strings.TrimSpace(q.Get("consumer"))
		availFilter := strings.TrimSpace(q.Get("availability"))
		pinnedVerFilter := strings.TrimSpace(q.Get("pinned_version"))

		nonAIFallbackOnly := false
		if rawNonAI := strings.TrimSpace(q.Get("has_non_ai_fallback_only")); rawNonAI != "" {
			switch strings.ToLower(rawNonAI) {
			case "true", "1":
				nonAIFallbackOnly = true
			case "false", "0":
				nonAIFallbackOnly = false
			default:
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid has_non_ai_fallback_only query parameter", corrID, http.StatusBadRequest, false))
				return
			}
		}
		includeDeprecated := true
		hasIncludeDeprecatedParam := q.Has("include_deprecated")
		if hasIncludeDeprecatedParam {
			switch strings.ToLower(strings.TrimSpace(q.Get("include_deprecated"))) {
			case "true", "1":
				includeDeprecated = true
			case "false", "0":
				includeDeprecated = false
			default:
				writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid include_deprecated query parameter", corrID, http.StatusBadRequest, false))
				return
			}
		}

		skills, errEnv := h.cfg.SkillSvc.ListSkills(ctx, auth, auth.TenantID, stateFilter, corrID)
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

		hasDiscoveryFilters := queryFilter != "" || ownerFilter != "" || consumerFilter != "" ||
			len(riskFilters) > 0 || availFilter != "" || pinnedVerFilter != "" ||
			len(discStateFilters) > 0 || len(stateFilters) > 0 || nonAIFallbackOnly || hasIncludeDeprecatedParam

		var discoveryRes *DiscoverSkillsResult
		if h.cfg.SkillDiscoverySvc != nil {
			discReq := DiscoverSkillsRequest{
				TenantRef:            auth.TenantID,
				EnvironmentID:        auth.EnvironmentID,
				Query:                queryFilter,
				OwnerID:              ownerFilter,
				States:               stateFilters,
				DiscoveryStates:      discStateFilters,
				PinnedVersion:        pinnedVerFilter,
				RiskLevels:           riskFilters,
				Availability:         availFilter,
				ConsumerProduct:      consumerFilter,
				HasNonAIFallbackOnly: nonAIFallbackOnly,
				IncludeDeprecated:    includeDeprecated,
				ReturnOrigin:         retPath,
				AIEnabled:            false,
				CorrelationID:        corrID,
				// Always record GET /studio/skills discovery searches in audit + metrics per CAP-STD-014 §20/§23;
				// never let an unsigned client query param suppress auditing (L2 Round 4 P2-1).
				SkipAudit: false,
			}
			dRes, dErr := h.cfg.SkillDiscoverySvc.DiscoverSkills(attachVerifiedStudioConsumerContext(ctx, auth, auth.EnvironmentID), auth, discReq)
			if dErr != nil {
				if wantsJSON {
					writeStudioErrorEnvelope(w, dErr)
					return
				}
				if dErr.HTTPStatus == http.StatusForbidden {
					writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", dErr.Message, dErr.CorrelationID))
					return
				}
				writeStudioErrorEnvelope(w, dErr)
				return
			}
			discoveryRes = dRes
			// Align skills slice strictly with discovery filter results (including exact historical pinned_version) so JSON and HTML never contradict.
			if hasDiscoveryFilters {
				byID := make(map[string]*SkillDefinition, len(skills))
				for _, sk := range skills {
					if sk != nil {
						byID[sk.ID] = sk
					}
				}
				filteredSkills := make([]*SkillDefinition, 0, len(dRes.Items))
				for _, it := range dRes.Items {
					sk := byID[it.SkillID]
					if it.PinnedVersion != "" && (sk == nil || sk.Version.SemVer != it.PinnedVersion) {
						if verSk, vErr := h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, it.SkillID, it.PinnedVersion, corrID); vErr == nil && verSk != nil {
							sk = verSk
						}
					}
					if sk != nil {
						filteredSkills = append(filteredSkills, sk)
					}
				}
				skills = filteredSkills
			}
		}

		hasPartial := false
		for _, sk := range skills {
			if sk.FunctionalState == SkillStatePartial {
				hasPartial = true
			}
		}
		if discoveryRes != nil && discoveryRes.UIState == "partial" {
			hasPartial = true
		}
		eff := ""
		switch {
		case offline:
			eff = "offline"
		case discoveryRes != nil && hasDiscoveryFilters && len(discoveryRes.Items) == 0:
			eff = "empty"
		case len(skills) == 0:
			eff = "empty"
		case hasPartial:
			eff = "partial"
		case discoveryRes != nil && discoveryRes.UIState == "stale":
			eff = "stale"
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id":                         auth.TenantID,
				"environment_id":                    auth.EnvironmentID,
				"skills":                            skills,
				"discovery":                         discoveryRes,
				"is_executable":                     false,
				"tool_invoke_permissions_inherited": false,
				"deployment_deferred_std4":          true,
				"ui_state":                          eff,
				"csrf_token":                        csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioSkillsListHTML(auth, skills, discoveryRes, string(stateFilter), queryFilter, ownerFilter, consumerFilter, riskFilter, availFilter, eff, corrID, csrfTok, retPath, noticeCode, offline))
		return
	}

	skillID := strings.TrimPrefix(p, "/studio/skills/")
	if strings.Contains(skillID, "/") || validateStoreIdentifier(skillID, "skill_id") != nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeInvalidInput, "invalid skill_id", corrID, http.StatusBadRequest, false))
		return
	}

	verParam := strings.TrimSpace(q.Get("version"))
	var (
		skill  *SkillDefinition
		errEnv *ErrorEnvelope
	)
	if verParam != "" {
		skill, errEnv = h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, skillID, verParam, corrID)
	} else {
		skill, errEnv = h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, skillID, corrID)
	}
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

	versions, _ := h.cfg.SkillSvc.ListSkillVersions(ctx, auth, auth.TenantID, skillID, corrID)
	valRes, _ := h.cfg.SkillSvc.ValidateSkillContract(ctx, auth, ValidateSkillContractRequest{
		TenantRef:     auth.TenantID,
		SkillID:       skill.ID,
		Version:       skill.Version.SemVer,
		AIEnabled:     false,
		CorrelationID: corrID,
	})
	var compGraph *SkillCompositionGraph
	var ioContract *SkillIOContractView
	var versionDetail *SkillVersionDetailView
	var compat *SkillCompatibilityAssessmentResult
	var comparison *CompareSkillVersionsResult
	var reuseInsp *SkillReuseInspectionResult
	compareWith := strings.TrimSpace(q.Get("compare_with"))
	consumerParam := strings.TrimSpace(q.Get("consumer"))
	inspectEnv := auth.EnvironmentID
	if strings.TrimSpace(skill.EnvironmentID) != "" {
		inspectEnv = strings.TrimSpace(skill.EnvironmentID)
	}
	if h.cfg.SkillCompositionSvc != nil || h.cfg.SkillIOSvc != nil || h.cfg.SkillVersionSvc != nil || h.cfg.SkillDiscoverySvc != nil {
		ctxWithConsumer := attachVerifiedStudioConsumerContext(ctx, auth, inspectEnv)
		if h.cfg.SkillCompositionSvc != nil {
			if cg, cgErr := h.cfg.SkillCompositionSvc.InspectSkillCompositionGraph(ctxWithConsumer, auth, InspectSkillCompositionRequest{
				TenantRef:     auth.TenantID,
				EnvironmentID: inspectEnv,
				SkillID:       skill.ID,
				Version:       skill.Version.SemVer,
				CorrelationID: corrID,
				SkipAudit:     true,
			}); cgErr == nil {
				compGraph = cg
			}
		}
		if h.cfg.SkillIOSvc != nil {
			if ioc, ioErr := h.cfg.SkillIOSvc.InspectSkillIOContract(ctxWithConsumer, auth, InspectSkillIOContractRequest{
				TenantRef:     auth.TenantID,
				EnvironmentID: inspectEnv,
				SkillID:       skill.ID,
				Version:       skill.Version.SemVer,
				CorrelationID: corrID,
				SkipAudit:     true,
			}); ioErr == nil {
				ioContract = ioc
			}
		}
		if h.cfg.SkillVersionSvc != nil && auth.HasPermission(PermCmdrStudioVersionRead) {
			if vd, vErr := h.cfg.SkillVersionSvc.InspectSkillVersionDetail(ctxWithConsumer, auth, auth.TenantID, inspectEnv, skill.ID, skill.Version.SemVer, corrID); vErr == nil {
				versionDetail = vd
			}
			if cm, cErr := h.cfg.SkillVersionSvc.AssessSkillCompatibility(ctxWithConsumer, auth, AssessSkillCompatibilityRequest{
				TenantRef:     auth.TenantID,
				EnvironmentID: inspectEnv,
				SkillID:       skill.ID,
				SkillVersion:  skill.Version.SemVer,
				TargetVersion: compareWith,
				CorrelationID: corrID,
				SkipAudit:     true,
			}); cErr == nil {
				compat = cm
				if cm.TargetComparison != nil {
					comparison = cm.TargetComparison
				}
			}
			if compareWith != "" && comparison == nil {
				if cmpRes, cmpErr := h.cfg.SkillVersionSvc.CompareSkillVersions(ctxWithConsumer, auth, CompareSkillVersionsRequest{
					TenantRef:     auth.TenantID,
					EnvironmentID: inspectEnv,
					SkillID:       skill.ID,
					FromVersion:   skill.Version.SemVer,
					ToVersion:     compareWith,
					CorrelationID: corrID,
					SkipAudit:     true,
				}); cmpErr == nil {
					comparison = cmpRes
				} else {
					if wantsJSON {
						writeStudioErrorEnvelope(w, cmpErr)
						return
					}
					if cmpErr.HTTPStatus == http.StatusForbidden {
						writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", cmpErr.Message, cmpErr.CorrelationID))
						return
					}
					writeStudioErrorEnvelope(w, cmpErr)
					return
				}
			}
		} else if compareWith != "" {
			var env *ErrorEnvelope
			if !auth.HasPermission(PermCmdrStudioVersionRead) {
				env = NewPermissionDeniedError(PermCmdrStudioVersionRead, corrID)
			} else {
				env = NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", corrID, http.StatusNotFound, false)
			}
			if wantsJSON {
				writeStudioErrorEnvelope(w, env)
				return
			}
			if env.HTTPStatus == http.StatusForbidden {
				writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", env.Message, corrID))
				return
			}
			writeStudioErrorEnvelope(w, env)
			return
		}
		if h.cfg.SkillDiscoverySvc != nil {
			ri, riErr := h.cfg.SkillDiscoverySvc.InspectSkillReuse(ctxWithConsumer, auth, InspectSkillReuseRequest{
				TenantRef:       auth.TenantID,
				EnvironmentID:   inspectEnv,
				SkillID:         skill.ID,
				Version:         skill.Version.SemVer,
				ConsumerProduct: consumerParam,
				ReturnOrigin:    retPath,
				AIEnabled:       false,
				CorrelationID:   corrID,
				SkipAudit:       true,
			})
			if riErr != nil {
				if consumerParam != "" {
					if wantsJSON {
						writeStudioErrorEnvelope(w, riErr)
						return
					}
					if riErr.HTTPStatus == http.StatusForbidden {
						writeStudioHTML(w, http.StatusForbidden, renderStudioDeniedHTML(auth, "Permission Denied", riErr.Message, riErr.CorrelationID))
						return
					}
					writeStudioErrorEnvelope(w, riErr)
					return
				}
			} else {
				reuseInsp = ri
			}
		}
	}

	eff := ""
	switch {
	case offline:
		eff = "offline"
	case skill.FunctionalState == SkillStatePartial || (valRes != nil && valRes.ResolvedState == SkillStatePartial):
		eff = "partial"
	case compGraph != nil && compGraph.UIState != "" && compGraph.UIState != "ready":
		eff = compGraph.UIState
	case ioContract != nil && ioContract.UIState != "" && ioContract.UIState != "ready":
		eff = ioContract.UIState
	case compat != nil && compat.UIState != "" && compat.UIState != "ready":
		eff = compat.UIState
	case reuseInsp != nil && reuseInsp.UIState != "" && reuseInsp.UIState != "ready":
		eff = reuseInsp.UIState
	}
	if wantsJSON {
		skillResp := skill.Clone()
		if ioContract != nil && len(ioContract.ToolInputMappings) == len(skillResp.ToolInputMappings) {
			skillResp.ToolInputMappings = cloneSkillToolInputMappings(ioContract.ToolInputMappings)
		}
		writeStudioJSON(w, http.StatusOK, map[string]any{
			"skill":                             skillResp,
			"versions":                          versions,
			"validation":                        valRes,
			"composition_graph":                 compGraph,
			"io_contract":                       ioContract,
			"version_detail":                    versionDetail,
			"compatibility":                     compat,
			"comparison":                        comparison,
			"reuse_inspection":                  reuseInsp,
			"no_silent_upgrade":                 true,
			"composition_is_not_orchestration":  true,
			"raw_secrets_allowed":               false,
			"is_executable":                     false,
			"tool_invoke_permissions_inherited": false,
			"deployment_deferred_std4":          true,
			"ui_state":                          eff,
			"csrf_token":                        csrfTok,
		})
		return
	}
	writeStudioHTML(w, http.StatusOK, renderStudioSkillDetailHTML(auth, skill, versions, valRes, compGraph, ioContract, versionDetail, compat, comparison, reuseInsp, eff, corrID, csrfTok, retPath, noticeCode, offline))
}

func (h *studioHTTPHandler) serveSkillPost(w http.ResponseWriter, r *http.Request, p string) {
	if h.cfg.SkillSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
		return
	}

	switch p {
	case "/studio/skills/create":
		type reqT struct {
			EnvironmentID            string                   `json:"environment_id,omitempty"`
			ID                       string                   `json:"id"`
			Name                     string                   `json:"name"`
			DisplayName              string                   `json:"display_name,omitempty"`
			Purpose                  string                   `json:"purpose"`
			BehaviorSummary          string                   `json:"behavior_summary"`
			Owner                    Owner                    `json:"owner"`
			OwnerID                  string                   `json:"owner_id,omitempty"`
			OwnerName                string                   `json:"owner_name,omitempty"`
			OwnerType                string                   `json:"owner_type,omitempty"`
			IntendedConsumers        []string                 `json:"intended_consumers"`
			InputSchema              []Parameter              `json:"input_schema,omitempty"`
			OutputSchema             []Parameter              `json:"output_schema,omitempty"`
			ToolDependencies         []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
			SkillDependencies        []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
			Preconditions            []string                 `json:"preconditions,omitempty"`
			Constraints              SkillConstraints         `json:"constraints"`
			PermissionLimits         []string                 `json:"permission_limits,omitempty"`
			AILimits                 []string                 `json:"ai_limits,omitempty"`
			ExplicitLimitations      []string                 `json:"explicit_limitations,omitempty"`
			IsAIPowered              *bool                    `json:"is_ai_powered,omitempty"`
			HasNonAIFallback         *bool                    `json:"has_non_ai_fallback,omitempty"`
			NonAIFallbackDescription string                   `json:"non_ai_fallback_description,omitempty"`
			Boundary                 SkillContractBoundary    `json:"boundary,omitempty"`
			SemVer                   string                   `json:"semver,omitempty"`
			Reason                   string                   `json:"reason"`
			CorrelationID            string                   `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		owner := in.Owner
		if strings.TrimSpace(owner.OwnerID) == "" && strings.TrimSpace(in.OwnerID) != "" {
			ownerType := strings.TrimSpace(in.OwnerType)
			if ownerType == "" {
				ownerType = "user"
			}
			owner = Owner{
				OwnerID:     strings.TrimSpace(in.OwnerID),
				OwnerName:   strings.TrimSpace(in.OwnerName),
				OwnerType:   ownerType,
				DisplayName: strings.TrimSpace(in.OwnerName),
			}
		}
		constraints := in.Constraints
		if len(constraints.PermissionLimits) == 0 && len(in.PermissionLimits) > 0 {
			constraints.PermissionLimits = in.PermissionLimits
		}
		if len(constraints.AILimits) == 0 && len(in.AILimits) > 0 {
			constraints.AILimits = in.AILimits
		}
		if len(constraints.ExplicitLimitations) == 0 && len(in.ExplicitLimitations) > 0 {
			constraints.ExplicitLimitations = in.ExplicitLimitations
		}
		if in.IsAIPowered != nil {
			constraints.IsAIPowered = *in.IsAIPowered
		}
		if in.HasNonAIFallback != nil {
			constraints.HasNonAIFallback = *in.HasNonAIFallback
		}
		if strings.TrimSpace(constraints.NonAIFallbackDescription) == "" && strings.TrimSpace(in.NonAIFallbackDescription) != "" {
			constraints.NonAIFallbackDescription = strings.TrimSpace(in.NonAIFallbackDescription)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, "/studio/skills")
			return
		}
		sk, errEnv := h.cfg.SkillSvc.CreateDraftSkill(ctx, auth, CreateDraftSkillRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     envID,
			ID:                in.ID,
			Name:              in.Name,
			DisplayName:       in.DisplayName,
			Purpose:           in.Purpose,
			BehaviorSummary:   in.BehaviorSummary,
			Owner:             owner,
			IntendedConsumers: in.IntendedConsumers,
			InputSchema:       in.InputSchema,
			OutputSchema:      in.OutputSchema,
			ToolDependencies:  in.ToolDependencies,
			SkillDependencies: in.SkillDependencies,
			Preconditions:     in.Preconditions,
			Constraints:       constraints,
			Boundary:          in.Boundary,
			SemVer:            in.SemVer,
			Reason:            in.Reason,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, "/studio/skills")
			return
		}
		target := "/studio/skills"
		if sk != nil && validateStoreIdentifier(sk.ID, "skill_id") == nil {
			target = "/studio/skills/" + sk.ID
			meta.version = sk.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"skill":                             sk,
			"is_executable":                     false,
			"tool_invoke_permissions_inherited": false,
		}, target, "skill-created")

	case "/studio/skills/update":
		type reqT struct {
			SkillID                  string                   `json:"skill_id"`
			ExpectedRevision         uint64                   `json:"expected_revision"`
			Name                     string                   `json:"name,omitempty"`
			DisplayName              string                   `json:"display_name,omitempty"`
			Purpose                  string                   `json:"purpose,omitempty"`
			BehaviorSummary          string                   `json:"behavior_summary,omitempty"`
			Owner                    *Owner                   `json:"owner,omitempty"`
			OwnerID                  string                   `json:"owner_id,omitempty"`
			OwnerName                string                   `json:"owner_name,omitempty"`
			OwnerType                string                   `json:"owner_type,omitempty"`
			IntendedConsumers        []string                 `json:"intended_consumers,omitempty"`
			InputSchema              []Parameter              `json:"input_schema,omitempty"`
			OutputSchema             []Parameter              `json:"output_schema,omitempty"`
			ToolDependencies         []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
			SkillDependencies        []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
			Preconditions            []string                 `json:"preconditions,omitempty"`
			Constraints              *SkillConstraints        `json:"constraints,omitempty"`
			PermissionLimits         []string                 `json:"permission_limits,omitempty"`
			AILimits                 []string                 `json:"ai_limits,omitempty"`
			ExplicitLimitations      []string                 `json:"explicit_limitations,omitempty"`
			IsAIPowered              *bool                    `json:"is_ai_powered,omitempty"`
			HasNonAIFallback         *bool                    `json:"has_non_ai_fallback,omitempty"`
			NonAIFallbackDescription *string                  `json:"non_ai_fallback_description,omitempty"`
			Boundary                 *SkillContractBoundary   `json:"boundary,omitempty"`
			Reason                   string                   `json:"reason"`
			CorrelationID            string                   `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		ownerPtr := in.Owner
		if ownerPtr == nil && strings.TrimSpace(in.OwnerID) != "" {
			ot := strings.TrimSpace(in.OwnerType)
			if ot == "" {
				ot = "user"
			}
			o := Owner{
				OwnerID:     strings.TrimSpace(in.OwnerID),
				OwnerName:   strings.TrimSpace(in.OwnerName),
				OwnerType:   ot,
				DisplayName: strings.TrimSpace(in.OwnerName),
			}
			ownerPtr = &o
		}
		var curSkill *SkillDefinition
		if cur, cErr := h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, in.SkillID, in.CorrelationID); cErr == nil && cur != nil {
			curSkill = cur
		}
		// Preserve server-side sensitive/secret_ref default values intentionally omitted from HTML update hidden fields (P2-1 / F07).
		preserveSensitiveDefaults := func(existing, submitted []Parameter) []Parameter {
			if len(existing) == 0 || len(submitted) == 0 {
				return submitted
			}
			byName := make(map[string]Parameter, len(existing))
			for _, ep := range existing {
				byName[ep.Name] = ep
			}
			out := make([]Parameter, len(submitted))
			copy(out, submitted)
			for i := range out {
				if out[i].DefaultValue == nil {
					if ep, ok := byName[out[i].Name]; ok && ep.DefaultValue != nil &&
						(NormalizeFunctionalType(ep.Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(ep.Name)) {
						out[i].DefaultValue = ep.DefaultValue
					}
				}
			}
			return out
		}
		if curSkill != nil {
			in.InputSchema = preserveSensitiveDefaults(curSkill.InputSchema, in.InputSchema)
			in.OutputSchema = preserveSensitiveDefaults(curSkill.OutputSchema, in.OutputSchema)
		}
		constraintsPtr := in.Constraints
		hasFlatConstraints := in.PermissionLimits != nil || in.AILimits != nil || in.ExplicitLimitations != nil ||
			in.IsAIPowered != nil || in.HasNonAIFallback != nil || in.NonAIFallbackDescription != nil
		if constraintsPtr == nil && hasFlatConstraints {
			var base SkillConstraints
			if curSkill != nil {
				base = curSkill.Constraints
			}
			if in.PermissionLimits != nil {
				base.PermissionLimits = in.PermissionLimits
			}
			if in.AILimits != nil {
				base.AILimits = in.AILimits
			}
			if in.ExplicitLimitations != nil {
				base.ExplicitLimitations = in.ExplicitLimitations
			}
			if in.IsAIPowered != nil {
				base.IsAIPowered = *in.IsAIPowered
			}
			if in.HasNonAIFallback != nil {
				base.HasNonAIFallback = *in.HasNonAIFallback
			}
			if in.NonAIFallbackDescription != nil {
				base.NonAIFallbackDescription = strings.TrimSpace(*in.NonAIFallbackDescription)
			}
			constraintsPtr = &base
		}
		sk, errEnv := h.cfg.SkillSvc.UpdateDraftSkill(ctx, auth, UpdateDraftSkillRequest{
			TenantRef:         auth.TenantID,
			SkillID:           in.SkillID,
			ExpectedRevision:  in.ExpectedRevision,
			Name:              in.Name,
			DisplayName:       in.DisplayName,
			Purpose:           in.Purpose,
			BehaviorSummary:   in.BehaviorSummary,
			Owner:             ownerPtr,
			IntendedConsumers: in.IntendedConsumers,
			InputSchema:       in.InputSchema,
			OutputSchema:      in.OutputSchema,
			ToolDependencies:  in.ToolDependencies,
			SkillDependencies: in.SkillDependencies,
			Preconditions:     in.Preconditions,
			Constraints:       constraintsPtr,
			Boundary:          in.Boundary,
			Reason:            in.Reason,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if sk != nil && validateStoreIdentifier(sk.ID, "skill_id") == nil {
			target = "/studio/skills/" + sk.ID
			meta.version = sk.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"skill":                             sk,
			"is_executable":                     false,
			"tool_invoke_permissions_inherited": false,
		}, target, "skill-updated")

	case "/studio/skills/version":
		type reqT struct {
			SkillID          string `json:"skill_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			NewSemVer        string `json:"new_semver"`
			Reason           string `json:"reason"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		sk, errEnv := h.cfg.SkillSvc.CreateSkillVersion(ctx, auth, CreateSkillVersionRequest{
			TenantRef:        auth.TenantID,
			SkillID:          in.SkillID,
			ExpectedRevision: in.ExpectedRevision,
			NewSemVer:        in.NewSemVer,
			Reason:           in.Reason,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if sk != nil && validateStoreIdentifier(sk.ID, "skill_id") == nil {
			target = "/studio/skills/" + sk.ID
			meta.version = sk.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, map[string]any{
			"skill":         sk,
			"is_executable": false,
		}, target, "skill-version-created")

	case "/studio/skills/validate":
		type reqT struct {
			SkillID       string `json:"skill_id"`
			Version       string `json:"version,omitempty"`
			AIEnabled     bool   `json:"ai_enabled,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		res, errEnv := h.cfg.SkillSvc.ValidateSkillContract(ctx, auth, ValidateSkillContractRequest{
			TenantRef:     auth.TenantID,
			SkillID:       in.SkillID,
			Version:       in.Version,
			AIEnabled:     in.AIEnabled,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if in.Version != "" {
			meta.version = in.Version
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "skill-validated")

	case "/studio/skills/lifecycle":
		type reqT struct {
			SkillID             string               `json:"skill_id"`
			ExpectedRevision    uint64               `json:"expected_revision"`
			TargetState         SkillFunctionalState `json:"target_state"`
			SupersededBySkillID string               `json:"superseded_by_skill_id,omitempty"`
			Reason              string               `json:"reason"`
			CorrelationID       string               `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		sk, valRes, errEnv := h.cfg.SkillSvc.TransitionSkillState(ctx, auth, TransitionSkillStateRequest{
			TenantRef:           auth.TenantID,
			SkillID:             in.SkillID,
			ExpectedRevision:    in.ExpectedRevision,
			TargetState:         in.TargetState,
			SupersededBySkillID: in.SupersededBySkillID,
			Reason:              in.Reason,
			CorrelationID:       in.CorrelationID,
		})
		if errEnv != nil {
			if valRes != nil {
				errEnv.PartialResult = valRes
			}
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if sk != nil && validateStoreIdentifier(sk.ID, "skill_id") == nil {
			target = "/studio/skills/" + sk.ID
			meta.version = sk.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{
			"skill":                    sk,
			"validation":               valRes,
			"is_executable":            false,
			"deployment_deferred_std4": true,
		}, target, "skill-transitioned")

	case "/studio/skills/consumer-ref":
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			SkillID           string `json:"skill_id"`
			Version           string `json:"version,omitempty"`
			ConsumerProduct   string `json:"consumer_product"`
			ConsumerObjectRef string `json:"consumer_object_ref,omitempty"`
			ReturnOrigin      string `json:"return_origin,omitempty"`
			AIEnabled         bool   `json:"ai_enabled,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ref, errEnv := h.cfg.SkillSvc.ProjectSkillForConsumer(ctx, auth, SkillConsumerProjectionRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     envID,
			SkillID:           in.SkillID,
			Version:           in.Version,
			ConsumerProduct:   in.ConsumerProduct,
			ConsumerObjectRef: in.ConsumerObjectRef,
			ReturnOrigin:      in.ReturnOrigin,
			AIEnabled:         in.AIEnabled,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if in.Version != "" {
			meta.version = in.Version
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, ref, fallback, "skill-consumer-projected")

	case "/studio/skills/composition/inspect":
		if h.cfg.SkillCompositionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill composition surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			Version       string `json:"version,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		graph, errEnv := h.cfg.SkillCompositionSvc.InspectSkillCompositionGraph(ctx, auth, InspectSkillCompositionRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: envID,
			SkillID:       in.SkillID,
			Version:       in.Version,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if graph != nil {
			meta.version = graph.ParentVersion
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, graph, fallback, "skill-composition-inspected")

	case "/studio/skills/composition/validate":
		if h.cfg.SkillCompositionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill composition surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			Version       string `json:"version,omitempty"`
			AIEnabled     bool   `json:"ai_enabled,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.SkillCompositionSvc.ValidateSkillComposition(ctx, auth, ValidateSkillCompositionRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: envID,
			SkillID:       in.SkillID,
			Version:       in.Version,
			AIEnabled:     in.AIEnabled,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.Version
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "skill-composition-validated")

	case "/studio/skills/composition/update":
		if h.cfg.SkillCompositionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill composition surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID         string                   `json:"environment_id,omitempty"`
			SkillID               string                   `json:"skill_id"`
			ExpectedRevision      uint64                   `json:"expected_revision"`
			ToolDependencies      []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
			ClearToolDependencies bool                     `json:"clear_tool_dependencies,omitempty"`
			SkillDependencies     []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
			ClearSkillDeps        bool                     `json:"clear_skill_dependencies,omitempty"`
			Preconditions         []string                 `json:"preconditions,omitempty"`
			ClearPreconditions    bool                     `json:"clear_preconditions,omitempty"`
			Constraints           *SkillConstraints        `json:"constraints,omitempty"`
			Boundary              *SkillContractBoundary   `json:"boundary,omitempty"`
			RejectCycleCandidates bool                     `json:"reject_cycle_candidates,omitempty"`
			Reason                string                   `json:"reason"`
			CorrelationID         string                   `json:"correlation_id,omitempty"`
			Branches              []string                 `json:"branches,omitempty"`
			Retries               any                      `json:"retries,omitempty"`
			Scheduler             string                   `json:"scheduler,omitempty"`
			ControlFlow           string                   `json:"control_flow,omitempty"`
			ExecutionOrder        []string                 `json:"execution_order,omitempty"`
			Parallelism           int                      `json:"parallelism,omitempty"`
			ErrorFallbackGraph    string                   `json:"error_fallback_graph,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.SkillCompositionSvc.UpdateSkillCompositionDraft(ctx, auth, UpdateSkillCompositionDraftRequest{
			TenantRef:             auth.TenantID,
			EnvironmentID:         envID,
			SkillID:               in.SkillID,
			ExpectedRevision:      in.ExpectedRevision,
			ToolDependencies:      in.ToolDependencies,
			ClearToolDependencies: in.ClearToolDependencies,
			SkillDependencies:     in.SkillDependencies,
			ClearSkillDeps:        in.ClearSkillDeps,
			Preconditions:         in.Preconditions,
			ClearPreconditions:    in.ClearPreconditions,
			Constraints:           in.Constraints,
			Boundary:              in.Boundary,
			RejectCycleCandidates: in.RejectCycleCandidates,
			Reason:                in.Reason,
			CorrelationID:         in.CorrelationID,
			Branches:              in.Branches,
			Retries:               in.Retries,
			Scheduler:             in.Scheduler,
			ControlFlow:           in.ControlFlow,
			ExecutionOrder:        in.ExecutionOrder,
			Parallelism:           in.Parallelism,
			ErrorFallbackGraph:    in.ErrorFallbackGraph,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if res != nil && res.Skill != nil && validateStoreIdentifier(res.Skill.ID, "skill_id") == nil {
			target = "/studio/skills/" + url.PathEscape(res.Skill.ID)
			meta.version = res.Skill.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, target, "skill-composition-updated")

	case "/studio/skills/io/inspect":
		if h.cfg.SkillIOSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill I/O surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			Version       string `json:"version,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		view, errEnv := h.cfg.SkillIOSvc.InspectSkillIOContract(ctx, auth, InspectSkillIOContractRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: envID,
			SkillID:       in.SkillID,
			Version:       in.Version,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if view != nil {
			meta.version = view.SkillVersion
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, view, fallback, "skill-io-inspected")

	case "/studio/skills/io/validate":
		if h.cfg.SkillIOSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill I/O surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID     string         `json:"environment_id,omitempty"`
			SkillID           string         `json:"skill_id"`
			Version           string         `json:"version,omitempty"`
			ConsumerProduct   string         `json:"consumer_product,omitempty"`
			ConsumerObjectRef string         `json:"consumer_object_ref,omitempty"`
			Bindings          []InputBinding `json:"bindings,omitempty"`
			AIEnabled         bool           `json:"ai_enabled,omitempty"`
			CorrelationID     string         `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		stampStudioBindingScopes(in.Bindings, auth.TenantID, envID)
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.SkillIOSvc.ValidateSkillIOBindings(ctx, auth, ValidateSkillIOBindingsRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     envID,
			SkillID:           in.SkillID,
			Version:           in.Version,
			ConsumerProduct:   in.ConsumerProduct,
			ConsumerObjectRef: in.ConsumerObjectRef,
			Bindings:          in.Bindings,
			AIEnabled:         in.AIEnabled,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.SkillVersion
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backURL := buildStudioRedirectURL(fallback, meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSkillIOValidationHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/io/suggest":
		if h.cfg.SkillIOSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill I/O surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID   string   `json:"environment_id,omitempty"`
			SkillID         string   `json:"skill_id"`
			Version         string   `json:"version,omitempty"`
			ConsumerProduct string   `json:"consumer_product,omitempty"`
			AvailableFields []string `json:"available_fields,omitempty"`
			AIEnabled       bool     `json:"ai_enabled,omitempty"`
			CorrelationID   string   `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.SkillIOSvc.SuggestSkillIOMappings(ctx, auth, SuggestSkillIOMappingsRequest{
			TenantRef:       auth.TenantID,
			EnvironmentID:   envID,
			SkillID:         in.SkillID,
			Version:         in.Version,
			ConsumerProduct: in.ConsumerProduct,
			AvailableFields: in.AvailableFields,
			AIEnabled:       in.AIEnabled,
			CorrelationID:   in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.SkillVersion
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backURL := buildStudioRedirectURL(fallback, meta, "")
			writeStudioHTML(w, http.StatusOK, renderStudioSkillIOSuggestionsHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/io/update":
		if h.cfg.SkillIOSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill I/O surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID               string                       `json:"environment_id,omitempty"`
			SkillID                     string                       `json:"skill_id"`
			ExpectedRevision            uint64                       `json:"expected_revision"`
			InputSchema                 []Parameter                  `json:"input_schema,omitempty"`
			ClearInputSchema            bool                         `json:"clear_input_schema,omitempty"`
			OutputSchema                []Parameter                  `json:"output_schema,omitempty"`
			ClearOutputSchema           bool                         `json:"clear_output_schema,omitempty"`
			ToolInputMappings           []SkillToolInputMapping      `json:"tool_input_mappings,omitempty"`
			ClearToolInputMappings      bool                         `json:"clear_tool_input_mappings,omitempty"`
			ConsumerOutputMappings      []SkillConsumerOutputMapping `json:"consumer_output_mappings,omitempty"`
			ClearConsumerOutputMappings bool                         `json:"clear_consumer_output_mappings,omitempty"`
			Reason                      string                       `json:"reason"`
			CorrelationID               string                       `json:"correlation_id,omitempty"`
			JSONSchema                  any                          `json:"json_schema,omitempty"`
			RuntimeSerializer           string                       `json:"runtime_serializer,omitempty"`
			AutoBindWorkflow            bool                         `json:"auto_bind_workflow,omitempty"`
			AllowAutoPromotion          bool                         `json:"allow_auto_promotion,omitempty"`
			RawSecret                   string                       `json:"raw_secret,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		envID, envErr := resolveValidatedStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		stampStudioToolInputMappingScopes(in.ToolInputMappings, auth.TenantID, envID)
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, envID)
		res, errEnv := h.cfg.SkillIOSvc.UpdateSkillIOMappingsDraft(ctx, auth, UpdateSkillIOMappingsDraftRequest{
			TenantRef:                   auth.TenantID,
			EnvironmentID:               envID,
			SkillID:                     in.SkillID,
			ExpectedRevision:            in.ExpectedRevision,
			InputSchema:                 in.InputSchema,
			ClearInputSchema:            in.ClearInputSchema,
			OutputSchema:                in.OutputSchema,
			ClearOutputSchema:           in.ClearOutputSchema,
			ToolInputMappings:           in.ToolInputMappings,
			ClearToolInputMappings:      in.ClearToolInputMappings,
			ConsumerOutputMappings:      in.ConsumerOutputMappings,
			ClearConsumerOutputMappings: in.ClearConsumerOutputMappings,
			Reason:                      in.Reason,
			CorrelationID:               in.CorrelationID,
			JSONSchema:                  in.JSONSchema,
			RuntimeSerializer:           in.RuntimeSerializer,
			AutoBindWorkflow:            in.AutoBindWorkflow,
			AllowAutoPromotion:          in.AllowAutoPromotion,
			RawSecret:                   in.RawSecret,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if res != nil && res.Skill != nil && validateStoreIdentifier(res.Skill.ID, "skill_id") == nil {
			target = "/studio/skills/" + url.PathEscape(res.Skill.ID)
			meta.version = res.Skill.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, target, "skill-io-updated")

	case "/studio/skills/versions/create":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID          string                       `json:"environment_id,omitempty"`
			SkillID                string                       `json:"skill_id"`
			BaseVersion            string                       `json:"base_version,omitempty"`
			NewVersion             string                       `json:"new_version"`
			TargetState            SkillFunctionalState         `json:"target_state,omitempty"`
			Name                   string                       `json:"name,omitempty"`
			DisplayName            string                       `json:"display_name,omitempty"`
			Purpose                string                       `json:"purpose,omitempty"`
			BehaviorSummary        string                       `json:"behavior_summary,omitempty"`
			IntendedConsumers      []string                     `json:"intended_consumers,omitempty"`
			InputSchema            []Parameter                  `json:"input_schema,omitempty"`
			OutputSchema           []Parameter                  `json:"output_schema,omitempty"`
			ToolInputMappings      []SkillToolInputMapping      `json:"tool_input_mappings,omitempty"`
			ConsumerOutputMappings []SkillConsumerOutputMapping `json:"consumer_output_mappings,omitempty"`
			ToolDependencies       []SkillToolDependencyRef     `json:"tool_dependencies,omitempty"`
			SkillDependencies      []SkillDependencyRef         `json:"skill_dependencies,omitempty"`
			Preconditions          []string                     `json:"preconditions,omitempty"`
			Constraints            *SkillConstraints            `json:"constraints,omitempty"`
			Boundary               *SkillContractBoundary       `json:"boundary,omitempty"`
			ChangeSummary          string                       `json:"change_summary,omitempty"`
			Reason                 string                       `json:"reason"`
			CorrelationID          string                       `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		stampEnv := reqEnv
		if stampEnv == "" && h.cfg.SkillSvc != nil && validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			if strings.TrimSpace(in.BaseVersion) != "" && isStrictPinnedSkillSemVer(in.BaseVersion) {
				if baseSk, bErr := h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, in.SkillID, in.BaseVersion, ""); bErr == nil && baseSk != nil {
					stampEnv = strings.TrimSpace(baseSk.EnvironmentID)
				}
			} else if baseSk, bErr := h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, in.SkillID, ""); bErr == nil && baseSk != nil {
				stampEnv = strings.TrimSpace(baseSk.EnvironmentID)
			}
		}
		if stampEnv == "" {
			stampEnv = strings.TrimSpace(auth.EnvironmentID)
		}
		stampStudioToolInputMappingScopes(in.ToolInputMappings, auth.TenantID, stampEnv)
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, stampEnv)
		res, errEnv := h.cfg.SkillVersionSvc.CreateSkillVersion(ctx, auth, CreateSkillVersionedRequest{
			TenantRef:              auth.TenantID,
			EnvironmentID:          reqEnv,
			SkillID:                in.SkillID,
			BaseVersion:            in.BaseVersion,
			NewVersion:             in.NewVersion,
			TargetState:            in.TargetState,
			Name:                   in.Name,
			DisplayName:            in.DisplayName,
			Purpose:                in.Purpose,
			BehaviorSummary:        in.BehaviorSummary,
			IntendedConsumers:      in.IntendedConsumers,
			InputSchema:            in.InputSchema,
			OutputSchema:           in.OutputSchema,
			ToolInputMappings:      in.ToolInputMappings,
			ConsumerOutputMappings: in.ConsumerOutputMappings,
			ToolDependencies:       in.ToolDependencies,
			SkillDependencies:      in.SkillDependencies,
			Preconditions:          in.Preconditions,
			Constraints:            in.Constraints,
			Boundary:               in.Boundary,
			ChangeSummary:          in.ChangeSummary,
			Reason:                 in.Reason,
			CorrelationID:          in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if res != nil && res.Skill != nil && validateStoreIdentifier(res.Skill.ID, "skill_id") == nil {
			target = "/studio/skills/" + url.PathEscape(res.Skill.ID)
			meta.version = res.Skill.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, res, target, "skill-version-created")

	case "/studio/skills/versions/compare":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			FromVersion   string `json:"from_version"`
			ToVersion     string `json:"to_version"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SkillVersionSvc.CompareSkillVersions(ctx, auth, CompareSkillVersionsRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			SkillID:       in.SkillID,
			FromVersion:   in.FromVersion,
			ToVersion:     in.ToVersion,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.FromVersion
			loc := buildStudioRedirectURL(fallback, meta, "skill-version-compared")
			sep := "?"
			if strings.Contains(loc, "?") {
				sep = "&"
			}
			loc += sep + "compare_with=" + url.QueryEscape(res.ToVersion)
			w.Header().Set("Location", loc)
			writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Skill Comparison Ready", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">View Skill Comparison Matrix</a></section></main>`))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/versions/compatibility":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			SkillVersion  string `json:"skill_version"`
			TargetVersion string `json:"target_version,omitempty"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctxEnv := reqEnv
		if ctxEnv == "" && h.cfg.SkillSvc != nil && validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			if strings.TrimSpace(in.SkillVersion) != "" && isStrictPinnedSkillSemVer(in.SkillVersion) {
				if sk, sErr := h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, in.SkillID, in.SkillVersion, ""); sErr == nil && sk != nil {
					ctxEnv = strings.TrimSpace(sk.EnvironmentID)
				}
			} else if sk, sErr := h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, in.SkillID, ""); sErr == nil && sk != nil {
				ctxEnv = strings.TrimSpace(sk.EnvironmentID)
			}
		}
		if ctxEnv == "" {
			ctxEnv = strings.TrimSpace(auth.EnvironmentID)
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, ctxEnv)
		res, errEnv := h.cfg.SkillVersionSvc.AssessSkillCompatibility(ctx, auth, AssessSkillCompatibilityRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			SkillID:       in.SkillID,
			SkillVersion:  in.SkillVersion,
			TargetVersion: in.TargetVersion,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			meta.version = res.SkillVersion
			loc := buildStudioRedirectURL(fallback, meta, "skill-version-compatibility-assessed")
			if strings.TrimSpace(res.TargetVersion) != "" {
				sep := "?"
				if strings.Contains(loc, "?") {
					sep = "&"
				}
				loc += sep + "compare_with=" + url.QueryEscape(res.TargetVersion)
			}
			w.Header().Set("Location", loc)
			writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Skill Compatibility Assessed", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">View Skill Compatibility</a></section></main>`))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/versions/deprecate":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID      string `json:"environment_id,omitempty"`
			SkillID            string `json:"skill_id"`
			SkillVersion       string `json:"skill_version"`
			Reason             string `json:"reason"`
			MigrationNotice    string `json:"migration_notice,omitempty"`
			ReplacementSkillID string `json:"replacement_skill_id,omitempty"`
			ReplacementVersion string `json:"replacement_version,omitempty"`
			TargetRetirementAt string `json:"target_retirement_at,omitempty"`
			CorrelationID      string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		var targetRet *time.Time
		if tr := strings.TrimSpace(in.TargetRetirementAt); tr != "" {
			parsed, pErr := time.Parse(time.RFC3339, tr)
			if pErr != nil {
				writeStudioPostError(w, r, auth, meta, NewError(ErrorCodeInvalidInput, "target_retirement_at must be a valid RFC3339 timestamp", GenerateCorrelationID(), http.StatusBadRequest, false), fallback)
				return
			}
			u := parsed.UTC()
			targetRet = &u
		}
		updated, errEnv := h.cfg.SkillVersionSvc.DeprecateSkillVersion(ctx, auth, DeprecateSkillVersionRequest{
			TenantRef:          auth.TenantID,
			EnvironmentID:      reqEnv,
			SkillID:            in.SkillID,
			SkillVersion:       in.SkillVersion,
			Reason:             in.Reason,
			MigrationNotice:    in.MigrationNotice,
			ReplacementSkillID: in.ReplacementSkillID,
			ReplacementVersion: in.ReplacementVersion,
			TargetRetirementAt: targetRet,
			CorrelationID:      in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if updated != nil {
			meta.version = updated.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"skill": updated, "no_silent_upgrade": true, "is_executable": false}, fallback, "skill-version-deprecated")

	case "/studio/skills/versions/supersede":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID   string `json:"environment_id,omitempty"`
			SkillID         string `json:"skill_id"`
			OlderVersion    string `json:"older_version"`
			NewerSkillID    string `json:"newer_skill_id,omitempty"`
			NewerVersion    string `json:"newer_version"`
			Reason          string `json:"reason"`
			MigrationNotice string `json:"migration_notice,omitempty"`
			CorrelationID   string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SkillVersionSvc.SupersedeSkillVersion(ctx, auth, SupersedeSkillVersionRequest{
			TenantRef:       auth.TenantID,
			EnvironmentID:   reqEnv,
			SkillID:         in.SkillID,
			OlderVersion:    in.OlderVersion,
			NewerSkillID:    in.NewerSkillID,
			NewerVersion:    in.NewerVersion,
			Reason:          in.Reason,
			MigrationNotice: in.MigrationNotice,
			CorrelationID:   in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil && res.OlderVersion != nil {
			meta.version = res.OlderVersion.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, res, fallback, "skill-version-superseded")

	case "/studio/skills/versions/disable":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			SkillVersion  string `json:"skill_version"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		updated, errEnv := h.cfg.SkillVersionSvc.DisableSkillVersion(ctx, auth, SkillVersionLifecycleActionRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			SkillID:       in.SkillID,
			SkillVersion:  in.SkillVersion,
			Reason:        in.Reason,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if updated != nil {
			meta.version = updated.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"skill": updated, "historical_ref_resolvable": true, "is_executable": false}, fallback, "skill-version-disabled")

	case "/studio/skills/versions/retire":
		if h.cfg.SkillVersionSvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill versioning surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID string `json:"environment_id,omitempty"`
			SkillID       string `json:"skill_id"`
			SkillVersion  string `json:"skill_version"`
			Reason        string `json:"reason"`
			CorrelationID string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		updated, errEnv := h.cfg.SkillVersionSvc.RetireSkillVersionReference(ctx, auth, SkillVersionLifecycleActionRequest{
			TenantRef:     auth.TenantID,
			EnvironmentID: reqEnv,
			SkillID:       in.SkillID,
			SkillVersion:  in.SkillVersion,
			Reason:        in.Reason,
			CorrelationID: in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if updated != nil {
			meta.version = updated.Version.SemVer
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"skill": updated, "historical_ref_resolvable": true, "is_executable": false}, fallback, "skill-version-retired")

	case "/studio/skills/discovery/search":
		if h.cfg.SkillDiscoverySvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill discovery surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID        string                 `json:"environment_id,omitempty"`
			Query                string                 `json:"query,omitempty"`
			OwnerID              string                 `json:"owner_id,omitempty"`
			States               []SkillFunctionalState `json:"states,omitempty"`
			DiscoveryStates      []SkillDiscoveryState  `json:"discovery_states,omitempty"`
			PinnedVersion        string                 `json:"pinned_version,omitempty"`
			RiskLevels           []RiskClassification   `json:"risk_levels,omitempty"`
			Availability         string                 `json:"availability,omitempty"`
			ConsumerProduct      string                 `json:"consumer_product,omitempty"`
			HasNonAIFallbackOnly bool                   `json:"has_non_ai_fallback_only,omitempty"`
			IncludeDeprecated    bool                   `json:"include_deprecated,omitempty"`
			ReturnOrigin         string                 `json:"return_origin,omitempty"`
			AIEnabled            bool                   `json:"ai_enabled,omitempty"`
			CorrelationID        string                 `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := "/studio/skills"
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctxEnv := reqEnv
		if ctxEnv == "" {
			ctxEnv = strings.TrimSpace(auth.EnvironmentID)
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, ctxEnv)

		// Pre-compute PRG redirect eligibility BEFORE DiscoverSkills so resultless 303 PRG POSTs pass
		// SkipAudit=true and let the follow-up GET /studio/skills record the search exactly once (zero double-counting
		// AND zero client-controlled ?notice= audit evasion, L2 Round 4 P2-1).
		wantsHTMLPost := studioWantsHTMLPost(r, meta.uiFlow)
		params := url.Values{}
		cannotEncodeInURL := false
		willPRGRedirect := false
		if wantsHTMLPost && auth.HasPermission(PermStudioSkillRead) {
			if strings.TrimSpace(in.Query) != "" {
				params.Set("q", strings.TrimSpace(in.Query))
			}
			for _, st := range in.States {
				if trimmed := strings.TrimSpace(string(st)); trimmed != "" {
					params.Add("state", trimmed)
				}
			}
			for _, ds := range in.DiscoveryStates {
				if trimmed := strings.TrimSpace(string(ds)); trimmed != "" {
					params.Add("discovery_state", trimmed)
				}
			}
			if strings.TrimSpace(in.PinnedVersion) != "" {
				params.Set("pinned_version", strings.TrimSpace(in.PinnedVersion))
			}
			if strings.TrimSpace(in.OwnerID) != "" {
				params.Set("owner", strings.TrimSpace(in.OwnerID))
			}
			if strings.TrimSpace(in.ConsumerProduct) != "" {
				params.Set("consumer", strings.TrimSpace(in.ConsumerProduct))
			}
			for _, rk := range in.RiskLevels {
				if trimmed := strings.TrimSpace(string(rk)); trimmed != "" {
					params.Add("risk", trimmed)
				}
			}
			if strings.TrimSpace(in.Availability) != "" {
				params.Set("availability", strings.TrimSpace(in.Availability))
			}
			if in.HasNonAIFallbackOnly {
				params.Set("has_non_ai_fallback_only", "true")
			}
			if in.IncludeDeprecated {
				params.Set("include_deprecated", "true")
			} else {
				params.Set("include_deprecated", "false")
			}
			retCandidate := meta.retPath
			if retCandidate == "" {
				retCandidate = strings.TrimSpace(in.ReturnOrigin)
			}
			if retCandidate != "" {
				params.Set("return", retCandidate)
			}
			params.Set("notice", "skill-discovery-filtered")
			encCandidate := params.Encode()
			// Render computed results directly when filters cannot be losslessly/safely represented in GET URL params
			// (e.g., explicit cross-environment override for multi-env caller, ai_enabled, >8 multi-values, or value >256 bytes).
			cannotEncodeInURL = (reqEnv != "" && reqEnv != strings.TrimSpace(auth.EnvironmentID)) ||
				in.AIEnabled || len(params["state"]) > 8 || len(params["discovery_state"]) > 8 || len(params["risk"]) > 8 || len(encCandidate) > 3800
			if !cannotEncodeInURL {
				for _, vs := range params {
					for _, v := range vs {
						if len(v) > 256 || strings.ContainsAny(v, "\x00\r\n") {
							cannotEncodeInURL = true
							break
						}
					}
					if cannotEncodeInURL {
						break
					}
				}
			}
			willPRGRedirect = !cannotEncodeInURL
		}

		res, errEnv := h.cfg.SkillDiscoverySvc.DiscoverSkills(ctx, auth, DiscoverSkillsRequest{
			TenantRef:            auth.TenantID,
			EnvironmentID:        reqEnv,
			Query:                in.Query,
			OwnerID:              in.OwnerID,
			States:               in.States,
			DiscoveryStates:      in.DiscoveryStates,
			PinnedVersion:        in.PinnedVersion,
			RiskLevels:           in.RiskLevels,
			Availability:         in.Availability,
			ConsumerProduct:      in.ConsumerProduct,
			HasNonAIFallbackOnly: in.HasNonAIFallbackOnly,
			IncludeDeprecated:    in.IncludeDeprecated,
			ReturnOrigin:         in.ReturnOrigin,
			AIEnabled:            in.AIEnabled,
			CorrelationID:        in.CorrelationID,
			SkipAudit:            willPRGRedirect,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if wantsHTMLPost {
			// For PermStudioLibraryRead-only callers (without PermStudioSkillRead), render restricted stubs
			// directly instead of redirecting to GET /studio/skills which requires PermStudioSkillRead (L2 P2-3).
			if !auth.HasPermission(PermStudioSkillRead) {
				writeStudioHTML(w, http.StatusOK, renderStudioRestrictedSkillDiscoveryHTML(auth, res, meta.retPath))
				return
			}
			retForRedirect := meta.retPath
			if retForRedirect == "" {
				retForRedirect = strings.TrimSpace(res.ReturnOrigin)
			}
			if cannotEncodeInURL {
				offline := IsStudioOffline(ctx)
				csrfTok := ComputeStudioCSRFTokenForRequest(h.csrfSecret, auth, r)
				eff := ""
				switch {
				case offline:
					eff = "offline"
				case len(res.Items) == 0:
					eff = "empty"
				case res.UIState == "partial":
					eff = "partial"
				case res.UIState == "stale":
					eff = "stale"
				}
				stSingle := ""
				if len(in.States) == 1 {
					stSingle = string(in.States[0])
				}
				rkSingle := ""
				if len(in.RiskLevels) == 1 {
					rkSingle = string(in.RiskLevels[0])
				}
				writeStudioHTML(w, http.StatusOK, renderStudioSkillsListHTML(
					auth, nil, res, stSingle, strings.TrimSpace(in.Query), strings.TrimSpace(in.OwnerID),
					strings.TrimSpace(in.ConsumerProduct), rkSingle, strings.TrimSpace(in.Availability),
					eff, res.CorrelationID, csrfTok, retForRedirect, "", offline,
				))
				return
			}
			if retForRedirect != "" {
				params.Set("return", retForRedirect)
			} else {
				params.Del("return")
			}
			loc := "/studio/skills"
			if enc := params.Encode(); enc != "" {
				loc += "?" + enc
			}
			w.Header().Set("Location", loc)
			writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Skill Discovery Ready", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">View Skill Discovery Results</a></section></main>`))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/discovery/compatibility":
		if h.cfg.SkillDiscoverySvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill discovery surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID         string `json:"environment_id,omitempty"`
			SkillID               string `json:"skill_id"`
			Version               string `json:"version,omitempty"`
			ConsumerProduct       string `json:"consumer_product"`
			ConsumerObjectRef     string `json:"consumer_object_ref,omitempty"`
			AcknowledgeDeprecated bool   `json:"acknowledge_deprecated,omitempty"`
			AIEnabled             bool   `json:"ai_enabled,omitempty"`
			CorrelationID         string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctxEnv := reqEnv
		if ctxEnv == "" && h.cfg.SkillSvc != nil && validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			if strings.TrimSpace(in.Version) != "" && isStrictPinnedSkillSemVer(in.Version) {
				if sk, sErr := h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, in.SkillID, in.Version, ""); sErr == nil && sk != nil {
					ctxEnv = strings.TrimSpace(sk.EnvironmentID)
				}
			} else if sk, sErr := h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, in.SkillID, ""); sErr == nil && sk != nil {
				ctxEnv = strings.TrimSpace(sk.EnvironmentID)
			}
		}
		if ctxEnv == "" {
			ctxEnv = strings.TrimSpace(auth.EnvironmentID)
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, ctxEnv)
		res, errEnv := h.cfg.SkillDiscoverySvc.AssessSkillConsumerCompatibility(ctx, auth, AssessSkillConsumerCompatibilityRequest{
			TenantRef:             auth.TenantID,
			EnvironmentID:         reqEnv,
			SkillID:               in.SkillID,
			Version:               in.Version,
			ConsumerProduct:       in.ConsumerProduct,
			ConsumerObjectRef:     in.ConsumerObjectRef,
			AcknowledgeDeprecated: in.AcknowledgeDeprecated,
			AIEnabled:             in.AIEnabled,
			CorrelationID:         in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil {
			meta.version = res.PinnedVersion
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			backURL := buildStudioRedirectURL(fallback, meta, "skill-discovery-compat-assessed")
			writeStudioHTML(w, http.StatusOK, renderStudioSkillReuseCompatHTML(auth, res, backURL, meta.retPath))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/links/list":
		if h.cfg.SkillDiscoverySvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill discovery surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID     string `json:"environment_id,omitempty"`
			SkillID           string `json:"skill_id,omitempty"`
			PinnedVersion     string `json:"pinned_version,omitempty"`
			ConsumerProduct   string `json:"consumer_product,omitempty"`
			ConsumerObjectRef string `json:"consumer_object_ref,omitempty"`
			IncludeRevoked    bool   `json:"include_revoked,omitempty"`
			CorrelationID     string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, true)
		if !ok {
			return
		}
		fallback := "/studio/skills"
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		res, errEnv := h.cfg.SkillDiscoverySvc.ListConsumerSkillLinks(ctx, auth, ListConsumerSkillLinksRequest{
			TenantRef:         auth.TenantID,
			EnvironmentID:     reqEnv,
			SkillID:           in.SkillID,
			PinnedVersion:     in.PinnedVersion,
			ConsumerProduct:   in.ConsumerProduct,
			ConsumerObjectRef: in.ConsumerObjectRef,
			IncludeRevoked:    in.IncludeRevoked,
			CorrelationID:     in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if studioWantsHTMLPost(r, meta.uiFlow) {
			loc := buildStudioRedirectURL(fallback, meta, "")
			w.Header().Set("Location", loc)
			writeStudioHTML(w, http.StatusSeeOther, wrapStudioHTMLDoc("CMDR Studio — Skill Links", `<main><section data-ui-redirect="true" role="status"><a href="`+escStudio(loc)+`">View Skill Links</a></section></main>`))
			return
		}
		writeStudioJSON(w, http.StatusOK, res)

	case "/studio/skills/links/create":
		if h.cfg.SkillDiscoverySvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill discovery surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID         string `json:"environment_id,omitempty"`
			SkillID               string `json:"skill_id"`
			PinnedVersion         string `json:"pinned_version"`
			ConsumerProduct       string `json:"consumer_product"`
			ConsumerObjectRef     string `json:"consumer_object_ref"`
			ExplicitConfirmation  bool   `json:"explicit_confirmation"`
			AcknowledgeDeprecated bool   `json:"acknowledge_deprecated,omitempty"`
			ReturnOrigin          string `json:"return_origin,omitempty"`
			Reason                string `json:"reason"`
			CorrelationID         string `json:"correlation_id,omitempty"`
			AutoBind              bool   `json:"auto_bind,omitempty"`
			AutoBindWorkflow      bool   `json:"auto_bind_workflow,omitempty"`
			AutoBindAgent         bool   `json:"auto_bind_agent,omitempty"`
			DeployOnLink          bool   `json:"deploy_on_link,omitempty"`
			RawSecret             string `json:"raw_secret,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		if validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			fallback = "/studio/skills/" + url.PathEscape(in.SkillID)
		}
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		ctxEnv := reqEnv
		if ctxEnv == "" && h.cfg.SkillSvc != nil && validateStoreIdentifier(in.SkillID, "skill_id") == nil {
			if strings.TrimSpace(in.PinnedVersion) != "" && isStrictPinnedSkillSemVer(in.PinnedVersion) {
				if sk, sErr := h.cfg.SkillSvc.InspectSkillVersion(ctx, auth, auth.TenantID, in.SkillID, in.PinnedVersion, ""); sErr == nil && sk != nil {
					ctxEnv = strings.TrimSpace(sk.EnvironmentID)
				}
			} else if sk, sErr := h.cfg.SkillSvc.InspectSkill(ctx, auth, auth.TenantID, in.SkillID, ""); sErr == nil && sk != nil {
				ctxEnv = strings.TrimSpace(sk.EnvironmentID)
			}
		}
		if ctxEnv == "" {
			ctxEnv = strings.TrimSpace(auth.EnvironmentID)
		}
		ctx = attachVerifiedStudioConsumerContext(ctx, auth, ctxEnv)
		res, errEnv := h.cfg.SkillDiscoverySvc.CreateConsumerSkillLink(ctx, auth, CreateConsumerSkillLinkRequest{
			TenantRef:             auth.TenantID,
			EnvironmentID:         reqEnv,
			SkillID:               in.SkillID,
			PinnedVersion:         in.PinnedVersion,
			ConsumerProduct:       in.ConsumerProduct,
			ConsumerObjectRef:     in.ConsumerObjectRef,
			ExplicitConfirmation:  in.ExplicitConfirmation,
			AcknowledgeDeprecated: in.AcknowledgeDeprecated,
			ReturnOrigin:          in.ReturnOrigin,
			Reason:                in.Reason,
			CorrelationID:         in.CorrelationID,
			AutoBind:              in.AutoBind,
			AutoBindWorkflow:      in.AutoBindWorkflow,
			AutoBindAgent:         in.AutoBindAgent,
			DeployOnLink:          in.DeployOnLink,
			RawSecret:             in.RawSecret,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		if res != nil && res.Link != nil {
			meta.version = res.Link.PinnedVersion
		}
		writeStudioPostSuccess(w, r, meta, http.StatusCreated, res, fallback, "skill-link-created")

	case "/studio/skills/links/revoke":
		if h.cfg.SkillDiscoverySvc == nil {
			writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill discovery surface not configured", GenerateCorrelationID(), http.StatusNotFound, false))
			return
		}
		type reqT struct {
			EnvironmentID    string `json:"environment_id,omitempty"`
			LinkID           string `json:"link_id"`
			ExpectedRevision uint64 `json:"expected_revision"`
			Reason           string `json:"reason"`
			CorrelationID    string `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		reqEnv, envErr := validateOptionalStudioEnv(auth, in.EnvironmentID, in.CorrelationID)
		if envErr != nil {
			writeStudioPostError(w, r, auth, meta, envErr, fallback)
			return
		}
		updated, errEnv := h.cfg.SkillDiscoverySvc.RevokeConsumerSkillLink(ctx, auth, RevokeConsumerSkillLinkRequest{
			TenantRef:        auth.TenantID,
			EnvironmentID:    reqEnv,
			LinkID:           in.LinkID,
			ExpectedRevision: in.ExpectedRevision,
			Reason:           in.Reason,
			CorrelationID:    in.CorrelationID,
		})
		if errEnv != nil {
			writeStudioPostError(w, r, auth, meta, errEnv, fallback)
			return
		}
		target := fallback
		if updated != nil && validateStoreIdentifier(updated.SkillID, "skill_id") == nil {
			target = "/studio/skills/" + url.PathEscape(updated.SkillID)
			meta.version = updated.PinnedVersion
		}
		writeStudioPostSuccess(w, r, meta, http.StatusOK, map[string]any{"link": updated, "non_destructive_revocation": true, "is_executable": false}, target, "skill-link-revoked")
	}
}

func stampStudioToolInputMappingScopes(mappings []SkillToolInputMapping, tenantID, envID string) {
	for i := range mappings {
		if mappings[i].SecretRef != nil {
			mappings[i].SecretRef.Mask()
			if strings.TrimSpace(mappings[i].SecretRef.TenantID) == "" {
				mappings[i].SecretRef.TenantID = tenantID
			}
			if strings.TrimSpace(mappings[i].SecretRef.EnvironmentID) == "" {
				mappings[i].SecretRef.EnvironmentID = envID
			}
		}
		if mappings[i].EntityRef != nil {
			if strings.TrimSpace(mappings[i].EntityRef.TenantID) == "" {
				mappings[i].EntityRef.TenantID = tenantID
			}
			if strings.TrimSpace(mappings[i].EntityRef.EnvironmentID) == "" {
				mappings[i].EntityRef.EnvironmentID = envID
			}
		}
		if mappings[i].QueryAssetRef != nil {
			if strings.TrimSpace(mappings[i].QueryAssetRef.TenantID) == "" {
				mappings[i].QueryAssetRef.TenantID = tenantID
			}
			if strings.TrimSpace(mappings[i].QueryAssetRef.EnvironmentID) == "" {
				mappings[i].QueryAssetRef.EnvironmentID = envID
			}
		}
	}
}

func validateOptionalStudioEnv(auth AuthContext, rawEnv, corrID string) (string, *ErrorEnvelope) {
	if strings.TrimSpace(rawEnv) == "" {
		return "", nil
	}
	return resolveValidatedStudioEnv(auth, rawEnv, corrID)
}

func skillInspectHref(raw string) string {
	tr := strings.TrimSpace(raw)
	if idPart, verPart, ok := parseSkillVersionRef(tr); ok {
		return "/studio/skills/" + url.PathEscape(idPart) + "?version=" + url.QueryEscape(verPart)
	}
	return "/studio/skills/" + url.PathEscape(tr)
}

var canonicalSkillLifecycleStates = []SkillFunctionalState{
	SkillStateDraft,
	SkillStateReviewReady,
	SkillStateAvailable,
	SkillStatePartial,
	SkillStateDeprecated,
	SkillStateDisabled,
	SkillStateSuperseded,
	SkillStateRetiredReference,
}

func allowedNextSkillStates(skill *SkillDefinition) []SkillFunctionalState {
	if skill == nil {
		return nil
	}
	var out []SkillFunctionalState
	for _, st := range canonicalSkillLifecycleStates {
		if !isAllowedSkillTransition(skill.FunctionalState, st) {
			continue
		}
		if skill.FunctionalState == SkillStateDisabled && st == SkillStateDraft && skill.Version.IsImmutable {
			continue
		}
		out = append(out, st)
	}
	return out
}

func maskSkillParamDefaultHTML(p Parameter) string {
	if p.DefaultValue == nil {
		return ""
	}
	if NormalizeFunctionalType(p.Type) == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name) {
		return "***"
	}
	return fmt.Sprintf("%v", p.DefaultValue)
}

func renderSkillParamTableHTML(heading string, params []Parameter) string {
	var b strings.Builder
	b.WriteString(`<section><h3>` + escStudio(heading) + `</h3>`)
	if len(params) == 0 {
		b.WriteString(`<p>None declared.</p></section>`)
		return b.String()
	}
	b.WriteString(`<table><thead><tr><th>Name</th><th>Type</th><th>Required</th><th>Description</th><th>Default</th></tr></thead><tbody>`)
	for _, p := range params {
		b.WriteString(`<tr><td>` + escStudio(p.Name) + `</td><td>` + escStudio(p.Type) + `</td><td>` + fmt.Sprintf("%t", p.Required) + `</td><td>` + escStudio(p.Description) + `</td><td>` + escStudio(maskSkillParamDefaultHTML(p)) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></section>`)
	return b.String()
}

func renderStudioSkillsListHTML(
	auth AuthContext,
	skills []*SkillDefinition,
	discoveryRes *DiscoverSkillsResult,
	stateFilter, queryFilter, ownerFilter, consumerFilter, riskFilter, availFilter, uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Skills (CAP-STD-010 / CAP-STD-014)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Skills</h1>`)
	b.WriteString(`<p data-executable="false" data-tool-invoke-inherited="false" data-no-auto-binding="true" data-deployment-deferred="STD-4">Skill != Tool != Workflow != Agent. Skill discovery and reuse never inherit Tool invocation permissions, never auto-bind, and never imply execution authority (REQ-PROD-006 / CAP-STD-010 / CAP-STD-014).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if discoveryRes != nil && discoveryRes.SharedSearchDegraded {
		b.WriteString(`<section data-shared-search-degraded="true" role="status"><p>` + escStudio(discoveryRes.PartialReason) + `</p></section>`)
	}
	b.WriteString(`<form method="GET" action="/studio/skills" data-form="skill-discovery-filter">`)
	b.WriteString(`<label>Search <input name="q" value="` + escStudio(queryFilter) + `" placeholder="Skill name, ID, purpose (AI off)"></label>`)
	b.WriteString(`<label>State <select name="state"><option value="">All states</option>`)
	for _, st := range canonicalSkillLifecycleStates {
		sel := ""
		if string(st) == stateFilter {
			sel = ` selected`
		}
		b.WriteString(`<option value="` + escStudio(string(st)) + `"` + sel + `>` + escStudio(string(st)) + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label>Owner <input name="owner" value="` + escStudio(ownerFilter) + `"></label>`)
	b.WriteString(`<label>Consumer <select name="consumer"><option value="">Any consumer</option>`)
	for _, cp := range []string{"command", "investigate", "studio"} {
		sel := ""
		if cp == strings.ToLower(consumerFilter) {
			sel = ` selected`
		}
		b.WriteString(`<option value="` + cp + `"` + sel + `>` + cp + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label>Risk <select name="risk"><option value="">Any risk</option>`)
	for _, rl := range []string{"low", "medium", "high", "critical"} {
		sel := ""
		if rl == strings.ToLower(riskFilter) {
			sel = ` selected`
		}
		b.WriteString(`<option value="` + rl + `"` + sel + `>` + rl + `</option>`)
	}
	b.WriteString(`</select></label>`)
	b.WriteString(`<label>Availability <select name="availability"><option value="">Any availability</option>`)
	for _, av := range []string{"available", "partial", "unavailable", "deprecated", "restricted"} {
		sel := ""
		if av == strings.ToLower(availFilter) {
			sel = ` selected`
		}
		b.WriteString(`<option value="` + av + `"` + sel + `>` + av + `</option>`)
	}
	b.WriteString(`</select></label>`)
	if returnPath != "" {
		b.WriteString(`<input type="hidden" name="return" value="` + escStudio(returnPath) + `">`)
	}
	b.WriteString(`<button type="submit">Filter</button></form>`)
	if discoveryRes != nil {
		b.WriteString(`<section aria-label="Skill Discovery Metrics" data-capability="CAP-STD-014" data-deterministic-only="true" data-ai-required="false">`)
		b.WriteString(`<p>Visible Skills: ` + fmt.Sprintf("%d", discoveryRes.TotalVisible) + ` | Explicit Reuse Links: ` + fmt.Sprintf("%d", discoveryRes.Metrics.ExplicitReuseLinkCount) + ` | Deprecated Reuse: ` + fmt.Sprintf("%d", discoveryRes.Metrics.DeprecatedReuseCount) + ` | Compatibility Failures: ` + fmt.Sprintf("%d", discoveryRes.Metrics.CompatibilityFailureCount) + ` | Silent-Binding Violations Blocked: ` + fmt.Sprintf("%d", discoveryRes.Metrics.SilentBindingViolationCount) + `</p>`)
		b.WriteString(`<table><thead><tr><th>Skill</th><th>Owner</th><th>Lifecycle</th><th>Discovery State</th><th>Risk</th><th>Version</th><th>AI / Non-AI Fallback</th><th>Deps</th><th>Tool Auth (Independent)</th><th>Active Links</th></tr></thead><tbody>`)
		for _, item := range discoveryRes.Items {
			ownerDisp := item.Owner.DisplayName
			if item.Owner.IsUnknown || strings.TrimSpace(ownerDisp) == "" {
				ownerDisp = "owner unknown"
			}
			aiDesc := "deterministic (no AI)"
			if item.IsAIPowered {
				if item.HasNonAIFallback {
					aiDesc = "AI-capable (non-AI fallback documented)"
				} else {
					aiDesc = "AI-powered (missing non-AI fallback)"
				}
			}
			toolAuthLbl := "authorized"
			if !item.AllToolDepsAuthorized {
				toolAuthLbl = "independent-permission-required (tool-invoke-not-inherited)"
			}
			b.WriteString(`<tr data-discovery-state="` + escStudio(string(item.DiscoveryState)) + `">`)
			b.WriteString(`<td><a href="` + escStudio(item.InspectPath) + `">` + escStudio(item.DisplayName) + ` (` + escStudio(item.SkillID) + `)</a></td>`)
			b.WriteString(`<td>` + escStudio(ownerDisp) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(item.LifecycleState)) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(item.DiscoveryState)) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(item.RiskClassification)) + `</td>`)
			b.WriteString(`<td>` + escStudio(item.PinnedVersion) + `</td>`)
			b.WriteString(`<td>` + escStudio(aiDesc) + `</td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%d total / %d missing", item.DependencyCount, item.MissingDependencyCount) + `</td>`)
			b.WriteString(`<td>` + escStudio(toolAuthLbl) + `</td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%d", item.ActiveConsumerLinkCount) + `</td>`)
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</tbody></table></section>`)
	} else {
		b.WriteString(`<table><thead><tr><th>Skill</th><th>Owner</th><th>State</th><th>Version</th><th>AI / Non-AI Fallback</th><th>Deps</th></tr></thead><tbody>`)
		for _, sk := range skills {
			if sk == nil {
				continue
			}
			ownerDisp := sk.Owner.DisplayName
			if sk.Owner.IsUnknown || strings.TrimSpace(ownerDisp) == "" {
				ownerDisp = "owner unknown"
			}
			aiDesc := "deterministic (no AI)"
			if sk.Constraints.IsAIPowered {
				if sk.Constraints.HasNonAIFallback {
					aiDesc = "AI-capable (non-AI fallback documented)"
				} else {
					aiDesc = "AI-powered (missing non-AI fallback)"
				}
			}
			href := "/studio/skills/" + escStudio(sk.ID)
			if returnPath != "" {
				href += "?return=" + url.QueryEscape(returnPath)
			}
			b.WriteString(`<tr>`)
			b.WriteString(`<td><a href="` + href + `">` + escStudio(sk.DisplayName) + ` (` + escStudio(sk.ID) + `)</a></td>`)
			b.WriteString(`<td>` + escStudio(ownerDisp) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(sk.FunctionalState)) + `</td>`)
			b.WriteString(`<td>` + escStudio(sk.Version.SemVer) + `</td>`)
			b.WriteString(`<td>` + escStudio(aiDesc) + `</td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%d tools / %d skills", len(sk.ToolDependencies), len(sk.SkillDependencies)) + `</td>`)
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</tbody></table>`)
	}

	canManage := auth.HasPermission(PermStudioSkillManage)
	if canManage {
		dis := studioDisabledAttr(offline)
		b.WriteString(`<h2>Create Draft Skill</h2><form method="POST" action="/studio/skills/create" data-form="skill-create">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", "", stateFilter))
		b.WriteString(`<label>Skill ID <input name="id" required></label>`)
		b.WriteString(`<label>Name <input name="name" required></label>`)
		b.WriteString(`<label>Display Name <input name="display_name"></label>`)
		b.WriteString(`<label>Initial SemVer <input name="semver" value="1.0.0"></label>`)
		b.WriteString(`<label>Purpose <input name="purpose" required></label>`)
		b.WriteString(`<label>Behavior Summary <input name="behavior_summary" required></label>`)
		b.WriteString(`<label>Owner ID <input name="owner_id" required></label>`)
		b.WriteString(`<label>Owner Name <input name="owner_name" required></label>`)
		b.WriteString(`<label>Owner Type <select name="owner_type"><option value="user">user</option><option value="team">team</option><option value="service">service</option></select></label>`)
		b.WriteString(`<label>Intended Consumers (CSV) <input name="intended_consumers" value="studio-library,investigate" required></label>`)
		b.WriteString(`<label>Preconditions (CSV) <input name="preconditions"></label>`)
		b.WriteString(`<label>Permission Limits (CSV) <input name="permission_limits" value="perm.studio.skill.read" required></label>`)
		b.WriteString(`<label>AI Limits (CSV) <input name="ai_limits"></label>`)
		b.WriteString(`<label>Explicit Limitations (CSV) <input name="explicit_limitations"></label>`)
		b.WriteString(`<label>AI Powered <select name="is_ai_powered"><option value="false">false</option><option value="true">true</option></select></label>`)
		b.WriteString(`<label>Has Non-AI Fallback <select name="has_non_ai_fallback"><option value="true">true</option><option value="false">false</option></select></label>`)
		b.WriteString(`<label>Non-AI Fallback Description <input name="non_ai_fallback_description"></label>`)
		b.WriteString(`<fieldset><legend>Input Parameter 0 (optional)</legend>`)
		b.WriteString(`<label>Name <input name="input_0_name"></label><label>Type <input name="input_0_type"></label><label>Required <select name="input_0_required"><option value="false">false</option><option value="true">true</option></select></label><label>Description <input name="input_0_description"></label></fieldset>`)
		b.WriteString(`<fieldset><legend>Output Parameter 0 (optional)</legend>`)
		b.WriteString(`<label>Name <input name="output_0_name"></label><label>Type <input name="output_0_type"></label><label>Required <select name="output_0_required"><option value="false">false</option><option value="true">true</option></select></label><label>Description <input name="output_0_description"></label></fieldset>`)
		b.WriteString(`<fieldset><legend>Tool Dependency 0 (optional, invoke never inherited)</legend>`)
		b.WriteString(`<label>Tool ID <input name="tool_dep_0_tool_id"></label><label>Pinned Version <input name="tool_dep_0_pinned_version"></label><label>Required <select name="tool_dep_0_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="tool_dep_0_purpose"></label></fieldset>`)
		b.WriteString(`<fieldset><legend>Skill Dependency 0 (optional)</legend>`)
		b.WriteString(`<label>Skill ID <input name="skill_dep_0_skill_id"></label><label>Pinned Version <input name="skill_dep_0_pinned_version"></label><label>Required <select name="skill_dep_0_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="skill_dep_0_purpose"></label></fieldset>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Create Draft Skill</button></form>`)
	} else {
		b.WriteString(`<p data-permission-gate="perm.studio.skill.manage" role="note">Read-only view: Skill creation requires perm.studio.skill.manage.</p>`)
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Skills", b.String())
}

func renderStudioSkillDetailHTML(
	auth AuthContext,
	skill *SkillDefinition,
	versions []*SkillDefinition,
	valRes *SkillValidationResult,
	compGraph *SkillCompositionGraph,
	ioContract *SkillIOContractView,
	versionDetail *SkillVersionDetailView,
	compat *SkillCompatibilityAssessmentResult,
	comparison *CompareSkillVersionsResult,
	reuseInsp *SkillReuseInspectionResult,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	title := "Skill Detail (STD-SKL-001)"
	activeObj := ""
	if skill != nil {
		title = "Skill " + skill.ID + " (STD-SKL-001)"
		activeObj = "skill:" + skill.ID + "@" + skill.Version.SemVer
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Skill Detail (STD-SKL-001)", activeObj, returnPath))
	b.WriteString(`<main><h1>` + escStudio(title) + `</h1>`)
	b.WriteString(`<p data-executable="false" data-tool-invoke-inherited="false" data-deployment-deferred="STD-4">Reusable capability contract only: Tool invocation permissions are NOT inherited; publishing/deployment remains deferred to STD-4 (CAP-STD-010).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))

	if skill != nil {
		ownerDisp := skill.Owner.DisplayName
		if skill.Owner.IsUnknown || strings.TrimSpace(ownerDisp) == "" {
			ownerDisp = "owner unknown"
		}
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>ID</dt><dd>` + escStudio(skill.ID) + `</dd>`)
		b.WriteString(`<dt>Name</dt><dd>` + escStudio(skill.Name) + `</dd>`)
		b.WriteString(`<dt>Display Name</dt><dd>` + escStudio(skill.DisplayName) + `</dd>`)
		b.WriteString(`<dt>Tenant</dt><dd>` + escStudio(skill.TenantID) + `</dd>`)
		b.WriteString(`<dt>Environment</dt><dd>` + escStudio(skill.EnvironmentID) + `</dd>`)
		b.WriteString(`<dt>Purpose</dt><dd>` + escStudio(skill.Purpose) + `</dd>`)
		b.WriteString(`<dt>Reusable Behavior</dt><dd>` + escStudio(skill.BehaviorSummary) + `</dd>`)
		b.WriteString(`<dt>Owner</dt><dd>` + escStudio(ownerDisp) + ` (id=` + escStudio(skill.Owner.OwnerID) + `, type=` + escStudio(skill.Owner.OwnerType) + `)</dd>`)
		b.WriteString(`<dt>Functional State</dt><dd>` + escStudio(string(skill.FunctionalState)) + `</dd>`)
		b.WriteString(`<dt>Version</dt><dd>` + escStudio(skill.Version.SemVer) + ` (version_id=` + escStudio(skill.Version.VersionID) + `, immutable=` + fmt.Sprintf("%t", skill.Version.IsImmutable) + `)</dd>`)
		b.WriteString(`<dt>Revision</dt><dd>` + fmt.Sprintf("%d", skill.Revision) + `</dd>`)
		b.WriteString(`<dt>Created At</dt><dd>` + escStudio(skill.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")) + `</dd>`)
		b.WriteString(`<dt>Updated At</dt><dd>` + escStudio(skill.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z")) + `</dd>`)
		if skill.Supersedes != "" {
			b.WriteString(`<dt>Supersedes</dt><dd><a href="` + escStudio(skillInspectHref(skill.Supersedes)) + `">` + escStudio(skill.Supersedes) + `</a></dd>`)
		}
		if skill.SupersededBy != "" {
			b.WriteString(`<dt>Superseded By</dt><dd><a href="` + escStudio(skillInspectHref(skill.SupersededBy)) + `">` + escStudio(skill.SupersededBy) + `</a> (no silent upgrade)</dd>`)
		}
		b.WriteString(`<dt>Intended Consumers</dt><dd>` + escStudio(strings.Join(skill.IntendedConsumers, ", ")) + `</dd>`)
		b.WriteString(`<dt>Preconditions</dt><dd>` + escStudio(strings.Join(skill.Preconditions, ", ")) + `</dd>`)
		b.WriteString(`<dt>Permission Limits</dt><dd>` + escStudio(strings.Join(skill.Constraints.PermissionLimits, ", ")) + `</dd>`)
		b.WriteString(`<dt>AI Limits</dt><dd>` + escStudio(strings.Join(skill.Constraints.AILimits, ", ")) + `</dd>`)
		b.WriteString(`<dt>AI Powered</dt><dd>` + fmt.Sprintf("%t", skill.Constraints.IsAIPowered) + ` | Has Non-AI Fallback: ` + fmt.Sprintf("%t", skill.Constraints.HasNonAIFallback) + ` (` + escStudio(skill.Constraints.NonAIFallbackDescription) + `)</dd>`)
		b.WriteString(`<dt>Explicit Limitations</dt><dd>` + escStudio(strings.Join(skill.Constraints.ExplicitLimitations, ", ")) + `</dd>`)
		b.WriteString(`</dl>`)

		b.WriteString(renderSkillParamTableHTML("Input Schema", skill.InputSchema))
		b.WriteString(renderSkillParamTableHTML("Output Schema", skill.OutputSchema))

		b.WriteString(`<section aria-label="Declared Dependencies"><h2>Declared Dependencies</h2>`)
		b.WriteString(`<h3>Tool Dependencies (<span data-tool-invoke-inherited="false">tool-invoke-not-inherited</span>)</h3>`)
		if len(skill.ToolDependencies) == 0 {
			b.WriteString(`<p>None declared.</p>`)
		} else {
			b.WriteString(`<ul>`)
			for _, td := range skill.ToolDependencies {
				reqLbl := "optional"
				if td.Required {
					reqLbl = "required"
				}
				b.WriteString(`<li><a href="/studio/tools/` + escStudio(td.ToolID) + `?version=` + escStudio(td.PinnedVersion) + `">` + escStudio(td.ToolID) + `@` + escStudio(td.PinnedVersion) + `</a> [` + reqLbl + `] — ` + escStudio(td.Purpose) + ` (tool-invoke-not-inherited)</li>`)
			}
			b.WriteString(`</ul>`)
		}
		b.WriteString(`<h3>Skill Dependencies</h3>`)
		if len(skill.SkillDependencies) == 0 {
			b.WriteString(`<p>None declared.</p>`)
		} else {
			b.WriteString(`<ul>`)
			for _, sd := range skill.SkillDependencies {
				reqLbl := "optional"
				if sd.Required {
					reqLbl = "required"
				}
				b.WriteString(`<li><a href="/studio/skills/` + escStudio(sd.SkillID) + `?version=` + escStudio(sd.PinnedVersion) + `">` + escStudio(sd.SkillID) + `@` + escStudio(sd.PinnedVersion) + `</a> [` + reqLbl + `] — ` + escStudio(sd.Purpose) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		b.WriteString(`</section>`)

		if valRes != nil {
			b.WriteString(`<section aria-label="Deterministic contract validation" data-valid="` + fmt.Sprintf("%t", valRes.Valid) + `" data-resolved-state="` + escStudio(string(valRes.ResolvedState)) + `">`)
			b.WriteString(`<h2>Deterministic Validation (AI-Off Core Path)</h2>`)
			b.WriteString(`<p>Valid: ` + fmt.Sprintf("%t", valRes.Valid) + ` | Resolved State: ` + escStudio(string(valRes.ResolvedState)) + ` | Deterministic: ` + fmt.Sprintf("%t", valRes.DeterministicValidationUsed) + ` | AI Used: ` + fmt.Sprintf("%t", valRes.AIUsed) + ` | Core Path AI-Off: ` + fmt.Sprintf("%t", valRes.CorePathFunctionalWithAIOff) + ` | Substituted: false | Tool Invoke Inherited: false | Correlation: ` + escStudio(valRes.CorrelationID) + `</p>`)
			if len(valRes.MissingDependencies) > 0 {
				b.WriteString(`<p data-missing-dependencies="true">Missing / Unavailable Required Dependencies: ` + escStudio(strings.Join(valRes.MissingDependencies, ", ")) + `</p>`)
			}
			if len(valRes.CyclePath) > 0 {
				b.WriteString(`<p data-cycle-path="true" role="alert">Dependency Cycle: ` + escStudio(strings.Join(valRes.CyclePath, " -> ")) + `</p>`)
			}
			if len(valRes.Dependencies) > 0 {
				b.WriteString(`<ul>`)
				for _, d := range valRes.Dependencies {
					hop := "direct"
					if d.Transitive {
						hop = fmt.Sprintf("transitive depth=%d via=%s", d.Depth, strings.Join(d.ViaPath, " -> "))
					}
					b.WriteString(`<li>` + escStudio(d.Kind) + `:` + escStudio(d.RefID) + `@` + escStudio(d.PinnedVersion) + ` [` + escStudio(hop) + `, effective_required=` + fmt.Sprintf("%t", d.EffectiveRequired) + `] — ` + escStudio(d.Status) + ` (` + escStudio(d.Reason) + `; substituted=false, tool_invoke_inherited=false)</li>`)
				}
				b.WriteString(`</ul>`)
			}
			if len(valRes.Issues) > 0 {
				b.WriteString(`<ul>`)
				for _, iss := range valRes.Issues {
					b.WriteString(`<li data-issue-severity="` + escStudio(string(iss.Severity)) + `">[` + escStudio(string(iss.Severity)) + `] ` + escStudio(iss.Field) + ` (` + escStudio(iss.Code) + `): ` + escStudio(iss.Message) + `</li>`)
				}
				b.WriteString(`</ul>`)
			}
			b.WriteString(`</section>`)
		}

		if compGraph != nil {
			b.WriteString(`<section aria-label="Skill Composition Graph" data-capability="CAP-STD-011" data-composition-state="` + escStudio(string(compGraph.CompositionState)) + `" data-composition-not-orchestration="true" data-tool-invoke-inherited="false">`)
			b.WriteString(`<h2>Skill Composition &amp; Dependency Graph (CAP-STD-011)</h2>`)
			b.WriteString(`<p>State: <strong>` + escStudio(string(compGraph.CompositionState)) + `</strong> | Composition != Workflow Orchestration (STD-2) | Tool Invoke Inherited: <strong>false</strong> | Substituted: <strong>false</strong> | Masked Dependencies: ` + fmt.Sprintf("%d", compGraph.MaskedDependencyCount) + `</p>`)
			if len(compGraph.Nodes) > 0 {
				b.WriteString(`<table><thead><tr><th>Kind</th><th>Ref</th><th>Version</th><th>Depth</th><th>Required</th><th>Status</th><th>Owner</th><th>Inspect</th></tr></thead><tbody>`)
				for _, nd := range compGraph.Nodes {
					linkHTML := "restricted"
					if !nd.Masked && nd.InspectPath != "" {
						linkHTML = `<a href="` + escStudio(nd.InspectPath) + `">Inspect</a>`
					}
					b.WriteString(`<tr><td>` + escStudio(nd.Kind) + `</td><td>` + escStudio(nd.RefID) + `</td><td>` + escStudio(nd.PinnedVersion) + `</td><td>` + fmt.Sprintf("%d", nd.Depth) + `</td><td>` + fmt.Sprintf("%t", nd.EffectiveRequired) + `</td><td>` + escStudio(nd.Status) + `</td><td>` + escStudio(nd.OwnerDisplay) + `</td><td>` + linkHTML + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			b.WriteString(`<p data-compatibility-context="` + escStudio(compGraph.CompatibilityContext.OverallStatus) + `">Settings Provider/Runtime Freshness: <strong>` + escStudio(compGraph.CompatibilityContext.OverallStatus) + `</strong> (` + fmt.Sprintf("%d", len(compGraph.CompatibilityContext.Providers)) + ` projection(s))</p>`)
			if len(compGraph.CycleCandidatePaths) > 0 {
				b.WriteString(`<ul data-cycle-candidates="true" role="alert">`)
				for _, cp := range compGraph.CycleCandidatePaths {
					b.WriteString(`<li>Cycle candidate: ` + escStudio(strings.Join(cp, " -> ")) + `</li>`)
				}
				b.WriteString(`</ul>`)
			}
			if len(compGraph.Incompatibilities) > 0 {
				b.WriteString(`<ul data-composition-incompatibilities="true">`)
				for _, inc := range compGraph.Incompatibilities {
					b.WriteString(`<li>[` + escStudio(inc.Severity) + `] ` + escStudio(inc.Code) + ` (` + escStudio(inc.Kind) + `:` + escStudio(inc.RefID) + `@` + escStudio(inc.PinnedVersion) + `): ` + escStudio(inc.Reason) + `</li>`)
				}
				b.WriteString(`</ul>`)
			}
			b.WriteString(`<form method="POST" action="/studio/skills/composition/validate" data-form="skill-composition-validate">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<button type="submit">Validate Composition Graph (AI Off)</button></form>`)
			if auth.HasPermission(PermStudioSkillManage) && skill.FunctionalState.IsMutable() && !skill.Version.IsImmutable {
				b.WriteString(`<form method="POST" action="/studio/skills/composition/update" data-form="skill-composition-update">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
				b.WriteString(`<label>Preconditions (CSV) <input name="preconditions" value="` + escStudio(strings.Join(skill.Preconditions, ", ")) + `"></label>`)
				for i, td := range skill.ToolDependencies {
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_tool_id" value="` + escStudio(td.ToolID) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_pinned_version" value="` + escStudio(td.PinnedVersion) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", td.Required) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_purpose" value="` + escStudio(td.Purpose) + `">`)
				}
				nextCompTD := len(skill.ToolDependencies)
				b.WriteString(`<label>Add Tool Dep ID <input name="tool_dep_` + fmt.Sprintf("%d", nextCompTD) + `_tool_id"></label><label>Version <input name="tool_dep_` + fmt.Sprintf("%d", nextCompTD) + `_pinned_version"></label><label>Required <select name="tool_dep_` + fmt.Sprintf("%d", nextCompTD) + `_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="tool_dep_` + fmt.Sprintf("%d", nextCompTD) + `_purpose"></label>`)
				for i, sd := range skill.SkillDependencies {
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_skill_id" value="` + escStudio(sd.SkillID) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_pinned_version" value="` + escStudio(sd.PinnedVersion) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", sd.Required) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_purpose" value="` + escStudio(sd.Purpose) + `">`)
				}
				nextCompSD := len(skill.SkillDependencies)
				b.WriteString(`<label>Add Skill Dep ID <input name="skill_dep_` + fmt.Sprintf("%d", nextCompSD) + `_skill_id"></label><label>Version <input name="skill_dep_` + fmt.Sprintf("%d", nextCompSD) + `_pinned_version"></label><label>Required <select name="skill_dep_` + fmt.Sprintf("%d", nextCompSD) + `_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="skill_dep_` + fmt.Sprintf("%d", nextCompSD) + `_purpose"></label>`)
				b.WriteString(`<label>Reject Cycle Candidates <select name="reject_cycle_candidates"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Clear Tool Deps <select name="clear_tool_dependencies"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Clear Skill Deps <select name="clear_skill_dependencies"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Clear Preconditions <select name="clear_preconditions"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + studioDisabledAttr(offline) + `>Update Composition Draft</button></form>`)
			}
			b.WriteString(`</section>`)
		}

		if ioContract != nil {
			b.WriteString(`<section aria-label="Skill I/O and Parameter Contract" data-capability="CAP-STD-012" data-io-state="` + escStudio(string(ioContract.State)) + `" data-raw-secrets-allowed="false" data-tool-invoke-inherited="false" data-auto-promotion-forbidden="true">`)
			b.WriteString(`<h2>Skill Input, Output &amp; Parameter Contract (CAP-STD-012)</h2>`)
			b.WriteString(`<p>I/O State: <strong>` + escStudio(string(ioContract.State)) + `</strong> | Functional Contract Only (technical format deferred) | Raw Secrets Allowed: <strong>false</strong> | Auto-Promotion: <strong>false</strong> | Tool Invoke Inherited: <strong>false</strong></p>`)
			if len(ioContract.SecretReferences) > 0 {
				b.WriteString(`<h3>Opaque Secret References (Owner: Platform Settings)</h3><table><thead><tr><th>Parameter</th><th>Opaque Ref ID</th><th>Owner</th><th>Masked Value</th><th>Auth Status</th></tr></thead><tbody>`)
				for _, sr := range ioContract.SecretReferences {
					b.WriteString(`<tr><td>` + escStudio(sr.ParameterName) + `</td><td>` + escStudio(sr.RefID) + `</td><td>Settings</td><td>***</td><td>` + escStudio(sr.AuthStatus) + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			if len(ioContract.ToolInputMappings) > 0 {
				b.WriteString(`<h3>Tool Input Mappings</h3><table><thead><tr><th>Tool</th><th>Target Param</th><th>Source Kind</th><th>Source Ref</th><th>Required</th></tr></thead><tbody>`)
				for _, tm := range ioContract.ToolInputMappings {
					srcDisp := tm.SkillInputName
					switch tm.SourceKind {
					case SkillIOMappingSourceSecretRef:
						if tm.SecretRef != nil {
							srcDisp = "Settings:" + tm.SecretRef.RefID + " (***)"
						} else {
							srcDisp = "Settings:***"
						}
					case SkillIOMappingSourceEntityRef:
						if tm.EntityRef != nil {
							srcDisp = "entity:" + tm.EntityRef.RefID
						}
					case SkillIOMappingSourceAssetRef:
						if tm.QueryAssetRef != nil {
							srcDisp = "asset:" + tm.QueryAssetRef.AssetID
						}
					case SkillIOMappingSourceLiteral:
						if tm.IsSensitive || looksLikeSensitiveParamName(tm.TargetParameter) || containsSecretInAny(tm.LiteralValue) {
							srcDisp = "***"
						} else {
							srcDisp = fmt.Sprintf("%v", tm.LiteralValue)
						}
					}
					b.WriteString(`<tr><td>` + escStudio(tm.ToolID) + `@` + escStudio(tm.ToolVersion) + `</td><td>` + escStudio(tm.TargetParameter) + `</td><td>` + escStudio(string(tm.SourceKind)) + `</td><td>` + escStudio(srcDisp) + `</td><td>` + fmt.Sprintf("%t", tm.Required) + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			if len(ioContract.ConsumerOutputMappings) > 0 {
				b.WriteString(`<h3>Consumer Output Mappings (AutoPromoted=false)</h3><table><thead><tr><th>Skill Output</th><th>Consumer</th><th>Consumer Field</th><th>Source Tool Output</th><th>Required</th></tr></thead><tbody>`)
				for _, om := range ioContract.ConsumerOutputMappings {
					srcTool := ""
					if om.SourceToolID != "" {
						srcTool = om.SourceToolID + "@" + om.SourceToolVersion + "." + om.SourceToolOutputField
					}
					b.WriteString(`<tr><td>` + escStudio(om.SkillOutputName) + `</td><td>` + escStudio(om.ConsumerProduct) + `</td><td>` + escStudio(om.ConsumerField) + `</td><td>` + escStudio(srcTool) + `</td><td>` + fmt.Sprintf("%t", om.Required) + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			if len(ioContract.Issues) > 0 {
				b.WriteString(`<ul data-io-issues="true" role="alert">`)
				for _, iss := range ioContract.Issues {
					b.WriteString(`<li>[` + escStudio(string(iss.State)) + `] ` + escStudio(iss.Field) + ` (` + escStudio(iss.Code) + `): ` + escStudio(iss.Message) + `</li>`)
				}
				b.WriteString(`</ul>`)
			}
			// Class 1 deterministic binding validation form
			skillInputContractForForm := &ToolInputContract{
				ToolID:      skill.ID,
				ToolVersion: skill.Version.SemVer,
				TenantID:    skill.TenantID,
				Parameters:  make([]InputParameterDefinition, 0, len(skill.InputSchema)),
			}
			for _, p := range skill.InputSchema {
				ft := NormalizeFunctionalType(p.Type)
				var secPol *SecretRefPolicy
				if ft == FunctionalTypeSecretRef {
					secPol = &SecretRefPolicy{AllowPlaintext: false}
				}
				skillInputContractForForm.Parameters = append(skillInputContractForForm.Parameters, InputParameterDefinition{
					Name:            p.Name,
					FunctionalType:  ft,
					Required:        p.Required,
					IsSensitive:     ft == FunctionalTypeSecretRef || looksLikeSensitiveParamName(p.Name),
					SecretRefPolicy: secPol,
				})
			}
			b.WriteString(`<form method="POST" action="/studio/skills/io/validate" data-form="skill-io-validate">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<label>Consumer Product <input name="consumer_product" value="investigate"></label>`)
			b.WriteString(renderStudioTypedBindingFieldsHTML(skillInputContractForForm))
			b.WriteString(`<button type="submit">Validate I/O Bindings (Deterministic AI Off)</button></form>`)

			// Class 1 deterministic AI-off mapping suggestion form
			b.WriteString(`<form method="POST" action="/studio/skills/io/suggest" data-form="skill-io-suggest">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<label>Consumer Product <input name="consumer_product" value="investigate"></label>`)
			b.WriteString(`<label>Available Fields (CSV) <input name="available_fields" placeholder="host_id,secret_ref"></label>`)
			b.WriteString(`<button type="submit">Suggest Mappings (Deterministic AI Off)</button></form>`)

			// Class 2 draft I/O mapping update form preserving all existing tool_map_* and out_map_* entries!
			if auth.HasPermission(PermStudioSkillManage) && skill.FunctionalState.IsMutable() && !skill.Version.IsImmutable {
				b.WriteString(`<form method="POST" action="/studio/skills/io/update" data-form="skill-io-update">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
				for i, tm := range ioContract.ToolInputMappings {
					idx := fmt.Sprintf("tool_map_%d_", i)
					b.WriteString(`<input type="hidden" name="` + idx + `tool_id" value="` + escStudio(tm.ToolID) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `tool_version" value="` + escStudio(tm.ToolVersion) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `target_parameter" value="` + escStudio(tm.TargetParameter) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `source_kind" value="` + escStudio(string(tm.SourceKind)) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `skill_input_name" value="` + escStudio(tm.SkillInputName) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `required" value="` + fmt.Sprintf("%t", tm.Required) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `is_sensitive" value="` + fmt.Sprintf("%t", tm.IsSensitive) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `description" value="` + escStudio(tm.Description) + `">`)
					switch tm.SourceKind {
					case SkillIOMappingSourceSecretRef:
						if tm.SecretRef != nil {
							b.WriteString(`<input type="hidden" name="` + idx + `secret_ref_id" value="` + escStudio(tm.SecretRef.RefID) + `">`)
							b.WriteString(`<input type="hidden" name="` + idx + `secret_type" value="` + escStudio(tm.SecretRef.SecretType) + `">`)
						}
					case SkillIOMappingSourceEntityRef:
						if tm.EntityRef != nil {
							b.WriteString(`<input type="hidden" name="` + idx + `entity_ref_id" value="` + escStudio(tm.EntityRef.RefID) + `">`)
							b.WriteString(`<input type="hidden" name="` + idx + `entity_kind" value="` + escStudio(tm.EntityRef.Kind) + `">`)
						}
					case SkillIOMappingSourceAssetRef:
						if tm.QueryAssetRef != nil {
							b.WriteString(`<input type="hidden" name="` + idx + `query_asset_id" value="` + escStudio(tm.QueryAssetRef.AssetID) + `">`)
						}
					case SkillIOMappingSourceLiteral:
						if !tm.IsSensitive && tm.LiteralValue != nil && !looksLikeSensitiveParamName(tm.TargetParameter) && !containsSecretInAny(tm.LiteralValue) {
							if sLit, isStr := tm.LiteralValue.(string); isStr {
								b.WriteString(`<input type="hidden" name="` + idx + `literal_value" value="` + escStudio(sLit) + `">`)
							} else if rawLit, mErr := json.Marshal(tm.LiteralValue); mErr == nil {
								b.WriteString(`<input type="hidden" name="` + idx + `literal_value_json" value="` + escStudio(string(rawLit)) + `">`)
							}
						}
					}
				}
				nextTM := len(ioContract.ToolInputMappings)
				tmPfx := fmt.Sprintf("tool_map_%d_", nextTM)
				b.WriteString(`<fieldset><legend>Add Tool Input Mapping (no raw secrets)</legend>`)
				b.WriteString(`<label>Tool ID <input name="` + tmPfx + `tool_id"></label>`)
				b.WriteString(`<label>Tool Version <input name="` + tmPfx + `tool_version"></label>`)
				b.WriteString(`<label>Target Param <input name="` + tmPfx + `target_parameter"></label>`)
				b.WriteString(`<label>Source Kind <select name="` + tmPfx + `source_kind"><option value="skill-input">skill-input</option><option value="secret-ref">secret-ref</option><option value="entity-ref">entity-ref</option><option value="asset-ref">asset-ref</option><option value="literal">literal</option></select></label>`)
				b.WriteString(`<label>Skill Input Name <input name="` + tmPfx + `skill_input_name"></label>`)
				b.WriteString(`<label>Secret Ref ID (Settings) <input name="` + tmPfx + `secret_ref_id"></label>`)
				b.WriteString(`<label>Secret Type <input name="` + tmPfx + `secret_type"></label>`)
				b.WriteString(`<label>Entity Ref ID <input name="` + tmPfx + `entity_ref_id"></label>`)
				b.WriteString(`<label>Entity Kind <input name="` + tmPfx + `entity_kind"></label>`)
				b.WriteString(`<label>Query Asset ID <input name="` + tmPfx + `query_asset_id"></label>`)
				b.WriteString(`<label>Literal Value (non-secret) <input name="` + tmPfx + `literal_value"></label>`)
				b.WriteString(`<label>Required <select name="` + tmPfx + `required"><option value="true">true</option><option value="false">false</option></select></label></fieldset>`)

				for i, om := range ioContract.ConsumerOutputMappings {
					idx := fmt.Sprintf("out_map_%d_", i)
					b.WriteString(`<input type="hidden" name="` + idx + `skill_output_name" value="` + escStudio(om.SkillOutputName) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `consumer_product" value="` + escStudio(om.ConsumerProduct) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `consumer_field" value="` + escStudio(om.ConsumerField) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `functional_type" value="` + escStudio(om.FunctionalType) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `source_tool_id" value="` + escStudio(om.SourceToolID) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `source_tool_version" value="` + escStudio(om.SourceToolVersion) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `source_tool_output_field" value="` + escStudio(om.SourceToolOutputField) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `required" value="` + fmt.Sprintf("%t", om.Required) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `is_sensitive" value="` + fmt.Sprintf("%t", om.IsSensitive) + `">`)
					b.WriteString(`<input type="hidden" name="` + idx + `description" value="` + escStudio(om.Description) + `">`)
				}
				nextOM := len(ioContract.ConsumerOutputMappings)
				omPfx := fmt.Sprintf("out_map_%d_", nextOM)
				b.WriteString(`<fieldset><legend>Add Consumer Output Mapping (AutoPromoted=false)</legend>`)
				b.WriteString(`<label>Skill Output <input name="` + omPfx + `skill_output_name"></label>`)
				b.WriteString(`<label>Consumer Product <input name="` + omPfx + `consumer_product"></label>`)
				b.WriteString(`<label>Consumer Field <input name="` + omPfx + `consumer_field"></label>`)
				b.WriteString(`<label>Source Tool ID <input name="` + omPfx + `source_tool_id"></label>`)
				b.WriteString(`<label>Source Tool Version <input name="` + omPfx + `source_tool_version"></label>`)
				b.WriteString(`<label>Source Tool Field <input name="` + omPfx + `source_tool_output_field"></label></fieldset>`)

				b.WriteString(`<label>Clear Tool Input Mappings <select name="clear_tool_input_mappings"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Clear Output Mappings <select name="clear_consumer_output_mappings"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + studioDisabledAttr(offline) + `>Update I/O Mappings Draft</button></form>`)
			}
			b.WriteString(`</section>`)
		}

		if len(versions) > 0 {
			b.WriteString(`<h2>Versions</h2><ul>`)
			for _, v := range versions {
				b.WriteString(`<li><a href="/studio/skills/` + escStudio(skill.ID) + `?version=` + escStudio(v.Version.SemVer) + `">` + escStudio(v.Version.SemVer) + ` (` + escStudio(string(v.FunctionalState)) + `)</a></li>`)
			}
			b.WriteString(`</ul>`)
		}

		if versionDetail != nil || compat != nil || comparison != nil {
			b.WriteString(`<section aria-label="Skill Versioning, Lifecycle and Deprecation" data-capability="CAP-STD-013" data-no-silent-upgrade="true" data-deployment-deferred="STD-4">`)
			b.WriteString(`<h2>Skill Versioning, Lifecycle &amp; Deprecation (CAP-STD-013)</h2>`)
			if versionDetail != nil {
				b.WriteString(`<p data-canonical-state="` + escStudio(versionDetail.CanonicalState) + `" data-historical-resolvable="true">Pinned Version: <strong>` + escStudio(versionDetail.PinnedVersion) + `</strong> | State: <strong>` + escStudio(versionDetail.CanonicalState) + `</strong> | Historical Ref Resolvable: <strong>true</strong> | Silent Upgrade: <strong>false</strong></p>`)
				b.WriteString(`<p>` + escStudio(versionDetail.ReproducibilityImpact) + `</p>`)
				if versionDetail.DeprecationNotice != nil {
					b.WriteString(`<div data-deprecation-notice="true" role="status"><p><strong>Deprecated</strong> by ` + escStudio(versionDetail.DeprecationNotice.DeprecatedBy) + `: ` + escStudio(versionDetail.DeprecationNotice.Reason) + `</p>`)
					if versionDetail.DeprecationNotice.MigrationNotice != "" {
						b.WriteString(`<p>Migration Notice: ` + escStudio(versionDetail.DeprecationNotice.MigrationNotice) + `</p>`)
					}
					if versionDetail.MigrationLinkMissing {
						b.WriteString(`<p data-migration-link-missing="true">Warning: migration link or replacement notice is missing.</p>`)
					}
					b.WriteString(`</div>`)
				}
				if versionDetail.ReplacementRef != nil {
					b.WriteString(`<p data-replacement-ref="true">Replacement Pointer (no silent upgrade): <a href="` + escStudio(versionDetail.ReplacementRef.InspectPath) + `">` + escStudio(versionDetail.ReplacementRef.SkillID) + `@` + escStudio(versionDetail.ReplacementRef.Version) + `</a></p>`)
				}
				if versionDetail.DisabledNotice != nil {
					b.WriteString(`<p data-disabled-notice="true" role="status">Disabled by ` + escStudio(versionDetail.DisabledNotice.ActionBy) + `: ` + escStudio(versionDetail.DisabledNotice.Reason) + ` (historical ref resolvable)</p>`)
				}
				if versionDetail.RetiredNotice != nil {
					b.WriteString(`<p data-retired-notice="true" role="status">Retired-Reference (terminal read-only) by ` + escStudio(versionDetail.RetiredNotice.ActionBy) + `: ` + escStudio(versionDetail.RetiredNotice.Reason) + `</p>`)
				}
				b.WriteString(`<p data-version-metrics="true">Metrics — Deprecated Usage: ` + fmt.Sprintf("%d", versionDetail.Metrics.DeprecatedUsageCount) + ` | Incompatible Consumers: ` + fmt.Sprintf("%d", versionDetail.Metrics.IncompatibleConsumersCount) + ` | Orphaned Supersessions: ` + fmt.Sprintf("%d", versionDetail.Metrics.OrphanedSupersessionCount) + ` | Provenance Complete: ` + fmt.Sprintf("%t", versionDetail.Metrics.ProvenanceComplete) + `</p>`)
			}
			if compat != nil {
				b.WriteString(`<div data-skill-compatibility="` + escStudio(string(compat.OverallCompatibility)) + `" data-compat-ui-state="` + escStudio(compat.UIState) + `">`)
				b.WriteString(`<h3>Dependency &amp; Consumer Compatibility (Deterministic AI Off)</h3>`)
				b.WriteString(`<p>Overall: <strong>` + escStudio(string(compat.OverallCompatibility)) + `</strong> | UI State: <strong>` + escStudio(compat.UIState) + `</strong> | Permission-Filtered Consumers: ` + fmt.Sprintf("%d", compat.PermissionFilteredConsumers) + ` | Grants Execution: <strong>false</strong></p>`)
				if len(compat.DependencyResults) > 0 {
					b.WriteString(`<table><thead><tr><th>Kind</th><th>Ref</th><th>Version</th><th>Status</th><th>Reason</th></tr></thead><tbody>`)
					for _, dr := range compat.DependencyResults {
						b.WriteString(`<tr><td>` + escStudio(dr.Kind) + `</td><td>` + escStudio(dr.RefID) + `</td><td>` + escStudio(dr.PinnedVersion) + `</td><td>` + escStudio(string(dr.Status)) + `</td><td>` + escStudio(dr.Reason) + `</td></tr>`)
					}
					b.WriteString(`</tbody></table>`)
				}
				if len(compat.ConsumerResults) > 0 {
					b.WriteString(`<table><thead><tr><th>Consumer Kind</th><th>Consumer</th><th>Pinned</th><th>Status</th><th>Note</th></tr></thead><tbody>`)
					for _, cr := range compat.ConsumerResults {
						b.WriteString(`<tr><td>` + escStudio(cr.ConsumerKind) + `</td><td>` + escStudio(cr.ConsumerRef) + `</td><td>` + escStudio(cr.PinnedVersion) + `</td><td>` + escStudio(cr.Status) + `</td><td>` + escStudio(cr.Note) + `</td></tr>`)
					}
					b.WriteString(`</tbody></table>`)
				}
				b.WriteString(`</div>`)
			}
			if comparison != nil {
				b.WriteString(`<div data-skill-comparison="true" data-verdict="` + escStudio(string(comparison.Verdict)) + `" data-deterministic-matrix="true" data-ai-required="false">`)
				b.WriteString(`<h3>Version Comparison Matrix (` + escStudio(comparison.FromVersion) + ` -&gt; ` + escStudio(comparison.ToVersion) + `, AI Off)</h3>`)
				b.WriteString(`<p>Verdict: <strong>` + escStudio(string(comparison.Verdict)) + `</strong> | Breaking Changes: ` + fmt.Sprintf("%d", len(comparison.BreakingChanges)) + ` | Non-Breaking: ` + fmt.Sprintf("%d", len(comparison.NonBreakingChanges)) + `</p>`)
				if comparison.SemVerAlignmentWarning != "" {
					b.WriteString(`<p data-semver-warning="true" role="alert">` + escStudio(comparison.SemVerAlignmentWarning) + `</p>`)
				}
				b.WriteString(`<table><thead><tr><th>Dimension</th><th>From</th><th>To</th><th>Changed</th><th>Breaking</th><th>Assessment</th></tr></thead><tbody>`)
				for _, mr := range comparison.MatrixRows {
					b.WriteString(`<tr><td>` + escStudio(mr.Dimension) + `</td><td>` + escStudio(mr.FromValue) + `</td><td>` + escStudio(mr.ToValue) + `</td><td>` + fmt.Sprintf("%t", mr.Changed) + `</td><td>` + fmt.Sprintf("%t", mr.Breaking) + `</td><td>` + escStudio(mr.Assessment) + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
				if len(comparison.MigrationChecklist) > 0 {
					b.WriteString(`<ul data-migration-checklist="true">`)
					for _, item := range comparison.MigrationChecklist {
						b.WriteString(`<li>` + escStudio(item) + `</li>`)
					}
					b.WriteString(`</ul>`)
				}
				b.WriteString(`</div>`)
			}

			envHidden := ""
			if strings.TrimSpace(skill.EnvironmentID) != "" {
				envHidden = `<input type="hidden" name="environment_id" value="` + escStudio(skill.EnvironmentID) + `">`
			}
			// Class 0 Compare form & Class 1 Compatibility form (AI off, allowed offline)
			b.WriteString(`<form method="POST" action="/studio/skills/versions/compare" data-form="skill-version-compare">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(envHidden)
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="from_version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<label>Compare To Version <input name="to_version" placeholder="2.0.0" required></label>`)
			b.WriteString(`<button type="submit">Compare Versions (AI Off)</button></form>`)

			b.WriteString(`<form method="POST" action="/studio/skills/versions/compatibility" data-form="skill-version-compatibility">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(envHidden)
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="skill_version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<label>Optional Target Version <input name="target_version" placeholder="2.0.0"></label>`)
			b.WriteString(`<button type="submit">Assess Compatibility (AI Off)</button></form>`)

			if auth.HasPermission(PermStudioSkillManage) && auth.HasPermission(PermCmdrStudioVersionManage) {
				vDis := studioDisabledAttr(offline)
				b.WriteString(`<form method="POST" action="/studio/skills/versions/create" data-form="skill-version-create">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(envHidden)
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(skill.Version.SemVer) + `">`)
				b.WriteString(`<label>New Version <input name="new_version" placeholder="2.0.0" required></label>`)
				b.WriteString(`<label>Target State <select name="target_state"><option value="available">available</option><option value="draft">draft</option><option value="review-ready">review-ready</option></select></label>`)
				b.WriteString(`<label>Change Summary <input name="change_summary"></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + vDis + `>Create Versioned Snapshot</button></form>`)

				if skill.FunctionalState == SkillStateAvailable {
					b.WriteString(`<form method="POST" action="/studio/skills/versions/deprecate" data-form="skill-version-deprecate">`)
					b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
					b.WriteString(envHidden)
					b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
					b.WriteString(`<input type="hidden" name="skill_version" value="` + escStudio(skill.Version.SemVer) + `">`)
					b.WriteString(`<label>Replacement Skill ID <input name="replacement_skill_id" placeholder="` + escStudio(skill.ID) + `"></label>`)
					b.WriteString(`<label>Replacement Version <input name="replacement_version" placeholder="2.0.0"></label>`)
					b.WriteString(`<label>Migration Notice <input name="migration_notice"></label>`)
					b.WriteString(`<label>Reason <input name="reason" required></label>`)
					b.WriteString(`<button type="submit"` + vDis + `>Deprecate Version</button></form>`)
				}
				if skill.FunctionalState == SkillStateAvailable || skill.FunctionalState == SkillStateDeprecated {
					b.WriteString(`<form method="POST" action="/studio/skills/versions/supersede" data-form="skill-version-supersede">`)
					b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
					b.WriteString(envHidden)
					b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
					b.WriteString(`<input type="hidden" name="older_version" value="` + escStudio(skill.Version.SemVer) + `">`)
					b.WriteString(`<label>Newer Skill ID <input name="newer_skill_id" value="` + escStudio(skill.ID) + `"></label>`)
					b.WriteString(`<label>Newer Version <input name="newer_version" placeholder="2.0.0" required></label>`)
					b.WriteString(`<label>Migration Notice <input name="migration_notice"></label>`)
					b.WriteString(`<label>Reason <input name="reason" required></label>`)
					b.WriteString(`<button type="submit"` + vDis + `>Supersede Version</button></form>`)
				}
				if skill.FunctionalState != SkillStateDisabled && skill.FunctionalState != SkillStateRetiredReference {
					b.WriteString(`<form method="POST" action="/studio/skills/versions/disable" data-form="skill-version-disable">`)
					b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
					b.WriteString(envHidden)
					b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
					b.WriteString(`<input type="hidden" name="skill_version" value="` + escStudio(skill.Version.SemVer) + `">`)
					b.WriteString(`<label>Reason <input name="reason" required></label>`)
					b.WriteString(`<button type="submit"` + vDis + `>Disable Version</button></form>`)
				}
				if !skill.FunctionalState.IsMutable() && skill.FunctionalState != SkillStateRetiredReference {
					b.WriteString(`<form method="POST" action="/studio/skills/versions/retire" data-form="skill-version-retire">`)
					b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
					b.WriteString(envHidden)
					b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
					b.WriteString(`<input type="hidden" name="skill_version" value="` + escStudio(skill.Version.SemVer) + `">`)
					b.WriteString(`<label>Reason <input name="reason" required></label>`)
					b.WriteString(`<button type="submit"` + vDis + `>Retire Version Reference</button></form>`)
				}
			}
			b.WriteString(`</section>`)
		}

		if reuseInsp != nil {
			envHidden := ""
			if strings.TrimSpace(skill.EnvironmentID) != "" {
				envHidden = `<input type="hidden" name="environment_id" value="` + escStudio(skill.EnvironmentID) + `">`
			}
			b.WriteString(`<section aria-label="Skill Discovery, Reuse and Consumer Linking" data-capability="CAP-STD-014" data-discovery-state="` + escStudio(string(reuseInsp.DiscoveryState)) + `" data-visibility-distinct-from-tool-auth="true" data-no-auto-binding="true" data-no-silent-upgrade="true" data-tool-invoke-inherited="false" data-deployment-deferred="STD-4">`)
			b.WriteString(`<h2>Skill Discovery, Reuse &amp; Consumer Linking (CAP-STD-014)</h2>`)
			b.WriteString(`<p>Discovery State: <strong>` + escStudio(string(reuseInsp.DiscoveryState)) + `</strong> | Availability: <strong>` + escStudio(reuseInsp.AvailabilityStatus) + `</strong> | Risk: <strong>` + escStudio(string(reuseInsp.RiskClassification)) + `</strong> | Visibility != Tool Auth: <strong>true</strong> | Tool Invoke Inherited: <strong>false</strong> | AI Required: <strong>false</strong></p>`)
			if len(reuseInsp.MissingDependencies) > 0 {
				b.WriteString(`<p data-discovery-missing-deps="true" role="alert">Missing / Unavailable Dependencies (no silent substitution): ` + escStudio(strings.Join(reuseInsp.MissingDependencies, ", ")) + `</p>`)
			}
			if !reuseInsp.AllToolDependenciesAuthorized && len(reuseInsp.MissingToolPermissions) > 0 {
				b.WriteString(`<p data-tool-auth-distinct="true" role="note">Skill is visible, but independent Tool invocation permissions are absent: ` + escStudio(strings.Join(reuseInsp.MissingToolPermissions, ", ")) + ` (tool-invoke-not-inherited).</p>`)
			}
			if len(reuseInsp.DependencyPreviews) > 0 {
				b.WriteString(`<h3>Dependency Preview &amp; Independent Tool Authorization</h3><table><thead><tr><th>Kind</th><th>Ref</th><th>Version</th><th>Required</th><th>Status</th><th>Tool Auth</th><th>Missing Tool Perms</th><th>Reason</th></tr></thead><tbody>`)
				for _, dp := range reuseInsp.DependencyPreviews {
					b.WriteString(`<tr><td>` + escStudio(dp.Kind) + `</td><td>` + escStudio(dp.RefID) + `</td><td>` + escStudio(dp.PinnedVersion) + `</td><td>` + fmt.Sprintf("%t", dp.Required) + `</td><td>` + escStudio(dp.Status) + `</td><td>` + escStudio(dp.ToolAuthStatus) + `</td><td>` + escStudio(strings.Join(dp.MissingToolPermissions, ", ")) + `</td><td>` + escStudio(dp.Reason) + `</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			if len(reuseInsp.Suggestions) > 0 {
				b.WriteString(`<h3>Deterministic Compatibility Suggestions (AI Off)</h3><table data-ai-required="false" data-auto-applied="false"><thead><tr><th>Category</th><th>Summary</th><th>Action Hint</th><th>Auto-Applied</th></tr></thead><tbody>`)
				for _, sg := range reuseInsp.Suggestions {
					b.WriteString(`<tr><td>` + escStudio(sg.Category) + `</td><td>` + escStudio(sg.Summary) + `</td><td>` + escStudio(sg.ActionHint) + `</td><td>false</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			b.WriteString(`<h3>Active Explicit Consumer Reuse Links</h3>`)
			if reuseInsp.PermissionFilteredLinksCount > 0 {
				b.WriteString(`<p data-permission-filtered-links="` + fmt.Sprintf("%d", reuseInsp.PermissionFilteredLinksCount) + `">Additional consumer links exist in other tenant environments outside your current scope (count=` + fmt.Sprintf("%d", reuseInsp.PermissionFilteredLinksCount) + `; details masked).</p>`)
			}
			canManageLinks := auth.HasPermission(PermStudioSkillManage)
			lDis := studioDisabledAttr(offline)
			if len(reuseInsp.ActiveLinks) == 0 {
				b.WriteString(`<p>No active explicit consumer reuse links for this pinned version.</p>`)
			} else {
				b.WriteString(`<table><thead><tr><th>Link ID</th><th>Consumer</th><th>Consumer Object</th><th>Pinned Version</th><th>Snapshot</th><th>Live Drift</th><th>Action</th></tr></thead><tbody>`)
				for _, lnk := range reuseInsp.ActiveLinks {
					b.WriteString(`<tr><td>` + escStudio(lnk.LinkID) + `</td><td>` + escStudio(lnk.ConsumerProduct) + ` (` + escStudio(lnk.ConsumerOwner) + `)</td><td>` + escStudio(lnk.ConsumerObjectRef) + `</td><td>` + escStudio(lnk.PinnedVersion) + `</td><td>` + escStudio(string(lnk.CompatibilitySnapshot.DiscoveryState)) + `</td><td>` + escStudio(lnk.LiveDriftNotice) + `</td><td>`)
					if canManageLinks {
						lnkEnvHidden := envHidden
						if strings.TrimSpace(lnk.EnvironmentID) != "" {
							lnkEnvHidden = `<input type="hidden" name="environment_id" value="` + escStudio(lnk.EnvironmentID) + `">`
						}
						b.WriteString(`<form method="POST" action="/studio/skills/links/revoke" data-form="skill-link-revoke">`)
						b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
						b.WriteString(lnkEnvHidden)
						b.WriteString(`<input type="hidden" name="link_id" value="` + escStudio(lnk.LinkID) + `">`)
						b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", lnk.Revision) + `">`)
						b.WriteString(`<input name="reason" placeholder="Revocation reason" required><button type="submit"` + lDis + `>Revoke Link</button></form>`)
					} else {
						b.WriteString(`read-only`)
					}
					b.WriteString(`</td></tr>`)
				}
				b.WriteString(`</tbody></table>`)
			}
			b.WriteString(`<h3>Assess Consumer Compatibility (Class 1, AI Off)</h3><form method="POST" action="/studio/skills/discovery/compatibility" data-form="skill-discovery-compat">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(envHidden)
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
			b.WriteString(`<label>Consumer Product <select name="consumer_product" required><option value="investigate">investigate</option><option value="command">command</option><option value="studio">studio</option></select></label>`)
			b.WriteString(`<label>Consumer Object Ref <input name="consumer_object_ref" placeholder="case:case-001"></label>`)
			b.WriteString(`<label>Acknowledge Deprecated <select name="acknowledge_deprecated"><option value="false">false</option><option value="true">true</option></select></label>`)
			b.WriteString(`<button type="submit">Assess Compatibility (AI Off)</button></form>`)
			if canManageLinks {
				b.WriteString(`<h3>Create Explicit Consumer Reuse Link (Class 2, No Auto-Binding)</h3><form method="POST" action="/studio/skills/links/create" data-form="skill-link-create">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(envHidden)
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="pinned_version" value="` + escStudio(skill.Version.SemVer) + `">`)
				b.WriteString(`<label>Consumer Product <select name="consumer_product" required><option value="investigate">investigate</option><option value="command">command</option><option value="studio">studio</option></select></label>`)
				b.WriteString(`<label>Consumer Object Ref <input name="consumer_object_ref" placeholder="case:case-001" required></label>`)
				b.WriteString(`<label>Explicit Confirmation <select name="explicit_confirmation" required><option value="true">true</option><option value="false">false</option></select></label>`)
				b.WriteString(`<label>Acknowledge Deprecated <select name="acknowledge_deprecated"><option value="false">false</option><option value="true">true</option></select></label>`)
				b.WriteString(`<label>Return Origin <input name="return_origin" value="` + escStudio(returnPath) + `"></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + lDis + `>Create Explicit Reuse Link</button></form>`)
			}
			b.WriteString(`</section>`)
		}

		b.WriteString(`<section aria-label="Provenance and Audit Trail"><h2>Provenance &amp; Audit Trail</h2>`)
		b.WriteString(`<p>Created By: ` + escStudio(skill.Provenance.CreatedBy) + ` | Updated By: ` + escStudio(skill.Provenance.UpdatedBy) + ` | Chain: ` + escStudio(strings.Join(skill.Provenance.ProvenanceChain, " -> ")) + `</p>`)
		if len(skill.AuditTrail) > 0 {
			b.WriteString(`<table><thead><tr><th>Timestamp</th><th>Actor</th><th>Action</th><th>Version</th><th>Reason</th><th>Correlation</th></tr></thead><tbody>`)
			for _, ae := range skill.AuditTrail {
				b.WriteString(`<tr><td>` + escStudio(ae.Timestamp.UTC().Format("2006-01-02T15:04:05Z")) + `</td><td>` + escStudio(ae.Actor) + `</td><td>` + escStudio(ae.Action) + `</td><td>` + escStudio(ae.Version) + `</td><td>` + escStudio(ae.Reason) + `</td><td>` + escStudio(ae.CorrelationID) + `</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
		b.WriteString(`</section>`)

		dis := studioDisabledAttr(offline)
		canManage := auth.HasPermission(PermStudioSkillManage)
		nextStates := allowedNextSkillStates(skill)

		// Class 1 deterministic validation (always available to PermStudioSkillRead, including offline).
		b.WriteString(`<h2>Validate Contract (Class 1)</h2><form method="POST" action="/studio/skills/validate" data-form="skill-validate">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
		b.WriteString(`<button type="submit">Validate Deterministic</button></form>`)

		if canManage {
			if skill.FunctionalState.IsMutable() && !skill.Version.IsImmutable {
				b.WriteString(`<h2>Update Draft Skill (Class 2)</h2><form method="POST" action="/studio/skills/update" data-form="skill-update">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
				b.WriteString(`<label>Name <input name="name" value="` + escStudio(skill.Name) + `"></label>`)
				b.WriteString(`<label>Display Name <input name="display_name" value="` + escStudio(skill.DisplayName) + `"></label>`)
				b.WriteString(`<label>Purpose <input name="purpose" value="` + escStudio(skill.Purpose) + `"></label>`)
				b.WriteString(`<label>Behavior Summary <input name="behavior_summary" value="` + escStudio(skill.BehaviorSummary) + `"></label>`)
				b.WriteString(`<label>Owner ID <input name="owner_id" value="` + escStudio(skill.Owner.OwnerID) + `"></label>`)
				b.WriteString(`<label>Owner Name <input name="owner_name" value="` + escStudio(skill.Owner.OwnerName) + `"></label>`)
				b.WriteString(`<label>Owner Type <input name="owner_type" value="` + escStudio(skill.Owner.OwnerType) + `"></label>`)
				b.WriteString(`<label>Intended Consumers (CSV) <input name="intended_consumers" value="` + escStudio(strings.Join(skill.IntendedConsumers, ",")) + `"></label>`)
				b.WriteString(`<label>Preconditions (CSV) <input name="preconditions" value="` + escStudio(strings.Join(skill.Preconditions, ",")) + `"></label>`)
				b.WriteString(`<label>Permission Limits (CSV) <input name="permission_limits" value="` + escStudio(strings.Join(skill.Constraints.PermissionLimits, ",")) + `"></label>`)
				b.WriteString(`<label>AI Limits (CSV) <input name="ai_limits" value="` + escStudio(strings.Join(skill.Constraints.AILimits, ",")) + `"></label>`)
				b.WriteString(`<label>Explicit Limitations (CSV) <input name="explicit_limitations" value="` + escStudio(strings.Join(skill.Constraints.ExplicitLimitations, ",")) + `"></label>`)
				aiFalseSel, aiTrueSel := ` selected`, ``
				if skill.Constraints.IsAIPowered {
					aiFalseSel, aiTrueSel = ``, ` selected`
				}
				fbFalseSel, fbTrueSel := ` selected`, ``
				if skill.Constraints.HasNonAIFallback {
					fbFalseSel, fbTrueSel = ``, ` selected`
				}
				b.WriteString(`<label>AI Powered <select name="is_ai_powered"><option value="false"` + aiFalseSel + `>false</option><option value="true"` + aiTrueSel + `>true</option></select></label>`)
				b.WriteString(`<label>Has Non-AI Fallback <select name="has_non_ai_fallback"><option value="true"` + fbTrueSel + `>true</option><option value="false"` + fbFalseSel + `>false</option></select></label>`)
				b.WriteString(`<label>Non-AI Fallback Description <input name="non_ai_fallback_description" value="` + escStudio(skill.Constraints.NonAIFallbackDescription) + `"></label>`)
				for i, p := range skill.InputSchema {
					b.WriteString(`<input type="hidden" name="input_` + fmt.Sprintf("%d", i) + `_name" value="` + escStudio(p.Name) + `">`)
					b.WriteString(`<input type="hidden" name="input_` + fmt.Sprintf("%d", i) + `_type" value="` + escStudio(p.Type) + `">`)
					b.WriteString(`<input type="hidden" name="input_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", p.Required) + `">`)
					b.WriteString(`<input type="hidden" name="input_` + fmt.Sprintf("%d", i) + `_description" value="` + escStudio(p.Description) + `">`)
					if p.DefaultValue != nil && NormalizeFunctionalType(p.Type) != FunctionalTypeSecretRef && !looksLikeSensitiveParamName(p.Name) {
						if rawDef, mErr := json.Marshal(p.DefaultValue); mErr == nil {
							b.WriteString(`<input type="hidden" name="input_` + fmt.Sprintf("%d", i) + `_default_value_json" value="` + escStudio(string(rawDef)) + `">`)
						}
					}
				}
				nextIn := len(skill.InputSchema)
				b.WriteString(`<label>Add Input Name <input name="input_` + fmt.Sprintf("%d", nextIn) + `_name"></label><label>Type <input name="input_` + fmt.Sprintf("%d", nextIn) + `_type"></label><label>Required <select name="input_` + fmt.Sprintf("%d", nextIn) + `_required"><option value="false">false</option><option value="true">true</option></select></label><label>Description <input name="input_` + fmt.Sprintf("%d", nextIn) + `_description"></label>`)
				for i, p := range skill.OutputSchema {
					b.WriteString(`<input type="hidden" name="output_` + fmt.Sprintf("%d", i) + `_name" value="` + escStudio(p.Name) + `">`)
					b.WriteString(`<input type="hidden" name="output_` + fmt.Sprintf("%d", i) + `_type" value="` + escStudio(p.Type) + `">`)
					b.WriteString(`<input type="hidden" name="output_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", p.Required) + `">`)
					b.WriteString(`<input type="hidden" name="output_` + fmt.Sprintf("%d", i) + `_description" value="` + escStudio(p.Description) + `">`)
					if p.DefaultValue != nil && NormalizeFunctionalType(p.Type) != FunctionalTypeSecretRef && !looksLikeSensitiveParamName(p.Name) {
						if rawDef, mErr := json.Marshal(p.DefaultValue); mErr == nil {
							b.WriteString(`<input type="hidden" name="output_` + fmt.Sprintf("%d", i) + `_default_value_json" value="` + escStudio(string(rawDef)) + `">`)
						}
					}
				}
				nextOut := len(skill.OutputSchema)
				b.WriteString(`<label>Add Output Name <input name="output_` + fmt.Sprintf("%d", nextOut) + `_name"></label><label>Type <input name="output_` + fmt.Sprintf("%d", nextOut) + `_type"></label><label>Required <select name="output_` + fmt.Sprintf("%d", nextOut) + `_required"><option value="false">false</option><option value="true">true</option></select></label><label>Description <input name="output_` + fmt.Sprintf("%d", nextOut) + `_description"></label>`)
				for i, td := range skill.ToolDependencies {
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_tool_id" value="` + escStudio(td.ToolID) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_pinned_version" value="` + escStudio(td.PinnedVersion) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", td.Required) + `">`)
					b.WriteString(`<input type="hidden" name="tool_dep_` + fmt.Sprintf("%d", i) + `_purpose" value="` + escStudio(td.Purpose) + `">`)
				}
				nextTD := len(skill.ToolDependencies)
				b.WriteString(`<label>Add Tool Dep ID <input name="tool_dep_` + fmt.Sprintf("%d", nextTD) + `_tool_id"></label><label>Version <input name="tool_dep_` + fmt.Sprintf("%d", nextTD) + `_pinned_version"></label><label>Required <select name="tool_dep_` + fmt.Sprintf("%d", nextTD) + `_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="tool_dep_` + fmt.Sprintf("%d", nextTD) + `_purpose"></label>`)
				for i, sd := range skill.SkillDependencies {
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_skill_id" value="` + escStudio(sd.SkillID) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_pinned_version" value="` + escStudio(sd.PinnedVersion) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_required" value="` + fmt.Sprintf("%t", sd.Required) + `">`)
					b.WriteString(`<input type="hidden" name="skill_dep_` + fmt.Sprintf("%d", i) + `_purpose" value="` + escStudio(sd.Purpose) + `">`)
				}
				nextSD := len(skill.SkillDependencies)
				b.WriteString(`<label>Add Skill Dep ID <input name="skill_dep_` + fmt.Sprintf("%d", nextSD) + `_skill_id"></label><label>Version <input name="skill_dep_` + fmt.Sprintf("%d", nextSD) + `_pinned_version"></label><label>Required <select name="skill_dep_` + fmt.Sprintf("%d", nextSD) + `_required"><option value="true">true</option><option value="false">false</option></select></label><label>Purpose <input name="skill_dep_` + fmt.Sprintf("%d", nextSD) + `_purpose"></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + dis + `>Save Draft</button></form>`)
			}

			if skill.FunctionalState != SkillStateSuperseded && skill.FunctionalState != SkillStateRetiredReference {
				b.WriteString(`<h2>Create Version (STD-SKL-001)</h2><form method="POST" action="/studio/skills/version" data-form="skill-version">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
				b.WriteString(`<label>New SemVer <input name="new_semver" placeholder="2.0.0" required></label>`)
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + dis + `>Create Version</button></form>`)
			}

			if len(nextStates) > 0 {
				hasSuperseded := false
				b.WriteString(`<h2>Transition Lifecycle State</h2><form method="POST" action="/studio/skills/lifecycle" data-form="skill-lifecycle">`)
				b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
				b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
				b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
				b.WriteString(`<label>Target State <select name="target_state" required>`)
				for _, st := range nextStates {
					if st == SkillStateSuperseded {
						hasSuperseded = true
					}
					b.WriteString(`<option value="` + escStudio(string(st)) + `">` + escStudio(string(st)) + `</option>`)
				}
				b.WriteString(`</select></label>`)
				if hasSuperseded {
					b.WriteString(`<label>Superseded By (required for superseded) <input name="superseded_by_skill_id"></label>`)
				}
				b.WriteString(`<label>Reason <input name="reason" required></label>`)
				b.WriteString(`<button type="submit"` + dis + `>Transition State</button></form>`)
			} else if skill.FunctionalState == SkillStateDisabled && skill.Version.IsImmutable {
				b.WriteString(`<p data-immutability-notice="true">This disabled version is immutable; create a new draft version to resume authoring.</p>`)
			}
		} else {
			b.WriteString(`<p data-permission-gate="perm.studio.skill.manage" role="note">Read-only access: Skill authoring, versioning, and lifecycle transitions require perm.studio.skill.manage.</p>`)
		}

		b.WriteString(`<h2>Project Read-Only Consumer Reference (Command / Investigate / Studio)</h2><form method="POST" action="/studio/skills/consumer-ref" data-form="skill-consumer-ref">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
		b.WriteString(`<input type="hidden" name="ai_enabled" value="false">`)
		b.WriteString(`<label>Consumer Product <select name="consumer_product" required><option value="studio">studio</option><option value="command">command</option><option value="investigate" selected>investigate</option></select></label>`)
		b.WriteString(`<label>Consumer Object Ref <input name="consumer_object_ref"></label>`)
		b.WriteString(`<label>Return Origin <input name="return_origin" value="` + escStudio(returnPath) + `"></label>`)
		b.WriteString(`<button type="submit">Project Consumer Reference</button></form>`)

		// Canonical STD-SKL-001 Inspector (03-design-system/components/inspector.md, 8 sections).
		b.WriteString(`<aside role="complementary" aria-label="Inspector" data-component="inspector" data-object-id="` + escStudio(activeObj) + `">`)
		b.WriteString(`<section data-inspector-section="header"><h2>` + escStudio(skill.DisplayName) + `</h2><p><code>` + escStudio(activeObj) + `</code> | state=` + escStudio(string(skill.FunctionalState)) + ` | immutable=` + fmt.Sprintf("%t", skill.Version.IsImmutable) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="overview"><h3>Overview</h3><p>` + escStudio(skill.Purpose) + ` | Owner: ` + escStudio(ownerDisp) + ` | Consumers: ` + escStudio(strings.Join(skill.IntendedConsumers, ", ")) + ` | Executable: false | Deployment: deferred STD-4</p></section>`)
		b.WriteString(`<section data-inspector-section="why"><h3>Why / Validation</h3>`)
		if valRes != nil {
			b.WriteString(`<p>Valid=` + fmt.Sprintf("%t", valRes.Valid) + ` | Resolved=` + escStudio(string(valRes.ResolvedState)) + ` | Missing=` + fmt.Sprintf("%d", len(valRes.MissingDependencies)) + ` | Issues=` + fmt.Sprintf("%d", len(valRes.Issues)) + `</p>`)
		}
		b.WriteString(`<p>Preconditions: ` + escStudio(strings.Join(skill.Preconditions, ", ")) + ` | Limitations: ` + escStudio(strings.Join(skill.Constraints.ExplicitLimitations, ", ")) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="relations"><h3>Relations</h3><p>Tools: ` + fmt.Sprintf("%d", len(skill.ToolDependencies)) + ` (tool-invoke-not-inherited) | Skills: ` + fmt.Sprintf("%d", len(skill.SkillDependencies)) + ` | Supersedes: ` + escStudio(skill.Supersedes) + ` | SupersededBy: ` + escStudio(skill.SupersededBy) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="evidence"><h3>Contract Evidence</h3><p>Inputs: ` + fmt.Sprintf("%d", len(skill.InputSchema)) + ` | Outputs: ` + fmt.Sprintf("%d", len(skill.OutputSchema)) + ` | Permission Limits: ` + escStudio(strings.Join(skill.Constraints.PermissionLimits, ", ")) + ` | Non-AI Fallback: ` + escStudio(skill.Constraints.NonAIFallbackDescription) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="actions"><h3>Actions</h3><p>Class 1: validate, consumer-ref | Class 2 manage permitted: ` + fmt.Sprintf("%t", canManage) + ` | Next states: ` + fmt.Sprintf("%d", len(nextStates)) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="activity"><h3>Activity</h3><p>Audit entries: ` + fmt.Sprintf("%d", len(skill.AuditTrail)) + `</p></section>`)
		b.WriteString(`<section data-inspector-section="trace"><h3>Trace</h3><p>Tenant: ` + escStudio(skill.TenantID) + ` | Env: ` + escStudio(skill.EnvironmentID) + ` | Correlation: ` + escStudio(corrID) + ` | Provenance: ` + escStudio(strings.Join(skill.Provenance.ProvenanceChain, " -> ")) + `</p></section>`)
		b.WriteString(`</aside>`)
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioSkillIOValidationHTML(auth AuthContext, res *SkillIOValidationResult, backURL, returnPath string) string {
	var b strings.Builder
	activeObj := ""
	if res != nil {
		activeObj = res.SkillID + "@" + res.SkillVersion
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Skill I/O Validation", activeObj, returnPath))
	b.WriteString(`<main id="studio-main">`)
	if res == nil {
		b.WriteString(`<section data-capability="CAP-STD-012" data-io-validation-result="true"><p>No validation result available.</p></section>`)
	} else {
		b.WriteString(`<section aria-label="Skill I/O Validation Result" data-capability="CAP-STD-012" data-io-validation-result="true" data-io-valid="` + fmt.Sprintf("%t", res.Valid) + `" data-io-state="` + escStudio(string(res.State)) + `" data-default-invented="false" data-raw-secrets-allowed="false" data-deterministic-only="true">`)
		b.WriteString(`<h1>Skill I/O Validation Result — ` + escStudio(res.SkillID) + `@` + escStudio(res.SkillVersion) + `</h1>`)
		b.WriteString(`<p>Valid: <strong>` + fmt.Sprintf("%t", res.Valid) + `</strong> | State: <strong>` + escStudio(string(res.State)) + `</strong> | Default Invented: <strong>false</strong> | Deterministic (AI Off): <strong>true</strong> | Raw Secrets Allowed: <strong>false</strong></p>`)
		if len(res.MissingInputs) > 0 {
			b.WriteString(`<h2>Missing Required Inputs</h2><ul data-io-missing-inputs="true" role="alert">`)
			for _, m := range res.MissingInputs {
				b.WriteString(`<li>` + escStudio(m) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.RestrictedInputs) > 0 {
			b.WriteString(`<h2>Restricted / Unauthorized Inputs</h2><ul data-io-restricted-inputs="true" role="alert">`)
			for _, r := range res.RestrictedInputs {
				b.WriteString(`<li>` + escStudio(r) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.IncompatibleOutputs) > 0 {
			b.WriteString(`<h2>Incompatible Outputs</h2><ul data-io-incompatible-outputs="true" role="alert">`)
			for _, ic := range res.IncompatibleOutputs {
				b.WriteString(`<li>` + escStudio(ic) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.Issues) > 0 {
			b.WriteString(`<h2>Validation Issues</h2><ul data-io-issues="true" role="alert">`)
			for _, iss := range res.Issues {
				b.WriteString(`<li>[` + escStudio(string(iss.State)) + `] ` + escStudio(iss.Field) + ` (` + escStudio(iss.Code) + `): ` + escStudio(iss.Message) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.ValidatedBindings) > 0 {
			b.WriteString(`<h2>Validated Skill Input Bindings</h2><table><thead><tr><th>Parameter</th><th>Type</th><th>Value / Ref</th><th>Owner</th><th>State</th></tr></thead><tbody>`)
			for _, vb := range res.ValidatedBindings {
				valDisp := ""
				if vb.IsMasked || vb.FunctionalType == FunctionalTypeSecretRef || looksLikeSensitiveParamName(vb.ParameterName) || containsSecretInAny(vb.MaskedValue) {
					valDisp = "***"
				} else if vb.MaskedValue != nil {
					valDisp = fmt.Sprintf("%v", vb.MaskedValue)
				}
				b.WriteString(`<tr><td>` + escStudio(vb.ParameterName) + `</td><td>` + escStudio(string(vb.FunctionalType)) + `</td><td>` + escStudio(valDisp) + `</td><td>` + escStudio(vb.Owner) + `</td><td>` + escStudio(string(vb.ValidationState)) + `</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
		if len(res.ValidatedToolMappings) > 0 {
			b.WriteString(`<h2>Validated Tool Input Mappings</h2><table><thead><tr><th>Tool</th><th>Target Param</th><th>Source Kind</th><th>Valid</th><th>State</th></tr></thead><tbody>`)
			for _, tm := range res.ValidatedToolMappings {
				b.WriteString(`<tr><td>` + escStudio(tm.ToolID) + `@` + escStudio(tm.ToolVersion) + `</td><td>` + escStudio(tm.TargetParameter) + `</td><td>` + escStudio(string(tm.SourceKind)) + `</td><td>` + fmt.Sprintf("%t", tm.Valid) + `</td><td>` + escStudio(string(tm.State)) + `</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
		b.WriteString(`</section>`)
	}
	b.WriteString(`<p><a data-action="back-to-surface" href="` + escStudio(backURL) + `">Return to Skill Detail</a></p>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Skill I/O Validation Result", b.String())
}

func renderStudioSkillIOSuggestionsHTML(auth AuthContext, res *SkillIOMappingSuggestionResult, backURL, returnPath string) string {
	var b strings.Builder
	activeObj := ""
	if res != nil {
		activeObj = res.SkillID + "@" + res.SkillVersion
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Skill I/O Suggestions", activeObj, returnPath))
	b.WriteString(`<main id="studio-main">`)
	if res == nil {
		b.WriteString(`<section data-capability="CAP-STD-012" data-io-suggestions="true"><p>No mapping suggestions available.</p></section>`)
	} else {
		b.WriteString(`<section aria-label="Skill I/O Deterministic Mapping Suggestions" data-capability="CAP-STD-012" data-io-suggestions="true" data-deterministic-only="true" data-ai-used="false" data-auto-applied="false">`)
		b.WriteString(`<h1>Deterministic Mapping Suggestions (AI Off) — ` + escStudio(res.SkillID) + `@` + escStudio(res.SkillVersion) + `</h1>`)
		b.WriteString(`<p>Consumer: <strong>` + escStudio(res.ConsumerProduct) + `</strong> | Deterministic Only: <strong>true</strong> | AI Used: <strong>false</strong> | Auto-Applied: <strong>false</strong></p>`)
		if len(res.Suggestions) == 0 {
			b.WriteString(`<p data-io-suggestions-empty="true">No deterministic mapping suggestions matched the supplied available fields.</p>`)
		} else {
			b.WriteString(`<table><thead><tr><th>Direction</th><th>Source</th><th>Target</th><th>Type</th><th>Secret Owner</th><th>Confidence</th><th>Reason</th><th>Applied</th></tr></thead><tbody>`)
			for _, sg := range res.Suggestions {
				b.WriteString(`<tr><td>` + escStudio(sg.Direction) + `</td><td>` + escStudio(sg.SourceRef) + `</td><td>` + escStudio(sg.TargetRef) + `</td><td>` + escStudio(string(sg.FunctionalType)) + `</td><td>` + escStudio(sg.SecretOwner) + `</td><td>` + fmt.Sprintf("%.2f", sg.Confidence) + `</td><td>` + escStudio(sg.Reason) + `</td><td>` + fmt.Sprintf("%t", sg.Applied) + `</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
		b.WriteString(`</section>`)
	}
	b.WriteString(`<p><a data-action="back-to-surface" href="` + escStudio(backURL) + `">Return to Skill Detail</a></p>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Skill I/O Mapping Suggestions", b.String())
}

func renderStudioSkillReuseCompatHTML(auth AuthContext, res *SkillConsumerCompatibilityResult, backURL, returnPath string) string {
	var b strings.Builder
	activeObj := ""
	if res != nil {
		activeObj = res.SkillID + "@" + res.PinnedVersion
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Skill Reuse Compatibility (CAP-STD-014)", activeObj, returnPath))
	b.WriteString(`<main id="studio-main">`)
	if res == nil {
		b.WriteString(`<section data-capability="CAP-STD-014" data-reuse-compat-result="true"><p>No compatibility assessment available.</p></section>`)
	} else {
		b.WriteString(`<section aria-label="Skill Consumer Reuse Compatibility" data-capability="CAP-STD-014" data-reuse-compat-result="true" data-discovery-state="` + escStudio(string(res.DiscoveryState)) + `" data-compatible="` + fmt.Sprintf("%t", res.CompatibleForLinking) + `" data-tool-invoke-inherited="false" data-no-auto-binding="true" data-deterministic-only="true">`)
		b.WriteString(`<h1>Skill Reuse Compatibility (AI Off) — ` + escStudio(res.SkillID) + `@` + escStudio(res.PinnedVersion) + `</h1>`)
		b.WriteString(`<p>Consumer: <strong>` + escStudio(res.ConsumerProduct) + ` (` + escStudio(res.ConsumerOwner) + `)</strong> | Discovery State: <strong>` + escStudio(string(res.DiscoveryState)) + `</strong> | Compatible for Linking: <strong>` + fmt.Sprintf("%t", res.CompatibleForLinking) + `</strong> | Tool Invoke Inherited: <strong>false</strong> | Silent Upgrade Blocked: <strong>true</strong></p>`)
		if len(res.BlockingReasons) > 0 {
			b.WriteString(`<h2>Blocking Reasons</h2><ul data-blocking-reasons="true" role="alert">`)
			for _, br := range res.BlockingReasons {
				b.WriteString(`<li>` + escStudio(br) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.Warnings) > 0 {
			b.WriteString(`<h2>Warnings</h2><ul data-warnings="true" role="note">`)
			for _, w := range res.Warnings {
				b.WriteString(`<li>` + escStudio(w) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if len(res.Suggestions) > 0 {
			b.WriteString(`<h2>Deterministic Suggestions (AI Off)</h2><table data-ai-required="false" data-auto-applied="false"><thead><tr><th>Category</th><th>Summary</th><th>Action Hint</th><th>Auto-Applied</th></tr></thead><tbody>`)
			for _, sg := range res.Suggestions {
				b.WriteString(`<tr><td>` + escStudio(sg.Category) + `</td><td>` + escStudio(sg.Summary) + `</td><td>` + escStudio(sg.ActionHint) + `</td><td>false</td></tr>`)
			}
			b.WriteString(`</tbody></table>`)
		}
		b.WriteString(`</section>`)
	}
	b.WriteString(`<p><a data-action="back-to-surface" href="` + escStudio(backURL) + `">Return to Skill Detail</a></p>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Skill Reuse Compatibility", b.String())
}

func renderStudioRestrictedSkillDiscoveryHTML(auth AuthContext, res *DiscoverSkillsResult, returnPath string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Restricted Skill Discovery (CAP-STD-014)", "", returnPath))
	b.WriteString(`<main id="studio-main">`)
	b.WriteString(`<section aria-label="Restricted Skill Discovery Results" data-capability="CAP-STD-014" data-restricted-view="true" data-tool-invoke-inherited="false" data-no-auto-binding="true">`)
	b.WriteString(`<h1>Restricted Skill Discovery Results</h1>`)
	b.WriteString(`<p role="note">Protected Skill metadata and dependencies are masked because perm.studio.skill.read is absent; reuse linking is disabled.</p>`)
	if res == nil || len(res.Items) == 0 {
		b.WriteString(`<p>No visible Skills matched your query.</p>`)
	} else {
		b.WriteString(`<table><thead><tr><th>Skill</th><th>Discovery State</th><th>Version</th><th>Owner</th></tr></thead><tbody>`)
		for _, it := range res.Items {
			b.WriteString(`<tr data-discovery-state="restricted"><td>` + escStudio(it.DisplayName) + ` (` + escStudio(it.SkillID) + `)</td><td>` + escStudio(string(it.DiscoveryState)) + `</td><td>` + escStudio(it.PinnedVersion) + `</td><td>owner unknown</td></tr>`)
		}
		b.WriteString(`</tbody></table>`)
	}
	b.WriteString(`</section></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Restricted Skill Discovery", b.String())
}
