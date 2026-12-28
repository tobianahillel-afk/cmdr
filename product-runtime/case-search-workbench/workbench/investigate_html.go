package workbench

import (
	"html"
	"net/http"
	"strconv"
	"strings"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

var investigateNoticeMessages = map[string]string{
	"hunt-created":         "Hunt draft created and persisted.",
	"hunt-transitioned":    "Hunt lifecycle state updated.",
	"hunt-updated":         "Hunt updated.",
	"hunt-search-launched": "Hunt search job executed and linked.",
	"hunt-promoted":        "Hunt promotion package prepared for Case creation.",
	"query-created":        "Saved query asset created and persisted.",
	"query-validated":      "Saved query compatibility validated.",
	"query-executed":       "Saved query executed via Event Search.",
	"query-updated":        "Saved query asset updated.",
	"case-created":         "Investigation Case created and persisted.",
	"case-transitioned":    "Case lifecycle state updated.",
	"case-updated":         "Case updated.",
	"hypothesis-proposed":  "Hypothesis proposed and recorded.",
	"hypothesis-updated":   "Hypothesis updated.",
	"entity-updated":       "Case entity or relationship updated.",
	"artifact-updated":     "Case artifact updated.",
	"evidence-updated":     "Case evidence updated.",
	"finding-updated":      "Case finding updated.",
}

func renderInvestigateNoticeBanner(noticeCode string) string {
	msg, ok := investigateNoticeMessages[noticeCode]
	if !ok {
		return ""
	}
	return `<section data-ui-notice="` + html.EscapeString(noticeCode) + `" role="status">` + html.EscapeString(msg) + `</section>`
}

func renderInvestigateFormHiddenContext(csrfTok, retPath, tab, caseID string) string {
	var sb strings.Builder
	sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
	sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
	if retPath != "" {
		sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
	}
	if tab != "" {
		sb.WriteString(`<input type="hidden" name="_tab" value="` + html.EscapeString(tab) + `">`)
	}
	if caseID != "" {
		sb.WriteString(`<input type="hidden" name="_case_id" value="` + html.EscapeString(caseID) + `">`)
	}
	return sb.String()
}

func investigateErrorMessageForCode(status int, code string) string {
	switch status {
	case http.StatusConflict:
		return "Conflict or duplicate submission: Investigate object revision has changed; reload the latest revision before retrying."
	case http.StatusForbidden:
		if code == "csrf-invalid" || code == "origin-rejected" {
			return "Request rejected by same-origin or CSRF protection; reload the page and retry."
		}
		return "Permission denied for this Investigate operation."
	case http.StatusNotFound:
		return "Requested Investigate object is unavailable in your authorized scope."
	case http.StatusUnprocessableEntity:
		return "Investigate domain invariant prevented this transition."
	case http.StatusBadRequest:
		return "Invalid Investigate form input: verify required fields and formats before retrying."
	default:
		return "Investigate service temporarily unavailable."
	}
}

func renderInvestigatePostErrorHTML(caller InvestigateCallerScope, status int, code, backURL, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Action Error</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, "error", retPath))
	sb.WriteString(`<main><h1>Investigate Workspace</h1>`)
	sb.WriteString(`<section data-ui-state="error" data-error-code="` + html.EscapeString(code) + `" role="alert">` + html.EscapeString(investigateErrorMessageForCode(status, code)) + `</section>`)
	sb.WriteString(`<p><a data-action="back-to-surface" href="` + html.EscapeString(backURL) + `">Back to Investigate Workspace</a></p></main></body></html>`)
	return sb.String()
}

