package platformsettings

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// SecretReferenceStore defines atomic, concurrency-safe persistence for CAP-SET-009
// Secret References, durable External Operation Handoffs (SET-02), and immutable audit trails (SET-03).
type SecretReferenceStore interface {
	Create(ctx context.Context, ref *SecretReference) error
	CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error
	Get(ctx context.Context, tenantID, refID string) (*SecretReference, error)
	List(ctx context.Context, tenantID string) ([]*SecretReference, error)
	CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error
	CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error
	AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error
	ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error)
	SaveHandoffWithAudit(ctx context.Context, handoff *ExternalOperationHandoff, event AdministrativeAuditEvent) error
	GetHandoff(ctx context.Context, tenantID, handoffID string) (*ExternalOperationHandoff, error)
	GetHandoffByIdempotencyKey(ctx context.Context, tenantID, idempotencyKey string) (*ExternalOperationHandoff, error)
	ListHandoffs(ctx context.Context, tenantID, refID string) ([]*ExternalOperationHandoff, error)
	RecordHandoffOutcomeWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, handoff *ExternalOperationHandoff, event AdministrativeAuditEvent) error
}

type tenantRefKey struct {
	tenantID string
	refID    string
}

type tenantHandoffKey struct {
	tenantID  string
	handoffID string
}

func validateObservedOutcomeForStore(o *ObservedExternalOutcome) error {
	if o == nil {
		return nil
	}
	if !validIdentifier(o.OutcomeID) || !validIdentifier(o.HandoffID) ||
		!validIdentifier(o.RefID) || !validIdentifier(o.TenantID) ||
		!validIdentifier(o.TechnicalOwner) || !validIdentifier(o.RecordedBy) {
		return fmt.Errorf("%w: invalid observed outcome identifiers", ErrCorruptSnapshot)
	}
	if o.EnvironmentID != "" && !validIdentifier(o.EnvironmentID) {
		return fmt.Errorf("%w: invalid observed outcome environment_id", ErrCorruptSnapshot)
	}
	if o.Operation != "rotate-underlying-secret" && o.Operation != "revoke-underlying-credential" {
		return fmt.Errorf("%w: invalid observed outcome operation", ErrCorruptSnapshot)
	}
	if o.Result != "success" && o.Result != "error" {
		return fmt.Errorf("%w: invalid observed outcome result", ErrCorruptSnapshot)
	}
	if strings.TrimSpace(o.Summary) == "" || !validSafeText(o.Summary) {
		return fmt.Errorf("%w: invalid observed outcome summary", ErrCorruptSnapshot)
	}
	if o.EvidenceRef != "" && !validSafeText(o.EvidenceRef) {
		return fmt.Errorf("%w: invalid observed outcome evidence_ref", ErrCorruptSnapshot)
	}
	if o.IdempotencyKey != "" && !validIdentifier(o.IdempotencyKey) {
		return fmt.Errorf("%w: invalid observed outcome idempotency_key", ErrCorruptSnapshot)
	}
	if o.ObservedAt.IsZero() {
		return fmt.Errorf("%w: observed outcome missing observed_at", ErrCorruptSnapshot)
	}
	return nil
}

