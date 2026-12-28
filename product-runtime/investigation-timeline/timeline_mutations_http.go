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
	timelineInteractiveRoute  = "/investigate/timeline"
	timelineCreateEntryRoute  = "/investigate/timeline/entries"
	timelineCorrectEntryRoute = "/investigate/timeline/entries/correct"
	timelineDisputeEntryRoute = "/investigate/timeline/entries/dispute"
	maxTimelineMutationBytes  = 64 << 10
)

// TimelinePrincipalSessionResolver authenticates a request strictly server-side and returns
// the verified PrincipalIdentity (never derived from client headers, query params, or form fields).
type TimelinePrincipalSessionResolver interface {
	ResolveTimelinePrincipal(r *http.Request) (context.Context, PrincipalIdentity, error)
}

// TimelineReturnAuthorizerFunc enforces server-side owner authorization for non-local ?return= / _return paths (F06).
type TimelineReturnAuthorizerFunc func(ctx context.Context, p PrincipalIdentity, raw string) (string, bool)

type timelineOfflineCtxKey struct{}

// WithTimelineOffline attaches real server-side offline read-only state to the request context (F08).
func WithTimelineOffline(ctx context.Context, offline bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, timelineOfflineCtxKey{}, offline)
}

// IsTimelineOffline reports whether the verified server session context is in offline read-only mode (F08).
func IsTimelineOffline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(timelineOfflineCtxKey{}).(bool)
	return v
}

// TimelineMutationsHTTPConfig configures the interactive HTML/JSON Investigation Timeline
// surface (/investigate/timeline) and same-origin CSRF-protected POST mutation endpoints
// (/investigate/timeline/entries{,/correct,/dispute}), keeping legacy GET /case-timeline
// strictly read-only and backward-compatible.
type TimelineMutationsHTTPConfig struct {
	Sessions              TimelinePrincipalSessionResolver
	Checker               AccessChecker
	Catalog               CaseTimelineCatalog
	Entries               EntryResolver
	Sources               SourceOwnerResolver
	Mutations             *TimelineMutationService
	ReturnRouteAuthorizer TimelineReturnAuthorizerFunc
	CSRFSecret            []byte
}

type timelineMutationsHTTPHandler struct {
	cfg        TimelineMutationsHTTPConfig
	csrfSecret []byte
}

func timelineRequestCredentialDigest(r *http.Request) string {
	if r == nil {
		return ""
	}
	authVals := r.Header.Values("Authorization")
	var sessionCookie string
	cookieCount := 0
	for _, c := range r.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			cookieCount++
			sessionCookie = strings.TrimSpace(c.Value)
		}
	}
	if len(authVals) > 1 || cookieCount > 1 || (len(authVals) == 1 && cookieCount == 1) {
		return ""
	}
	var tok string
	if len(authVals) == 1 {
		parts := strings.SplitN(strings.TrimSpace(authVals[0]), " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			tok = strings.TrimSpace(parts[1])
		}
	} else if cookieCount == 1 {
		tok = sessionCookie
	}
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func computeTimelineCSRFTokenWithDigest(secret []byte, p PrincipalIdentity, credDigest string) string {
	mac := hmac.New(sha256.New, secret)
	parts := []string{"cmdr-timeline-csrf-v1", p.ActorRef, p.TenantRef, p.EnvironmentRef}
	if credDigest != "" {
		parts = []string{"cmdr-timeline-csrf-v2", p.ActorRef, p.TenantRef, p.EnvironmentRef, credDigest}
	}
	for _, part := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(part), part)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// ComputeTimelineCSRFToken derives a principal- and scope-bound HMAC-SHA256 CSRF token.
func ComputeTimelineCSRFToken(secret []byte, p PrincipalIdentity) string {
	return computeTimelineCSRFTokenWithDigest(secret, p, "")
}

// ComputeTimelineCSRFTokenForRequest derives a session-credential-bound HMAC-SHA256 CSRF token.
func ComputeTimelineCSRFTokenForRequest(secret []byte, p PrincipalIdentity, r *http.Request) string {
	return computeTimelineCSRFTokenWithDigest(secret, p, timelineRequestCredentialDigest(r))
}

