package inspectionhost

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
	"sort"
	"strings"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

const (
	searchPageRoute       = "/investigate/event-search"
	searchPageSubmitRoute = "/investigate/event-search/submit"
	jobsPageRoute         = "/investigate/jobs"
)

// SearchReturnAuthorizerFunc enforces server-side owner authorization for non-local ?return= / return paths (F06).
type SearchReturnAuthorizerFunc func(ctx context.Context, session Session, raw string) (string, bool)

type inspectionOfflineCtxKey struct{}

// WithInspectionOffline attaches real server-side offline read-only state to the request context (F08).
func WithInspectionOffline(ctx context.Context, offline bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, inspectionOfflineCtxKey{}, offline)
}

// IsInspectionOffline reports whether the verified server session context is in offline read-only mode (F08).
func IsInspectionOffline(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(inspectionOfflineCtxKey{}).(bool)
	return v
}

// SearchPageConfig configures the server-authorized GET /investigate/event-search,
// POST /investigate/event-search/submit, and GET /investigate/jobs[/{job_id}] HTML/JSON host
// wired directly to durable SearchJobCoordinator, SearchJobStore, QueryExecutionStore,
// TelemetryEventStore, and CanonicalInspectionAccessPolicy.
type SearchPageConfig struct {
	Sessions              SessionResolver
	Coordinator           *eventsearch.SearchJobCoordinator
	JobStore              eventsearch.SearchJobStore
	ExecStore             eventsearch.QueryExecutionStore
	Events                eventsearch.TelemetryEventStore
	ReadPolicy            eventsearch.TelemetryReadPolicy
	Policy                *CanonicalInspectionAccessPolicy
	ReturnRouteAuthorizer SearchReturnAuthorizerFunc
	CSRFSecret            []byte
	Now                   func() time.Time
}

type searchPageHandler struct {
	cfg        SearchPageConfig
	csrfSecret []byte
}

func requestCredentialDigest(r *http.Request) string {
	tok := extractToken(r)
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func hasSessionCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, c := range r.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			return true
		}
	}
	return false
}

func checkInspectionSameOrigin(r *http.Request) bool {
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

func computeInspectionCSRFTokenWithDigest(secret []byte, session Session, credDigest string) string {
	mac := hmac.New(sha256.New, secret)
	parts := []string{"cmdr-inspect-csrf-v1", session.Principal, session.Tenant, session.Environment}
	if credDigest != "" {
		parts = []string{"cmdr-inspect-csrf-v2", session.Principal, session.Tenant, session.Environment, credDigest}
	}
	for _, part := range parts {
		_, _ = mac.Write([]byte(fmt.Sprintf("%d:%s|", len(part), part)))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// ComputeInspectionCSRFToken derives a session-bound HMAC-SHA256 CSRF token for same-origin forms.
func ComputeInspectionCSRFToken(secret []byte, session Session) string {
	return computeInspectionCSRFTokenWithDigest(secret, session, "")
}

// ComputeInspectionCSRFTokenForRequest derives a session- and credential-digest-bound HMAC-SHA256 CSRF token.
func ComputeInspectionCSRFTokenForRequest(secret []byte, session Session, r *http.Request) string {
	return computeInspectionCSRFTokenWithDigest(secret, session, requestCredentialDigest(r))
}

// VerifyInspectionCSRFToken validates a client-supplied CSRF token in constant time.
func VerifyInspectionCSRFToken(secret []byte, session Session, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeInspectionCSRFToken(secret, session)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// VerifyInspectionCSRFTokenForRequest validates a request-bound CSRF token in constant time,
// invalidating tokens automatically whenever the underlying session credential rotates or changes.
func VerifyInspectionCSRFTokenForRequest(secret []byte, session Session, r *http.Request, candidate string) bool {
	if len(secret) < 32 || len(candidate) != 64 {
		return false
	}
	expected := ComputeInspectionCSRFTokenForRequest(secret, session, r)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

// NewSearchPageHandler constructs the fail-closed server-authorized HTML/JSON handler
// for GET /investigate/event-search and GET /investigate/jobs[/{job_id}].
func NewSearchPageHandler(cfg SearchPageConfig) (http.Handler, error) {
	if nilAuthority(cfg.Sessions) || nilAuthority(cfg.JobStore) || nilAuthority(cfg.ExecStore) ||
		nilAuthority(cfg.Events) || nilAuthority(cfg.ReadPolicy) || cfg.Policy == nil {
		return nil, errors.New("search page handler requires non-nil session, stores, read policy, and canonical access policy")
	}
	if len(cfg.CSRFSecret) < 32 {
		return nil, errors.New("search page handler requires a CSRF secret of at least 32 bytes")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	secretCopy := append([]byte(nil), cfg.CSRFSecret...)
	return &searchPageHandler{cfg: cfg, csrfSecret: secretCopy}, nil
}

func setStrictHTMLHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

func writeSearchHTML(w http.ResponseWriter, status int, body string) {
	setStrictHTMLHeaders(w)
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body)) // #nosec G705 -- every dynamic interpolation is escaped with html.EscapeString under CSP default-src 'none'
}
func isSyntacticallySafeSearchReturnPath(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw != "" && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") &&
		!strings.Contains(raw, "..") && !strings.ContainsAny(raw, "\r\n\x00\\?") && len(raw) <= 256
}

// authorizeReturnPath enforces server-side GET-route and owner-authority verification for ?return= / return (F06).
func (h *searchPageHandler) authorizeReturnPath(ctx context.Context, session Session, raw string) string {
	raw = strings.TrimSpace(raw)
	if !isSyntacticallySafeSearchReturnPath(raw) {
		return ""
	}
	canExec := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchExecute)
	canJobRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchJobRead)
	canTelRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionTelemetryRead)
	switch {
	case raw == searchPageRoute:
		if canExec || canJobRead {
			return raw
		}
		return ""
	case raw == jobsPageRoute:
		if canJobRead {
			return raw
		}
		return ""
	case strings.HasPrefix(raw, jobsPageRoute+"/"):
		id := strings.TrimPrefix(raw, jobsPageRoute+"/")
		if !canJobRead || !canTelRead || !validRef(id) || strings.Contains(id, "/") {
			return ""
		}
		job, jErr := h.cfg.JobStore.Get(ctx, session.Tenant, id)
		if jErr != nil || job.Provenance.TenantRef != session.Tenant || job.Provenance.EnvironmentRef != session.Environment ||
			!h.allJobSourcesAllowed(ctx, session, job, true) {
			return ""
		}
		if job.State != eventsearch.JobQueued && job.State != eventsearch.JobRunning {
			if h.cfg.ExecStore == nil {
				return ""
			}
			execRec, eErr := h.cfg.ExecStore.GetExecution(ctx, session.Tenant, job.RunID)
			if eErr != nil || eventsearch.ValidateExecutionBinding(job, execRec) != nil {
				return ""
			}
			now := time.Now().UTC()
			if h.cfg.Now != nil {
				now = h.cfg.Now().UTC()
			}
			if execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
				return ""
			}
		}
		return raw
	}
	if h.cfg.ReturnRouteAuthorizer == nil {
		return ""
	}
	if allowed, ok := h.cfg.ReturnRouteAuthorizer(ctx, session, raw); ok && isSyntacticallySafeSearchReturnPath(allowed) {
		return strings.TrimSpace(allowed)
	}
	return ""
}

