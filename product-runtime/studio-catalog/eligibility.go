package studiocatalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------
// CAP-STD-007 — Tool Permission, Risk and Execution Eligibility
// -------------------------------------------------------------------------

// ExecutionEligibilityState defines the exact 7 canonical CAP-STD-007 §14 states.
type ExecutionEligibilityState string

const (
	EligibilityStateUnknown            ExecutionEligibilityState = "unknown"
	EligibilityStateEvaluating         ExecutionEligibilityState = "evaluating"
	EligibilityStateEligible           ExecutionEligibilityState = "eligible"
	EligibilityStatePermissionBlocked  ExecutionEligibilityState = "permission-blocked"
	EligibilityStateGovernanceRequired ExecutionEligibilityState = "governance-required"
	EligibilityStateRuntimeUnavailable ExecutionEligibilityState = "runtime-unavailable"
	EligibilityStateIncompatible       ExecutionEligibilityState = "incompatible"
)

// IsValid verifies that s is one of the 7 canonical CAP-STD-007 states.
func (s ExecutionEligibilityState) IsValid() bool {
	switch s {
	case EligibilityStateUnknown,
		EligibilityStateEvaluating,
		EligibilityStateEligible,
		EligibilityStatePermissionBlocked,
		EligibilityStateGovernanceRequired,
		EligibilityStateRuntimeUnavailable,
		EligibilityStateIncompatible:
		return true
	default:
		return false
	}
}

// GovernAuthorityCheckRequest carries an external Govern Decision/Approval reference for read-only verification.
// Studio NEVER creates a Govern Decision or Approval (CAP-STD-007 §4, §16, §25).
type GovernAuthorityCheckRequest struct {
	TenantID         string             `json:"tenant_id"`
	EnvironmentID    string             `json:"environment_id,omitempty"`
	AuthorityRef     string             `json:"authority_ref"`
	ToolID           string             `json:"tool_id"`
	ToolVersion      string             `json:"tool_version"`
	ActionClass      ActionClass        `json:"action_class"`
	RiskClass        RiskClassification `json:"risk_classification"`
	ActorPrincipalID string             `json:"actor_principal_id"`
}

