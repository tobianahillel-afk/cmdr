package studiocatalog

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
)

var studioNoticeMessages = map[string]string{
	"metadata-validated":                   "Asset metadata validated (Class 1 read-only check).",
	"metadata-updated":                     "Draft asset metadata saved.",
	"owner-assigned":                       "Asset owner updated.",
	"asset-superseded":                     "Asset supersession recorded.",
	"clone-prepared":                       "Draft clone preparation created.",
	"tool-created":                         "Draft tool definition created and persisted.",
	"tool-updated":                         "Draft tool definition saved.",
	"tool-validated":                       "Tool contract validated (Class 1 read-only check).",
	"tool-availability-updated":            "Tool runtime availability updated.",
	"tool-inputs-validated":                "Tool input bindings validated.",
	"tool-inputs-prepared":                 "Corrected tool input bindings prepared.",
	"tool-output-registered":               "Tool output contract registered.",
	"tool-output-evaluated":                "Tool technical outcome evaluated (AutoPromoted=false).",
	"tool-error-explained":                 "Tool technical error explanation generated.",
	"tool-consumer-linked":                 "Consumer output link prepared (AutoPromoted=false).",
	"tool-eligibility-evaluated":           "Tool execution eligibility evaluated.",
	"dependency-validated":                 "Platform Settings dependency availability validated.",
	"dependency-bound":                     "Platform Settings dependency reference bound.",
	"dependency-refreshed":                 "Dependency health projection refreshed.",
	"call-prepared":                        "Tool call request prepared (no execution performed).",
	"call-submitted":                       "Tool call marked as submitted to external runtime.",
	"call-cancel-requested":                "Tool call cancellation requested.",
	"call-handoff-prepared":                "Cross-product Tool Call handoff package prepared.",
	"control-room-reconciled":              "Runtime status event reconciled (AutoPromoted=false).",
	"skill-created":                        "Draft Skill contract created and persisted.",
	"skill-updated":                        "Draft Skill contract saved.",
	"skill-version-created":                "New Skill version created.",
	"skill-validated":                      "Skill contract validated deterministically.",
	"skill-transitioned":                   "Skill lifecycle state updated.",
	"skill-consumer-projected":             "Read-only Skill consumer reference projected.",
	"skill-composition-inspected":          "Skill composition dependency graph inspected (composition != orchestration).",
	"skill-composition-validated":          "Skill composition dependencies, preconditions, and cycles validated deterministically.",
	"skill-composition-updated":            "Draft Skill composition dependencies and preconditions saved.",
	"skill-io-inspected":                   "Skill I/O functional contract inspected (opaque secret refs only).",
	"skill-io-validated":                   "Skill I/O bindings and Tool/consumer mappings validated deterministically (no invented defaults).",
	"skill-io-suggested":                   "Deterministic Skill I/O mapping suggestions generated (AI off).",
	"skill-io-updated":                     "Draft Skill I/O contract and mappings saved.",
	"skill-version-compared":               "Deterministic Skill version comparison matrix generated (AI off).",
	"skill-version-compatibility-assessed": "Skill version dependency and consumer compatibility assessment completed.",
	"skill-version-deprecated":             "Skill version deprecated; historical version remains visible without silent upgrade.",
	"skill-version-superseded":             "Skill version superseded; historical reference preserved without silent upgrade.",
	"skill-version-disabled":               "Skill version disabled; historical reference preserved.",
	"skill-version-retired":                "Skill version marked retired-reference; historical reference preserved read-only.",
	"skill-discovery-filtered":             "Skill discovery filters applied.",
	"skill-discovery-compat-assessed":      "Deterministic Skill consumer reuse compatibility assessed (AI off; Tool invoke permissions remain independent).",
	"skill-link-created":                   "Explicit version-pinned consumer Skill reuse link created (no auto-binding; no silent upgrade).",
	"skill-link-revoked":                   "Consumer Skill reuse link revoked non-destructively (audit history preserved).",
	"workflow-graph-created":               "Draft Workflow graph projection created and validated deterministically (AI off).",
	"workflow-graph-updated":               "Draft Workflow graph nodes and dependency edges updated (AI off).",
	"workflow-node-added":                  "Typed step node added to draft Workflow graph (step definition only; asset ownership preserved).",
	"workflow-node-removed":                "Step node and incident edges removed from draft Workflow graph.",
	"workflow-node-disabled":               "Step node disabled state updated in draft Workflow graph.",
	"workflow-edge-added":                  "Directed dependency edge added to draft Workflow graph.",
	"workflow-edge-removed":                "Directed dependency edge removed from draft Workflow graph.",
	"workflow-graph-reordered":             "Workflow step order hints updated and checked against dependency edges.",
	"workflow-graph-superseded":            "Previous Workflow graph version frozen as superseded (read-only) and higher SemVer draft opened.",
	"subworkflow-ref-added":                "Subworkflow reference added to parent Workflow configuration (reference only; no copy and no silent upgrade).",
	"subworkflow-ref-updated":              "Subworkflow reference updated and re-validated deterministically (AI off).",
	"subworkflow-ref-removed":              "Subworkflow reference removed from parent Workflow (referenced Workflow untouched).",
	"subworkflow-contract-registered":      "Workflow functional I/O and failure-mode contract registered.",
	"subworkflow-contract-deprecated":      "Workflow version contract marked deprecated/superseded; parent references remain pinned and reproducible.",
	"version-created":                      "New immutable pinned Tool version created (no silent upgrade).",
	"version-compared":                     "Deterministic Tool version comparison matrix generated (AI off).",
	"version-compatibility-assessed":       "Tool version compatibility assessment completed.",
	"version-deprecated":                   "Tool version deprecated; historical version remains visible without silent upgrade.",
	"version-superseded":                   "Tool version superseded; historical reference preserved without silent upgrade.",
	"version-disabled":                     "Tool version disabled; historical reference preserved.",
	"version-retired":                      "Tool version marked retired-reference; historical reference preserved read-only.",
}

