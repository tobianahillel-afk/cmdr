package studiocatalog

import (
	"fmt"
	"html"
	"strings"
)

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
	query, kindFilter, uiState, corrID, csrfToken, returnPath string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Library (STD-LIB-001)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Library</h1>`)
	b.WriteString(`<p data-executable="false">Discovery is Class 0 read-only. Library visibility never implies execution authority (REQ-PROD-006).</p>`)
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
	b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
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
	uiState, corrID, csrfToken, returnPath string,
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
			b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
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
	uiState, corrID, csrfToken, returnPath string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Tools", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Tools</h1>`)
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
	b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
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
	uiState, corrID, csrfToken, returnPath string,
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
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if tool != nil {
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>ID</dt><dd>` + escStudio(tool.ID) + `</dd>`)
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
		b.WriteString(`<h2>Validate Tool Contract</h2><form method="POST" action="/studio/tools/validate">`)
		b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
		b.WriteString(`<input type="hidden" name="tool_id" value="` + escStudio(tool.ID) + `">`)
		b.WriteString(`<button type="submit"` + dis + `>Validate Contract</button></form>`)
	}
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc(title, b.String())
}

func renderStudioToolCallsListHTML(
	auth AuthContext,
	calls []*ToolCallRecord,
	uiState, corrID, csrfToken, returnPath string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Tool Calls", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Tool Calls</h1>`)
	b.WriteString(`<p data-auto-promoted="false">Tool Calls record governed technical preparation and status projections only; raw secrets are never rendered (***).</p>`)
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
	dis := studioDisabledAttr(offline)
	b.WriteString(`<h2>Prepare Tool Call</h2><form method="POST" action="/studio/tool-calls/prepare">`)
	b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
	b.WriteString(`<label>Tool ID <input name="tool_id" required></label>`)
	b.WriteString(`<label>Tool Version <input name="tool_version" required></label>`)
	b.WriteString(`<label>Caller Product <input name="caller_product" value="Investigate" required></label>`)
	b.WriteString(`<label>Caller Object Ref <input name="caller_object_ref" required></label>`)
	b.WriteString(`<label>Runtime Source <input name="runtime_source" required></label>`)
	b.WriteString(`<label>Return Origin <input name="return_origin" value="/studio/tool-calls" required></label>`)
	b.WriteString(`<label>Reason <input name="reason" required></label>`)
	b.WriteString(`<button type="submit"` + dis + `>Prepare Call</button></form>`)
	b.WriteString(`</main>`)
	return wrapStudioHTMLDoc("CMDR Studio — Tool Calls", b.String())
}

func renderStudioToolCallDetailHTML(
	auth AuthContext,
	view *ToolCallInspectionView,
	uiState, corrID, csrfToken, returnPath string,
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
	b.WriteString(renderStudioUIStateBannerHTML(uiState, corrID, ""))
	if view != nil && view.Call != nil {
		c := view.Call
		b.WriteString(`<dl>`)
		b.WriteString(`<dt>Call ID</dt><dd>` + escStudio(c.CallID) + `</dd>`)
		b.WriteString(`<dt>Run ID</dt><dd>` + escStudio(c.RunID) + `</dd>`)
		b.WriteString(`<dt>Tool</dt><dd>` + escStudio(c.ToolID) + `@` + escStudio(c.ToolVersion) + `</dd>`)
		b.WriteString(`<dt>State</dt><dd>` + escStudio(string(c.State)) + ` (last known: ` + escStudio(string(view.LastKnownState)) + `)</dd>`)
		b.WriteString(`<dt>Correlation ID</dt><dd>` + escStudio(c.CorrelationID) + `</dd>`)
		b.WriteString(`<dt>Secret Display</dt><dd>***</dd>`)
		b.WriteString(`<dt>Auto-Promotion</dt><dd>AutoPromoted=false (Evidence=` + fmt.Sprintf("%t", c.AutoCreatedEvidence) + `, Finding=` + fmt.Sprintf("%t", c.AutoCreatedFinding) + `, Incident=` + fmt.Sprintf("%t", c.AutoCreatedIncident) + `)</dd>`)
		b.WriteString(`</dl>`)
		dis := studioDisabledAttr(offline)
		b.WriteString(`<form method="POST" action="/studio/tool-calls/submit">`)
		b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
		b.WriteString(`<input type="hidden" name="call_id" value="` + escStudio(c.CallID) + `">`)
		b.WriteString(`<button type="submit"` + dis + `>Mark Submitted</button></form>`)
		b.WriteString(`<form method="POST" action="/studio/tool-calls/cancel">`)
		b.WriteString(`<input type="hidden" name="_csrf" value="` + escStudio(csrfToken) + `">`)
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
	uiState, corrID, csrfToken, returnPath string,
	offline bool,
) string {
	var b strings.Builder
	b.WriteString(renderStudioContextBarHTML(auth, "Control Room (STD-CTL-001)", "", returnPath))
	b.WriteString(`<main><h1>CMDR Studio Control Room</h1>`)
	b.WriteString(`<p data-auto-promoted="false">Technical Tool Call observation only (AutoPromoted=false; OPEN-015 automation/response bridges deferred).</p>`)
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
