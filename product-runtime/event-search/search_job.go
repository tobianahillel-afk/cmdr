package eventsearch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type JobState string

const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobCompleted JobState = "completed"
	JobPartial   JobState = "partial"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"
)

// Operation identifies a Search Job lifecycle action evaluated by OperationAuthorizer.
type Operation string

const (
	OpJobCreate  Operation = "search-job.create"
	OpJobRead    Operation = "search-job.read"
	OpJobStart   Operation = "search-job.start"
	OpJobExecute Operation = "search-job.execute"
	OpJobCancel  Operation = "search-job.cancel"
	OpJobRetry   Operation = "search-job.retry"
	OpJobRecover Operation = "search-job.recover"
)

// OperationAuthRequest carries immutable job scope/provenance attributes for
// caller-supplied server-side re-authorization prior to lifecycle transitions.
type OperationAuthRequest struct {
	Operation      Operation
	ActorRef       string
	JobID          string
	RunID          string
	TenantRef      string
	EnvironmentRef string
	Sources        []string
	CorrelationID  string
	QueryVersion   string
	QueryText      string
	Rationale      string
}

// OperationAuthorizer is a fail-closed server-side authorization port invoked before
// Start, Execute, Cancel, and Retry when configured (or required via *Authorized).
// Production IAM/PDP policy evaluation remains external and out of scope (NON LIVRÉ).
type OperationAuthorizer interface {
	AuthorizeOperation(ctx context.Context, req OperationAuthRequest) error
}

var (
	ErrIllegalTransition     = errors.New("illegal search job transition")
	ErrInvalidAuditContext   = errors.New("invalid search job audit context")
	ErrInvalidIdentity       = errors.New("invalid search job identity")
	ErrOperationUnauthorized = errors.New("search job operation unauthorized")
	ErrBackendExecution      = errors.New("search backend execution failed")
	ErrBackendResultInvalid  = errors.New("search backend result rejected")
)

type AuditContext struct {
	ActorRef  string
	Rationale string
}

type AuditEvent struct {
	At            time.Time
	ActorRef      string
	TenantRef     string
	Action        string
	TargetRef     string
	Outcome       string
	Rationale     string
	CorrelationID string
	QueryVersion  string
	RunID         string
	ErrorCodes    []string
}

type JobProvenance struct {
	TenantRef      string
	EnvironmentRef string
	TimeStart      time.Time
	TimeEnd        time.Time
	Sources        []string
	QueryText      string
	CorrelationID  string
	QueryVersion   string
	QueryRef       string `json:"query_ref,omitempty"`
	SavedAssetID   string `json:"saved_asset_id,omitempty"`
	ActorRef       string `json:"actor_ref,omitempty"`
	ParentRunID    string
}

type ResultReference struct {
	Source string
	Ref    string
}

type SourceFailure struct {
	Source string
	Code   string
}

type SearchJob struct {
	ID                      string
	RunID                   string
	State                   JobState
	Version                 uint64
	ExecutionOwner          string    `json:"execution_owner,omitempty"`
	ExecutionLeaseExpiresAt time.Time `json:"execution_lease_expires_at,omitempty"`
	ExecutionFence          uint64    `json:"execution_fence,omitempty"`
	CreatedAt               time.Time
	UpdatedAt               time.Time
	Provenance              JobProvenance
	ResultRefs              []ResultReference
	FailedSources           []SourceFailure
	AuditTrail              []AuditEvent
}

type BackendRequest struct {
	JobID          string
	TenantRef      string
	EnvironmentRef string
	TimeStart      time.Time
	TimeEnd        time.Time
	Sources        []string
	QueryText      string
	CorrelationID  string
	QueryVersion   string
	QueryRef       string
	SavedAssetID   string
	ActorRef       string
	RunID          string
}

type BackendResult struct {
	TenantRef        string
	EnvironmentRef   string
	CompletedSources []string
	ResultRefs       []ResultReference
	FailedSources    []SourceFailure
}

type Backend interface {
	Execute(context.Context, BackendRequest) (BackendResult, error)
}

