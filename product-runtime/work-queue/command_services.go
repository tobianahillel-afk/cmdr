package workqueue

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// -------------------------------------------------------------------------
// Cross-Domain Ports (Read-Only Authoritative Boundaries)
// -------------------------------------------------------------------------

// CommandAccessAuthorizer evaluates live per-principal, per-tenant, per-environment permissions
// and object-level revocations for CanonicalCommandOwner.
type CommandAccessAuthorizer interface {
	HasPermission(ctx context.Context, principal, tenant, environment, permission string) (bool, error)
	CanReadObject(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (bool, error)
}

// InvestigateCaseReadPort independently verifies Investigate Case read authorization and status
// for LinkedCasesOwner without transferring Command Incident.read into Case.read.
type InvestigateCaseReadPort interface {
	ReadAuthorizedCaseSummary(ctx context.Context, principal, tenant, environment, caseID string) (*LinkedCaseSummary, error)
}

// -------------------------------------------------------------------------
// Real First-Party CanonicalCommandOwner (All 10 Host Read Interfaces)
// -------------------------------------------------------------------------

type cmdRevocationKey struct {
	tenant string
	env    string
	kind   string
	id     string
}

// CanonicalCommandOwner implements Owner, FactorsOwner, SLAOwner, CanonicalOwnershipOwner,
// LinkedCasesOwner, IncidentOverviewOwner, IncidentAlertReferencesOwner, IncidentAlertOwner,
// IncidentTaskReferencesOwner, and IncidentResultReferencesOwner over durable FileCommandStore.
type CanonicalCommandOwner struct {
	store    *FileCommandStore
	auth     CommandAccessAuthorizer
	casePort InvestigateCaseReadPort
	now      func() time.Time
	mu       sync.RWMutex
	revoked  map[cmdRevocationKey]bool
}

func NewCanonicalCommandOwner(store *FileCommandStore, auth CommandAccessAuthorizer, casePort InvestigateCaseReadPort) (*CanonicalCommandOwner, error) {
	if store == nil || auth == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &CanonicalCommandOwner{
		store:    store,
		auth:     auth,
		casePort: casePort,
		now:      func() time.Time { return time.Now().UTC() },
		revoked:  make(map[cmdRevocationKey]bool),
	}, nil
}

func (o *CanonicalCommandOwner) RevokeObject(tenant, env, kind, id string) {
	o.mu.Lock()
	o.revoked[cmdRevocationKey{tenant: tenant, env: env, kind: kind, id: id}] = true
	o.mu.Unlock()
}

func (o *CanonicalCommandOwner) isRevoked(tenant, env, kind, id string) bool {
	o.mu.RLock()
	rev := o.revoked[cmdRevocationKey{tenant: tenant, env: env, kind: kind, id: id}]
	o.mu.RUnlock()
	return rev
}

// HasPermission implements CommandAccessAuthorizer by delegating live RBAC checks to o.auth.
func (o *CanonicalCommandOwner) HasPermission(ctx context.Context, principal, tenant, environment, permission string) (bool, error) {
	if o == nil || o.auth == nil || ctx == nil || ctx.Err() != nil {
		return false, ErrOwner
	}
	return o.auth.HasPermission(ctx, principal, tenant, environment, permission)
}

// CanReadObject implements CommandAccessAuthorizer while unifying o.revoked with o.auth.
func (o *CanonicalCommandOwner) CanReadObject(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (bool, error) {
	if o == nil || o.auth == nil || ctx == nil || ctx.Err() != nil {
		return false, ErrOwner
	}
	if o.isRevoked(tenant, environment, string(kind), id) {
		return false, nil
	}
	return o.auth.CanReadObject(ctx, principal, tenant, environment, kind, id)
}

func (o *CanonicalCommandOwner) List(ctx context.Context, tenant, environment string) ([]Item, error) {
	if o == nil || o.store == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrOwner
	}
	now := o.now()
	unlock, err := o.store.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := make([]Item, 0, len(o.store.incidents)+len(o.store.tasks))
	for _, inc := range o.store.incidents {
		if inc.TenantRef != tenant || inc.EnvironmentRef != environment {
			continue
		}
		var atRisk *bool
		if inc.SLAPolicyID != "" {
			if pol, ok := o.store.slaPolicies[cmdScopedKey{tenant, environment, inc.SLAPolicyID}]; ok {
				sla := evaluateSLADeterministic(pol, inc.CreatedAt, inc.SLAPauses, now)
				if sla != nil && sla.State != "unknown" {
					v := sla.State == "at-risk" || sla.State == "breached"
					atRisk = &v
				}
			}
		}
		out = append(out, Item{
			Kind:            Incident,
			ID:              inc.IncidentID,
			Tenant:          inc.TenantRef,
			Environment:     inc.EnvironmentRef,
			Owner:           inc.OwnerRef,
			Contributors:    append([]string(nil), inc.ContributorRefs...),
			Watchers:        append([]string(nil), inc.WatcherRefs...),
			Status:          string(inc.State),
			UpdatedAt:       inc.UpdatedAt.UTC().Format(time.RFC3339Nano),
			SLAAtRisk:       atRisk,
			SourceFreshness: cloneSourceFreshness(inc.SourceFreshness),
		})
	}
	for _, tsk := range o.store.tasks {
		if tsk.TenantRef != tenant || tsk.EnvironmentRef != environment {
			continue
		}
		var atRisk *bool
		if tsk.SLAPolicyID != "" {
			if pol, ok := o.store.slaPolicies[cmdScopedKey{tenant, environment, tsk.SLAPolicyID}]; ok {
				sla := evaluateSLADeterministic(pol, tsk.CreatedAt, tsk.SLAPauses, now)
				if sla != nil && sla.State != "unknown" {
					v := sla.State == "at-risk" || sla.State == "breached"
					atRisk = &v
				}
			}
		}
		out = append(out, Item{
			Kind:            Task,
			ID:              tsk.TaskID,
			Tenant:          tsk.TenantRef,
			Environment:     tsk.EnvironmentRef,
			Owner:           tsk.OwnerRef,
			Contributors:    append([]string(nil), tsk.ContributorRefs...),
			Watchers:        append([]string(nil), tsk.WatcherRefs...),
			Status:          string(tsk.State),
			UpdatedAt:       tsk.UpdatedAt.UTC().Format(time.RFC3339Nano),
			SLAAtRisk:       atRisk,
			SourceFreshness: cloneSourceFreshness(tsk.SourceFreshness),
		})
	}
	return out, nil
}

func (o *CanonicalCommandOwner) CanRead(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (bool, error) {
	if o == nil || o.auth == nil || ctx == nil || ctx.Err() != nil {
		return false, ErrOwner
	}
	if o.isRevoked(tenant, environment, string(kind), id) {
		return false, nil
	}
	perm := PermIncidentRead
	if kind == Task {
		perm = PermCommandRead
	}
	hasPerm, err := o.auth.HasPermission(ctx, principal, tenant, environment, perm)
	if err != nil || !hasPerm {
		return false, err
	}
	return o.auth.CanReadObject(ctx, principal, tenant, environment, kind, id)
}

// canReadSourceFactors resolves the independent Alert/Signal read permission(s) required
// to disclose source-derived Severity/Confidence for the given Incident source IDs.
func (o *CanonicalCommandOwner) canReadSourceFactors(ctx context.Context, principal, tenant, environment string, alertIDs []string) (bool, error) {
	hasAlert, hasSignal := false, false
	for _, aid := range alertIDs {
		if al, ok := o.store.GetAlert(tenant, environment, aid); ok {
			if al.Kind == "signal" {
				hasSignal = true
			} else {
				hasAlert = true
			}
		}
	}
	if !hasAlert && !hasSignal {
		hasAlert = true
	}
	if hasAlert {
		ok, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermAlertRead)
		if err != nil || !ok {
			return false, err
		}
	}
	if hasSignal {
		ok, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermSignalRead)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// ReadAuthorizedFactors implements FactorsOwner (CAP-CMD-104), independently checking per-dimension source permissions.
func (o *CanonicalCommandOwner) ReadAuthorizedFactors(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (AuthorizedFactors, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, kind, id)
	if err != nil {
		return AuthorizedFactors{}, err
	}
	if !allowed {
		return AuthorizedFactors{}, nil
	}
	var raw AuthorizedFactors
	var slaPolicyID string
	var createdAt time.Time
	var pauses []SLAPauseInterval
	var alertIDs []string
	if kind == Incident {
		inc, ok := o.store.GetIncident(tenant, environment, id)
		if !ok {
			return AuthorizedFactors{}, nil
		}
		raw = inc.Factors
		slaPolicyID = inc.SLAPolicyID
		createdAt = inc.CreatedAt
		pauses = inc.SLAPauses
		alertIDs = inc.AlertIDs
	} else {
		tsk, ok := o.store.GetTask(tenant, environment, id)
		if !ok {
			return AuthorizedFactors{}, nil
		}
		raw = tsk.Factors
		slaPolicyID = tsk.SLAPolicyID
		createdAt = tsk.CreatedAt
		pauses = tsk.SLAPauses
	}
	out := AuthorizedFactors{
		Priority: cloneDimension(raw.Priority),
		Urgency:  cloneDimension(raw.Urgency),
		Impact:   cloneDimension(raw.Impact),
	}
	// Severity and Confidence require independent source-kind-specific Alert/Signal read permission.
	canReadSource, err := o.canReadSourceFactors(ctx, principal, tenant, environment, alertIDs)
	if err != nil {
		return AuthorizedFactors{}, err
	}
	if canReadSource {
		out.Severity = cloneDimension(raw.Severity)
		out.Confidence = cloneDimension(raw.Confidence)
	}
	// SLA risk dimension requires independent Settings tenant policy read permission (CAP-CMD-105 §5/§9, NEW-02).
	canReadSLA, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermSettingsTenantRead)
	if err != nil {
		return AuthorizedFactors{}, err
	}
	if canReadSLA {
		if raw.SLARisk != nil {
			out.SLARisk = cloneDimension(raw.SLARisk)
		} else if slaPolicyID != "" {
			unlock, lErr := o.store.lockAndReload(ctx)
			if lErr != nil {
				return AuthorizedFactors{}, lErr
			}
			pol, ok := o.store.slaPolicies[cmdScopedKey{tenant, environment, slaPolicyID}]
			unlock()
			if ok {
				if sla := evaluateSLADeterministic(pol, createdAt, pauses, o.now()); sla != nil {
					out.SLARisk = &Dimension{Value: sla.State, Source: pol.PolicySource, ObservedAt: sla.ObservedAt}
				}
			}
		}
	}
	return out, nil
}

// ReadAuthorizedSLA implements SLAOwner (CAP-CMD-105) with independent PermSettingsTenantRead check (NEW-02).
func (o *CanonicalCommandOwner) ReadAuthorizedSLA(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (*AuthorizedSLA, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, kind, id)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, nil
	}
	canReadSLA, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermSettingsTenantRead)
	if err != nil || !canReadSLA {
		return nil, err
	}
	var policyID string
	var createdAt time.Time
	var pauses []SLAPauseInterval
	if kind == Incident {
		inc, ok := o.store.GetIncident(tenant, environment, id)
		if !ok {
			return nil, nil
		}
		policyID, createdAt, pauses = inc.SLAPolicyID, inc.CreatedAt, inc.SLAPauses
	} else {
		tsk, ok := o.store.GetTask(tenant, environment, id)
		if !ok {
			return nil, nil
		}
		policyID, createdAt, pauses = tsk.SLAPolicyID, tsk.CreatedAt, tsk.SLAPauses
	}
	if policyID == "" {
		return &AuthorizedSLA{State: "unknown"}, nil
	}
	unlock, err := o.store.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	pol, ok := o.store.slaPolicies[cmdScopedKey{tenant, environment, policyID}]
	unlock()
	if !ok {
		return &AuthorizedSLA{State: "unknown"}, nil
	}
	return evaluateSLADeterministic(pol, createdAt, pauses, o.now()), nil
}

