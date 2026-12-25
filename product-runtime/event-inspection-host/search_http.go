package inspectionhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

const (
	searchExecuteRoute = "/investigate/event-search/execute"
	searchStatusRoute  = "/investigate/event-search/status"
	searchCancelRoute  = "/investigate/event-search/cancel"
	searchRetryRoute   = "/investigate/event-search/retry"
	searchResultsRoute = "/investigate/event-search/results"
)

// SearchHTTPConfig binds authenticated HTTP Event Search lifecycle endpoints directly
// to authoritative eventsearch components without trusting browser-supplied permissions (INV-S09).
type SearchHTTPConfig struct {
	Sessions     SessionResolver
	Coordinator  *eventsearch.SearchJobCoordinator
	JobStore     eventsearch.SearchJobStore
	ExecStore    eventsearch.QueryExecutionStore
	Events       eventsearch.TelemetryEventStore
	ReadPolicy   eventsearch.TelemetryReadPolicy
	Policy       *CanonicalInspectionAccessPolicy
	Now          func() time.Time
	BaseContext  context.Context
	AsyncTimeout time.Duration
}

type searchHandler struct {
	cfg          SearchHTTPConfig
	baseCtx      context.Context
	cancel       context.CancelFunc
	asyncTimeout time.Duration
	asyncMu      sync.Mutex
	closed       bool
	asyncWg      sync.WaitGroup
}

