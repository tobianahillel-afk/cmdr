package studiocatalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// -------------------------------------------------------------------------
// CAP-STD-008 / CAP-STD-009 / CAP-STD-016 — Tool Call Request, Lifecycle,
// Technical Outcome Provenance, Cross-Product Handoff & Real AUDIT-K Verifier
// -------------------------------------------------------------------------

var (
	ErrToolCallNotFound          = errors.New("tool-call-not-found")
	ErrToolCallAlreadyExists     = errors.New("tool-call-already-exists")
	ErrInvalidToolCallTransition = errors.New("invalid-tool-call-transition")
)

const (
	defaultToolCallFreshnessTTL = 5 * time.Minute
	maxToolCallFreshnessTTL     = 1 * time.Hour // Upper bound preventing disabled staleness (P3-1)
)

// ToolCallRequestState defines the exact 6 canonical CAP-STD-008 §14 request states.
type ToolCallRequestState string

const (
	CallReqStatePrepared           ToolCallRequestState = "prepared"
	CallReqStateValidationPending  ToolCallRequestState = "validation-pending"
	CallReqStateReady              ToolCallRequestState = "ready"
	CallReqStateRejected           ToolCallRequestState = "rejected"
	CallReqStatePermissionBlocked  ToolCallRequestState = "permission-blocked"
	CallReqStateRuntimeUnavailable ToolCallRequestState = "runtime-unavailable"
)

// ToolCallLifecycleState defines the exact 15 canonical CAP-STD-009 §14 lifecycle states.
type ToolCallLifecycleState string

const (
	CallStatePrepared           ToolCallLifecycleState = "prepared"
	CallStateValidationPending  ToolCallLifecycleState = "validation-pending"
	CallStateReady              ToolCallLifecycleState = "ready"
	CallStateQueued             ToolCallLifecycleState = "queued"
	CallStateAccepted           ToolCallLifecycleState = "accepted"
	CallStateRunning            ToolCallLifecycleState = "running"
	CallStatePartial            ToolCallLifecycleState = "partial"
	CallStateCompleted          ToolCallLifecycleState = "completed"
	CallStateFailed             ToolCallLifecycleState = "failed"
	CallStateTimeout            ToolCallLifecycleState = "timeout"
	CallStateCancelled          ToolCallLifecycleState = "cancelled"
	CallStateRejected           ToolCallLifecycleState = "rejected"
	CallStateUnsupported        ToolCallLifecycleState = "unsupported"
	CallStatePermissionBlocked  ToolCallLifecycleState = "permission-blocked"
	CallStateRuntimeUnavailable ToolCallLifecycleState = "runtime-unavailable"
)

