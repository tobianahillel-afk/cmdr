package workqueue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	// Canonical Lot 6 permissions from cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md.
	PermSharedNotificationRead   = "perm.shared-capabilities.notification.read"
	PermSharedNotificationManage = "perm.shared-capabilities.notification.manage"
	PermSettingsPrincipalRead    = "perm.platform-settings.principal.read"
	PermSettingsSourceRead       = "perm.settings.source.read"

	// maxSLASeconds mirrors sla.go:66 (10 years) to eliminate int64 duration overflow (CMD-08).
	maxSLASeconds int64 = 315360000

	// Owner-service authority domains (CMD-01 / CMD-06 / CMD-08).
	OwnerDomainAlertProducer      = "alert-signal-producer"
	OwnerDomainFreshnessPublisher = "source-freshness-owner"
	OwnerDomainOwnershipRegister  = "canonical-ownership-register"
	OwnerDomainSLAPolicyOwner     = "sla-policy-owner"
)

// -------------------------------------------------------------------------
// CMD-01, CMD-06, CMD-07, CMD-09 Authoritative Ports
// -------------------------------------------------------------------------

// CommandLiveScopeAuthorizer optionally augments CommandAccessAuthorizer with live tenant/env
// scope verification so stale CommandCallerContext.AuthorizedTenants/Environments cannot bypass revocation.
type CommandLiveScopeAuthorizer interface {
	AuthorizeScope(ctx context.Context, principal, tenant, environment string) (bool, error)
}

// CommandOwnerServiceAuthorizer separates privileged owner-service operations (Alert/Signal ingestion,
// source freshness publication, canonical ownership register updates, SLA policy registration)
// from regular user coordination mutations (CMD-01, CMD-06, CMD-08).
type CommandOwnerServiceAuthorizer interface {
	AuthorizeOwnerServiceOp(ctx context.Context, caller CommandCallerContext, ownerDomain, operation, targetID string) (bool, error)
}

// ResolvedCommandPrincipal is returned by the canonical identity directory owner (CMD-07).
type ResolvedCommandPrincipal struct {
	PrincipalRef          string
	TenantRef             string
	EnvironmentRef        string
	Exists                bool
	Active                bool
	EligibleForAssignment bool
	EligibleForOwnership  bool
	Availability          string // "available", "unavailable", "unknown"
	TeamRefs              []string
}

// ResolvedCommandTeam is returned by the canonical team directory owner (CMD-07).
type ResolvedCommandTeam struct {
	TeamRef        string
	TenantRef      string
	EnvironmentRef string
	Exists         bool
	Active         bool
	Eligible       bool
	MemberRefs     []string
}

// CommandIdentityResolverPort resolves users and teams against canonical identity/team owners (CMD-07).
type CommandIdentityResolverPort interface {
	ResolvePrincipal(ctx context.Context, tenantRef, environmentRef, principalRef string) (ResolvedCommandPrincipal, error)
	ResolveTeam(ctx context.Context, tenantRef, environmentRef, teamRef string) (ResolvedCommandTeam, error)
}

// SourceRefreshRequest dispatches an authentic source freshness refresh request via durable outbox (CMD-06).
type SourceRefreshRequest struct {
	OutboxID       string `json:"outbox_id"`
	IdempotencyKey string `json:"idempotency_key"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	TargetKind     Kind   `json:"target_kind"`
	TargetID       string `json:"target_id"`
	SourceRef      string `json:"source_ref"`
	RequestedBy    string `json:"requested_by"`
	Rationale      string `json:"rationale"`
	CorrelationID  string `json:"correlation_id,omitempty"`
}

// SourceRefreshReceipt confirms transmission by an authoritative source refresh owner (CMD-06).
type SourceRefreshReceipt struct {
	ReceiptID                   string    `json:"receipt_id"`
	Status                      string    `json:"status"` // "transmitted", "blocked-no-canonical-owner", "unavailable"
	AuthoritativeOwnerConfirmed bool      `json:"authoritative_owner_confirmed"`
	TransmittedAt               time.Time `json:"transmitted_at"`
}

// SourceRefreshPort is the authoritative port for requesting source freshness refreshes (CMD-06).
type SourceRefreshPort interface {
	RequestRefresh(ctx context.Context, caller CommandCallerContext, req SourceRefreshRequest) (SourceRefreshReceipt, error)
}

// SourceContestRequest dispatches a source factor contest back to the factor's owning source (CMD-06).
type SourceContestRequest struct {
	OutboxID       string `json:"outbox_id"`
	IdempotencyKey string `json:"idempotency_key"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	IncidentID     string `json:"incident_id"`
	Dimension      string `json:"dimension"`
	ClaimedValue   string `json:"claimed_value"`
	TargetSource   string `json:"target_source"`
	Rationale      string `json:"rationale"`
	RequestedBy    string `json:"requested_by"`
	CorrelationID  string `json:"correlation_id,omitempty"`
}

// SourceContestReceipt proves receipt by the authoritative source factor owner (CMD-06).
type SourceContestReceipt struct {
	ReceiptID                   string    `json:"receipt_id"`
	Status                      string    `json:"status"` // "transmitted", "blocked-no-canonical-owner", "unavailable"
	AuthoritativeOwnerConfirmed bool      `json:"authoritative_owner_confirmed"`
	SourceMutated               bool      `json:"source_mutated"` // Must always be false
	TransmittedAt               time.Time `json:"transmitted_at"`
}

// SourceContestPort routes severity/confidence contests to the owning source boundary (CMD-06).
type SourceContestPort interface {
	SubmitSourceContest(ctx context.Context, caller CommandCallerContext, req SourceContestRequest) (SourceContestReceipt, error)
}

