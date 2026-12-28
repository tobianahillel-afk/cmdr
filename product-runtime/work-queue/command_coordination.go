package workqueue

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// -------------------------------------------------------------------------
// Cross-Domain Authoritative Ports (Investigate, Govern, Shared Export)
// -------------------------------------------------------------------------

type CommandCaseHandoffRequest struct {
	OutboxID       string
	IdempotencyKey string
	TenantRef      string
	EnvironmentRef string
	IncidentID     string
	ExistingCaseID string // Optional: link existing Case rather than opening new
	Title          string
	Objective      string
	Rationale      string
	ActorRef       string
	CorrelationID  string
}

type CommandCaseHandoffResult struct {
	CaseID          string `json:"case_id"`
	CaseOwner       string `json:"case_owner"` // Always "Investigate"
	CreatedNew      bool   `json:"created_new"`
	IncidentMutated bool   `json:"incident_mutated"`
	OutboxID        string `json:"outbox_id,omitempty"`
}

// InvestigateCaseHandoffPort is the authoritative Investigate boundary for opening or linking Cases.
// Cases ALWAYS remain Investigate-owned (CAP-CMD-106 / CAP-CMD-110).
type InvestigateCaseHandoffPort interface {
	OpenOrLinkCaseFromCommand(ctx context.Context, caller CommandCallerContext, req CommandCaseHandoffRequest) (CommandCaseHandoffResult, error)
}

type CommandActionRequestInput struct {
	OutboxID       string `json:"outbox_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	IncidentID     string `json:"incident_id"`
	EscalationID   string `json:"escalation_id,omitempty"`
	ProposedAction string `json:"proposed_action"`
	TargetScope    string `json:"target_scope"`
	Rationale      string `json:"rationale"`
	RequestedBy    string `json:"requested_by"`
	CorrelationID  string `json:"correlation_id,omitempty"`
}

type GovernActionRequestReceipt struct {
	ActionRequestID             string    `json:"action_request_id"`
	State                       string    `json:"state"`               // "pending-govern-decision", "blocked-no-canonical-owner", "unavailable"
	DecisionCreated             bool      `json:"decision_created"`    // Always false in Command
	ExecutionTriggered          bool      `json:"execution_triggered"` // Always false in Command
	AuthoritativeOwnerConfirmed bool      `json:"authoritative_owner_confirmed"`
	OutboxID                    string    `json:"outbox_id,omitempty"`
	IdempotencyKey              string    `json:"idempotency_key,omitempty"`
	ReceivedAt                  time.Time `json:"received_at"`
}

// GovernActionRequestPort is the minimal authoritative Govern boundary for Action Requests.
// Command NEVER creates a Decision, Response Run, or Result locally (CAP-CMD-106 / CAP-CMD-110).
type GovernActionRequestPort interface {
	SubmitActionRequest(ctx context.Context, caller CommandCallerContext, req CommandActionRequestInput) (GovernActionRequestReceipt, error)
}

type CommandExportRequest struct {
	OutboxID       string   `json:"outbox_id,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
	TenantRef      string   `json:"tenant_ref"`
	EnvironmentRef string   `json:"environment_ref"`
	Format         string   `json:"format"` // "json" or "csv"
	ItemRefs       []string `json:"item_refs"`
	Rationale      string   `json:"rationale"`
	RequestedBy    string   `json:"requested_by"`
	CorrelationID  string   `json:"correlation_id,omitempty"`
}

type CommandExportReceipt struct {
	ExportJobID                 string    `json:"export_job_id"`
	OwnerModule                 string    `json:"owner_module"` // "Shared"
	Status                      string    `json:"status,omitempty"`
	ExportEngineOwned           bool      `json:"export_engine_owned"`
	AuthoritativeOwnerConfirmed bool      `json:"authoritative_owner_confirmed"`
	OutboxID                    string    `json:"outbox_id,omitempty"`
	IdempotencyKey              string    `json:"idempotency_key,omitempty"`
	ItemCount                   int       `json:"item_count"`
	QueuedAt                    time.Time `json:"queued_at"`
}

// SharedExportPort delegates bulk export preparation to Shared Capabilities without embedding a local export engine.
type SharedExportPort interface {
	PrepareExportJob(ctx context.Context, caller CommandCallerContext, req CommandExportRequest) (CommandExportReceipt, error)
}

// -------------------------------------------------------------------------
// CAP-CMD-106: IncidentService (Alerts, Dedup, 11 States, Cases, Govern Boundary)
// -------------------------------------------------------------------------

type IncidentService struct {
	store          *FileCommandStore
	auth           CommandAccessAuthorizer
	ownerAuth      CommandOwnerServiceAuthorizer
	govResultOwner GovernResultOwner
	policy         CommandClass2PolicyPort
	caseHand       InvestigateCaseHandoffPort
	caseRead       InvestigateCaseReadPort
	governPort     GovernActionRequestPort
	now            func() time.Time
}

func NewIncidentService(store *FileCommandStore, policy CommandClass2PolicyPort, caseHand InvestigateCaseHandoffPort, governPort GovernActionRequestPort) (*IncidentService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &IncidentService{
		store: store, policy: policy, caseHand: caseHand, governPort: governPort,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *IncidentService) WithAuthorizer(auth CommandAccessAuthorizer) *IncidentService {
	s.auth = auth
	return s
}

func (s *IncidentService) WithOwnerServiceAuthorizer(oa CommandOwnerServiceAuthorizer) *IncidentService {
	s.ownerAuth = oa
	return s
}

func (s *IncidentService) WithGovernResultOwner(gro GovernResultOwner) *IncidentService {
	s.govResultOwner = gro
	return s
}

func (s *IncidentService) WithCaseReadPort(cp InvestigateCaseReadPort) *IncidentService {
	s.caseRead = cp
	return s
}

func (s *IncidentService) effectiveCaseReadPort() InvestigateCaseReadPort {
	if s == nil {
		return nil
	}
	return resolveCaseReadPort(s.caseRead, s.caseHand, s.auth)
}

type IngestAlertRequest struct {
	AlertID       string
	Kind          string // "alert" or "signal"
	DedupKey      string
	Severity      string
	Confidence    string
	Status        string
	Disposition   string
	SourceRef     string
	SourceVersion string
	ObservedAt    time.Time
}

func (s *IncidentService) IngestAlertOrSignal(ctx context.Context, caller CommandCallerContext, req IngestAlertRequest) (CommandAlertRecord, error) {
	id := req.AlertID
	if id == "" {
		id = newCommandID("alrt")
	}
	if !cmdValidStrictID(id) || (req.Kind != "alert" && req.Kind != "signal") ||
		!cmdValidStrictID(req.DedupKey) || !cmdValidBoundedID(req.Severity, 64) ||
		(req.Confidence != "" && !cmdValidBoundedID(req.Confidence, 96)) ||
		!cmdValidBoundedID(req.Status, 64) || !cmdValidOptionalText(req.Disposition, 256) ||
		!cmdValidStrictID(req.SourceRef) || !cmdValidBoundedID(req.SourceVersion, 80) || req.ObservedAt.IsZero() {
		return CommandAlertRecord{}, ErrCommandInvalidInput
	}
	perm := PermAlertManage
	if req.Kind == "signal" {
		perm = PermSignalManage
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, perm, "", id, "CAP-CMD-106", "alert.ingest"); err != nil {
		return CommandAlertRecord{}, err
	}
	if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainAlertProducer, "alert.ingest", id); err != nil {
		return CommandAlertRecord{}, err
	}
	now := s.now()
	rec := CommandAlertRecord{
		AlertID:        id,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		Kind:           req.Kind,
		DedupKey:       req.DedupKey,
		Severity:       req.Severity,
		Confidence:     req.Confidence,
		Status:         req.Status,
		Disposition:    strings.TrimSpace(req.Disposition),
		SourceRef:      req.SourceRef,
		SourceVersion:  req.SourceVersion,
		ObservedAt:     req.ObservedAt.UTC(),
		IngestedAt:     now,
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandAlertRecord{}, err
	}
	defer unlock()
	if _, exists := s.store.alerts[k]; exists {
		return CommandAlertRecord{}, ErrCommandConflict
	}
	s.store.alerts[k] = rec
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.alerts, k)
		return CommandAlertRecord{}, err
	}
	return rec, nil
}

type CreateIncidentRequest struct {
	IncidentID      string
	DedupKey        string
	Title           string
	BusinessImpact  string
	NextAction      string
	NextActionDueAt string
	Priority        string
	Urgency         string
	Impact          string
	AlertIDs        []string
	SourceRef       string
	SourceVersion   string
	SourceFreshness *SourceFreshness
	Rationale       string
}

type CreateIncidentResult struct {
	Incident     CommandIncidentRecord `json:"incident"`
	Deduplicated bool                  `json:"deduplicated"`
}

// CreateOrDeduplicateIncident creates a new Incident or deduplicates against an active Incident
// with the same DedupKey in the same tenant/environment while preserving all Alert provenance.
func (s *IncidentService) CreateOrDeduplicateIncident(ctx context.Context, caller CommandCallerContext, req CreateIncidentRequest) (CreateIncidentResult, error) {
	mode, err := cmdValidateCaller(caller)
	if err != nil {
		return CreateIncidentResult{}, err
	}
	id := req.IncidentID
	if id == "" {
		id = newCommandID("inc")
	}
	if !cmdValidFreeText(req.Title, 256) || !cmdValidOptionalText(req.BusinessImpact, 512) ||
		!cmdValidOptionalText(req.NextAction, 256) || !cmdValidOptionalText(req.Rationale, 500) ||
		!cmdValidStrictID(id) ||
		(req.DedupKey != "" && !cmdValidStrictID(req.DedupKey)) ||
		(req.Priority != "" && !cmdValidBoundedID(req.Priority, 64)) ||
		(req.Urgency != "" && !cmdValidBoundedID(req.Urgency, 96)) ||
		(req.Impact != "" && !cmdValidBoundedID(req.Impact, 96)) ||
		!cmdValidStrictID(req.SourceRef) || !cmdValidBoundedID(req.SourceVersion, 80) {
		return CreateIncidentResult{}, ErrCommandInvalidInput
	}
	if req.NextActionDueAt != "" && (req.NextAction == "" || !cmdValidRFC3339(req.NextActionDueAt)) {
		return CreateIncidentResult{}, ErrCommandInvalidInput
	}
	for _, aid := range req.AlertIDs {
		if !cmdValidStrictID(aid) {
			return CreateIncidentResult{}, ErrCommandInvalidInput
		}
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, "", id, "CAP-CMD-106", "incident.create"); err != nil {
		return CreateIncidentResult{}, err
	}
	now := s.now()
	var publishedFresh *SourceFreshness
	if req.SourceFreshness != nil {
		// CMD-06: Caller-supplied SourceFreshness on creation requires authenticated freshness-owner authority!
		if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainFreshnessPublisher, "incident.publish-freshness", id); err != nil {
			return CreateIncidentResult{}, err
		}
		if err := validateOwnerPublishedFreshness(req.SourceFreshness, now); err != nil {
			return CreateIncidentResult{}, err
		}
		publishedFresh = cloneSourceFreshness(req.SourceFreshness)
		publishedFresh.PublishedBy = caller.ActorRef
	}
	canAlert, aErr := liveHasPerm(ctx, s.auth, caller, PermAlertRead)
	canSignal, sErr := liveHasPerm(ctx, s.auth, caller, PermSignalRead)
	if aErr != nil || sErr != nil {
		return CreateIncidentResult{}, ErrCommandUnauthorized
	}
	if len(req.AlertIDs) > 0 && !canAlert && !canSignal {
		return CreateIncidentResult{}, ErrCommandUnauthorized
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CreateIncidentResult{}, err
	}
	now = s.now()
	ts := now.UTC().Format(time.RFC3339Nano)

	// Verify every referenced Alert/Signal exists in the same tenant/environment and caller holds LIVE read permission.
	var srcSev, srcConf *Dimension
	alertIDs := make([]string, 0, len(req.AlertIDs))
	alertVersions := make(map[string]string, len(req.AlertIDs))
	seenAl := make(map[string]bool, len(req.AlertIDs))
	for _, aid := range req.AlertIDs {
		al, ok := s.store.alerts[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, aid}]
		if !ok {
			unlock()
			return CreateIncidentResult{}, ErrCommandNotFound
		}
		allowedAl, alErr := canReadSingleAlertLive(ctx, s.auth, caller, al, canAlert, canSignal)
		if alErr != nil || !allowedAl {
			// P1-4: Return uniform ErrCommandNotFound to close Signal/revoked-Alert existence oracle.
			unlock()
			return CreateIncidentResult{}, ErrCommandNotFound
		}
		if !seenAl[aid] {
			seenAl[aid] = true
			alertIDs = append(alertIDs, aid)
			alertVersions[aid] = al.SourceVersion
		}
		if srcSev == nil && al.Severity != "" {
			srcSev = &Dimension{Value: al.Severity, Source: al.SourceRef, ObservedAt: al.ObservedAt.UTC().Format(time.RFC3339Nano)}
		}
		if srcConf == nil && al.Confidence != "" {
			srcConf = &Dimension{Value: al.Confidence, Source: al.SourceRef, ObservedAt: al.ObservedAt.UTC().Format(time.RFC3339Nano)}
		}
	}
	sort.Strings(alertIDs)

	// Deterministic deduplication on non-empty DedupKey among active (non-closed) Incidents ordered by (CreatedAt, IncidentID).
	if req.DedupKey != "" {
		var matches []CommandIncidentRecord
		for _, existing := range s.store.incidents {
			if existing.TenantRef == caller.TenantRef && existing.EnvironmentRef == caller.EnvironmentRef &&
				existing.DedupKey == req.DedupKey && existing.State != IncidentClosed {
				matches = append(matches, existing)
			}
		}
		if len(matches) > 0 {
			sort.Slice(matches, func(i, j int) bool {
				if !matches[i].CreatedAt.Equal(matches[j].CreatedAt) {
					return matches[i].CreatedAt.Before(matches[j].CreatedAt)
				}
				return matches[i].IncidentID < matches[j].IncidentID
			})
			existing := matches[0]
			// CMD-02: Verify LIVE object read authority on the matched active Incident before disclosing/attaching!
			canReadMatch, rmErr := canReadTargetLive(ctx, s.auth, caller, Incident, existing.IncidentID)
			if rmErr != nil || !canReadMatch {
				unlock()
				return CreateIncidentResult{}, ErrCommandUnauthorized
			}
			// P2-3: Enforce strict freshness before mutating an existing Incident via dedup!
			if _, fErr := checkFreshnessForMutation(existing.SourceFreshness, now); fErr != nil {
				unlock()
				return CreateIncidentResult{}, fErr
			}
			dk := cmdScopedKey{existing.TenantRef, existing.EnvironmentRef, existing.IncidentID}
			prevRels := snapshotRelationsLocked(s.store)
			upd := cloneIncidentRecord(existing)
			existingSet := make(map[string]bool, len(upd.AlertIDs))
			for _, a := range upd.AlertIDs {
				existingSet[a] = true
			}
			for _, a := range alertIDs {
				if !existingSet[a] {
					upd.AlertIDs = append(upd.AlertIDs, a)
					existingSet[a] = true
				}
			}
			sort.Strings(upd.AlertIDs)
			upd.Revision++
			upd.UpdatedAt = now
			upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
				AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
				Action: "incident.deduplicate-attach-alerts", Capability: "CAP-CMD-106",
				TargetKind: "incident", TargetID: upd.IncidentID,
				Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
			})
			s.store.incidents[dk] = cloneIncidentRecord(upd)
			for _, aid := range alertIDs {
				addOrUpdateRelationLocked(s.store, CommandRelationRecord{
					TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
					RelationType: "incident-alert", FromKind: string(Incident), FromID: upd.IncidentID,
					FromVersion: fmt.Sprintf("%d", upd.Revision), ToKind: "alert", ToID: aid,
					ToOwner: "Command", ToVersion: alertVersions[aid], Status: "active",
					CreatedBy: caller.ActorRef, CreatedAt: now,
				})
			}
			if err := s.store.persistLocked(); err != nil {
				s.store.incidents[dk] = existing
				restoreRelationsLocked(s.store, prevRels)
				unlock()
				return CreateIncidentResult{}, err
			}
			unlock()
			masked, mErr := maskIncidentRecordLiveWithCasePort(ctx, s.auth, s.store, s.effectiveCaseReadPort(), caller, upd)
			if mErr != nil {
				return CreateIncidentResult{}, mErr
			}
			return CreateIncidentResult{Incident: masked, Deduplicated: true}, nil
		}
	}

	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	if _, exists := s.store.incidents[k]; exists {
		unlock()
		return CreateIncidentResult{}, ErrCommandConflict
	}
	factors := AuthorizedFactors{Severity: srcSev, Confidence: srcConf}
	if req.Priority != "" {
		factors.Priority = &Dimension{Value: req.Priority, Source: "command:" + caller.ActorRef, ObservedAt: ts}
	}
	if req.Urgency != "" {
		factors.Urgency = &Dimension{Value: req.Urgency, Source: "command:" + caller.ActorRef, ObservedAt: ts}
	}
	if req.Impact != "" {
		factors.Impact = &Dimension{Value: req.Impact, Source: "command:" + caller.ActorRef, ObservedAt: ts}
	}
	rec := CommandIncidentRecord{
		IncidentID:      id,
		TenantRef:       caller.TenantRef,
		EnvironmentRef:  caller.EnvironmentRef,
		DeploymentMode:  mode,
		DedupKey:        req.DedupKey,
		Title:           strings.TrimSpace(req.Title),
		BusinessImpact:  strings.TrimSpace(req.BusinessImpact),
		NextAction:      strings.TrimSpace(req.NextAction),
		NextActionDueAt: req.NextActionDueAt,
		State:           IncidentNew,
		AssignmentState: "unassigned",
		Factors:         factors,
		SourceFreshness: publishedFresh,
		AlertIDs:        alertIDs,
		SourceRef:       req.SourceRef,
		SourceVersion:   req.SourceVersion,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "incident.create", Capability: "CAP-CMD-106", TargetKind: "incident", TargetID: id,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	prevRels := snapshotRelationsLocked(s.store)
	s.store.incidents[k] = cloneIncidentRecord(rec)
	for _, aid := range alertIDs {
		addOrUpdateRelationLocked(s.store, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "incident-alert", FromKind: string(Incident), FromID: id,
			FromVersion: "1", ToKind: "alert", ToID: aid,
			ToOwner: "Command", ToVersion: alertVersions[aid], Status: "active",
			CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	}
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.incidents, k)
		restoreRelationsLocked(s.store, prevRels)
		unlock()
		return CreateIncidentResult{}, err
	}
	unlock()
	masked, mErr := maskIncidentRecordLiveWithCasePort(ctx, s.auth, s.store, s.effectiveCaseReadPort(), caller, rec)
	if mErr != nil {
		return CreateIncidentResult{}, mErr
	}
	return CreateIncidentResult{Incident: masked, Deduplicated: false}, nil
}

type TransitionIncidentRequest struct {
	IncidentID       string
	ExpectedRevision uint64
	TargetState      IncidentState
	DuplicateOfID    string
	NextAction       string
	NextActionDueAt  string
	Rationale        string
}