// IsValid checks whether s is one of the 15 canonical CAP-STD-009 lifecycle states.
func (s ToolCallLifecycleState) IsValid() bool {
	switch s {
	case CallStatePrepared, CallStateValidationPending, CallStateReady,
		CallStateQueued, CallStateAccepted, CallStateRunning, CallStatePartial,
		CallStateCompleted, CallStateFailed, CallStateTimeout, CallStateCancelled,
		CallStateRejected, CallStateUnsupported, CallStatePermissionBlocked, CallStateRuntimeUnavailable:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal CAP-STD-009 Tool Call state.
func (s ToolCallLifecycleState) IsTerminal() bool {
	switch s {
	case CallStateCompleted, CallStateFailed, CallStateTimeout, CallStateCancelled,
		CallStateRejected, CallStateUnsupported, CallStatePermissionBlocked, CallStateRuntimeUnavailable:
		return true
	default:
		return false
	}
}

// ToolCallStatusEvent captures an append-only status transition in CAP-STD-009 provenance.
type ToolCallStatusEvent struct {
	EventID         string                 `json:"event_id"`
	FromState       ToolCallLifecycleState `json:"from_state,omitempty"`
	ToState         ToolCallLifecycleState `json:"to_state"`
	ActorOrSource   string                 `json:"actor_or_source"`
	ProgressPercent int                    `json:"progress_percent,omitempty"`
	Message         string                 `json:"message,omitempty"`
	EventTime       time.Time              `json:"event_time"`
	RecordedAt      time.Time              `json:"recorded_at"`
}

// ToolCallSecretBinding stores the opaque, non-secret re-verification contract captured at
// PrepareToolCall time so MarkCallSubmitted can re-verify every secret reference live before handoff (STD-06).
type ToolCallSecretBinding struct {
	ParameterName string    `json:"parameter_name"`
	RefID         string    `json:"ref_id"`
	Owner         string    `json:"owner"` // Strictly "Settings" (CAP-SET-009)
	TenantID      string    `json:"tenant_id"`
	EnvironmentID string    `json:"environment_id,omitempty"`
	SecretType    string    `json:"secret_type,omitempty"`
	RequiredScope string    `json:"required_scope,omitempty"`
	PinnedVersion uint64    `json:"pinned_version,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
}

// ToolCallExecutionReceipt is the authority-issued immutable execution result attestation bound
// to a specific Tool Call, Run, pinned Tool/version, Runtime, scope, inputs, produced refs,
// state, timestamps, and canonical output digest (STD-01 / R-13).
type ToolCallExecutionReceipt struct {
	ReceiptID     string                 `json:"receipt_id"`
	AuthorityID   string                 `json:"authority_id"`
	CallID        string                 `json:"call_id"`
	RunID         string                 `json:"run_id,omitempty"`
	ToolID        string                 `json:"tool_id"`
	ToolVersion   string                 `json:"tool_version"`
	TenantID      string                 `json:"tenant_id"`
	EnvironmentID string                 `json:"environment_id,omitempty"`
	RuntimeSource string                 `json:"runtime_source"`
	State         ToolCallLifecycleState `json:"state"`
	OutputDigest  string                 `json:"output_digest"`
	InputRefs     []string               `json:"input_refs,omitempty"`
	ProducedRefs  []string               `json:"produced_refs,omitempty"`
	StartedAt     time.Time              `json:"started_at,omitempty"`
	ObservedAt    time.Time              `json:"observed_at,omitempty"`
	CompletedAt   time.Time              `json:"completed_at,omitempty"`
	IssuedAt      time.Time              `json:"issued_at"`
}

// Clone returns a deep copy of ToolCallExecutionReceipt.
func (r *ToolCallExecutionReceipt) Clone() *ToolCallExecutionReceipt {
	if r == nil {
		return nil
	}
	cp := *r
	cp.InputRefs = cloneStrings(r.InputRefs)
	cp.ProducedRefs = cloneStrings(r.ProducedRefs)
	if !cp.StartedAt.IsZero() {
		cp.StartedAt = cp.StartedAt.UTC()
	}
	if !cp.ObservedAt.IsZero() {
		cp.ObservedAt = cp.ObservedAt.UTC()
	}
	if !cp.CompletedAt.IsZero() {
		cp.CompletedAt = cp.CompletedAt.UTC()
	}
	if !cp.IssuedAt.IsZero() {
		cp.IssuedAt = cp.IssuedAt.UTC()
	}
	return &cp
}

// ToolCallRecord is the canonical CAP-STD-008/009 functional Tool Call projection.
// Invariant: Tool Call != Automation Run != Response Run != Job; never stores raw secret values.
type ToolCallRecord struct {
	CallID                  string                    `json:"call_id"`
	RunID                   string                    `json:"run_id,omitempty"`
	ToolID                  string                    `json:"tool_id"`
	ToolVersion             string                    `json:"tool_version"`
	TenantID                string                    `json:"tenant_id"`
	EnvironmentID           string                    `json:"environment_id,omitempty"`
	InitiatorPrincipalID    string                    `json:"initiator_principal_id"`
	CallerProduct           string                    `json:"caller_product"`
	CallerObjectRef         string                    `json:"caller_object_ref"`
	Reason                  string                    `json:"reason"`
	Targets                 []string                  `json:"targets,omitempty"`
	InputRefs               []string                  `json:"input_refs,omitempty"`
	SecretRefIDs            []string                  `json:"secret_ref_ids,omitempty"` // Opaque ref IDs only; raw values never stored
	SecretBindings          []ToolCallSecretBinding   `json:"secret_bindings,omitempty"`
	MaskedSecretDisplay     string                    `json:"masked_secret_display,omitempty"`
	RequiresSensitiveInvoke bool                      `json:"requires_sensitive_invoke,omitempty"`
	RuntimeSource           string                    `json:"runtime_source"`
	RuntimeProviderRefs     []string                  `json:"runtime_provider_refs,omitempty"`
	GovernAuthorityRef      string                    `json:"govern_authority_ref,omitempty"`
	EligibilityAssessmentID string                    `json:"eligibility_assessment_id,omitempty"`
	RequestState            ToolCallRequestState      `json:"request_state"`
	State                   ToolCallLifecycleState    `json:"state"`
	ProgressPercent         int                       `json:"progress_percent"`
	Warnings                []string                  `json:"warnings,omitempty"`
	Errors                  []string                  `json:"errors,omitempty"`
	ProducedRefs            []string                  `json:"produced_refs,omitempty"`
	ExecutionReceipt        *ToolCallExecutionReceipt `json:"execution_receipt,omitempty"`
	TraceRef                string                    `json:"trace_ref"`
	CorrelationID           string                    `json:"correlation_id"`
	ReturnOrigin            string                    `json:"return_origin"`
	CancelRequested         bool                      `json:"cancel_requested,omitempty"`
	CancelRequestedBy       string                    `json:"cancel_requested_by,omitempty"`
	CancelRequestedAt       time.Time                 `json:"cancel_requested_at,omitempty"`
	CreatedAt               time.Time                 `json:"created_at"`
	UpdatedAt               time.Time                 `json:"updated_at"`
	StartedAt               time.Time                 `json:"started_at,omitempty"`
	CompletedAt             time.Time                 `json:"completed_at,omitempty"`
	LastRuntimeEventAt      time.Time                 `json:"last_runtime_event_at,omitempty"`
	FreshnessExpiresAt      time.Time                 `json:"freshness_expires_at,omitempty"`
	Version                 uint64                    `json:"version"`
	ProcessedEventIDs       []string                  `json:"processed_event_ids,omitempty"`
	StatusHistory           []ToolCallStatusEvent     `json:"status_history"`
	ProvenanceChain         []string                  `json:"provenance_chain"`
	IsAutomationRun         bool                      `json:"is_automation_run"`          // Always false (OPEN-015)
	IsResponseRun           bool                      `json:"is_response_run"`            // Always false (OPEN-015)
	IsGenericJob            bool                      `json:"is_generic_job"`             // Always false (CAP-STD-009 §1)
	Open015BridgeDeferred   bool                      `json:"open_015_bridge_deferred"`   // Always true
	AutoCreatedGovernResult bool                      `json:"auto_created_govern_result"` // Always false
	AutoCreatedEvidence     bool                      `json:"auto_created_evidence"`      // Always false
	AutoCreatedFinding      bool                      `json:"auto_created_finding"`       // Always false
	AutoCreatedIncident     bool                      `json:"auto_created_incident"`      // Always false
}

// Clone returns a deep copy of ToolCallRecord.
func (r *ToolCallRecord) Clone() *ToolCallRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Targets = cloneStrings(r.Targets)
	cp.InputRefs = cloneStrings(r.InputRefs)
	cp.SecretRefIDs = cloneStrings(r.SecretRefIDs)
	if r.SecretBindings != nil {
		cp.SecretBindings = make([]ToolCallSecretBinding, len(r.SecretBindings))
		copy(cp.SecretBindings, r.SecretBindings)
	}
	cp.RuntimeProviderRefs = cloneStrings(r.RuntimeProviderRefs)
	cp.Warnings = cloneStrings(r.Warnings)
	cp.Errors = cloneStrings(r.Errors)
	cp.ProducedRefs = cloneStrings(r.ProducedRefs)
	cp.ExecutionReceipt = r.ExecutionReceipt.Clone()
	cp.ProcessedEventIDs = cloneStrings(r.ProcessedEventIDs)
	cp.ProvenanceChain = cloneStrings(r.ProvenanceChain)
	if r.StatusHistory != nil {
		cp.StatusHistory = make([]ToolCallStatusEvent, len(r.StatusHistory))
		copy(cp.StatusHistory, r.StatusHistory)
	}
	return &cp
}

// ToolCallInspectionView pairs a canonical ToolCallRecord with real-time freshness projection (CAP-STD-009 §15, §25).
type ToolCallInspectionView struct {
	Call           *ToolCallRecord        `json:"call"`
	IsStale        bool                   `json:"is_stale"`
	LastKnownState ToolCallLifecycleState `json:"last_known_state"`
	FreshnessNote  string                 `json:"freshness_note,omitempty"`
	InspectedAt    time.Time              `json:"inspected_at"`
}

// PrepareToolCallRequest carries CAP-STD-008 invocation preparation parameters.
type PrepareToolCallRequest struct {
	TenantRef                 string         `json:"tenant_ref"`
	EnvironmentID             string         `json:"environment_id,omitempty"`
	ToolID                    string         `json:"tool_id"`
	ToolVersion               string         `json:"tool_version"`
	CallerProduct             string         `json:"caller_product"`
	CallerObjectRef           string         `json:"caller_object_ref"`
	Reason                    string         `json:"reason"`
	Targets                   []string       `json:"targets,omitempty"`
	Bindings                  []InputBinding `json:"bindings,omitempty"`
	RuntimeSource             string         `json:"runtime_source"`
	RuntimeProviderRefs       []string       `json:"runtime_provider_refs,omitempty"`
	GovernAuthorityRef        string         `json:"govern_authority_ref,omitempty"`
	ReturnOrigin              string         `json:"return_origin"`
	TraceRef                  string         `json:"trace_ref,omitempty"`
	CorrelationID             string         `json:"correlation_id,omitempty"`
	RequireAvailableReference bool           `json:"require_available_reference,omitempty"`
}

// ReconcileRuntimeStatusRequest ingests an authoritative runtime owner's status update into CAP-STD-009.
type ReconcileRuntimeStatusRequest struct {
	TenantRef        string                    `json:"tenant_ref"`
	EnvironmentID    string                    `json:"environment_id,omitempty"`
	CallID           string                    `json:"call_id"`
	ToolID           string                    `json:"tool_id,omitempty"`
	ToolVersion      string                    `json:"tool_version,omitempty"`
	RunID            string                    `json:"run_id,omitempty"`
	EventID          string                    `json:"event_id"`
	RuntimeSource    string                    `json:"runtime_source"`
	TargetState      ToolCallLifecycleState    `json:"target_state"`
	ProgressPercent  int                       `json:"progress_percent,omitempty"`
	Message          string                    `json:"message,omitempty"`
	Warnings         []string                  `json:"warnings,omitempty"`
	Errors           []string                  `json:"errors,omitempty"`
	ProducedRefs     []string                  `json:"produced_refs,omitempty"`
	ReceiptID        string                    `json:"receipt_id,omitempty"`
	AuthorityID      string                    `json:"authority_id,omitempty"`
	OutputDigest     string                    `json:"output_digest,omitempty"`
	ExecutionReceipt *ToolCallExecutionReceipt `json:"execution_receipt,omitempty"`
	EventTime        time.Time                 `json:"event_time"`
	FreshnessTTL     time.Duration             `json:"freshness_ttl,omitempty"`
	CorrelationID    string                    `json:"correlation_id,omitempty"`
}

// ReconcileRuntimeStatusResult carries the updated Tool Call and idempotency signal.
type ReconcileRuntimeStatusResult struct {
	Call             *ToolCallRecord `json:"call"`
	DuplicateIgnored bool            `json:"duplicate_ignored"`
}

// CancelToolCallRequest requests authorized cancellation of an active Tool Call (CAP-STD-009 §12).
type CancelToolCallRequest struct {
	TenantRef     string `json:"tenant_ref"`
	EnvironmentID string `json:"environment_id,omitempty"`
	CallID        string `json:"call_id"`
	Reason        string `json:"reason"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// CrossProductHandoffState defines the exact 4 CAP-STD-016 §14 states.
type CrossProductHandoffState string

const (
	HandoffStateComplete CrossProductHandoffState = "complete"
	HandoffStatePartial  CrossProductHandoffState = "partial"
	HandoffStateBlocked  CrossProductHandoffState = "blocked"
	HandoffStateStale    CrossProductHandoffState = "stale"
)

// CrossProductHandoffPackage is the CAP-STD-016 Studio-owned cross-product reference package.
type CrossProductHandoffPackage struct {
	PackageID                   string                   `json:"package_id"`
	State                       CrossProductHandoffState `json:"state"`
	DestinationProduct          string                   `json:"destination_product"` // e.g., investigate, govern, command
	CallID                      string                   `json:"call_id"`
	ToolID                      string                   `json:"tool_id"`
	ToolVersion                 string                   `json:"tool_version"`
	TenantID                    string                   `json:"tenant_id"`
	EnvironmentID               string                   `json:"environment_id,omitempty"`
	CallerProduct               string                   `json:"caller_product"`
	CallerObjectRef             string                   `json:"caller_object_ref"`
	GovernAuthorityRef          string                   `json:"govern_authority_ref,omitempty"`
	CallState                   ToolCallLifecycleState   `json:"call_state"`
	ProducedRefs                []string                 `json:"produced_refs,omitempty"`
	TraceRef                    string                   `json:"trace_ref"`
	CorrelationID               string                   `json:"correlation_id"`
	ReturnOrigin                string                   `json:"return_origin"`
	OwnershipUnchanged          bool                     `json:"ownership_unchanged"`             // Always true
	AutoQualifiedAsEvidence     bool                     `json:"auto_qualified_as_evidence"`      // Always false
	AutoQualifiedAsGovernResult bool                     `json:"auto_qualified_as_govern_result"` // Always false
	ImplicitApprovalGranted     bool                     `json:"implicit_approval_granted"`       // Always false
	Open007Deferred             bool                     `json:"open_007_deferred"`               // Always true
	Open015Deferred             bool                     `json:"open_015_deferred"`               // Always true
	PreparedAt                  time.Time                `json:"prepared_at"`
}

// -------------------------------------------------------------------------
// ToolCallStore (InMemory + Durable Atomic FileToolCallStore)
// -------------------------------------------------------------------------

// ToolCallStore persists canonical CAP-STD-008/009 Tool Calls with optimistic concurrency control.
type ToolCallStore interface {
	Create(ctx context.Context, call *ToolCallRecord) error
	Get(ctx context.Context, tenantID, callID string) (*ToolCallRecord, error)
	List(ctx context.Context, tenantID string) ([]*ToolCallRecord, error)
	CompareAndSwap(ctx context.Context, expectedVersion uint64, call *ToolCallRecord) error
}

type toolCallKey struct {
	tenantID string
	callID   string
}

// InMemoryToolCallStore is a thread-safe deep-copy-isolated ToolCallStore.
type InMemoryToolCallStore struct {
	mu    sync.RWMutex
	calls map[toolCallKey]*ToolCallRecord
}

// NewInMemoryToolCallStore creates an empty InMemoryToolCallStore.
func NewInMemoryToolCallStore() *InMemoryToolCallStore {
	return &InMemoryToolCallStore{calls: make(map[toolCallKey]*ToolCallRecord)}
}

func (s *InMemoryToolCallStore) Create(ctx context.Context, call *ToolCallRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if call == nil || validateStoreIdentifier(call.TenantID, "tenant_id") != nil || validateStoreIdentifier(call.CallID, "call_id") != nil {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := toolCallKey{tenantID: call.TenantID, callID: call.CallID}
	if _, exists := s.calls[k]; exists {
		return ErrToolCallAlreadyExists
	}
	s.calls[k] = call.Clone()
	return nil
}

func (s *InMemoryToolCallStore) Get(ctx context.Context, tenantID, callID string) (*ToolCallRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.calls[toolCallKey{tenantID: tenantID, callID: callID}]
	if !ok {
		return nil, ErrToolCallNotFound
	}
	return c.Clone(), nil
}

func (s *InMemoryToolCallStore) List(ctx context.Context, tenantID string) ([]*ToolCallRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*ToolCallRecord, 0)
	for k, c := range s.calls {
		if k.tenantID == tenantID {
			out = append(out, c.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CallID < out[j].CallID })
	return out, nil
}

func (s *InMemoryToolCallStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, call *ToolCallRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if call == nil || validateStoreIdentifier(call.TenantID, "tenant_id") != nil || validateStoreIdentifier(call.CallID, "call_id") != nil {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := toolCallKey{tenantID: call.TenantID, callID: call.CallID}
	cur, ok := s.calls[k]
	if !ok {
		return ErrToolCallNotFound
	}
	if cur.Version != expectedVersion {
		return ErrConcurrencyConflict
	}
	s.calls[k] = call.Clone()
	return nil
}

type toolCallFileSnapshot struct {
	SchemaVersion int               `json:"schema_version"`
	Calls         []*ToolCallRecord `json:"calls"`
}

// FileToolCallStore provides durable atomic JSON persistence for CAP-STD-008/009 Tool Calls.
type FileToolCallStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	calls            map[toolCallKey]*ToolCallRecord
}

// NewFileToolCallStore opens or initializes a multi-instance durable FileToolCallStore at path (STD-02 / STD-10 / R-07).
func NewFileToolCallStore(path string) (*FileToolCallStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	s := &FileToolCallStore{
		path:             cleaned,
		maxSnapshotBytes: maxStudioSnapshotBytes,
		calls:            make(map[toolCallKey]*ToolCallRecord),
	}
	unlock, err := acquireStudioFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileToolCallStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxStudioSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func validateToolCallSnapshotEntry(c *ToolCallRecord) error {
	if c == nil || validateStoreIdentifier(c.TenantID, "tenant_id") != nil || validateStoreIdentifier(c.CallID, "call_id") != nil || !c.State.IsValid() {
		return fmt.Errorf("%w: invalid tool-call entry in snapshot", ErrStudioCorruptSnapshot)
	}
	if c.EnvironmentID != "" && (validateStoreIdentifier(c.EnvironmentID, "environment_id") != nil || isWildcardScopeSelector(c.EnvironmentID)) {
		return fmt.Errorf("%w: invalid environment_id in tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	if validateStoreIdentifier(c.ToolID, "tool_id") != nil || !isPinnedToolVersion(c.ToolVersion) || validateStoreIdentifier(c.RuntimeSource, "runtime_source") != nil {
		return fmt.Errorf("%w: invalid tool or runtime identifiers in tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	if c.InitiatorPrincipalID != "" && validateStoreIdentifier(c.InitiatorPrincipalID, "initiator_principal_id") != nil {
		return fmt.Errorf("%w: invalid initiator_principal_id in tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	if c.Version == 0 {
		return fmt.Errorf("%w: tool-call version must be >= 1", ErrStudioCorruptSnapshot)
	}
	if !c.CreatedAt.IsZero() && !c.UpdatedAt.IsZero() && c.UpdatedAt.Before(c.CreatedAt) {
		return fmt.Errorf("%w: tool-call updated_at precedes created_at", ErrStudioCorruptSnapshot)
	}
	if err := validateCanonicalReturnOrigin(c.ReturnOrigin); err != nil {
		return fmt.Errorf("%w: invalid return_origin in tool-call snapshot: %v", ErrStudioCorruptSnapshot, err)
	}
	if c.IsAutomationRun || c.IsResponseRun || c.IsGenericJob ||
		c.AutoCreatedGovernResult || c.AutoCreatedEvidence || c.AutoCreatedFinding || c.AutoCreatedIncident {
		return fmt.Errorf("%w: non-equivalence invariant violated in tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	if c.RunID != "" && (validateStoreIdentifier(c.RunID, "run_id") != nil || looksLikeRawSecret(c.RunID)) {
		return fmt.Errorf("%w: invalid run_id in tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	for _, sb := range c.SecretBindings {
		if validateStoreIdentifier(sb.ParameterName, "parameter_name") != nil ||
			validateStoreIdentifier(sb.RefID, "ref_id") != nil ||
			sb.Owner != "Settings" ||
			sb.TenantID != c.TenantID ||
			looksLikeRawSecret(sb.RefID) || looksLikeRawSecret(sb.RequiredScope) || looksLikeRawSecret(sb.SecretType) {
			return fmt.Errorf("%w: invalid secret_binding in tool-call snapshot", ErrStudioCorruptSnapshot)
		}
	}
	if c.ExecutionReceipt != nil {
		rc := c.ExecutionReceipt
		if validateStoreIdentifier(rc.ReceiptID, "receipt_id") != nil ||
			validateStoreIdentifier(rc.AuthorityID, "authority_id") != nil ||
			rc.CallID != c.CallID || rc.ToolID != c.ToolID || rc.ToolVersion != c.ToolVersion ||
			rc.TenantID != c.TenantID || rc.EnvironmentID != c.EnvironmentID || rc.RuntimeSource != c.RuntimeSource ||
			rc.State != c.State || rc.RunID != c.RunID ||
			!rc.StartedAt.Equal(c.StartedAt) || !rc.CompletedAt.Equal(c.CompletedAt) ||
			!outputDigestPattern.MatchString(rc.OutputDigest) ||
			looksLikeRawSecret(rc.ReceiptID) || looksLikeRawSecret(rc.AuthorityID) {
			return fmt.Errorf("%w: invalid execution_receipt in tool-call snapshot", ErrStudioCorruptSnapshot)
		}
	}
	return nil
}

func (s *FileToolCallStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.calls = make(map[toolCallKey]*ToolCallRecord)
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	var snap toolCallFileSnapshot
	if err := unmarshalStrictStudioJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[toolCallKey]*ToolCallRecord, len(snap.Calls))
	for _, c := range snap.Calls {
		if err := validateToolCallSnapshotEntry(c); err != nil {
			return err
		}
		k := toolCallKey{tenantID: c.TenantID, callID: c.CallID}
		if _, dup := loaded[k]; dup {
			return fmt.Errorf("%w: duplicate tool-call key (%s,%s)", ErrStudioCorruptSnapshot, c.TenantID, c.CallID)
		}
		loaded[k] = c.Clone()
	}
	s.calls = loaded
	return nil
}

func (s *FileToolCallStore) persistLocked(next map[toolCallKey]*ToolCallRecord) error {
	list := make([]*ToolCallRecord, 0, len(next))
	for _, c := range next {
		list = append(list, c.Clone())
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].TenantID != list[j].TenantID {
			return list[i].TenantID < list[j].TenantID
		}
		return list[i].CallID < list[j].CallID
	})
	payload, err := json.MarshalIndent(toolCallFileSnapshot{SchemaVersion: 1, Calls: list}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeStudioSnapshotAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileToolCallStore) Create(ctx context.Context, call *ToolCallRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	// STD-10: Enforce identical central record validation on Create and on reopen!
	if err := validateToolCallSnapshotEntry(call); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	k := toolCallKey{tenantID: call.TenantID, callID: call.CallID}
	if _, exists := s.calls[k]; exists {
		return ErrToolCallAlreadyExists
	}
	next := make(map[toolCallKey]*ToolCallRecord, len(s.calls)+1)
	for ek, ev := range s.calls {
		next[ek] = ev
	}
	next[k] = call.Clone()
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.calls = next
	return nil
}

func (s *FileToolCallStore) Get(ctx context.Context, tenantID, callID string) (*ToolCallRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	c, ok := s.calls[toolCallKey{tenantID: tenantID, callID: callID}]
	if !ok {
		return nil, ErrToolCallNotFound
	}
	return c.Clone(), nil
}

func (s *FileToolCallStore) List(ctx context.Context, tenantID string) ([]*ToolCallRecord, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]*ToolCallRecord, 0)
	for k, c := range s.calls {
		if k.tenantID == tenantID {
			out = append(out, c.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CallID < out[j].CallID })
	return out, nil
}

func (s *FileToolCallStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, call *ToolCallRecord) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	// STD-10: Enforce identical central record validation on CompareAndSwap and on reopen!
	if err := validateToolCallSnapshotEntry(call); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireStudioFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	k := toolCallKey{tenantID: call.TenantID, callID: call.CallID}
	cur, ok := s.calls[k]
	if !ok {
		return ErrToolCallNotFound
	}
	if cur.Version != expectedVersion {
		return ErrConcurrencyConflict
	}
	next := make(map[toolCallKey]*ToolCallRecord, len(s.calls))
	for ek, ev := range s.calls {
		next[ek] = ev
	}
	next[k] = call.Clone()
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.calls = next
	return nil
}

// -------------------------------------------------------------------------
// ToolCallService (CAP-STD-008 + CAP-STD-009 + CAP-STD-016)
// -------------------------------------------------------------------------

// AuthenticatedRuntimeReconciler carries server-verified runtime execution producer identity
// for CAP-STD-009 lifecycle status reconciliation (SET-04 / NEW-01). It is NOT a user permission
// and is completely disjoint from AuthenticatedRuntimeHealthReporter and authoring permissions.
type AuthenticatedRuntimeReconciler struct {
	ReconcilerID  string
	TenantID      string
	EnvironmentID string
	RuntimeSource string
}

type runtimeReconcilerCtxKey struct{}

// WithAuthenticatedRuntimeReconciler attaches a server-verified runtime reconciler identity to ctx.
func WithAuthenticatedRuntimeReconciler(ctx context.Context, reconciler AuthenticatedRuntimeReconciler) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, runtimeReconcilerCtxKey{}, reconciler)
}

// RuntimeReconcilerFromContext extracts the server-verified runtime reconciler identity from ctx.
func RuntimeReconcilerFromContext(ctx context.Context) (AuthenticatedRuntimeReconciler, bool) {
	if ctx == nil {
		return AuthenticatedRuntimeReconciler{}, false
	}
	v, ok := ctx.Value(runtimeReconcilerCtxKey{}).(AuthenticatedRuntimeReconciler)
	return v, ok
}

// RuntimeObserverAuthorizer enforces server-side authorization of runtime observers/reconcilers
// independently of untrusted caller context structs (STD-07).
type RuntimeObserverAuthorizer interface {
	AuthorizeRuntimeObserver(ctx context.Context, observer AuthenticatedRuntimeReconciler, call *ToolCallRecord) (bool, string, error)
}

type runtimeObserverGrantKey struct {
	observerID    string
	tenantID      string
	envID         string
	runtimeSource string
}

// DefaultRuntimeObserverAuthorizer is a fail-closed, thread-safe registry of server-authorized
// runtime observers bound strictly to (observerID, tenantID, envID, runtimeSource) (STD-07).
type DefaultRuntimeObserverAuthorizer struct {
	mu      sync.RWMutex
	allowed map[runtimeObserverGrantKey]bool
}

// NewDefaultRuntimeObserverAuthorizer constructs an empty fail-closed RuntimeObserverAuthorizer.
func NewDefaultRuntimeObserverAuthorizer() *DefaultRuntimeObserverAuthorizer {
	return &DefaultRuntimeObserverAuthorizer{allowed: make(map[runtimeObserverGrantKey]bool)}
}

func runtimeObserverKey(observerID, tenantID, envID, runtimeSource string) runtimeObserverGrantKey {
	return runtimeObserverGrantKey{
		observerID:    strings.TrimSpace(observerID),
		tenantID:      strings.TrimSpace(tenantID),
		envID:         strings.TrimSpace(envID),
		runtimeSource: strings.TrimSpace(runtimeSource),
	}
}

// AuthorizeObserver grants runtime observation/reconciliation authority for an exact non-wildcard tuple.
func (a *DefaultRuntimeObserverAuthorizer) AuthorizeObserver(observerID, tenantID, envID, runtimeSource string) {
	if a == nil || validateStoreIdentifier(observerID, "observer_id") != nil || isWildcardScopeSelector(observerID) ||
		validateStoreIdentifier(tenantID, "tenant_id") != nil || isWildcardScopeSelector(tenantID) ||
		validateStoreIdentifier(runtimeSource, "runtime_source") != nil || isWildcardScopeSelector(runtimeSource) ||
		(envID != "" && (validateStoreIdentifier(envID, "env_id") != nil || isWildcardScopeSelector(envID))) {
		return
	}
	a.mu.Lock()
	a.allowed[runtimeObserverKey(observerID, tenantID, envID, runtimeSource)] = true
	a.mu.Unlock()
}

// RevokeObserver revokes a previously authorized runtime observer tuple immediately.
func (a *DefaultRuntimeObserverAuthorizer) RevokeObserver(observerID, tenantID, envID, runtimeSource string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.allowed, runtimeObserverKey(observerID, tenantID, envID, runtimeSource))
	a.mu.Unlock()
}

// AuthorizeRuntimeObserver verifies that observer is actively registered for the exact call scope & runtime.
func (a *DefaultRuntimeObserverAuthorizer) AuthorizeRuntimeObserver(_ context.Context, observer AuthenticatedRuntimeReconciler, call *ToolCallRecord) (bool, string, error) {
	if a == nil || call == nil {
		return false, "runtime observer authorizer is unavailable", nil
	}
	if validateStoreIdentifier(observer.ReconcilerID, "reconciler_id") != nil || isWildcardScopeSelector(observer.ReconcilerID) ||
		validateStoreIdentifier(observer.TenantID, "tenant_id") != nil || isWildcardScopeSelector(observer.TenantID) ||
		validateStoreIdentifier(observer.RuntimeSource, "runtime_source") != nil || isWildcardScopeSelector(observer.RuntimeSource) {
		return false, "invalid runtime observer identity", nil
	}
	if observer.TenantID != call.TenantID || observer.RuntimeSource != call.RuntimeSource {
		return false, "runtime observer tenant or runtime_source mismatch", nil
	}
	if call.EnvironmentID != "" && observer.EnvironmentID != call.EnvironmentID {
		return false, "runtime observer environment mismatch", nil
	}
	a.mu.RLock()
	ok := a.allowed[runtimeObserverKey(observer.ReconcilerID, observer.TenantID, observer.EnvironmentID, observer.RuntimeSource)]
	a.mu.RUnlock()
	if !ok {
		return false, "runtime observer is not authorized for this tenant/environment/runtime (STD-07)", nil
	}
	return true, "", nil
}

// ExecutionResultAuthority is the optional authority port verifying that a Tool Call's
// ExecutionReceipt was authentically issued by an external runtime authority without Studio
// simulating execution beyond REQ-PROD-006 (STD-01).
type ExecutionResultAuthority interface {
	VerifyExecutionReceipt(ctx context.Context, receipt ToolCallExecutionReceipt) (bool, string, error)
}

type secretAuthorizerProvider interface {
	secretReferenceAuthorizer() SecretReferenceAuthorizer
}

// ToolCallService orchestrates CAP-STD-008 Tool Call preparation, CAP-STD-009 lifecycle/provenance
// reconciliation, and CAP-STD-016 cross-product handoffs without executing commands (REQ-PROD-006).
type ToolCallService struct {
	store        ToolCallStore
	tools        ToolStore
	inputs       ToolInputService
	eligibility  *EligibilityService
	secretAuth   SecretReferenceAuthorizer
	observerAuth RuntimeObserverAuthorizer
	resultAuth   ExecutionResultAuthority
	now          func() time.Time
	seq          uint64
}

// WithSecretAuthorizer configures the Platform Settings secret authorizer used to re-verify
// opaque secret references at Tool Call submission time (STD-06).
func (s *ToolCallService) WithSecretAuthorizer(a SecretReferenceAuthorizer) *ToolCallService {
	s.secretAuth = a
	return s
}

// WithRuntimeObserverAuthorizer configures the server-side runtime observer authorizer
// required for ReconcileRuntimeStatus (STD-07).
func (s *ToolCallService) WithRuntimeObserverAuthorizer(a RuntimeObserverAuthorizer) *ToolCallService {
	s.observerAuth = a
	return s
}

// WithExecutionResultAuthority configures an optional external authority verifying
// ExecutionReceipts recorded during runtime reconciliation (STD-01).
func (s *ToolCallService) WithExecutionResultAuthority(a ExecutionResultAuthority) *ToolCallService {
	s.resultAuth = a
	return s
}

func (s *ToolCallService) effectiveSecretAuthorizer() SecretReferenceAuthorizer {
	if s == nil {
		return nil
	}
	if s.secretAuth != nil && !isNilLiteral(s.secretAuth) {
		return s.secretAuth
	}
	if p, ok := s.inputs.(secretAuthorizerProvider); ok {
		return p.secretReferenceAuthorizer()
	}
	return nil
}

// NewToolCallService wires CAP-STD-008/009 directly to real Studio ToolStore, ToolInputService, and EligibilityService.
func NewToolCallService(
	store ToolCallStore,
	tools ToolStore,
	inputs ToolInputService,
	eligibility *EligibilityService,
) *ToolCallService {
	if store == nil {
		store = NewInMemoryToolCallStore()
	}
	return &ToolCallService{
		store:       store,
		tools:       tools,
		inputs:      inputs,
		eligibility: eligibility,
		now:         func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the clock for deterministic testing.
func (s *ToolCallService) WithClock(fn func() time.Time) *ToolCallService {
	if fn != nil {
		s.now = fn
	}
	return s
}

func generateUniqueStudioID(prefix string, seq *uint64) string {
	n := atomic.AddUint64(seq, 1)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%x-%d", prefix, time.Now().UTC().UnixNano(), n)
	}
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), n)
}

func (s *ToolCallService) nextID(prefix string) string {
	return generateUniqueStudioID(prefix, &s.seq)
}

func (s *ToolCallService) resolveCorrelation(raw string) (string, *ErrorEnvelope) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return s.nextID("corr-std008"), nil
	}
	if raw != trimmed || len(trimmed) > maxStoreIdentifierLen || hasControlRune(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", s.nextID("corr-std008"), 400, false)
	}
	return trimmed, nil
}

