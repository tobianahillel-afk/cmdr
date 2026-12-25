package workqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// Canonical Command, Shared, Investigate & Govern permissions (permission-catalog.md).
	PermCommandRead               = "perm.command.read"
	PermCommandCoordinate         = "perm.command.coordinate"
	PermIncidentRead              = "perm.command.incident.read"
	PermIncidentManage            = "perm.command.incident.manage"
	PermAlertRead                 = "perm.command.alert.read"
	PermAlertManage               = "perm.command.alert.manage"
	PermSignalRead                = "perm.command.signal.read"
	PermSignalManage              = "perm.command.signal.manage"
	PermDetectionRead             = "perm.command.detection.read"
	PermDetectionManage           = "perm.command.detection.manage"
	PermTaskManage                = "perm.command.task.manage"
	PermCommandSavedViewShare     = "perm.command.saved-view.share"
	PermSettingsTenantRead        = "perm.platform-settings.tenant.read"
	PermSettingsTenantManage      = "perm.platform-settings.tenant.manage"
	permSettingsTenantReadAlias   = "perm.settings.tenant.read"
	permSettingsTenantManageAlias = "perm.settings.tenant.manage"
	PermSharedSavedViewRead       = "perm.shared-capabilities.saved-view.read"
	PermSharedSavedViewManage     = "perm.shared-capabilities.saved-view.manage"
	PermSharedEntityRead          = "perm.shared-capabilities.entity.read"
	PermSharedEntityManage        = "perm.shared-capabilities.entity.manage"
	PermSharedReportExport        = "perm.shared.report.export"
	PermInvestigateCaseRead       = "perm.investigate.case.read"
	PermInvestigateCaseCreate     = "perm.investigate.case.create"
	PermGovernActionRequestCreate = "perm.govern.action-request.create"
	PermGovernResultRead          = "perm.govern.result.read"

	// Govern-exclusive permissions Command MUST NEVER locally exercise.
	permGovernDecisionApprove     = "perm.govern.decision.approve"
	permGovernResponseRunExecute  = "perm.govern.response-run.execute"
	permGovernResponseRunRollback = "perm.govern.response-run.rollback"

	maxCommandStoreBytes = 4 << 20
)

var (
	ErrCommandUnauthorized           = errors.New("command: unauthorized")
	ErrCommandPolicyRequired         = errors.New("command: OPEN-013 Class-2 policy port required")
	ErrCommandMSSPReadOnly           = errors.New("command: ADR-0008 MSSP aggregated views are strictly read-only")
	ErrCommandInvalidInput           = errors.New("command: invalid input")
	ErrCommandNotFound               = errors.New("command: not found")
	ErrCommandConflict               = errors.New("command: version or state conflict")
	ErrCommandInvariant              = errors.New("command: canonical invariant violation")
	ErrCommandStaleMutation          = errors.New("command: stale or unavailable source blocks unsafe mutation")
	ErrCommandStoreInvalid           = errors.New("command: invalid durable store")
	ErrCommandGovernBoundary         = errors.New("command: Govern decision/execution authority cannot run locally in Command")
	ErrCommandPreviewRequired        = errors.New("command: valid bulk preview required before execution")
	ErrCommandExternalUnavailable    = errors.New("command: authoritative external owner unavailable")
	ErrCommandOwnerAuthorityRequired = errors.New("command: privileged owner service authority required")
)

var (
	cmdIDSeq         uint64
	cmdSecretTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	cmdSecretKVRe    = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	cmdPEMRe         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

func cmdContainsRawSecret(v string) bool {
	return cmdPEMRe.MatchString(v) || cmdSecretTokenRe.MatchString(v) || cmdSecretKVRe.MatchString(v)
}

func cmdHasUnsafeRunes(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

func cmdValidStrictID(v string) bool {
	if len(v) == 0 || len(v) > 128 || !utf8.ValidString(v) || strings.TrimSpace(v) != v {
		return false
	}
	if cmdHasUnsafeRunes(v) || strings.ContainsAny(v, "*% \t\r\n") || strings.EqualFold(v, "all") || cmdContainsRawSecret(v) {
		return false
	}
	return true
}

func cmdValidBoundedID(v string, maxBytes int) bool {
	return len(v) <= maxBytes && cmdValidStrictID(v)
}

func cmdValidFreeText(v string, maxBytes int) bool {
	tr := strings.TrimSpace(v)
	if len(tr) == 0 || tr == "*" || len(v) > maxBytes || !utf8.ValidString(v) {
		return false
	}
	if cmdHasUnsafeRunes(v) || cmdContainsRawSecret(v) {
		return false
	}
	return true
}

func cmdValidOptionalText(v string, maxBytes int) bool {
	if v == "" {
		return true
	}
	return cmdValidFreeText(v, maxBytes)
}

func cmdValidRFC3339(v string) bool {
	if len(v) == 0 || len(v) > 48 || strings.TrimSpace(v) != v || cmdHasUnsafeRunes(v) {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	return err == nil && !t.IsZero()
}

func newCommandID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	seq := atomic.AddUint64(&cmdIDSeq, 1)
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), seq)
}

// -------------------------------------------------------------------------
// Canonical §14 State Enums & Policies (CAP-CMD-101..110)
// -------------------------------------------------------------------------

type DeploymentMode string

const (
	DeploymentInternal DeploymentMode = "internal"
	DeploymentMSSP     DeploymentMode = "mssp"
)

func (m DeploymentMode) IsValid() bool {
	return m == DeploymentInternal || m == DeploymentMSSP
}

type IncidentState string

// Canonical 11 CAP-CMD-106 §14 Incident functional states.
const (
	IncidentNew             IncidentState = "new"
	IncidentTriaged         IncidentState = "triaged"
	IncidentAssigned        IncidentState = "assigned"
	IncidentInProgress      IncidentState = "in-progress"
	IncidentBlocked         IncidentState = "blocked"
	IncidentPendingExternal IncidentState = "pending-external"
	IncidentPendingDecision IncidentState = "pending-decision"
	IncidentMonitoring      IncidentState = "monitoring"
	IncidentResolved        IncidentState = "resolved"
	IncidentClosed          IncidentState = "closed"
	IncidentReopened        IncidentState = "reopened"
)

func (s IncidentState) IsValid() bool {
	switch s {
	case IncidentNew, IncidentTriaged, IncidentAssigned, IncidentInProgress,
		IncidentBlocked, IncidentPendingExternal, IncidentPendingDecision,
		IncidentMonitoring, IncidentResolved, IncidentClosed, IncidentReopened:
		return true
	default:
		return false
	}
}

type TaskState string

// Canonical 10 CAP-CMD-107 §14 Task functional states.
const (
	TaskOpen            TaskState = "open"
	TaskAssigned        TaskState = "assigned"
	TaskInProgress      TaskState = "in-progress"
	TaskBlocked         TaskState = "blocked"
	TaskPendingExternal TaskState = "pending-external"
	TaskPendingDecision TaskState = "pending-decision"
	TaskVerification    TaskState = "verification"
	TaskDone            TaskState = "done"
	TaskCancelled       TaskState = "cancelled"
	TaskReopened        TaskState = "reopened"
)

func (s TaskState) IsValid() bool {
	switch s {
	case TaskOpen, TaskAssigned, TaskInProgress, TaskBlocked,
		TaskPendingExternal, TaskPendingDecision, TaskVerification,
		TaskDone, TaskCancelled, TaskReopened:
		return true
	default:
		return false
	}
}

func (s TaskState) IsTerminal() bool {
	return s == TaskDone || s == TaskCancelled
}

type EscalationType string

const (
	EscalationFunctional   EscalationType = "functional"
	EscalationHierarchical EscalationType = "hierarchical"
	EscalationTechnical    EscalationType = "technical"
	EscalationInvestigate  EscalationType = "investigate"
	EscalationGovern       EscalationType = "govern"
)

func (t EscalationType) IsValid() bool {
	switch t {
	case EscalationFunctional, EscalationHierarchical, EscalationTechnical, EscalationInvestigate, EscalationGovern:
		return true
	default:
		return false
	}
}

type EscalationState string

// Canonical 7 CAP-CMD-110 §14 Escalation functional states.
const (
	EscalationDrafted         EscalationState = "drafted"
	EscalationSent            EscalationState = "sent"
	EscalationAccepted        EscalationState = "accepted"
	EscalationDeclined        EscalationState = "declined"
	EscalationReturnedForInfo EscalationState = "returned-for-information"
	EscalationExpired         EscalationState = "expired"
	EscalationCancelled       EscalationState = "cancelled"
)

func (s EscalationState) IsValid() bool {
	switch s {
	case EscalationDrafted, EscalationSent, EscalationAccepted, EscalationDeclined,
		EscalationReturnedForInfo, EscalationExpired, EscalationCancelled:
		return true
	default:
		return false
	}
}

func isValidCanonicalBulkJobState(s string) bool {
	switch s {
	case "prepared", "validated", "executing", "partial-success", "completed", "cancelled", "conflicted":
		return true
	default:
		return false
	}
}

// checkFreshnessForMutation enforces CAP-CMD-109 / CMD-06 fail-closed freshness before unsafe mutations.
// Nil, malformed, future, expired, incomplete, stale, unavailable, unknown, or stale-partial metadata ALWAYS blocks.
func checkFreshnessForMutation(sf *SourceFreshness, now time.Time) (*FreshnessProjection, error) {
	return checkFreshnessForMutationStrict(sf, now)
}

// -------------------------------------------------------------------------
// Caller Context & Fail-Closed OPEN-013 / ADR-0008 Authorization
// -------------------------------------------------------------------------

type CommandCallerContext struct {
	ActorRef               string
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	Permissions            []string
	DeploymentMode         DeploymentMode
	MSSPAggregatedView     bool
	CorrelationID          string
}

type CommandClass2PolicyRequest struct {
	ActorRef       string
	TenantRef      string
	EnvironmentRef string
	Capability     string
	Action         string
	TargetID       string
	DeploymentMode DeploymentMode
	CorrelationID  string
}

// CommandClass2PolicyPort enforces OPEN-013 fail-closed authorization for every Class-2 Command mutation.
type CommandClass2PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req CommandClass2PolicyRequest) (bool, string, error)
}

func cmdHasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

func cmdValidateCaller(c CommandCallerContext) (DeploymentMode, error) {
	// ActorRef <= 120 ensures "command:" + ActorRef stays <= 128 bytes for FactorsOwner validators.
	if !cmdValidBoundedID(c.ActorRef, 120) || !cmdValidStrictID(c.TenantRef) || !cmdValidStrictID(c.EnvironmentRef) {
		return "", ErrCommandInvalidInput
	}
	if c.CorrelationID != "" && !cmdValidStrictID(c.CorrelationID) {
		return "", ErrCommandInvalidInput
	}
	mode := c.DeploymentMode
	if mode == "" {
		mode = DeploymentInternal
	}
	if !mode.IsValid() {
		return "", ErrCommandInvalidInput
	}
	for _, p := range c.Permissions {
		if !cmdValidStrictID(p) {
			return "", ErrCommandInvalidInput
		}
	}
	if !cmdHasScope(c.AuthorizedTenants, c.TenantRef) || !cmdHasScope(c.AuthorizedEnvironments, c.EnvironmentRef) {
		return "", ErrCommandUnauthorized
	}
	return mode, nil
}

