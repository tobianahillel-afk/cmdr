package investigationtimeline

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	timelineInteractiveRoute   = "/investigate/timeline"
	timelineCreateEntryRoute   = "/investigate/timeline/entries"
	timelineCorrectEntryRoute  = "/investigate/timeline/entries/correct"
	timelineDisputeEntryRoute  = "/investigate/timeline/entries/dispute"
	maxTimelineMutationBytes   = 64 << 10
)

// TimelinePrincipalSessionResolver authenticates a request strictly server-side and returns
// the verified PrincipalIdentity (never derived from client headers, query params, or form fields).
type TimelinePrincipalSessionResolver interface {
	ResolveTimelinePrincipal(r *http.Request) (context.Context, PrincipalIdentity, error)
}

// TimelineMutationsHTTPConfig configures the interactive HTML/JSON Investigation Timeline
// surface (/investigate/timeline) and same-origin CSRF-protected POST mutation endpoints
// (/investigate/timeline/entries{,/correct,/dispute}), keeping legacy GET /case-timeline
// strictly read-only and backward-compatible.
type TimelineMutationsHTTPConfig struct {
	Sessions   TimelinePrincipalSessionResolver
	Checker    AccessChecker
	Catalog    CaseTimelineCatalog
	Entries    EntryResolver
	Sources    SourceOwnerResolver
	Mutations  *TimelineMutationService
	CSRFSecret []byte
}

type timelineMutationsHTTPHandler struct {
	cfg        TimelineMutationsHTTPConfig
	csrfSecret []byte
}

