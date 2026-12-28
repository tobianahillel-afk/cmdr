package platformsettings

import (
	"html"
	"net/http"
	"strconv"
	"strings"
)

func renderSettingsContextBar(auth AuthContext, activeLabel, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<header role="region" aria-label="Context bar">`)
	sb.WriteString(`<span data-context="product">Platform Settings</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(auth.TenantID) + `</span> `)
	if auth.EnvironmentID != "" {
		sb.WriteString(`<span data-context="environment">` + html.EscapeString(auth.EnvironmentID) + `</span> `)
	}
	if activeLabel != "" {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(activeLabel) + `</span> `)
	}
	if retPath != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(retPath) + `">Return</a> `)
	}
	sb.WriteString(`<nav aria-label="Platform Settings navigation">`)
	sb.WriteString(`<a href="/settings/context">Context Preservation</a> `)
	sb.WriteString(`<a href="/settings/secrets">Secrets &amp; Connections</a> `)
	sb.WriteString(`<a href="/settings/dependencies">Dependencies &amp; Health</a>`)
	sb.WriteString(`</nav></header>`)
	return sb.String()
}

func renderSettingsStateBanner(uiState, corrID string) string {
	switch uiState {
	case "loading":
		return `<section data-ui-state="loading" aria-busy="true" role="status">Loading Platform Settings projection...</section>`
	case "empty":
		return `<section data-ui-state="empty" role="status">No Settings records in current authorized scope.</section>`
	case "partial":
		return `<section data-ui-state="partial" role="status">Partial Settings view: some metadata or downstream checks degraded.</section>`
	case "stale":
		return `<section data-ui-state="stale" role="status">Stale Settings projection: freshness window exceeded or rotation pending external confirmation.</section>`
	case "partial-stale":
		return `<section data-ui-state="partial-stale" role="status">Partial and stale Settings projection: degraded health and stale freshness coexist.</section>`
	case "error":
		return `<section data-ui-state="error" role="alert">Settings surface error (correlation_id=` + html.EscapeString(corrID) + `)</section>`
	case "offline":
		return `<section data-ui-state="offline" role="status">Offline read-only mode: Settings administrative mutations disabled.</section>`
	default:
		return ""
	}
}

var settingsNoticeMessages = map[string]string{
	"context-projected":             "Cross-product context projection evaluated and recorded.",
	"return-evaluated":              "Cross-product return transition evaluated.",
	"secret-registered":             "Secret reference registered (reference-only; zero raw secret stored).",
	"secret-validated":              "Secret reference validated against current scope.",
	"secret-transitioned":           "Secret reference lifecycle state updated.",
	"secret-handoff-prepared":       "External secret operation handoff prepared.",
	"secret-outcome-recorded":       "Observed external secret operation outcome recorded.",
	"dependency-upserted":           "Dependency projection saved.",
	"dependency-health-reported":    "Authoritative dependency health report recorded.",
	"dependency-consumers-updated":  "Dependency allowed consumers updated.",
	"dependency-revocation-updated": "Dependency revocation status updated.",
}

func renderSettingsNoticeBanner(noticeCode string) string {
	msg, ok := settingsNoticeMessages[noticeCode]
	if !ok {
		return ""
	}
	return `<section data-ui-notice="` + html.EscapeString(noticeCode) + `" role="status">` + html.EscapeString(msg) + `</section>`
}

func renderSettingsFormHiddenContext(csrfTok, retPath, kind string) string {
	var sb strings.Builder
	sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
	sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
	if retPath != "" {
		sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
	}
	if kind != "" {
		sb.WriteString(`<input type="hidden" name="_kind" value="` + html.EscapeString(kind) + `">`)
	}
	return sb.String()
}

func settingsErrorMessageForCode(status int, code string) string {
	switch status {
	case http.StatusConflict:
		if code == ErrOfflineMutationForbidden.Error() {
			return "Offline read-only mode: administrative mutations are blocked until reconnected."
		}
		if code == ErrExternalOwnerUnassigned.Error() {
			return "External technical owner unassigned: assign an external technical owner before requesting handoff."
		}
		return "Conflict or duplicate submission: version changed or record already exists; reload the latest version before retrying."
	case http.StatusForbidden:
		if code == "csrf-invalid" || code == "csrf-mismatch" || code == "cross-origin-forbidden" {
			return "Request rejected by same-origin or CSRF protection; reload the page and retry."
		}
		return "Permission denied for this Platform Settings operation."
	case http.StatusNotFound:
		return "Requested Settings resource was not found in your authorized scope."
	case http.StatusBadRequest:
		if code == ErrRawSecretRejected.Error() {
			return "Rejected: raw secret values are never accepted; provide only an opaque reference locator."
		}
		return "Invalid Settings form input: check required fields and retry."
	default:
		return "Platform Settings service temporarily unavailable."
	}
}

