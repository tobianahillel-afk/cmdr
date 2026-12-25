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

// AuthorizeScope implements CommandLiveScopeAuthorizer when o.auth supports live scope checks.
func (o *CanonicalCommandOwner) AuthorizeScope(ctx context.Context, principal, tenant, environment string) (bool, error) {
	if o == nil || o.auth == nil || ctx == nil || ctx.Err() != nil {
		return false, ErrOwner
	}
	if scoper, ok := o.auth.(CommandLiveScopeAuthorizer); ok {
		return scoper.AuthorizeScope(ctx, principal, tenant, environment)
	}
	return true, nil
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

// CanReadSourceObject implements CommandSourceObjectAuthorizer, honoring per-object Alert/Signal revocations (CMD-02 / P1-4).
func (o *CanonicalCommandOwner) CanReadSourceObject(ctx context.Context, principal, tenant, environment, kind, id string) (bool, error) {
	if o == nil || o.auth == nil || ctx == nil || ctx.Err() != nil {
		return false, ErrOwner
	}
	if o.isRevoked(tenant, environment, kind, id) {
		return false, nil
	}
	perm := PermAlertRead
	if kind == "signal" {
		perm = PermSignalRead
	}
	return o.auth.HasPermission(ctx, principal, tenant, environment, perm)
}

func (o *CanonicalCommandOwner) List(ctx context.Context, tenant, environment string) ([]Item, error) {
	if o == nil || o.store == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrOwner
	}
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
		// CMD-02: Never populate principal-blind SLAAtRisk on List(); queue.Project consults
		// SLAOwner.ReadAuthorizedSLA per principal on View == SLARisk.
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
			SourceFreshness: cloneSourceFreshness(inc.SourceFreshness),
		})
	}
	for _, tsk := range o.store.tasks {
		if tsk.TenantRef != tenant || tsk.EnvironmentRef != environment {
			continue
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

// canReadSourceFactors resolves the independent Alert/Signal read permission(s) and per-object
// revocations required to disclose source-derived Severity/Confidence (CMD-02 / P1-4).
func (o *CanonicalCommandOwner) canReadSourceFactors(ctx context.Context, principal, tenant, environment string, alertIDs []string) (bool, error) {
	hasFound := false
	for _, aid := range alertIDs {
		al, ok := o.store.GetAlert(tenant, environment, aid)
		if !ok {
			continue
		}
		hasFound = true
		allowed, err := o.CanReadSourceObject(ctx, principal, tenant, environment, al.Kind, al.AlertID)
		if err != nil || !allowed {
			return false, err
		}
	}
	if !hasFound {
		ok, err := o.auth.HasPermission(ctx, principal, tenant, environment, PermAlertRead)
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
	var slaPolicyID, slaPolicyVersion string
	var createdAt time.Time
	var closedAt *time.Time
	var pauses []SLAPauseInterval
	var alertIDs []string
	if kind == Incident {
		inc, ok := o.store.GetIncident(tenant, environment, id)
		if !ok {
			return AuthorizedFactors{}, nil
		}
		raw = inc.Factors
		slaPolicyID = inc.SLAPolicyID
		slaPolicyVersion = inc.SLAPolicyVersion
		createdAt = inc.CreatedAt
		closedAt = incidentSLAClosureTime(inc)
		pauses = inc.SLAPauses
		alertIDs = inc.AlertIDs
	} else {
		tsk, ok := o.store.GetTask(tenant, environment, id)
		if !ok {
			return AuthorizedFactors{}, nil
		}
		raw = tsk.Factors
		slaPolicyID = tsk.SLAPolicyID
		slaPolicyVersion = tsk.SLAPolicyVersion
		createdAt = tsk.CreatedAt
		closedAt = taskSLAClosureTime(tsk)
		pauses = tsk.SLAPauses
		alertIDs = taskSourceAlertIDs(o.store, tenant, environment, tsk)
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
	canReadSLA, err := liveHasPerm(ctx, o.auth, CommandCallerContext{ActorRef: principal, TenantRef: tenant, EnvironmentRef: environment}, PermSettingsTenantRead)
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
			pol, ok := findPolicyForItem(o.store, tenant, environment, slaPolicyID, slaPolicyVersion)
			unlock()
			if ok {
				if sla := evaluateSLADeterministicV2(pol, createdAt, closedAt, pauses, o.now()); sla != nil {
					out.SLARisk = &Dimension{Value: sla.State, Source: pol.PolicySource, ObservedAt: sla.ObservedAt}
				}
			}
		}
	}
	return out, nil
}

func incidentSLAClosureTime(inc CommandIncidentRecord) *time.Time {
	if inc.State == IncidentClosed {
		if inc.ClosedAt != nil {
			t := *inc.ClosedAt
			return &t
		}
		t := inc.UpdatedAt
		return &t
	}
	if inc.State == IncidentResolved {
		if inc.ResolvedAt != nil {
			t := *inc.ResolvedAt
			return &t
		}
		t := inc.UpdatedAt
		return &t
	}
	return nil
}

func taskSLAClosureTime(tsk CommandTaskRecord) *time.Time {
	if tsk.State.IsTerminal() {
		if tsk.ClosedAt != nil {
			t := *tsk.ClosedAt
			return &t
		}
		t := tsk.UpdatedAt
		return &t
	}
	return nil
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
	canReadSLA, err := liveHasPerm(ctx, o.auth, CommandCallerContext{ActorRef: principal, TenantRef: tenant, EnvironmentRef: environment}, PermSettingsTenantRead)
	if err != nil || !canReadSLA {
		return nil, err
	}
	var policyID, policyVersion string
	var createdAt time.Time
	var closedAt *time.Time
	var pauses []SLAPauseInterval
	if kind == Incident {
		inc, ok := o.store.GetIncident(tenant, environment, id)
		if !ok {
			return nil, nil
		}
		policyID, policyVersion, createdAt, closedAt, pauses = inc.SLAPolicyID, inc.SLAPolicyVersion, inc.CreatedAt, incidentSLAClosureTime(inc), inc.SLAPauses
	} else {
		tsk, ok := o.store.GetTask(tenant, environment, id)
		if !ok {
			return nil, nil
		}
		policyID, policyVersion, createdAt, closedAt, pauses = tsk.SLAPolicyID, tsk.SLAPolicyVersion, tsk.CreatedAt, taskSLAClosureTime(tsk), tsk.SLAPauses
	}
	if policyID == "" {
		return &AuthorizedSLA{State: "unknown"}, nil
	}
	unlock, err := o.store.lockAndReload(ctx)
	if err != nil {
		return nil, err
	}
	pol, ok := findPolicyForItem(o.store, tenant, environment, policyID, policyVersion)
	unlock()
	if !ok {
		return &AuthorizedSLA{State: "unknown"}, nil
	}
	return evaluateSLADeterministicV2(pol, createdAt, closedAt, pauses, o.now()), nil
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
	store       *FileCommandStore
	owner       Owner
	auth        CommandAccessAuthorizer
	policy      CommandClass2PolicyPort
	refreshPort SourceRefreshPort
	now         func() time.Time
}

func NewCommandQueueService(store *FileCommandStore, owner Owner, policy CommandClass2PolicyPort) (*CommandQueueService, error) {
	if store == nil || owner == nil {
		return nil, ErrCommandStoreInvalid
	}
	var auth CommandAccessAuthorizer
	if a, ok := owner.(CommandAccessAuthorizer); ok {
		auth = a
	}
	return &CommandQueueService{store: store, owner: owner, auth: auth, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *CommandQueueService) WithAuthorizer(auth CommandAccessAuthorizer) *CommandQueueService {
	s.auth = auth
	return s
}

func (s *CommandQueueService) WithSourceRefreshPort(p SourceRefreshPort) *CommandQueueService {
	s.refreshPort = p
	return s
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
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermSharedSavedViewManage, "", viewID, "CAP-CMD-101", "command-saved-view.save"); err != nil {
		return CommandSavedViewRecord{}, err
	}
	if len(sharedWith) > 0 {
		okShare, sErr := liveHasPerm(ctx, s.auth, caller, PermCommandSavedViewShare)
		if sErr != nil || !okShare {
			return CommandSavedViewRecord{}, ErrCommandUnauthorized
		}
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
		if req.ExpectedRevision == 0 || prev.Revision != req.ExpectedRevision {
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

func (s *CommandQueueService) RevokeView(ctx context.Context, caller CommandCallerContext, viewID string, expectedRev uint64, rationale string) (CommandSavedViewRecord, error) {
	if !cmdValidStrictID(viewID) || expectedRev == 0 || !cmdValidFreeText(rationale, 500) {
		return CommandSavedViewRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermSharedSavedViewManage, "", viewID, "CAP-CMD-101", "command-saved-view.revoke"); err != nil {
		return CommandSavedViewRecord{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, viewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CommandSavedViewRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.savedViews[k]
	if !ok || orig.OwnerRef != caller.ActorRef {
		return CommandSavedViewRecord{}, ErrCommandNotFound
	}
	if orig.Revoked || orig.Revision != expectedRev {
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
	if s.auth == nil {
		return WorkQueueQueryResponse{}, ErrCommandUnauthorized
	}
	if err := checkLiveScope(ctx, s.auth, caller); err != nil {
		return WorkQueueQueryResponse{}, err
	}
	hasCmdRead, err := liveHasPerm(ctx, s.auth, caller, PermCommandRead)
	if err != nil {
		return WorkQueueQueryResponse{}, ErrCommandUnauthorized
	}
	hasIncRead, err := liveHasPerm(ctx, s.auth, caller, PermIncidentRead)
	if err != nil {
		return WorkQueueQueryResponse{}, ErrCommandUnauthorized
	}
	if !hasCmdRead && !hasIncRead {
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
		hasSVRead, svErr := liveHasPerm(ctx, s.auth, caller, PermSharedSavedViewRead)
		if svErr != nil || !hasSVRead {
			return WorkQueueQueryResponse{}, ErrCommandUnauthorized
		}
		sv, ok := s.store.GetSavedView(caller.TenantRef, caller.EnvironmentRef, req.SavedViewID)
		if !ok || sv.Revoked || (sv.OwnerRef != caller.ActorRef && !cmdHasScope(sv.SharedWith, caller.ActorRef)) {
			return WorkQueueQueryResponse{}, ErrCommandNotFound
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
	// Strip columns whose required permission the caller does not hold LIVE (CAP-CMD-101 permission-reduced).
	for _, col := range cols {
		if col.RequiredPerm != "" {
			hasCol, cErr := liveHasPerm(ctx, s.auth, caller, col.RequiredPerm)
			if cErr != nil || !hasCol {
				resp.StrippedColumns = append(resp.StrippedColumns, col.Name)
				continue
			}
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

// ReadAuthorizedSLA forwards SLA authorization checks so search-filtered SLARisk views
// enforce identical per-principal SLA access controls (CMD-02).
func (f *searchFilteredOwner) ReadAuthorizedSLA(ctx context.Context, principal, tenant, environment string, kind Kind, id string) (*AuthorizedSLA, error) {
	if slaOwner, ok := f.base.(SLAOwner); ok {
		return slaOwner.ReadAuthorizedSLA(ctx, principal, tenant, environment, kind, id)
	}
	return nil, nil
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
	Ack                   StalenessAck `json:"ack"`
	RefreshRequested      bool         `json:"refresh_requested"`       // True ONLY when SourceRefreshPort confirmed transmission (CMD-06)
	RefreshIntentRecorded bool         `json:"refresh_intent_recorded"` // Local durable outbox intent recorded
	RefreshTransmitted    bool         `json:"refresh_transmitted"`     // True ONLY upon verified owner receipt
	RefreshStatus         string       `json:"refresh_status"`          // "transmitted", "blocked-no-canonical-owner", "unavailable"
	RefreshReceiptID      string       `json:"refresh_receipt_id,omitempty"`
	RefreshOutboxID       string       `json:"refresh_outbox_id,omitempty"`
	ValidationTaskID      string       `json:"validation_task_id,omitempty"`
	FreshnessRemains      string       `json:"freshness_remains"`
}

// AcknowledgeStaleness records an explicit CAP-CMD-109 staleness acknowledgement with mandatory
// optimistic revision expectedRev > 0 (A07 P2-5) and dispatches a durable refresh intent via
// SourceRefreshPort WITHOUT EVER marking stale/unavailable data as "current" or fabricating
// RefreshRequested=true without owner transmission proof (CMD-06).
func (s *CommandQueueService) AcknowledgeStaleness(ctx context.Context, caller CommandCallerContext, kind Kind, id string, expectedRev uint64, rationale string, createValidationTask bool) (AcknowledgeStalenessResult, error) {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(id) || !cmdValidFreeText(rationale, 500) {
		return AcknowledgeStalenessResult{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, id, "CAP-CMD-109", "freshness.acknowledge-staleness"); err != nil {
		return AcknowledgeStalenessResult{}, err
	}
	if createValidationTask {
		okTM, tmErr := liveHasPerm(ctx, s.auth, caller, PermTaskManage)
		if tmErr != nil || !okTM {
			return AcknowledgeStalenessResult{}, ErrCommandUnauthorized
		}
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return AcknowledgeStalenessResult{}, err
	}
	now := s.now()

	var sf *SourceFreshness
	var origInc CommandIncidentRecord
	var origTsk CommandTaskRecord
	if kind == Incident {
		inc, ok := s.store.incidents[k]
		if !ok {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandInvariant
		}
		if inc.Revision != expectedRev {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandConflict
		}
		origInc = inc
		sf = inc.SourceFreshness
	} else {
		tsk, ok := s.store.tasks[k]
		if !ok {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandInvariant
		}
		if tsk.Revision != expectedRev {
			unlock()
			return AcknowledgeStalenessResult{}, ErrCommandConflict
		}
		origTsk = tsk
		sf = tsk.SourceFreshness
	}
	proj := &FreshnessProjection{State: "unknown", Source: "unreported"}
	if sf != nil {
		p, fErr := sourceFreshness(sf, now)
		if fErr != nil {
			unlock()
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
	outboxID := newCommandID("outbox")
	idemKey := "refresh-" + ack.AckID
	refreshStatus := "blocked-no-canonical-owner"
	obState := "blocked-no-canonical-owner"
	if s.refreshPort != nil {
		obState = "pending"
	}
	obRec := CommandOutboxRecord{
		OutboxID:       outboxID,
		IdempotencyKey: idemKey,
		Kind:           "freshness-refresh",
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		TargetKind:     string(kind),
		TargetID:       id,
		ActorRef:       caller.ActorRef,
		CorrelationID:  caller.CorrelationID,
		PayloadDigest:  computeCanonicalDigest("freshness-refresh", caller.ActorRef, string(kind), id, proj.Source, ack.AckID),
		State:          obState,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	var valTaskID string
	var createdTaskKey *cmdScopedKey
	var createdRelID string
	if createValidationTask {
		valTaskID = newCommandID("tsk")
		ack.ValidationTask = valTaskID
		tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, valTaskID}
		taskSourceKind := "incident"
		if kind == Task {
			taskSourceKind = "improvement"
		}
		tRec := CommandTaskRecord{
			TaskID:         valTaskID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			DeploymentMode: caller.DeploymentMode,
			Title:          "Validate stale source for " + id,
			ExpectedResult: "Confirm fresh source snapshot before unsafe coordination mutations",
			SourceKind:     taskSourceKind,
			SourceID:       id,
			OwnerRef:       caller.ActorRef,
			State:          TaskOpen,
			SourceMutated:  false,
			Revision:       1,
			CreatedAt:      now,
			UpdatedAt:      now,
			OwnershipHistory: []OwnershipPeriod{{
				OwnerRef: caller.ActorRef, StartedAt: now, ChangedBy: caller.ActorRef, Provenance: "CAP-CMD-109:staleness-validation",
			}},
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
		createdRelID = newCommandID("rel")
		if kind == Incident {
			s.store.relations[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, createdRelID}] = CommandRelationRecord{
				RelationID: createdRelID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
				RelationType: "incident-task", FromKind: string(Incident), FromID: id,
				ToKind: string(Task), ToID: valTaskID, ToOwner: "Command", Status: "active",
				CreatedBy: caller.ActorRef, CreatedAt: now,
			}
		} else {
			s.store.relations[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, createdRelID}] = CommandRelationRecord{
				RelationID: createdRelID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
				RelationType: "task-source-improvement", FromKind: string(Task), FromID: valTaskID,
				ToKind: string(Task), ToID: id, ToOwner: "Command", Status: "active",
				CreatedBy: caller.ActorRef, CreatedAt: now,
			}
		}
	}
	s.store.outbox[obKey] = obRec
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
			delete(s.store.outbox, obKey)
			if createdTaskKey != nil {
				delete(s.store.tasks, *createdTaskKey)
			}
			if createdRelID != "" {
				delete(s.store.relations, cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, createdRelID})
			}
			unlock()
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
			delete(s.store.outbox, obKey)
			if createdTaskKey != nil {
				delete(s.store.tasks, *createdTaskKey)
			}
			if createdRelID != "" {
				delete(s.store.relations, cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, createdRelID})
			}
			unlock()
			return AcknowledgeStalenessResult{}, err
		}
	}
	unlock()

	// Phase 2 & 3 (outside lock): dispatch refresh ONLY if authoritative SourceRefreshPort is wired.
	refreshTransmitted := false
	refreshReceiptID := ""
	if s.refreshPort != nil {
		recpt, rErr := s.refreshPort.RequestRefresh(ctx, caller, SourceRefreshRequest{
			OutboxID: outboxID, IdempotencyKey: idemKey,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			TargetKind: kind, TargetID: id, SourceRef: proj.Source,
			RequestedBy: caller.ActorRef, Rationale: strings.TrimSpace(rationale),
			CorrelationID: caller.CorrelationID,
		})
		unlock2, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return AcknowledgeStalenessResult{}, lErr
		}
		prevOB := s.store.outbox[obKey]
		curOB := prevOB
		curOB.Attempts++
		curOB.UpdatedAt = s.now()
		if rErr == nil && recpt.AuthoritativeOwnerConfirmed && recpt.Status == "transmitted" && cmdValidStrictID(recpt.ReceiptID) {
			refreshTransmitted = true
			refreshStatus = "transmitted"
			refreshReceiptID = recpt.ReceiptID
			curOB.State = "reconciled"
			curOB.ExternalRef = recpt.ReceiptID
			curOB.LastError = ""
		} else {
			refreshStatus = "unavailable"
			if recpt.Status == "blocked-no-canonical-owner" {
				refreshStatus = "blocked-no-canonical-owner"
			}
			curOB.State = refreshStatus
			if rErr != nil {
				curOB.LastError = rErr.Error()
			} else {
				curOB.LastError = "unconfirmed refresh receipt"
			}
		}
		s.store.outbox[obKey] = curOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.outbox[obKey] = prevOB
			unlock2()
			return AcknowledgeStalenessResult{}, pErr
		}
		unlock2()
	}
	return AcknowledgeStalenessResult{
		Ack:                   ack,
		RefreshRequested:      refreshTransmitted,
		RefreshIntentRecorded: true,
		RefreshTransmitted:    refreshTransmitted,
		RefreshStatus:         refreshStatus,
		RefreshReceiptID:      refreshReceiptID,
		RefreshOutboxID:       outboxID,
		ValidationTaskID:      valTaskID,
		FreshnessRemains:      proj.State,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-CMD-102: AssignmentService (Propose, Assign, Accept, Decline, Release, Reassign)
// -------------------------------------------------------------------------

type AssignmentService struct {
	store  *FileCommandStore
	auth   CommandAccessAuthorizer
	idRes  CommandIdentityResolverPort
	policy CommandClass2PolicyPort
	now    func() time.Time
}

func NewAssignmentService(store *FileCommandStore, policy CommandClass2PolicyPort) (*AssignmentService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &AssignmentService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *AssignmentService) WithAuthorizer(auth CommandAccessAuthorizer) *AssignmentService {
	s.auth = auth
	return s
}

func (s *AssignmentService) WithIdentityResolver(idRes CommandIdentityResolverPort) *AssignmentService {
	s.idRes = idRes
	return s
}

type ProposeAssignmentRequest struct {
	Kind             Kind
	TargetID         string
	ExpectedRevision uint64
	ProposedOwner    string
	ProposedTeam     string
	ExpiresAt        *time.Time
	Rationale        string
	AIProposed       bool
	AgentRef         string
	AgentVersion     string
}

// ProposeAssignment records a non-effective assignment proposal (human or AI) without mutating OwnerRef.
func (s *AssignmentService) ProposeAssignment(ctx context.Context, caller CommandCallerContext, req ProposeAssignmentRequest) (AssignmentProposal, error) {
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.TargetID) ||
		req.ExpectedRevision == 0 ||
		!cmdValidStrictID(req.ProposedOwner) || (req.ProposedTeam != "" && !cmdValidStrictID(req.ProposedTeam)) ||
		!cmdValidFreeText(req.Rationale, 500) ||
		(req.AIProposed && (!cmdValidStrictID(req.AgentRef) || !cmdValidStrictID(req.AgentVersion))) {
		return AssignmentProposal{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, req.Kind, req.TargetID, "CAP-CMD-102", "assignment.propose"); err != nil {
		return AssignmentProposal{}, err
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.ProposedOwner, req.ProposedTeam, false); err != nil {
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
	err := s.mutateTargetWithOptions(ctx, caller, req.Kind, req.TargetID, req.ExpectedRevision, true, "assignment.propose", "CAP-CMD-102", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			exp := now.Add(24 * time.Hour)
			if req.ExpiresAt != nil {
				if !req.ExpiresAt.After(now) {
					return ErrCommandInvalidInput
				}
				exp = req.ExpiresAt.UTC()
			}
			prop.CreatedAt = now
			prop.ExpiresAt = &exp
			prop.TargetRevision = inc.Revision + 1
			prop.TargetState = string(inc.State)
			inc.Proposals = append(inc.Proposals, prop)
			if inc.OwnerRef != "" {
				inc.AssignmentState = "reassignment-pending"
			}
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			exp := now.Add(24 * time.Hour)
			if req.ExpiresAt != nil {
				if !req.ExpiresAt.After(now) {
					return ErrCommandInvalidInput
				}
				exp = req.ExpiresAt.UTC()
			}
			prop.CreatedAt = now
			prop.ExpiresAt = &exp
			prop.TargetRevision = tsk.Revision + 1
			prop.TargetState = string(tsk.State)
			tsk.Proposals = append(tsk.Proposals, prop)
			if tsk.OwnerRef != "" {
				tsk.AssignmentState = "reassignment-pending"
			}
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
		req.ExpectedRevision == 0 ||
		!cmdValidStrictID(req.NewOwner) || (req.NewTeam != "" && !cmdValidStrictID(req.NewTeam)) ||
		(req.ProposalID != "" && !cmdValidStrictID(req.ProposalID)) || !cmdValidFreeText(req.Rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	perm := PermIncidentManage
	if req.Kind == Task {
		perm = PermTaskManage
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, perm, req.Kind, req.TargetID, "CAP-CMD-102", "assignment.assign"); err != nil {
		return 0, err
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.NewOwner, req.NewTeam, false); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTargetWithOptions(ctx, caller, req.Kind, req.TargetID, req.ExpectedRevision, true, "assignment.assign", "CAP-CMD-102", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if req.ProposalID != "" {
				if err := validatePendingProposalMatch(inc.Proposals, req.ProposalID, req.NewOwner, req.NewTeam, inc.Revision, string(inc.State), now); err != nil {
					return err
				}
			}
			effectiveTeam := req.NewTeam
			if effectiveTeam == "" {
				effectiveTeam = inc.TeamRef
			}
			if effectiveTeam != "" && req.NewTeam == "" {
				if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.NewOwner, effectiveTeam, false); err != nil {
					return err
				}
			}
			inc.OwnerRef = req.NewOwner
			if req.NewTeam != "" {
				inc.TeamRef = req.NewTeam
			}
			// CMD-07: Derive ownership history strictly from persisted OwnerRef/TeamRef!
			if err := closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, inc.OwnerRef, inc.TeamRef, caller.ActorRef, "CAP-CMD-102:assign", req.Rationale, now); err != nil {
				return err
			}
			inc.AssignmentState = "assigned"
			if inc.State == IncidentNew || inc.State == IncidentTriaged {
				inc.PriorState = inc.State
				inc.State = IncidentAssigned
			}
			markProposalStatus(inc.Proposals, req.ProposalID, "accepted")
			supersedePendingProposals(inc.Proposals, req.ProposalID, "superseded-by-assignment")
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if req.ProposalID != "" {
				if err := validatePendingProposalMatch(tsk.Proposals, req.ProposalID, req.NewOwner, req.NewTeam, tsk.Revision, string(tsk.State), now); err != nil {
					return err
				}
			}
			effectiveTeam := req.NewTeam
			if effectiveTeam == "" {
				effectiveTeam = tsk.TeamRef
			}
			if effectiveTeam != "" && req.NewTeam == "" {
				if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.NewOwner, effectiveTeam, false); err != nil {
					return err
				}
			}
			tsk.OwnerRef = req.NewOwner
			if req.NewTeam != "" {
				tsk.TeamRef = req.NewTeam
			}
			if err := closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, tsk.OwnerRef, tsk.TeamRef, caller.ActorRef, "CAP-CMD-102:assign", req.Rationale, now); err != nil {
				return err
			}
			tsk.AssignmentState = "assigned"
			if tsk.State == TaskOpen {
				tsk.State = TaskAssigned
			}
			markProposalStatus(tsk.Proposals, req.ProposalID, "accepted")
			supersedePendingProposals(tsk.Proposals, req.ProposalID, "superseded-by-assignment")
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

// AcceptAssignment lets the assigned/proposed operator take ownership explicitly.
// Without a matching pending proposal, only unassigned or self-owned items may be accepted.
func (s *AssignmentService) AcceptAssignment(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, proposalID, rationale string) (uint64, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || expectedRev == 0 ||
		(proposalID != "" && !cmdValidStrictID(proposalID)) || !cmdValidFreeText(rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-102", "assignment.accept"); err != nil {
		return 0, err
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, "", false); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "assignment.accept", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			team := inc.TeamRef
			if proposalID != "" {
				prop, err := findValidPendingProposalFor(inc.Proposals, proposalID, caller.ActorRef, inc.Revision, string(inc.State), now)
				if err != nil {
					return err
				}
				if prop.ProposedTeam != "" {
					team = prop.ProposedTeam
				}
			} else if inc.OwnerRef != "" && inc.OwnerRef != caller.ActorRef {
				return ErrCommandUnauthorized
			}
			if team != "" {
				if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, team, false); err != nil {
					return err
				}
			}
			inc.OwnerRef = caller.ActorRef
			inc.TeamRef = team
			if err := closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, inc.OwnerRef, inc.TeamRef, caller.ActorRef, "CAP-CMD-102:accept", rationale, now); err != nil {
				return err
			}
			inc.AssignmentState = "accepted"
			if inc.State == IncidentNew || inc.State == IncidentTriaged {
				inc.PriorState = inc.State
				inc.State = IncidentAssigned
			}
			markProposalStatus(inc.Proposals, proposalID, "accepted")
			supersedePendingProposals(inc.Proposals, proposalID, "superseded-by-acceptance")
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			team := tsk.TeamRef
			if proposalID != "" {
				prop, err := findValidPendingProposalFor(tsk.Proposals, proposalID, caller.ActorRef, tsk.Revision, string(tsk.State), now)
				if err != nil {
					return err
				}
				if prop.ProposedTeam != "" {
					team = prop.ProposedTeam
				}
			} else if tsk.OwnerRef != "" && tsk.OwnerRef != caller.ActorRef {
				return ErrCommandUnauthorized
			}
			if team != "" {
				if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, caller.ActorRef, team, false); err != nil {
					return err
				}
			}
			tsk.OwnerRef = caller.ActorRef
			tsk.TeamRef = team
			if err := closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, tsk.OwnerRef, tsk.TeamRef, caller.ActorRef, "CAP-CMD-102:accept", rationale, now); err != nil {
				return err
			}
			tsk.AssignmentState = "accepted"
			if tsk.State == TaskOpen {
				tsk.State = TaskAssigned
			}
			markProposalStatus(tsk.Proposals, proposalID, "accepted")
			supersedePendingProposals(tsk.Proposals, proposalID, "superseded-by-acceptance")
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

func (s *AssignmentService) DeclineAssignmentProposal(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, proposalID, rationale string) error {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || expectedRev == 0 || !cmdValidStrictID(proposalID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-102", "assignment.decline"); err != nil {
		return err
	}
	return s.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "assignment.decline", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if _, err := findValidPendingProposalFor(inc.Proposals, proposalID, caller.ActorRef, inc.Revision, string(inc.State), now); err != nil {
				return err
			}
			markProposalStatus(inc.Proposals, proposalID, "declined")
			if inc.OwnerRef == "" {
				inc.AssignmentState = "declined"
			}
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if _, err := findValidPendingProposalFor(tsk.Proposals, proposalID, caller.ActorRef, tsk.Revision, string(tsk.State), now); err != nil {
				return err
			}
			markProposalStatus(tsk.Proposals, proposalID, "declined")
			if tsk.OwnerRef == "" {
				tsk.AssignmentState = "declined"
			}
			return nil
		},
	)
}

func (s *AssignmentService) ReleaseAssignment(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, rationale string) (uint64, error) {
	if (kind != Incident && kind != Task) || !cmdValidStrictID(targetID) || expectedRev == 0 || !cmdValidFreeText(rationale, 500) {
		return 0, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-102", "assignment.release"); err != nil {
		return 0, err
	}
	var newRev uint64
	err := s.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "assignment.release", "CAP-CMD-102", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if inc.OwnerRef == "" {
				return ErrCommandConflict
			}
			if inc.OwnerRef != caller.ActorRef {
				okMgr, mErr := liveHasPerm(ctx, s.auth, caller, PermIncidentManage)
				if mErr != nil || !okMgr {
					return ErrCommandUnauthorized
				}
			}
			inc.OwnerRef = ""
			inc.AssignmentState = "unassigned"
			if err := closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, inc.OwnerRef, inc.TeamRef, caller.ActorRef, "CAP-CMD-102:release", rationale, now); err != nil {
				return err
			}
			supersedePendingProposals(inc.Proposals, "", "superseded-by-release")
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if tsk.OwnerRef == "" {
				return ErrCommandConflict
			}
			if tsk.OwnerRef != caller.ActorRef {
				okMgr, mErr := liveHasPerm(ctx, s.auth, caller, PermTaskManage)
				if mErr != nil || !okMgr {
					return ErrCommandUnauthorized
				}
			}
			tsk.OwnerRef = ""
			tsk.AssignmentState = "unassigned"
			if err := closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, tsk.OwnerRef, tsk.TeamRef, caller.ActorRef, "CAP-CMD-102:release", rationale, now); err != nil {
				return err
			}
			supersedePendingProposals(tsk.Proposals, "", "superseded-by-release")
			newRev = tsk.Revision + 1
			return nil
		},
	)
	return newRev, err
}

func closeAndAppendOwnershipPeriod(hist *[]OwnershipPeriod, owner, team, actor, prov, reason string, now time.Time) error {
	if !cmdValidStrictID(actor) || now.IsZero() {
		return ErrCommandInvalidInput
	}
	if n := len(*hist); n > 0 && (*hist)[n-1].EndedAt == nil {
		if now.Before((*hist)[n-1].StartedAt) {
			return ErrCommandInvariant
		}
		t := now
		(*hist)[n-1].EndedAt = &t
	}
	*hist = append(*hist, OwnershipPeriod{
		OwnerRef: owner, TeamRef: team, StartedAt: now, ChangedBy: actor, Provenance: prov, Reason: strings.TrimSpace(reason),
	})
	return nil
}

func findValidPendingProposalFor(props []AssignmentProposal, proposalID, actor string, currentRev uint64, currentState string, now time.Time) (AssignmentProposal, error) {
	for _, p := range props {
		if p.ProposalID != proposalID {
			continue
		}
		if p.Status != "pending" {
			return AssignmentProposal{}, ErrCommandConflict
		}
		if p.ProposedOwner != actor {
			return AssignmentProposal{}, ErrCommandUnauthorized
		}
		if p.ExpiresAt != nil && now.After(*p.ExpiresAt) {
			return AssignmentProposal{}, ErrCommandConflict
		}
		if p.TargetState != "" && p.TargetState != currentState {
			return AssignmentProposal{}, ErrCommandConflict
		}
		if p.TargetRevision != 0 && p.TargetRevision != currentRev {
			return AssignmentProposal{}, ErrCommandConflict
		}
		return p, nil
	}
	return AssignmentProposal{}, ErrCommandNotFound
}

func validatePendingProposalMatch(props []AssignmentProposal, proposalID, expectedOwner, expectedTeam string, currentRev uint64, currentState string, now time.Time) error {
	for _, p := range props {
		if p.ProposalID == proposalID {
			if p.Status != "pending" || p.ProposedOwner != expectedOwner {
				return ErrCommandConflict
			}
			if p.ProposedTeam != "" && expectedTeam != "" && p.ProposedTeam != expectedTeam {
				return ErrCommandConflict
			}
			if p.ProposedTeam != "" && expectedTeam == "" {
				return ErrCommandConflict
			}
			if p.ExpiresAt != nil && now.After(*p.ExpiresAt) {
				return ErrCommandConflict
			}
			if p.TargetState != "" && p.TargetState != currentState {
				return ErrCommandConflict
			}
			if p.TargetRevision != 0 && p.TargetRevision != currentRev {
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

// mutateTargetWithOptions unconditionally enforces mandatory optimistic revision control
// (expectedRev > 0 && orig.Revision == expectedRev) across all Command mutations (A07).
func (s *AssignmentService) mutateTargetWithOptions(
	ctx context.Context,
	caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64,
	requireFresh bool,
	action, capID, rationale string,
	onIncident func(*CommandIncidentRecord, time.Time) error,
	onTask func(*CommandTaskRecord, time.Time) error,
) error {
	if expectedRev == 0 {
		return ErrCommandInvalidInput
	}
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
		if orig.Revision != expectedRev {
			return ErrCommandConflict
		}
		if requireFresh {
			if _, fErr := checkFreshnessForMutation(orig.SourceFreshness, now); fErr != nil {
				return fErr
			}
		}
		prevRels := snapshotRelationsLocked(s.store)
		upd := cloneIncidentRecord(orig)
		if err := onIncident(&upd, now); err != nil {
			restoreRelationsLocked(s.store, prevRels)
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
			restoreRelationsLocked(s.store, prevRels)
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
	if orig.Revision != expectedRev {
		return ErrCommandConflict
	}
	if requireFresh {
		if _, fErr := checkFreshnessForMutation(orig.SourceFreshness, now); fErr != nil {
			return fErr
		}
	}
	prevRels := snapshotRelationsLocked(s.store)
	upd := cloneTaskRecord(orig)
	if err := onTask(&upd, now); err != nil {
		restoreRelationsLocked(s.store, prevRels)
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
		restoreRelationsLocked(s.store, prevRels)
		return err
	}
	return nil
}

// -------------------------------------------------------------------------
// CAP-CMD-103: OwnershipService (Product Owner vs Operational Ownership)
// -------------------------------------------------------------------------

type OwnershipService struct {
	store     *FileCommandStore
	auth      CommandAccessAuthorizer
	ownerAuth CommandOwnerServiceAuthorizer
	idRes     CommandIdentityResolverPort
	policy    CommandClass2PolicyPort
	now       func() time.Time
}

func NewOwnershipService(store *FileCommandStore, policy CommandClass2PolicyPort) (*OwnershipService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &OwnershipService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *OwnershipService) WithAuthorizer(auth CommandAccessAuthorizer) *OwnershipService {
	s.auth = auth
	return s
}

func (s *OwnershipService) WithOwnerServiceAuthorizer(oa CommandOwnerServiceAuthorizer) *OwnershipService {
	s.ownerAuth = oa
	return s
}

func (s *OwnershipService) WithIdentityResolver(idRes CommandIdentityResolverPort) *OwnershipService {
	s.idRes = idRes
	return s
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
// Requires privileged owner-service authority (CMD-01).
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
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermSharedEntityManage, req.Kind, req.ObjectID, "CAP-CMD-103", "ownership.register-canonical"); err != nil {
		return CanonicalOwnershipRecord{}, err
	}
	if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainOwnershipRegister, "ownership.register-canonical", req.ObjectID); err != nil {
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
		req.ExpectedRevision == 0 ||
		(req.OperationalOwner != "" && !cmdValidStrictID(req.OperationalOwner)) ||
		(req.TeamRef != "" && !cmdValidStrictID(req.TeamRef)) ||
		!cmdValidFreeText(req.Provenance, 200) || !cmdValidFreeText(req.Rationale, 500) || err1 != nil || err2 != nil {
		return 0, ErrCommandInvalidInput
	}
	perm := PermIncidentManage
	if req.Kind == Task {
		perm = PermTaskManage
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, perm, req.Kind, req.ObjectID, "CAP-CMD-103", "ownership.update-operational"); err != nil {
		return 0, err
	}
	if req.OperationalOwner != "" || req.TeamRef != "" {
		if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, req.OperationalOwner, req.TeamRef, true); err != nil {
			return 0, err
		}
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, idRes: s.idRes, policy: s.policy, now: s.now}
	var newRev uint64
	err := asgn.mutateTargetWithOptions(ctx, caller, req.Kind, req.ObjectID, req.ExpectedRevision, true, "ownership.update-operational", "CAP-CMD-103", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			changed := inc.OwnerRef != req.OperationalOwner || inc.TeamRef != req.TeamRef
			inc.OwnerRef = req.OperationalOwner
			inc.TeamRef = req.TeamRef
			if changed {
				if err := closeAndAppendOwnershipPeriod(&inc.OwnershipHistory, inc.OwnerRef, inc.TeamRef, caller.ActorRef, strings.TrimSpace(req.Provenance), req.Rationale, now); err != nil {
					return err
				}
				supersedePendingProposals(inc.Proposals, "", "superseded-by-ownership-update")
				if inc.OwnerRef == "" {
					inc.AssignmentState = "unassigned"
				} else {
					inc.AssignmentState = "assigned"
				}
			}
			inc.ContributorRefs = contribs
			inc.WatcherRefs = watchers
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			changed := tsk.OwnerRef != req.OperationalOwner || tsk.TeamRef != req.TeamRef
			tsk.OwnerRef = req.OperationalOwner
			tsk.TeamRef = req.TeamRef
			if changed {
				if err := closeAndAppendOwnershipPeriod(&tsk.OwnershipHistory, tsk.OwnerRef, tsk.TeamRef, caller.ActorRef, strings.TrimSpace(req.Provenance), req.Rationale, now); err != nil {
					return err
				}
				supersedePendingProposals(tsk.Proposals, "", "superseded-by-ownership-update")
				if tsk.OwnerRef == "" {
					tsk.AssignmentState = "unassigned"
				} else {
					tsk.AssignmentState = "assigned"
				}
			}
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
	store       *FileCommandStore
	auth        CommandAccessAuthorizer
	policy      CommandClass2PolicyPort
	contestPort SourceContestPort
	now         func() time.Time
}

func NewPriorityService(store *FileCommandStore, policy CommandClass2PolicyPort) (*PriorityService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &PriorityService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *PriorityService) WithAuthorizer(auth CommandAccessAuthorizer) *PriorityService {
	s.auth = auth
	return s
}

func (s *PriorityService) WithSourceContestPort(p SourceContestPort) *PriorityService {
	s.contestPort = p
	return s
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
// forbidding local overwrite of source-owned severity, confidence, or SLA risk,
// and returning strictly live-authorized masked factors (CMD-02).
func (s *PriorityService) UpdateCommandFactors(ctx context.Context, caller CommandCallerContext, req UpdateCommandFactorsRequest) (AuthorizedFactors, error) {
	f, _, err := s.UpdateCommandFactorsWithRevision(ctx, caller, req)
	return f, err
}

// UpdateCommandFactorsWithRevision returns both the masked AuthorizedFactors and the actual persisted revision (CMD-02, CMD-05).
func (s *PriorityService) UpdateCommandFactorsWithRevision(ctx context.Context, caller CommandCallerContext, req UpdateCommandFactorsRequest) (AuthorizedFactors, uint64, error) {
	if req.AttemptedSeverity != "" || req.AttemptedConfidence != "" || req.AttemptedSLARisk != "" {
		return AuthorizedFactors{}, 0, fmt.Errorf("%w: Command cannot mutate source-owned severity, confidence, or sla_risk", ErrCommandInvariant)
	}
	if (req.Kind != Incident && req.Kind != Task) || !cmdValidStrictID(req.ObjectID) ||
		req.ExpectedRevision == 0 ||
		!cmdValidFreeText(req.Rationale, 500) ||
		(req.Priority == "" && req.Urgency == "" && req.Impact == "") ||
		(req.Priority != "" && !cmdValidBoundedID(req.Priority, 64)) ||
		(req.Urgency != "" && !cmdValidBoundedID(req.Urgency, 96)) ||
		(req.Impact != "" && !cmdValidBoundedID(req.Impact, 96)) {
		return AuthorizedFactors{}, 0, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, req.Kind, req.ObjectID, "CAP-CMD-104", "factors.update-command"); err != nil {
		return AuthorizedFactors{}, 0, err
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	var rawUpdated AuthorizedFactors
	var alertIDs []string
	var newRev uint64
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
		rawUpdated = cloneAuthorizedFactors(*f)
	}
	err := asgn.mutateTargetWithOptions(ctx, caller, req.Kind, req.ObjectID, req.ExpectedRevision, true, "factors.update-command", "CAP-CMD-104", req.Rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			apply(&inc.Factors, now)
			alertIDs = append([]string(nil), inc.AlertIDs...)
			newRev = inc.Revision + 1
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			apply(&tsk.Factors, now)
			if req.Priority != "" {
				tsk.Priority = req.Priority
			}
			if tsk.SourceKind == "alert" && tsk.SourceID != "" {
				alertIDs = append(alertIDs, tsk.SourceID)
			}
			if tsk.IncidentID != "" {
				if inc, ok := s.store.incidents[cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, tsk.IncidentID}]; ok {
					alertIDs = append(alertIDs, inc.AlertIDs...)
				}
			}
			newRev = tsk.Revision + 1
			return nil
		},
	)
	if err != nil {
		return AuthorizedFactors{}, 0, err
	}
	masked, mErr := maskAuthorizedFactorsLive(ctx, s.auth, s.store, caller, rawUpdated, alertIDs)
	if mErr != nil {
		return AuthorizedFactors{}, 0, mErr
	}
	return masked, newRev, nil
}

func (s *PriorityService) RecordDivergenceExplanation(ctx context.Context, caller CommandCallerContext, incidentID string, expectedRev uint64, dims []string, explanation string) (FactorDivergenceNote, error) {
	if !cmdValidStrictID(incidentID) || expectedRev == 0 || len(dims) < 2 || !cmdValidFreeText(explanation, 1000) {
		return FactorDivergenceNote{}, ErrCommandInvalidInput
	}
	for _, d := range dims {
		switch d {
		case "priority", "severity", "urgency", "impact", "confidence", "sla_risk":
		default:
			return FactorDivergenceNote{}, ErrCommandInvalidInput
		}
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, Incident, incidentID, "CAP-CMD-104", "factors.explain-divergence"); err != nil {
		return FactorDivergenceNote{}, err
	}
	note := FactorDivergenceNote{
		NoteID: newCommandID("div"), Dimensions: append([]string(nil), dims...),
		Explanation: strings.TrimSpace(explanation), AuthorRef: caller.ActorRef,
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	err := asgn.mutateTargetWithOptions(ctx, caller, Incident, incidentID, expectedRev, true, "factors.explain-divergence", "CAP-CMD-104", explanation,
		func(inc *CommandIncidentRecord, now time.Time) error {
			note.RecordedAt = now
			inc.DivergenceNotes = append(inc.DivergenceNotes, note)
			return nil
		}, nil)
	return note, err
}

func (s *PriorityService) SubmitFactorSuggestion(ctx context.Context, caller CommandCallerContext, incidentID string, expectedRev uint64, dimension, value, rationale string, aiProposed bool) (FactorSuggestion, error) {
	maxVal := 96
	if dimension == "priority" {
		maxVal = 64
	}
	if !cmdValidStrictID(incidentID) || expectedRev == 0 || (dimension != "priority" && dimension != "urgency" && dimension != "impact") ||
		!cmdValidBoundedID(value, maxVal) || !cmdValidFreeText(rationale, 500) {
		return FactorSuggestion{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, Incident, incidentID, "CAP-CMD-104", "factors.suggest"); err != nil {
		return FactorSuggestion{}, err
	}
	sug := FactorSuggestion{
		SuggestionID: newCommandID("fsug"), Dimension: dimension, Value: value,
		ProposedBy: caller.ActorRef, AIProposed: aiProposed, Rationale: strings.TrimSpace(rationale),
		AutoApplied: false,
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	err := asgn.mutateTargetWithOptions(ctx, caller, Incident, incidentID, expectedRev, true, "factors.suggest", "CAP-CMD-104", rationale,
		func(inc *CommandIncidentRecord, now time.Time) error {
			sug.CreatedAt = now
			inc.FactorSuggestions = append(inc.FactorSuggestions, sug)
			return nil
		}, nil)
	return sug, err
}

// ContestSourceFactor routes a severity/confidence contest back to the authoritative source owner
// via durable outbox + SourceContestPort with mandatory optimistic revision expectedRev > 0
// (checked both before and after live source-read verification) without locally mutating the
// source value or leaking protected source factors (CMD-02, CMD-04, CMD-06, A07 P2-5).
func (s *PriorityService) ContestSourceFactor(ctx context.Context, caller CommandCallerContext, incidentID string, expectedRev uint64, dimension, targetSource, rationale string) (SourceFactorContest, error) {
	if !cmdValidStrictID(incidentID) || expectedRev == 0 || (dimension != "severity" && dimension != "confidence") ||
		!cmdValidStrictID(targetSource) || !cmdValidFreeText(rationale, 500) {
		return SourceFactorContest{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, Incident, incidentID, "CAP-CMD-104", "factors.contest-source"); err != nil {
		return SourceFactorContest{}, err
	}
	k := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, incidentID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SourceFactorContest{}, err
	}
	orig, ok := s.store.incidents[k]
	if !ok {
		unlock()
		return SourceFactorContest{}, ErrCommandNotFound
	}
	if orig.State == IncidentClosed {
		unlock()
		return SourceFactorContest{}, ErrCommandInvariant
	}
	if orig.Revision != expectedRev {
		unlock()
		return SourceFactorContest{}, ErrCommandConflict
	}
	alertIDs := append([]string(nil), orig.AlertIDs...)
	unlock()

	// CMD-02: Caller MUST hold independent live Alert/Signal read permission before inspecting/contesting source factors.
	canSource, sErr := canReadSourceFactorsLive(ctx, s.auth, s.store, caller, alertIDs)
	if sErr != nil || !canSource {
		return SourceFactorContest{}, ErrCommandUnauthorized
	}

	unlock, err = s.store.lockAndReload(ctx)
	if err != nil {
		return SourceFactorContest{}, err
	}
	now := s.now()
	orig, ok = s.store.incidents[k]
	if !ok {
		unlock()
		return SourceFactorContest{}, ErrCommandNotFound
	}
	if orig.State == IncidentClosed {
		unlock()
		return SourceFactorContest{}, ErrCommandInvariant
	}
	if orig.Revision != expectedRev {
		unlock()
		return SourceFactorContest{}, ErrCommandConflict
	}
	var dim *Dimension
	if dimension == "severity" {
		dim = orig.Factors.Severity
	} else {
		dim = orig.Factors.Confidence
	}
	if dim == nil {
		unlock()
		return SourceFactorContest{}, ErrCommandNotFound
	}
	if dim.Source != targetSource {
		unlock()
		return SourceFactorContest{}, fmt.Errorf("%w: target source %s does not match factor owner %s", ErrCommandConflict, targetSource, dim.Source)
	}
	contestID := newCommandID("fcont")
	outboxID := newCommandID("outbox")
	idemKey := "contest-" + contestID
	initStatus := "blocked-no-canonical-owner"
	if s.contestPort != nil {
		initStatus = "pending"
	}
	out := SourceFactorContest{
		ContestID:      contestID,
		Dimension:      dimension,
		ClaimedValue:   dim.Value,
		TargetSource:   targetSource,
		Rationale:      strings.TrimSpace(rationale),
		AuthorRef:      caller.ActorRef,
		SourceMutated:  false,
		DeliveryStatus: initStatus,
		OutboxID:       outboxID,
		SubmittedAt:    now,
	}
	obRec := CommandOutboxRecord{
		OutboxID:       outboxID,
		IdempotencyKey: idemKey,
		Kind:           "source-factor-contest",
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		TargetKind:     string(Incident),
		TargetID:       incidentID,
		TargetRevision: orig.Revision,
		ActorRef:       caller.ActorRef,
		CorrelationID:  caller.CorrelationID,
		PayloadDigest:  computeCanonicalDigest("source-factor-contest", incidentID, dimension, dim.Value, targetSource, contestID),
		State:          initStatus,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	upd := cloneIncidentRecord(orig)
	upd.SourceContests = append(upd.SourceContests, out)
	upd.Revision++
	upd.UpdatedAt = now
	upd.AuditTrail = append(upd.AuditTrail, CommandAuditEntry{
		AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "factors.contest-source", Capability: "CAP-CMD-104", TargetKind: "incident", TargetID: incidentID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.incidents[k] = cloneIncidentRecord(upd)
	s.store.outbox[obKey] = obRec
	if err := s.store.persistLocked(); err != nil {
		s.store.incidents[k] = orig
		delete(s.store.outbox, obKey)
		unlock()
		return SourceFactorContest{}, err
	}
	unlock()

	if s.contestPort != nil {
		recpt, cErr := s.contestPort.SubmitSourceContest(ctx, caller, SourceContestRequest{
			OutboxID: outboxID, IdempotencyKey: idemKey,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			IncidentID: incidentID, Dimension: dimension, ClaimedValue: dim.Value,
			TargetSource: targetSource, Rationale: strings.TrimSpace(rationale),
			RequestedBy: caller.ActorRef, CorrelationID: caller.CorrelationID,
		})
		unlock2, lErr := s.store.lockAndReload(ctx)
		if lErr != nil {
			return SourceFactorContest{}, lErr
		}
		prevOB := s.store.outbox[obKey]
		prevInc := s.store.incidents[k]
		curOB := prevOB
		curOB.Attempts++
		curOB.UpdatedAt = s.now()
		curInc := cloneIncidentRecord(prevInc)
		if recpt.SourceMutated {
			curOB.State = "conflict"
			curOB.LastError = "source factor contest illegally claimed source mutation"
			s.store.outbox[obKey] = curOB
			_ = s.store.persistLocked()
			unlock2()
			return SourceFactorContest{}, ErrCommandInvariant
		}
		if cErr == nil && recpt.AuthoritativeOwnerConfirmed && recpt.Status == "transmitted" && cmdValidStrictID(recpt.ReceiptID) {
			ts := recpt.TransmittedAt
			if ts.IsZero() {
				ts = s.now()
			}
			out.DeliveryStatus = "transmitted"
			out.OwnerReceiptID = recpt.ReceiptID
			out.TransmittedAt = &ts
			curOB.State = "reconciled"
			curOB.ExternalRef = recpt.ReceiptID
			curOB.LastError = ""
		} else {
			status := "unavailable"
			if recpt.Status == "blocked-no-canonical-owner" {
				status = "blocked-no-canonical-owner"
			}
			out.DeliveryStatus = status
			curOB.State = status
			if cErr != nil {
				curOB.LastError = cErr.Error()
			} else {
				curOB.LastError = "unconfirmed source contest receipt"
			}
		}
		for i := range curInc.SourceContests {
			if curInc.SourceContests[i].ContestID == contestID {
				curInc.SourceContests[i] = out
				break
			}
		}
		s.store.incidents[k] = curInc
		s.store.outbox[obKey] = curOB
		if pErr := s.store.persistLocked(); pErr != nil {
			s.store.incidents[k] = prevInc
			s.store.outbox[obKey] = prevOB
			unlock2()
			return SourceFactorContest{}, pErr
		}
		unlock2()
	}
	return out, nil
}

type PriorityManagementNavigation struct {
	TargetRoute    string `json:"target_route"`
	IncidentID     string `json:"incident_id"`
	TenantRef      string `json:"tenant_ref"`
	EnvironmentRef string `json:"environment_ref"`
	ReauthRequired bool   `json:"reauth_required"`
}

func (s *PriorityService) PreparePriorityManagementNavigation(caller CommandCallerContext, incidentID string) (PriorityManagementNavigation, error) {
	return s.PreparePriorityManagementNavigationWithContext(context.Background(), caller, incidentID)
}

func (s *PriorityService) PreparePriorityManagementNavigationWithContext(ctx context.Context, caller CommandCallerContext, incidentID string) (PriorityManagementNavigation, error) {
	if ctx == nil || ctx.Err() != nil {
		return PriorityManagementNavigation{}, ErrCommandUnauthorized
	}
	if _, err := cmdValidateCaller(caller); err != nil {
		return PriorityManagementNavigation{}, err
	}
	if !cmdValidStrictID(incidentID) {
		return PriorityManagementNavigation{}, ErrCommandInvalidInput
	}
	// CMD-01: Live RBAC + live object authorization BEFORE touching store (zero existence oracle!).
	canRead, err := canReadTargetLive(ctx, s.auth, caller, Incident, incidentID)
	if err != nil || !canRead {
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
// CAP-CMD-105: SLAService (Immutable Versioned Policies, Calendar/DST, Pause/Resume, MSSP)
// -------------------------------------------------------------------------

type SLAService struct {
	store     *FileCommandStore
	auth      CommandAccessAuthorizer
	ownerAuth CommandOwnerServiceAuthorizer
	idRes     CommandIdentityResolverPort
	notifPort NotificationDeliveryPort
	policy    CommandClass2PolicyPort
	now       func() time.Time
}

func NewSLAService(store *FileCommandStore, policy CommandClass2PolicyPort) (*SLAService, error) {
	if store == nil {
		return nil, ErrCommandStoreInvalid
	}
	return &SLAService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (s *SLAService) WithAuthorizer(auth CommandAccessAuthorizer) *SLAService {
	s.auth = auth
	return s
}

func (s *SLAService) WithOwnerServiceAuthorizer(oa CommandOwnerServiceAuthorizer) *SLAService {
	s.ownerAuth = oa
	return s
}

func (s *SLAService) WithIdentityResolver(idRes CommandIdentityResolverPort) *SLAService {
	s.idRes = idRes
	return s
}

func (s *SLAService) WithNotificationPort(np NotificationDeliveryPort) *SLAService {
	s.notifPort = np
	return s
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
		!pol.DeploymentMode.IsValid() || pol.TargetSeconds <= 0 || pol.TargetSeconds > maxSLASeconds ||
		pol.AtRiskThresholdSeconds < 0 || pol.ApproachingSeconds < pol.AtRiskThresholdSeconds ||
		pol.ApproachingSeconds > pol.TargetSeconds || validateSLACalendar(pol.Calendar) != nil {
		return SLAPolicyRecord{}, ErrCommandInvalidInput
	}
	if _, tzErr := time.LoadLocation(pol.Timezone); pol.Timezone == "" || tzErr != nil {
		return SLAPolicyRecord{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermSettingsTenantManage, "", pol.PolicyID, "CAP-CMD-105", "sla.register-policy"); err != nil {
		return SLAPolicyRecord{}, err
	}
	if err := authorizeOwnerServiceOp(ctx, s.ownerAuth, caller, OwnerDomainSLAPolicyOwner, "sla.register-policy", pol.PolicyID); err != nil {
		return SLAPolicyRecord{}, err
	}
	pol.TenantRef = caller.TenantRef
	pol.EnvironmentRef = caller.EnvironmentRef
	k := cmdVersionedPolicyKey{caller.TenantRef, caller.EnvironmentRef, pol.PolicyID, pol.Version}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SLAPolicyRecord{}, err
	}
	defer unlock()
	// CMD-08: SLA policy versions are strictly immutable; overwriting an existing version is forbidden!
	if _, exists := s.store.slaPolicies[k]; exists {
		return SLAPolicyRecord{}, fmt.Errorf("%w: immutable SLA policy %s version %s already registered", ErrCommandConflict, pol.PolicyID, pol.Version)
	}
	// Pin legacy unversioned (SLAPolicyVersion == "") Incident/Task references to the existing single
	// unambiguous policy version before adding a second version, preserving their original SLA semantics.
	var prevSingleVer string
	existingCount := 0
	for pk := range s.store.slaPolicies {
		if pk.tenant == caller.TenantRef && pk.env == caller.EnvironmentRef && pk.id == pol.PolicyID {
			existingCount++
			prevSingleVer = pk.version
		}
	}
	var rbIncs map[cmdScopedKey]CommandIncidentRecord
	var rbTsks map[cmdScopedKey]CommandTaskRecord
	if existingCount == 1 && prevSingleVer != "" {
		for ik, inc := range s.store.incidents {
			if ik.tenant == caller.TenantRef && ik.env == caller.EnvironmentRef && inc.SLAPolicyID == pol.PolicyID && inc.SLAPolicyVersion == "" {
				if rbIncs == nil {
					rbIncs = make(map[cmdScopedKey]CommandIncidentRecord)
				}
				rbIncs[ik] = cloneIncidentRecord(inc)
				upd := cloneIncidentRecord(inc)
				upd.SLAPolicyVersion = prevSingleVer
				s.store.incidents[ik] = upd
			}
		}
		for tk, tsk := range s.store.tasks {
			if tk.tenant == caller.TenantRef && tk.env == caller.EnvironmentRef && tsk.SLAPolicyID == pol.PolicyID && tsk.SLAPolicyVersion == "" {
				if rbTsks == nil {
					rbTsks = make(map[cmdScopedKey]CommandTaskRecord)
				}
				rbTsks[tk] = cloneTaskRecord(tsk)
				upd := cloneTaskRecord(tsk)
				upd.SLAPolicyVersion = prevSingleVer
				s.store.tasks[tk] = upd
			}
		}
	}
	pol.CreatedAt = s.now()
	s.store.slaPolicies[k] = cloneSLAPolicyRecord(pol)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.slaPolicies, k)
		for ik, orig := range rbIncs {
			s.store.incidents[ik] = orig
		}
		for tk, orig := range rbTsks {
			s.store.tasks[tk] = orig
		}
		return SLAPolicyRecord{}, err
	}
	return cloneSLAPolicyRecord(pol), nil
}

// AttachPolicy pins an SLA policy to an Incident or Task with mandatory optimistic revision control (A07).
// Requires an unambiguous single version; use AttachPolicyVersion when multiple immutable versions exist.
func (s *SLAService) AttachPolicy(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, policyID, rationale string) error {
	if expectedRev == 0 {
		return ErrCommandInvalidInput
	}
	return s.attachPolicyInternal(ctx, caller, kind, targetID, expectedRev, policyID, "", rationale)
}

// AttachPolicyVersion pins an exact immutable (policyID, policyVersion) with mandatory optimistic revision (CMD-08 / A07).
func (s *SLAService) AttachPolicyVersion(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, policyID, policyVersion, rationale string) error {
	if expectedRev == 0 || !cmdValidBoundedID(policyVersion, 96) {
		return ErrCommandInvalidInput
	}
	return s.attachPolicyInternal(ctx, caller, kind, targetID, expectedRev, policyID, policyVersion, rationale)
}

func (s *SLAService) attachPolicyInternal(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, policyID, policyVersion, rationale string) error {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(targetID) || !cmdValidStrictID(policyID) || !cmdValidFreeText(rationale, 500) {
		return ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-105", "sla.attach-policy"); err != nil {
		return err
	}
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	return asgn.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "sla.attach-policy", "CAP-CMD-105", rationale,
		func(inc *CommandIncidentRecord, _ time.Time) error {
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, policyID, policyVersion)
			if !ok {
				if policyVersion == "" {
					// Distinguish ambiguous multi-version from not-found.
					for k := range s.store.slaPolicies {
						if k.tenant == caller.TenantRef && k.env == caller.EnvironmentRef && k.id == policyID {
							return fmt.Errorf("%w: ambiguous SLA policy %s requires explicit version", ErrCommandConflict, policyID)
						}
					}
				}
				return ErrCommandNotFound
			}
			if pol.DeploymentMode != inc.DeploymentMode {
				return fmt.Errorf("%w: SLA policy deployment mode mismatch (%s != %s)", ErrCommandInvariant, pol.DeploymentMode, inc.DeploymentMode)
			}
			inc.SLAPolicyID = pol.PolicyID
			inc.SLAPolicyVersion = pol.Version
			return nil
		},
		func(tsk *CommandTaskRecord, _ time.Time) error {
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, policyID, policyVersion)
			if !ok {
				if policyVersion == "" {
					for k := range s.store.slaPolicies {
						if k.tenant == caller.TenantRef && k.env == caller.EnvironmentRef && k.id == policyID {
							return fmt.Errorf("%w: ambiguous SLA policy %s requires explicit version", ErrCommandConflict, policyID)
						}
					}
				}
				return ErrCommandNotFound
			}
			if pol.DeploymentMode != tsk.DeploymentMode {
				return fmt.Errorf("%w: SLA policy deployment mode mismatch (%s != %s)", ErrCommandInvariant, pol.DeploymentMode, tsk.DeploymentMode)
			}
			tsk.SLAPolicyID = pol.PolicyID
			tsk.SLAPolicyVersion = pol.Version
			return nil
		},
	)
}

type SLABreachFollowUpResult struct {
	SLAState   string            `json:"sla_state"`
	Task       CommandTaskRecord `json:"task"`
	Escalation EscalationRecord  `json:"escalation"`
}

// CreateBreachFollowUp atomically creates a follow-up Task (with complete canonical factors, DueAt,
// SLA version provenance, OwnershipHistory, and coherent backlink relations) and a hierarchical
// Escalation (with explicit DeadlineAt and honest notification delivery) when an Incident or Task's
// live SLA evaluates to "at-risk" or "breached", enforcing mandatory expectedRev > 0 to prevent
// concurrent duplicate follow-up creation (CAP-CMD-105, CMD-08, CMD-09, CMD-10, A07 P2-5).
func (s *SLAService) CreateBreachFollowUp(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, recipientRef, rationale string) (SLABreachFollowUpResult, error) {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(targetID) || !cmdValidStrictID(recipientRef) || !cmdValidFreeText(rationale, 500) {
		return SLABreachFollowUpResult{}, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-105", "sla.create-breach-followup"); err != nil {
		return SLABreachFollowUpResult{}, err
	}
	okSLA, e1 := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantRead)
	okTask, e2 := liveHasPerm(ctx, s.auth, caller, PermTaskManage)
	if e1 != nil || e2 != nil || !okSLA || !okTask {
		return SLABreachFollowUpResult{}, ErrCommandUnauthorized
	}
	if err := resolveCommandIdentity(ctx, s.idRes, caller.TenantRef, caller.EnvironmentRef, recipientRef, "", false); err != nil {
		return SLABreachFollowUpResult{}, err
	}
	tk := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, targetID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SLABreachFollowUpResult{}, err
	}
	now := s.now()
	ts := now.UTC().Format(time.RFC3339Nano)
	var policyID, policyVersion, preservedOwner string
	var createdAt time.Time
	var closedAt *time.Time
	var pauses []SLAPauseInterval
	var mode DeploymentMode
	var origInc *CommandIncidentRecord
	var origTsk *CommandTaskRecord
	var parentImpact *Dimension
	var targetSF *SourceFreshness
	if kind == Incident {
		inc, ok := s.store.incidents[tk]
		if !ok {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandNotFound
		}
		if inc.State == IncidentClosed || inc.State == IncidentResolved {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandInvariant
		}
		if inc.Revision != expectedRev {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandConflict
		}
		policyID, policyVersion, preservedOwner, createdAt, closedAt, pauses, mode = inc.SLAPolicyID, inc.SLAPolicyVersion, inc.OwnerRef, inc.CreatedAt, incidentSLAClosureTime(inc), inc.SLAPauses, inc.DeploymentMode
		parentImpact = cloneDimension(inc.Factors.Impact)
		targetSF = cloneSourceFreshness(inc.SourceFreshness)
		cp := cloneIncidentRecord(inc)
		origInc = &cp
	} else {
		tsk, ok := s.store.tasks[tk]
		if !ok {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandNotFound
		}
		if tsk.State.IsTerminal() {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandInvariant
		}
		if tsk.Revision != expectedRev {
			unlock()
			return SLABreachFollowUpResult{}, ErrCommandConflict
		}
		policyID, policyVersion, preservedOwner, createdAt, closedAt, pauses, mode = tsk.SLAPolicyID, tsk.SLAPolicyVersion, tsk.OwnerRef, tsk.CreatedAt, taskSLAClosureTime(tsk), tsk.SLAPauses, tsk.DeploymentMode
		parentImpact = cloneDimension(tsk.Factors.Impact)
		targetSF = cloneSourceFreshness(tsk.SourceFreshness)
		cp := cloneTaskRecord(tsk)
		origTsk = &cp
	}
	if _, fErr := checkFreshnessForMutation(targetSF, now); fErr != nil {
		unlock()
		return SLABreachFollowUpResult{}, fErr
	}
	pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, policyID, policyVersion)
	if !ok {
		unlock()
		return SLABreachFollowUpResult{}, ErrCommandInvariant
	}
	eval := evaluateSLADeterministicV2(pol, createdAt, closedAt, pauses, now)
	if eval == nil || (eval.State != "at-risk" && eval.State != "breached") {
		unlock()
		return SLABreachFollowUpResult{}, fmt.Errorf("%w: follow-up requires at-risk or breached SLA", ErrCommandInvariant)
	}
	taskID := newCommandID("tsk")
	escID := newCommandID("esc")
	notifID := newCommandID("enot")
	outboxID := newCommandID("outbox")
	idemKey := "notif-" + notifID
	urgencyVal := "high"
	if eval.State == "breached" {
		urgencyVal = "critical"
	}
	impactDim := parentImpact
	if impactDim == nil {
		impactDim = &Dimension{Value: "high", Source: "command:" + caller.ActorRef, ObservedAt: ts}
	}
	taskFactors := AuthorizedFactors{
		Priority: &Dimension{Value: "p0", Source: "command:" + caller.ActorRef, ObservedAt: ts},
		Urgency:  &Dimension{Value: urgencyVal, Source: "command:" + caller.ActorRef, ObservedAt: ts},
		Impact:   impactDim,
		SLARisk:  &Dimension{Value: eval.State, Source: pol.PolicySource, ObservedAt: eval.ObservedAt},
	}
	dueAt := eval.DueAt
	if dueAt == "" {
		dueAt = now.Add(time.Hour).UTC().Format(time.RFC3339Nano)
	}
	taskRec := CommandTaskRecord{
		TaskID:           taskID,
		TenantRef:        caller.TenantRef,
		EnvironmentRef:   caller.EnvironmentRef,
		DeploymentMode:   mode,
		Title:            fmt.Sprintf("SLA %s follow-up for %s", eval.State, targetID),
		ExpectedResult:   "Restore SLA compliance or document approved mitigation",
		SourceKind:       "sla",
		SourceID:         targetID,
		OwnerRef:         recipientRef,
		AssignmentState:  "assigned",
		Priority:         "p0",
		Factors:          taskFactors,
		DueAt:            dueAt,
		SLAPolicyID:      pol.PolicyID,
		SLAPolicyVersion: pol.Version,
		SourceFreshness:  targetSF,
		State:            TaskOpen,
		SourceMutated:    false,
		Revision:         1,
		CreatedAt:        now,
		UpdatedAt:        now,
		OwnershipHistory: []OwnershipPeriod{{
			OwnerRef: recipientRef, StartedAt: now, ChangedBy: caller.ActorRef, Provenance: "CAP-CMD-105:sla-followup",
		}},
		AuditTrail: []CommandAuditEntry{{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "sla.create-breach-task", Capability: "CAP-CMD-105", TargetKind: "task", TargetID: taskID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	var addedRelKeys []cmdScopedKey
	slaRel := CommandRelationRecord{
		RelationID: newCommandID("rel"), TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		RelationType: "task-source-sla", FromKind: string(Task), FromID: taskID, FromVersion: "1",
		ToKind: string(kind), ToID: targetID, ToOwner: "Command", ToVersion: pol.Version,
		Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
	}
	slaRelKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, slaRel.RelationID}
	s.store.relations[slaRelKey] = slaRel
	addedRelKeys = append(addedRelKeys, slaRelKey)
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
		incRel := CommandRelationRecord{
			RelationID: newCommandID("rel"), TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
			RelationType: "incident-task", FromKind: string(Incident), FromID: targetID, FromVersion: fmt.Sprintf("%d", updInc.Revision),
			ToKind: string(Task), ToID: taskID, ToOwner: "Command", ToVersion: "1",
			Status: "active", CreatedBy: caller.ActorRef, CreatedAt: now,
		}
		incRelKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, incRel.RelationID}
		s.store.relations[incRelKey] = incRel
		addedRelKeys = append(addedRelKeys, incRelKey)
	} else if origTsk != nil {
		updTsk := cloneTaskRecord(*origTsk)
		updTsk.Revision++
		updTsk.UpdatedAt = now
		updTsk.AuditTrail = append(updTsk.AuditTrail, CommandAuditEntry{
			AuditID: newCommandID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "sla.link-breach-followup-task", Capability: "CAP-CMD-105", TargetKind: "task", TargetID: targetID,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		})
		s.store.tasks[tk] = updTsk
	}
	notifInitStatus := "blocked-no-canonical-owner"
	obInitState := "blocked-no-canonical-owner"
	if s.notifPort != nil {
		notifInitStatus = "pending-dispatch"
		obInitState = "pending"
	}
	notifMsg := fmt.Sprintf("SLA %s escalation for %s %s", eval.State, kind, targetID)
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
		DeadlineAt:         now.Add(4 * time.Hour),
		Rationale:          strings.TrimSpace(rationale),
		Notifications: []EscalationNotification{{
			NotificationID: notifID,
			RecipientRef:   recipientRef,
			Message:        notifMsg,
			DeliveryStatus: notifInitStatus,
			OutboxID:       outboxID,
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
	obKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, outboxID}
	s.store.outbox[obKey] = CommandOutboxRecord{
		OutboxID: outboxID, IdempotencyKey: idemKey, Kind: "escalation-notification",
		TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		TargetKind: string(kind), TargetID: targetID, EscalationID: escID,
		ActorRef: caller.ActorRef, CorrelationID: caller.CorrelationID,
		PayloadDigest: computeCanonicalDigest("escalation-notification", escID, notifID, recipientRef, notifMsg),
		State:         obInitState, CreatedAt: now, UpdatedAt: now,
	}
	tKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, taskID}
	eKey := cmdScopedKey{caller.TenantRef, caller.EnvironmentRef, escID}
	s.store.tasks[tKey] = cloneTaskRecord(taskRec)
	s.store.escalations[eKey] = cloneEscalationRecord(escRec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.tasks, tKey)
		delete(s.store.escalations, eKey)
		delete(s.store.outbox, obKey)
		for _, rk := range addedRelKeys {
			delete(s.store.relations, rk)
		}
		if origInc != nil {
			s.store.incidents[tk] = *origInc
		}
		if origTsk != nil {
			s.store.tasks[tk] = *origTsk
		}
		unlock()
		return SLABreachFollowUpResult{}, err
	}
	unlock()

	// Dispatch notification honestly outside lock if NotificationDeliveryPort is wired (CMD-09).
	if s.notifPort != nil {
		dispatched, dErr := dispatchEscalationNotification(ctx, s.store, s.notifPort, s.now, caller, escID, notifID, outboxID, idemKey, recipientRef, notifMsg)
		if dErr != nil {
			return SLABreachFollowUpResult{}, dErr
		}
		escRec = dispatched
	}
	maskedTask, mErr := maskTaskRecordLive(ctx, s.auth, s.store, caller, taskRec)
	if mErr != nil {
		return SLABreachFollowUpResult{}, mErr
	}
	return SLABreachFollowUpResult{SLAState: eval.State, Task: maskedTask, Escalation: cloneEscalationRecord(escRec)}, nil
}

// PauseSLA pauses an active SLA with mandatory optimistic concurrency control (expectedRev > 0, A07).
func (s *SLAService) PauseSLA(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, timezone, reason string) (*AuthorizedSLA, error) {
	if expectedRev == 0 {
		return nil, ErrCommandInvalidInput
	}
	return s.pauseSLAInternal(ctx, caller, kind, targetID, expectedRev, timezone, reason)
}

// PauseSLAWithRevision enforces optimistic concurrency via ExpectedRevision > 0 (CMD-07 / CMD-08 / A07).
func (s *SLAService) PauseSLAWithRevision(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, timezone, reason string) (*AuthorizedSLA, error) {
	return s.PauseSLA(ctx, caller, kind, targetID, expectedRev, timezone, reason)
}

func (s *SLAService) pauseSLAInternal(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, timezone, reason string) (*AuthorizedSLA, error) {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(targetID) || !cmdValidFreeText(reason, 256) {
		return nil, ErrCommandInvalidInput
	}
	if _, tzErr := time.LoadLocation(timezone); timezone == "" || tzErr != nil {
		return nil, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-105", "sla.pause"); err != nil {
		return nil, err
	}
	okR, e1 := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantRead)
	okM, e2 := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantManage)
	if e1 != nil || e2 != nil || !okR || !okM {
		return nil, ErrCommandUnauthorized
	}
	var evaluated *AuthorizedSLA
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	err := asgn.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "sla.pause", "CAP-CMD-105", reason,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if inc.State == IncidentClosed || inc.State == IncidentResolved {
				return fmt.Errorf("%w: cannot pause SLA on resolved or closed incident", ErrCommandInvariant)
			}
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, inc.SLAPolicyID, inc.SLAPolicyVersion)
			if !ok || !pol.Applicable || !pol.PauseAllowed {
				return fmt.Errorf("%w: SLA policy does not allow pause", ErrCommandInvariant)
			}
			if len(inc.SLAPauses) > 0 && inc.SLAPauses[len(inc.SLAPauses)-1].ResumedAt == nil {
				return ErrCommandConflict
			}
			currentSLA := evaluateSLADeterministicV2(pol, inc.CreatedAt, incidentSLAClosureTime(*inc), inc.SLAPauses, now)
			if currentSLA == nil || currentSLA.State == "breached" || currentSLA.State == "not-applicable" || currentSLA.State == "unknown" {
				st := "nil"
				if currentSLA != nil {
					st = currentSLA.State
				}
				return fmt.Errorf("%w: cannot pause SLA in state %s", ErrCommandInvariant, st)
			}
			if n := len(inc.SLAPauses); n > 0 && inc.SLAPauses[n-1].ResumedAt != nil && now.Before(*inc.SLAPauses[n-1].ResumedAt) {
				return ErrCommandInvariant
			}
			inc.SLAPauses = append(inc.SLAPauses, SLAPauseInterval{
				PausedAt: now, ActorRef: caller.ActorRef, Reason: strings.TrimSpace(reason), Timezone: timezone,
			})
			evaluated = evaluateSLADeterministicV2(pol, inc.CreatedAt, incidentSLAClosureTime(*inc), inc.SLAPauses, now)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if tsk.State.IsTerminal() {
				return fmt.Errorf("%w: cannot pause SLA on terminal task", ErrCommandInvariant)
			}
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, tsk.SLAPolicyID, tsk.SLAPolicyVersion)
			if !ok || !pol.Applicable || !pol.PauseAllowed {
				return fmt.Errorf("%w: SLA policy does not allow pause", ErrCommandInvariant)
			}
			if len(tsk.SLAPauses) > 0 && tsk.SLAPauses[len(tsk.SLAPauses)-1].ResumedAt == nil {
				return ErrCommandConflict
			}
			currentSLA := evaluateSLADeterministicV2(pol, tsk.CreatedAt, taskSLAClosureTime(*tsk), tsk.SLAPauses, now)
			if currentSLA == nil || currentSLA.State == "breached" || currentSLA.State == "not-applicable" || currentSLA.State == "unknown" {
				st := "nil"
				if currentSLA != nil {
					st = currentSLA.State
				}
				return fmt.Errorf("%w: cannot pause SLA in state %s", ErrCommandInvariant, st)
			}
			if n := len(tsk.SLAPauses); n > 0 && tsk.SLAPauses[n-1].ResumedAt != nil && now.Before(*tsk.SLAPauses[n-1].ResumedAt) {
				return ErrCommandInvariant
			}
			tsk.SLAPauses = append(tsk.SLAPauses, SLAPauseInterval{
				PausedAt: now, ActorRef: caller.ActorRef, Reason: strings.TrimSpace(reason), Timezone: timezone,
			})
			evaluated = evaluateSLADeterministicV2(pol, tsk.CreatedAt, taskSLAClosureTime(*tsk), tsk.SLAPauses, now)
			return nil
		},
	)
	return evaluated, err
}