func (s *IncidentService) TransitionIncident(ctx context.Context, caller CommandCallerContext, req TransitionIncidentRequest) (CommandIncidentRecord, error) {
	if !cmdValidStrictID(req.IncidentID) || req.ExpectedRevision == 0 || !req.TargetState.IsValid() || !cmdValidFreeText(req.Rationale, 500) ||
		!cmdValidOptionalText(req.NextAction, 256) ||
		(req.DuplicateOfID != "" && (!cmdValidStrictID(req.DuplicateOfID) || req.TargetState != IncidentClosed)) {
		return CommandIncidentRecord{}, ErrCommandInvalidInput
	}
	if req.NextActionDueAt != "" && (req.NextAction == "" || !cmdValidRFC3339(req.NextActionDueAt)) {
		return CommandIncidentRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, Incident, req.IncidentID, "CAP-CMD-106", "incident.transition:"+string(req.TargetState)); err != nil {
		return CommandIncidentRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.IncidentID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	now := s.now()
	orig, ok := s.store.incidents[k]
	if !ok {
		unlock()
		return CommandIncidentRecord{}, ErrCommandNotFound
	}
	if orig.Revision != req.ExpectedRevision {
		unlock()
		return CommandIncidentRecord{}, ErrCommandConflict
	}
	if orig.State == IncidentClosed && req.TargetState != IncidentReopened {
		unlock()
		return CommandIncidentRecord{}, fmt.Errorf("%w: closed Incident must transition to reopened first", ErrCommandInvariant)
	}
	if req.TargetState == IncidentReopened && orig.State != IncidentClosed && orig.State != IncidentResolved {
		unlock()
		return CommandIncidentRecord{}, fmt.Errorf("%w: only closed/resolved Incident can reopen", ErrCommandInvariant)
	}
	if req.TargetState != IncidentReopened {
		if _, fErr := checkFreshnessForMutation(orig.SourceFreshness, now); fErr != nil {
			unlock()
			return CommandIncidentRecord{}, fErr
		}
	}
	if req.DuplicateOfID != "" {
		if req.DuplicateOfID == req.IncidentID {
			unlock()
			return CommandIncidentRecord{}, ErrCommandInvalidInput
		}
		// P1-2: Enforce LIVE PermIncidentRead + object read authorization on DuplicateOfID BEFORE touching store (uniform ErrCommandNotFound anti-oracle)!
		okIncRead, rErr := liveHasPerm(ctx, s.auth, caller, PermIncidentRead)
		if rErr != nil || !okIncRead {
			unlock()
			return CommandIncidentRecord{}, ErrCommandUnauthorized
		}
		canDup, dErr := canReadTargetLive(ctx, s.auth, caller, Incident, req.DuplicateOfID)
		if dErr != nil || !canDup {
			unlock()
			return CommandIncidentRecord{}, ErrCommandNotFound
		}
		dupTarget, dupOK := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.DuplicateOfID}]
		if !dupOK {
			unlock()
			return CommandIncidentRecord{}, ErrCommandNotFound
		}
		if dupTarget.DuplicateOfID != "" {
			unlock()
			return CommandIncidentRecord{}, fmt.Errorf("%w: cannot mark duplicate of an already-duplicate incident", ErrCommandInvariant)
		}
	}
	upd := cloneIncidentRecord(orig)
	upd.PriorState = orig.State
	upd.State = req.TargetState
	if req.TargetState == IncidentResolved {
		t := now
		upd.ResolvedAt = &t
	} else if req.TargetState == IncidentClosed {
		t := now
		upd.ClosedAt = &t
		if upd.ResolvedAt == nil {
			tr := now
			upd.ResolvedAt = &tr
		}
		upd.CloseReason = strings.TrimSpace(req.Rationale)
		if req.DuplicateOfID != "" {
			upd.DuplicateOfID = req.DuplicateOfID
		}
	} else if req.TargetState == IncidentReopened {
		upd.ReopenReason = strings.TrimSpace(req.Rationale)
		upd.DuplicateOfID = ""
		upd.ResolvedAt = nil
		upd.ClosedAt = nil
	}
	if req.NextAction != "" {
		upd.NextAction = strings.TrimSpace(req.NextAction)
		upd.NextActionDueAt = req.NextActionDueAt
	}
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "incident.transition:" + string(req.TargetState), Capability: "CAP-CMD-106",
		TargetKind: "incident", TargetID: req.IncidentID,
		Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.incidents[k] = cloneIncidentRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.incidents[k] = orig
		unlock()
		return CommandIncidentRecord{}, err
	}
	unlock()
	return maskIncidentRecordLiveWithCasePort(ctx, s.auth, s.store, s.effectiveCaseReadPort(), caller, upd)
}

// UpdateSourceFreshness publishes authoritative CAP-CMD-109 freshness metadata on an Incident or Task.
// Strictly restricted to authenticated freshness-owner services (CMD-01, CMD-06) with mandatory
// optimistic revision control expectedRev > 0 via mutateTargetWithOptions (A07 P2-4).
func (s *IncidentService) UpdateSourceFreshness(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, fresh SourceFreshness, rationale string) error {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(targetID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	now := s.now()
	if err := validateOwnerPublishedFreshness(&fresh, now); err != nil {
		return err
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-109", "freshness.update"); err != nil {
		return err
	}
	if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainFreshnessPublisher, "freshness.update", targetID); err != nil {
		return err
	}
	fresh.PublishedBy = caller.ActorRef
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	return asgn.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, false, "freshness.update", "CAP-CMD-109", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			inc.SourceFreshness = cloneSourceFreshness(&fresh)
			return nil
		},
		func(tsk *CommandTaskRecord, _ time.Time) error {
			tsk.SourceFreshness = cloneSourceFreshness(&fresh)
			return nil
		},
	)
}

// revalidateCaseHandoffAccess re-verifies LIVE Investigate Case access through the authoritative
// Investigate owner before returning any cached ("reconciled" or "dispatched") Case handoff,
// ensuring idempotency NEVER bypasses Case revocation or permission revocation (incident-coordination §16).
func revalidateCaseHandoffAccess(ctx context.Context, auth CommandAccessAuthorizer, caseHand InvestigateCaseHandoffPort, caller CommandCallerContext, caseID string) error {
	if caseHand == nil || !cmdValidStrictID(caseID) {
		return ErrCommandNotFound
	}
	okRead, rErr := liveHasPerm(ctx, auth, caller, PermInvestigateCaseRead)
	if rErr != nil || !okRead {
		return ErrCommandUnauthorized
	}
	summaryOwner, ok := caseHand.(InvestigateCaseReadPort)
	if !ok {
		return ErrCommandExternalUnavailable
	}
	sum, err := summaryOwner.ReadAuthorizedCaseSummary(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, caseID)
	if err != nil {
		return err
	}
	if sum == nil {
		return ErrCommandNotFound
	}
	return nil
}

// OpenOrLinkInvestigateCase hands off an Incident to Investigate using a 3-phase durable outbox
// with stable pre-send identity, idempotency, and crash reconciliation (CMD-04, CMD-10).
func (s *IncidentService) OpenOrLinkInvestigateCase(ctx context.Context, caller CommandCallerContext, incidentID, existingCaseID, title, objective, rationale string) (CommandCaseHandoffResult, error) {
	if !cmdValidStrictID(incidentID) || !cmdValidFreeText(rationale, 500) ||
		(existingCaseID != "" && !cmdValidStrictID(existingCaseID)) ||
		(existingCaseID == "" && (!cmdValidFreeText(title, 200) || !cmdValidFreeText(objective, 1000))) {
		return CommandCaseHandoffResult{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, Incident, incidentID, "CAP-CMD-106", "incident.handoff-investigate-case"); err != nil {
		return CommandCaseHandoffResult{}, err
	}
	reqPerm := PermInvestigateCaseCreate
	if existingCaseID != "" {
		reqPerm = PermInvestigateCaseRead
	}
	okCasePerm, cpErr := liveHasPerm(ctx, s.auth, caller, reqPerm)
	if cpErr != nil || !okCasePerm {
		return CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	if s.caseHand == nil {
		return CommandCaseHandoffResult{}, ErrCommandExternalUnavailable
	}
	trimTitle := strings.TrimSpace(title)
	trimObj := strings.TrimSpace(objective)
	trimRat := strings.TrimSpace(rationale)
	payloadDigest := computeCanonicalDigest("investigate-case-handoff", caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, incidentID, existingCaseID, trimTitle, trimObj)
	idemKey := "inc-case-" + incidentID + "-" + computeCanonicalDigest(caller.ActorRef, incidentID, existingCaseID, trimTitle, trimObj, caller.CorrelationID)[:16]
	releaseFlight, acquired := s.store.acquireOutboxFlight(caller.TenantRef, caller.EnvironmentRef, "investigate-case-handoff:"+idemKey)
	if !acquired {
		return CommandCaseHandoffResult{}, ErrCommandConflict
	}
	defer releaseFlight()

	// Phase 1 (under lock): validate state/freshness and durably reserve/reuse outbox entry BEFORE external call!
	incKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, incidentID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandCaseHandoffResult{}, err
	}
	now := s.now()
	incSnap, ok := s.store.incidents[incKey]
	if !ok {
		unlock()
		return CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		unlock()
		return CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, now); fErr != nil {
		unlock()
		return CommandCaseHandoffResult{}, fErr
	}
	ob, obKey, foundOB := findOutboxByIdempotencyLocked(s.store, caller.TenantRef, caller.EnvironmentRef, "investigate-case-handoff", idemKey)
	var preDispatchedCaseID string
	var cachedReconciledCaseID string
	if foundOB {
		if ob.ActorRef != caller.ActorRef || ob.PayloadDigest != payloadDigest {
			unlock()
			return CommandCaseHandoffResult{}, ErrCommandConflict
		}
		if ob.State == "reconciled" && ob.ExternalRef != "" {
			cachedReconciledCaseID = ob.ExternalRef
		} else if ob.State == "dispatched" && ob.ExternalRef != "" {
			preDispatchedCaseID = ob.ExternalRef
		}
	} else {
		ob = CommandOutboxRecord{
			OutboxID: newCommandID("outbox"), IdempotencyKey: idemKey, Kind: "investigate-case-handoff",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: string(Incident), TargetID: incidentID, TargetRevision: incSnap.Revision,
			ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
			PayloadDigest: payloadDigest, State: "pending", CreatedAt: now, UpdatedAt: now,
		}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, ob.OutboxID}
		s.store.outbox[obKey] = ob
		if err := s.store.persistLocked(); err != nil {
			delete(s.store.outbox, obKey)
			unlock()
			return CommandCaseHandoffResult{}, err
		}
	}
	unlock()

	if cachedReconciledCaseID != "" {
		if err := revalidateCaseHandoffAccess(ctx, s.auth, s.caseHand, caller, cachedReconciledCaseID); err != nil {
			return CommandCaseHandoffResult{}, err
		}
		return CommandCaseHandoffResult{CaseID: cachedReconciledCaseID, CaseOwner: "Investigate", CreatedNew: false, IncidentMutated: false, OutboxID: ob.OutboxID}, nil
	}

	// Phase 2 (outside lock): call Investigate handoff port ONLY if not already dispatched!
	var res CommandCaseHandoffResult
	if preDispatchedCaseID != "" {
		if err := revalidateCaseHandoffAccess(ctx, s.auth, s.caseHand, caller, preDispatchedCaseID); err != nil {
			return CommandCaseHandoffResult{}, err
		}
		res = CommandCaseHandoffResult{CaseID: preDispatchedCaseID, CaseOwner: "Investigate", CreatedNew: false, OutboxID: ob.OutboxID}
	} else {
		var err error
		res, err = s.caseHand.OpenOrLinkCaseFromCommand(ctx, caller, CommandCaseHandoffRequest{
			OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			IncidentID: incidentID, ExistingCaseID: existingCaseID,
			Title: trimTitle, Objective: trimObj,
			Rationale: trimRat, ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
		})
		if err != nil || !cmdValidStrictID(res.CaseID) {
			unlockErr, lErr := s.store.lockAndReload(ctx)
			if lErr == nil {
				cur := s.store.outbox[obKey]
				cur.Attempts++
				cur.UpdatedAt = s.now()
				if err != nil {
					cur.LastError = err.Error()
				} else {
					cur.LastError = "invalid external case id"
				}
				s.store.outbox[obKey] = cur
				_ = s.store.persistLocked()
				unlockErr()
			}
			if err != nil {
				return CommandCaseHandoffResult{}, err
			}
			return CommandCaseHandoffResult{}, ErrCommandInvariant
		}
		res.CaseOwner = "Investigate"
		res.OutboxID = ob.OutboxID
		// Phase 2.5 (durable dispatched checkpoint): record ExternalRef BEFORE Phase-3 domain commit so crash/failure is reconcilable!
		unlock25, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return CommandCaseHandoffResult{}, lErr
		}
		prevOB25 := s.store.outbox[obKey]
		dispOB := prevOB25
		dispOB.Attempts++
		dispOB.State = "dispatched"
		dispOB.ExternalRef = res.CaseID
		dispOB.UpdatedAt = s.now()
		s.store.outbox[obKey] = dispOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB25
			unlock25()
			return CommandCaseHandoffResult{}, pErr
		}
		ob = dispOB
		unlock25()
	}

	// Phase 3 (under lock): atomically link Case, persist Relation, and mark Outbox reconciled!
	unlock3, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandCaseHandoffResult{}, err
	}
	defer unlock3()
	now3 := s.now()
	curInc, ok := s.store.incidents[incKey]
	prevOB3 := s.store.outbox[obKey]
	curOB := prevOB3
	curOB.ExternalRef = res.CaseID
	curOB.UpdatedAt = now3
	if !ok || curInc.State == IncidentClosed {
		curOB.State = "dispatched"
		curOB.LastError = "reconcile-conflict: incident closed or missing after external handoff"
		s.store.outbox[obKey] = curOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB3
			return CommandCaseHandoffResult{}, pErr
		}
		return CommandCaseHandoffResult{}, ErrCommandConflict
	}
	prevRels := snapshotRelationsLocked(s.store)
	updInc := cloneIncidentRecord(curInc)
	if !cmdHasScope(updInc.LinkedCaseIDs, res.CaseID) {
		updInc.LinkedCaseIDs = append(updInc.LinkedCaseIDs, res.CaseID)
		sort.Strings(updInc.LinkedCaseIDs)
	}
	updInc.Revision++
	updInc.UpdatedAt = now3
	updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now3, ActorRef: caller.ActorRef,
		Action: "incident.link-case", Capability: "CAP-CMD-106", TargetKind: "incident", TargetID: incidentID,
		Rationale: trimRat, CorrelationID: caller.CorrelationID,
	})
	curOB.State = "reconciled"
	curOB.LastError = ""
	s.store.incidents[incKey] = updInc
	s.store.outbox[obKey] = curOB
	addOrUpdateRelationLocked(s.store, CommandRelationRecord{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		RelationType: "incident-case", FromKind: string(Incident), FromID: incidentID,
		FromVersion: fmt.Sprintf("%d", updInc.Revision), ToKind: "case", ToID: res.CaseID,
		ToOwner: "Investigate", Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now3,
	})
	if err := s.store.persistLocked(); err != nil {
		s.store.incidents[incKey] = curInc
		s.store.outbox[obKey] = prevOB3
		restoreRelationsLocked(s.store, prevRels)
		return CommandCaseHandoffResult{}, err
	}
	return res, nil
}

// LinkGovernResultRef attaches a verified read-only Govern Result reference to an Incident
// after resolving existence, live PermGovernResultRead, tenant/env, SourceVersion, and mandatory
// optimistic revision expectedRev > 0 (CMD-10 / A07).
func (s *IncidentService) LinkGovernResultRef(ctx context.Context, caller CommandCallerContext, incidentID string, expectedRev uint64, resultID, rationale string) error {
	if !cmdValidStrictID(incidentID) || expectedRev == 0 || !cmdValidStrictID(resultID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, Incident, incidentID, "CAP-CMD-106", "incident.link-govern-result"); err != nil {
		return err
	}
	okGovRead, gErr := liveHasPerm(ctx, s.auth, caller, PermGovernResultRead)
	if gErr != nil || !okGovRead {
		return ErrCommandUnauthorized
	}
	if s.govResultOwner == nil {
		return ErrCommandExternalUnavailable
	}
	res, err := s.govResultOwner.ReadAuthorizedGovernResult(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, resultID)
	if err != nil {
		return ErrCommandExternalUnavailable
	}
	if res == nil || res.ID != resultID || res.Tenant != caller.TenantRef || res.Environment != caller.EnvironmentRef || strings.TrimSpace(res.SourceVersion) == "" {
		return ErrCommandNotFound
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	return asgn.mutateTargetWithOptions(ctx, caller, Incident, incidentID, expectedRev, true, "incident.link-govern-result", "CAP-CMD-106", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if !cmdHasScope(inc.LinkedResultIDs, resultID) {
				inc.LinkedResultIDs = append(inc.LinkedResultIDs, resultID)
				sort.Strings(inc.LinkedResultIDs)
			}
			addOrUpdateRelationLocked(s.store, CommandRelationRecord{
				TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
				RelationType: "incident-govern-result", FromKind: string(Incident), FromID: incidentID,
				FromVersion: fmt.Sprintf("%d", inc.Revision+1), ToKind: "govern-result", ToID: resultID,
				ToOwner: "Govern", ToVersion: res.SourceVersion, Status: "active",
				CreatedBy: caller.ActorRef, CreatedAt: now,
			})
			return nil
		}, nil)
}