func renderStudioNoticeBannerHTML(noticeCode string) string {
	msg, ok := studioNoticeMessages[noticeCode]
	if !ok {
		return ""
	}
	return `<section data-ui-notice="` + escStudio(noticeCode) + `" role="status"><p>` + escStudio(msg) + `</p></section>`
}

func renderStudioFormHiddenContext(csrfToken, returnPath, kind, version, state string) string {
	var b strings.Builder
	b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
	b.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
	if returnPath != "" {
		b.WriteString(`<input type="hidden" name="_return" value="` + escStudio(returnPath) + `">`)
	}
	if kind != "" {
		b.WriteString(`<input type="hidden" name="_kind" value="` + escStudio(kind) + `">`)
	}
	if version != "" {
		b.WriteString(`<input type="hidden" name="_version" value="` + escStudio(version) + `">`)
	}
	if state != "" {
		b.WriteString(`<input type="hidden" name="_state" value="` + escStudio(state) + `">`)
	}
	return b.String()
}

func renderStudioPostErrorHTML(auth AuthContext, env *ErrorEnvelope, backURL, returnPath string) string {
	code := "error"
	msg := "CMDR Studio action could not be completed."
	corrID := ""
	status := http.StatusBadRequest
	if env != nil {
		if env.Code != "" {
			code = string(env.Code)
		}
		if env.Message != "" {
			msg = env.Message
		}
		corrID = env.CorrelationID
		if env.HTTPStatus != 0 {
			status = env.HTTPStatus
		}
	}
	switch status {
	case http.StatusForbidden:
		msg = "Permission denied or request rejected by same-origin/CSRF protection."
	case http.StatusNotFound:
		msg = "Requested CMDR Studio resource is unavailable in your authorized scope."
	case http.StatusConflict:
		if !strings.Contains(strings.ToLower(msg), "reload") {
			msg += " Reload the latest revision before retrying."
		}
	}
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Action Error", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio</h1>`)
	b.WriteString(`<section data-ui-state="error" data-error-code="` + escStudio(code) + `" role="alert"><p>` + escStudio(msg))
	if corrID != "" {
		b.WriteString(` (correlation_id: ` + escStudio(corrID) + `)`)
	}
	b.WriteString(`</p></section>`)
	b.WriteString(`<p><a data-action="back-to-surface" href="` + escStudio(backURL) + `">Back to CMDR Studio</a></p></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Action Error", b.String())
}

func escStudio(s string) string {
	return html.EscapeString(s)
}

func renderStudioContextBarHTML(auth AuthContext, surfaceTitle, activeObj, returnPath string) string {
	var b strings.Builder
	b.WriteString(`<header role="region" aria-label="Context bar" class="cmdr-context-bar">`)
	b.WriteString(`<div class="ctx-meta">`)
	b.WriteString(`<strong>Product:</strong> CMDR Studio | `)
	b.WriteString(`<strong>Surface:</strong> ` + escStudio(surfaceTitle) + ` | `)
	b.WriteString(`<strong>Tenant:</strong> ` + escStudio(auth.TenantID) + ` | `)
	envLabel := auth.EnvironmentID
	if envLabel == "" {
		envLabel = "tenant-scoped"
	}
	b.WriteString(`<strong>Environment:</strong> ` + escStudio(envLabel))
	if activeObj != "" {
		b.WriteString(` | <strong>Object:</strong> ` + escStudio(activeObj))
	}
	b.WriteString(`</div><nav aria-label="CMDR Studio navigation">`)
	b.WriteString(`<a href="/studio/library">Library</a> | `)
	b.WriteString(`<a href="/studio/tools">Tools</a> | `)
	b.WriteString(`<a href="/studio/skills">Skills</a> | `)
	b.WriteString(`<a href="/studio/workflows">Workflows</a> | `)
	b.WriteString(`<a href="/studio/tool-calls">Tool Calls</a> | `)
	b.WriteString(`<a href="/studio/control-room">Control Room</a> | `)
	b.WriteString(`<a href="/settings/secrets">Platform Settings Secrets</a>`)
	if returnPath != "" {
		b.WriteString(` | <a href="` + escStudio(returnPath) + `" data-return-origin="true">Return</a>`)
	}
	b.WriteString(`</nav></header>`)
	return b.String()
}

func renderStudioUIStateBannerHTML(uiState, corrID, detail string) string {
	switch uiState {
	case "loading":
		return `<section data-ui-state="loading" aria-busy="true" role="status"><p>Loading CMDR Studio catalog projection...</p></section>`
	case "empty":
		msg := detail
		if msg == "" {
			msg = "No authorized Studio resources found in the active tenant and environment."
		}
		return `<section data-ui-state="empty" role="status"><p>` + escStudio(msg) + `</p></section>`
	case "partial":
		msg := detail
		if msg == "" {
			msg = "Partial projection: some asset kinds or runtime fields are filtered or unavailable."
		}
		return `<section data-ui-state="partial" role="status"><p>` + escStudio(msg) + `</p></section>`
	case "stale":
		msg := detail
		if msg == "" {
			msg = "Stale projection: freshness TTL expired; showing last-known state without promoting execution."
		}
		return `<section data-ui-state="stale" role="status"><p>` + escStudio(msg) + `</p></section>`
	case "partial-stale":
		msg := detail
		if msg == "" {
			msg = "Partial and stale projection: some fields are restricted or degraded and freshness TTL expired."
		}
		return `<section data-ui-state="partial-stale" role="status"><p>` + escStudio(msg) + `</p></section>`
	case "error":
		msg := detail
		if msg == "" {
			msg = "Studio projection error occurred."
		}
		return `<section data-ui-state="error" role="alert"><p>` + escStudio(msg) + ` (correlation_id: ` + escStudio(corrID) + `)</p></section>`
	case "offline":
		return `<section data-ui-state="offline" role="status"><p>Offline read-only mode active: Studio mutations are disabled.</p></section>`
	case "permission-denied":
		msg := detail
		if msg == "" {
			msg = "Permission denied for requested CMDR Studio surface."
		}
		return `<section data-ui-state="permission-denied" role="alert"><p>` + escStudio(msg) + `</p></section>`
	default:
		return `<section data-ui-state="ready"></section>`
	}
}

func studioDisabledAttr(offline bool) string {
	if offline {
		return ` disabled`
	}
	return ``
}

func wrapStudioHTMLDoc(title, body string) string {
	return `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>` +
		escStudio(title) + `</title></head><body>` + body + `</body></html>`
}

func renderStudioDeniedHTML(auth AuthContext, title, message, corrID string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, title, "", ""))
	b.WriteString(`<main><h1>` + escStudio(title) + `</h1>`)
	b.WriteString(renderStudioUIStateBannerHTML("permission-denied", corrID, message))
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioExecutionBlockedHTML(auth AuthContext, verb, corrID string) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Execution Blocked", "", ""))
	b.WriteString(`<main><h1>Execution Permanently Blocked (REQ-PROD-006)</h1>`)
	b.WriteString(`<section data-error-code="execution-blocked" role="alert">`)
	b.WriteString(`<p>Execution verb <code>` + escStudio(verb) + `</code> is permanently blocked in CMDR Studio (` + escStudio(corrID) + `).</p>`)
	b.WriteString(`</section></main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Execution Blocked", b.String())
}

func renderStudioLibraryListHTML(
	auth AuthContext,
	view *LibraryCatalogView,
	query, kindFilter, uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Library (STD-LIB-001)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Library</h1>`)
	b.WriteString(`<p data-executable="false">Discovery is Class 0 read-only. Library visibility never implies execution authority (REQ-PROD-006).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	b.WriteString(`<form method="GET" action="/studio/library">`)
	b.WriteString(`<label>Search <input name="q" value="` + escStudio(query) + `"></label>`)
	b.WriteString(`<label>Kind <input name="kind" value="` + escStudio(kindFilter) + `"></label>`)
	b.WriteString(`<button type="submit">Filter</button></form>`)
	b.WriteString(`<table><thead><tr><th>Asset</th><th>Kind</th><th>Owner</th><th>Lifecycle</th><th>Functional</th><th>Version</th></tr></thead><tbody>`)
	if view != nil {
		for _, item := range view.Items {
			ownerDisp := item.Owner.DisplayName
			if item.Owner.IsUnknown || strings.TrimSpace(ownerDisp) == "" {
				ownerDisp = "owner unknown"
			}
			href := "/studio/library/" + escStudio(string(item.Type)) + "/" + escStudio(item.ID)
			b.WriteString(`<tr>`)
			b.WriteString(`<td><a href="` + href + `">` + escStudio(item.DisplayName) + ` (` + escStudio(item.ID) + `)</a></td>`)
			b.WriteString(`<td>` + escStudio(string(item.Type)) + `</td>`)
			b.WriteString(`<td>` + escStudio(ownerDisp) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(item.LifecycleState)) + `</td>`)
			b.WriteString(`<td>` + escStudio(string(item.FunctionalState)) + `</td>`)
			b.WriteString(`<td>` + escStudio(item.Version) + `</td>`)
			b.WriteString(`</tr>`)
		}
	}
	b.WriteString(`</tbody></table>`)
	// Validate metadata form (Class 1)
	b.WriteString(`<h2>Validate Metadata</h2><form method="POST" action="/studio/library/validate-metadata">`)
	b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, kindFilter, "", ""))
	b.WriteString(`<label>Asset ID <input name="asset_id" required></label>`)
	b.WriteString(`<button type="submit"` + studioDisabledAttr(offline) + `>Validate</button></form>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Library", b.String())
}

func renderStudioLibraryDetailHTML(
	auth AuthContext,
	asset *Asset,
	restricted bool,
	history *SupersessionHistoryResponse,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	title := "Asset Detail"
	activeObj := ""
	if asset != nil {
		title = "Library Asset " + asset.ID
		activeObj = string(asset.Type) + ":" + asset.ID
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Library Asset Detail", activeObj, returnPath))
	b.WriteString(`<main><h1>` + escStudio(title) + `</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if asset != nil {
		ownerDisp := asset.Owner.DisplayName
		if asset.Owner.IsUnknown || strings.TrimSpace(ownerDisp) == "" {
			ownerDisp = "owner unknown"
		}
		if restricted {
			b.WriteString(`<p data-restricted-stub="true" role="status">Restricted asset projection: sensitive details omitted.</p>`)
		}
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>ID</dt><dd>` + escStudio(asset.ID) + `</dd>`)
		b.WriteString(`<dt>Kind</dt><dd>` + escStudio(string(asset.Type)) + `</dd>`)
		b.WriteString(`<dt>Display Name</dt><dd>` + escStudio(asset.DisplayName) + `</dd>`)
		b.WriteString(`<dt>Owner</dt><dd>` + escStudio(ownerDisp) + `</dd>`)
		b.WriteString(`<dt>Lifecycle</dt><dd>` + escStudio(string(asset.LifecycleState)) + `</dd>`)
		b.WriteString(`<dt>Revision</dt><dd>` + fmt.Sprintf("%d", asset.Revision) + `</dd>`)
		b.WriteString(`</dl>`)
		if history != nil && len(history.Chain) > 0 {
			b.WriteString(`<h2>Supersession Lineage</h2><ul>`)
			for _, node := range history.Chain {
				b.WriteString(`<li>` + escStudio(node.AssetID) + ` (` + escStudio(string(node.LifecycleState)) + `)</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if !restricted && asset.LifecycleState == LifecycleStateDraft {
			dis := studioDisabledAttr(offline)
			b.WriteString(`<h2>Update Draft Metadata</h2><form method="POST" action="/studio/library/metadata">`)
			b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, string(asset.Type), "", ""))
			b.WriteString(`<input type="hidden" name="asset_id" value="` + escStudio(asset.ID) + `">`)
			b.WriteString(`<input type="hidden" name="expected_revision" value="` + fmt.Sprintf("%d", asset.Revision) + `">`)
			b.WriteString(`<label>Display Name <input name="display_name" value="` + escStudio(asset.DisplayName) + `"></label>`)
			b.WriteString(`<label>Description <input name="description" value="` + escStudio(asset.Description) + `"></label>`)
			b.WriteString(`<label>Reason <input name="reason" required></label>`)
			b.WriteString(`<button type="submit"` + dis + `>Save Draft Metadata</button></form>`)
		}
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioToolsListHTML(
	auth AuthContext,
	tools []*ToolDefinition,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Tools", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Tools</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	b.WriteString(`<table><thead><tr><th>Tool</th><th>Nature</th><th>Contract State</th><th>Runtime Available</th><th>Version</th></tr></thead><tbody>`)
	for _, tl := range tools {
		if tl == nil {
			continue
		}
		avail := "unavailable"
		if tl.RuntimeAvailability.IsAvailable {
			avail = "available"
		} else if tl.RuntimeAvailability.HealthStatus != "" {
			avail = tl.RuntimeAvailability.HealthStatus
		}
		b.WriteString(`<tr>`)
		b.WriteString(`<td><a href="/studio/tools/` + escStudio(tl.ID) + `">` + escStudio(tl.DisplayName) + ` (` + escStudio(tl.ID) + `)</a></td>`)
		b.WriteString(`<td>` + escStudio(string(tl.ExecutionNature)) + `</td>`)
		b.WriteString(`<td>` + escStudio(string(tl.FunctionalState)) + `</td>`)
		b.WriteString(`<td>` + escStudio(avail) + `</td>`)
		b.WriteString(`<td>` + escStudio(tl.Version.SemVer) + `</td>`)
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)
	dis := studioDisabledAttr(offline)
	b.WriteString(`<h2>Create Draft Tool</h2><form method="POST" action="/studio/tools/create">`)
	b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", "", ""))
	b.WriteString(`<label>ID <input name="id" required></label>`)
	b.WriteString(`<label>Name <input name="name" required></label>`)
	b.WriteString(`<label>Purpose <input name="purpose" required></label>`)
	b.WriteString(`<label>Nature <input name="execution_nature" value="deterministic"></label>`)
	b.WriteString(`<button type="submit"` + dis + `>Create Draft Tool</button></form>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Tools", b.String())
}

func renderStudioToolDetailHTML(
	auth AuthContext,
	tool *ToolDefinition,
	versions []*ToolDefinition,
	inputContract *ToolInputContract,
	outputContract *ToolOutputContract,
	bindings []*StudioDependencyBinding,
	versionDetail *ToolVersionDetailView,
	compat *ToolCompatibilityAssessmentResult,
	comparison *CompareToolVersionsResult,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	title := "Tool Detail"
	activeObj := ""
	if tool != nil {
		title = "Tool " + tool.ID
		activeObj = "tool:" + tool.ID
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Tool Detail", activeObj, returnPath))
	b.WriteString(`<main><h1>` + escStudio(title) + `</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if tool != nil {
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>ID</dt><dd>` + escStudio(tool.ID) + `</dd>`)
		b.WriteString(`<dt>Name</dt><dd>` + escStudio(tool.Name) + `</dd>`)
		b.WriteString(`<dt>Version</dt><dd>` + escStudio(tool.Version.SemVer) + `</dd>`)
		b.WriteString(`<dt>Contract State</dt><dd>` + escStudio(string(tool.FunctionalState)) + `</dd>`)
		b.WriteString(`<dt>Runtime Availability (Decoupled)</dt><dd>` + escStudio(tool.RuntimeAvailability.HealthStatus) + `</dd>`)
		b.WriteString(`<dt>Versions Registered</dt><dd>` + fmt.Sprintf("%d", len(versions)) + `</dd>`)
		b.WriteString(`</dl>`)
		if inputContract != nil {
			b.WriteString(`<h2>Input Contract (` + fmt.Sprintf("%d", len(inputContract.Parameters)) + ` parameters)</h2><ul>`)
			for _, p := range inputContract.Parameters {
				maskedNote := ""
				if p.IsSensitive || p.SecretRefPolicy != nil || strings.Contains(strings.ToLower(string(p.FunctionalType)), "secret") {
					maskedNote = " [restricted: ***]"
				}
				b.WriteString(`<li>` + escStudio(p.Name) + ` (` + escStudio(string(p.FunctionalType)) + `)` + maskedNote + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if outputContract != nil {
			b.WriteString(`<h2>Output Contract (AutoPromoted=false)</h2><p>Version: ` + escStudio(outputContract.ToolVersion) + `</p>`)
		}
		if len(bindings) > 0 {
			b.WriteString(`<h2>Bound Platform Settings Dependencies</h2><ul>`)
			for _, bd := range bindings {
				if bd == nil {
					continue
				}
				b.WriteString(`<li>` + escStudio(bd.BindingID) + ` -> ` + escStudio(bd.RefID) + ` (` + escStudio(string(bd.HealthState)) + `)</li>`)
			}
			b.WriteString(`</ul>`)
		}
		dis := studioDisabledAttr(offline)
		b.WriteString(renderStudioToolVersioningSectionHTML(auth, tool, versions, versionDetail, compat, comparison, csrfToken, returnPath, dis))
		b.WriteString(`<h2>Validate Tool Contract</h2><form method="POST" action="/studio/tools/validate">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<button type="submit"` + dis + `>Validate Contract</button></form>`)
		runtimeSrc := ""
		if len(tool.ProviderRefs) > 0 {
			runtimeSrc = tool.ProviderRefs[0].ProviderID
		}
		b.WriteString(`<h2>Prepare Tool Call (Manual Input Bindings)</h2>`)
		b.WriteString(renderStudioPrepareCallFormHTML(
			tool.ID, tool.Version.SemVer, "Investigate", "", runtimeSrc,
			"/studio/tools/"+tool.ID, "", inputContract, csrfToken, returnPath, offline, "Prepare Tool Call",
		))
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioToolVersioningSectionHTML(
	auth AuthContext,
	tool *ToolDefinition,
	versions []*ToolDefinition,
	versionDetail *ToolVersionDetailView,
	compat *ToolCompatibilityAssessmentResult,
	comparison *CompareToolVersionsResult,
	csrfToken, returnPath, dis string,
) string {
	if tool == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<section data-capability="CAP-STD-006" data-no-silent-upgrade="true" aria-label="Tool Versioning, Compatibility and Deprecation">`)
	b.WriteString(`<h2>Tool Versioning, Compatibility &amp; Deprecation (CAP-STD-006)</h2>`)
	canonState := CanonicalToolVersionState(tool.FunctionalState)
	b.WriteString(`<p data-pinned-version="` + escStudio(tool.Version.SemVer) + `" data-canonical-state="` + escStudio(canonState) + `">Pinned version: <strong>` + escStudio(tool.Version.SemVer) + `</strong> | State: <strong>` + escStudio(canonState) + `</strong> | Silent Upgrade: <strong>disabled (explicit opt-in only)</strong></p>`)
	if tool.Deprecation != nil {
		b.WriteString(`<aside data-deprecation-notice="true" role="status"><strong>Deprecation Notice:</strong> ` + escStudio(tool.Deprecation.Reason))
		if tool.Deprecation.MigrationNotice != "" {
			b.WriteString(` | <strong>Migration:</strong> ` + escStudio(tool.Deprecation.MigrationNotice))
		}
		b.WriteString(`</aside>`)
	}
	if tool.DisabledNotice != nil {
		b.WriteString(`<aside data-disabled-notice="true" role="status"><strong>Disabled (Historical Ref Preserved):</strong> ` + escStudio(tool.DisabledNotice.Reason) + `</aside>`)
	}
	if tool.RetiredNotice != nil {
		b.WriteString(`<aside data-retired-notice="true" role="status"><strong>Retired Reference (Read-Only Historical Ref):</strong> ` + escStudio(tool.RetiredNotice.Reason) + `</aside>`)
	}
	if versionDetail != nil && versionDetail.ReplacementRef != nil {
		b.WriteString(`<p data-replacement-ref="true">Replacement available (no automatic upgrade): <a href="` + escStudio(versionDetail.ReplacementRef.InspectPath) + `">` + escStudio(versionDetail.ReplacementRef.ToolID+"@"+versionDetail.ReplacementRef.Version) + `</a></p>`)
	}
	if len(versions) > 0 {
		b.WriteString(`<h3>Pinned Version History</h3><table><thead><tr><th>SemVer</th><th>Canonical State</th><th>Immutable</th><th>Supersession</th><th>Inspect</th></tr></thead><tbody>`)
		for _, vt := range versions {
			if vt == nil {
				continue
			}
			sup := "none"
			if vt.Supersession.IsSuperseded {
				sup = "superseded by " + vt.Supersession.SupersededBy
			} else if vt.Supersession.Supersedes != "" {
				sup = "supersedes " + vt.Supersession.Supersedes
			}
			b.WriteString(`<tr>`)
			b.WriteString(`<td>` + escStudio(vt.Version.SemVer) + `</td>`)
			b.WriteString(`<td>` + escStudio(CanonicalToolVersionState(vt.FunctionalState)) + `</td>`)
			b.WriteString(`<td>` + fmt.Sprintf("%t", vt.Version.IsImmutable) + `</td>`)
			b.WriteString(`<td>` + escStudio(sup) + `</td>`)
			b.WriteString(`<td><a href="/studio/tools/` + escStudio(url.PathEscape(tool.ID)) + `?version=` + escStudio(url.QueryEscape(vt.Version.SemVer)) + `">Open exact ` + escStudio(vt.Version.SemVer) + `</a></td>`)
			b.WriteString(`</tr>`)
		}
		b.WriteString(`</tbody></table>`)
	}
	if compat != nil {
		b.WriteString(`<section data-compatibility-status="` + escStudio(string(compat.OverallCompatibility)) + `" data-reproducibility="` + escStudio(compat.ReproducibilityStatus) + `">`)
		b.WriteString(`<h3>Compatibility Assessment</h3><p>Overall: <strong>` + escStudio(string(compat.OverallCompatibility)) + `</strong> | Reproducibility: ` + escStudio(compat.ReproducibilityStatus) + `</p>`)
		if len(compat.UnresolvedDependencies) > 0 {
			b.WriteString(`<p data-unresolved-deps="true">Unresolved/Unknown Dependencies: ` + escStudio(strings.Join(compat.UnresolvedDependencies, ", ")) + `</p>`)
		}
		if len(compat.ConsumerResults) > 0 {
			b.WriteString(`<ul>`)
			for _, cr := range compat.ConsumerResults {
				b.WriteString(`<li>` + escStudio(cr.ConsumerKind) + ` ` + escStudio(cr.ConsumerRef) + ` (` + escStudio(cr.Status) + `) — ` + escStudio(cr.Note) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		b.WriteString(`</section>`)
	}
	if comparison != nil {
		b.WriteString(`<section data-deterministic-matrix="true" data-ai-required="false" data-comparison-verdict="` + escStudio(string(comparison.Verdict)) + `">`)
		b.WriteString(`<h3>Deterministic Version Comparison Matrix (` + escStudio(comparison.FromVersion) + ` -&gt; ` + escStudio(comparison.ToVersion) + `)</h3>`)
		b.WriteString(`<p>Verdict: <strong>` + escStudio(string(comparison.Verdict)) + `</strong> | Breaking Changes: ` + fmt.Sprintf("%d", len(comparison.BreakingChanges)) + `</p>`)
		b.WriteString(`<table><thead><tr><th>Dimension</th><th>From</th><th>To</th><th>Breaking</th><th>Assessment</th></tr></thead><tbody>`)
		for _, row := range comparison.MatrixRows {
			b.WriteString(`<tr><td>` + escStudio(row.Dimension) + `</td><td>` + escStudio(row.FromValue) + `</td><td>` + escStudio(row.ToValue) + `</td><td>` + fmt.Sprintf("%t", row.Breaking) + `</td><td>` + escStudio(row.Assessment) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table></section>`)
	}
	if auth.HasPermission(PermCmdrStudioVersionRead) {
		b.WriteString(`<form method="POST" action="/studio/tools/versions/compare">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<label>From Version <input name="from_version" value="` + escStudio(tool.Version.SemVer) + `" required></label>`)
		b.WriteString(`<label>To Version <input name="to_version" required></label>`)
		b.WriteString(`<button type="submit">Compare Versions (Deterministic)</button></form>`)
		b.WriteString(`<form method="POST" action="/studio/tools/versions/compatibility">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="tool_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<button type="submit">Assess Compatibility</button></form>`)
	}
	if auth.HasPermission(PermStudioArtifactManage) && auth.HasPermission(PermCmdrStudioVersionManage) {
		b.WriteString(`<form method="POST" action="/studio/tools/versions/create">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="base_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<label>New SemVer <input name="new_version" placeholder="1.1.0" required></label>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Create Immutable Version</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/tools/versions/deprecate">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="tool_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<label>Replacement Version <input name="replacement_version" placeholder="2.0.0"></label>`)
		b.WriteString(`<label>Migration Notice <input name="migration_notice"></label>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Deprecate Version</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/tools/versions/supersede">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="older_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<label>Newer Version <input name="newer_version" placeholder="2.0.0" required></label>`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Supersede Version</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/tools/versions/disable">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="tool_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Disable Version</button></form>`)

		b.WriteString(`<form method="POST" action="/studio/tools/versions/retire">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", tool.Version.SemVer, ""))
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<input type="hidden" name="tool_version" value="` + escStudio(tool.Version.SemVer) + `">`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Retire Reference</button></form>`)
	}
	b.WriteString(`</section>`)
	return b.String()
}

func renderStudioTypedBindingFieldsHTML(inputContract *ToolInputContract) string {
	var b strings.Builder
	b.WriteString(`<fieldset data-binding-controls="true"><legend>Input Bindings (CAP-STD-008 Deterministic Form Path)</legend>`)
	if inputContract != nil && len(inputContract.Parameters) > 0 {
		for i, p := range inputContract.Parameters {
			idx := fmt.Sprintf("binding_%d_", i)
			normType := NormalizeFunctionalType(string(p.FunctionalType))
			reqAttr := ""
			reqMark := ""
			if p.Required && p.DefaultValue == nil {
				reqAttr = " required"
				reqMark = " *"
			}
			b.WriteString(`<div data-binding-param="` + escStudio(p.Name) + `" data-binding-type="` + escStudio(string(normType)) + `">`)
			b.WriteString(`<input type="hidden" name="` + idx + `name" value="` + escStudio(p.Name) + `">`)
			b.WriteString(`<input type="hidden" name="` + idx + `type" value="` + escStudio(string(normType)) + `">`)
			switch {
			case normType == FunctionalTypeSecretRef || p.SecretRefPolicy != nil:
				b.WriteString(`<input type="hidden" name="` + idx + `source_type" value="secret-ref">`)
				secTypeVal := ""
				if p.SecretRefPolicy != nil && len(p.SecretRefPolicy.AllowedSecretTypes) > 0 {
					secTypeVal = p.SecretRefPolicy.AllowedSecretTypes[0]
				}
				b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (Secret Reference ID only; raw secrets forbidden) `)
				b.WriteString(`<input name="` + idx + `secret_ref_id" placeholder="sec-ref-id"` + reqAttr + `></label>`)
				b.WriteString(`<label>Secret Type <input name="` + idx + `secret_type" value="` + escStudio(secTypeVal) + `"></label>`)
			case normType == FunctionalTypeEntityRef:
				b.WriteString(`<input type="hidden" name="` + idx + `source_type" value="entity-ref">`)
				kindVal := ""
				if p.EntityScope != nil {
					kindVal = p.EntityScope.TargetKind
				}
				b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (Entity Reference ID) `)
				b.WriteString(`<input name="` + idx + `entity_ref_id" placeholder="entity-ref-id"` + reqAttr + `></label>`)
				b.WriteString(`<label>Entity Kind <input name="` + idx + `entity_kind" value="` + escStudio(kindVal) + `"></label>`)
			case normType == FunctionalTypeQueryAssetRef:
				b.WriteString(`<input type="hidden" name="` + idx + `source_type" value="asset-ref">`)
				b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (Saved Query Asset ID) `)
				b.WriteString(`<input name="` + idx + `query_asset_id" placeholder="query-asset-id"` + reqAttr + `></label>`)
			default:
				b.WriteString(`<input type="hidden" name="` + idx + `source_type" value="literal">`)
				sensitive := p.IsSensitive || looksLikeSensitiveParamName(p.Name)
				if normType == FunctionalTypeBoolean {
					b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (boolean) `)
					b.WriteString(`<select name="` + idx + `value"` + reqAttr + `><option value="">-- select --</option><option value="true">true</option><option value="false">false</option></select></label>`)
				} else if !sensitive && len(p.AllowedValues) > 0 {
					b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (` + escStudio(string(normType)) + `) `)
					b.WriteString(`<select name="` + idx + `value"` + reqAttr + `><option value="">-- select --</option>`)
					for _, av := range p.AllowedValues {
						sv := fmt.Sprintf("%v", av)
						b.WriteString(`<option value="` + escStudio(sv) + `">` + escStudio(sv) + `</option>`)
					}
					b.WriteString(`</select></label>`)
				} else {
					b.WriteString(`<label>` + escStudio(p.Name) + reqMark + ` (` + escStudio(string(normType)) + `) `)
					b.WriteString(`<input name="` + idx + `value"` + reqAttr + `></label>`)
				}
			}
			b.WriteString(`</div>`)
		}
	} else {
		for i := 0; i < 2; i++ {
			idx := fmt.Sprintf("binding_%d_", i)
			b.WriteString(`<div data-manual-binding-slot="` + fmt.Sprintf("%d", i) + `">`)
			b.WriteString(`<label>Param Name <input name="` + idx + `name" placeholder="parameter_name"></label>`)
			b.WriteString(`<label>Source <select name="` + idx + `source_type">`)
			b.WriteString(`<option value="literal">literal</option><option value="secret-ref">secret-ref</option><option value="entity-ref">entity-ref</option><option value="asset-ref">asset-ref</option></select></label>`)
			b.WriteString(`<label>Type <input name="` + idx + `type" placeholder="string|integer|number|boolean|array|object"></label>`)
			b.WriteString(`<label>Literal Value <input name="` + idx + `value"></label>`)
			b.WriteString(`<label>Secret Ref ID <input name="` + idx + `secret_ref_id" placeholder="opaque settings secret ref"></label>`)
			b.WriteString(`<label>Secret Type <input name="` + idx + `secret_type"></label>`)
			b.WriteString(`<label>Entity Ref ID <input name="` + idx + `entity_ref_id"></label>`)
			b.WriteString(`<label>Entity Kind <input name="` + idx + `entity_kind"></label>`)
			b.WriteString(`<label>Query Asset ID <input name="` + idx + `query_asset_id"></label>`)
			b.WriteString(`</div>`)
		}
	}
	b.WriteString(`</fieldset>`)
	return b.String()
}

func renderStudioPrepareCallFormHTML(
	toolID, toolVersion, callerProduct, callerObjectRef, runtimeSource, returnOrigin, reason string,
	inputContract *ToolInputContract,
	csrfToken, returnPath string,
	offline bool,
	submitLabel string,
) string {
	var b strings.Builder
	dis := studioDisabledAttr(offline)
	if strings.TrimSpace(callerProduct) == "" {
		callerProduct = "Investigate"
	}
	if strings.TrimSpace(returnOrigin) == "" {
		returnOrigin = "/studio/tool-calls"
	}
	b.WriteString(`<form method="POST" action="/studio/tool-calls/prepare">`)
	b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", toolVersion, ""))
	b.WriteString(`<label>Tool ID <input name="tool_id" value="` + escStudio(toolID) + `" required></label>`)
	b.WriteString(`<label>Tool Version <input name="tool_version" value="` + escStudio(toolVersion) + `" required></label>`)
	b.WriteString(`<label>Caller Product <input name="caller_product" value="` + escStudio(callerProduct) + `" required></label>`)
	b.WriteString(`<label>Caller Object Ref <input name="caller_object_ref" value="` + escStudio(callerObjectRef) + `" required></label>`)
	b.WriteString(`<label>Runtime Source <input name="runtime_source" value="` + escStudio(runtimeSource) + `" required></label>`)
	b.WriteString(`<label>Return Origin <input name="return_origin" value="` + escStudio(returnOrigin) + `" required></label>`)
	b.WriteString(`<label>Reason <input name="reason" value="` + escStudio(reason) + `" required></label>`)
	b.WriteString(renderStudioTypedBindingFieldsHTML(inputContract))
	b.WriteString(`<button type="submit"` + dis + `>` + escStudio(submitLabel) + `</button></form>`)
	return b.String()
}

func renderStudioToolCallsListHTML(
	auth AuthContext,
	calls []*ToolCallRecord,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Tool Calls", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Tool Calls</h1>`)
	b.WriteString(`<p data-auto-promoted="false">Tool Calls record governed technical preparation and status projections only; raw secrets are never rendered (***).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	b.WriteString(`<table><thead><tr><th>Call ID</th><th>Tool</th><th>Request State</th><th>Lifecycle</th><th>Secret Refs</th></tr></thead><tbody>`)
	for _, c := range calls {
		if c == nil {
			continue
		}
		secDisp := "none"
		if len(c.SecretRefIDs) > 0 {
			secDisp = "*** (" + fmt.Sprintf("%d", len(c.SecretRefIDs)) + " opaque refs)"
		}
		b.WriteString(`<tr>`)
		b.WriteString(`<td><a href="/studio/tool-calls/` + escStudio(c.CallID) + `">` + escStudio(c.CallID) + `</a></td>`)
		b.WriteString(`<td>` + escStudio(c.ToolID) + `@` + escStudio(c.ToolVersion) + `</td>`)
		b.WriteString(`<td>` + escStudio(string(c.RequestState)) + `</td>`)
		b.WriteString(`<td>` + escStudio(string(c.State)) + `</td>`)
		b.WriteString(`<td>` + escStudio(secDisp) + `</td>`)
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)
	b.WriteString(`<h2>Prepare Tool Call</h2>`)
	b.WriteString(`<p>For schema-driven per-parameter controls, open any <a href="/studio/tools">Tool Detail</a> page, or supply manual typed bindings below.</p>`)
	b.WriteString(renderStudioPrepareCallFormHTML(
		"", "", "Investigate", "", "", "/studio/tool-calls", "",
		nil, csrfToken, returnPath, offline, "Prepare Call",
	))
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Tool Calls", b.String())
}

func renderStudioToolCallDetailHTML(
	auth AuthContext,
	view *ToolCallInspectionView,
	inputContract *ToolInputContract,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	title := "Tool Call Detail"
	activeObj := ""
	if view != nil && view.Call != nil {
		title = "Tool Call " + view.Call.CallID
		activeObj = "tool-call:" + view.Call.CallID
	}
	b.WriteString(renderStudioContextBarHTML(auth, "Tool Call Detail", activeObj, returnPath))
	b.WriteString(`<main><h1>` + escStudio(title) + `</h1>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if view != nil && view.Call != nil {
		c := view.Call
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>Call ID</dt><dd>` + escStudio(c.CallID) + `</dd>`)
		b.WriteString(`<dt>Run ID</dt><dd>` + escStudio(c.RunID) + `</dd>`)
		b.WriteString(`<dt>Tool</dt><dd>` + escStudio(c.ToolID) + `@` + escStudio(c.ToolVersion) + `</dd>`)
		b.WriteString(`<dt>Request State</dt><dd>` + escStudio(string(c.RequestState)) + `</dd>`)
		b.WriteString(`<dt>State</dt><dd>` + escStudio(string(c.State)) + ` (last known: ` + escStudio(string(view.LastKnownState)) + `)</dd>`)
		b.WriteString(`<dt>Correlation ID</dt><dd>` + escStudio(c.CorrelationID) + `</dd>`)
		b.WriteString(`<dt>Secret Display</dt><dd>***</dd>`)
		b.WriteString(`<dt>Auto-Promotion</dt><dd>AutoPromoted=false (Evidence=` + fmt.Sprintf("%t", c.AutoCreatedEvidence) + `, Finding=` + fmt.Sprintf("%t", c.AutoCreatedFinding) + `, Incident=` + fmt.Sprintf("%t", c.AutoCreatedIncident) + `)</dd>`)
		b.WriteString(`</dl>`)
		if len(c.Errors) > 0 {
			b.WriteString(`<h2>Validation / Preparation Errors</h2><ul>`)
			for _, e := range c.Errors {
				b.WriteString(`<li>` + escStudio(e) + `</li>`)
			}
			b.WriteString(`</ul>`)
		}
		if c.RequestState == CallReqStateValidationPending || c.RequestState == CallReqStateRejected || len(c.Errors) > 0 {
			b.WriteString(`<h2>Correct Input Bindings and Re-Prepare Call</h2>`)
			b.WriteString(renderStudioPrepareCallFormHTML(
				c.ToolID, c.ToolVersion, c.CallerProduct, c.CallerObjectRef, c.RuntimeSource,
				c.ReturnOrigin, c.Reason, inputContract, csrfToken, returnPath, offline, "Re-Prepare with Corrected Bindings",
			))
		}
		dis := studioDisabledAttr(offline)
		b.WriteString(`<form method="POST" action="/studio/tool-calls/submit">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", "", ""))
		b.WriteString(`<input type="hidden" name="call_id" value="` + escStudio(c.CallID) + `">`)
		b.WriteString(`<button type="submit"` + dis + `>Mark Submitted</button></form>`)
		b.WriteString(`<form method="POST" action="/studio/tool-calls/cancel">`)
		b.WriteString(renderStudioFormHiddenContext(csrfToken, returnPath, "", "", ""))
		b.WriteString(`<input type="hidden" name="call_id" value="` + escStudio(c.CallID) + `">`)
		b.WriteString(`<label>Reason <input name="reason" required></label>`)
		b.WriteString(`<button type="submit"` + dis + `>Request Cancel</button></form>`)
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioControlRoomHTML(
	auth AuthContext,
	views []*ToolCallInspectionView,
	uiState, corrID, csrfToken, returnPath, noticeCode string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Control Room (STD-CTL-001)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Control Room</h1>`)
	b.WriteString(`<p data-auto-promoted="false">Technical Tool Call observation only (AutoPromoted=false; OPEN-015 automation/response bridges deferred).</p>`)
	b.WriteString(renderStudioNoticeBannerHTML(noticeCode))
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	b.WriteString(`<table><thead><tr><th>Call ID</th><th>Run ID</th><th>State</th><th>Stale</th><th>Correlation</th><th>Output Digest</th><th>Warnings/Errors</th></tr></thead><tbody>`)
	for _, v := range views {
		if v == nil || v.Call == nil {
			continue
		}
		c := v.Call
		digest := ""
		if c.ExecutionReceipt != nil {
			digest = c.ExecutionReceipt.OutputDigest
		}
		staleStr := "fresh"
		if v.IsStale {
			staleStr = "stale (" + escStudio(v.FreshnessNote) + ")"
		}
		b.WriteString(`<tr>`)
		b.WriteString(`<td><a href="/studio/tool-calls/` + escStudio(c.CallID) + `">` + escStudio(c.CallID) + `</a></td>`)
		b.WriteString(`<td>` + escStudio(c.RunID) + `</td>`)
		b.WriteString(`<td>` + escStudio(string(c.State)) + `</td>`)
		b.WriteString(`<td>` + staleStr + `</td>`)
		b.WriteString(`<td>` + escStudio(c.CorrelationID) + `</td>`)
		b.WriteString(`<td>` + escStudio(digest) + `</td>`)
		b.WriteString(`<td>` + fmt.Sprintf("%d warnings / %d errors", len(c.Warnings), len(c.Errors)) + `</td>`)
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)
	_ = csrfToken
	_ = offline
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Control Room", b.String())
}
