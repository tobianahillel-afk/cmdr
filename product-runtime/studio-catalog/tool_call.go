package studiocatalog

import (
	"context"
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

// ToolCallRecord is the canonical CAP-STD-008/009 functional Tool Call projection.
// Invariant: Tool Call != Automation Run != Response Run != Job; never stores raw secret values.
type ToolCallRecord struct {
	CallID                  string                 `json:"call_id"`
	ToolID                  string                 `json:"tool_id"`
	ToolVersion             string                 `json:"tool_version"`
	TenantID                string                 `json:"tenant_id"`
	EnvironmentID           string                 `json:"environment_id,omitempty"`
	InitiatorPrincipalID    string                 `json:"initiator_principal_id"`
	CallerProduct           string                 `json:"caller_product"`
	CallerObjectRef         string                 `json:"caller_object_ref"`
	Reason                  string                 `json:"reason"`
	Targets                 []string               `json:"targets,omitempty"`
	InputRefs               []string               `json:"input_refs,omitempty"`
	SecretRefIDs            []string               `json:"secret_ref_ids,omitempty"` // Opaque ref IDs only; raw values never stored
	MaskedSecretDisplay     string                 `json:"masked_secret_display,omitempty"`
	RuntimeSource           string                 `json:"runtime_source"`
	RuntimeProviderRefs     []string               `json:"runtime_provider_refs,omitempty"`
	GovernAuthorityRef      string                 `json:"govern_authority_ref,omitempty"`
	EligibilityAssessmentID string                 `json:"eligibility_assessment_id,omitempty"`
	RequestState            ToolCallRequestState   `json:"request_state"`
	State                   ToolCallLifecycleState `json:"state"`
	ProgressPercent         int                    `json:"progress_percent"`
	Warnings                []string               `json:"warnings,omitempty"`
	Errors                  []string               `json:"errors,omitempty"`
	ProducedRefs            []string               `json:"produced_refs,omitempty"`
	TraceRef                string                 `json:"trace_ref"`
	CorrelationID           string                 `json:"correlation_id"`
	ReturnOrigin            string                 `json:"return_origin"`
	CancelRequested         bool                   `json:"cancel_requested,omitempty"`
	CancelRequestedBy       string                 `json:"cancel_requested_by,omitempty"`
	CancelRequestedAt       time.Time              `json:"cancel_requested_at,omitempty"`
	CreatedAt               time.Time              `json:"created_at"`
	UpdatedAt               time.Time              `json:"updated_at"`
	StartedAt               time.Time              `json:"started_at,omitempty"`
	CompletedAt             time.Time              `json:"completed_at,omitempty"`
	LastRuntimeEventAt      time.Time              `json:"last_runtime_event_at,omitempty"`
	FreshnessExpiresAt      time.Time              `json:"freshness_expires_at,omitempty"`
	Version                 uint64                 `json:"version"`
	ProcessedEventIDs       []string               `json:"processed_event_ids,omitempty"`
	StatusHistory           []ToolCallStatusEvent  `json:"status_history"`
	ProvenanceChain         []string               `json:"provenance_chain"`
	IsAutomationRun         bool                   `json:"is_automation_run"`          // Always false (OPEN-015)
	IsResponseRun           bool                   `json:"is_response_run"`            // Always false (OPEN-015)
	IsGenericJob            bool                   `json:"is_generic_job"`             // Always false (CAP-STD-009 §1)
	Open015BridgeDeferred   bool                   `json:"open_015_bridge_deferred"`   // Always true
	AutoCreatedGovernResult bool                   `json:"auto_created_govern_result"` // Always false
	AutoCreatedEvidence     bool                   `json:"auto_created_evidence"`      // Always false
	AutoCreatedFinding      bool                   `json:"auto_created_finding"`       // Always false
	AutoCreatedIncident     bool                   `json:"auto_created_incident"`      // Always false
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
	cp.RuntimeProviderRefs = cloneStrings(r.RuntimeProviderRefs)
	cp.Warnings = cloneStrings(r.Warnings)
	cp.Errors = cloneStrings(r.Errors)
	cp.ProducedRefs = cloneStrings(r.ProducedRefs)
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

// ReconcileRuntimeStatusRequest ingests a runtime owner's status update into CAP-STD-009.
type ReconcileRuntimeStatusRequest struct {
	TenantRef       string                 `json:"tenant_ref"`
	EnvironmentID   string                 `json:"environment_id,omitempty"`
	CallID          string                 `json:"call_id"`
	EventID         string                 `json:"event_id"`
	RuntimeSource   string                 `json:"runtime_source"`
	TargetState     ToolCallLifecycleState `json:"target_state"`
	ProgressPercent int                    `json:"progress_percent,omitempty"`
	Message         string                 `json:"message,omitempty"`
	Warnings        []string               `json:"warnings,omitempty"`
	Errors          []string               `json:"errors,omitempty"`
	ProducedRefs    []string               `json:"produced_refs,omitempty"`
	EventTime       time.Time              `json:"event_time"`
	FreshnessTTL    time.Duration          `json:"freshness_ttl,omitempty"`
	CorrelationID   string                 `json:"correlation_id,omitempty"`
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

// NewFileToolCallStore opens or initializes a durable FileToolCallStore at path.
func NewFileToolCallStore(path string) (*FileToolCallStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	s := &FileToolCallStore{
		path:             filepath.Clean(path),
		maxSnapshotBytes: maxStudioSnapshotBytes,
		calls:            make(map[toolCallKey]*ToolCallRecord),
	}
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

func (s *FileToolCallStore) loadLocked() error {
	data, exists, err := readBoundedStudioSnapshot(s.path, s.snapshotLimit())
	if err != nil || !exists {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty tool-call snapshot", ErrStudioCorruptSnapshot)
	}
	var snap toolCallFileSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrStudioCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrStudioCorruptSnapshot, snap.SchemaVersion)
	}
	loaded := make(map[toolCallKey]*ToolCallRecord, len(snap.Calls))
	for _, c := range snap.Calls {
		if c == nil || validateStoreIdentifier(c.TenantID, "tenant_id") != nil || validateStoreIdentifier(c.CallID, "call_id") != nil || !c.State.IsValid() {
			return fmt.Errorf("%w: invalid tool-call entry in snapshot", ErrStudioCorruptSnapshot)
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
	if call == nil || validateStoreIdentifier(call.TenantID, "tenant_id") != nil || validateStoreIdentifier(call.CallID, "call_id") != nil {
		return ErrInvalidIdentifier
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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

const defaultToolCallFreshnessTTL = 5 * time.Minute

// ToolCallService orchestrates CAP-STD-008 Tool Call preparation, CAP-STD-009 lifecycle/provenance
// reconciliation, and CAP-STD-016 cross-product handoffs without executing commands (REQ-PROD-006).
type ToolCallService struct {
	store       ToolCallStore
	tools       ToolStore
	inputs      ToolInputService
	eligibility *EligibilityService
	now         func() time.Time
	seq         uint64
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

func (s *ToolCallService) nextID(prefix string) string {
	n := atomic.AddUint64(&s.seq, 1)
	return fmt.Sprintf("%s-%d", prefix, n)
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

// PrepareToolCall implements CAP-STD-008 attributed, version-pinned, scope-bound Tool Call preparation.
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
	for _, b := range req.Bindings {
		if err := validateStoreIdentifier(b.ParameterName, "parameter_name"); err != nil || looksLikeRawSecret(b.ParameterName) {
			return nil, NewError(ErrorCodeInvalidInput, "invalid binding parameter_name", corr, 400, false)
		}
		if b.SecretRef != nil {
			if err := validateStoreIdentifier(b.SecretRef.RefID, "secret_ref_id"); err != nil || looksLikeRawSecret(b.SecretRef.RefID) {
				return nil, NewError(ErrorCodeInvalidInput, "invalid secret reference id", corr, 400, false)
			}
			if looksLikeRawSecret(b.SecretRef.MaskedValue) || hasControlRune(b.SecretRef.MaskedValue) {
				return nil, NewError(ErrorCodeInvalidInput, "invalid secret reference masked_value", corr, 400, false)
			}
		}
	}

	resolvedEnv, envErr := resolveMutationEnvironment(auth, req.EnvironmentID, corr)
	if envErr != nil {
		return nil, envErr
	}

	// Step 1: Validate CAP-STD-007 eligibility (permissions, governance, dependency compatibility, runtime freshness).
	if s.eligibility == nil {
		return nil, NewError(ErrorCodeUnavailableRuntime, "CAP-STD-007 EligibilityService is unavailable", corr, 503, true)
	}
	elig, eligErr := s.eligibility.EvaluateEligibility(ctx, auth, EvaluateEligibilityRequest{
		TenantRef:                 req.TenantRef,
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

	// Step 2: Validate inputs via real CAP-STD-004 ToolInputService (retaining ONLY opaque Secret Reference IDs).
	inputRefs := make([]string, 0, len(req.Bindings))
	secretRefIDs := make([]string, 0)
	if s.inputs != nil {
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
			rec.RequestState = CallReqStateValidationPending
			rec.State = CallStateValidationPending
			if valResp.State == ValidationStateRestrictedInput || valResp.State == ValidationStateCrossScopeBlocked {
				rec.RequestState = CallReqStatePermissionBlocked
				rec.State = CallStatePermissionBlocked
			}
			for _, iss := range valResp.Issues {
				msg := iss.Code + ":" + iss.ParameterName
				rec.Errors = append(rec.Errors, msg)
			}
			rec.StatusHistory = []ToolCallStatusEvent{{
				EventID: s.nextID("ev-call"), ToState: rec.State, ActorOrSource: "studio-input-validation",
				Message: "CAP-STD-004 input validation failed", EventTime: now, RecordedAt: now,
			}}
			rec.ProvenanceChain = []string{fmt.Sprintf("v1:prepare:%s:%s:%s", rec.State, rec.InitiatorPrincipalID, corr)}
			if err := s.store.Create(ctx, rec); err != nil {
				return nil, NewError(ErrorCodeInternalError, "failed to persist tool call", corr, 500, false)
			}
			return rec.Clone(), nil
		}
		for _, vb := range valResp.ValidatedBindings {
			if vb.FunctionalType == FunctionalTypeSecretRef {
				if vb.RefID != "" {
					secretRefIDs = append(secretRefIDs, vb.RefID)
					inputRefs = append(inputRefs, "secret-ref:"+vb.ParameterName+"="+vb.RefID)
				}
			} else {
				inputRefs = append(inputRefs, "param:"+vb.ParameterName)
			}
		}
	} else {
		for _, b := range req.Bindings {
			if err := validateStoreIdentifier(b.ParameterName, "parameter_name"); err != nil || looksLikeRawSecret(b.ParameterName) {
				return nil, NewError(ErrorCodeInvalidInput, "invalid binding parameter_name", corr, 400, false)
			}
			if b.SourceType == BindingSourceSecretRef && b.SecretRef != nil {
				if err := validateStoreIdentifier(b.SecretRef.RefID, "secret_ref_id"); err != nil || looksLikeRawSecret(b.SecretRef.RefID) {
					return nil, NewError(ErrorCodeInvalidInput, "invalid secret reference id", corr, 400, false)
				}
				secretRefIDs = append(secretRefIDs, strings.TrimSpace(b.SecretRef.RefID))
				inputRefs = append(inputRefs, "secret-ref:"+strings.TrimSpace(b.ParameterName)+"="+strings.TrimSpace(b.SecretRef.RefID))
			} else {
				inputRefs = append(inputRefs, "param:"+strings.TrimSpace(b.ParameterName))
			}
		}
	}
	sort.Strings(inputRefs)
	sort.Strings(secretRefIDs)
	rec.InputRefs = inputRefs
	rec.SecretRefIDs = secretRefIDs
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

// MarkCallSubmitted records handoff of a ready Tool Call to its external runtime owner (ready -> queued).
// Studio never executes commands itself (REQ-PROD-006); this strictly transitions the lifecycle projection.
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
	if !auth.HasPermission(PermStudioToolInvoke) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.tool.invoke is required to submit a prepared Tool Call", corr, 403, false)
	}
	if err := validateStoreIdentifier(callID, "call_id"); err != nil || looksLikeRawSecret(callID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid call_id", corr, 400, false)
	}
	if envID != "" && (hasControlRune(envID) || isWildcardScopeSelector(envID) || !EnvironmentVisibleToCaller(auth, envID)) {
		return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
	}
	cur, err := s.store.Get(ctx, tenantRef, callID)
	if err != nil {
		return nil, NewAssetNotFoundError(callID, tenantRef, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(callID, tenantRef, corr)
		}
		if envID != "" && strings.TrimSpace(envID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on tool call submission", corr, 403, false)
		}
	}
	if cur.State != CallStateReady {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("only ready tool calls may be submitted, current state is %q", cur.State), corr, 400, false)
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

func validToolCallRuntimeTransition(from, to ToolCallLifecycleState) bool {
	if from.IsTerminal() {
		return false
	}
	switch from {
	case CallStateReady:
		return to == CallStateQueued || to == CallStateRejected || to == CallStateCancelled || to == CallStateRuntimeUnavailable || to == CallStateUnsupported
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
// with monotonic event-time checking, idempotent duplicate absorption, and append-only provenance.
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
	if !auth.HasPermission(PermStudioToolCallReconcile) && !auth.HasPermission(PermStudioRuntimeHealthReport) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.tool-call.reconcile is required to reconcile runtime status", corr, 403, false)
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

	cur, err := s.store.Get(ctx, req.TenantRef, req.CallID)
	if err != nil {
		return nil, NewAssetNotFoundError(req.CallID, req.TenantRef, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.CallID, req.TenantRef, corr)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on runtime reconciliation", corr, 403, false)
		}
	}
	if req.RuntimeSource != cur.RuntimeSource {
		return nil, NewError(ErrorCodePermissionDenied, "runtime_source does not match canonical call runtime owner", corr, 403, false)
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
	if !validToolCallRuntimeTransition(cur.State, req.TargetState) {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("invalid CAP-STD-009 transition %s -> %s", cur.State, req.TargetState), corr, 400, false)
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.State = req.TargetState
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
	if next.StartedAt.IsZero() && (req.TargetState == CallStateRunning || req.TargetState == CallStatePartial || req.TargetState == CallStateCompleted) {
		next.StartedAt = evTime
	}
	if req.TargetState.IsTerminal() {
		next.CompletedAt = evTime
	}
	next.LastRuntimeEventAt = evTime
	ttl := req.FreshnessTTL
	if ttl <= 0 {
		ttl = defaultToolCallFreshnessTTL
	}
	next.FreshnessExpiresAt = evTime.Add(ttl)
	next.UpdatedAt = now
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
// Pre-dispatch local calls transition to cancelled immediately; in-flight runtime calls record
// cancel_requested=true without fabricating terminal cancellation until runtime confirms.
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
	if !auth.HasPermission(PermStudioToolCallCancel) && !auth.HasPermission(PermStudioArtifactManage) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.tool-call.cancel is required to cancel a Tool Call", corr, 403, false)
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
	cur, err := s.store.Get(ctx, req.TenantRef, req.CallID)
	if err != nil {
		return nil, NewAssetNotFoundError(req.CallID, req.TenantRef, corr)
	}
	if cur.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.CallID, req.TenantRef, corr)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != cur.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "environment mismatch on cancel request", corr, 403, false)
		}
	}
	if cur.State.IsTerminal() {
		return nil, NewError(ErrorCodeInvalidInput, fmt.Sprintf("cannot cancel terminal tool call in state %q", cur.State), corr, 400, false)
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.CancelRequested = true
	next.CancelRequestedBy = sanitizeAuditActor(auth.PrincipalID)
	next.CancelRequestedAt = now
	next.UpdatedAt = now
	// Pre-dispatch local calls can be cancelled immediately; dispatched runtime calls wait for runtime confirmation.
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

// InspectToolCall returns a scope-isolated CAP-STD-009 projection with explicit staleness detection
// (never fabricating completion when runtime status is stale, CAP-STD-009 §25).
func (s *ToolCallService) InspectToolCall(
	ctx context.Context,
	auth AuthContext,
	tenantRef, callID string,
) (*ToolCallInspectionView, *ErrorEnvelope) {
	corr := s.nextID("corr-std009")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) && !auth.HasPermission(PermStudioToolCallRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.tool-call.read or perm.studio.library.read is required", corr, 403, false)
	}
	cur, err := s.store.Get(ctx, tenantRef, callID)
	if err != nil {
		return nil, NewAssetNotFoundError(callID, tenantRef, corr)
	}
	if cur.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, cur.EnvironmentID) {
		return nil, NewAssetNotFoundError(callID, tenantRef, corr)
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

// ListToolCalls lists Tool Calls filtered strictly by caller tenant and environment visibility.
func (s *ToolCallService) ListToolCalls(
	ctx context.Context,
	auth AuthContext,
	tenantRef string,
) ([]*ToolCallRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std009")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) && !auth.HasPermission(PermStudioToolCallRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.tool-call.read or perm.studio.library.read is required", corr, 403, false)
	}
	all, err := s.store.List(ctx, tenantRef)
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

// PrepareCrossProductHandoff constructs a CAP-STD-016 cross-product handoff package
// preserving ownership, exact refs, return-origin, trace, and strict non-equivalence guarantees.
func (s *ToolCallService) PrepareCrossProductHandoff(
	ctx context.Context,
	auth AuthContext,
	tenantRef, callID, destinationProduct string,
) (*CrossProductHandoffPackage, *ErrorEnvelope) {
	corr := s.nextID("corr-std016")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	if !auth.HasPermission(PermStudioLibraryRead) && !auth.HasPermission(PermStudioToolCallRead) {
		return nil, NewError(ErrorCodePermissionDenied, "read permission is required for cross-product handoff", corr, 403, false)
	}
	dest := strings.ToLower(strings.TrimSpace(destinationProduct))
	switch dest {
	case "investigate", "govern", "command", "endpoint", "settings", "shared":
	default:
		return nil, NewError(ErrorCodeInvalidInput, "unsupported destination_product for CAP-STD-016 handoff", corr, 400, false)
	}
	view, errEnv := s.InspectToolCall(ctx, auth, tenantRef, callID)
	if errEnv != nil {
		return nil, errEnv
	}
	c := view.Call
	state := HandoffStateComplete
	if view.IsStale {
		state = HandoffStateStale
	} else if c.State == CallStatePermissionBlocked || c.State == CallStateRejected || c.State == CallStateRuntimeUnavailable {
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
type CanonicalToolCallProvenanceVerifier struct {
	store ToolCallStore
}

// NewCanonicalToolCallProvenanceVerifier creates the real CAP-STD-008/009 -> CAP-STD-005 verifier.
func NewCanonicalToolCallProvenanceVerifier(store ToolCallStore) *CanonicalToolCallProvenanceVerifier {
	return &CanonicalToolCallProvenanceVerifier{store: store}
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

// VerifyToolCall strictly validates existence, tenant/env scope, exact pinned Tool/version,
// caller principal, runtime owner, correlation ID, canonical input_refs, and runtime execution state.
func (v *CanonicalToolCallProvenanceVerifier) VerifyToolCall(
	ctx context.Context,
	req ToolCallVerificationRequest,
) (ToolCallVerificationResult, error) {
	if v == nil || v.store == nil {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: false,
			Reason:     "canonical CAP-STD-008/009 ToolCallStore is unavailable",
		}, nil
	}
	rec, err := v.store.Get(ctx, strings.TrimSpace(req.TenantID), strings.TrimSpace(req.CallID))
	if err != nil {
		if errors.Is(err, ErrToolCallNotFound) {
			return ToolCallVerificationResult{
				Verified:   false,
				CallExists: false,
				Reason:     "tool call does not exist in canonical CAP-STD-008/009 store",
			}, nil
		}
		return ToolCallVerificationResult{Verified: false, CallExists: false, Reason: "tool call lookup failed"}, err
	}
	// Require the Tool Call to have genuinely entered runtime execution (not merely prepared/rejected/blocked).
	switch rec.State {
	case CallStateRunning, CallStatePartial, CallStateCompleted, CallStateFailed, CallStateTimeout:
	default:
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     fmt.Sprintf("tool call state %q has not executed in runtime", rec.State),
		}, nil
	}
	if rec.TenantID != strings.TrimSpace(req.TenantID) ||
		rec.EnvironmentID != strings.TrimSpace(req.EnvironmentID) ||
		rec.ToolID != strings.TrimSpace(req.ToolID) ||
		rec.ToolVersion != strings.TrimSpace(req.ToolVersion) ||
		rec.InitiatorPrincipalID != strings.TrimSpace(req.CallerPrincipalID) ||
		rec.RuntimeSource != strings.TrimSpace(req.RuntimeSource) ||
		rec.CorrelationID != strings.TrimSpace(req.CorrelationID) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call provenance attributes do not match canonical CAP-STD-008/009 record",
		}, nil
	}
	if !stringSetEqual(rec.InputRefs, req.InputRefs) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call input_refs do not match canonical CAP-STD-008/009 record",
		}, nil
	}
	if !req.StartedAt.IsZero() && !rec.CreatedAt.IsZero() && req.StartedAt.Before(rec.CreatedAt.Add(-1*time.Minute)) {
		return ToolCallVerificationResult{
			Verified:   false,
			CallExists: true,
			Reason:     "tool call started_at predates canonical call creation",
		}, nil
	}
	return ToolCallVerificationResult{
		Verified:          true,
		CallExists:        true,
		CallID:            rec.CallID,
		ToolID:            rec.ToolID,
		ToolVersion:       rec.ToolVersion,
		TenantID:          rec.TenantID,
		EnvironmentID:     rec.EnvironmentID,
		CallerPrincipalID: rec.InitiatorPrincipalID,
		RuntimeSource:     rec.RuntimeSource,
		CorrelationID:     rec.CorrelationID,
		InputRefs:         cloneStrings(rec.InputRefs),
		TraceRef:          rec.TraceRef,
	}, nil
}
