package platformsettings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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

// ExternalOperationHandoffRequest requests a durable handoff to an external canonical technical
// owner for underlying secret rotation or external credential revocation (CAP-SET-009 §16, §17, §25; SET-02).
type ExternalOperationHandoffRequest struct {
	TenantID             string    `json:"tenant_id"`
	EnvironmentID        string    `json:"environment_id,omitempty"`
	RefID                string    `json:"ref_id"`
	Operation            string    `json:"operation"` // "rotate-underlying-secret" | "revoke-underlying-credential"
	TargetTechnicalOwner string    `json:"target_technical_owner,omitempty"`
	Constraints          []string  `json:"constraints,omitempty"`
	Reason               string    `json:"reason"`
	ExpiresAt            time.Time `json:"expires_at,omitempty"`
	IdempotencyKey       string    `json:"idempotency_key,omitempty"`
	CorrelationID        string    `json:"correlation_id,omitempty"`
}

// RecordObservedExternalOutcomeRequest records a real observed outcome from an authenticated external technical owner (SET-02).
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
	EvidenceRef     string    `json:"evidence_ref,omitempty"`
	IdempotencyKey  string    `json:"idempotency_key,omitempty"`
	ObservedAt      time.Time `json:"observed_at"`
	CorrelationID   string    `json:"correlation_id,omitempty"`
}

// AuthenticatedConsumerContext carries server-verified consumer identity, tenant/environment scope,
// product, and requested action across the Settings/Security secret reference boundary (SET-06).
type AuthenticatedConsumerContext struct {
	PrincipalID                    string
	TenantID                       string
	EnvironmentID                  string
	AuthorizedTenants              []string
	AuthorizedEnvironments         []string
	ExplicitAuthorizedTenants      bool
	ExplicitAuthorizedEnvironments bool
	ConsumerProduct                string
	Action                         string
}

type authenticatedConsumerCtxKey struct{}

// WithAuthenticatedConsumerContext attaches server-verified consumer identity to ctx (SET-06).
// Non-nil empty AuthorizedTenants / AuthorizedEnvironments slices are preserved as non-nil empty
// and set ExplicitAuthorizedTenants / ExplicitAuthorizedEnvironments so empty scopes always fail closed (Codex P1).
func WithAuthenticatedConsumerContext(ctx context.Context, consumer AuthenticatedConsumerContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	cp := consumer
	if consumer.AuthorizedTenants != nil {
		cp.ExplicitAuthorizedTenants = true
		cp.AuthorizedTenants = make([]string, len(consumer.AuthorizedTenants))
		copy(cp.AuthorizedTenants, consumer.AuthorizedTenants)
	}
	if consumer.AuthorizedEnvironments != nil {
		cp.ExplicitAuthorizedEnvironments = true
		cp.AuthorizedEnvironments = make([]string, len(consumer.AuthorizedEnvironments))
		copy(cp.AuthorizedEnvironments, consumer.AuthorizedEnvironments)
	}
	return context.WithValue(ctx, authenticatedConsumerCtxKey{}, cp)
}

// AuthenticatedConsumerFromContext extracts server-verified consumer identity from ctx.
func AuthenticatedConsumerFromContext(ctx context.Context) (AuthenticatedConsumerContext, bool) {
	if ctx == nil {
		return AuthenticatedConsumerContext{}, false
	}
	v, ok := ctx.Value(authenticatedConsumerCtxKey{}).(AuthenticatedConsumerContext)
	return v, ok
}

// ConsumerAccessPolicy evaluates whether an authenticated consumer is genuinely authorized
// under ref.AccessPolicyRef and req.RequiredScope (SET-06).
type ConsumerAccessPolicy interface {
	AuthorizeConsumerSecretAccess(ctx context.Context, consumer AuthenticatedConsumerContext, ref *SecretReference, req ConsumerSecretCheckRequest) (bool, string, error)
}

type consumerPolicyKey struct {
	tenantID        string
	envID           string
	consumerProduct string
	policyRef       string
	scope           string
	action          string
}

// DefaultConsumerAccessPolicy is a first-party, fail-closed server-side policy evaluator for
// SecretReference.AccessPolicyRef and ConsumerSecretCheckRequest.RequiredScope (SET-06).
type DefaultConsumerAccessPolicy struct {
	mu      sync.RWMutex
	allowed map[consumerPolicyKey]bool
}

// NewDefaultConsumerAccessPolicy constructs a fail-closed DefaultConsumerAccessPolicy.
func NewDefaultConsumerAccessPolicy() *DefaultConsumerAccessPolicy {
	return &DefaultConsumerAccessPolicy{allowed: make(map[consumerPolicyKey]bool)}
}

