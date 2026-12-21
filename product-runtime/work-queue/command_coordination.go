package workqueue

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------
// Cross-Domain Authoritative Ports (Investigate, Govern, Shared Export)
// -------------------------------------------------------------------------

type CommandCaseHandoffRequest struct {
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
}

// InvestigateCaseHandoffPort is the authoritative Investigate boundary for opening or linking Cases.
// Cases ALWAYS remain Investigate-owned (CAP-CMD-106 / CAP-CMD-110).
type InvestigateCaseHandoffPort interface {
	OpenOrLinkCaseFromCommand(ctx context.Context, caller CommandCallerContext, req CommandCaseHandoffRequest) (CommandCaseHandoffResult, error)
}

type CommandActionRequestInput struct {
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
	ActionRequestID    string    `json:"action_request_id"`
	State              string    `json:"state"`               // "pending-govern-decision"
	DecisionCreated    bool      `json:"decision_created"`    // Always false in Command
	ExecutionTriggered bool      `json:"execution_triggered"` // Always false in Command
	ReceivedAt         time.Time `json:"received_at"`
}

// GovernActionRequestPort is the minimal authoritative Govern boundary for Action Requests.
// Command NEVER creates a Decision, Response Run, or Result locally (CAP-CMD-106 / CAP-CMD-110).
type GovernActionRequestPort interface {
	SubmitActionRequest(ctx context.Context, caller CommandCallerContext, req CommandActionRequestInput) (GovernActionRequestReceipt, error)
}

type CommandExportRequest struct {
	TenantRef      string   `json:"tenant_ref"`
	EnvironmentRef string   `json:"environment_ref"`
	Format         string   `json:"format"` // "json" or "csv"
	ItemRefs       []string `json:"item_refs"`
	Rationale      string   `json:"rationale"`
	RequestedBy    string   `json:"requested_by"`
	CorrelationID  string   `json:"correlation_id,omitempty"`
}

type CommandExportReceipt struct {
	ExportJobID       string    `json:"export_job_id"`
	OwnerModule       string    `json:"owner_module"` // "Shared"
	ExportEngineOwned bool      `json:"export_engine_owned"`
	ItemCount         int       `json:"item_count"`
	QueuedAt          time.Time `json:"queued_at"`
}

// SharedExportPort delegates bulk export preparation to Shared Capabilities without embedding a local export engine.
type SharedExportPort interface {
	PrepareExportJob(ctx context.Context, caller CommandCallerContext, req CommandExportRequest) (CommandExportReceipt, error)
}

// -------------------------------------------------------------------------
// CAP-CMD-106: IncidentService (Alerts, Dedup, 11 States, Cases, Govern Boundary)
// -------------------------------------------------------------------------

type IncidentService struct {
	store      *FileCommandStore
	policy     CommandClass2PolicyPort
	caseHand   InvestigateCaseHandoffPort
	governPort GovernActionRequestPort
	now        func() time.Time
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
	if err := authorizeCommandMutation(ctx, s.policy, caller, perm, "CAP-CMD-106", "alert.ingest", id); err != nil {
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
	if req.SourceFreshness != nil {
		if _, fErr := sourceFreshness(req.SourceFreshness, s.now()); fErr != nil {
			return CreateIncidentResult{}, ErrCommandInvalidInput
		}
	}
	if len(req.AlertIDs) > 0 && !cmdHasPerm(caller.Permissions, PermAlertRead) && !cmdHasPerm(caller.Permissions, PermSignalRead) {
		return CreateIncidentResult{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermIncidentManage, "CAP-CMD-106", "incident.create", id); err != nil {
		return CreateIncidentResult{}, err
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CreateIncidentResult{}, err
	}
	defer unlock()
	now := s.now()
	ts := now.UTC().Format(time.RFC3339Nano)

	// Verify every referenced Alert/Signal exists in the same tenant/environment and caller holds matching read permission.
	var srcSev, srcConf *Dimension
	alertIDs := make([]string, 0, len(req.AlertIDs))
	seenAl := make(map[string]bool, len(req.AlertIDs))
	for _, aid := range req.AlertIDs {
		al, ok := s.store.alerts[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, aid}]
		if !ok {
			return CreateIncidentResult{}, ErrCommandNotFound
		}
		if (al.Kind == "alert" && !cmdHasPerm(caller.Permissions, PermAlertRead)) ||
			(al.Kind == "signal" && !cmdHasPerm(caller.Permissions, PermSignalRead)) {
			return CreateIncidentResult{}, ErrCommandUnauthorized
		}
		if !seenAl[aid] {
			seenAl[aid] = true
			alertIDs = append(alertIDs, aid)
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
			dk := cmdScopedKey{existing.TenantRef, existing.EnvironmentRef, existing.IncidentID}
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
			if err := s.store.persistLocked(); err != nil {
				s.store.incidents[dk] = existing
				return CreateIncidentResult{}, err
			}
			return CreateIncidentResult{Incident: cloneIncidentRecord(upd), Deduplicated: true}, nil
		}
	}

	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	if _, exists := s.store.incidents[k]; exists {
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
		Factors:         factors,
		SourceFreshness: cloneSourceFreshness(req.SourceFreshness),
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
	s.store.incidents[k] = cloneIncidentRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.incidents, k)
		return CreateIncidentResult{}, err
	}
	return CreateIncidentResult{Incident: cloneIncidentRecord(rec), Deduplicated: false}, nil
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
	if !cmdValidStrictID(req.IncidentID) || !req.TargetState.IsValid() || !cmdValidFreeText(req.Rationale, 500) ||
		!cmdValidOptionalText(req.NextAction, 256) ||
		(req.DuplicateOfID != "" && (!cmdValidStrictID(req.DuplicateOfID) || req.TargetState != IncidentClosed)) {
		return CommandIncidentRecord{}, ErrCommandInvalidInput
	}
	if req.NextActionDueAt != "" && (req.NextAction == "" || !cmdValidRFC3339(req.NextActionDueAt)) {
		return CommandIncidentRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermIncidentManage, "CAP-CMD-106", "incident.transition:"+string(req.TargetState), req.IncidentID); err != nil {
		return CommandIncidentRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.IncidentID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandIncidentRecord{}, err
	}
	defer unlock()
	now := s.now()
	orig, ok := s.store.incidents[k]
	if !ok {
		return CommandIncidentRecord{}, ErrCommandNotFound
	}
	if req.ExpectedRevision != 0 && orig.Revision != req.ExpectedRevision {
		return CommandIncidentRecord{}, ErrCommandConflict
	}
	if orig.State == IncidentClosed && req.TargetState != IncidentReopened {
		return CommandIncidentRecord{}, fmt.Errorf("%w: closed Incident must transition to reopened first", ErrCommandInvariant)
	}
	if req.TargetState == IncidentReopened && orig.State != IncidentClosed && orig.State != IncidentResolved {
		return CommandIncidentRecord{}, fmt.Errorf("%w: only closed/resolved Incident can reopen", ErrCommandInvariant)
	}
	if req.DuplicateOfID != "" {
		if req.DuplicateOfID == req.IncidentID {
			return CommandIncidentRecord{}, ErrCommandInvalidInput
		}
		dupTarget, dupOK := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.DuplicateOfID}]
		if !dupOK {
			return CommandIncidentRecord{}, ErrCommandNotFound
		}
		if dupTarget.DuplicateOfID != "" {
			return CommandIncidentRecord{}, fmt.Errorf("%w: cannot mark duplicate of an already-duplicate incident", ErrCommandInvariant)
		}
	}
	upd := cloneIncidentRecord(orig)
	upd.PriorState = orig.State
	upd.State = req.TargetState
	if req.TargetState == IncidentClosed {
		upd.CloseReason = strings.TrimSpace(req.Rationale)
		if req.DuplicateOfID != "" {
			upd.DuplicateOfID = req.DuplicateOfID
		}
	} else if req.TargetState == IncidentReopened {
		upd.ReopenReason = strings.TrimSpace(req.Rationale)
		upd.DuplicateOfID = ""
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
		return CommandIncidentRecord{}, err
	}
	return cloneIncidentRecord(upd), nil
}