func validateSafeStringList(values []string, field string) error {
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || len(trimmed) > 512 || hasControlRune(v) || looksLikeRawSecret(v) {
			return fmt.Errorf("invalid or unsafe value in %s", field)
		}
	}
	return nil
}

func validateBindingsSecretSafety(bindings []InputBinding) error {
	for _, b := range bindings {
		if err := validateStoreIdentifier(b.ParameterName, "parameter_name"); err != nil || looksLikeRawSecret(b.ParameterName) {
			return fmt.Errorf("invalid binding parameter_name")
		}
		if sVal, ok := b.Value.(string); ok {
			if hasControlRune(sVal) || looksLikeRawSecret(sVal) {
				return fmt.Errorf("raw secret material or control character forbidden in binding value")
			}
		}
		if b.SecretRef != nil {
			if err := validateStoreIdentifier(b.SecretRef.RefID, "secret_ref_id"); err != nil || looksLikeRawSecret(b.SecretRef.RefID) {
				return fmt.Errorf("invalid secret reference id")
			}
			if looksLikeRawSecret(b.SecretRef.MaskedValue) || hasControlRune(b.SecretRef.MaskedValue) {
				return fmt.Errorf("invalid secret reference masked_value")
			}
		}
		if b.EntityRef != nil {
			if err := validateStoreIdentifier(b.EntityRef.RefID, "entity_id"); err != nil || looksLikeRawSecret(b.EntityRef.RefID) {
				return fmt.Errorf("invalid entity reference id")
			}
		}
		if b.QueryAssetRef != nil {
			if err := validateStoreIdentifier(b.QueryAssetRef.AssetID, "query_asset_id"); err != nil || looksLikeRawSecret(b.QueryAssetRef.AssetID) {
				return fmt.Errorf("invalid query asset reference id")
			}
		}
	}
	return nil
}

func (s *ToolCallService) resolvePinnedTool(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
	if s.tools == nil {
		return nil, nil
	}
	if vs, ok := s.tools.(VersionedToolStore); ok && version != "" {
		if t, err := vs.GetByVersion(ctx, tenantID, toolID, version); err != nil {
			return nil, err
		} else if t != nil {
			return t, nil
		}
	}
	t, err := s.tools.Get(ctx, tenantID, toolID)
	if err != nil || t == nil {
		return nil, err
	}
	if version != "" && strings.TrimSpace(t.Version.SemVer) != version && strings.TrimSpace(t.Version.VersionID) != version {
		return nil, nil
	}
	return t, nil
}

func runtimeSourceMatchesTool(tool *ToolDefinition, runtimeSource string) bool {
	if tool == nil {
		return true
	}
	allowed := make(map[string]bool)
	for _, pr := range tool.ProviderRefs {
		if id := strings.TrimSpace(pr.ProviderID); id != "" {
			allowed[id] = true
		}
	}
	for _, dep := range tool.Dependencies {
		k := strings.ToLower(strings.TrimSpace(dep.Kind))
		if k == "runtime" || k == "provider" || k == "integration" {
			if id := strings.TrimSpace(dep.RefID); id != "" {
				allowed[id] = true
			}
		}
	}
	if src := strings.TrimSpace(tool.RuntimeAvailability.AuthoritativeSource); src != "" {
		allowed[src] = true
	}
	// When the tool explicitly declares runtime/provider bindings, RuntimeSource must match one of them (P1-2).
	if len(allowed) == 0 {
		return true
	}
	return allowed[strings.TrimSpace(runtimeSource)]
}