// VerifyTimelineCSRFToken checks a submitted CSRF token in constant time.
func VerifyTimelineCSRFToken(secret []byte, p PrincipalIdentity, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeTimelineCSRFToken(secret, p)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// VerifyTimelineCSRFTokenForRequest checks a request-bound CSRF token in constant time.
func VerifyTimelineCSRFTokenForRequest(secret []byte, p PrincipalIdentity, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeTimelineCSRFTokenForRequest(secret, p, r)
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

func writeTimelineHTML(w http.ResponseWriter, status int, body string) {
	setTimelineSecurityHeaders(w, "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}

func writeTimelineJSON(w http.ResponseWriter, status int, v any) {
	setTimelineSecurityHeaders(w, "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func checkTimelineSameOrigin(r *http.Request) bool {
	if r == nil {
		return false
	}
	sfsVals := r.Header.Values("Sec-Fetch-Site")
	if len(sfsVals) > 1 {
		return false
	}
	if len(sfsVals) == 1 {
		sfs := strings.ToLower(strings.TrimSpace(sfsVals[0]))
		if sfs != "" && sfs != "same-origin" && sfs != "none" {
			return false
		}
	}
	origVals := r.Header.Values("Origin")
	if len(origVals) > 1 {
		return false
	}
	if len(origVals) == 1 {
		origin := strings.TrimSpace(origVals[0])
		if origin != "" {
			u, err := url.Parse(origin)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
				u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
				!strings.EqualFold(u.Host, r.Host) {
				return false
			}
		}
	}
	return true
}

func isSyntacticallySafeTimelineReturnPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw != "" && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") &&
		!strings.Contains(raw, "..") && !strings.ContainsAny(raw, "\r\n\x00\\?") && len(raw) <= 256
}

// authorizeReturnPath enforces server-side permission and owner-authority verification for ?return= and _return (F06).
func (h *timelineMutationsHTTPHandler) authorizeReturnPath(ctx context.Context, p PrincipalIdentity, raw string) string {
	raw = strings.TrimSpace(raw)
	if !isSyntacticallySafeTimelineReturnPath(raw) {
		return ""
	}
	if raw == "/investigate/timeline" || raw == "/case-timeline" {
		if tlHasPerm(p.Permissions, caseReadPermission) && tlHasPerm(p.Permissions, timelineReadPermission) {
			return raw
		}
		return ""
	}
	if h.cfg.ReturnRouteAuthorizer == nil {
		return ""
	}
	if allowed, ok := h.cfg.ReturnRouteAuthorizer(ctx, p, raw); ok && isSyntacticallySafeTimelineReturnPath(allowed) {
		return strings.TrimSpace(allowed)
	}
	return ""
}

var timelineNoticeMessages = map[string]string{
	"entry-created":   "Timeline entry created and persisted.",
	"entry-corrected": "Timeline entry correction recorded as a new version.",
	"entry-disputed":  "Timeline entry marked as disputed.",
}

type timelineFormMeta struct {
	uiFlow  string
	retPath string
	caseID  string
}

func wantsTimelineHTMLPost(r *http.Request, uiFlow string) bool {
	if r == nil {
		return false
	}
	acc := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(acc, "application/json") && !strings.Contains(acc, "text/html") {
		return false
	}
	if strings.Contains(acc, "text/html") {
		return true
	}
	return uiFlow == "prg"
}

func buildTimelineRedirectURL(caseID, retPath, notice string) string {
	q := url.Values{}
	if tlValidStrictID(caseID) {
		q.Set("case_id", caseID)
	}
	if isSyntacticallySafeTimelineReturnPath(retPath) {
		q.Set("return", strings.TrimSpace(retPath))
	}
	if _, ok := timelineNoticeMessages[notice]; ok {
		q.Set("notice", notice)
	}
	if enc := q.Encode(); enc != "" {
		return timelineInteractiveRoute + "?" + enc
	}
	return timelineInteractiveRoute
}

func writeTimelinePRGRedirect(w http.ResponseWriter, location, label string) {
	w.Header().Set("Location", location)
	writeTimelineHTML(w, http.StatusSeeOther, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Timeline — Updated</title></head><body><main><section data-ui-redirect="true" role="status"><a href="`+html.EscapeString(location)+`">`+html.EscapeString(label)+`</a></section></main></body></html>`)
}

func timelineErrorMessageForCode(status int, code string) string {
	switch status {
	case http.StatusConflict:
		return "Conflict or duplicate submission: timeline entry revision has changed; reload the latest revision before retrying."
	case http.StatusForbidden:
		if code == "csrf-invalid" || code == "cross-origin-forbidden" {
			return "Request rejected by same-origin or CSRF protection; reload the page and retry."
		}
		return "Permission denied for this Investigation Timeline action."
	case http.StatusNotFound:
		return "Requested case or timeline entry is unavailable in your authorized scope."
	case http.StatusUnprocessableEntity:
		return "Timeline domain invariant violation: action cannot be applied to the current entry state."
	case http.StatusBadRequest:
		return "Invalid timeline form input: verify required fields and formats before retrying."
	default:
		return "Investigation Timeline service temporarily unavailable."
	}
}

func writeTimelineHTMLError(w http.ResponseWriter, p PrincipalIdentity, status int, code, caseID, retPath string) {
	backURL := buildTimelineRedirectURL(caseID, retPath, "")
	safeRet := ""
	if isSyntacticallySafeTimelineReturnPath(retPath) {
		safeRet = strings.TrimSpace(retPath)
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Timeline Action Error</title></head><body>`)
	sb.WriteString(`<header role="region" aria-label="Context bar"><span data-context="product">Investigate</span> `)
	if p.TenantRef != "" {
		sb.WriteString(`<span data-context="tenant">` + html.EscapeString(p.TenantRef) + `</span> `)
	}
	if p.EnvironmentRef != "" {
		sb.WriteString(`<span data-context="environment">` + html.EscapeString(p.EnvironmentRef) + `</span> `)
	}
	if tlValidStrictID(caseID) {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(caseID) + `</span> `)
	}
	if safeRet != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(safeRet) + `">Return</a> `)
	}
	sb.WriteString(`</header><main><h1>Investigation Timeline</h1>`)
	sb.WriteString(`<section data-ui-state="error" data-error-code="` + html.EscapeString(code) + `" role="alert">` + html.EscapeString(timelineErrorMessageForCode(status, code)) + `</section>`)
	sb.WriteString(`<p><a data-action="back-to-surface" href="` + html.EscapeString(backURL) + `">Back to Investigation Timeline</a></p></main></body></html>`)
	writeTimelineHTML(w, status, sb.String())
}

func mapTimelineMutationErr(err error, callerHasManagePerm bool) (int, string) {
	if callerHasManagePerm && errors.Is(err, ErrTimelineUnauthorized) {
		return http.StatusNotFound, "not-found"
	}
	switch {
	case errors.Is(err, ErrTimelineInvalidInput):
		return http.StatusBadRequest, "invalid-input"
	case errors.Is(err, ErrTimelineUnauthorized), errors.Is(err, ErrTimelinePolicyReq):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrTimelineNotFound):
		return http.StatusNotFound, "not-found"
	case errors.Is(err, ErrTimelineConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, ErrTimelineInvariant):
		return http.StatusUnprocessableEntity, "invariant-violation"
	default:
		return http.StatusServiceUnavailable, "unavailable"
	}
}