// Allow grants an explicit non-wildcard (tenant, env, consumerProduct, policyRef, scope, action) tuple.
func (p *DefaultConsumerAccessPolicy) Allow(tenantID, envID, consumerProduct, policyRef, scope, action string) {
	if p == nil || !validIdentifier(tenantID) || isWildcardScope(tenantID) ||
		!validIdentifier(consumerProduct) || isWildcardScope(consumerProduct) {
		return
	}
	if envID != "" && (!validIdentifier(envID) || isWildcardScope(envID)) {
		return
	}
	if policyRef != "" && (!validSafeText(policyRef) || isWildcardScope(policyRef)) {
		return
	}
	if scope != "" && (!validIdentifier(scope) || isWildcardScope(scope)) {
		return
	}
	if action != "" && (!validIdentifier(action) || isWildcardScope(action)) {
		return
	}
	p.mu.Lock()
	p.allowed[consumerPolicyKey{
		tenantID:        tenantID,
		envID:           envID,
		consumerProduct: consumerProduct,
		policyRef:       policyRef,
		scope:           scope,
		action:          action,
	}] = true
	p.mu.Unlock()
}

// Revoke immediately revokes a previously granted consumer secret policy tuple.
func (p *DefaultConsumerAccessPolicy) Revoke(tenantID, envID, consumerProduct, policyRef, scope, action string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.allowed, consumerPolicyKey{
		tenantID:        tenantID,
		envID:           envID,
		consumerProduct: consumerProduct,
		policyRef:       policyRef,
		scope:           scope,
		action:          action,
	})
	p.mu.Unlock()
}

// AuthorizeConsumerSecretAccess evaluates policy authorization fail-closed (SET-06).
func (p *DefaultConsumerAccessPolicy) AuthorizeConsumerSecretAccess(
	ctx context.Context,
	consumer AuthenticatedConsumerContext,
	ref *SecretReference,
	req ConsumerSecretCheckRequest,
) (bool, string, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || ref == nil {
		return false, "consumer secret policy unavailable", ErrPermissionDenied
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = strings.TrimSpace(consumer.Action)
	}
	p.mu.RLock()
	ok := p.allowed[consumerPolicyKey{
		tenantID:        ref.TenantID,
		envID:           ref.EnvironmentID,
		consumerProduct: consumer.ConsumerProduct,
		policyRef:       ref.AccessPolicyRef,
		scope:           req.RequiredScope,
		action:          action,
	}]
	p.mu.RUnlock()
	if !ok {
		return false, "consumer secret access policy denied", nil
	}
	return true, "", nil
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
	Action                       string   `json:"action,omitempty"`
	ExpectedVersion              uint64   `json:"expected_version,omitempty"`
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
	Version        uint64               `json:"version,omitempty"`
	ExpiresAt      time.Time            `json:"expires_at,omitempty"`
	Owner          string               `json:"owner"` // Always "Settings"
	MaskedValue    string               `json:"masked_value"`
	Reason         string               `json:"reason,omitempty"`
}

// SecretReferenceService implements CAP-SET-009 Secret Reference administrative lifecycle,
// rotation/revocation handoff boundaries, immutable audit provenance, and consumer verification.
// Governed Class-2 mutations fail CLOSED unless sodPolicy, stepUpPolicy (when required),
// and governanceGate are explicitly configured and return positive decisions (SET-01).
type SecretReferenceService struct {
	store              SecretReferenceStore
	now                func() time.Time
	sodPolicy          SoDPolicy
	stepUpPolicy       StepUpPolicy
	governanceGate     Class2GovernanceGate
	consumerPolicy     ConsumerAccessPolicy
	technicalOwnerAuth TechnicalOwnerAuthorizer
	handoffTTL         time.Duration
	seq                uint64
}

// NewSecretReferenceService creates a CAP-SET-009 service backed by the given store.
// Class-2 mutations fail closed until SoDPolicy, StepUpPolicy, and Class2GovernanceGate are configured (SET-01).
// Recording observed external outcomes fails closed until TechnicalOwnerAuthorizer is configured (SET-02).
func NewSecretReferenceService(store SecretReferenceStore) *SecretReferenceService {
	if store == nil {
		store = NewInMemorySecretReferenceStore()
	}
	return &SecretReferenceService{
		store:      store,
		now:        func() time.Time { return time.Now().UTC() },
		handoffTTL: 24 * time.Hour,
	}
}

// WithTechnicalOwnerAuthorizer attaches a server-side technical owner authorizer for SET-02 handoff outcomes.
func (s *SecretReferenceService) WithTechnicalOwnerAuthorizer(authz TechnicalOwnerAuthorizer) *SecretReferenceService {
	s.technicalOwnerAuth = authz
	return s
}