type Orchestrator struct {
	backend    Backend
	authorizer OperationAuthorizer
	now        func() time.Time
	newID      func(string) (string, error)
}

func NewOrchestrator(backend Backend) (*Orchestrator, error) {
	return newOrchestrator(backend, time.Now, randomOpaqueID)
}

// NewAuthorizedOrchestrator constructs an Orchestrator wired with a mandatory
// non-nil (and non-typed-nil) OperationAuthorizer enforced on every lifecycle transition.
func NewAuthorizedOrchestrator(backend Backend, authorizer OperationAuthorizer) (*Orchestrator, error) {
	if isNilInterface(authorizer) {
		return nil, fmt.Errorf("orchestrator operation authorizer is required")
	}
	o, err := newOrchestrator(backend, time.Now, randomOpaqueID)
	if err != nil {
		return nil, err
	}
	o.authorizer = authorizer
	return o, nil
}

func newOrchestrator(backend Backend, now func() time.Time, newID func(string) (string, error)) (*Orchestrator, error) {
	if isNilInterface(backend) || now == nil || newID == nil {
		return nil, fmt.Errorf("orchestrator dependencies are required")
	}
	return &Orchestrator{backend: backend, now: now, newID: newID}, nil
}

// Create constructs a queued SearchJob while preserving backward compatibility
// with legacy/fixture callers that omit AuthorizedEnvironments or QueryText.
// When an OperationAuthorizer is attached (via NewAuthorizedOrchestrator), OpJobCreate
// is enforced automatically. Authoritative production paths MUST call CreateAuthorized
// (which enforces ValidateStrict plus fail-closed OpJobCreate with caller ctx).
func (o *Orchestrator) Create(in Input, audit AuditContext) (SearchJob, error) {
	return o.create(context.Background(), in, audit, false)
}

// CreateAuthorized enforces ValidateStrict (mandatory AuthorizedEnvironments and
// structurally valid QueryText) and fail-closed OpJobCreate authorization via ctx
// before constructing a queued SearchJob (AUDIT-H).
func (o *Orchestrator) CreateAuthorized(ctx context.Context, in Input, audit AuditContext) (SearchJob, error) {
	return o.create(ctx, in, audit, true)
}

func (o *Orchestrator) create(ctx context.Context, in Input, audit AuditContext, strict bool) (SearchJob, error) {
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	if strict && (o == nil || isNilInterface(o.authorizer)) {
		return SearchJob{}, fmt.Errorf("%w: %s", ErrOperationUnauthorized, OpJobCreate)
	}
	if err := o.checkReady(); err != nil {
		return SearchJob{}, err
	}
	var validated Result
	if strict {
		validated = ValidateStrict(in)
	} else {
		validated = Validate(in)
	}
	if !validated.Allowed {
		return SearchJob{}, fmt.Errorf("event search validation rejected: %s", validated.ErrorCode)
	}
	if err := o.authorizeEnvelope(ctx, OpJobCreate, validated.Envelope, audit, strict); err != nil {
		return SearchJob{}, err
	}

	jobID, err := o.nextIdentity("job")
	if err != nil {
		return SearchJob{}, err
	}
	runID, err := o.nextIdentity("run")
	if err != nil {
		return SearchJob{}, err
	}
	now, err := o.currentTime()
	if err != nil {
		return SearchJob{}, err
	}
	job := SearchJob{
		ID:        jobID,
		RunID:     runID,
		State:     JobQueued,
		Version:   1,
		CreatedAt: now,
		UpdatedAt: now,
		Provenance: JobProvenance{
			TenantRef:      validated.Envelope.TenantRef,
			EnvironmentRef: validated.Envelope.EnvironmentRef,
			TimeStart:      validated.Envelope.TimeStart,
			TimeEnd:        validated.Envelope.TimeEnd,
			Sources:        append([]string(nil), validated.Envelope.Sources...),
			QueryText:      validated.Envelope.QueryText,
			CorrelationID:  validated.Envelope.CorrelationID,
			QueryVersion:   validated.Envelope.QueryVersion,
			QueryRef:       validated.Envelope.QueryRef,
			SavedAssetID:   validated.Envelope.SavedAssetID,
			ActorRef:       audit.ActorRef,
		},
	}
	job.AuditTrail = append(job.AuditTrail, job.auditEvent(now, audit, "search-job.create", "queued"))
	return job, nil
}