// SubmitActionRequest delegates an Incident Action Request to Govern's authoritative boundary
// via durable 3-phase outbox, NEVER fabricating authoritative Govern receipts (CMD-03, CMD-04, CMD-06).
func (s *IncidentService) SubmitActionRequest(ctx context.Context, caller CommandCallerContext, incidentID, proposedAction, targetScope, rationale string) (GovernActionRequestReceipt, error) {
	if !cmdValidStrictID(incidentID) || !cmdValidStrictID(proposedAction) || !cmdValidFreeText(targetScope, 256) || !cmdValidFreeText(rationale, 500) {
		return GovernActionRequestReceipt{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermGovernActionRequestCreate, Incident, incidentID, "CAP-CMD-106", "incident.submit-action-request"); err != nil {
		return GovernActionRequestReceipt{}, err
	}
	trimScope := strings.TrimSpace(targetScope)
	trimRat := strings.TrimSpace(rationale)
	payloadDigest := computeCanonicalDigest("govern-action-request", caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, incidentID, proposedAction, trimScope)
	idemKey := "inc-gov-" + incidentID + "-" + computeCanonicalDigest(caller.ActorRef, incidentID, proposedAction, trimScope, caller.CorrelationID)[:16]
	releaseFlight, acquired := s.store.acquireOutboxFlight(caller.TenantRef, caller.EnvironmentRef, "govern-action-request:"+idemKey)
	if !acquired {
		return GovernActionRequestReceipt{}, ErrCommandConflict
	}
	defer releaseFlight()

	// Phase 1: persist durable outbox intent BEFORE any external Govern call!
	incKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, incidentID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return GovernActionRequestReceipt{}, err
	}
	now := s.now()
	incSnap, ok := s.store.incidents[incKey]
	if !ok {
		unlock()
		return GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		unlock()
		return GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, now); fErr != nil {
		unlock()
		return GovernActionRequestReceipt{}, fErr
	}
	ob, obKey, foundOB := findOutboxByIdempotencyLocked(s.store, caller.TenantRef, caller.EnvironmentRef, "govern-action-request", idemKey)
	if foundOB {
		if ob.ActorRef != caller.ActorRef || ob.PayloadDigest != payloadDigest {
			unlock()
			return GovernActionRequestReceipt{}, ErrCommandConflict
		}
		if ob.State == "reconciled" && ob.ExternalRef != "" {
			unlock()
			return GovernActionRequestReceipt{
				ActionRequestID: ob.ExternalRef, State: "pending-govern-decision",
				DecisionCreated: false, ExecutionTriggered: false,
				AuthoritativeOwnerConfirmed: true, OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
				ReceivedAt: ob.UpdatedAt,
			}, nil
		}
	} else {
		initState := "pending"
		if s.governPort == nil {
			initState = "blocked-no-canonical-owner"
		}
		ob = CommandOutboxRecord{
			OutboxID: newCommandID("outbox"), IdempotencyKey: idemKey, Kind: "govern-action-request",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: string(Incident), TargetID: incidentID, TargetRevision: incSnap.Revision,
			ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
			PayloadDigest: payloadDigest, State: initState, CreatedAt: now, UpdatedAt: now,
		}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, ob.OutboxID}
		s.store.outbox[obKey] = ob
		if err := s.store.persistLocked(); err != nil {
			delete(s.store.outbox, obKey)
			unlock()
			return GovernActionRequestReceipt{}, err
		}
	}
	unlock()

	if s.governPort == nil {
		return GovernActionRequestReceipt{
			State: "blocked-no-canonical-owner", DecisionCreated: false, ExecutionTriggered: false,
			AuthoritativeOwnerConfirmed: false, OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
		}, ErrCommandExternalUnavailable
	}

	// Phase 2: call authoritative Govern port with stable (OutboxID, IdempotencyKey).
	receipt, err := s.governPort.SubmitActionRequest(ctx, caller, CommandActionRequestInput{
		OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, IncidentID: incidentID,
		ProposedAction: proposedAction, TargetScope: trimScope,
		Rationale: trimRat, RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
	receipt.OutboxID = ob.OutboxID
	receipt.IdempotencyKey = ob.IdempotencyKey
	if receipt.DecisionCreated || receipt.ExecutionTriggered {
		return GovernActionRequestReceipt{}, ErrCommandGovernBoundary
	}

	// Phase 3: reconcile durable outbox record.
	unlock3, lErr := s.store.lockAndReload(ctx)
	if lErr != nil {
		return GovernActionRequestReceipt{}, lErr
	}
	defer unlock3()
	curOB := s.store.outbox[obKey]
	curOB.Attempts++
	curOB.UpdatedAt = s.now()
	if err != nil {
		if receipt.State == "blocked-no-canonical-owner" {
			curOB.State = "blocked-no-canonical-owner"
		} else {
			curOB.State = "unavailable"
		}
		curOB.LastError = err.Error()
		s.store.outbox[obKey] = curOB
		_ = s.store.persistLocked()
		return receipt, err
	}
	if !receipt.AuthoritativeOwnerConfirmed || !cmdValidStrictID(receipt.ActionRequestID) {
		curOB.State = "blocked-no-canonical-owner"
		curOB.LastError = "govern receipt lacks authoritative owner confirmation"
		s.store.outbox[obKey] = curOB
		_ = s.store.persistLocked()
		return receipt, ErrCommandExternalUnavailable
	}
	curOB.State = "reconciled"
	curOB.ExternalRef = receipt.ActionRequestID
	curOB.LastError = ""
	s.store.outbox[obKey] = curOB
	if pErr := s.store.persistLocked(); pErr != nil {
		s.store.outbox[obKey] = ob
		return GovernActionRequestReceipt{}, pErr
	}
	return receipt, nil
}

// ReconcileOutboxEntry completes durable local state for an interrupted "dispatched" outbox entry
// after a crash or transient Phase-3 persistence failure, enforcing LIVE target ACL, external domain
// permissions, audit logging, and full atomic rollback (CMD-01, CMD-02, CMD-04, P1-1).
func (s *IncidentService) ReconcileOutboxEntry(ctx context.Context, caller CommandCallerContext, outboxID string) (CommandOutboxRecord, error) {
	if !cmdValidStrictID(outboxID) {
		return CommandOutboxRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, "", outboxID, "CAP-CMD-106", "outbox.reconcile"); err != nil {
		return CommandOutboxRecord{}, err
	}
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandOutboxRecord{}, err
	}
	ob, ok := s.store.outbox[obKey]
	if !ok {
		unlock()
		return CommandOutboxRecord{}, ErrCommandNotFound
	}
	// P1-1: Verify LIVE target-object read authority BEFORE disclosing ob or ExternalRef (uniform 404 anti-oracle)!
	if ob.TargetKind == string(Incident) || ob.TargetKind == string(Task) {
		canTarget, tErr := canReadTargetLive(ctx, s.auth, caller, Kind(ob.TargetKind), ob.TargetID)
		if tErr != nil || !canTarget {
			unlock()
			return CommandOutboxRecord{}, ErrCommandNotFound
		}
	}
	// P1-1: Verify external-domain permission AND actor/escalation-recipient authority!
	switch ob.Kind {
	case "investigate-case-handoff":
		okCreate, e1 := liveHasPerm(ctx, s.auth, caller, PermInvestigateCaseCreate)
		okRead, e2 := liveHasPerm(ctx, s.auth, caller, PermInvestigateCaseRead)
		if e1 != nil || e2 != nil || (!okCreate && !okRead) {
			unlock()
			return CommandOutboxRecord{}, ErrCommandUnauthorized
		}
	case "govern-action-request":
		okGov, gErr := liveHasPerm(ctx, s.auth, caller, PermGovernActionRequestCreate)
		if gErr != nil || !okGov {
			unlock()
			return CommandOutboxRecord{}, ErrCommandUnauthorized
		}
	case "shared-export-handoff":
		okExp, exErr := liveHasPerm(ctx, s.auth, caller, PermSharedReportExport)
		if exErr != nil || !okExp {
			unlock()
			return CommandOutboxRecord{}, ErrCommandUnauthorized
		}
	}
	actorOK := ob.ActorRef == caller.ActorRef
	if !actorOK && ob.EscalationID != "" {
		if esc, eOK := s.store.escalations[cmdScopedKey{ob.TenantRef, ob.EnvironmentRef, ob.EscalationID}]; eOK && esc.TargetRecipientRef == caller.ActorRef {
			actorOK = true
		}
	}
	if !actorOK {
		unlock()
		return CommandOutboxRecord{}, ErrCommandUnauthorized
	}
	if ob.State != "reconciled" && (ob.State != "dispatched" || ob.ExternalRef == "") {
		unlock()
		return CommandOutboxRecord{}, ErrCommandConflict
	}
	// Revalidate live Investigate Case access OUTSIDE s.store lock to prevent returning/linking a revoked Case!
	if ob.Kind == "investigate-case-handoff" && ob.ExternalRef != "" {
		caseIDToVerify := ob.ExternalRef
		wasReconciled := ob.State == "reconciled"
		reconciledOB := ob
		unlock()
		if err := revalidateCaseHandoffAccess(ctx, s.auth, s.caseHand, caller, caseIDToVerify); err != nil {
			return CommandOutboxRecord{}, err
		}
		if wasReconciled {
			return reconciledOB, nil
		}
		unlock, err = s.store.lockAndReload(ctx)
		if err != nil {
			return CommandOutboxRecord{}, err
		}
		ob, ok = s.store.outbox[obKey]
		if !ok {
			unlock()
			return CommandOutboxRecord{}, ErrCommandNotFound
		}
		if ob.State == "reconciled" {
			unlock()
			return ob, nil
		}
		if ob.State != "dispatched" || ob.ExternalRef != caseIDToVerify {
			unlock()
			return CommandOutboxRecord{}, ErrCommandConflict
		}
	} else if ob.State == "reconciled" {
		unlock()
		return ob, nil
	}
	defer unlock()
	now := s.now()
	origOB := ob
	var rollbackIncKey *cmdScopedKey
	var rollbackInc CommandIncidentRecord
	var rollbackEscKey *cmdScopedKey
	var rollbackEsc EscalationRecord
	prevRels := snapshotRelationsLocked(s.store)

	if ob.Kind == "investigate-case-handoff" {
		incKey := cmdScopedKey{ob.TenantRef, ob.EnvironmentRef, ob.TargetID}
		inc, iOK := s.store.incidents[incKey]
		if !iOK || inc.State == IncidentClosed {
			return CommandOutboxRecord{}, ErrCommandConflict
		}
		rollbackIncKey = &incKey
		rollbackInc = inc
		updInc := cloneIncidentRecord(inc)
		if !cmdHasScope(updInc.LinkedCaseIDs, ob.ExternalRef) {
			updInc.LinkedCaseIDs = append(updInc.LinkedCaseIDs, ob.ExternalRef)
			sort.Strings(updInc.LinkedCaseIDs)
		}
		updInc.Revision++
		updInc.UpdatedAt = now
		updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "incident.reconcile-outbox-case", Capability: "CAP-CMD-106",
			TargetKind: "incident", TargetID: ob.TargetID,
			Rationale: "reconcile dispatched outbox " + outboxID, CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[incKey] = updInc
		if ob.EscalationID != "" {
			eKey := cmdScopedKey{ob.TenantRef, ob.EnvironmentRef, ob.EscalationID}
			if esc, eOK := s.store.escalations[eKey]; eOK {
				rollbackEscKey = &eKey
				rollbackEsc = esc
				updEsc := cloneEscalationRecord(esc)
				updEsc.LinkedCaseID = ob.ExternalRef
				if updEsc.State == EscalationSent && caller.ActorRef == updEsc.TargetRecipientRef {
					updEsc.State = EscalationAccepted
				}
				updEsc.Revision++
				updEsc.UpdatedAt = now
				updEsc.AuditTrail = append(updEsc.AuditTrail, CommandAuditEntry{
					AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
					Action: "escalation.reconcile-outbox-case", Capability: "CAP-CMD-110",
					TargetKind: "escalation", TargetID: ob.EscalationID,
					Rationale: "reconcile dispatched outbox " + outboxID, CorrelationID: caller.CorrelationID,
				})
				s.store.escalations[eKey] = updEsc
			}
		}
		addOrUpdateRelationLocked(s.store, CommandRelationRecord{
			TenantRef: ob.TenantRef, EnvironmentRef: ob.EnvironmentRef,
			RelationType: "incident-case", FromKind: string(Incident), FromID: ob.TargetID,
			FromVersion: fmt.Sprintf("%d", updInc.Revision), ToKind: "case", ToID: ob.ExternalRef,
			ToOwner: "Investigate", Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	} else if ob.Kind == "govern-action-request" && ob.EscalationID != "" {
		eKey := cmdScopedKey{ob.TenantRef, ob.EnvironmentRef, ob.EscalationID}
		esc, eOK := s.store.escalations[eKey]
		if !eOK {
			return CommandOutboxRecord{}, ErrCommandConflict
		}
		rollbackEscKey = &eKey
		rollbackEsc = esc
		updEsc := cloneEscalationRecord(esc)
		updEsc.GovernActionReqID = ob.ExternalRef
		if updEsc.State == EscalationSent && caller.ActorRef == updEsc.TargetRecipientRef {
			updEsc.State = EscalationAccepted
		}
		updEsc.Revision++
		updEsc.UpdatedAt = now
		updEsc.AuditTrail = append(updEsc.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "escalation.reconcile-outbox-govern", Capability: "CAP-CMD-110",
			TargetKind: "escalation", TargetID: ob.EscalationID,
			Rationale: "reconcile dispatched outbox " + outboxID, CorrelationID: caller.CorrelationID,
		})
		s.store.escalations[eKey] = updEsc
	}
	ob.State = "reconciled"
	ob.LastError = ""
	ob.UpdatedAt = now
	s.store.outbox[obKey] = ob
	if err := s.store.persistLocked(); err != nil {
		s.store.outbox[obKey] = origOB
		if rollbackIncKey != nil {
			s.store.incidents[*rollbackIncKey] = rollbackInc
		}
		if rollbackEscKey != nil {
			s.store.escalations[*rollbackEscKey] = rollbackEsc
		}
		restoreRelationsLocked(s.store, prevRels)
		return CommandOutboxRecord{}, err
	}
	return ob, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-107: TaskService (Mandatory ExpectedResult, Acyclic Deps, Non-Mutating Close)
// -------------------------------------------------------------------------

type TaskService struct {
	store          *FileCommandStore
	auth           CommandAccessAuthorizer
	ownerAuth      CommandOwnerServiceAuthorizer
	idRes          CommandIdentityResolverPort
	govResultOwner GovernResultOwner
	policy         CommandClass2PolicyPort
	now            func() time.Time
}

func NewTaskService(store *FileCommandStore, policy CommandClass2PolicyPort) (*TaskService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &TaskService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *TaskService) WithAuthorizer(auth CommandAccessAuthorizer) *TaskService {
	s.auth = auth
	return s
}

func (s *TaskService) WithOwnerServiceAuthorizer(oa CommandOwnerServiceAuthorizer) *TaskService {
	s.ownerAuth = oa
	return s
}

func (s *TaskService) WithIdentityResolver(idRes CommandIdentityResolverPort) *TaskService {
	s.idRes = idRes
	return s
}

func (s *TaskService) WithGovernResultOwner(gro GovernResultOwner) *TaskService {
	s.govResultOwner = gro
	return s
}

type CreateTaskRequest struct {
	TaskID            string
	Title             string
	ExpectedResult    string // Mandatory per CAP-CMD-107
	SourceKind        string // "incident", "alert", "result", "sla", "improvement", "standalone"
	SourceID          string
	IncidentID        string
	ResultID          string
	ImprovementAction bool
	OwnerRef          string
	Priority          string
	DueAt             string
	SourceFreshness   *SourceFreshness
	Rationale         string
}

func validTaskSourceKind(k string) bool {
	switch k {
	case "incident", "alert", "result", "sla", "improvement", "standalone":
		return true
	default:
		return false
	}
}

func (s *TaskService) CreateTask(ctx context.Context, caller CommandCallerContext, req CreateTaskRequest) (CommandTaskRecord, error) {
	mode, err := cmdValidateCaller(caller)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	id := req.TaskID
	if id == "" {
		id = newCommandID("tsk")
	}
	if !cmdValidStrictID(id) || !cmdValidFreeText(req.Title, 256) || !cmdValidFreeText(req.ExpectedResult, 1000) ||
		!validTaskSourceKind(req.SourceKind) ||
		(req.SourceKind != "standalone" && !cmdValidStrictID(req.SourceID)) ||
		(req.SourceKind == "standalone" && (req.SourceID != "" || req.ResultID != "")) ||
		(req.IncidentID != "" && !cmdValidStrictID(req.IncidentID)) ||
		(req.SourceKind == "incident" && req.IncidentID != "" && req.SourceID != req.IncidentID) ||
		(req.ResultID != "" && !cmdValidStrictID(req.ResultID)) ||
		(req.SourceKind == "result" && req.ResultID != "" && req.SourceID != req.ResultID) ||
		(req.OwnerRef != "" && !cmdValidStrictID(req.OwnerRef)) ||
		(req.Priority != "" && !cmdValidBoundedID(req.Priority, 64)) ||
		(req.DueAt != "" && !cmdValidRFC3339(req.DueAt)) ||
		!cmdValidOptionalText(req.Rationale, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	// Auto-normalize IncidentID / ResultID from SourceID so bidirectional backlinks are NEVER skipped (CMD-10).
	incidentID := req.IncidentID
	if req.SourceKind == "incident" && incidentID == "" {
		incidentID = req.SourceID
	}
	resultID := req.ResultID
	if req.SourceKind == "result" && resultID == "" {
		resultID = req.SourceID
	}

	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermTaskManage, "", id, "CAP-CMD-107", "task.create"); err != nil {
		return CommandTaskRecord{}, err
	}
	now := s.now()
	var publishedFresh *SourceFreshness
	if req.SourceFreshness != nil {
		if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainFreshnessPublisher, "task.publish-freshness", id); err != nil {
			return CommandTaskRecord{}, err
		}
		if err := validateOwnerPublishedFreshness(req.SourceFreshness, now); err != nil {
			return CommandTaskRecord{}, err
		}
		publishedFresh = cloneSourceFreshness(req.SourceFreshness)
		publishedFresh.PublishedBy = caller.ActorRef
	}
	if req.OwnerRef != "" {
		if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.OwnerRef, "", false); err != nil {
			return CommandTaskRecord{}, err
		}
	}
	if incidentID != "" {
		canInc, iErr := canReadTargetLive(ctx, s.auth, caller, Incident, incidentID)
		if iErr != nil || !canInc {
			return CommandTaskRecord{}, ErrCommandUnauthorized
		}
	}
	if req.SourceKind == "alert" {
		canAl, e1 := liveHasPerm(ctx, s.auth, caller, PermAlertRead)
		canSig, e2 := liveHasPerm(ctx, s.auth, caller, PermSignalRead)
		if e1 != nil || e2 != nil || (!canAl && !canSig) {
			return CommandTaskRecord{}, ErrCommandUnauthorized
		}
	}
	var resolvedResultVer string
	if resultID != "" {
		canRes, rErr := liveHasPerm(ctx, s.auth, caller, PermGovernResultRead)
		if rErr != nil || !canRes {
			return CommandTaskRecord{}, ErrCommandUnauthorized
		}
		if s.govResultOwner == nil {
			return CommandTaskRecord{}, ErrCommandExternalUnavailable
		}
		gr, grErr := s.govResultOwner.ReadAuthorizedGovernResult(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, resultID)
		if grErr != nil {
			return CommandTaskRecord{}, ErrCommandExternalUnavailable
		}
		if gr == nil || gr.ID != resultID || gr.Tenant != caller.TenantRef || gr.Environment != caller.EnvironmentRef || strings.TrimSpace(gr.SourceVersion) == "" {
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		resolvedResultVer = gr.SourceVersion
	}
	if req.SourceKind == "sla" {
		canSLA, sErr := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantRead)
		if sErr != nil || !canSLA {
			return CommandTaskRecord{}, ErrCommandUnauthorized
		}
	}

	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	now = s.now()
	ts := now.UTC().Format(time.RFC3339Nano)
	if _, exists := s.store.tasks[k]; exists {
		unlock()
		return CommandTaskRecord{}, ErrCommandConflict
	}

	var pendingRelations []CommandRelationRecord
	switch req.SourceKind {
	case "incident":
		srcInc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]
		if !ok {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if srcInc.State == IncidentClosed {
			unlock()
			return CommandTaskRecord{}, ErrCommandInvariant
		}
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-incident", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: string(Incident), ToID: req.SourceID, ToOwner: "Command", ToVersion: fmt.Sprintf("%d", srcInc.Revision),
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	case "alert":
		srcAl, ok := s.store.alerts[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]
		if !ok {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		canAl, e1 := liveHasPerm(ctx, s.auth, caller, PermAlertRead)
		canSig, e2 := liveHasPerm(ctx, s.auth, caller, PermSignalRead)
		allowedAl, alErr := canReadSingleAlertLive(ctx, s.auth, caller, srcAl, canAl, canSig)
		if e1 != nil || e2 != nil || alErr != nil || !allowedAl {
			// P1-4: Uniform ErrCommandNotFound to close Signal/revoked-Alert existence oracle.
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-alert", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: srcAl.Kind, ToID: req.SourceID, ToOwner: "Command", ToVersion: srcAl.SourceVersion,
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	case "result":
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-result", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: "govern-result", ToID: resultID, ToOwner: "Govern", ToVersion: resolvedResultVer,
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	case "sla":
		// CMD-10: SourceID must resolve to an SLA-tracked Incident/Task (with live ACL) or registered SLA policy in scope.
		resolved := false
		var slaToKind, slaToOwner, slaToVer string
		if inc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]; ok && inc.SLAPolicyID != "" {
			if canRead, cErr := canReadTargetLive(ctx, s.auth, caller, Incident, inc.IncidentID); cErr == nil && canRead {
				if pol, pOK := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, inc.SLAPolicyID, inc.SLAPolicyVersion); pOK {
					resolved, slaToKind, slaToOwner, slaToVer = true, string(Incident), "Command", pol.Version
					if incidentID == "" {
						incidentID = inc.IncidentID
					}
				}
			}
		} else if tsk, ok := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]; ok && tsk.SLAPolicyID != "" {
			if canRead, cErr := canReadTargetLive(ctx, s.auth, caller, Task, tsk.TaskID); cErr == nil && canRead {
				if pol, pOK := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, tsk.SLAPolicyID, tsk.SLAPolicyVersion); pOK {
					resolved, slaToKind, slaToOwner, slaToVer = true, string(Task), "Command", pol.Version
				}
			}
		} else if pol, pOK := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, req.SourceID, ""); pOK {
			resolved, slaToKind, slaToOwner, slaToVer = true, "sla-policy", "Settings", pol.Version
		}
		if !resolved {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-sla", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: slaToKind, ToID: req.SourceID, ToOwner: slaToOwner, ToVersion: slaToVer,
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	case "improvement":
		// CMD-10 / P1-4: Improvement task SourceID must resolve to a real authorized Incident, Task, or Govern Result;
		// unauthorized Incidents/Tasks return uniform ErrCommandNotFound (zero existence oracle!).
		var toKind, toOwner, toVer string
		if inc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]; ok {
			if canRead, cErr := canReadTargetLive(ctx, s.auth, caller, Incident, inc.IncidentID); cErr == nil && canRead {
				toKind, toOwner, toVer = string(Incident), "Command", fmt.Sprintf("%d", inc.Revision)
			}
		} else if tsk, ok := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]; ok {
			if canRead, cErr := canReadTargetLive(ctx, s.auth, caller, Task, tsk.TaskID); cErr == nil && canRead {
				toKind, toOwner, toVer = string(Task), "Command", fmt.Sprintf("%d", tsk.Revision)
			}
		} else if s.govResultOwner != nil {
			canRes, rErr := liveHasPerm(ctx, s.auth, caller, PermGovernResultRead)
			if rErr == nil && canRes {
				if gr, grErr := s.govResultOwner.ReadAuthorizedGovernResult(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, req.SourceID); grErr == nil && gr != nil && gr.ID == req.SourceID {
					toKind, toOwner, toVer = "govern-result", "Govern", gr.SourceVersion
				}
			}
		}
		if toKind == "" {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-improvement", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: toKind, ToID: req.SourceID, ToOwner: toOwner, ToVersion: toVer,
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	}
	if resultID != "" && req.SourceKind != "result" {
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "task-source-result", FromKind: string(Task), FromID: id, FromVersion: "1",
			ToKind: "govern-result", ToID: resultID, ToOwner: "Govern", ToVersion: resolvedResultVer,
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	}

	var origInc *CommandIncidentRecord
	var incKey cmdScopedKey
	if incidentID != "" {
		incKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, incidentID}
		inc, ok := s.store.incidents[incKey]
		if !ok {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			unlock()
			return CommandTaskRecord{}, ErrCommandInvariant
		}
		cp := cloneIncidentRecord(inc)
		origInc = &cp
		updInc := cloneIncidentRecord(inc)
		if !cmdHasScope(updInc.LinkedTaskIDs, id) {
			updInc.LinkedTaskIDs = append(updInc.LinkedTaskIDs, id)
			sort.Strings(updInc.LinkedTaskIDs)
		}
		updInc.Revision++
		updInc.UpdatedAt = now
		updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "incident.link-task", Capability: "CAP-CMD-107", TargetKind: "incident", TargetID: incidentID,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[incKey] = updInc
		pendingRelations = append(pendingRelations, CommandRelationRecord{
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "incident-task", FromKind: string(Incident), FromID: incidentID,
			FromVersion: fmt.Sprintf("%d", updInc.Revision), ToKind: string(Task), ToID: id,
			ToOwner: "Command", ToVersion: "1", Status: "active",
			CreatedBy: caller.ActorRef, CreatedAt: now,
		})
	}
	factors := AuthorizedFactors{}
	if req.Priority != "" {
		factors.Priority = &Dimension{Value: req.Priority, Source: "command:" + caller.ActorRef, ObservedAt: ts}
	}
	asgnState := "unassigned"
	if req.OwnerRef != "" {
		asgnState = "assigned"
	}
	rec := CommandTaskRecord{
		TaskID:            id,
		TenantRef:         caller.TenantRef,
		EnvironmentRef:    caller.EnvironmentRef,
		DeploymentMode:    mode,
		Title:             strings.TrimSpace(req.Title),
		ExpectedResult:    strings.TrimSpace(req.ExpectedResult),
		SourceKind:        req.SourceKind,
		SourceID:          req.SourceID,
		IncidentID:        incidentID,
		ResultID:          resultID,
		ImprovementAction: req.ImprovementAction,
		OwnerRef:          req.OwnerRef,
		AssignmentState:   asgnState,
		Priority:          req.Priority,
		Factors:           factors,
		DueAt:             req.DueAt,
		SourceFreshness:   publishedFresh,
		State:             TaskOpen,
		SourceMutated:     false,
		Revision:          1,
		CreatedAt:         now,
		UpdatedAt:         now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "task.create", Capability: "CAP-CMD-107", TargetKind: "task", TargetID: id,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	if req.OwnerRef != "" {
		rec.OwnershipHistory = []OwnershipPeriod{{
			OwnerRef: req.OwnerRef, StartedAt: now, ChangedBy: caller.ActorRef, Provenance: "CAP-CMD-107:create",
		}}
	}
	s.store.tasks[k] = cloneTaskRecord(rec)
	addedRels := make([]cmdScopedKey, 0, len(pendingRelations))
	for _, r := range pendingRelations {
		r.RelationID = newCommandID("rel")
		rk := cmdScopedKey{r.TenantRef, r.EnvironmentRef, r.RelationID}
		s.store.relations[rk] = r
		addedRels = append(addedRels, rk)
	}
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.tasks, k)
		for _, rk := range addedRels {
			delete(s.store.relations, rk)
		}
		if origInc != nil {
			s.store.incidents[incKey] = *origInc
		}
		unlock()
		return CommandTaskRecord{}, err
	}
	unlock()
	return maskTaskRecordLive(ctx, s.auth, s.store, caller, rec)
}