// PrepareToolCall implements CAP-STD-008 attributed, version-pinned, scope-bound Tool Call preparation.
// Fails closed when EligibilityService or CAP-STD-004 ToolInputService is unwired (P0-2).
func (s *ToolCallService) PrepareToolCall(
	ctx context.Context,
	auth AuthContext,
	req PrepareToolCallRequest,
) (*ToolCallRecord, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required to prepare a Tool Call", corr, 403, false)
	}
	if err := validateStoreIdentifier(req.ToolID, "tool_id"); err != nil || looksLikeRawSecret(req.ToolID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid tool_id", corr, 400, false)
	}
	pinnedVer := strings.TrimSpace(req.ToolVersion)
	if !isPinnedToolVersion(pinnedVer) || looksLikeRawSecret(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.CallerProduct, "caller_product"); err != nil || looksLikeRawSecret(req.CallerProduct) {
		return nil, NewError(ErrorCodeInvalidInput, "caller_product is required and must be valid", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.CallerObjectRef, "caller_object_ref"); err != nil || looksLikeRawSecret(req.CallerObjectRef) {
		return nil, NewError(ErrorCodeInvalidInput, "caller_object_ref is required and must be valid", corr, 400, false)
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 1024 || hasControlRune(req.Reason) || looksLikeRawSecret(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "reason is required and must be secret-safe text", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.RuntimeSource, "runtime_source"); err != nil || looksLikeRawSecret(req.RuntimeSource) {
		return nil, NewError(ErrorCodeInvalidInput, "runtime_source is required and must be valid", corr, 400, false)
	}
	if err := validateCanonicalReturnOrigin(req.ReturnOrigin); err != nil {
		return nil, NewError(ErrorCodeMissingReturnOrigin, err.Error(), corr, 400, false)
	}
	if err := validateSafeStringList(req.Targets, "targets"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}
	if err := validateSafeStringList(req.RuntimeProviderRefs, "runtime_provider_refs"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}
	traceRef := strings.TrimSpace(req.TraceRef)
	if traceRef == "" {
		traceRef = s.nextID("trace-std008")
	} else if validateStoreIdentifier(traceRef, "trace_ref") != nil || looksLikeRawSecret(traceRef) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid trace_ref", corr, 400, false)
	}
	govRef := strings.TrimSpace(req.GovernAuthorityRef)
	if govRef != "" && (validateStoreIdentifier(govRef, "govern_authority_ref") != nil || looksLikeRawSecret(govRef)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid govern_authority_ref", corr, 400, false)
	}
	if err := validateBindingsSecretSafety(req.Bindings); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}

	resolvedEnv, envErr := resolveMutationEnvironment(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}

	// Fail closed when CAP-STD-007 EligibilityService or CAP-STD-004 ToolInputService is unwired (P0-2).
	if s.eligibility == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "CAP-STD-007 EligibilityService is unavailable", corr, 503, true)
	}
	if s.inputs == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "CAP-STD-004 ToolInputService is unavailable; Tool Call preparation fails closed", corr, 503, true)
	}

	// Verify pinned Tool & declared RuntimeSource binding via ToolStore (P1-2).
	pinnedTool, toolErr := s.resolvePinnedTool(ctx, tenantID, req.ToolID, pinnedVer)
	if toolErr != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to load pinned tool definition", corr, 500, true)
	}
	if pinnedTool != nil {
		if pinnedTool.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, pinnedTool.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.ToolID, tenantID, corr)
		}
		if !runtimeSourceMatchesTool(pinnedTool, req.RuntimeSource) {
			return nil, NewError(ErrorCodeInvalidInput, "runtime_source does not match any declared Tool runtime or provider reference", corr, 400, false)
		}
	}

	// Step 1: Validate CAP-STD-007 eligibility (permissions, governance, dependency compatibility, runtime freshness).
	elig, eligErr := s.eligibility.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
		TenantRef:                 tenantID,
		EnvironmentID:             resolvedEnv,
		ToolID:                    req.ToolID,
		ToolVersion:               pinnedVer,
		GovernAuthorityRef:        govRef,
		Bindings:                  req.Bindings,
		RequireAvailableReference: req.RequireAvailableReference,
		CorrelationID:             corr,
	})
	if eligErr != nil {
		return nil, eligErr
	}

	effectiveEnv := resolvedEnv
	if elig.EnvironmentID != "" {
		effectiveEnv = elig.EnvironmentID
	}

	callID := s.nextID("call-std008")
	rec := &ToolCallRecord{
		CallID:                  callID,
		ToolID:                  elig.ToolID,
		ToolVersion:             pinnedVer,
		TenantID:                elig.TenantID,
		EnvironmentID:           effectiveEnv,
		InitiatorPrincipalID:    sanitizeAuditActor(auth.PrincipalID),
		CallerProduct:           req.CallerProduct,
		CallerObjectRef:         req.CallerObjectRef,
		Reason:                  strings.TrimSpace(req.Reason),
		Targets:                 cloneStrings(req.Targets),
		RequiresSensitiveInvoke: elig.RequiresSensitiveInvoke,
		RuntimeSource:           req.RuntimeSource,
		RuntimeProviderRefs:     cloneStrings(req.RuntimeProviderRefs),
		GovernAuthorityRef:      elig.VerifiedGovernAuthorityRef,
		EligibilityAssessmentID: elig.AssessmentID,
		TraceRef:                traceRef,
		CorrelationID:           corr,
		ReturnOrigin:            strings.TrimSpace(req.ReturnOrigin),
		CreatedAt:               now,
		UpdatedAt:               now,
		Version:                 1,
		IsAutomationRun:         false,
		IsResponseRun:           false,
		IsGenericJob:            false,
		Open015BridgeDeferred:   true,
		AutoCreatedGovernResult: false,
		AutoCreatedEvidence:     false,
		AutoCreatedFinding:      false,
		AutoCreatedIncident:     false,
	}

	// Record non-eligible outcomes explicitly in CAP-STD-008/009 canonical states (without executing).
	if !elig.Eligible {
		switch elig.State {
		case EligibilityStatePermissionBlocked, EligibilityStateGovernanceRequired:
			rec.RequestState = CallReqStatePermissionBlocked
			rec.State = CallStatePermissionBlocked
		case EligibilityStateRuntimeUnavailable:
			rec.RequestState = CallReqStateRuntimeUnavailable
			rec.State = CallStateRuntimeUnavailable
		default:
			rec.RequestState = CallReqStateRejected
			rec.State = CallStateRejected
		}
		rec.Errors = append([]string(nil), elig.BlockingReasons...)
		rec.StatusHistory = []ToolCallStatusEvent{{
			EventID: s.nextID("ev-call"), ToState: rec.State, ActorOrSource: "studio-eligibility",
			Message: strings.Join(elig.BlockingReasons, "; "), EventTime: now, RecordedAt: now,
		}}
		rec.ProvenanceChain = []string{fmt.Sprintf("v1:prepare:%s:%s:%s", rec.State, rec.InitiatorPrincipalID, corr)}
		if err := s.store.Create(ctx, rec); err != nil {
			return nil, NewError(ErrorCodeInternalError, "failed to persist prepared tool call", corr, 500, false)
		}
		return rec.Clone(), nil
	}

	// Step 2: Mandatory CAP-STD-004 input validation & CAP-SET-009 secret verification (P0-2).
	authCopy := auth
	valResp, valErr := s.inputs.ValidateInputBindings(ctx, &authCopy, &ValidateInputBindingsRequest{
		TenantRef:     elig.TenantID,
		EnvironmentID: effectiveEnv,
		ToolID:        elig.ToolID,
		ToolVersion:   pinnedVer,
		Bindings:      req.Bindings,
		CorrelationID: corr,
	})
	if valErr != nil {
		if env, ok := valErr.(*ErrorEnvelope); ok {
			return nil, env
		}
		return nil, NewError(ErrorCodeInvalidInput, "input validation failed", corr, 400, false)
	}
	if !valResp.Valid {
		switch valResp.State {
		case ValidationStateRestrictedInput, ValidationStateCrossScopeBlocked:
			rec.RequestState = CallReqStatePermissionBlocked
			rec.State = CallStatePermissionBlocked
		case ValidationStateMissingInput, ValidationStateUnvalidated:
			rec.RequestState = CallReqStateValidationPending
			rec.State = CallStateValidationPending
		default:
			// ValidationStateInvalid / ValidationStateUnsupported -> Rejected (P0-2).
			rec.RequestState = CallReqStateRejected
			rec.State = CallStateRejected
		}
		for _, iss := range valResp.Issues {
			rec.Errors = append(rec.Errors, iss.Code+":"+iss.ParameterName)
		}
		rec.StatusHistory = []ToolCallStatusEvent{{
			EventID: s.nextID("ev-call"), ToState: rec.State, ActorOrSource: "studio-input-validation",
			Message: "CAP-STD-004 input validation blocked call preparation", EventTime: now, RecordedAt: now,
		}}
		rec.ProvenanceChain = []string{fmt.Sprintf("v1:prepare:%s:%s:%s", rec.State, rec.InitiatorPrincipalID, corr)}
		if err := s.store.Create(ctx, rec); err != nil {
			return nil, NewError(ErrorCodeInternalError, "failed to persist tool call", corr, 500, false)
		}
		return rec.Clone(), nil
	}

	// Enforce InvocationReady and propagate secret-reference environment scope & re-verification bindings (P0-2 / STD-06).
	inputRefs := make([]string, 0, len(valResp.ValidatedBindings))
	secretRefIDs := make([]string, 0)
	secretBindings := make([]ToolCallSecretBinding, 0)
	for _, vb := range valResp.ValidatedBindings {
		vbEnv := strings.TrimSpace(vb.EnvironmentID)
		if vbEnv != "" {
			if !EnvironmentVisibleToCaller(auth, vbEnv) {
				return nil, NewError(ErrorCodeCrossScopeBlocked, "verified binding environment is outside caller scope", corr, 403, false)
			}
			if rec.EnvironmentID == "" {
				rec.EnvironmentID = vbEnv
			} else if rec.EnvironmentID != vbEnv {
				return nil, NewError(ErrorCodeCrossScopeBlocked, "conflicting environments across verified bindings and call scope", corr, 403, false)
			}
		}
		if vb.FunctionalType == FunctionalTypeSecretRef {
			rec.RequiresSensitiveInvoke = true
			if vb.RefID != "" {
				secretRefIDs = append(secretRefIDs, vb.RefID)
				inputRefs = append(inputRefs, "secret-ref:"+vb.ParameterName+"="+vb.RefID)
				secretBindings = append(secretBindings, ToolCallSecretBinding{
					ParameterName: strings.TrimSpace(vb.ParameterName),
					RefID:         strings.TrimSpace(vb.RefID),
					Owner:         "Settings",
					TenantID:      rec.TenantID,
					EnvironmentID: vbEnv,
					SecretType:    strings.TrimSpace(vb.SecretType),
					RequiredScope: strings.TrimSpace(vb.RequiredScope),
					PinnedVersion: vb.SecretVersion,
					ExpiresAt:     vb.SecretExpiresAt,
				})
			}
		} else {
			inputRefs = append(inputRefs, "param:"+vb.ParameterName)
		}
	}
	if len(secretRefIDs) > 0 && !valResp.SecretAuthorityVerified {
		rec.RequestState = CallReqStatePermissionBlocked
		rec.State = CallStatePermissionBlocked
		rec.Errors = append(rec.Errors, "secret-authority-unverified")
		rec.StatusHistory = []ToolCallStatusEvent{{
			EventID: s.nextID("ev-call"), ToState: rec.State, ActorOrSource: "studio-input-validation",
			Message: "Platform Settings CAP-SET-009 secret authority not verified", EventTime: now, RecordedAt: now,
		}}
		rec.ProvenanceChain = []string{fmt.Sprintf("v1:prepare:%s:%s:%s", rec.State, rec.InitiatorPrincipalID, corr)}
		if err := s.store.Create(ctx, rec); err != nil {
			return nil, NewError(ErrorCodeInternalError, "failed to persist tool call", corr, 500, false)
		}
		return rec.Clone(), nil
	}
	if !valResp.InvocationReady {
		rec.RequestState = CallReqStateRejected
		rec.State = CallStateRejected
		rec.Errors = append(rec.Errors, "tool-not-invocation-ready")
		rec.StatusHistory = []ToolCallStatusEvent{{
			EventID: s.nextID("ev-call"), ToState: rec.State, ActorOrSource: "studio-input-validation",
			Message: "CAP-STD-004 InvocationReady is false (tool contract not available-reference or incomplete)", EventTime: now, RecordedAt: now,
		}}
		rec.ProvenanceChain = []string{fmt.Sprintf("v1:prepare:%s:%s:%s", rec.State, rec.InitiatorPrincipalID, corr)}
		if err := s.store.Create(ctx, rec); err != nil {
			return nil, NewError(ErrorCodeInternalError, "failed to persist tool call", corr, 500, false)
		}
		return rec.Clone(), nil
	}

	sort.Strings(inputRefs)
	sort.Strings(secretRefIDs)
	for i := range secretBindings {
		if secretBindings[i].EnvironmentID == "" && rec.EnvironmentID != "" {
			secretBindings[i].EnvironmentID = rec.EnvironmentID
		}
	}
	rec.InputRefs = inputRefs
	rec.SecretRefIDs = secretRefIDs
	rec.SecretBindings = secretBindings
	if len(secretRefIDs) > 0 {
		rec.MaskedSecretDisplay = "***"
	}
	rec.RequestState = CallReqStateReady
	rec.State = CallStateReady
	rec.FreshnessExpiresAt = now.Add(defaultToolCallFreshnessTTL)
	rec.StatusHistory = []ToolCallStatusEvent{
		{EventID: s.nextID("ev-call"), ToState: CallStatePrepared, ActorOrSource: rec.InitiatorPrincipalID, Message: "call context attributed", EventTime: now, RecordedAt: now},
		{EventID: s.nextID("ev-call"), FromState: CallStatePrepared, ToState: CallStateReady, ActorOrSource: "studio-call-service", Message: "eligibility and CAP-STD-004 inputs verified", EventTime: now, RecordedAt: now},
	}
	rec.ProvenanceChain = []string{
		fmt.Sprintf("v1:prepare:ready:%s:%s:%s", rec.ToolID+"@"+rec.ToolVersion, rec.InitiatorPrincipalID, corr),
	}
	if err := s.store.Create(ctx, rec); err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to persist ready tool call", corr, 500, false)
	}
	return rec.Clone(), nil
}

