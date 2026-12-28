package casequeue

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
)

// -------------------------------------------------------------------------
// CAP-INV-101 & CAP-INV-102: CaseService (Lifecycle, Assignment, Links, Export)
// -------------------------------------------------------------------------

// CaseHandoffVerifierPort performs fail-closed canonical server-side verification of cross-capability
// handoff packages (Hunt promotions, Event Search links, Event Inspection links, Artifact proposals,
// and Evidence candidates) before Investigate accepts them (INV-C03).
type CaseHandoffVerifierPort interface {
	VerifyHuntPromotion(ctx context.Context, caller CallerContext, pkg *hunt.CasePromotionPackage) (*hunt.CasePromotionPackage, error)
	VerifyEventSearchLink(ctx context.Context, caller CallerContext, draft *search.CaseResultLinkDraft) (*search.CaseResultLinkDraft, error)
	VerifyEventInspectionLink(ctx context.Context, caller CallerContext, draft *inspection.CaseEventLinkDraft) (*inspection.CaseEventLinkDraft, error)
	VerifyArtifactProposal(ctx context.Context, caller CallerContext, draft *inspection.ArtifactProposalDraft) (*inspection.ArtifactProposalDraft, error)
	VerifyEvidenceCandidate(ctx context.Context, caller CallerContext, draft *inspection.EvidenceCandidateDraft) (*inspection.EvidenceCandidateDraft, error)
}

type CaseService struct {
	store           *InvestigateCaseStore
	policy          Class2PolicyPort
	incidents       IncidentReadPort
	handoffVerifier CaseHandoffVerifierPort
	objAuth         ObjectAuthorizerPort
	now             func() time.Time
}

func NewCaseService(store *InvestigateCaseStore, policy Class2PolicyPort, incidents IncidentReadPort) (*CaseService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &CaseService{
		store:     store,
		policy:    policy,
		incidents: incidents,
		now:       func() time.Time { return time.Now().UTC() },
	}, nil
}

// WithHandoffVerifier attaches the mandatory canonical handoff verifier required by AcceptHuntPromotion,
// AcceptEventSearchLink, and AcceptEventInspectionLink (INV-C03).
func (s *CaseService) WithHandoffVerifier(v CaseHandoffVerifierPort) *CaseService {
	if s != nil {
		s.handoffVerifier = v
	}
	return s
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *CaseService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *CaseService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

type CreateCaseRequest struct {
	HumanID         string
	Title           string
	Objective       string
	Scope           string
	NextAction      string
	OwnerRef        string
	ContributorRefs []string
	InitialState    CaseState
	Rationale       string
}

func (s *CaseService) CreateCase(ctx context.Context, caller CallerContext, req CreateCaseRequest) (CaseRecord, error) {
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseCreate, "CAP-INV-102", "case.create", "new-case"); err != nil {
		return CaseRecord{}, err
	}
	if !validFreeText(req.Title, 200) || !validFreeText(req.Objective, 1000) || !validFreeText(req.Scope, 1000) ||
		!validOptionalText(req.NextAction, 300) || !validOptionalText(req.Rationale, 500) {
		return CaseRecord{}, ErrInvalidInput
	}
	ownerRef := strings.TrimSpace(req.OwnerRef)
	if ownerRef == "" {
		ownerRef = caller.ActorRef
	}
	contribs, err := sanitizeActorList(req.ContributorRefs, ownerRef)
	state := req.InitialState
	if state == "" {
		state = CaseOpen
	}
	if !validStrictID(ownerRef) || err != nil ||
		(state != CaseRequested && state != CaseOpen && state != CaseActive) {
		return CaseRecord{}, ErrInvalidInput
	}
	now := s.now()
	id := newOpaqueID("case")
	humanID := strings.TrimSpace(req.HumanID)
	if humanID == "" {
		humanID = strings.ToUpper(id)
	}
	if !validStrictID(humanID) {
		return CaseRecord{}, ErrInvalidInput
	}
	rec := CaseRecord{
		CaseID:          id,
		HumanID:         humanID,
		TenantRef:       caller.TenantRef,
		EnvironmentRef:  caller.EnvironmentRef,
		Title:           strings.TrimSpace(req.Title),
		Objective:       strings.TrimSpace(req.Objective),
		Scope:           strings.TrimSpace(req.Scope),
		NextAction:      strings.TrimSpace(req.NextAction),
		State:           state,
		OwnerRef:        ownerRef,
		ContributorRefs: contribs,
		Freshness:       "available",
		ActivityState:   "available",
		MetadataVersion: 1,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		AuditTrail: []AuditEntry{{
			AuditID:       newOpaqueID("aud"),
			Timestamp:     now,
			ActorRef:      caller.ActorRef,
			Action:        "case.create",
			Capability:    "CAP-INV-102",
			TargetKind:    "case",
			TargetID:      id,
			Rationale:     strings.TrimSpace(req.Rationale),
			CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CaseRecord{}, err
	}
	defer unlock()
	s.store.cases[k] = cloneCaseRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.cases, k)
		return CaseRecord{}, err
	}
	return cloneCaseRecord(rec), nil
}

type UpdateCaseMetadataRequest struct {
	CaseID           string
	ExpectedRevision uint64
	Objective        string
	Scope            string
	NextAction       string
	Rationale        string
}

func (s *CaseService) UpdateMetadata(ctx context.Context, caller CallerContext, req UpdateCaseMetadataRequest) (CaseRecord, error) {
	if !validStrictID(req.CaseID) || !validFreeText(req.Objective, 1000) || !validFreeText(req.Scope, 1000) || !validOptionalText(req.NextAction, 300) || !validFreeText(req.Rationale, 500) {
		return CaseRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", "case.update-metadata", req.CaseID); err != nil {
		return CaseRecord{}, err
	}
	return s.mutateCase(ctx, caller, req.CaseID, req.ExpectedRevision, false, "case.update-metadata", "CAP-INV-102", req.Rationale, func(c *CaseRecord) error {
		c.Objective = strings.TrimSpace(req.Objective)
		c.Scope = strings.TrimSpace(req.Scope)
		c.NextAction = strings.TrimSpace(req.NextAction)
		c.MetadataVersion++
		return nil
	})
}

type AssignCaseRequest struct {
	CaseID           string
	ExpectedRevision uint64
	OwnerRef         string
	ContributorRefs  []string
	Rationale        string
	FromCaseQueue    bool
}

// AssignCase handles CAP-INV-102 Case ownership/contributor assignment (and CAP-INV-101 delegation).
func (s *CaseService) AssignCase(ctx context.Context, caller CallerContext, req AssignCaseRequest) (CaseRecord, error) {
	contribs, err := sanitizeActorList(req.ContributorRefs, req.OwnerRef)
	if !validStrictID(req.CaseID) || !validStrictID(req.OwnerRef) || !validFreeText(req.Rationale, 500) || err != nil {
		return CaseRecord{}, ErrInvalidInput
	}
	action := "case.assign"
	if req.FromCaseQueue {
		action = "case-queue.delegate-assign"
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", action, req.CaseID); err != nil {
		return CaseRecord{}, err
	}
	return s.mutateCase(ctx, caller, req.CaseID, req.ExpectedRevision, false, action, "CAP-INV-102", req.Rationale, func(c *CaseRecord) error {
		c.OwnerRef = req.OwnerRef
		c.ContributorRefs = contribs
		return nil
	})
}

type TransitionCaseRequest struct {
	CaseID           string
	ExpectedRevision uint64
	TargetState      CaseState
	Rationale        string
}

func (s *CaseService) TransitionState(ctx context.Context, caller CallerContext, req TransitionCaseRequest) (CaseRecord, error) {
	if !validStrictID(req.CaseID) || !req.TargetState.IsValid() || !validFreeText(req.Rationale, 500) {
		return CaseRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", "case.transition", req.CaseID); err != nil {
		return CaseRecord{}, err
	}
	return s.mutateCase(ctx, caller, req.CaseID, req.ExpectedRevision, true, "case.transition:"+string(req.TargetState), "CAP-INV-102", req.Rationale, func(c *CaseRecord) error {
		if c.State == CaseClosed && req.TargetState != CaseReopened {
			return fmt.Errorf("%w: closed Case must transition to reopened first", ErrForbiddenInvariant)
		}
		if req.TargetState == CaseReopened && c.State != CaseClosed {
			return fmt.Errorf("%w: only a closed Case may be reopened", ErrForbiddenInvariant)
		}
		c.PriorState = c.State
		c.State = req.TargetState
		if req.TargetState == CaseClosed {
			c.CloseReason = strings.TrimSpace(req.Rationale)
		} else if req.TargetState == CaseReopened {
			c.ReopenReason = strings.TrimSpace(req.Rationale)
		}
		return nil
	})
}