// AddDependency adds a directed Task dependency while strictly forbidding cycles,
// cancelled upstream dependencies, unauthorized targets, and stale revisions (CMD-10 / A07).
func (s *TaskService) AddDependency(ctx context.Context, caller CommandCallerContext, taskID string, expectedRev uint64, dependsOnTaskID, rationale string) (CommandTaskRecord, error) {
	if !cmdValidStrictID(taskID) || expectedRev == 0 || !cmdValidStrictID(dependsOnTaskID) || taskID == dependsOnTaskID || !cmdValidFreeText(rationale, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermTaskManage, Task, taskID, "CAP-CMD-107", "task.add-dependency"); err != nil {
		return CommandTaskRecord{}, err
	}
	canDep, dErr := canReadTargetLive(ctx, s.auth, caller, Task, dependsOnTaskID)
	if dErr != nil || !canDep {
		return CommandTaskRecord{}, ErrCommandUnauthorized
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	now := s.now()
	orig, ok := s.store.tasks[k]
	if !ok {
		unlock()
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	if orig.State.IsTerminal() {
		unlock()
		return CommandTaskRecord{}, ErrCommandInvariant
	}
	if orig.Revision != expectedRev {
		unlock()
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if _, fErr := checkFreshnessForMutation(orig.SourceFreshness, now); fErr != nil {
		unlock()
		return CommandTaskRecord{}, fErr
	}
	depTask, depOK := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, dependsOnTaskID}]
	if !depOK {
		unlock()
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	if depTask.State == TaskCancelled {
		unlock()
		return CommandTaskRecord{}, fmt.Errorf("%w: cannot depend on cancelled task %s", ErrCommandInvariant, dependsOnTaskID)
	}
	// Cycle check: DFS from dependsOnTaskID must NOT reach taskID!
	visited := map[string]bool{}
	stack := []string{dependsOnTaskID}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == taskID {
			unlock()
			return CommandTaskRecord{}, fmt.Errorf("%w: cyclic task dependency rejected", ErrCommandConflict)
		}
		if visited[cur] {
			continue
		}
		visited[cur] = true
		if t, exists := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, cur}]; exists {
			stack = append(stack, t.DependsOnTaskIDs...)
		}
	}
	upd := cloneTaskRecord(orig)
	for _, existing := range upd.DependsOnTaskIDs {
		if existing == dependsOnTaskID {
			unlock()
			return maskTaskRecordLive(ctx, s.auth, s.store, caller, orig)
		}
	}
	upd.DependsOnTaskIDs = append(upd.DependsOnTaskIDs, dependsOnTaskID)
	sort.Strings(upd.DependsOnTaskIDs)
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "task.add-dependency", Capability: "CAP-CMD-107", TargetKind: "task", TargetID: taskID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.tasks[k] = cloneTaskRecord(upd)
	relID := newCommandID("rel")
	rk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, relID}
	s.store.relations[rk] = CommandRelationRecord{
		RelationID: relID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		RelationType: "task-depends-on", FromKind: string(Task), FromID: taskID, FromVersion: fmt.Sprintf("%d", upd.Revision),
		ToKind: string(Task), ToID: dependsOnTaskID, ToOwner: "Command", ToVersion: fmt.Sprintf("%d", depTask.Revision),
		Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
	}
	if err := s.store.persistLocked(); err != nil {
		s.store.tasks[k] = orig
		delete(s.store.relations, rk)
		unlock()
		return CommandTaskRecord{}, err
	}
	unlock()
	return maskTaskRecordLive(ctx, s.auth, s.store, caller, upd)
}

func (s *TaskService) TransitionTask(ctx context.Context, caller CommandCallerContext, taskID string, expectedRev uint64, target TaskState, blockerReason, rationale string) (CommandTaskRecord, error) {
	if !cmdValidStrictID(taskID) || expectedRev == 0 || !cmdValidFreeText(rationale, 500) || !target.IsValid() ||
		target.IsTerminal() || (target == TaskBlocked && !cmdValidFreeText(blockerReason, 500)) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermTaskManage, Task, taskID, "CAP-CMD-107", "task.transition:"+string(target)); err != nil {
		return CommandTaskRecord{}, err
	}
	// CAP-CMD-107 §12/§14: TaskReopened is strictly for reopening a terminal (done/cancelled) Task with rationale.
	if target == TaskReopened {
		k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
		unlock, err := s.store.lockAndReload(ctx)
		if err != nil {
			return CommandTaskRecord{}, err
		}
		now := s.now()
		orig, ok := s.store.tasks[k]
		if !ok {
			unlock()
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if !orig.State.IsTerminal() {
			unlock()
			return CommandTaskRecord{}, fmt.Errorf("%w: only done or cancelled Task can be reopened", ErrCommandInvariant)
		}
		if orig.Revision != expectedRev {
			unlock()
			return CommandTaskRecord{}, ErrCommandConflict
		}
		upd := cloneTaskRecord(orig)
		upd.State = TaskReopened
		upd.ReopenReason = strings.TrimSpace(rationale)
		upd.BlockerReason = ""
		upd.ClosedAt = nil
		upd.Revision++
		upd.UpdatedAt = now
		upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "task.transition:reopened", Capability: "CAP-CMD-107", TargetKind: "task", TargetID: taskID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.tasks[k] = cloneTaskRecord(upd)
		if err := s.store.persistLocked(); err != nil {
			s.store.tasks[k] = orig
			unlock()
			return CommandTaskRecord{}, err
		}
		unlock()
		return maskTaskRecordLive(ctx, s.auth, s.store, caller, upd)
	}
	var updated CommandTaskRecord
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	if err := asgn.mutateTargetWithOptions(ctx, caller, Task, taskID, expectedRev, true, "task.transition:"+string(target), "CAP-CMD-107", rationale, nil,
		func(tsk *CommandTaskRecord, now time.Time) error {
			tsk.State = target
			if target == TaskBlocked {
				tsk.BlockerReason = strings.TrimSpace(blockerReason)
			} else {
				tsk.BlockerReason = ""
			}
			return nil
		}); err != nil {
		return CommandTaskRecord{}, err
	}
	got, ok := s.store.GetTask(caller.TenantRef, caller.EnvironmentRef, taskID)
	if !ok {
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	updated = got
	return maskTaskRecordLive(ctx, s.auth, s.store, caller, updated)
}

type CloseTaskRequest struct {
	TaskID           string
	ExpectedRevision uint64
	TerminalState    TaskState // TaskDone or TaskCancelled
	Outcome          string    // Mandatory per CAP-CMD-107
	CloseReason      string    // Mandatory per CAP-CMD-107
}

// CloseTask closes a Task with mandatory Outcome & CloseReason, freezing SLA at ClosedAt (CMD-08),
// invalidating incoming dependency relations on cancellation (CMD-10), and NEVER mutating source objects.
func (s *TaskService) CloseTask(ctx context.Context, caller CommandCallerContext, req CloseTaskRequest) (CommandTaskRecord, error) {
	if !cmdValidStrictID(req.TaskID) || req.ExpectedRevision == 0 || !req.TerminalState.IsTerminal() ||
		!cmdValidFreeText(req.Outcome, 500) || !cmdValidFreeText(req.CloseReason, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermTaskManage, Task, req.TaskID, "CAP-CMD-107", "task.close:"+string(req.TerminalState)); err != nil {
		return CommandTaskRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TaskID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	now := s.now()
	orig, ok := s.store.tasks[k]
	if !ok {
		unlock()
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	if orig.State.IsTerminal() {
		unlock()
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if orig.Revision != req.ExpectedRevision {
		unlock()
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if _, fErr := checkFreshnessForMutation(orig.SourceFreshness, now); fErr != nil {
		unlock()
		return CommandTaskRecord{}, fErr
	}
	if req.TerminalState == TaskDone {
		for _, depID := range orig.DependsOnTaskIDs {
			dep, depOK := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, depID}]
			if !depOK || dep.State != TaskDone {
				unlock()
				return CommandTaskRecord{}, fmt.Errorf("%w: uncompleted dependency blocks task completion", ErrCommandInvariant)
			}
		}
	}
	upd := cloneTaskRecord(orig)
	upd.State = req.TerminalState
	upd.Outcome = strings.TrimSpace(req.Outcome)
	upd.CloseReason = strings.TrimSpace(req.CloseReason)
	upd.BlockerReason = ""
	closedTS := now
	upd.ClosedAt = &closedTS
	upd.SourceMutated = false // Invariant: closing a Task NEVER mutates the source Incident/Alert/Result!
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "task.close:" + string(req.TerminalState), Capability: "CAP-CMD-107",
		TargetKind: "task", TargetID: req.TaskID,
		Rationale: strings.TrimSpace(req.CloseReason), CorrelationID: caller.CorrelationID,
	})
	s.store.tasks[k] = cloneTaskRecord(upd)
	var origRels map[cmdScopedKey]CommandRelationRecord
	if req.TerminalState == TaskCancelled {
		// CMD-10: Invalidate active upstream task-depends-on relations targeting this cancelled task!
		origRels = make(map[cmdScopedKey]CommandRelationRecord)
		for rk, rel := range s.store.relations {
			if rel.TenantRef == caller.TenantRef && rel.EnvironmentRef == caller.EnvironmentRef &&
				rel.RelationType == "task-depends-on" && rel.ToID == req.TaskID && rel.Status == "active" {
				origRels[rk] = cloneCommandRelation(rel)
				inv := cloneCommandRelation(rel)
				inv.Status = "invalidated"
				invTS := now
				inv.InvalidatedAt = &invTS
				inv.InvalidationReason = "upstream-task-cancelled"
				s.store.relations[rk] = inv
			}
		}
	}
	if err := s.store.persistLocked(); err != nil {
		s.store.tasks[k] = orig
		for rk, r := range origRels {
			s.store.relations[rk] = r
		}
		unlock()
		return CommandTaskRecord{}, err
	}
	unlock()
	return maskTaskRecordLive(ctx, s.auth, s.store, caller, upd)
}

// InvalidateRelation explicitly invalidates a persisted Command relation when a referenced source becomes invalid,
// enforcing LIVE endpoint read/manage and external-domain authorization before any mutation or disclosure (CMD-01, CMD-02, CMD-10, P1-2).
func (s *TaskService) InvalidateRelation(ctx context.Context, caller CommandCallerContext, relationID, reason string) (CommandRelationRecord, error) {
	if !cmdValidStrictID(relationID) || !cmdValidFreeText(reason, 500) {
		return CommandRelationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", relationID, "CAP-CMD-107", "relation.invalidate"); err != nil {
		return CommandRelationRecord{}, err
	}
	rk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, relationID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandRelationRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.relations[rk]
	if !ok {
		return CommandRelationRecord{}, ErrCommandNotFound
	}
	checkCmdEndpoint := func(kindStr, objID string) (bool, bool, error) {
		switch kindStr {
		case string(Incident):
			canRead, err := canReadTargetLive(ctx, s.auth, caller, Incident, objID)
			if err != nil || !canRead {
				return false, false, err
			}
			canMgr, err := liveHasPerm(ctx, s.auth, caller, PermIncidentManage)
			return true, canMgr, err
		case string(Task):
			canRead, err := canReadTargetLive(ctx, s.auth, caller, Task, objID)
			if err != nil || !canRead {
				return false, false, err
			}
			canMgr, err := liveHasPerm(ctx, s.auth, caller, PermTaskManage)
			return true, canMgr, err
		case "alert", "signal":
			al, exists := s.store.alerts[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, objID}]
			if !exists {
				al = CommandAlertRecord{AlertID: objID, Kind: kindStr}
			}
			canAl, e1 := liveHasPerm(ctx, s.auth, caller, PermAlertRead)
			canSig, e2 := liveHasPerm(ctx, s.auth, caller, PermSignalRead)
			if e1 != nil || e2 != nil {
				return false, false, ErrCommandUnauthorized
			}
			allowed, aErr := canReadSingleAlertLive(ctx, s.auth, caller, al, canAl, canSig)
			return allowed, allowed, aErr
		default:
			return true, true, nil
		}
	}
	// P1-2: Enforce LIVE ACL on From endpoint (uniform ErrCommandNotFound if unreadable, ErrCommandUnauthorized if read-only).
	fromRead, fromMgr, fErr := checkCmdEndpoint(orig.FromKind, orig.FromID)
	if fErr != nil || !fromRead {
		return CommandRelationRecord{}, ErrCommandNotFound
	}
	if !fromMgr {
		return CommandRelationRecord{}, ErrCommandUnauthorized
	}
	// Enforce LIVE ACL on To endpoint (Command object or external owner domain permission).
	if orig.ToOwner == "Command" {
		toRead, _, tErr := checkCmdEndpoint(orig.ToKind, orig.ToID)
		if tErr != nil || !toRead {
			return CommandRelationRecord{}, ErrCommandNotFound
		}
	} else {
		var extPerm string
		switch orig.ToOwner {
		case "Investigate":
			extPerm = PermInvestigateCaseRead
		case "Govern":
			extPerm = PermGovernResultRead
		case "Settings":
			extPerm = PermSettingsTenantRead
		}
		if extPerm != "" {
			okExt, eErr := liveHasPerm(ctx, s.auth, caller, extPerm)
			if eErr != nil || !okExt {
				return CommandRelationRecord{}, ErrCommandUnauthorized
			}
		}
	}
	if orig.Status == "invalidated" {
		return cloneCommandRelation(orig), nil
	}
	now := s.now()
	upd := cloneCommandRelation(orig)
	upd.Status = "invalidated"
	invTS := now
	upd.InvalidatedAt = &invTS
	upd.InvalidationReason = strings.TrimSpace(reason)
	s.store.relations[rk] = cloneCommandRelation(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.relations[rk] = orig
		return CommandRelationRecord{}, err
	}
	return cloneCommandRelation(upd), nil
}

// -------------------------------------------------------------------------
// CAP-CMD-108: BulkService (Mandatory Preview, Live Per-Item ACL, Partial Retry, Export)
// -------------------------------------------------------------------------

type BulkActionType string

const (
	BulkAssign          BulkActionType = "assign"
	BulkUpdatePriority  BulkActionType = "update-priority"
	BulkAddLabel        BulkActionType = "add-label"
	BulkRemoveLabel     BulkActionType = "remove-label"
	BulkTransitionState BulkActionType = "transition-state"

	maxCommandLabelsPerItem = 32
)

func (a BulkActionType) IsValid() bool {
	return a == BulkAssign || a == BulkUpdatePriority || a == BulkAddLabel || a == BulkRemoveLabel || a == BulkTransitionState
}

func cmdValidBulkLabel(v string) bool {
	return cmdValidBoundedID(v, 64)
}

func validateCommandLabels(labels []string) error {
	if len(labels) > maxCommandLabelsPerItem {
		return fmt.Errorf("exceeds max labels (%d)", maxCommandLabelsPerItem)
	}
	seen := make(map[string]bool, len(labels))
	for _, l := range labels {
		if !cmdValidBulkLabel(l) || seen[l] {
			return fmt.Errorf("invalid or duplicate label %q", l)
		}
		seen[l] = true
	}
	return nil
}

// isForbiddenGovernBulkState catches Govern/Response boundary states that MUST NEVER be crossed via bulk coordination.
func isForbiddenGovernBulkState(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case string(IncidentPendingDecision), "contained", "eradicated", "recovered", "decision-approved", "response-executed":
		return true
	default:
		return false
	}
}

// isAllowedBulkLimitedState defines the strict CAP-CMD-108 allowlist of reversible limited coordination states.
// Terminal/closure states (closed, resolved, done, cancelled, reopened) and Govern boundary states are NEVER allowed.
func isAllowedBulkLimitedState(v string) bool {
	switch v {
	case string(IncidentTriaged), string(IncidentInProgress), string(IncidentBlocked),
		string(IncidentPendingExternal), string(IncidentMonitoring), string(TaskVerification):
		return true
	default:
		return false
	}
}

func isAllowedBulkStateForKind(kind Kind, v string) bool {
	if kind == Incident {
		switch IncidentState(v) {
		case IncidentTriaged, IncidentInProgress, IncidentBlocked, IncidentPendingExternal, IncidentMonitoring:
			return true
		default:
			return false
		}
	}
	if kind == Task {
		switch TaskState(v) {
		case TaskInProgress, TaskBlocked, TaskPendingExternal, TaskVerification:
			return true
		default:
			return false
		}
	}
	return false
}

func applyBulkLabelMutation(existing []string, action BulkActionType, label string) ([]string, string) {
	has := false
	for _, l := range existing {
		if l == label {
			has = true
			break
		}
	}
	if action == BulkAddLabel {
		if has {
			return nil, "label-already-present"
		}
		if len(existing) >= maxCommandLabelsPerItem {
			return nil, "label-limit-exceeded"
		}
		next := append(append([]string(nil), existing...), label)
		sort.Strings(next)
		return next, ""
	}
	if !has {
		return nil, "label-not-present"
	}
	next := make([]string, 0, len(existing)-1)
	for _, l := range existing {
		if l != label {
			next = append(next, l)
		}
	}
	sort.Strings(next)
	return next, ""
}