// MarkCallSubmitted records handoff of a fresh, still-eligible ready Tool Call to its external runtime owner
// (ready -> queued). Re-verifies sensitive invoke permission, freshness expiry, and CAP-STD-007 eligibility (P1-2).
func (s *ToolCallService) MarkCallSubmitted(
	ctx context.Context,
	auth AuthContext,
	tenantRef, envID, callID, correlationID string,
) (*ToolCallRecord, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(correlationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	if !auth.HasPermission(PermStudioLibraryRead) || !auth.HasPermission(PermStudioDeploymentManage) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read and perm.studio.deployment.manage are required to submit a prepared Tool Call", corr, 403, false)
	}
	if err := validateStoreIdentifier(callID, "call_id"); err != nil || looksLikeRawSecret(callID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid call_id", corr, 400, false)
	}
	if envID != "" && (hasControlRune(envID) || isWildcardScopeSelector(envID) || !EnvironmentVisibleToCaller(auth, envID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
	}
	cur, err := s.store.Get(ctx, tenantID, callID)
	if err != nil {
		return nil, NewAssetNotFoundError(callID, tenantID, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(callID, tenantID, corr)
		}
		if envID != "" && strings.TrimSpace(envID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on tool call submission", corr, 403, false)
		}
	}
	if cur.State != CallStateReady {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("only ready tool calls may be submitted, current state is %q", cur.State), corr, 400, false)
	}
	// Reject stale/expired ready call before dispatch (P1-2).
	if !cur.FreshnessExpiresAt.IsZero() && !now.Before(cur.FreshnessExpiresAt) {
		return nil, NewError(ErrorCodeStaleReference, "prepared tool call eligibility has expired; re-prepare before submitting", corr, 409, false)
	}
	// Re-verify CAP-STD-007 eligibility right before submission (P1-2 / P1-4).
	if s.eligibility == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "CAP-STD-007 EligibilityService is unavailable", corr, 503, true)
	}
	reElig, eligErr := s.eligibility.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
		TenantRef:                 cur.TenantID,
		EnvironmentID:             cur.EnvironmentID,
		ToolID:                    cur.ToolID,
		ToolVersion:               cur.ToolVersion,
		GovernAuthorityRef:        cur.GovernAuthorityRef,
		RequireAvailableReference: true,
		CorrelationID:             corr,
	})
	if eligErr != nil {
		return nil, eligErr
	}
	// Reject non-runtime eligibility failures (permissions, SoD, governance, incompatibility) BEFORE secret
	// re-verification so unauthorized callers never trigger secret reference lookups (zero oracle).
	if !reElig.Eligible && reElig.State != EligibilityStateRuntimeUnavailable {
		return nil, NewError(ErrorCodePermissionDenied, fmt.Sprintf("tool call is no longer eligible for submission (%s)", reElig.State), corr, 403, false)
	}
	// Enforce fail-closed server-side sensitive invocation policy AND live secret-reference re-verification
	// before submission so secrets revoked, rotated, expired, or unauthorized between Prepare and Submit fail closed (P1-4 / STD-06).
	if cur.RequiresSensitiveInvoke || len(cur.SecretRefIDs) > 0 || len(cur.SecretBindings) > 0 {
		allowed, denyReason := s.eligibility.authorizeSensitiveInvocation(ctx, auth, SensitiveInvocationPolicyRequest{
			TenantID:         cur.TenantID,
			EnvironmentID:    cur.EnvironmentID,
			ActorPrincipalID: auth.PrincipalID,
			ToolID:           cur.ToolID,
			ToolVersion:      cur.ToolVersion,
			ActionClass:      reElig.ActionClass,
			RiskClass:        reElig.RiskClassification,
			HasSecretRefs:    len(cur.SecretRefIDs) > 0 || len(cur.SecretBindings) > 0,
		})
		if !allowed {
			return nil, NewError(ErrorCodePermissionDenied, denyReason, corr, 403, false)
		}
	}
	if len(cur.SecretRefIDs) > 0 || len(cur.SecretBindings) > 0 {
		// P2-4 / STD-06: Verify EVERY SecretRefID on the call has a matching opaque SecretBinding entry (not just length equality).
		boundRefs := make(map[string]bool, len(cur.SecretBindings))
		for _, sb := range cur.SecretBindings {
			if id := strings.TrimSpace(sb.RefID); id != "" {
				boundRefs[id] = true
			}
		}
		if len(cur.SecretBindings) == 0 {
			return nil, NewError(ErrorCodeRestrictedInput, "tool call is missing opaque secret reference binding metadata required for submission re-verification (STD-06)", corr, 403, false)
		}
		for _, reqRefID := range cur.SecretRefIDs {
			if !boundRefs[strings.TrimSpace(reqRefID)] {
				return nil, NewError(ErrorCodeRestrictedInput, "tool call is missing opaque secret reference binding metadata for one or more bound secrets (STD-06)", corr, 403, false)
			}
		}
		secAuth := s.effectiveSecretAuthorizer()
		if secAuth == nil {
			return nil, NewError(ErrorCodeUnavailableRuntime, "Platform Settings SecretReferenceAuthorizer is unavailable for submission-time secret re-verification (STD-06)", corr, 503, false)
		}
		verifyCtx := attachVerifiedStudioConsumerContext(ctx, auth, cur.EnvironmentID)
		for _, sb := range cur.SecretBindings {
			if !sb.ExpiresAt.IsZero() && !now.Before(sb.ExpiresAt) {
				return nil, NewError(ErrorCodeStaleReference, fmt.Sprintf("bound secret reference for parameter %q has expired before submission (STD-06)", sb.ParameterName), corr, 409, false)
			}
			sbEnv := strings.TrimSpace(sb.EnvironmentID)
			if sbEnv == "" {
				sbEnv = cur.EnvironmentID
			}
			res, secErr := secAuth.VerifySecretReference(verifyCtx, SecretReferenceCheckRequest{
				RefID:                          sb.RefID,
				Owner:                          "Settings",
				SecretType:                     sb.SecretType,
				RequiredScope:                  sb.RequiredScope,
				ExpectedVersion:                sb.PinnedVersion,
				TenantID:                       cur.TenantID,
				EnvironmentID:                  sbEnv,
				CallerPrincipalID:              auth.PrincipalID,
				CallerTenantID:                 auth.TenantID,
				CallerEnvironmentID:            auth.EnvironmentID,
				CallerAuthorizedTenants:        cloneStringsPreserveEmpty(auth.AuthorizedTenantSet),
				CallerAuthorizedEnvironments:   cloneStringsPreserveEmpty(auth.AuthorizedEnvironments),
				ExplicitAuthorizedTenants:      auth.ExplicitAuthorizedTenants || auth.AuthorizedTenantSet != nil,
				ExplicitAuthorizedEnvironments: auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil,
			})
			if secErr != nil {
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("submission-time secret reference verification failed for parameter %q (STD-06)", sb.ParameterName), corr, 403, false)
			}
			if !res.Exists || !res.Authorized || res.Revoked || res.Expired {
				if res.Revoked || res.Expired {
					return nil, NewError(ErrorCodeStaleReference, fmt.Sprintf("bound secret reference for parameter %q is revoked or expired at submission (STD-06)", sb.ParameterName), corr, 409, false)
				}
				if (sb.PinnedVersion > 0 && res.Version > 0 && res.Version != sb.PinnedVersion) || strings.Contains(strings.ToLower(res.Reason), "version mismatch") {
					return nil, NewError(ErrorCodeStaleReference, fmt.Sprintf("bound secret reference version changed since preparation for parameter %q (STD-06)", sb.ParameterName), corr, 409, false)
				}
				return nil, NewError(ErrorCodeRestrictedInput, fmt.Sprintf("bound secret reference for parameter %q is no longer authorized or version-matched at submission (STD-06)", sb.ParameterName), corr, 403, false)
			}
			resTenant := strings.TrimSpace(res.TenantID)
			resEnv := strings.TrimSpace(res.EnvironmentID)
			if resTenant != cur.TenantID ||
				(cur.EnvironmentID != "" && resEnv != cur.EnvironmentID) ||
				(sbEnv != "" && resEnv != sbEnv) ||
				(resEnv != "" && !EnvironmentVisibleToCaller(auth, resEnv)) {
				return nil, NewError(ErrorCodeCrossScopeBlocked, fmt.Sprintf("bound secret reference scope drifted before submission for parameter %q (STD-06)", sb.ParameterName), corr, 403, false)
			}
			// P2-4 / STD-06: Fail closed if PinnedVersion > 0 and authorizer omits or mismatches Version (including Version == 0).
			if sb.PinnedVersion > 0 && res.Version != sb.PinnedVersion {
				return nil, NewError(ErrorCodeStaleReference, fmt.Sprintf("bound secret reference version changed or unattested since preparation for parameter %q (STD-06)", sb.ParameterName), corr, 409, false)
			}
			if !res.ExpiresAt.IsZero() && !now.Before(res.ExpiresAt) {
				return nil, NewError(ErrorCodeStaleReference, fmt.Sprintf("bound secret reference expired at submission for parameter %q (STD-06)", sb.ParameterName), corr, 409, false)
			}
		}
	}
	if !reElig.Eligible {
		return nil, NewError(ErrorCodePermissionDenied, fmt.Sprintf("tool call is no longer eligible for submission (%s)", reElig.State), corr, 403, false)
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.State = CallStateQueued
	next.UpdatedAt = now
	next.LastRuntimeEventAt = now
	next.FreshnessExpiresAt = now.Add(defaultToolCallFreshnessTTL)
	next.StatusHistory = append(next.StatusHistory, ToolCallStatusEvent{
		EventID: s.nextID("ev-submit"), FromState: cur.State, ToState: CallStateQueued,
		ActorOrSource: sanitizeAuditActor(auth.PrincipalID), Message: "handed off to runtime owner " + cur.RuntimeSource,
		EventTime: now, RecordedAt: now,
	})
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:submit:ready->queued:%s:%s", next.Version, cur.RuntimeSource, corr))
	if err := s.store.CompareAndSwap(ctx, cur.Version, next); err != nil {
		return nil, NewError(ErrorCodeConcurrencyConflict, "tool call modified concurrently", corr, 409, true)
	}
	return next.Clone(), nil
}

// validToolCallRuntimeTransition defines legal post-handoff CAP-STD-009 runtime transitions.
// STD-07: Ready -> Queued is STRICTLY forbidden here; ONLY MarkCallSubmitted may submit a Ready Tool Call.
func validToolCallRuntimeTransition(from, to ToolCallLifecycleState) bool {
	if from.IsTerminal() {
		return false
	}
	switch from {
	case CallStateQueued:
		return to == CallStateAccepted || to == CallStateRunning || to == CallStateCancelled || to == CallStateFailed || to == CallStateTimeout || to == CallStateRejected || to == CallStateUnsupported || to == CallStateRuntimeUnavailable
	case CallStateAccepted:
		return to == CallStateRunning || to == CallStatePartial || to == CallStateCompleted || to == CallStateFailed || to == CallStateTimeout || to == CallStateCancelled || to == CallStateRuntimeUnavailable
	case CallStateRunning:
		return to == CallStateRunning || to == CallStatePartial || to == CallStateCompleted || to == CallStateFailed || to == CallStateTimeout || to == CallStateCancelled || to == CallStateRuntimeUnavailable
	case CallStatePartial:
		return to == CallStatePartial || to == CallStateCompleted || to == CallStateFailed || to == CallStateTimeout || to == CallStateCancelled || to == CallStateRuntimeUnavailable
	default:
		return false
	}
}