type LinkIncidentResult struct {
	Case            CaseRecord `json:"case"`
	IncidentID      string     `json:"incident_id"`
	IncidentMutated bool       `json:"incident_mutated"`
}

// LinkIncident links one or more Command Incidents to a Case read-only without mutating Command ownership.
func (s *CaseService) LinkIncident(ctx context.Context, caller CallerContext, caseID string, expectedRev uint64, incidentID, rationale string) (LinkIncidentResult, error) {
	if !validStrictID(caseID) || !validStrictID(incidentID) || !validFreeText(rationale, 500) {
		return LinkIncidentResult{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermIncidentRead) || isNilInterface(s.incidents) {
		return LinkIncidentResult{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", "case.link-incident", caseID); err != nil {
		return LinkIncidentResult{}, err
	}
	ri, err := s.incidents.ResolveIncidentReadOnly(ctx, caller.TenantRef, caller.EnvironmentRef, incidentID)
	if err != nil || !ri.Exists || !ri.Allowed || ri.TenantRef != caller.TenantRef || (ri.EnvironmentRef != "" && ri.EnvironmentRef != caller.EnvironmentRef) {
		return LinkIncidentResult{}, ErrUnauthorized
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "incident", incidentID) {
		return LinkIncidentResult{}, ErrNotFound
	}
	updated, err := s.mutateCase(ctx, caller, caseID, expectedRev, false, "case.link-incident", "CAP-INV-102", rationale, func(c *CaseRecord) error {
		for _, id := range c.LinkedIncidentIDs {
			if id == incidentID {
				return nil
			}
		}
		c.LinkedIncidentIDs = append(c.LinkedIncidentIDs, incidentID)
		sort.Strings(c.LinkedIncidentIDs)
		return nil
	})
	if err != nil {
		return LinkIncidentResult{}, err
	}
	return LinkIncidentResult{Case: updated, IncidentID: incidentID, IncidentMutated: false}, nil
}

// AcceptHuntPromotion creates a new Case from a selective Hunt CasePromotionPackage (CAP-INV-005 -> CAP-INV-102)
// preserving Hunt provenance without mutating the Hunt or auto-confirming Findings.
func (s *CaseService) AcceptHuntPromotion(ctx context.Context, caller CallerContext, pkg *hunt.CasePromotionPackage, title string) (CaseRecord, error) {
	if pkg == nil || pkg.TenantRef != caller.TenantRef || pkg.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(pkg.SourceHuntID) || !validStrictID(pkg.PromotionID) || !pkg.SourceHuntState.IsValid() ||
		len(pkg.SelectedReferences) == 0 || pkg.HuntMutatedIntoCase || pkg.AutoConfirmedFinding ||
		!validFreeText(title, 200) || !validFreeText(pkg.Summary, 1000) ||
		!validFreeText(pkg.Question, 1000) || !validFreeText(pkg.Scope, 1000) {
		return CaseRecord{}, ErrInvalidInput
	}
	if len(pkg.SelectedEvents) > 0 && len(pkg.SelectedEventRefs) > 0 && len(pkg.SelectedEventRefs) != len(pkg.SelectedEvents) {
		return CaseRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseCreate, "CAP-INV-102", "case.accept-hunt-promotion", pkg.SourceHuntID); err != nil {
		return CaseRecord{}, err
	}
	// INV-C03: Canonical server-side verification is mandatory; never trust mutable client-provided packages.
	if isNilInterface(s.handoffVerifier) {
		return CaseRecord{}, ErrUnauthorized
	}
	verifiedPkg, vErr := s.handoffVerifier.VerifyHuntPromotion(ctx, caller, pkg)
	if vErr != nil || verifiedPkg == nil {
		if vErr != nil {
			return CaseRecord{}, vErr
		}
		return CaseRecord{}, ErrUnauthorized
	}
	// P1-03: Derive ALL persisted slices strictly from canonical server-verified verifiedPkg!
	pkg = verifiedPkg
	if pkg.TenantRef != caller.TenantRef || pkg.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(pkg.SourceHuntID) || !validStrictID(pkg.PromotionID) || !pkg.SourceHuntState.IsValid() ||
		len(pkg.SelectedReferences) == 0 || pkg.HuntMutatedIntoCase || pkg.AutoConfirmedFinding ||
		!validFreeText(pkg.Summary, 1000) || !validFreeText(pkg.Question, 1000) || !validFreeText(pkg.Scope, 1000) {
		return CaseRecord{}, ErrInvalidInput
	}
	for _, lim := range pkg.Limitations {
		if !validFreeText(lim, 500) {
			return CaseRecord{}, ErrInvalidInput
		}
	}
	contribs, err := sanitizeActorList(pkg.ContributorRefs, caller.ActorRef)
	if err != nil {
		return CaseRecord{}, ErrInvalidInput
	}
	promotedRefs := make([]PromotedHuntReference, 0, len(pkg.SelectedReferences))
	for _, ref := range pkg.SelectedReferences {
		if !validStrictID(string(ref.Kind)) || !validStrictID(ref.ID) ||
			(ref.QueryRef != "" && !validStrictID(ref.QueryRef)) ||
			(ref.State != "" && !validStrictID(string(ref.State))) ||
			(ref.Version != "" && !validStrictID(ref.Version)) ||
			(ref.ProvenanceRef != "" && !validStrictID(ref.ProvenanceRef)) {
			return CaseRecord{}, ErrInvalidInput
		}
		promotedRefs = append(promotedRefs, PromotedHuntReference{
			Kind:          string(ref.Kind),
			ID:            ref.ID,
			QueryRef:      ref.QueryRef,
			State:         string(ref.State),
			Version:       ref.Version,
			ProvenanceRef: ref.ProvenanceRef,
		})
	}
	// Preserve real telemetry SourceRef & Search Job provenance on promoted events; never substitute SourceHuntID.
	promotedEvents := make([]hunt.PromotedEventRef, 0, len(pkg.SelectedEvents))
	if len(pkg.SelectedEvents) > 0 {
		if len(pkg.SelectedEventRefs) > 0 && len(pkg.SelectedEventRefs) != len(pkg.SelectedEvents) {
			return CaseRecord{}, ErrInvalidInput
		}
		for i, ev := range pkg.SelectedEvents {
			if !validStrictID(ev.EventRef) || !validStrictID(ev.SourceRef) ||
				(ev.JobID != "" && !validStrictID(ev.JobID)) ||
				(ev.RunID != "" && !validStrictID(ev.RunID)) ||
				(ev.QueryVersion != "" && !validStrictID(ev.QueryVersion)) {
				return CaseRecord{}, ErrInvalidInput
			}
			if len(pkg.SelectedEventRefs) > 0 && pkg.SelectedEventRefs[i] != ev.EventRef {
				return CaseRecord{}, ErrInvalidInput
			}
			promotedEvents = append(promotedEvents, ev)
		}
	} else if len(pkg.SelectedEventRefs) > 0 {
		// Unattributed bare event refs cannot fabricate a telemetry source from SourceHuntID;
		// only canonical "event:<source>@<eventRef>" pairs are accepted when SelectedEvents is omitted.
		for _, raw := range pkg.SelectedEventRefs {
			rest, ok := strings.CutPrefix(raw, "event:")
			src, evID, sep := strings.Cut(rest, "@")
			if !ok || !sep || !validStrictID(src) || !validStrictID(evID) {
				return CaseRecord{}, ErrInvalidInput
			}
			promotedEvents = append(promotedEvents, hunt.PromotedEventRef{EventRef: evID, SourceRef: src})
		}
	}
	now := s.now()
	id := newOpaqueID("case")
	rec := CaseRecord{
		CaseID:          id,
		HumanID:         strings.ToUpper(id),
		TenantRef:       caller.TenantRef,
		EnvironmentRef:  caller.EnvironmentRef,
		Title:           strings.TrimSpace(title),
		Objective:       strings.TrimSpace(pkg.Question),
		Scope:           strings.TrimSpace(pkg.Scope),
		NextAction:      "review-promoted-hunt-references",
		State:           CaseOpen,
		OwnerRef:        caller.ActorRef,
		ContributorRefs: contribs,
		HuntLinks: []HuntProvenanceLink{{
			PromotionID:        pkg.PromotionID,
			HuntID:             pkg.SourceHuntID,
			HuntState:          string(pkg.SourceHuntState),
			Summary:            strings.TrimSpace(pkg.Summary),
			SelectedReferences: promotedRefs,
			Limitations:        append([]string(nil), pkg.Limitations...),
			LinkedAt:           now,
		}},
		Freshness:       "available",
		ActivityState:   "available",
		MetadataVersion: 1,
		Revision:        1,
		CreatedAt:       now,
		UpdatedAt:       now,
		AuditTrail: []AuditEntry{{
			AuditID:       newOpaqueID("aud"),
			Timestamp:     now,
			ActorRef:      caller.ActorRef,
			Action:        "case.accept-hunt-promotion",
			Capability:    "CAP-INV-102",
			TargetKind:    "case",
			TargetID:      id,
			Rationale:     "promoted from hunt " + pkg.SourceHuntID,
			CorrelationID: caller.CorrelationID,
		}},
	}
	for _, ev := range promotedEvents {
		rec.EventLinks = append(rec.EventLinks, CaseEventLink{
			LinkID:       newOpaqueID("clnk"),
			EventRef:     ev.EventRef,
			SourceRef:    ev.SourceRef,
			JobID:        ev.JobID,
			RunID:        ev.RunID,
			QueryVersion: ev.QueryVersion,
			LinkedBy:     caller.ActorRef,
			Rationale:    "hunt-promotion:" + pkg.PromotionID,
			LinkedAt:     now,
		})
	}
	k := scopedKey{caller.TenantRef, id}
	hk := consumedHandoffKey{tenant: caller.TenantRef, kind: "hunt-promotion", handoffID: pkg.PromotionID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CaseRecord{}, err
	}
	defer unlock()
	if _, replayed := s.store.consumedHandoffs[hk]; replayed {
		return CaseRecord{}, ErrConflict
	}
	s.store.cases[k] = cloneCaseRecord(rec)
	s.store.consumedHandoffs[hk] = ConsumedHandoffRecord{
		HandoffKind:    "hunt-promotion",
		HandoffID:      pkg.PromotionID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		TargetCaseID:   id,
		ResultObjectID: id,
		PayloadDigest:  pkg.PayloadDigest,
		ConsumedBy:     caller.ActorRef,
		ConsumedAt:     now,
	}
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.cases, k)
		delete(s.store.consumedHandoffs, hk)
		return CaseRecord{}, err
	}
	return cloneCaseRecord(rec), nil
}