// ComputeTimelineCSRFToken derives a principal- and scope-bound HMAC-SHA256 CSRF token.
func ComputeTimelineCSRFToken(secret []byte, p PrincipalIdentity) string {
	mac := hmac.New(sha256.New, secret)
	for _, part := range []string{"cmdr-timeline-csrf-v1", p.ActorRef, p.TenantRef, p.EnvironmentRef} {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(part), part)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyTimelineCSRFToken checks a submitted CSRF token in constant time.
func VerifyTimelineCSRFToken(secret []byte, p PrincipalIdentity, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeTimelineCSRFToken(secret, p)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// NewTimelineMutationsHTTPHandler builds the fail-closed interactive Timeline HTTP/HTML host.
func NewTimelineMutationsHTTPHandler(cfg TimelineMutationsHTTPConfig) (http.Handler, error) {
	if missingAuthority(cfg.Sessions) || missingAuthority(cfg.Checker) || missingAuthority(cfg.Catalog) ||
		missingAuthority(cfg.Entries) || missingAuthority(cfg.Sources) || cfg.Mutations == nil {
		return nil, errors.New("timeline interactive HTTP handler requires authenticated owner services and mutation service")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("timeline interactive HTTP handler requires CSRF secret >= 32 bytes")
	}
	return &timelineMutationsHTTPHandler{
		cfg:        cfg,
		csrfSecret: append([]byte(nil), cfg.CSRFSecret...),
	}, nil
}

func setTimelineSecurityHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", contentType)
}

func writeTimelineJSON(w http.ResponseWriter, status int, v any) {
	setTimelineSecurityHeaders(w, "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func checkTimelineSameOrigin(r *http.Request) bool {
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func validTimelineUIState(v string) bool {
	switch v {
	case "", "loading", "empty", "partial", "stale", "partial-stale", "error", "offline":
		return true
	default:
		return false
	}
}

func safeTimelineReturnPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.Contains(raw, "..") || strings.ContainsAny(raw, "\r\n\x00\\?") || len(raw) > 256 {
		return ""
	}
	for _, allowed := range []string{
		"/command/work-queue", "/command/incident-detail", "/command/incidents", "/command/tasks",
		"/investigate/event-search", "/investigate/cases", "/investigate/hunts", "/investigate/saved-queries",
		"/case-timeline", "/investigate/timeline",
	} {
		if raw == allowed {
			return raw
		}
	}
	return ""
}

func (h *timelineMutationsHTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		return
	}
	switch r.URL.Path {
	case timelineInteractiveRoute:
		h.handleInteractiveGet(w, r)
	case timelineCreateEntryRoute:
		h.handleCreateEntry(w, r)
	case timelineCorrectEntryRoute:
		h.handleCorrectEntry(w, r)
	case timelineDisputeEntryRoute:
		h.handleDisputeEntry(w, r)
	default:
		writeTimelineJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
	}
}

func (h *timelineMutationsHTTPHandler) handleInteractiveGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeTimelineJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return
	}
	if r.Body != nil && r.Body != http.NoBody || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 4096 {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-request"})
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-query"})
		return
	}
	for k, vals := range query {
		if (k != "case_id" && k != "kind" && k != "q" && k != "from" && k != "to" && k != "return" && k != "ui_state") ||
			len(vals) != 1 || len(vals[0]) > 1024 || strings.ContainsAny(vals[0], "\x00\r\n") {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-query-param"})
			return
		}
	}
	uiState := query.Get("ui_state")
	if !validTimelineUIState(uiState) {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-ui-state"})
		return
	}
	caseID := strings.TrimSpace(query.Get("case_id"))
	if caseID != "" && (!tlValidStrictID(caseID) || !utf8.ValidString(caseID)) {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-case-id"})
		return
	}
	ctx, principal, sErr := h.cfg.Sessions.ResolveTimelinePrincipal(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !tlValidStrictID(principal.ActorRef) ||
		!tlValidStrictID(principal.TenantRef) || !tlValidStrictID(principal.EnvironmentRef) {
		writeTimelineJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
	csrfTok := ComputeTimelineCSRFToken(h.csrfSecret, principal)
	retPath := safeTimelineReturnPath(query.Get("return"))
	canRead := tlHasPerm(principal.Permissions, caseReadPermission) && tlHasPerm(principal.Permissions, timelineReadPermission)
	canManage := tlHasPerm(principal.Permissions, PermTimelineManage)

	var result Result
	if caseID == "" {
		if !canRead {
			if wantsJSON {
				writeTimelineJSON(w, http.StatusForbidden, map[string]string{"error": "permission-denied"})
				return
			}
			setTimelineSecurityHeaders(w, "text/html; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Timeline — Permission Denied</title></head><body><header role="region" aria-label="Context bar"><span data-context="product">Investigate</span> <span data-context="tenant">` + html.EscapeString(principal.TenantRef) + `</span> <span data-context="environment">` + html.EscapeString(principal.EnvironmentRef) + `</span></header><main><section data-ui-state="permission-denied" role="alert">Permission denied for Investigation Timeline.</section></main></body></html>`))
			return
		}
	} else {
		result = OpenCaseTimeline(ctx, Scope{Tenant: principal.TenantRef, Environment: principal.EnvironmentRef},
			caseID, h.cfg.Checker, h.cfg.Catalog, h.cfg.Entries, h.cfg.Sources)
		if result.Status == "deny" {
			writeTimelineJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
	}
	effState := uiState
	if effState == "" {
		if caseID == "" || len(result.Entries) == 0 {
			effState = "empty"
		} else if result.Status == "partial" || result.Status == "uncertain" {
			effState = "partial"
		}
	}
	// Attach stored revisions for visible entries only (never leaking hidden/unauthorized entries).
	revByID := make(map[string]uint64, len(result.Entries))
	for _, e := range result.Entries {
		if rec, ok := h.cfg.Mutations.store.Get(principal.TenantRef, e.ID); ok && rec.EnvironmentRef == principal.EnvironmentRef && rec.CaseID == caseID {
			revByID[e.ID] = rec.Revision
		}
	}
	if wantsJSON {
		writeTimelineJSON(w, http.StatusOK, map[string]any{
			"case_id":         caseID,
			"tenant_ref":      principal.TenantRef,
			"environment_ref": principal.EnvironmentRef,
			"status":          result.Status,
			"ui_state":        effState,
			"can_manage":      canManage,
			"entries":         result.Entries,
			"revisions":       revByID,
			"csrf_token":      csrfTok,
		})
		return
	}
	setTimelineSecurityHeaders(w, "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(renderInteractiveTimelineHTML(principal, caseID, result, revByID, effState, canManage, csrfTok, retPath)))
}

func (h *timelineMutationsHTTPHandler) authenticatePost(w http.ResponseWriter, r *http.Request) (context.Context, PrincipalIdentity, string, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeTimelineJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return nil, PrincipalIdentity{}, "", false
	}
	if !checkTimelineSameOrigin(r) {
		writeTimelineJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin-forbidden"})
		return nil, PrincipalIdentity{}, "", false
	}
	ctx, principal, err := h.cfg.Sessions.ResolveTimelinePrincipal(r)
	if err != nil || ctx == nil || ctx.Err() != nil || !tlValidStrictID(principal.ActorRef) ||
		!tlValidStrictID(principal.TenantRef) || !tlValidStrictID(principal.EnvironmentRef) {
		writeTimelineJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return nil, PrincipalIdentity{}, "", false
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/json" && ct != "application/x-www-form-urlencoded" {
		writeTimelineJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported-media-type"})
		return nil, PrincipalIdentity{}, "", false
	}
	return ctx, principal, ct, true
}

func decodeStrictTimelineJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxTimelineMutationBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-json"})
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "trailing-json"})
		return false
	}
	return true
}