// ReconcileRuntimeStatus applies an authoritative runtime status event onto CAP-STD-009 lifecycle state
// with strict PermStudioToolCallReconcile (P2-1), bounded FreshnessTTL (P3-1), monotonic event-time checking,
// idempotent duplicate absorption, and append-only provenance.
func (s *ToolCallService) ReconcileRuntimeStatus(
	ctx context.Context,
	auth AuthContext,
	req ReconcileRuntimeStatusRequest,
) (*ReconcileRuntimeStatusResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	// Strictly require server-verified AuthenticatedRuntimeReconciler service identity (no authoring/health fallback, P2-1 / NEW-01).
	reconciler, hasReconciler := RuntimeReconcilerFromContext(ctx)
	if !hasReconciler ||
		validateStoreIdentifier(reconciler.ReconcilerID, "reconciler_id") != nil || isWildcardScopeSelector(reconciler.ReconcilerID) ||
		validateStoreIdentifier(reconciler.TenantID, "reconciler_tenant_id") != nil || isWildcardScopeSelector(reconciler.TenantID) ||
		validateStoreIdentifier(reconciler.RuntimeSource, "reconciler_runtime_source") != nil || isWildcardScopeSelector(reconciler.RuntimeSource) {
		return nil, NewError(ErrorCodePermissionDenied, "authenticated runtime reconciler service identity is required to reconcile runtime status", corr, 403, false)
	}
	if strings.TrimSpace(reconciler.TenantID) != tenantID {
		return nil, NewError(ErrorCodeCrossTenantMutationForbidden, "runtime reconciler tenant does not match target tenant", corr, 403, false)
	}
	if reconciler.EnvironmentID != "" && (validateStoreIdentifier(reconciler.EnvironmentID, "reconciler_environment_id") != nil || isWildcardScopeSelector(reconciler.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "runtime reconciler environment is invalid", corr, 403, false)
	}
	if err := validateStoreIdentifier(req.CallID, "call_id"); err != nil || looksLikeRawSecret(req.CallID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid call_id", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.EventID, "event_id"); err != nil || looksLikeRawSecret(req.EventID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid event_id", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.RuntimeSource, "runtime_source"); err != nil || looksLikeRawSecret(req.RuntimeSource) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid runtime_source", corr, 400, false)
	}
	if !req.TargetState.IsValid() {
		return nil, NewError(ErrorCodeInvalidInput, "invalid target_state", corr, 400, false)
	}
	if req.ProgressPercent < 0 || req.ProgressPercent > 100 {
		return nil, NewError(ErrorCodeInvalidInput, "progress_percent must be between 0 and 100", corr, 400, false)
	}
	if req.FreshnessTTL < 0 || req.FreshnessTTL > maxToolCallFreshnessTTL {
		return nil, NewError(ErrorCodeInvalidInput, "freshness_ttl must be within [0, 1h]", corr, 400, false)
	}
	if req.EventTime.IsZero() || req.EventTime.After(now.Add(1*time.Minute)) {
		return nil, NewError(ErrorCodeInvalidInput, "event_time must be non-zero and not in the future", corr, 400, false)
	}
	if req.Message != "" && (len(req.Message) > 1024 || hasControlRune(req.Message) || looksLikeRawSecret(req.Message)) {
		return nil, NewError(ErrorCodeInvalidInput, "message contains forbidden control characters or raw secret material", corr, 400, false)
	}
	if err := validateSafeStringList(req.Warnings, "warnings"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}
	if err := validateSafeStringList(req.Errors, "errors"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}
	if err := validateSafeStringList(req.ProducedRefs, "produced_refs"); err != nil {
		return nil, NewError(ErrorCodeInvalidInput, err.Error(), corr, 400, false)
	}
	if req.EnvironmentID != "" && (hasControlRune(req.EnvironmentID) || isWildcardScopeSelector(req.EnvironmentID) || !EnvironmentVisibleToCaller(auth, req.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
	}

	cur, err := s.store.Get(ctx, tenantID, req.CallID)
	if err != nil {
		return nil, NewAssetNotFoundError(req.CallID, tenantID, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.CallID, tenantID, corr)
		}
		if strings.TrimSpace(reconciler.EnvironmentID) != strings.TrimSpace(cur.EnvironmentID) {
			return nil, NewError(ErrorCodePermissionDenied, "runtime reconciler environment does not match tool call environment", corr, 403, false)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on runtime reconciliation", corr, 403, false)
		}
	}
	if req.RuntimeSource != cur.RuntimeSource || strings.TrimSpace(reconciler.RuntimeSource) != cur.RuntimeSource {
		return nil, NewError(ErrorCodePermissionDenied, "runtime_source does not match canonical call runtime owner", corr, 403, false)
	}
	// STD-07: Enforce server-side RuntimeObserverAuthorizer (never trust caller-constructed context alone).
	if s.observerAuth == nil || isNilLiteral(s.observerAuth) {
		return nil, NewError(ErrorCodePermissionDenied, "server-side RuntimeObserverAuthorizer is required for runtime reconciliation (STD-07)", corr, 403, false)
	}
	obsOK, obsReason, obsErr := s.observerAuth.AuthorizeRuntimeObserver(ctx, reconciler, cur)
	if obsErr != nil || !obsOK {
		reason := "runtime observer authorization denied (STD-07)"
		if scrubbed := scrubAuditText(obsReason); scrubbed != "" {
			reason = scrubbed
		}
		return nil, NewError(ErrorCodePermissionDenied, reason, corr, 403, false)
	}
	// STD-07: Validate explicit ToolID/ToolVersion/RunID bindings when supplied.
	if req.ToolID != "" && strings.TrimSpace(req.ToolID) != cur.ToolID {
		return nil, NewError(ErrorCodeInvalidInput, "reconciliation tool_id does not match canonical call tool_id (STD-07)", corr, 400, false)
	}
	if req.ToolVersion != "" && strings.TrimSpace(req.ToolVersion) != cur.ToolVersion {
		return nil, NewError(ErrorCodeInvalidInput, "reconciliation tool_version does not match canonical call tool_version (STD-07)", corr, 400, false)
	}
	trimmedRunID := strings.TrimSpace(req.RunID)
	if req.RunID != trimmedRunID || (trimmedRunID != "" && (validateStoreIdentifier(trimmedRunID, "run_id") != nil || looksLikeRawSecret(trimmedRunID))) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid run_id", corr, 400, false)
	}
	if cur.RunID != "" && trimmedRunID != cur.RunID {
		return nil, NewError(ErrorCodeConcurrencyConflict, "reconciliation run_id must match bound canonical call run_id (STD-07)", corr, 409, false)
	}
	// Idempotent duplicate event handling (CAP-STD-009 §22).
	if containsTrimmed(cur.ProcessedEventIDs, req.EventID) {
		return &ReconcileRuntimeStatusResult{Call: cur.Clone(), DuplicateIgnored: true}, nil
	}
	// Reject out-of-order / regressive event timestamps explicitly.
	if req.EventTime.UTC().Before(cur.CreatedAt) {
		return nil, NewError(ErrorCodeInvalidInput, "runtime event_time cannot predate tool call creation", corr, 400, false)
	}
	if !cur.LastRuntimeEventAt.IsZero() && req.EventTime.UTC().Before(cur.LastRuntimeEventAt) {
		return nil, NewError(ErrorCodeStaleReference, "out-of-order runtime event_time predates last reconciled event", corr, 409, false)
	}
	if cur.State == CallStateReady {
		return nil, NewError(ErrorCodeInvalidInput, "ready tool calls must be submitted via MarkCallSubmitted before runtime reconciliation (STD-07)", corr, 400, false)
	}
	if !validToolCallRuntimeTransition(cur.State, req.TargetState) {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid CAP-STD-009 transition %s -> %s", cur.State, req.TargetState), corr, 400, false)
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.State = req.TargetState
	if trimmedRunID != "" && next.RunID == "" {
		next.RunID = trimmedRunID
	}
	if req.ProgressPercent > next.ProgressPercent {
		next.ProgressPercent = req.ProgressPercent
	}
	if req.TargetState == CallStateCompleted {
		next.ProgressPercent = 100
	}
	next.Warnings = append(next.Warnings, req.Warnings...)
	next.Errors = append(next.Errors, req.Errors...)
	next.ProducedRefs = append(next.ProducedRefs, req.ProducedRefs...)
	next.ProcessedEventIDs = append(next.ProcessedEventIDs, req.EventID)
	evTime := req.EventTime.UTC()
	if next.StartedAt.IsZero() && (req.TargetState == CallStateRunning || req.TargetState == CallStatePartial ||
		req.TargetState == CallStateCompleted || req.TargetState == CallStateFailed || req.TargetState == CallStateTimeout) {
		next.StartedAt = evTime
	}
	if req.TargetState.IsTerminal() {
		next.CompletedAt = evTime
	}
	next.LastRuntimeEventAt = evTime
	ttl := req.FreshnessTTL
	if ttl == 0 {
		ttl = defaultToolCallFreshnessTTL
	}
	next.FreshnessExpiresAt = evTime.Add(ttl)
	next.UpdatedAt = now

	// STD-01 / P1-2: Record authority-issued immutable execution receipt ONLY on outcome-bearing states,
	// with strict untrimmed-digest, RunID, AuthorityID, symmetric ProducedRefs, and timestamp verification.
	if req.ExecutionReceipt != nil || req.OutputDigest != "" || req.ReceiptID != "" {
		switch req.TargetState {
		case CallStatePartial, CallStateCompleted, CallStateFailed, CallStateTimeout, CallStateRuntimeUnavailable, CallStateUnsupported:
		default:
			return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("execution_receipt may only be attached on outcome-bearing states, not %q (STD-01)", req.TargetState), corr, 400, false)
		}
		if req.OutputDigest != strings.TrimSpace(req.OutputDigest) || req.ReceiptID != strings.TrimSpace(req.ReceiptID) || req.AuthorityID != strings.TrimSpace(req.AuthorityID) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt fields must not contain leading/trailing whitespace (STD-01)", corr, 400, false)
		}
		var rc ToolCallExecutionReceipt
		if req.ExecutionReceipt != nil {
			rc = *req.ExecutionReceipt.Clone()
			if rc.OutputDigest != strings.TrimSpace(rc.OutputDigest) || rc.ReceiptID != strings.TrimSpace(rc.ReceiptID) || rc.AuthorityID != strings.TrimSpace(rc.AuthorityID) || rc.RunID != strings.TrimSpace(rc.RunID) {
				return nil, NewError(ErrorCodeInvalidInput, "execution_receipt identifiers and output_digest must be trimmed (STD-01)", corr, 400, false)
			}
			if req.OutputDigest != "" && rc.OutputDigest != req.OutputDigest {
				return nil, NewError(ErrorCodeInvalidInput, "execution_receipt output_digest conflicts with top-level output_digest (STD-01)", corr, 400, false)
			}
			if req.ReceiptID != "" && rc.ReceiptID != req.ReceiptID {
				return nil, NewError(ErrorCodeInvalidInput, "execution_receipt receipt_id conflicts with top-level receipt_id (STD-01)", corr, 400, false)
			}
			if req.AuthorityID != "" && rc.AuthorityID != req.AuthorityID {
				return nil, NewError(ErrorCodeInvalidInput, "execution_receipt authority_id conflicts with top-level authority_id (STD-01)", corr, 400, false)
			}
		} else {
			rc = ToolCallExecutionReceipt{
				ReceiptID:     req.ReceiptID,
				AuthorityID:   req.AuthorityID,
				CallID:        cur.CallID,
				RunID:         next.RunID,
				ToolID:        cur.ToolID,
				ToolVersion:   cur.ToolVersion,
				TenantID:      cur.TenantID,
				EnvironmentID: cur.EnvironmentID,
				RuntimeSource: cur.RuntimeSource,
				State:         req.TargetState,
				OutputDigest:  req.OutputDigest,
				InputRefs:     cloneStrings(cur.InputRefs),
				ProducedRefs:  cloneStrings(next.ProducedRefs),
				StartedAt:     next.StartedAt,
				ObservedAt:    evTime,
				CompletedAt:   next.CompletedAt,
				IssuedAt:      now,
			}
			if rc.ReceiptID == "" {
				rc.ReceiptID = s.nextID("rcpt-call")
			}
			if rc.AuthorityID == "" {
				rc.AuthorityID = strings.TrimSpace(reconciler.ReconcilerID)
			}
		}
		if validateStoreIdentifier(rc.ReceiptID, "receipt_id") != nil || looksLikeRawSecret(rc.ReceiptID) ||
			validateStoreIdentifier(rc.AuthorityID, "authority_id") != nil || looksLikeRawSecret(rc.AuthorityID) ||
			!outputDigestPattern.MatchString(rc.OutputDigest) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid execution_receipt identifiers or output_digest (STD-01)", corr, 400, false)
		}
		if rc.CallID != cur.CallID || rc.ToolID != cur.ToolID || rc.ToolVersion != cur.ToolVersion ||
			rc.TenantID != cur.TenantID || rc.EnvironmentID != cur.EnvironmentID || rc.RuntimeSource != cur.RuntimeSource ||
			rc.State != req.TargetState {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt bindings do not match canonical tool call (STD-01)", corr, 400, false)
		}
		if rc.RunID != "" {
			if validateStoreIdentifier(rc.RunID, "run_id") != nil || looksLikeRawSecret(rc.RunID) {
				return nil, NewError(ErrorCodeInvalidInput, "invalid execution_receipt run_id (STD-01)", corr, 400, false)
			}
			if next.RunID == "" {
				next.RunID = rc.RunID
			} else if next.RunID != rc.RunID {
				return nil, NewError(ErrorCodeInvalidInput, "execution_receipt run_id does not match canonical call run_id (STD-01)", corr, 400, false)
			}
		} else if next.RunID != "" {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt must bind the canonical call run_id (STD-01)", corr, 400, false)
		}
		if !stringSetEqual(rc.InputRefs, cur.InputRefs) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt input_refs do not match canonical call input_refs (STD-01)", corr, 400, false)
		}
		// P1-2: Enforce symmetric ProducedRefs equality (an empty receipt slice cannot omit recorded artifacts).
		if !stringSetEqual(rc.ProducedRefs, next.ProducedRefs) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt produced_refs do not match reconciled produced_refs (STD-01)", corr, 400, false)
		}
		// P1-2: Enforce exact canonical timestamp alignment on ExecutionReceipt.
		if !rc.StartedAt.Equal(next.StartedAt) || !rc.CompletedAt.Equal(next.CompletedAt) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt started_at/completed_at do not match canonical tool call timestamps (STD-01)", corr, 400, false)
		}
		if rc.ObservedAt.IsZero() || !rc.ObservedAt.UTC().Equal(evTime) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt observed_at must match reconciled runtime event_time (STD-01)", corr, 400, false)
		}
		if rc.IssuedAt.IsZero() {
			rc.IssuedAt = now
		} else if rc.IssuedAt.UTC().Before(cur.CreatedAt) || rc.IssuedAt.UTC().After(now.Add(1*time.Minute)) {
			return nil, NewError(ErrorCodeInvalidInput, "execution_receipt issued_at is outside valid bounds (STD-01)", corr, 400, false)
		}
		if cur.ExecutionReceipt != nil && cur.ExecutionReceipt.State.IsTerminal() {
			return nil, NewError(ErrorCodeConcurrencyConflict, "cannot overwrite immutable terminal execution receipt (STD-01)", corr, 409, false)
		}
		if s.resultAuth != nil && !isNilLiteral(s.resultAuth) {
			ok, rReason, rErr := s.resultAuth.VerifyExecutionReceipt(ctx, rc)
			if rErr != nil || !ok {
				reason := "execution result authority rejected execution receipt (STD-01)"
				if scrubbed := scrubAuditText(rReason); scrubbed != "" {
					reason = scrubbed
				}
				return nil, NewError(ErrorCodePermissionDenied, reason, corr, 403, false)
			}
		} else if rc.AuthorityID != strings.TrimSpace(reconciler.ReconcilerID) {
			return nil, NewError(ErrorCodePermissionDenied, "execution_receipt authority_id must match authenticated runtime observer when no external ExecutionResultAuthority is wired (STD-01)", corr, 403, false)
		}
		next.ExecutionReceipt = rc.Clone()
	} else if cur.ExecutionReceipt != nil {
		// Codex P1 / STD-01 / STD-08: When advancing a call without a replacement execution receipt
		// (e.g. Partial -> Failed/Cancelled/Timeout/RuntimeUnavailable or Partial progress heartbeat),
		// clear the obsolete non-terminal partial receipt so FileToolCallStore invariants remain valid
		// and stale partial receipts can never attest a subsequent state, while preserving receipt ID
		// traceability in ProvenanceChain.
		if cur.ExecutionReceipt.State.IsTerminal() {
			return nil, NewError(ErrorCodeConcurrencyConflict, "cannot advance terminal tool call with immutable execution receipt (STD-01)", corr, 409, false)
		}
		next.ExecutionReceipt = nil
		next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:partial-receipt-cleared:%s:%s", next.Version, cur.ExecutionReceipt.ReceiptID, corr))
	}
	next.StatusHistory = append(next.StatusHistory, ToolCallStatusEvent{
		EventID:         req.EventID,
		FromState:       cur.State,
		ToState:         req.TargetState,
		ActorOrSource:   req.RuntimeSource,
		ProgressPercent: next.ProgressPercent,
		Message:         strings.TrimSpace(req.Message),
		EventTime:       evTime,
		RecordedAt:      now,
	})
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:reconcile:%s->%s:%s:%s", next.Version, cur.State, req.TargetState, req.EventID, corr))

	if err := s.store.CompareAndSwap(ctx, cur.Version, next); err != nil {
		return nil, NewError(ErrorCodeConcurrencyConflict, "tool call modified concurrently", corr, 409, true)
	}
	return &ReconcileRuntimeStatusResult{Call: next.Clone(), DuplicateIgnored: false}, nil
}