// ReadAuthorizedCanonicalOwnership implements CanonicalOwnershipOwner (CAP-CMD-103) with independent register ACL check.
func (o *CanonicalCommandOwner) ReadAuthorizedCanonicalOwnership(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (*AuthorizedCanonicalOwnership, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, kind, id)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, nil
	}
	canReadReg, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermSharedEntityRead)
	if err != nil || !canReadReg {
		return nil, err
	}
	unlock, err := o.store.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	rec, ok := o.store.canonicalOwnership[cmdTypedKey{tenant, environment, kind, id}]
	unlock()
	if !ok {
		return &AuthorizedCanonicalOwnership{IdentityStatus: "unknown"}, nil
	}
	return &AuthorizedCanonicalOwnership{
		ProductOwner:    rec.ProductOwner,
		RegisterSource:  rec.RegisterSource,
		RegisterVersion: rec.RegisterVersion,
		IdentityStatus:  rec.IdentityStatus,
	}, nil
}

// ReadAuthorizedLinkedCases implements LinkedCasesOwner (CAP-CMD-106), verifying Investigate Case read per Case.
func (o *CanonicalCommandOwner) ReadAuthorizedLinkedCases(ctx context.Context, principal, tenant, environment, incidentID string) (*AuthorizedLinkedCases, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, Incident, incidentID)
	if err != nil || !allowed || o.casePort == nil {
		return nil, err
	}
	inc, ok := o.store.GetIncident(tenant, environment, incidentID)
	if !ok {
		return nil, nil
	}
	out := &AuthorizedLinkedCases{Cases: make([]LinkedCaseSummary, 0, len(inc.LinkedCaseIDs))}
	for _, cid := range inc.LinkedCaseIDs {
		if len(out.Cases) >= 16 {
			break
		}
		summary, err := o.casePort.ReadAuthorizedCaseSummary(ctx, principal, tenant, environment, cid)
		if err != nil {
			return nil, err
		}
		if summary != nil {
			out.Cases = append(out.Cases, *summary)
		}
	}
	return out, nil
}

// ReadAuthorizedIncidentOverview implements IncidentOverviewOwner (CAP-CMD-106).
func (o *CanonicalCommandOwner) ReadAuthorizedIncidentOverview(ctx context.Context, principal, tenant, environment, incidentID string) (*AuthorizedIncidentOverview, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, Incident, incidentID)
	if err != nil || !allowed {
		return nil, err
	}
	inc, ok := o.store.GetIncident(tenant, environment, incidentID)
	if !ok {
		return nil, nil
	}
	prio := ""
	if inc.Factors.Priority != nil {
		prio = inc.Factors.Priority.Value
	}
	sev := ""
	canSource, aErr := o.canReadSourceFactors(ctx, principal, tenant, environment, inc.AlertIDs)
	if aErr != nil {
		return nil, aErr
	}
	if canSource && inc.Factors.Severity != nil {
		sev = inc.Factors.Severity.Value
	}
	return &AuthorizedIncidentOverview{
		IncidentID:      inc.IncidentID,
		Tenant:          inc.TenantRef,
		Environment:     inc.EnvironmentRef,
		Title:           inc.Title,
		Priority:        prio,
		Severity:        sev,
		BusinessImpact:  inc.BusinessImpact,
		NextAction:      inc.NextAction,
		NextActionDueAt: inc.NextActionDueAt,
		SourceRef:       inc.SourceRef,
		SourceVersion:   inc.SourceVersion,
		ObservedAt:      inc.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}, nil
}

// ReadAuthorizedIncidentAlertReferences implements IncidentAlertReferencesOwner.
func (o *CanonicalCommandOwner) ReadAuthorizedIncidentAlertReferences(ctx context.Context, principal, tenant, environment, incidentID string) ([]IncidentAlertReference, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, Incident, incidentID)
	if err != nil || !allowed {
		return nil, err
	}
	inc, ok := o.store.GetIncident(tenant, environment, incidentID)
	if !ok {
		return nil, nil
	}
	refs := make([]IncidentAlertReference, 0, len(inc.AlertIDs))
	for _, aid := range inc.AlertIDs {
		if len(refs) >= 20 {
			break
		}
		refs = append(refs, IncidentAlertReference{IncidentID: inc.IncidentID, AlertID: aid, Tenant: tenant, Environment: environment})
	}
	return refs, nil
}

// ReadAuthorizedIncidentAlert implements IncidentAlertOwner with independent source-kind-specific
// PermAlertRead ("alert") or PermSignalRead ("signal") authorization.
func (o *CanonicalCommandOwner) ReadAuthorizedIncidentAlert(ctx context.Context, principal, tenant, environment, alertID string) (*AuthorizedIncidentAlert, error) {
	if o == nil || o.auth == nil || o.store == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrOwner
	}
	al, ok := o.store.GetAlert(tenant, environment, alertID)
	if !ok {
		if _, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermAlertRead); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if o.isRevoked(tenant, environment, al.Kind, alertID) || o.isRevoked(tenant, environment, "alert", alertID) {
		return nil, nil
	}
	reqPerm := PermAlertRead
	if al.Kind == "signal" {
		reqPerm = PermSignalRead
	}
	hasPerm, err := o.auth.HasPermission(ctx, principal, tenant, environment, reqPerm)
	if err != nil || !hasPerm {
		return nil, err
	}
	return &AuthorizedIncidentAlert{
		ID:            al.AlertID,
		Tenant:        al.TenantRef,
		Environment:   al.EnvironmentRef,
		Severity:      al.Severity,
		Status:        al.Status,
		Disposition:   al.Disposition,
		SourceRef:     al.SourceRef,
		SourceVersion: al.SourceVersion,
		ObservedAt:    al.ObservedAt.UTC().Format(time.RFC3339Nano),
	}, nil
}

// ReadAuthorizedIncidentTaskReferences implements IncidentTaskReferencesOwner.
func (o *CanonicalCommandOwner) ReadAuthorizedIncidentTaskReferences(ctx context.Context, principal, tenant, environment, incidentID string) ([]IncidentTaskReference, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, Incident, incidentID)
	if err != nil || !allowed {
		return nil, err
	}
	inc, ok := o.store.GetIncident(tenant, environment, incidentID)
	if !ok {
		return nil, nil
	}
	refs := make([]IncidentTaskReference, 0, len(inc.LinkedTaskIDs))
	for _, tid := range inc.LinkedTaskIDs {
		if len(refs) >= 12 {
			break
		}
		refs = append(refs, IncidentTaskReference{IncidentID: inc.IncidentID, TaskID: tid, Tenant: tenant, Environment: environment})
	}
	return refs, nil
}