func parseStrictTimelineForm(w http.ResponseWriter, r *http.Request, allowed map[string]bool) (url.Values, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTimelineMutationBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-form-body"})
		return nil, false
	}
	vals, err := url.ParseQuery(string(raw))
	if err != nil {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-form"})
		return nil, false
	}
	for k, v := range vals {
		if !allowed[k] || len(v) != 1 {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-form-field"})
			return nil, false
		}
	}
	return vals, true
}

func (h *timelineMutationsHTTPHandler) verifyPostCSRF(w http.ResponseWriter, r *http.Request, p PrincipalIdentity, bodyCSRF string) bool {
	tok := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if tok == "" {
		tok = strings.TrimSpace(bodyCSRF)
	}
	if !VerifyTimelineCSRFToken(h.csrfSecret, p, tok) {
		writeTimelineJSON(w, http.StatusForbidden, map[string]string{"error": "csrf-invalid"})
		return false
	}
	return true
}

func writeTimelineServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrTimelineInvalidInput):
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-input"})
	case errors.Is(err, ErrTimelineUnauthorized), errors.Is(err, ErrTimelinePolicyReq):
		writeTimelineJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	case errors.Is(err, ErrTimelineNotFound):
		writeTimelineJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
	case errors.Is(err, ErrTimelineConflict):
		writeTimelineJSON(w, http.StatusConflict, map[string]string{"error": "conflict"})
	case errors.Is(err, ErrTimelineInvariant):
		writeTimelineJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "invariant-violation"})
	default:
		writeTimelineJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
	}
}

type createTimelineEntryHTTPReq struct {
	CSRF               string `json:"_csrf,omitempty"`
	EntryID            string `json:"entry_id,omitempty"`
	CaseID             string `json:"case_id"`
	Kind               string `json:"kind"`
	SourceTime         string `json:"source_time"`
	Timezone           string `json:"timezone"`
	SourceRef          string `json:"source_ref"`
	Provenance         string `json:"provenance"`
	ClockUncertaintyMS int64  `json:"clock_uncertainty_ms,omitempty"`
	Description        string `json:"description,omitempty"`
	Rationale          string `json:"rationale"`
}

