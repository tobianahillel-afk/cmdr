package platformsettings

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// RegisterSecretReferenceRequest defines Class 2 registration of a provider-neutral Secret Reference.
type RegisterSecretReferenceRequest struct {
	TenantID         string               `json:"tenant_id"`
	EnvironmentID    string               `json:"environment_id,omitempty"`
	RefID            string               `json:"ref_id"`
	Purpose          string               `json:"purpose"`
	SecretType       string               `json:"secret_type"`
	OpaqueLocator    string               `json:"opaque_locator"`
	AccessPolicyRef  string               `json:"access_policy_ref,omitempty"`
	AllowedConsumers []string             `json:"allowed_consumers,omitempty"`
	AllowedScopes    []string             `json:"allowed_scopes,omitempty"`
	InitialState     SecretReferenceState `json:"initial_state,omitempty"`
	ExpiresAt        time.Time            `json:"expires_at,omitempty"`
	Reason           string               `json:"reason,omitempty"`
	CorrelationID    string               `json:"correlation_id,omitempty"`
}

// InspectSecretReferenceRequest requests Class 0 non-secret metadata inspection.
type InspectSecretReferenceRequest struct {
	TenantID      string `json:"tenant_id"`
	EnvironmentID string `json:"environment_id,omitempty"`
	RefID         string `json:"ref_id"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// SecretReferenceProjection carries the read-only, non-secret inspection output (CAP-SET-009 §16).
type SecretReferenceProjection struct {
	Reference       *SecretReference     `json:"reference"`
	EffectiveState  SecretReferenceState `json:"effective_state"`
	IsExpired       bool                 `json:"is_expired"`
	IsStale         bool                 `json:"is_stale"`
	ValueExposed    bool                 `json:"value_exposed"` // Always false
	MaskedValue     string               `json:"masked_value"`  // Always "***"
	Owner           string               `json:"owner"`         // Always "Settings"
	CorrelationID   string               `json:"correlation_id"`
	InspectedAt     time.Time            `json:"inspected_at"`
	OfflineReadOnly bool                 `json:"offline_read_only,omitempty"`
}

// ValidateSecretReferenceResult is the Class 1 deterministic validation outcome (zero mutation, AI-free).
type ValidateSecretReferenceResult struct {
	RefID                  string               `json:"ref_id"`
	TenantID               string               `json:"tenant_id"`
	Valid                  bool                 `json:"valid"`
	UsableForBinding       bool                 `json:"usable_for_binding"`
	EffectiveState         SecretReferenceState `json:"effective_state"`
	IsExpired              bool                 `json:"is_expired"`
	Issues                 []string             `json:"issues"`
	DeterministicValidated bool                 `json:"deterministic_validated"`
	MutationExecuted       bool                 `json:"mutation_executed"`
	CorrelationID          string               `json:"correlation_id"`
	ValidatedAt            time.Time            `json:"validated_at"`
}

// TransitionSecretReferenceRequest requests a Class 2 administrative lifecycle mutation on a Secret Reference.
type TransitionSecretReferenceRequest struct {
	TenantID         string               `json:"tenant_id"`
	EnvironmentID    string               `json:"environment_id,omitempty"`
	RefID            string               `json:"ref_id"`
	ExpectedVersion  uint64               `json:"expected_version"`
	TargetState      SecretReferenceState `json:"target_state"`
	NewOpaqueLocator string               `json:"new_opaque_locator,omitempty"`
	NewExpiresAt     time.Time            `json:"new_expires_at,omitempty"`
	Reason           string               `json:"reason"`
	CorrelationID    string               `json:"correlation_id,omitempty"`
}

// ExternalOperationHandoffRequest requests a handoff to an external canonical technical owner
// for underlying secret rotation or external credential revocation (CAP-SET-009 §16, §17, §25).
type ExternalOperationHandoffRequest struct {
	TenantID             string   `json:"tenant_id"`
	EnvironmentID        string   `json:"environment_id,omitempty"`
	RefID                string   `json:"ref_id"`
	Operation            string   `json:"operation"` // "rotate-underlying-secret" | "revoke-underlying-credential"
	TargetTechnicalOwner string   `json:"target_technical_owner,omitempty"`
	Constraints          []string `json:"constraints,omitempty"`
	Reason               string   `json:"reason"`
	CorrelationID        string   `json:"correlation_id,omitempty"`
}

// RecordObservedExternalOutcomeRequest records a real observed outcome from an external technical owner.
type RecordObservedExternalOutcomeRequest struct {
	TenantID        string    `json:"tenant_id"`
	EnvironmentID   string    `json:"environment_id,omitempty"`
	RefID           string    `json:"ref_id"`
	ExpectedVersion uint64    `json:"expected_version"`
	HandoffID       string    `json:"handoff_id"`
	TechnicalOwner  string    `json:"technical_owner"`
	Operation       string    `json:"operation"` // "rotate-underlying-secret" | "revoke-underlying-credential"
	Result          string    `json:"result"`    // "success" | "error"
	Summary         string    `json:"summary"`
	ObservedAt      time.Time `json:"observed_at"`
	CorrelationID   string    `json:"correlation_id,omitempty"`
}

// ConsumerSecretCheckRequest is sent by an authorized consumer product (Studio, Endpoint, Integration)
// across the Settings/Security boundary to verify a Secret Reference without reading any secret value.
type ConsumerSecretCheckRequest struct {
	RefID                        string   `json:"ref_id"`
	TenantID                     string   `json:"tenant_id"`
	EnvironmentID                string   `json:"environment_id,omitempty"`
	CallerPrincipalID            string   `json:"caller_principal_id"`
	CallerTenantID               string   `json:"caller_tenant_id"`
	CallerEnvironmentID          string   `json:"caller_environment_id,omitempty"`
	CallerAuthorizedEnvironments []string `json:"caller_authorized_environments,omitempty"`
	ConsumerProduct              string   `json:"consumer_product"`
	ExpectedSecretType           string   `json:"expected_secret_type,omitempty"`
	RequiredScope                string   `json:"required_scope,omitempty"`
}

// ConsumerSecretCheckResult carries the authoritative non-secret consumer verification outcome.
type ConsumerSecretCheckResult struct {
	Exists         bool                 `json:"exists"`
	Authorized     bool                 `json:"authorized"`
	Revoked        bool                 `json:"revoked"`
	Expired        bool                 `json:"expired"`
	EffectiveState SecretReferenceState `json:"effective_state,omitempty"`
	TenantID       string               `json:"tenant_id,omitempty"`
	EnvironmentID  string               `json:"environment_id,omitempty"`
	SecretType     string               `json:"secret_type,omitempty"`
	Owner          string               `json:"owner"` // Always "Settings"
	MaskedValue    string               `json:"masked_value"`
	Reason         string               `json:"reason,omitempty"`
}

// SecretReferenceService implements CAP-SET-009 Secret Reference administrative lifecycle,
// rotation/revocation handoff boundaries, immutable audit provenance, and consumer verification.
type SecretReferenceService struct {
	store          SecretReferenceStore
	now            func() time.Time
	sodPolicy      SoDPolicy
	stepUpPolicy   StepUpPolicy
	governanceGate Class2GovernanceGate
	seq            uint64
}

// NewSecretReferenceService creates a CAP-SET-009 service backed by the given store.
func NewSecretReferenceService(store SecretReferenceStore) *SecretReferenceService {
	if store == nil {
		store = NewInMemorySecretReferenceStore()
	}
	return &SecretReferenceService{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the service clock (useful for deterministic expiry/freshness verification).
func (s *SecretReferenceService) WithClock(fn func() time.Time) *SecretReferenceService {
	if fn != nil {
		s.now = fn
	}
	return s
}

// WithSoDPolicy attaches a server-side Separation of Duties policy.
func (s *SecretReferenceService) WithSoDPolicy(policy SoDPolicy) *SecretReferenceService {
	s.sodPolicy = policy
	return s
}

// WithStepUpPolicy attaches a server-side step-up verification policy.
func (s *SecretReferenceService) WithStepUpPolicy(policy StepUpPolicy) *SecretReferenceService {
	s.stepUpPolicy = policy
	return s
}

// WithClass2GovernanceGate attaches an explicit OPEN-013 governance gate for Class 2 mutations.
func (s *SecretReferenceService) WithClass2GovernanceGate(gate Class2GovernanceGate) *SecretReferenceService {
	s.governanceGate = gate
	return s
}

func (s *SecretReferenceService) nextID(prefix string) string {
	n := atomic.AddUint64(&s.seq, 1)
	return fmt.Sprintf("%s-%d", prefix, n)
}

func (s *SecretReferenceService) normalizeCorrelation(corr string) string {
	if trimmed := strings.TrimSpace(corr); trimmed != "" && validIdentifier(trimmed) {
		return trimmed
	}
	return s.nextID("corr-set009")
}

func (s *SecretReferenceService) sanitizeAuditEvent(ev AdministrativeAuditEvent) AdministrativeAuditEvent {
	ev.EventID = s.nextID("aud-set009")
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.now().UTC()
	}
	ev.CorrelationID = sanitizeAuditIdentifier(ev.CorrelationID)
	ev.ActorPrincipalID = sanitizeAuditIdentifier(ev.ActorPrincipalID)
	ev.TenantID = sanitizeAuditIdentifier(ev.TenantID)
	ev.EnvironmentID = sanitizeAuditIdentifier(ev.EnvironmentID)
	ev.RefID = sanitizeAuditIdentifier(ev.RefID)
	ev.Reason = sanitizeAuditReason(ev.Reason)
	return ev
}

func (s *SecretReferenceService) emitAudit(ctx context.Context, ev AdministrativeAuditEvent) {
	_ = s.store.AppendAudit(ctx, s.sanitizeAuditEvent(ev))
}

func validateIdentifierOrSecret(v, field string) error {
	if containsRawSecretMaterial(v) {
		return ErrRawSecretRejected
	}
	if !validIdentifier(v) {
		return fmt.Errorf("%w: %s", ErrInvalidIdentifier, field)
	}
	return nil
}

func (s *SecretReferenceService) checkPreLookupAuth(auth AuthContext) error {
	if auth.Offline {
		return ErrOfflineMutationForbidden
	}
	if !auth.CanManageSecretReference() {
		return ErrPermissionDenied
	}
	return nil
}

func (s *SecretReferenceService) checkPolicyControls(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, refID, action, createdBy, updatedBy, reason string,
	requireStepUp bool,
) error {
	if s.sodPolicy != nil {
		allowed, msg, err := s.sodPolicy.CheckSeparationOfDuties(ctx, SoDCheckRequest{
			TenantID:         tenantID,
			EnvironmentID:    envID,
			RefID:            refID,
			Action:           action,
			ActorPrincipalID: auth.PrincipalID,
			CreatedBy:        createdBy,
			UpdatedBy:        updatedBy,
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSoDViolation, err)
		}
		if !allowed {
			return fmt.Errorf("%w: %s", ErrSoDViolation, msg)
		}
	}
	if requireStepUp && s.stepUpPolicy != nil {
		allowed, msg, err := s.stepUpPolicy.VerifyStepUp(ctx, StepUpCheckRequest{
			TenantID:          tenantID,
			EnvironmentID:     envID,
			RefID:             refID,
			Action:            action,
			ActorPrincipalID:  auth.PrincipalID,
			StepUpVerified:    auth.StepUpVerified,
			StepUpVerifiedAt:  auth.StepUpVerifiedAt,
			StepUpEvidenceRef: auth.StepUpEvidenceRef,
			Now:               s.now().UTC(),
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrStepUpRequired, err)
		}
		if !allowed {
			return fmt.Errorf("%w: %s", ErrStepUpRequired, msg)
		}
	}
	if s.governanceGate != nil {
		allowed, msg, err := s.governanceGate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
			TenantID:         tenantID,
			EnvironmentID:    envID,
			RefID:            refID,
			Action:           action,
			ActorPrincipalID: auth.PrincipalID,
			Reason:           reason,
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrGovernancePolicyBlocked, err)
		}
		if !allowed {
			return fmt.Errorf("%w: %s", ErrGovernancePolicyBlocked, msg)
		}
	}
	return nil
}

// RegisterSecretReference creates a new opaque Secret Reference owned by Platform Settings.
func (s *SecretReferenceService) RegisterSecretReference(
	ctx context.Context,
	auth AuthContext,
	req RegisterSecretReferenceRequest,
) (*SecretReference, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()

	recordDeny := func(reason string, err error) (*SecretReference, error) {
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID:    corr,
			ActorPrincipalID: auth.PrincipalID,
			TenantID:         req.TenantID,
			EnvironmentID:    req.EnvironmentID,
			RefID:            req.RefID,
			Action:           "register-reference",
			Outcome:          "denied",
			Reason:           reason,
			Timestamp:        now,
		})
		return nil, err
	}

	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return recordDeny("scope validation failed", err)
	}
	if err := s.checkPreLookupAuth(auth); err != nil {
		return recordDeny(err.Error(), err)
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return recordDeny("invalid ref_id", err)
	}
	if err := validateIdentifierOrSecret(req.SecretType, "secret_type"); err != nil {
		return recordDeny("invalid secret_type", err)
	}
	if req.CorrelationID != "" && containsRawSecretMaterial(req.CorrelationID) {
		return recordDeny("raw secret rejected in correlation_id", ErrRawSecretRejected)
	}
	if strings.TrimSpace(req.OpaqueLocator) == "" || !validSafeText(req.OpaqueLocator) {
		if containsRawSecretMaterial(req.OpaqueLocator) {
			return recordDeny("raw secret rejected in opaque_locator", ErrRawSecretRejected)
		}
		return recordDeny("invalid opaque_locator", fmt.Errorf("%w: opaque_locator", ErrInvalidIdentifier))
	}
	if strings.TrimSpace(req.Purpose) == "" || !validSafeText(req.Purpose) {
		if containsRawSecretMaterial(req.Purpose) {
			return recordDeny("raw secret rejected in purpose", ErrRawSecretRejected)
		}
		return recordDeny("invalid purpose", fmt.Errorf("%w: purpose", ErrInvalidIdentifier))
	}
	if req.AccessPolicyRef != "" && !validSafeText(req.AccessPolicyRef) {
		if containsRawSecretMaterial(req.AccessPolicyRef) {
			return recordDeny("raw secret rejected in access_policy_ref", ErrRawSecretRejected)
		}
		return recordDeny("invalid access_policy_ref", fmt.Errorf("%w: access_policy_ref", ErrInvalidIdentifier))
	}
	if req.Reason != "" && !validSafeText(req.Reason) {
		if containsRawSecretMaterial(req.Reason) {
			return recordDeny("raw secret rejected in reason", ErrRawSecretRejected)
		}
		return recordDeny("invalid reason", fmt.Errorf("%w: reason", ErrInvalidIdentifier))
	}
	consumers := make([]string, 0, len(req.AllowedConsumers))
	seenConsumer := make(map[string]bool, len(req.AllowedConsumers))
	for _, c := range req.AllowedConsumers {
		if err := validateIdentifierOrSecret(c, "allowed_consumers"); err != nil {
			return recordDeny("invalid allowed_consumer", err)
		}
		if !seenConsumer[c] {
			seenConsumer[c] = true
			consumers = append(consumers, c)
		}
	}
	scopes := make([]string, 0, len(req.AllowedScopes))
	seenScope := make(map[string]bool, len(req.AllowedScopes))
	for _, sc := range req.AllowedScopes {
		if err := validateIdentifierOrSecret(sc, "allowed_scopes"); err != nil {
			return recordDeny("invalid allowed_scope", err)
		}
		if !seenScope[sc] {
			seenScope[sc] = true
			scopes = append(scopes, sc)
		}
	}

	if err := s.checkPolicyControls(ctx, auth, req.TenantID, req.EnvironmentID, req.RefID, "register-reference", "", "", req.Reason, false); err != nil {
		return recordDeny(err.Error(), err)
	}

	initialState := req.InitialState
	if initialState == "" {
		initialState = SecretRefStatePending
	}
	if initialState != SecretRefStatePending && initialState != SecretRefStateActive {
		return recordDeny("invalid initial state", fmt.Errorf("%w: initial state must be pending or active", ErrInvalidState))
	}
	if !req.ExpiresAt.IsZero() && !req.ExpiresAt.After(now) {
		return recordDeny("expires_at must be in the future", ErrInvalidTimestamp)
	}

	ref := &SecretReference{
		RefID:                    req.RefID,
		Owner:                    CanonicalOwnerSettings,
		TenantID:                 req.TenantID,
		EnvironmentID:            req.EnvironmentID,
		Version:                  1,
		State:                    initialState,
		Purpose:                  strings.TrimSpace(req.Purpose),
		SecretType:               req.SecretType,
		OpaqueLocator:            strings.TrimSpace(req.OpaqueLocator),
		AccessPolicyRef:          strings.TrimSpace(req.AccessPolicyRef),
		AllowedConsumers:         consumers,
		AllowedScopes:            scopes,
		CreatedBy:                auth.PrincipalID,
		UpdatedBy:                auth.PrincipalID,
		CreatedAt:                now,
		UpdatedAt:                now,
		ExpiresAt:                req.ExpiresAt.UTC(),
		ExternalRotationStatus:   ExternalOpStatusUnknown,
		ExternalRevocationStatus: ExternalOpStatusUnknown,
		ProvenanceChain:          []string{fmt.Sprintf("v1:registered:%s:%s", auth.PrincipalID, corr)},
	}
	if req.ExpiresAt.IsZero() {
		ref.ExpiresAt = time.Time{}
	}

	auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
		CorrelationID:    corr,
		ActorPrincipalID: auth.PrincipalID,
		TenantID:         ref.TenantID,
		EnvironmentID:    ref.EnvironmentID,
		RefID:            ref.RefID,
		Action:           "register-reference",
		Outcome:          "allowed",
		Reason:           strings.TrimSpace(req.Reason),
		AfterState:       ref.State,
		AfterVersion:     ref.Version,
		Timestamp:        now,
	})
	if err := s.store.CreateWithAudit(ctx, ref, auditEv); err != nil {
		return recordDeny(err.Error(), err)
	}
	return ref.Clone(), nil
}

func (s *SecretReferenceService) effectiveStateAt(ref *SecretReference, now time.Time) (SecretReferenceState, bool) {
	if ref == nil {
		return "", false
	}
	if ref.State == SecretRefStateRevoked {
		return SecretRefStateRevoked, false
	}
	if ref.State == SecretRefStateExpired {
		return SecretRefStateExpired, true
	}
	if !ref.ExpiresAt.IsZero() && !now.Before(ref.ExpiresAt) {
		return SecretRefStateExpired, true
	}
	return ref.State, false
}

// InspectSecretReference executes Class 0 non-secret metadata inspection (never exposes raw secrets).
func (s *SecretReferenceService) InspectSecretReference(
	ctx context.Context,
	auth AuthContext,
	req InspectSecretReferenceRequest,
) (*SecretReferenceProjection, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()
	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return nil, err
	}
	if !auth.CanReadSecretReference() {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return nil, err
	}
	ref, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return nil, err
	}
	if ref.EnvironmentID != "" {
		if err := validateCallerScope(auth, ref.TenantID, ref.EnvironmentID); err != nil {
			return nil, ErrCrossEnvironment
		}
		if req.EnvironmentID != "" && req.EnvironmentID != ref.EnvironmentID {
			return nil, ErrCrossEnvironment
		}
	}
	eff, expired := s.effectiveStateAt(ref, now)
	return &SecretReferenceProjection{
		Reference:       ref.Clone(),
		EffectiveState:  eff,
		IsExpired:       expired,
		IsStale:         expired || eff == SecretRefStateRotating,
		ValueExposed:    false,
		MaskedValue:     MaskedSecretMarker,
		Owner:           CanonicalOwnerSettings,
		CorrelationID:   corr,
		InspectedAt:     now,
		OfflineReadOnly: auth.Offline,
	}, nil
}

// ValidateSecretReference executes Class 1 deterministic validation with zero mutation and zero AI dependency.
func (s *SecretReferenceService) ValidateSecretReference(
	ctx context.Context,
	auth AuthContext,
	req InspectSecretReferenceRequest,
) (*ValidateSecretReferenceResult, error) {
	proj, err := s.InspectSecretReference(ctx, auth, req)
	if err != nil {
		return nil, err
	}
	issues := make([]string, 0)
	usable := true
	switch proj.EffectiveState {
	case SecretRefStateActive:
	case SecretRefStateRotating:
		issues = append(issues, "reference is currently rotating; external outcome status="+string(proj.Reference.ExternalRotationStatus))
	case SecretRefStatePending:
		usable = false
		issues = append(issues, "reference is pending activation")
	case SecretRefStateExpired:
		usable = false
		issues = append(issues, "reference has expired")
	case SecretRefStateRevoked:
		usable = false
		issues = append(issues, "reference is revoked")
	}
	if strings.TrimSpace(proj.Reference.OpaqueLocator) == "" {
		usable = false
		issues = append(issues, "opaque_locator is missing")
	}
	return &ValidateSecretReferenceResult{
		RefID:                  proj.Reference.RefID,
		TenantID:               proj.Reference.TenantID,
		Valid:                  len(issues) == 0,
		UsableForBinding:       usable,
		EffectiveState:         proj.EffectiveState,
		IsExpired:              proj.IsExpired,
		Issues:                 issues,
		DeterministicValidated: true,
		MutationExecuted:       false,
		CorrelationID:          proj.CorrelationID,
		ValidatedAt:            proj.InspectedAt,
	}, nil
}

func validReferenceTransition(from, to SecretReferenceState) bool {
	if from == to {
		return false
	}
	switch from {
	case SecretRefStatePending:
		return to == SecretRefStateActive || to == SecretRefStateExpired || to == SecretRefStateRevoked
	case SecretRefStateActive:
		return to == SecretRefStateRotating || to == SecretRefStateExpired || to == SecretRefStateRevoked
	case SecretRefStateRotating:
		return to == SecretRefStateActive || to == SecretRefStateExpired || to == SecretRefStateRevoked
	case SecretRefStateExpired:
		return to == SecretRefStateRotating || to == SecretRefStateRevoked
	case SecretRefStateRevoked:
		return false
	default:
		return false
	}
}

func transitionActionName(from, to SecretReferenceState) (string, bool) {
	switch to {
	case SecretRefStateRotating:
		return "start-rotation", true
	case SecretRefStateActive:
		if from == SecretRefStateRotating {
			return "complete-rotation", true
		}
		return "activate-reference", false
	case SecretRefStateRevoked:
		return "revoke-reference", true
	case SecretRefStateExpired:
		return "expire-reference", false
	default:
		return "transition-reference", false
	}
}

// TransitionSecretReference applies a Class 2 administrative lifecycle transition to a Secret Reference.
// Reference rotation/revocation strictly updates Settings reference metadata and NEVER claims
// external credential rotation/revocation without an explicit observed external outcome.
func (s *SecretReferenceService) TransitionSecretReference(
	ctx context.Context,
	auth AuthContext,
	req TransitionSecretReferenceRequest,
) (*SecretReference, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()
	auditEnv := req.EnvironmentID

	recordDeny := func(action string, beforeState SecretReferenceState, beforeVer uint64, reason string, err error) (*SecretReference, error) {
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID:    corr,
			ActorPrincipalID: auth.PrincipalID,
			TenantID:         req.TenantID,
			EnvironmentID:    auditEnv,
			RefID:            req.RefID,
			Action:           action,
			Outcome:          "denied",
			Reason:           reason,
			BeforeState:      beforeState,
			BeforeVersion:    beforeVer,
			Timestamp:        now,
		})
		return nil, err
	}

	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return recordDeny("transition-reference", "", 0, "scope validation failed", err)
	}
	// Check offline and manage permission BEFORE store lookup to prevent pre-auth existence/env oracles (P1-1).
	if err := s.checkPreLookupAuth(auth); err != nil {
		return recordDeny("transition-reference", "", 0, err.Error(), err)
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return recordDeny("transition-reference", "", 0, "invalid ref_id", err)
	}
	if req.CorrelationID != "" && containsRawSecretMaterial(req.CorrelationID) {
		return recordDeny("transition-reference", "", 0, "raw secret rejected in correlation_id", ErrRawSecretRejected)
	}
	if !req.TargetState.IsValid() {
		return recordDeny("transition-reference", "", 0, "invalid target state", ErrInvalidState)
	}
	if req.ExpectedVersion == 0 {
		return recordDeny("transition-reference", "", 0, "expected_version is required", ErrVersionConflict)
	}
	if strings.TrimSpace(req.Reason) == "" || !validSafeText(req.Reason) {
		if containsRawSecretMaterial(req.Reason) {
			return recordDeny("transition-reference", "", 0, "raw secret rejected in reason", ErrRawSecretRejected)
		}
		return recordDeny("transition-reference", "", 0, "reason is required", fmt.Errorf("%w: reason", ErrInvalidIdentifier))
	}
	if req.NewOpaqueLocator != "" && !validSafeText(req.NewOpaqueLocator) {
		if containsRawSecretMaterial(req.NewOpaqueLocator) {
			return recordDeny("transition-reference", "", 0, "raw secret rejected in new_opaque_locator", ErrRawSecretRejected)
		}
		return recordDeny("transition-reference", "", 0, "invalid new_opaque_locator", fmt.Errorf("%w: new_opaque_locator", ErrInvalidIdentifier))
	}

	cur, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return recordDeny("transition-reference", "", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		auditEnv = cur.EnvironmentID
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny("transition-reference", cur.State, cur.Version, "cross-environment forbidden", ErrCrossEnvironment)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny("transition-reference", cur.State, cur.Version, "request environment mismatch", ErrCrossEnvironment)
		}
	}
	// Evaluate effective time-aware state so a time-expired pending/active ref cannot bypass expired -> active prohibition (P1-4),
	// while a ref explicitly in SecretRefStateRotating may complete rotating -> active (with SoD, step-up, and future ExpiresAt).
	effState, isExpired := s.effectiveStateAt(cur, now)
	transitionFrom := effState
	if cur.State == SecretRefStateRotating {
		transitionFrom = SecretRefStateRotating
	}
	action, requireStepUp := transitionActionName(transitionFrom, req.TargetState)
	if err := s.checkPolicyControls(ctx, auth, cur.TenantID, cur.EnvironmentID, cur.RefID, action, cur.CreatedBy, cur.UpdatedBy, req.Reason, requireStepUp); err != nil {
		return recordDeny(action, cur.State, cur.Version, err.Error(), err)
	}
	if cur.Version != req.ExpectedVersion {
		return recordDeny(action, cur.State, cur.Version, "stale expected_version", ErrVersionConflict)
	}
	// Allow persisting explicit expired state when stored state has not yet recorded time expiration.
	persistingTimeExpiry := isExpired && cur.State != SecretRefStateExpired && req.TargetState == SecretRefStateExpired
	if !persistingTimeExpiry && !validReferenceTransition(transitionFrom, req.TargetState) {
		return recordDeny(action, cur.State, cur.Version, fmt.Sprintf("transition %s -> %s is forbidden", transitionFrom, req.TargetState), ErrInvalidTransition)
	}
	if !req.NewExpiresAt.IsZero() && !req.NewExpiresAt.After(now) {
		return recordDeny(action, cur.State, cur.Version, "new_expires_at must be in the future", ErrInvalidTimestamp)
	}

	next := cur.Clone()
	next.Version = cur.Version + 1
	next.State = req.TargetState
	next.UpdatedBy = auth.PrincipalID
	next.UpdatedAt = now
	if strings.TrimSpace(req.NewOpaqueLocator) != "" {
		next.OpaqueLocator = strings.TrimSpace(req.NewOpaqueLocator)
	}
	if !req.NewExpiresAt.IsZero() {
		next.ExpiresAt = req.NewExpiresAt.UTC()
	}
	// Never persist State: active with an already-expired timestamp (P1-4).
	if next.State == SecretRefStateActive && !next.ExpiresAt.IsZero() && !next.ExpiresAt.After(now) {
		return recordDeny(action, cur.State, cur.Version, "cannot activate reference with expired expires_at", ErrInvalidTimestamp)
	}

	switch req.TargetState {
	case SecretRefStateRotating:
		// Rotating the administrative reference NEVER implies Settings replaced an external secret.
		next.ExternalRotationStatus = ExternalOpStatusPending
	case SecretRefStateActive:
		if cur.State == SecretRefStateRotating {
			next.RotatedAt = now
			if next.ExternalRotationStatus != ExternalOpStatusObservedSuccess {
				next.ExternalRotationStatus = ExternalOpStatusUnknown
			}
		}
	case SecretRefStateRevoked:
		next.RevokedAt = now
		next.RevocationReason = strings.TrimSpace(req.Reason)
		// Revoking the administrative reference NEVER implies an external credential was revoked.
		if next.ExternalRevocationStatus != ExternalOpStatusObservedSuccess {
			next.ExternalRevocationStatus = ExternalOpStatusUnknown
		}
	}
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:%s:%s->%s:%s:%s", next.Version, action, cur.State, next.State, auth.PrincipalID, corr))

	auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
		CorrelationID:    corr,
		ActorPrincipalID: auth.PrincipalID,
		TenantID:         next.TenantID,
		EnvironmentID:    next.EnvironmentID,
		RefID:            next.RefID,
		Action:           action,
		Outcome:          "allowed",
		Reason:           strings.TrimSpace(req.Reason),
		BeforeState:      cur.State,
		AfterState:       next.State,
		BeforeVersion:    cur.Version,
		AfterVersion:     next.Version,
		Timestamp:        now,
	})
	if err := s.store.CompareAndSwapWithAudit(ctx, req.ExpectedVersion, next, auditEv); err != nil {
		return recordDeny(action, cur.State, cur.Version, err.Error(), err)
	}
	return next.Clone(), nil
}

// PrepareExternalOperationHandoff prepares an opaque handoff to a canonical external technical
// owner for underlying secret rotation or revocation (CAP-SET-009 §16, §17, §25).
// When no canonical external technical owner is assigned, Settings explicitly blocks execution
// instead of fabricating a Vault/KMS/HSM call.
func (s *SecretReferenceService) PrepareExternalOperationHandoff(
	ctx context.Context,
	auth AuthContext,
	req ExternalOperationHandoffRequest,
) (*ExternalOperationHandoff, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()
	auditEnv := req.EnvironmentID
	action := "external-handoff"
	if req.Operation == "rotate-underlying-secret" || req.Operation == "revoke-underlying-credential" {
		action = "external-handoff:" + req.Operation
	}
	recordDeny := func(beforeState SecretReferenceState, beforeVer uint64, reason string, err error) (*ExternalOperationHandoff, error) {
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID:    corr,
			ActorPrincipalID: auth.PrincipalID,
			TenantID:         req.TenantID,
			EnvironmentID:    auditEnv,
			RefID:            req.RefID,
			Action:           action,
			Outcome:          "denied",
			Reason:           reason,
			BeforeState:      beforeState,
			BeforeVersion:    beforeVer,
			Timestamp:        now,
		})
		return nil, err
	}

	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return recordDeny("", 0, "scope validation failed", err)
	}
	if err := s.checkPreLookupAuth(auth); err != nil {
		return recordDeny("", 0, err.Error(), err)
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return recordDeny("", 0, "invalid ref_id", err)
	}
	if req.CorrelationID != "" && containsRawSecretMaterial(req.CorrelationID) {
		return recordDeny("", 0, "raw secret rejected in correlation_id", ErrRawSecretRejected)
	}
	if req.Operation != "rotate-underlying-secret" && req.Operation != "revoke-underlying-credential" {
		return recordDeny("", 0, "unsupported external operation", fmt.Errorf("%w: unsupported external operation", ErrInvalidIdentifier))
	}
	if strings.TrimSpace(req.Reason) == "" || !validSafeText(req.Reason) {
		if containsRawSecretMaterial(req.Reason) {
			return recordDeny("", 0, "raw secret rejected in reason", ErrRawSecretRejected)
		}
		return recordDeny("", 0, "invalid reason", fmt.Errorf("%w: reason", ErrInvalidIdentifier))
	}
	constraints := make([]string, 0, len(req.Constraints))
	for _, c := range req.Constraints {
		if !validSafeText(c) {
			if containsRawSecretMaterial(c) {
				return recordDeny("", 0, "raw secret rejected in constraints", ErrRawSecretRejected)
			}
			return recordDeny("", 0, "invalid constraints", fmt.Errorf("%w: constraints", ErrInvalidIdentifier))
		}
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			constraints = append(constraints, trimmed)
		}
	}
	if req.TargetTechnicalOwner != "" {
		if err := validateIdentifierOrSecret(req.TargetTechnicalOwner, "target_technical_owner"); err != nil {
			return recordDeny("", 0, "invalid target_technical_owner", err)
		}
	}

	cur, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return recordDeny("", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		auditEnv = cur.EnvironmentID
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny(cur.State, cur.Version, "cross-environment forbidden", ErrCrossEnvironment)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny(cur.State, cur.Version, "request environment mismatch", ErrCrossEnvironment)
		}
	}
	// Run SoD/step-up/OPEN-013 controls BEFORE checking revoked state to avoid pre-control state oracle (P1-1).
	if err := s.checkPolicyControls(ctx, auth, cur.TenantID, cur.EnvironmentID, cur.RefID, action, cur.CreatedBy, cur.UpdatedBy, req.Reason, true); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	if cur.State == SecretRefStateRevoked && req.Operation == "rotate-underlying-secret" {
		return recordDeny(cur.State, cur.Version, "cannot rotate revoked secret reference", fmt.Errorf("%w: cannot prepare rotation handoff for revoked secret reference", ErrInvalidTransition))
	}

	handoff := &ExternalOperationHandoff{
		HandoffID:           s.nextID("hnd-set009"),
		RefID:               cur.RefID,
		TenantID:            cur.TenantID,
		EnvironmentID:       cur.EnvironmentID,
		ReferenceVersion:    cur.Version,
		Operation:           req.Operation,
		ActorPrincipalID:    auth.PrincipalID,
		Constraints:         constraints,
		CorrelationID:       corr,
		PreparedAt:          now,
		ExecutedBySettings:  false,
		OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	if strings.TrimSpace(req.TargetTechnicalOwner) == "" {
		handoff.Status = "blocked-no-canonical-owner"
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: cur.TenantID, EnvironmentID: cur.EnvironmentID,
			RefID: cur.RefID, Action: action, Outcome: "denied",
			Reason: "no canonical external technical owner assigned", BeforeState: cur.State, BeforeVersion: cur.Version, Timestamp: now,
		})
		return handoff, ErrExternalOwnerUnassigned
	}
	handoff.TargetTechnicalOwner = req.TargetTechnicalOwner
	handoff.Status = "handoff-prepared"
	s.emitAudit(ctx, AdministrativeAuditEvent{
		CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: cur.TenantID, EnvironmentID: cur.EnvironmentID,
		RefID: cur.RefID, Action: action, Outcome: "allowed",
		Reason: "handoff prepared for " + req.TargetTechnicalOwner, BeforeState: cur.State, AfterState: cur.State,
		BeforeVersion: cur.Version, AfterVersion: cur.Version, Timestamp: now,
	})
	return handoff, nil
}

// RecordObservedExternalOutcome projects a genuinely observed external operation result
// reported by a canonical technical owner without accepting or storing any secret material.
func (s *SecretReferenceService) RecordObservedExternalOutcome(
	ctx context.Context,
	auth AuthContext,
	req RecordObservedExternalOutcomeRequest,
) (*SecretReference, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()
	auditEnv := req.EnvironmentID

	recordDeny := func(beforeState SecretReferenceState, beforeVer uint64, reason string, err error) (*SecretReference, error) {
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID:    corr,
			ActorPrincipalID: auth.PrincipalID,
			TenantID:         req.TenantID,
			EnvironmentID:    auditEnv,
			RefID:            req.RefID,
			Action:           "record-external-outcome",
			Outcome:          "denied",
			Reason:           reason,
			BeforeState:      beforeState,
			BeforeVersion:    beforeVer,
			Timestamp:        now,
		})
		return nil, err
	}

	if err := validateCallerScope(auth, req.TenantID, req.EnvironmentID); err != nil {
		return recordDeny("", 0, "scope validation failed", err)
	}
	if err := s.checkPreLookupAuth(auth); err != nil {
		return recordDeny("", 0, err.Error(), err)
	}
	if err := validateIdentifierOrSecret(req.RefID, "ref_id"); err != nil {
		return recordDeny("", 0, "invalid ref_id", err)
	}
	if err := validateIdentifierOrSecret(req.HandoffID, "handoff_id"); err != nil {
		return recordDeny("", 0, "invalid handoff_id", err)
	}
	if err := validateIdentifierOrSecret(req.TechnicalOwner, "technical_owner"); err != nil {
		return recordDeny("", 0, "invalid technical_owner", err)
	}
	if req.CorrelationID != "" && containsRawSecretMaterial(req.CorrelationID) {
		return recordDeny("", 0, "raw secret rejected in correlation_id", ErrRawSecretRejected)
	}
	if req.Operation != "rotate-underlying-secret" && req.Operation != "revoke-underlying-credential" {
		return recordDeny("", 0, "unsupported operation", fmt.Errorf("%w: unsupported operation", ErrInvalidIdentifier))
	}
	if req.Result != "success" && req.Result != "error" {
		return recordDeny("", 0, "invalid outcome result", fmt.Errorf("%w: outcome result must be success or error", ErrInvalidState))
	}
	if strings.TrimSpace(req.Summary) == "" || !validSafeText(req.Summary) {
		if containsRawSecretMaterial(req.Summary) {
			return recordDeny("", 0, "raw secret rejected in summary", ErrRawSecretRejected)
		}
		return recordDeny("", 0, "invalid summary", fmt.Errorf("%w: summary", ErrInvalidIdentifier))
	}
	if req.ObservedAt.IsZero() || req.ObservedAt.After(now.Add(1*time.Minute)) {
		return recordDeny("", 0, "invalid observed_at timestamp", ErrInvalidTimestamp)
	}

	cur, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return recordDeny("", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		auditEnv = cur.EnvironmentID
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny(cur.State, cur.Version, "cross-environment forbidden", ErrCrossEnvironment)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny(cur.State, cur.Version, "request environment mismatch", ErrCrossEnvironment)
		}
	}
	if err := s.checkPolicyControls(ctx, auth, cur.TenantID, cur.EnvironmentID, cur.RefID, "record-external-outcome", cur.CreatedBy, cur.UpdatedBy, req.Summary, false); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	if req.Operation == "rotate-underlying-secret" && (cur.State == SecretRefStatePending || cur.State == SecretRefStateRevoked) {
		return recordDeny(cur.State, cur.Version, "rotation outcome invalid for pending or revoked reference", fmt.Errorf("%w: cannot record rotation outcome for %s secret reference", ErrInvalidTransition, cur.State))
	}
	if cur.Version != req.ExpectedVersion {
		return recordDeny(cur.State, cur.Version, "stale expected_version", ErrVersionConflict)
	}

	outcome := &ObservedExternalOutcome{
		OutcomeID:      s.nextID("out-set009"),
		HandoffID:      req.HandoffID,
		RefID:          cur.RefID,
		TenantID:       cur.TenantID,
		TechnicalOwner: req.TechnicalOwner,
		Operation:      req.Operation,
		Result:         req.Result,
		Summary:        strings.TrimSpace(req.Summary),
		CorrelationID:  corr,
		ObservedAt:     req.ObservedAt.UTC(),
		RecordedBy:     auth.PrincipalID,
	}
	next := cur.Clone()
	next.Version = cur.Version + 1
	next.UpdatedBy = auth.PrincipalID
	next.UpdatedAt = now
	next.LastObservedExternalOutcome = outcome
	status := ExternalOpStatusObservedError
	if req.Result == "success" {
		status = ExternalOpStatusObservedSuccess
	}
	if req.Operation == "rotate-underlying-secret" {
		next.ExternalRotationStatus = status
	} else {
		next.ExternalRevocationStatus = status
	}
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:external-outcome:%s:%s:%s:%s", next.Version, req.Operation, req.Result, req.TechnicalOwner, corr))

	auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
		CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: next.TenantID, EnvironmentID: next.EnvironmentID,
		RefID: next.RefID, Action: "record-external-outcome", Outcome: "allowed",
		Reason: outcome.Summary, BeforeState: cur.State, AfterState: next.State,
		BeforeVersion: cur.Version, AfterVersion: next.Version, Timestamp: now,
	})
	if err := s.store.CompareAndSwapWithAudit(ctx, req.ExpectedVersion, next, auditEv); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	return next.Clone(), nil
}

// ResolveSecretReferenceForConsumer enforces the Settings/Security reference boundary for
// authorized consumers (Studio CAP-STD-004/015, Endpoint, Integration). It never returns
// a raw secret value and fails closed on cross-tenant, cross-environment, unscoped caller,
// revoked, expired, pending, secret-type-mismatched, or unauthorized consumer requests.
func (s *SecretReferenceService) ResolveSecretReferenceForConsumer(
	ctx context.Context,
	req ConsumerSecretCheckRequest,
) (ConsumerSecretCheckResult, error) {
	failClosed := func(reason string) ConsumerSecretCheckResult {
		return ConsumerSecretCheckResult{
			Exists:      false,
			Authorized:  false,
			Owner:       CanonicalOwnerSettings,
			MaskedValue: MaskedSecretMarker,
			Reason:      reason,
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return failClosed("context cancelled"), ctx.Err()
	}
	if !validIdentifier(req.CallerPrincipalID) || !validIdentifier(req.ConsumerProduct) || !validIdentifier(req.RefID) {
		return failClosed("invalid consumer secret check request"), nil
	}
	if strings.TrimSpace(req.TenantID) == "" || strings.TrimSpace(req.CallerTenantID) == "" {
		return failClosed("missing tenant scope"), nil
	}
	if isWildcardScope(req.TenantID) || isWildcardScope(req.CallerTenantID) || !validIdentifier(req.TenantID) || !validIdentifier(req.CallerTenantID) {
		return failClosed("invalid or wildcard tenant scope"), nil
	}
	if req.TenantID != req.CallerTenantID {
		return failClosed("cross-tenant secret reference access denied"), nil
	}
	if req.EnvironmentID != "" && (isWildcardScope(req.EnvironmentID) || !validIdentifier(req.EnvironmentID)) {
		return failClosed("invalid environment scope"), nil
	}
	if req.CallerEnvironmentID != "" && (isWildcardScope(req.CallerEnvironmentID) || !validIdentifier(req.CallerEnvironmentID)) {
		return failClosed("invalid caller environment scope"), nil
	}
	for _, ae := range req.CallerAuthorizedEnvironments {
		if isWildcardScope(ae) || !validIdentifier(ae) {
			return failClosed("invalid caller authorized environment scope"), nil
		}
	}
	if req.CallerEnvironmentID != "" && len(req.CallerAuthorizedEnvironments) > 0 && !containsExact(req.CallerAuthorizedEnvironments, req.CallerEnvironmentID) {
		return failClosed("caller active environment is not authorized"), nil
	}
	if req.EnvironmentID != "" && req.CallerEnvironmentID != "" && req.EnvironmentID != req.CallerEnvironmentID {
		return failClosed("caller environment mismatch"), nil
	}

	ref, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return failClosed("secret reference not found"), nil
	}
	if ref.TenantID != req.TenantID {
		return failClosed("cross-tenant secret reference access denied"), nil
	}
	// Fail closed for environment-scoped references: caller must prove explicit environment authority (P1-3).
	if ref.EnvironmentID != "" {
		if req.EnvironmentID != "" && req.EnvironmentID != ref.EnvironmentID {
			return failClosed("secret reference environment scope mismatch"), nil
		}
		if req.CallerEnvironmentID != "" {
			if req.CallerEnvironmentID != ref.EnvironmentID {
				return failClosed("caller environment scope mismatch"), nil
			}
			if len(req.CallerAuthorizedEnvironments) > 0 && !containsExact(req.CallerAuthorizedEnvironments, ref.EnvironmentID) {
				return failClosed("caller environment scope unauthorized"), nil
			}
		} else {
			if len(req.CallerAuthorizedEnvironments) == 0 || !containsExact(req.CallerAuthorizedEnvironments, ref.EnvironmentID) {
				return failClosed("unscoped caller cannot access environment-scoped secret reference"), nil
			}
		}
	}

	// Check AllowedConsumers BEFORE populating lifecycle/type/env metadata to avoid unauthorized consumer metadata leaks (P2-2).
	if len(ref.AllowedConsumers) > 0 && !containsExact(ref.AllowedConsumers, req.ConsumerProduct) {
		return ConsumerSecretCheckResult{
			Exists:      true,
			Authorized:  false,
			Owner:       CanonicalOwnerSettings,
			MaskedValue: MaskedSecretMarker,
			Reason:      "consumer product is not authorized for this secret reference",
		}, nil
	}

	effState, expired := s.effectiveStateAt(ref, s.now().UTC())
	res := ConsumerSecretCheckResult{
		Exists:         true,
		Authorized:     false,
		Revoked:        effState == SecretRefStateRevoked,
		Expired:        expired,
		EffectiveState: effState,
		TenantID:       ref.TenantID,
		EnvironmentID:  ref.EnvironmentID,
		SecretType:     ref.SecretType,
		Owner:          CanonicalOwnerSettings,
		MaskedValue:    MaskedSecretMarker,
	}

	if req.ExpectedSecretType != "" && ref.SecretType != req.ExpectedSecretType {
		res.Reason = "secret reference type mismatch"
		return res, nil
	}
	if req.RequiredScope != "" {
		if !containsExact(ref.AllowedScopes, req.RequiredScope) && ref.AccessPolicyRef != req.RequiredScope {
			res.Reason = "secret reference does not satisfy required scope"
			return res, nil
		}
	}
	if res.Revoked {
		res.Reason = "secret reference is revoked"
		return res, nil
	}
	if res.Expired {
		res.Reason = "secret reference is expired"
		return res, nil
	}
	if effState == SecretRefStatePending {
		res.Reason = "secret reference is pending activation"
		return res, nil
	}
	res.Authorized = true
	return res, nil
}

// ListSecretReferences lists non-secret references visible within the caller's tenant and environment scope.
func (s *SecretReferenceService) ListSecretReferences(
	ctx context.Context,
	auth AuthContext,
	tenantID string,
) ([]*SecretReferenceProjection, error) {
	now := s.now().UTC()
	if err := validateCallerScope(auth, tenantID, ""); err != nil {
		return nil, err
	}
	if !auth.CanReadSecretReference() {
		return nil, ErrPermissionDenied
	}
	refs, err := s.store.List(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]*SecretReferenceProjection, 0, len(refs))
	for _, ref := range refs {
		if ref.EnvironmentID != "" {
			if err := validateCallerScope(auth, ref.TenantID, ref.EnvironmentID); err != nil {
				continue
			}
		}
		eff, expired := s.effectiveStateAt(ref, now)
		out = append(out, &SecretReferenceProjection{
			Reference:       ref.Clone(),
			EffectiveState:  eff,
			IsExpired:       expired,
			IsStale:         expired || eff == SecretRefStateRotating,
			ValueExposed:    false,
			MaskedValue:     MaskedSecretMarker,
			Owner:           CanonicalOwnerSettings,
			InspectedAt:     now,
			OfflineReadOnly: auth.Offline,
		})
	}
	return out, nil
}

// ListAuditEvents retrieves immutable SET-AUD-001 audit events scoped strictly to the caller's
// tenant AND authorized environment (P1-2).
func (s *SecretReferenceService) ListAuditEvents(
	ctx context.Context,
	auth AuthContext,
	tenantID, refID string,
) ([]AdministrativeAuditEvent, error) {
	if err := validateCallerScope(auth, tenantID, ""); err != nil {
		return nil, err
	}
	if !auth.CanReadSecretReference() {
		return nil, ErrPermissionDenied
	}
	if refID != "" {
		if err := validateIdentifierOrSecret(refID, "ref_id"); err != nil {
			return nil, err
		}
		if ref, err := s.store.Get(ctx, tenantID, refID); err == nil && ref.EnvironmentID != "" {
			if err := validateCallerScope(auth, ref.TenantID, ref.EnvironmentID); err != nil {
				return nil, ErrCrossEnvironment
			}
		}
	}
	raw, err := s.store.ListAudit(ctx, tenantID, refID)
	if err != nil {
		return nil, err
	}
	out := make([]AdministrativeAuditEvent, 0, len(raw))
	for _, ev := range raw {
		if ev.EnvironmentID != "" && ev.EnvironmentID != "[REDACTED]" {
			if err := validateCallerScope(auth, ev.TenantID, ev.EnvironmentID); err != nil {
				continue
			}
		}
		out = append(out, ev)
	}
	return out, nil
}