// UpdateSourceFreshness sets host-owned CAP-CMD-109 freshness metadata on an Incident or Task.
func (s *IncidentService) UpdateSourceFreshness(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, fresh SourceFreshness, rationale string) error {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if _, fErr := sourceFreshness(&fresh, s.now()); fErr != nil {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-109", "freshness.update", targetID); err != nil {
		return err
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	return asgn.mutateTarget(ctx, caller, kind, targetID, 0, "freshness.update", "CAP-CMD-109", rationale,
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

// OpenOrLinkInvestigateCase hands off an Incident to Investigate to open or link a Case (multi-Case supported).
// Investigate remains the authoritative Case owner (CAP-CMD-106).
func (s *IncidentService) OpenOrLinkInvestigateCase(ctx context.Context, caller CommandCallerContext, incidentID, existingCaseID, title, objective, rationale string) (CommandCaseHandoffResult, error) {
	if !cmdValidStrictID(incidentID) || !cmdValidFreeText(rationale, 500) ||
		(existingCaseID != "" && !cmdValidStrictID(existingCaseID)) ||
		(existingCaseID == "" && (!cmdValidFreeText(title, 200) || !cmdValidFreeText(objective, 1000))) {
		return CommandCaseHandoffResult{}, ErrCommandInvalidInput
	}
	reqPerm := PermInvestigateCaseCreate
	if existingCaseID != "" {
		reqPerm = PermInvestigateCaseRead
	}
	if !cmdHasPerm(caller.Permissions, reqPerm) {
		return CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermIncidentManage, "CAP-CMD-106", "incident.handoff-investigate-case", incidentID); err != nil {
		return CommandCaseHandoffResult{}, err
	}
	if s.caseHand == nil {
		return CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	incSnap, ok := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, incidentID)
	if !ok {
		return CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		return CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	// Call Investigate handoff port OUTSIDE store lock!
	res, err := s.caseHand.OpenOrLinkCaseFromCommand(ctx, caller, CommandCaseHandoffRequest{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		IncidentID: incidentID, ExistingCaseID: existingCaseID,
		Title: strings.TrimSpace(title), Objective: strings.TrimSpace(objective),
		Rationale: strings.TrimSpace(rationale), ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
	if err != nil || !cmdValidStrictID(res.CaseID) {
		if err != nil {
			return CommandCaseHandoffResult{}, err
		}
		return CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	res.CaseOwner = "Investigate"
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	if err := asgn.mutateTarget(ctx, caller, Incident, incidentID, incSnap.Revision, "incident.link-case", "CAP-CMD-106", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			for _, cid := range inc.LinkedCaseIDs {
				if cid == res.CaseID {
					return nil
				}
			}
			inc.LinkedCaseIDs = append(inc.LinkedCaseIDs, res.CaseID)
			sort.Strings(inc.LinkedCaseIDs)
			return nil
		}, nil); err != nil {
		return CommandCaseHandoffResult{}, err
	}
	return res, nil
}

// LinkGovernResultRef attaches a read-only Govern Result reference to an Incident without mutating Govern.
func (s *IncidentService) LinkGovernResultRef(ctx context.Context, caller CommandCallerContext, incidentID, resultID, rationale string) error {
	if !cmdValidStrictID(incidentID) || !cmdValidStrictID(resultID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if !cmdHasPerm(caller.Permissions, PermGovernResultRead) {
		return ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermIncidentManage, "CAP-CMD-106", "incident.link-govern-result", incidentID); err != nil {
		return err
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	return asgn.mutateTarget(ctx, caller, Incident, incidentID, 0, "incident.link-govern-result", "CAP-CMD-106", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			for _, rid := range inc.LinkedResultIDs {
				if rid == resultID {
					return nil
				}
			}
			inc.LinkedResultIDs = append(inc.LinkedResultIDs, resultID)
			sort.Strings(inc.LinkedResultIDs)
			return nil
		}, nil)
}

// SubmitActionRequest delegates an Incident Action Request to Govern's authoritative boundary.
// Blocks unsafe mutations if Incident freshness is stale/unavailable (CAP-CMD-109) and NEVER executes locally.
func (s *IncidentService) SubmitActionRequest(ctx context.Context, caller CommandCallerContext, incidentID, proposedAction, targetScope, rationale string) (GovernActionRequestReceipt, error) {
	if !cmdValidStrictID(incidentID) || !cmdValidStrictID(proposedAction) || !cmdValidFreeText(targetScope, 256) || !cmdValidFreeText(rationale, 500) {
		return GovernActionRequestReceipt{}, ErrCommandInvalidInput
	}
	if !cmdHasPerm(caller.Permissions, PermIncidentRead) {
		return GovernActionRequestReceipt{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermGovernActionRequestCreate, "CAP-CMD-106", "incident.submit-action-request", incidentID); err != nil {
		return GovernActionRequestReceipt{}, err
	}
	if s.governPort == nil {
		return GovernActionRequestReceipt{}, ErrCommandGovernBoundary
	}
	incSnap, ok := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, incidentID)
	if !ok {
		return GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		return GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, s.now()); fErr != nil {
		return GovernActionRequestReceipt{}, fErr
	}
	receipt, err := s.governPort.SubmitActionRequest(ctx, caller, CommandActionRequestInput{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, IncidentID: incidentID,
		ProposedAction: proposedAction, TargetScope: strings.TrimSpace(targetScope),
		Rationale: strings.TrimSpace(rationale), RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
	if err != nil {
		return GovernActionRequestReceipt{}, err
	}
	if receipt.DecisionCreated || receipt.ExecutionTriggered || !cmdValidStrictID(receipt.ActionRequestID) {
		return GovernActionRequestReceipt{}, ErrCommandGovernBoundary
	}
	return receipt, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-107: TaskService (Mandatory ExpectedResult, Acyclic Deps, Non-Mutating Close)
// -------------------------------------------------------------------------

type TaskService struct {
	store  *FileCommandStore
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewTaskService(store *FileCommandStore, policy CommandClass2PolicyPort) (*TaskService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &TaskService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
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
		(req.IncidentID != "" && !cmdValidStrictID(req.IncidentID)) ||
		(req.SourceKind == "incident" && req.IncidentID != "" && req.SourceID != req.IncidentID) ||
		(req.ResultID != "" && !cmdValidStrictID(req.ResultID)) ||
		(req.OwnerRef != "" && !cmdValidStrictID(req.OwnerRef)) ||
		(req.Priority != "" && !cmdValidBoundedID(req.Priority, 64)) ||
		(req.DueAt != "" && !cmdValidRFC3339(req.DueAt)) ||
		!cmdValidOptionalText(req.Rationale, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if req.SourceFreshness != nil {
		if _, fErr := sourceFreshness(req.SourceFreshness, s.now()); fErr != nil {
			return CommandTaskRecord{}, ErrCommandInvalidInput
		}
	}
	// CAP-CMD-107 §21: verify source-read permission alongside perm.command.task.manage before touching store.
	if (req.SourceKind == "incident" || req.IncidentID != "") && !cmdHasPerm(caller.Permissions, PermIncidentRead) {
		return CommandTaskRecord{}, ErrCommandUnauthorized
	}
	if req.SourceKind == "alert" && !cmdHasPerm(caller.Permissions, PermAlertRead) && !cmdHasPerm(caller.Permissions, PermSignalRead) {
		return CommandTaskRecord{}, ErrCommandUnauthorized
	}
	if (req.SourceKind == "result" || req.ResultID != "") && !cmdHasPerm(caller.Permissions, PermGovernResultRead) {
		return CommandTaskRecord{}, ErrCommandUnauthorized
	}
	if req.SourceKind == "sla" && !cmdHasPerm(caller.Permissions, PermSettingsTenantRead) {
		return CommandTaskRecord{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermTaskManage, "CAP-CMD-107", "task.create", id); err != nil {
		return CommandTaskRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	defer unlock()
	now := s.now()
	ts := now.UTC().Format(time.RFC3339Nano)
	if _, exists := s.store.tasks[k]; exists {
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if req.SourceKind == "incident" {
		if srcInc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]; !ok {
			return CommandTaskRecord{}, ErrCommandNotFound
		} else if srcInc.State == IncidentClosed {
			return CommandTaskRecord{}, ErrCommandInvariant
		}
	} else if req.SourceKind == "alert" {
		srcAl, ok := s.store.alerts[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.SourceID}]
		if !ok {
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if (srcAl.Kind == "alert" && !cmdHasPerm(caller.Permissions, PermAlertRead)) ||
			(srcAl.Kind == "signal" && !cmdHasPerm(caller.Permissions, PermSignalRead)) {
			return CommandTaskRecord{}, ErrCommandUnauthorized
		}
	}
	var origInc *CommandIncidentRecord
	var incKey cmdScopedKey
	if req.IncidentID != "" {
		incKey = cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.IncidentID}
		inc, ok := s.store.incidents[incKey]
		if !ok {
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			return CommandTaskRecord{}, ErrCommandInvariant
		}
		cp := cloneIncidentRecord(inc)
		origInc = &cp
		updInc := cloneIncidentRecord(inc)
		updInc.LinkedTaskIDs = append(updInc.LinkedTaskIDs, id)
		sort.Strings(updInc.LinkedTaskIDs)
		updInc.Revision++
		updInc.UpdatedAt = now
		updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "incident.link-task", Capability: "CAP-CMD-107", TargetKind: "incident", TargetID: req.IncidentID,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[incKey] = updInc
	}
	factors := AuthorizedFactors{}
	if req.Priority != "" {
		factors.Priority = &Dimension{Value: req.Priority, Source: "command:" + caller.ActorRef, ObservedAt: ts}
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
		IncidentID:        req.IncidentID,
		ResultID:          req.ResultID,
		ImprovementAction: req.ImprovementAction,
		OwnerRef:          req.OwnerRef,
		Priority:          req.Priority,
		Factors:           factors,
		DueAt:             req.DueAt,
		SourceFreshness:   cloneSourceFreshness(req.SourceFreshness),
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
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.tasks, k)
		if origInc != nil {
			s.store.incidents[incKey] = *origInc
		}
		return CommandTaskRecord{}, err
	}
	return cloneTaskRecord(rec), nil
}

// AddDependency adds a directed Task dependency while strictly forbidding cycles via DFS.
func (s *TaskService) AddDependency(ctx context.Context, caller CommandCallerContext, taskID, dependsOnTaskID, rationale string) (CommandTaskRecord, error) {
	if !cmdValidStrictID(taskID) || !cmdValidStrictID(dependsOnTaskID) || taskID == dependsOnTaskID || !cmdValidFreeText(rationale, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermTaskManage, "CAP-CMD-107", "task.add-dependency", taskID); err != nil {
		return CommandTaskRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	defer unlock()
	now := s.now()
	orig, ok := s.store.tasks[k]
	if !ok {
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	if orig.State.IsTerminal() {
		return CommandTaskRecord{}, ErrCommandInvariant
	}
	if _, depOK := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, dependsOnTaskID}]; !depOK {
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	// Cycle check: DFS from dependsOnTaskID must NOT reach taskID!
	visited := map[string]bool{}
	stack := []string{dependsOnTaskID}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if cur == taskID {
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
			return cloneTaskRecord(orig), nil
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
	if err := s.store.persistLocked(); err != nil {
		s.store.tasks[k] = orig
		return CommandTaskRecord{}, err
	}
	return cloneTaskRecord(upd), nil
}

func (s *TaskService) TransitionTask(ctx context.Context, caller CommandCallerContext, taskID string, expectedRev uint64, target TaskState, blockerReason, rationale string) (CommandTaskRecord, error) {
	if !cmdValidStrictID(taskID) || !cmdValidFreeText(rationale, 500) || !target.IsValid() ||
		target.IsTerminal() || (target == TaskBlocked && !cmdValidFreeText(blockerReason, 500)) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermTaskManage, "CAP-CMD-107", "task.transition:"+string(target), taskID); err != nil {
		return CommandTaskRecord{}, err
	}
	// CAP-CMD-107 §12/§14: TaskReopened is strictly for reopening a terminal (done/cancelled) Task with rationale.
	if target == TaskReopened {
		k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
		unlock, err := s.store.lockAndReload(ctx)
		if err != nil {
			return CommandTaskRecord{}, err
		}
		defer unlock()
		now := s.now()
		orig, ok := s.store.tasks[k]
		if !ok {
			return CommandTaskRecord{}, ErrCommandNotFound
		}
		if !orig.State.IsTerminal() {
			return CommandTaskRecord{}, fmt.Errorf("%w: only done or cancelled Task can be reopened", ErrCommandInvariant)
		}
		if expectedRev != 0 && orig.Revision != expectedRev {
			return CommandTaskRecord{}, ErrCommandConflict
		}
		upd := cloneTaskRecord(orig)
		upd.State = TaskReopened
		upd.ReopenReason = strings.TrimSpace(rationale)
		upd.BlockerReason = ""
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
			return CommandTaskRecord{}, err
		}
		return cloneTaskRecord(upd), nil
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	if err := asgn.mutateTarget(ctx, caller, Task, taskID, expectedRev, "task.transition:"+string(target), "CAP-CMD-107", rationale, nil,
		func(tsk *CommandTaskRecord, _ time.Time) error {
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
	updated, ok := s.store.GetTask(caller.TenantRef, caller.EnvironmentRef, taskID)
	if !ok {
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	return updated, nil
}

type CloseTaskRequest struct {
	TaskID           string
	ExpectedRevision uint64
	TerminalState    TaskState // TaskDone or TaskCancelled
	Outcome          string    // Mandatory per CAP-CMD-107
	CloseReason      string    // Mandatory per CAP-CMD-107
}

// CloseTask closes a Task with mandatory Outcome & CloseReason, checking incomplete dependencies
// for completion, and GUARANTEES the source Incident/Alert/Result is NEVER silently mutated (CAP-CMD-107).
func (s *TaskService) CloseTask(ctx context.Context, caller CommandCallerContext, req CloseTaskRequest) (CommandTaskRecord, error) {
	if !cmdValidStrictID(req.TaskID) || !req.TerminalState.IsTerminal() ||
		!cmdValidFreeText(req.Outcome, 500) || !cmdValidFreeText(req.CloseReason, 500) {
		return CommandTaskRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermTaskManage, "CAP-CMD-107", "task.close:"+string(req.TerminalState), req.TaskID); err != nil {
		return CommandTaskRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TaskID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandTaskRecord{}, err
	}
	defer unlock()
	now := s.now()
	orig, ok := s.store.tasks[k]
	if !ok {
		return CommandTaskRecord{}, ErrCommandNotFound
	}
	if orig.State.IsTerminal() {
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if req.ExpectedRevision != 0 && orig.Revision != req.ExpectedRevision {
		return CommandTaskRecord{}, ErrCommandConflict
	}
	if req.TerminalState == TaskDone {
		for _, depID := range orig.DependsOnTaskIDs {
			dep, depOK := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, depID}]
			if !depOK || dep.State != TaskDone {
				return CommandTaskRecord{}, fmt.Errorf("%w: dependency task %s is not done", ErrCommandInvariant, depID)
			}
		}
	}
	upd := cloneTaskRecord(orig)
	upd.State = req.TerminalState
	upd.Outcome = strings.TrimSpace(req.Outcome)
	upd.CloseReason = strings.TrimSpace(req.CloseReason)
	upd.BlockerReason = ""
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
	if err := s.store.persistLocked(); err != nil {
		s.store.tasks[k] = orig
		return CommandTaskRecord{}, err
	}
	return cloneTaskRecord(upd), nil
}

// -------------------------------------------------------------------------
// CAP-CMD-108: BulkService (Mandatory Preview, Live Per-Item ACL, Partial Retry, Export)
// -------------------------------------------------------------------------

type BulkActionType string

const (
	BulkAssign         BulkActionType = "assign"
	BulkUpdatePriority BulkActionType = "update-priority"
)

func (a BulkActionType) IsValid() bool {
	return a == BulkAssign || a == BulkUpdatePriority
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
	PreviewID      string                 `json:"preview_id"`
	TenantRef      string                 `json:"tenant_ref"`
	EnvironmentRef string                 `json:"environment_ref"`
	ActorRef       string                 `json:"actor_ref"`
	Action         BulkActionType         `json:"action"`
	Value          string                 `json:"value"`
	CandidateCount int                    `json:"candidate_count"`
	Included       []BulkPreviewDiff      `json:"included"`
	Excluded       []BulkPreviewExclusion `json:"excluded"`
	CreatedAt      time.Time              `json:"created_at"`
	ExpiresAt      time.Time              `json:"expires_at"`
	Consumed       bool                   `json:"-"`
}

type BulkService struct {
	store      *FileCommandStore
	auth       CommandAccessAuthorizer
	policy     CommandClass2PolicyPort
	exportPort SharedExportPort
	now        func() time.Time
	mu         sync.Mutex
	previews   map[string]BulkPreview
}

func NewBulkService(store *FileCommandStore, auth CommandAccessAuthorizer, policy CommandClass2PolicyPort, exportPort SharedExportPort) (*BulkService, error) {
	if store == nil || auth == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &BulkService{
		store: store, auth: auth, policy: policy, exportPort: exportPort,
		now:      func() time.Time { return time.Now().UTC() },
		previews: make(map[string]BulkPreview),
	}, nil
}

func cloneBulkPreview(p BulkPreview) BulkPreview {
	cp := p
	cp.Included = append([]BulkPreviewDiff(nil), p.Included...)
	cp.Excluded = append([]BulkPreviewExclusion(nil), p.Excluded...)
	return cp
}

func (s *BulkService) hasLivePerm(ctx context.Context, caller CommandCallerContext, perm string) bool {
	if !cmdHasPerm(caller.Permissions, perm) {
		return false
	}
	ok, err := s.auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, perm)
	return err == nil && ok
}

func (s *BulkService) canReadLive(ctx context.Context, caller CommandCallerContext, kind Kind, id string) bool {
	readPerm := PermIncidentRead
	if kind == Task {
		readPerm = PermCommandRead
	}
	if !s.hasLivePerm(ctx, caller, readPerm) {
		return false
	}
	canRead, err := s.auth.CanReadObject(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, kind, id)
	return err == nil && canRead
}

func (s *BulkService) canMutateLive(ctx context.Context, caller CommandCallerContext, action BulkActionType, kind Kind) bool {
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return false
	}
	if action == BulkAssign {
		perm := PermIncidentManage
		if kind == Task {
			perm = PermTaskManage
		}
		return s.hasLivePerm(ctx, caller, perm)
	}
	return true
}

// PreviewBulkAction computes a mandatory CAP-CMD-108 preview (scope, count, inclusions, exclusions, diffs)
// without performing any mutations.
func (s *BulkService) PreviewBulkAction(ctx context.Context, caller CommandCallerContext, action BulkActionType, value string, targets []BulkTarget) (BulkPreview, error) {
	if ctx == nil || ctx.Err() != nil {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	if _, err := cmdValidateCaller(caller); err != nil {
		return BulkPreview{}, err
	}
	if caller.MSSPAggregatedView {
		return BulkPreview{}, ErrCommandMSSPReadOnly
	}
	valOK := cmdValidStrictID(value)
	if action == BulkUpdatePriority {
		valOK = cmdValidBoundedID(value, 64)
	}
	if !action.IsValid() || !valOK || len(targets) == 0 || len(targets) > 100 {
		return BulkPreview{}, ErrCommandInvalidInput
	}
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	now := s.now()
	prev := BulkPreview{
		PreviewID:      newCommandID("bprev"),
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		ActorRef:       caller.ActorRef,
		Action:         action,
		Value:          value,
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
			if inc.State == IncidentClosed {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "terminal-state"})
				continue
			}
			if _, fErr := checkFreshnessForMutation(inc.SourceFreshness, now); fErr != nil {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "stale-source"})
				continue
			}
			before, field := inc.OwnerRef, "owner"
			if action == BulkUpdatePriority {
				field = "priority"
				if inc.Factors.Priority != nil {
					before = inc.Factors.Priority.Value
				} else {
					before = ""
				}
			}
			prev.Included = append(prev.Included, BulkPreviewDiff{
				Kind: t.Kind, ID: t.ID, ExpectedRevision: inc.Revision, Field: field, BeforeValue: before, AfterValue: value,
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
			if _, fErr := checkFreshnessForMutation(tsk.SourceFreshness, now); fErr != nil {
				prev.Excluded = append(prev.Excluded, BulkPreviewExclusion{Kind: t.Kind, ID: t.ID, Reason: "stale-source"})
				continue
			}
			before, field := tsk.OwnerRef, "owner"
			if action == BulkUpdatePriority {
				field, before = "priority", tsk.Priority
			}
			prev.Included = append(prev.Included, BulkPreviewDiff{
				Kind: t.Kind, ID: t.ID, ExpectedRevision: tsk.Revision, Field: field, BeforeValue: before, AfterValue: value,
			})
		}
	}
	s.mu.Lock()
	s.previews[prev.PreviewID] = cloneBulkPreview(prev)
	s.mu.Unlock()
	return cloneBulkPreview(prev), nil
}

// ExecuteBulkAction executes a previously previewed bulk operation, re-checking LIVE per-item ACL,
// freshness, and optimistic revision, recording partial results and batch+per-item audit trails.
func (s *BulkService) ExecuteBulkAction(ctx context.Context, caller CommandCallerContext, previewID, rationale, retryOfJobID string) (BulkJobRecord, error) {
	if !cmdValidStrictID(previewID) || !cmdValidFreeText(rationale, 500) || (retryOfJobID != "" && !cmdValidStrictID(retryOfJobID)) {
		return BulkJobRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-108", "bulk.execute", previewID); err != nil {
		return BulkJobRecord{}, err
	}
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return BulkJobRecord{}, ErrCommandUnauthorized
	}
	if retryOfJobID != "" {
		prior, ok := s.store.GetBulkJob(caller.TenantRef, caller.EnvironmentRef, retryOfJobID)
		if !ok {
			return BulkJobRecord{}, ErrCommandNotFound
		}
		if prior.ActorRef != caller.ActorRef {
			return BulkJobRecord{}, ErrCommandUnauthorized
		}
	}
	now := s.now()
	s.mu.Lock()
	stored, ok := s.previews[previewID]
	if !ok || stored.Consumed || stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef ||
		stored.ActorRef != caller.ActorRef || now.After(stored.ExpiresAt) {
		s.mu.Unlock()
		return BulkJobRecord{}, ErrCommandPreviewRequired
	}
	stored.Consumed = true
	s.previews[previewID] = stored
	prev := cloneBulkPreview(stored)
	s.mu.Unlock()

	if len(prev.Included) == 0 {
		return BulkJobRecord{}, ErrCommandPreviewRequired
	}
	asgnSvc := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	prioSvc := &PriorityService{store: s.store, policy: s.policy, now: s.now}

	results := make([]BulkItemResult, 0, len(prev.Included)+len(prev.Excluded))
	for _, ex := range prev.Excluded {
		results = append(results, BulkItemResult{Kind: ex.Kind, ID: ex.ID, Status: "excluded", Reason: ex.Reason})
	}
	succeeded, failed := 0, 0
	for _, item := range prev.Included {
		// Re-check LIVE per-item read & mutation permissions at execution time (zero stale preview grants!).
		if !s.canReadLive(ctx, caller, item.Kind, item.ID) || !s.canMutateLive(ctx, caller, prev.Action, item.Kind) {
			failed++
			results = append(results, BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: "live-acl-revoked", BeforeRev: item.ExpectedRevision})
			continue
		}
		// Re-check live CAP-CMD-109 freshness (fail-closed) on BOTH Incidents and Tasks before mutating!
		var itemFresh *SourceFreshness
		if item.Kind == Incident {
			if inc, iOK := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, item.ID); iOK {
				itemFresh = inc.SourceFreshness
			}
		} else {
			if tsk, tOK := s.store.GetTask(caller.TenantRef, caller.EnvironmentRef, item.ID); tOK {
				itemFresh = tsk.SourceFreshness
			}
		}
		if _, fErr := checkFreshnessForMutation(itemFresh, now); fErr != nil {
			failed++
			results = append(results, BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: "stale-source", BeforeRev: item.ExpectedRevision})
			continue
		}
		var execErr error
		var afterRev uint64
		if prev.Action == BulkAssign {
			afterRev, execErr = asgnSvc.Assign(ctx, caller, AssignRequest{
				Kind: item.Kind, TargetID: item.ID, ExpectedRevision: item.ExpectedRevision,
				NewOwner: prev.Value, Rationale: rationale,
			})
		} else {
			_, execErr = prioSvc.UpdateCommandFactors(ctx, caller, UpdateCommandFactorsRequest{
				Kind: item.Kind, ObjectID: item.ID, ExpectedRevision: item.ExpectedRevision,
				Priority: prev.Value, Rationale: rationale,
			})
			afterRev = item.ExpectedRevision + 1
		}
		if execErr != nil {
			failed++
			results = append(results, BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "failed", Reason: execErr.Error(), BeforeRev: item.ExpectedRevision})
			continue
		}
		succeeded++
		results = append(results, BulkItemResult{Kind: item.Kind, ID: item.ID, Status: "succeeded", BeforeRev: item.ExpectedRevision, AfterRev: afterRev})
	}

	state := "completed"
	if succeeded == 0 {
		state = "conflicted"
	} else if failed > 0 {
		state = "partial-success"
	}
	jobID := newCommandID("bjob")
	job := BulkJobRecord{
		JobID:          jobID,
		PreviewID:      previewID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		ActorRef:       caller.ActorRef,
		Action:         string(prev.Action),
		Rationale:      strings.TrimSpace(rationale),
		State:          state,
		Results:        results,
		RetryOfJobID:   retryOfJobID,
		ExecutedAt:     now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "bulk.execute:" + string(prev.Action), Capability: "CAP-CMD-108",
			TargetKind: "bulk-job", TargetID: jobID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, jobID}
	unlock, lErr := s.store.lockAndReload(ctx)
	if lErr != nil {
		return BulkJobRecord{}, lErr
	}
	s.store.bulkJobs[k] = cloneBulkJobRecord(job)
	pErr := s.store.persistLocked()
	if pErr != nil {
		delete(s.store.bulkJobs, k)
	}
	unlock()
	if pErr != nil {
		return BulkJobRecord{}, pErr
	}
	return cloneBulkJobRecord(job), nil
}

// PreviewRetryFailedItems builds a fresh CAP-CMD-108 preview scoped ONLY to failed items from a prior BulkJobRecord.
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
	if !cmdValidStrictID(priorJobID) {
		return BulkPreview{}, ErrCommandInvalidInput
	}
	if !s.hasLivePerm(ctx, caller, PermCommandCoordinate) {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	job, ok := s.store.GetBulkJob(caller.TenantRef, caller.EnvironmentRef, priorJobID)
	if !ok {
		return BulkPreview{}, ErrCommandNotFound
	}
	if job.ActorRef != caller.ActorRef {
		return BulkPreview{}, ErrCommandUnauthorized
	}
	var retryTargets []BulkTarget
	for _, r := range job.Results {
		if r.Status == "failed" {
			retryTargets = append(retryTargets, BulkTarget{Kind: r.Kind, ID: r.ID})
		}
	}
	if len(retryTargets) == 0 {
		return BulkPreview{}, ErrCommandConflict
	}
	return s.PreviewBulkAction(ctx, caller, action, value, retryTargets)
}

// PrepareBulkExport delegates an authorized bulk export to SharedExportPort (zero local export engine).
func (s *BulkService) PrepareBulkExport(ctx context.Context, caller CommandCallerContext, format string, targets []BulkTarget, rationale string) (CommandExportReceipt, error) {
	if (format != "json" && format != "csv") || len(targets) == 0 || len(targets) > 100 || !cmdValidFreeText(rationale, 500) {
		return CommandExportReceipt{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermSharedReportExport, "CAP-CMD-108", "bulk.prepare-export", format); err != nil {
		return CommandExportReceipt{}, err
	}
	if !s.hasLivePerm(ctx, caller, PermSharedReportExport) {
		return CommandExportReceipt{}, ErrCommandUnauthorized
	}
	if s.exportPort == nil {
		return CommandExportReceipt{}, ErrCommandUnauthorized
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
	return s.exportPort.PrepareExportJob(ctx, caller, CommandExportRequest{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		Format: format, ItemRefs: authorizedRefs, Rationale: strings.TrimSpace(rationale),
		RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
}

// -------------------------------------------------------------------------
// CAP-CMD-110: EscalationService (5 Types, Owner Preserved Until Accept, Govern & Investigate Handoff)
// -------------------------------------------------------------------------

type EscalationService struct {
	store      *FileCommandStore
	policy     CommandClass2PolicyPort
	caseHand   InvestigateCaseHandoffPort
	governPort GovernActionRequestPort
	now        func() time.Time
	inFlightMu sync.Mutex
	inFlight   map[cmdScopedKey]bool
}

func NewEscalationService(store *FileCommandStore, policy CommandClass2PolicyPort, caseHand InvestigateCaseHandoffPort, governPort GovernActionRequestPort) (*EscalationService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &EscalationService{
		store: store, policy: policy, caseHand: caseHand, governPort: governPort,
		now:      func() time.Time { return time.Now().UTC() },
		inFlight: make(map[cmdScopedKey]bool),
	}, nil
}

func (s *EscalationService) acquireInFlight(k cmdScopedKey) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.inFlight == nil {
		s.inFlight = make(map[cmdScopedKey]bool)
	}
	if s.inFlight[k] {
		return false
	}
	s.inFlight[k] = true
	return true
}

func (s *EscalationService) releaseInFlight(k cmdScopedKey) {
	s.inFlightMu.Lock()
	delete(s.inFlight, k)
	s.inFlightMu.Unlock()
}

type CreateEscalationRequest struct {
	TargetKind         Kind
	TargetID           string
	Type               EscalationType
	TargetRecipientRef string
	Rationale          string
	Draft              bool // Optional: creates in canonical "drafted" state instead of "sent"
}

// CreateEscalation records a typed escalation with notification while STRICTLY PRESERVING
// the current operational owner until explicit acceptance (CAP-CMD-110).
func (s *EscalationService) CreateEscalation(ctx context.Context, caller CommandCallerContext, req CreateEscalationRequest) (EscalationRecord, error) {
	if (req.TargetKind != Incident && req.TargetKind != Task) || !cmdValidStrictID(req.TargetID) ||
		!req.Type.IsValid() || !cmdValidStrictID(req.TargetRecipientRef) || !cmdValidFreeText(req.Rationale, 500) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-110", "escalation.create:"+string(req.Type), req.TargetID); err != nil {
		return EscalationRecord{}, err
	}
	id := newCommandID("esc")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	defer unlock()
	now := s.now()
	var preservedOwner string
	if req.TargetKind == Incident {
		inc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TargetID}]
		if !ok {
			return EscalationRecord{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			return EscalationRecord{}, ErrCommandInvariant
		}
		preservedOwner = inc.OwnerRef
	} else {
		tsk, ok := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.TargetID}]
		if !ok {
			return EscalationRecord{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			return EscalationRecord{}, ErrCommandInvariant
		}
		preservedOwner = tsk.OwnerRef
	}
	initState := EscalationSent
	var notifs []EscalationNotification
	if req.Draft {
		initState = EscalationDrafted
	} else {
		notifs = []EscalationNotification{{
			NotificationID: newCommandID("enot"),
			RecipientRef:   req.TargetRecipientRef,
			Message:        fmt.Sprintf("Escalation (%s) sent on %s %s", req.Type, req.TargetKind, req.TargetID),
			SentAt:         now,
		}}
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
		return EscalationRecord{}, err
	}
	return cloneEscalationRecord(rec), nil
}

// AcceptEscalation marks the escalation accepted and optionally transfers operational ownership ONLY on explicit acceptance.
func (s *EscalationService) AcceptEscalation(ctx context.Context, caller CommandCallerContext, escID string, takeOwnership bool, note string) (EscalationRecord, error) {
	if !cmdValidStrictID(escID) || !cmdValidFreeText(note, 500) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-110", "escalation.accept", escID); err != nil {
		return EscalationRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	defer unlock()
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		return EscalationRecord{}, ErrCommandNotFound
	}
	if orig.State != EscalationSent {
		return EscalationRecord{}, ErrCommandConflict
	}
	if caller.ActorRef != orig.TargetRecipientRef {
		return EscalationRecord{}, ErrCommandUnauthorized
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
	tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, orig.TargetID}
	if takeOwnership {
		if orig.TargetKind == Incident {
			inc, iOK := s.store.incidents[tk]
			if !iOK {
				return EscalationRecord{}, ErrCommandNotFound
			}
			if inc.State == IncidentClosed {
				return EscalationRecord{}, ErrCommandInvariant
			}
			cp := cloneIncidentRecord(inc)
			rollbackInc = &cp
			updInc := cloneIncidentRecord(inc)
			_ = closeAndAppendOwnershipPeriod(&updInc.OwnershipHistory, caller.ActorRef, updInc.TeamRef, caller.ActorRef, "CAP-CMD-110:escalation-accept", note, now)
			updInc.OwnerRef = caller.ActorRef
			updInc.Revision++
			updInc.UpdatedAt = now
			updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
				AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
				Action: "incident.ownership-transfer-from-escalation", Capability: "CAP-CMD-110", TargetKind: "incident", TargetID: orig.TargetID,
				Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
			})
			s.store.incidents[tk] = updInc
		} else {
			tsk, tOK := s.store.tasks[tk]
			if !tOK {
				return EscalationRecord{}, ErrCommandNotFound
			}
			if tsk.State.IsTerminal() {
				return EscalationRecord{}, ErrCommandInvariant
			}
			cp := cloneTaskRecord(tsk)
			rollbackTsk = &cp
			updTsk := cloneTaskRecord(tsk)
			_ = closeAndAppendOwnershipPeriod(&updTsk.OwnershipHistory, caller.ActorRef, updTsk.TeamRef, caller.ActorRef, "CAP-CMD-110:escalation-accept", note, now)
			updTsk.OwnerRef = caller.ActorRef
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
	return cloneEscalationRecord(upd), nil
}

func (s *EscalationService) DeclineOrReturnEscalation(ctx context.Context, caller CommandCallerContext, escID string, targetState EscalationState, note string) (EscalationRecord, error) {
	if !cmdValidStrictID(escID) || !cmdValidFreeText(note, 500) ||
		(targetState != EscalationDeclined && targetState != EscalationReturnedForInfo &&
			targetState != EscalationCancelled && targetState != EscalationExpired) {
		return EscalationRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-110", "escalation."+string(targetState), escID); err != nil {
		return EscalationRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, err
	}
	defer unlock()
	now := s.now()
	orig, ok := s.store.escalations[k]
	if !ok {
		return EscalationRecord{}, ErrCommandNotFound
	}
	switch targetState {
	case EscalationDeclined:
		if orig.State != EscalationSent {
			return EscalationRecord{}, ErrCommandConflict
		}
		if caller.ActorRef != orig.TargetRecipientRef {
			return EscalationRecord{}, ErrCommandUnauthorized
		}
	case EscalationReturnedForInfo:
		if orig.State != EscalationSent && orig.State != EscalationAccepted {
			return EscalationRecord{}, ErrCommandConflict
		}
		if caller.ActorRef != orig.TargetRecipientRef {
			return EscalationRecord{}, ErrCommandUnauthorized
		}
	case EscalationCancelled:
		if orig.State != EscalationDrafted && orig.State != EscalationSent {
			return EscalationRecord{}, ErrCommandConflict
		}
		if caller.ActorRef != orig.InitiatedBy {
			return EscalationRecord{}, ErrCommandUnauthorized
		}
	case EscalationExpired:
		if orig.State != EscalationSent {
			return EscalationRecord{}, ErrCommandConflict
		}
	}
	upd := cloneEscalationRecord(orig)
	upd.State = targetState
	upd.ResponseNote = strings.TrimSpace(note)
	upd.Notifications = append(upd.Notifications, EscalationNotification{
		NotificationID: newCommandID("enot"),
		RecipientRef:   orig.InitiatedBy,
		Message:        fmt.Sprintf("Escalation %s %s: %s", escID, targetState, strings.TrimSpace(note)),
		SentAt:         now,
	})
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation." + string(targetState), Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
	})
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = orig
		return EscalationRecord{}, err
	}
	return cloneEscalationRecord(upd), nil
}

// HandoffToInvestigate opens or links an Investigate Case from an EscalationInvestigate record while keeping ownership intact.
func (s *EscalationService) HandoffToInvestigate(ctx context.Context, caller CommandCallerContext, escID, existingCaseID, title, objective, rationale string) (EscalationRecord, CommandCaseHandoffResult, error) {
	if !cmdValidStrictID(escID) || !cmdValidFreeText(rationale, 500) ||
		(existingCaseID != "" && !cmdValidStrictID(existingCaseID)) ||
		(existingCaseID == "" && (!cmdValidFreeText(title, 200) || !cmdValidFreeText(objective, 1000))) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvalidInput
	}
	reqCasePerm := PermInvestigateCaseCreate
	if existingCaseID != "" {
		reqCasePerm = PermInvestigateCaseRead
	}
	if !cmdHasPerm(caller.Permissions, reqCasePerm) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermIncidentManage, "CAP-CMD-110", "escalation.handoff-investigate", escID); err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	if !s.acquireInFlight(k) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	defer s.releaseInFlight(k)

	orig, ok := s.store.GetEscalation(caller.TenantRef, caller.EnvironmentRef, escID)
	if !ok {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if orig.Type != EscalationInvestigate || orig.TargetKind != Incident {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandInvariant
	}
	if orig.LinkedCaseID != "" || (orig.State != EscalationSent && orig.State != EscalationAccepted) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	incSvc := &IncidentService{store: s.store, policy: s.policy, caseHand: s.caseHand, governPort: s.governPort, now: s.now}
	handoff, err := incSvc.OpenOrLinkInvestigateCase(ctx, caller, orig.TargetID, existingCaseID, title, objective, rationale)
	if err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	defer unlock()
	now := s.now()
	cur, ok := s.store.escalations[k]
	if !ok {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandNotFound
	}
	if cur.Revision != orig.Revision || cur.LinkedCaseID != "" || (cur.State != EscalationSent && cur.State != EscalationAccepted) {
		return EscalationRecord{}, CommandCaseHandoffResult{}, ErrCommandConflict
	}
	upd := cloneEscalationRecord(cur)
	upd.LinkedCaseID = handoff.CaseID
	upd.State = EscalationAccepted
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation.handoff-investigate", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = cur
		return EscalationRecord{}, CommandCaseHandoffResult{}, err
	}
	return cloneEscalationRecord(upd), handoff, nil
}

