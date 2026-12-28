package workqueue

import (
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
)

var commandNoticeMessages = map[string]string{
	"alert-ingested":        "Alert or signal ingested.",
	"incident-created":      "Incident created and persisted.",
	"incident-transitioned": "Incident lifecycle state updated.",
	"incident-updated":      "Incident linked or updated.",
	"task-created":          "Task created and persisted.",
	"task-transitioned":     "Task lifecycle state updated.",
	"task-closed":           "Task closed with terminal outcome.",
	"task-updated":          "Task relationship updated.",
	"assignment-updated":    "Assignment updated.",
	"ownership-updated":     "Ownership updated.",
	"priority-updated":      "Priority or severity assessment updated.",
	"sla-updated":           "SLA state updated.",
	"freshness-updated":     "Source freshness acknowledged or updated.",
	"bulk-updated":          "Bulk operation processed.",
	"escalation-updated":    "Escalation updated.",
	"view-updated":          "Saved Command view updated.",
}

func renderCommandNoticeBanner(noticeCode string) string {
	msg, ok := commandNoticeMessages[noticeCode]
	if !ok {
		return ""
	}
	return `<section data-ui-notice="` + html.EscapeString(noticeCode) + `" role="status">` + html.EscapeString(msg) + `</section>`
}

func renderCommandFormHiddenContext(csrfTok, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
	sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
	if retPath != "" {
		sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
	}
	return sb.String()
}

func commandErrorMessageForCode(status int, code string) string {
	switch status {
	case http.StatusConflict:
		return "Conflict or duplicate submission: Command item revision has changed; reload the latest state before retrying."
	case http.StatusForbidden:
		if code == "csrf-invalid" || code == "cross-origin-forbidden" {
			return "Request rejected by same-origin or CSRF protection; reload the page and retry."
		}
		return "Permission denied for this Command operation."
	case http.StatusNotFound:
		return "Requested Command item is unavailable in your authorized scope."
	case http.StatusUnprocessableEntity:
		return "Command domain invariant or freshness guard prevented this transition."
	case http.StatusBadRequest:
		return "Invalid Command form input: verify required fields and retry."
	default:
		return "Command service temporarily unavailable."
	}
}

func renderCommandPostErrorHTML(caller CommandCallerContext, status int, code, backURL, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Action Error</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, "error", retPath))
	sb.WriteString(`<main><h1>Command Workspace</h1>`)
	sb.WriteString(`<section data-ui-state="error" data-error-code="` + html.EscapeString(code) + `" role="alert">` + html.EscapeString(commandErrorMessageForCode(status, code)) + `</section>`)
	sb.WriteString(`<p><a data-action="back-to-surface" href="` + html.EscapeString(backURL) + `">Back to Command Workspace</a></p></main></body></html>`)
	return sb.String()
}

func renderCommandContextBar(caller CommandCallerContext, activeLabel, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<header role="region" aria-label="Context bar">`)
	sb.WriteString(`<span data-context="product">Command</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(caller.TenantRef) + `</span> `)
	sb.WriteString(`<span data-context="environment">` + html.EscapeString(caller.EnvironmentRef) + `</span> `)
	if activeLabel != "" {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(activeLabel) + `</span> `)
	}
	if retPath != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(retPath) + `">Return</a> `)
	}
	sb.WriteString(`<nav aria-label="Command navigation">`)
	sb.WriteString(`<a href="/command/work-queue">Work Queue</a> `)
	sb.WriteString(`<a href="/command/incidents">Incidents</a> `)
	sb.WriteString(`<a href="/command/tasks">Tasks</a> `)
	sb.WriteString(`<a href="/command/bulk">Bulk Operations</a> `)
	sb.WriteString(`<a href="/command/escalations">Escalations</a>`)
	sb.WriteString(`</nav></header>`)
	return sb.String()
}

func renderCommandStateBanner(uiState, corrID string) string {
	switch uiState {
	case "loading":
		return `<section data-ui-state="loading" aria-busy="true" role="status">Loading Command workspace...</section>`
	case "empty":
		return `<section data-ui-state="empty" role="status">No authorized items in current Command scope.</section>`
	case "partial":
		return `<section data-ui-state="partial" role="status">Partial view: some items or source factors omitted by authorization.</section>`
	case "stale":
		return `<section data-ui-state="stale" role="status">Stale source freshness detected: acknowledge staleness or refresh before mutating.</section>`
	case "partial-stale":
		return `<section data-ui-state="partial-stale" role="status">Partial and stale Command projection: restricted items omitted and source freshness degraded.</section>`
	case "error":
		return `<section data-ui-state="error" role="alert">Command surface error (correlation_id=` + html.EscapeString(corrID) + `)</section>`
	case "offline":
		return `<section data-ui-state="offline" role="status">Offline read-only mode: Command mutations disabled.</section>`
	default:
		return ""
	}
}