// ResumeSLA resumes a paused SLA with mandatory optimistic concurrency control (expectedRev > 0, A07).
func (s *SLAService) ResumeSLA(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, reason string) (*AuthorizedSLA, error) {
	if expectedRev == 0 {
		return nil, ErrCommandInvalidInput
	}
	return s.resumeSLAInternal(ctx, caller, kind, targetID, expectedRev, reason)
}

// ResumeSLAWithRevision enforces optimistic concurrency via ExpectedRevision > 0 (CMD-07 / CMD-08 / A07).
func (s *SLAService) ResumeSLAWithRevision(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, reason string) (*AuthorizedSLA, error) {
	return s.ResumeSLA(ctx, caller, kind, targetID, expectedRev, reason)
}

func (s *SLAService) resumeSLAInternal(ctx context.Context, caller CommandCallerContext, kind Kind, targetID string, expectedRev uint64, reason string) (*AuthorizedSLA, error) {
	if (kind != Incident && kind != Task) || expectedRev == 0 || !cmdValidStrictID(targetID) || !cmdValidFreeText(reason, 256) {
		return nil, ErrCommandInvalidInput
	}
	if err := authorizeCommandMutationLive(ctx, s.auth, s.policy, caller, PermCommandCoordinate, kind, targetID, "CAP-CMD-105", "sla.resume"); err != nil {
		return nil, err
	}
	okR, e1 := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantRead)
	okM, e2 := liveHasPerm(ctx, s.auth, caller, PermSettingsTenantManage)
	if e1 != nil || e2 != nil || !okR || !okM {
		return nil, ErrCommandUnauthorized
	}
	var evaluated *AuthorizedSLA
	asgn := &AssignmentService{store: s.store, auth: s.auth, policy: s.policy, now: s.now}
	err := asgn.mutateTargetWithOptions(ctx, caller, kind, targetID, expectedRev, true, "sla.resume", "CAP-CMD-105", reason,
		func(inc *CommandIncidentRecord, now time.Time) error {
			if inc.State == IncidentClosed || inc.State == IncidentResolved {
				return fmt.Errorf("%w: cannot resume SLA on resolved or closed incident", ErrCommandInvariant)
			}
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, inc.SLAPolicyID, inc.SLAPolicyVersion)
			if !ok {
				return ErrCommandNotFound
			}
			n := len(inc.SLAPauses)
			if n == 0 || inc.SLAPauses[n-1].ResumedAt != nil {
				return ErrCommandConflict
			}
			if now.Before(inc.SLAPauses[n-1].PausedAt) {
				return ErrCommandInvariant
			}
			t := now
			inc.SLAPauses[n-1].ResumedAt = &t
			evaluated = evaluateSLADeterministicV2(pol, inc.CreatedAt, incidentSLAClosureTime(*inc), inc.SLAPauses, now)
			return nil
		},
		func(tsk *CommandTaskRecord, now time.Time) error {
			if tsk.State.IsTerminal() {
				return fmt.Errorf("%w: cannot resume SLA on terminal task", ErrCommandInvariant)
			}
			pol, ok := findPolicyForItem(s.store, caller.TenantRef, caller.EnvironmentRef, tsk.SLAPolicyID, tsk.SLAPolicyVersion)
			if !ok {
				return ErrCommandNotFound
			}
			n := len(tsk.SLAPauses)
			if n == 0 || tsk.SLAPauses[n-1].ResumedAt != nil {
				return ErrCommandConflict
			}
			if now.Before(tsk.SLAPauses[n-1].PausedAt) {
				return ErrCommandInvariant
			}
			t := now
			tsk.SLAPauses[n-1].ResumedAt = &t
			evaluated = evaluateSLADeterministicV2(pol, tsk.CreatedAt, taskSLAClosureTime(*tsk), tsk.SLAPauses, now)
			return nil
		},
	)
	return evaluated, err
}

// evaluateSLADeterministic delegates to evaluateSLADeterministicV2 (with calendar/DST/overflow guards).
func evaluateSLADeterministic(pol SLAPolicyRecord, startedAt time.Time, pauses []SLAPauseInterval, now time.Time) *AuthorizedSLA {
	return evaluateSLADeterministicV2(pol, startedAt, nil, pauses, now)
}