// AcceptEventSearchLink attaches selected Event Search results to a Case without mutating source Events or auto-creating Evidence (OPEN-014).
func (s *CaseService) AcceptEventSearchLink(ctx context.Context, caller CallerContext, expectedRev uint64, draft *search.CaseResultLinkDraft) (CaseRecord, error) {
	if draft == nil || !validStrictID(draft.DraftID) || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(draft.CaseRef) || len(draft.SelectedResults) == 0 ||
		draft.EventMutated || draft.AutoCreatedArtifact || draft.AutoCreatedEvidence || !validFreeText(draft.Rationale, 500) {
		return CaseRecord{}, ErrInvalidInput
	}
	for _, res := range draft.SelectedResults {
		if !validStrictID(res.Ref) || !validStrictID(res.Source) {
			return CaseRecord{}, ErrInvalidInput
		}
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", "case.accept-search-link", draft.CaseRef); err != nil {
		return CaseRecord{}, err
	}
	if isNilInterface(s.handoffVerifier) {
		return CaseRecord{}, ErrUnauthorized
	}
	verifiedDraft, vErr := s.handoffVerifier.VerifyEventSearchLink(ctx, caller, draft)
	if vErr != nil || verifiedDraft == nil {
		if vErr != nil {
			return CaseRecord{}, vErr
		}
		return CaseRecord{}, ErrUnauthorized
	}
	draft = verifiedDraft
	now := s.now()
	hk := consumedHandoffKey{tenant: caller.TenantRef, kind: "search-link", handoffID: draft.DraftID}
	return s.mutateCaseWithHandoff(ctx, caller, draft.CaseRef, expectedRev, false, "case.accept-search-link", "CAP-INV-102", draft.Rationale, hk, ConsumedHandoffRecord{
		HandoffKind:    "search-link",
		HandoffID:      draft.DraftID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		TargetCaseID:   draft.CaseRef,
		ResultObjectID: draft.CaseRef,
		PayloadDigest:  draft.PayloadDigest,
		ConsumedBy:     caller.ActorRef,
		ConsumedAt:     now,
	}, func(c *CaseRecord) error {
		for _, res := range draft.SelectedResults {
			c.EventLinks = append(c.EventLinks, CaseEventLink{
				LinkID:       newOpaqueID("clnk"),
				EventRef:     res.Ref,
				SourceRef:    res.Source,
				JobID:        draft.JobID,
				RunID:        draft.RunID,
				QueryVersion: draft.QueryVersion,
				LinkedBy:     caller.ActorRef,
				Rationale:    draft.Rationale,
				LinkedAt:     now,
			})
		}
		return nil
	})
}

// AcceptEventInspectionLink attaches a CAP-INV-004 CaseEventLinkDraft to a Case (OPEN-014 reference-only).
func (s *CaseService) AcceptEventInspectionLink(ctx context.Context, caller CallerContext, expectedRev uint64, draft *inspection.CaseEventLinkDraft) (CaseRecord, error) {
	if draft == nil || !validStrictID(draft.DraftID) || draft.TenantRef != caller.TenantRef || draft.EnvironmentRef != caller.EnvironmentRef ||
		!validStrictID(draft.CaseRef) || !validStrictID(draft.EventRef) || !validStrictID(draft.SourceRef) ||
		draft.EventMutated || draft.AutoPromoted || !draft.Open014RefOnly || !validFreeText(draft.Rationale, 500) {
		return CaseRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseManage, "CAP-INV-102", "case.accept-inspection-link", draft.CaseRef); err != nil {
		return CaseRecord{}, err
	}
	if isNilInterface(s.handoffVerifier) {
		return CaseRecord{}, ErrUnauthorized
	}
	verifiedDraft, vErr := s.handoffVerifier.VerifyEventInspectionLink(ctx, caller, draft)
	if vErr != nil || verifiedDraft == nil {
		if vErr != nil {
			return CaseRecord{}, vErr
		}
		return CaseRecord{}, ErrUnauthorized
	}
	draft = verifiedDraft
	now := s.now()
	hk := consumedHandoffKey{tenant: caller.TenantRef, kind: "inspection-link", handoffID: draft.DraftID}
	return s.mutateCaseWithHandoff(ctx, caller, draft.CaseRef, expectedRev, false, "case.accept-inspection-link", "CAP-INV-102", draft.Rationale, hk, ConsumedHandoffRecord{
		HandoffKind:    "inspection-link",
		HandoffID:      draft.DraftID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		TargetCaseID:   draft.CaseRef,
		ResultObjectID: draft.CaseRef,
		PayloadDigest:  draft.PayloadDigest,
		ConsumedBy:     caller.ActorRef,
		ConsumedAt:     now,
	}, func(c *CaseRecord) error {
		c.EventLinks = append(c.EventLinks, CaseEventLink{
			LinkID:        newOpaqueID("clnk"),
			EventRef:      draft.EventRef,
			SourceRef:     draft.SourceRef,
			DataSourceRef: draft.DataSourceRef,
			JobID:         draft.JobID,
			RunID:         draft.RunID,
			QueryVersion:  draft.QueryVersion,
			LinkedBy:      caller.ActorRef,
			Rationale:     draft.Rationale,
			LinkedAt:      now,
		})
		return nil
	})
}

type ExportManifest struct {
	ExportID                string     `json:"export_id"`
	TenantRef               string     `json:"tenant_ref"`
	EnvironmentRef          string     `json:"environment_ref"`
	ActorRef                string     `json:"actor_ref"`
	Rows                    []Row      `json:"rows"`
	PermissionFilteredCount int        `json:"permission_filtered_count"`
	ExportEngineOwned       bool       `json:"export_engine_owned"`
	PreparedAt              time.Time  `json:"prepared_at"`
	Audit                   AuditEntry `json:"audit"`
}