type BulkTarget struct {
	Kind Kind   `json:"kind"`
	ID   string `json:"id"`
}

type BulkPreviewDiff struct {
	Kind             Kind   `json:"kind"`
	ID               string `json:"id"`
	ExpectedRevision uint64 `json:"expected_revision"`
	Field            string `json:"field"`
	BeforeValue      string `json:"before_value"`
	AfterValue       string `json:"after_value"`
}

type BulkPreviewExclusion struct {
	Kind   Kind   `json:"kind"`
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type BulkPreview struct {
	PreviewID       string                 `json:"preview_id"`
	TenantRef       string                 `json:"tenant_ref"`
	EnvironmentRef  string                 `json:"environment_ref"`
	ActorRef        string                 `json:"actor_ref"`
	Action          BulkActionType         `json:"action"`
	Value           string                 `json:"value"`
	ParamDigest     string                 `json:"param_digest,omitempty"`
	RetryOfJobID    string                 `json:"retry_of_job_id,omitempty"`
	CandidateCount  int                    `json:"candidate_count"`
	Included        []BulkPreviewDiff      `json:"included"`
	Excluded        []BulkPreviewExclusion `json:"excluded"`
	CreatedAt       time.Time              `json:"created_at"`
	ExpiresAt       time.Time              `json:"expires_at"`
	Consumed        bool                   `json:"consumed,omitempty"`
	ConsumedByJobID string                 `json:"consumed_by_job_id,omitempty"`
}

type BulkService struct {
	store      *FileCommandStore
	auth       CommandAccessAuthorizer
	idRes      CommandIdentityResolverPort
	policy     CommandClass2PolicyPort
	exportPort SharedExportPort
	now        func() time.Time
}

func NewBulkService(store *FileCommandStore, auth CommandAccessAuthorizer, policy CommandClass2PolicyPort, exportPort SharedExportPort) (*BulkService, error) {
	if store == nil || auth == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &BulkService{
		store: store, auth: auth, policy: policy, exportPort: exportPort,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *BulkService) WithIdentityResolver(idRes CommandIdentityResolverPort) *BulkService {
	s.idRes = idRes
	return s
}

func cloneBulkPreview(p BulkPreview) BulkPreview {
	cp := p
	cp.Included = append([]BulkPreviewDiff(nil), p.Included...)
	cp.Excluded = append([]BulkPreviewExclusion(nil), p.Excluded...)
	return cp
}

func (s *BulkService) hasLivePerm(ctx context.Context, caller CommandCallerContext, perm string) bool {
	if err := checkLiveScope(ctx, s.auth, caller); err != nil {
		return false
	}
	ok, err := liveHasPerm(ctx, s.auth, caller, perm)
	return err == nil && ok
}

func (s *BulkService) canReadLive(ctx context.Context, caller CommandCallerContext, kind Kind, id string) bool {
	ok, err := canReadTargetLive(ctx, s.auth, caller, kind, id)
	return err == nil && ok
}

func (s *BulkService) canMutateLive(ctx context.Context, caller CommandCallerContext, action BulkActionType, kind Kind) bool {
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return false
	}
	if action == BulkAssign || action == BulkAddLabel || action == BulkRemoveLabel || action == BulkTransitionState {
		perm := PermIncidentManage
		if kind == Task {
			perm = PermTaskManage
		}
		return s.hasLivePerm(ctx, caller, perm)
	}
	return true
}

func bulkParamDigest(action BulkActionType, value string) string {
	return computeCanonicalDigest("bulk-params", string(action), value)
}

// PreviewBulkAction computes and durably persists a mandatory CAP-CMD-108 preview
// (scope, count, inclusions, exclusions, diffs, param digest) without performing mutations (CMD-05).
func (s *BulkService) PreviewBulkAction(ctx context.Context, caller CommandCallerContext, action BulkActionType, value string, targets []BulkTarget) (BulkPreview, error) {
	return s.previewBulkActionInternal(ctx, caller, action, value, targets, "")
}

func (s *BulkService) previewBulkActionInternal(ctx context.Context, caller CommandCallerContext, action BulkActionType, value string, targets []BulkTarget, retryOfJobID string) (BulkPreview, error) {
	if ctx == nil || ctx.Err() != nil {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	if _, err := cmdValidateCaller(caller); err != nil {
		return BulkPreview{}, err
	}
	if caller.MSSPAggregatedView {
		return BulkPreview{}, ErrCommandMSSPReadOnly
	}
	if !action.IsValid() || len(targets) == 0 || len(targets) > 100 {
		return BulkPreview{}, ErrCommandInvalidInput
	}
	switch action {
	case BulkAssign:
		if !cmdValidStrictID(value) {
			return BulkPreview{}, ErrCommandInvalidInput
		}
	case BulkUpdatePriority:
		if !cmdValidBoundedID(value, 64) {
			return BulkPreview{}, ErrCommandInvalidInput
		}
	case BulkAddLabel, BulkRemoveLabel:
		if !cmdValidBulkLabel(value) {
			return BulkPreview{}, ErrCommandInvalidInput
		}
	case BulkTransitionState:
		if !cmdValidStrictID(value) {
			return BulkPreview{}, ErrCommandInvalidInput
		}
		if isForbiddenGovernBulkState(value) {
			return BulkPreview{}, fmt.Errorf("%w: bulk transition to %q crosses Govern/Response boundary", ErrCommandGovernBoundary, value)
		}
		if !isAllowedBulkLimitedState(value) {
			return BulkPreview{}, fmt.Errorf("%w: bulk state transition to %q is forbidden (only reversible non-terminal limited states allowed)", ErrCommandInvariant, value)
		}
	}
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	if action == BulkAssign {
		if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, value, "", false); err != nil {
			return BulkPreview{}, err
		}
	}
	now := s.now()
	prev := BulkPreview{
		PreviewID:      newCommandID("bprev"),
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		ActorRef:       caller.ActorRef,
		Action:         action,
		Value:          value,
		ParamDigest:    bulkParamDigest(action, value),
		RetryOfJobID:   retryOfJobID,
		CandidateCount: len(targets),
		CreatedAt:      now,
		ExpiresAt:      now.Add(10 * time.Minute),
	}
	seen := make(map[string]bool, len(targets))
	for _, t := range targets {
		if (t.Kind != Incident && t.Kind != Task) || !cmdValidStrictID(t.ID) {
			prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "invalid-target"})
			continue
		}
		key := string(t.Kind) + ":" + t.ID
		if seen[key] {
			prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "duplicate-target"})
			continue
		}
		seen[key] = true
		if !s.canReadLive(ctx, caller, t.Kind, t.ID) {
			prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "unauthorized-or-not-found"})
			continue
		}
		if t.Kind == Incident {
			inc, ok := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, t.ID)
			if !ok {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "unauthorized-or-not-found"})
				continue
			}
			if !s.canMutateLive(ctx, caller, action, Incident) {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "unauthorized-mutation"})
				continue
			}
			if inc.State == IncidentClosed || (action == BulkTransitionState && inc.State == IncidentResolved) {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "terminal-state"})
				continue
			}
			if action == BulkTransitionState && inc.State == IncidentPendingDecision {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "govern-boundary-state"})
				continue
			}
			if _, fErr := checkFreshnessForMutation(inc.SourceFreshness, now); fErr != nil {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "stale-source"})
				continue
			}
			var field, before, after string
			switch action {
			case BulkAssign:
				field, before, after = "owner", inc.OwnerRef, value
			case BulkUpdatePriority:
				field, after = "priority", value
				if inc.Factors.Priority != nil {
					before = inc.Factors.Priority.Value
				}
			case BulkAddLabel, BulkRemoveLabel:
				nextLabels, exReason := applyBulkLabelMutation(inc.Labels, action, value)
				if exReason != "" {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: exReason})
					continue
				}
				field = "labels"
				before = strings.Join(inc.Labels, ",")
				after = strings.Join(nextLabels, ",")
			case BulkTransitionState:
				if !isAllowedBulkStateForKind(Incident, value) {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "incompatible-target-state"})
					continue
				}
				if string(inc.State) == value {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "state-already-target"})
					continue
				}
				field, before, after = "state", string(inc.State), value
			}
			prev.Included = append(prev.Included, BulkPreviewDiff{
				Kind: t.Kind, ID: t.ID, ExpectedRevision: inc.Revision, Field: field, BeforeValue: before, AfterValue: after,
			})
		} else {
			tsk, ok := s.store.GetTask(caller.TenantRef, caller.EnvironmentRef, t.ID)
			if !ok {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "unauthorized-or-not-found"})
				continue
			}
			if !s.canMutateLive(ctx, caller, action, Task) {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "unauthorized-mutation"})
				continue
			}
			if tsk.State.IsTerminal() {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "terminal-state"})
				continue
			}
			if action == BulkTransitionState && tsk.State == TaskPendingDecision {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "govern-boundary-state"})
				continue
			}
			if _, fErr := checkFreshnessForMutation(tsk.SourceFreshness, now); fErr != nil {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "stale-source"})
				continue
			}
			var field, before, after string
			switch action {
			case BulkAssign:
				field, before, after = "owner", tsk.OwnerRef, value
			case BulkUpdatePriority:
				field, before, after = "priority", tsk.Priority, value
			case BulkAddLabel, BulkRemoveLabel:
				nextLabels, exReason := applyBulkLabelMutation(tsk.Labels, action, value)
				if exReason != "" {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: exReason})
					continue
				}
				field = "labels"
				before = strings.Join(tsk.Labels, ",")
				after = strings.Join(nextLabels, ",")
			case BulkTransitionState:
				if !isAllowedBulkStateForKind(Task, value) {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "incompatible-target-state"})
					continue
				}
				if string(tsk.State) == value {
					prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "state-already-target"})
					continue
				}
				field, before, after = "state", string(tsk.State), value
			}
			prev.Included = append(prev.Included, BulkPreviewDiff{
				Kind: t.Kind, ID: t.ID, ExpectedRevision: tsk.Revision, Field: field, BeforeValue: before, AfterValue: after,
			})
		}
	}
	pk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, prev.PreviewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return BulkPreview{}, err
	}
	s.store.bulkPreviews[pk] = cloneBulkPreview(prev)
	pErr := s.store.persistLocked()
	if pErr != nil {
		delete(s.store.bulkPreviews, pk)
	}
	unlock()
	if pErr != nil {
		return BulkPreview{}, pErr
	}
	return cloneBulkPreview(prev), nil
}

// collectRecoveredItemsLocked returns the set of (kind:id) items that have ALREADY succeeded
// in priorJobID or any descendant retry job chained to priorJobID (CMD-05).
func collectRecoveredItemsLocked(store *FileCommandStore, tenant, env, rootJobID string) map[string]bool {
	recovered := make(map[string]bool)
	descendants := map[string]bool{rootJobID: true}
	changed := true
	for changed {
		changed = false
		for _, bj := range store.bulkJobs {
			if bj.TenantRef == tenant && bj.EnvironmentRef == env && bj.RetryOfJobID != "" && descendants[bj.RetryOfJobID] && !descendants[bj.JobID] {
				descendants[bj.JobID] = true
				changed = true
			}
		}
	}
	for _, bj := range store.bulkJobs {
		if bj.TenantRef == tenant && bj.EnvironmentRef == env && descendants[bj.JobID] {
			for _, r := range bj.Results {
				if r.Status == "succeeded" {
					recovered[string(r.Kind)+":"+r.ID] = true
				}
			}
		}
	}
	return recovered
}