func renderCommandPermissionDeniedHTML(caller CommandCallerContext, surface string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Permission Denied</title></head><body>` +
		renderCommandContextBar(caller, "", "") +
		`<main><h1>` + html.EscapeString(surface) + `</h1><section data-ui-state="permission-denied" role="alert">Permission denied for ` + html.EscapeString(surface) + `.</section></main></body></html>`
}

func renderCommandIncidentsListHTML(caller CommandCallerContext, incs []CommandIncidentRecord, uiState string, canManage bool, csrfTok, retPath, noticeCode string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Incidents</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, "incidents", retPath))
	sb.WriteString(`<main><h1>Command Incidents</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	if len(incs) > 0 {
		sb.WriteString(`<table><thead><tr><th>Incident ID</th><th>Title</th><th>State</th><th>Owner</th><th>Labels</th><th>Rev</th></tr></thead><tbody>`)
		for _, inc := range incs {
			sb.WriteString(`<tr><td><a href="/command/incidents/` + html.EscapeString(inc.IncidentID) + `">` + html.EscapeString(inc.IncidentID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(inc.Title) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(inc.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(inc.OwnerRef) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(strings.Join(inc.Labels, ", ")) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(inc.Revision, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canManage {
		dis := ""
		if uiState == "offline" {
			dis = " disabled"
		}
		sb.WriteString(`<form method="POST" action="/command/incidents/create" data-form="incident-create">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input name="title" placeholder="Incident title"` + dis + `>`)
		sb.WriteString(`<input name="priority" placeholder="Priority"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Create Incident</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCommandIncidentDetailInteractiveHTML(caller CommandCallerContext, inc CommandIncidentRecord, uiState string, canManage, canCoord bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	revStr := strconv.FormatUint(inc.Revision, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Incident ` + html.EscapeString(inc.IncidentID) + `</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, inc.IncidentID, retPath))
	sb.WriteString(`<main><h1>` + html.EscapeString(inc.Title) + `</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	sb.WriteString(`<dl data-object-id="` + html.EscapeString(inc.IncidentID) + `" data-rev="` + revStr + `">`)
	sb.WriteString(`<dt>State</dt><dd>` + html.EscapeString(string(inc.State)) + `</dd>`)
	sb.WriteString(`<dt>Owner</dt><dd>` + html.EscapeString(inc.OwnerRef) + `</dd>`)
	sb.WriteString(`<dt>Labels</dt><dd>` + html.EscapeString(strings.Join(inc.Labels, ", ")) + `</dd>`)
	sb.WriteString(`</dl>`)
	if canManage {
		sb.WriteString(`<form method="POST" action="/command/incidents/transition" data-form="incident-transition">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="incident_id" value="` + html.EscapeString(inc.IncidentID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="target_state" value="triaged"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Transition State</button></form>`)

		sb.WriteString(`<form method="POST" action="/command/assignment/assign" data-form="incident-assign">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="kind" value="Incident">`)
		sb.WriteString(`<input type="hidden" name="target_id" value="` + html.EscapeString(inc.IncidentID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="new_owner" placeholder="Owner"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Assign</button></form>`)
	}
	if canCoord {
		sb.WriteString(`<form method="POST" action="/command/priority/update" data-form="incident-priority">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="kind" value="Incident">`)
		sb.WriteString(`<input type="hidden" name="object_id" value="` + html.EscapeString(inc.IncidentID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="priority" placeholder="Priority"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Update Priority</button></form>`)

		sb.WriteString(`<form method="POST" action="/command/freshness/acknowledge" data-form="incident-ack-staleness">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="kind" value="Incident">`)
		sb.WriteString(`<input type="hidden" name="id" value="` + html.EscapeString(inc.IncidentID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Acknowledge Staleness</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCommandTasksListHTML(caller CommandCallerContext, tasks []CommandTaskRecord, uiState string, canManage bool, csrfTok, retPath, noticeCode string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Tasks</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, "tasks", retPath))
	sb.WriteString(`<main><h1>Command Tasks</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	if len(tasks) > 0 {
		sb.WriteString(`<table><thead><tr><th>Task ID</th><th>Title</th><th>State</th><th>Owner</th><th>Labels</th><th>Rev</th></tr></thead><tbody>`)
		for _, t := range tasks {
			sb.WriteString(`<tr><td><a href="/command/tasks/` + html.EscapeString(t.TaskID) + `">` + html.EscapeString(t.TaskID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(t.Title) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(t.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(t.OwnerRef) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(strings.Join(t.Labels, ", ")) + `</td>`)
			sb.WriteString(`<td>` + strconv.FormatUint(t.Revision, 10) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canManage {
		dis := ""
		if uiState == "offline" {
			dis = " disabled"
		}
		sb.WriteString(`<form method="POST" action="/command/tasks/create" data-form="task-create">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input name="title" placeholder="Task title"` + dis + `>`)
		sb.WriteString(`<input name="expected_result" placeholder="Expected result"` + dis + `>`)
		sb.WriteString(`<input name="source_kind" value="standalone"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Create Task</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCommandTaskDetailInteractiveHTML(caller CommandCallerContext, t CommandTaskRecord, uiState string, canManage, canCoord bool, csrfTok, retPath, noticeCode string) string {
	dis := ""
	if uiState == "offline" {
		dis = " disabled"
	}
	revStr := strconv.FormatUint(t.Revision, 10)
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Task ` + html.EscapeString(t.TaskID) + `</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, t.TaskID, retPath))
	sb.WriteString(`<main><h1>` + html.EscapeString(t.Title) + `</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	sb.WriteString(`<dl data-object-id="` + html.EscapeString(t.TaskID) + `" data-rev="` + revStr + `">`)
	sb.WriteString(`<dt>State</dt><dd>` + html.EscapeString(string(t.State)) + `</dd>`)
	sb.WriteString(`<dt>Owner</dt><dd>` + html.EscapeString(t.OwnerRef) + `</dd>`)
	sb.WriteString(`<dt>Expected Result</dt><dd>` + html.EscapeString(t.ExpectedResult) + `</dd>`)
	sb.WriteString(`</dl>`)
	if canManage {
		sb.WriteString(`<form method="POST" action="/command/tasks/transition" data-form="task-transition">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="task_id" value="` + html.EscapeString(t.TaskID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="target_state" value="in-progress"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Transition Task</button></form>`)

		sb.WriteString(`<form method="POST" action="/command/tasks/close" data-form="task-close">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="task_id" value="` + html.EscapeString(t.TaskID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="terminal_state" value="done"` + dis + `>`)
		sb.WriteString(`<input name="outcome" placeholder="Outcome"` + dis + `>`)
		sb.WriteString(`<input name="close_reason" placeholder="Close reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Close Task</button></form>`)
	}
	if canCoord {
		sb.WriteString(`<form method="POST" action="/command/sla/pause" data-form="task-sla-pause">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input type="hidden" name="kind" value="Task">`)
		sb.WriteString(`<input type="hidden" name="target_id" value="` + html.EscapeString(t.TaskID) + `">`)
		sb.WriteString(`<input type="hidden" name="expected_rev" value="` + revStr + `">`)
		sb.WriteString(`<input name="timezone" value="UTC"` + dis + `>`)
		sb.WriteString(`<input name="reason" placeholder="Pause reason"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Pause SLA</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCommandBulkHTML(caller CommandCallerContext, jobs []BulkJobRecord, uiState string, canCoord bool, csrfTok, retPath, noticeCode string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Bulk Operations</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, "bulk", retPath))
	sb.WriteString(`<main><h1>Command Bulk Operations</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	if len(jobs) > 0 {
		sb.WriteString(`<table><thead><tr><th>Job ID</th><th>Action</th><th>Value</th><th>State</th><th>Items</th></tr></thead><tbody>`)
		for _, j := range jobs {
			sb.WriteString(`<tr><td>` + html.EscapeString(j.JobID) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(j.Action) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(j.Value) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(j.State) + `</td>`)
			sb.WriteString(`<td>` + fmt.Sprintf("%d", len(j.Results)) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canCoord {
		dis := ""
		if uiState == "offline" {
			dis = " disabled"
		}
		sb.WriteString(`<form method="POST" action="/command/bulk/execute" data-form="bulk-execute">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input name="preview_id" placeholder="Preview ID"` + dis + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Execute Previewed Bulk Action</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderCommandEscalationsHTML(caller CommandCallerContext, escs []EscalationRecord, uiState string, canCoord bool, csrfTok, retPath, noticeCode string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Command — Escalations</title></head><body>`)
	sb.WriteString(renderCommandContextBar(caller, "escalations", retPath))
	sb.WriteString(`<main><h1>Command Escalations</h1>`)
	sb.WriteString(renderCommandNoticeBanner(noticeCode))
	sb.WriteString(renderCommandStateBanner(uiState, caller.CorrelationID))
	if len(escs) > 0 {
		sb.WriteString(`<table><thead><tr><th>Escalation ID</th><th>Target</th><th>Type</th><th>State</th><th>Recipient</th></tr></thead><tbody>`)
		for _, e := range escs {
			sb.WriteString(`<tr><td>` + html.EscapeString(e.EscalationID) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(e.TargetKind)+":"+e.TargetID) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(e.Type)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(e.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(e.TargetRecipientRef) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canCoord {
		dis := ""
		if uiState == "offline" {
			dis = " disabled"
		}
		sb.WriteString(`<form method="POST" action="/command/escalations/accept" data-form="escalation-accept">`)
		sb.WriteString(renderCommandFormHiddenContext(csrfTok, retPath))
		sb.WriteString(`<input name="escalation_id" placeholder="Escalation ID"` + dis + `>`)
		sb.WriteString(`<input name="expected_rev" value="1"` + dis + `>`)
		sb.WriteString(`<input name="note" placeholder="Acceptance note"` + dis + `>`)
		sb.WriteString(`<button type="submit"` + dis + `>Accept Escalation</button></form>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}