// PrepareExport produces an audited, permission-filtered CAP-INV-101 export manifest without owning an export engine.
func (s *CaseService) PrepareExport(ctx context.Context, caller CallerContext, in Input, resolver CaseQueueOwnerResolver, rationale string) (ExportManifest, error) {
	if !validFreeText(rationale, 500) {
		return ExportManifest{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermCaseRead, "CAP-INV-101", "case-queue.prepare-export", caller.TenantRef); err != nil {
		return ExportManifest{}, err
	}
	if in.TenantRef != caller.TenantRef || in.EnvironmentRef != caller.EnvironmentRef {
		return ExportManifest{}, ErrUnauthorized
	}
	in.ExportRequested = false
	res := ProjectAuthorized(ctx, in, resolver)
	if !res.Allowed || res.Projection == nil {
		return ExportManifest{}, fmt.Errorf("%w: %s", ErrUnauthorized, res.ErrorCode)
	}
	now := s.now()
	expID := newOpaqueID("exp")
	return ExportManifest{
		ExportID:                expID,
		TenantRef:               caller.TenantRef,
		EnvironmentRef:          caller.EnvironmentRef,
		ActorRef:                caller.ActorRef,
		Rows:                    append([]Row(nil), res.Projection.Rows...),
		PermissionFilteredCount: res.Projection.PermissionFilteredCases + res.Projection.PermissionFilteredElements,
		ExportEngineOwned:       false,
		PreparedAt:              now,
		Audit: AuditEntry{
			AuditID:       newOpaqueID("aud"),
			Timestamp:     now,
			ActorRef:      caller.ActorRef,
			Action:        "case-queue.prepare-export",
			Capability:    "CAP-INV-101",
			TargetKind:    "case-queue",
			TargetID:      expID,
			Rationale:     strings.TrimSpace(rationale),
			CorrelationID: caller.CorrelationID,
		},
	}, nil
}

func (s *CaseService) mutateCase(ctx context.Context, caller CallerContext, caseID string, expectedRev uint64, allowClosed bool, action, capID, rationale string, fn func(*CaseRecord) error) (CaseRecord, error) {
	return s.mutateCaseWithHandoff(ctx, caller, caseID, expectedRev, allowClosed, action, capID, rationale, consumedHandoffKey{}, ConsumedHandoffRecord{}, fn)
}

func (s *CaseService) mutateCaseWithHandoff(ctx context.Context, caller CallerContext, caseID string, expectedRev uint64, allowClosed bool, action, capID, rationale string, hk consumedHandoffKey, consumed ConsumedHandoffRecord, fn func(*CaseRecord) error) (CaseRecord, error) {
	k := scopedKey{caller.TenantRef, caseID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return CaseRecord{}, err
	}
	defer unlock()
	if hk.handoffID != "" {
		if _, replayed := s.store.consumedHandoffs[hk]; replayed {
			return CaseRecord{}, ErrConflict
		}
	}
	orig, ok := s.store.cases[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef || !isObjectAuthorized(ctx, s.objAuth, caller, "case", caseID) {
		return CaseRecord{}, ErrNotFound
	}
	if !allowClosed && orig.State == CaseClosed {
		return CaseRecord{}, fmt.Errorf("%w: closed Case cannot be mutated without reopening", ErrForbiddenInvariant)
	}
	if expectedRev != 0 && orig.Revision != expectedRev {
		return CaseRecord{}, ErrConflict
	}
	updated := cloneCaseRecord(orig)
	if err := fn(&updated); err != nil {
		return CaseRecord{}, err
	}
	now := s.now()
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID:       newOpaqueID("aud"),
		Timestamp:     now,
		ActorRef:      caller.ActorRef,
		Action:        action,
		Capability:    capID,
		TargetKind:    "case",
		TargetID:      caseID,
		Rationale:     strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	s.store.cases[k] = cloneCaseRecord(updated)
	if hk.handoffID != "" {
		s.store.consumedHandoffs[hk] = consumed
	}
	if err := s.store.persistLocked(); err != nil {
		s.store.cases[k] = orig
		if hk.handoffID != "" {
			delete(s.store.consumedHandoffs, hk)
		}
		return CaseRecord{}, err
	}
	return cloneCaseRecord(updated), nil
}

// -------------------------------------------------------------------------
// CAP-INV-101: Persistent SavedViewService & CanonicalCaseQueueResolver
// -------------------------------------------------------------------------

type SavedViewService struct {
	store  *InvestigateCaseStore
	policy Class2PolicyPort
	now    func() time.Time
}

func NewSavedViewService(store *InvestigateCaseStore, policy Class2PolicyPort) (*SavedViewService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &SavedViewService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

type SaveViewRequest struct {
	ViewID           string
	ExpectedRevision uint64
	Name             string
	Version          string
	SharedWith       []string
	Fields           []SavedViewField
	Filters          []SavedViewFilter
	Sort             []SavedViewSort
}

func (s *SavedViewService) SaveView(ctx context.Context, caller CallerContext, req SaveViewRequest) (SavedViewRecord, error) {
	viewID := strings.TrimSpace(req.ViewID)
	if viewID == "" {
		viewID = newOpaqueID("view")
	}
	sharedWith, err := sanitizeActorList(req.SharedWith, "")
	if !validFreeText(req.Name, 120) || !validStrictID(req.Version) || !validStrictID(viewID) || err != nil {
		return SavedViewRecord{}, ErrInvalidInput
	}
	// Reject "deny" or secret-bearing elements on save so unsanitized payloads cannot smuggle data (P1-6).
	for _, f := range req.Fields {
		if f.AccessDecision != "allow" || !validFreeText(f.Name, 128) {
			return SavedViewRecord{}, ErrInvalidInput
		}
	}
	for _, flt := range req.Filters {
		if flt.AccessDecision != "allow" || !validFreeText(flt.Field, 128) {
			return SavedViewRecord{}, ErrInvalidInput
		}
		for _, v := range flt.Values {
			if !validFreeText(v, 256) {
				return SavedViewRecord{}, ErrInvalidInput
			}
		}
	}
	for _, srt := range req.Sort {
		if srt.AccessDecision != "allow" || !validFreeText(srt.Field, 128) {
			return SavedViewRecord{}, ErrInvalidInput
		}
	}
	// Validate via canonical ApplySavedView contract before persisting.
	check := ApplySavedView(caller.TenantRef, &SavedView{
		ID: viewID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		Version: req.Version, AccessDecision: "allow",
		Fields: req.Fields, Filters: req.Filters, Sort: req.Sort,
	})
	if !check.Allowed || check.Sanitized == nil {
		return SavedViewRecord{}, fmt.Errorf("%w: %s", ErrInvalidInput, check.ErrorCode)
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermSavedViewManage, "CAP-INV-101", "saved-view.save", viewID); err != nil {
		return SavedViewRecord{}, err
	}
	now := s.now()
	k := scopedKey{caller.TenantRef, viewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SavedViewRecord{}, err
	}
	defer unlock()
	prev, exists := s.store.savedViews[k]
	vk := savedViewVerKey{tenant: caller.TenantRef, viewID: viewID, version: req.Version}
	if exists {
		if prev.EnvironmentRef != caller.EnvironmentRef || prev.OwnerRef != caller.ActorRef {
			return SavedViewRecord{}, ErrUnauthorized
		}
		if prev.Revoked {
			return SavedViewRecord{}, fmt.Errorf("%w: revoked saved view cannot be resurrected", ErrForbiddenInvariant)
		}
		if req.ExpectedRevision != 0 && prev.Revision != req.ExpectedRevision {
			return SavedViewRecord{}, ErrConflict
		}
		// R-12: Saved View versions are immutable — mutating or reusing an existing version label is forbidden.
		if prev.Version == req.Version {
			return SavedViewRecord{}, ErrConflict
		}
		if _, verUsed := s.store.savedViewVersions[vk]; verUsed {
			return SavedViewRecord{}, ErrConflict
		}
	}
	rec := SavedViewRecord{
		ViewID:         viewID,
		TenantRef:      caller.TenantRef,
		EnvironmentRef: caller.EnvironmentRef,
		Name:           strings.TrimSpace(req.Name),
		OwnerRef:       caller.ActorRef,
		SharedWith:     sharedWith,
		Version:        req.Version,
		Fields:         append([]SavedViewField(nil), check.Sanitized.Fields...),
		Filters:        cloneSavedViewFilters(check.Sanitized.Filters),
		Sort:           append([]SavedViewSort(nil), check.Sanitized.Sort...),
		Revision:       prev.Revision + 1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	rec.ContentDigest = ComputeSavedViewDigest(rec)
	if exists {
		rec.CreatedAt = prev.CreatedAt
		rec.AuditTrail = append([]AuditEntry(nil), prev.AuditTrail...)
	}
	rec.AuditTrail = append(rec.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "saved-view.save", Capability: "CAP-INV-101", TargetKind: "saved-view", TargetID: viewID,
		CorrelationID: caller.CorrelationID,
	})
	s.store.savedViews[k] = cloneSavedViewRecord(rec)
	s.store.savedViewVersions[vk] = cloneSavedViewRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		if exists {
			s.store.savedViews[k] = prev
		} else {
			delete(s.store.savedViews, k)
		}
		delete(s.store.savedViewVersions, vk)
		return SavedViewRecord{}, err
	}
	return cloneSavedViewRecord(rec), nil
}

func (s *SavedViewService) RevokeView(ctx context.Context, caller CallerContext, viewID, rationale string) (SavedViewRecord, error) {
	if !validScopeRef(viewID) || !validFreeText(rationale, 500) {
		return SavedViewRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermSavedViewManage, "CAP-INV-101", "saved-view.revoke", viewID); err != nil {
		return SavedViewRecord{}, err
	}
	k := scopedKey{caller.TenantRef, viewID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SavedViewRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.savedViews[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return SavedViewRecord{}, ErrNotFound
	}
	if orig.OwnerRef != caller.ActorRef {
		return SavedViewRecord{}, ErrUnauthorized
	}
	updated := cloneSavedViewRecord(orig)
	now := s.now()
	updated.Revoked = true
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "saved-view.revoke", Capability: "CAP-INV-101", TargetKind: "saved-view", TargetID: viewID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.savedViews[k] = cloneSavedViewRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.savedViews[k] = orig
		return SavedViewRecord{}, err
	}
	return cloneSavedViewRecord(updated), nil
}

// CanonicalCaseQueueResolver implements CaseQueueOwnerResolver against real durable InvestigateCaseStore
// and read-only IncidentReadPort using live caller authorization.
type CanonicalCaseQueueResolver struct {
	Store     *InvestigateCaseStore
	Incidents IncidentReadPort
	ObjAuth   ObjectAuthorizerPort
	Caller    CallerContext
}

func savedViewElementPermission(fieldName string) string {
	lower := strings.ToLower(strings.TrimSpace(fieldName))
	switch {
	case strings.HasPrefix(lower, "incident"):
		return PermIncidentRead
	case strings.HasPrefix(lower, "finding"):
		return PermFindingRead
	default:
		return PermCaseRead
	}
}

func (r *CanonicalCaseQueueResolver) ResolveSavedView(ctx context.Context, tenantRef, viewID, version string) (ResolvedSavedView, error) {
	if err := validateCaller(ctx, r.Caller, ""); err != nil || r.Store == nil {
		return ResolvedSavedView{}, ErrUnauthorized
	}
	if tenantRef != r.Caller.TenantRef || !hasPermission(r.Caller.Permissions, PermSavedViewRead) {
		return ResolvedSavedView{Exists: true, Allowed: false}, nil
	}
	unlock, err := r.Store.lockAndReload(ctx)
	if err != nil {
		return ResolvedSavedView{}, err
	}
	latest, ok := r.Store.savedViews[scopedKey{tenantRef, viewID}]
	verRec, verOK := r.Store.savedViewVersions[savedViewVerKey{tenant: tenantRef, viewID: viewID, version: version}]
	unlock()
	if !ok || latest.EnvironmentRef != r.Caller.EnvironmentRef {
		return ResolvedSavedView{Exists: false, Allowed: false}, nil
	}
	// Live revocation and ACL always govern both latest and immutable historical versions (R-12 / P2-3).
	if latest.Revoked || !isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "saved-view", viewID) {
		return ResolvedSavedView{Exists: true, Allowed: false}, nil
	}
	v := latest
	if latest.Version != version {
		if !verOK {
			return ResolvedSavedView{Exists: true, Allowed: false}, nil
		}
		v = verRec
	}
	visible := latest.OwnerRef == r.Caller.ActorRef
	if !visible {
		for _, u := range latest.SharedWith {
			if u == r.Caller.ActorRef {
				visible = true
				break
			}
		}
	}
	if !visible {
		return ResolvedSavedView{Exists: true, Allowed: false}, nil
	}
	// R-12: Re-evaluate every Saved View Field, Filter, and Sort element live against caller permissions.
	evalFields := make([]SavedViewField, len(v.Fields))
	for i, f := range v.Fields {
		dec := "allow"
		if !hasPermission(r.Caller.Permissions, savedViewElementPermission(f.Name)) {
			dec = "deny"
		}
		evalFields[i] = SavedViewField{Name: f.Name, AccessDecision: dec}
	}
	evalFilters := make([]SavedViewFilter, len(v.Filters))
	for i, flt := range v.Filters {
		dec := "allow"
		if !hasPermission(r.Caller.Permissions, savedViewElementPermission(flt.Field)) {
			dec = "deny"
		}
		evalFilters[i] = SavedViewFilter{Field: flt.Field, Values: append([]string(nil), flt.Values...), AccessDecision: dec}
	}
	evalSort := make([]SavedViewSort, len(v.Sort))
	for i, srt := range v.Sort {
		dec := "allow"
		if !hasPermission(r.Caller.Permissions, savedViewElementPermission(srt.Field)) {
			dec = "deny"
		}
		evalSort[i] = SavedViewSort{Field: srt.Field, Direction: srt.Direction, AccessDecision: dec}
	}
	return ResolvedSavedView{
		Exists:         true,
		Allowed:        true,
		TenantRef:      v.TenantRef,
		EnvironmentRef: v.EnvironmentRef,
		Version:        v.Version,
		Fields:         evalFields,
		Filters:        evalFilters,
		Sort:           evalSort,
	}, nil
}

func (r *CanonicalCaseQueueResolver) ResolveCase(ctx context.Context, tenantRef, caseID string) (ResolvedCase, error) {
	if err := validateCaller(ctx, r.Caller, ""); err != nil || r.Store == nil {
		return ResolvedCase{}, ErrUnauthorized
	}
	if tenantRef != r.Caller.TenantRef || !hasPermission(r.Caller.Permissions, PermCaseRead) {
		return ResolvedCase{Exists: true, Allowed: false}, nil
	}
	c, ok := r.Store.GetCase(tenantRef, caseID)
	if !ok || c.EnvironmentRef != r.Caller.EnvironmentRef {
		return ResolvedCase{Exists: false, Allowed: false}, nil
	}
	if !isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "case", caseID) {
		return ResolvedCase{Exists: true, Allowed: false}, nil
	}
	linkedInc := make([]string, 0, len(c.LinkedIncidentIDs))
	for _, iid := range c.LinkedIncidentIDs {
		if isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "incident", iid) {
			linkedInc = append(linkedInc, iid)
		}
	}
	return ResolvedCase{
		Exists:            true,
		Allowed:           true,
		TenantRef:         c.TenantRef,
		EnvironmentRef:    c.EnvironmentRef,
		HumanID:           c.HumanID,
		Title:             c.Title,
		Status:            string(c.State),
		Owner:             c.OwnerRef,
		NextAction:        c.NextAction,
		UpdatedAt:         c.UpdatedAt.UTC().Format(time.RFC3339),
		Freshness:         c.Freshness,
		ActivityState:     c.ActivityState,
		LinkedIncidentIDs: linkedInc,
	}, nil
}