// Start transitions a queued job to running. When an OperationAuthorizer is attached,
// it is enforced with context.Background(); prefer StartAuthorized to propagate ctx
// and guarantee fail-closed behavior even if no authorizer was attached.
func (o *Orchestrator) Start(job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.start(context.Background(), job, audit, false)
}

// StartAuthorized fails closed unless ctx and OperationAuthorizer are present and
// authorize OpJobStart before transitioning a queued job to running.
func (o *Orchestrator) StartAuthorized(ctx context.Context, job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.start(ctx, job, audit, true)
}

func (o *Orchestrator) start(ctx context.Context, job SearchJob, audit AuditContext, requireAuth bool) (SearchJob, error) {
	job = cloneJob(job)
	if !validAuditContext(audit) {
		return job, ErrInvalidAuditContext
	}
	if err := validateJobIdentity(job); err != nil {
		return job, err
	}
	if err := o.authorize(ctx, OpJobStart, job, audit, requireAuth); err != nil {
		return job, err
	}
	if err := o.checkReady(); err != nil {
		return job, err
	}
	if job.State != JobQueued {
		return job, ErrIllegalTransition
	}
	return o.transitionToRunning(job, audit)
}

func (o *Orchestrator) transitionToRunning(job SearchJob, audit AuditContext) (SearchJob, error) {
	now, err := o.currentTime()
	if err != nil {
		return job, err
	}
	now = monotonicNextTime(now, job.UpdatedAt)
	job.State = JobRunning
	job.Version++
	job.UpdatedAt = now
	job.AuditTrail = append(job.AuditTrail, job.auditEvent(now, audit, "search-job.start", "running"))
	return job, nil
}

// Cancel transitions a queued or running job to cancelled. When an OperationAuthorizer
// is attached, it is enforced with context.Background(); prefer CancelAuthorized to
// propagate ctx and enforce fail-closed authorization unconditionally.
func (o *Orchestrator) Cancel(job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.cancel(context.Background(), job, audit, false)
}

// CancelAuthorized fails closed unless ctx and OperationAuthorizer are present and
// authorize OpJobCancel before cancelling a queued or running job.
func (o *Orchestrator) CancelAuthorized(ctx context.Context, job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.cancel(ctx, job, audit, true)
}

func (o *Orchestrator) cancel(ctx context.Context, job SearchJob, audit AuditContext, requireAuth bool) (SearchJob, error) {
	job = cloneJob(job)
	if !validAuditContext(audit) {
		return job, ErrInvalidAuditContext
	}
	if err := validateJobIdentity(job); err != nil {
		return job, err
	}
	if err := o.authorize(ctx, OpJobCancel, job, audit, requireAuth); err != nil {
		return job, err
	}
	if err := o.checkReady(); err != nil {
		return job, err
	}
	if job.State != JobQueued && job.State != JobRunning {
		return job, ErrIllegalTransition
	}
	now, err := o.currentTime()
	if err != nil {
		return job, err
	}
	job.State = JobCancelled
	job.Version++
	job.UpdatedAt = now
	job.AuditTrail = append(job.AuditTrail, job.auditEvent(now, audit, "search-job.cancel", "cancelled"))
	return job, nil
}

// Execute runs a queued or running job against the configured backend.
// When an OperationAuthorizer is attached, OpJobExecute is evaluated once prior to
// transitioning or contacting the backend. Prefer ExecuteAuthorized to fail closed
// when no authorizer is configured.
func (o *Orchestrator) Execute(ctx context.Context, job SearchJob, audit AuditContext) (SearchJob, error) {
	if ctx == nil {
		return cloneJob(job), fmt.Errorf("%w: nil context", ErrBackendExecution)
	}
	return o.execute(ctx, job, audit, false)
}

// ExecuteAuthorized fails closed unless ctx and OperationAuthorizer are present and
// authorize OpJobExecute (evaluated once) prior to transitioning or invoking backend.
func (o *Orchestrator) ExecuteAuthorized(ctx context.Context, job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.execute(ctx, job, audit, true)
}