func (h *timelineMutationsHTTPHandler) handleCreateEntry(w http.ResponseWriter, r *http.Request) {
	ctx, principal, ct, ok := h.authenticatePost(w, r)
	if !ok {
		return
	}
	var payload createTimelineEntryHTTPReq
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
	} else {
		vals, ok := parseStrictTimelineForm(w, r, map[string]bool{
			"_csrf": true, "entry_id": true, "case_id": true, "kind": true, "source_time": true,
			"timezone": true, "source_ref": true, "provenance": true, "clock_uncertainty_ms": true,
			"description": true, "rationale": true,
		})
		if !ok {
			return
		}
		var unc int64
		if rawUnc := strings.TrimSpace(vals.Get("clock_uncertainty_ms")); rawUnc != "" {
			v, pErr := strconv.ParseInt(rawUnc, 10, 64)
			if pErr != nil {
				writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-clock-uncertainty"})
				return
			}
			unc = v
		}
		payload = createTimelineEntryHTTPReq{
			CSRF: vals.Get("_csrf"), EntryID: vals.Get("entry_id"), CaseID: vals.Get("case_id"),
			Kind: vals.Get("kind"), SourceTime: vals.Get("source_time"), Timezone: vals.Get("timezone"),
			SourceRef: vals.Get("source_ref"), Provenance: vals.Get("provenance"),
			ClockUncertaintyMS: unc, Description: vals.Get("description"), Rationale: vals.Get("rationale"),
		}
	}
	if !h.verifyPostCSRF(w, r, principal, payload.CSRF) {
		return
	}
	rec, err := h.cfg.Mutations.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		EntryID: payload.EntryID, CaseID: payload.CaseID, Kind: payload.Kind,
		SourceTime: payload.SourceTime, Timezone: payload.Timezone, SourceRef: payload.SourceRef,
		Provenance: payload.Provenance, ClockUncertaintyMS: payload.ClockUncertaintyMS,
		Description: payload.Description, Rationale: payload.Rationale,
	})
	if err != nil {
		writeTimelineServiceError(w, err)
		return
	}
	writeTimelineJSON(w, http.StatusCreated, map[string]any{"entry": rec})
}

type correctTimelineEntryHTTPReq struct {
	CSRF               string `json:"_csrf,omitempty"`
	EntryID            string `json:"entry_id,omitempty"`
	PredecessorID      string `json:"predecessor_id"`
	ExpectedRevision   uint64 `json:"expected_rev"`
	Kind               string `json:"kind,omitempty"`
	SourceTime         string `json:"source_time"`
	Timezone           string `json:"timezone"`
	SourceRef          string `json:"source_ref,omitempty"`
	Provenance         string `json:"provenance"`
	ClockUncertaintyMS int64  `json:"clock_uncertainty_ms,omitempty"`
	Description        string `json:"description,omitempty"`
	Reason             string `json:"reason"`
}

func (h *timelineMutationsHTTPHandler) handleCorrectEntry(w http.ResponseWriter, r *http.Request) {
	ctx, principal, ct, ok := h.authenticatePost(w, r)
	if !ok {
		return
	}
	var payload correctTimelineEntryHTTPReq
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
	} else {
		vals, ok := parseStrictTimelineForm(w, r, map[string]bool{
			"_csrf": true, "entry_id": true, "predecessor_id": true, "expected_rev": true, "kind": true,
			"source_time": true, "timezone": true, "source_ref": true, "provenance": true,
			"clock_uncertainty_ms": true, "description": true, "reason": true,
		})
		if !ok {
			return
		}
		rev, rErr := strconv.ParseUint(strings.TrimSpace(vals.Get("expected_rev")), 10, 64)
		if rErr != nil {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-expected-rev"})
			return
		}
		var unc int64
		if rawUnc := strings.TrimSpace(vals.Get("clock_uncertainty_ms")); rawUnc != "" {
			v, pErr := strconv.ParseInt(rawUnc, 10, 64)
			if pErr != nil {
				writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-clock-uncertainty"})
				return
			}
			unc = v
		}
		payload = correctTimelineEntryHTTPReq{
			CSRF: vals.Get("_csrf"), EntryID: vals.Get("entry_id"), PredecessorID: vals.Get("predecessor_id"),
			ExpectedRevision: rev, Kind: vals.Get("kind"), SourceTime: vals.Get("source_time"),
			Timezone: vals.Get("timezone"), SourceRef: vals.Get("source_ref"), Provenance: vals.Get("provenance"),
			ClockUncertaintyMS: unc, Description: vals.Get("description"), Reason: vals.Get("reason"),
		}
	}
	if !h.verifyPostCSRF(w, r, principal, payload.CSRF) {
		return
	}
	if payload.ExpectedRevision == 0 || !tlValidStrictID(payload.PredecessorID) {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "expected-rev-required"})
		return
	}
	rec, err := h.cfg.Mutations.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: payload.EntryID, PredecessorID: payload.PredecessorID, ExpectedRevision: payload.ExpectedRevision,
		Kind: payload.Kind, SourceTime: payload.SourceTime, Timezone: payload.Timezone, SourceRef: payload.SourceRef,
		Provenance: payload.Provenance, ClockUncertaintyMS: payload.ClockUncertaintyMS,
		Description: payload.Description, Reason: payload.Reason,
	})
	if err != nil {
		writeTimelineServiceError(w, err)
		return
	}
	writeTimelineJSON(w, http.StatusOK, map[string]any{"entry": rec})
}