func (r *CanonicalCaseQueueResolver) ResolveIncident(ctx context.Context, tenantRef, incidentID string) (ResolvedIncident, error) {
	if err := validateCaller(ctx, r.Caller, ""); err != nil {
		return ResolvedIncident{}, ErrUnauthorized
	}
	if tenantRef != r.Caller.TenantRef || !hasPermission(r.Caller.Permissions, PermIncidentRead) || isNilInterface(r.Incidents) {
		return ResolvedIncident{Exists: false, Allowed: false}, nil
	}
	if !isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "incident", incidentID) {
		return ResolvedIncident{Exists: true, Allowed: false}, nil
	}
	return r.Incidents.ResolveIncidentReadOnly(ctx, tenantRef, r.Caller.EnvironmentRef, incidentID)
}

func (r *CanonicalCaseQueueResolver) ResolveFinding(ctx context.Context, tenantRef, caseID, findingID string) (ResolvedFinding, error) {
	if err := validateCaller(ctx, r.Caller, ""); err != nil || r.Store == nil {
		return ResolvedFinding{}, ErrUnauthorized
	}
	if tenantRef != r.Caller.TenantRef || !hasPermission(r.Caller.Permissions, PermFindingRead) {
		return ResolvedFinding{Exists: true, Allowed: false}, nil
	}
	f, ok := r.Store.GetFinding(tenantRef, findingID)
	if !ok || f.EnvironmentRef != r.Caller.EnvironmentRef || f.CaseID != caseID {
		return ResolvedFinding{Exists: false, Allowed: false}, nil
	}
	if !isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "case", caseID) ||
		!isObjectAuthorized(ctx, r.ObjAuth, r.Caller, "finding", findingID) {
		return ResolvedFinding{Exists: true, Allowed: false}, nil
	}
	return ResolvedFinding{
		Exists:         true,
		Allowed:        true,
		TenantRef:      f.TenantRef,
		EnvironmentRef: f.EnvironmentRef,
		CaseID:         f.CaseID,
		State:          "available",
		Status:         string(f.State),
		UpdatedAt:      f.UpdatedAt.UTC().Format(time.RFC3339),
	}, nil
}

// -------------------------------------------------------------------------
// CAP-INV-103: HypothesisService
// -------------------------------------------------------------------------

type HypothesisService struct {
	store          *InvestigateCaseStore
	policy         Class2PolicyPort
	sourceResolver EvidenceSourceResolverPort
	objAuth        ObjectAuthorizerPort
	now            func() time.Time
}