func validateSecretRefForStore(ref *SecretReference) error {
	if ref == nil {
		return fmt.Errorf("%w: nil secret reference", ErrInvalidIdentifier)
	}
	if !validIdentifier(ref.TenantID) || !validIdentifier(ref.RefID) {
		return fmt.Errorf("%w: invalid secret reference tenant_id or ref_id", ErrInvalidIdentifier)
	}
	if ref.EnvironmentID != "" && !validIdentifier(ref.EnvironmentID) {
		return fmt.Errorf("%w: invalid secret reference environment_id", ErrInvalidIdentifier)
	}
	if ref.Owner != "" && ref.Owner != CanonicalOwnerSettings {
		return fmt.Errorf("%w: unexpected secret reference owner %q", ErrCorruptSnapshot, ref.Owner)
	}
	if ref.Version == 0 {
		return fmt.Errorf("%w: secret reference version must be >= 1", ErrCorruptSnapshot)
	}
	if !ref.State.IsValid() {
		return fmt.Errorf("%w: invalid secret reference state %q", ErrInvalidState, ref.State)
	}
	if !isValidExternalOpStatus(ref.ExternalRotationStatus) || !isValidExternalOpStatus(ref.ExternalRevocationStatus) {
		return fmt.Errorf("%w: invalid external operation status", ErrCorruptSnapshot)
	}
	if containsRawSecretMaterial(ref.OpaqueLocator) || containsRawSecretMaterial(ref.Purpose) ||
		containsRawSecretMaterial(ref.AccessPolicyRef) || containsRawSecretMaterial(ref.RevocationReason) {
		return ErrRawSecretRejected
	}
	for _, c := range ref.AllowedConsumers {
		if !validIdentifier(c) {
			return fmt.Errorf("%w: invalid allowed_consumer", ErrInvalidIdentifier)
		}
	}
	for _, sc := range ref.AllowedScopes {
		if !validIdentifier(sc) {
			return fmt.Errorf("%w: invalid allowed_scope", ErrInvalidIdentifier)
		}
	}
	if ref.LastObservedExternalOutcome != nil {
		if err := validateObservedOutcomeForStore(ref.LastObservedExternalOutcome); err != nil {
			return err
		}
		if ref.LastObservedExternalOutcome.TenantID != ref.TenantID || ref.LastObservedExternalOutcome.RefID != ref.RefID {
			return fmt.Errorf("%w: observed outcome reference mismatch", ErrCorruptSnapshot)
		}
	}
	return nil
}

func validateHandoffForStore(h *ExternalOperationHandoff) error {
	if h == nil {
		return fmt.Errorf("%w: nil handoff", ErrInvalidIdentifier)
	}
	if !validIdentifier(h.HandoffID) || !validIdentifier(h.TenantID) || !validIdentifier(h.RefID) ||
		!validIdentifier(h.ActorPrincipalID) || !validIdentifier(h.CorrelationID) {
		return fmt.Errorf("%w: invalid handoff identifiers", ErrInvalidIdentifier)
	}
	if h.EnvironmentID != "" && !validIdentifier(h.EnvironmentID) {
		return fmt.Errorf("%w: invalid handoff environment_id", ErrInvalidIdentifier)
	}
	if h.ReferenceVersion == 0 {
		return fmt.Errorf("%w: handoff reference_version must be >= 1", ErrCorruptSnapshot)
	}
	if h.Operation != "rotate-underlying-secret" && h.Operation != "revoke-underlying-credential" {
		return fmt.Errorf("%w: unsupported handoff operation", ErrInvalidIdentifier)
	}
	if !isValidHandoffStatus(h.Status) {
		return fmt.Errorf("%w: invalid handoff status %q", ErrInvalidState, h.Status)
	}
	if h.ExecutedBySettings {
		return fmt.Errorf("%w: Settings never executes external credential operations directly", ErrCorruptSnapshot)
	}
	if h.OwnershipRetainedBy != CanonicalOwnerSettings {
		return fmt.Errorf("%w: handoff ownership must remain Settings", ErrCorruptSnapshot)
	}
	if h.Status != HandoffStatusBlockedNoOwner {
		if !validIdentifier(h.TargetTechnicalOwner) {
			return fmt.Errorf("%w: target_technical_owner required for active/completed handoff", ErrInvalidIdentifier)
		}
	} else if h.TargetTechnicalOwner != "" {
		return fmt.Errorf("%w: blocked-no-canonical-owner handoff must not specify target_technical_owner", ErrCorruptSnapshot)
	}
	if h.IdempotencyKey != "" && !validIdentifier(h.IdempotencyKey) {
		return fmt.Errorf("%w: invalid handoff idempotency_key", ErrInvalidIdentifier)
	}
	if h.PreparedAt.IsZero() {
		return fmt.Errorf("%w: handoff prepared_at is required", ErrInvalidTimestamp)
	}
	if !h.ExpiresAt.IsZero() && h.ExpiresAt.Before(h.PreparedAt) {
		return fmt.Errorf("%w: handoff expires_at precedes prepared_at", ErrInvalidTimestamp)
	}
	for _, c := range h.Constraints {
		if !validSafeText(c) {
			return fmt.Errorf("%w: invalid handoff constraint", ErrCorruptSnapshot)
		}
	}
	if (h.Status == HandoffStatusCompletedSuccess || h.Status == HandoffStatusCompletedError) && h.ObservedOutcome == nil {
		return fmt.Errorf("%w: completed handoff missing observed_outcome", ErrCorruptSnapshot)
	}
	if (h.Status == HandoffStatusPrepared || h.Status == HandoffStatusBlockedNoOwner || h.Status == HandoffStatusExpired) && h.ObservedOutcome != nil {
		return fmt.Errorf("%w: non-completed handoff cannot carry observed_outcome", ErrCorruptSnapshot)
	}
	if h.ObservedOutcome != nil {
		if err := validateObservedOutcomeForStore(h.ObservedOutcome); err != nil {
			return err
		}
		if h.ObservedOutcome.HandoffID != h.HandoffID ||
			h.ObservedOutcome.TenantID != h.TenantID ||
			h.ObservedOutcome.RefID != h.RefID ||
			h.ObservedOutcome.Operation != h.Operation ||
			h.ObservedOutcome.TechnicalOwner != h.TargetTechnicalOwner {
			return fmt.Errorf("%w: handoff observed_outcome metadata mismatch", ErrCorruptSnapshot)
		}
		if h.ObservedOutcome.ObservedAt.Before(h.PreparedAt) {
			return fmt.Errorf("%w: handoff observed_at precedes prepared_at", ErrCorruptSnapshot)
		}
	}
	return nil
}

