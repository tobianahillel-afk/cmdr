package inspectionhost

import (
	"context"
	"errors"
	"strings"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

// SearchResultAccessPolicy authorizes whether a principal may inspect a specific Search Job
// and telemetry source within its session scope.
type SearchResultAccessPolicy interface {
	CanReadSearchJobSource(ctx context.Context, session Session, jobID, source string) (bool, error)
}

// SearchJobStoreOwner is a production SearchOwner adapter backed directly by an authoritative
// eventsearch.SearchJobStore, optional eventsearch.QueryExecutionStore, and source access policy.
// It verifies tenant/environment binding, completed/partial job state, exact RunID & CorrelationID
// alignment, execution record binding & expiry (INV-S06 / INV-S10), and composite (Source, EventRef) membership.
type SearchJobStoreOwner struct {
	jobs   eventsearch.SearchJobStore
	execs  eventsearch.QueryExecutionStore
	policy SearchResultAccessPolicy
	now    func() time.Time
}

// ResolvedSearchResult holds the verified canonical SearchJob, optional QueryExecutionRecord,
// and immutable provenance resolved by CanonicalSearchOwner (INV-S06).
type ResolvedSearchResult struct {
	Job           eventsearch.SearchJob
	ExecRecord    *eventsearch.QueryExecutionRecord
	MatchedSource string
	TimeStart     time.Time
	TimeEnd       time.Time
	CorrelationID string
	QueryRef      string
	QueryVersion  string
}

// CanonicalSearchOwner is an optional stricter interface implemented by SearchJobStoreOwner
// that exposes canonical SearchJob time bounds, correlation ID, and query provenance to HTTP handlers.
type CanonicalSearchOwner interface {
	ResolveAuthorizedSearchResult(ctx context.Context, session Session, query Request) (ResolvedSearchResult, bool, error)
}

// NewSearchJobStoreOwner constructs a fail-closed SearchOwner backed by eventsearch.SearchJobStore.
func NewSearchJobStoreOwner(jobs eventsearch.SearchJobStore, policy SearchResultAccessPolicy) (*SearchJobStoreOwner, error) {
	if nilAuthority(jobs) || nilAuthority(policy) {
		return nil, errors.New("search job store owner requires non-nil job store and access policy")
	}
	return &SearchJobStoreOwner{
		jobs:   jobs,
		policy: policy,
		now:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// WithExecutionStore binds an authoritative QueryExecutionStore so inspection & pivot verify
// full execution-record alignment and TTL expiry fail-closed (INV-S06 / INV-S10).
func (o *SearchJobStoreOwner) WithExecutionStore(execs eventsearch.QueryExecutionStore) *SearchJobStoreOwner {
	if o != nil && !nilAuthority(execs) {
		o.execs = execs
	}
	return o
}

// WithClock overrides the clock used for execution expiry enforcement.
func (o *SearchJobStoreOwner) WithClock(fn func() time.Time) *SearchJobStoreOwner {
	if o != nil && fn != nil {
		o.now = fn
	}
	return o
}

// ResolveAuthorizedSearchResult verifies canonical SearchJob ownership, exact RunID & CorrelationID,
// optional QueryExecutionRecord binding & expiry, composite (SourceHint, EventRef) membership,
// and live per-source authorization (INV-S06).
func (o *SearchJobStoreOwner) ResolveAuthorizedSearchResult(ctx context.Context, session Session, query Request) (ResolvedSearchResult, bool, error) {
	if o == nil || nilAuthority(o.jobs) || nilAuthority(o.policy) || ctx == nil || ctx.Err() != nil {
		return ResolvedSearchResult{}, false, nil
	}
	if session.Tenant != query.TenantRef || session.Environment != query.EnvironmentRef {
		return ResolvedSearchResult{}, false, nil
	}
	job, err := o.jobs.Get(ctx, session.Tenant, query.JobID)
	if err != nil {
		return ResolvedSearchResult{}, false, nil
	}
	if job.Provenance.TenantRef != session.Tenant || job.Provenance.EnvironmentRef != session.Environment {
		return ResolvedSearchResult{}, false, nil
	}
	if job.RunID != query.RunID {
		return ResolvedSearchResult{}, false, nil
	}
	// INV-S06: Enforce canonical CorrelationID binding when present on the job.
	if job.Provenance.CorrelationID != "" && query.CorrelationID != "" && job.Provenance.CorrelationID != query.CorrelationID {
		return ResolvedSearchResult{}, false, nil
	}
	if job.State != eventsearch.JobCompleted && job.State != eventsearch.JobPartial {
		return ResolvedSearchResult{}, false, nil
	}
	matchedSource := ""
	for _, ref := range job.ResultRefs {
		if ref.Ref == query.EventRef && ref.Source == query.SourceHint {
			matchedSource = ref.Source
			break
		}
	}
	if matchedSource == "" {
		return ResolvedSearchResult{}, false, nil
	}

	var execPtr *eventsearch.QueryExecutionRecord
	if !nilAuthority(o.execs) {
		execRec, eErr := o.execs.GetExecution(ctx, session.Tenant, job.RunID)
		if eErr != nil {
			return ResolvedSearchResult{}, false, nil
		}
		if err := eventsearch.ValidateExecutionBinding(job, execRec); err != nil {
			return ResolvedSearchResult{}, false, nil
		}
		nowFn := o.now
		if nowFn == nil {
			nowFn = func() time.Time { return time.Now().UTC() }
		}
		if !nowFn().UTC().Before(execRec.ExpiresAt.UTC()) {
			return ResolvedSearchResult{}, false, nil
		}
		inExec := false
		for _, ref := range execRec.ResultRefs {
			if ref.Ref == query.EventRef && ref.Source == query.SourceHint {
				inExec = true
				break
			}
		}
		if !inExec {
			return ResolvedSearchResult{}, false, nil
		}
		cp := execRec.Clone()
		execPtr = &cp
	}

	allowed, err := o.policy.CanReadSearchJobSource(ctx, session, job.ID, matchedSource)
	if err != nil || !allowed {
		return ResolvedSearchResult{}, false, err
	}
	return ResolvedSearchResult{
		Job:           job,
		ExecRecord:    execPtr,
		MatchedSource: matchedSource,
		TimeStart:     job.Provenance.TimeStart.UTC(),
		TimeEnd:       job.Provenance.TimeEnd.UTC(),
		CorrelationID: job.Provenance.CorrelationID,
		QueryRef:      job.Provenance.QueryRef,
		QueryVersion:  job.Provenance.QueryVersion,
	}, true, nil
}

// CanInspectSearchResult independently re-authorizes that query.EventRef exists in the
// authoritative SearchJob run owned by session.Tenant / session.Environment.
func (o *SearchJobStoreOwner) CanInspectSearchResult(ctx context.Context, session Session, query Request) (bool, error) {
	_, ok, err := o.ResolveAuthorizedSearchResult(ctx, session, query)
	return ok, err
}

// TelemetryAccessDecision carries server-evaluated per-principal telemetry read permissions and
// redacted field allowlists/denylists.
type TelemetryAccessDecision struct {
	Allowed        bool
	RawDecision    inspection.AccessDecision
	RenderDecision inspection.AccessDecision
	RedactedFields map[string]bool
}

// TelemetryAccessPolicy independently evaluates telemetry-event.read, raw/rendered access,
// and classified field redactions for a session.
type TelemetryAccessPolicy interface {
	EvaluateTelemetryAccess(ctx context.Context, session Session, source, eventRef string) (TelemetryAccessDecision, error)
}

// TelemetryStoreOwner is a production TelemetryOwner adapter backed directly by an authoritative
// eventsearch.TelemetryEventStore + TelemetryAccessPolicy.
type TelemetryStoreOwner struct {
	events eventsearch.TelemetryEventStore
	policy TelemetryAccessPolicy
	now    func() time.Time
}

// NewTelemetryStoreOwner constructs a fail-closed TelemetryOwner backed by eventsearch.TelemetryEventStore.
func NewTelemetryStoreOwner(events eventsearch.TelemetryEventStore, policy TelemetryAccessPolicy) (*TelemetryStoreOwner, error) {
	if nilAuthority(events) || nilAuthority(policy) {
		return nil, errors.New("telemetry store owner requires non-nil event store and access policy")
	}
	return &TelemetryStoreOwner{
		events: events,
		policy: policy,
		now:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// WithClock overrides the clock used for freshness TTL evaluation.
func (o *TelemetryStoreOwner) WithClock(fn func() time.Time) *TelemetryStoreOwner {
	if o != nil && fn != nil {
		o.now = fn
	}
	return o
}

// ReadAuthorizedInspectionEvent loads the exact immutable TelemetryRecord scoped by
// (session.Tenant, session.Environment, query.SourceHint, query.EventRef), applies server-owned
// raw/rendered & classified-field redaction, and returns an AuthorizedEvent.
func (o *TelemetryStoreOwner) ReadAuthorizedInspectionEvent(ctx context.Context, session Session, query Request) (AuthorizedEvent, error) {
	if o == nil || nilAuthority(o.events) || nilAuthority(o.policy) || ctx == nil || ctx.Err() != nil {
		return AuthorizedEvent{}, nil
	}
	if session.Tenant != query.TenantRef || session.Environment != query.EnvironmentRef {
		return AuthorizedEvent{}, nil
	}
	decision, err := o.policy.EvaluateTelemetryAccess(ctx, session, query.SourceHint, query.EventRef)
	if err != nil || !decision.Allowed {
		return AuthorizedEvent{}, nil
	}
	if (decision.RawDecision != inspection.AccessAllow && decision.RawDecision != inspection.AccessDeny) ||
		(decision.RenderDecision != inspection.AccessAllow && decision.RenderDecision != inspection.AccessDeny) ||
		(decision.RawDecision == inspection.AccessDeny && decision.RenderDecision == inspection.AccessDeny) {
		return AuthorizedEvent{}, nil
	}
	rec, err := o.events.GetEvent(ctx, session.Tenant, session.Environment, query.SourceHint, query.EventRef)
	if err != nil {
		return AuthorizedEvent{}, nil
	}
	if rec.TenantRef != session.Tenant || rec.EnvironmentRef != session.Environment || rec.EventRef != query.EventRef || rec.Source != query.SourceHint {
		return AuthorizedEvent{}, nil
	}

	evState := inspection.StateAvailable
	freshStatus := eventsearch.FreshnessUnknown
	fr, ok, fErr := o.events.GetSourceFreshness(ctx, session.Tenant, session.Environment, query.SourceHint)
	if fErr != nil {
		return AuthorizedEvent{}, fErr
	}
	if ok {
		nowFn := o.now
		if nowFn == nil {
			nowFn = func() time.Time { return time.Now().UTC() }
		}
		if fr.Status == eventsearch.FreshnessUnauthorized {
			return AuthorizedEvent{}, nil
		}
		stale := fr.Stale || fr.Status == eventsearch.FreshnessStale || (!fr.ExpiresAt.IsZero() && !nowFn().UTC().Before(fr.ExpiresAt))
		if !fr.Available || fr.Status == eventsearch.FreshnessUnavailable || fr.Status == eventsearch.FreshnessReadFailed {
			evState = inspection.StateSourceUnavailable
			if fr.Status == eventsearch.FreshnessReadFailed {
				freshStatus = eventsearch.FreshnessReadFailed
			} else {
				freshStatus = eventsearch.FreshnessUnavailable
			}
		} else if stale {
			evState = inspection.StatePartial
			freshStatus = eventsearch.FreshnessStale
		} else if fr.Status == eventsearch.FreshnessUnknown {
			freshStatus = eventsearch.FreshnessUnknown
		} else if !fr.ExpiresAt.IsZero() {
			freshStatus = eventsearch.FreshnessFresh
		} else {
			freshStatus = eventsearch.FreshnessAvailable
		}
	}
	redactionsActive := hasActiveRedactions(decision.RedactedFields)
	if (redactionsActive || (decision.RawDecision == inspection.AccessDeny && decision.RenderDecision == inspection.AccessAllow)) && evState == inspection.StateAvailable {
		evState = inspection.StateRestricted
	}

	srcFields := redactFieldMap(rec.SourceFields, decision.RedactedFields)
	normFields := redactFieldMap(rec.NormalizedFields, decision.RedactedFields)
	missingFields := redactFieldSlice(rec.MissingFields, decision.RedactedFields)
	var rawSensitive map[string]string
	var rawPayload []byte
	if decision.RawDecision == inspection.AccessAllow {
		rawSensitive = redactFieldMap(rec.RawDerivedSensitive, decision.RedactedFields)
		// Fail closed on opaque payload bytes whenever classified-field redactions are active:
		// raw/rendered bytes may contain unparsed, encoded, or partial copies of redacted fields.
		if !redactionsActive {
			rawPayload = append([]byte(nil), rec.RawPayload...)
		}
	}
	var renderedPayload []byte
	if decision.RenderDecision == inspection.AccessAllow && !redactionsActive {
		renderedPayload = append([]byte(nil), rec.RenderedPayload...)
	}

	enrichments := make([]inspection.EventEnrichment, 0, len(rec.Enrichments))
	for _, e := range rec.Enrichments {
		enrichments = append(enrichments, inspection.EventEnrichment{
			Producer:          e.Producer,
			Version:           e.Version,
			Freshness:         e.Freshness,
			PresentedAsSource: false,
			Values:            redactFieldMap(e.Values, decision.RedactedFields),
		})
	}
	dataSourceRef := strings.TrimSpace(rec.DataSourceRef)
	if dataSourceRef == "" {
		dataSourceRef = rec.Source
	}

	var redactedCopy map[string]bool
	if redactionsActive {
		redactedCopy = make(map[string]bool, len(decision.RedactedFields))
		for k, on := range decision.RedactedFields {
			if on {
				redactedCopy[k] = true
			}
		}
	}

	return AuthorizedEvent{
		Allowed:         true,
		RawDecision:     decision.RawDecision,
		RenderDecision:  decision.RenderDecision,
		RedactedFields:  redactedCopy,
		FreshnessStatus: freshStatus,
		Event: inspection.Event{
			Ref:            rec.EventRef,
			TenantRef:      rec.TenantRef,
			EnvironmentRef: rec.EnvironmentRef,
			OccurredAt:     rec.OccurredAt.UTC().Format(time.RFC3339Nano),
			IngestedAt:     rec.IngestedAt.UTC().Format(time.RFC3339Nano),
			State:          evState,
			Source: inspection.SourceMetadata{
				SourceRef:     rec.Source,
				DataSourceRef: dataSourceRef,
				Kind:          rec.SourceKind,
			},
			Parser: inspection.ParserMetadata{
				ParserRef: rec.ParserRef,
				Version:   rec.ParserVersion,
				Status:    rec.ParserStatus,
			},
			SourceFields:        srcFields,
			NormalizedFields:    normFields,
			MissingFields:       missingFields,
			RawPayload:          rawPayload,
			RenderedPayload:     renderedPayload,
			RawDerivedSensitive: rawSensitive,
			Enrichments:         enrichments,
		},
	}, nil
}

func hasActiveRedactions(redacted map[string]bool) bool {
	for _, on := range redacted {
		if on {
			return true
		}
	}
	return false
}

func isFieldRedactedCI(redacted map[string]bool, field string) bool {
	if len(redacted) == 0 {
		return false
	}
	if redacted[field] {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(field))
	for k, on := range redacted {
		if on && strings.ToLower(strings.TrimSpace(k)) == lower {
			return true
		}
	}
	return false
}

func redactFieldMap(in map[string]string, redacted map[string]bool) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if isFieldRedactedCI(redacted, k) {
			continue
		}
		out[k] = v
	}
	return out
}

func redactFieldSlice(in []string, redacted map[string]bool) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, f := range in {
		if isFieldRedactedCI(redacted, f) {
			continue
		}
		out = append(out, f)
	}
	return out
}