func NewHypothesisService(store *InvestigateCaseStore, policy Class2PolicyPort) (*HypothesisService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &HypothesisService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *HypothesisService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *HypothesisService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

// WithSourceResolver attaches the authoritative non-artifact source resolver for indirect Evidence checks (F01).
func (s *HypothesisService) WithSourceResolver(resolver EvidenceSourceResolverPort) *HypothesisService {
	if s != nil {
		s.sourceResolver = resolver
	}
	return s
}

type ProposeHypothesisRequest struct {
	CaseID               string
	Statement            string
	ConfirmationCriteria string
	RefutationCriteria   string
	AIProposed           bool
	AgentRef             string
	AgentVersion         string
	ToolCallRefs         []string
}

func (s *HypothesisService) ProposeHypothesis(ctx context.Context, caller CallerContext, req ProposeHypothesisRequest) (HypothesisRecord, error) {
	if !validStrictID(req.CaseID) || !validFreeText(req.Statement, 1000) ||
		!validFreeText(req.ConfirmationCriteria, 1000) || !validFreeText(req.RefutationCriteria, 1000) ||
		(req.AIProposed && (!validStrictID(req.AgentRef) || !validStrictID(req.AgentVersion))) {
		return HypothesisRecord{}, ErrInvalidInput
	}
	for _, tc := range req.ToolCallRefs {
		if !validStrictID(tc) || containsRawSecret(tc) {
			return HypothesisRecord{}, ErrInvalidInput
		}
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermHypothesisManage, "CAP-INV-103", "hypothesis.propose", req.CaseID); err != nil {
		return HypothesisRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("hyp")
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return HypothesisRecord{}, err
	}
	defer unlock()
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) {
		return HypothesisRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID); err != nil {
		return HypothesisRecord{}, err
	}
	agentRef, agentVer := "", ""
	var tcRefs []string
	if req.AIProposed {
		agentRef = req.AgentRef
		agentVer = req.AgentVersion
		tcRefs = append([]string(nil), req.ToolCallRefs...)
	}
	rec := HypothesisRecord{
		HypothesisID:         id,
		CaseID:               req.CaseID,
		TenantRef:            caller.TenantRef,
		EnvironmentRef:       caller.EnvironmentRef,
		Statement:            strings.TrimSpace(req.Statement),
		ConfirmationCriteria: strings.TrimSpace(req.ConfirmationCriteria),
		RefutationCriteria:   strings.TrimSpace(req.RefutationCriteria),
		State:                HypothesisProposed,
		Version:              1,
		AuthorRef:            caller.ActorRef,
		AIProposed:           req.AIProposed,
		AgentRef:             agentRef,
		AgentVersion:         agentVer,
		ToolCallRefs:         tcRefs,
		AutoConfirmedFinding: false,
		CreatedDecision:      false,
		Revision:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "hypothesis.propose", Capability: "CAP-INV-103", TargetKind: "hypothesis", TargetID: id,
			CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.hypotheses[k] = cloneHypothesisRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.hypotheses, k)
		return HypothesisRecord{}, err
	}
	return cloneHypothesisRecord(rec), nil
}

// LinkEvidence attaches a support/contradiction/insufficient Evidence link without auto-changing Hypothesis state.
func (s *HypothesisService) LinkEvidence(ctx context.Context, caller CallerContext, hypID, evidenceID, relation, rationale string) (HypothesisRecord, error) {
	if !validStrictID(hypID) || !validStrictID(evidenceID) || !validFreeText(rationale, 500) ||
		(relation != "support" && relation != "contradiction" && relation != "insufficient") {
		return HypothesisRecord{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		return HypothesisRecord{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermHypothesisManage, "CAP-INV-103", "hypothesis.link-evidence", hypID); err != nil {
		return HypothesisRecord{}, err
	}
	k := scopedKey{caller.TenantRef, hypID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return HypothesisRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.hypotheses[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", hypID) {
		return HypothesisRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return HypothesisRecord{}, err
	}
	if orig.State == HypothesisSuperseded {
		return HypothesisRecord{}, ErrForbiddenInvariant
	}
	ev, ok := s.store.evidence[scopedKey{caller.TenantRef, evidenceID}]
	if !ok || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != orig.CaseID ||
		!s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, ev) {
		return HypothesisRecord{}, ErrNotFound
	}
	if relation == "support" && (ev.State == EvidenceWithdrawn || ev.State == EvidenceUnavailable || ev.State == EvidenceSuperseded) {
		return HypothesisRecord{}, fmt.Errorf("%w: withdrawn/unavailable/superseded evidence cannot support hypothesis", ErrForbiddenInvariant)
	}
	now := s.now()
	updated := cloneHypothesisRecord(orig)
	updated.EvidenceLinks = append(updated.EvidenceLinks, HypothesisEvidenceLink{
		EvidenceID: evidenceID, Relation: relation, Rationale: strings.TrimSpace(rationale),
		LinkedBy: caller.ActorRef, LinkedAt: now,
	})
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "hypothesis.link-evidence:" + relation, Capability: "CAP-INV-103",
		TargetKind: "hypothesis", TargetID: hypID, Rationale: strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	s.store.hypotheses[k] = cloneHypothesisRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.hypotheses[k] = orig
		return HypothesisRecord{}, err
	}
	return cloneHypothesisRecord(updated), nil
}

func (s *HypothesisService) TransitionState(ctx context.Context, caller CallerContext, hypID string, target HypothesisState, rationale string) (HypothesisRecord, error) {
	if !validStrictID(hypID) || !target.IsValid() || target == HypothesisSuperseded || !validFreeText(rationale, 500) {
		return HypothesisRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermHypothesisManage, "CAP-INV-103", "hypothesis.transition", hypID); err != nil {
		return HypothesisRecord{}, err
	}
	// Pre-verify non-artifact supporting evidence sources outside store lock when transitioning to supported (F01).
	nonArtifactAllowed := make(map[string]bool)
	nonArtifactRevs := make(map[string]uint64)
	if target == HypothesisSupported && !isNilInterface(s.sourceResolver) {
		if hSnap, exists := s.store.GetHypothesis(caller.TenantRef, hypID); exists && hSnap.EnvironmentRef == caller.EnvironmentRef {
			for _, lnk := range hSnap.EvidenceLinks {
				if lnk.Relation != "support" {
					continue
				}
				if _, seen := nonArtifactRevs[lnk.EvidenceID]; seen {
					continue
				}
				evSnap, eOK := s.store.GetEvidence(caller.TenantRef, lnk.EvidenceID)
				if !eOK || evSnap.EnvironmentRef != caller.EnvironmentRef || evSnap.CaseID != hSnap.CaseID || evSnap.SourceKind == "artifact" {
					continue
				}
				nonArtifactRevs[lnk.EvidenceID] = evSnap.Revision
				if avail, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, hSnap.CaseID, evSnap.SourceKind, evSnap.SourceID, evSnap.Origin); vErr == nil && avail {
					nonArtifactAllowed[lnk.EvidenceID] = true
				}
			}
		}
	}
	k := scopedKey{caller.TenantRef, hypID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return HypothesisRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.hypotheses[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", hypID) {
		return HypothesisRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return HypothesisRecord{}, err
	}
	if orig.State == HypothesisSuperseded || (orig.State == HypothesisRejected && target == HypothesisSupported) {
		return HypothesisRecord{}, ErrForbiddenInvariant
	}
	if target == HypothesisSupported {
		hasLiveQualifiedSupport := false
		for _, lnk := range orig.EvidenceLinks {
			if lnk.Relation != "support" {
				continue
			}
			ev, exists := s.store.evidence[scopedKey{caller.TenantRef, lnk.EvidenceID}]
			if !exists || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != orig.CaseID {
				continue
			}
			if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, ev) {
				continue
			}
			if ev.SourceKind != "artifact" && !isNilInterface(s.sourceResolver) {
				if rev, seen := nonArtifactRevs[ev.EvidenceID]; !seen || rev != ev.Revision || !nonArtifactAllowed[ev.EvidenceID] {
					continue
				}
			}
			if ev.State == EvidenceQualified && (ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
				hasLiveQualifiedSupport = true
				break
			}
		}
		if strings.TrimSpace(orig.ConfirmationCriteria) == "" || !hasLiveQualifiedSupport {
			return HypothesisRecord{}, fmt.Errorf("%w: supported hypothesis requires confirmation criteria and live qualified supporting evidence", ErrForbiddenInvariant)
		}
	}
	now := s.now()
	updated := cloneHypothesisRecord(orig)
	updated.State = target
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "hypothesis.transition:" + string(target), Capability: "CAP-INV-103",
		TargetKind: "hypothesis", TargetID: hypID, Rationale: strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	s.store.hypotheses[k] = cloneHypothesisRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.hypotheses[k] = orig
		return HypothesisRecord{}, err
	}
	return cloneHypothesisRecord(updated), nil
}

