package studiocatalog

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func (h *studioHTTPHandler) serveSkillGet(
	w http.ResponseWriter,
	r *http.Request,
	ctx context.Context,
	auth AuthContext,
	p string,
	q url.Values,
	uiState, corrID, csrfTok, retPath, noticeCode string,
	offline, wantsJSON bool,
) {
	if h.cfg.SkillSvc == nil {
		writeStudioErrorEnvelope(w, NewError(ErrorCodeAssetNotFound, "skill surface not configured", corrID, http.StatusNotFound, false))
		return
	}

	if p == "/studio/skills" {
		stateFilter := SkillFunctionalState(strings.TrimSpace(q.Get("state")))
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
		hasPartial := false
		for _, sk := range skills {
			if sk.FunctionalState == SkillStatePartial {
				hasPartial = true
			}
		}
		eff := uiState
		if eff == "" {
			switch {
			case offline:
				eff = "offline"
			case len(skills) == 0:
				eff = "empty"
			case hasPartial:
				eff = "partial"
			}
		}
		if wantsJSON {
			writeStudioJSON(w, http.StatusOK, map[string]any{
				"tenant_id":                         auth.TenantID,
				"environment_id":                    auth.EnvironmentID,
				"skills":                            skills,
				"is_executable":                     false,
				"tool_invoke_permissions_inherited": false,
				"deployment_deferred_std4":          true,
				"ui_state":                          eff,
				"csrf_token":                        csrfTok,
			})
			return
		}
		writeStudioHTML(w, http.StatusOK, renderStudioSkillsListHTML(auth, skills, string(stateFilter), eff, corrID, csrfTok, retPath, noticeCode, offline))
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

	eff := uiState
	if eff == "" {
		switch {
		case offline:
			eff = "offline"
		case skill.FunctionalState == SkillStatePartial || (valRes != nil && valRes.ResolvedState == SkillStatePartial):
			eff = "partial"
		}
	}
	if wantsJSON {
		writeStudioJSON(w, http.StatusOK, map[string]any{
			"skill":                             skill,
			"versions":                          versions,
			"validation":                        valRes,
			"is_executable":                     false,
			"tool_invoke_permissions_inherited": false,
			"deployment_deferred_std4":          true,
			"ui_state":                          eff,
			"csrf_token":                        csrfTok,
		})
		return
	}
	writeStudioHTML(w, http.StatusOK, renderStudioSkillDetailHTML(auth, skill, versions, valRes, eff, corrID, csrfTok, retPath, noticeCode, offline))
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
			IntendedConsumers        []string                 `json:"intended_consumers"`
			InputSchema              []Parameter              `json:"input_schema,omitempty"`
			OutputSchema             []Parameter              `json:"output_schema,omitempty"`
			ToolDependencies         []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
			SkillDependencies        []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
			Preconditions            []string                 `json:"preconditions,omitempty"`
			Constraints              SkillConstraints         `json:"constraints"`
			PermissionLimits         []string                 `json:"permission_limits,omitempty"`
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
			owner = Owner{
				OwnerID:     strings.TrimSpace(in.OwnerID),
				OwnerName:   strings.TrimSpace(in.OwnerName),
				OwnerType:   "user",
				DisplayName: strings.TrimSpace(in.OwnerName),
			}
		}
		constraints := in.Constraints
		if len(constraints.PermissionLimits) == 0 && len(in.PermissionLimits) > 0 {
			constraints.PermissionLimits = in.PermissionLimits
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
			SkillID           string                   `json:"skill_id"`
			ExpectedRevision  uint64                   `json:"expected_revision"`
			Name              string                   `json:"name,omitempty"`
			DisplayName       string                   `json:"display_name,omitempty"`
			Purpose           string                   `json:"purpose,omitempty"`
			BehaviorSummary   string                   `json:"behavior_summary,omitempty"`
			Owner             *Owner                   `json:"owner,omitempty"`
			IntendedConsumers []string                 `json:"intended_consumers,omitempty"`
			InputSchema       []Parameter              `json:"input_schema,omitempty"`
			OutputSchema      []Parameter              `json:"output_schema,omitempty"`
			ToolDependencies  []SkillToolDependencyRef `json:"tool_dependencies,omitempty"`
			SkillDependencies []SkillDependencyRef     `json:"skill_dependencies,omitempty"`
			Preconditions     []string                 `json:"preconditions,omitempty"`
			Constraints       *SkillConstraints        `json:"constraints,omitempty"`
			Boundary          *SkillContractBoundary   `json:"boundary,omitempty"`
			Reason            string                   `json:"reason"`
			CorrelationID     string                   `json:"correlation_id,omitempty"`
		}
		var in reqT
		ctx, auth, meta, ok := h.authenticatePost(w, r, &in, false)
		if !ok {
			return
		}
		fallback := studioFallbackPathForRoute(p, meta)
		sk, errEnv := h.cfg.SkillSvc.UpdateDraftSkill(ctx, auth, UpdateDraftSkillRequest{
			TenantRef:         auth.TenantID,
			SkillID:           in.SkillID,
			ExpectedRevision:  in.ExpectedRevision,
			Name:              in.Name,
			DisplayName:       in.DisplayName,
			Purpose:           in.Purpose,
			BehaviorSummary:   in.BehaviorSummary,
			Owner:             in.Owner,
			IntendedConsumers: in.IntendedConsumers,
			InputSchema:       in.InputSchema,
			OutputSchema:      in.OutputSchema,
			ToolDependencies:  in.ToolDependencies,
			SkillDependencies: in.SkillDependencies,
			Preconditions:     in.Preconditions,
			Constraints:       in.Constraints,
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
	}
}

func renderStudioSkillsListHTML(
	auth AuthContext,
	skills []*SkillDefinition,
	stateFilter, uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Skills (CAP-STD-010)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Skills</h1>`)
	b.WriteString(`<p data-executable="false" data-tool-invoke-inherited="false">Skill != Tool != Workflow != Agent. Skill discovery and reuse never inherit Tool invocation permissions and never imply execution authority (REQ-PROD-006 / CAP-STD-010).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	b.WriteString(`<form method="GET" action="/studio/skills">`)
	b.WriteString(`<label>State <input name="state" value="` + escStudio(stateFilter) + `"></label>`)
	b.WriteString(`<button type="submit">Filter</button></form>`)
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
		b.WriteString(`<tr>`)
		b.WriteString(`<td><a href="/studio/skills/` + escStudio(sk.ID) + `">` + escStudio(sk.DisplayName) + ` (` + escStudio(sk.ID) + `)</a></td>`)
		b.WriteString(`<td>` + escStudio(ownerDisp) + `</td>`)
		b.WriteString(`<td>` + escStudio(string(sk.FunctionalState)) + `</td>`)
		b.WriteString(`<td>` + escStudio(sk.Version.SemVer) + `</td>`)
		b.WriteString(`<td>` + escStudio(aiDesc) + `</td>`)
		b.WriteString(`<td>` + fmt.Sprintf("%d tools / %d skills", len(sk.ToolDependencies), len(sk.SkillDependencies)) + `</td>`)
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)

	dis := studioDisabledAttr(offline)
	b.WriteString(`<h2>Create Draft Skill</h2><form method="POST" action="/studio/skills/create">`)
	b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", "", stateFilter))
	b.WriteString(`<label>Skill ID <input name="id" required></label>`)
	b.WriteString(`<label>Name <input name="name" required></label>`)
	b.WriteString(`<label>Purpose <input name="purpose" required></label>`)
	b.WriteString(`<label>Behavior Summary <input name="behavior_summary" required></label>`)
	b.WriteString(`<label>Owner ID <input name="owner_id" required></label>`)
	b.WriteString(`<label>Owner Name <input name="owner_name" required></label>`)
	b.WriteString(`<label>Intended Consumers (CSV) <input name="intended_consumers" value="studio-library,investigate" required></label>`)
	b.WriteString(`<label>Permission Limits (CSV) <input name="permission_limits" value="perm.studio.skill.read" required></label>`)
	b.WriteString(`<label>Reason <input name="reason" required></label>`)
	b.WriteString(`<button type="submit"` + dis + `>Create Draft Skill</button></form>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Skills", b.String())
}

func renderStudioSkillDetailHTML(
	auth AuthContext,
	skill *SkillDefinition,
	versions []*SkillDefinition,
	valRes *SkillValidationResult,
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
		b.WriteString(`<dt>Display Name</dt><dd>` + escStudio(skill.DisplayName) + `</dd>`)
		b.WriteString(`<dt>Purpose</dt><dd>` + escStudio(skill.Purpose) + `</dd>`)
		b.WriteString(`<dt>Reusable Behavior</dt><dd>` + escStudio(skill.BehaviorSummary) + `</dd>`)
		b.WriteString(`<dt>Owner</dt><dd>` + escStudio(ownerDisp) + `</dd>`)
		b.WriteString(`<dt>Functional State</dt><dd>` + escStudio(string(skill.FunctionalState)) + `</dd>`)
		b.WriteString(`<dt>Version</dt><dd>` + escStudio(skill.Version.SemVer) + ` (immutable=` + fmt.Sprintf("%t", skill.Version.IsImmutable) + `)</dd>`)
		b.WriteString(`<dt>Revision</dt><dd>` + fmt.Sprintf("%d", skill.Revision) + `</dd>`)
		b.WriteString(`<dt>Intended Consumers</dt><dd>` + escStudio(strings.Join(skill.IntendedConsumers, ", ")) + `</dd>`)
		b.WriteString(`<dt>Permission Limits</dt><dd>` + escStudio(strings.Join(skill.Constraints.PermissionLimits, ", ")) + `</dd>`)
		b.WriteString(`</dl>`)

		if valRes != nil {
			b.WriteString(`<section aria-label="Deterministic contract validation" data-valid="` + fmt.Sprintf("%t", valRes.Valid) + `" data-resolved-state="` + escStudio(string(valRes.ResolvedState)) + `">`)
			b.WriteString(`<h2>Deterministic Validation (AI-Off Core Path)</h2>`)
			b.WriteString(`<p>Valid: ` + fmt.Sprintf("%t", valRes.Valid) + ` | Resolved State: ` + escStudio(string(valRes.ResolvedState)) + ` | Substituted: false | Tool Invoke Inherited: false</p>`)
			if len(valRes.Dependencies) > 0 {
				b.WriteString(`<ul>`)
				for _, d := range valRes.Dependencies {
					b.WriteString(`<li>` + escStudio(d.Kind) + `:` + escStudio(d.RefID) + `@` + escStudio(d.PinnedVersion) + ` — ` + escStudio(d.Status) + ` (` + escStudio(d.Reason) + `)</li>`)
				}
				b.WriteString(`</ul>`)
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

		dis := studioDisabledAttr(offline)
		b.WriteString(`<h2>Validate Contract (Class 1)</h2><form method="POST" action="/studio/skills/validate">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
		b.WriteString(`<button type="submit">Validate Deterministic</button></form>`)

		if skill.FunctionalState.IsMutable() && !skill.Version.IsImmutable {
			b.WriteString(`<h2>Update Draft Skill (Class 2)</h2><form method="POST" action="/studio/skills/update">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
			b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
			b.WriteString(`<label>Purpose <input name="purpose" value="` + escStudio(skill.Purpose) + `"></label>`)
			b.WriteString(`<label>Behavior Summary <input name="behavior_summary" value="` + escStudio(skill.BehaviorSummary) + `"></label>`)
			b.WriteString(`<label>Reason <input name="reason" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Save Draft</button></form>`)
		}

		b.WriteString(`<h2>Create Version (STD-SKL-001)</h2><form method="POST" action="/studio/skills/version">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
		b.WriteString(`<label>New SemVer <input name="new_semver" placeholder="2.0.0" required></label>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Create Version</button></form>`)

		b.WriteString(`<h2>Transition Lifecycle State</h2><form method="POST" action="/studio/skills/lifecycle">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", skill.Revision) + `">`)
		b.WriteString(`<label>Target State <input name="target_state" placeholder="review-ready" required></label>`)
		b.WriteString(`<label>Superseded By (optional) <input name="superseded_by_skill_id"></label>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Transition State</button></form>`)

		b.WriteString(`<h2>Project Read-Only Consumer Reference (Command / Investigate)</h2><form method="POST" action="/studio/skills/consumer-ref">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", skill.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="skill_id" value="` + escStudio(skill.ID) + `">`)
		b.WriteString(`<input type="hidden" name="version" value="` + escStudio(skill.Version.SemVer) + `">`)
		b.WriteString(`<label>Consumer Product <input name="consumer_product" value="investigate" required></label>`)
		b.WriteString(`<label>Return Origin <input name="return_origin" value="` + escStudio(returnPath) + `"></label>`)
		b.WriteString(`<button type="submit">Project Consumer Reference</button></form>`)
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}