func (h *searchPageHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	path := r.URL.Path
	if path == searchPageSubmitRoute {
		h.serveSearchFormSubmit(w, r)
		return
	}
	isSearchPage := path == searchPageRoute
	isJobsList := path == jobsPageRoute
	isJobDetail := strings.HasPrefix(path, jobsPageRoute+"/")
	if !isSearchPage && !isJobsList && !isJobDetail {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		setStrictJSONHeaders(w)
		w.Header().Set("Allow", http.MethodGet)
		unavailable(w, http.StatusMethodNotAllowed)
		return
	}
	if r.Body != nil && r.Body != http.NoBody || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > 4096 {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	if isSearchPage {
		for k, vals := range query {
			switch k {
			case "q", "from", "to", "job_id", "return":
				if len(vals) != 1 || len(vals[0]) > 1024 || strings.ContainsAny(vals[0], "\x00\r\n") {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusBadRequest)
					return
				}
			case "source":
				if len(vals) > 16 {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusBadRequest)
					return
				}
				for _, sv := range vals {
					if !validRef(sv) {
						setStrictJSONHeaders(w)
						unavailable(w, http.StatusBadRequest)
						return
					}
				}
			default:
				// Rejects client-supplied tenant, principal, permission, environment, synthetic ui_state, or unknown params (F08).
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusBadRequest)
				return
			}
		}
	} else {
		for k, vals := range query {
			if k != "return" || len(vals) != 1 || len(vals[0]) > 256 || strings.ContainsAny(vals[0], "\x00\r\n") {
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusBadRequest)
				return
			}
		}
	}
	jobID := ""
	if isSearchPage {
		jobID = strings.TrimSpace(query.Get("job_id"))
		if jobID != "" && !validRef(jobID) {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
	} else if isJobDetail {
		jobID = strings.TrimPrefix(path, jobsPageRoute+"/")
		if !validRef(jobID) || strings.Contains(jobID, "/") {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
	}

	ctx, session, sErr := h.cfg.Sessions.ResolveInspectionSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !validStrictSessionIdent(session.Principal) ||
		!validStrictSessionIdent(session.Tenant) || !validStrictSessionIdent(session.Environment) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusUnauthorized)
		return
	}
	if _, envOK := resolvedAuthorizedEnvironments(session); !envOK {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusUnauthorized)
		return
	}

	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")

	canExec := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchExecute)
	canJobRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchJobRead)
	canTelRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionTelemetryRead)
	if !canExec && !canJobRead {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusForbidden)
			return
		}
		writeSearchHTML(w, http.StatusForbidden, renderSearchPermissionDeniedHTML(session))
		return
	}
	if (isJobsList || isJobDetail) && !canJobRead {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusForbidden)
			return
		}
		writeSearchHTML(w, http.StatusForbidden, renderSearchPermissionDeniedHTML(session))
		return
	}

	now := h.cfg.Now().UTC()
	offline := IsInspectionOffline(ctx)
	csrfTok := ComputeInspectionCSRFTokenForRequest(h.csrfSecret, session, r)
	retPath := h.authorizeReturnPath(ctx, session, query.Get("return"))

	// Handle GET /investigate/jobs (authorized tenant/environment job list).
	if isJobsList {
		allJobs, jErr := h.cfg.JobStore.ListByTenant(ctx, session.Tenant)
		if jErr != nil {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusServiceUnavailable)
			return
		}
		visible := make([]eventsearch.SearchJob, 0, len(allJobs))
		for _, j := range allJobs {
			if j.Provenance.TenantRef != session.Tenant || j.Provenance.EnvironmentRef != session.Environment {
				continue
			}
			if !h.allJobSourcesAllowed(ctx, session, j, false) {
				continue
			}
			visible = append(visible, j)
		}
		sort.Slice(visible, func(i, k int) bool { return visible[i].ID < visible[k].ID })
		effState := ""
		if offline {
			effState = "offline"
		} else if len(visible) == 0 {
			effState = "empty"
		}
		if wantsJSON {
			setStrictJSONHeaders(w)
			writeBoundedJSON(w, http.StatusOK, map[string]any{
				"tenant_ref":      session.Tenant,
				"environment_ref": session.Environment,
				"ui_state":        effState,
				"jobs":            visible,
			})
			return
		}
		writeSearchHTML(w, http.StatusOK, renderJobsListHTML(session, visible, effState, retPath))
		return
	}

	// Resolve optional job_id (either on /investigate/event-search?job_id=... or /investigate/jobs/{job_id}).
	var activeJob *eventsearch.SearchJob
	var resultPage *eventsearch.SearchResultsPage
	jobExpired := false
	if jobID != "" {
		if !canJobRead || !canTelRead {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusNotFound)
			return
		}
		job, jErr := h.cfg.JobStore.Get(ctx, session.Tenant, jobID)
		if jErr != nil || job.Provenance.TenantRef != session.Tenant || job.Provenance.EnvironmentRef != session.Environment ||
			!h.allJobSourcesAllowed(ctx, session, job, true) {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusNotFound)
			return
		}
		if job.State == eventsearch.JobQueued || job.State == eventsearch.JobRunning {
			activeJob = &job
		} else {
			execRec, eErr := h.cfg.ExecStore.GetExecution(ctx, session.Tenant, job.RunID)
			if eErr != nil || eventsearch.ValidateExecutionBinding(job, execRec) != nil {
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusNotFound)
				return
			}
			if execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
				jobExpired = true
				if isJobDetail {
					if wantsJSON {
						setStrictJSONHeaders(w)
						writeBoundedJSON(w, http.StatusGone, map[string]any{
							"error":  "search-job-expired",
							"job_id": job.ID,
						})
						return
					}
					writeSearchHTML(w, http.StatusGone, renderJobExpiredHTML(session, job.ID, retPath))
					return
				}
			} else {
				activeJob = &job
				renderedAllowed := h.allJobRenderedAllowed(ctx, session, job)
				page, pErr := eventsearch.QueryAuthorizedResults(ctx, h.cfg.JobStore, h.cfg.ExecStore, h.cfg.Events, now, eventsearch.ResultQueryRequest{
					ActorRef:               session.Principal,
					Policy:                 h.cfg.ReadPolicy,
					TenantRef:              session.Tenant,
					AuthorizedTenants:      []string{session.Tenant},
					EnvironmentRef:         session.Environment,
					AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
					JobID:                  job.ID,
					RenderedAccessAllowed:  renderedAllowed,
					Limit:                  50,
				})
				if pErr != nil {
					if errors.Is(pErr, eventsearch.ErrResultsExpired) {
						jobExpired = true
						activeJob = nil
					} else if page.JobID == "" {
						setStrictJSONHeaders(w)
						unavailable(w, http.StatusNotFound)
						return
					} else {
						resultPage = &page
					}
				} else {
					resultPage = &page
				}
			}
		}
	}

	effState := ""
	switch {
	case offline:
		effState = "offline"
	case jobExpired:
		effState = "expired"
	case activeJob != nil && (activeJob.State == eventsearch.JobQueued || activeJob.State == eventsearch.JobRunning):
		effState = "loading"
	case activeJob != nil && resultPage != nil:
		hasStale := false
		for _, sf := range resultPage.SourceFreshness {
			if sf.Stale || sf.Status == eventsearch.FreshnessStale {
				hasStale = true
				break
			}
		}
		if (resultPage.Incomplete || activeJob.State == eventsearch.JobPartial) && hasStale {
			effState = "partial-stale"
		} else if resultPage.Incomplete || activeJob.State == eventsearch.JobPartial {
			effState = "partial"
		} else if hasStale {
			effState = "stale"
		} else if len(resultPage.Rows) == 0 {
			effState = "empty"
		}
	default:
		effState = "empty"
	}

	if wantsJSON {
		setStrictJSONHeaders(w)
		payload := map[string]any{
			"tenant_ref":      session.Tenant,
			"environment_ref": session.Environment,
			"can_execute":     canExec,
			"ui_state":        effState,
			"csrf_token":      csrfTok,
		}
		if activeJob != nil {
			payload["job"] = activeJob
		}
		if resultPage != nil {
			payload["results"] = resultPage
		}
		writeBoundedJSON(w, http.StatusOK, payload)
		return
	}

	writeSearchHTML(w, http.StatusOK, renderEventSearchPageHTML(session, query, canExec, activeJob, resultPage, effState, jobExpired, csrfTok, retPath))
}

