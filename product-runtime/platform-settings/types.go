// Package platformsettings implements the provider-neutral Platform Settings runtime
// contracts for CAP-SET-009 (Secret Reference Administrative Lifecycle, Rotation and
// Revocation) and Settings-owned Provider/Runtime/Integration health projections
// consumed by CMDR Studio (CAP-STD-015).
//
// Invariants:
//   - Reference-only / zero read-back: raw secrets, credentials, API keys, tokens,
//     and private keys are never accepted, stored, logged, or returned.
//   - Provider-neutral: no Vault/KMS/HSM or external provider SDK is bound.
//   - Reference rotation/revocation never claims external credential rotation/revocation
//     without an explicit observed outcome from a canonical technical owner.
//   - Single-tenant mandatory isolation with optional validated environment scope.
package platformsettings

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Canonical permission identifiers (CAP-SET-009 §21; dual namespaces preserved without bulk rename).
const (
	PermPlatformSettingsSecretRefRead   = "perm.platform-settings.secret-reference.read"
	PermPlatformSettingsSecretRefManage = "perm.platform-settings.secret-reference.manage"
	PermSettingsSecretReadMetadata      = "perm.settings.secret.read-metadata"
	PermSettingsSecretManage            = "perm.settings.secret.manage"

	PermPlatformSettingsDependencyRead   = "perm.platform-settings.dependency.read"
	PermPlatformSettingsDependencyManage = "perm.platform-settings.dependency.manage"
	PermPlatformSettingsHealthReport     = "perm.platform-settings.health.report"

	CanonicalOwnerSettings = "Settings"
	MaskedSecretMarker     = "***"
	maxIdentifierLen       = 128
	maxTextFieldLen        = 1024
	maxSnapshotBytes       = 16 << 20 // 16 MiB atomic persistence cap
)

// Sentinel errors for Platform Settings contracts.
var (
	ErrMissingTenant            = errors.New("missing-tenant")
	ErrCrossTenant              = errors.New("cross-tenant-forbidden")
	ErrCrossEnvironment         = errors.New("cross-environment-forbidden")
	ErrWildcardScope            = errors.New("wildcard-scope-forbidden")
	ErrInvalidIdentifier        = errors.New("invalid-identifier")
	ErrPermissionDenied         = errors.New("permission-denied")
	ErrRawSecretRejected        = errors.New("raw-secret-material-rejected")
	ErrNotFound                 = errors.New("not-found")
	ErrAlreadyExists            = errors.New("already-exists")
	ErrVersionConflict          = errors.New("version-conflict")
	ErrInvalidState             = errors.New("invalid-state")
	ErrInvalidTransition        = errors.New("invalid-state-transition")
	ErrSoDViolation             = errors.New("sod-violation")
	ErrStepUpRequired           = errors.New("step-up-required")
	ErrGovernancePolicyBlocked  = errors.New("governance-policy-blocked")
	ErrExternalOwnerUnassigned  = errors.New("external-owner-unassigned")
	ErrOfflineMutationForbidden = errors.New("offline-mutation-forbidden")
	ErrSnapshotTooLarge         = errors.New("snapshot-too-large")
	ErrCorruptSnapshot          = errors.New("corrupt-snapshot")
	ErrInvalidTimestamp         = errors.New("invalid-timestamp")
	ErrStaleHealthEvidence      = errors.New("stale-health-evidence")
	ErrUnauthorizedHealthReport = errors.New("unauthorized-health-report")
	ErrInvalidDependencyKind    = errors.New("invalid-dependency-kind")
)

// SecretReferenceState represents the exact 5 canonical states under CAP-SET-009 §14.
type SecretReferenceState string

const (
	SecretRefStatePending  SecretReferenceState = "pending"
	SecretRefStateActive   SecretReferenceState = "active"
	SecretRefStateRotating SecretReferenceState = "rotating"
	SecretRefStateExpired  SecretReferenceState = "expired"
	SecretRefStateRevoked  SecretReferenceState = "revoked"
)

// IsValid reports whether s is one of the 5 canonical CAP-SET-009 states.
func (s SecretReferenceState) IsValid() bool {
	switch s {
	case SecretRefStatePending, SecretRefStateActive, SecretRefStateRotating,
		SecretRefStateExpired, SecretRefStateRevoked:
		return true
	default:
		return false
	}
}

// ExternalOperationStatus tracks external secret operation state without fabricating success.
type ExternalOperationStatus string