// ExecuteBulkAction persists BulkJobRecord BEFORE mutating item 1, enforces strict preview/retry binding,
// re-checks LIVE per-item ACL & freshness, checkpoints every item durably with actual persisted revision,
// and finalizes the batch state (CAP-CMD-108, CMD-05).
func (s *BulkService) ExecuteBulkAction(ctx context.Context, caller CommandCallerContext, previewID, rationale, retryOfJobID string) (BulkJobRecord, error) {
	if !cmdValidStrictID(previewID) || !cmdValidFreeText(rationale, 500) || (retryOfJobID != "" && !cmdValidStrictID(retryOfJobID)) {
		return BulkJobRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", previewID, "CAP-CMD-108", "bulk.execute"); err != nil {
		return BulkJobRecord{}, err
	}
	// Phase 1 (under lock): atomically validate preview + strict retry binding, mark preview consumed,
	// and persist BulkJobRecord in state "executing" BEFORE mutating any item!
	pk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, previewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return BulkJobRecord{}, err
	}
	now := s.now()
	stored, ok := s.store.bulkPreviews[pk]
	if !ok || stored.Consumed || stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef ||
		stored.ActorRef != caller.ActorRef || now.After(stored.ExpiresAt) || len(stored.Included) == 0 {
		unlock()
		return BulkJobRecord{}, ErrCommandPreviewRequired
	}
	if retryOfJobID != "" {
		prior, pOK := s.store.bulkJobs[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, retryOfJobID}]
		if !pOK || prior.ActorRef != caller.ActorRef {
			unlock()
			return BulkJobRecord{}, ErrCommandNotFound
		}
		if prior.State == "executing" {
			unlock()
			return BulkJobRecord{}, ErrCommandConflict
		}
		// CMD-05: Strict retry binding to the exact prior job, action, parameters, and unrecovered failed items!
		if stored.RetryOfJobID != retryOfJobID || string(stored.Action) != prior.Action ||
			(prior.Value != "" && stored.Value != prior.Value) ||
			(prior.ParamDigest != "" && stored.ParamDigest != prior.ParamDigest) {
			unlock()
			return BulkJobRecord{}, ErrCommandConflict
		}
		retryableInPrior := make(map[string]bool)
		for _, r := range prior.Results {
			if r.Status == "failed" || r.Status == "interrupted" {
				retryableInPrior[string(r.Kind)+":"+r.ID] = true
			}
		}
		alreadyRecovered := collectRecoveredItemsLocked(s.store, caller.TenantRef, caller.EnvironmentRef, retryOfJobID)
		for _, incItem := range stored.Included {
			ik := string(incItem.Kind) + ":" + incItem.ID
			if !retryableInPrior[ik] || alreadyRecovered[ik] {
				unlock()
				return BulkJobRecord{}, ErrCommandConflict
			}
		}
	} else if stored.RetryOfJobID != "" {
		unlock()
		return BulkJobRecord{}, ErrCommandConflict
	}

	jobID := newCommandID("bjob")
	prev := cloneBulkPreview(stored)
	initResults := make([]BulkItemResult, 0, len(prev.Excluded)+len(prev.Included))
	for _, ex := range prev.Excluded {
		initResults = append(initResults, BulkItemResult{Kind: ex.Kind, ID: ex.ID, Status: "excluded", Reason: ex.Reason})
	}
	includedOffset := len(initResults)
	for _, item := range prev.Included {
		initResults = append(initResults, BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "pending", BeforeRev: item.ExpectedRevision})
	}
	job := BulkJobRecord{
		JobID:          jobID,
		PreviewID:      previewID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		ActorRef:       caller.ActorRef,
		Action:         string(prev.Action),
		Value:          prev.Value,
		ParamDigest:    prev.ParamDigest,
		Rationale:      strings.TrimSpace(rationale),
		State:          "executing",
		Results:        initResults,
		RetryOfJobID:   retryOfJobID,
		ExecutedAt:     now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "bulk.execute:" + string(prev.Action), Capability: "CAP-CMD-108",
			TargetKind: "bulk-job", TargetID: jobID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	origPrev := cloneBulkPreview(stored)
	stored.Consumed = true
	stored.ConsumedByJobID = jobID
	s.store.bulkPreviews[pk] = stored
	jk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, jobID}
	s.store.bulkJobs[jk] = cloneBulkJobRecord(job)
	if pErr := s.store.persistLocked(); pErr != nil {
		s.store.bulkPreviews[pk] = origPrev
		delete(s.store.bulkJobs, jk)
		unlock()
		return BulkJobRecord{}, pErr
	}
	unlock()

	// Phase 2: Execute EACH included item AND checkpoint its durable BulkJobResult ATOMICALLY
	// in ONE single persistLocked() commit so a crash or persist failure can NEVER leave a mutated
	// Incident/Task with a "pending" BulkItemResult (zero double-mutation on recovery/retry, bulk-coordination §16)!
	trimRat := strings.TrimSpace(rationale)
	succeeded, failed, interrupted := 0, 0, 0
	for idx, item := range prev.Included {
		resIdx := includedOffset + idx
		if ctx.Err() != nil {
			// Context cancelled mid-batch: leave remaining items cleanly marked "interrupted" & persist!
			interrupted++
			itemNow := s.now()
			job.Results[resIdx] = BulkItemResult{
				Kind: item.Kind, ID: item.ID, Status: "interrupted", Reason: "context-cancelled",
				BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow,
			}
			continue
		}
		itemNow := s.now()
		var itemRes BulkItemResult
		var preErrReason string
		if !s.canReadLive(ctx, caller, item.Kind, item.ID) || !s.canMutateLive(ctx, caller, prev.Action, item.Kind) {
			preErrReason = "live-acl-revoked"
		} else {
			// Enforce per-item Class-2 policy + live mutation permission matching Assign / UpdateCommandFactors / CAP-CMD-108!
			var reqPerm, capID, actName string
			switch prev.Action {
			case BulkAssign:
				reqPerm, capID, actName = PermIncidentManage, "CAP-CMD-102", "assignment.assign"
				if item.Kind == Task {
					reqPerm = PermTaskManage
				}
			case BulkUpdatePriority:
				reqPerm, capID, actName = PermCommandCoordinate, "CAP-CMD-104", "factors.update-command"
			case BulkAddLabel, BulkRemoveLabel:
				reqPerm, capID, actName = PermIncidentManage, "CAP-CMD-108", "bulk."+string(prev.Action)
				if item.Kind == Task {
					reqPerm = PermTaskManage
				}
			case BulkTransitionState:
				if isForbiddenGovernBulkState(prev.Value) {
					preErrReason = ErrCommandGovernBoundary.Error()
				} else if !isAllowedBulkStateForKind(item.Kind, prev.Value) {
					preErrReason = ErrCommandInvariant.Error()
				} else {
					reqPerm, capID, actName = PermIncidentManage, "CAP-CMD-108", "bulk.transition-state:"+prev.Value
					if item.Kind == Task {
						reqPerm = PermTaskManage
					}
				}
			}
			if preErrReason == "" {
				if aErr := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, reqPerm, item.Kind, item.ID, capID, actName); aErr != nil {
					preErrReason = aErr.Error()
				}
			}
		}
		// Resolve target principal outside lock for BulkAssign (team membership checked with effective team inside lock).
		if preErrReason == "" && prev.Action == BulkAssign {
			if idErr := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, prev.Value, "", false); idErr != nil {
				preErrReason = idErr.Error()
			}
		}

		// Atomic single-commit lock for BOTH target item mutation AND BulkJob per-item checkpoint!
		uItem, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return BulkJobRecord{}, lErr
		}
		prevJob, jOK := s.store.bulkJobs[jk]
		if !jOK || prevJob.State != "executing" {
			uItem()
			return BulkJobRecord{}, ErrCommandConflict
		}
		curJob := cloneBulkJobRecord(prevJob)
		tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, item.ID}
		var rbInc *CommandIncidentRecord
		var rbTsk *CommandTaskRecord

		if preErrReason != "" {
			itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: preErrReason, BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
		} else if item.Kind == Incident {
			origInc, iOK := s.store.incidents[tk]
			if !iOK {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandNotFound.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if _, fErr := checkFreshnessForMutation(origInc.SourceFreshness, itemNow); fErr != nil {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: "stale-source", BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if origInc.State == IncidentClosed || (prev.Action == BulkTransitionState && origInc.State == IncidentResolved) {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandInvariant.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if prev.Action == BulkTransitionState && origInc.State == IncidentPendingDecision {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandGovernBoundary.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if origInc.Revision != item.ExpectedRevision {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandConflict.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else {
				var mutErr error
				updInc := cloneIncidentRecord(origInc)
				switch prev.Action {
				case BulkAssign:
					if origInc.TeamRef != "" {
						mutErr = resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, prev.Value, origInc.TeamRef, false)
					}
					if mutErr == nil {
						updInc.OwnerRef = prev.Value
						updInc.AssignmentState = "assigned"
						if updInc.State == IncidentNew || updInc.State == IncidentTriaged {
							updInc.PriorState = updInc.State
							updInc.State = IncidentAssigned
						}
						mutErr = closeAndAppendOwnershipPeriod(&updInc.OwnershipHistory, updInc.OwnerRef, updInc.TeamRef, caller.ActorRef, "CAP-CMD-102:assign", trimRat, itemNow)
					}
					if mutErr == nil {
						supersedePendingProposals(updInc.Proposals, "", "superseded-by-assignment")
						updInc.Revision++
						updInc.UpdatedAt = itemNow
						updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "assignment.assign", Capability: "CAP-CMD-102", TargetKind: "incident", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				case BulkUpdatePriority:
					updInc.Factors.Priority = &Dimension{Value: prev.Value, Source: "command:" + caller.ActorRef, ObservedAt: itemNow.UTC().Format(time.RFC3339Nano)}
					updInc.Revision++
					updInc.UpdatedAt = itemNow
					updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
						AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
						Action: "factors.update-command", Capability: "CAP-CMD-104", TargetKind: "incident", TargetID: item.ID,
						Rationale: trimRat, CorrelationID: caller.CorrelationID,
					})
				case BulkAddLabel, BulkRemoveLabel:
					nextLabels, exReason := applyBulkLabelMutation(origInc.Labels, prev.Action, prev.Value)
					if exReason != "" {
						mutErr = fmt.Errorf("%w: %s", ErrCommandConflict, exReason)
					} else {
						updInc.Labels = nextLabels
						updInc.Revision++
						updInc.UpdatedAt = itemNow
						updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "bulk." + string(prev.Action) + ":" + prev.Value, Capability: "CAP-CMD-108", TargetKind: "incident", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				case BulkTransitionState:
					if !isAllowedBulkStateForKind(Incident, prev.Value) {
						mutErr = ErrCommandInvariant
					} else if string(origInc.State) == prev.Value {
						mutErr = fmt.Errorf("%w: state-already-target", ErrCommandConflict)
					} else {
						updInc.PriorState = origInc.State
						updInc.State = IncidentState(prev.Value)
						updInc.Revision++
						updInc.UpdatedAt = itemNow
						updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "bulk.transition-state:" + prev.Value, Capability: "CAP-CMD-108", TargetKind: "incident", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				}
				if mutErr != nil {
					itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: mutErr.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
				} else {
					cp := cloneIncidentRecord(origInc)
					rbInc = &cp
					s.store.incidents[tk] = updInc
					itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "succeeded", BeforeRev: item.ExpectedRevision, AfterRev: updInc.Revision, ProcessedAt: &itemNow}
				}
			}
		} else {
			origTsk, tOK := s.store.tasks[tk]
			if !tOK {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandNotFound.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if _, fErr := checkFreshnessForMutation(origTsk.SourceFreshness, itemNow); fErr != nil {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: "stale-source", BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if origTsk.State.IsTerminal() {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandInvariant.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if prev.Action == BulkTransitionState && origTsk.State == TaskPendingDecision {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandGovernBoundary.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else if origTsk.Revision != item.ExpectedRevision {
				itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: ErrCommandConflict.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
			} else {
				var mutErr error
				updTsk := cloneTaskRecord(origTsk)
				switch prev.Action {
				case BulkAssign:
					if origTsk.TeamRef != "" {
						mutErr = resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, prev.Value, origTsk.TeamRef, false)
					}
					if mutErr == nil {
						updTsk.OwnerRef = prev.Value
						updTsk.AssignmentState = "assigned"
						if updTsk.State == TaskOpen {
							updTsk.State = TaskAssigned
						}
						mutErr = closeAndAppendOwnershipPeriod(&updTsk.OwnershipHistory, updTsk.OwnerRef, updTsk.TeamRef, caller.ActorRef, "CAP-CMD-102:assign", trimRat, itemNow)
					}
					if mutErr == nil {
						supersedePendingProposals(updTsk.Proposals, "", "superseded-by-assignment")
						updTsk.Revision++
						updTsk.UpdatedAt = itemNow
						updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "assignment.assign", Capability: "CAP-CMD-102", TargetKind: "task", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				case BulkUpdatePriority:
					updTsk.Priority = prev.Value
					updTsk.Factors.Priority = &Dimension{Value: prev.Value, Source: "command:" + caller.ActorRef, ObservedAt: itemNow.UTC().Format(time.RFC3339Nano)}
					updTsk.Revision++
					updTsk.UpdatedAt = itemNow
					updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
						AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
						Action: "factors.update-command", Capability: "CAP-CMD-104", TargetKind: "task", TargetID: item.ID,
						Rationale: trimRat, CorrelationID: caller.CorrelationID,
					})
				case BulkAddLabel, BulkRemoveLabel:
					nextLabels, exReason := applyBulkLabelMutation(origTsk.Labels, prev.Action, prev.Value)
					if exReason != "" {
						mutErr = fmt.Errorf("%w: %s", ErrCommandConflict, exReason)
					} else {
						updTsk.Labels = nextLabels
						updTsk.Revision++
						updTsk.UpdatedAt = itemNow
						updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "bulk." + string(prev.Action) + ":" + prev.Value, Capability: "CAP-CMD-108", TargetKind: "task", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				case BulkTransitionState:
					if !isAllowedBulkStateForKind(Task, prev.Value) {
						mutErr = ErrCommandInvariant
					} else if string(origTsk.State) == prev.Value {
						mutErr = fmt.Errorf("%w: state-already-target", ErrCommandConflict)
					} else {
						updTsk.State = TaskState(prev.Value)
						if updTsk.State == TaskBlocked {
							updTsk.BlockerReason = trimRat
						} else {
							updTsk.BlockerReason = ""
						}
						updTsk.Revision++
						updTsk.UpdatedAt = itemNow
						updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
							AuditID: newCommandID("aud"), Timestamp: itemNow, ActorRef: caller.ActorRef,
							Action: "bulk.transition-state:" + prev.Value, Capability: "CAP-CMD-108", TargetKind: "task", TargetID: item.ID,
							Rationale: trimRat, CorrelationID: caller.CorrelationID,
						})
					}
				}
				if mutErr != nil {
					itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: mutErr.Error(), BeforeRev: item.ExpectedRevision, ProcessedAt: &itemNow}
				} else {
					cp := cloneTaskRecord(origTsk)
					rbTsk = &cp
					s.store.tasks[tk] = updTsk
					itemRes = BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "succeeded", BeforeRev: item.ExpectedRevision, AfterRev: updTsk.Revision, ProcessedAt: &itemNow}
				}
			}
		}

		if resIdx < len(curJob.Results) {
			curJob.Results[resIdx] = itemRes
		}
		s.store.bulkJobs[jk] = curJob
		if pErr := s.store.persistLocked(); pErr != nil {
			// Atomic rollback of BOTH target item mutation AND BulkJob checkpoint!
			if rbInc != nil {
				s.store.incidents[tk] = *rbInc
			}
			if rbTsk != nil {
				s.store.tasks[tk] = *rbTsk
			}
			s.store.bulkJobs[jk] = prevJob
			uItem()
			return BulkJobRecord{}, pErr
		}
		uItem()
		if itemRes.Status == "succeeded" {
			succeeded++
		} else {
			failed++
		}
		job.Results[resIdx] = itemRes
	}

	state := "completed"
	if interrupted > 0 && succeeded == 0 && failed == 0 {
		state = "cancelled"
	} else if succeeded == 0 {
		state = "conflicted"
	} else if failed > 0 || interrupted > 0 {
		state = "partial-success"
	}
	job.State = state
	// Finalize durable job state (use background ctx for finalize if caller ctx cancelled mid-batch so partial state is saved!).
	finCtx := ctx
	if finCtx.Err() != nil {
		finCtx = context.Background()
	}
	uFin, lErr := s.store.lockAndReload(finCtx)
	if lErr != nil {
		return BulkJobRecord{}, lErr
	}
	curFin, fOK := s.store.bulkJobs[jk]
	if !fOK || curFin.State != "executing" {
		uFin()
		return BulkJobRecord{}, ErrCommandConflict
	}
	s.store.bulkJobs[jk] = cloneBulkJobRecord(job)
	pErr := s.store.persistLocked()
	if pErr != nil {
		s.store.bulkJobs[jk] = curFin
		uFin()
		return BulkJobRecord{}, pErr
	}
	uFin()
	return cloneBulkJobRecord(job), nil
}

// RecoverInterruptedBulkJob reconciles an interrupted "executing" BulkJobRecord after a crash/restart,
// converting remaining "pending" items into "interrupted" so PreviewRetryFailedItems can safely resume (CMD-05).
func (s *BulkService) RecoverInterruptedBulkJob(ctx context.Context, caller CommandCallerContext, jobID, reason string) (BulkJobRecord, error) {
	if !cmdValidStrictID(jobID) || !cmdValidFreeText(reason, 500) {
		return BulkJobRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", jobID, "CAP-CMD-108", "bulk.recover"); err != nil {
		return BulkJobRecord{}, err
	}
	jk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, jobID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return BulkJobRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.bulkJobs[jk]
	if !ok || orig.ActorRef != caller.ActorRef {
		return BulkJobRecord{}, ErrCommandNotFound
	}
	if orig.State != "executing" {
		return cloneBulkJobRecord(orig), nil
	}
	now := s.now()
	upd := cloneBulkJobRecord(orig)
	succeeded, failed, interrupted := 0, 0, 0
	for i := range upd.Results {
		switch upd.Results[i].Status {
		case "succeeded":
			succeeded++
		case "failed":
			failed++
		case "interrupted":
			interrupted++
		case "pending":
			interrupted++
			ts := now
			upd.Results[i].Status = "interrupted"
			upd.Results[i].Reason = strings.TrimSpace(reason)
			upd.Results[i].ProcessedAt = &ts
		}
	}
	if succeeded > 0 && failed == 0 && interrupted == 0 {
		upd.State = "completed"
	} else if succeeded > 0 {
		upd.State = "partial-success"
	} else {
		upd.State = "conflicted"
	}
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "bulk.recover-interrupted", Capability: "CAP-CMD-108",
		TargetKind: "bulk-job", TargetID: jobID, Rationale: strings.TrimSpace(reason), CorrelationID: caller.CorrelationID,
	})
	s.store.bulkJobs[jk] = cloneBulkJobRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.bulkJobs[jk] = orig
		return BulkJobRecord{}, err
	}
	return cloneBulkJobRecord(upd), nil
}

// PreviewRetryFailedItems builds a fresh persisted CAP-CMD-108 preview bound strictly to priorJobID,
// matching its exact action and parameters, and selecting ONLY genuinely failed/interrupted items
// not already succeeded in any descendant retry (CMD-05).
func (s *BulkService) PreviewRetryFailedItems(ctx context.Context, caller CommandCallerContext, priorJobID string, action BulkActionType, value string) (BulkPreview, error) {
	if ctx == nil || ctx.Err() != nil {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	if _, err := cmdValidateCaller(caller); err != nil {
		return BulkPreview{}, err
	}
	if caller.MSSPAggregatedView {
		return BulkPreview{}, ErrCommandMSSPReadOnly
	}
	if !cmdValidStrictID(priorJobID) || !action.IsValid() {
		return BulkPreview{}, ErrCommandInvalidInput
	}
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return BulkPreview{}, err
	}
	job, ok := s.store.bulkJobs[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, priorJobID}]
	if !ok || job.ActorRef != caller.ActorRef {
		unlock()
		return BulkPreview{}, ErrCommandNotFound
	}
	if job.State == "executing" {
		unlock()
		return BulkPreview{}, ErrCommandConflict
	}
	if string(action) != job.Action || (job.Value != "" && value != job.Value) {
		unlock()
		return BulkPreview{}, ErrCommandConflict
	}
	alreadyRecovered := collectRecoveredItemsLocked(s.store, caller.TenantRef, caller.EnvironmentRef, priorJobID)
	var retryTargets []BulkTarget
	for _, r := range job.Results {
		if (r.Status == "failed" || r.Status == "interrupted") && !alreadyRecovered[string(r.Kind)+":"+r.ID] {
			retryTargets = append(retryTargets, BulkTarget{Kind: r.Kind, ID: r.ID})
		}
	}
	unlock()
	if len(retryTargets) == 0 {
		return BulkPreview{}, ErrCommandConflict
	}
	return s.previewBulkActionInternal(ctx, caller, action, value, retryTargets, priorJobID)
}

// PrepareBulkExport delegates an authorized bulk export to SharedExportPort via durable 3-phase outbox,
// NEVER fabricating an ExportJobID when no authoritative Shared Export owner is wired (CMD-03, CMD-04).
func (s *BulkService) PrepareBulkExport(ctx context.Context, caller CommandCallerContext, format string, targets []BulkTarget, rationale string) (CommandExportReceipt, error) {
	if (format != "json" && format != "csv") || len(targets) == 0 || len(targets) > 100 || !cmdValidFreeText(rationale, 500) {
		return CommandExportReceipt{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermSharedReportExport, "", format, "CAP-CMD-108", "bulk.prepare-export"); err != nil {
		return CommandExportReceipt{}, err
	}
	authorizedRefs := make([]string, 0, len(targets))
	seen := make(map[string]bool, len(targets))
	for _, t := range targets {
		if (t.Kind != Incident && t.Kind != Task) || !cmdValidStrictID(t.ID) {
			return CommandExportReceipt{}, ErrCommandInvalidInput
		}
		ref := string(t.Kind) + ":" + t.ID
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if !s.canReadLive(ctx, caller, t.Kind, t.ID) {
			continue // Never disclose unauthorized IDs in export manifest!
		}
		if t.Kind == Incident {
			if _, exists := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, t.ID); !exists {
				continue
			}
		} else {
			if _, exists := s.store.GetTask(caller.TenantRef, caller.EnvironmentRef, t.ID); !exists {
				continue
			}
		}
		authorizedRefs = append(authorizedRefs, ref)
	}
	if len(authorizedRefs) == 0 {
		return CommandExportReceipt{}, ErrCommandUnauthorized
	}
	sort.Strings(authorizedRefs)
	trimRat := strings.TrimSpace(rationale)
	payloadDigest := computeCanonicalDigest("shared-export-handoff", caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, format, strings.Join(authorizedRefs, ","))
	idemKey := "exp-" + format + "-" + computeCanonicalDigest(caller.ActorRef, format, strings.Join(authorizedRefs, ","), caller.CorrelationID)[:16]
	releaseFlight, acquired := s.store.acquireOutboxFlight(caller.TenantRef, caller.EnvironmentRef, "shared-export-handoff:"+idemKey)
	if !acquired {
		return CommandExportReceipt{}, ErrCommandConflict
	}
	defer releaseFlight()

	// Phase 1: durably persist outbox record BEFORE external export call!
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandExportReceipt{}, err
	}
	now := s.now()
	ob, obKey, foundOB := findOutboxByIdempotencyLocked(s.store, caller.TenantRef, caller.EnvironmentRef, "shared-export-handoff", idemKey)
	if foundOB {
		if ob.ActorRef != caller.ActorRef || ob.PayloadDigest != payloadDigest {
			unlock()
			return CommandExportReceipt{}, ErrCommandConflict
		}
		if ob.State == "reconciled" && ob.ExternalRef != "" {
			unlock()
			return CommandExportReceipt{
				ExportJobID: ob.ExternalRef, OwnerModule: "Shared", Status: "accepted-by-owner",
				ExportEngineOwned: false, AuthoritativeOwnerConfirmed: true,
				OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
				ItemCount: len(authorizedRefs), QueuedAt: ob.UpdatedAt,
			}, nil
		}
	} else {
		initState := "pending"
		if s.exportPort == nil {
			initState = "blocked-no-canonical-owner"
		}
		ob = CommandOutboxRecord{
			OutboxID: newCommandID("outbox"), IdempotencyKey: idemKey, Kind: "shared-export-handoff",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: "bulk-export", TargetID: format, ActorRef: caller.ActorRef,
			CorrelationID: caller.CorrelationID, PayloadDigest: payloadDigest, State: initState,
			CreatedAt: now, UpdatedAt: now,
		}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, ob.OutboxID}
		s.store.outbox[obKey] = ob
		if err := s.store.persistLocked(); err != nil {
			delete(s.store.outbox, obKey)
			unlock()
			return CommandExportReceipt{}, err
		}
	}
	unlock()

	if s.exportPort == nil {
		return CommandExportReceipt{
			OwnerModule: "Shared", Status: "blocked-no-canonical-owner",
			ExportEngineOwned: false, AuthoritativeOwnerConfirmed: false,
			OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey, ItemCount: len(authorizedRefs),
		}, ErrCommandExternalUnavailable
	}

	receipt, err := s.exportPort.PrepareExportJob(ctx, caller, CommandExportRequest{
		OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		Format: format, ItemRefs: authorizedRefs, Rationale: trimRat,
		RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
	receipt.OutboxID = ob.OutboxID
	receipt.IdempotencyKey = ob.IdempotencyKey

	unlock3, lErr := s.store.lockAndReload(ctx)
	if lErr != nil {
		return CommandExportReceipt{}, lErr
	}
	defer unlock3()
	curOB := s.store.outbox[obKey]
	curOB.Attempts++
	curOB.UpdatedAt = s.now()
	if err != nil {
		if receipt.Status == "blocked-no-canonical-owner" {
			curOB.State = "blocked-no-canonical-owner"
		} else {
			curOB.State = "unavailable"
		}
		curOB.LastError = err.Error()
		s.store.outbox[obKey] = curOB
		_ = s.store.persistLocked()
		return receipt, err
	}
	if receipt.ExportEngineOwned || !receipt.AuthoritativeOwnerConfirmed || !cmdValidStrictID(receipt.ExportJobID) {
		curOB.State = "blocked-no-canonical-owner"
		curOB.LastError = "export receipt lacks authoritative owner confirmation"
		s.store.outbox[obKey] = curOB
		_ = s.store.persistLocked()
		return receipt, ErrCommandExternalUnavailable
	}
	curOB.State = "reconciled"
	curOB.ExternalRef = receipt.ExportJobID
	curOB.LastError = ""
	s.store.outbox[obKey] = curOB
	if pErr := s.store.persistLocked(); pErr != nil {
		s.store.outbox[obKey] = ob
		return CommandExportReceipt{}, pErr
	}
	return receipt, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-110: EscalationService (7 States, Deadlines, Authorities, Honest Notifications, Atomic Outbox)
// -------------------------------------------------------------------------

type EscalationService struct {
	store      *FileCommandStore
	auth       CommandAccessAuthorizer
	idRes      CommandIdentityResolverPort
	notifPort  NotificationDeliveryPort
	policy     CommandClass2PolicyPort
	caseHand   InvestigateCaseHandoffPort
	caseRead   InvestigateCaseReadPort
	governPort GovernActionRequestPort
	now        func() time.Time
}

func NewEscalationService(store *FileCommandStore, policy CommandClass2PolicyPort, caseHand InvestigateCaseHandoffPort, governPort GovernActionRequestPort) (*EscalationService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &EscalationService{
		store: store, policy: policy, caseHand: caseHand, governPort: governPort,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *EscalationService) WithAuthorizer(auth CommandAccessAuthorizer) *EscalationService {
	s.auth = auth
	return s
}

func (s *EscalationService) WithIdentityResolver(idRes CommandIdentityResolverPort) *EscalationService {
	s.idRes = idRes
	return s
}

func (s *EscalationService) WithNotificationPort(np NotificationDeliveryPort) *EscalationService {
	s.notifPort = np
	return s
}

func (s *EscalationService) WithCaseReadPort(cp InvestigateCaseReadPort) *EscalationService {
	s.caseRead = cp
	return s
}

func (s *EscalationService) effectiveCaseReadPort() InvestigateCaseReadPort {
	if s == nil {
		return nil
	}
	return resolveCaseReadPort(s.caseRead, s.caseHand, s.auth)
}

// dispatchEscalationNotification delivers a persisted escalation notification via NotificationDeliveryPort
// outside the store lock and reconciles its durable delivery proof (CMD-09).
func dispatchEscalationNotification(
	ctx context.Context,
	store *FileCommandStore,
	notifPort NotificationDeliveryPort,
	nowFn func() time.Time,
	caller CommandCallerContext,
	escID, notifID, outboxID, idemKey, recipientRef, message string,
) (EscalationRecord, error) {
	eKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	recpt, err := notifPort.DeliverNotification(ctx, caller, NotificationDeliveryRequest{
		OutboxID: outboxID, IdempotencyKey: idemKey,
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		EscalationID: escID, NotificationID: notifID,
		RecipientRef: recipientRef, Message: message, CorrelationID: caller.CorrelationID,
	})
	unlock, lErr := store.lockAndReload(ctx)
	if lErr != nil {
		return EscalationRecord{}, lErr
	}
	defer unlock()
	now := nowFn()
	prevOB := store.outbox[obKey]
	prevEsc := store.escalations[eKey]
	curOB := prevOB
	curOB.Attempts++
	curOB.UpdatedAt = now
	curEsc := cloneEscalationRecord(prevEsc)
	status := "unavailable"
	var deliveredAt *time.Time
	var receiptID string
	if err == nil && recpt.AuthoritativeOwnerConfirmed && recpt.Status == "delivered" && cmdValidStrictID(recpt.DeliveryReceiptID) {
		status = "delivered"
		receiptID = recpt.DeliveryReceiptID
		ts := recpt.DeliveredAt
		if ts.IsZero() {
			ts = now
		}
		deliveredAt = &ts
		curOB.State = "reconciled"
		curOB.ExternalRef = receiptID
		curOB.LastError = ""
	} else {
		if recpt.Status == "blocked-no-canonical-owner" || recpt.Status == "failed" {
			status = recpt.Status
		}
		if status == "failed" {
			curOB.State = "unavailable"
		} else {
			curOB.State = status
		}
		if err != nil {
			curOB.LastError = err.Error()
		} else {
			curOB.LastError = "unconfirmed notification delivery"
		}
	}
	for i := range curEsc.Notifications {
		if curEsc.Notifications[i].NotificationID == notifID {
			curEsc.Notifications[i].DeliveryStatus = status
			curEsc.Notifications[i].DeliveryReceiptID = receiptID
			curEsc.Notifications[i].DeliveredAt = deliveredAt
			if deliveredAt != nil {
				curEsc.Notifications[i].SentAt = *deliveredAt
			}
			break
		}
	}
	store.escalations[eKey] = cloneEscalationRecord(curEsc)
	store.outbox[obKey] = curOB
	if pErr := store.persistLocked(); pErr != nil {
		store.escalations[eKey] = prevEsc
		store.outbox[obKey] = prevOB
		return EscalationRecord{}, pErr
	}
	return curEsc, nil
}

type CreateEscalationRequest struct {
	TargetKind         Kind
	TargetID           string
	Type               EscalationType
	TargetRecipientRef string
	DeadlineAt         time.Time // Mandatory future deadline (CAP-CMD-110 §7/§12, CMD-09)
	Rationale          string
	Draft              bool // Optional: creates in canonical "drafted" state instead of "sent"
}

// CreateEscalation records a typed escalation with explicit DeadlineAt and honest notification delivery
// while STRICTLY PRESERVING the current operational owner until explicit acceptance (CAP-CMD-110, CMD-09).
func (s *EscalationService) CreateEscalation(ctx context.Context, caller CommandCallerContext, req CreateEscalationRequest) (EscalationRecord, error) {
	now := s.now()
	if (req.TargetKind != Incident && req.TargetKind != Task) || !cmdValidStrictID(req.TargetID) ||
		!req.Type.IsValid() || !cmdValidStrictID(req.TargetRecipientRef) || !cmdValidFreeText(req.Rationale, 500) ||
		req.DeadlineAt.IsZero() || !req.DeadlineAt.After(now) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, req.TargetKind, req.TargetID, "CAP-CMD-110", "escalation.create:"+string(req.Type)); err != nil {
		return EscalationRecord{}, err
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.TargetRecipientRef, "", false); err != nil {
		return EscalationRecord{}, err
	}
	id := newCommandID("esc")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	now = s.now()
	if !req.DeadlineAt.After(now) {
		unlock()
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	var preservedOwner string
	if req.TargetKind == Incident {
		inc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TargetID}]
		if !ok {
			unlock()
			return EscalationRecord{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			unlock()
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(inc.SourceFreshness, now); fErr != nil {
			unlock()
			return EscalationRecord{}, fErr
		}
		preservedOwner = inc.OwnerRef
	} else {
		tsk, ok := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TargetID}]
		if !ok {
			unlock()
			return EscalationRecord{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			unlock()
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(tsk.SourceFreshness, now); fErr != nil {
			unlock()
			return EscalationRecord{}, fErr
		}
		preservedOwner = tsk.OwnerRef
	}
	initState := EscalationSent
	var notifs []EscalationNotification
	var notifID, outboxID, idemKey, notifMsg string
	var obKey cmdScopedKey
	if req.Draft {
		initState = EscalationDrafted
	} else {
		notifID = newCommandID("enot")
		outboxID = newCommandID("outbox")
		idemKey = "notif-" + notifID
		notifMsg = fmt.Sprintf("Escalation (%s) sent on %s %s", req.Type, req.TargetKind, req.TargetID)
		nStatus := "blocked-no-canonical-owner"
		obState := "blocked-no-canonical-owner"
		if s.notifPort != nil {
			nStatus = "pending-dispatch"
			obState = "pending"
		}
		notifs = []EscalationNotification{{
			NotificationID: notifID,
			RecipientRef:   req.TargetRecipientRef,
			Message:        notifMsg,
			DeliveryStatus: nStatus,
			OutboxID:       outboxID,
		}}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
		s.store.outbox[obKey] = CommandOutboxRecord{
			OutboxID: outboxID, IdempotencyKey: idemKey, Kind: "escalation-notification",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: string(req.TargetKind), TargetID: req.TargetID, EscalationID: id,
			ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
			PayloadDigest: computeCanonicalDigest("escalation-notification", id, notifID, req.TargetRecipientRef, notifMsg),
			State:         obState, CreatedAt: now, UpdatedAt: now,
		}
	}
	rec := EscalationRecord{
		EscalationID:        id,
		TenantRef:           caller.TenantRef,
		EnvironmentRef:      caller.EnvironmentRef,
		TargetKind:          req.TargetKind,
		TargetID:            req.TargetID,
		Type:                req.Type,
		State:               initState,
		InitiatedBy:         caller.ActorRef,
		PreservedOwnerRef:   preservedOwner,
		TargetRecipientRef:  req.TargetRecipientRef,
		DeadlineAt:          req.DeadlineAt.UTC(),
		Rationale:           strings.TrimSpace(req.Rationale),
		Notifications:       notifs,
		LocalDecisionMade:   false,
		LocalActionExecuted: false,
		Revision:            1,
		CreatedAt:           now,
		UpdatedAt:           now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "escalation.create:" + string(req.Type), Capability: "CAP-CMD-110",
			TargetKind: "escalation", TargetID: id,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	s.store.escalations[k] = cloneEscalationRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.escalations, k)
		if outboxID != "" {
			delete(s.store.outbox, obKey)
		}
		unlock()
		return EscalationRecord{}, err
	}
	unlock()
	if !req.Draft && s.notifPort != nil {
		dispatched, dErr := dispatchEscalationNotification(ctx, s.store, s.notifPort, s.now, caller, id, notifID, outboxID, idemKey, req.TargetRecipientRef, notifMsg)
		if dErr != nil {
			return EscalationRecord{}, dErr
		}
		return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, dispatched)
	}
	return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, rec)
}