func uniqueJobSources(job eventsearch.SearchJob) []string {
	seen := make(map[string]struct{}, len(job.Provenance.Sources)+len(job.ResultRefs))
	out := make([]string, 0, len(job.Provenance.Sources)+len(job.ResultRefs))
	for _, src := range job.Provenance.Sources {
		if _, ok := seen[src]; !ok {
			seen[src] = struct{}{}
			out = append(out, src)
		}
	}
	for _, rr := range job.ResultRefs {
		if _, ok := seen[rr.Source]; !ok {
			seen[rr.Source] = struct{}{}
			out = append(out, rr.Source)
		}
	}
	return out
}

func (h *searchPageHandler) allJobSourcesAllowed(ctx context.Context, session Session, job eventsearch.SearchJob, requireTelemetry bool) bool {
	if len(job.Provenance.Sources) == 0 {
		return false
	}
	sources := uniqueJobSources(job)
	h.cfg.Policy.mu.RLock()
	for _, src := range sources {
		if !h.cfg.Policy.sources[policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: src}] {
			h.cfg.Policy.mu.RUnlock()
			return false
		}
	}
	h.cfg.Policy.mu.RUnlock()

	for _, src := range sources {
		dec, err := h.cfg.ReadPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
			ActorRef:       session.Principal,
			TenantRef:      session.Tenant,
			EnvironmentRef: session.Environment,
			JobID:          job.ID,
			RunID:          job.RunID,
			Source:         src,
		})
		if err != nil || !dec.Allowed || !dec.SearchJobReadAllowed {
			return false
		}
		if requireTelemetry && !dec.TelemetryReadAllowed {
			return false
		}
	}
	return true
}