// SupersedeHypothesis atomically creates a successor Hypothesis and marks the predecessor superseded.
func (s *HypothesisService) SupersedeHypothesis(ctx context.Context, caller CallerContext, olderID, newStatement, newConfirm, newRefute, rationale string) (HypothesisRecord, error) {
	if !validStrictID(olderID) || !validFreeText(newStatement, 1000) ||
		!validFreeText(newConfirm, 1000) || !validFreeText(newRefute, 1000) || !validFreeText(rationale, 500) {
		return HypothesisRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermHypothesisManage, "CAP-INV-103", "hypothesis.supersede", olderID); err != nil {
		return HypothesisRecord{}, err
	}
	oldKey := scopedKey{caller.TenantRef, olderID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return HypothesisRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.hypotheses[oldKey]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", olderID) {
		return HypothesisRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return HypothesisRecord{}, err
	}
	if orig.State == HypothesisSuperseded || orig.SupersededByID != "" {
		return HypothesisRecord{}, ErrConflict
	}
	now := s.now()
	newID := newOpaqueID("hyp")
	newer := HypothesisRecord{
		HypothesisID:         newID,
		CaseID:               orig.CaseID,
		TenantRef:            caller.TenantRef,
		EnvironmentRef:       caller.EnvironmentRef,
		Statement:            strings.TrimSpace(newStatement),
		ConfirmationCriteria: strings.TrimSpace(newConfirm),
		RefutationCriteria:   strings.TrimSpace(newRefute),
		State:                HypothesisProposed,
		Version:              orig.Version + 1,
		SupersedesID:         olderID,
		AuthorRef:            caller.ActorRef,
		Revision:             1,
		CreatedAt:            now,
		UpdatedAt:            now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "hypothesis.supersede-create", Capability: "CAP-INV-103",
			TargetKind: "hypothesis", TargetID: newID, Rationale: strings.TrimSpace(rationale),
			CorrelationID: caller.CorrelationID,
		}},
	}
	updatedOld := cloneHypothesisRecord(orig)
	updatedOld.State = HypothesisSuperseded
	updatedOld.SupersededByID = newID
	updatedOld.Revision++
	updatedOld.UpdatedAt = now
	updatedOld.AuditTrail = append(updatedOld.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "hypothesis.superseded", Capability: "CAP-INV-103",
		TargetKind: "hypothesis", TargetID: olderID, Rationale: strings.TrimSpace(rationale),
		CorrelationID: caller.CorrelationID,
	})
	newKey := scopedKey{caller.TenantRef, newID}
	s.store.hypotheses[oldKey] = cloneHypothesisRecord(updatedOld)
	s.store.hypotheses[newKey] = cloneHypothesisRecord(newer)
	if err := s.store.persistLocked(); err != nil {
		s.store.hypotheses[oldKey] = orig
		delete(s.store.hypotheses, newKey)
		return HypothesisRecord{}, err
	}
	return cloneHypothesisRecord(newer), nil
}

// -------------------------------------------------------------------------
// CAP-INV-104: ObjectLinkService (Entities, Sourced Links, Zero Silent Merges)
// -------------------------------------------------------------------------

type ObjectLinkService struct {
	store   *InvestigateCaseStore
	policy  Class2PolicyPort
	objAuth ObjectAuthorizerPort
	now     func() time.Time
}

func NewObjectLinkService(store *InvestigateCaseStore, policy Class2PolicyPort) (*ObjectLinkService, error) {
	if store == nil {
		return nil, ErrStoreInvalid
	}
	return &ObjectLinkService{store: store, policy: policy, now: func() time.Time { return time.Now().UTC() }}, nil
}

// WithObjectAuthorizer attaches the live object-level revocation/authorization port (F01/F02).
func (s *ObjectLinkService) WithObjectAuthorizer(auth ObjectAuthorizerPort) *ObjectLinkService {
	if s != nil {
		s.objAuth = auth
	}
	return s
}

func (s *ObjectLinkService) RegisterEntity(ctx context.Context, caller CallerContext, caseID, entityType, value string, state EntityState) (EntityRefRecord, error) {
	if state == "" {
		state = EntityCandidate
	}
	if !validStrictID(caseID) || !validStrictID(entityType) || !validFreeText(value, 256) ||
		(state != EntityResolved && state != EntityCandidate && state != EntityStale) {
		return EntityRefRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermInvestigateEntityManage, "CAP-INV-104", "entity.register", caseID); err != nil {
		return EntityRefRecord{}, err
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityRefRecord{}, err
	}
	defer unlock()
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", caseID) {
		return EntityRefRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, caseID); err != nil {
		return EntityRefRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("ent")
	rec := EntityRefRecord{
		EntityID: id, CaseID: caseID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		EntityType: entityType, Value: strings.TrimSpace(value), State: state,
		Revision: 1, CreatedAt: now, UpdatedAt: now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "entity.register", Capability: "CAP-INV-104", TargetKind: "entity", TargetID: id,
			CorrelationID: caller.CorrelationID,
		}},
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.entities[k] = cloneEntityRecord(rec)
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.entities, k)
		return EntityRefRecord{}, err
	}
	return cloneEntityRecord(rec), nil
}

type LinkObjectsRequest struct {
	CaseID       string
	FromKind     string
	FromID       string
	ToKind       string
	ToID         string
	RelationType string
	SourceRef    string
	ObservedAt   time.Time
}

func validCanonicalObjectKind(k string) bool {
	switch k {
	case "case", "entity", "artifact", "evidence", "hypothesis", "finding", "telemetry-event", "hunt", "incident":
		return true
	default:
		return false
	}
}

func (s *ObjectLinkService) verifyOwnedObjectLocked(tenantRef, envRef, caseID, kind, id string) error {
	switch kind {
	case "case":
		if id != caseID {
			return ErrNotFound
		}
		return nil
	case "entity":
		e, ok := s.store.entities[scopedKey{tenantRef, id}]
		if !ok || e.EnvironmentRef != envRef || e.CaseID != caseID {
			return ErrNotFound
		}
	case "artifact":
		a, ok := s.store.artifacts[scopedKey{tenantRef, id}]
		if !ok || a.EnvironmentRef != envRef || a.CaseID != caseID {
			return ErrNotFound
		}
	case "evidence":
		ev, ok := s.store.evidence[scopedKey{tenantRef, id}]
		if !ok || ev.EnvironmentRef != envRef || ev.CaseID != caseID {
			return ErrNotFound
		}
	case "hypothesis":
		h, ok := s.store.hypotheses[scopedKey{tenantRef, id}]
		if !ok || h.EnvironmentRef != envRef || h.CaseID != caseID {
			return ErrNotFound
		}
	case "finding":
		f, ok := s.store.findings[scopedKey{tenantRef, id}]
		if !ok || f.EnvironmentRef != envRef || f.CaseID != caseID {
			return ErrNotFound
		}
	case "incident":
		c, ok := s.store.cases[scopedKey{tenantRef, caseID}]
		if !ok || c.EnvironmentRef != envRef || !containsValidScope(c.LinkedIncidentIDs, id) {
			return ErrNotFound
		}
	case "telemetry-event":
		c, ok := s.store.cases[scopedKey{tenantRef, caseID}]
		if !ok || c.EnvironmentRef != envRef {
			return ErrNotFound
		}
		found := false
		for _, lnk := range c.EventLinks {
			if lnk.EventRef == id || (lnk.SourceRef+"@"+lnk.EventRef) == id {
				found = true
				break
			}
		}
		if !found {
			return ErrNotFound
		}
	case "hunt":
		c, ok := s.store.cases[scopedKey{tenantRef, caseID}]
		if !ok || c.EnvironmentRef != envRef {
			return ErrNotFound
		}
		found := false
		for _, hl := range c.HuntLinks {
			if hl.HuntID == id {
				found = true
				break
			}
		}
		if !found {
			return ErrNotFound
		}
	}
	return nil
}