// GovernAuthorityCheckResult holds the read-only external Govern authority verification result.
type GovernAuthorityCheckResult struct {
	Valid         bool      `json:"valid"`
	Expired       bool      `json:"expired"`
	Revoked       bool      `json:"revoked"`
	AuthorityRef  string    `json:"authority_ref,omitempty"`
	DecisionOwner string    `json:"decision_owner,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

// GovernAuthorityPort is the read-only external authority port to Govern (CAP-STD-007 §8, §18, §25).
type GovernAuthorityPort interface {
	VerifyAuthorityRef(ctx context.Context, req GovernAuthorityCheckRequest) (GovernAuthorityCheckResult, error)
}

// Open013PolicyRequest models a Class 2 operational-mutation authority check under OPEN-013.
type Open013PolicyRequest struct {
	TenantID         string      `json:"tenant_id"`
	EnvironmentID    string      `json:"environment_id,omitempty"`
	ActorPrincipalID string      `json:"actor_principal_id"`
	ToolID           string      `json:"tool_id"`
	ToolVersion      string      `json:"tool_version"`
	ActionClass      ActionClass `json:"action_class"`
}

// Open013PolicyPort allows explicit fail-closed enforcement of OPEN-013 Class 2 authority rules.
type Open013PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req Open013PolicyRequest) (bool, string, error)
}

// SensitiveInvocationPolicyRequest carries server-verified caller/tool context for sensitive tool invocations
// (CAP-STD-007 §21 / CAP-STD-008 §21: atomic tool.sensitive-invoke remains deferred and MUST NOT be conflated
// with perm.studio.assurance.approve per separation-of-duties.md).
type SensitiveInvocationPolicyRequest struct {
	TenantID         string             `json:"tenant_id"`
	EnvironmentID    string             `json:"environment_id,omitempty"`
	ActorPrincipalID string             `json:"actor_principal_id"`
	ToolID           string             `json:"tool_id"`
	ToolVersion      string             `json:"tool_version"`
	ActionClass      ActionClass        `json:"action_class"`
	RiskClass        RiskClassification `json:"risk_classification"`
	HasSecretRefs    bool               `json:"has_secret_refs"`
}

// SensitiveInvocationPolicyPort enforces fail-closed server-side authorization for sensitive tool invocations
// while preserving Builder/Operator vs Assurance Approver Separation of Duties (P1-4 / NEW-01).
type SensitiveInvocationPolicyPort interface {
	AuthorizeSensitiveInvocation(ctx context.Context, auth AuthContext, req SensitiveInvocationPolicyRequest) (bool, string, error)
}

// DefaultSensitiveInvocationPolicy is a first-party fail-closed sensitive invocation policy bound to an explicit
// server-side allowlist of (tenant, principal) operators. It explicitly enforces SoD by rejecting callers holding
// perm.studio.assurance.approve or lacking perm.studio.deployment.manage.
type DefaultSensitiveInvocationPolicy struct {
	mu      sync.RWMutex
	allowed map[string]bool // key: tenantID + "\x00" + principalID
}

// NewDefaultSensitiveInvocationPolicy constructs a fail-closed DefaultSensitiveInvocationPolicy (denies all until granted).
func NewDefaultSensitiveInvocationPolicy() *DefaultSensitiveInvocationPolicy {
	return &DefaultSensitiveInvocationPolicy{allowed: make(map[string]bool)}
}

// AllowOperator explicitly grants sensitive tool invocation eligibility to a validated operator principal within tenantID.
func (p *DefaultSensitiveInvocationPolicy) AllowOperator(tenantID, principalID string) {
	if p == nil || validateStoreIdentifier(tenantID, "tenant_id") != nil || isWildcardScopeSelector(tenantID) ||
		validateStoreIdentifier(principalID, "principal_id") != nil || isWildcardScopeSelector(principalID) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.allowed == nil {
		p.allowed = make(map[string]bool)
	}
	p.allowed[strings.TrimSpace(tenantID)+"\x00"+strings.TrimSpace(principalID)] = true
}

// RevokeOperator removes sensitive tool invocation eligibility for principalID in tenantID.
func (p *DefaultSensitiveInvocationPolicy) RevokeOperator(tenantID, principalID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.allowed, strings.TrimSpace(tenantID)+"\x00"+strings.TrimSpace(principalID))
}

// AuthorizeSensitiveInvocation enforces canonical deployment authority, SoD against perm.studio.assurance.approve,
// tenant scope match, and explicit server-side operator grant.
func (p *DefaultSensitiveInvocationPolicy) AuthorizeSensitiveInvocation(
	ctx context.Context,
	auth AuthContext,
	req SensitiveInvocationPolicyRequest,
) (bool, string, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, "context unavailable", context.Canceled
	}
	if p == nil {
		return false, "sensitive invocation policy unavailable", nil
	}
	if !auth.HasPermission(PermStudioDeploymentManage) {
		return false, "perm.studio.deployment.manage is required for sensitive tool invocation", nil
	}
	// Preserve Separation of Duties (separation-of-duties.md): Assurance Approvers MUST NOT execute sensitive invocations.
	if auth.HasPermission(PermStudioAssuranceApprove) {
		return false, "separation of duties forbids perm.studio.assurance.approve holders from executing sensitive tool invocations", nil
	}
	tenantID := strings.TrimSpace(req.TenantID)
	principalID := strings.TrimSpace(auth.PrincipalID)
	if tenantID == "" || principalID == "" || strings.TrimSpace(auth.TenantID) != tenantID {
		return false, "sensitive invocation requires active-tenant principal match", nil
	}
	p.mu.RLock()
	ok := p.allowed[tenantID+"\x00"+principalID]
	p.mu.RUnlock()
	if !ok {
		return false, "caller lacks server-verified sensitive invocation authorization", nil
	}
	return true, "", nil
}

// EvaluateEligibilityRequest defines inputs for CAP-STD-007 Class 1 eligibility assessment.
type EvaluateEligibilityRequest struct {
	TenantRef                 string         `json:"tenant_ref"`
	EnvironmentID             string         `json:"environment_id,omitempty"`
	ToolID                    string         `json:"tool_id"`
	ToolVersion               string         `json:"tool_version"`
	GovernAuthorityRef        string         `json:"govern_authority_ref,omitempty"`
	Bindings                  []InputBinding `json:"bindings,omitempty"`
	RequireAvailableReference bool           `json:"require_available_reference,omitempty"`
	CorrelationID             string         `json:"correlation_id,omitempty"`
}

// EligibilityAssessmentResult is the deterministic CAP-STD-007 assessment output.
// Invariant: Eligibility NEVER grants permission, execution authorization, or Govern approval.
type EligibilityAssessmentResult struct {
	AssessmentID                 string                    `json:"assessment_id"`
	ToolID                       string                    `json:"tool_id"`
	ToolVersion                  string                    `json:"tool_version"`
	TenantID                     string                    `json:"tenant_id"`
	EnvironmentID                string                    `json:"environment_id,omitempty"`
	State                        ExecutionEligibilityState `json:"state"`
	Eligible                     bool                      `json:"eligible"`
	MetadataVisible              bool                      `json:"metadata_visible"`
	ActionClass                  ActionClass               `json:"action_class"`
	RiskClassification           RiskClassification        `json:"risk_classification"`
	RequiresSensitiveInvoke      bool                      `json:"requires_sensitive_invoke"`
	RequiresExternalGovernance   bool                      `json:"requires_external_governance"`
	RequiredExternalAuthority    string                    `json:"required_external_authority,omitempty"`
	VerifiedGovernAuthorityRef   string                    `json:"verified_govern_authority_ref,omitempty"`
	MissingPermissions           []string                  `json:"missing_permissions,omitempty"`
	BlockingReasons              []string                  `json:"blocking_reasons,omitempty"`
	RuntimeFreshnessState        string                    `json:"runtime_freshness_state"`
	RuntimeCheckedAt             time.Time                 `json:"runtime_checked_at,omitempty"`
	RuntimeExpiresAt             time.Time                 `json:"runtime_expires_at,omitempty"`
	GrantsPermission             bool                      `json:"grants_permission"`              // Always false
	GrantsExecutionAuthorization bool                      `json:"grants_execution_authorization"` // Always false
	GovernDecisionAutoCreated    bool                      `json:"govern_decision_auto_created"`   // Always false
	DeterministicEvaluated       bool                      `json:"deterministic_evaluated"`        // Always true (AI-free)
	CorrelationID                string                    `json:"correlation_id"`
	AssessedAt                   time.Time                 `json:"assessed_at"`
}

// EligibilityAuditRecord stores immutable sanitized CAP-STD-007 §20 provenance.
type EligibilityAuditRecord struct {
	EventID            string                    `json:"event_id"`
	AssessmentID       string                    `json:"assessment_id"`
	CorrelationID      string                    `json:"correlation_id"`
	ActorPrincipalID   string                    `json:"actor_principal_id"`
	TenantID           string                    `json:"tenant_id"`
	EnvironmentID      string                    `json:"environment_id,omitempty"`
	ToolID             string                    `json:"tool_id"`
	ToolVersion        string                    `json:"tool_version"`
	State              ExecutionEligibilityState `json:"state"`
	ActionClass        ActionClass               `json:"action_class"`
	RiskClassification RiskClassification        `json:"risk_classification"`
	GovernAuthorityRef string                    `json:"govern_authority_ref,omitempty"`
	RuntimeFreshness   string                    `json:"runtime_freshness"`
	Reason             string                    `json:"reason,omitempty"`
	Timestamp          time.Time                 `json:"timestamp"`
}

// EligibilityService implements CAP-STD-007 deterministic eligibility evaluation.
type EligibilityService struct {
	tools               ToolStore
	boundaries          *DependencyBoundaryService
	govern              GovernAuthorityPort
	open013             Open013PolicyPort
	sensitivePolicy     SensitiveInvocationPolicyPort
	runtimeHealthMaxAge time.Duration
	now                 func() time.Time
	seq                 uint64
	mu                  sync.RWMutex
	audit               []EligibilityAuditRecord
}

// NewEligibilityService constructs a CAP-STD-007 EligibilityService wired to real Studio stores/boundaries.
func NewEligibilityService(tools ToolStore, boundaries *DependencyBoundaryService) *EligibilityService {
	return &EligibilityService{
		tools:               tools,
		boundaries:          boundaries,
		runtimeHealthMaxAge: DefaultRuntimeHealthMaxAge,
		now:                 func() time.Time { return time.Now().UTC() },
	}
}

// WithRuntimeHealthMaxAge aligns runtime availability freshness TTL with ToolService projections (STD-09).
func (s *EligibilityService) WithRuntimeHealthMaxAge(maxAge time.Duration) *EligibilityService {
	if maxAge > 0 {
		s.runtimeHealthMaxAge = maxAge
	}
	return s
}

func (s *EligibilityService) effectiveRuntimeHealthMaxAge() time.Duration {
	if s.runtimeHealthMaxAge > 0 {
		return s.runtimeHealthMaxAge
	}
	return DefaultRuntimeHealthMaxAge
}

// WithGovernAuthority attaches a read-only external Govern authority verifier.
func (s *EligibilityService) WithGovernAuthority(port GovernAuthorityPort) *EligibilityService {
	s.govern = port
	return s
}

// WithOpen013Policy attaches an explicit OPEN-013 Class 2 governance policy check.
func (s *EligibilityService) WithOpen013Policy(port Open013PolicyPort) *EligibilityService {
	s.open013 = port
	return s
}

// WithSensitiveInvocationPolicy attaches a fail-closed server-side sensitive tool invocation policy port (P1-4 / NEW-01).
func (s *EligibilityService) WithSensitiveInvocationPolicy(port SensitiveInvocationPolicyPort) *EligibilityService {
	s.sensitivePolicy = port
	return s
}

func (s *EligibilityService) authorizeSensitiveInvocation(
	ctx context.Context,
	auth AuthContext,
	req SensitiveInvocationPolicyRequest,
) (bool, string) {
	if s == nil || s.sensitivePolicy == nil {
		return false, "sensitive tool invocation requires configured server-side sensitive invocation policy port (fail-closed)"
	}
	allowed, reason, err := s.sensitivePolicy.AuthorizeSensitiveInvocation(ctx, auth, req)
	if err != nil {
		return false, "sensitive invocation policy verification failed"
	}
	if !allowed {
		if strings.TrimSpace(reason) == "" {
			return false, "caller lacks server-verified sensitive invocation authorization"
		}
		return false, strings.TrimSpace(reason)
	}
	return true, ""
}

// WithClock overrides the clock for deterministic testing.
func (s *EligibilityService) WithClock(fn func() time.Time) *EligibilityService {
	if fn != nil {
		s.now = fn
	}
	return s
}

func (s *EligibilityService) nextID(prefix string) string {
	return generateUniqueStudioID(prefix, &s.seq)
}

func (s *EligibilityService) resolveCorrelation(raw string) (string, *ErrorEnvelope) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return s.nextID("corr-std007"), nil
	}
	if raw != trimmed || len(trimmed) > maxStoreIdentifierLen || hasControlRune(raw) || looksLikeRawSecret(raw) {
		return "", NewError(ErrorCodeInvalidInput, "invalid correlation_id", s.nextID("corr-std007"), 400, false)
	}
	return trimmed, nil
}

func (s *EligibilityService) appendAudit(rec EligibilityAuditRecord) {
	rec.ActorPrincipalID = sanitizeAuditActor(rec.ActorPrincipalID)
	if looksLikeRawSecret(rec.Reason) || hasControlRune(rec.Reason) {
		rec.Reason = "[REDACTED]"
	}
	if looksLikeRawSecret(rec.GovernAuthorityRef) || hasControlRune(rec.GovernAuthorityRef) {
		rec.GovernAuthorityRef = "[REDACTED]"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audit = append(s.audit, rec)
}

func (s *EligibilityService) resolveToolByPinnedVersion(ctx context.Context, tenantID, toolID, version string) (*ToolDefinition, error) {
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

func toolRequiresSensitiveInvoke(tool *ToolDefinition, bindings []InputBinding) bool {
	if tool == nil {
		return false
	}
	if tool.RiskClassification == RiskClassificationHigh || tool.RiskClassification == RiskClassificationCritical {
		return true
	}
	if tool.InputContract != nil {
		for _, p := range tool.InputContract.Parameters {
			if p.IsSensitive || p.FunctionalType == FunctionalTypeSecretRef {
				return true
			}
		}
	}
	for _, d := range tool.Dependencies {
		k := strings.ToLower(strings.TrimSpace(d.Kind))
		if k == "secret-reference" || k == "secret_reference" {
			return true
		}
	}
	for _, b := range bindings {
		if b.SourceType == BindingSourceSecretRef || b.SecretRef != nil {
			return true
		}
	}
	return false
}

// EvaluateEligibility performs deterministic CAP-STD-007 Class 1 eligibility assessment.
// Never grants permission, never creates Govern Approval/Decision, never executes the Tool.
func (s *EligibilityService) EvaluateEligibility(
	ctx context.Context,
	auth AuthContext,
	req EvaluateEligibilityRequest,
) (*EligibilityAssessmentResult, *ErrorEnvelope) {
	corr, corrErr := s.resolveCorrelation(req.CorrelationID)
	if corrErr != nil {
		return nil, corrErr
	}
	now := s.now().UTC()
	if errEnv := ValidateTenantScope(auth, req.TenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(req.TenantRef)
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required to evaluate tool eligibility", corr, 403, false)
	}
	if err := validateStoreIdentifier(req.ToolID, "tool_id"); err != nil || looksLikeRawSecret(req.ToolID) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid tool_id", corr, 400, false)
	}
	pinnedVer := strings.TrimSpace(req.ToolVersion)
	if !isPinnedToolVersion(pinnedVer) || looksLikeRawSecret(pinnedVer) {
		return nil, NewError(ErrorCodeInvalidInput, "pinned tool_version is required for eligibility evaluation", corr, 400, false)
	}
	if req.EnvironmentID != "" {
		if hasControlRune(req.EnvironmentID) || isWildcardScopeSelector(req.EnvironmentID) || !EnvironmentVisibleToCaller(auth, req.EnvironmentID) {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment is invalid or unauthorized", corr, 403, false)
		}
	}
	govRef := strings.TrimSpace(req.GovernAuthorityRef)
	if govRef != "" && (validateStoreIdentifier(govRef, "govern_authority_ref") != nil || looksLikeRawSecret(govRef)) {
		return nil, NewError(ErrorCodeInvalidInput, "invalid govern_authority_ref", corr, 400, false)
	}

	tool, err := s.resolveToolByPinnedVersion(ctx, tenantID, req.ToolID, pinnedVer)
	if err != nil {
		return nil, NewError(ErrorCodeInternalError, "failed to load tool contract", corr, 500, true)
	}
	if tool == nil {
		return nil, NewAssetNotFoundError(req.ToolID, tenantID, corr)
	}
	if tool.EnvironmentID != "" {
		if !EnvironmentVisibleToCaller(auth, tool.EnvironmentID) {
			return nil, NewAssetNotFoundError(req.ToolID, tenantID, corr)
		}
		if req.EnvironmentID != "" && strings.TrimSpace(req.EnvironmentID) != tool.EnvironmentID {
			return nil, NewError(ErrorCodeCrossScopeBlocked, "requested environment does not match tool environment", corr, 403, false)
		}
	}

	effectiveEnv := tool.EnvironmentID
	if effectiveEnv == "" {
		effectiveEnv = strings.TrimSpace(req.EnvironmentID)
	}

	assessID := s.nextID("elig-std007")
	needsSensitive := toolRequiresSensitiveInvoke(tool, req.Bindings)
	needsGovern := tool.ActionClass >= ActionClass3Effect ||
		tool.RiskClassification == RiskClassificationHigh ||
		tool.RiskClassification == RiskClassificationCritical

	res := &EligibilityAssessmentResult{
		AssessmentID:                 assessID,
		ToolID:                       tool.ID,
		ToolVersion:                  pinnedVer,
		TenantID:                     tool.TenantID,
		EnvironmentID:                effectiveEnv,
		State:                        EligibilityStateEvaluating,
		Eligible:                     false,
		MetadataVisible:              auth.CanReadAssetKind(AssetKindTool),
		ActionClass:                  tool.ActionClass,
		RiskClassification:           tool.RiskClassification,
		RequiresSensitiveInvoke:      needsSensitive,
		RequiresExternalGovernance:   needsGovern,
		RuntimeFreshnessState:        strings.ToLower(strings.TrimSpace(tool.RuntimeAvailability.HealthStatus)),
		RuntimeCheckedAt:             tool.RuntimeAvailability.CheckedAt,
		RuntimeExpiresAt:             tool.RuntimeAvailability.ExpiresAt,
		GrantsPermission:             false,
		GrantsExecutionAuthorization: false,
		GovernDecisionAutoCreated:    false,
		DeterministicEvaluated:       true,
		CorrelationID:                corr,
		AssessedAt:                   now,
	}
	if res.RuntimeFreshnessState == "" {
		res.RuntimeFreshnessState = "unverified"
	}

	finalize := func(state ExecutionEligibilityState, reason string) (*EligibilityAssessmentResult, *ErrorEnvelope) {
		res.State = state
		res.Eligible = state == EligibilityStateEligible
		if reason != "" {
			res.BlockingReasons = append(res.BlockingReasons, reason)
		}
		auditGovRef := res.VerifiedGovernAuthorityRef
		if auditGovRef == "" {
			auditGovRef = govRef // Preserve requested (including rejected) authority ref in audit provenance (CAP-STD-007 §20, P3-1).
		}
		s.appendAudit(EligibilityAuditRecord{
			EventID:            s.nextID("aud-std007"),
			AssessmentID:       res.AssessmentID,
			CorrelationID:      corr,
			ActorPrincipalID:   auth.PrincipalID,
			TenantID:           res.TenantID,
			EnvironmentID:      res.EnvironmentID,
			ToolID:             res.ToolID,
			ToolVersion:        res.ToolVersion,
			State:              res.State,
			ActionClass:        res.ActionClass,
			RiskClassification: res.RiskClassification,
			GovernAuthorityRef: auditGovRef,
			RuntimeFreshness:   res.RuntimeFreshnessState,
			Reason:             reason,
			Timestamp:          now,
		})
		return res, nil
	}

	// 1. Cross-tenant invocation refusal (ADR-0008: MSSP cross-tenant is read-only; visible != invocable).
	if strings.TrimSpace(auth.TenantID) != strings.TrimSpace(tool.TenantID) {
		res.MissingPermissions = append(res.MissingPermissions, "active-tenant-invocation-scope")
		return finalize(EligibilityStatePermissionBlocked, "cross-tenant tool invocation is forbidden (ADR-0008 read-only MSSP)")
	}

	// 2. Permission needs: Library visibility NEVER implies invoke permission (CAP-STD-007 §2, §25, NEW-01 / P1-4).
	if !auth.HasPermission(PermStudioDeploymentManage) {
		res.MissingPermissions = append(res.MissingPermissions, PermStudioDeploymentManage)
	}
	if len(res.MissingPermissions) > 0 {
		return finalize(EligibilityStatePermissionBlocked, "caller lacks required tool invocation permission(s)")
	}
	if needsSensitive {
		hasSecretRefs := false
		for _, b := range req.Bindings {
			if b.SourceType == BindingSourceSecretRef || b.SecretRef != nil {
				hasSecretRefs = true
				break
			}
		}
		if !hasSecretRefs && tool.InputContract != nil {
			for _, p := range tool.InputContract.Parameters {
				if p.IsSensitive || p.FunctionalType == FunctionalTypeSecretRef {
					hasSecretRefs = true
					break
				}
			}
		}
		allowed, denyReason := s.authorizeSensitiveInvocation(ctx, auth, SensitiveInvocationPolicyRequest{
			TenantID:         res.TenantID,
			EnvironmentID:    res.EnvironmentID,
			ActorPrincipalID: auth.PrincipalID,
			ToolID:           res.ToolID,
			ToolVersion:      res.ToolVersion,
			ActionClass:      tool.ActionClass,
			RiskClass:        tool.RiskClassification,
			HasSecretRefs:    hasSecretRefs,
		})
		if !allowed {
			res.MissingPermissions = append(res.MissingPermissions, "sensitive-invocation-authorization")
			return finalize(EligibilityStatePermissionBlocked, denyReason)
		}
	}

	// 3. Tool contract lifecycle & anti-agent compatibility checks (P1-6 strict state validation).
	if issues := validateToolContractBoundary(tool.Boundary); len(issues) > 0 {
		return finalize(EligibilityStateIncompatible, "tool violates REQ-AI-002 anti-agent structural boundary")
	}
	if !tool.FunctionalState.IsValid() {
		return finalize(EligibilityStateIncompatible, fmt.Sprintf("tool functional state %q is invalid", tool.FunctionalState))
	}
	switch tool.FunctionalState {
	case ToolStateDisabled, ToolStateSuperseded, ToolStateRetiredReference:
		return finalize(EligibilityStateIncompatible, fmt.Sprintf("tool functional state %q is not eligible for invocation", tool.FunctionalState))
	case ToolStateDraft, ToolStateReviewReady:
		if req.RequireAvailableReference {
			return finalize(EligibilityStateIncompatible, fmt.Sprintf("tool functional state %q is not yet available-reference", tool.FunctionalState))
		}
	}

	// 4. Governance authority checks (Class 3/4 or High/Critical -> Govern Decision/Approval; Class 2 -> fail-closed OPEN-013, P1-6).
	if needsGovern {
		res.RequiredExternalAuthority = "Govern"
		if govRef == "" || s.govern == nil {
			return finalize(EligibilityStateGovernanceRequired, "external Govern Decision/Approval authority reference is required (Studio never auto-creates Decisions)")
		}
		govRes, govErr := s.govern.VerifyAuthorityRef(ctx, GovernAuthorityCheckRequest{
			TenantID:         tool.TenantID,
			EnvironmentID:    effectiveEnv,
			AuthorityRef:     govRef,
			ToolID:           tool.ID,
			ToolVersion:      pinnedVer,
			ActionClass:      tool.ActionClass,
			RiskClass:        tool.RiskClassification,
			ActorPrincipalID: auth.PrincipalID,
		})
		govExpiredByClock := !govRes.ExpiresAt.IsZero() && !now.Before(govRes.ExpiresAt)
		govRefMismatch := govRes.AuthorityRef != "" && strings.TrimSpace(govRes.AuthorityRef) != govRef
		if govErr != nil || !govRes.Valid || govRes.Expired || govRes.Revoked || govExpiredByClock || govRefMismatch {
			return finalize(EligibilityStateGovernanceRequired, "external Govern authority reference is missing, expired, revoked, mismatched, or invalid")
		}
		res.VerifiedGovernAuthorityRef = govRef
	} else if tool.ActionClass == ActionClass2Preparation {
		// Fail closed on Class 2 operational mutations when OPEN-013 policy port is unwired (P1-6).
		if s.open013 == nil {
			res.RequiredExternalAuthority = "OPEN-013-Class2-Policy"
			return finalize(EligibilityStateGovernanceRequired, "OPEN-013 Class 2 authority policy port is unwired; Class 2 invocation fails closed")
		}
		allowed, msg, pErr := s.open013.CheckClass2Authority(ctx, Open013PolicyRequest{
			TenantID:         tool.TenantID,
			EnvironmentID:    effectiveEnv,
			ActorPrincipalID: auth.PrincipalID,
			ToolID:           tool.ID,
			ToolVersion:      pinnedVer,
			ActionClass:      tool.ActionClass,
		})
		if pErr != nil || !allowed {
			res.RequiredExternalAuthority = "OPEN-013-Class2-Policy"
			reason := "OPEN-013 Class 2 authority policy denied eligibility"
			if msg != "" && !looksLikeRawSecret(msg) && !hasControlRune(msg) {
				reason = msg
			}
			return finalize(EligibilityStateGovernanceRequired, reason)
		}
	}

	// 5. Real CAP-STD-015 dependency compatibility & authorization verification across Dependencies, ProviderRefs,
	// AND stored StudioDependencyBindings (STD-04 + STD-05):
	// - Normalize canonical dependency identity (kind, refID).
	// - Mandatory ALWAYS wins over optional regardless of declaration order.
	// - Invalid/blank/wildcard/unknown mandatory declarations fail closed (never silently skipped).
	// - Missing Settings boundary port fails closed whenever any mandatory dependency exists.
	type depCheckTarget struct {
		refID              string
		kind               StudioDependencyKind
		optional           bool
		expectedSecretType string
		requiredScope      string
		envID              string
	}
	type depBaseKey struct {
		kind  StudioDependencyKind
		refID string
	}
	type depTupleKey struct {
		kind       StudioDependencyKind
		refID      string
		secretType string
		reqScope   string
		envID      string
	}
	targets := make([]depCheckTarget, 0, len(tool.Dependencies)+len(tool.ProviderRefs))
	targetIdx := make(map[depTupleKey]int)
	mandatoryByDepKey := make(map[depBaseKey]bool)
	addTarget := func(kind StudioDependencyKind, refID string, optional bool, secretType, reqScope, envID string) {
		depKey := depBaseKey{kind: kind, refID: refID}
		if !optional {
			mandatoryByDepKey[depKey] = true
		}
		// P1-4: Deduplicate by full typed constraint-tuple struct so multiple bindings for the same (Kind, RefID)
		// with distinct RequiredScope / ExpectedSecretType / EnvironmentID are ALL verified independently without delimiter collisions.
		tupleKey := depTupleKey{kind: kind, refID: refID, secretType: secretType, reqScope: reqScope, envID: envID}
		if idx, exists := targetIdx[tupleKey]; exists {
			if !optional {
				targets[idx].optional = false
			}
			return
		}
		targetIdx[tupleKey] = len(targets)
		targets = append(targets, depCheckTarget{
			refID:              refID,
			kind:               kind,
			optional:           optional,
			expectedSecretType: secretType,
			requiredScope:      reqScope,
			envID:              envID,
		})
	}
	for _, dep := range tool.Dependencies {
		rawKind := strings.ToLower(strings.TrimSpace(dep.Kind))
		refID := strings.TrimSpace(dep.RefID)
		studioKind := mapToolDepKindToStudioKind(rawKind)
		if studioKind == "" {
			// Non-Settings internal Studio asset references (e.g. kind="tool") must carry a valid ref_id,
			// and mandatory tool dependencies are verified against canonical ToolStore (P3-1).
			if rawKind == string(AssetKindTool) || rawKind == string(AssetKindSkill) || rawKind == string(AssetKindWorkflow) {
				if refID == "" || validateStoreIdentifier(refID, "ref_id") != nil || isWildcardScopeSelector(refID) || looksLikeRawSecret(refID) {
					if !dep.IsOptional {
						return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory dependency of kind %q has invalid ref_id", dep.Kind))
					}
					continue
				}
				if rawKind == string(AssetKindTool) && !dep.IsOptional && s.tools != nil {
					depTool, depErr := s.tools.Get(ctx, tool.TenantID, refID)
					if depErr != nil || depTool == nil || strings.TrimSpace(depTool.TenantID) != tool.TenantID ||
						(depTool.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, depTool.EnvironmentID)) {
						return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory tool dependency %q is missing or inaccessible", refID))
					}
					if !isBindableToolStatus(depTool.FunctionalState) {
						return finalize(EligibilityStateIncompatible, fmt.Sprintf("mandatory tool dependency %q is in inactive state %q", refID, depTool.FunctionalState))
					}
				}
				continue
			}
			if !dep.IsOptional {
				return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory dependency has unsupported kind %q", dep.Kind))
			}
			continue
		}
		if refID == "" || validateStoreIdentifier(refID, "ref_id") != nil || isWildcardScopeSelector(refID) || looksLikeRawSecret(refID) {
			if !dep.IsOptional {
				return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory %s dependency has invalid or blank ref_id", studioKind))
			}
			continue
		}
		addTarget(studioKind, refID, dep.IsOptional, "", "", effectiveEnv)
	}
	for _, pr := range tool.ProviderRefs {
		studioKind := mapToolDepKindToStudioKind(pr.ProviderType)
		refID := strings.TrimSpace(pr.ProviderID)
		if studioKind == "" {
			return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory provider reference has unsupported provider_type %q", pr.ProviderType))
		}
		if refID == "" || validateStoreIdentifier(refID, "provider_id") != nil || isWildcardScopeSelector(refID) || looksLikeRawSecret(refID) {
			return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("mandatory %s provider reference has invalid or blank provider_id", studioKind))
		}
		addTarget(studioKind, refID, false, "", "", effectiveEnv)
	}
	if s.boundaries != nil {
		// STD-05 / P1-3: Resolve StudioDependencyBindings by BOTH canonical SemVer and VersionID so VersionID callers never bypass bindings!
		canonSemVer := strings.TrimSpace(tool.Version.SemVer)
		canonVerID := strings.TrimSpace(tool.Version.VersionID)
		if canonSemVer == "" {
			canonSemVer = pinnedVer
		}
		boundDeps := s.boundaries.listBindingsForAssetVersion(tool.TenantID, tool.ID, AssetKindTool, canonSemVer, canonVerID, effectiveEnv)
		for _, b := range boundDeps {
			addTarget(b.Kind, strings.TrimSpace(b.RefID), false, b.ExpectedSecretType, b.RequiredScope, strings.TrimSpace(b.EnvironmentID))
		}
	}
	// STD-04 / P1-4: Mandatory ALWAYS dominates optional across all constraint tuples for the same (kind, refID).
	hasMandatoryTarget := false
	for i := range targets {
		if mandatoryByDepKey[depBaseKey{kind: targets[i].kind, refID: targets[i].refID}] {
			targets[i].optional = false
		}
		if !targets[i].optional {
			hasMandatoryTarget = true
		}
	}
	if hasMandatoryTarget && s.boundaries == nil {
		res.RuntimeFreshnessState = "unverified"
		return finalize(EligibilityStateRuntimeUnavailable, "Settings dependency boundary port is unavailable for mandatory tool dependencies")
	}
	if s.boundaries != nil {
		for _, tgt := range targets {
			depEnv := effectiveEnv
			if depEnv == "" {
				depEnv = tgt.envID
			}
			depRes, depErr := s.boundaries.ValidateDependencyAvailability(ctx, auth, ValidateDependencyRequest{
				TenantRef:          tool.TenantID,
				EnvironmentID:      depEnv,
				RefID:              tgt.refID,
				Kind:               tgt.kind,
				TargetAssetKind:    AssetKindTool,
				ExpectedSecretType: tgt.expectedSecretType,
				RequiredScope:      tgt.requiredScope,
				CorrelationID:      corr,
			})
			if depErr != nil {
				if !tgt.optional {
					return finalize(EligibilityStateRuntimeUnavailable, "failed to assess Settings dependency boundary")
				}
				continue
			}
			// Strict allowlist: ONLY available or degraded may proceed (P1-6).
			if depRes.State == StudioDepStateAvailable || depRes.State == StudioDepStateDegraded {
				continue
			}
			switch depRes.State {
			case StudioDepStateUnauthorized:
				if !tgt.optional {
					return finalize(EligibilityStatePermissionBlocked, fmt.Sprintf("dependency %q is unauthorized for Studio consumption", tgt.refID))
				}
			case StudioDepStateIncompatible:
				if !tgt.optional {
					return finalize(EligibilityStateIncompatible, fmt.Sprintf("dependency %q is incompatible with tool %q", tgt.refID, tool.ID))
				}
			default:
				if !tgt.optional {
					res.RuntimeFreshnessState = string(depRes.State)
					return finalize(EligibilityStateRuntimeUnavailable, fmt.Sprintf("required dependency %q is %s", tgt.refID, depRes.State))
				}
			}
		}
	}

	// 6. Runtime availability & proof-bound freshness check (STD-09): shared strict evaluator checks
	// IsAvailable, HealthStatus=="available", CheckedAt/ExpiresAt strict bounds, ToolVersion & DependenciesDigest binding.
	evaluatedRT, rtOK := evaluateToolRuntimeHealthProof(tool, tool.RuntimeAvailability, now, s.effectiveRuntimeHealthMaxAge())
	if !rtOK {
		res.RuntimeFreshnessState = evaluatedRT.HealthStatus
		return finalize(EligibilityStateRuntimeUnavailable, evaluatedRT.Message)
	}

	return finalize(EligibilityStateEligible, "")
}

func mapToolDepKindToStudioKind(kind string) StudioDependencyKind {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "provider", "model-provider":
		return StudioDepKindProvider
	case "runtime", "runtime-host":
		return StudioDepKindRuntime
	case "integration":
		return StudioDepKindIntegration
	case "secret-reference", "secret_reference":
		return StudioDepKindSecretReference
	default:
		return ""
	}
}

// ListEligibilityAudit returns tenant- and environment-filtered immutable CAP-STD-007 audit provenance.
func (s *EligibilityService) ListEligibilityAudit(
	ctx context.Context,
	auth AuthContext,
	tenantRef, toolID string,
) ([]EligibilityAuditRecord, *ErrorEnvelope) {
	corr := s.nextID("corr-std007")
	if errEnv := ValidateTenantScope(auth, tenantRef, corr); errEnv != nil {
		return nil, errEnv
	}
	tenantID := strings.TrimSpace(tenantRef)
	if !auth.HasPermission(PermStudioLibraryRead) {
		return nil, NewError(ErrorCodePermissionDenied, "perm.studio.library.read is required", corr, 403, false)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]EligibilityAuditRecord, 0)
	for _, rec := range s.audit {
		if rec.TenantID != tenantID {
			continue
		}
		if toolID != "" && rec.ToolID != toolID {
			continue
		}
		if rec.EnvironmentID != "" && !EnvironmentVisibleToCaller(auth, rec.EnvironmentID) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// Permanently blocked REQ-PROD-006 execution verbs on EligibilityService.
func (s *EligibilityService) Invoke(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Eligibility assessment cannot execute tools (REQ-PROD-006)", s.nextID("corr-std007"), 400, false)
}
func (s *EligibilityService) Execute(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Eligibility assessment cannot execute tools (REQ-PROD-006)", s.nextID("corr-std007"), 400, false)
}
func (s *EligibilityService) Run(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Eligibility assessment cannot execute tools (REQ-PROD-006)", s.nextID("corr-std007"), 400, false)
}
func (s *EligibilityService) Call(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Eligibility assessment cannot execute tools (REQ-PROD-006)", s.nextID("corr-std007"), 400, false)
}
func (s *EligibilityService) Trigger(_ context.Context, _ AuthContext, _ any) error {
	return NewError(ErrorCodeExecutionBlocked, "Eligibility assessment cannot execute tools (REQ-PROD-006)", s.nextID("corr-std007"), 400, false)
}