// RequestCancel implements authorized CAP-STD-009 §12 Class 2 cancellation request.
// Strictly requires PermStudioToolCallCancel (P2-1) and handles repeated in-flight requests idempotently (P3-1).
func (s *ToolCallService) RequestCancel(
	ctx context.Context,
	auth AuthContext,
	req CancelToolCallRequest,
) (*ToolCallRecord, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	// Strictly require operational Control Room + Deployment authority (never Human Gate authoring or ArtifactManage, P1-4 / NEW-01).
	if !auth.HasPermission(PermStudioControlRoomRead) || !auth.HasPermission(PermStudioDeploymentManage) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.control-room.read and perm.studio.deployment.manage are required to cancel a Tool Call", corr, 403, false)
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 1024 || hasControlRune(req.Reason) || looksLikeRawSecret(req.Reason) {
		return nil, NewError(ErrorCodeInvalidInput, "cancel reason is required and must be secret-safe", corr, 400, false)
	}
	if err := validateStoreIdentifier(req.CallID, "call_id"); err != nil || looksLikeRawSecret(req.CallID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid call_id", corr, 400, false)
	}
	if req.EnvironmentID != "" && (hasControlRune(req.EnvironmentID) || isWildcardScopeSelector(req.EnvironmentID) || !EnvironmentVisibleToCaller(auth, req.EnvironmentID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
	}
	cur, err := s.store.Get(ctx, tenantID, req.CallID)
	if err != nil {
		return nil, NewAssetNotFoundError(req.CallID, tenantID, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.CallID, tenantID, corr)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on cancel request", corr, 403, false)
		}
	}
	if cur.State.IsTerminal() {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("cannot cancel terminal tool call in state %q", cur.State), corr, 400, false)
	}
	// Idempotent handling when cancellation was already requested for an in-flight call (P3-1).
	if cur.CancelRequested {
		return cur.Clone(), nil
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.CancelRequested = true
	next.CancelRequestedBy = sanitizeAuditActor(auth.PrincipalID)
	next.CancelRequestedAt = now
	next.UpdatedAt = now
	if cur.State == CallStatePrepared || cur.State == CallStateValidationPending || cur.State == CallStateReady {
		next.State = CallStateCancelled
		next.CompletedAt = now
	}
	next.StatusHistory = append(next.StatusHistory, ToolCallStatusEvent{
		EventID: s.nextID("ev-cancel"), FromState: cur.State, ToState: next.State,
		ActorOrSource: next.CancelRequestedBy, Message: "cancel requested: " + strings.TrimSpace(req.Reason),
		EventTime: now, RecordedAt: now,
	})
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:cancel-requested:%s:%s", next.Version, next.CancelRequestedBy, corr))
	if err := s.store.CompareAndSwap(ctx, cur.Version, next); err != nil {
		return nil, NewError(ErrorCodeConcurrencyConflict, "tool call modified concurrently", corr, 409, true)
	}
	return next.Clone(), nil
}

// InspectToolCall returns a scope-isolated CAP-STD-009 projection strictly requiring PermStudioToolCallRead (P2-1),
// with explicit staleness detection (never fabricating completion when runtime status is stale, CAP-STD-009 §25).
func (s *ToolCallService) InspectToolCall(
	ctx context.Context,
	auth AuthContext,
	tenantRef, callID string,
) (*ToolCallInspectionView, *ErrorEnvelope) {
	corr := s.nextID("corr-std009")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	if !auth.HasPermission(PermStudioControlRoomRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.control-room.read is required to inspect Tool Calls", corr, 403, false)
	}
	if err := validateStoreIdentifier(callID, "call_id"); err != nil || looksLikeRawSecret(callID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid call_id", corr, 400, false)
	}
	cur, err := s.store.Get(ctx, tenantID, callID)
	if err != nil {
		return nil, NewAssetNotFoundError(callID, tenantID, corr)
	}
	if cur.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
		return nil, NewAssetNotFoundError(callID, tenantID, corr)
	}
	now := s.now().UTC()
	stale := !cur.State.IsTerminal() && !cur.FreshnessExpiresAt.IsZero() && !now.Before(cur.FreshnessExpiresAt)
	note := "fresh"
	if stale {
		note = fmt.Sprintf("runtime status stale since %s; preserving last-known state %q without fabricating completion", cur.FreshnessExpiresAt.Format(time.RFC3339), cur.State)
	} else if cur.State.IsTerminal() {
		note = "terminal"
	}
	return &ToolCallInspectionView{
		Call:           cur.Clone(),
		IsStale:        stale,
		LastKnownState: cur.State,
		FreshnessNote:  note,
		InspectedAt:    now,
	}, nil
}

// ListToolCalls lists Tool Calls strictly requiring PermStudioToolCallRead (P2-1),
// filtered by caller tenant and environment visibility.
func (s *ToolCallService) ListToolCalls(
	ctx context.Context,
	auth AuthContext,
	tenantRef string,
) ([]*ToolCallRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std009")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	if !auth.HasPermission(PermStudioControlRoomRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.control-room.read is required to list Tool Calls", corr, 403, false)
	}
	all, err := s.store.List(ctx, tenantID)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to list tool calls", corr, 500, true)
	}
	out := make([]*ToolCallRecord, 0, len(all))
	for _, c := range all {
		if c.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, c.EnvironmentID) {
			continue
		}
		out = append(out, c.Clone())
	}
	return out, nil
}

