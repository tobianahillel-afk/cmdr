package inspectionhost

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
)

const pivotRoute = "/investigate/event-inspection/pivot"

// pivotHTTPRequest is an untrusted selection. Access decisions and the return
// destination are intentionally absent: both must be determined by the host.
type pivotHTTPRequest struct {
	Request
	Field        string `json:"field"`
	Value        string `json:"value"`
	ValuePresent bool   `json:"valuePresent"`
	TimeStart    string `json:"timeStart"`
	TimeEnd      string `json:"timeEnd"`
}

type browserPivotTime struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type browserPivotReturn struct {
	TenantRef      string `json:"tenantRef"`
	EnvironmentRef string `json:"environmentRef"`
	SourceRef      string `json:"sourceRef"`
	EventRef       string `json:"eventRef"`
	CorrelationID  string `json:"correlationId"`
	Origin         string `json:"origin"`
}

type browserPivotDraft struct {
	Kind             string                  `json:"kind"`
	TargetCapability string                  `json:"targetCapability"`
	TenantRef        string                  `json:"tenantRef"`
	EnvironmentRef   string                  `json:"environmentRef"`
	EventRef         string                  `json:"eventRef"`
	JobID            string                  `json:"jobId"`
	RunID            string                  `json:"runId"`
	CorrelationID    string                  `json:"correlationId"`
	Field            string                  `json:"field"`
	Value            string                  `json:"value"`
	FieldOrigin      string                  `json:"fieldOrigin"`
	SourceRef        string                  `json:"sourceRef"`
	DataSourceRef    string                  `json:"dataSourceRef"`
	TimeRange        browserPivotTime        `json:"timeRange"`
	ReturnContext    browserPivotReturn      `json:"returnContext"`
	ContextEnvelope  *contextenvelope.Result `json:"contextEnvelope,omitempty"`
	AuditRequired    bool                    `json:"auditRequired"`
}