func (o *Orchestrator) execute(ctx context.Context, job SearchJob, audit AuditContext, requireAuth bool) (SearchJob, error) {
	job = cloneJob(job)
	if !validAuditContext(audit) {
		return job, ErrInvalidAuditContext
	}
	if err := validateJobIdentity(job); err != nil {
		return job, err
	}
	if err := o.authorize(ctx, OpJobExecute, job, audit, requireAuth); err != nil {
		return job, err
	}
	if err := o.checkReady(); err != nil {
		return job, err
	}
	if job.State == JobQueued {
		var err error
		job, err = o.transitionToRunning(job, audit)
		if err != nil {
			return job, err
		}
	} else if job.State != JobRunning {
		return job, ErrIllegalTransition
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return o.cancelFromExecution(job, audit)
	}
	if ctx.Err() != nil {
		return o.failExecution(job, audit, "context-deadline"), fmt.Errorf("%w: context deadline", ErrBackendExecution)
	}

	result, err := o.backend.Execute(ctx, backendRequest(job))
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return o.cancelFromExecution(job, audit)
	}
	if err != nil {
		return o.failExecution(job, audit, "backend-execution"), ErrBackendExecution
	}

	requireEnv := requireAuth || !isNilInterface(o.authorizer)
	state, refs, failures, err := validateBackendResultWithPolicy(job, result, requireEnv)
	if err != nil {
		return o.failExecution(job, audit, "backend-result-invalid"), err
	}
	now, err := o.currentTime()
	if err != nil {
		return job, err
	}
	job.State = state
	job.ResultRefs = refs
	job.FailedSources = failures
	job.Version++
	job.UpdatedAt = now
	job.AuditTrail = append(job.AuditTrail, job.auditEvent(now, audit, "search-job.finish", string(state)))
	return job, nil
}

// Retry constructs a new queued SearchJob inheriting validated provenance from a
// terminal job. When an OperationAuthorizer is attached, it is enforced with
// context.Background(); prefer RetryAuthorized to propagate ctx and enforce
// fail-closed authorization unconditionally.
func (o *Orchestrator) Retry(job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.retry(context.Background(), job, audit, false)
}

// RetryAuthorized fails closed unless ctx and OperationAuthorizer are present and
// authorize OpJobRetry before deriving a new queued retry job.
func (o *Orchestrator) RetryAuthorized(ctx context.Context, job SearchJob, audit AuditContext) (SearchJob, error) {
	return o.retry(ctx, job, audit, true)
}

func (o *Orchestrator) retry(ctx context.Context, job SearchJob, audit AuditContext, requireAuth bool) (SearchJob, error) {
	job = cloneJob(job)
	if !validAuditContext(audit) {
		return SearchJob{}, ErrInvalidAuditContext
	}
	if err := validateJobIdentity(job); err != nil {
		return SearchJob{}, err
	}
	if err := o.authorize(ctx, OpJobRetry, job, audit, requireAuth); err != nil {
		return SearchJob{}, err
	}
	if err := o.checkReady(); err != nil {
		return SearchJob{}, err
	}
	if !terminalState(job.State) {
		return SearchJob{}, ErrIllegalTransition
	}

	jobID, err := o.nextIdentity("job")
	if err != nil {
		return SearchJob{}, err
	}
	runID, err := o.nextIdentity("run")
	if err != nil {
		return SearchJob{}, err
	}
	if jobID == job.ID || runID == job.RunID {
		return SearchJob{}, fmt.Errorf("%w: retry must use new job and run identities", ErrInvalidIdentity)
	}
	now, err := o.currentTime()
	if err != nil {
		return SearchJob{}, err
	}
	retry := SearchJob{
		ID:        jobID,
		RunID:     runID,
		State:     JobQueued,
		Version:   1,
		CreatedAt: now,
		UpdatedAt: now,
		Provenance: JobProvenance{
			TenantRef:      job.Provenance.TenantRef,
			EnvironmentRef: job.Provenance.EnvironmentRef,
			TimeStart:      job.Provenance.TimeStart,
			TimeEnd:        job.Provenance.TimeEnd,
			Sources:        append([]string(nil), job.Provenance.Sources...),
			QueryText:      job.Provenance.QueryText,
			CorrelationID:  job.Provenance.CorrelationID,
			QueryVersion:   job.Provenance.QueryVersion,
			QueryRef:       job.Provenance.QueryRef,
			SavedAssetID:   job.Provenance.SavedAssetID,
			ActorRef:       audit.ActorRef,
			ParentRunID:    job.RunID,
		},
	}
	retry.AuditTrail = append(retry.AuditTrail, retry.auditEvent(now, audit, "search-job.retry", "queued"))
	return retry, nil
}