// SubmitGovernActionRequest prepares and hands off an Action Request to Govern's authoritative boundary
// from an EscalationGovern record, strictly forbidding local Decision or local execution (CAP-CMD-110).
func (s *EscalationService) SubmitGovernActionRequest(ctx context.Context, caller CommandCallerContext, escID, proposedAction, targetScope, rationale string) (EscalationRecord, GovernActionRequestReceipt, error) {
	if !cmdValidStrictID(escID) || !cmdValidStrictID(proposedAction) || !cmdValidFreeText(targetScope, 256) || !cmdValidFreeText(rationale, 500) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvalidInput
	}
	if !cmdHasPerm(caller.Permissions, PermIncidentRead) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermGovernActionRequestCreate, "CAP-CMD-110", "escalation.submit-govern-action-request", escID); err != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	if s.governPort == nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandGovernBoundary
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	if !s.acquireInFlight(k) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	defer s.releaseInFlight(k)

	orig, ok := s.store.GetEscalation(caller.TenantRef, caller.EnvironmentRef, escID)
	if !ok {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if orig.Type != EscalationGovern || orig.TargetKind != Incident {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if orig.GovernActionReqID != "" || (orig.State != EscalationSent && orig.State != EscalationAccepted) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	incSnap, ok := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, orig.TargetID)
	if !ok {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if incSnap.State == IncidentClosed {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandInvariant
	}
	if _, fErr := checkFreshnessForMutation(incSnap.SourceFreshness, s.now()); fErr != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, fErr
	}
	receipt, err := s.governPort.SubmitActionRequest(ctx, caller, CommandActionRequestInput{
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, IncidentID: orig.TargetID,
		EscalationID: escID, ProposedAction: proposedAction, TargetScope: strings.TrimSpace(targetScope),
		Rationale: strings.TrimSpace(rationale), RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
	})
	if err != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	if receipt.DecisionCreated || receipt.ExecutionTriggered || !cmdValidStrictID(receipt.ActionRequestID) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandGovernBoundary
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	defer unlock()
	now := s.now()
	cur, ok := s.store.escalations[k]
	if !ok {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandNotFound
	}
	if cur.Revision != orig.Revision || cur.GovernActionReqID != "" || (cur.State != EscalationSent && cur.State != EscalationAccepted) {
		return EscalationRecord{}, GovernActionRequestReceipt{}, ErrCommandConflict
	}
	upd := cloneEscalationRecord(cur)
	upd.GovernActionReqID = receipt.ActionRequestID
	upd.LocalDecisionMade = false
	upd.LocalActionExecuted = false
	upd.State = EscalationAccepted
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "escalation.submit-govern-action-request", Capability: "CAP-CMD-110", TargetKind: "escalation", TargetID: escID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.escalations[k] = cloneEscalationRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.escalations[k] = cur
		return EscalationRecord{}, GovernActionRequestReceipt{}, err
	}
	return cloneEscalationRecord(upd), receipt, nil
}