// NotificationDeliveryRequest dispatches an escalation notification via durable outbox (CMD-09).
type NotificationDeliveryRequest struct {
	OutboxID       string `json:"outbox_id"`
	IdempotencyKey string `json:"idempotency_key"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	EscalationID   string `json:"escalation_id"`
	NotificationID string `json:"notification_id"`
	RecipientRef   string `json:"recipient_ref"`
	Message        string `json:"message"`
	CorrelationID  string `json:"correlation_id,omitempty"`
}

// NotificationDeliveryReceipt proves delivery by an authoritative notification delivery owner (CMD-09).
type NotificationDeliveryReceipt struct {
	DeliveryReceiptID           string    `json:"delivery_receipt_id"`
	Status                      string    `json:"status"` // "delivered", "blocked-no-canonical-owner", "unavailable", "failed"
	AuthoritativeOwnerConfirmed bool      `json:"authoritative_owner_confirmed"`
	DeliveredAt                 time.Time `json:"delivered_at"`
}

// NotificationDeliveryPort is the authoritative Shared Capabilities delivery port for notifications (CMD-09).
type NotificationDeliveryPort interface {
	DeliverNotification(ctx context.Context, caller CommandCallerContext, req NotificationDeliveryRequest) (NotificationDeliveryReceipt, error)
}

// -------------------------------------------------------------------------
// CMD-04 Outbox & CMD-10 Relation Records + CMD-08 SLA Calendar
// -------------------------------------------------------------------------

// CommandOutboxRecord provides durable pre-send identity, idempotency, and crash reconciliation
// for all Command cross-product and external side effects (CMD-04).
type CommandOutboxRecord struct {
	OutboxID       string    `json:"outbox_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Kind           string    `json:"kind"` // "investigate-case-handoff", "govern-action-request", "shared-export-handoff", "escalation-notification", "freshness-refresh", "source-factor-contest"
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	TargetKind     string    `json:"target_kind"`
	TargetID       string    `json:"target_id"`
	TargetRevision uint64    `json:"target_revision,omitempty"`
	EscalationID   string    `json:"escalation_id,omitempty"`
	ActorRef       string    `json:"actor_ref"`
	CorrelationID  string    `json:"correlation_id,omitempty"`
	PayloadDigest  string    `json:"payload_digest"`
	State          string    `json:"state"` // "pending", "dispatched", "reconciled", "blocked-no-canonical-owner", "unavailable", "conflict"
	ExternalRef    string    `json:"external_ref,omitempty"`
	Attempts       int       `json:"attempts"`
	LastError      string    `json:"last_error,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CommandRelationRecord persists validated, typed relations and coherent backlinks (CMD-10).
type CommandRelationRecord struct {
	RelationID         string     `json:"relation_id"`
	TenantRef          string     `json:"tenant_ref"`
	EnvironmentRef     string     `json:"environment_ref"`
	RelationType       string     `json:"relation_type"`
	FromKind           string     `json:"from_kind"`
	FromID             string     `json:"from_id"`
	FromVersion        string     `json:"from_version,omitempty"`
	ToKind             string     `json:"to_kind"`
	ToID               string     `json:"to_id"`
	ToOwner            string     `json:"to_owner"` // "Command", "Investigate", "Govern", "Settings"
	ToVersion          string     `json:"to_version,omitempty"`
	Status             string     `json:"status"` // "active", "invalidated"
	CreatedBy          string     `json:"created_by"`
	CreatedAt          time.Time  `json:"created_at"`
	InvalidatedAt      *time.Time `json:"invalidated_at,omitempty"`
	InvalidationReason string     `json:"invalidation_reason,omitempty"`
}

// SLACalendar defines working hours and holiday exclusions for versioned SLA policies (CMD-08).
type SLACalendar struct {
	Mode        string         `json:"mode,omitempty"` // "" or "24x7", or "business-hours"
	Workdays    []time.Weekday `json:"workdays,omitempty"`
	StartMinute int            `json:"start_minute,omitempty"` // 0..1439 in policy Timezone
	EndMinute   int            `json:"end_minute,omitempty"`   // 1..1440 (> StartMinute)
	Holidays    []string       `json:"holidays,omitempty"`     // "YYYY-MM-DD" civil dates in policy Timezone
}

type cmdVersionedPolicyKey struct {
	tenant  string
	env     string
	id      string
	version string
}

// -------------------------------------------------------------------------
// CMD-01 Live Authorization & Privilege Separation Helpers
// -------------------------------------------------------------------------

func liveHasPerm(ctx context.Context, auth CommandAccessAuthorizer, caller CommandCallerContext, want string) (bool, error) {
	if ctx == nil || ctx.Err() != nil || auth == nil {
		return false, ErrCommandUnauthorized
	}
	alias := ""
	switch want {
	case PermSettingsTenantRead:
		alias = permSettingsTenantReadAlias
	case permSettingsTenantReadAlias:
		alias = PermSettingsTenantRead
	case PermSettingsTenantManage:
		alias = permSettingsTenantManageAlias
	case permSettingsTenantManageAlias:
		alias = PermSettingsTenantManage
	}
	ok, err := auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, want)
	if err != nil {
		return false, err
	}
	if ok {
		return true, nil
	}
	if alias != "" {
		return auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, alias)
	}
	return false, nil
}

func checkLiveScope(ctx context.Context, auth CommandAccessAuthorizer, caller CommandCallerContext) error {
	if auth == nil {
		return ErrCommandUnauthorized
	}
	if scoper, ok := auth.(CommandLiveScopeAuthorizer); ok {
		allowed, err := scoper.AuthorizeScope(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef)
		if err != nil || !allowed {
			return ErrCommandUnauthorized
		}
	}
	return nil
}

func canReadTargetLive(ctx context.Context, auth CommandAccessAuthorizer, caller CommandCallerContext, kind Kind, id string) (bool, error) {
	if ctx == nil || ctx.Err() != nil || auth == nil {
		return false, ErrCommandUnauthorized
	}
	if err := checkLiveScope(ctx, auth, caller); err != nil {
		return false, nil
	}
	readPerm := PermIncidentRead
	if kind == Task {
		readPerm = PermCommandRead
	}
	hasPerm, err := liveHasPerm(ctx, auth, caller, readPerm)
	if err != nil || !hasPerm {
		return false, err
	}
	return auth.CanReadObject(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, kind, id)
}

// authorizeCommandMutationLive enforces live RBAC, live scope, live target object ACL/revocation,
// ADR-0008 MSSP read-only, Govern boundary, and OPEN-013 Class-2 policy (CMD-01).
// It NEVER trusts caller-supplied CommandCallerContext.Permissions as sufficient proof.
func authorizeCommandMutationLive(
	ctx context.Context,
	auth CommandAccessAuthorizer,
	policy CommandClass2PolicyPort,
	caller CommandCallerContext,
	requiredPerm string,
	targetKind Kind,
	targetID string,
	capID string,
	action string,
) error {
	if ctx == nil || ctx.Err() != nil {
		return ErrCommandUnauthorized
	}
	mode, err := cmdValidateCaller(caller)
	if err != nil {
		return err
	}
	if caller.MSSPAggregatedView {
		return ErrCommandMSSPReadOnly
	}
	if requiredPerm == permGovernDecisionApprove || requiredPerm == permGovernResponseRunExecute || requiredPerm == permGovernResponseRunRollback {
		return ErrCommandGovernBoundary
	}
	if auth == nil {
		return ErrCommandUnauthorized
	}
	if err := checkLiveScope(ctx, auth, caller); err != nil {
		return err
	}
	hasLive, err := liveHasPerm(ctx, auth, caller, requiredPerm)
	if err != nil || !hasLive {
		return ErrCommandUnauthorized
	}
	if targetKind == Incident || targetKind == Task {
		canObj, objErr := canReadTargetLive(ctx, auth, caller, targetKind, targetID)
		if objErr != nil || !canObj {
			return ErrCommandUnauthorized
		}
	}
	if policy == nil {
		return ErrCommandPolicyRequired
	}
	allowed, _, err := policy.CheckClass2Authority(ctx, CommandClass2PolicyRequest{
		ActorRef:       caller.ActorRef,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		Capability:     capID,
		Action:         action,
		TargetID:       targetID,
		DeploymentMode: mode,
		CorrelationID:  caller.CorrelationID,
	})
	if err != nil || !allowed {
		return ErrCommandUnauthorized
	}
	return nil
}

func authorizeOwnerServiceOp(ctx context.Context, ownerAuth CommandOwnerServiceAuthorizer, caller CommandCallerContext, ownerDomain, op, targetID string) error {
	if caller.MSSPAggregatedView {
		return ErrCommandMSSPReadOnly
	}
	if ctx == nil || ctx.Err() != nil || ownerAuth == nil {
		return fmt.Errorf("%w: %w", ErrCommandUnauthorized, ErrCommandOwnerAuthorityRequired)
	}
	ok, err := ownerAuth.AuthorizeOwnerServiceOp(ctx, caller, ownerDomain, op, targetID)
	if err != nil || !ok {
		return fmt.Errorf("%w: %w", ErrCommandUnauthorized, ErrCommandOwnerAuthorityRequired)
	}
	return nil
}

// -------------------------------------------------------------------------
// CMD-02 Unified Live Authorized Projections for Mutation Responses
// -------------------------------------------------------------------------

// CommandSourceObjectAuthorizer optionally allows checking per-object Alert/Signal
// revocations in addition to coarse kind-level permissions (CMD-02 / P1-4).
type CommandSourceObjectAuthorizer interface {
	CanReadSourceObject(ctx context.Context, principal, tenant, environment, kind, id string) (bool, error)
}

func canReadSingleAlertLive(ctx context.Context, auth CommandAccessAuthorizer, caller CommandCallerContext, al CommandAlertRecord, canAlert, canSignal bool) (bool, error) {
	if al.Kind == "signal" {
		if !canSignal {
			return false, nil
		}
	} else {
		if !canAlert {
			return false, nil
		}
	}
	if srcObjAuth, ok := auth.(CommandSourceObjectAuthorizer); ok {
		return srcObjAuth.CanReadSourceObject(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, al.Kind, al.AlertID)
	}
	return true, nil
}

func canReadSourceFactorsLive(ctx context.Context, auth CommandAccessAuthorizer, store *FileCommandStore, caller CommandCallerContext, alertIDs []string) (bool, error) {
	if auth == nil || store == nil {
		return false, ErrCommandUnauthorized
	}
	canAlert, err := liveHasPerm(ctx, auth, caller, PermAlertRead)
	if err != nil {
		return false, err
	}
	canSignal, err := liveHasPerm(ctx, auth, caller, PermSignalRead)
	if err != nil {
		return false, err
	}
	hasFound := false
	for _, aid := range alertIDs {
		al, ok := store.GetAlert(caller.TenantRef, caller.EnvironmentRef, aid)
		if !ok {
			continue
		}
		hasFound = true
		allowed, rErr := canReadSingleAlertLive(ctx, auth, caller, al, canAlert, canSignal)
		if rErr != nil || !allowed {
			return false, rErr
		}
	}
	if !hasFound {
		return canAlert, nil
	}
	return true, nil
}

func maskAuthorizedFactorsLive(ctx context.Context, auth CommandAccessAuthorizer, store *FileCommandStore, caller CommandCallerContext, raw AuthorizedFactors, alertIDs []string) (AuthorizedFactors, error) {
	out := AuthorizedFactors{
		Priority: cloneDimension(raw.Priority),
		Urgency:  cloneDimension(raw.Urgency),
		Impact:   cloneDimension(raw.Impact),
	}
	canSource, err := canReadSourceFactorsLive(ctx, auth, store, caller, alertIDs)
	if err != nil {
		return AuthorizedFactors{}, err
	}
	if canSource {
		out.Severity = cloneDimension(raw.Severity)
		out.Confidence = cloneDimension(raw.Confidence)
	}
	canSLA, err := liveHasPerm(ctx, auth, caller, PermSettingsTenantRead)
	if err != nil {
		return AuthorizedFactors{}, err
	}
	if canSLA {
		out.SLARisk = cloneDimension(raw.SLARisk)
	}
	return out, nil
}

func resolveCaseReadPort(explicit InvestigateCaseReadPort, caseHand InvestigateCaseHandoffPort, auth CommandAccessAuthorizer) InvestigateCaseReadPort {
	if explicit != nil {
		return explicit
	}
	if rp, ok := caseHand.(InvestigateCaseReadPort); ok && rp != nil {
		return rp
	}
	if owner, ok := auth.(*CanonicalCommandOwner); ok && owner != nil && owner.casePort != nil {
		return owner.casePort
	}
	return nil
}

func maskStalenessAcksLive(ctx context.Context, auth CommandAccessAuthorizer, caller CommandCallerContext, acks []StalenessAck) ([]StalenessAck, error) {
	if len(acks) == 0 {
		return acks, nil
	}
	out := make([]StalenessAck, len(acks))
	copy(out, acks)
	for i := range out {
		if out[i].ValidationTask == "" {
			continue
		}
		ok, err := canReadTargetLive(ctx, auth, caller, Task, out[i].ValidationTask)
		if err != nil {
			return nil, err
		}
		if !ok {
			out[i].ValidationTask = ""
		}
	}
	return out, nil
}

func maskIncidentRecordLive(ctx context.Context, auth CommandAccessAuthorizer, store *FileCommandStore, caller CommandCallerContext, rec CommandIncidentRecord) (CommandIncidentRecord, error) {
	return maskIncidentRecordLiveWithCasePort(ctx, auth, store, resolveCaseReadPort(nil, nil, auth), caller, rec)
}

func maskIncidentRecordLiveWithCasePort(ctx context.Context, auth CommandAccessAuthorizer, store *FileCommandStore, casePort InvestigateCaseReadPort, caller CommandCallerContext, rec CommandIncidentRecord) (CommandIncidentRecord, error) {
	masked := cloneIncidentRecord(rec)
	factors, err := maskAuthorizedFactorsLive(ctx, auth, store, caller, rec.Factors, rec.AlertIDs)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	masked.Factors = factors

	canSLA, err := liveHasPerm(ctx, auth, caller, PermSettingsTenantRead)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	if !canSLA {
		masked.SLAPolicyID = ""
		masked.SLAPolicyVersion = ""
		masked.SLAPauses = nil
	}

	canAlert, err := liveHasPerm(ctx, auth, caller, PermAlertRead)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	canSignal, err := liveHasPerm(ctx, auth, caller, PermSignalRead)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	if len(rec.AlertIDs) > 0 {
		filtered := make([]string, 0, len(rec.AlertIDs))
		for _, aid := range rec.AlertIDs {
			al, ok := store.GetAlert(caller.TenantRef, caller.EnvironmentRef, aid)
			if !ok {
				continue
			}
			allowed, aErr := canReadSingleAlertLive(ctx, auth, caller, al, canAlert, canSignal)
			if aErr != nil {
				return CommandIncidentRecord{}, aErr
			}
			if allowed {
				filtered = append(filtered, aid)
			}
		}
		masked.AlertIDs = filtered
	}
	if !canAlert && !canSignal {
		masked.SourceContests = nil
	} else {
		canSource, sErr := canReadSourceFactorsLive(ctx, auth, store, caller, rec.AlertIDs)
		if sErr != nil {
			return CommandIncidentRecord{}, sErr
		}
		if !canSource {
			masked.SourceContests = nil
		}
	}

	canCase, err := liveHasPerm(ctx, auth, caller, PermInvestigateCaseRead)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	if !canCase || casePort == nil {
		masked.LinkedCaseIDs = nil
	} else if len(rec.LinkedCaseIDs) > 0 {
		filteredCases := make([]string, 0, len(rec.LinkedCaseIDs))
		for _, cid := range rec.LinkedCaseIDs {
			summary, cErr := casePort.ReadAuthorizedCaseSummary(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, cid)
			if cErr == nil && summary != nil && summary.CaseID == cid {
				filteredCases = append(filteredCases, cid)
			}
		}
		masked.LinkedCaseIDs = filteredCases
	}

	canResult, err := liveHasPerm(ctx, auth, caller, PermGovernResultRead)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	if !canResult {
		masked.LinkedResultIDs = nil
	}

	if masked.DuplicateOfID != "" {
		okDup, dErr := canReadTargetLive(ctx, auth, caller, Incident, masked.DuplicateOfID)
		if dErr != nil {
			return CommandIncidentRecord{}, dErr
		}
		if !okDup {
			masked.DuplicateOfID = ""
		}
	}

	if len(rec.LinkedTaskIDs) > 0 {
		filteredTasks := make([]string, 0, len(rec.LinkedTaskIDs))
		for _, tid := range rec.LinkedTaskIDs {
			ok, tErr := canReadTargetLive(ctx, auth, caller, Task, tid)
			if tErr != nil {
				return CommandIncidentRecord{}, tErr
			}
			if ok {
				filteredTasks = append(filteredTasks, tid)
			}
		}
		masked.LinkedTaskIDs = filteredTasks
	}

	maskedAcks, ackErr := maskStalenessAcksLive(ctx, auth, caller, masked.StalenessAcks)
	if ackErr != nil {
		return CommandIncidentRecord{}, ackErr
	}
	masked.StalenessAcks = maskedAcks
	return masked, nil
}

func maskEscalationRecordLive(ctx context.Context, auth CommandAccessAuthorizer, casePort InvestigateCaseReadPort, caller CommandCallerContext, rec EscalationRecord) (EscalationRecord, error) {
	masked := cloneEscalationRecord(rec)
	canCase, err := liveHasPerm(ctx, auth, caller, PermInvestigateCaseRead)
	if err != nil {
		return EscalationRecord{}, err
	}
	canGovRead, err := liveHasPerm(ctx, auth, caller, PermGovernResultRead)
	if err != nil {
		return EscalationRecord{}, err
	}
	canGovReq, err := liveHasPerm(ctx, auth, caller, PermGovernActionRequestCreate)
	if err != nil {
		return EscalationRecord{}, err
	}
	canGovern := canGovRead || canGovReq
	caseAuthorized := canCase
	if masked.LinkedCaseID != "" {
		if !canCase || casePort == nil {
			masked.LinkedCaseID = ""
			caseAuthorized = false
		} else {
			summary, cErr := casePort.ReadAuthorizedCaseSummary(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, masked.LinkedCaseID)
			if cErr != nil || summary == nil || summary.CaseID != masked.LinkedCaseID {
				masked.LinkedCaseID = ""
				caseAuthorized = false
			}
		}
	}
	if !canGovern {
		masked.GovernActionReqID = ""
	}
	if !caseAuthorized || !canGovern {
		masked.AuditTrail = nil
	}
	return masked, nil
}

func taskSourceAlertIDs(store *FileCommandStore, tenantRef, envRef string, rec CommandTaskRecord) []string {
	var ids []string
	if rec.SourceKind == "alert" && rec.SourceID != "" {
		ids = append(ids, rec.SourceID)
	}
	if rec.IncidentID != "" && store != nil {
		if inc, ok := store.GetIncident(tenantRef, envRef, rec.IncidentID); ok {
			ids = append(ids, inc.AlertIDs...)
		}
	}
	return ids
}

func maskTaskRecordLive(ctx context.Context, auth CommandAccessAuthorizer, store *FileCommandStore, caller CommandCallerContext, rec CommandTaskRecord) (CommandTaskRecord, error) {
	masked := cloneTaskRecord(rec)
	srcAlertIDs := taskSourceAlertIDs(store, caller.TenantRef, caller.EnvironmentRef, rec)
	factors, err := maskAuthorizedFactorsLive(ctx, auth, store, caller, rec.Factors, srcAlertIDs)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	masked.Factors = factors

	canSLA, err := liveHasPerm(ctx, auth, caller, PermSettingsTenantRead)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	if !canSLA {
		masked.SLAPolicyID = ""
		masked.SLAPolicyVersion = ""
		masked.SLAPauses = nil
		if masked.SourceKind == "sla" {
			masked.SourceID = ""
		}
	}

	canResult, err := liveHasPerm(ctx, auth, caller, PermGovernResultRead)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	if !canResult {
		masked.ResultID = ""
		if masked.SourceKind == "result" {
			masked.SourceID = ""
		}
	}

	if masked.IncidentID != "" {
		ok, iErr := canReadTargetLive(ctx, auth, caller, Incident, masked.IncidentID)
		if iErr != nil {
			return CommandTaskRecord{}, iErr
		}
		if !ok {
			masked.IncidentID = ""
			if masked.SourceKind == "incident" || (masked.SourceKind == "sla" && masked.SourceID == rec.IncidentID) {
				masked.SourceID = ""
			}
		}
	}
	if masked.SourceKind == "sla" && masked.SourceID != "" {
		if _, isInc := store.GetIncident(caller.TenantRef, caller.EnvironmentRef, masked.SourceID); isInc {
			ok, iErr := canReadTargetLive(ctx, auth, caller, Incident, masked.SourceID)
			if iErr != nil {
				return CommandTaskRecord{}, iErr
			}
			if !ok {
				masked.SourceID = ""
			}
		} else if _, isTsk := store.GetTask(caller.TenantRef, caller.EnvironmentRef, masked.SourceID); isTsk {
			ok, tErr := canReadTargetLive(ctx, auth, caller, Task, masked.SourceID)
			if tErr != nil {
				return CommandTaskRecord{}, tErr
			}
			if !ok {
				masked.SourceID = ""
			}
		}
	}
	if masked.SourceKind == "improvement" && masked.SourceID != "" {
		if _, isInc := store.GetIncident(caller.TenantRef, caller.EnvironmentRef, masked.SourceID); isInc {
			ok, iErr := canReadTargetLive(ctx, auth, caller, Incident, masked.SourceID)
			if iErr != nil {
				return CommandTaskRecord{}, iErr
			}
			if !ok {
				masked.SourceID = ""
			}
		} else if _, isTsk := store.GetTask(caller.TenantRef, caller.EnvironmentRef, masked.SourceID); isTsk {
			ok, tErr := canReadTargetLive(ctx, auth, caller, Task, masked.SourceID)
			if tErr != nil {
				return CommandTaskRecord{}, tErr
			}
			if !ok {
				masked.SourceID = ""
			}
		} else if !canResult {
			masked.SourceID = ""
		}
	}
	if masked.SourceKind == "alert" && masked.SourceID != "" {
		al, ok := store.GetAlert(caller.TenantRef, caller.EnvironmentRef, masked.SourceID)
		if !ok {
			masked.SourceID = ""
		} else {
			canAlert, aErr := liveHasPerm(ctx, auth, caller, PermAlertRead)
			if aErr != nil {
				return CommandTaskRecord{}, aErr
			}
			canSignal, sErr := liveHasPerm(ctx, auth, caller, PermSignalRead)
			if sErr != nil {
				return CommandTaskRecord{}, sErr
			}
			allowed, pErr := canReadSingleAlertLive(ctx, auth, caller, al, canAlert, canSignal)
			if pErr != nil {
				return CommandTaskRecord{}, pErr
			}
			if !allowed {
				masked.SourceID = ""
			}
		}
	}
	if len(rec.DependsOnTaskIDs) > 0 {
		filteredDeps := make([]string, 0, len(rec.DependsOnTaskIDs))
		for _, depID := range rec.DependsOnTaskIDs {
			ok, dErr := canReadTargetLive(ctx, auth, caller, Task, depID)
			if dErr != nil {
				return CommandTaskRecord{}, dErr
			}
			if ok {
				filteredDeps = append(filteredDeps, depID)
			}
		}
		masked.DependsOnTaskIDs = filteredDeps
	}
	maskedAcks, ackErr := maskStalenessAcksLive(ctx, auth, caller, masked.StalenessAcks)
	if ackErr != nil {
		return CommandTaskRecord{}, ackErr
	}
	masked.StalenessAcks = maskedAcks
	return masked, nil
}

// -------------------------------------------------------------------------
// CMD-06 Owner-Authenticated & Fail-Closed Freshness Validation
// -------------------------------------------------------------------------

func validateOwnerPublishedFreshness(sf *SourceFreshness, now time.Time) error {
	if sf == nil {
		return ErrCommandInvalidInput
	}
	if !cmdValidStrictID(sf.Source) || !cmdValidBoundedID(sf.SourceVersion, 96) || !cmdValidBoundedID(sf.PolicyVersion, 64) {
		return ErrCommandInvalidInput
	}
	if sf.AgingAfterSeconds <= 0 || sf.StaleAfterSeconds <= sf.AgingAfterSeconds || sf.StaleAfterSeconds > maxSLASeconds {
		return ErrCommandInvalidInput
	}
	if sf.ObservedAt == "" {
		return ErrCommandInvalidInput
	}
	observed, err := time.Parse(time.RFC3339Nano, sf.ObservedAt)
	if err != nil || observed.IsZero() || strings.TrimSpace(sf.ObservedAt) != sf.ObservedAt || observed.After(now) {
		return ErrCommandInvalidInput
	}
	if sf.ExpiresAt != "" {
		exp, expErr := time.Parse(time.RFC3339Nano, sf.ExpiresAt)
		if expErr != nil || exp.IsZero() || strings.TrimSpace(sf.ExpiresAt) != sf.ExpiresAt || !exp.After(observed) {
			return ErrCommandInvalidInput
		}
	}
	if _, err := sourceFreshness(sf, now); err != nil {
		return ErrCommandInvalidInput
	}
	return nil
}

// checkFreshnessForMutationStrict enforces CMD-06 fail-closed freshness before unsafe mutations:
// rejects nil, malformed, missing ObservedAt/PolicyVersion/thresholds, future ObservedAt, expired ExpiresAt,
// "stale", "source-unavailable", "unknown", and aged/expired/future "partial" metadata.
func checkFreshnessForMutationStrict(sf *SourceFreshness, now time.Time) (*FreshnessProjection, error) {
	if sf == nil {
		return nil, fmt.Errorf("%w: missing authoritative source freshness", ErrCommandStaleMutation)
	}
	fp, err := sourceFreshness(sf, now)
	if err != nil || fp == nil {
		return nil, fmt.Errorf("%w: invalid source freshness metadata", ErrCommandStaleMutation)
	}
	if sf.ObservedAt == "" || sf.PolicyVersion == "" || sf.AgingAfterSeconds <= 0 || sf.StaleAfterSeconds <= sf.AgingAfterSeconds {
		return fp, fmt.Errorf("%w: incomplete freshness policy or observation timestamp", ErrCommandStaleMutation)
	}
	observed, parseErr := time.Parse(time.RFC3339Nano, sf.ObservedAt)
	if parseErr != nil || observed.IsZero() || observed.After(now) {
		return fp, fmt.Errorf("%w: future or invalid freshness observed_at", ErrCommandStaleMutation)
	}
	if sf.ExpiresAt != "" {
		exp, expErr := time.Parse(time.RFC3339Nano, sf.ExpiresAt)
		if expErr != nil || exp.IsZero() || !exp.After(observed) || !now.Before(exp) {
			return fp, fmt.Errorf("%w: source freshness expired", ErrCommandStaleMutation)
		}
	}
	switch fp.State {
	case "stale", "source-unavailable", "unknown":
		return fp, fmt.Errorf("%w: state=%s source=%s", ErrCommandStaleMutation, fp.State, fp.Source)
	case "partial":
		if now.Sub(observed).Seconds() >= float64(sf.StaleAfterSeconds) {
			return fp, fmt.Errorf("%w: stale partial source=%s", ErrCommandStaleMutation, fp.Source)
		}
	}
	return fp, nil
}

// -------------------------------------------------------------------------
// CMD-07 Canonical Identity Resolution & Proposal Helpers
// -------------------------------------------------------------------------

func resolveCommandIdentity(
	ctx context.Context,
	idRes CommandIdentityResolverPort,
	tenantRef, envRef, ownerRef, teamRef string,
	forOwnership bool,
) error {
	if idRes == nil {
		return ErrCommandExternalUnavailable
	}
	var resolvedUser ResolvedCommandPrincipal
	if ownerRef != "" {
		u, err := idRes.ResolvePrincipal(ctx, tenantRef, envRef, ownerRef)
		if err != nil {
			return ErrCommandExternalUnavailable
		}
		if !u.Exists || !u.Active || u.TenantRef != tenantRef || u.EnvironmentRef != envRef {
			return ErrCommandInvalidInput
		}
		if forOwnership {
			if !u.EligibleForOwnership {
				return ErrCommandUnauthorized
			}
		} else if !u.EligibleForAssignment {
			return ErrCommandUnauthorized
		}
		if u.Availability == "unavailable" {
			return ErrCommandConflict
		}
		resolvedUser = u
	}
	if teamRef != "" {
		tm, err := idRes.ResolveTeam(ctx, tenantRef, envRef, teamRef)
		if err != nil {
			return ErrCommandExternalUnavailable
		}
		if !tm.Exists || !tm.Active || !tm.Eligible || tm.TenantRef != tenantRef || tm.EnvironmentRef != envRef {
			return ErrCommandInvalidInput
		}
		if ownerRef != "" && !cmdHasScope(tm.MemberRefs, ownerRef) && !cmdHasScope(resolvedUser.TeamRefs, teamRef) {
			return ErrCommandConflict
		}
	}
	return nil
}

func supersedePendingProposals(props []AssignmentProposal, exceptID, reason string) {
	for i := range props {
		if props[i].Status == "pending" && props[i].ProposalID != exceptID {
			props[i].Status = "superseded"
			props[i].DispositionReason = reason
		}
	}
}

func isValidProposalStatus(st string) bool {
	switch st {
	case "pending", "accepted", "declined", "superseded", "expired":
		return true
	default:
		return false
	}
}

// -------------------------------------------------------------------------
// CMD-08 Immutable Versioned SLA Policy & Calendar / DST / Closure Engine
// -------------------------------------------------------------------------

func validateSLACalendar(cal SLACalendar) error {
	if cal.Mode == "" || cal.Mode == "24x7" {
		return nil
	}
	if cal.Mode != "business-hours" {
		return ErrCommandInvalidInput
	}
	if len(cal.Workdays) == 0 || cal.StartMinute < 0 || cal.StartMinute >= 1440 || cal.EndMinute <= cal.StartMinute || cal.EndMinute > 1440 {
		return ErrCommandInvalidInput
	}
	seenDay := make(map[time.Weekday]bool, len(cal.Workdays))
	for _, wd := range cal.Workdays {
		if wd < time.Sunday || wd > time.Saturday || seenDay[wd] {
			return ErrCommandInvalidInput
		}
		seenDay[wd] = true
	}
	for _, h := range cal.Holidays {
		if len(h) != 10 {
			return ErrCommandInvalidInput
		}
		if _, err := time.Parse("2006-01-02", h); err != nil {
			return ErrCommandInvalidInput
		}
	}
	return nil
}

func cloneSLAPolicyRecord(pol SLAPolicyRecord) SLAPolicyRecord {
	cp := pol
	cp.Calendar.Workdays = append([]time.Weekday(nil), pol.Calendar.Workdays...)
	cp.Calendar.Holidays = append([]string(nil), pol.Calendar.Holidays...)
	return cp
}

func findPolicyForItem(store *FileCommandStore, tenant, env, policyID, policyVersion string) (SLAPolicyRecord, bool) {
	if policyID == "" {
		return SLAPolicyRecord{}, false
	}
	if policyVersion != "" {
		pol, ok := store.slaPolicies[cmdVersionedPolicyKey{tenant, env, policyID, policyVersion}]
		return pol, ok
	}
	// Fallback only when a single unique version exists for legacy snapshots without SLAPolicyVersion.
	var matched SLAPolicyRecord
	count := 0
	for k, pol := range store.slaPolicies {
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

func safeAddInt64(a, b int64) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, true
}

func durationSecondsSafe(start, end time.Time) (int64, bool) {
	if !end.After(start) {
		return 0, true
	}
	secs := int64(end.Unix() - start.Unix())
	if end.Nanosecond() < start.Nanosecond() {
		secs--
	}
	if secs < 0 {
		secs = 0
	}
	return secs, true
}

func isWorkday(cal SLACalendar, wd time.Weekday) bool {
	for _, d := range cal.Workdays {
		if d == wd {
			return true
		}
	}
	return false
}

func holidaySet(cal SLACalendar) map[string]bool {
	if len(cal.Holidays) == 0 {
		return nil
	}
	m := make(map[string]bool, len(cal.Holidays))
	for _, h := range cal.Holidays {
		m[h] = true
	}
	return m
}

// workingIntervalsOverlap computes total working seconds inside [start, end] under cal and loc,
// handling civil-date DST spring-forward (23h) and fall-back (25h) days accurately (CMD-08).
func computeWorkingSeconds(cal SLACalendar, loc *time.Location, start, end time.Time, holidays map[string]bool) (int64, bool) {
	if !end.After(start) {
		return 0, true
	}
	if cal.Mode == "" || cal.Mode == "24x7" {
		return durationSecondsSafe(start, end)
	}
	sLoc := start.In(loc)
	eLoc := end.In(loc)
	curDay := time.Date(sLoc.Year(), sLoc.Month(), sLoc.Day(), 0, 0, 0, 0, loc)
	lastDay := time.Date(eLoc.Year(), eLoc.Month(), eLoc.Day(), 0, 0, 0, 0, loc)
	var total int64
	// Guard loop bound against astronomical time spans (> 15 years).
	const maxDays = 5500
	days := 0
	for !curDay.After(lastDay) {
		days++
		if days > maxDays {
			return 0, false
		}
		if isWorkday(cal, curDay.Weekday()) && !holidays[curDay.Format("2006-01-02")] {
			wStart := time.Date(curDay.Year(), curDay.Month(), curDay.Day(), cal.StartMinute/60, cal.StartMinute%60, 0, 0, loc)
			wEnd := time.Date(curDay.Year(), curDay.Month(), curDay.Day(), cal.EndMinute/60, cal.EndMinute%60, 0, 0, loc)
			if wEnd.After(wStart) {
				ovStart := wStart
				if start.After(ovStart) {
					ovStart = start
				}
				ovEnd := wEnd
				if end.Before(ovEnd) {
					ovEnd = end
				}
				if ovEnd.After(ovStart) {
					seg, ok := durationSecondsSafe(ovStart, ovEnd)
					if !ok {
						return 0, false
					}
					total, ok = safeAddInt64(total, seg)
					if !ok {
						return 0, false
					}
				}
			}
		}
		curDay = curDay.AddDate(0, 0, 1)
	}
	return total, true
}

// advanceWorkingSeconds finds the exact civil timestamp after consuming targetWorkingSecs of working time from start.
func advanceWorkingSeconds(cal SLACalendar, loc *time.Location, start time.Time, targetWorkingSecs int64, holidays map[string]bool) (time.Time, bool) {
	if targetWorkingSecs <= 0 {
		return start.UTC(), true
	}
	if cal.Mode == "" || cal.Mode == "24x7" {
		if targetWorkingSecs > maxSLASeconds*2 {
			return time.Time{}, false
		}
		return start.UTC().Add(time.Duration(targetWorkingSecs) * time.Second), true
	}
	rem := targetWorkingSecs
	sLoc := start.In(loc)
	curDay := time.Date(sLoc.Year(), sLoc.Month(), sLoc.Day(), 0, 0, 0, 0, loc)
	const maxDays = 5500
	for days := 0; days < maxDays; days++ {
		if isWorkday(cal, curDay.Weekday()) && !holidays[curDay.Format("2006-01-02")] {
			wStart := time.Date(curDay.Year(), curDay.Month(), curDay.Day(), cal.StartMinute/60, cal.StartMinute%60, 0, 0, loc)
			wEnd := time.Date(curDay.Year(), curDay.Month(), curDay.Day(), cal.EndMinute/60, cal.EndMinute%60, 0, 0, loc)
			if start.After(wStart) {
				wStart = start
			}
			if wEnd.After(wStart) {
				avail, ok := durationSecondsSafe(wStart, wEnd)
				if !ok {
					return time.Time{}, false
				}
				if rem <= avail {
					return wStart.Add(time.Duration(rem) * time.Second).UTC(), true
				}
				rem -= avail
			}
		}
		curDay = curDay.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

// evaluateSLADeterministicV2 computes exact remaining time, due date, and canonical SLA state
// honoring immutable policy version, timezone, work calendar/DST/holidays, clamped pause intervals,
// closure freeze, and checked int64 overflow guards (CMD-08).
func evaluateSLADeterministicV2(pol SLAPolicyRecord, startedAt time.Time, closedAt *time.Time, pauses []SLAPauseInterval, now time.Time) *AuthorizedSLA {
	obs := now.UTC().Format(time.RFC3339Nano)
	if !pol.Applicable {
		return &AuthorizedSLA{
			State: "not-applicable", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	if startedAt.IsZero() || now.Before(startedAt) || pol.TargetSeconds <= 0 || pol.TargetSeconds > maxSLASeconds ||
		pol.AtRiskThresholdSeconds < 0 || pol.ApproachingSeconds < pol.AtRiskThresholdSeconds || pol.ApproachingSeconds > pol.TargetSeconds {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	loc, tzErr := time.LoadLocation(pol.Timezone)
	if pol.Timezone == "" || tzErr != nil || validateSLACalendar(pol.Calendar) != nil {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	effectiveNow := now.UTC()
	isClosed := false
	if closedAt != nil && !closedAt.IsZero() {
		isClosed = true
		if closedAt.UTC().Before(effectiveNow) {
			effectiveNow = closedAt.UTC()
		}
		if effectiveNow.Before(startedAt) {
			effectiveNow = startedAt.UTC()
		}
	}
	holidays := holidaySet(pol.Calendar)
	totalWork, ok := computeWorkingSeconds(pol.Calendar, loc, startedAt.UTC(), effectiveNow, holidays)
	if !ok {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	var pausedWork int64
	var activePause *SLAPauseInterval
	sortedPauses := append([]SLAPauseInterval(nil), pauses...)
	sort.Slice(sortedPauses, func(i, j int) bool {
		return sortedPauses[i].PausedAt.Before(sortedPauses[j].PausedAt)
	})
	var pauseHighWater time.Time
	for i := range sortedPauses {
		p := sortedPauses[i]
		pStart := p.PausedAt.UTC()
		var pEnd time.Time
		if p.ResumedAt == nil {
			if !isClosed {
				pCopy := p
				activePause = &pCopy
			}
			pEnd = effectiveNow
		} else {
			pEnd = p.ResumedAt.UTC()
		}
		if pStart.Before(startedAt.UTC()) {
			pStart = startedAt.UTC()
		}
		if !pauseHighWater.IsZero() && pStart.Before(pauseHighWater) {
			pStart = pauseHighWater
		}
		if pEnd.After(effectiveNow) {
			pEnd = effectiveNow
		}
		if pEnd.After(pStart) {
			pw, pOK := computeWorkingSeconds(pol.Calendar, loc, pStart, pEnd, holidays)
			if !pOK {
				return &AuthorizedSLA{
					State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
					CalendarSource: pol.CalendarSource, ObservedAt: obs,
				}
			}
			pausedWork, pOK = safeAddInt64(pausedWork, pw)
			if !pOK {
				return &AuthorizedSLA{
					State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
					CalendarSource: pol.CalendarSource, ObservedAt: obs,
				}
			}
			pauseHighWater = pEnd
		}
	}
	elapsedEffective := totalWork - pausedWork
	if elapsedEffective < 0 {
		elapsedEffective = 0
	}
	remaining := pol.TargetSeconds - elapsedEffective
	if remaining < -maxSLASeconds || remaining > maxSLASeconds {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	dueTarget, dOK := safeAddInt64(pol.TargetSeconds, pausedWork)
	if !dOK {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	effectiveDue, advOK := advanceWorkingSeconds(pol.Calendar, loc, startedAt.UTC(), dueTarget, holidays)
	if !advOK {
		return &AuthorizedSLA{
			State: "unknown", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	state := "healthy"
	if activePause != nil {
		state = "paused"
	} else if remaining <= 0 {
		state = "breached"
	} else if remaining <= pol.AtRiskThresholdSeconds {
		state = "at-risk"
	} else if remaining <= pol.ApproachingSeconds {
		state = "approaching"
	}
	out := &AuthorizedSLA{
		State:            state,
		PolicySource:     pol.PolicySource,
		PolicyVersion:    pol.Version,
		CalendarSource:   pol.CalendarSource,
		ObservedAt:       obs,
		DueAt:            effectiveDue.Format(time.RFC3339Nano),
		RemainingSeconds: &remaining,
	}
	if activePause != nil {
		out.PausedAt = activePause.PausedAt.UTC().Format(time.RFC3339Nano)
		out.PauseReason = activePause.Reason
	}
	return out
}

// -------------------------------------------------------------------------
// CMD-04 Outbox & CMD-10 Relation Validation Helpers
// -------------------------------------------------------------------------

func computeCanonicalDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func validCommandOutboxKind(k string) bool {
	switch k {
	case "investigate-case-handoff", "govern-action-request", "shared-export-handoff",
		"escalation-notification", "freshness-refresh", "source-factor-contest":
		return true
	default:
		return false
	}
}

func validCommandOutboxState(s string) bool {
	switch s {
	case "pending", "dispatched", "reconciled", "blocked-no-canonical-owner", "unavailable", "conflict":
		return true
	default:
		return false
	}
}

func validCommandRelationType(rt string) bool {
	switch rt {
	case "incident-alert", "incident-task", "incident-case", "incident-govern-result",
		"task-source-incident", "task-source-alert", "task-source-result",
		"task-source-sla", "task-source-improvement", "task-depends-on":
		return true
	default:
		return false
	}
}

func validCommandRelationOwner(owner string) bool {
	switch owner {
	case "Command", "Investigate", "Govern", "Settings":
		return true
	default:
		return false
	}
}

func cloneCommandRelation(r CommandRelationRecord) CommandRelationRecord {
	cp := r
	if r.InvalidatedAt != nil {
		t := *r.InvalidatedAt
		cp.InvalidatedAt = &t
	}
	return cp
}

func cloneAssignmentProposals(in []AssignmentProposal) []AssignmentProposal {
	if len(in) == 0 {
		return nil
	}
	out := make([]AssignmentProposal, len(in))
	for i, p := range in {
		if p.ExpiresAt != nil {
			t := *p.ExpiresAt
			p.ExpiresAt = &t
		}
		out[i] = p
	}
	return out
}

func cloneSourceContests(in []SourceFactorContest) []SourceFactorContest {
	if len(in) == 0 {
		return nil
	}
	out := make([]SourceFactorContest, len(in))
	for i, c := range in {
		if c.TransmittedAt != nil {
			t := *c.TransmittedAt
			c.TransmittedAt = &t
		}
		out[i] = c
	}
	return out
}

func cloneEscalationNotifications(in []EscalationNotification) []EscalationNotification {
	if len(in) == 0 {
		return nil
	}
	out := make([]EscalationNotification, len(in))
	for i, n := range in {
		if n.DeliveredAt != nil {
			t := *n.DeliveredAt
			n.DeliveredAt = &t
		}
		out[i] = n
	}
	return out
}

func cloneBulkResults(in []BulkItemResult) []BulkItemResult {
	if len(in) == 0 {
		return nil
	}
	out := make([]BulkItemResult, len(in))
	for i, r := range in {
		if r.ProcessedAt != nil {
			t := *r.ProcessedAt
			r.ProcessedAt = &t
		}
		out[i] = r
	}
	return out
}

func validBulkItemStatus(st string) bool {
	switch st {
	case "pending", "succeeded", "failed", "excluded", "interrupted":
		return true
	default:
		return false
	}
}

func addOrUpdateRelationLocked(store *FileCommandStore, rec CommandRelationRecord) {
	// Idempotent deduplication by (Tenant, Env, RelationType, FromKind, FromID, ToKind, ToID).
	for k, existing := range store.relations {
		if existing.TenantRef == rec.TenantRef && existing.EnvironmentRef == rec.EnvironmentRef &&
			existing.RelationType == rec.RelationType && existing.FromKind == rec.FromKind &&
			existing.FromID == rec.FromID && existing.ToKind == rec.ToKind && existing.ToID == rec.ToID {
			if existing.Status == "active" {
				return
			}
			rec.RelationID = existing.RelationID
			store.relations[k] = cloneCommandRelation(rec)
			return
		}
	}
	if rec.RelationID == "" {
		rec.RelationID = newCommandID("rel")
	}
	store.relations[cmdScopedKey{rec.TenantRef, rec.EnvironmentRef, rec.RelationID}] = cloneCommandRelation(rec)
}

func findOutboxByIdempotencyLocked(store *FileCommandStore, tenant, env, kind, idemKey string) (CommandOutboxRecord, cmdScopedKey, bool) {
	for k, ob := range store.outbox {
		if ob.TenantRef == tenant && ob.EnvironmentRef == env && ob.Kind == kind && ob.IdempotencyKey == idemKey {
			return ob, k, true
		}
	}
	return CommandOutboxRecord{}, cmdScopedKey{}, false
}