const (
	ExternalOpStatusUnknown         ExternalOperationStatus = "unknown"
	ExternalOpStatusPending         ExternalOperationStatus = "pending"
	ExternalOpStatusObservedSuccess ExternalOperationStatus = "observed-success"
	ExternalOpStatusObservedError   ExternalOperationStatus = "observed-error"
)

// AuthContext carries server-resolved principal, scope, permissions, and step-up context.
type AuthContext struct {
	PrincipalID            string          `json:"principal_id"`
	TenantID               string          `json:"tenant_id"`
	EnvironmentID          string          `json:"environment_id,omitempty"`
	AuthorizedTenants      []string        `json:"authorized_tenants,omitempty"`
	AuthorizedEnvironments []string        `json:"authorized_environments,omitempty"`
	Permissions            map[string]bool `json:"permissions,omitempty"`
	StepUpVerified         bool            `json:"step_up_verified,omitempty"`
	StepUpVerifiedAt       time.Time       `json:"step_up_verified_at,omitempty"`
	StepUpEvidenceRef      string          `json:"step_up_evidence_ref,omitempty"`
	Offline                bool            `json:"offline,omitempty"`
}

// NewAuthContext builds an AuthContext with normalized permission entries.
func NewAuthContext(principalID, tenantID string, permissions ...string) AuthContext {
	perms := make(map[string]bool, len(permissions))
	for _, p := range permissions {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			perms[trimmed] = true
		}
	}
	return AuthContext{
		PrincipalID:       principalID,
		TenantID:          tenantID,
		AuthorizedTenants: []string{tenantID},
		Permissions:       perms,
	}
}

// WithEnvironment returns a copy of AuthContext bound to an active environment and allowed list.
func (a AuthContext) WithEnvironment(envID string, authorizedEnvs ...string) AuthContext {
	a.EnvironmentID = envID
	if len(authorizedEnvs) > 0 {
		a.AuthorizedEnvironments = append([]string(nil), authorizedEnvs...)
	}
	return a
}

// WithStepUp returns a copy of AuthContext carrying server-verified step-up authentication evidence.
func (a AuthContext) WithStepUp(verifiedAt time.Time, evidenceRef string) AuthContext {
	a.StepUpVerified = true
	a.StepUpVerifiedAt = verifiedAt
	a.StepUpEvidenceRef = evidenceRef
	return a
}

// HasPermission checks canonical permissions including dual-namespace aliases (CAP-SET-009 §21).
func (a AuthContext) HasPermission(perm string) bool {
	if a.Permissions == nil {
		return false
	}
	if a.Permissions[perm] {
		return true
	}
	switch perm {
	case PermPlatformSettingsSecretRefRead:
		return a.Permissions[PermSettingsSecretReadMetadata]
	case PermSettingsSecretReadMetadata:
		return a.Permissions[PermPlatformSettingsSecretRefRead]
	case PermPlatformSettingsSecretRefManage:
		return a.Permissions[PermSettingsSecretManage]
	case PermSettingsSecretManage:
		return a.Permissions[PermPlatformSettingsSecretRefManage]
	default:
		return false
	}
}

// CanReadSecretReference reports whether the caller can inspect non-secret metadata.
func (a AuthContext) CanReadSecretReference() bool {
	return a.HasPermission(PermPlatformSettingsSecretRefRead) || a.HasPermission(PermPlatformSettingsSecretRefManage)
}

// CanManageSecretReference reports whether the caller can mutate Secret Reference lifecycle metadata.
func (a AuthContext) CanManageSecretReference() bool {
	return a.HasPermission(PermPlatformSettingsSecretRefManage)
}