func validateAuditEventForStore(ev AdministrativeAuditEvent) error {
	if !validIdentifier(ev.EventID) {
		return fmt.Errorf("%w: audit event_id is required and must be a valid identifier", ErrInvalidIdentifier)
	}
	if strings.TrimSpace(ev.Action) == "" || !validSafeText(ev.Action) {
		return fmt.Errorf("%w: invalid audit action", ErrInvalidIdentifier)
	}
	if ev.Outcome != "allowed" && ev.Outcome != "denied" {
		return fmt.Errorf("%w: invalid audit outcome %q", ErrInvalidState, ev.Outcome)
	}
	if containsRawSecretMaterial(ev.Reason) || containsRawSecretMaterial(ev.CorrelationID) {
		return ErrRawSecretRejected
	}
	return nil
}

func hasAuditEventID(audit []AdministrativeAuditEvent, eventID string) bool {
	for _, ev := range audit {
		if ev.EventID == eventID {
			return true
		}
	}
	return false
}

func hasOutcomeID(handoffs map[tenantHandoffKey]*ExternalOperationHandoff, outcomeID string) bool {
	for _, h := range handoffs {
		if h != nil && h.ObservedOutcome != nil && h.ObservedOutcome.OutcomeID == outcomeID {
			return true
		}
	}
	return false
}

// InMemorySecretReferenceStore is a thread-safe, deep-copy-isolated store for Secret References,
// durable External Operation Handoffs, and unique immutable audit trails.
type InMemorySecretReferenceStore struct {
	mu       sync.RWMutex
	refs     map[tenantRefKey]*SecretReference
	handoffs map[tenantHandoffKey]*ExternalOperationHandoff
	audit    []AdministrativeAuditEvent
}

// NewInMemorySecretReferenceStore constructs an empty in-memory Secret Reference store.
func NewInMemorySecretReferenceStore() *InMemorySecretReferenceStore {
	return &InMemorySecretReferenceStore{
		refs:     make(map[tenantRefKey]*SecretReference),
		handoffs: make(map[tenantHandoffKey]*ExternalOperationHandoff),
	}
}