func (o *Orchestrator) checkReady() error {
	if o == nil || isNilInterface(o.backend) || o.now == nil || o.newID == nil {
		return fmt.Errorf("orchestrator dependencies are required")
	}
	return nil
}

func (o *Orchestrator) authorizeEnvelope(ctx context.Context, op Operation, env Envelope, audit AuditContext, requireConfigured bool) error {
	if o == nil || isNilInterface(o.authorizer) {
		if requireConfigured {
			return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
		}
		return nil
	}
	if ctx == nil || ctx.Err() != nil {
		return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
	}
	req := OperationAuthRequest{
		Operation:      op,
		ActorRef:       audit.ActorRef,
		TenantRef:      env.TenantRef,
		EnvironmentRef: env.EnvironmentRef,
		Sources:        append([]string(nil), env.Sources...),
		CorrelationID:  env.CorrelationID,
		QueryVersion:   env.QueryVersion,
		QueryText:      env.QueryText,
		Rationale:      audit.Rationale,
	}
	if err := o.authorizer.AuthorizeOperation(ctx, req); err != nil {
		return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
	}
	return nil
}

func (o *Orchestrator) authorize(ctx context.Context, op Operation, job SearchJob, audit AuditContext, requireConfigured bool) error {
	if o == nil || isNilInterface(o.authorizer) {
		if requireConfigured {
			return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
		}
		return nil
	}
	if ctx == nil || ctx.Err() != nil {
		return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
	}
	req := OperationAuthRequest{
		Operation:      op,
		ActorRef:       audit.ActorRef,
		JobID:          job.ID,
		RunID:          job.RunID,
		TenantRef:      job.Provenance.TenantRef,
		EnvironmentRef: job.Provenance.EnvironmentRef,
		Sources:        append([]string(nil), job.Provenance.Sources...),
		CorrelationID:  job.Provenance.CorrelationID,
		QueryVersion:   job.Provenance.QueryVersion,
		QueryText:      job.Provenance.QueryText,
		Rationale:      audit.Rationale,
	}
	if err := o.authorizer.AuthorizeOperation(ctx, req); err != nil {
		// Suppress raw external authorizer error text to avoid leaking policy/secret internals.
		return fmt.Errorf("%w: %s", ErrOperationUnauthorized, op)
	}
	return nil
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func (o *Orchestrator) cancelFromExecution(job SearchJob, audit AuditContext) (SearchJob, error) {
	now, err := o.currentTime()
	if err != nil {
		return job, err
	}
	now = monotonicNextTime(now, job.UpdatedAt)
	job.State = JobCancelled
	job.ExecutionOwner = ""
	job.ExecutionLeaseExpiresAt = time.Time{}
	job.ResultRefs = nil
	job.FailedSources = nil
	job.Version++
	job.UpdatedAt = now
	job.AuditTrail = append(job.AuditTrail, job.auditEvent(now, audit, "search-job.cancel", "cancelled"))
	return job, nil
}

func (o *Orchestrator) failExecution(job SearchJob, audit AuditContext, code string) SearchJob {
	now, err := o.currentTime()
	if err != nil {
		now = job.UpdatedAt
	}
	now = monotonicNextTime(now, job.UpdatedAt)
	job.State = JobFailed
	job.ExecutionOwner = ""
	job.ExecutionLeaseExpiresAt = time.Time{}
	job.ResultRefs = nil
	job.FailedSources = nil
	job.Version++
	job.UpdatedAt = now
	event := job.auditEvent(now, audit, "search-job.finish", "failed")
	event.ErrorCodes = []string{code}
	job.AuditTrail = append(job.AuditTrail, event)
	return job
}

func monotonicNextTime(now, prev time.Time) time.Time {
	if now.Before(prev) {
		return prev
	}
	return now
}

func (o *Orchestrator) nextIdentity(prefix string) (string, error) {
	value, err := o.newID(prefix)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidIdentity, err)
	}
	if !validOpaqueReference(value) {
		return "", ErrInvalidIdentity
	}
	return value, nil
}