// WithHandoffTTL configures the default expiration duration for prepared external handoffs.
func (s *SecretReferenceService) WithHandoffTTL(ttl time.Duration) *SecretReferenceService {
	if ttl > 0 {
		s.handoffTTL = ttl
	}
	return s
}

// WithConsumerAccessPolicy attaches a server-side policy evaluator for consumer secret resolution (SET-06).
func (s *SecretReferenceService) WithConsumerAccessPolicy(policy ConsumerAccessPolicy) *SecretReferenceService {
	s.consumerPolicy = policy
	return s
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
	return generateRestartSafeID(prefix, &s.seq)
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
	// SET-01: Fail CLOSED when any required governance/SoD/step-up policy dependency is absent.
	if s.sodPolicy == nil {
		return fmt.Errorf("%w: separation of duties policy is not configured", ErrSoDViolation)
	}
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
	if requireStepUp {
		if s.stepUpPolicy == nil {
			return fmt.Errorf("%w: step-up authentication policy is not configured", ErrStepUpRequired)
		}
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
	if s.governanceGate == nil {
		return fmt.Errorf("%w: OPEN-013 Class-2 governance gate is not configured", ErrGovernancePolicyBlocked)
	}
	allowed, msg, err = s.governanceGate.EvaluateClass2Authority(ctx, Class2GovernanceRequest{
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
			Action:           ActionSecretRegister,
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

	if err := s.checkPolicyControls(ctx, auth, req.TenantID, req.EnvironmentID, req.RefID, ActionSecretRegister, "", "", req.Reason, false); err != nil {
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
		Action:           ActionSecretRegister,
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
		// SET-07: Return uniform ErrNotFound across unauthorized environments to prevent existence oracles.
		if err := validateCallerScope(auth, ref.TenantID, ref.EnvironmentID); err != nil {
			return nil, ErrNotFound
		}
		if req.EnvironmentID != "" && req.EnvironmentID != ref.EnvironmentID {
			return nil, ErrNotFound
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
		return ActionSecretStartRotation, true
	case SecretRefStateActive:
		if from == SecretRefStateRotating {
			return ActionSecretCompleteRotation, true
		}
		return ActionSecretActivate, false
	case SecretRefStateRevoked:
		return ActionSecretRevoke, true
	case SecretRefStateExpired:
		return ActionSecretExpire, false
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
	if auditEnv == "" {
		auditEnv = auth.EnvironmentID
	}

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
		if errors.Is(err, ErrNotFound) {
			return recordDeny("transition-reference", "", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		return recordDeny("transition-reference", "", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		// SET-07: Return uniform ErrNotFound and do NOT record target state/version/environment in audit on cross-env denial.
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny("transition-reference", "", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny("transition-reference", "", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		auditEnv = cur.EnvironmentID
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
	if auditEnv == "" {
		auditEnv = auth.EnvironmentID
	}
	action := "external-handoff"
	switch req.Operation {
	case "rotate-underlying-secret":
		action = ActionSecretExternalRotate
	case "revoke-underlying-credential":
		action = ActionSecretExternalRevoke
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
	if req.IdempotencyKey != "" {
		if err := validateIdentifierOrSecret(req.IdempotencyKey, "idempotency_key"); err != nil {
			return recordDeny("", 0, "invalid idempotency_key", err)
		}
	}
	if !req.ExpiresAt.IsZero() && !req.ExpiresAt.After(now) {
		return recordDeny("", 0, "handoff expires_at must be in the future", ErrInvalidTimestamp)
	}

	cur, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		return recordDeny("", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		// SET-07: Uniform anti-oracle response without leaking target state/version/env.
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		auditEnv = cur.EnvironmentID
	}
	// Run SoD/step-up/OPEN-013 controls BEFORE checking revoked state to avoid pre-control state oracle (P1-1).
	if err := s.checkPolicyControls(ctx, auth, cur.TenantID, cur.EnvironmentID, cur.RefID, action, cur.CreatedBy, cur.UpdatedBy, req.Reason, true); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	if cur.State == SecretRefStateRevoked && req.Operation == "rotate-underlying-secret" {
		return recordDeny(cur.State, cur.Version, "cannot rotate revoked secret reference", fmt.Errorf("%w: cannot prepare rotation handoff for revoked secret reference", ErrInvalidTransition))
	}

	// SET-02: Idempotent handoff preparation when IdempotencyKey is supplied.
	// Codex P2: preserve ErrExternalOwnerUnassigned whenever replaying a blocked-no-canonical-owner handoff.
	replayExistingHandoff := func(existingHandoff *ExternalOperationHandoff) (*ExternalOperationHandoff, error) {
		if existingHandoff.RefID == cur.RefID &&
			existingHandoff.EnvironmentID == cur.EnvironmentID &&
			existingHandoff.Operation == req.Operation &&
			existingHandoff.TargetTechnicalOwner == strings.TrimSpace(req.TargetTechnicalOwner) {
			if existingHandoff.Status == HandoffStatusBlockedNoOwner {
				return existingHandoff.Clone(), ErrExternalOwnerUnassigned
			}
			return existingHandoff.Clone(), nil
		}
		return recordDeny(cur.State, cur.Version, "conflicting idempotency_key reuse", ErrAlreadyExists)
	}
	if req.IdempotencyKey != "" {
		existingHandoff, lookupErr := s.store.GetHandoffByIdempotencyKey(ctx, cur.TenantID, req.IdempotencyKey)
		if lookupErr == nil && existingHandoff != nil {
			return replayExistingHandoff(existingHandoff)
		}
		if lookupErr != nil && !errors.Is(lookupErr, ErrHandoffNotFound) {
			return recordDeny(cur.State, cur.Version, lookupErr.Error(), lookupErr)
		}
	}

	ttl := s.handoffTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	expiresAt := req.ExpiresAt.UTC()
	if req.ExpiresAt.IsZero() {
		expiresAt = now.Add(ttl)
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
		IdempotencyKey:      req.IdempotencyKey,
		PreparedAt:          now,
		ExpiresAt:           expiresAt,
		ExecutedBySettings:  false,
		OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	if strings.TrimSpace(req.TargetTechnicalOwner) == "" {
		handoff.Status = HandoffStatusBlockedNoOwner
		auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
			CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: cur.TenantID, EnvironmentID: cur.EnvironmentID,
			RefID: cur.RefID, Action: action, Outcome: "denied",
			Reason: "no canonical external technical owner assigned", BeforeState: cur.State, BeforeVersion: cur.Version, Timestamp: now,
		})
		if err := s.store.SaveHandoffWithAudit(ctx, handoff, auditEv); err != nil {
			if req.IdempotencyKey != "" && errors.Is(err, ErrAlreadyExists) {
				if existingHandoff, lookupErr := s.store.GetHandoffByIdempotencyKey(ctx, cur.TenantID, req.IdempotencyKey); lookupErr == nil && existingHandoff != nil {
					return replayExistingHandoff(existingHandoff)
				}
			}
			return nil, fmt.Errorf("%w: %v", ErrAuditPersistenceFailed, err)
		}
		return handoff.Clone(), ErrExternalOwnerUnassigned
	}
	handoff.TargetTechnicalOwner = req.TargetTechnicalOwner
	handoff.Status = HandoffStatusPrepared
	auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
		CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: cur.TenantID, EnvironmentID: cur.EnvironmentID,
		RefID: cur.RefID, Action: action, Outcome: "allowed",
		Reason: "handoff prepared for " + req.TargetTechnicalOwner, BeforeState: cur.State, AfterState: cur.State,
		BeforeVersion: cur.Version, AfterVersion: cur.Version, Timestamp: now,
	})
	// SET-02: Never return a prepared handoff if durable persistence or mandatory audit fails!
	if err := s.store.SaveHandoffWithAudit(ctx, handoff, auditEv); err != nil {
		if req.IdempotencyKey != "" && errors.Is(err, ErrAlreadyExists) {
			if existingHandoff, lookupErr := s.store.GetHandoffByIdempotencyKey(ctx, cur.TenantID, req.IdempotencyKey); lookupErr == nil && existingHandoff != nil {
				return replayExistingHandoff(existingHandoff)
			}
		}
		return nil, fmt.Errorf("%w: %v", ErrAuditPersistenceFailed, err)
	}
	return handoff.Clone(), nil
}

// GetExternalOperationHandoff retrieves a durable external operation handoff scoped strictly to caller tenant/env.
func (s *SecretReferenceService) GetExternalOperationHandoff(
	ctx context.Context,
	auth AuthContext,
	tenantID, envID, handoffID string,
) (*ExternalOperationHandoff, error) {
	if err := validateCallerScope(auth, tenantID, envID); err != nil {
		return nil, err
	}
	if !auth.CanReadSecretReference() {
		return nil, ErrPermissionDenied
	}
	if err := validateIdentifierOrSecret(handoffID, "handoff_id"); err != nil {
		return nil, err
	}
	h, err := s.store.GetHandoff(ctx, tenantID, handoffID)
	if err != nil {
		return nil, err
	}
	if h.EnvironmentID != "" {
		if err := validateCallerScope(auth, h.TenantID, h.EnvironmentID); err != nil {
			return nil, ErrHandoffNotFound
		}
		if envID != "" && envID != h.EnvironmentID {
			return nil, ErrHandoffNotFound
		}
	}
	return h.Clone(), nil
}

// ListExternalOperationHandoffs lists durable handoffs visible within the caller's tenant and environment scope.
func (s *SecretReferenceService) ListExternalOperationHandoffs(
	ctx context.Context,
	auth AuthContext,
	tenantID, refID string,
) ([]*ExternalOperationHandoff, error) {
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
	}
	raw, err := s.store.ListHandoffs(ctx, tenantID, refID)
	if err != nil {
		return nil, err
	}
	out := make([]*ExternalOperationHandoff, 0, len(raw))
	for _, h := range raw {
		if h.EnvironmentID != "" {
			if err := validateCallerScope(auth, h.TenantID, h.EnvironmentID); err != nil {
				continue
			}
		}
		out = append(out, h.Clone())
	}
	return out, nil
}

// RecordObservedExternalOutcome projects a genuinely observed external operation result
// reported by a server-authenticated canonical technical owner against a persisted handoff (SET-02).
// Unauthenticated, unknown, expired, tampered, mismatched, or conflicting outcomes are rejected fail-closed.
func (s *SecretReferenceService) RecordObservedExternalOutcome(
	ctx context.Context,
	auth AuthContext,
	req RecordObservedExternalOutcomeRequest,
) (*SecretReference, error) {
	corr := s.normalizeCorrelation(req.CorrelationID)
	now := s.now().UTC()
	auditEnv := req.EnvironmentID
	if auditEnv == "" {
		auditEnv = auth.EnvironmentID
	}

	recordDeny := func(beforeState SecretReferenceState, beforeVer uint64, reason string, err error) (*SecretReference, error) {
		s.emitAudit(ctx, AdministrativeAuditEvent{
			CorrelationID:    corr,
			ActorPrincipalID: auth.PrincipalID,
			TenantID:         req.TenantID,
			EnvironmentID:    auditEnv,
			RefID:            req.RefID,
			Action:           ActionSecretRecordExternalOutcome,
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
	if req.EvidenceRef != "" && !validSafeText(req.EvidenceRef) {
		if containsRawSecretMaterial(req.EvidenceRef) {
			return recordDeny("", 0, "raw secret rejected in evidence_ref", ErrRawSecretRejected)
		}
		return recordDeny("", 0, "invalid evidence_ref", fmt.Errorf("%w: evidence_ref", ErrInvalidIdentifier))
	}
	if req.IdempotencyKey != "" {
		if err := validateIdentifierOrSecret(req.IdempotencyKey, "idempotency_key"); err != nil {
			return recordDeny("", 0, "invalid idempotency_key", err)
		}
	}
	if req.ObservedAt.IsZero() || req.ObservedAt.After(now.Add(1*time.Minute)) {
		return recordDeny("", 0, "invalid observed_at timestamp", ErrInvalidTimestamp)
	}

	cur, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		return recordDeny("", 0, err.Error(), err)
	}
	if cur.EnvironmentID != "" {
		// SET-07: Uniform anti-oracle response without leaking target state/version/env.
		if err := validateCallerScope(auth, cur.TenantID, cur.EnvironmentID); err != nil {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		if req.EnvironmentID != "" && req.EnvironmentID != cur.EnvironmentID {
			return recordDeny("", 0, "secret reference not found or unauthorized", ErrNotFound)
		}
		auditEnv = cur.EnvironmentID
	}
	if err := s.checkPolicyControls(ctx, auth, cur.TenantID, cur.EnvironmentID, cur.RefID, ActionSecretRecordExternalOutcome, cur.CreatedBy, cur.UpdatedBy, req.Summary, false); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}

	// SET-02: Require server-verified external technical owner identity on ctx AND configured authorizer.
	// Self-declared req.TechnicalOwner alone MUST NEVER authorize recording an external outcome!
	authOwner, hasOwner := AuthenticatedTechnicalOwnerFromContext(ctx)
	if !hasOwner || s.technicalOwnerAuth == nil {
		return recordDeny(cur.State, cur.Version, "authenticated external technical owner is required", ErrUnauthorizedTechnicalOwner)
	}
	if authOwner.OwnerID != req.TechnicalOwner {
		return recordDeny(cur.State, cur.Version, "technical owner identity mismatch", ErrUnauthorizedTechnicalOwner)
	}

	// SET-02: Resolve persisted handoff in canonical store and verify full reference concordance.
	handoff, err := s.store.GetHandoff(ctx, cur.TenantID, req.HandoffID)
	if err != nil {
		if errors.Is(err, ErrHandoffNotFound) {
			return recordDeny(cur.State, cur.Version, "handoff not found in canonical registry", ErrHandoffNotFound)
		}
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	if handoff.Status == HandoffStatusBlockedNoOwner {
		return recordDeny(cur.State, cur.Version, "handoff had no canonical external owner", ErrExternalOwnerUnassigned)
	}
	if handoff.TenantID != cur.TenantID ||
		handoff.EnvironmentID != cur.EnvironmentID ||
		handoff.RefID != cur.RefID ||
		handoff.Operation != req.Operation ||
		handoff.TargetTechnicalOwner != req.TechnicalOwner ||
		handoff.ReferenceVersion > cur.Version {
		return recordDeny(cur.State, cur.Version, "handoff reference concordance check failed", ErrHandoffMismatch)
	}

	ownerAllowed, ownerReason, ownerErr := s.technicalOwnerAuth.AuthorizeTechnicalOwner(ctx, authOwner, handoff)
	if ownerErr != nil || !ownerAllowed {
		if ownerReason == "" {
			ownerReason = "technical owner authorization denied"
		}
		return recordDeny(cur.State, cur.Version, ownerReason, ErrUnauthorizedTechnicalOwner)
	}

	// Chronology invariant: observed external outcome cannot predate handoff creation.
	if req.ObservedAt.UTC().Before(handoff.PreparedAt.UTC()) {
		return recordDeny(cur.State, cur.Version, "observed_at precedes handoff prepared_at", ErrInvalidTimestamp)
	}

	// Idempotent replay vs conflicting outcome handling for already-completed handoffs (SET-02).
	if handoff.Status == HandoffStatusCompletedSuccess || handoff.Status == HandoffStatusCompletedError {
		prev := handoff.ObservedOutcome
		samePayload := prev != nil &&
			prev.Result == req.Result &&
			prev.Operation == req.Operation &&
			prev.TechnicalOwner == req.TechnicalOwner &&
			prev.Summary == strings.TrimSpace(req.Summary) &&
			prev.EvidenceRef == strings.TrimSpace(req.EvidenceRef)
		sameReplayKey := false
		if prev != nil {
			if req.IdempotencyKey != "" {
				sameReplayKey = prev.IdempotencyKey == req.IdempotencyKey
			} else if prev.IdempotencyKey == "" {
				sameReplayKey = prev.ObservedAt.UTC().Equal(req.ObservedAt.UTC())
			}
		}
		if samePayload && sameReplayKey {
			return cur.Clone(), nil
		}
		return recordDeny(cur.State, cur.Version, "handoff already completed with conflicting outcome", ErrHandoffAlreadyCompleted)
	}

	// Expiration check (SET-02): expired handoffs are strictly refused.
	if handoff.Status == HandoffStatusExpired || (!handoff.ExpiresAt.IsZero() && (now.After(handoff.ExpiresAt.UTC()) || req.ObservedAt.UTC().After(handoff.ExpiresAt.UTC()))) {
		return recordDeny(cur.State, cur.Version, "handoff has expired", ErrHandoffExpired)
	}
	if handoff.Status != HandoffStatusPrepared {
		return recordDeny(cur.State, cur.Version, "handoff is not in prepared state", ErrInvalidState)
	}

	if req.Operation == "rotate-underlying-secret" && (cur.State == SecretRefStatePending || cur.State == SecretRefStateRevoked) {
		return recordDeny(cur.State, cur.Version, "rotation outcome invalid for pending or revoked reference", fmt.Errorf("%w: cannot record rotation outcome for %s secret reference", ErrInvalidTransition, cur.State))
	}
	if cur.Version != req.ExpectedVersion {
		return recordDeny(cur.State, cur.Version, "stale expected_version", ErrVersionConflict)
	}

	outcome := &ObservedExternalOutcome{
		OutcomeID:      s.nextID("out-set009"),
		HandoffID:      handoff.HandoffID,
		RefID:          cur.RefID,
		TenantID:       cur.TenantID,
		EnvironmentID:  cur.EnvironmentID,
		TechnicalOwner: authOwner.OwnerID,
		Operation:      req.Operation,
		Result:         req.Result,
		Summary:        strings.TrimSpace(req.Summary),
		EvidenceRef:    strings.TrimSpace(req.EvidenceRef),
		IdempotencyKey: req.IdempotencyKey,
		CorrelationID:  corr,
		ObservedAt:     req.ObservedAt.UTC(),
		RecordedBy:     auth.PrincipalID,
	}
	next := cur.Clone()
	next.Version = cur.Version + 1
	next.UpdatedBy = auth.PrincipalID
	next.UpdatedAt = now
	next.LastObservedExternalOutcome = outcome.Clone()
	status := ExternalOpStatusObservedError
	completedHandoffStatus := HandoffStatusCompletedError
	if req.Result == "success" {
		status = ExternalOpStatusObservedSuccess
		completedHandoffStatus = HandoffStatusCompletedSuccess
	}
	if req.Operation == "rotate-underlying-secret" {
		next.ExternalRotationStatus = status
	} else {
		next.ExternalRevocationStatus = status
	}
	next.ProvenanceChain = append(next.ProvenanceChain, fmt.Sprintf("v%d:external-outcome:%s:%s:%s:%s", next.Version, req.Operation, req.Result, authOwner.OwnerID, corr))

	completedHandoff := handoff.Clone()
	completedHandoff.Status = completedHandoffStatus
	completedHandoff.CompletedAt = now
	completedHandoff.ObservedOutcome = outcome.Clone()

	auditEv := s.sanitizeAuditEvent(AdministrativeAuditEvent{
		CorrelationID: corr, ActorPrincipalID: auth.PrincipalID, TenantID: next.TenantID, EnvironmentID: next.EnvironmentID,
		RefID: next.RefID, Action: ActionSecretRecordExternalOutcome, Outcome: "allowed",
		Reason: outcome.Summary, BeforeState: cur.State, AfterState: next.State,
		BeforeVersion: cur.Version, AfterVersion: next.Version, Timestamp: now,
	})
	if err := s.store.RecordHandoffOutcomeWithAudit(ctx, req.ExpectedVersion, next, completedHandoff, auditEv); err != nil {
		return recordDeny(cur.State, cur.Version, err.Error(), err)
	}
	return next.Clone(), nil
}

// ResolveSecretReferenceForConsumer enforces the Settings/Security reference boundary for
// server-authenticated consumers (Studio CAP-STD-004/015, Endpoint, Integration). It never returns
// a raw secret value, requires AuthenticatedConsumerContext on ctx, fails closed on empty AllowedConsumers
// or missing/denied policy evaluation, and never reveals existence or metadata prior to authorization (SET-06 / SET-07).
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
	const uniformDeniedReason = "secret reference not found or unauthorized"
	if ctx != nil && ctx.Err() != nil {
		return failClosed("context cancelled"), ctx.Err()
	}
	// SET-06: Require server-verified consumer identity on ctx; self-declared request fields alone never authorize.
	consumer, hasAuthConsumer := AuthenticatedConsumerFromContext(ctx)
	if !hasAuthConsumer {
		return failClosed("authenticated server-side consumer context is required"), nil
	}
	if !validIdentifier(consumer.PrincipalID) || isWildcardScope(consumer.PrincipalID) ||
		!validIdentifier(consumer.TenantID) || isWildcardScope(consumer.TenantID) ||
		!validIdentifier(consumer.ConsumerProduct) || isWildcardScope(consumer.ConsumerProduct) {
		return failClosed("invalid authenticated consumer context"), nil
	}
	if consumer.EnvironmentID != "" && (!validIdentifier(consumer.EnvironmentID) || isWildcardScope(consumer.EnvironmentID)) {
		return failClosed("invalid authenticated consumer environment"), nil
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
	if req.TenantID != req.CallerTenantID || consumer.TenantID != req.TenantID ||
		consumer.PrincipalID != req.CallerPrincipalID || consumer.ConsumerProduct != req.ConsumerProduct {
		return failClosed("cross-tenant or mismatched consumer identity denied"), nil
	}
	// CTX-04: Explicitly empty authorized tenants/environments fail closed.
	if consumer.ExplicitAuthorizedTenants || consumer.AuthorizedTenants != nil {
		for _, at := range consumer.AuthorizedTenants {
			if isWildcardScope(at) || !validIdentifier(at) {
				return failClosed("invalid consumer authorized tenant scope"), nil
			}
		}
		if !containsExact(consumer.AuthorizedTenants, req.TenantID) {
			return failClosed("consumer tenant scope unauthorized"), nil
		}
	}
	if req.EnvironmentID != "" && (isWildcardScope(req.EnvironmentID) || !validIdentifier(req.EnvironmentID)) {
		return failClosed("invalid environment scope"), nil
	}
	if req.CallerEnvironmentID != "" && (isWildcardScope(req.CallerEnvironmentID) || !validIdentifier(req.CallerEnvironmentID)) {
		return failClosed("invalid caller environment scope"), nil
	}
	if consumer.EnvironmentID != "" && req.CallerEnvironmentID != "" && consumer.EnvironmentID != req.CallerEnvironmentID {
		return failClosed("caller environment mismatch"), nil
	}
	// SET-06: Derive environment scope strictly from server-authenticated consumer context;
	// self-declared request fields can only narrow (never widen or substitute) attested scope.
	effectiveCallerEnv := consumer.EnvironmentID
	authEnvs := consumer.AuthorizedEnvironments
	explicitAuthEnvs := consumer.ExplicitAuthorizedEnvironments || consumer.AuthorizedEnvironments != nil
	for _, ae := range authEnvs {
		if isWildcardScope(ae) || !validIdentifier(ae) {
			return failClosed("invalid consumer authorized environment scope"), nil
		}
	}
	for _, rae := range req.CallerAuthorizedEnvironments {
		if isWildcardScope(rae) || !validIdentifier(rae) {
			return failClosed("invalid caller authorized environment scope"), nil
		}
		if !explicitAuthEnvs || !containsExact(authEnvs, rae) {
			return failClosed("caller authorized environment exceeds authenticated consumer scope"), nil
		}
	}
	if req.CallerEnvironmentID != "" && effectiveCallerEnv == "" {
		if !explicitAuthEnvs || !containsExact(authEnvs, req.CallerEnvironmentID) {
			return failClosed("caller environment exceeds authenticated consumer scope"), nil
		}
		effectiveCallerEnv = req.CallerEnvironmentID
	}
	if effectiveCallerEnv != "" && explicitAuthEnvs && !containsExact(authEnvs, effectiveCallerEnv) {
		return failClosed("caller active environment is not authorized"), nil
	}
	if req.EnvironmentID != "" {
		if effectiveCallerEnv != "" && req.EnvironmentID != effectiveCallerEnv {
			return failClosed("caller environment mismatch"), nil
		}
		if explicitAuthEnvs {
			if !containsExact(authEnvs, req.EnvironmentID) {
				return failClosed("requested environment is not authorized for consumer"), nil
			}
		} else if effectiveCallerEnv == "" {
			return failClosed("requested environment requires explicit consumer environment scope"), nil
		}
	}
	if req.Action != "" && (!validIdentifier(req.Action) || isWildcardScope(req.Action)) {
		return failClosed("invalid consumer action"), nil
	}
	if consumer.Action != "" && req.Action != "" && consumer.Action != req.Action {
		return failClosed("consumer action mismatch"), nil
	}

	ref, err := s.store.Get(ctx, req.TenantID, req.RefID)
	if err != nil {
		return failClosed(uniformDeniedReason), nil
	}
	if ref.TenantID != req.TenantID {
		return failClosed(uniformDeniedReason), nil
	}
	// Fail closed for environment-scoped references with uniform anti-oracle denial (SET-07).
	if ref.EnvironmentID != "" {
		if req.EnvironmentID != "" && req.EnvironmentID != ref.EnvironmentID {
			return failClosed(uniformDeniedReason), nil
		}
		if effectiveCallerEnv != "" {
			if effectiveCallerEnv != ref.EnvironmentID {
				return failClosed(uniformDeniedReason), nil
			}
			if explicitAuthEnvs && !containsExact(authEnvs, ref.EnvironmentID) {
				return failClosed(uniformDeniedReason), nil
			}
		} else {
			if !explicitAuthEnvs || !containsExact(authEnvs, ref.EnvironmentID) {
				return failClosed(uniformDeniedReason), nil
			}
		}
	}

	// SET-06: Empty AllowedConsumers MUST fail closed (never wildcard allow) and NEVER reveal Exists: true!
	if len(ref.AllowedConsumers) == 0 || !containsExact(ref.AllowedConsumers, consumer.ConsumerProduct) {
		return failClosed(uniformDeniedReason), nil
	}
	if len(ref.AllowedScopes) > 0 && (req.RequiredScope == "" || !containsExact(ref.AllowedScopes, req.RequiredScope)) {
		return failClosed(uniformDeniedReason), nil
	}
	if req.RequiredScope != "" && !containsExact(ref.AllowedScopes, req.RequiredScope) {
		return failClosed(uniformDeniedReason), nil
	}
	// SET-06: Always require real positive policy evaluation (fail closed when ConsumerAccessPolicy is absent or denies).
	if s.consumerPolicy == nil {
		return failClosed(uniformDeniedReason), nil
	}
	policyOK, _, policyErr := s.consumerPolicy.AuthorizeConsumerSecretAccess(ctx, consumer, ref, req)
	if policyErr != nil || !policyOK {
		return failClosed(uniformDeniedReason), nil
	}
	effState, expired := s.effectiveStateAt(ref, s.now().UTC())
	if req.ExpectedVersion > 0 && ref.Version != req.ExpectedVersion {
		return failClosed("secret reference version mismatch"), nil
	}

	res := ConsumerSecretCheckResult{
		Exists:         true,
		Authorized:     false,
		Revoked:        effState == SecretRefStateRevoked,
		Expired:        expired,
		EffectiveState: effState,
		TenantID:       ref.TenantID,
		EnvironmentID:  ref.EnvironmentID,
		SecretType:     ref.SecretType,
		Version:        ref.Version,
		ExpiresAt:      ref.ExpiresAt,
		Owner:          CanonicalOwnerSettings,
		MaskedValue:    MaskedSecretMarker,
	}

	if req.ExpectedSecretType != "" && ref.SecretType != req.ExpectedSecretType {
		res.Reason = "secret reference type mismatch"
		return res, nil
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
		// SET-07: Do NOT return ErrCrossEnvironment for an existing cross-env ref; filter audit events uniformly instead!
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