type disputeTimelineEntryHTTPReq struct {
	CSRF             string `json:"_csrf,omitempty"`
	EntryID          string `json:"entry_id"`
	ExpectedRevision uint64 `json:"expected_rev"`
	Reason           string `json:"reason"`
}

func (h *timelineMutationsHTTPHandler) handleDisputeEntry(w http.ResponseWriter, r *http.Request) {
	ctx, principal, ct, ok := h.authenticatePost(w, r)
	if !ok {
		return
	}
	var payload disputeTimelineEntryHTTPReq
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
	} else {
		vals, ok := parseStrictTimelineForm(w, r, map[string]bool{
			"_csrf": true, "entry_id": true, "expected_rev": true, "reason": true,
		})
		if !ok {
			return
		}
		rev, rErr := strconv.ParseUint(strings.TrimSpace(vals.Get("expected_rev")), 10, 64)
		if rErr != nil {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-expected-rev"})
			return
		}
		payload = disputeTimelineEntryHTTPReq{
			CSRF: vals.Get("_csrf"), EntryID: vals.Get("entry_id"),
			ExpectedRevision: rev, Reason: vals.Get("reason"),
		}
	}
	if !h.verifyPostCSRF(w, r, principal, payload.CSRF) {
		return
	}
	if payload.ExpectedRevision == 0 || !tlValidStrictID(payload.EntryID) {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "expected-rev-required"})
		return
	}
	rec, err := h.cfg.Mutations.DisputeEntryWithRevision(ctx, principal, payload.EntryID, payload.ExpectedRevision, payload.Reason)
	if err != nil {
		writeTimelineServiceError(w, err)
		return
	}
	writeTimelineJSON(w, http.StatusOK, map[string]any{"entry": rec})
}