// SecretReference is the canonical Platform Settings opaque reference object (CAP-SET-009).
// It NEVER holds a raw secret value, password, token, API key, certificate, or private key.
type SecretReference struct {
	RefID                       string                   `json:"ref_id"`
	Owner                       string                   `json:"owner"` // Always "Settings"
	TenantID                    string                   `json:"tenant_id"`
	EnvironmentID               string                   `json:"environment_id,omitempty"`
	Version                     uint64                   `json:"version"`
	State                       SecretReferenceState     `json:"state"`
	Purpose                     string                   `json:"purpose"`
	SecretType                  string                   `json:"secret_type"`
	OpaqueLocator               string                   `json:"opaque_locator"`
	AccessPolicyRef             string                   `json:"access_policy_ref,omitempty"`
	AllowedConsumers            []string                 `json:"allowed_consumers,omitempty"`
	AllowedScopes               []string                 `json:"allowed_scopes,omitempty"`
	CreatedBy                   string                   `json:"created_by"`
	UpdatedBy                   string                   `json:"updated_by"`
	CreatedAt                   time.Time                `json:"created_at"`
	UpdatedAt                   time.Time                `json:"updated_at"`
	RotatedAt                   time.Time                `json:"rotated_at,omitempty"`
	ExpiresAt                   time.Time                `json:"expires_at,omitempty"`
	RevokedAt                   time.Time                `json:"revoked_at,omitempty"`
	RevocationReason            string                   `json:"revocation_reason,omitempty"`
	ExternalRotationStatus      ExternalOperationStatus  `json:"external_rotation_status"`
	ExternalRevocationStatus    ExternalOperationStatus  `json:"external_revocation_status"`
	LastObservedExternalOutcome *ObservedExternalOutcome `json:"last_observed_external_outcome,omitempty"`
	ProvenanceChain             []string                 `json:"provenance_chain,omitempty"`
}

// String implements fmt.Stringer with strictly masked non-secret metadata.
func (s SecretReference) String() string {
	return fmt.Sprintf("SecretReference{ref_id=%q, owner=%q, tenant=%q, env=%q, state=%q, version=%d, value=%s}",
		s.RefID, CanonicalOwnerSettings, s.TenantID, s.EnvironmentID, s.State, s.Version, MaskedSecretMarker)
}

// Clone returns a deep copy of SecretReference preventing shared slice/pointer mutation.
func (s *SecretReference) Clone() *SecretReference {
	if s == nil {
		return nil
	}
	cp := *s
	if s.AllowedConsumers != nil {
		cp.AllowedConsumers = append([]string(nil), s.AllowedConsumers...)
	}
	if s.AllowedScopes != nil {
		cp.AllowedScopes = append([]string(nil), s.AllowedScopes...)
	}
	if s.ProvenanceChain != nil {
		cp.ProvenanceChain = append([]string(nil), s.ProvenanceChain...)
	}
	if s.LastObservedExternalOutcome != nil {
		oc := *s.LastObservedExternalOutcome
		cp.LastObservedExternalOutcome = &oc
	}
	return &cp
}

// ExternalOperationHandoff represents a Settings handoff to an external canonical technical
// owner for underlying secret rotation or revocation (CAP-SET-009 §16, §17, §25).
type ExternalOperationHandoff struct {
	HandoffID            string    `json:"handoff_id"`
	RefID                string    `json:"ref_id"`
	TenantID             string    `json:"tenant_id"`
	EnvironmentID        string    `json:"environment_id,omitempty"`
	ReferenceVersion     uint64    `json:"reference_version"`
	Operation            string    `json:"operation"` // "rotate-underlying-secret" | "revoke-underlying-credential"
	TargetTechnicalOwner string    `json:"target_technical_owner,omitempty"`
	ActorPrincipalID     string    `json:"actor_principal_id"`
	Constraints          []string  `json:"constraints,omitempty"`
	CorrelationID        string    `json:"correlation_id"`
	PreparedAt           time.Time `json:"prepared_at"`
	Status               string    `json:"status"` // "handoff-prepared" | "blocked-no-canonical-owner"
	ExecutedBySettings   bool      `json:"executed_by_settings"`
	OwnershipRetainedBy  string    `json:"ownership_retained_by"`
}

// ObservedExternalOutcome records a real outcome reported by an external technical owner.
// Settings never fabricates or infers external rotation/revocation success.
type ObservedExternalOutcome struct {
	OutcomeID      string    `json:"outcome_id"`
	HandoffID      string    `json:"handoff_id"`
	RefID          string    `json:"ref_id"`
	TenantID       string    `json:"tenant_id"`
	TechnicalOwner string    `json:"technical_owner"`
	Operation      string    `json:"operation"`
	Result         string    `json:"result"` // "success" | "error"
	Summary        string    `json:"summary"`
	CorrelationID  string    `json:"correlation_id"`
	ObservedAt     time.Time `json:"observed_at"`
	RecordedBy     string    `json:"recorded_by"`
}