func (h *timelineMutationsHTTPHandler) writePostErr(w http.ResponseWriter, r *http.Request, p PrincipalIdentity, meta timelineFormMeta, status int, code string) {
	if wantsTimelineHTMLPost(r, meta.uiFlow) {
		safeCaseID := meta.caseID
		if status == http.StatusForbidden || status == http.StatusNotFound {
			safeCaseID = ""
		}
		writeTimelineHTMLError(w, p, status, code, safeCaseID, meta.retPath)
		return
	}
	writeTimelineJSON(w, status, map[string]string{"error": code})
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
		if (k != "case_id" && k != "kind" && k != "q" && k != "from" && k != "to" && k != "limit" && k != "offset" && k != "return" && k != "notice") ||
			len(vals) != 1 || len(vals[0]) > 1024 || strings.ContainsAny(vals[0], "\x00\r\n") {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-query-param"})
			return
		}
	}
	noticeCode := strings.TrimSpace(query.Get("notice"))
	if noticeCode != "" {
		if _, ok := timelineNoticeMessages[noticeCode]; !ok {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-notice"})
			return
		}
	}
	caseID := strings.TrimSpace(query.Get("case_id"))
	if caseID != "" && (!tlValidStrictID(caseID) || !utf8.ValidString(caseID)) {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-case-id"})
		return
	}
	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
	selQuery := url.Values{}
	for _, k := range []string{"case_id", "kind", "q", "from", "to", "limit", "offset"} {
		if vals, present := query[k]; present {
			if !wantsJSON && (k == "kind" || k == "q" || k == "from" || k == "to") && vals[0] == "" {
				continue
			}
			selQuery[k] = append([]string(nil), vals...)
		}
	}
	selection, validSel := parseTimelineReadSelection(selQuery)
	if !validSel {
		writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-selection-query"})
		return
	}
	ctx, principal, sErr := h.cfg.Sessions.ResolveTimelinePrincipal(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !tlValidStrictID(principal.ActorRef) ||
		!tlValidStrictID(principal.TenantRef) || !tlValidStrictID(principal.EnvironmentRef) {
		writeTimelineJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	csrfTok := ComputeTimelineCSRFTokenForRequest(h.csrfSecret, principal, r)
	retPath := h.authorizeReturnPath(ctx, principal, query.Get("return"))
	canRead := tlHasPerm(principal.Permissions, caseReadPermission) && tlHasPerm(principal.Permissions, timelineReadPermission)
	canManage := tlHasPerm(principal.Permissions, PermTimelineManage)

	var result Result
	var pageMeta *timelineHTTPPage
	if caseID == "" {
		if !canRead {
			if wantsJSON {
				writeTimelineJSON(w, http.StatusForbidden, map[string]string{"error": "permission-denied"})
				return
			}
			writeTimelineHTML(w, http.StatusForbidden, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Timeline — Permission Denied</title></head><body><header role="region" aria-label="Context bar"><span data-context="product">Investigate</span> <span data-context="tenant">`+html.EscapeString(principal.TenantRef)+`</span> <span data-context="environment">`+html.EscapeString(principal.EnvironmentRef)+`</span></header><main><section data-ui-state="permission-denied" role="alert">Permission denied for Investigation Timeline.</section></main></body></html>`)
			return
		}
	} else {
		result = OpenCaseTimeline(ctx, Scope{Tenant: principal.TenantRef, Environment: principal.EnvironmentRef},
			caseID, h.cfg.Checker, h.cfg.Catalog, h.cfg.Entries, h.cfg.Sources)
		if result.Status == "deny" {
			writeTimelineJSON(w, http.StatusNotFound, map[string]string{"error": "not-found"})
			return
		}
		result = selectAuthorizedTimeline(result, selection)
		if selection.paged {
			paged := paginateAuthorizedTimeline(result, selection)
			result = paged.Result
			pm := paged.Page
			pageMeta = &pm
		}
	}
	effState := ""
	switch {
	case IsTimelineOffline(ctx):
		effState = "offline"
	case caseID == "" || len(result.Entries) == 0:
		effState = "empty"
	case result.Status == "partial" || result.Status == "uncertain":
		effState = "partial"
	}
	// Attach stored revisions for visible entries only (never leaking hidden/unauthorized entries).
	revByID := make(map[string]uint64, len(result.Entries))
	for _, e := range result.Entries {
		if rec, ok := h.cfg.Mutations.store.Get(principal.TenantRef, e.ID); ok && rec.EnvironmentRef == principal.EnvironmentRef && rec.CaseID == caseID {
			revByID[e.ID] = rec.Revision
		}
	}
	if wantsJSON {
		out := map[string]any{
			"case_id":         caseID,
			"tenant_ref":      principal.TenantRef,
			"environment_ref": principal.EnvironmentRef,
			"status":          result.Status,
			"ui_state":        effState,
			"can_manage":      canManage,
			"entries":         result.Entries,
			"revisions":       revByID,
			"csrf_token":      csrfTok,
		}
		if pageMeta != nil {
			out["page"] = pageMeta
		}
		writeTimelineJSON(w, http.StatusOK, out)
		return
	}
	writeTimelineHTML(w, http.StatusOK, renderInteractiveTimelineHTML(principal, caseID, result, revByID, effState, canManage, csrfTok, retPath, noticeCode))
}

func (h *timelineMutationsHTTPHandler) authenticatePost(w http.ResponseWriter, r *http.Request) (context.Context, PrincipalIdentity, string, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeTimelineJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method-not-allowed"})
		return nil, PrincipalIdentity{}, "", false
	}
	if !checkTimelineSameOrigin(r) {
		if wantsTimelineHTMLPost(r, "") {
			writeTimelineHTMLError(w, PrincipalIdentity{}, http.StatusForbidden, "cross-origin-forbidden", "", "")
			return nil, PrincipalIdentity{}, "", false
		}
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

func (h *timelineMutationsHTTPHandler) parseStrictTimelineForm(ctx context.Context, w http.ResponseWriter, r *http.Request, p PrincipalIdentity, allowed map[string]bool) (url.Values, timelineFormMeta, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTimelineMutationBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if wantsTimelineHTMLPost(r, "") {
			writeTimelineHTMLError(w, p, http.StatusBadRequest, "invalid-form-body", "", "")
		} else {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-form-body"})
		}
		return nil, timelineFormMeta{}, false
	}
	vals, err := url.ParseQuery(string(raw))
	if err != nil {
		if wantsTimelineHTMLPost(r, "") {
			writeTimelineHTMLError(w, p, http.StatusBadRequest, "invalid-form", "", "")
		} else {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-form"})
		}
		return nil, timelineFormMeta{}, false
	}
	meta := timelineFormMeta{
		uiFlow: strings.TrimSpace(vals.Get("_ui_flow")),
		caseID: strings.TrimSpace(vals.Get("_case_id")),
	}
	if rawRet := strings.TrimSpace(vals.Get("_return")); isSyntacticallySafeTimelineReturnPath(rawRet) {
		meta.retPath = h.authorizeReturnPath(ctx, p, rawRet)
	}
	if meta.caseID == "" {
		meta.caseID = strings.TrimSpace(vals.Get("case_id"))
	}
	if meta.uiFlow != "" && meta.uiFlow != "prg" {
		if wantsTimelineHTMLPost(r, "") {
			writeTimelineHTMLError(w, p, http.StatusBadRequest, "invalid-ui-flow", "", meta.retPath)
		} else {
			writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-ui-flow"})
		}
		return nil, timelineFormMeta{}, false
	}
	for k, v := range vals {
		if k == "_ui_flow" || k == "_return" || k == "_case_id" {
			if len(v) != 1 || len(v[0]) > 256 || strings.ContainsAny(v[0], "\x00\r\n") {
				if wantsTimelineHTMLPost(r, meta.uiFlow) {
					writeTimelineHTMLError(w, p, http.StatusBadRequest, "unsupported-form-field", "", meta.retPath)
				} else {
					writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-form-field"})
				}
				return nil, timelineFormMeta{}, false
			}
			continue
		}
		if !allowed[k] || len(v) != 1 {
			if wantsTimelineHTMLPost(r, meta.uiFlow) {
				writeTimelineHTMLError(w, p, http.StatusBadRequest, "unsupported-form-field", "", meta.retPath)
			} else {
				writeTimelineJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported-form-field"})
			}
			return nil, timelineFormMeta{}, false
		}
	}
	return vals, meta, true
}

func (h *timelineMutationsHTTPHandler) verifyPostCSRF(w http.ResponseWriter, r *http.Request, p PrincipalIdentity, meta timelineFormMeta, bodyCSRF string) bool {
	tok := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if tok == "" {
		tok = strings.TrimSpace(bodyCSRF)
	}
	if !VerifyTimelineCSRFTokenForRequest(h.csrfSecret, p, r, tok) {
		h.writePostErr(w, r, p, meta, http.StatusForbidden, "csrf-invalid")
		return false
	}
	return true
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
	var meta timelineFormMeta
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
		meta.caseID = payload.CaseID
	} else {
		vals, parsedMeta, ok := h.parseStrictTimelineForm(ctx, w, r, principal, map[string]bool{
			"_csrf": true, "entry_id": true, "case_id": true, "kind": true, "source_time": true,
			"timezone": true, "source_ref": true, "provenance": true, "clock_uncertainty_ms": true,
			"description": true, "rationale": true,
		})
		if !ok {
			return
		}
		meta = parsedMeta
		var unc int64
		if rawUnc := strings.TrimSpace(vals.Get("clock_uncertainty_ms")); rawUnc != "" {
			v, pErr := strconv.ParseInt(rawUnc, 10, 64)
			if pErr != nil {
				h.writePostErr(w, r, principal, timelineFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}, http.StatusBadRequest, "invalid-clock-uncertainty")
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
	if !h.verifyPostCSRF(w, r, principal, meta, payload.CSRF) {
		return
	}
	if IsTimelineOffline(ctx) {
		h.writePostErr(w, r, principal, meta, http.StatusConflict, "offline-read-only")
		return
	}
	if !tlValidStrictID(payload.CaseID) {
		h.writePostErr(w, r, principal, meta, http.StatusBadRequest, "invalid-input")
		return
	}
	meta.caseID = payload.CaseID
	if err := authorizeTimelineMutation(ctx, h.cfg.Mutations.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.create", payload.CaseID); err != nil {
		st, code := mapTimelineMutationErr(err, false)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	rec, err := h.cfg.Mutations.CreateEntry(ctx, principal, CreateTimelineEntryRequest{
		EntryID: payload.EntryID, CaseID: payload.CaseID, Kind: payload.Kind,
		SourceTime: payload.SourceTime, Timezone: payload.Timezone, SourceRef: payload.SourceRef,
		Provenance: payload.Provenance, ClockUncertaintyMS: payload.ClockUncertaintyMS,
		Description: payload.Description, Rationale: payload.Rationale,
	})
	if err != nil {
		st, code := mapTimelineMutationErr(err, true)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	if wantsTimelineHTMLPost(r, meta.uiFlow) {
		writeTimelinePRGRedirect(w, buildTimelineRedirectURL(rec.CaseID, meta.retPath, "entry-created"), "View updated Investigation Timeline")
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
	var meta timelineFormMeta
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
	} else {
		vals, parsedMeta, ok := h.parseStrictTimelineForm(ctx, w, r, principal, map[string]bool{
			"_csrf": true, "entry_id": true, "predecessor_id": true, "expected_rev": true, "kind": true,
			"source_time": true, "timezone": true, "source_ref": true, "provenance": true,
			"clock_uncertainty_ms": true, "description": true, "reason": true,
		})
		if !ok {
			return
		}
		meta = parsedMeta
		rev, rErr := strconv.ParseUint(strings.TrimSpace(vals.Get("expected_rev")), 10, 64)
		if rErr != nil {
			h.writePostErr(w, r, principal, timelineFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}, http.StatusBadRequest, "invalid-expected-rev")
			return
		}
		var unc int64
		if rawUnc := strings.TrimSpace(vals.Get("clock_uncertainty_ms")); rawUnc != "" {
			v, pErr := strconv.ParseInt(rawUnc, 10, 64)
			if pErr != nil {
				h.writePostErr(w, r, principal, timelineFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}, http.StatusBadRequest, "invalid-clock-uncertainty")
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
	if !h.verifyPostCSRF(w, r, principal, meta, payload.CSRF) {
		return
	}
	if IsTimelineOffline(ctx) {
		h.writePostErr(w, r, principal, meta, http.StatusConflict, "offline-read-only")
		return
	}
	if payload.ExpectedRevision == 0 || !tlValidStrictID(payload.PredecessorID) {
		h.writePostErr(w, r, principal, meta, http.StatusBadRequest, "expected-rev-required")
		return
	}
	if err := authorizeTimelineMutation(ctx, h.cfg.Mutations.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.correct", payload.PredecessorID); err != nil {
		st, code := mapTimelineMutationErr(err, false)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	rec, err := h.cfg.Mutations.CorrectEntry(ctx, principal, CorrectTimelineEntryRequest{
		EntryID: payload.EntryID, PredecessorID: payload.PredecessorID, ExpectedRevision: payload.ExpectedRevision,
		Kind: payload.Kind, SourceTime: payload.SourceTime, Timezone: payload.Timezone, SourceRef: payload.SourceRef,
		Provenance: payload.Provenance, ClockUncertaintyMS: payload.ClockUncertaintyMS,
		Description: payload.Description, Reason: payload.Reason,
	})
	if err != nil {
		st, code := mapTimelineMutationErr(err, true)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	if wantsTimelineHTMLPost(r, meta.uiFlow) {
		writeTimelinePRGRedirect(w, buildTimelineRedirectURL(rec.CaseID, meta.retPath, "entry-corrected"), "View corrected Investigation Timeline")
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
	var meta timelineFormMeta
	if ct == "application/json" {
		if !decodeStrictTimelineJSON(w, r, &payload) {
			return
		}
	} else {
		vals, parsedMeta, ok := h.parseStrictTimelineForm(ctx, w, r, principal, map[string]bool{
			"_csrf": true, "entry_id": true, "expected_rev": true, "reason": true,
		})
		if !ok {
			return
		}
		meta = parsedMeta
		rev, rErr := strconv.ParseUint(strings.TrimSpace(vals.Get("expected_rev")), 10, 64)
		if rErr != nil {
			h.writePostErr(w, r, principal, timelineFormMeta{uiFlow: meta.uiFlow, retPath: meta.retPath}, http.StatusBadRequest, "invalid-expected-rev")
			return
		}
		payload = disputeTimelineEntryHTTPReq{
			CSRF: vals.Get("_csrf"), EntryID: vals.Get("entry_id"),
			ExpectedRevision: rev, Reason: vals.Get("reason"),
		}
	}
	if !h.verifyPostCSRF(w, r, principal, meta, payload.CSRF) {
		return
	}
	if IsTimelineOffline(ctx) {
		h.writePostErr(w, r, principal, meta, http.StatusConflict, "offline-read-only")
		return
	}
	if payload.ExpectedRevision == 0 || !tlValidStrictID(payload.EntryID) {
		h.writePostErr(w, r, principal, meta, http.StatusBadRequest, "expected-rev-required")
		return
	}
	if err := authorizeTimelineMutation(ctx, h.cfg.Mutations.policy, principal, PermTimelineManage, "CAP-INV-110", "timeline-entry.dispute", payload.EntryID); err != nil {
		st, code := mapTimelineMutationErr(err, false)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	rec, err := h.cfg.Mutations.DisputeEntryWithRevision(ctx, principal, payload.EntryID, payload.ExpectedRevision, payload.Reason)
	if err != nil {
		st, code := mapTimelineMutationErr(err, true)
		h.writePostErr(w, r, principal, meta, st, code)
		return
	}
	if wantsTimelineHTMLPost(r, meta.uiFlow) {
		writeTimelinePRGRedirect(w, buildTimelineRedirectURL(rec.CaseID, meta.retPath, "entry-disputed"), "View disputed Investigation Timeline")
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
	noticeCode string,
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
	if msg, ok := timelineNoticeMessages[noticeCode]; ok {
		sb.WriteString(`<section data-ui-notice="` + html.EscapeString(noticeCode) + `" role="status">` + html.EscapeString(msg) + `</section>`)
	}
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
		sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
		if retPath != "" {
			sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
		}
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
			sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
			sb.WriteString(`<input type="hidden" name="_case_id" value="` + html.EscapeString(caseID) + `">`)
			if retPath != "" {
				sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
			}
			sb.WriteString(`<input type="hidden" name="predecessor_id" value="` + html.EscapeString(e.ID) + `">`)
			sb.WriteString(`<input type="hidden" name="expected_rev" value="` + strconv.FormatUint(rev, 10) + `">`)
			sb.WriteString(`<input name="source_time" value="` + html.EscapeString(e.SourceTime) + `"` + disabled + `>`)
			sb.WriteString(`<input name="timezone" value="` + html.EscapeString(e.Timezone) + `"` + disabled + `>`)
			sb.WriteString(`<input name="provenance" value="` + html.EscapeString(e.Provenance) + `"` + disabled + `>`)
			sb.WriteString(`<input name="reason" placeholder="Correction reason"` + disabled + `>`)
			sb.WriteString(`<button type="submit"` + disabled + `>Correct Entry</button></form>`)

			sb.WriteString(`<form method="POST" action="/investigate/timeline/entries/dispute" data-form="timeline-dispute">`)
			sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
			sb.WriteString(`<input type="hidden" name="_ui_flow" value="prg">`)
			sb.WriteString(`<input type="hidden" name="_case_id" value="` + html.EscapeString(caseID) + `">`)
			if retPath != "" {
				sb.WriteString(`<input type="hidden" name="_return" value="` + html.EscapeString(retPath) + `">`)
			}
			sb.WriteString(`<input type="hidden" name="entry_id" value="` + html.EscapeString(e.ID) + `">`)
			sb.WriteString(`<input type="hidden" name="expected_rev" value="` + strconv.FormatUint(rev, 10) + `">`)
			sb.WriteString(`<input name="reason" placeholder="Dispute reason"` + disabled + `>`)
			sb.WriteString(`<button type="submit"` + disabled + `>Dispute Entry</button></form>`)
		}
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}