// PrepareCrossProductHandoff constructs a CAP-STD-016 Class 2 cross-product handoff package
// enforcing RequireActiveTenantMutation (ADR-0008), PermStudioToolCallRead, exact refs, return-origin,
// and strict non-equivalence guarantees (P2-1).
func (s *ToolCallService) PrepareCrossProductHandoff(
	ctx context.Context,
	auth AuthContext,
	tenantRef, callID, destinationProduct string,
) (*CrossProductHandoffPackage, *ErrorEnvelope) {
	corr := s.nextID("corr-std016")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if errEnv := RequireActiveTenantMutation(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	if !auth.HasPermission(PermStudioControlRoomRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.control-room.read is required for cross-product handoff", corr, 403, false)
	}
	dest := strings.ToLower(strings.TrimSpace(destinationProduct))
	switch dest {
	case "investigate", "govern", "command", "endpoint", "settings", "shared":
	default:
		return nil, NewError(ErrorCodeInvalidInput, "unsupported destination_product for CAP-STD-016 handoff", corr, 400, false)
	}
	view, errEnv := s.InspectToolCall(ctx, auth, tenantID, callID)
	if errEnv != nil {
		return nil, errEnv
	}
	c := view.Call
	state := HandoffStateComplete
	if view.IsStale {
		state = HandoffStateStale
	} else if c.State == CallStatePermissionBlocked || c.State == CallStateRejected || c.State == CallStateRuntimeUnavailable || c.State == CallStateUnsupported {
		state = HandoffStateBlocked
	} else if c.State == CallStatePartial || !c.State.IsTerminal() {
		state = HandoffStatePartial
	}
	return &CrossProductHandoffPackage{
		PackageID:                   s.nextID("pkg-std016"),
		State:                       state,
		DestinationProduct:          dest,
		CallID:                      c.CallID,
		ToolID:                      c.ToolID,
		ToolVersion:                 c.ToolVersion,
		TenantID:                    c.TenantID,
		EnvironmentID:               c.EnvironmentID,
		CallerProduct:               c.CallerProduct,
		CallerObjectRef:             c.CallerObjectRef,
		GovernAuthorityRef:          c.GovernAuthorityRef,
		CallState:                   c.State,
		ProducedRefs:                cloneStrings(c.ProducedRefs),
		TraceRef:                    c.TraceRef,
		CorrelationID:               c.CorrelationID,
		ReturnOrigin:                c.ReturnOrigin,
		OwnershipUnchanged:          true,
		AutoQualifiedAsEvidence:     false,
		AutoQualifiedAsGovernResult: false,
		ImplicitApprovalGranted:     false,
		Open007Deferred:             true,
		Open015Deferred:             true,
		PreparedAt:                  s.now().UTC(),
	}, nil
}

// Permanently blocked REQ-PROD-006 execution triggers on ToolCallService.
func (s *ToolCallService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Studio ToolCallService prepares and reconciles calls but never executes tools (REQ-PROD-006)", s.nextID("corr-std008"), 400, false)
}
func (s *ToolCallService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Studio ToolCallService prepares and reconciles calls but never executes tools (REQ-PROD-006)", s.nextID("corr-std008"), 400, false)
}
func (s *ToolCallService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Studio ToolCallService prepares and reconciles calls but never executes tools (REQ-PROD-006)", s.nextID("corr-std008"), 400, false)
}
func (s *ToolCallService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Studio ToolCallService prepares and reconciles calls but never executes tools (REQ-PROD-006)", s.nextID("corr-std008"), 400, false)
}
func (s *ToolCallService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Studio ToolCallService prepares and reconciles calls but never executes tools (REQ-PROD-006)", s.nextID("corr-std008"), 400, false)
}

// -------------------------------------------------------------------------
// Real Production ToolCallProvenanceVerifier (CAP-STD-009 -> CAP-STD-005 AUDIT-K)
// -------------------------------------------------------------------------

// CanonicalToolCallProvenanceVerifier verifies authoritative Tool Execution Outcomes (CAP-STD-005)
// directly against the canonical CAP-STD-008/009 ToolCallStore (zero mocks/stubs in production).
// Enforces anti-oracle scope checks first (P1-1), non-stale outcome-bearing states, and strict
// canonical StartedAt/CompletedAt verification (P0-1).
type CanonicalToolCallProvenanceVerifier struct {
	store      ToolCallStore
	resultAuth ExecutionResultAuthority
	now        func() time.Time
}

// NewCanonicalToolCallProvenanceVerifier creates the real CAP-STD-008/009 -> CAP-STD-005 verifier.
func NewCanonicalToolCallProvenanceVerifier(store ToolCallStore) *CanonicalToolCallProvenanceVerifier {
	return &CanonicalToolCallProvenanceVerifier{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// WithExecutionResultAuthority attaches an authoritative runtime result verifier for STD-01 execution receipts.
func (v *CanonicalToolCallProvenanceVerifier) WithExecutionResultAuthority(auth ExecutionResultAuthority) *CanonicalToolCallProvenanceVerifier {
	v.resultAuth = auth
	return v
}

// WithClock overrides the verifier clock for deterministic freshness & timestamp testing (P0-1).
func (v *CanonicalToolCallProvenanceVerifier) WithClock(fn func() time.Time) *CanonicalToolCallProvenanceVerifier {
	if fn != nil {
		v.now = fn
	}
	return v
}

func stringSetEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ca := cloneStrings(a)
	cb := cloneStrings(b)
	sort.Strings(ca)
	sort.Strings(cb)
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
}

func strictCleanToken(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && !hasControlRune(s)
}

// VerifyToolCall strictly validates existence, tenant/env scope (BEFORE state checks to eliminate
// cross-environment existence/lifecycle oracles, P1-1), non-stale outcome-bearing state, exact
// pinned Tool/version, caller principal, runtime owner, correlation ID, canonical input_refs,
// and exact canonical StartedAt/CompletedAt timestamps (P0-1).
func (v *CanonicalToolCallProvenanceVerifier) VerifyToolCall(
	ctx context.Context,
	req ToolCallVerificationRequest,
) (ToolCallVerificationResult, error) {
	const notFoundReason = "tool call does not exist in canonical CAP-STD-008/009 store"
	if v == nil || v.store == nil {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: false,
			Reason:     "canonical CAP-STD-008/009 ToolCallStore is unavailable",
		}, nil
	}
	// Reject untrimmed, blank, or control-rune request fields upfront (P0-1 / P1-2).
	if !strictCleanToken(req.TenantID) || !strictCleanToken(req.CallID) ||
		!strictCleanToken(req.ToolID) || !strictCleanToken(req.ToolVersion) ||
		!strictCleanToken(req.CallerPrincipalID) || !strictCleanToken(req.RuntimeSource) ||
		!strictCleanToken(req.CorrelationID) ||
		(req.EnvironmentID != "" && !strictCleanToken(req.EnvironmentID)) ||
		(req.RunID != "" && !strictCleanToken(req.RunID)) ||
		(req.ReceiptID != "" && !strictCleanToken(req.ReceiptID)) ||
		(req.OutputDigest != "" && !strictCleanToken(req.OutputDigest)) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: false,
			Reason:     "invalid or untrimmed tool call verification attributes",
		}, nil
	}

	rec, err := v.store.Get(ctx, req.TenantID, req.CallID)
	if err != nil {
		if errors.Is(err, ErrToolCallNotFound) {
			return ToolCallVerificationResult{Verified: false, CallExists: false, Reason: notFoundReason}, nil
		}
		return ToolCallVerificationResult{Verified: false, CallExists: false, Reason: "tool call lookup failed"}, err
	}

	// Check TenantID and EnvironmentID FIRST so cross-environment probes receive the exact same
	// uniform CallExists=false response as non-existent calls (eliminates cross-env oracle, P1-1).
	if rec.TenantID != req.TenantID || rec.EnvironmentID != req.EnvironmentID {
		return ToolCallVerificationResult{Verified: false, CallExists: false, Reason: notFoundReason}, nil
	}

	// Reject malformed canonical records with empty required attributes (P0-1).
	if !strictCleanToken(rec.ToolID) || !strictCleanToken(rec.ToolVersion) ||
		!strictCleanToken(rec.InitiatorPrincipalID) || !strictCleanToken(rec.RuntimeSource) ||
		!strictCleanToken(rec.CorrelationID) {
		return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "canonical tool call record is incomplete"}, nil
	}

	now := time.Now().UTC()
	if v.now != nil {
		now = v.now().UTC()
	}

	// Reject stale non-terminal calls so stale runtime state can never fabricate an authoritative outcome (P0-1, CAP-STD-009 §25).
	if !rec.State.IsTerminal() && !rec.FreshnessExpiresAt.IsZero() && !now.Before(rec.FreshnessExpiresAt) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call runtime status is stale and cannot authorize technical outcome",
		}, nil
	}

	// Require an outcome-bearing or pre-runtime refusal state (never prepared/ready/queued/accepted/running/cancelled)
	// and verify reported ExecutionState matches canonical lifecycle state (P0-1 / P1-1 / STD-08).
	// P1-1: Treat as pre-runtime refusal ONLY when the call never executed/completed post-handoff (StartedAt==0 && CompletedAt==0).
	isPreRuntimeRefusal := false
	isPostHandoffRefusal := false
	switch rec.State {
	case CallStateCompleted:
		if req.ExecutionState != "" && req.ExecutionState != ToolExecStateComplete && req.ExecutionState != ToolExecStateWarning {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical completed tool call"}, nil
		}
	case CallStatePartial:
		if req.ExecutionState != "" && req.ExecutionState != ToolExecStatePartial && req.ExecutionState != ToolExecStateWarning {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical partial tool call"}, nil
		}
	case CallStateFailed:
		if req.ExecutionState != "" && req.ExecutionState != ToolExecStateFailed {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical failed tool call"}, nil
		}
	case CallStateTimeout:
		if req.ExecutionState != "" && req.ExecutionState != ToolExecStateTimeout {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical timeout tool call"}, nil
		}
	case CallStatePermissionBlocked:
		if req.ExecutionState != ToolExecStatePermissionBlocked {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical permission-blocked tool call"}, nil
		}
		if !rec.StartedAt.IsZero() || !rec.CompletedAt.IsZero() {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "permission-blocked tool call cannot carry execution timestamps (STD-08)"}, nil
		}
		isPreRuntimeRefusal = true
	case CallStateRuntimeUnavailable:
		if req.ExecutionState != ToolExecStateRuntimeUnavailable {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical runtime-unavailable tool call"}, nil
		}
		if rec.StartedAt.IsZero() && rec.CompletedAt.IsZero() {
			isPreRuntimeRefusal = true
		} else {
			isPostHandoffRefusal = true
		}
	case CallStateUnsupported:
		if req.ExecutionState != ToolExecStateUnsupported {
			return ToolCallVerificationResult{Verified: false, CallExists: true, Reason: "reported execution state conflicts with canonical unsupported tool call"}, nil
		}
		if rec.StartedAt.IsZero() && rec.CompletedAt.IsZero() {
			isPreRuntimeRefusal = true
		} else {
			isPostHandoffRefusal = true
		}
	default:
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     fmt.Sprintf("tool call state %q is not an outcome-bearing execution state", rec.State),
		}, nil
	}

	if rec.ToolID != req.ToolID ||
		rec.ToolVersion != req.ToolVersion ||
		rec.InitiatorPrincipalID != req.CallerPrincipalID ||
		rec.RuntimeSource != req.RuntimeSource ||
		rec.CorrelationID != req.CorrelationID {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call provenance attributes do not match canonical CAP-STD-008/009 record",
		}, nil
	}
	// P1-2: Reject ANY caller-supplied RunID that does not exactly equal rec.RunID (including forged RunID when rec.RunID == "").
	if req.RunID != "" && strings.TrimSpace(req.RunID) != rec.RunID {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call run_id does not match canonical CAP-STD-008/009 record (STD-01)",
		}, nil
	}
	if !stringSetEqual(rec.InputRefs, req.InputRefs) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call input_refs do not match canonical CAP-STD-008/009 record",
		}, nil
	}

	// Strict timestamp verification against canonical call lifecycle timestamps & clock (P0-1 / P1-1 / STD-08).
	var verifiedObservedAt time.Time
	if isPreRuntimeRefusal {
		if !req.StartedAt.IsZero() || !req.CompletedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at and completed_at must be zero for pre-runtime blocked/unavailable/unsupported tool call (STD-08)",
			}, nil
		}
		// P1-1: Pre-runtime refusals NEVER executed and therefore CANNOT carry fabricated structured_data, produced_refs, or receipt_id.
		if req.HasStructuredData || len(req.ProducedRefs) > 0 || req.ReceiptID != "" {
			return ToolCallVerificationResult{
				Verified:       false,
				CallExists:     true,
				ResultAttested: false,
				Reason:         "pre-runtime refusal cannot carry executed structured_data, produced_refs, or receipt_id (STD-01/STD-08)",
			}, nil
		}
		if req.ObservedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "observed_at is required for pre-runtime refusal tool call verification (STD-08)",
			}, nil
		}
		reqObs := req.ObservedAt.UTC()
		if reqObs.After(now.Add(1*time.Minute)) || (!rec.CreatedAt.IsZero() && reqObs.Before(rec.CreatedAt.UTC())) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "observed_at is outside valid canonical pre-runtime refusal bounds (STD-08)",
			}, nil
		}
		verifiedObservedAt = reqObs
		// P1-1: Never fabricate ResultAttested=true or echo req.OutputDigest when no ExecutionReceipt exists!
		return ToolCallVerificationResult{
			Verified:          true,
			CallExists:        true,
			PreRuntimeRefusal: true,
			ResultAttested:    false,
			CallID:            rec.CallID,
			RunID:             rec.RunID,
			ToolID:            rec.ToolID,
			ToolVersion:       rec.ToolVersion,
			TenantID:          rec.TenantID,
			EnvironmentID:     rec.EnvironmentID,
			CallerPrincipalID: rec.InitiatorPrincipalID,
			RuntimeSource:     rec.RuntimeSource,
			CorrelationID:     rec.CorrelationID,
			InputRefs:         cloneStrings(rec.InputRefs),
			TraceRef:          rec.TraceRef,
			ObservedAt:        verifiedObservedAt,
			ExpiresAt:         rec.FreshnessExpiresAt,
			ProjectionVersion: rec.Version,
		}, nil
	}

	var reqStart time.Time
	if isPostHandoffRefusal && rec.StartedAt.IsZero() {
		if !req.StartedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at must be zero for post-handoff queued refusal with zero canonical started_at",
			}, nil
		}
	} else {
		if req.StartedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at is required for canonical tool call verification",
			}, nil
		}
		reqStart = req.StartedAt.UTC()
		if reqStart.After(now.Add(1 * time.Minute)) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at cannot be in the future",
			}, nil
		}
		if !rec.CreatedAt.IsZero() && reqStart.Before(rec.CreatedAt.UTC()) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at cannot predate canonical tool call creation",
			}, nil
		}
		if !rec.StartedAt.IsZero() && !reqStart.Equal(rec.StartedAt.UTC()) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "started_at does not match canonical tool call started_at",
			}, nil
		}
	}
	if rec.State.IsTerminal() {
		if rec.CompletedAt.IsZero() || req.CompletedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at is required for terminal canonical tool call verification",
			}, nil
		}
		reqComp := req.CompletedAt.UTC()
		if !reqStart.IsZero() && reqComp.Before(reqStart) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at cannot predate started_at",
			}, nil
		}
		if !rec.CreatedAt.IsZero() && reqComp.Before(rec.CreatedAt.UTC()) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at cannot predate canonical tool call creation",
			}, nil
		}
		if reqComp.After(now.Add(1 * time.Minute)) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at cannot be in the future",
			}, nil
		}
		if !reqComp.Equal(rec.CompletedAt.UTC()) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at does not match canonical tool call completed_at",
			}, nil
		}
		verifiedObservedAt = reqComp
	} else {
		// STD-08: Non-terminal partial state requires zero CompletedAt and valid ObservedAt matching LastRuntimeEventAt.
		if !req.CompletedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "completed_at must be zero for non-terminal partial tool call (STD-08)",
			}, nil
		}
		if req.ObservedAt.IsZero() {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "observed_at is required for non-terminal partial tool call verification (STD-08)",
			}, nil
		}
		reqObs := req.ObservedAt.UTC()
		if reqObs.Before(reqStart) || reqObs.After(now.Add(1*time.Minute)) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "observed_at for partial tool call must be >= started_at and not in the future (STD-08)",
			}, nil
		}
		if !rec.LastRuntimeEventAt.IsZero() && !reqObs.Equal(rec.LastRuntimeEventAt.UTC()) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: true,
				Reason:     "observed_at does not match canonical partial tool call last_runtime_event_at (STD-08)",
			}, nil
		}
		verifiedObservedAt = reqObs
	}

	// STD-01 / P1-2: Require authority-issued immutable ExecutionReceipt matching exact output_digest,
	// produced_refs, run_id, receipt_id, timestamps, and call bindings.
	if rec.ExecutionReceipt == nil {
		return ToolCallVerificationResult{
			Verified:       false,
			CallExists:     true,
			ResultAttested: false,
			Reason:         "no authority-issued execution receipt exists for tool call result; outcome remains unverified (STD-01)",
		}, nil
	}
	rc := rec.ExecutionReceipt
	if rc.CallID != rec.CallID || rc.ToolID != rec.ToolID || rc.ToolVersion != rec.ToolVersion ||
		rc.TenantID != rec.TenantID || rc.EnvironmentID != rec.EnvironmentID || rc.RuntimeSource != rec.RuntimeSource ||
		rc.State != rec.State || rc.RunID != rec.RunID ||
		!rc.StartedAt.Equal(rec.StartedAt) || !rc.CompletedAt.Equal(rec.CompletedAt) ||
		rc.ObservedAt.IsZero() || !rc.ObservedAt.UTC().Equal(verifiedObservedAt) ||
		!outputDigestPattern.MatchString(rc.OutputDigest) {
		return ToolCallVerificationResult{
			Verified:       false,
			CallExists:     true,
			ResultAttested: false,
			Reason:         "recorded execution receipt does not match canonical tool call state, timestamps, or bindings (STD-01)",
		}, nil
	}
	if req.ReceiptID != "" && strings.TrimSpace(req.ReceiptID) != rc.ReceiptID {
		return ToolCallVerificationResult{
			Verified:       false,
			CallExists:     true,
			ResultAttested: false,
			Reason:         "submitted receipt_id does not match authority execution receipt (STD-01)",
		}, nil
	}
	if strings.TrimSpace(req.OutputDigest) == "" || strings.TrimSpace(req.OutputDigest) != rc.OutputDigest {
		return ToolCallVerificationResult{
			Verified:             false,
			CallExists:           true,
			ResultAttested:       false,
			AttestedOutputDigest: rc.OutputDigest,
			Reason:               "submitted output_digest does not match authority-issued execution receipt digest (STD-01)",
		}, nil
	}
	if !stringSetEqual(rc.InputRefs, req.InputRefs) {
		return ToolCallVerificationResult{
			Verified:       false,
			CallExists:     true,
			ResultAttested: false,
			Reason:         "submitted input_refs do not match authority execution receipt (STD-01)",
		}, nil
	}
	if !stringSetEqual(rc.ProducedRefs, rec.ProducedRefs) || !stringSetEqual(rc.ProducedRefs, req.ProducedRefs) {
		return ToolCallVerificationResult{
			Verified:             false,
			CallExists:           true,
			ResultAttested:       false,
			AttestedProducedRefs: cloneStrings(rc.ProducedRefs),
			Reason:               "submitted produced_refs do not match authority execution receipt (STD-01)",
		}, nil
	}
	if v.resultAuth != nil && !isNilLiteral(v.resultAuth) {
		ok, rReason, rErr := v.resultAuth.VerifyExecutionReceipt(ctx, *rc)
		if rErr != nil || !ok {
			reason := "execution result authority rejected execution receipt (STD-01)"
			if scrubbed := scrubAuditText(rReason); scrubbed != "" {
				reason = scrubbed
			}
			return ToolCallVerificationResult{
				Verified:       false,
				CallExists:     true,
				ResultAttested: false,
				Reason:         reason,
			}, nil
		}
	}

	return ToolCallVerificationResult{
		Verified:             true,
		CallExists:           true,
		ResultAttested:       true,
		AttestedOutputDigest: rc.OutputDigest,
		AttestedProducedRefs: cloneStrings(rc.ProducedRefs),
		ReceiptID:            rc.ReceiptID,
		RunID:                rec.RunID,
		CallID:               rec.CallID,
		ToolID:               rec.ToolID,
		ToolVersion:          rec.ToolVersion,
		TenantID:             rec.TenantID,
		EnvironmentID:        rec.EnvironmentID,
		CallerPrincipalID:    rec.InitiatorPrincipalID,
		RuntimeSource:        rec.RuntimeSource,
		CorrelationID:        rec.CorrelationID,
		InputRefs:            cloneStrings(rec.InputRefs),
		TraceRef:             rec.TraceRef,
		ObservedAt:           verifiedObservedAt,
		ExpiresAt:            rec.FreshnessExpiresAt,
		ProjectionVersion:    rec.Version,
	}, nil
}