// AdministrativeAuditEvent is the immutable SET-AUD-001 audit record emitted for every operation.
type AdministrativeAuditEvent struct {
	EventID          string               `json:"event_id"`
	CorrelationID    string               `json:"correlation_id"`
	ActorPrincipalID string               `json:"actor_principal_id"`
	TenantID         string               `json:"tenant_id"`
	EnvironmentID    string               `json:"environment_id,omitempty"`
	RefID            string               `json:"ref_id"`
	Action           string               `json:"action"`
	Outcome          string               `json:"outcome"` // "allowed" | "denied"
	Reason           string               `json:"reason,omitempty"`
	BeforeState      SecretReferenceState `json:"before_state,omitempty"`
	AfterState       SecretReferenceState `json:"after_state,omitempty"`
	BeforeVersion    uint64               `json:"before_version,omitempty"`
	AfterVersion     uint64               `json:"after_version,omitempty"`
	Timestamp        time.Time            `json:"timestamp"`
}

// SoDCheckRequest carries context for Separation of Duties verification (CAP-SET-009 §3, §22).
type SoDCheckRequest struct {
	TenantID         string
	EnvironmentID    string
	RefID            string
	Action           string
	ActorPrincipalID string
	CreatedBy        string
	UpdatedBy        string
}

// SoDPolicy enforces Separation of Duties checks server-side.
type SoDPolicy interface {
	CheckSeparationOfDuties(ctx context.Context, req SoDCheckRequest) (bool, string, error)
}

// StepUpCheckRequest carries context for step-up authentication verification.
type StepUpCheckRequest struct {
	TenantID          string
	EnvironmentID     string
	RefID             string
	Action            string
	ActorPrincipalID  string
	StepUpVerified    bool
	StepUpVerifiedAt  time.Time
	StepUpEvidenceRef string
	Now               time.Time
}

// StepUpPolicy verifies fresh step-up authentication for sensitive administrative mutations.
type StepUpPolicy interface {
	VerifyStepUp(ctx context.Context, req StepUpCheckRequest) (bool, string, error)
}

// Class2GovernanceRequest carries context for OPEN-013 Class-2 governance policy checks.
type Class2GovernanceRequest struct {
	TenantID         string
	EnvironmentID    string
	RefID            string
	Action           string
	ActorPrincipalID string
	Reason           string
}

// Class2GovernanceGate is the explicit OPEN-013 policy hook for Class-2 mutations.
type Class2GovernanceGate interface {
	EvaluateClass2Authority(ctx context.Context, req Class2GovernanceRequest) (bool, string, error)
}

// DefaultStepUpPolicy enforces non-stale step-up authentication on sensitive reference mutations.
type DefaultStepUpPolicy struct {
	MaxAge time.Duration
}

// VerifyStepUp ensures the caller holds a fresh, evidenced step-up verification.
func (p DefaultStepUpPolicy) VerifyStepUp(_ context.Context, req StepUpCheckRequest) (bool, string, error) {
	maxAge := p.MaxAge
	if maxAge <= 0 {
		maxAge = 15 * time.Minute
	}
	if !req.StepUpVerified || strings.TrimSpace(req.StepUpEvidenceRef) == "" || req.StepUpVerifiedAt.IsZero() {
		return false, "step-up authentication evidence is required", nil
	}
	if req.StepUpVerifiedAt.After(req.Now.Add(1 * time.Minute)) {
		return false, "step-up verification timestamp is in the future", nil
	}
	if req.Now.Sub(req.StepUpVerifiedAt) > maxAge {
		return false, "step-up verification has expired", nil
	}
	return true, "", nil
}

// CreatorDistinctSoDPolicy prevents the same principal who registered a Secret Reference
// from approving/completing sensitive rotation or revocation when SoD is enforced.
type CreatorDistinctSoDPolicy struct{}

// CheckSeparationOfDuties enforces dual-control on sensitive lifecycle actions.
func (CreatorDistinctSoDPolicy) CheckSeparationOfDuties(_ context.Context, req SoDCheckRequest) (bool, string, error) {
	if strings.TrimSpace(req.ActorPrincipalID) == "" {
		return false, "actor principal is required for SoD verification", nil
	}
	switch req.Action {
	case "complete-rotation", "revoke-reference":
		if req.CreatedBy != "" && req.ActorPrincipalID == req.CreatedBy {
			return false, "separation of duties forbids creator from performing " + req.Action, nil
		}
	}
	return true, "", nil
}

