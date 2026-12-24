package investigationtimeline

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A Command Incident ID is only a navigation hint; it never changes Case,
// Timeline Entry, typed-source or destination Incident authorization. This is
// deliberately independent of Command's object registry and permissions.
func validIncidentReturnID(id string) bool {
	return len(id) > 0 && len(id) <= 128 && utf8.ValidString(id) &&
		strings.TrimSpace(id) == id && !invalidScope(id) &&
		strings.IndexFunc(id, unicode.IsControl) == -1
}

// workQueueReturnFilters holds strictly validated optional presentation-only
// Work Queue filters propagated across Command -> Case Timeline -> Command round-trips (CMD-12).
type workQueueReturnFilters struct {
	View   string
	Status string
	Owner  string
	Group  string
	Sort   string
}

func (f workQueueReturnFilters) empty() bool {
	return f.View == "" && f.Status == "" && f.Owner == "" && f.Group == "" && f.Sort == ""
}

func (f workQueueReturnFilters) applyToQuery(q url.Values) {
	if f.View != "" {
		q.Set("return_view", f.View)
	}
	if f.Status != "" {
		q.Set("return_status", f.Status)
	}
	if f.Owner != "" {
		q.Set("return_owner", f.Owner)
	}
	if f.Group != "" {
		q.Set("return_group", f.Group)
	}
	if f.Sort != "" {
		q.Set("return_sort", f.Sort)
	}
}

func hasWorkQueueReturnFilterKeys(values url.Values) bool {
	for _, k := range []string{"return_view", "return_status", "return_owner", "return_group", "return_sort"} {
		if len(values[k]) > 0 {
			return true
		}
	}
	return false
}

func validWorkQueueReturnView(v string) bool {
	switch v {
	case "all", "incidents", "unassigned", "sla-risk", "assigned-to-me":
		return true
	default:
		return false
	}
}

func extractWorkQueueReturnFilters(values url.Values, hasOrigin bool) (workQueueReturnFilters, bool) {
	var out workQueueReturnFilters
	if !hasWorkQueueReturnFilterKeys(values) {
		return out, true
	}
	if !hasOrigin {
		return workQueueReturnFilters{}, false
	}
	if vals, ok := values["return_view"]; ok {
		if len(vals) != 1 || !validWorkQueueReturnView(vals[0]) {
			return workQueueReturnFilters{}, false
		}
		out.View = vals[0]
		delete(values, "return_view")
	}
	if vals, ok := values["return_status"]; ok {
		if len(vals) != 1 || len(vals[0]) == 0 || len(vals[0]) > 64 || !utf8.ValidString(vals[0]) || invalidScope(vals[0]) || strings.IndexFunc(vals[0], unicode.IsControl) != -1 {
			return workQueueReturnFilters{}, false
		}
		out.Status = vals[0]
		delete(values, "return_status")
	}
	if vals, ok := values["return_owner"]; ok {
		if len(vals) != 1 || len(vals[0]) == 0 || len(vals[0]) > 128 || !utf8.ValidString(vals[0]) || invalidScope(vals[0]) || strings.IndexFunc(vals[0], unicode.IsControl) != -1 {
			return workQueueReturnFilters{}, false
		}
		out.Owner = vals[0]
		delete(values, "return_owner")
	}
	if vals, ok := values["return_group"]; ok {
		if len(vals) != 1 || (vals[0] != "type" && vals[0] != "status") {
			return workQueueReturnFilters{}, false
		}
		out.Group = vals[0]
		delete(values, "return_group")
	}
	if vals, ok := values["return_sort"]; ok {
		if len(vals) != 1 || (vals[0] != "newest" && vals[0] != "oldest") {
			return workQueueReturnFilters{}, false
		}
		out.Sort = vals[0]
		delete(values, "return_sort")
	}
	return out, true
}

// Only fixed Command routes are possible. The returned Incident is reauthorized
// at the Command destination; neither hint is a permission or a relation proof.
func commandIncidentReturnURL(id string, detail ...bool) string {
	return commandIncidentReturnURLWithFilters(id, len(detail) != 0 && detail[0], workQueueReturnFilters{})
}

func commandIncidentReturnURLWithFilters(id string, detail bool, filters workQueueReturnFilters) string {
	if detail {
		q := url.Values{"incident": {id}}
		filters.applyToQuery(q)
		return "/command/incident-detail?" + q.Encode()
	}
	view := "incidents"
	if filters.View != "" && validWorkQueueReturnView(filters.View) {
		view = filters.View
	}
	query := url.Values{
		"view":     {view},
		"selected": {"Incident:" + id},
		"restore":  {"1"},
	}
	if filters.Status != "" {
		query.Set("status", filters.Status)
	}
	if filters.Owner != "" {
		query.Set("owner", filters.Owner)
	}
	if filters.Group != "" {
		query.Set("group", filters.Group)
	}
	if filters.Sort != "" {
		query.Set("sort", filters.Sort)
	}
	href := "/command/work-queue?" + query.Encode()
	if !filters.empty() {
		href += "#selected-context"
	}
	return href
}

// Consume a single optional HTML-only origin hint before strict Timeline
// query parsing. Never use it to resolve Case or source permissions.
func extractIncidentOrigin(values url.Values) (string, bool) {
	origins, exists := values["origin_incident"]
	if !exists {
		return "", true
	}
	if len(origins) != 1 || !validIncidentReturnID(origins[0]) {
		return "", false
	}
	delete(values, "origin_incident")
	return origins[0], true
}

// extractIncidentReturn accepts only the one optional "detail" destination
// when an Incident origin is also present. Old Work Queue return links remain
// supported. Both keys are removed before strict Case selector parsing.
func extractIncidentReturn(values url.Values) (string, bool, bool) {
	origin, valid := extractIncidentOrigin(values)
	if !valid {
		return "", false, false
	}
	view, present := values["origin_view"]
	if !present {
		return origin, false, true
	}
	if origin == "" || len(view) != 1 || view[0] != "detail" {
		return "", false, false
	}
	delete(values, "origin_view")
	return origin, true, true
}