func (h *searchPageHandler) allJobRenderedAllowed(ctx context.Context, session Session, job eventsearch.SearchJob) bool {
	sources := uniqueJobSources(job)
	if len(sources) == 0 {
		return false
	}
	for _, src := range sources {
		req := eventsearch.TelemetryReadRequest{
			ActorRef:       session.Principal,
			TenantRef:      session.Tenant,
			EnvironmentRef: session.Environment,
			JobID:          job.ID,
			RunID:          job.RunID,
			Source:         src,
		}
		polDec, pErr := h.cfg.Policy.EvaluateTelemetryRead(ctx, req)
		if pErr != nil || !polDec.Allowed || !polDec.RenderedAllowed {
			return false
		}
		readDec, rErr := h.cfg.ReadPolicy.EvaluateTelemetryRead(ctx, req)
		if rErr != nil || !readDec.Allowed || !readDec.RenderedAllowed {
			return false
		}
	}
	return true
}

func renderSearchContextBar(session Session, activeLabel, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<header role="region" aria-label="Context bar">`)
	sb.WriteString(`<span data-context="product">Investigate</span> `)
	sb.WriteString(`<span data-context="tenant">` + html.EscapeString(session.Tenant) + `</span> `)
	sb.WriteString(`<span data-context="environment">` + html.EscapeString(session.Environment) + `</span> `)
	if activeLabel != "" {
		sb.WriteString(`<span data-context="active-object">` + html.EscapeString(activeLabel) + `</span> `)
	}
	if retPath != "" {
		sb.WriteString(`<a data-context="return-link" href="` + html.EscapeString(retPath) + `">Return</a> `)
	}
	sb.WriteString(`<nav aria-label="Investigate navigation">`)
	sb.WriteString(`<a href="/investigate/event-search">Event Search</a> `)
	sb.WriteString(`<a href="/investigate/jobs">Jobs</a> `)
	sb.WriteString(`<a href="/investigate/hunts">Hunts</a> `)
	sb.WriteString(`<a href="/investigate/saved-queries">Saved Queries</a> `)
	sb.WriteString(`<a href="/investigate/cases">Cases</a> `)
	sb.WriteString(`<a href="/investigate/timeline">Timeline</a>`)
	sb.WriteString(`</nav></header>`)
	return sb.String()
}

func renderSearchStateBanner(uiState, corrID string) string {
	switch uiState {
	case "loading":
		return `<section data-ui-state="loading" aria-busy="true" role="status">Loading Event Search results...</section>`
	case "empty":
		return `<section data-ui-state="empty" role="status">No matching events in current authorized scope.</section>`
	case "partial":
		return `<section data-ui-state="partial" role="status">Partial results: one or more sources degraded or restricted.</section>`
	case "stale":
		return `<section data-ui-state="stale" role="status">Stale telemetry projection: freshness window exceeded.</section>`
	case "partial-stale":
		return `<section data-ui-state="partial-stale" role="status">Partial and stale results: source freshness degraded with incomplete coverage.</section>`
	case "error":
		return `<section data-ui-state="error" role="alert">Search surface error (correlation_id=` + html.EscapeString(corrID) + `)</section>`
	case "offline":
		return `<section data-ui-state="offline" role="status">Offline read-only mode: query execution disabled.</section>`
	case "expired":
		return `<section data-ui-state="expired" role="alert">Search job results expired; re-execute search to obtain fresh authorized results.</section>`
	default:
		return ""
	}
}

func renderSearchPermissionDeniedHTML(session Session) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Permission Denied</title></head><body>` +
		renderSearchContextBar(session, "", "") +
		`<main><section data-ui-state="permission-denied" role="alert">Permission denied for Event Search in this scope.</section></main></body></html>`
}