func (h *handler) servePivot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		unavailable(w, http.StatusMethodNotAllowed)
		return
	}
	if r.URL == nil || r.URL.RawQuery != "" || r.Body == nil {
		unavailable(w, http.StatusBadRequest)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		unavailable(w, http.StatusUnsupportedMediaType)
		return
	}
	var q pivotHTTPRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil {
		unavailable(w, http.StatusBadRequest)
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF ||
		!validRef(q.TenantRef) || isWildcardScope(q.TenantRef) ||
		!validRef(q.EnvironmentRef) || isWildcardScope(q.EnvironmentRef) ||
		!validRef(q.EventRef) ||
		!validRef(q.JobID) || !validRef(q.RunID) ||
		!validRef(q.CorrelationID) || !validRef(q.SourceHint) ||
		!validField(q.Field) || !q.ValuePresent {
		unavailable(w, http.StatusBadRequest)
		return
	}
	if r.Context().Err() != nil {
		unavailable(w, http.StatusServiceUnavailable)
		return
	}
	// Legacy read-only hosts do not silently acquire pivot rights.
	if nilAuthority(h.pivot) {
		unavailable(w, http.StatusNotFound)
		return
	}
	ctx, projected, owned, session, resolvedSearch, authorized := h.authorizedInspection(r, q.Request)
	if !authorized {
		unavailable(w, http.StatusNotFound)
		return
	}
	// INV-S06: Enforce canonical SearchJob time bounds (reject client-widened dates) and correlation alignment!
	if resolvedSearch != nil {
		if resolvedSearch.CorrelationID != "" && q.CorrelationID != resolvedSearch.CorrelationID {
			unavailable(w, http.StatusNotFound)
			return
		}
		pStart, errS := time.Parse(time.RFC3339, q.TimeStart)
		pEnd, errE := time.Parse(time.RFC3339, q.TimeEnd)
		if errS != nil || errE != nil || !pStart.Before(pEnd) {
			unavailable(w, http.StatusNotFound)
			return
		}
		if !resolvedSearch.TimeStart.IsZero() && pStart.UTC().Before(resolvedSearch.TimeStart.UTC()) {
			unavailable(w, http.StatusNotFound)
			return
		}
		if !resolvedSearch.TimeEnd.IsZero() && pEnd.UTC().After(resolvedSearch.TimeEnd.UTC()) {
			unavailable(w, http.StatusNotFound)
			return
		}
	}
	// Use EXACTLY the existing Inspector projection bounds, including maps,
	// enrichments and raw/rendered content. Pivot must never copy a value
	// that the regular Inspector would reject as oversized or malformed.
	_, visible := toBrowserProjection(*projected.Projection, owned)
	if !visible || !validField(q.Field) || !boundedText(q.Value, 4096) ||
		!unambiguousPivotOrigin(projected.Projection, q.Field, q.Value) {
		unavailable(w, http.StatusNotFound)
		return
	}
	// This action-specific host decision must be independent of Event.read.
	// A readable field alone is NOT permission to copy it into a Query draft.
	allowed, err := h.pivot.CanDraftPivot(ctx, session, q.Request, q.Field, q.Value)
	if err != nil || !allowed || ctx.Err() != nil || r.Context().Err() != nil {
		unavailable(w, http.StatusNotFound)
		return
	}
	result := inspection.PreparePivot(projected.Projection, inspection.PivotSelection{
		Field: q.Field, Value: q.Value, ValuePresent: q.ValuePresent,
		ValueAuthorized: true, TimeStart: q.TimeStart, TimeEnd: q.TimeEnd,
		ReturnOrigin: "event-search",
	})
	if !result.Allowed || result.Draft == nil || ctx.Err() != nil || r.Context().Err() != nil {
		unavailable(w, http.StatusNotFound)
		return
	}
	d := result.Draft
	envProj := contextenvelope.ProjectAuthorized(ctx, contextenvelope.Input{
		SourceProduct:                  "Investigate",
		DestinationProduct:             "Investigate",
		SourceTenantRef:                session.Tenant,
		DestinationTenantRef:           session.Tenant,
		EnvironmentRef:                 session.Environment,
		EnvironmentTenantRef:           session.Tenant,
		DestinationRequiresEnvironment: true,
		EnvironmentCompatible:          true,
		DestinationAuthorization:       contextenvelope.AuthorizationAllow,
		ContextFresh:                   true,
		ReturnOrigin:                   "/investigate/event-search",
	}, pivotReturnAuthorizer{session: session})
	if envProj.Error != "" || envProj.State != contextenvelope.StateContextValid || !envProj.ProtectedRefsVisible {
		unavailable(w, http.StatusNotFound)
		return
	}
	response := browserPivotDraft{
		Kind: "pivot-draft", TargetCapability: d.TargetCapability,
		TenantRef: d.TenantRef, EnvironmentRef: d.EnvironmentRef,
		EventRef: d.EventRef, JobID: q.JobID, RunID: q.RunID,
		CorrelationID: d.CorrelationID, Field: d.Field, Value: d.Value,
		FieldOrigin: d.FieldOrigin, SourceRef: d.SourceRef,
		DataSourceRef: d.DataSourceRef,
		TimeRange:     browserPivotTime{Start: d.TimeRange.Start, End: d.TimeRange.End},
		ReturnContext: browserPivotReturn{
			TenantRef:      d.ReturnContext.TenantRef,
			EnvironmentRef: d.ReturnContext.EnvironmentRef,
			SourceRef:      d.ReturnContext.SourceRef,
			EventRef:       d.ReturnContext.EventRef,
			CorrelationID:  d.ReturnContext.CorrelationID,
			Origin:         d.ReturnContext.Origin,
		},
		ContextEnvelope: &envProj,
		AuditRequired:   result.AuditRequired,
	}
	data, err := json.Marshal(response)
	if err != nil || len(data)+1 > maxResponseBytes || ctx.Err() != nil || r.Context().Err() != nil {
		unavailable(w, http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(data, '\n'))
}

// Reject ambiguous field/value provenance instead of pretending that the
// first matching map is authoritative. The core's deterministic origin
// precedence is appropriate only when exactly one origin matches.
func unambiguousPivotOrigin(p *inspection.Projection, field, value string) bool {
	if p == nil {
		return false
	}
	count := 0
	for _, fields := range []map[string]string{p.SourceFields, p.NormalizedFields, p.RawDerivedSensitive} {
		if presentValue, exists := fields[field]; exists && presentValue == value {
			count++
		}
	}
	for _, enrichment := range p.Enrichments {
		if presentValue, exists := enrichment.Values[field]; exists && presentValue == value {
			count++
		}
	}
	return count == 1
}