var (
	rawPEMPattern        = regexp.MustCompile(`(?i)-----\s*BEGIN\s+[A-Z0-9 ]*(?:PRIVATE\s+KEY|CERTIFICATE|OPENSSH|PGP)`)
	rawAuthHeaderPattern = regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic|token|apikey|digest)\s+[^\s,;}"']{4,}`)
	rawBearerPattern     = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	rawCredURLPattern    = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]{1,15}://[^/\s:@]+:[^/\s@]+@`)
	rawTokenPrefixRegex  = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	rawSecretAssignRegex = regexp.MustCompile(`(?i)\b(?:password|passphrase|secret(?:_value)?|raw_secret|api[_-]?key|access[_-]?key|private[_-]?key|client[_-]?secret|token)["']?\s*[:=]\s*["']?[^\s,;}\]"]{4,}`)
)

// containsRawSecretMaterial detects embedded raw secrets, tokens, private keys, or credential URLs.
func containsRawSecretMaterial(value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	return rawPEMPattern.MatchString(value) ||
		rawAuthHeaderPattern.MatchString(value) ||
		rawBearerPattern.MatchString(value) ||
		rawCredURLPattern.MatchString(value) ||
		rawTokenPrefixRegex.MatchString(value) ||
		rawSecretAssignRegex.MatchString(value)
}

func isWildcardScope(v string) bool {
	trimmed := strings.TrimSpace(v)
	return trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all") ||
		strings.Contains(trimmed, "*") || strings.Contains(trimmed, "%")
}

func validIdentifier(v string) bool {
	if v == "" || len(v) > maxIdentifierLen || !utf8.ValidString(v) {
		return false
	}
	if v != strings.TrimSpace(v) || strings.Contains(v, "..") || containsRawSecretMaterial(v) {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
		if r == '/' || r == '\\' || r == '*' || r == '%' {
			return false
		}
	}
	return true
}

func sanitizeAuditIdentifier(v string) string {
	if v == "" {
		return ""
	}
	if !validIdentifier(v) {
		return "[REDACTED]"
	}
	return v
}

func sanitizeAuditReason(v string) string {
	if v == "" {
		return ""
	}
	if !validSafeText(v) {
		return "[REDACTED]"
	}
	return strings.TrimSpace(v)
}

func validSafeText(v string) bool {
	if len(v) > maxTextFieldLen || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
		if unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return !containsRawSecretMaterial(v)
}

func containsExact(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func validateCallerScope(auth AuthContext, targetTenant, targetEnv string) error {
	if strings.TrimSpace(auth.PrincipalID) == "" || !validIdentifier(auth.PrincipalID) {
		return fmt.Errorf("%w: caller principal_id is required and must be valid", ErrPermissionDenied)
	}
	if strings.TrimSpace(auth.TenantID) == "" || strings.TrimSpace(targetTenant) == "" {
		return ErrMissingTenant
	}
	if isWildcardScope(auth.TenantID) || isWildcardScope(targetTenant) {
		return ErrWildcardScope
	}
	if !validIdentifier(auth.TenantID) || !validIdentifier(targetTenant) {
		return ErrInvalidIdentifier
	}
	if auth.TenantID != targetTenant {
		return ErrCrossTenant
	}
	if len(auth.AuthorizedTenants) > 0 && !containsExact(auth.AuthorizedTenants, targetTenant) {
		return ErrCrossTenant
	}
	if auth.EnvironmentID != "" {
		if isWildcardScope(auth.EnvironmentID) {
			return ErrWildcardScope
		}
		if !validIdentifier(auth.EnvironmentID) {
			return ErrInvalidIdentifier
		}
		if len(auth.AuthorizedEnvironments) > 0 && !containsExact(auth.AuthorizedEnvironments, auth.EnvironmentID) {
			return ErrCrossEnvironment
		}
	}
	for _, ae := range auth.AuthorizedEnvironments {
		if isWildcardScope(ae) {
			return ErrWildcardScope
		}
		if !validIdentifier(ae) {
			return ErrInvalidIdentifier
		}
	}
	if targetEnv != "" {
		if isWildcardScope(targetEnv) {
			return ErrWildcardScope
		}
		if !validIdentifier(targetEnv) {
			return ErrInvalidIdentifier
		}
		if auth.EnvironmentID != "" && auth.EnvironmentID != targetEnv {
			return ErrCrossEnvironment
		}
		if len(auth.AuthorizedEnvironments) > 0 && !containsExact(auth.AuthorizedEnvironments, targetEnv) {
			return ErrCrossEnvironment
		}
		if auth.EnvironmentID == "" && len(auth.AuthorizedEnvironments) == 0 {
			return ErrCrossEnvironment
		}
	}
	return nil
}