func renderInvestigateContextBar(caller InvestigateCallerScope, activeLabel, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<header role="region" aria-label="Context bar">`)
	sb.WriteString(`<span data-context="product">Investigate</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(caller.TenantRef) + `</span> `)
	sb.WriteString(`<span data-context="environment">` + html.EscapeString(caller.EnvironmentRef) + `</span> `)
	if activeLabel != "" {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(activeLabel) + `</span> `)
	}
	if retPath != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(retPath) + `">Return</a> `)
	}
	sb.WriteString(`<nav aria-label="Investigate navigation">`)
	sb.WriteString(`<a href="/investigate/event-search">Event Search</a> `)
	sb.WriteString(`<a href="/investigate/hunts">Hunts</a> `)
	sb.WriteString(`<a href="/investigate/saved-queries">Saved Queries</a> `)
	sb.WriteString(`<a href="/investigate/cases">Cases</a> `)
	sb.WriteString(`<a href="/investigate/timeline">Timeline</a>`)
	sb.WriteString(`</nav></header>`)
	return sb.String()
}

func renderInvestigateStateBanner(uiState, corrID string) string {
	switch uiState {
	case "loading":
		return `<section data-ui-state="loading" aria-busy="true" role="status">Loading Investigate surface...</section>`
	case "empty":
		return `<section data-ui-state="empty" role="status">No authorized Investigate items in current scope.</section>`
	case "partial":
		return `<section data-ui-state="partial" role="status">Partial view: some items or linked sources omitted by live authorization.</section>`
	case "stale":
		return `<section data-ui-state="stale" role="status">Stale projection: refresh before mutating.</section>`
	case "partial-stale":
		return `<section data-ui-state="partial-stale" role="status">Partial and stale projection: restricted items omitted and freshness degraded.</section>`
	case "error":
		return `<section data-ui-state="error" role="alert">Investigate surface error (correlation_id=` + html.EscapeString(corrID) + `)</section>`
	case "offline":
		return `<section data-ui-state="offline" role="status">Offline read-only mode: Investigate mutations disabled.</section>`
	default:
		return ""
	}
}