func (o *Orchestrator) currentTime() (time.Time, error) {
	value := o.now().UTC()
	if value.IsZero() {
		return time.Time{}, fmt.Errorf("orchestrator clock returned zero time")
	}
	return value, nil
}

func (job SearchJob) auditEvent(at time.Time, audit AuditContext, action, outcome string) AuditEvent {
	return AuditEvent{
		At: at, ActorRef: audit.ActorRef, TenantRef: job.Provenance.TenantRef,
		Action: action, TargetRef: job.ID, Outcome: outcome, Rationale: audit.Rationale,
		CorrelationID: job.Provenance.CorrelationID, QueryVersion: job.Provenance.QueryVersion,
		RunID: job.RunID,
	}
}

func backendRequest(job SearchJob) BackendRequest {
	actor := job.Provenance.ActorRef
	if actor == "" && len(job.AuditTrail) > 0 {
		actor = job.AuditTrail[0].ActorRef
	}
	return BackendRequest{
		JobID:          job.ID,
		TenantRef:      job.Provenance.TenantRef,
		EnvironmentRef: job.Provenance.EnvironmentRef,
		TimeStart:      job.Provenance.TimeStart,
		TimeEnd:        job.Provenance.TimeEnd,
		Sources:        append([]string(nil), job.Provenance.Sources...),
		QueryText:      job.Provenance.QueryText,
		CorrelationID:  job.Provenance.CorrelationID,
		QueryVersion:   job.Provenance.QueryVersion,
		QueryRef:       job.Provenance.QueryRef,
		SavedAssetID:   job.Provenance.SavedAssetID,
		ActorRef:       actor,
		RunID:          job.RunID,
	}
}

func validateBackendResult(job SearchJob, result BackendResult) (JobState, []ResultReference, []SourceFailure, error) {
	return validateBackendResultWithPolicy(job, result, false)
}

func validateBackendResultWithPolicy(job SearchJob, result BackendResult, requireEnvironment bool) (JobState, []ResultReference, []SourceFailure, error) {
	reject := func(reason string) (JobState, []ResultReference, []SourceFailure, error) {
		return JobFailed, nil, nil, fmt.Errorf("%w: %s", ErrBackendResultInvalid, reason)
	}
	if result.TenantRef != job.Provenance.TenantRef {
		return reject("tenant mismatch")
	}
	if requireEnvironment {
		if strings.TrimSpace(result.EnvironmentRef) == "" || result.EnvironmentRef != job.Provenance.EnvironmentRef {
			return reject("environment mismatch")
		}
	} else if result.EnvironmentRef != "" && result.EnvironmentRef != job.Provenance.EnvironmentRef {
		return reject("environment mismatch")
	}

	requested := stringSet(job.Provenance.Sources)
	completed := map[string]bool{}
	for _, source := range result.CompletedSources {
		if !requested[source] || completed[source] {
			return reject("invalid completed source")
		}
		completed[source] = true
	}

	failed := map[string]bool{}
	failures := append([]SourceFailure(nil), result.FailedSources...)
	for _, failure := range failures {
		if !requested[failure.Source] || completed[failure.Source] || failed[failure.Source] ||
			!validOpaqueReference(failure.Code) {
			return reject("invalid failed source")
		}
		failed[failure.Source] = true
	}
	if len(completed)+len(failed) != len(requested) {
		return reject("backend did not account for every requested source")
	}

	refs := append([]ResultReference(nil), result.ResultRefs...)
	seenRefs := map[ResultReference]bool{}
	for _, ref := range refs {
		if !completed[ref.Source] || !validOpaqueReference(ref.Ref) {
			return reject("invalid result reference")
		}
		if seenRefs[ref] {
			return reject("duplicate result reference")
		}
		seenRefs[ref] = true
	}

	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Source != refs[j].Source {
			return refs[i].Source < refs[j].Source
		}
		return refs[i].Ref < refs[j].Ref
	})
	sort.Slice(failures, func(i, j int) bool {
		if failures[i].Source != failures[j].Source {
			return failures[i].Source < failures[j].Source
		}
		return failures[i].Code < failures[j].Code
	})

	switch {
	case len(failed) == 0:
		return JobCompleted, refs, failures, nil
	case len(completed) == 0:
		return JobFailed, refs, failures, nil
	default:
		return JobPartial, refs, failures, nil
	}
}