func renderSettingsPostErrorHTML(auth AuthContext, status int, code, backURL, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Platform Settings — Action Error</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, "error", retPath))
	sb.WriteString(`<main><h1>Platform Settings</h1>`)
	sb.WriteString(`<section data-ui-state="error" data-error-code="` + html.EscapeString(code) + `" role="alert">` + html.EscapeString(settingsErrorMessageForCode(status, code)) + `</section>`)
	sb.WriteString(`<p><a data-action="back-to-surface" href="` + html.EscapeString(backURL) + `">Back to Platform Settings</a></p></main></body></html>`)
	return sb.String()
}

func renderSettingsDeniedHTML(auth AuthContext, title, message string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Platform Settings — ` + html.EscapeString(title) + `</title></head><body>` +
		renderSettingsContextBar(auth, "", "") +
		`<main><section data-ui-state="permission-denied" role="alert">` + html.EscapeString(message) + `</section></main></body></html>`
}

func renderSettingsContextPageHTML(auth AuthContext, records []ContextAuditRecord, uiState, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" || auth.Offline {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Platform Settings — Context Preservation</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, "context", retPath))
	sb.WriteString(`<main><h1>Cross-Product Context Preservation (CAP-SET-004)</h1>`)
	sb.WriteString(renderSettingsNoticeBanner(noticeCode))
	sb.WriteString(renderSettingsStateBanner(uiState, "set-ctx-"+auth.PrincipalID))
	if len(records) > 0 {
		sb.WriteString(`<table><thead><tr><th>Operation</th><th>Source</th><th>Destination</th><th>State</th><th>Scrubbed</th></tr></thead><tbody>`)
		for _, rec := range records {
			sb.WriteString(`<tr><td>` + html.EscapeString(rec.Operation) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(rec.SourceProduct) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(rec.DestProduct) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(rec.State) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatBool(rec.Scrubbed) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	sb.WriteString(`<form method="POST" action="/settings/context/project" data-form="context-project">`)
	sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, ""))
	sb.WriteString(`<input name="source_product" value="Platform Settings"` + dis + `>`)
	sb.WriteString(`<input name="destination_product" value="Platform Settings"` + dis + `>`)
	sb.WriteString(`<input name="return_origin" value="/settings/context"` + dis + `>`)
	sb.WriteString(`<button type="submit"` + dis + `>Project Context</button></form>`)
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSettingsSecretsListHTML(auth AuthContext, refs []*SecretReferenceProjection, uiState, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" || auth.Offline {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Platform Settings — Secrets &amp; Connections (SET-SEC-001)</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, "secrets", retPath))
	sb.WriteString(`<main><h1>Secrets &amp; Connections (CAP-SET-009 / SET-SEC-001)</h1>`)
	sb.WriteString(`<p data-invariant="zero-readback">Reference-only administration: raw secret material is never stored, displayed, or returned (masked=***).</p>`)
	sb.WriteString(renderSettingsNoticeBanner(noticeCode))
	sb.WriteString(renderSettingsStateBanner(uiState, "set-sec-"+auth.PrincipalID))
	if len(refs) > 0 {
		sb.WriteString(`<table><thead><tr><th>Ref ID</th><th>Purpose</th><th>Type</th><th>Value</th><th>Ref State</th><th>External Rotation</th><th>External Revocation</th><th>Version</th></tr></thead><tbody>`)
		for _, p := range refs {
			if p == nil || p.Reference == nil {
				continue
			}
			r := p.Reference
			sb.WriteString(`<tr><td><a href="/settings/secrets/` + html.EscapeString(r.RefID) + `">` + html.EscapeString(r.RefID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(r.Purpose) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(r.SecretType) + `</td>`)
			sb.WriteString(`<td data-masked="true">` + html.EscapeString(MaskedSecretMarker) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(p.EffectiveState)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(r.ExternalRotationStatus)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(r.ExternalRevocationStatus)) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(r.Version, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if auth.CanManageSecretReference() {
		sb.WriteString(`<form method="POST" action="/settings/secrets/register" data-form="secret-register">`)
		sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, ""))
		sb.WriteString(`<input name="ref_id" placeholder="Secret ref ID"` + dis + `>`)
		sb.WriteString(`<input name="secret_type" placeholder="Secret type"` + dis + `>`)
		sb.WriteString(`<input name="opaque_locator" placeholder="Opaque locator"` + dis + `>`)
		sb.WriteString(`<input name="purpose" placeholder="Purpose"` + dis + `>`)
		sb.WriteString(`<input name="reason" placeholder="Reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Register Secret Reference</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSettingsSecretDetailHTML(auth AuthContext, proj *SecretReferenceProjection, handoffs []*ExternalOperationHandoff, audit []AdministrativeAuditEvent, uiState, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" || auth.Offline {
		dis = " disabled"
	}
	r := proj.Reference
	verStr := strconv.FormatUint(r.Version, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Platform Settings — Secret ` + html.EscapeString(r.RefID) + `</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, r.RefID, retPath))
	sb.WriteString(`<main data-ref-id="` + html.EscapeString(r.RefID) + `" data-version="` + verStr + `"><h1>Secret Reference ` + html.EscapeString(r.RefID) + `</h1>`)
	sb.WriteString(renderSettingsNoticeBanner(noticeCode))
	sb.WriteString(renderSettingsStateBanner(uiState, proj.CorrelationID))
	sb.WriteString(`<dl>`)
	sb.WriteString(`<dt>Owner</dt><dd>` + html.EscapeString(proj.Owner) + `</dd>`)
	sb.WriteString(`<dt>Purpose</dt><dd>` + html.EscapeString(r.Purpose) + `</dd>`)
	sb.WriteString(`<dt>Masked Value</dt><dd data-masked="true">` + html.EscapeString(MaskedSecretMarker) + `</dd>`)
	sb.WriteString(`<dt>Reference State</dt><dd>` + html.EscapeString(string(proj.EffectiveState)) + `</dd>`)
	sb.WriteString(`<dt>External Rotation Outcome</dt><dd>` + html.EscapeString(string(r.ExternalRotationStatus)) + `</dd>`)
	sb.WriteString(`<dt>External Revocation Outcome</dt><dd>` + html.EscapeString(string(r.ExternalRevocationStatus)) + `</dd>`)
	sb.WriteString(`<dt>Version</dt><dd>` + verStr + `</dd></dl>`)
	sb.WriteString(`<section data-section="handoffs"><h2>External Operation Handoffs (` + strconv.Itoa(len(handoffs)) + `)</h2><ul>`)
	for _, h := range handoffs {
		sb.WriteString(`<li>` + html.EscapeString(h.HandoffID) + `: ` + html.EscapeString(h.Operation) + ` [` + html.EscapeString(h.Status) + `]</li>`)
	}
	sb.WriteString(`</ul></section>`)
	sb.WriteString(`<section data-section="audit"><h2>SET-AUD-001 Audit Trail (` + strconv.Itoa(len(audit)) + `)</h2><ul>`)
	for _, ev := range audit {
		sb.WriteString(`<li>` + html.EscapeString(ev.Action) + ` (` + html.EscapeString(ev.Outcome) + `) by ` + html.EscapeString(ev.ActorPrincipalID) + `</li>`)
	}
	sb.WriteString(`</ul></section>`)
	sb.WriteString(`<form method="POST" action="/settings/secrets/validate" data-form="secret-validate">`)
	sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, ""))
	sb.WriteString(`<input type="hidden" name="ref_id" value="` + html.EscapeString(r.RefID) + `">`)
	sb.WriteString(`<button type="submit"` + dis + `>Validate Reference</button></form>`)
	if auth.CanManageSecretReference() {
		sb.WriteString(`<form method="POST" action="/settings/secrets/transition" data-form="secret-transition">`)
		sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, ""))
		sb.WriteString(`<input type="hidden" name="ref_id" value="` + html.EscapeString(r.RefID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_version" value="` + verStr + `">`)
		sb.WriteString(`<input name="target_state" value="active"` + dis + `>`)
		sb.WriteString(`<input name="reason" placeholder="Transition reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Transition Reference</button></form>`)
		sb.WriteString(`<form method="POST" action="/settings/secrets/handoff" data-form="secret-handoff">`)
		sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, ""))
		sb.WriteString(`<input type="hidden" name="ref_id" value="` + html.EscapeString(r.RefID) + `">`)
		sb.WriteString(`<input name="operation" value="rotate-underlying-secret"` + dis + `>`)
		sb.WriteString(`<input name="target_technical_owner" placeholder="External technical owner"` + dis + `>`)
		sb.WriteString(`<input name="reason" placeholder="Handoff reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Prepare External Handoff</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSettingsDependenciesListHTML(auth AuthContext, deps []*DependencyProjection, uiState, csrfTok, retPath, kindFilter, noticeCode string) string {
	dis := ""
	if uiState == "offline" || auth.Offline {
		dis = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Platform Settings — Dependencies &amp; Health</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, "dependencies", retPath))
	sb.WriteString(`<main><h1>Provider, Runtime &amp; Integration Dependencies (CAP-STD-015)</h1>`)
	sb.WriteString(renderSettingsNoticeBanner(noticeCode))
	sb.WriteString(renderSettingsStateBanner(uiState, "set-dep-"+auth.PrincipalID))
	if len(deps) > 0 {
		sb.WriteString(`<table><thead><tr><th>Ref ID</th><th>Kind</th><th>Display Name</th><th>Health</th><th>Revoked</th><th>Version</th></tr></thead><tbody>`)
		for _, d := range deps {
			sb.WriteString(`<tr><td><a href="/settings/dependencies/` + html.EscapeString(d.RefID) + `">` + html.EscapeString(d.RefID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(d.Kind)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(d.DisplayName) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(d.HealthState)) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatBool(d.Revoked) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(d.Version, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if auth.CanManageAnyDependency() {
		sb.WriteString(`<form method="POST" action="/settings/dependencies/upsert" data-form="dependency-upsert">`)
		sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, kindFilter))
		sb.WriteString(`<input name="ref_id" placeholder="Dependency ref ID"` + dis + `>`)
		sb.WriteString(`<input name="kind" value="provider"` + dis + `>`)
		sb.WriteString(`<input name="display_name" placeholder="Display name"` + dis + `>`)
		sb.WriteString(`<input name="health_state" value="available"` + dis + `>`)
		sb.WriteString(`<input name="authoritative_source" placeholder="Authoritative source"` + dis + `>`)
		sb.WriteString(`<input name="evidence_ref" placeholder="Evidence ref"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Upsert Dependency</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderSettingsDependencyDetailHTML(auth AuthContext, dep *DependencyProjection, uiState, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" || auth.Offline {
		dis = " disabled"
	}
	verStr := strconv.FormatUint(dep.Version, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Platform Settings — Dependency ` + html.EscapeString(dep.RefID) + `</title></head><body>`)
	sb.WriteString(renderSettingsContextBar(auth, dep.RefID, retPath))
	sb.WriteString(`<main data-ref-id="` + html.EscapeString(dep.RefID) + `" data-version="` + verStr + `"><h1>` + html.EscapeString(dep.DisplayName) + `</h1>`)
	sb.WriteString(renderSettingsNoticeBanner(noticeCode))
	sb.WriteString(renderSettingsStateBanner(uiState, "set-dep-"+dep.RefID))
	sb.WriteString(`<dl>`)
	sb.WriteString(`<dt>Ref ID</dt><dd>` + html.EscapeString(dep.RefID) + `</dd>`)
	sb.WriteString(`<dt>Kind</dt><dd>` + html.EscapeString(string(dep.Kind)) + `</dd>`)
	sb.WriteString(`<dt>Health State</dt><dd>` + html.EscapeString(string(dep.HealthState)) + `</dd>`)
	sb.WriteString(`<dt>Message</dt><dd>` + html.EscapeString(dep.Message) + `</dd>`)
	sb.WriteString(`<dt>Revoked</dt><dd>` + strconv.FormatBool(dep.Revoked) + `</dd>`)
	sb.WriteString(`<dt>Source</dt><dd>` + html.EscapeString(dep.AuthoritativeSource) + `</dd>`)
	sb.WriteString(`<dt>Version</dt><dd>` + verStr + `</dd></dl>`)
	if auth.CanManageDependencyKind(dep.Kind) {
		sb.WriteString(`<form method="POST" action="/settings/dependencies/revoke" data-form="dependency-revoke">`)
		sb.WriteString(renderSettingsFormHiddenContext(csrfTok, retPath, string(dep.Kind)))
		sb.WriteString(`<input type="hidden" name="ref_id" value="` + html.EscapeString(dep.RefID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_version" value="` + verStr + `">`)
		sb.WriteString(`<input name="revoked" value="true"` + dis + `>`)
		sb.WriteString(`<input name="reason" placeholder="Revocation reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Update Revocation</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}