func (s *ObjectLinkService) LinkObjects(ctx context.Context, caller CallerContext, req LinkObjectsRequest) (ObjectLinkRecord, error) {
	if !validStrictID(req.CaseID) || !validCanonicalObjectKind(req.FromKind) || !validStrictID(req.FromID) ||
		!validCanonicalObjectKind(req.ToKind) || !validStrictID(req.ToID) || !validStrictID(req.RelationType) ||
		!validStrictID(req.SourceRef) || req.ObservedAt.IsZero() || (req.FromKind == req.ToKind && req.FromID == req.ToID) {
		return ObjectLinkRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermInvestigateEntityManage, "CAP-INV-104", "object.link", req.CaseID); err != nil {
		return ObjectLinkRecord{}, err
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ObjectLinkRecord{}, err
	}
	defer unlock()
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) ||
		!s.store.isCaseObjectEndpointAuthorizedLocked(ctx, s.objAuth, caller, req.CaseID, req.FromKind, req.FromID) ||
		!s.store.isCaseObjectEndpointAuthorizedLocked(ctx, s.objAuth, caller, req.CaseID, req.ToKind, req.ToID) ||
		(req.SourceRef != "" && !isObjectAuthorized(ctx, s.objAuth, caller, "object-link-source", req.SourceRef)) {
		return ObjectLinkRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID); err != nil {
		return ObjectLinkRecord{}, err
	}
	if err := s.verifyOwnedObjectLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID, req.FromKind, req.FromID); err != nil {
		return ObjectLinkRecord{}, err
	}
	if err := s.verifyOwnedObjectLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID, req.ToKind, req.ToID); err != nil {
		return ObjectLinkRecord{}, err
	}
	now := s.now()
	id := newOpaqueID("olnk")
	rec := ObjectLinkRecord{
		LinkID: id, CaseID: req.CaseID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		FromKind: req.FromKind, FromID: req.FromID, ToKind: req.ToKind, ToID: req.ToID,
		RelationType: req.RelationType, SourceRef: req.SourceRef, ObservedAt: req.ObservedAt.UTC(),
		CreatedBy: caller.ActorRef, CreatedAt: now,
	}
	k := scopedKey{caller.TenantRef, id}
	s.store.objectLinks[k] = rec
	if err := s.store.persistLocked(); err != nil {
		delete(s.store.objectLinks, k)
		return ObjectLinkRecord{}, err
	}
	return rec, nil
}

func (s *ObjectLinkService) FlagConflict(ctx context.Context, caller CallerContext, entityID, note string) (EntityRefRecord, error) {
	if !validStrictID(entityID) || !validFreeText(note, 500) {
		return EntityRefRecord{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermInvestigateEntityManage, "CAP-INV-104", "entity.flag-conflict", entityID); err != nil {
		return EntityRefRecord{}, err
	}
	k := scopedKey{caller.TenantRef, entityID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityRefRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.entities[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", entityID) {
		return EntityRefRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return EntityRefRecord{}, err
	}
	if orig.State == EntityMerged || orig.State == EntitySuperseded {
		return EntityRefRecord{}, ErrForbiddenInvariant
	}
	now := s.now()
	updated := cloneEntityRecord(orig)
	updated.State = EntityConflicted
	updated.ConflictNote = strings.TrimSpace(note)
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.flag-conflict", Capability: "CAP-INV-104", TargetKind: "entity", TargetID: entityID,
		Rationale: strings.TrimSpace(note), CorrelationID: caller.CorrelationID,
	})
	s.store.entities[k] = cloneEntityRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.entities[k] = orig
		return EntityRefRecord{}, err
	}
	return cloneEntityRecord(updated), nil
}

// ProposeMerge records an explicit merge proposal while keeping both Entities distinct (ZERO silent merges).
func (s *ObjectLinkService) ProposeMerge(ctx context.Context, caller CallerContext, sourceID, targetID, rationale string) (EntityMergeProposal, error) {
	if !validStrictID(sourceID) || !validStrictID(targetID) || sourceID == targetID || !validFreeText(rationale, 500) {
		return EntityMergeProposal{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermInvestigateEntityManage, "CAP-INV-104", "entity.propose-merge", sourceID); err != nil {
		return EntityMergeProposal{}, err
	}
	sk := scopedKey{caller.TenantRef, sourceID}
	tk := scopedKey{caller.TenantRef, targetID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityMergeProposal{}, err
	}
	defer unlock()
	src, ok1 := s.store.entities[sk]
	tgt, ok2 := s.store.entities[tk]
	if !ok1 || !ok2 || src.EnvironmentRef != caller.EnvironmentRef || tgt.EnvironmentRef != caller.EnvironmentRef || src.CaseID != tgt.CaseID ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", src.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", sourceID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", targetID) {
		return EntityMergeProposal{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, src.CaseID); err != nil {
		return EntityMergeProposal{}, err
	}
	if src.State == EntityMerged || src.State == EntitySuperseded || src.State == EntityMergeProposed ||
		tgt.State == EntityMerged || tgt.State == EntitySuperseded {
		return EntityMergeProposal{}, ErrConflict
	}
	now := s.now()
	pid := newOpaqueID("mrg")
	prop := EntityMergeProposal{
		ProposalID: pid, CaseID: src.CaseID, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef,
		SourceEntityID: sourceID, TargetEntityID: targetID, Rationale: strings.TrimSpace(rationale),
		Status: "proposed", ProposedBy: caller.ActorRef, SilentMergeDenied: true,
		CreatedAt: now, UpdatedAt: now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "entity.propose-merge", Capability: "CAP-INV-104", TargetKind: "merge-proposal", TargetID: pid,
			Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	updatedSrc := cloneEntityRecord(src)
	updatedSrc.State = EntityMergeProposed
	updatedSrc.Revision++
	updatedSrc.UpdatedAt = now
	updatedSrc.AuditTrail = append(updatedSrc.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.merge-proposed:" + pid, Capability: "CAP-INV-104", TargetKind: "entity", TargetID: sourceID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	pk := scopedKey{caller.TenantRef, pid}
	s.store.entities[sk] = cloneEntityRecord(updatedSrc)
	s.store.mergeProps[pk] = cloneMergeProposal(prop)
	if err := s.store.persistLocked(); err != nil {
		s.store.entities[sk] = src
		delete(s.store.mergeProps, pk)
		return EntityMergeProposal{}, err
	}
	return cloneMergeProposal(prop), nil
}

// ApproveMergeBySharedOwner completes a merge proposal ONLY when authorized by the Shared Entity owner (perm.shared-capabilities.entity.manage).
func (s *ObjectLinkService) ApproveMergeBySharedOwner(ctx context.Context, caller CallerContext, proposalID, rationale string) (EntityMergeProposal, error) {
	if !validStrictID(proposalID) || !validFreeText(rationale, 500) {
		return EntityMergeProposal{}, ErrInvalidInput
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermSharedEntityManage, "CAP-INV-104", "entity.approve-merge", proposalID); err != nil {
		return EntityMergeProposal{}, err
	}
	pk := scopedKey{caller.TenantRef, proposalID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityMergeProposal{}, err
	}
	defer unlock()
	origProp, ok := s.store.mergeProps[pk]
	if !ok || origProp.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", origProp.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", origProp.SourceEntityID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", origProp.TargetEntityID) {
		return EntityMergeProposal{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, origProp.CaseID); err != nil {
		return EntityMergeProposal{}, err
	}
	if origProp.Status != "proposed" {
		return EntityMergeProposal{}, ErrConflict
	}
	sk := scopedKey{caller.TenantRef, origProp.SourceEntityID}
	tk := scopedKey{caller.TenantRef, origProp.TargetEntityID}
	origSrc, ok1 := s.store.entities[sk]
	origTgt, ok2 := s.store.entities[tk]
	if !ok1 || !ok2 || origSrc.EnvironmentRef != caller.EnvironmentRef || origTgt.EnvironmentRef != caller.EnvironmentRef ||
		origSrc.CaseID != origProp.CaseID || origTgt.CaseID != origProp.CaseID {
		return EntityMergeProposal{}, ErrNotFound
	}
	if origSrc.State != EntityMergeProposed || origTgt.State == EntityMerged || origTgt.State == EntitySuperseded || origTgt.MergedIntoID == origSrc.EntityID {
		return EntityMergeProposal{}, ErrConflict
	}
	now := s.now()
	updatedSrc := cloneEntityRecord(origSrc)
	updatedSrc.State = EntityMerged
	updatedSrc.MergedIntoID = origProp.TargetEntityID
	updatedSrc.Revision++
	updatedSrc.UpdatedAt = now
	updatedSrc.AuditTrail = append(updatedSrc.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.merged-into:" + origProp.TargetEntityID, Capability: "CAP-INV-104", TargetKind: "entity", TargetID: origSrc.EntityID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	updatedProp := cloneMergeProposal(origProp)
	updatedProp.Status = "approved"
	updatedProp.ReviewedBy = caller.ActorRef
	updatedProp.UpdatedAt = now
	updatedProp.AuditTrail = append(updatedProp.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.approve-merge", Capability: "CAP-INV-104", TargetKind: "merge-proposal", TargetID: proposalID,
		Rationale: strings.TrimSpace(rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.entities[sk] = cloneEntityRecord(updatedSrc)
	s.store.mergeProps[pk] = cloneMergeProposal(updatedProp)
	if err := s.store.persistLocked(); err != nil {
		s.store.entities[sk] = origSrc
		s.store.mergeProps[pk] = origProp
		return EntityMergeProposal{}, err
	}
	return cloneMergeProposal(updatedProp), nil
}

func sanitizeActorList(actors []string, exclude string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(actors))
	for _, a := range actors {
		trimmed := strings.TrimSpace(a)
		if !validScopeRef(trimmed) || isWildcardScope(trimmed) {
			return nil, ErrInvalidInput
		}
		if trimmed == exclude || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out, nil
}
