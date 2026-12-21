package inspectionhost

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
)

const (
	actionFieldCopyRoute         = "/investigate/event-inspection/field-copy"
	actionCaseLinkRoute          = "/investigate/event-inspection/case-link"
	actionArtifactProposalRoute  = "/investigate/event-inspection/artifact-proposal"
	actionEvidenceCandidateRoute = "/investigate/event-inspection/evidence-candidate"
)

// CaseTargetVerifier verifies that a destination Case genuinely exists, is open, and belongs
// to (tenantRef, envRef) before Event Inspection prepares a Case link / Artifact / Evidence handoff (INV-S12).
type CaseTargetVerifier interface {
	VerifyCaseTarget(ctx context.Context, tenantRef, envRef, caseRef, actorRef string) (bool, error)
}

// InspectionActionAudit records an immutable audit event for every Event Inspection action (INV-S12).
type InspectionActionAudit struct {
	At             time.Time `json:"at"`
	Action         string    `json:"action"`
	ActorRef       string    `json:"actor_ref"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	JobID          string    `json:"job_id"`
	RunID          string    `json:"run_id"`
	SourceRef      string    `json:"source_ref"`
	EventRef       string    `json:"event_ref"`
	CaseRef        string    `json:"case_ref,omitempty"`
	Field          string    `json:"field,omitempty"`
	DraftID        string    `json:"draft_id,omitempty"`
	CorrelationID  string    `json:"correlation_id"`
	Outcome        string    `json:"outcome"`
}

// ActionAuditRecorder durably persists Event Inspection action audit records.
type ActionAuditRecorder interface {
	RecordInspectionActionAudit(ctx context.Context, ev InspectionActionAudit) error
}

// InspectionActionsConfig wires all 4 Event Inspection action endpoints (INV-S12) to
// authoritative live session, canonical Search/Telemetry owners, OPEN-013 policy,
// live Case verification, durable handoff persistence, and durable audit recording.
type InspectionActionsConfig struct {
	Sessions      SessionResolver
	Search        SearchOwner
	Events        TelemetryOwner
	Policy        *CanonicalInspectionAccessPolicy
	Class2Policy  inspection.Class2PolicyPort
	CaseVerifier  CaseTargetVerifier
	HandoffStore  inspection.InspectionHandoffStore
	AuditRecorder ActionAuditRecorder
	Now           func() time.Time
}

type actionsHandler struct {
	base *handler
	cfg  InspectionActionsConfig
}

// NewActionsHandler constructs an authenticated HTTP handler wiring CAP-INV-004 Class-0 field-copy
// and OPEN-013/OPEN-014 Class-2 Case-link, Artifact-proposal, and Evidence-candidate handoff routes (INV-S12).
func NewActionsHandler(cfg InspectionActionsConfig) (http.Handler, error) {
	if nilAuthority(cfg.Sessions) || nilAuthority(cfg.Search) || nilAuthority(cfg.Events) ||
		cfg.Policy == nil || nilAuthority(cfg.Class2Policy) || nilAuthority(cfg.CaseVerifier) ||
		nilAuthority(cfg.HandoffStore) || nilAuthority(cfg.AuditRecorder) {
		return nil, errors.New("inspection actions handler requires all authoritative session, owner, policy, case verifier, handoff, and audit dependencies")
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &actionsHandler{
		base: &handler{sessions: cfg.Sessions, search: cfg.Search, events: cfg.Events},
		cfg:  cfg,
	}, nil
}

type fieldCopyHTTPRequest struct {
	Request
	Field string `json:"field"`
}

type proposalHTTPRequest struct {
	Request
	CaseRef   string `json:"caseRef"`
	Rationale string `json:"rationale"`
}

func (h *actionsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setStrictJSONHeaders(w)
	if r.URL == nil {
		unavailable(w, http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case actionFieldCopyRoute:
		h.serveFieldCopy(w, r)
	case actionCaseLinkRoute:
		h.serveProposal(w, r, "case-link")
	case actionArtifactProposalRoute:
		h.serveProposal(w, r, "artifact-proposal")
	case actionEvidenceCandidateRoute:
		h.serveProposal(w, r, "evidence-candidate")
	default:
		unavailable(w, http.StatusNotFound)
	}
}

func validBaseInspectionRequest(q Request) bool {
	return validRef(q.TenantRef) && !isWildcardScope(q.TenantRef) &&
		validRef(q.EnvironmentRef) && !isWildcardScope(q.EnvironmentRef) &&
		validRef(q.EventRef) && validRef(q.JobID) && validRef(q.RunID) &&
		validRef(q.CorrelationID) && validRef(q.SourceHint)
}

func (h *actionsHandler) serveFieldCopy(w http.ResponseWriter, r *http.Request) {
	var q fieldCopyHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validBaseInspectionRequest(q.Request) || !validField(q.Field) {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, projected, owned, session, _, authorized := h.base.authorizedInspection(r, q.Request)
	if !authorized {
		unavailable(w, http.StatusNotFound)
		return
	}
	if _, visible := toBrowserProjection(*projected.Projection, owned); !visible {
		unavailable(w, http.StatusNotFound)
		return
	}
	res := inspection.PrepareFieldCopy(projected.Projection, inspection.FieldCopyRequest{
		Field:             q.Field,
		ActorRef:          session.Principal,
		RawAccessDecision: owned.RawDecision,
	})
	if !res.Allowed || res.Record == nil {
		unavailable(w, http.StatusNotFound)
		return
	}
	if err := h.cfg.AuditRecorder.RecordInspectionActionAudit(ctx, InspectionActionAudit{
		At:             h.cfg.Now().UTC(),
		Action:         "event-inspection.field-copy",
		ActorRef:       session.Principal,
		TenantRef:      session.Tenant,
		EnvironmentRef: session.Environment,
		JobID:          q.JobID,
		RunID:          q.RunID,
		SourceRef:      res.Record.SourceRef,
		EventRef:       res.Record.EventRef,
		Field:          res.Record.Field,
		CorrelationID:  res.Record.CorrelationID,
		Outcome:        "allowed",
	}); err != nil {
		unavailable(w, http.StatusServiceUnavailable)
		return
	}
	writeBoundedJSON(w, http.StatusOK, map[string]any{
		"kind":           "field-copy",
		"tenantRef":      res.Record.TenantRef,
		"environmentRef": res.Record.EnvironmentRef,
		"sourceRef":      res.Record.SourceRef,
		"eventRef":       res.Record.EventRef,
		"correlationId":  res.Record.CorrelationID,
		"actorRef":       res.Record.ActorRef,
		"field":          res.Record.Field,
		"value":          res.Record.Value,
		"fieldOrigin":    res.Record.FieldOrigin,
		"classification": res.Record.Classification,
		"eventMutated":   res.Record.EventMutated,
		"auditRequired":  res.AuditRequired,
	})
}

type inspectionHandoffRollback interface {
	DeleteCaseLinkDraft(ctx context.Context, tenantRef, draftID string) error
	DeleteArtifactProposalDraft(ctx context.Context, tenantRef, draftID string) error
	DeleteEvidenceCandidateDraft(ctx context.Context, tenantRef, draftID string) error
}

func (h *actionsHandler) rollbackDraft(ctx context.Context, kind, tenantRef, draftID string) {
	rb, ok := h.cfg.HandoffStore.(inspectionHandoffRollback)
	if !ok || rb == nil {
		return
	}
	rbCtx := context.Background()
	if ctx != nil && ctx.Err() == nil {
		rbCtx = ctx
	}
	switch kind {
	case "case-link":
		_ = rb.DeleteCaseLinkDraft(rbCtx, tenantRef, draftID)
	case "artifact-proposal":
		_ = rb.DeleteArtifactProposalDraft(rbCtx, tenantRef, draftID)
	case "evidence-candidate":
		_ = rb.DeleteEvidenceCandidateDraft(rbCtx, tenantRef, draftID)
	}
}

func (h *actionsHandler) serveProposal(w http.ResponseWriter, r *http.Request, kind string) {
	var q proposalHTTPRequest
	if st := decodeStrictJSONBody(w, r, &q); st != http.StatusOK {
		unavailable(w, st)
		return
	}
	if !validBaseInspectionRequest(q.Request) || !validRef(q.CaseRef) || isWildcardScope(q.CaseRef) || strings.TrimSpace(q.Rationale) == "" {
		unavailable(w, http.StatusBadRequest)
		return
	}
	ctx, projected, owned, session, resolvedSearch, authorized := h.base.authorizedInspection(r, q.Request)
	if !authorized {
		unavailable(w, http.StatusNotFound)
		return
	}
	if _, visible := toBrowserProjection(*projected.Projection, owned); !visible {
		unavailable(w, http.StatusNotFound)
		return
	}
	// Verify live canonical Case existence/openness/scope BEFORE preparing any Class-2 handoff (INV-S12)!
	caseOK, err := h.cfg.CaseVerifier.VerifyCaseTarget(ctx, session.Tenant, session.Environment, q.CaseRef, session.Principal)
	if err != nil || !caseOK {
		unavailable(w, http.StatusNotFound)
		return
	}
	var queryRef, queryVersion, corrID string
	corrID = q.CorrelationID
	if resolvedSearch != nil {
		queryRef = resolvedSearch.QueryRef
		queryVersion = resolvedSearch.QueryVersion
		if resolvedSearch.CorrelationID != "" {
			if q.CorrelationID != resolvedSearch.CorrelationID {
				unavailable(w, http.StatusNotFound)
				return
			}
			corrID = resolvedSearch.CorrelationID
		}
	}
	pCtx := inspection.ProposalContext{
		ActorRef:      session.Principal,
		CaseRef:       q.CaseRef,
		Permissions:   h.cfg.Policy.GrantedPermissions(session.Principal, session.Tenant, session.Environment),
		JobID:         q.JobID,
		RunID:         q.RunID,
		QueryRef:      queryRef,
		QueryVersion:  queryVersion,
		Rationale:     strings.TrimSpace(q.Rationale),
		CorrelationID: corrID,
		Now:           h.cfg.Now,
		HandoffStore:  h.cfg.HandoffStore,
	}

	switch kind {
	case "case-link":
		res := inspection.PrepareCaseLink(ctx, projected.Projection, pCtx, h.cfg.Class2Policy)
		if !res.Allowed || res.Draft == nil {
			unavailable(w, http.StatusNotFound)
			return
		}
		if err := h.cfg.AuditRecorder.RecordInspectionActionAudit(ctx, InspectionActionAudit{
			At: h.cfg.Now().UTC(), Action: "event-inspection.case-link", ActorRef: session.Principal,
			TenantRef: session.Tenant, EnvironmentRef: session.Environment,
			JobID: q.JobID, RunID: q.RunID, SourceRef: res.Draft.SourceRef, EventRef: res.Draft.EventRef,
			CaseRef: res.Draft.CaseRef, DraftID: res.Draft.DraftID, CorrelationID: res.Draft.CorrelationID, Outcome: "prepared",
		}); err != nil {
			h.rollbackDraft(ctx, kind, res.Draft.TenantRef, res.Draft.DraftID)
			unavailable(w, http.StatusServiceUnavailable)
			return
		}
		writeBoundedJSON(w, http.StatusOK, map[string]any{
			"kind":          "case-link-draft",
			"draft":         res.Draft,
			"auditRequired": res.AuditRequired,
		})
	case "artifact-proposal":
		res := inspection.PrepareArtifactProposal(ctx, projected.Projection, pCtx, h.cfg.Class2Policy)
		if !res.Allowed || res.Draft == nil {
			unavailable(w, http.StatusNotFound)
			return
		}
		if err := h.cfg.AuditRecorder.RecordInspectionActionAudit(ctx, InspectionActionAudit{
			At: h.cfg.Now().UTC(), Action: "event-inspection.artifact-proposal", ActorRef: session.Principal,
			TenantRef: session.Tenant, EnvironmentRef: session.Environment,
			JobID: q.JobID, RunID: q.RunID, SourceRef: res.Draft.SourceRef, EventRef: res.Draft.EventRef,
			CaseRef: res.Draft.CaseRef, DraftID: res.Draft.DraftID, CorrelationID: res.Draft.CorrelationID, Outcome: "prepared",
		}); err != nil {
			h.rollbackDraft(ctx, kind, res.Draft.TenantRef, res.Draft.DraftID)
			unavailable(w, http.StatusServiceUnavailable)
			return
		}
		writeBoundedJSON(w, http.StatusOK, map[string]any{
			"kind":          "artifact-proposal-draft",
			"draft":         res.Draft,
			"auditRequired": res.AuditRequired,
		})
	case "evidence-candidate":
		res := inspection.PrepareEvidenceCandidate(ctx, projected.Projection, pCtx, h.cfg.Class2Policy)
		if !res.Allowed || res.Draft == nil {
			unavailable(w, http.StatusNotFound)
			return
		}
		if err := h.cfg.AuditRecorder.RecordInspectionActionAudit(ctx, InspectionActionAudit{
			At: h.cfg.Now().UTC(), Action: "event-inspection.evidence-candidate", ActorRef: session.Principal,
			TenantRef: session.Tenant, EnvironmentRef: session.Environment,
			JobID: q.JobID, RunID: q.RunID, SourceRef: res.Draft.SourceRef, EventRef: res.Draft.EventRef,
			CaseRef: res.Draft.CaseRef, DraftID: res.Draft.DraftID, CorrelationID: res.Draft.CorrelationID, Outcome: "prepared",
		}); err != nil {
			h.rollbackDraft(ctx, kind, res.Draft.TenantRef, res.Draft.DraftID)
			unavailable(w, http.StatusServiceUnavailable)
			return
		}
		writeBoundedJSON(w, http.StatusOK, map[string]any{
			"kind":          "evidence-candidate-draft",
			"draft":         res.Draft,
			"auditRequired": res.AuditRequired,
		})
	}
}

// NewUnifiedInvestigateHandler composes the Event Inspection/Pivot handler, Event Search
// lifecycle handler, and Event Inspection actions handler into a single fail-closed HTTP router.
func NewUnifiedInvestigateHandler(inspectionHandler, searchHandler, actionsHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL == nil {
			setStrictJSONHeaders(w)
			unavailable(w, http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case route, pivotRoute:
			if inspectionHandler != nil {
				inspectionHandler.ServeHTTP(w, r)
				return
			}
		case searchExecuteRoute, searchStatusRoute, searchCancelRoute, searchRetryRoute, searchResultsRoute:
			if searchHandler != nil {
				searchHandler.ServeHTTP(w, r)
				return
			}
		case actionFieldCopyRoute, actionCaseLinkRoute, actionArtifactProposalRoute, actionEvidenceCandidateRoute:
			if actionsHandler != nil {
				actionsHandler.ServeHTTP(w, r)
				return
			}
		}
		setStrictJSONHeaders(w)
		unavailable(w, http.StatusNotFound)
	})
}