func renderJobExpiredHTML(session Session, jobID, retPath string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Search Job Expired</title></head><body>` +
		renderSearchContextBar(session, jobID, retPath) +
		`<main>` + renderSearchStateBanner("expired", "") + `</main></body></html>`
}

func renderJobsListHTML(session Session, jobs []eventsearch.SearchJob, uiState, retPath string) string {
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>CMDR Investigate — Search Jobs</title></head><body>`)
	sb.WriteString(renderSearchContextBar(session, "jobs", retPath))
	sb.WriteString(`<main><h1>Search Jobs</h1>`)
	sb.WriteString(renderSearchStateBanner(uiState, "jobs-list"))
	if len(jobs) > 0 {
		sb.WriteString(`<table><thead><tr><th>Job ID</th><th>State</th><th>Query</th><th>Results</th></tr></thead><tbody>`)
		for _, j := range jobs {
			sb.WriteString(`<tr><td><a href="/investigate/jobs/` + html.EscapeString(j.ID) + `">` + html.EscapeString(j.ID) + `</a></td>`)
			sb.WriteString(`<td>` + html.EscapeString(string(j.State)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(j.Provenance.QueryText) + `</td>`)
			sb.WriteString(`<td>` + fmt.Sprintf("%d", len(j.ResultRefs)) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func renderEventSearchPageHTML(
	session Session,
	query url.Values,
	canExec bool,
	activeJob *eventsearch.SearchJob,
	page *eventsearch.SearchResultsPage,
	uiState string,
	jobExpired bool,
	csrfTok string,
	retPath string,
) string {
	activeLabel := ""
	corrID := "search-view"
	if activeJob != nil {
		activeLabel = activeJob.ID
		if activeJob.Provenance.CorrelationID != "" {
			corrID = activeJob.Provenance.CorrelationID
		}
	}
	disabledAttr := ""
	if !canExec || uiState == "offline" {
		disabledAttr = " disabled"
	}
	var sb strings.Builder
	sb.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="csrf-token" content="` + html.EscapeString(csrfTok) + `"><title>CMDR Investigate — Event Search</title></head><body>`)
	sb.WriteString(renderSearchContextBar(session, activeLabel, retPath))
	sb.WriteString(`<main><h1>Event Search</h1>`)
	sb.WriteString(renderSearchStateBanner(uiState, corrID))
	sb.WriteString(`<form method="POST" action="/investigate/event-search/submit" data-surface="event-search-form">`)
	sb.WriteString(`<input type="hidden" name="_csrf" value="` + html.EscapeString(csrfTok) + `">`)
	if retPath != "" {
		sb.WriteString(`<input type="hidden" name="return" value="` + html.EscapeString(retPath) + `">`)
	}
	sb.WriteString(`<label>Query <input name="q" value="` + html.EscapeString(query.Get("q")) + `"` + disabledAttr + `></label>`)
	sb.WriteString(`<label>From <input name="from" value="` + html.EscapeString(query.Get("from")) + `"` + disabledAttr + `></label>`)
	sb.WriteString(`<label>To <input name="to" value="` + html.EscapeString(query.Get("to")) + `"` + disabledAttr + `></label>`)
	sb.WriteString(`<label>Source <input name="source" value="` + html.EscapeString(query.Get("source")) + `"` + disabledAttr + `></label>`)
	sb.WriteString(`<button type="submit"` + disabledAttr + `>Search</button></form>`)
	if activeJob != nil && !jobExpired && page != nil && len(page.Rows) > 0 {
		sb.WriteString(`<section data-section="search-results" data-job-id="` + html.EscapeString(activeJob.ID) + `" data-run-id="` + html.EscapeString(activeJob.RunID) + `">`)
		sb.WriteString(`<table><thead><tr><th>Event Ref</th><th>Source</th><th>Occurred At</th><th>Summary</th></tr></thead><tbody>`)
		for _, item := range page.Rows {
			sb.WriteString(`<tr><td>` + html.EscapeString(item.EventRef) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(item.Source) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(item.OccurredAt.UTC().Format(time.RFC3339)) + `</td>`)
			sb.WriteString(`<td>` + html.EscapeString(item.RenderedSummary) + `</td></tr>`)
		}
		sb.WriteString(`</tbody></table></section>`)
	}
	sb.WriteString(`</main></body></html>`)
	return sb.String()
}

func (h *searchPageHandler) serveSearchFormSubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		setStrictJSONHeaders(w)
		w.Header().Set("Allow", http.MethodPost)
		unavailable(w, http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" || r.Body == nil {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	if !checkInspectionSameOrigin(r) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusForbidden)
		return
	}
	ctx, session, sErr := h.cfg.Sessions.ResolveInspectionSession(r)
	if sErr != nil || ctx == nil || ctx.Err() != nil || !validStrictSessionIdent(session.Principal) ||
		!validStrictSessionIdent(session.Tenant) || !validStrictSessionIdent(session.Environment) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusUnauthorized)
		return
	}
	if _, envOK := resolvedAuthorizedEnvironments(session); !envOK {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusUnauthorized)
		return
	}

	wantsJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") &&
		!strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")

	media, _, mErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mErr != nil || (media != "application/x-www-form-urlencoded" && media != "application/json") {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusUnsupportedMediaType)
		return
	}

	var (
		csrfField    string
		queryText    string
		fromRaw      string
		toRaw        string
		rawSources   []string
		rawReturn    string
		corrID       string
		queryVersion string
		rationale    string
	)
	if media == "application/x-www-form-urlencoded" {
		rawBody, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if rErr != nil {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		vals, pErr := url.ParseQuery(string(rawBody))
		if pErr != nil {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		for k, vs := range vals {
			switch k {
			case "_csrf", "q", "from", "to", "return", "correlation_id", "query_version", "rationale":
				if len(vs) != 1 || len(vs[0]) > 1024 || strings.ContainsAny(vs[0], "\x00\r\n") {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusBadRequest)
					return
				}
			case "source":
				if len(vs) > 16 {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusBadRequest)
					return
				}
				for _, sv := range vs {
					if len(sv) > 256 || strings.ContainsAny(sv, "\x00\r\n") {
						setStrictJSONHeaders(w)
						unavailable(w, http.StatusBadRequest)
						return
					}
				}
			default:
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusBadRequest)
				return
			}
		}
		csrfField = strings.TrimSpace(vals.Get("_csrf"))
		queryText = strings.TrimSpace(vals.Get("q"))
		fromRaw = strings.TrimSpace(vals.Get("from"))
		toRaw = strings.TrimSpace(vals.Get("to"))
		rawSources = vals["source"]
		rawReturn = vals.Get("return")
		corrID = strings.TrimSpace(vals.Get("correlation_id"))
		queryVersion = strings.TrimSpace(vals.Get("query_version"))
		rationale = strings.TrimSpace(vals.Get("rationale"))
	} else {
		type submitJSON struct {
			CSRFToken     string   `json:"_csrf,omitempty"`
			Query         string   `json:"q"`
			From          string   `json:"from,omitempty"`
			To            string   `json:"to,omitempty"`
			Sources       []string `json:"sources,omitempty"`
			Return        string   `json:"return,omitempty"`
			CorrelationID string   `json:"correlation_id,omitempty"`
			QueryVersion  string   `json:"query_version,omitempty"`
			Rationale     string   `json:"rationale,omitempty"`
		}
		var body submitJSON
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		csrfField = strings.TrimSpace(body.CSRFToken)
		queryText = strings.TrimSpace(body.Query)
		fromRaw = strings.TrimSpace(body.From)
		toRaw = strings.TrimSpace(body.To)
		rawSources = body.Sources
		rawReturn = body.Return
		corrID = strings.TrimSpace(body.CorrelationID)
		queryVersion = strings.TrimSpace(body.QueryVersion)
		rationale = strings.TrimSpace(body.Rationale)
	}

	csrfHeader := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	csrfCand := csrfField
	if csrfCand == "" {
		csrfCand = csrfHeader
	} else if csrfHeader != "" && subtle.ConstantTimeCompare([]byte(csrfCand), []byte(csrfHeader)) != 1 {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusForbidden)
		return
	}
	if !VerifyInspectionCSRFTokenForRequest(h.csrfSecret, session, r, csrfCand) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusForbidden)
		return
	}
	if IsInspectionOffline(ctx) {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusConflict)
			return
		}
		writeSearchHTML(w, http.StatusConflict, renderEventSearchPageHTML(session, url.Values{"q": {queryText}, "from": {fromRaw}, "to": {toRaw}}, true, nil, nil, "offline", false, ComputeInspectionCSRFTokenForRequest(h.csrfSecret, session, r), h.authorizeReturnPath(ctx, session, rawReturn)))
		return
	}

	if !h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchExecute) {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusForbidden)
			return
		}
		writeSearchHTML(w, http.StatusForbidden, renderSearchPermissionDeniedHTML(session))
		return
	}
	if h.cfg.Coordinator == nil {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusServiceUnavailable)
		return
	}

	now := h.cfg.Now().UTC()
	if queryText == "" || len(queryText) > 1024 || strings.ContainsAny(queryText, "\x00\r\n") || !eventsearch.ValidateQueryStructure(queryText) {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		writeSearchHTML(w, http.StatusBadRequest, renderEventSearchPageHTML(session, url.Values{"q": {queryText}, "from": {fromRaw}, "to": {toRaw}}, true, nil, nil, "error", false, ComputeInspectionCSRFTokenForRequest(h.csrfSecret, session, r), h.authorizeReturnPath(ctx, session, rawReturn)))
		return
	}

	var timeStartStr, timeEndStr string
	if fromRaw == "" && toRaw == "" {
		timeEndStr = now.Format(time.RFC3339)
		timeStartStr = now.Add(-time.Hour).Format(time.RFC3339)
	} else if fromRaw == "" || toRaw == "" {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	} else {
		ft, fErr := time.Parse(time.RFC3339, fromRaw)
		tt, tErr := time.Parse(time.RFC3339, toRaw)
		if fErr != nil || tErr != nil || !ft.Before(tt) {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		timeStartStr = ft.UTC().Format(time.RFC3339)
		timeEndStr = tt.UTC().Format(time.RFC3339)
	}

	if len(rawSources) > 16 {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	policySources := h.cfg.Policy.AuthorizedSources(session.Principal, session.Tenant, session.Environment)
	authSources := make([]string, 0, len(policySources))
	authSrcSet := make(map[string]bool, len(policySources))
	for _, s := range policySources {
		dec, rErr := h.cfg.ReadPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
			ActorRef:       session.Principal,
			TenantRef:      session.Tenant,
			EnvironmentRef: session.Environment,
			Source:         s,
		})
		if rErr == nil && dec.Allowed && dec.TelemetryReadAllowed {
			authSources = append(authSources, s)
			authSrcSet[s] = true
		}
	}
	reqSources := make([]string, 0, len(rawSources))
	for _, sv := range rawSources {
		trimmed := strings.TrimSpace(sv)
		if trimmed == "" {
			continue
		}
		if !validRef(trimmed) {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		if !authSrcSet[trimmed] {
			if wantsJSON {
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusForbidden)
				return
			}
			writeSearchHTML(w, http.StatusForbidden, renderSearchPermissionDeniedHTML(session))
			return
		}
		reqSources = append(reqSources, trimmed)
	}
	if len(reqSources) == 0 {
		reqSources = append([]string(nil), authSources...)
	}
	if len(reqSources) == 0 {
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusForbidden)
			return
		}
		writeSearchHTML(w, http.StatusForbidden, renderSearchPermissionDeniedHTML(session))
		return
	}

	if queryVersion == "" {
		queryVersion = "v1"
	}
	if !validRef(queryVersion) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	if corrID == "" {
		corrID = fmt.Sprintf("corr-form-%d", now.UnixNano())
	} else if !validRef(corrID) {
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusBadRequest)
		return
	}
	if rationale == "" {
		rationale = "http-search-form-submit"
	}
	audit := eventsearch.AuditContext{ActorRef: session.Principal, Rationale: rationale}
	in := eventsearch.Input{
		TenantRef:              session.Tenant,
		AuthorizedTenants:      []string{session.Tenant},
		EnvironmentRef:         session.Environment,
		AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
		TimeStart:              timeStartStr,
		TimeEnd:                timeEndStr,
		Sources:                reqSources,
		AuthorizedSources:      authSources,
		Permissions:            h.cfg.Policy.GrantedPermissions(session.Principal, session.Tenant, session.Environment),
		QueryPresent:           true,
		QueryValid:             true,
		QueryText:              queryText,
		RequireQueryText:       true,
		CorrelationID:          corrID,
		QueryVersion:           queryVersion,
	}
	created, err := h.cfg.Coordinator.Create(ctx, in, audit)
	if err != nil {
		status := mapSearchErrorStatus(err)
		if wantsJSON {
			setStrictJSONHeaders(w)
			unavailable(w, status)
			return
		}
		if status == http.StatusForbidden {
			writeSearchHTML(w, status, renderSearchPermissionDeniedHTML(session))
			return
		}
		writeSearchHTML(w, status, renderEventSearchPageHTML(session, url.Values{"q": {queryText}, "from": {timeStartStr}, "to": {timeEndStr}}, true, nil, nil, "error", false, ComputeInspectionCSRFTokenForRequest(h.csrfSecret, session, r), h.authorizeReturnPath(ctx, session, rawReturn)))
		return
	}
	finalJob, err := h.cfg.Coordinator.Execute(ctx, session.Tenant, created.ID, audit)
	if err != nil && !isTerminalSearchState(finalJob) {
		setStrictJSONHeaders(w)
		unavailable(w, mapSearchErrorStatus(err))
		return
	}

	retPath := h.authorizeReturnPath(ctx, session, rawReturn)
	redirParams := url.Values{}
	redirParams.Set("job_id", finalJob.ID)
	redirParams.Set("q", queryText)
	redirParams.Set("from", timeStartStr)
	redirParams.Set("to", timeEndStr)
	if retPath != "" {
		redirParams.Set("return", retPath)
	}
	redirURL := searchPageRoute + "?" + redirParams.Encode()

	if wantsJSON {
		setStrictJSONHeaders(w)
		writeBoundedJSON(w, http.StatusOK, map[string]any{
			"job_id":       finalJob.ID,
			"run_id":       finalJob.RunID,
			"state":        finalJob.State,
			"redirect_url": redirURL,
			"job":          h.projectSubmittedJob(ctx, session, finalJob),
		})
		return
	}
	w.Header().Set("Location", redirURL)
	writeSearchHTML(w, http.StatusSeeOther, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Search Executed</title></head><body><a href="`+html.EscapeString(redirURL)+`">View Search Job `+html.EscapeString(finalJob.ID)+`</a></body></html>`)
}

func (h *searchPageHandler) projectSubmittedJob(ctx context.Context, session Session, job eventsearch.SearchJob) browserSearchJobResponse {
	canJobRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchJobRead)
	canTelRead := h.cfg.Policy.HasPermission(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionTelemetryRead)
	authSrcs := make(map[string]bool)
	if canJobRead && canTelRead {
		for _, s := range h.cfg.Policy.AuthorizedSources(session.Principal, session.Tenant, session.Environment) {
			dec, err := h.cfg.ReadPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
				ActorRef:       session.Principal,
				TenantRef:      session.Tenant,
				EnvironmentRef: session.Environment,
				JobID:          job.ID,
				RunID:          job.RunID,
				Source:         s,
			})
			if err == nil && dec.Allowed && dec.SearchJobReadAllowed && dec.TelemetryReadAllowed {
				authSrcs[s] = true
			}
		}
	}
	refs := make([]browserSearchResultRef, 0)
	for _, rr := range job.ResultRefs {
		if authSrcs[rr.Source] {
			refs = append(refs, browserSearchResultRef{Source: rr.Source, Ref: rr.Ref})
		}
	}
	fails := make([]browserSourceFailure, 0)
	for _, fs := range job.FailedSources {
		if authSrcs[fs.Source] {
			fails = append(fails, browserSourceFailure{Source: fs.Source, Code: fs.Code})
		}
	}
	sources := make([]string, 0)
	for _, s := range job.Provenance.Sources {
		if authSrcs[s] {
			sources = append(sources, s)
		}
	}
	return browserSearchJobResponse{
		Kind:            "search-job",
		JobID:           job.ID,
		RunID:           job.RunID,
		ParentRunID:     job.Provenance.ParentRunID,
		State:           job.State,
		FunctionalState: string(job.State),
		TenantRef:       job.Provenance.TenantRef,
		EnvironmentRef:  job.Provenance.EnvironmentRef,
		QueryRef:        job.Provenance.QueryRef,
		QueryVersion:    job.Provenance.QueryVersion,
		CorrelationID:   job.Provenance.CorrelationID,
		TimeStart:       job.Provenance.TimeStart.UTC().Format(time.RFC3339Nano),
		TimeEnd:         job.Provenance.TimeEnd.UTC().Format(time.RFC3339Nano),
		Sources:         sources,
		ResultRefs:      refs,
		FailedSources:   fails,
		SourceFreshness: []browserSourceFreshness{},
		TotalMatches:    len(refs),
	}
}