// SendEscalation transitions an Escalation from "drafted" or "returned-for-information" to "sent",
// verifying LIVE target ACL & initiator authority BEFORE state/revision checks, target open/freshness,
// live recipient eligibility, future deadline, and honest delivery (CMD-01, CMD-09, P1-3).
func (s *EscalationService) SendEscalation(ctx context.Context, caller CommandCallerContext, escID string, expectedRev uint64, newDeadlineAt time.Time, note string) (EscalationRecord, error) {
	if !cmdValidStrictID(escID) || expectedRev == 0 || !cmdValidFreeText(note, 500) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", escID, "CAP-CMD-110", "escalation.send"); err != nil {
		return EscalationRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		unlock()
		return EscalationRecord{}, ErrCommandNotFound
	}
	// P1-3: Check LIVE target-object ACL BEFORE state/revision/deadline checks (uniform ErrCommandNotFound anti-oracle)!
	if canObj, cErr := canReadTargetLive(ctx, s.auth, caller, orig.TargetKind, orig.TargetID); cErr != nil || !canObj {
		unlock()
		return EscalationRecord{}, ErrCommandNotFound
	}
	if caller.ActorRef != orig.InitiatedBy {
		unlock()
		return EscalationRecord{}, ErrCommandUnauthorized
	}
	if orig.Revision != expectedRev || (orig.State != EscalationDrafted && orig.State != EscalationReturnedForInfo) {
		unlock()
		return EscalationRecord{}, ErrCommandConflict
	}
	// P1-3: Enforce open/non-terminal target AND strict freshness before sending a drafted/returned escalation!
	tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, orig.TargetID}
	if orig.TargetKind == Incident {
		inc, iOK := s.store.incidents[tk]
		if !iOK || inc.State == IncidentClosed || inc.State == IncidentResolved {
			unlock()
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(inc.SourceFreshness, now); fErr != nil {
			unlock()
			return EscalationRecord{}, fErr
		}
	} else {
		tsk, tOK := s.store.tasks[tk]
		if !tOK || tsk.State.IsTerminal() {
			unlock()
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(tsk.SourceFreshness, now); fErr != nil {
			unlock()
			return EscalationRecord{}, fErr
		}
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, orig.TargetRecipientRef, "", false); err != nil {
		unlock()
		return EscalationRecord{}, err
	}
	deadline := orig.DeadlineAt
	if !newDeadlineAt.IsZero() {
		deadline = newDeadlineAt.UTC()
	}
	if deadline.IsZero() || !deadline.After(now) {
		unlock()
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	notifID := newCommandID("enot")
	outboxID := newCommandID("outbox")
	idemKey := "notif-" + notifID
	notifMsg := fmt.Sprintf("Escalation %s sent: %s", escID, strings.TrimSpace(note))
	nStatus := "blocked-no-canonical-owner"
	obState := "blocked-no-canonical-owner"
	if s.notifPort != nil {
		nStatus = "pending-dispatch"
		obState = "pending"
	}
	upd := cloneEscalationRecord(orig)
	upd.State = EscalationSent
	upd.DeadlineAt = deadline
	upd.ResponseNote = strings.TrimSpace(note)
	upd.Notifications = append(upd.Notifications, EscalationNotification{
		NotificationID: notifID, RecipientRef: orig.TargetRecipientRef,
		Message: notifMsg, DeliveryStatus: nStatus, OutboxID: outboxID,
	})
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation.send", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
	})
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	s.store.outbox[obKey] = CommandOutboxRecord{
		OutboxID: outboxID, IdempotencyKey: idemKey, Kind: "escalation-notification",
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		TargetKind: string(orig.TargetKind), TargetID: orig.TargetID, EscalationID: escID,
		ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
		PayloadDigest: computeCanonicalDigest("escalation-notification", escID, notifID, orig.TargetRecipientRef, notifMsg),
		State:         obState, CreatedAt: now, UpdatedAt: now,
	}
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = orig
		delete(s.store.outbox, obKey)
		unlock()
		return EscalationRecord{}, err
	}
	unlock()
	if s.notifPort != nil {
		dispatched, dErr := dispatchEscalationNotification(ctx, s.store, s.notifPort, s.now, caller, escID, notifID, outboxID, idemKey, orig.TargetRecipientRef, notifMsg)
		if dErr != nil {
			return EscalationRecord{}, dErr
		}
		return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, dispatched)
	}
	return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, upd)
}

// AcceptEscalation marks the escalation accepted (verifying LIVE target ACL & recipient authority FIRST,
// mandatory expectedRev > 0 optimistic revision, open/fresh target, active eligibility with team-membership
// check, and unexpired deadline) and optionally transfers operational ownership ONLY on explicit acceptance
// (CAP-CMD-110, CMD-07, CMD-09, P1-3, P1-6, A07).
func (s *EscalationService) AcceptEscalation(ctx context.Context, caller CommandCallerContext, escID string, expectedRev uint64, takeOwnership bool, note string) (EscalationRecord, error) {
	if !cmdValidStrictID(escID) || expectedRev == 0 || !cmdValidFreeText(note, 500) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", escID, "CAP-CMD-110", "escalation.accept"); err != nil {
		return EscalationRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLock()
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		return EscalationRecord{}, ErrCommandNotFound
	}
	// P1-3: Enforce LIVE target-object ACL & recipient authority BEFORE state/revision/deadline checks!
	if canObj, cErr := canReadTargetLive(ctx, s.auth, caller, orig.TargetKind, orig.TargetID); cErr != nil || !canObj {
		return EscalationRecord{}, ErrCommandNotFound
	}
	if caller.ActorRef != orig.TargetRecipientRef {
		return EscalationRecord{}, ErrCommandUnauthorized
	}
	if orig.Revision != expectedRev || orig.State != EscalationSent {
		return EscalationRecord{}, ErrCommandConflict
	}
	if !orig.DeadlineAt.IsZero() && !now.Before(orig.DeadlineAt) {
		return EscalationRecord{}, fmt.Errorf("%w: escalation %s has expired past deadline", ErrCommandConflict, escID)
	}
	// P1-3 & P1-6: Load target Incident/Task unconditionally to enforce open/non-terminal state, freshness, and team membership!
	tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, orig.TargetID}
	var targetTeam string
	var origInc CommandIncidentRecord
	var origTsk CommandTaskRecord
	if orig.TargetKind == Incident {
		inc, iOK := s.store.incidents[tk]
		if !iOK {
			return EscalationRecord{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed || inc.State == IncidentResolved {
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(inc.SourceFreshness, now); fErr != nil {
			return EscalationRecord{}, fErr
		}
		origInc = inc
		targetTeam = inc.TeamRef
	} else {
		tsk, tOK := s.store.tasks[tk]
		if !tOK {
			return EscalationRecord{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			return EscalationRecord{}, ErrCommandInvariant
		}
		if _, fErr := checkFreshnessForMutation(tsk.SourceFreshness, now); fErr != nil {
			return EscalationRecord{}, fErr
		}
		origTsk = tsk
		targetTeam = tsk.TeamRef
	}
	effectiveTeam := ""
	if takeOwnership {
		effectiveTeam = targetTeam
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, effectiveTeam, takeOwnership); err != nil {
		return EscalationRecord{}, err
	}
	upd := cloneEscalationRecord(orig)
	upd.State = EscalationAccepted
	upd.ResponseNote = strings.TrimSpace(note)
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation.accept", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
	})
	var rollbackInc *CommandIncidentRecord
	var rollbackTsk *CommandTaskRecord
	if takeOwnership {
		mgrPerm := PermIncidentManage
		if orig.TargetKind == Task {
			mgrPerm = PermTaskManage
		}
		okMgr, mErr := liveHasPerm(ctx, s.auth, caller, mgrPerm)
		if mErr != nil || !okMgr {
			return EscalationRecord{}, ErrCommandUnauthorized
		}
		if orig.TargetKind == Incident {
			cp := cloneIncidentRecord(origInc)
			rollbackInc = &cp
			updInc := cloneIncidentRecord(origInc)
			updInc.OwnerRef = caller.ActorRef
			updInc.AssignmentState = "accepted"
			if err := closeAndAppendOwnershipPeriod(&updInc.OwnershipHistory, updInc.OwnerRef, updInc.TeamRef, caller.ActorRef, "CAP-CMD-110:escalation-accept", note, now); err != nil {
				return EscalationRecord{}, err
			}
			supersedePendingProposals(updInc.Proposals, "", "superseded-by-escalation-acceptance")
			updInc.Revision++
			updInc.UpdatedAt = now
			updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
				AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
				Action: "incident.ownership-transfer-from-escalation", Capability: "CAP-CMD-110", TargetKind: "incident", TargetID: orig.TargetID,
				Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
			})
			s.store.incidents[tk] = updInc
		} else {
			cp := cloneTaskRecord(origTsk)
			rollbackTsk = &cp
			updTsk := cloneTaskRecord(origTsk)
			updTsk.OwnerRef = caller.ActorRef
			updTsk.AssignmentState = "accepted"
			if err := closeAndAppendOwnershipPeriod(&updTsk.OwnershipHistory, updTsk.OwnerRef, updTsk.TeamRef, caller.ActorRef, "CAP-CMD-110:escalation-accept", note, now); err != nil {
				return EscalationRecord{}, err
			}
			supersedePendingProposals(updTsk.Proposals, "", "superseded-by-escalation-acceptance")
			updTsk.Revision++
			updTsk.UpdatedAt = now
			updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
				AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
				Action: "task.ownership-transfer-from-escalation", Capability: "CAP-CMD-110", TargetKind: "task", TargetID: orig.TargetID,
				Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
			})
			s.store.tasks[tk] = updTsk
		}
	}
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = orig
		if rollbackInc != nil {
			s.store.incidents[tk] = *rollbackInc
		}
		if rollbackTsk != nil {
			s.store.tasks[tk] = *rollbackTsk
		}
		return EscalationRecord{}, err
	}
	releaseLock()
	return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, upd)
}

// DeclineOrReturnEscalation enforces canonical transition authorities, mandatory optimistic revision
// expectedRev > 0, strict deadline checks (including blocking premature EscalationExpired!), and honest
// notification delivery (CMD-09 / A07).
func (s *EscalationService) DeclineOrReturnEscalation(ctx context.Context, caller CommandCallerContext, escID string, expectedRev uint64, targetState EscalationState, note string) (EscalationRecord, error) {
	if !cmdValidStrictID(escID) || expectedRev == 0 || !cmdValidFreeText(note, 500) ||
		(targetState != EscalationDeclined && targetState != EscalationReturnedForInfo &&
			targetState != EscalationCancelled && targetState != EscalationExpired) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, "", escID, "CAP-CMD-110", "escalation."+string(targetState)); err != nil {
		return EscalationRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		unlock()
		return EscalationRecord{}, ErrCommandNotFound
	}
	// P1-3: Uniform ErrCommandNotFound if caller cannot read underlying target!
	if canObj, cErr := canReadTargetLive(ctx, s.auth, caller, orig.TargetKind, orig.TargetID); cErr != nil || !canObj {
		unlock()
		return EscalationRecord{}, ErrCommandNotFound
	}
	mgrPerm := PermIncidentManage
	if orig.TargetKind == Task {
		mgrPerm = PermTaskManage
	}
	// P1-3: Verify caller role authority BEFORE checking revision/state/deadline!
	switch targetState {
	case EscalationDeclined:
		if caller.ActorRef != orig.TargetRecipientRef {
			unlock()
			return EscalationRecord{}, ErrCommandUnauthorized
		}
		if orig.Revision != expectedRev || orig.State != EscalationSent {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
		if !orig.DeadlineAt.IsZero() && !now.Before(orig.DeadlineAt) {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
	case EscalationReturnedForInfo:
		if caller.ActorRef != orig.TargetRecipientRef {
			unlock()
			return EscalationRecord{}, ErrCommandUnauthorized
		}
		if orig.Revision != expectedRev || (orig.State != EscalationSent && orig.State != EscalationAccepted) {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
		if orig.State == EscalationSent && !orig.DeadlineAt.IsZero() && !now.Before(orig.DeadlineAt) {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
	case EscalationCancelled:
		if caller.ActorRef != orig.InitiatedBy {
			unlock()
			return EscalationRecord{}, ErrCommandUnauthorized
		}
		if orig.Revision != expectedRev || (orig.State != EscalationDrafted && orig.State != EscalationSent && orig.State != EscalationReturnedForInfo) {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
	case EscalationExpired:
		if caller.ActorRef != orig.InitiatedBy && caller.ActorRef != orig.TargetRecipientRef {
			okMgr, mErr := liveHasPerm(ctx, s.auth, caller, mgrPerm)
			if mErr != nil || !okMgr {
				unlock()
				return EscalationRecord{}, ErrCommandUnauthorized
			}
		}
		if orig.Revision != expectedRev || orig.State != EscalationSent {
			unlock()
			return EscalationRecord{}, ErrCommandConflict
		}
		// CMD-09: EscalationExpired MUST NEVER trigger before DeadlineAt!
		if orig.DeadlineAt.IsZero() || now.Before(orig.DeadlineAt) {
			unlock()
			return EscalationRecord{}, fmt.Errorf("%w: escalation %s cannot expire before deadline", ErrCommandConflict, escID)
		}
	}
	notifRecipient := orig.InitiatedBy
	if targetState == EscalationCancelled {
		// P3-1: Cancellation notifies the recipient rather than echoing back to the initiator.
		notifRecipient = orig.TargetRecipientRef
	}
	notifID := newCommandID("enot")
	outboxID := newCommandID("outbox")
	idemKey := "notif-" + notifID
	notifMsg := fmt.Sprintf("Escalation %s %s: %s", escID, targetState, strings.TrimSpace(note))
	nStatus := "blocked-no-canonical-owner"
	obState := "blocked-no-canonical-owner"
	if s.notifPort != nil {
		nStatus = "pending-dispatch"
		obState = "pending"
	}
	upd := cloneEscalationRecord(orig)
	upd.State = targetState
	upd.ResponseNote = strings.TrimSpace(note)
	upd.Notifications = append(upd.Notifications, EscalationNotification{
		NotificationID: notifID,
		RecipientRef:   notifRecipient,
		Message:        notifMsg,
		DeliveryStatus: nStatus,
		OutboxID:       outboxID,
	})
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation." + string(targetState), Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
	})
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	s.store.outbox[obKey] = CommandOutboxRecord{
		OutboxID: outboxID, IdempotencyKey: idemKey, Kind: "escalation-notification",
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		TargetKind: string(orig.TargetKind), TargetID: orig.TargetID, EscalationID: escID,
		ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
		PayloadDigest: computeCanonicalDigest("escalation-notification", escID, notifID, notifRecipient, notifMsg),
		State:         obState, CreatedAt: now, UpdatedAt: now,
	}
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = orig
		delete(s.store.outbox, obKey)
		unlock()
		return EscalationRecord{}, err
	}
	unlock()
	if s.notifPort != nil {
		dispatched, dErr := dispatchEscalationNotification(ctx, s.store, s.notifPort, s.now, caller, escID, notifID, outboxID, idemKey, notifRecipient, notifMsg)
		if dErr != nil {
			return EscalationRecord{}, dErr
		}
		return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, dispatched)
	}
	return maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, upd)
}