func (s *InMemorySecretReferenceStore) Create(ctx context.Context, ref *SecretReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySecretReferenceStore) CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	s.refs[k] = ref.Clone()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) Get(ctx context.Context, tenantID, refID string) (*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, ok := s.refs[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return ref.Clone(), nil
}

func (s *InMemorySecretReferenceStore) List(ctx context.Context, tenantID string) ([]*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*SecretReference, 0)
	for k, ref := range s.refs {
		if k.tenantID == tenantID {
			out = append(out, ref.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

func (s *InMemorySecretReferenceStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	s.refs[k] = ref.Clone()
	return nil
}

func (s *InMemorySecretReferenceStore) CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	s.refs[k] = ref.Clone()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AdministrativeAuditEvent, 0)
	for _, ev := range s.audit {
		if ev.TenantID != tenantID {
			continue
		}
		if refID != "" && ev.RefID != refID {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *InMemorySecretReferenceStore) SaveHandoffWithAudit(ctx context.Context, handoff *ExternalOperationHandoff, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateHandoffForStore(handoff); err != nil {
		return err
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.refs[tenantRefKey{tenantID: handoff.TenantID, refID: handoff.RefID}]; !exists {
		return ErrNotFound
	}
	hk := tenantHandoffKey{tenantID: handoff.TenantID, handoffID: handoff.HandoffID}
	if _, exists := s.handoffs[hk]; exists {
		return fmt.Errorf("%w: duplicate handoff_id %s", ErrDuplicateIdentifier, handoff.HandoffID)
	}
	if handoff.IdempotencyKey != "" {
		for _, existing := range s.handoffs {
			if existing.TenantID == handoff.TenantID && existing.IdempotencyKey == handoff.IdempotencyKey {
				return fmt.Errorf("%w: duplicate handoff idempotency_key %s", ErrAlreadyExists, handoff.IdempotencyKey)
			}
		}
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	s.handoffs[hk] = handoff.Clone()
	s.audit = append(s.audit, event)
	return nil
}

func (s *InMemorySecretReferenceStore) GetHandoff(ctx context.Context, tenantID, handoffID string) (*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.handoffs[tenantHandoffKey{tenantID: tenantID, handoffID: handoffID}]
	if !ok {
		return nil, ErrHandoffNotFound
	}
	return h.Clone(), nil
}

func (s *InMemorySecretReferenceStore) GetHandoffByIdempotencyKey(ctx context.Context, tenantID, idempotencyKey string) (*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil, ErrHandoffNotFound
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, h := range s.handoffs {
		if h.TenantID == tenantID && h.IdempotencyKey == idempotencyKey {
			return h.Clone(), nil
		}
	}
	return nil, ErrHandoffNotFound
}

func (s *InMemorySecretReferenceStore) ListHandoffs(ctx context.Context, tenantID, refID string) ([]*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*ExternalOperationHandoff, 0)
	for _, h := range s.handoffs {
		if h.TenantID != tenantID {
			continue
		}
		if refID != "" && h.RefID != refID {
			continue
		}
		out = append(out, h.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HandoffID < out[j].HandoffID })
	return out, nil
}

func (s *InMemorySecretReferenceStore) RecordHandoffOutcomeWithAudit(
	ctx context.Context,
	expectedVersion uint64,
	ref *SecretReference,
	handoff *ExternalOperationHandoff,
	event AdministrativeAuditEvent,
) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if err := validateHandoffForStore(handoff); err != nil {
		return err
	}
	if handoff.ObservedOutcome == nil {
		return fmt.Errorf("%w: observed_outcome is required", ErrInvalidState)
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rk := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	curRef, ok := s.refs[rk]
	if !ok {
		return ErrNotFound
	}
	if curRef.Version != expectedVersion {
		return ErrVersionConflict
	}
	hk := tenantHandoffKey{tenantID: handoff.TenantID, handoffID: handoff.HandoffID}
	curHandoff, ok := s.handoffs[hk]
	if !ok {
		return ErrHandoffNotFound
	}
	if curHandoff.Status != HandoffStatusPrepared {
		return ErrHandoffAlreadyCompleted
	}
	if hasOutcomeID(s.handoffs, handoff.ObservedOutcome.OutcomeID) {
		return fmt.Errorf("%w: duplicate outcome_id %s", ErrDuplicateIdentifier, handoff.ObservedOutcome.OutcomeID)
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	s.refs[rk] = ref.Clone()
	s.handoffs[hk] = handoff.Clone()
	s.audit = append(s.audit, event)
	return nil
}

type secretRefSnapshot struct {
	SchemaVersion int                         `json:"schema_version"`
	References    []*SecretReference          `json:"references"`
	Handoffs      []*ExternalOperationHandoff `json:"handoffs,omitempty"`
	Audit         []AdministrativeAuditEvent  `json:"audit"`
}

// FileSecretReferenceStore persists Secret References, External Operation Handoffs, and
// immutable audit events atomically with cross-instance file locking (Option A: reload-before-read,
// reload-before-write, 0600 atomic write + file fsync + rename + parent-dir fsync).
type FileSecretReferenceStore struct {
	mu               sync.Mutex
	path             string
	maxSnapshotBytes int
	refs             map[tenantRefKey]*SecretReference
	handoffs         map[tenantHandoffKey]*ExternalOperationHandoff
	audit            []AdministrativeAuditEvent
}

// NewFileSecretReferenceStore opens or initializes a multi-instance durable atomic Secret Reference store.
func NewFileSecretReferenceStore(path string) (*FileSecretReferenceStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalidIdentifier
	}
	cleaned := filepath.Clean(path)
	store := &FileSecretReferenceStore{
		path:             cleaned,
		maxSnapshotBytes: maxSnapshotBytes,
		refs:             make(map[tenantRefKey]*SecretReference),
		handoffs:         make(map[tenantHandoffKey]*ExternalOperationHandoff),
	}
	unlock, err := acquireFileLock(context.Background(), cleaned)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := store.loadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileSecretReferenceStore) snapshotLimit() int {
	if s.maxSnapshotBytes <= 0 {
		return maxSnapshotBytes
	}
	return s.maxSnapshotBytes
}

func (s *FileSecretReferenceStore) loadLocked() error {
	data, exists, err := readBoundedSnapshotFile(s.path, s.snapshotLimit())
	if err != nil {
		return err
	}
	if !exists {
		s.refs = make(map[tenantRefKey]*SecretReference)
		s.handoffs = make(map[tenantHandoffKey]*ExternalOperationHandoff)
		s.audit = nil
		return nil
	}
	if len(data) == 0 {
		return fmt.Errorf("%w: truncated empty secret reference snapshot", ErrCorruptSnapshot)
	}
	var snap secretRefSnapshot
	if err := unmarshalStrictJSON(data, &snap); err != nil {
		return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrCorruptSnapshot, snap.SchemaVersion)
	}
	loadedRefs := make(map[tenantRefKey]*SecretReference, len(snap.References))
	for _, ref := range snap.References {
		if err := validateSecretRefForStore(ref); err != nil {
			return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
		}
		k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
		if _, dup := loadedRefs[k]; dup {
			return fmt.Errorf("%w: duplicate secret reference key (%s,%s)", ErrCorruptSnapshot, ref.TenantID, ref.RefID)
		}
		loadedRefs[k] = ref.Clone()
	}
	loadedHandoffs := make(map[tenantHandoffKey]*ExternalOperationHandoff, len(snap.Handoffs))
	seenOutcomeIDs := make(map[string]bool)
	seenIdemKeys := make(map[tenantHandoffKey]bool)
	for _, h := range snap.Handoffs {
		if err := validateHandoffForStore(h); err != nil {
			return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
		}
		// Reject orphan handoffs pointing to a non-existent SecretReference.
		if _, refExists := loadedRefs[tenantRefKey{tenantID: h.TenantID, refID: h.RefID}]; !refExists {
			return fmt.Errorf("%w: orphan handoff %s references missing secret (%s,%s)", ErrCorruptSnapshot, h.HandoffID, h.TenantID, h.RefID)
		}
		hk := tenantHandoffKey{tenantID: h.TenantID, handoffID: h.HandoffID}
		if _, dup := loadedHandoffs[hk]; dup {
			return fmt.Errorf("%w: duplicate handoff key (%s,%s)", ErrCorruptSnapshot, h.TenantID, h.HandoffID)
		}
		if h.IdempotencyKey != "" {
			ik := tenantHandoffKey{tenantID: h.TenantID, handoffID: h.IdempotencyKey}
			if seenIdemKeys[ik] {
				return fmt.Errorf("%w: duplicate handoff idempotency_key (%s,%s)", ErrCorruptSnapshot, h.TenantID, h.IdempotencyKey)
			}
			seenIdemKeys[ik] = true
		}
		if h.ObservedOutcome != nil {
			if seenOutcomeIDs[h.ObservedOutcome.OutcomeID] {
				return fmt.Errorf("%w: duplicate observed outcome_id %s", ErrCorruptSnapshot, h.ObservedOutcome.OutcomeID)
			}
			seenOutcomeIDs[h.ObservedOutcome.OutcomeID] = true
		}
		loadedHandoffs[hk] = h.Clone()
	}
	seenAuditIDs := make(map[string]bool, len(snap.Audit))
	loadedAudit := make([]AdministrativeAuditEvent, 0, len(snap.Audit))
	for _, ev := range snap.Audit {
		if err := validateAuditEventForStore(ev); err != nil {
			return fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
		}
		if seenAuditIDs[ev.EventID] {
			return fmt.Errorf("%w: duplicate audit event_id %s", ErrCorruptSnapshot, ev.EventID)
		}
		seenAuditIDs[ev.EventID] = true
		loadedAudit = append(loadedAudit, ev)
	}
	s.refs = loadedRefs
	s.handoffs = loadedHandoffs
	s.audit = loadedAudit
	return nil
}

func (s *FileSecretReferenceStore) writeAtomicLocked(
	refs map[tenantRefKey]*SecretReference,
	handoffs map[tenantHandoffKey]*ExternalOperationHandoff,
	audit []AdministrativeAuditEvent,
) error {
	refList := make([]*SecretReference, 0, len(refs))
	for _, ref := range refs {
		refList = append(refList, ref.Clone())
	}
	sort.Slice(refList, func(i, j int) bool {
		if refList[i].TenantID != refList[j].TenantID {
			return refList[i].TenantID < refList[j].TenantID
		}
		return refList[i].RefID < refList[j].RefID
	})
	handoffList := make([]*ExternalOperationHandoff, 0, len(handoffs))
	for _, h := range handoffs {
		handoffList = append(handoffList, h.Clone())
	}
	sort.Slice(handoffList, func(i, j int) bool {
		if handoffList[i].TenantID != handoffList[j].TenantID {
			return handoffList[i].TenantID < handoffList[j].TenantID
		}
		return handoffList[i].HandoffID < handoffList[j].HandoffID
	})
	snap := secretRefSnapshot{
		SchemaVersion: 1,
		References:    refList,
		Handoffs:      handoffList,
		Audit:         audit,
	}
	payload, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeSnapshotFileAtomic(s.path, payload, s.snapshotLimit())
}

func (s *FileSecretReferenceStore) Create(ctx context.Context, ref *SecretReference) error {
	return s.createInternal(ctx, ref, nil)
}

func (s *FileSecretReferenceStore) CreateWithAudit(ctx context.Context, ref *SecretReference, event AdministrativeAuditEvent) error {
	return s.createInternal(ctx, ref, &event)
}

func (s *FileSecretReferenceStore) createInternal(ctx context.Context, ref *SecretReference, event *AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if event != nil {
		if err := validateAuditEventForStore(*event); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	if _, exists := s.refs[k]; exists {
		return ErrAlreadyExists
	}
	if event != nil && hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	nextRefs := make(map[tenantRefKey]*SecretReference, len(s.refs)+1)
	for ek, ev := range s.refs {
		nextRefs[ek] = ev
	}
	nextRefs[k] = ref.Clone()
	nextAudit := s.audit
	if event != nil {
		nextAudit = append(append([]AdministrativeAuditEvent(nil), s.audit...), *event)
	}
	if err := s.writeAtomicLocked(nextRefs, s.handoffs, nextAudit); err != nil {
		return err
	}
	s.refs = nextRefs
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) Get(ctx context.Context, tenantID, refID string) (*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	ref, ok := s.refs[tenantRefKey{tenantID: tenantID, refID: refID}]
	if !ok {
		return nil, ErrNotFound
	}
	return ref.Clone(), nil
}

func (s *FileSecretReferenceStore) List(ctx context.Context, tenantID string) ([]*SecretReference, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]*SecretReference, 0)
	for k, ref := range s.refs {
		if k.tenantID == tenantID {
			out = append(out, ref.Clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RefID < out[j].RefID })
	return out, nil
}

func (s *FileSecretReferenceStore) CompareAndSwap(ctx context.Context, expectedVersion uint64, ref *SecretReference) error {
	return s.casInternal(ctx, expectedVersion, ref, nil)
}

func (s *FileSecretReferenceStore) CompareAndSwapWithAudit(ctx context.Context, expectedVersion uint64, ref *SecretReference, event AdministrativeAuditEvent) error {
	return s.casInternal(ctx, expectedVersion, ref, &event)
}

func (s *FileSecretReferenceStore) casInternal(ctx context.Context, expectedVersion uint64, ref *SecretReference, event *AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if event != nil {
		if err := validateAuditEventForStore(*event); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	k := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	cur, ok := s.refs[k]
	if !ok {
		return ErrNotFound
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	if event != nil && hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	nextRefs := make(map[tenantRefKey]*SecretReference, len(s.refs))
	for ek, ev := range s.refs {
		nextRefs[ek] = ev
	}
	nextRefs[k] = ref.Clone()
	nextAudit := s.audit
	if event != nil {
		nextAudit = append(append([]AdministrativeAuditEvent(nil), s.audit...), *event)
	}
	if err := s.writeAtomicLocked(nextRefs, s.handoffs, nextAudit); err != nil {
		return err
	}
	s.refs = nextRefs
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) AppendAudit(ctx context.Context, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	nextAudit := append(append([]AdministrativeAuditEvent(nil), s.audit...), event)
	if err := s.writeAtomicLocked(s.refs, s.handoffs, nextAudit); err != nil {
		return err
	}
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) ListAudit(ctx context.Context, tenantID, refID string) ([]AdministrativeAuditEvent, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]AdministrativeAuditEvent, 0)
	for _, ev := range s.audit {
		if ev.TenantID != tenantID {
			continue
		}
		if refID != "" && ev.RefID != refID {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *FileSecretReferenceStore) SaveHandoffWithAudit(ctx context.Context, handoff *ExternalOperationHandoff, event AdministrativeAuditEvent) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateHandoffForStore(handoff); err != nil {
		return err
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	if _, exists := s.refs[tenantRefKey{tenantID: handoff.TenantID, refID: handoff.RefID}]; !exists {
		return ErrNotFound
	}
	hk := tenantHandoffKey{tenantID: handoff.TenantID, handoffID: handoff.HandoffID}
	if _, exists := s.handoffs[hk]; exists {
		return fmt.Errorf("%w: duplicate handoff_id %s", ErrDuplicateIdentifier, handoff.HandoffID)
	}
	if handoff.IdempotencyKey != "" {
		for _, existing := range s.handoffs {
			if existing.TenantID == handoff.TenantID && existing.IdempotencyKey == handoff.IdempotencyKey {
				return fmt.Errorf("%w: duplicate handoff idempotency_key %s", ErrAlreadyExists, handoff.IdempotencyKey)
			}
		}
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	nextHandoffs := make(map[tenantHandoffKey]*ExternalOperationHandoff, len(s.handoffs)+1)
	for ek, ev := range s.handoffs {
		nextHandoffs[ek] = ev
	}
	nextHandoffs[hk] = handoff.Clone()
	nextAudit := append(append([]AdministrativeAuditEvent(nil), s.audit...), event)
	if err := s.writeAtomicLocked(s.refs, nextHandoffs, nextAudit); err != nil {
		return err
	}
	s.handoffs = nextHandoffs
	s.audit = nextAudit
	return nil
}

func (s *FileSecretReferenceStore) GetHandoff(ctx context.Context, tenantID, handoffID string) (*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	h, ok := s.handoffs[tenantHandoffKey{tenantID: tenantID, handoffID: handoffID}]
	if !ok {
		return nil, ErrHandoffNotFound
	}
	return h.Clone(), nil
}

func (s *FileSecretReferenceStore) GetHandoffByIdempotencyKey(ctx context.Context, tenantID, idempotencyKey string) (*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil, ErrHandoffNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	for _, h := range s.handoffs {
		if h.TenantID == tenantID && h.IdempotencyKey == idempotencyKey {
			return h.Clone(), nil
		}
	}
	return nil, ErrHandoffNotFound
}

func (s *FileSecretReferenceStore) ListHandoffs(ctx context.Context, tenantID, refID string) ([]*ExternalOperationHandoff, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]*ExternalOperationHandoff, 0)
	for _, h := range s.handoffs {
		if h.TenantID != tenantID {
			continue
		}
		if refID != "" && h.RefID != refID {
			continue
		}
		out = append(out, h.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HandoffID < out[j].HandoffID })
	return out, nil
}

func (s *FileSecretReferenceStore) RecordHandoffOutcomeWithAudit(
	ctx context.Context,
	expectedVersion uint64,
	ref *SecretReference,
	handoff *ExternalOperationHandoff,
	event AdministrativeAuditEvent,
) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := validateSecretRefForStore(ref); err != nil {
		return err
	}
	if err := validateHandoffForStore(handoff); err != nil {
		return err
	}
	if handoff.ObservedOutcome == nil {
		return fmt.Errorf("%w: observed_outcome is required", ErrInvalidState)
	}
	if err := validateAuditEventForStore(event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := acquireFileLock(ctx, s.path)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	rk := tenantRefKey{tenantID: ref.TenantID, refID: ref.RefID}
	curRef, ok := s.refs[rk]
	if !ok {
		return ErrNotFound
	}
	if curRef.Version != expectedVersion {
		return ErrVersionConflict
	}
	hk := tenantHandoffKey{tenantID: handoff.TenantID, handoffID: handoff.HandoffID}
	curHandoff, ok := s.handoffs[hk]
	if !ok {
		return ErrHandoffNotFound
	}
	if curHandoff.Status != HandoffStatusPrepared {
		return ErrHandoffAlreadyCompleted
	}
	if hasOutcomeID(s.handoffs, handoff.ObservedOutcome.OutcomeID) {
		return fmt.Errorf("%w: duplicate outcome_id %s", ErrDuplicateIdentifier, handoff.ObservedOutcome.OutcomeID)
	}
	if hasAuditEventID(s.audit, event.EventID) {
		return fmt.Errorf("%w: duplicate audit event_id %s", ErrDuplicateIdentifier, event.EventID)
	}
	nextRefs := make(map[tenantRefKey]*SecretReference, len(s.refs))
	for ek, ev := range s.refs {
		nextRefs[ek] = ev
	}
	nextRefs[rk] = ref.Clone()
	nextHandoffs := make(map[tenantHandoffKey]*ExternalOperationHandoff, len(s.handoffs))
	for ek, ev := range s.handoffs {
		nextHandoffs[ek] = ev
	}
	nextHandoffs[hk] = handoff.Clone()
	nextAudit := append(append([]AdministrativeAuditEvent(nil), s.audit...), event)
	if err := s.writeAtomicLocked(nextRefs, nextHandoffs, nextAudit); err != nil {
		return err
	}
	s.refs = nextRefs
	s.handoffs = nextHandoffs
	s.audit = nextAudit
	return nil
}