func renderInvestigatePermissionDeniedHTML(caller InvestigateCallerScope, surface string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Permission Denied</title></head><body>` +
		renderInvestigateContextBar(caller, "", "") +
		`<main><h1>` + html.EscapeString(surface) + `</h1><section data-ui-state="permission-denied" role="alert">Permission denied for ` + html.EscapeString(surface) + `.</section></main></body></html>`
}

// maskSensitiveEntityValue masks sensitive entity identifiers (credentials, secrets, tokens, emails, IPs)
// when rendered on the Entities workspace tab unless explicitly non-sensitive (CAP-INV-104).
func maskSensitiveEntityValue(entityType, value string) string {
	lt := strings.ToLower(strings.TrimSpace(entityType))
	v := strings.TrimSpace(value)
	if v == "" {
		return ""
	}
	if strings.Contains(lt, "secret") || strings.Contains(lt, "token") || strings.Contains(lt, "credential") ||
		strings.Contains(lt, "password") || strings.Contains(lt, "key") {
		return "***redacted***"
	}
	if lt == "email" || strings.Contains(v, "@") {
		local, dom, ok := strings.Cut(v, "@")
		if ok && len(local) > 0 {
			return local[:1] + "***@" + dom
		}
		return "***@***"
	}
	if lt == "phone" || lt == "ssn" || lt == "account" || lt == "user" {
		if len(v) <= 2 {
			return "***"
		}
		return v[:1] + "***" + v[len(v)-1:]
	}
	return v
}

func renderHuntsListHTML(caller InvestigateCallerScope, hunts []*hunt.HuntRecord, uiState string, canManage bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Hunts</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, "hunts", retPath))
	sb.WriteString(`<main><h1>Hunt Management</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(noticeCode))
	sb.WriteString(renderInvestigateStateBanner(uiState, "inv-http-"+caller.PrincipalID))
	if len(hunts) > 0 {
		sb.WriteString(`<table><thead><tr><th>Hunt ID</th><th>Question</th><th>State</th><th>Owner</th><th>Rev</th></tr></thead><tbody>`)
		for _, h := range hunts {
			sb.WriteString(`<tr><td><a href="/investigate/hunts/` + html.EscapeString(h.HuntID) + `">` + html.EscapeString(h.HuntID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(h.Question) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(h.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(h.OwnerRef) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(h.Revision, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canManage {
		sb.WriteString(`<form method="POST" action="/investigate/hunts/create" data-form="hunt-create">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input name="question" placeholder="Hunt question"` + dis + `>`)
		sb.WriteString(`<input name="scope" placeholder="Scope"` + dis + `>`)
		sb.WriteString(`<input name="time_start" placeholder="RFC3339 start"` + dis + `>`)
		sb.WriteString(`<input name="time_end" placeholder="RFC3339 end"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Create Hunt Draft</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderHuntDetailHTML(caller InvestigateCallerScope, rec *hunt.HuntRecord, uiState string, canManage, canSearch, canCreateCase bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	revStr := strconv.FormatUint(rec.Revision, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Hunt ` + html.EscapeString(rec.HuntID) + `</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, rec.HuntID, retPath))
	sb.WriteString(`<main><h1>Hunt ` + html.EscapeString(rec.HuntID) + `</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(noticeCode))
	sb.WriteString(renderInvestigateStateBanner(uiState, "inv-http-"+caller.PrincipalID))
	sb.WriteString(`<dl data-object-id="` + html.EscapeString(rec.HuntID) + `" data-rev="` + revStr + `">`)
	sb.WriteString(`<dt>Question</dt><dd>` + html.EscapeString(rec.Question) + `</dd>`)
	sb.WriteString(`<dt>State</dt><dd>` + html.EscapeString(string(rec.State)) + `</dd>`)
	sb.WriteString(`<dt>Scope</dt><dd>` + html.EscapeString(rec.Scope) + `</dd>`)
	sb.WriteString(`<dt>Owner</dt><dd>` + html.EscapeString(rec.OwnerRef) + `</dd></dl>`)
	if canManage {
		sb.WriteString(`<form method="POST" action="/investigate/hunts/transition" data-form="hunt-transition">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input type="hidden" name="hunt_id" value="` + html.EscapeString(rec.HuntID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="target_state" value="active"` + dis + `><input name="reason" placeholder="Reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Transition Hunt</button></form>`)
	}
	if canSearch {
		sb.WriteString(`<form method="POST" action="/investigate/hunts/launch-search" data-form="hunt-search">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input type="hidden" name="hunt_id" value="` + html.EscapeString(rec.HuntID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="query_ref" placeholder="Query ref"` + dis + `>`)
		sb.WriteString(`<input name="query_version" value="v1"` + dis + `>`)
		sb.WriteString(`<input name="query_text" placeholder="Query"` + dis + `>`)
		sb.WriteString(`<input name="sources" placeholder="Sources (comma-separated)"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Launch Search</button></form>`)
	}
	if canCreateCase {
		sb.WriteString(`<form method="POST" action="/investigate/hunts/promote-case" data-form="hunt-promote">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input type="hidden" name="hunt_id" value="` + html.EscapeString(rec.HuntID) + `">`)
		sb.WriteString(`<input name="selected_ref_ids" placeholder="Selected reference IDs"` + dis + `>`)
		sb.WriteString(`<input name="summary" placeholder="Promotion summary"` + dis + `><button type="submit"` + dis + `>Promote to Case</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSavedQueriesListHTML(caller InvestigateCallerScope, assets []*savedquery.SavedQueryAssetRecord, uiState string, canManage bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Saved Queries</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, "saved-queries", retPath))
	sb.WriteString(`<main><h1>Saved Queries and Query Assets</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(noticeCode))
	sb.WriteString(renderInvestigateStateBanner(uiState, "inv-http-"+caller.PrincipalID))
	if len(assets) > 0 {
		sb.WriteString(`<table><thead><tr><th>Asset ID</th><th>Name</th><th>Version</th><th>Sharing</th><th>State</th><th>Compatibility</th></tr></thead><tbody>`)
		for _, a := range assets {
			sb.WriteString(`<tr><td><a href="/investigate/saved-queries/` + html.EscapeString(a.AssetID) + `">` + html.EscapeString(a.AssetID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(a.Name) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(a.QueryVersion) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(a.SharingScope)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(a.LifecycleState)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(a.ValidationState)) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canManage {
		sb.WriteString(`<form method="POST" action="/investigate/saved-queries/create" data-form="query-create">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input name="name" placeholder="Query name"` + dis + `><input name="query_text" placeholder="Query text"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Create Saved Query</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSavedQueryDetailHTML(caller InvestigateCallerScope, rec *savedquery.SavedQueryAssetRecord, versions []*savedquery.SavedQueryAssetRecord, runs []savedquery.ExecutionRunLink, uiState string, canManage, canExec bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	revStr := strconv.FormatUint(rec.Revision, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Query ` + html.EscapeString(rec.AssetID) + `</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, rec.AssetID, retPath))
	sb.WriteString(`<main><h1>` + html.EscapeString(rec.Name) + `</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(noticeCode))
	sb.WriteString(renderInvestigateStateBanner(uiState, "inv-http-"+caller.PrincipalID))
	sb.WriteString(`<dl data-object-id="` + html.EscapeString(rec.AssetID) + `" data-rev="` + revStr + `">`)
	sb.WriteString(`<dt>Version</dt><dd>` + html.EscapeString(rec.QueryVersion) + `</dd>`)
	sb.WriteString(`<dt>Sharing</dt><dd>` + html.EscapeString(string(rec.SharingScope)) + `</dd>`)
	sb.WriteString(`<dt>Lifecycle</dt><dd>` + html.EscapeString(string(rec.LifecycleState)) + `</dd>`)
	sb.WriteString(`<dt>Compatibility</dt><dd>` + html.EscapeString(string(rec.ValidationState)) + `</dd>`)
	sb.WriteString(`<dt>Versions Count</dt><dd>` + strconv.Itoa(len(versions)) + `</dd>`)
	sb.WriteString(`<dt>Executions Count</dt><dd>` + strconv.Itoa(len(runs)) + `</dd></dl>`)
	if canManage {
		sb.WriteString(`<form method="POST" action="/investigate/saved-queries/validate" data-form="query-validate">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input type="hidden" name="asset_id" value="` + html.EscapeString(rec.AssetID) + `">`)
		sb.WriteString(`<button type="submit"` + dis + `>Validate Compatibility</button></form>`)
	}
	if canExec {
		sb.WriteString(`<form method="POST" action="/investigate/saved-queries/execute" data-form="query-execute">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input type="hidden" name="asset_id" value="` + html.EscapeString(rec.AssetID) + `">`)
		sb.WriteString(`<input name="time_start" placeholder="RFC3339 start"` + dis + `><input name="time_end" placeholder="RFC3339 end"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Execute via Event Search</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCasesQueueHTML(caller InvestigateCallerScope, cases []casequeue.CaseRecord, views []casequeue.SavedViewRecord, selectedID, scrollPos, retToken, uiState string, canCreate bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Case Queue</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, "cases", retPath))
	sb.WriteString(`<main data-scroll="` + html.EscapeString(scrollPos) + `" data-return-token="` + html.EscapeString(retToken) + `"><h1>Case Queue</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(noticeCode))
	sb.WriteString(renderInvestigateStateBanner(uiState, "inv-http-"+caller.PrincipalID))
	if len(views) > 0 {
		sb.WriteString(`<section aria-label="Saved views"><ul>`)
		for _, v := range views {
			sb.WriteString(`<li>` + html.EscapeString(v.Name) + ` (` + html.EscapeString(v.ViewID) + `)</li>`)
		}
		sb.WriteString(`</ul></section>`)
	}
	if len(cases) > 0 {
		sb.WriteString(`<table><thead><tr><th>Case ID</th><th>Title</th><th>State</th><th>Owner</th><th>Rev</th></tr></thead><tbody>`)
		for _, c := range cases {
			rowAttr := ""
			if selectedID != "" && c.CaseID == selectedID {
				rowAttr = ` id="selected-case" tabindex="-1" data-selected="true"`
			}
			sb.WriteString(`<tr` + rowAttr + `><td><a href="/investigate/cases/` + html.EscapeString(c.CaseID) + `">` + html.EscapeString(c.CaseID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(c.Title) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(c.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(c.OwnerRef) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(c.Revision, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canCreate {
		sb.WriteString(`<form method="POST" action="/investigate/cases/create" data-form="case-create">`)
		sb.WriteString(renderInvestigateFormHiddenContext(csrfTok, retPath, "", ""))
		sb.WriteString(`<input name="title" placeholder="Case title"` + dis + `><input name="objective" placeholder="Objective"` + dis + `>`)
		sb.WriteString(`<input name="scope" placeholder="Scope"` + dis + `><input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Create Case</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

type caseWorkspaceRenderData struct {
	Case          casequeue.CaseRecord
	Tab           string
	Hypotheses    []casequeue.HypothesisRecord
	Comparison    *casequeue.HypothesisComparison
	Entities      []casequeue.EntityRefRecord
	CanEntityRead bool
	ObjectLinks   []casequeue.ObjectLinkRecord
	Artifacts     []casequeue.ArtifactRecord
	Evidence      []casequeue.EvidenceRecord
	Findings      []casequeue.FindingRecord
	UIState       string
	CanManage     bool
	CanHyp        bool
	CanArt        bool
	CanEv         bool
	CanFind       bool
	CSRFTok       string
	RetPath       string
	NoticeCode    string
}

func renderCaseWorkspaceHTML(caller InvestigateCallerScope, d caseWorkspaceRenderData) string {
	dis := ""
	if d.UIState == "offline" {
		dis = " disabled"
	}
	revStr := strconv.FormatUint(d.Case.Revision, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Case ` + html.EscapeString(d.Case.CaseID) + `</title></head><body>`)
	sb.WriteString(renderInvestigateContextBar(caller, d.Case.CaseID, d.RetPath))
	sb.WriteString(`<main data-case-id="` + html.EscapeString(d.Case.CaseID) + `" data-rev="` + revStr + `" data-tab="` + html.EscapeString(d.Tab) + `">`)
	sb.WriteString(`<h1>` + html.EscapeString(d.Case.Title) + `</h1>`)
	sb.WriteString(renderInvestigateNoticeBanner(d.NoticeCode))
	sb.WriteString(renderInvestigateStateBanner(d.UIState, "inv-http-"+caller.PrincipalID))
	sb.WriteString(`<nav aria-label="Case workspace tabs">`)
	for _, tab := range []string{"overview", "hypotheses", "entities", "artifacts", "evidence", "review", "findings", "timeline"} {
		sb.WriteString(`<a href="/investigate/cases/` + html.EscapeString(d.Case.CaseID) + `?tab=` + tab + `">` + tab + `</a> `)
	}
	sb.WriteString(`</nav>`)

	switch d.Tab {
	case "hypotheses":
		sb.WriteString(`<section data-panel="hypotheses"><h2>Hypotheses</h2><ul>`)
		for _, h := range d.Hypotheses {
			sb.WriteString(`<li>` + html.EscapeString(h.HypothesisID) + `: ` + html.EscapeString(h.Statement) + ` [` + html.EscapeString(string(h.State)) + `]</li>`)
		}
		sb.WriteString(`</ul>`)
		if d.Comparison != nil {
			sb.WriteString(`<section data-panel="hypothesis-comparison" data-comparison-id="` + html.EscapeString(d.Comparison.ComparisonID) + `"><h3>Side-by-Side Comparison</h3>`)
			sb.WriteString(`<p>Compared: ` + strconv.Itoa(len(d.Comparison.Hypotheses)) + `, Tensions: ` + strconv.Itoa(len(d.Comparison.UnresolvedTensions)) + `, Deltas: ` + strconv.Itoa(len(d.Comparison.ConfidenceDeltas)) + `</p></section>`)
		}
		if d.CanHyp {
			sb.WriteString(`<form method="POST" action="/investigate/cases/hypotheses/propose" data-form="hypothesis-propose">`)
			sb.WriteString(renderInvestigateFormHiddenContext(d.CSRFTok, d.RetPath, "hypotheses", d.Case.CaseID))
			sb.WriteString(`<input type="hidden" name="case_id" value="` + html.EscapeString(d.Case.CaseID) + `">`)
			sb.WriteString(`<input name="statement" placeholder="Hypothesis statement"` + dis + `>`)
			sb.WriteString(`<input name="confirmation_criteria" placeholder="Confirmation criteria"` + dis + `>`)
			sb.WriteString(`<input name="refutation_criteria" placeholder="Refutation criteria"` + dis + `>`)
			sb.WriteString(`<button type="submit"` + dis + `>Propose Hypothesis</button></form>`)
		}
		sb.WriteString(`</section>`)
	case "entities":
		sb.WriteString(`<section data-panel="entities"><h2>Entities &amp; Relationships</h2>`)
		if !d.CanEntityRead {
			sb.WriteString(`<section data-ui-state="permission-denied" role="alert">Entity metadata restricted (requires perm.shared-capabilities.entity.read).</section>`)
		} else {
			sb.WriteString(`<ul>`)
			for _, e := range d.Entities {
				masked := maskSensitiveEntityValue(e.EntityType, e.Value)
				sb.WriteString(`<li>` + html.EscapeString(e.EntityID) + ` (` + html.EscapeString(e.EntityType) + `): ` + html.EscapeString(masked) + `</li>`)
			}
			sb.WriteString(`</ul>`)
		}
		sb.WriteString(`<p>Links: ` + strconv.Itoa(len(d.ObjectLinks)) + `</p></section>`)
	case "artifacts":
		sb.WriteString(`<section data-panel="artifacts"><h2>Artifacts</h2><ul>`)
		for _, a := range d.Artifacts {
			sb.WriteString(`<li>` + html.EscapeString(a.ArtifactID) + ` [` + html.EscapeString(a.ArtifactType) + ` / ` + html.EscapeString(string(a.State)) + `]</li>`)
		}
		sb.WriteString(`</ul></section>`)
	case "evidence", "review":
		sb.WriteString(`<section data-panel="` + html.EscapeString(d.Tab) + `"><h2>Evidence &amp; Qualification</h2><ul>`)
		for _, ev := range d.Evidence {
			sb.WriteString(`<li>` + html.EscapeString(ev.EvidenceID) + ` [` + html.EscapeString(string(ev.State)) + ` / ` + html.EscapeString(string(ev.QualificationState)) + `]</li>`)
		}
		sb.WriteString(`</ul></section>`)
	case "findings":
		sb.WriteString(`<section data-panel="findings"><h2>Findings</h2><ul>`)
		for _, f := range d.Findings {
			sb.WriteString(`<li>` + html.EscapeString(f.FindingID) + `: ` + html.EscapeString(f.Title) + ` [` + html.EscapeString(string(f.State)) + `]</li>`)
		}
		sb.WriteString(`</ul></section>`)
	case "timeline":
		sb.WriteString(`<section data-panel="timeline"><h2>Timeline</h2><a href="/investigate/timeline?case_id=` + html.EscapeString(d.Case.CaseID) + `">Open Interactive Timeline</a></section>`)
	default:
		sb.WriteString(`<section data-panel="overview"><dl>`)
		sb.WriteString(`<dt>State</dt><dd>` + html.EscapeString(string(d.Case.State)) + `</dd>`)
		sb.WriteString(`<dt>Objective</dt><dd>` + html.EscapeString(d.Case.Objective) + `</dd>`)
		sb.WriteString(`<dt>Scope</dt><dd>` + html.EscapeString(d.Case.Scope) + `</dd>`)
		sb.WriteString(`<dt>Owner</dt><dd>` + html.EscapeString(d.Case.OwnerRef) + `</dd></dl>`)
		if d.CanManage {
			sb.WriteString(`<form method="POST" action="/investigate/cases/transition" data-form="case-transition">`)
			sb.WriteString(renderInvestigateFormHiddenContext(d.CSRFTok, d.RetPath, "overview", d.Case.CaseID))
			sb.WriteString(`<input type="hidden" name="case_id" value="` + html.EscapeString(d.Case.CaseID) + `">`)
			sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `"><input name="target_state" value="active"` + dis + `><input name="rationale" placeholder="Rationale"` + dis + `>`)
			sb.WriteString(`<button type="submit"` + dis + `>Transition Case</button></form>`)
		}
		sb.WriteString(`</section>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}