func validateJobIdentity(job SearchJob) error {
	if !validOpaqueReference(job.ID) || !validOpaqueReference(job.RunID) ||
		!validOpaqueReference(job.Provenance.CorrelationID) || !validOpaqueReference(job.Provenance.QueryVersion) ||
		strings.TrimSpace(job.Provenance.TenantRef) == "" || isWildcardScope(job.Provenance.TenantRef) ||
		strings.TrimSpace(job.Provenance.EnvironmentRef) == "" || isWildcardScope(job.Provenance.EnvironmentRef) ||
		len(job.Provenance.Sources) == 0 || !job.Provenance.TimeStart.Before(job.Provenance.TimeEnd) ||
		job.Version == 0 || job.CreatedAt.IsZero() || job.UpdatedAt.IsZero() {
		return ErrInvalidIdentity
	}
	for _, src := range job.Provenance.Sources {
		if strings.TrimSpace(src) == "" || isWildcardScope(src) {
			return ErrInvalidIdentity
		}
	}
	if job.Provenance.QueryText != "" && (strings.TrimSpace(job.Provenance.QueryText) != job.Provenance.QueryText || !ValidateQueryStructure(job.Provenance.QueryText)) {
		return ErrInvalidIdentity
	}
	if job.Provenance.ParentRunID != "" && !validOpaqueReference(job.Provenance.ParentRunID) {
		return ErrInvalidIdentity
	}
	if job.Provenance.QueryRef != "" && (!validOpaqueReference(job.Provenance.QueryRef) || isWildcardScope(job.Provenance.QueryRef)) {
		return ErrInvalidIdentity
	}
	if job.Provenance.SavedAssetID != "" && (!validOpaqueReference(job.Provenance.SavedAssetID) || isWildcardScope(job.Provenance.SavedAssetID)) {
		return ErrInvalidIdentity
	}
	if job.Provenance.ActorRef != "" && (!validOpaqueReference(job.Provenance.ActorRef) || isWildcardScope(job.Provenance.ActorRef)) {
		return ErrInvalidIdentity
	}
	return nil
}

func validAuditContext(audit AuditContext) bool {
	if !validOpaqueReference(audit.ActorRef) || !utf8.ValidString(audit.Rationale) ||
		strings.TrimSpace(audit.Rationale) != audit.Rationale || audit.Rationale == "" ||
		len(audit.Rationale) > 1024 {
		return false
	}
	for _, r := range audit.Rationale {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func terminalState(state JobState) bool {
	switch state {
	case JobCompleted, JobPartial, JobFailed, JobCancelled:
		return true
	default:
		return false
	}
}

func cloneJob(job SearchJob) SearchJob {
	job.Provenance.Sources = append([]string(nil), job.Provenance.Sources...)
	job.ResultRefs = append([]ResultReference(nil), job.ResultRefs...)
	job.FailedSources = append([]SourceFailure(nil), job.FailedSources...)
	job.AuditTrail = append([]AuditEvent(nil), job.AuditTrail...)
	for i := range job.AuditTrail {
		job.AuditTrail[i].ErrorCodes = append([]string(nil), job.AuditTrail[i].ErrorCodes...)
	}
	return job
}

func randomOpaqueID(prefix string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(raw[:]), nil
}