// NewSearchHandler constructs an authenticated HTTP handler for Event Search lifecycle routes:
// POST /investigate/event-search/{execute,status,cancel,retry,results}.
func NewSearchHandler(cfg SearchHTTPConfig) (http.Handler, error) {
	if nilAuthority(cfg.Sessions) || cfg.Coordinator == nil || nilAuthority(cfg.JobStore) ||
		nilAuthority(cfg.ExecStore) || nilAuthority(cfg.Events) || nilAuthority(cfg.ReadPolicy) || cfg.Policy == nil {
		return nil, errors.New("search HTTP handler requires non-nil session, coordinator, stores, and canonical policies")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	parent := cfg.BaseContext
	if parent == nil {
		parent = context.Background()
	}
	timeout := cfg.AsyncTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	baseCtx, cancel := context.WithCancel(parent)
	return &searchHandler{
		cfg:          cfg,
		baseCtx:      baseCtx,
		cancel:       cancel,
		asyncTimeout: timeout,
	}, nil
}

// Close cancels lifecycle-managed background search executions and waits for completion
// without racing against concurrent dispatchAsync WaitGroup.Add calls (R4-P2-01).
func (h *searchHandler) Close() {
	if h == nil {
		return
	}
	h.asyncMu.Lock()
	h.closed = true
	h.cancel()
	h.asyncMu.Unlock()
	h.asyncWg.Wait()
}

// dispatchAsync schedules Coordinator.Execute under a lifecycle-managed bounded context
// so async:true execute/retry requests genuinely advance queued -> running -> terminal (Codex P2).
func (h *searchHandler) dispatchAsync(tenantRef, jobID string, audit eventsearch.AuditContext) {
	h.asyncMu.Lock()
	if h.closed || h.baseCtx.Err() != nil {
		h.asyncMu.Unlock()
		return
	}
	h.asyncWg.Add(1)
	h.asyncMu.Unlock()
	go func() {
		defer h.asyncWg.Done()
		execCtx, cancel := context.WithTimeout(h.baseCtx, h.asyncTimeout)
		defer cancel()
		_, _ = h.cfg.Coordinator.Execute(execCtx, tenantRef, jobID, audit)
	}()
}

type searchExecuteHTTPRequest struct {
	TenantRef      string   `json:"tenantRef"`
	EnvironmentRef string   `json:"environmentRef"`
	TimeStart      string   `json:"timeStart"`
	TimeEnd        string   `json:"timeEnd"`
	Sources        []string `json:"sources"`
	QueryText      string   `json:"queryText"`
	QueryRef       string   `json:"queryRef,omitempty"`
	SavedAssetID   string   `json:"savedAssetId,omitempty"`
	QueryVersion   string   `json:"queryVersion"`
	CorrelationID  string   `json:"correlationId"`
	Rationale      string   `json:"rationale,omitempty"`
	Async          bool     `json:"async,omitempty"`
}

type searchJobIDHTTPRequest struct {
	TenantRef      string `json:"tenantRef"`
	EnvironmentRef string `json:"environmentRef"`
	JobID          string `json:"jobId"`
	RunID          string `json:"runId,omitempty"`
	Rationale      string `json:"rationale,omitempty"`
	Async          bool   `json:"async,omitempty"`
}

type searchResultsHTTPRequest struct {
	TenantRef             string `json:"tenantRef"`
	EnvironmentRef        string `json:"environmentRef"`
	JobID                 string `json:"jobId"`
	RunID                 string `json:"runId,omitempty"`
	RawAccessAllowed      bool   `json:"rawAccessAllowed,omitempty"`
	RenderedAccessAllowed bool   `json:"renderedAccessAllowed,omitempty"`
	Offset                int    `json:"offset,omitempty"`
	Limit                 int    `json:"limit,omitempty"`
	AggregateByField      string `json:"aggregateByField,omitempty"`
}

type browserSearchResultRef struct {
	Source string `json:"source"`
	Ref    string `json:"ref"`
}

type browserSourceFailure struct {
	Source string `json:"source"`
	Code   string `json:"code"`
}

type browserSourceFreshness struct {
	Source      string                            `json:"source"`
	Status      eventsearch.SourceFreshnessStatus `json:"status"`
	Available   bool                              `json:"available"`
	Stale       bool                              `json:"stale"`
	CheckedAt   string                            `json:"checkedAt,omitempty"`
	ExpiresAt   string                            `json:"expiresAt,omitempty"`
	FailureCode string                            `json:"failureCode,omitempty"`
}

type browserSearchJobResponse struct {
	Kind            string                   `json:"kind"`
	JobID           string                   `json:"jobId"`
	RunID           string                   `json:"runId"`
	ParentRunID     string                   `json:"parentRunId,omitempty"`
	State           eventsearch.JobState     `json:"state"`
	FunctionalState string                   `json:"functionalState"`
	Expired         bool                     `json:"expired"`
	TenantRef       string                   `json:"tenantRef"`
	EnvironmentRef  string                   `json:"environmentRef"`
	QueryRef        string                   `json:"queryRef,omitempty"`
	QueryVersion    string                   `json:"queryVersion"`
	CorrelationID   string                   `json:"correlationId"`
	TimeStart       string                   `json:"timeStart"`
	TimeEnd         string                   `json:"timeEnd"`
	Sources         []string                 `json:"sources"`
	ResultRefs      []browserSearchResultRef `json:"resultRefs"`
	FailedSources   []browserSourceFailure   `json:"failedSources"`
	SourceFreshness []browserSourceFreshness `json:"sourceFreshness"`
	TotalMatches    int                      `json:"totalMatches"`
}

type browserTabularRow struct {
	TenantRef       string            `json:"tenantRef"`
	EnvironmentRef  string            `json:"environmentRef"`
	EventRef        string            `json:"eventRef"`
	Source          string            `json:"source"`
	OccurredAt      string            `json:"occurredAt"`
	IngestedAt      string            `json:"ingestedAt"`
	Fields          map[string]string `json:"fields"`
	RenderedSummary string            `json:"renderedSummary,omitempty"`
	RawPayload      string            `json:"rawPayload,omitempty"`
}

type browserAggregateBucket struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}

type browserReadFailure struct {
	Source   string                         `json:"source"`
	EventRef string                         `json:"eventRef,omitempty"`
	Kind     eventsearch.EventReadErrorKind `json:"kind"`
	Code     string                         `json:"code"`
}

type browserSearchResultsResponse struct {
	Kind               string                   `json:"kind"`
	JobID              string                   `json:"jobId"`
	RunID              string                   `json:"runId"`
	JobState           eventsearch.JobState     `json:"jobState"`
	FunctionalState    string                   `json:"functionalState"`
	Expired            bool                     `json:"expired"`
	Incomplete         bool                     `json:"incomplete"`
	MissingResultCount int                      `json:"missingResultCount"`
	ReadFailures       []browserReadFailure     `json:"readFailures"`
	TotalMatches       int                      `json:"totalMatches"`
	Offset             int                      `json:"offset"`
	Limit              int                      `json:"limit"`
	Rows               []browserTabularRow      `json:"rows"`
	Aggregations       []browserAggregateBucket `json:"aggregations"`
	FailedSources      []browserSourceFailure   `json:"failedSources"`
	SourceFreshness    []browserSourceFreshness `json:"sourceFreshness"`
}

func setStrictJSONHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Access-Control-Allow-Origin", "")
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, dst any) int {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		return http.StatusMethodNotAllowed
	}
	if r.URL == nil || r.URL.RawQuery != "" || r.Body == nil {
		return http.StatusBadRequest
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return http.StatusUnsupportedMediaType
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return http.StatusBadRequest
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return http.StatusBadRequest
	}
	if r.Context().Err() != nil {
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

func writeBoundedJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil || len(data)+1 > maxResponseBytes {
		unavailable(w, http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

func (h *searchHandler) resolveScopedSession(r *http.Request, tenantRef, envRef string) (context.Context, Session, bool) {
	if !validStrictSessionIdent(tenantRef) || !validStrictSessionIdent(envRef) {
		return nil, Session{}, false
	}
	ctx, session, err := h.cfg.Sessions.ResolveInspectionSession(r)
	if err != nil || ctx == nil || ctx.Err() != nil ||
		!validStrictSessionIdent(session.Principal) ||
		session.Tenant != tenantRef || session.Environment != envRef {
		return nil, Session{}, false
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return nil, Session{}, false
	}
	return ctx, session, true
}

func (h *searchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setStrictJSONHeaders(w)
	if r.URL == nil {
		unavailable(w, http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case searchExecuteRoute:
		h.serveExecute(w, r)
	case searchStatusRoute:
		h.serveStatus(w, r)
	case searchCancelRoute:
		h.serveCancel(w, r)
	case searchRetryRoute:
		h.serveRetry(w, r)
	case searchResultsRoute:
		h.serveResults(w, r)
	default:
		unavailable(w, http.StatusNotFound)
	}
}

func (h *searchHandler) serveExecute(w http.ResponseWriter, r *http.Request) {
	var q searchExecuteHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	ctx, session, ok := h.resolveScopedSession(r, q.TenantRef, q.EnvironmentRef)
	if !ok {
		unavailable(w, http.StatusNotFound)
		return
	}
	rationale := strings.TrimSpace(q.Rationale)
	if rationale == "" {
		rationale = "http-search-execute"
	}
	audit := eventsearch.AuditContext{ActorRef: session.Principal, Rationale: rationale}
	in := eventsearch.Input{
		TenantRef:              session.Tenant,
		AuthorizedTenants:      []string{session.Tenant},
		EnvironmentRef:         session.Environment,
		AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
		TimeStart:              q.TimeStart,
		TimeEnd:                q.TimeEnd,
		Sources:                append([]string(nil), q.Sources...),
		AuthorizedSources:      h.cfg.Policy.AuthorizedSources(session.Principal, session.Tenant, session.Environment),
		Permissions:            h.cfg.Policy.GrantedPermissions(session.Principal, session.Tenant, session.Environment),
		QueryPresent:           strings.TrimSpace(q.QueryText) != "",
		QueryValid:             eventsearch.ValidateQueryStructure(q.QueryText),
		QueryText:              q.QueryText,
		RequireQueryText:       true,
		CorrelationID:          q.CorrelationID,
		QueryVersion:           q.QueryVersion,
		QueryRef:               q.QueryRef,
		SavedAssetID:           q.SavedAssetID,
	}
	created, err := h.cfg.Coordinator.Create(ctx, in, audit)
	if err != nil {
		unavailable(w, mapSearchErrorStatus(err))
		return
	}
	if q.Async {
		resp := h.toJobResponse(ctx, session, created)
		h.dispatchAsync(session.Tenant, created.ID, audit)
		writeBoundedJSON(w, http.StatusOK, resp)
		return
	}
	finalJob, err := h.cfg.Coordinator.Execute(ctx, session.Tenant, created.ID, audit)
	if err != nil && !isTerminalSearchState(finalJob) {
		unavailable(w, mapSearchErrorStatus(err))
		return
	}
	writeBoundedJSON(w, http.StatusOK, h.toJobResponse(ctx, session, finalJob))
}

func (h *searchHandler) serveStatus(w http.ResponseWriter, r *http.Request) {
	var q searchJobIDHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validRef(q.JobID) || (q.RunID != "" && !validRef(q.RunID)) {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, session, ok := h.resolveScopedSession(r, q.TenantRef, q.EnvironmentRef)
	if !ok {
		unavailable(w, http.StatusNotFound)
		return
	}
	audit := eventsearch.AuditContext{ActorRef: session.Principal, Rationale: "http-search-status"}
	job, err := h.cfg.Coordinator.Get(ctx, session.Tenant, q.JobID, audit)
	if err != nil || job.Provenance.EnvironmentRef != session.Environment || (q.RunID != "" && job.RunID != q.RunID) {
		unavailable(w, http.StatusNotFound)
		return
	}
	writeBoundedJSON(w, http.StatusOK, h.toJobResponse(ctx, session, job))
}

func (h *searchHandler) serveCancel(w http.ResponseWriter, r *http.Request) {
	var q searchJobIDHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validRef(q.JobID) || (q.RunID != "" && !validRef(q.RunID)) {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, session, ok := h.resolveScopedSession(r, q.TenantRef, q.EnvironmentRef)
	if !ok {
		unavailable(w, http.StatusNotFound)
		return
	}
	rationale := strings.TrimSpace(q.Rationale)
	if rationale == "" {
		rationale = "http-search-cancel"
	}
	audit := eventsearch.AuditContext{ActorRef: session.Principal, Rationale: rationale}
	job, err := h.cfg.Coordinator.Get(ctx, session.Tenant, q.JobID, audit)
	if err != nil || job.Provenance.EnvironmentRef != session.Environment || (q.RunID != "" && job.RunID != q.RunID) {
		unavailable(w, http.StatusNotFound)
		return
	}
	cancelled, err := h.cfg.Coordinator.Cancel(ctx, session.Tenant, q.JobID, audit)
	if err != nil {
		unavailable(w, mapSearchErrorStatus(err))
		return
	}
	writeBoundedJSON(w, http.StatusOK, h.toJobResponse(ctx, session, cancelled))
}

func (h *searchHandler) serveRetry(w http.ResponseWriter, r *http.Request) {
	var q searchJobIDHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validRef(q.JobID) || (q.RunID != "" && !validRef(q.RunID)) {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, session, ok := h.resolveScopedSession(r, q.TenantRef, q.EnvironmentRef)
	if !ok {
		unavailable(w, http.StatusNotFound)
		return
	}
	rationale := strings.TrimSpace(q.Rationale)
	if rationale == "" {
		rationale = "http-search-retry"
	}
	audit := eventsearch.AuditContext{ActorRef: session.Principal, Rationale: rationale}
	job, err := h.cfg.Coordinator.Get(ctx, session.Tenant, q.JobID, audit)
	if err != nil || job.Provenance.EnvironmentRef != session.Environment || (q.RunID != "" && job.RunID != q.RunID) {
		unavailable(w, http.StatusNotFound)
		return
	}
	retried, err := h.cfg.Coordinator.Retry(ctx, session.Tenant, q.JobID, audit)
	if err != nil {
		unavailable(w, mapSearchErrorStatus(err))
		return
	}
	if q.Async {
		resp := h.toJobResponse(ctx, session, retried)
		h.dispatchAsync(session.Tenant, retried.ID, audit)
		writeBoundedJSON(w, http.StatusOK, resp)
		return
	}
	finalJob, err := h.cfg.Coordinator.Execute(ctx, session.Tenant, retried.ID, audit)
	if err != nil && !isTerminalSearchState(finalJob) {
		unavailable(w, mapSearchErrorStatus(err))
		return
	}
	writeBoundedJSON(w, http.StatusOK, h.toJobResponse(ctx, session, finalJob))
}

func (h *searchHandler) serveResults(w http.ResponseWriter, r *http.Request) {
	var q searchResultsHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validRef(q.JobID) || (q.RunID != "" && !validRef(q.RunID)) {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, session, ok := h.resolveScopedSession(r, q.TenantRef, q.EnvironmentRef)
	if !ok {
		unavailable(w, http.StatusNotFound)
		return
	}
	if q.RunID != "" {
		job, jErr := h.cfg.JobStore.Get(ctx, session.Tenant, q.JobID)
		if jErr != nil || job.Provenance.EnvironmentRef != session.Environment || job.RunID != q.RunID {
			unavailable(w, http.StatusNotFound)
			return
		}
	}
	now := h.cfg.Now().UTC()
	page, err := eventsearch.QueryAuthorizedResults(ctx, h.cfg.JobStore, h.cfg.ExecStore, h.cfg.Events, now, eventsearch.ResultQueryRequest{
		ActorRef:               session.Principal,
		Policy:                 h.cfg.ReadPolicy,
		TenantRef:              session.Tenant,
		AuthorizedTenants:      []string{session.Tenant},
		EnvironmentRef:         session.Environment,
		AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
		JobID:                  q.JobID,
		RawAccessAllowed:       q.RawAccessAllowed,
		RenderedAccessAllowed:  q.RenderedAccessAllowed,
		Offset:                 q.Offset,
		Limit:                  q.Limit,
		AggregateByField:       q.AggregateByField,
	})
	if err != nil && !errors.Is(err, eventsearch.ErrResultsExpired) {
		if page.JobID == "" {
			unavailable(w, mapSearchErrorStatus(err))
			return
		}
	}
	if q.RunID != "" && page.RunID != q.RunID {
		unavailable(w, http.StatusNotFound)
		return
	}
	resp := toBrowserSearchResults(page)
	if errors.Is(err, eventsearch.ErrResultsExpired) {
		writeBoundedJSON(w, http.StatusGone, resp)
		return
	}
	if err != nil {
		writeBoundedJSON(w, http.StatusPartialContent, resp)
		return
	}
	writeBoundedJSON(w, http.StatusOK, resp)
}

func isTerminalSearchState(job eventsearch.SearchJob) bool {
	if job.ID == "" {
		return false
	}
	switch job.State {
	case eventsearch.JobCompleted, eventsearch.JobPartial, eventsearch.JobFailed, eventsearch.JobCancelled:
		return true
	default:
		return false
	}
}

func mapSearchErrorStatus(err error) int {
	switch {
	case errors.Is(err, eventsearch.ErrIllegalTransition), errors.Is(err, eventsearch.ErrDuplicateExecution):
		return http.StatusConflict
	case errors.Is(err, eventsearch.ErrResultsExpired):
		return http.StatusGone
	case errors.Is(err, eventsearch.ErrInvalidPredicate), errors.Is(err, eventsearch.ErrInvalidIdentity), errors.Is(err, eventsearch.ErrInvalidAuditContext):
		return http.StatusBadRequest
	case errors.Is(err, eventsearch.ErrInvalidStore), errors.Is(err, eventsearch.ErrTelemetryInfrastructure):
		return http.StatusServiceUnavailable
	default:
		return http.StatusNotFound
	}
}

func (h *searchHandler) toJobResponse(ctx context.Context, session Session, job eventsearch.SearchJob) browserSearchJobResponse {
	authSrcs := map[string]bool{}
	for _, s := range h.cfg.Policy.AuthorizedSources(session.Principal, session.Tenant, session.Environment) {
		if h.cfg.ReadPolicy != nil {
			dec, err := h.cfg.ReadPolicy.EvaluateTelemetryRead(ctx, eventsearch.TelemetryReadRequest{
				ActorRef: session.Principal, TenantRef: session.Tenant, EnvironmentRef: session.Environment,
				JobID: job.ID, RunID: job.RunID, Source: s,
			})
			if err != nil || !dec.Allowed || !dec.SearchJobReadAllowed || !dec.TelemetryReadAllowed {
				continue
			}
		}
		authSrcs[s] = true
	}
	refs := make([]browserSearchResultRef, 0, len(job.ResultRefs))
	for _, ref := range job.ResultRefs {
		if authSrcs[ref.Source] {
			refs = append(refs, browserSearchResultRef{Source: ref.Source, Ref: ref.Ref})
		}
	}
	fails := make([]browserSourceFailure, 0, len(job.FailedSources))
	for _, f := range job.FailedSources {
		if authSrcs[f.Source] {
			fails = append(fails, browserSourceFailure{Source: f.Source, Code: f.Code})
		}
	}
	fresh := make([]browserSourceFreshness, 0)
	expired := false
	functionalState := string(job.State)
	if job.State == eventsearch.JobCompleted || job.State == eventsearch.JobPartial {
		execRec, err := h.cfg.ExecStore.GetExecution(ctx, session.Tenant, job.RunID)
		if err != nil || eventsearch.ValidateExecutionBinding(job, execRec) != nil {
			// P1-04 / INV-S06: Fail closed when execution record is missing or tampered; never return unverified ResultRefs!
			refs = make([]browserSearchResultRef, 0)
			functionalState = string(eventsearch.JobFailed)
		} else {
			if execRec.ExpiresAt.IsZero() || !h.cfg.Now().UTC().Before(execRec.ExpiresAt.UTC()) {
				expired = true
				functionalState = eventsearch.FunctionalJobStateExpired
				refs = make([]browserSearchResultRef, 0)
			}
			for _, fr := range execRec.SourceFreshness {
				if authSrcs[fr.Source] {
					fresh = append(fresh, toBrowserFreshness(fr))
				}
			}
		}
	}
	sources := make([]string, 0, len(job.Provenance.Sources))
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
		FunctionalState: functionalState,
		Expired:         expired,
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
		SourceFreshness: fresh,
		TotalMatches:    len(refs),
	}
}

func toBrowserFreshness(fr eventsearch.SourceFreshness) browserSourceFreshness {
	out := browserSourceFreshness{
		Source:      fr.Source,
		Status:      fr.Status,
		Available:   fr.Available,
		Stale:       fr.Stale,
		FailureCode: fr.FailureCode,
	}
	if !fr.CheckedAt.IsZero() {
		out.CheckedAt = fr.CheckedAt.UTC().Format(time.RFC3339Nano)
	}
	if !fr.ExpiresAt.IsZero() {
		out.ExpiresAt = fr.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return out
}

func toBrowserSearchResults(page eventsearch.SearchResultsPage) browserSearchResultsResponse {
	rows := make([]browserTabularRow, 0, len(page.Rows))
	for _, r := range page.Rows {
		rows = append(rows, browserTabularRow{
			TenantRef:       r.TenantRef,
			EnvironmentRef:  r.EnvironmentRef,
			EventRef:        r.EventRef,
			Source:          r.Source,
			OccurredAt:      r.OccurredAt.UTC().Format(time.RFC3339Nano),
			IngestedAt:      r.IngestedAt.UTC().Format(time.RFC3339Nano),
			Fields:          nonNilStringMap(r.Fields),
			RenderedSummary: r.RenderedSummary,
			RawPayload:      r.RawPayload,
		})
	}
	aggs := make([]browserAggregateBucket, 0, len(page.Aggregations))
	for _, a := range page.Aggregations {
		aggs = append(aggs, browserAggregateBucket{Key: a.Key, Count: a.Count})
	}
	fails := make([]browserSourceFailure, 0, len(page.FailedSources))
	for _, f := range page.FailedSources {
		fails = append(fails, browserSourceFailure{Source: f.Source, Code: f.Code})
	}
	fresh := make([]browserSourceFreshness, 0, len(page.SourceFreshness))
	for _, fr := range page.SourceFreshness {
		fresh = append(fresh, toBrowserFreshness(fr))
	}
	readFails := make([]browserReadFailure, 0, len(page.ReadFailures))
	for _, rf := range page.ReadFailures {
		readFails = append(readFails, browserReadFailure{
			Source:   rf.Source,
			EventRef: rf.EventRef,
			Kind:     rf.Kind,
			Code:     rf.Code,
		})
	}
	return browserSearchResultsResponse{
		Kind:               "search-results",
		JobID:              page.JobID,
		RunID:              page.RunID,
		JobState:           page.JobState,
		FunctionalState:    page.FunctionalState,
		Expired:            page.Expired,
		Incomplete:         page.Incomplete,
		MissingResultCount: page.MissingResultCount,
		ReadFailures:       readFails,
		TotalMatches:       page.TotalMatches,
		Offset:             page.Offset,
		Limit:              page.Limit,
		Rows:               rows,
		Aggregations:       aggs,
		FailedSources:      fails,
		SourceFreshness:    fresh,
	}
}