// HandoffToInvestigate opens or links an Investigate Case from an EscalationInvestigate record
// using a durable 3-phase outbox that atomically links BOTH Incident and Escalation in ONE commit
// (zero split-brain) and NEVER forces EscalationAccepted unless caller is the legitimate recipient (CMD-04, CMD-09).
func (s *EscalationService) HandoffToInvestigate(ctx context.Context, caller CommandCallerContext, escID, existingCaseID, title, objective, rationale string) (EscalationRecord, CommandCaseHandoffResult, error) {
	if !cmdValidStrictID(escID) || !cmdValidFreeText(rationale, 500) ||
		(existingCaseID != "" && !cmdValidStrictID(existingCaseID)) ||
		(existingCaseID == "" && (!cmdValidFreeText(title, 200) || !cmdValidFreeText(objective, 1000))) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermIncidentManage, "", escID, "CAP-CMD-110", "escalation.handoff-investigate"); err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	reqCasePerm := PermInvestigateCaseCreate
	if existingCaseID != "" {
		reqCasePerm = PermInvestigateCaseRead
	}
	okCase, cpErr := liveHasPerm(ctx, s.auth, caller, reqCasePerm)
	if cpErr != nil || !okCase {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	if s.caseHand == nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandExternalUnavailable
	}
	trimTitle, trimObj, trimRat := strings.TrimSpace(title), strings.TrimSpace(objective), strings.TrimSpace(rationale)
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	releaseFlight, acquired := s.store.acquireOutboxFlight(caller.TenantRef, caller.EnvironmentRef, "esc-case-"+escID)
	if !acquired {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	defer releaseFlight()

	// Phase 1 (under lock): validate escalation, recipient/acceptance authority, deadline, incident state/freshness,
	// and durably persist outbox entry BEFORE external Investigate call!
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	// P1-3: Enforce LIVE target-object ACL & strict recipient authority BEFORE Type/State/Deadline checks!
	if canInc, iErr := canReadTargetLive(ctx, s.auth, caller, orig.TargetKind, orig.TargetID); iErr != nil || !canInc {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if caller.ActorRef != orig.TargetRecipientRef {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	if orig.Type != EscalationInvestigate || orig.TargetKind != Incident {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	if orig.State != EscalationSent && orig.State != EscalationAccepted {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	if orig.State == EscalationSent && !orig.DeadlineAt.IsZero() && !now.Before(orig.DeadlineAt) {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	incKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, orig.TargetID}
	incSnap, iOK := s.store.incidents[incKey]
	if !iOK {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, now); fErr != nil {
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, fErr
	}
	payloadDigest := computeCanonicalDigest("esc-investigate-case", caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, escID, orig.TargetID, existingCaseID, trimTitle, trimObj)
	idemKey := "esc-case-" + escID
	ob, obKey, foundOB := findOutboxByIdempotencyLocked(s.store, caller.TenantRef, caller.EnvironmentRef, "investigate-case-handoff", idemKey)
	if orig.LinkedCaseID != "" {
		// Already linked: conflict if different call or second handoff attempt.
		unlock()
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	var preDispatchedCaseID string
	var cachedEscCaseID string
	if foundOB {
		if ob.ActorRef != caller.ActorRef || ob.PayloadDigest != payloadDigest {
			unlock()
			return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
		}
		if ob.State == "reconciled" && ob.ExternalRef != "" {
			cachedEscCaseID = ob.ExternalRef
		} else if ob.State == "dispatched" && ob.ExternalRef != "" {
			preDispatchedCaseID = ob.ExternalRef
		}
	} else {
		ob = CommandOutboxRecord{
			OutboxID: newCommandID("outbox"), IdempotencyKey: idemKey, Kind: "investigate-case-handoff",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: string(Incident), TargetID: orig.TargetID, TargetRevision: incSnap.Revision,
			EscalationID: escID, ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
			PayloadDigest: payloadDigest, State: "pending", CreatedAt: now, UpdatedAt: now,
		}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, ob.OutboxID}
		s.store.outbox[obKey] = ob
		if err := s.store.persistLocked(); err != nil {
			delete(s.store.outbox, obKey)
			unlock()
			return EscalationRecord{}, CommandCaseHandoffResult{}, err
		}
	}
	unlock()

	if cachedEscCaseID != "" {
		if err := revalidateCaseHandoffAccess(ctx, s.auth, s.caseHand, caller, cachedEscCaseID); err != nil {
			return EscalationRecord{}, CommandCaseHandoffResult{}, err
		}
		return cloneEscalationRecord(orig), CommandCaseHandoffResult{CaseID: cachedEscCaseID, CaseOwner: "Investigate", CreatedNew: false, OutboxID: ob.OutboxID}, nil
	}

	// Phase 2 (outside lock): invoke Investigate handoff port ONLY if not already dispatched!
	var handoff CommandCaseHandoffResult
	if preDispatchedCaseID != "" {
		if err := revalidateCaseHandoffAccess(ctx, s.auth, s.caseHand, caller, preDispatchedCaseID); err != nil {
			return EscalationRecord{}, CommandCaseHandoffResult{}, err
		}
		handoff = CommandCaseHandoffResult{CaseID: preDispatchedCaseID, CaseOwner: "Investigate", CreatedNew: false, OutboxID: ob.OutboxID}
	} else {
		var err error
		handoff, err = s.caseHand.OpenOrLinkCaseFromCommand(ctx, caller, CommandCaseHandoffRequest{
			OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			IncidentID: orig.TargetID, ExistingCaseID: existingCaseID,
			Title: trimTitle, Objective: trimObj,
			Rationale: trimRat, ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
		})
		if err != nil || !cmdValidStrictID(handoff.CaseID) {
			uErr, lErr := s.store.lockAndReload(ctx)
			if lErr == nil {
				curOB := s.store.outbox[obKey]
				curOB.Attempts++
				curOB.UpdatedAt = s.now()
				if err != nil {
					curOB.LastError = err.Error()
				} else {
					curOB.LastError = "invalid case id"
				}
				s.store.outbox[obKey] = curOB
				_ = s.store.persistLocked()
				uErr()
			}
			if err != nil {
				return EscalationRecord{}, CommandCaseHandoffResult{}, err
			}
			return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvariant
		}
		handoff.CaseOwner = "Investigate"
		handoff.OutboxID = ob.OutboxID
		// Phase 2.5 (durable dispatched checkpoint): persist ExternalRef BEFORE Phase-3 domain commit!
		unlock25, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return EscalationRecord{}, CommandCaseHandoffResult{}, lErr
		}
		prevOB25 := s.store.outbox[obKey]
		dispOB := prevOB25
		dispOB.Attempts++
		dispOB.State = "dispatched"
		dispOB.ExternalRef = handoff.CaseID
		dispOB.UpdatedAt = s.now()
		s.store.outbox[obKey] = dispOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB25
			unlock25()
			return EscalationRecord{}, CommandCaseHandoffResult{}, pErr
		}
		ob = dispOB
		unlock25()
	}

	// Phase 3 (under lock): atomically update BOTH Incident AND Escalation AND Relation AND Outbox in ONE write!
	unlock3, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	unlocked3 := false
	releaseLock3 := func() {
		if !unlocked3 {
			unlocked3 = true
			unlock3()
		}
	}
	defer releaseLock3()
	now3 := s.now()
	curEsc, ok := s.store.escalations[k]
	curInc, iOK := s.store.incidents[incKey]
	prevOB3 := s.store.outbox[obKey]
	curOB := prevOB3
	curOB.ExternalRef = handoff.CaseID
	curOB.UpdatedAt = now3
	if !ok || !iOK || curEsc.Revision != orig.Revision || curEsc.LinkedCaseID != "" || curInc.State == IncidentClosed ||
		(curEsc.State != EscalationSent && curEsc.State != EscalationAccepted) {
		curOB.State = "dispatched"
		curOB.LastError = "reconcile-conflict: escalation or incident drifted during handoff"
		s.store.outbox[obKey] = curOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB3
			return EscalationRecord{}, CommandCaseHandoffResult{}, pErr
		}
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	prevRels := snapshotRelationsLocked(s.store)
	updInc := cloneIncidentRecord(curInc)
	if !cmdHasScope(updInc.LinkedCaseIDs, handoff.CaseID) {
		updInc.LinkedCaseIDs = append(updInc.LinkedCaseIDs, handoff.CaseID)
		sort.Strings(updInc.LinkedCaseIDs)
	}
	updInc.Revision++
	updInc.UpdatedAt = now3
	updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now3, ActorRef: caller.ActorRef,
		Action: "incident.link-case", Capability: "CAP-CMD-110", TargetKind: "incident", TargetID: orig.TargetID,
		Rationale: trimRat, CorrelationID: caller.CorrelationID,
	})
	updEsc := cloneEscalationRecord(curEsc)
	updEsc.LinkedCaseID = handoff.CaseID
	if curEsc.State == EscalationSent && caller.ActorRef == curEsc.TargetRecipientRef {
		updEsc.State = EscalationAccepted
	}
	updEsc.Revision++
	updEsc.UpdatedAt = now3
	updEsc.AuditTrail = append(updEsc.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now3, ActorRef: caller.ActorRef,
		Action: "escalation.handoff-investigate", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: trimRat, CorrelationID: caller.CorrelationID,
	})
	curOB.State = "reconciled"
	curOB.LastError = ""
	s.store.incidents[incKey] = updInc
	s.store.escalations[k] = updEsc
	s.store.outbox[obKey] = curOB
	addOrUpdateRelationLocked(s.store, CommandRelationRecord{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		RelationType: "incident-case", FromKind: string(Incident), FromID: orig.TargetID,
		FromVersion: fmt.Sprintf("%d", updInc.Revision), ToKind: "case", ToID: handoff.CaseID,
		ToOwner: "Investigate", Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now3,
	})
	if err := s.store.persistLocked(); err != nil {
		s.store.incidents[incKey] = curInc
		s.store.escalations[k] = curEsc
		s.store.outbox[obKey] = prevOB3
		restoreRelationsLocked(s.store, prevRels)
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	releaseLock3()
	maskedEsc, mErr := maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, updEsc)
	if mErr != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, mErr
	}
	return maskedEsc, handoff, nil
}

// SubmitGovernActionRequest prepares and hands off an Action Request to Govern's authoritative boundary
// via durable 3-phase outbox, verifying deadline & recipient acceptance authority, NEVER fabricating
// Govern receipts or local decisions (CAP-CMD-110, CMD-03, CMD-04, CMD-09).
func (s *EscalationService) SubmitGovernActionRequest(ctx context.Context, caller CommandCallerContext, escID, proposedAction, targetScope, rationale string) (EscalationRecord, GovernActionRequestReceipt, error) {
	if !cmdValidStrictID(escID) || !cmdValidStrictID(proposedAction) || !cmdValidFreeText(targetScope, 256) || !cmdValidFreeText(rationale, 500) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermGovernActionRequestCreate, "", escID, "CAP-CMD-110", "escalation.submit-govern-action-request"); err != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	trimScope, trimRat := strings.TrimSpace(targetScope), strings.TrimSpace(rationale)
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	releaseFlight, acquired := s.store.acquireOutboxFlight(caller.TenantRef, caller.EnvironmentRef, "esc-gov-"+escID)
	if !acquired {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	defer releaseFlight()

	// Phase 1 (under lock): verify escalation, deadline, recipient authority, incident freshness, and persist outbox!
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	// P1-3: Enforce LIVE target-object ACL & strict recipient authority BEFORE Type/State/Deadline checks!
	if canInc, iErr := canReadTargetLive(ctx, s.auth, caller, orig.TargetKind, orig.TargetID); iErr != nil || !canInc {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if caller.ActorRef != orig.TargetRecipientRef {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandUnauthorized
	}
	if orig.Type != EscalationGovern || orig.TargetKind != Incident {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if orig.GovernActionReqID != "" || (orig.State != EscalationSent && orig.State != EscalationAccepted) {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	if orig.State == EscalationSent && !orig.DeadlineAt.IsZero() && !now.Before(orig.DeadlineAt) {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	incSnap, iOK := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, orig.TargetID}]
	if !iOK {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, now); fErr != nil {
		unlock()
		return EscalationRecord{}, GovernActionRequestReceipt{}, fErr
	}
	payloadDigest := computeCanonicalDigest("esc-govern-action", caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, escID, orig.TargetID, proposedAction, trimScope)
	idemKey := "esc-gov-" + escID
	ob, obKey, foundOB := findOutboxByIdempotencyLocked(s.store, caller.TenantRef, caller.EnvironmentRef, "govern-action-request", idemKey)
	var preDispatchedARID string
	if foundOB {
		if ob.ActorRef != caller.ActorRef || ob.PayloadDigest != payloadDigest {
			unlock()
			return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
		}
		if ob.State == "dispatched" && ob.ExternalRef != "" {
			preDispatchedARID = ob.ExternalRef
		}
	} else {
		initState := "pending"
		if s.governPort == nil {
			initState = "blocked-no-canonical-owner"
		}
		ob = CommandOutboxRecord{
			OutboxID: newCommandID("outbox"), IdempotencyKey: idemKey, Kind: "govern-action-request",
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: string(Incident), TargetID: orig.TargetID, TargetRevision: incSnap.Revision,
			EscalationID: escID, ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
			PayloadDigest: payloadDigest, State: initState, CreatedAt: now, UpdatedAt: now,
		}
		obKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, ob.OutboxID}
		s.store.outbox[obKey] = ob
		if err := s.store.persistLocked(); err != nil {
			delete(s.store.outbox, obKey)
			unlock()
			return EscalationRecord{}, GovernActionRequestReceipt{}, err
		}
	}
	unlock()

	if s.governPort == nil && preDispatchedARID == "" {
		return EscalationRecord{}, GovernActionRequestReceipt{
			State: "blocked-no-canonical-owner", DecisionCreated: false, ExecutionTriggered: false,
			AuthoritativeOwnerConfirmed: false, OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
		}, ErrCommandExternalUnavailable
	}

	// Phase 2 (outside lock): call authoritative Govern port ONLY if not already dispatched!
	var receipt GovernActionRequestReceipt
	if preDispatchedARID != "" {
		receipt = GovernActionRequestReceipt{
			ActionRequestID: preDispatchedARID, State: "pending-govern-decision",
			DecisionCreated: false, ExecutionTriggered: false,
			AuthoritativeOwnerConfirmed: true, OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
		}
	} else {
		var p2Err error
		receipt, p2Err = s.governPort.SubmitActionRequest(ctx, caller, CommandActionRequestInput{
			OutboxID: ob.OutboxID, IdempotencyKey: ob.IdempotencyKey,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, IncidentID: orig.TargetID,
			EscalationID: escID, ProposedAction: proposedAction, TargetScope: trimScope,
			Rationale: trimRat, RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
		})
		receipt.OutboxID = ob.OutboxID
		receipt.IdempotencyKey = ob.IdempotencyKey
		if receipt.DecisionCreated || receipt.ExecutionTriggered {
			return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandGovernBoundary
		}
		if p2Err != nil || !receipt.AuthoritativeOwnerConfirmed || !cmdValidStrictID(receipt.ActionRequestID) {
			uErr, lErr := s.store.lockAndReload(ctx)
			if lErr == nil {
				curOB := s.store.outbox[obKey]
				curOB.Attempts++
				curOB.UpdatedAt = s.now()
				if p2Err != nil {
					if receipt.State == "blocked-no-canonical-owner" {
						curOB.State = "blocked-no-canonical-owner"
					} else {
						curOB.State = "unavailable"
					}
					curOB.LastError = p2Err.Error()
				} else {
					curOB.State = "blocked-no-canonical-owner"
					curOB.LastError = "govern receipt lacks authoritative owner confirmation"
				}
				s.store.outbox[obKey] = curOB
				_ = s.store.persistLocked()
				uErr()
			}
			if p2Err != nil {
				return EscalationRecord{}, receipt, p2Err
			}
			return EscalationRecord{}, receipt, ErrCommandExternalUnavailable
		}
		// Phase 2.5 (durable dispatched checkpoint): record ActionRequestID BEFORE Phase-3 Escalation update!
		unlock25, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return EscalationRecord{}, GovernActionRequestReceipt{}, lErr
		}
		prevOB25 := s.store.outbox[obKey]
		dispOB := prevOB25
		dispOB.Attempts++
		dispOB.State = "dispatched"
		dispOB.ExternalRef = receipt.ActionRequestID
		dispOB.UpdatedAt = s.now()
		s.store.outbox[obKey] = dispOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB25
			unlock25()
			return EscalationRecord{}, GovernActionRequestReceipt{}, pErr
		}
		ob = dispOB
		unlock25()
	}

	// Phase 3 (under lock): atomically reconcile Escalation + Outbox.
	unlock3, lErr := s.store.lockAndReload(ctx)
	if lErr != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, lErr
	}
	unlocked3 := false
	releaseLock3 := func() {
		if !unlocked3 {
			unlocked3 = true
			unlock3()
		}
	}
	defer releaseLock3()
	now3 := s.now()
	prevOB3 := s.store.outbox[obKey]
	curOB := prevOB3
	curOB.UpdatedAt = now3
	cur, ok := s.store.escalations[k]
	curOB.ExternalRef = receipt.ActionRequestID
	if !ok || cur.Revision != orig.Revision || cur.GovernActionReqID != "" || (cur.State != EscalationSent && cur.State != EscalationAccepted) {
		curOB.State = "dispatched"
		curOB.LastError = "reconcile-conflict: escalation drifted during govern submission"
		s.store.outbox[obKey] = curOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB3
			return EscalationRecord{}, GovernActionRequestReceipt{}, pErr
		}
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	upd := cloneEscalationRecord(cur)
	upd.GovernActionReqID = receipt.ActionRequestID
	upd.LocalDecisionMade = false
	upd.LocalActionExecuted = false
	if cur.State == EscalationSent && caller.ActorRef == cur.TargetRecipientRef {
		upd.State = EscalationAccepted
	}
	upd.Revision++
	upd.UpdatedAt = now3
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now3, ActorRef: caller.ActorRef,
		Action: "escalation.submit-govern-action-request", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: trimRat, CorrelationID: caller.CorrelationID,
	})
	curOB.State = "reconciled"
	curOB.LastError = ""
	s.store.escalations[k] = cloneEscalationRecord(upd)
	s.store.outbox[obKey] = curOB
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = cur
		s.store.outbox[obKey] = prevOB3
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	releaseLock3()
	maskedEsc, mErr := maskEscalationRecordLive(ctx, s.auth, s.effectiveCaseReadPort(), caller, upd)
	if mErr != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, mErr
	}
	return maskedEsc, receipt, nil
}