// ReadAuthorizedIncidentResultReferences implements IncidentResultReferencesOwner.
func (o *CanonicalCommandOwner) ReadAuthorizedIncidentResultReferences(ctx context.Context, principal, tenant, environment, incidentID string) ([]IncidentResultReference, error) {
	allowed, err := o.CanRead(ctx, principal, tenant, environment, Incident, incidentID)
	if err != nil || !allowed {
		return nil, err
	}
	inc, ok := o.store.GetIncident(tenant, environment, incidentID)
	if !ok {
		return nil, nil
	}
	refs := make([]IncidentResultReference, 0, len(inc.LinkedResultIDs))
	for _, rid := range inc.LinkedResultIDs {
		if len(refs) >= 8 {
			break
		}
		refs = append(refs, IncidentResultReference{IncidentID: inc.IncidentID, ResultID: rid, Tenant: tenant, Environment: environment})
	}
	return refs, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-101 & CAP-CMD-109: CommandQueueService (Saved Views, Search, Freshness)
// -------------------------------------------------------------------------

type CommandQueueService struct {
	store  *FileCommandStore
	owner  Owner
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewCommandQueueService(store *FileCommandStore, owner Owner, policy CommandClass2PolicyPort) (*CommandQueueService, error) {
	if store == nil || owner == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &CommandQueueService{store: store, owner: owner, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type SaveCommandViewRequest struct {
	ViewID           string
	ExpectedRevision uint64
	Name             string
	BaseView         View
	StatusFilter     string
	OwnerFilter      string
	GroupBy          string
	SortOrder        string
	SearchQuery      string
	Columns          []CommandSavedViewColumn
	SharedWith       []string
	Version          string
}

func isCanonicalCommandView(v View) bool {
	switch v {
	case All, Incidents, Tasks, Unassigned, SLARisk, MyWork:
		return true
	default:
		return false
	}
}

func (s *CommandQueueService) SaveView(ctx context.Context, caller CommandCallerContext, req SaveCommandViewRequest) (CommandSavedViewRecord, error) {
	viewID := req.ViewID
	if viewID == "" {
		viewID = newCommandID("cmdview")
	}
	sharedWith, err := cmdSanitizeActors(req.SharedWith, caller.ActorRef)
	if !cmdValidStrictID(viewID) || !cmdValidFreeText(req.Name, 120) || !cmdValidStrictID(req.Version) ||
		!isCanonicalCommandView(req.BaseView) || err != nil ||
		!cmdValidOptionalText(req.SearchQuery, 200) ||
		(req.StatusFilter != "" && !cmdValidStrictID(req.StatusFilter)) ||
		(req.OwnerFilter != "" && !cmdValidStrictID(req.OwnerFilter)) ||
		(req.GroupBy != "" && req.GroupBy != "type" && req.GroupBy != "status") ||
		(req.SortOrder != "" && req.SortOrder != "newest" && req.SortOrder != "oldest") {
		return CommandSavedViewRecord{}, ErrCommandInvalidInput
	}
	for _, col := range req.Columns {
		if col.AccessDecision != "allow" || !cmdValidStrictID(col.Name) || (col.RequiredPerm != "" && !cmdValidStrictID(col.RequiredPerm)) {
			return CommandSavedViewRecord{}, ErrCommandInvalidInput
		}
	}
	if len(sharedWith) > 0 && !cmdHasPerm(caller.Permissions, PermCommandSavedViewShare) {
		return CommandSavedViewRecord{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermSharedSavedViewManage, "CAP-CMD-101", "command-saved-view.save", viewID); err != nil {
		return CommandSavedViewRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, viewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandSavedViewRecord{}, err
	}
	defer unlock()
	now := s.now()
	prev, exists := s.store.savedViews[k]
	if exists {
		if prev.OwnerRef != caller.ActorRef {
			return CommandSavedViewRecord{}, ErrCommandUnauthorized
		}
		if prev.Revoked {
			return CommandSavedViewRecord{}, fmt.Errorf("%w: revoked saved view cannot be resurrected", ErrCommandInvariant)
		}
		if req.ExpectedRevision != 0 && prev.Revision != req.ExpectedRevision {
			return CommandSavedViewRecord{}, ErrCommandConflict
		}
	}
	rec := CommandSavedViewRecord{
		ViewID:         viewID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		Name:           strings.TrimSpace(req.Name),
		OwnerRef:       caller.ActorRef,
		SharedWith:     sharedWith,
		BaseView:       req.BaseView,
		StatusFilter:   req.StatusFilter,
		OwnerFilter:    req.OwnerFilter,
		GroupBy:        req.GroupBy,
		SortOrder:      req.SortOrder,
		SearchQuery:    strings.TrimSpace(req.SearchQuery),
		Columns:        append([]CommandSavedViewColumn(nil), req.Columns...),
		Version:        req.Version,
		SchemaVersion:  1,
		Revision:       prev.Revision + 1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if exists {
		rec.CreatedAt = prev.CreatedAt
		rec.AuditTrail = append([]CommandAuditEntry(nil), prev.AuditTrail...)
	}
	rec.AuditTrail = append(rec.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "command-saved-view.save", Capability: "CAP-CMD-101", TargetKind: "saved-view", TargetID: viewID,
		CorrelationID: caller.CorrelationID,
	})
	s.store.savedViews[k] = cloneCommandSavedView(rec)
	if err := s.store.persistLocked(); err != nil {
		if exists {
			s.store.savedViews[k] = prev
		} else {
			delete(s.store.savedViews, k)
		}
		return CommandSavedViewRecord{}, err
	}
	return cloneCommandSavedView(rec), nil
}

func (s *CommandQueueService) RevokeView(ctx context.Context, caller CommandCallerContext, viewID, rationale string) (CommandSavedViewRecord, error) {
	if !cmdValidStrictID(viewID) || !cmdValidFreeText(rationale, 500) {
		return CommandSavedViewRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermSharedSavedViewManage, "CAP-CMD-101", "command-saved-view.revoke", viewID); err != nil {
		return CommandSavedViewRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, viewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandSavedViewRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.savedViews[k]
	if !ok {
		return CommandSavedViewRecord{}, ErrCommandNotFound
	}
	if orig.OwnerRef != caller.ActorRef {
		return CommandSavedViewRecord{}, ErrCommandUnauthorized
	}
	if orig.Revoked {
		return CommandSavedViewRecord{}, ErrCommandConflict
	}
	now := s.now()
	updated := cloneCommandSavedView(orig)
	updated.Revoked = true
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "command-saved-view.revoke", Capability: "CAP-CMD-101", TargetKind: "saved-view", TargetID: viewID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.savedViews[k] = cloneCommandSavedView(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.savedViews[k] = orig
		return CommandSavedViewRecord{}, err
	}
	return cloneCommandSavedView(updated), nil
}

type QueryWorkQueueRequest struct {
	ViewKey       string // One of the 6 canonical views, or legacy "team-load" (triggers CMD-IWQ-005 migration notice)
	SavedViewID   string
	StatusFilter  string
	OwnerFilter   string
	GroupBy       string
	SortOrder     string
	SearchQuery   string
	SelectedToken string // e.g. "Incident:inc-1" or "Task:tsk-1"
	Columns       []CommandSavedViewColumn
	Dirty         bool
	Cursor        string
}

type WorkQueueQueryResponse struct {
	Result                  Result   `json:"result"`
	ViewStates              []string `json:"view_states,omitempty"`
	MigrationNotice         string   `json:"migration_notice,omitempty"`
	VisibleColumns          []string `json:"visible_columns,omitempty"`
	StrippedColumns         []string `json:"stripped_columns,omitempty"`
	SearchQuery             string   `json:"search_query,omitempty"`
	AppliedSavedViewID      string   `json:"applied_saved_view_id,omitempty"`
	AppliedSavedViewVersion string   `json:"applied_saved_view_version,omitempty"`
	ValidFieldsPreserved    bool     `json:"valid_fields_preserved"`
}

// QueryWorkQueue executes a unified CAP-CMD-101 / CAP-CMD-109 Work Queue query with Saved View
// resolution, CMD-IWQ-005 legacy team-load migration notice, column-level ACL stripping, search,
// inspector enrichment, and explicit stale/partial/permission-reduced/dirty indicators.
func (s *CommandQueueService) QueryWorkQueue(ctx context.Context, caller CommandCallerContext, req QueryWorkQueueRequest) (WorkQueueQueryResponse, error) {
	if ctx == nil || ctx.Err() != nil {
		return WorkQueueQueryResponse{}, ErrCommandUnauthorized
	}
	if _, err := cmdValidateCaller(caller); err != nil {
		return WorkQueueQueryResponse{}, err
	}
	if !cmdHasPerm(caller.Permissions, PermCommandRead) && !cmdHasPerm(caller.Permissions, PermIncidentRead) {
		return WorkQueueQueryResponse{}, ErrCommandUnauthorized
	}
	if !cmdValidOptionalText(req.SearchQuery, 200) {
		return WorkQueueQueryResponse{}, ErrCommandInvalidInput
	}
	for _, col := range req.Columns {
		if col.AccessDecision != "allow" || !cmdValidStrictID(col.Name) || (col.RequiredPerm != "" && !cmdValidStrictID(col.RequiredPerm)) {
			return WorkQueueQueryResponse{}, ErrCommandInvalidInput
		}
	}
	resp := WorkQueueQueryResponse{ValidFieldsPreserved: true}
	view := View(req.ViewKey)
	statusFilter := req.StatusFilter
	ownerFilter := req.OwnerFilter
	groupBy := req.GroupBy
	sortOrder := req.SortOrder
	searchQ := strings.TrimSpace(req.SearchQuery)
	cols := append([]CommandSavedViewColumn(nil), req.Columns...)

	if req.SavedViewID != "" {
		if !cmdValidStrictID(req.SavedViewID) {
			return WorkQueueQueryResponse{}, ErrCommandInvalidInput
		}
		if !cmdHasPerm(caller.Permissions, PermSharedSavedViewRead) {
			return WorkQueueQueryResponse{}, ErrCommandUnauthorized
		}
		sv, ok := s.store.GetSavedView(caller.TenantRef, caller.EnvironmentRef, req.SavedViewID)
		if !ok || sv.Revoked {
			return WorkQueueQueryResponse{}, ErrCommandNotFound
		}
		canUse := sv.OwnerRef == caller.ActorRef || cmdHasScope(sv.SharedWith, caller.ActorRef)
		if !canUse {
			return WorkQueueQueryResponse{}, ErrCommandUnauthorized
		}
		if view == "" {
			view = sv.BaseView
		}
		if statusFilter == "" {
			statusFilter = sv.StatusFilter
		}
		if ownerFilter == "" {
			ownerFilter = sv.OwnerFilter
		}
		if groupBy == "" {
			groupBy = sv.GroupBy
		}
		if sortOrder == "" {
			sortOrder = sv.SortOrder
		}
		if searchQ == "" {
			searchQ = sv.SearchQuery
		}
		if len(cols) == 0 {
			cols = append([]CommandSavedViewColumn(nil), sv.Columns...)
		}
		resp.AppliedSavedViewID = sv.ViewID
		resp.AppliedSavedViewVersion = sv.Version
	}

	if view == "" {
		view = All
	}
	// CMD-IWQ-005: legacy "team-load" is not one of the 6 canonical views; emit explicit migration notice to "all".
	if string(view) == "team-load" {
		view = All
		resp.ViewStates = append(resp.ViewStates, "schema-migrated")
		resp.MigrationNotice = "CMD-IWQ-005: legacy team-load view migrated to canonical view 'all'"
	}
	// Strip columns whose required permission the caller does not hold (CAP-CMD-101 permission-reduced).
	for _, col := range cols {
		if col.RequiredPerm != "" && !cmdHasPerm(caller.Permissions, col.RequiredPerm) {
			resp.StrippedColumns = append(resp.StrippedColumns, col.Name)
			continue
		}
		resp.VisibleColumns = append(resp.VisibleColumns, col.Name)
	}
	if len(resp.StrippedColumns) > 0 {
		resp.ViewStates = append(resp.ViewStates, "permission-reduced")
	}
	if req.Dirty {
		resp.ViewStates = append(resp.ViewStates, "dirty-view")
	}

	queryOwner := s.owner
	if searchQ != "" {
		queryOwner = &searchFilteredOwner{base: s.owner, store: s.store, needle: strings.ToLower(searchQ)}
		resp.SearchQuery = searchQ
	}
	proj, err := Project(ctx, queryOwner, Request{
		Principal:    caller.ActorRef,
		Tenant:       caller.TenantRef,
		Environment:  caller.EnvironmentRef,
		View:         view,
		StatusFilter: statusFilter,
		OwnerFilter:  ownerFilter,
		GroupBy:      groupBy,
		SortOrder:    sortOrder,
		Cursor:       req.Cursor,
	})
	if err != nil {
		return WorkQueueQueryResponse{}, err
	}
	if req.SelectedToken != "" {
		for i := range proj.Rows {
			if string(proj.Rows[i].Kind)+":"+proj.Rows[i].ID == req.SelectedToken {
				proj.Selected = &proj.Rows[i]
				break
			}
		}
		if proj.Selected == nil {
			return WorkQueueQueryResponse{}, ErrCommandNotFound
		}
		if err := enrichSelectedResult(ctx, s.owner, SessionScope{
			Principal: caller.ActorRef, Tenant: caller.TenantRef, Environment: caller.EnvironmentRef,
		}, &proj); err != nil {
			return WorkQueueQueryResponse{}, err
		}
	}
	if proj.ViewFreshness != nil && (proj.ViewFreshness.Stale > 0 || proj.ViewFreshness.Unavailable > 0) {
		resp.ViewStates = append(resp.ViewStates, "stale-view")
	}
	resp.Result = proj
	return resp, nil
}

// searchFilteredOwner applies text search prior to 50-row pagination while delegating CanRead
// unconditionally to the base authoritative Owner so unauthorized items are never disclosed.
type searchFilteredOwner struct {
	base   Owner
	store  *FileCommandStore
	needle string
}

func (f *searchFilteredOwner) List(ctx context.Context, tenant, environment string) ([]Item, error) {
	items, err := f.base.List(ctx, tenant, environment)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(items))
	for _, it := range items {
		matched := strings.Contains(strings.ToLower(it.ID), f.needle) ||
			strings.Contains(strings.ToLower(it.Owner), f.needle) ||
			strings.Contains(strings.ToLower(it.Status), f.needle)
		if !matched && it.Kind == Incident {
			if inc, ok := f.store.GetIncident(tenant, environment, it.ID); ok {
				matched = strings.Contains(strings.ToLower(inc.Title), f.needle)
			}
		} else if !matched && it.Kind == Task {
			if tsk, ok := f.store.GetTask(tenant, environment, it.ID); ok {
				matched = strings.Contains(strings.ToLower(tsk.Title), f.needle)
			}
		}
		if matched {
			out = append(out, it)
		}
	}
	return out, nil
}

func (f *searchFilteredOwner) CanRead(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (bool, error) {
	return f.base.CanRead(ctx, principal, tenant, environment, kind, id)
}

func (s *CommandQueueService) itemSourceFreshness(tenantRef, envRef string, kind Kind, id string) (*SourceFreshness, error) {
	if kind == Incident {
		inc, ok := s.store.GetIncident(tenantRef, envRef, id)
		if !ok {
			return nil, ErrCommandNotFound
		}
		return inc.SourceFreshness, nil
	}
	if kind == Task {
		tsk, ok := s.store.GetTask(tenantRef, envRef, id)
		if !ok {
			return nil, ErrCommandNotFound
		}
		return tsk.SourceFreshness, nil
	}
	return nil, ErrCommandInvalidInput
}

// EvaluateItemFreshness computes deterministic CAP-CMD-109 freshness for a single Incident or Task.
func (s *CommandQueueService) EvaluateItemFreshness(tenantRef, envRef string, kind Kind, id string) (*FreshnessProjection, error) {
	sf, err := s.itemSourceFreshness(tenantRef, envRef, kind, id)
	if err != nil {
		return nil, err
	}
	if sf == nil {
		return &FreshnessProjection{State: "unknown", Source: "unreported"}, nil
	}
	return sourceFreshness(sf, s.now())
}

// RequireFreshForMutation blocks unsafe CAP-CMD-109 mutations when the item's authoritative
// source freshness is malformed, stale, or source-unavailable.
func (s *CommandQueueService) RequireFreshForMutation(tenantRef, envRef string, kind Kind, id string) (*FreshnessProjection, error) {
	sf, err := s.itemSourceFreshness(tenantRef, envRef, kind, id)
	if err != nil {
		return nil, err
	}
	return checkFreshnessForMutation(sf, s.now())
}

type AcknowledgeStalenessResult struct {
	Ack              StalenessAck `json:"ack"`
	RefreshRequested bool         `json:"refresh_requested"`
	ValidationTaskID string       `json:"validation_task_id,omitempty"`
	FreshnessRemains string       `json:"freshness_remains"`
}

// AcknowledgeStaleness records an explicit CAP-CMD-109 staleness acknowledgement and optional refresh/validation
// hook WITHOUT EVER marking stale or unavailable data as "current".
func (s *CommandQueueService) AcknowledgeStaleness(ctx context.Context, caller CommandCallerContext, kind Kind, id, rationale string, createValidationTask bool) (AcknowledgeStalenessResult, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(id) || !cmdValidFreeText(rationale, 500) {
		return AcknowledgeStalenessResult{}, ErrCommandInvalidInput
	}
	if createValidationTask && !cmdHasPerm(caller.Permissions, PermTaskManage) {
		return AcknowledgeStalenessResult{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-109", "freshness.acknowledge-staleness", id); err != nil {
		return AcknowledgeStalenessResult{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return AcknowledgeStalenessResult{}, err
	}
	defer unlock()
	now := s.now()

	var sf *SourceFreshness
	var origInc CommandIncidentRecord
	var origTsk CommandTaskRecord
	if kind == Incident {
		inc, ok := s.store.incidents[k]
		if !ok {
			return AcknowledgeStalenessResult{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			return AcknowledgeStalenessResult{}, ErrCommandInvariant
		}
		origInc = inc
		sf = inc.SourceFreshness
	} else {
		tsk, ok := s.store.tasks[k]
		if !ok {
			return AcknowledgeStalenessResult{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			return AcknowledgeStalenessResult{}, ErrCommandInvariant
		}
		origTsk = tsk
		sf = tsk.SourceFreshness
	}
	proj := &FreshnessProjection{State: "unknown", Source: "unreported"}
	if sf != nil {
		p, fErr := sourceFreshness(sf, now)
		if fErr != nil {
			return AcknowledgeStalenessResult{}, fErr
		}
		proj = p
	}
	ack := StalenessAck{
		AckID:          newCommandID("sack"),
		ActorRef:       caller.ActorRef,
		ObservedState:  proj.State,
		Rationale:      strings.TrimSpace(rationale),
		MarkedCurrent:  false, // Canonical invariant: acknowledgement NEVER converts stale to current!
		AcknowledgedAt: now,
	}
	var valTaskID string
	var createdTaskKey *cmdScopedKey
	if createValidationTask {
		valTaskID = newCommandID("tsk")
		ack.ValidationTask = valTaskID
		tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, valTaskID}
		tRec := CommandTaskRecord{
			TaskID:         valTaskID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			DeploymentMode: caller.DeploymentMode,
			Title:          "Validate stale source for " + id,
			ExpectedResult: "Confirm fresh source snapshot before unsafe coordination mutations",
			SourceKind:     strings.ToLower(string(kind)),
			SourceID:       id,
			OwnerRef:       caller.ActorRef,
			State:          TaskOpen,
			SourceMutated:  false,
			Revision:       1,
			CreatedAt:      now,
			UpdatedAt:      now,
			AuditTrail: []CommandAuditEntry{{
				AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
				Action: "task.create-staleness-validation", Capability: "CAP-CMD-109", TargetKind: "task", TargetID: valTaskID,
				Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
			}},
		}
		if tRec.DeploymentMode == "" {
			tRec.DeploymentMode = DeploymentInternal
		}
		if kind == Incident {
			tRec.IncidentID = id
		}
		s.store.tasks[tk] = cloneTaskRecord(tRec)
		createdTaskKey = &tk
	}
	if kind == Incident {
		upd := cloneIncidentRecord(origInc)
		upd.StalenessAcks = append(upd.StalenessAcks, ack)
		if valTaskID != "" {
			upd.LinkedTaskIDs = append(upd.LinkedTaskIDs, valTaskID)
		}
		upd.Revision++
		upd.UpdatedAt = now
		upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "freshness.acknowledge-staleness", Capability: "CAP-CMD-109", TargetKind: "incident", TargetID: id,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[k] = cloneIncidentRecord(upd)
		if err := s.store.persistLocked(); err != nil {
			s.store.incidents[k] = origInc
			if createdTaskKey != nil {
				delete(s.store.tasks, *createdTaskKey)
			}
			return AcknowledgeStalenessResult{}, err
		}
	} else {
		upd := cloneTaskRecord(origTsk)
		upd.StalenessAcks = append(upd.StalenessAcks, ack)
		upd.Revision++
		upd.UpdatedAt = now
		upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "freshness.acknowledge-staleness", Capability: "CAP-CMD-109", TargetKind: "task", TargetID: id,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.tasks[k] = cloneTaskRecord(upd)
		if err := s.store.persistLocked(); err != nil {
			s.store.tasks[k] = origTsk
			if createdTaskKey != nil {
				delete(s.store.tasks, *createdTaskKey)
			}
			return AcknowledgeStalenessResult{}, err
		}
	}
	return AcknowledgeStalenessResult{
		Ack:              ack,
		RefreshRequested: true,
		ValidationTaskID: valTaskID,
		FreshnessRemains: proj.State,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-102: AssignmentService (Propose, Assign, Accept, Decline, Release, Reassign)
// -------------------------------------------------------------------------

type AssignmentService struct {
	store  *FileCommandStore
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewAssignmentService(store *FileCommandStore, policy CommandClass2PolicyPort) (*AssignmentService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &AssignmentService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type ProposeAssignmentRequest struct {
	Kind          Kind
	TargetID      string
	ProposedOwner string
	ProposedTeam  string
	Rationale     string
	AIProposed    bool
	AgentRef      string
	AgentVersion  string
}

// ProposeAssignment records a non-effective assignment proposal (human or AI) without mutating OwnerRef.
func (s *AssignmentService) ProposeAssignment(ctx context.Context, caller CommandCallerContext, req ProposeAssignmentRequest) (AssignmentProposal, error) {
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.TargetID) ||
		!cmdValidStrictID(req.ProposedOwner) || (req.ProposedTeam != "" && !cmdValidStrictID(req.ProposedTeam)) ||
		!cmdValidFreeText(req.Rationale, 500) ||
		(req.AIProposed && (!cmdValidStrictID(req.AgentRef) || !cmdValidStrictID(req.AgentVersion))) {
		return AssignmentProposal{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-102", "assignment.propose", req.TargetID); err != nil {
		return AssignmentProposal{}, err
	}
	agentRef, agentVer := "", ""
	if req.AIProposed {
		agentRef, agentVer = req.AgentRef, req.AgentVersion
	}
	prop := AssignmentProposal{
		ProposalID:    newCommandID("asgnprop"),
		ProposedOwner: req.ProposedOwner,
		ProposedTeam:  req.ProposedTeam,
		ProposedBy:    caller.ActorRef,
		AIProposed:    req.AIProposed,
		AgentRef:      agentRef,
		AgentVersion:  agentVer,
		Rationale:     strings.TrimSpace(req.Rationale),
		Effective:     false,
		Status:        "pending",
	}
	err := s.mutateTarget(ctx, caller, req.Kind, req.TargetID, 0, "assignment.propose", "CAP-CMD-102", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			prop.CreatedAt = now
			inc.Proposals = append(inc.Proposals, prop)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			prop.CreatedAt = now
			tsk.Proposals = append(tsk.Proposals, prop)
			return nil
		},
	)
	if err != nil {
		return AssignmentProposal{}, err
	}
	return prop, nil
}

type AssignRequest struct {
	Kind             Kind
	TargetID         string
	ExpectedRevision uint64
	NewOwner         string
	NewTeam          string
	ProposalID       string // Optional: marks a pending proposal accepted
	Rationale        string
}

func (s *AssignmentService) Assign(ctx context.Context, caller CommandCallerContext, req AssignRequest) (uint64, error) {
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.TargetID) ||
		!cmdValidStrictID(req.NewOwner) || (req.NewTeam != "" && !cmdValidStrictID(req.NewTeam)) ||
		(req.ProposalID != "" && !cmdValidStrictID(req.ProposalID)) || !cmdValidFreeText(req.Rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	perm := PermIncidentManage
	if req.Kind == Task {
		perm = PermTaskManage
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, perm, "CAP-CMD-102", "assignment.assign", req.TargetID); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTarget(ctx, caller, req.Kind, req.TargetID, req.ExpectedRevision, "assignment.assign", "CAP-CMD-102", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if req.ProposalID != "" {
				if err := validatePendingProposalMatch(inc.Proposals, req.ProposalID, req.NewOwner); err != nil {
					return err
				}
			}
			if err := closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, req.NewOwner, req.NewTeam, caller.ActorRef, "CAP-CMD-102:assign", req.Rationale, now); err != nil {
				return err
			}
			inc.OwnerRef = req.NewOwner
			if req.NewTeam != "" {
				inc.TeamRef = req.NewTeam
			}
			if inc.State == IncidentNew || inc.State == IncidentTriaged {
				inc.PriorState = inc.State
				inc.State = IncidentAssigned
			}
			markProposalStatus(inc.Proposals, req.ProposalID, "accepted")
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if req.ProposalID != "" {
				if err := validatePendingProposalMatch(tsk.Proposals, req.ProposalID, req.NewOwner); err != nil {
					return err
				}
			}
			if err := closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, req.NewOwner, req.NewTeam, caller.ActorRef, "CAP-CMD-102:assign", req.Rationale, now); err != nil {
				return err
			}
			tsk.OwnerRef = req.NewOwner
			if req.NewTeam != "" {
				tsk.TeamRef = req.NewTeam
			}
			if tsk.State == TaskOpen {
				tsk.State = TaskAssigned
			}
			markProposalStatus(tsk.Proposals, req.ProposalID, "accepted")
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

// AcceptAssignment lets the assigned/proposed operator take ownership explicitly.
// Without a matching pending proposal, only unassigned or self-owned items may be accepted.
func (s *AssignmentService) AcceptAssignment(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, proposalID, rationale string) (uint64, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) ||
		(proposalID != "" && !cmdValidStrictID(proposalID)) || !cmdValidFreeText(rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-102", "assignment.accept", targetID); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTarget(ctx, caller, kind, targetID, expectedRev, "assignment.accept", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			team := inc.TeamRef
			if proposalID != "" {
				prop, ok := findPendingProposalFor(inc.Proposals, proposalID, caller.ActorRef)
				if !ok {
					return ErrCommandUnauthorized
				}
				if prop.ProposedTeam != "" {
					team = prop.ProposedTeam
				}
			} else if inc.OwnerRef != "" && inc.OwnerRef != caller.ActorRef {
				return ErrCommandUnauthorized
			}
			_ = closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, caller.ActorRef, team, caller.ActorRef, "CAP-CMD-102:accept", rationale, now)
			inc.OwnerRef = caller.ActorRef
			inc.TeamRef = team
			if inc.State == IncidentNew || inc.State == IncidentTriaged {
				inc.PriorState = inc.State
				inc.State = IncidentAssigned
			}
			markProposalStatus(inc.Proposals, proposalID, "accepted")
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			team := tsk.TeamRef
			if proposalID != "" {
				prop, ok := findPendingProposalFor(tsk.Proposals, proposalID, caller.ActorRef)
				if !ok {
					return ErrCommandUnauthorized
				}
				if prop.ProposedTeam != "" {
					team = prop.ProposedTeam
				}
			} else if tsk.OwnerRef != "" && tsk.OwnerRef != caller.ActorRef {
				return ErrCommandUnauthorized
			}
			_ = closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, caller.ActorRef, team, caller.ActorRef, "CAP-CMD-102:accept", rationale, now)
			tsk.OwnerRef = caller.ActorRef
			tsk.TeamRef = team
			if tsk.State == TaskOpen {
				tsk.State = TaskAssigned
			}
			markProposalStatus(tsk.Proposals, proposalID, "accepted")
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

func (s *AssignmentService) DeclineAssignmentProposal(ctx context.Context, caller CommandCallerContext, kind Kind, targetID, proposalID, rationale string) error {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidStrictID(proposalID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-102", "assignment.decline", targetID); err != nil {
		return err
	}
	return s.mutateTarget(ctx, caller, kind, targetID, 0, "assignment.decline", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			if !hasPendingProposalFor(inc.Proposals, proposalID, caller.ActorRef) {
				return ErrCommandNotFound
			}
			markProposalStatus(inc.Proposals, proposalID, "declined")
			return nil
		},
		func(tsk *CommandTaskRecord, _ time.Time) error {
			if !hasPendingProposalFor(tsk.Proposals, proposalID, caller.ActorRef) {
				return ErrCommandNotFound
			}
			markProposalStatus(tsk.Proposals, proposalID, "declined")
			return nil
		},
	)
}

func (s *AssignmentService) ReleaseAssignment(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, rationale string) (uint64, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidFreeText(rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-102", "assignment.release", targetID); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTarget(ctx, caller, kind, targetID, expectedRev, "assignment.release", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if inc.OwnerRef == "" {
				return ErrCommandConflict
			}
			if inc.OwnerRef != caller.ActorRef && !cmdHasPerm(caller.Permissions, PermIncidentManage) {
				return ErrCommandUnauthorized
			}
			_ = closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, "", inc.TeamRef, caller.ActorRef, "CAP-CMD-102:release", rationale, now)
			inc.OwnerRef = ""
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if tsk.OwnerRef == "" {
				return ErrCommandConflict
			}
			if tsk.OwnerRef != caller.ActorRef && !cmdHasPerm(caller.Permissions, PermTaskManage) {
				return ErrCommandUnauthorized
			}
			_ = closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, "", tsk.TeamRef, caller.ActorRef, "CAP-CMD-102:release", rationale, now)
			tsk.OwnerRef = ""
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

func closeAndAppendOwnershipPeriod(hist *[]OwnershipPeriod, owner, team, actor, prov, reason string, now time.Time) error {
	if n := len(*hist); n > 0 && (*hist)[n-1].EndedAt == nil {
		t := now
		(*hist)[n-1].EndedAt = &t
	}
	*hist = append(*hist, OwnershipPeriod{
		OwnerRef: owner, TeamRef: team, StartedAt: now, ChangedBy: actor, Provenance: prov, Reason: strings.TrimSpace(reason),
	})
	return nil
}

func findPendingProposalFor(props []AssignmentProposal, proposalID, actor string) (AssignmentProposal, bool) {
	for _, p := range props {
		if p.ProposalID == proposalID && p.Status == "pending" && p.ProposedOwner == actor {
			return p, true
		}
	}
	return AssignmentProposal{}, false
}

func hasPendingProposalFor(props []AssignmentProposal, proposalID, actor string) bool {
	_, ok := findPendingProposalFor(props, proposalID, actor)
	return ok
}

func validatePendingProposalMatch(props []AssignmentProposal, proposalID, expectedOwner string) error {
	for _, p := range props {
		if p.ProposalID == proposalID {
			if p.Status != "pending" || p.ProposedOwner != expectedOwner {
				return ErrCommandConflict
			}
			return nil
		}
	}
	return ErrCommandNotFound
}

func markProposalStatus(props []AssignmentProposal, proposalID, status string) {
	if proposalID == "" {
		return
	}
	for i := range props {
		if props[i].ProposalID == proposalID && props[i].Status == "pending" {
			props[i].Status = status
		}
	}
}

func (s *AssignmentService) mutateTarget(
	ctx context.Context,
	caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64,
	action, capID, rationale string,
	onIncident func(*CommandIncidentRecord, time.Time) error,
	onTask func(*CommandTaskRecord, time.Time) error,
) error {
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, targetID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	now := s.now()
	if kind == Incident {
		orig, ok := s.store.incidents[k]
		if !ok {
			return ErrCommandNotFound
		}
		if orig.State == IncidentClosed {
			return fmt.Errorf("%w: closed Incident cannot be mutated without reopening", ErrCommandInvariant)
		}
		if expectedRev != 0 && orig.Revision != expectedRev {
			return ErrCommandConflict
		}
		upd := cloneIncidentRecord(orig)
		if err := onIncident(&upd, now); err != nil {
			return err
		}
		upd.Revision++
		upd.UpdatedAt = now
		upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: action, Capability: capID, TargetKind: "incident", TargetID: targetID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[k] = cloneIncidentRecord(upd)
		if err := s.store.persistLocked(); err != nil {
			s.store.incidents[k] = orig
			return err
		}
		return nil
	}
	orig, ok := s.store.tasks[k]
	if !ok {
		return ErrCommandNotFound
	}
	if orig.State.IsTerminal() {
		return fmt.Errorf("%w: terminal Task cannot be mutated without reopening", ErrCommandInvariant)
	}
	if expectedRev != 0 && orig.Revision != expectedRev {
		return ErrCommandConflict
	}
	upd := cloneTaskRecord(orig)
	if err := onTask(&upd, now); err != nil {
		return err
	}
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: action, Capability: capID, TargetKind: "task", TargetID: targetID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.tasks[k] = cloneTaskRecord(upd)
	if err := s.store.persistLocked(); err != nil {
		s.store.tasks[k] = orig
		return err
	}
	return nil
}

// -------------------------------------------------------------------------
// CAP-CMD-103: OwnershipService (Product Owner vs Operational Ownership)
// -------------------------------------------------------------------------

type OwnershipService struct {
	store  *FileCommandStore
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewOwnershipService(store *FileCommandStore, policy CommandClass2PolicyPort) (*OwnershipService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &OwnershipService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type RegisterCanonicalOwnershipRequest struct {
	Kind              Kind
	ObjectID          string
	ProductOwner      string
	RegisterSource    string
	RegisterVersion   string
	IdentityStatus    string // "resolved", "identity-unresolved", "unknown"
	GovernApproverRef string // Strictly distinct from operational assignee
}

// RegisterCanonicalOwnership stores Product Owner & distinct Govern Approver in the canonical register
// without altering operational assignee or granting read permissions.
func (s *OwnershipService) RegisterCanonicalOwnership(ctx context.Context, caller CommandCallerContext, req RegisterCanonicalOwnershipRequest) (CanonicalOwnershipRecord, error) {
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.ObjectID) ||
		!cmdValidStrictID(req.RegisterSource) || !cmdValidBoundedID(req.RegisterVersion, 96) ||
		(req.ProductOwner != "" && !cmdValidStrictID(req.ProductOwner)) ||
		(req.GovernApproverRef != "" && !cmdValidStrictID(req.GovernApproverRef)) ||
		(req.IdentityStatus != "resolved" && req.IdentityStatus != "identity-unresolved" && req.IdentityStatus != "unknown") {
		return CanonicalOwnershipRecord{}, ErrCommandInvalidInput
	}
	if req.IdentityStatus == "resolved" && req.ProductOwner == "" {
		return CanonicalOwnershipRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermSharedEntityManage, "CAP-CMD-103", "ownership.register-canonical", req.ObjectID); err != nil {
		return CanonicalOwnershipRecord{}, err
	}
	now := s.now()
	k := cmdTypedKey{caller.TenantRef, caller.EnvironmentRef, req.Kind, req.ObjectID}
	rec := CanonicalOwnershipRecord{
		Kind:              req.Kind,
		ObjectID:          req.ObjectID,
		TenantRef:         caller.TenantRef,
		EnvironmentRef:    caller.EnvironmentRef,
		ProductOwner:      req.ProductOwner,
		RegisterSource:    req.RegisterSource,
		RegisterVersion:   req.RegisterVersion,
		IdentityStatus:    req.IdentityStatus,
		GovernApproverRef: req.GovernApproverRef,
		UpdatedAt:         now,
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CanonicalOwnershipRecord{}, err
	}
	defer unlock()
	if req.Kind == Incident {
		if _, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.ObjectID}]; !ok {
			return CanonicalOwnershipRecord{}, ErrCommandNotFound
		}
	} else {
		if _, ok := s.store.tasks[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, req.ObjectID}]; !ok {
			return CanonicalOwnershipRecord{}, ErrCommandNotFound
		}
	}
	prev, had := s.store.canonicalOwnership[k]
	s.store.canonicalOwnership[k] = rec
	if err := s.store.persistLocked(); err != nil {
		if had {
			s.store.canonicalOwnership[k] = prev
		} else {
			delete(s.store.canonicalOwnership, k)
		}
		return CanonicalOwnershipRecord{}, err
	}
	return rec, nil
}

type UpdateOperationalOwnershipRequest struct {
	Kind             Kind
	ObjectID         string
	ExpectedRevision uint64
	OperationalOwner string
	TeamRef          string
	Contributors     []string
	Watchers         []string
	Provenance       string
	Rationale        string
}

func (s *OwnershipService) UpdateOperationalOwnership(ctx context.Context, caller CommandCallerContext, req UpdateOperationalOwnershipRequest) (uint64, error) {
	contribs, err1 := cmdSanitizeActors(req.Contributors, req.OperationalOwner)
	watchers, err2 := cmdSanitizeActors(req.Watchers, req.OperationalOwner)
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.ObjectID) ||
		(req.OperationalOwner != "" && !cmdValidStrictID(req.OperationalOwner)) ||
		(req.TeamRef != "" && !cmdValidStrictID(req.TeamRef)) ||
		!cmdValidFreeText(req.Provenance, 200) || !cmdValidFreeText(req.Rationale, 500) || err1 != nil || err2 != nil {
		return 0, ErrCommandInvalidInput
	}
	perm := PermIncidentManage
	if req.Kind == Task {
		perm = PermTaskManage
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, perm, "CAP-CMD-103", "ownership.update-operational", req.ObjectID); err != nil {
		return 0, err
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	var newRev uint64
	err := asgn.mutateTarget(ctx, caller, req.Kind, req.ObjectID, req.ExpectedRevision, "ownership.update-operational", "CAP-CMD-103", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if inc.OwnerRef != req.OperationalOwner || inc.TeamRef != req.TeamRef {
				_ = closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, req.OperationalOwner, req.TeamRef, caller.ActorRef, strings.TrimSpace(req.Provenance), req.Rationale, now)
			}
			inc.OwnerRef = req.OperationalOwner
			inc.TeamRef = req.TeamRef
			inc.ContributorRefs = contribs
			inc.WatcherRefs = watchers
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if tsk.OwnerRef != req.OperationalOwner || tsk.TeamRef != req.TeamRef {
				_ = closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, req.OperationalOwner, req.TeamRef, caller.ActorRef, strings.TrimSpace(req.Provenance), req.Rationale, now)
			}
			tsk.OwnerRef = req.OperationalOwner
			tsk.TeamRef = req.TeamRef
			tsk.ContributorRefs = contribs
			tsk.WatcherRefs = watchers
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

// -------------------------------------------------------------------------
// CAP-CMD-104: PriorityService (6 Separate Dimensions, Zero Score Merging)
// -------------------------------------------------------------------------

type PriorityService struct {
	store  *FileCommandStore
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewPriorityService(store *FileCommandStore, policy CommandClass2PolicyPort) (*PriorityService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &PriorityService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type UpdateCommandFactorsRequest struct {
	Kind             Kind
	ObjectID         string
	ExpectedRevision uint64
	Priority         string // Command-owned
	Urgency          string // Command-owned
	Impact           string // Command-owned
	// Attempted source-owned overrides MUST be rejected by invariant (CAP-CMD-104).
	AttemptedSeverity   string
	AttemptedConfidence string
	AttemptedSLARisk    string
	Rationale           string
}

// UpdateCommandFactors mutates ONLY Command-owned dimensions (priority, urgency, impact),
// forbidding local overwrite of source-owned severity, confidence, or SLA risk.
func (s *PriorityService) UpdateCommandFactors(ctx context.Context, caller CommandCallerContext, req UpdateCommandFactorsRequest) (AuthorizedFactors, error) {
	if req.AttemptedSeverity != "" || req.AttemptedConfidence != "" || req.AttemptedSLARisk != "" {
		return AuthorizedFactors{}, fmt.Errorf("%w: Command cannot mutate source-owned severity, confidence, or sla_risk", ErrCommandInvariant)
	}
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.ObjectID) ||
		!cmdValidFreeText(req.Rationale, 500) ||
		(req.Priority == "" && req.Urgency == "" && req.Impact == "") ||
		(req.Priority != "" && !cmdValidBoundedID(req.Priority, 64)) ||
		(req.Urgency != "" && !cmdValidBoundedID(req.Urgency, 96)) ||
		(req.Impact != "" && !cmdValidBoundedID(req.Impact, 96)) {
		return AuthorizedFactors{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-104", "factors.update-command", req.ObjectID); err != nil {
		return AuthorizedFactors{}, err
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	var updated AuthorizedFactors
	apply := func(f *AuthorizedFactors, now time.Time) {
		ts := now.UTC().Format(time.RFC3339Nano)
		if req.Priority != "" {
			f.Priority = &Dimension{Value: req.Priority, Source: "command:" + caller.ActorRef, ObservedAt: ts}
		}
		if req.Urgency != "" {
			f.Urgency = &Dimension{Value: req.Urgency, Source: "command:" + caller.ActorRef, ObservedAt: ts}
		}
		if req.Impact != "" {
			f.Impact = &Dimension{Value: req.Impact, Source: "command:" + caller.ActorRef, ObservedAt: ts}
		}
		updated = cloneAuthorizedFactors(*f)
	}
	err := asgn.mutateTarget(ctx, caller, req.Kind, req.ObjectID, req.ExpectedRevision, "factors.update-command", "CAP-CMD-104", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			apply(&inc.Factors, now)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			apply(&tsk.Factors, now)
			if req.Priority != "" {
				tsk.Priority = req.Priority
			}
			return nil
		},
	)
	return updated, err
}

func (s *PriorityService) RecordDivergenceExplanation(ctx context.Context, caller CommandCallerContext, incidentID string, dims []string, explanation string) (FactorDivergenceNote, error) {
	if !cmdValidStrictID(incidentID) || len(dims) < 2 || !cmdValidFreeText(explanation, 1000) {
		return FactorDivergenceNote{}, ErrCommandInvalidInput
	}
	for _, d := range dims {
		switch d {
		case "priority", "severity", "urgency", "impact", "confidence", "sla_risk":
		default:
			return FactorDivergenceNote{}, ErrCommandInvalidInput
		}
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-104", "factors.explain-divergence", incidentID); err != nil {
		return FactorDivergenceNote{}, err
	}
	note := FactorDivergenceNote{
		NoteID: newCommandID("div"), Dimensions: append([]string(nil), dims...),
		Explanation: strings.TrimSpace(explanation), AuthorRef: caller.ActorRef,
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	err := asgn.mutateTarget(ctx, caller, Incident, incidentID, 0, "factors.explain-divergence", "CAP-CMD-104", explanation,
		func(inc *CommandIncidentRecord, now time.Time) error {
			note.RecordedAt = now
			inc.DivergenceNotes = append(inc.DivergenceNotes, note)
			return nil
		}, nil)
	return note, err
}

func (s *PriorityService) SubmitFactorSuggestion(ctx context.Context, caller CommandCallerContext, incidentID, dimension, value, rationale string, aiProposed bool) (FactorSuggestion, error) {
	maxVal := 96
	if dimension == "priority" {
		maxVal = 64
	}
	if !cmdValidStrictID(incidentID) || (dimension != "priority" && dimension != "urgency" && dimension != "impact") ||
		!cmdValidBoundedID(value, maxVal) || !cmdValidFreeText(rationale, 500) {
		return FactorSuggestion{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-104", "factors.suggest", incidentID); err != nil {
		return FactorSuggestion{}, err
	}
	sug := FactorSuggestion{
		SuggestionID: newCommandID("fsug"), Dimension: dimension, Value: value,
		ProposedBy: caller.ActorRef, AIProposed: aiProposed, Rationale: strings.TrimSpace(rationale),
		AutoApplied: false,
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	err := asgn.mutateTarget(ctx, caller, Incident, incidentID, 0, "factors.suggest", "CAP-CMD-104", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			sug.CreatedAt = now
			inc.FactorSuggestions = append(inc.FactorSuggestions, sug)
			return nil
		}, nil)
	return sug, err
}

// ContestSourceFactor routes a severity/confidence contest back to the authoritative source owner
// without locally mutating the source value (CAP-CMD-104).
func (s *PriorityService) ContestSourceFactor(ctx context.Context, caller CommandCallerContext, incidentID, dimension, targetSource, rationale string) (SourceFactorContest, error) {
	if !cmdValidStrictID(incidentID) || (dimension != "severity" && dimension != "confidence") ||
		!cmdValidStrictID(targetSource) || !cmdValidFreeText(rationale, 500) {
		return SourceFactorContest{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-104", "factors.contest-source", incidentID); err != nil {
		return SourceFactorContest{}, err
	}
	var out SourceFactorContest
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	err := asgn.mutateTarget(ctx, caller, Incident, incidentID, 0, "factors.contest-source", "CAP-CMD-104", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			claimed := "unknown"
			if dimension == "severity" && inc.Factors.Severity != nil {
				claimed = inc.Factors.Severity.Value
			} else if dimension == "confidence" && inc.Factors.Confidence != nil {
				claimed = inc.Factors.Confidence.Value
			}
			out = SourceFactorContest{
				ContestID: newCommandID("fcont"), Dimension: dimension, ClaimedValue: claimed,
				TargetSource: targetSource, Rationale: strings.TrimSpace(rationale),
				AuthorRef: caller.ActorRef, SourceMutated: false, SubmittedAt: now,
			}
			inc.SourceContests = append(inc.SourceContests, out)
			return nil
		}, nil)
	return out, err
}

type PriorityManagementNavigation struct {
	TargetRoute    string `json:"target_route"`
	IncidentID     string `json:"incident_id"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	ReauthRequired bool   `json:"reauth_required"`
}

func (s *PriorityService) PreparePriorityManagementNavigation(caller CommandCallerContext, incidentID string) (PriorityManagementNavigation, error) {
	if _, err := cmdValidateCaller(caller); err != nil {
		return PriorityManagementNavigation{}, err
	}
	if !cmdValidStrictID(incidentID) {
		return PriorityManagementNavigation{}, ErrCommandInvalidInput
	}
	if !cmdHasPerm(caller.Permissions, PermIncidentRead) {
		return PriorityManagementNavigation{}, ErrCommandUnauthorized
	}
	if _, ok := s.store.GetIncident(caller.TenantRef, caller.EnvironmentRef, incidentID); !ok {
		return PriorityManagementNavigation{}, ErrCommandNotFound
	}
	return PriorityManagementNavigation{
		TargetRoute:    "/command/priority-management?incident=" + url.QueryEscape(incidentID),
		IncidentID:     incidentID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		ReauthRequired: true,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-105: SLAService (Deterministic Policy, Calendar, Pause/Resume, MSSP)
// -------------------------------------------------------------------------

type SLAService struct {
	store  *FileCommandStore
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewSLAService(store *FileCommandStore, policy CommandClass2PolicyPort) (*SLAService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &SLAService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *SLAService) RegisterPolicy(ctx context.Context, caller CommandCallerContext, pol SLAPolicyRecord) (SLAPolicyRecord, error) {
	mode, err := cmdValidateCaller(caller)
	if err != nil {
		return SLAPolicyRecord{}, err
	}
	if pol.DeploymentMode == "" {
		pol.DeploymentMode = mode
	}
	if !cmdValidStrictID(pol.PolicyID) || !cmdValidBoundedID(pol.Version, 96) ||
		!cmdValidStrictID(pol.PolicySource) || !cmdValidStrictID(pol.CalendarSource) ||
		!pol.DeploymentMode.IsValid() || pol.TargetSeconds <= 0 ||
		pol.AtRiskThresholdSeconds < 0 || pol.ApproachingSeconds < pol.AtRiskThresholdSeconds ||
		pol.ApproachingSeconds > pol.TargetSeconds {
		return SLAPolicyRecord{}, ErrCommandInvalidInput
	}
	if _, tzErr := time.LoadLocation(pol.Timezone); pol.Timezone == "" || tzErr != nil {
		return SLAPolicyRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermSettingsTenantManage, "CAP-CMD-105", "sla.register-policy", pol.PolicyID); err != nil {
		return SLAPolicyRecord{}, err
	}
	pol.TenantRef = caller.TenantRef
	pol.EnvironmentRef = caller.EnvironmentRef
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, pol.PolicyID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SLAPolicyRecord{}, err
	}
	defer unlock()
	pol.CreatedAt = s.now()
	prev, had := s.store.slaPolicies[k]
	s.store.slaPolicies[k] = pol
	if err := s.store.persistLocked(); err != nil {
		if had {
			s.store.slaPolicies[k] = prev
		} else {
			delete(s.store.slaPolicies, k)
		}
		return SLAPolicyRecord{}, err
	}
	return pol, nil
}

func (s *SLAService) AttachPolicy(ctx context.Context, caller CommandCallerContext, kind Kind, targetID, policyID, rationale string) error {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidStrictID(policyID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-105", "sla.attach-policy", targetID); err != nil {
		return err
	}
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	return asgn.mutateTarget(ctx, caller, kind, targetID, 0, "sla.attach-policy", "CAP-CMD-105", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, policyID}]
			if !ok {
				return ErrCommandNotFound
			}
			if pol.DeploymentMode != inc.DeploymentMode {
				return fmt.Errorf("%w: SLA policy deployment mode mismatch (%s != %s)", ErrCommandInvariant, pol.DeploymentMode, inc.DeploymentMode)
			}
			inc.SLAPolicyID = policyID
			return nil
		},
		func(tsk *CommandTaskRecord, _ time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, policyID}]
			if !ok {
				return ErrCommandNotFound
			}
			if pol.DeploymentMode != tsk.DeploymentMode {
				return fmt.Errorf("%w: SLA policy deployment mode mismatch (%s != %s)", ErrCommandInvariant, pol.DeploymentMode, tsk.DeploymentMode)
			}
			tsk.SLAPolicyID = policyID
			return nil
		},
	)
}

type SLABreachFollowUpResult struct {
	SLAState   string            `json:"sla_state"`
	Task       CommandTaskRecord `json:"task"`
	Escalation EscalationRecord  `json:"escalation"`
}

// CreateBreachFollowUp atomically creates a follow-up Task and hierarchical Escalation when
// an Incident or Task's live SLA evaluates to "at-risk" or "breached" (CAP-CMD-105).
func (s *SLAService) CreateBreachFollowUp(ctx context.Context, caller CommandCallerContext, kind Kind, targetID, recipientRef, rationale string) (SLABreachFollowUpResult, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidStrictID(recipientRef) || !cmdValidFreeText(rationale, 500) {
		return SLABreachFollowUpResult{}, ErrCommandInvalidInput
	}
	if !cmdHasPerm(caller.Permissions, PermSettingsTenantRead) || !cmdHasPerm(caller.Permissions, PermTaskManage) {
		return SLABreachFollowUpResult{}, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-105", "sla.create-breach-followup", targetID); err != nil {
		return SLABreachFollowUpResult{}, err
	}
	tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, targetID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SLABreachFollowUpResult{}, err
	}
	defer unlock()
	now := s.now()
	var policyID, preservedOwner string
	var createdAt time.Time
	var pauses []SLAPauseInterval
	var mode DeploymentMode
	var origInc *CommandIncidentRecord
	if kind == Incident {
		inc, ok := s.store.incidents[tk]
		if !ok {
			return SLABreachFollowUpResult{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			return SLABreachFollowUpResult{}, ErrCommandInvariant
		}
		policyID, preservedOwner, createdAt, pauses, mode = inc.SLAPolicyID, inc.OwnerRef, inc.CreatedAt, inc.SLAPauses, inc.DeploymentMode
		cp := cloneIncidentRecord(inc)
		origInc = &cp
	} else {
		tsk, ok := s.store.tasks[tk]
		if !ok {
			return SLABreachFollowUpResult{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			return SLABreachFollowUpResult{}, ErrCommandInvariant
		}
		policyID, preservedOwner, createdAt, pauses, mode = tsk.SLAPolicyID, tsk.OwnerRef, tsk.CreatedAt, tsk.SLAPauses, tsk.DeploymentMode
	}
	pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, policyID}]
	if !ok {
		return SLABreachFollowUpResult{}, ErrCommandInvariant
	}
	eval := evaluateSLADeterministic(pol, createdAt, pauses, now)
	if eval == nil || (eval.State != "at-risk" && eval.State != "breached") {
		return SLABreachFollowUpResult{}, fmt.Errorf("%w: follow-up requires at-risk or breached SLA", ErrCommandInvariant)
	}
	taskID := newCommandID("tsk")
	escID := newCommandID("esc")
	taskRec := CommandTaskRecord{
		TaskID:         taskID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		DeploymentMode: mode,
		Title:          fmt.Sprintf("SLA %s follow-up for %s", eval.State, targetID),
		ExpectedResult: "Restore SLA compliance or document approved mitigation",
		SourceKind:     "sla",
		SourceID:       targetID,
		OwnerRef:       recipientRef,
		Priority:       "p0",
		State:          TaskOpen,
		SourceMutated:  false,
		Revision:       1,
		CreatedAt:      now,
		UpdatedAt:      now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "sla.create-breach-task", Capability: "CAP-CMD-105", TargetKind: "task", TargetID: taskID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	if kind == Incident {
		taskRec.IncidentID = targetID
		updInc := cloneIncidentRecord(*origInc)
		updInc.LinkedTaskIDs = append(updInc.LinkedTaskIDs, taskID)
		updInc.Revision++
		updInc.UpdatedAt = now
		updInc.AuditTrail = append(updInc.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "sla.link-breach-followup-task", Capability: "CAP-CMD-105", TargetKind: "incident", TargetID: targetID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.incidents[tk] = updInc
	}
	escRec := EscalationRecord{
		EscalationID:       escID,
		TenantRef:          caller.TenantRef,
		EnvironmentRef:     caller.EnvironmentRef,
		TargetKind:         kind,
		TargetID:           targetID,
		Type:               EscalationHierarchical,
		State:              EscalationSent,
		InitiatedBy:        caller.ActorRef,
		PreservedOwnerRef:  preservedOwner,
		TargetRecipientRef: recipientRef,
		Rationale:          strings.TrimSpace(rationale),
		Notifications: []EscalationNotification{{
			NotificationID: newCommandID("enot"),
			RecipientRef:   recipientRef,
			Message:        fmt.Sprintf("SLA %s escalation for %s %s", eval.State, kind, targetID),
			SentAt:         now,
		}},
		LocalDecisionMade:   false,
		LocalActionExecuted: false,
		Revision:            1,
		CreatedAt:           now,
		UpdatedAt:           now,
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "sla.create-breach-escalation", Capability: "CAP-CMD-105", TargetKind: "escalation", TargetID: escID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	tKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
	eKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	s.store.tasks[tKey] = cloneTaskRecord(taskRec)
	s.store.escalations[eKey] = cloneEscalationRecord(escRec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.tasks, tKey)
		delete(s.store.escalations, eKey)
		if origInc != nil {
			s.store.incidents[tk] = *origInc
		}
		return SLABreachFollowUpResult{}, err
	}
	return SLABreachFollowUpResult{SLAState: eval.State, Task: cloneTaskRecord(taskRec), Escalation: cloneEscalationRecord(escRec)}, nil
}

func (s *SLAService) PauseSLA(ctx context.Context, caller CommandCallerContext, kind Kind, targetID, timezone, reason string) (*AuthorizedSLA, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidFreeText(reason, 256) {
		return nil, ErrCommandInvalidInput
	}
	if _, tzErr := time.LoadLocation(timezone); timezone == "" || tzErr != nil {
		return nil, ErrCommandInvalidInput
	}
	// CAP-CMD-105 §8, §21 (P1-2 / NEW-02): PauseSLA requires Command coordination AND Settings tenant policy
	// read+manage authority so bare perm.command.coordinate holders cannot pause SLAs or exfiltrate *AuthorizedSLA.
	if !cmdHasPerm(caller.Permissions, PermSettingsTenantRead) || !cmdHasPerm(caller.Permissions, PermSettingsTenantManage) {
		return nil, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-105", "sla.pause", targetID); err != nil {
		return nil, err
	}
	var evaluated *AuthorizedSLA
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	err := asgn.mutateTarget(ctx, caller, kind, targetID, 0, "sla.pause", "CAP-CMD-105", reason,
		func(inc *CommandIncidentRecord, now time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, inc.SLAPolicyID}]
			if !ok || !pol.Applicable || !pol.PauseAllowed {
				return fmt.Errorf("%w: SLA policy does not allow pause", ErrCommandInvariant)
			}
			if len(inc.SLAPauses) > 0 && inc.SLAPauses[len(inc.SLAPauses)-1].ResumedAt == nil {
				return ErrCommandConflict
			}
			inc.SLAPauses = append(inc.SLAPauses, SLAPauseInterval{
				PausedAt: now, ActorRef: caller.ActorRef, Reason: strings.TrimSpace(reason), Timezone: timezone,
			})
			evaluated = evaluateSLADeterministic(pol, inc.CreatedAt, inc.SLAPauses, now)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, tsk.SLAPolicyID}]
			if !ok || !pol.Applicable || !pol.PauseAllowed {
				return fmt.Errorf("%w: SLA policy does not allow pause", ErrCommandInvariant)
			}
			if len(tsk.SLAPauses) > 0 && tsk.SLAPauses[len(tsk.SLAPauses)-1].ResumedAt == nil {
				return ErrCommandConflict
			}
			tsk.SLAPauses = append(tsk.SLAPauses, SLAPauseInterval{
				PausedAt: now, ActorRef: caller.ActorRef, Reason: strings.TrimSpace(reason), Timezone: timezone,
			})
			evaluated = evaluateSLADeterministic(pol, tsk.CreatedAt, tsk.SLAPauses, now)
			return nil
		},
	)
	return evaluated, err
}

func (s *SLAService) ResumeSLA(ctx context.Context, caller CommandCallerContext, kind Kind, targetID, reason string) (*AuthorizedSLA, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || !cmdValidFreeText(reason, 256) {
		return nil, ErrCommandInvalidInput
	}
	// CAP-CMD-105 §8, §21 (P1-2 / NEW-02): ResumeSLA requires Command coordination AND Settings tenant policy
	// read+manage authority so bare perm.command.coordinate holders cannot resume SLAs or exfiltrate *AuthorizedSLA.
	if !cmdHasPerm(caller.Permissions, PermSettingsTenantRead) || !cmdHasPerm(caller.Permissions, PermSettingsTenantManage) {
		return nil, ErrCommandUnauthorized
	}
	if err := authorizeCommandMutation(ctx, s.policy, caller, PermCommandCoordinate, "CAP-CMD-105", "sla.resume", targetID); err != nil {
		return nil, err
	}
	var evaluated *AuthorizedSLA
	asgn := &AssignmentService{store: s.store, policy: s.policy, now: s.now}
	err := asgn.mutateTarget(ctx, caller, kind, targetID, 0, "sla.resume", "CAP-CMD-105", reason,
		func(inc *CommandIncidentRecord, now time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, inc.SLAPolicyID}]
			if !ok {
				return ErrCommandNotFound
			}
			n := len(inc.SLAPauses)
			if n == 0 || inc.SLAPauses[n-1].ResumedAt != nil {
				return ErrCommandConflict
			}
			t := now
			inc.SLAPauses[n-1].ResumedAt = &t
			evaluated = evaluateSLADeterministic(pol, inc.CreatedAt, inc.SLAPauses, now)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			pol, ok := s.store.slaPolicies[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, tsk.SLAPolicyID}]
			if !ok {
				return ErrCommandNotFound
			}
			n := len(tsk.SLAPauses)
			if n == 0 || tsk.SLAPauses[n-1].ResumedAt != nil {
				return ErrCommandConflict
			}
			t := now
			tsk.SLAPauses[n-1].ResumedAt = &t
			evaluated = evaluateSLADeterministic(pol, tsk.CreatedAt, tsk.SLAPauses, now)
			return nil
		},
	)
	return evaluated, err
}

// evaluateSLADeterministic computes exact remaining time, due date, and canonical SLA state
// accounting for pause history. Missing/inapplicable policies never fabricate "healthy".
func evaluateSLADeterministic(pol SLAPolicyRecord, startedAt time.Time, pauses []SLAPauseInterval, now time.Time) *AuthorizedSLA {
	obs := now.UTC().Format(time.RFC3339Nano)
	if !pol.Applicable {
		return &AuthorizedSLA{
			State: "not-applicable", PolicySource: pol.PolicySource, PolicyVersion: pol.Version,
			CalendarSource: pol.CalendarSource, ObservedAt: obs,
		}
	}
	var pausedDur time.Duration
	var activePause *SLAPauseInterval
	for i := range pauses {
		p := pauses[i]
		if p.ResumedAt == nil {
			activePause = &p
			if now.After(p.PausedAt) {
				pausedDur += now.Sub(p.PausedAt)
			}
		} else if p.ResumedAt.After(p.PausedAt) {
			pausedDur += p.ResumedAt.Sub(p.PausedAt)
		}
	}
	effectiveDue := startedAt.UTC().Add(time.Duration(pol.TargetSeconds)*time.Second + pausedDur)
	remaining := int64(effectiveDue.Sub(now.UTC()).Seconds())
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