// NewUnifiedInvestigateHandlerWithPages composes the Event Inspection/Pivot handler,
// Event Search POST lifecycle handler, Inspection Actions handler, AND the server-authorized
// GET /investigate/event-search, POST /investigate/event-search/submit, and GET /investigate/jobs[/{job_id}]
// HTML/JSON page handler.
// Existing NewUnifiedInvestigateHandler remains 100% backward-compatible.
func NewUnifiedInvestigateHandlerWithPages(inspectionHandler, searchHandler, actionsHandler, pageHandler http.Handler) http.Handler {
	base := NewUnifiedInvestigateHandler(inspectionHandler, searchHandler, actionsHandler)
	ph, _ := pageHandler.(*searchPageHandler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL != nil && (r.URL.Path == searchPageRoute || r.URL.Path == searchPageSubmitRoute || r.URL.Path == jobsPageRoute || strings.HasPrefix(r.URL.Path, jobsPageRoute+"/")) {
			if pageHandler != nil {
				pageHandler.ServeHTTP(w, r)
				return
			}
		}
		if r.Method == http.MethodPost {
			if !checkInspectionSameOrigin(r) {
				setStrictJSONHeaders(w)
				unavailable(w, http.StatusForbidden)
				return
			}
			if ph != nil && hasSessionCookie(r) {
				ctx, session, sErr := ph.cfg.Sessions.ResolveInspectionSession(r)
				if sErr != nil || ctx == nil || ctx.Err() != nil || !validStrictSessionIdent(session.Principal) ||
					!validStrictSessionIdent(session.Tenant) || !validStrictSessionIdent(session.Environment) {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusUnauthorized)
					return
				}
				csrfCand := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
				if !VerifyInspectionCSRFTokenForRequest(ph.csrfSecret, session, r, csrfCand) {
					setStrictJSONHeaders(w)
					unavailable(w, http.StatusForbidden)
					return
				}
			}
		}
		base.ServeHTTP(w, r)
	})
}