func renderInteractiveTimelineHTML(
	p PrincipalIdentity,
	caseID string,
	res Result,
	revByID map[string]uint64,
	uiState string,
	canManage bool,
	csrfTok string,
	retPath string,
) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Investigation Timeline</title></head><body>`)
	sb.WriteString(`<header role="region" aria-label="Context bar">`)
	sb.WriteString(`<span data-context="product">Investigate</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(p.TenantRef) + `</span> `)
	sb.WriteString(`<span data-context="environment">` + html.EscapeString(p.EnvironmentRef) + `</span> `)
	if caseID != "" {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(caseID) + `</span> `)
	}
	if retPath != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(retPath) + `">Return</a> `)
	}
	sb.WriteString(`</header><main><h1>Investigation Timeline</h1>`)
	switch uiState {
	case "loading":
		sb.WriteString(`<section data-ui-state="loading" aria-busy="true" role="status">Loading timeline entries...</section>`)
	case "empty":
		sb.WriteString(`<section data-ui-state="empty" role="status">No authorized timeline entries in current scope.</section>`)
	case "partial":
		sb.WriteString(`<section data-ui-state="partial" role="status">Partial timeline: some linked sources unavailable or restricted.</section>`)
	case "stale":
		sb.WriteString(`<section data-ui-state="stale" role="status">Stale timeline projection: refresh required before mutating.</section>`)
	case "partial-stale":
		sb.WriteString(`<section data-ui-state="partial-stale" role="status">Partial and stale timeline: degraded source coverage and outdated projection.</section>`)
	case "error":
		sb.WriteString(`<section data-ui-state="error" role="alert">Timeline error (correlation_id=` + html.EscapeString(p.CorrelationID) + `)</section>`)
	case "offline":
		sb.WriteString(`<section data-ui-state="offline" role="status">Offline read-only mode: timeline mutations disabled.</section>`)
	}
	if len(res.Entries) > 0 {
		sb.WriteString(`<table><thead><tr><th>Entry ID</th><th>Kind</th><th>Source Time</th><th>Source Ref</th><th>Version</th><th>Superseded</th></tr></thead><tbody>`)
		for _, e := range res.Entries {
			sb.WriteString(`<tr><td>` + html.EscapeString(e.ID) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(e.Kind) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(e.SourceTime) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(e.SourceRef) + `</td>`)
			sb.WriteString(`<td>` + fmt.Sprintf("%d", e.Version) + `</td>`)
			sb.WriteString(`<td>` + fmt.Sprintf("%t", e.Superseded) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	if canManage && caseID != "" {
		disabled := ""
		if uiState == "offline" {
			disabled = " disabled"
		}
		// Create Entry Form (strictly observed/inferred/user-action — never decision/response).
		sb.WriteString(`<form method="POST" action="/investigate/timeline/entries" data-form="timeline-create">`)
		sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
		sb.WriteString(`<input type="hidden" name="case_id" value="` + html.EscapeString(caseID) + `">`)
		sb.WriteString(`<select name="kind"` + disabled + `><option value="observed">observed</option><option value="inferred">inferred</option><option value="user-action">user-action</option></select>`)
		sb.WriteString(`<input name="source_ref" placeholder="Source Ref"` + disabled + `>`)
		sb.WriteString(`<input name="source_time" placeholder="RFC3339"` + disabled + `>`)
		sb.WriteString(`<input name="timezone" value="UTC"` + disabled + `>`)
		sb.WriteString(`<input name="provenance" placeholder="Provenance"` + disabled + `>`)
		sb.WriteString(`<input name="rationale" placeholder="Rationale"` + disabled + `>`)
		sb.WriteString(`<button type="submit"` + disabled + `>Create Entry</button></form>`)

		for _, e := range res.Entries {
			if e.Superseded {
				continue
			}
			rev := revByID[e.ID]
			sb.WriteString(`<form method="POST" action="/investigate/timeline/entries/correct" data-form="timeline-correct">`)
			sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
			sb.WriteString(`<input type="hidden" name="predecessor_id" value="` + html.EscapeString(e.ID) + `">`)
			sb.WriteString(`<input type="hidden" name="expected_rev" value="` + strconv.FormatUint(rev, 10) + `">`)
			sb.WriteString(`<input name="source_time" value="` + html.EscapeString(e.SourceTime) + `"` + disabled + `>`)
			sb.WriteString(`<input name="timezone" value="` + html.EscapeString(e.Timezone) + `"` + disabled + `>`)
			sb.WriteString(`<input name="provenance" value="` + html.EscapeString(e.Provenance) + `"` + disabled + `>`)
			sb.WriteString(`<input name="reason" placeholder="Correction reason"` + disabled + `>`)
			sb.WriteString(`<button type="submit"` + disabled + `>Correct Entry</button></form>`)

			sb.WriteString(`<form method="POST" action="/investigate/timeline/entries/dispute" data-form="timeline-dispute">`)
			sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
			sb.WriteString(`<input type="hidden" name="entry_id" value="` + html.EscapeString(e.ID) + `">`)
			sb.WriteString(`<input type="hidden" name="expected_rev" value="` + strconv.FormatUint(rev, 10) + `">`)
			sb.WriteString(`<input name="reason" placeholder="Dispute reason"` + disabled + `>`)
			sb.WriteString(`<button type="submit"` + disabled + `>Dispute Entry</button></form>`)
		}
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}