func cmdSanitizeActors(in []string, exclude string) ([]string, error) {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if !cmdValidStrictID(raw) {
			return nil, ErrCommandInvalidInput
		}
		if raw == exclude || seen[raw] {
			continue
		}
		seen[raw] = true
		out = append(out, raw)
	}
	sort.Strings(out)
	return out, nil
}

// -------------------------------------------------------------------------
// Domain Records (Persisted Atomically in FileCommandStore)
// -------------------------------------------------------------------------

type CommandAuditEntry struct {
	AuditID       string    `json:"audit_id"`
	Timestamp     time.Time `json:"timestamp"`
	ActorRef      string    `json:"actor_ref"`
	Action        string    `json:"action"`
	Capability    string    `json:"capability"`
	TargetKind    string    `json:"target_kind"`
	TargetID      string    `json:"target_id"`
	Rationale     string    `json:"rationale,omitempty"`
	CorrelationID string    `json:"correlation_id,omitempty"`
}

type OwnershipPeriod struct {
	OwnerRef   string     `json:"owner_ref,omitempty"`
	TeamRef    string     `json:"team_ref,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	ChangedBy  string     `json:"changed_by"`
	Provenance string     `json:"provenance"`
	Reason     string     `json:"reason,omitempty"`
}

type AssignmentProposal struct {
	ProposalID        string     `json:"proposal_id"`
	ProposedOwner     string     `json:"proposed_owner"`
	ProposedTeam      string     `json:"proposed_team,omitempty"`
	ProposedBy        string     `json:"proposed_by"`
	AIProposed        bool       `json:"ai_proposed,omitempty"`
	AgentRef          string     `json:"agent_ref,omitempty"`
	AgentVersion      string     `json:"agent_version,omitempty"`
	Rationale         string     `json:"rationale"`
	Effective         bool       `json:"effective"` // Always false: proposals never silently change ownership.
	Status            string     `json:"status"`    // "pending", "accepted", "declined", "superseded", "expired"
	TargetRevision    uint64     `json:"target_revision,omitempty"`
	TargetState       string     `json:"target_state,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	DispositionReason string     `json:"disposition_reason,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

type FactorSuggestion struct {
	SuggestionID string    `json:"suggestion_id"`
	Dimension    string    `json:"dimension"` // "priority", "urgency", "impact"
	Value        string    `json:"value"`
	ProposedBy   string    `json:"proposed_by"`
	AIProposed   bool      `json:"ai_proposed,omitempty"`
	Rationale    string    `json:"rationale"`
	AutoApplied  bool      `json:"auto_applied"` // Always false (CAP-CMD-104).
	CreatedAt    time.Time `json:"created_at"`
}

type FactorDivergenceNote struct {
	NoteID      string    `json:"note_id"`
	Dimensions  []string  `json:"dimensions"`
	Explanation string    `json:"explanation"`
	AuthorRef   string    `json:"author_ref"`
	RecordedAt  time.Time `json:"recorded_at"`
}

type SourceFactorContest struct {
	ContestID      string     `json:"contest_id"`
	Dimension      string     `json:"dimension"` // "severity" or "confidence"
	ClaimedValue   string     `json:"claimed_value"`
	TargetSource   string     `json:"target_source"`
	Rationale      string     `json:"rationale"`
	AuthorRef      string     `json:"author_ref"`
	SourceMutated  bool       `json:"source_mutated"` // Always false: routed back to source owner.
	DeliveryStatus string     `json:"delivery_status,omitempty"`
	OwnerReceiptID string     `json:"owner_receipt_id,omitempty"`
	OutboxID       string     `json:"outbox_id,omitempty"`
	TransmittedAt  *time.Time `json:"transmitted_at,omitempty"`
	SubmittedAt    time.Time  `json:"submitted_at"`
}

type SLAPauseInterval struct {
	PausedAt  time.Time  `json:"paused_at"`
	ResumedAt *time.Time `json:"resumed_at,omitempty"`
	ActorRef  string     `json:"actor_ref"`
	Reason    string     `json:"reason"`
	Timezone  string     `json:"timezone"`
}

type StalenessAck struct {
	AckID          string    `json:"ack_id"`
	ActorRef       string    `json:"actor_ref"`
	ObservedState  string    `json:"observed_state"`
	Rationale      string    `json:"rationale"`
	MarkedCurrent  bool      `json:"marked_current"` // Always false (CAP-CMD-109).
	ValidationTask string    `json:"validation_task_id,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledged_at"`
}

type CommandAlertRecord struct {
	AlertID        string    `json:"alert_id"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	Kind           string    `json:"kind"` // "alert" or "signal"
	DedupKey       string    `json:"dedup_key"`
	Severity       string    `json:"severity"`
	Confidence     string    `json:"confidence,omitempty"`
	Status         string    `json:"status"`
	Disposition    string    `json:"disposition,omitempty"`
	SourceRef      string    `json:"source_ref"`
	SourceVersion  string    `json:"source_version"`
	ObservedAt     time.Time `json:"observed_at"`
	IngestedAt     time.Time `json:"ingested_at"`
}

type CommandIncidentRecord struct {
	IncidentID        string                 `json:"incident_id"`
	TenantRef         string                 `json:"tenant_ref"`
	EnvironmentRef    string                 `json:"environment_ref"`
	DeploymentMode    DeploymentMode         `json:"deployment_mode"`
	DedupKey          string                 `json:"dedup_key,omitempty"`
	Title             string                 `json:"title"`
	BusinessImpact    string                 `json:"business_impact,omitempty"`
	NextAction        string                 `json:"next_action,omitempty"`
	NextActionDueAt   string                 `json:"next_action_due_at,omitempty"`
	State             IncidentState          `json:"state"`
	PriorState        IncidentState          `json:"prior_state,omitempty"`
	DuplicateOfID     string                 `json:"duplicate_of_id,omitempty"`
	OwnerRef          string                 `json:"owner_ref,omitempty"`
	TeamRef           string                 `json:"team_ref,omitempty"`
	AssignmentState   string                 `json:"assignment_state,omitempty"`
	ContributorRefs   []string               `json:"contributor_refs,omitempty"`
	WatcherRefs       []string               `json:"watcher_refs,omitempty"`
	OwnershipHistory  []OwnershipPeriod      `json:"ownership_history,omitempty"`
	Proposals         []AssignmentProposal   `json:"assignment_proposals,omitempty"`
	Factors           AuthorizedFactors      `json:"factors"` // 6 distinct dimensions, never merged
	DivergenceNotes   []FactorDivergenceNote `json:"divergence_notes,omitempty"`
	FactorSuggestions []FactorSuggestion     `json:"factor_suggestions,omitempty"`
	SourceContests    []SourceFactorContest  `json:"source_contests,omitempty"`
	SLAPolicyID       string                 `json:"sla_policy_id,omitempty"`
	SLAPolicyVersion  string                 `json:"sla_policy_version,omitempty"`
	SLAPauses         []SLAPauseInterval     `json:"sla_pauses,omitempty"`
	SourceFreshness   *SourceFreshness       `json:"source_freshness,omitempty"`
	StalenessAcks     []StalenessAck         `json:"staleness_acks,omitempty"`
	AlertIDs          []string               `json:"alert_ids,omitempty"`
	LinkedCaseIDs     []string               `json:"linked_case_ids,omitempty"`
	LinkedTaskIDs     []string               `json:"linked_task_ids,omitempty"`
	LinkedResultIDs   []string               `json:"linked_result_ids,omitempty"`
	Labels            []string               `json:"labels,omitempty"`
	SourceRef         string                 `json:"source_ref"`
	SourceVersion     string                 `json:"source_version"`
	CloseReason       string                 `json:"close_reason,omitempty"`
	ReopenReason      string                 `json:"reopen_reason,omitempty"`
	ResolvedAt        *time.Time             `json:"resolved_at,omitempty"`
	ClosedAt          *time.Time             `json:"closed_at,omitempty"`
	Revision          uint64                 `json:"revision"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
	AuditTrail        []CommandAuditEntry    `json:"audit_trail,omitempty"`
}

type CommandTaskRecord struct {
	TaskID            string               `json:"task_id"`
	TenantRef         string               `json:"tenant_ref"`
	EnvironmentRef    string               `json:"environment_ref"`
	DeploymentMode    DeploymentMode       `json:"deployment_mode"`
	Title             string               `json:"title"`
	ExpectedResult    string               `json:"expected_result"`
	SourceKind        string               `json:"source_kind"` // "incident", "alert", "result", "sla", "improvement", "standalone"
	SourceID          string               `json:"source_id,omitempty"`
	IncidentID        string               `json:"incident_id,omitempty"`
	ResultID          string               `json:"result_id,omitempty"`
	ImprovementAction bool                 `json:"improvement_action,omitempty"`
	OwnerRef          string               `json:"owner_ref,omitempty"`
	TeamRef           string               `json:"team_ref,omitempty"`
	AssignmentState   string               `json:"assignment_state,omitempty"`
	ContributorRefs   []string             `json:"contributor_refs,omitempty"`
	WatcherRefs       []string             `json:"watcher_refs,omitempty"`
	OwnershipHistory  []OwnershipPeriod    `json:"ownership_history,omitempty"`
	Proposals         []AssignmentProposal `json:"assignment_proposals,omitempty"`
	Priority          string               `json:"priority,omitempty"`
	Factors           AuthorizedFactors    `json:"factors"`
	DueAt             string               `json:"due_at,omitempty"`
	SLAPolicyID       string               `json:"sla_policy_id,omitempty"`
	SLAPolicyVersion  string               `json:"sla_policy_version,omitempty"`
	SLAPauses         []SLAPauseInterval   `json:"sla_pauses,omitempty"`
	SourceFreshness   *SourceFreshness     `json:"source_freshness,omitempty"`
	StalenessAcks     []StalenessAck       `json:"staleness_acks,omitempty"`
	State             TaskState            `json:"state"`
	Labels            []string             `json:"labels,omitempty"`
	DependsOnTaskIDs  []string             `json:"depends_on_task_ids,omitempty"`
	BlockerReason     string               `json:"blocker_reason,omitempty"`
	Outcome           string               `json:"outcome,omitempty"`
	CloseReason       string               `json:"close_reason,omitempty"`
	ReopenReason      string               `json:"reopen_reason,omitempty"`
	ClosedAt          *time.Time           `json:"closed_at,omitempty"`
	SourceMutated     bool                 `json:"source_mutated"` // Always false (CAP-CMD-107).
	Revision          uint64               `json:"revision"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
	AuditTrail        []CommandAuditEntry  `json:"audit_trail,omitempty"`
}

type CanonicalOwnershipRecord struct {
	Kind              Kind      `json:"kind"`
	ObjectID          string    `json:"object_id"`
	TenantRef         string    `json:"tenant_ref"`
	EnvironmentRef    string    `json:"environment_ref"`
	ProductOwner      string    `json:"product_owner,omitempty"`
	RegisterSource    string    `json:"register_source"`
	RegisterVersion   string    `json:"register_version"`
	IdentityStatus    string    `json:"identity_status"` // "resolved", "identity-unresolved", "unknown"
	GovernApproverRef string    `json:"govern_approver_ref,omitempty"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type SLAPolicyRecord struct {
	PolicyID               string         `json:"policy_id"`
	TenantRef              string         `json:"tenant_ref"`
	EnvironmentRef         string         `json:"environment_ref"`
	DeploymentMode         DeploymentMode `json:"deployment_mode"`
	Version                string         `json:"version"`
	PolicySource           string         `json:"policy_source"`
	CalendarSource         string         `json:"calendar_source"`
	Timezone               string         `json:"timezone"`
	Calendar               SLACalendar    `json:"calendar,omitempty"`
	TargetSeconds          int64          `json:"target_seconds"`
	AtRiskThresholdSeconds int64          `json:"at_risk_threshold_seconds"`
	ApproachingSeconds     int64          `json:"approaching_seconds"`
	PauseAllowed           bool           `json:"pause_allowed"`
	Applicable             bool           `json:"applicable"`
	CreatedAt              time.Time      `json:"created_at"`
}

type CommandSavedViewColumn struct {
	Name           string `json:"name"`
	RequiredPerm   string `json:"required_perm,omitempty"`
	AccessDecision string `json:"access_decision"` // Must be "allow" on save.
}

type CommandSavedViewRecord struct {
	ViewID         string                   `json:"view_id"`
	TenantRef      string                   `json:"tenant_ref"`
	EnvironmentRef string                   `json:"environment_ref"`
	Name           string                   `json:"name"`
	OwnerRef       string                   `json:"owner_ref"`
	SharedWith     []string                 `json:"shared_with,omitempty"`
	BaseView       View                     `json:"base_view"`
	StatusFilter   string                   `json:"status_filter,omitempty"`
	OwnerFilter    string                   `json:"owner_filter,omitempty"`
	GroupBy        string                   `json:"group_by,omitempty"`
	SortOrder      string                   `json:"sort_order,omitempty"`
	SearchQuery    string                   `json:"search_query,omitempty"`
	Columns        []CommandSavedViewColumn `json:"columns,omitempty"`
	Version        string                   `json:"version"`
	SchemaVersion  int                      `json:"schema_version"`
	Revoked        bool                     `json:"revoked,omitempty"`
	Revision       uint64                   `json:"revision"`
	CreatedAt      time.Time                `json:"created_at"`
	UpdatedAt      time.Time                `json:"updated_at"`
	AuditTrail     []CommandAuditEntry      `json:"audit_trail,omitempty"`
}

type EscalationNotification struct {
	NotificationID    string     `json:"notification_id"`
	RecipientRef      string     `json:"recipient_ref"`
	Message           string     `json:"message"`
	DeliveryStatus    string     `json:"delivery_status,omitempty"` // "pending-dispatch", "delivered", "blocked-no-canonical-owner", "unavailable", "failed"
	DeliveryReceiptID string     `json:"delivery_receipt_id,omitempty"`
	OutboxID          string     `json:"outbox_id,omitempty"`
	DeliveredAt       *time.Time `json:"delivered_at,omitempty"`
	SentAt            time.Time  `json:"sent_at,omitempty"`
}

type EscalationRecord struct {
	EscalationID        string                   `json:"escalation_id"`
	TenantRef           string                   `json:"tenant_ref"`
	EnvironmentRef      string                   `json:"environment_ref"`
	TargetKind          Kind                     `json:"target_kind"`
	TargetID            string                   `json:"target_id"`
	Type                EscalationType           `json:"type"`
	State               EscalationState          `json:"state"`
	InitiatedBy         string                   `json:"initiated_by"`
	PreservedOwnerRef   string                   `json:"preserved_owner_ref,omitempty"`
	TargetRecipientRef  string                   `json:"target_recipient_ref"`
	DeadlineAt          time.Time                `json:"deadline_at,omitempty"`
	Rationale           string                   `json:"rationale"`
	ResponseNote        string                   `json:"response_note,omitempty"`
	LinkedCaseID        string                   `json:"linked_case_id,omitempty"`
	GovernActionReqID   string                   `json:"govern_action_request_id,omitempty"`
	Notifications       []EscalationNotification `json:"notifications,omitempty"`
	LocalDecisionMade   bool                     `json:"local_decision_made"`   // Always false (CAP-CMD-110).
	LocalActionExecuted bool                     `json:"local_action_executed"` // Always false (CAP-CMD-110).
	Revision            uint64                   `json:"revision"`
	CreatedAt           time.Time                `json:"created_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
	AuditTrail          []CommandAuditEntry      `json:"audit_trail,omitempty"`
}

type BulkItemResult struct {
	Kind        Kind       `json:"kind"`
	ID          string     `json:"id"`
	Status      string     `json:"status"` // "pending", "succeeded", "failed", "excluded", "interrupted"
	Reason      string     `json:"reason,omitempty"`
	BeforeRev   uint64     `json:"before_revision,omitempty"`
	AfterRev    uint64     `json:"after_revision,omitempty"`
	ProcessedAt *time.Time `json:"processed_at,omitempty"`
}

type BulkJobRecord struct {
	JobID          string              `json:"job_id"`
	PreviewID      string              `json:"preview_id"`
	TenantRef      string              `json:"tenant_ref"`
	EnvironmentRef string              `json:"environment_ref"`
	ActorRef       string              `json:"actor_ref"`
	Action         string              `json:"action"`
	Value          string              `json:"value,omitempty"`
	ParamDigest    string              `json:"param_digest,omitempty"`
	Rationale      string              `json:"rationale"`
	State          string              `json:"state"` // Canonical CAP-CMD-108 §14 states
	Results        []BulkItemResult    `json:"results"`
	RetryOfJobID   string              `json:"retry_of_job_id,omitempty"`
	ExecutedAt     time.Time           `json:"executed_at"`
	AuditTrail     []CommandAuditEntry `json:"audit_trail,omitempty"`
}

// -------------------------------------------------------------------------
// Durable Atomic FileCommandStore
// -------------------------------------------------------------------------

type cmdScopedKey struct {
	tenant string
	env    string
	id     string
}

type cmdTypedKey struct {
	tenant string
	env    string
	kind   Kind
	id     string
}

type commandStoreSnapshot struct {
	SchemaVersion      int                        `json:"schema_version"`
	Incidents          []CommandIncidentRecord    `json:"incidents,omitempty"`
	Alerts             []CommandAlertRecord       `json:"alerts,omitempty"`
	Tasks              []CommandTaskRecord        `json:"tasks,omitempty"`
	SLAPolicies        []SLAPolicyRecord          `json:"sla_policies,omitempty"`
	CanonicalOwnership []CanonicalOwnershipRecord `json:"canonical_ownership,omitempty"`
	SavedViews         []CommandSavedViewRecord   `json:"saved_views,omitempty"`
	Escalations        []EscalationRecord         `json:"escalations,omitempty"`
	BulkJobs           []BulkJobRecord            `json:"bulk_jobs,omitempty"`
	BulkPreviews       []BulkPreview              `json:"bulk_previews,omitempty"`
	Outbox             []CommandOutboxRecord      `json:"outbox,omitempty"`
	Relations          []CommandRelationRecord    `json:"relations,omitempty"`
}

type FileCommandStore struct {
	mu                 sync.RWMutex
	flightMu           sync.Mutex
	outboxFlight       map[cmdScopedKey]bool
	path               string
	maxWriteBytes      int
	beforePersist      func() error
	incidents          map[cmdScopedKey]CommandIncidentRecord
	alerts             map[cmdScopedKey]CommandAlertRecord
	tasks              map[cmdScopedKey]CommandTaskRecord
	slaPolicies        map[cmdVersionedPolicyKey]SLAPolicyRecord
	canonicalOwnership map[cmdTypedKey]CanonicalOwnershipRecord
	savedViews         map[cmdScopedKey]CommandSavedViewRecord
	escalations        map[cmdScopedKey]EscalationRecord
	bulkJobs           map[cmdScopedKey]BulkJobRecord
	bulkPreviews       map[cmdScopedKey]BulkPreview
	outbox             map[cmdScopedKey]CommandOutboxRecord
	relations          map[cmdScopedKey]CommandRelationRecord
}

func (s *FileCommandStore) acquireOutboxFlight(tenant, env, key string) (func(), bool) {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	if s.outboxFlight == nil {
		s.outboxFlight = make(map[cmdScopedKey]bool)
	}
	fk := cmdScopedKey{tenant, env, key}
	if s.outboxFlight[fk] {
		return nil, false
	}
	s.outboxFlight[fk] = true
	return func() {
		s.flightMu.Lock()
		delete(s.outboxFlight, fk)
		s.flightMu.Unlock()
	}, true
}

func newEmptyCommandStore(path string) *FileCommandStore {
	return &FileCommandStore{
		path:               path,
		incidents:          make(map[cmdScopedKey]CommandIncidentRecord),
		alerts:             make(map[cmdScopedKey]CommandAlertRecord),
		tasks:              make(map[cmdScopedKey]CommandTaskRecord),
		slaPolicies:        make(map[cmdVersionedPolicyKey]SLAPolicyRecord),
		canonicalOwnership: make(map[cmdTypedKey]CanonicalOwnershipRecord),
		savedViews:         make(map[cmdScopedKey]CommandSavedViewRecord),
		escalations:        make(map[cmdScopedKey]EscalationRecord),
		bulkJobs:           make(map[cmdScopedKey]BulkJobRecord),
		bulkPreviews:       make(map[cmdScopedKey]BulkPreview),
		outbox:             make(map[cmdScopedKey]CommandOutboxRecord),
		relations:          make(map[cmdScopedKey]CommandRelationRecord),
	}
}

func NewInMemoryCommandStore() *FileCommandStore {
	return newEmptyCommandStore("")
}

func NewFileCommandStore(path string) (*FileCommandStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("%w: path must be absolute", ErrCommandStoreInvalid)
	}
	s := newEmptyCommandStore(cleaned)
	if statInfo, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil && statInfo.IsDir() {
		unlock, err := acquireCommandFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, fmt.Errorf("%w: acquire lock: %v", ErrCommandStoreInvalid, err)
		}
		defer unlock()
		if err := s.reloadLocked(); err != nil {
			return nil, err
		}
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat dir: %v", ErrCommandStoreInvalid, statErr)
	}
	return s, nil
}

func validateCommandAuditTrail(trail []CommandAuditEntry) error {
	seen := make(map[string]bool, len(trail))
	var prevTS time.Time
	for _, ev := range trail {
		if !cmdValidStrictID(ev.AuditID) || !cmdValidStrictID(ev.ActorRef) || seen[ev.AuditID] {
			return fmt.Errorf("%w: invalid or duplicate audit entry", ErrCommandStoreInvalid)
		}
		if !prevTS.IsZero() && !ev.Timestamp.IsZero() && ev.Timestamp.Before(prevTS) {
			return fmt.Errorf("%w: non-monotonic audit trail timestamp", ErrCommandStoreInvalid)
		}
		seen[ev.AuditID] = true
		if !ev.Timestamp.IsZero() {
			prevTS = ev.Timestamp
		}
	}
	return nil
}

func validateCommandOwnershipHistory(hist []OwnershipPeriod) error {
	for i, p := range hist {
		if !cmdValidStrictID(p.ChangedBy) || p.StartedAt.IsZero() {
			return fmt.Errorf("%w: invalid ownership period", ErrCommandStoreInvalid)
		}
		if p.OwnerRef != "" && !cmdValidStrictID(p.OwnerRef) {
			return fmt.Errorf("%w: invalid ownership period owner_ref", ErrCommandStoreInvalid)
		}
		if p.TeamRef != "" && !cmdValidStrictID(p.TeamRef) {
			return fmt.Errorf("%w: invalid ownership period team_ref", ErrCommandStoreInvalid)
		}
		if p.EndedAt != nil {
			if p.EndedAt.Before(p.StartedAt) {
				return fmt.Errorf("%w: ownership period ended_at precedes started_at", ErrCommandStoreInvalid)
			}
		} else if i != len(hist)-1 {
			return fmt.Errorf("%w: unclosed non-final ownership period", ErrCommandStoreInvalid)
		}
	}
	return nil
}

func validateCommandSLAPauses(pauses []SLAPauseInterval) error {
	for i, p := range pauses {
		if p.PausedAt.IsZero() || !cmdValidStrictID(p.ActorRef) {
			return fmt.Errorf("%w: invalid sla pause interval", ErrCommandStoreInvalid)
		}
		if p.ResumedAt != nil {
			if p.ResumedAt.Before(p.PausedAt) {
				return fmt.Errorf("%w: sla pause resumed_at precedes paused_at", ErrCommandStoreInvalid)
			}
		} else if i != len(pauses)-1 {
			return fmt.Errorf("%w: unclosed non-final sla pause", ErrCommandStoreInvalid)
		}
		if i > 0 {
			prev := pauses[i-1]
			if p.PausedAt.Before(prev.PausedAt) {
				return fmt.Errorf("%w: sla pauses out of chronological order", ErrCommandStoreInvalid)
			}
			if prev.ResumedAt != nil && p.PausedAt.Before(*prev.ResumedAt) {
				return fmt.Errorf("%w: overlapping sla pause intervals", ErrCommandStoreInvalid)
			}
		}
	}
	return nil
}

type validatedCommandSnapshot struct {
	incidents          map[cmdScopedKey]CommandIncidentRecord
	alerts             map[cmdScopedKey]CommandAlertRecord
	tasks              map[cmdScopedKey]CommandTaskRecord
	slaPolicies        map[cmdVersionedPolicyKey]SLAPolicyRecord
	canonicalOwnership map[cmdTypedKey]CanonicalOwnershipRecord
	savedViews         map[cmdScopedKey]CommandSavedViewRecord
	escalations        map[cmdScopedKey]EscalationRecord
	bulkJobs           map[cmdScopedKey]BulkJobRecord
	bulkPreviews       map[cmdScopedKey]BulkPreview
	outbox             map[cmdScopedKey]CommandOutboxRecord
	relations          map[cmdScopedKey]CommandRelationRecord
}

func resolvePolicyInMap(slaPolicies map[cmdVersionedPolicyKey]SLAPolicyRecord, tenant, env, policyID, policyVersion string) (SLAPolicyRecord, bool) {
	if policyVersion != "" {
		pol, ok := slaPolicies[cmdVersionedPolicyKey{tenant, env, policyID, policyVersion}]
		return pol, ok
	}
	var matched SLAPolicyRecord
	count := 0
	for k, pol := range slaPolicies {
		if k.tenant == tenant && k.env == env && k.id == policyID {
			matched = pol
			count++
		}
	}
	if count == 1 {
		return matched, true
	}
	return SLAPolicyRecord{}, false
}

func validateCommandSnapshotGraph(snap commandStoreSnapshot) (validatedCommandSnapshot, error) {
	var out validatedCommandSnapshot
	incidents := make(map[cmdScopedKey]CommandIncidentRecord, len(snap.Incidents))
	alerts := make(map[cmdScopedKey]CommandAlertRecord, len(snap.Alerts))
	tasks := make(map[cmdScopedKey]CommandTaskRecord, len(snap.Tasks))
	slaPolicies := make(map[cmdVersionedPolicyKey]SLAPolicyRecord, len(snap.SLAPolicies))
	canonicalOwnership := make(map[cmdTypedKey]CanonicalOwnershipRecord, len(snap.CanonicalOwnership))
	savedViews := make(map[cmdScopedKey]CommandSavedViewRecord, len(snap.SavedViews))
	escalations := make(map[cmdScopedKey]EscalationRecord, len(snap.Escalations))
	bulkJobs := make(map[cmdScopedKey]BulkJobRecord, len(snap.BulkJobs))
	bulkPreviews := make(map[cmdScopedKey]BulkPreview, len(snap.BulkPreviews))
	outbox := make(map[cmdScopedKey]CommandOutboxRecord, len(snap.Outbox))
	relations := make(map[cmdScopedKey]CommandRelationRecord, len(snap.Relations))

	nowCheck := time.Now().UTC()
	for _, al := range snap.Alerts {
		k := cmdScopedKey{al.TenantRef, al.EnvironmentRef, al.AlertID}
		if !cmdValidStrictID(al.TenantRef) || !cmdValidStrictID(al.EnvironmentRef) || !cmdValidStrictID(al.AlertID) || (al.Kind != "alert" && al.Kind != "signal") {
			return out, fmt.Errorf("%w: invalid alert record", ErrCommandStoreInvalid)
		}
		if _, dup := alerts[k]; dup {
			return out, fmt.Errorf("%w: duplicate alert record", ErrCommandStoreInvalid)
		}
		alerts[k] = al
	}
	for _, pol := range snap.SLAPolicies {
		k := cmdVersionedPolicyKey{pol.TenantRef, pol.EnvironmentRef, pol.PolicyID, pol.Version}
		if !cmdValidStrictID(pol.TenantRef) || !cmdValidStrictID(pol.EnvironmentRef) || !cmdValidStrictID(pol.PolicyID) ||
			!cmdValidBoundedID(pol.Version, 96) || !cmdValidStrictID(pol.PolicySource) || !cmdValidStrictID(pol.CalendarSource) ||
			!pol.DeploymentMode.IsValid() || pol.TargetSeconds <= 0 || pol.TargetSeconds > maxSLASeconds ||
			pol.AtRiskThresholdSeconds < 0 || pol.ApproachingSeconds < pol.AtRiskThresholdSeconds ||
			pol.ApproachingSeconds > pol.TargetSeconds || validateSLACalendar(pol.Calendar) != nil {
			return out, fmt.Errorf("%w: invalid sla policy", ErrCommandStoreInvalid)
		}
		if _, tzErr := time.LoadLocation(pol.Timezone); pol.Timezone == "" || tzErr != nil {
			return out, fmt.Errorf("%w: invalid sla policy timezone", ErrCommandStoreInvalid)
		}
		if _, dup := slaPolicies[k]; dup {
			return out, fmt.Errorf("%w: duplicate sla policy version", ErrCommandStoreInvalid)
		}
		slaPolicies[k] = cloneSLAPolicyRecord(pol)
	}
	for _, inc := range snap.Incidents {
		k := cmdScopedKey{inc.TenantRef, inc.EnvironmentRef, inc.IncidentID}
		if !cmdValidStrictID(inc.TenantRef) || !cmdValidStrictID(inc.EnvironmentRef) || !cmdValidStrictID(inc.IncidentID) ||
			!inc.State.IsValid() || !inc.DeploymentMode.IsValid() || !cmdValidFreeText(inc.Title, 256) || inc.Revision == 0 {
			return out, fmt.Errorf("%w: invalid incident record", ErrCommandStoreInvalid)
		}
		if (inc.OwnerRef != "" && !cmdValidStrictID(inc.OwnerRef)) || (inc.TeamRef != "" && !cmdValidStrictID(inc.TeamRef)) {
			return out, fmt.Errorf("%w: invalid incident ownership", ErrCommandStoreInvalid)
		}
		if !inc.CreatedAt.IsZero() && !inc.UpdatedAt.IsZero() && inc.UpdatedAt.Before(inc.CreatedAt) {
			return out, fmt.Errorf("%w: incident updated_at precedes created_at", ErrCommandStoreInvalid)
		}
		if inc.State == IncidentClosed && strings.TrimSpace(inc.CloseReason) == "" {
			return out, fmt.Errorf("%w: closed incident missing close_reason", ErrCommandStoreInvalid)
		}
		if inc.DuplicateOfID != "" && inc.State != IncidentClosed {
			return out, fmt.Errorf("%w: non-closed incident cannot carry duplicate_of_id", ErrCommandStoreInvalid)
		}
		if inc.SLAPolicyID != "" {
			if _, ok := resolvePolicyInMap(slaPolicies, inc.TenantRef, inc.EnvironmentRef, inc.SLAPolicyID, inc.SLAPolicyVersion); !ok {
				return out, fmt.Errorf("%w: incident %s references missing sla policy %s@%s", ErrCommandStoreInvalid, inc.IncidentID, inc.SLAPolicyID, inc.SLAPolicyVersion)
			}
		}
		for _, aid := range inc.AlertIDs {
			if _, ok := alerts[cmdScopedKey{inc.TenantRef, inc.EnvironmentRef, aid}]; !ok {
				return out, fmt.Errorf("%w: incident %s references missing alert %s", ErrCommandStoreInvalid, inc.IncidentID, aid)
			}
		}
		if err := validateCommandOwnershipHistory(inc.OwnershipHistory); err != nil {
			return out, err
		}
		if n := len(inc.OwnershipHistory); n > 0 {
			last := inc.OwnershipHistory[n-1]
			if last.EndedAt != nil || last.OwnerRef != inc.OwnerRef || last.TeamRef != inc.TeamRef {
				return out, fmt.Errorf("%w: incident %s ownership history diverges from persisted owner/team", ErrCommandStoreInvalid, inc.IncidentID)
			}
		}
		if err := validateCommandSLAPauses(inc.SLAPauses); err != nil {
			return out, err
		}
		if err := validateCommandAuditTrail(inc.AuditTrail); err != nil {
			return out, err
		}
		if inc.SourceFreshness != nil {
			if _, fErr := sourceFreshness(inc.SourceFreshness, nowCheck); fErr != nil {
				return out, fmt.Errorf("%w: invalid incident source freshness", ErrCommandStoreInvalid)
			}
		}
		for _, p := range inc.Proposals {
			if p.Effective || !isValidProposalStatus(p.Status) {
				return out, fmt.Errorf("%w: incident proposal invariant violation", ErrCommandStoreInvalid)
			}
		}
		for _, fs := range inc.FactorSuggestions {
			if fs.AutoApplied {
				return out, fmt.Errorf("%w: incident factor suggestion invariant violation", ErrCommandStoreInvalid)
			}
		}
		for _, sc := range inc.SourceContests {
			if sc.SourceMutated {
				return out, fmt.Errorf("%w: incident source contest invariant violation", ErrCommandStoreInvalid)
			}
		}
		for _, ack := range inc.StalenessAcks {
			if ack.MarkedCurrent {
				return out, fmt.Errorf("%w: incident staleness ack invariant violation", ErrCommandStoreInvalid)
			}
		}
		if err := validateCommandLabels(inc.Labels); err != nil {
			return out, fmt.Errorf("%w: incident %s %v", ErrCommandStoreInvalid, inc.IncidentID, err)
		}
		if _, dup := incidents[k]; dup {
			return out, fmt.Errorf("%w: duplicate incident record", ErrCommandStoreInvalid)
		}
		incidents[k] = cloneIncidentRecord(inc)
	}
	for _, tsk := range snap.Tasks {
		k := cmdScopedKey{tsk.TenantRef, tsk.EnvironmentRef, tsk.TaskID}
		if !cmdValidStrictID(tsk.TenantRef) || !cmdValidStrictID(tsk.EnvironmentRef) || !cmdValidStrictID(tsk.TaskID) ||
			!tsk.State.IsValid() || !tsk.DeploymentMode.IsValid() || !cmdValidFreeText(tsk.ExpectedResult, 1000) ||
			(tsk.SourceKind != "" && !validTaskSourceKind(tsk.SourceKind)) || tsk.Revision == 0 || tsk.SourceMutated {
			return out, fmt.Errorf("%w: invalid task record", ErrCommandStoreInvalid)
		}
		if (tsk.OwnerRef != "" && !cmdValidStrictID(tsk.OwnerRef)) || (tsk.TeamRef != "" && !cmdValidStrictID(tsk.TeamRef)) {
			return out, fmt.Errorf("%w: invalid task ownership", ErrCommandStoreInvalid)
		}
		if !tsk.CreatedAt.IsZero() && !tsk.UpdatedAt.IsZero() && tsk.UpdatedAt.Before(tsk.CreatedAt) {
			return out, fmt.Errorf("%w: task updated_at precedes created_at", ErrCommandStoreInvalid)
		}
		if tsk.State.IsTerminal() && (strings.TrimSpace(tsk.CloseReason) == "" || strings.TrimSpace(tsk.Outcome) == "") {
			return out, fmt.Errorf("%w: terminal task missing close_reason or outcome", ErrCommandStoreInvalid)
		}
		if tsk.IncidentID != "" {
			inc, ok := incidents[cmdScopedKey{tsk.TenantRef, tsk.EnvironmentRef, tsk.IncidentID}]
			if !ok {
				return out, fmt.Errorf("%w: task %s references missing incident %s", ErrCommandStoreInvalid, tsk.TaskID, tsk.IncidentID)
			}
			if !cmdHasScope(inc.LinkedTaskIDs, tsk.TaskID) {
				return out, fmt.Errorf("%w: task %s missing backlink in incident %s LinkedTaskIDs", ErrCommandStoreInvalid, tsk.TaskID, tsk.IncidentID)
			}
		}
		if tsk.SourceKind == "incident" && tsk.SourceID != "" {
			if _, ok := incidents[cmdScopedKey{tsk.TenantRef, tsk.EnvironmentRef, tsk.SourceID}]; !ok {
				return out, fmt.Errorf("%w: task %s references missing source incident %s", ErrCommandStoreInvalid, tsk.TaskID, tsk.SourceID)
			}
		}
		if tsk.SourceKind == "alert" && tsk.SourceID != "" {
			if _, ok := alerts[cmdScopedKey{tsk.TenantRef, tsk.EnvironmentRef, tsk.SourceID}]; !ok {
				return out, fmt.Errorf("%w: task %s references missing source alert %s", ErrCommandStoreInvalid, tsk.TaskID, tsk.SourceID)
			}
		}
		if tsk.SLAPolicyID != "" {
			if _, ok := resolvePolicyInMap(slaPolicies, tsk.TenantRef, tsk.EnvironmentRef, tsk.SLAPolicyID, tsk.SLAPolicyVersion); !ok {
				return out, fmt.Errorf("%w: task %s references missing sla policy %s@%s", ErrCommandStoreInvalid, tsk.TaskID, tsk.SLAPolicyID, tsk.SLAPolicyVersion)
			}
		}
		if err := validateCommandOwnershipHistory(tsk.OwnershipHistory); err != nil {
			return out, err
		}
		if n := len(tsk.OwnershipHistory); n > 0 {
			last := tsk.OwnershipHistory[n-1]
			if last.EndedAt != nil || last.OwnerRef != tsk.OwnerRef || last.TeamRef != tsk.TeamRef {
				return out, fmt.Errorf("%w: task %s ownership history diverges from persisted owner/team", ErrCommandStoreInvalid, tsk.TaskID)
			}
		}
		if err := validateCommandSLAPauses(tsk.SLAPauses); err != nil {
			return out, err
		}
		if err := validateCommandAuditTrail(tsk.AuditTrail); err != nil {
			return out, err
		}
		if tsk.SourceFreshness != nil {
			if _, fErr := sourceFreshness(tsk.SourceFreshness, nowCheck); fErr != nil {
				return out, fmt.Errorf("%w: invalid task source freshness", ErrCommandStoreInvalid)
			}
		}
		for _, p := range tsk.Proposals {
			if p.Effective || !isValidProposalStatus(p.Status) {
				return out, fmt.Errorf("%w: task proposal invariant violation", ErrCommandStoreInvalid)
			}
		}
		for _, ack := range tsk.StalenessAcks {
			if ack.MarkedCurrent {
				return out, fmt.Errorf("%w: task staleness ack invariant violation", ErrCommandStoreInvalid)
			}
		}
		if err := validateCommandLabels(tsk.Labels); err != nil {
			return out, fmt.Errorf("%w: task %s %v", ErrCommandStoreInvalid, tsk.TaskID, err)
		}
		if _, dup := tasks[k]; dup {
			return out, fmt.Errorf("%w: duplicate task record", ErrCommandStoreInvalid)
		}
		tasks[k] = cloneTaskRecord(tsk)
	}

	// CMD-11 / CMD-10 cross-record graph invariants: Incident duplicate targets, Incident->Task links, Task dependency DAG.
	for _, inc := range incidents {
		if inc.DuplicateOfID != "" {
			if inc.DuplicateOfID == inc.IncidentID {
				return out, fmt.Errorf("%w: self-duplicate incident %s", ErrCommandStoreInvalid, inc.IncidentID)
			}
			target, ok := incidents[cmdScopedKey{inc.TenantRef, inc.EnvironmentRef, inc.DuplicateOfID}]
			if !ok {
				return out, fmt.Errorf("%w: incident %s duplicate_of missing target %s", ErrCommandStoreInvalid, inc.IncidentID, inc.DuplicateOfID)
			}
			if target.DuplicateOfID != "" {
				return out, fmt.Errorf("%w: chained or cyclic duplicate incident %s -> %s", ErrCommandStoreInvalid, inc.IncidentID, inc.DuplicateOfID)
			}
		}
		for _, tid := range inc.LinkedTaskIDs {
			linkedTsk, ok := tasks[cmdScopedKey{inc.TenantRef, inc.EnvironmentRef, tid}]
			if !ok {
				return out, fmt.Errorf("%w: incident %s linked to missing task %s", ErrCommandStoreInvalid, inc.IncidentID, tid)
			}
			if linkedTsk.IncidentID != inc.IncidentID {
				return out, fmt.Errorf("%w: incident %s linked to task %s with mismatched IncidentID %q", ErrCommandStoreInvalid, inc.IncidentID, tid, linkedTsk.IncidentID)
			}
		}
	}
	const (
		visitUnseen   = 0
		visitVisiting = 1
		visitDone     = 2
	)
	taskVisit := make(map[cmdScopedKey]int, len(tasks))
	var checkTaskDAG func(k cmdScopedKey) error
	checkTaskDAG = func(k cmdScopedKey) error {
		taskVisit[k] = visitVisiting
		t := tasks[k]
		for _, depID := range t.DependsOnTaskIDs {
			if depID == t.TaskID {
				return fmt.Errorf("%w: self-dependent task %s", ErrCommandStoreInvalid, t.TaskID)
			}
			dk := cmdScopedKey{t.TenantRef, t.EnvironmentRef, depID}
			if _, ok := tasks[dk]; !ok {
				return fmt.Errorf("%w: task %s depends on missing task %s", ErrCommandStoreInvalid, t.TaskID, depID)
			}
			switch taskVisit[dk] {
			case visitVisiting:
				return fmt.Errorf("%w: cyclic task dependency involving %s -> %s", ErrCommandStoreInvalid, t.TaskID, depID)
			case visitUnseen:
				if err := checkTaskDAG(dk); err != nil {
					return err
				}
			}
		}
		taskVisit[k] = visitDone
		return nil
	}
	for k := range tasks {
		if taskVisit[k] == visitUnseen {
			if err := checkTaskDAG(k); err != nil {
				return out, err
			}
		}
	}

	for _, co := range snap.CanonicalOwnership {
		k := cmdTypedKey{co.TenantRef, co.EnvironmentRef, co.Kind, co.ObjectID}
		if !cmdValidStrictID(co.TenantRef) || !cmdValidStrictID(co.EnvironmentRef) || !cmdValidStrictID(co.ObjectID) ||
			(co.Kind != Incident && co.Kind != Task) ||
			!cmdValidStrictID(co.RegisterSource) || !cmdValidBoundedID(co.RegisterVersion, 96) ||
			(co.IdentityStatus != "resolved" && co.IdentityStatus != "identity-unresolved" && co.IdentityStatus != "unknown") ||
			(co.IdentityStatus == "resolved" && !cmdValidStrictID(co.ProductOwner)) {
			return out, fmt.Errorf("%w: invalid canonical ownership", ErrCommandStoreInvalid)
		}
		if co.Kind == Incident {
			if _, ok := incidents[cmdScopedKey{co.TenantRef, co.EnvironmentRef, co.ObjectID}]; !ok {
				return out, fmt.Errorf("%w: orphan canonical ownership for missing incident %s", ErrCommandStoreInvalid, co.ObjectID)
			}
		} else {
			if _, ok := tasks[cmdScopedKey{co.TenantRef, co.EnvironmentRef, co.ObjectID}]; !ok {
				return out, fmt.Errorf("%w: orphan canonical ownership for missing task %s", ErrCommandStoreInvalid, co.ObjectID)
			}
		}
		if _, dup := canonicalOwnership[k]; dup {
			return out, fmt.Errorf("%w: duplicate canonical ownership", ErrCommandStoreInvalid)
		}
		canonicalOwnership[k] = co
	}
	for _, sv := range snap.SavedViews {
		k := cmdScopedKey{sv.TenantRef, sv.EnvironmentRef, sv.ViewID}
		if !cmdValidStrictID(sv.TenantRef) || !cmdValidStrictID(sv.EnvironmentRef) || !cmdValidStrictID(sv.ViewID) ||
			!cmdValidStrictID(sv.OwnerRef) || !isCanonicalCommandView(sv.BaseView) || !cmdValidStrictID(sv.Version) || sv.Revision == 0 {
			return out, fmt.Errorf("%w: invalid saved view", ErrCommandStoreInvalid)
		}
		if !sv.CreatedAt.IsZero() && !sv.UpdatedAt.IsZero() && sv.UpdatedAt.Before(sv.CreatedAt) {
			return out, fmt.Errorf("%w: saved view updated_at precedes created_at", ErrCommandStoreInvalid)
		}
		if err := validateCommandAuditTrail(sv.AuditTrail); err != nil {
			return out, err
		}
		for _, col := range sv.Columns {
			if col.AccessDecision != "allow" || !cmdValidStrictID(col.Name) || (col.RequiredPerm != "" && !cmdValidStrictID(col.RequiredPerm)) {
				return out, fmt.Errorf("%w: invalid saved view column", ErrCommandStoreInvalid)
			}
		}
		if _, dup := savedViews[k]; dup {
			return out, fmt.Errorf("%w: duplicate saved view", ErrCommandStoreInvalid)
		}
		savedViews[k] = cloneCommandSavedView(sv)
	}
	for _, esc := range snap.Escalations {
		k := cmdScopedKey{esc.TenantRef, esc.EnvironmentRef, esc.EscalationID}
		if !cmdValidStrictID(esc.TenantRef) || !cmdValidStrictID(esc.EnvironmentRef) || !cmdValidStrictID(esc.EscalationID) ||
			!cmdValidStrictID(esc.InitiatedBy) || !cmdValidStrictID(esc.TargetRecipientRef) ||
			!esc.Type.IsValid() || !esc.State.IsValid() || esc.Revision == 0 || esc.LocalDecisionMade || esc.LocalActionExecuted {
			return out, fmt.Errorf("%w: invalid escalation record", ErrCommandStoreInvalid)
		}
		if !esc.CreatedAt.IsZero() && !esc.UpdatedAt.IsZero() && esc.UpdatedAt.Before(esc.CreatedAt) {
			return out, fmt.Errorf("%w: escalation updated_at precedes created_at", ErrCommandStoreInvalid)
		}
		if !esc.DeadlineAt.IsZero() && !esc.CreatedAt.IsZero() && !esc.DeadlineAt.After(esc.CreatedAt) {
			return out, fmt.Errorf("%w: escalation deadline must follow created_at", ErrCommandStoreInvalid)
		}
		for _, n := range esc.Notifications {
			if n.DeliveryStatus == "delivered" && (n.DeliveredAt == nil || n.DeliveryReceiptID == "") {
				return out, fmt.Errorf("%w: delivered escalation notification requires delivery proof", ErrCommandStoreInvalid)
			}
		}
		if err := validateCommandAuditTrail(esc.AuditTrail); err != nil {
			return out, err
		}
		if esc.TargetKind == Incident {
			if _, ok := incidents[cmdScopedKey{esc.TenantRef, esc.EnvironmentRef, esc.TargetID}]; !ok {
				return out, fmt.Errorf("%w: orphan escalation %s references missing incident %s", ErrCommandStoreInvalid, esc.EscalationID, esc.TargetID)
			}
		} else if esc.TargetKind == Task {
			if _, ok := tasks[cmdScopedKey{esc.TenantRef, esc.EnvironmentRef, esc.TargetID}]; !ok {
				return out, fmt.Errorf("%w: orphan escalation %s references missing task %s", ErrCommandStoreInvalid, esc.EscalationID, esc.TargetID)
			}
		} else {
			return out, fmt.Errorf("%w: invalid escalation target kind", ErrCommandStoreInvalid)
		}
		if _, dup := escalations[k]; dup {
			return out, fmt.Errorf("%w: duplicate escalation record", ErrCommandStoreInvalid)
		}
		escalations[k] = cloneEscalationRecord(esc)
	}
	for _, bp := range snap.BulkPreviews {
		k := cmdScopedKey{bp.TenantRef, bp.EnvironmentRef, bp.PreviewID}
		if !cmdValidStrictID(bp.TenantRef) || !cmdValidStrictID(bp.EnvironmentRef) || !cmdValidStrictID(bp.PreviewID) ||
			!cmdValidStrictID(bp.ActorRef) || !bp.Action.IsValid() ||
			(bp.Action == BulkTransitionState && !isAllowedBulkLimitedState(bp.Value)) ||
			((bp.Action == BulkAddLabel || bp.Action == BulkRemoveLabel) && !cmdValidBulkLabel(bp.Value)) {
			return out, fmt.Errorf("%w: invalid bulk preview record", ErrCommandStoreInvalid)
		}
		if _, dup := bulkPreviews[k]; dup {
			return out, fmt.Errorf("%w: duplicate bulk preview record", ErrCommandStoreInvalid)
		}
		bulkPreviews[k] = cloneBulkPreview(bp)
	}
	for _, bj := range snap.BulkJobs {
		k := cmdScopedKey{bj.TenantRef, bj.EnvironmentRef, bj.JobID}
		bjAct := BulkActionType(bj.Action)
		if !cmdValidStrictID(bj.TenantRef) || !cmdValidStrictID(bj.EnvironmentRef) || !cmdValidStrictID(bj.JobID) ||
			!cmdValidStrictID(bj.PreviewID) || !cmdValidStrictID(bj.ActorRef) || !isValidCanonicalBulkJobState(bj.State) ||
			!bjAct.IsValid() ||
			(bjAct == BulkTransitionState && !isAllowedBulkLimitedState(bj.Value)) ||
			((bjAct == BulkAddLabel || bjAct == BulkRemoveLabel) && !cmdValidBulkLabel(bj.Value)) {
			return out, fmt.Errorf("%w: invalid bulk job record", ErrCommandStoreInvalid)
		}
		for _, r := range bj.Results {
			if !validBulkItemStatus(r.Status) {
				return out, fmt.Errorf("%w: invalid bulk item status %q", ErrCommandStoreInvalid, r.Status)
			}
		}
		if err := validateCommandAuditTrail(bj.AuditTrail); err != nil {
			return out, err
		}
		if _, dup := bulkJobs[k]; dup {
			return out, fmt.Errorf("%w: duplicate bulk job record", ErrCommandStoreInvalid)
		}
		bulkJobs[k] = cloneBulkJobRecord(bj)
	}
	for _, bj := range bulkJobs {
		seen := map[string]bool{bj.JobID: true}
		cur := bj
		for cur.RetryOfJobID != "" {
			if seen[cur.RetryOfJobID] {
				return out, fmt.Errorf("%w: cyclic bulk job retry chain involving %s", ErrCommandStoreInvalid, bj.JobID)
			}
			prev, ok := bulkJobs[cmdScopedKey{cur.TenantRef, cur.EnvironmentRef, cur.RetryOfJobID}]
			if !ok {
				return out, fmt.Errorf("%w: bulk job %s references missing retry parent %s", ErrCommandStoreInvalid, cur.JobID, cur.RetryOfJobID)
			}
			seen[prev.JobID] = true
			cur = prev
		}
	}
	type outboxIdemKey struct {
		tenant string
		env    string
		kind   string
		idem   string
	}
	seenIdem := make(map[outboxIdemKey]bool, len(snap.Outbox))
	for _, ob := range snap.Outbox {
		k := cmdScopedKey{ob.TenantRef, ob.EnvironmentRef, ob.OutboxID}
		if !cmdValidStrictID(ob.TenantRef) || !cmdValidStrictID(ob.EnvironmentRef) || !cmdValidStrictID(ob.OutboxID) ||
			!cmdValidStrictID(ob.IdempotencyKey) || !validCommandOutboxKind(ob.Kind) || !validCommandOutboxState(ob.State) ||
			!cmdValidStrictID(ob.ActorRef) || !cmdValidStrictID(ob.TargetID) || strings.TrimSpace(ob.PayloadDigest) == "" {
			return out, fmt.Errorf("%w: invalid outbox record", ErrCommandStoreInvalid)
		}
		ik := outboxIdemKey{ob.TenantRef, ob.EnvironmentRef, ob.Kind, ob.IdempotencyKey}
		if seenIdem[ik] {
			return out, fmt.Errorf("%w: duplicate outbox idempotency key", ErrCommandStoreInvalid)
		}
		seenIdem[ik] = true
		if _, dup := outbox[k]; dup {
			return out, fmt.Errorf("%w: duplicate outbox record", ErrCommandStoreInvalid)
		}
		outbox[k] = ob
	}
	for _, rel := range snap.Relations {
		k := cmdScopedKey{rel.TenantRef, rel.EnvironmentRef, rel.RelationID}
		if !cmdValidStrictID(rel.TenantRef) || !cmdValidStrictID(rel.EnvironmentRef) || !cmdValidStrictID(rel.RelationID) ||
			!validCommandRelationType(rel.RelationType) || !cmdValidStrictID(rel.FromKind) || !cmdValidStrictID(rel.FromID) ||
			!cmdValidStrictID(rel.ToKind) || !cmdValidStrictID(rel.ToID) || !validCommandRelationOwner(rel.ToOwner) ||
			(rel.Status != "active" && rel.Status != "invalidated") || !cmdValidStrictID(rel.CreatedBy) {
			return out, fmt.Errorf("%w: invalid relation record", ErrCommandStoreInvalid)
		}
		if _, dup := relations[k]; dup {
			return out, fmt.Errorf("%w: duplicate relation record", ErrCommandStoreInvalid)
		}
		if rel.Status == "active" {
			checkEndpoint := func(kind, id string) bool {
				ek := cmdScopedKey{rel.TenantRef, rel.EnvironmentRef, id}
				switch kind {
				case string(Incident):
					_, ok := incidents[ek]
					return ok
				case string(Task):
					_, ok := tasks[ek]
					return ok
				case "alert", "signal":
					_, ok := alerts[ek]
					return ok
				default:
					return true
				}
			}
			if !checkEndpoint(rel.FromKind, rel.FromID) {
				return out, fmt.Errorf("%w: active relation %s references missing Command source %s:%s", ErrCommandStoreInvalid, rel.RelationID, rel.FromKind, rel.FromID)
			}
			if rel.ToOwner == "Command" && !checkEndpoint(rel.ToKind, rel.ToID) {
				return out, fmt.Errorf("%w: active relation %s references missing Command target %s:%s", ErrCommandStoreInvalid, rel.RelationID, rel.ToKind, rel.ToID)
			}
		}
		relations[k] = cloneCommandRelation(rel)
	}
	out = validatedCommandSnapshot{
		incidents:          incidents,
		alerts:             alerts,
		tasks:              tasks,
		slaPolicies:        slaPolicies,
		canonicalOwnership: canonicalOwnership,
		savedViews:         savedViews,
		escalations:        escalations,
		bulkJobs:           bulkJobs,
		bulkPreviews:       bulkPreviews,
		outbox:             outbox,
		relations:          relations,
	}
	return out, nil
}

func (s *FileCommandStore) reloadLocked() error {
	if s.path == "" {
		return nil
	}
	raw, exists, err := cmdReadBoundedRegularSnapshot(s.path, maxCommandStoreBytes)
	if err != nil {
		return err
	}
	if !exists {
		s.incidents = make(map[cmdScopedKey]CommandIncidentRecord)
		s.alerts = make(map[cmdScopedKey]CommandAlertRecord)
		s.tasks = make(map[cmdScopedKey]CommandTaskRecord)
		s.slaPolicies = make(map[cmdVersionedPolicyKey]SLAPolicyRecord)
		s.canonicalOwnership = make(map[cmdTypedKey]CanonicalOwnershipRecord)
		s.savedViews = make(map[cmdScopedKey]CommandSavedViewRecord)
		s.escalations = make(map[cmdScopedKey]EscalationRecord)
		s.bulkJobs = make(map[cmdScopedKey]BulkJobRecord)
		s.bulkPreviews = make(map[cmdScopedKey]BulkPreview)
		s.outbox = make(map[cmdScopedKey]CommandOutboxRecord)
		s.relations = make(map[cmdScopedKey]CommandRelationRecord)
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated snapshot file", ErrCommandStoreInvalid)
	}
	var snap commandStoreSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode snapshot: %v", ErrCommandStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrCommandStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrCommandStoreInvalid, snap.SchemaVersion)
	}
	loaded, err := validateCommandSnapshotGraph(snap)
	if err != nil {
		return err
	}
	s.incidents = loaded.incidents
	s.alerts = loaded.alerts
	s.tasks = loaded.tasks
	s.slaPolicies = loaded.slaPolicies
	s.canonicalOwnership = loaded.canonicalOwnership
	s.savedViews = loaded.savedViews
	s.escalations = loaded.escalations
	s.bulkJobs = loaded.bulkJobs
	s.bulkPreviews = loaded.bulkPreviews
	s.outbox = loaded.outbox
	s.relations = loaded.relations
	return nil
}

func (s *FileCommandStore) lockAndReload(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.path == "" {
		return func() { s.mu.Unlock() }, nil
	}
	unlockFile, err := acquireCommandFileLock(ctx, s.path)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.reloadLocked(); err != nil {
		unlockFile()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		s.mu.Unlock()
	}, nil
}

func (s *FileCommandStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	snap := commandStoreSnapshot{SchemaVersion: 1}
	for _, v := range s.incidents {
		snap.Incidents = append(snap.Incidents, cloneIncidentRecord(v))
	}
	sort.Slice(snap.Incidents, func(i, j int) bool {
		if snap.Incidents[i].TenantRef != snap.Incidents[j].TenantRef {
			return snap.Incidents[i].TenantRef < snap.Incidents[j].TenantRef
		}
		if snap.Incidents[i].EnvironmentRef != snap.Incidents[j].EnvironmentRef {
			return snap.Incidents[i].EnvironmentRef < snap.Incidents[j].EnvironmentRef
		}
		return snap.Incidents[i].IncidentID < snap.Incidents[j].IncidentID
	})
	for _, v := range s.alerts {
		snap.Alerts = append(snap.Alerts, v)
	}
	sort.Slice(snap.Alerts, func(i, j int) bool {
		if snap.Alerts[i].TenantRef != snap.Alerts[j].TenantRef {
			return snap.Alerts[i].TenantRef < snap.Alerts[j].TenantRef
		}
		if snap.Alerts[i].EnvironmentRef != snap.Alerts[j].EnvironmentRef {
			return snap.Alerts[i].EnvironmentRef < snap.Alerts[j].EnvironmentRef
		}
		return snap.Alerts[i].AlertID < snap.Alerts[j].AlertID
	})
	for _, v := range s.tasks {
		snap.Tasks = append(snap.Tasks, cloneTaskRecord(v))
	}
	sort.Slice(snap.Tasks, func(i, j int) bool {
		if snap.Tasks[i].TenantRef != snap.Tasks[j].TenantRef {
			return snap.Tasks[i].TenantRef < snap.Tasks[j].TenantRef
		}
		if snap.Tasks[i].EnvironmentRef != snap.Tasks[j].EnvironmentRef {
			return snap.Tasks[i].EnvironmentRef < snap.Tasks[j].EnvironmentRef
		}
		return snap.Tasks[i].TaskID < snap.Tasks[j].TaskID
	})
	for _, v := range s.slaPolicies {
		snap.SLAPolicies = append(snap.SLAPolicies, cloneSLAPolicyRecord(v))
	}
	sort.Slice(snap.SLAPolicies, func(i, j int) bool {
		if snap.SLAPolicies[i].TenantRef != snap.SLAPolicies[j].TenantRef {
			return snap.SLAPolicies[i].TenantRef < snap.SLAPolicies[j].TenantRef
		}
		if snap.SLAPolicies[i].EnvironmentRef != snap.SLAPolicies[j].EnvironmentRef {
			return snap.SLAPolicies[i].EnvironmentRef < snap.SLAPolicies[j].EnvironmentRef
		}
		if snap.SLAPolicies[i].PolicyID != snap.SLAPolicies[j].PolicyID {
			return snap.SLAPolicies[i].PolicyID < snap.SLAPolicies[j].PolicyID
		}
		return snap.SLAPolicies[i].Version < snap.SLAPolicies[j].Version
	})
	for _, v := range s.canonicalOwnership {
		snap.CanonicalOwnership = append(snap.CanonicalOwnership, v)
	}
	sort.Slice(snap.CanonicalOwnership, func(i, j int) bool {
		if snap.CanonicalOwnership[i].TenantRef != snap.CanonicalOwnership[j].TenantRef {
			return snap.CanonicalOwnership[i].TenantRef < snap.CanonicalOwnership[j].TenantRef
		}
		if snap.CanonicalOwnership[i].EnvironmentRef != snap.CanonicalOwnership[j].EnvironmentRef {
			return snap.CanonicalOwnership[i].EnvironmentRef < snap.CanonicalOwnership[j].EnvironmentRef
		}
		if snap.CanonicalOwnership[i].Kind != snap.CanonicalOwnership[j].Kind {
			return snap.CanonicalOwnership[i].Kind < snap.CanonicalOwnership[j].Kind
		}
		return snap.CanonicalOwnership[i].ObjectID < snap.CanonicalOwnership[j].ObjectID
	})
	for _, v := range s.savedViews {
		snap.SavedViews = append(snap.SavedViews, cloneCommandSavedView(v))
	}
	sort.Slice(snap.SavedViews, func(i, j int) bool {
		if snap.SavedViews[i].TenantRef != snap.SavedViews[j].TenantRef {
			return snap.SavedViews[i].TenantRef < snap.SavedViews[j].TenantRef
		}
		if snap.SavedViews[i].EnvironmentRef != snap.SavedViews[j].EnvironmentRef {
			return snap.SavedViews[i].EnvironmentRef < snap.SavedViews[j].EnvironmentRef
		}
		return snap.SavedViews[i].ViewID < snap.SavedViews[j].ViewID
	})
	for _, v := range s.escalations {
		snap.Escalations = append(snap.Escalations, cloneEscalationRecord(v))
	}
	sort.Slice(snap.Escalations, func(i, j int) bool {
		if snap.Escalations[i].TenantRef != snap.Escalations[j].TenantRef {
			return snap.Escalations[i].TenantRef < snap.Escalations[j].TenantRef
		}
		if snap.Escalations[i].EnvironmentRef != snap.Escalations[j].EnvironmentRef {
			return snap.Escalations[i].EnvironmentRef < snap.Escalations[j].EnvironmentRef
		}
		return snap.Escalations[i].EscalationID < snap.Escalations[j].EscalationID
	})
	for _, v := range s.bulkJobs {
		snap.BulkJobs = append(snap.BulkJobs, cloneBulkJobRecord(v))
	}
	sort.Slice(snap.BulkJobs, func(i, j int) bool {
		if snap.BulkJobs[i].TenantRef != snap.BulkJobs[j].TenantRef {
			return snap.BulkJobs[i].TenantRef < snap.BulkJobs[j].TenantRef
		}
		if snap.BulkJobs[i].EnvironmentRef != snap.BulkJobs[j].EnvironmentRef {
			return snap.BulkJobs[i].EnvironmentRef < snap.BulkJobs[j].EnvironmentRef
		}
		return snap.BulkJobs[i].JobID < snap.BulkJobs[j].JobID
	})
	for _, v := range s.bulkPreviews {
		snap.BulkPreviews = append(snap.BulkPreviews, cloneBulkPreview(v))
	}
	sort.Slice(snap.BulkPreviews, func(i, j int) bool {
		if snap.BulkPreviews[i].TenantRef != snap.BulkPreviews[j].TenantRef {
			return snap.BulkPreviews[i].TenantRef < snap.BulkPreviews[j].TenantRef
		}
		if snap.BulkPreviews[i].EnvironmentRef != snap.BulkPreviews[j].EnvironmentRef {
			return snap.BulkPreviews[i].EnvironmentRef < snap.BulkPreviews[j].EnvironmentRef
		}
		return snap.BulkPreviews[i].PreviewID < snap.BulkPreviews[j].PreviewID
	})
	for _, v := range s.outbox {
		snap.Outbox = append(snap.Outbox, v)
	}
	sort.Slice(snap.Outbox, func(i, j int) bool {
		if snap.Outbox[i].TenantRef != snap.Outbox[j].TenantRef {
			return snap.Outbox[i].TenantRef < snap.Outbox[j].TenantRef
		}
		if snap.Outbox[i].EnvironmentRef != snap.Outbox[j].EnvironmentRef {
			return snap.Outbox[i].EnvironmentRef < snap.Outbox[j].EnvironmentRef
		}
		return snap.Outbox[i].OutboxID < snap.Outbox[j].OutboxID
	})
	for _, v := range s.relations {
		snap.Relations = append(snap.Relations, cloneCommandRelation(v))
	}
	sort.Slice(snap.Relations, func(i, j int) bool {
		if snap.Relations[i].TenantRef != snap.Relations[j].TenantRef {
			return snap.Relations[i].TenantRef < snap.Relations[j].TenantRef
		}
		if snap.Relations[i].EnvironmentRef != snap.Relations[j].EnvironmentRef {
			return snap.Relations[i].EnvironmentRef < snap.Relations[j].EnvironmentRef
		}
		return snap.Relations[i].RelationID < snap.Relations[j].RelationID
	})
	if _, err := validateCommandSnapshotGraph(snap); err != nil {
		return err
	}
	if s.beforePersist != nil {
		if err := s.beforePersist(); err != nil {
			return err
		}
	}
	limit := s.maxWriteBytes
	if limit <= 0 {
		limit = maxCommandStoreBytes
	}
	return cmdWriteBoundedRegularSnapshot(s.path, ".cmdr-command-*.tmp", snap, limit)
}

func snapshotRelationsLocked(s *FileCommandStore) map[cmdScopedKey]CommandRelationRecord {
	cp := make(map[cmdScopedKey]CommandRelationRecord, len(s.relations))
	for k, v := range s.relations {
		cp[k] = cloneCommandRelation(v)
	}
	return cp
}

func restoreRelationsLocked(s *FileCommandStore, snap map[cmdScopedKey]CommandRelationRecord) {
	s.relations = snap
}

func (s *FileCommandStore) GetIncident(tenantRef, envRef, incidentID string) (CommandIncidentRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CommandIncidentRecord{}, false
	}
	defer unlock()
	rec, ok := s.incidents[cmdScopedKey{tenantRef, envRef, incidentID}]
	if !ok {
		return CommandIncidentRecord{}, false
	}
	return cloneIncidentRecord(rec), true
}

func (s *FileCommandStore) ListIncidents(tenantRef, envRef string) []CommandIncidentRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]CommandIncidentRecord, 0)
	for _, inc := range s.incidents {
		if inc.TenantRef == tenantRef && inc.EnvironmentRef == envRef {
			out = append(out, cloneIncidentRecord(inc))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IncidentID < out[j].IncidentID })
	return out
}

func (s *FileCommandStore) GetTask(tenantRef, envRef, taskID string) (CommandTaskRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CommandTaskRecord{}, false
	}
	defer unlock()
	rec, ok := s.tasks[cmdScopedKey{tenantRef, envRef, taskID}]
	if !ok {
		return CommandTaskRecord{}, false
	}
	return cloneTaskRecord(rec), true
}

func (s *FileCommandStore) ListTasks(tenantRef, envRef string) []CommandTaskRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]CommandTaskRecord, 0)
	for _, tsk := range s.tasks {
		if tsk.TenantRef == tenantRef && tsk.EnvironmentRef == envRef {
			out = append(out, cloneTaskRecord(tsk))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TaskID < out[j].TaskID })
	return out
}

func (s *FileCommandStore) GetAlert(tenantRef, envRef, alertID string) (CommandAlertRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CommandAlertRecord{}, false
	}
	defer unlock()
	rec, ok := s.alerts[cmdScopedKey{tenantRef, envRef, alertID}]
	if !ok {
		return CommandAlertRecord{}, false
	}
	return rec, true
}

func (s *FileCommandStore) GetEscalation(tenantRef, envRef, escID string) (EscalationRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return EscalationRecord{}, false
	}
	defer unlock()
	rec, ok := s.escalations[cmdScopedKey{tenantRef, envRef, escID}]
	if !ok {
		return EscalationRecord{}, false
	}
	return cloneEscalationRecord(rec), true
}

func (s *FileCommandStore) GetSavedView(tenantRef, envRef, viewID string) (CommandSavedViewRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CommandSavedViewRecord{}, false
	}
	defer unlock()
	rec, ok := s.savedViews[cmdScopedKey{tenantRef, envRef, viewID}]
	if !ok {
		return CommandSavedViewRecord{}, false
	}
	return cloneCommandSavedView(rec), true
}

func (s *FileCommandStore) GetBulkJob(tenantRef, envRef, jobID string) (BulkJobRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return BulkJobRecord{}, false
	}
	defer unlock()
	rec, ok := s.bulkJobs[cmdScopedKey{tenantRef, envRef, jobID}]
	if !ok {
		return BulkJobRecord{}, false
	}
	return cloneBulkJobRecord(rec), true
}

func (s *FileCommandStore) GetOutbox(tenantRef, envRef, outboxID string) (CommandOutboxRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CommandOutboxRecord{}, false
	}
	defer unlock()
	rec, ok := s.outbox[cmdScopedKey{tenantRef, envRef, outboxID}]
	return rec, ok
}

func (s *FileCommandStore) ListOutbox(tenantRef, envRef string) []CommandOutboxRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]CommandOutboxRecord, 0)
	for _, ob := range s.outbox {
		if ob.TenantRef == tenantRef && ob.EnvironmentRef == envRef {
			out = append(out, ob)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OutboxID < out[j].OutboxID })
	return out
}

func (s *FileCommandStore) ListRelations(tenantRef, envRef string) []CommandRelationRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]CommandRelationRecord, 0)
	for _, r := range s.relations {
		if r.TenantRef == tenantRef && r.EnvironmentRef == envRef {
			out = append(out, cloneCommandRelation(r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelationID < out[j].RelationID })
	return out
}

func (s *FileCommandStore) GetSLAPolicy(tenantRef, envRef, policyID, version string) (SLAPolicyRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return SLAPolicyRecord{}, false
	}
	defer unlock()
	pol, ok := findPolicyForItem(s, tenantRef, envRef, policyID, version)
	if !ok {
		return SLAPolicyRecord{}, false
	}
	return cloneSLAPolicyRecord(pol), true
}

func (s *FileCommandStore) ListEscalations(tenantRef, envRef string) []EscalationRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]EscalationRecord, 0)
	for _, e := range s.escalations {
		if e.TenantRef == tenantRef && e.EnvironmentRef == envRef {
			out = append(out, cloneEscalationRecord(e))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EscalationID < out[j].EscalationID })
	return out
}

func (s *FileCommandStore) ListBulkJobs(tenantRef, envRef string) []BulkJobRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]BulkJobRecord, 0)
	for _, b := range s.bulkJobs {
		if b.TenantRef == tenantRef && b.EnvironmentRef == envRef {
			out = append(out, cloneBulkJobRecord(b))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out
}

func (s *FileCommandStore) ListSavedViews(tenantRef, envRef string) []CommandSavedViewRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]CommandSavedViewRecord, 0)
	for _, sv := range s.savedViews {
		if sv.TenantRef == tenantRef && sv.EnvironmentRef == envRef {
			out = append(out, cloneCommandSavedView(sv))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ViewID < out[j].ViewID })
	return out
}

func (s *FileCommandStore) ListSLAPolicies(tenantRef, envRef string) []SLAPolicyRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]SLAPolicyRecord, 0)
	for _, pol := range s.slaPolicies {
		if pol.TenantRef == tenantRef && pol.EnvironmentRef == envRef {
			out = append(out, cloneSLAPolicyRecord(pol))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PolicyID != out[j].PolicyID {
			return out[i].PolicyID < out[j].PolicyID
		}
		return out[i].Version < out[j].Version
	})
	return out
}

func cloneDimension(d *Dimension) *Dimension {
	if d == nil {
		return nil
	}
	cp := *d
	return &cp
}

func cloneAuthorizedFactors(f AuthorizedFactors) AuthorizedFactors {
	return AuthorizedFactors{
		Priority:   cloneDimension(f.Priority),
		Severity:   cloneDimension(f.Severity),
		Urgency:    cloneDimension(f.Urgency),
		Impact:     cloneDimension(f.Impact),
		Confidence: cloneDimension(f.Confidence),
		SLARisk:    cloneDimension(f.SLARisk),
	}
}

func cloneSourceFreshness(sf *SourceFreshness) *SourceFreshness {
	if sf == nil {
		return nil
	}
	cp := *sf
	return &cp
}

func cloneOwnershipHistory(in []OwnershipPeriod) []OwnershipPeriod {
	if len(in) == 0 {
		return nil
	}
	out := make([]OwnershipPeriod, len(in))
	for i, p := range in {
		if p.EndedAt != nil {
			t := *p.EndedAt
			p.EndedAt = &t
		}
		out[i] = p
	}
	return out
}

func cloneSLAPauses(in []SLAPauseInterval) []SLAPauseInterval {
	if len(in) == 0 {
		return nil
	}
	out := make([]SLAPauseInterval, len(in))
	for i, p := range in {
		if p.ResumedAt != nil {
			t := *p.ResumedAt
			p.ResumedAt = &t
		}
		out[i] = p
	}
	return out
}

func cloneIncidentRecord(c CommandIncidentRecord) CommandIncidentRecord {
	cp := c
	cp.ContributorRefs = append([]string(nil), c.ContributorRefs...)
	cp.WatcherRefs = append([]string(nil), c.WatcherRefs...)
	cp.OwnershipHistory = cloneOwnershipHistory(c.OwnershipHistory)
	cp.Proposals = cloneAssignmentProposals(c.Proposals)
	cp.Factors = cloneAuthorizedFactors(c.Factors)
	if len(c.DivergenceNotes) > 0 {
		cp.DivergenceNotes = make([]FactorDivergenceNote, len(c.DivergenceNotes))
		for i, n := range c.DivergenceNotes {
			n.Dimensions = append([]string(nil), n.Dimensions...)
			cp.DivergenceNotes[i] = n
		}
	}
	cp.FactorSuggestions = append([]FactorSuggestion(nil), c.FactorSuggestions...)
	cp.SourceContests = cloneSourceContests(c.SourceContests)
	cp.SLAPauses = cloneSLAPauses(c.SLAPauses)
	cp.SourceFreshness = cloneSourceFreshness(c.SourceFreshness)
	cp.StalenessAcks = append([]StalenessAck(nil), c.StalenessAcks...)
	cp.AlertIDs = append([]string(nil), c.AlertIDs...)
	cp.LinkedCaseIDs = append([]string(nil), c.LinkedCaseIDs...)
	cp.LinkedTaskIDs = append([]string(nil), c.LinkedTaskIDs...)
	cp.LinkedResultIDs = append([]string(nil), c.LinkedResultIDs...)
	cp.Labels = append([]string(nil), c.Labels...)
	cp.AuditTrail = append([]CommandAuditEntry(nil), c.AuditTrail...)
	if c.ResolvedAt != nil {
		t := *c.ResolvedAt
		cp.ResolvedAt = &t
	}
	if c.ClosedAt != nil {
		t := *c.ClosedAt
		cp.ClosedAt = &t
	}
	return cp
}

func cloneTaskRecord(t CommandTaskRecord) CommandTaskRecord {
	cp := t
	cp.ContributorRefs = append([]string(nil), t.ContributorRefs...)
	cp.WatcherRefs = append([]string(nil), t.WatcherRefs...)
	cp.OwnershipHistory = cloneOwnershipHistory(t.OwnershipHistory)
	cp.Proposals = cloneAssignmentProposals(t.Proposals)
	cp.Factors = cloneAuthorizedFactors(t.Factors)
	cp.SLAPauses = cloneSLAPauses(t.SLAPauses)
	cp.SourceFreshness = cloneSourceFreshness(t.SourceFreshness)
	cp.StalenessAcks = append([]StalenessAck(nil), t.StalenessAcks...)
	cp.Labels = append([]string(nil), t.Labels...)
	cp.DependsOnTaskIDs = append([]string(nil), t.DependsOnTaskIDs...)
	cp.AuditTrail = append([]CommandAuditEntry(nil), t.AuditTrail...)
	if t.ClosedAt != nil {
		v := *t.ClosedAt
		cp.ClosedAt = &v
	}
	return cp
}

func cloneCommandSavedView(v CommandSavedViewRecord) CommandSavedViewRecord {
	cp := v
	cp.SharedWith = append([]string(nil), v.SharedWith...)
	cp.Columns = append([]CommandSavedViewColumn(nil), v.Columns...)
	cp.AuditTrail = append([]CommandAuditEntry(nil), v.AuditTrail...)
	return cp
}

func cloneEscalationRecord(e EscalationRecord) EscalationRecord {
	cp := e
	cp.Notifications = cloneEscalationNotifications(e.Notifications)
	cp.AuditTrail = append([]CommandAuditEntry(nil), e.AuditTrail...)
	return cp
}

func cloneBulkJobRecord(b BulkJobRecord) BulkJobRecord {
	cp := b
	cp.Results = cloneBulkResults(b.Results)
	cp.AuditTrail = append([]CommandAuditEntry(nil), b.AuditTrail...)
	return cp
}

func cmdReadBoundedRegularSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	cleanPath := filepath.Clean(path)
	if cleanPath == "" || cleanPath == "." {
		return nil, false, fmt.Errorf("%w: invalid snapshot path", ErrCommandStoreInvalid)
	}
	info, err := os.Lstat(cleanPath) // #nosec G703 -- validated local durable command snapshot path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: stat: %v", ErrCommandStoreInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: snapshot must be a regular file", ErrCommandStoreInvalid)
	}
	f, err := os.Open(cleanPath) // #nosec G304,G703 -- validated local durable regular-file snapshot path checked via Lstat + SameFile
	if err != nil {
		return nil, false, fmt.Errorf("%w: open: %v", ErrCommandStoreInvalid, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, false, fmt.Errorf("%w: snapshot file identity mismatch", ErrCommandStoreInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w: read: %v", ErrCommandStoreInvalid, err)
	}
	if len(raw) > maxBytes {
		return nil, false, fmt.Errorf("%w: snapshot exceeds limit", ErrCommandStoreInvalid)
	}
	return raw, true, nil
}

func cmdWriteBoundedRegularSnapshot(path, tmpPattern string, v any, maxBytes int) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: target is not a regular file", ErrCommandStoreInvalid)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: snapshot exceeds size limit", ErrCommandStoreInvalid)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return syncCommandStoreDir(dir)
}
