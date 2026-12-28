package casequeue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// -------------------------------------------------------------------------
// CAP-INV-103: CompareHypotheses (Side-by-Side Multi-Hypothesis Projection)
// -------------------------------------------------------------------------

type HypothesisEvidenceSummary struct {
	EvidenceID         string             `json:"evidence_id"`
	Relation           string             `json:"relation"` // "support", "contradiction", "insufficient"
	EvidenceState      EvidenceState      `json:"evidence_state"`
	QualificationState QualificationState `json:"qualification_state"`
	ConfidenceRating   string             `json:"confidence_rating,omitempty"`
	ReliabilityRating  string             `json:"reliability_rating,omitempty"`
	StaleOrInactive    bool               `json:"stale_or_inactive"`
	Rationale          string             `json:"rationale"`
}

type ComparedHypothesisEntry struct {
	HypothesisID         string                      `json:"hypothesis_id"`
	Version              int                         `json:"version"`
	State                HypothesisState             `json:"state"`
	Statement            string                      `json:"statement"`
	ConfirmationCriteria string                      `json:"confirmation_criteria"`
	RefutationCriteria   string                      `json:"refutation_criteria"`
	AuthorRef            string                      `json:"author_ref"`
	AIProposed           bool                        `json:"ai_proposed,omitempty"`
	AgentRef             string                      `json:"agent_ref,omitempty"`
	AgentVersion         string                      `json:"agent_version,omitempty"`
	ToolCallRefs         []string                    `json:"tool_call_refs,omitempty"`
	Supporting           []HypothesisEvidenceSummary `json:"supporting"`
	Contradicting        []HypothesisEvidenceSummary `json:"contradicting"`
	Insufficient         []HypothesisEvidenceSummary `json:"insufficient"`
	ConfidenceScore      int                         `json:"confidence_score"`
	ConfidenceFactors    []string                    `json:"confidence_factors"`
	SupersedesID         string                      `json:"supersedes_id,omitempty"`
	SupersededByID       string                      `json:"superseded_by_id,omitempty"`
	Revision             uint64                      `json:"revision"`
}

type HypothesisTension struct {
	Kind          string   `json:"kind"`
	EvidenceID    string   `json:"evidence_id,omitempty"`
	HypothesisIDs []string `json:"hypothesis_ids"`
	Description   string   `json:"description"`
}

type HypothesisConfidenceDelta struct {
	LeftHypothesisID  string `json:"left_hypothesis_id"`
	RightHypothesisID string `json:"right_hypothesis_id"`
	Delta             int    `json:"delta"`
	Summary           string `json:"summary"`
}

type HypothesisComparison struct {
	ComparisonID       string                      `json:"comparison_id"`
	CaseID             string                      `json:"case_id"`
	TenantRef          string                      `json:"tenant_ref"`
	EnvironmentRef     string                      `json:"environment_ref"`
	Hypotheses         []ComparedHypothesisEntry   `json:"hypotheses"`
	SharedEvidenceIDs  []string                    `json:"shared_evidence_ids,omitempty"`
	ConfidenceDeltas   []HypothesisConfidenceDelta `json:"confidence_deltas"`
	UnresolvedTensions []HypothesisTension         `json:"unresolved_tensions"`
	MutatedAnyState    bool                        `json:"mutated_any_state"`
	ConfirmedFinding   bool                        `json:"confirmed_finding"`
	ComparedAt         time.Time                   `json:"compared_at"`
	Audit              AuditEntry                  `json:"audit"`
}

func evidenceRatingBonus(rating string) int {
	switch strings.ToLower(strings.TrimSpace(rating)) {
	case "high", "intact", "strong":
		return 10
	case "medium", "moderate":
		return 5
	case "low", "degraded", "weak":
		return -5
	default:
		return 0
	}
}

func isInactiveEvidenceState(st EvidenceState) bool {
	return st == EvidenceWithdrawn || st == EvidenceSuperseded || st == EvidenceUnavailable || st == EvidenceContested
}

// CompareHypotheses builds a deterministic, read-only (Class 0) side-by-side comparison of 2..20
// competing Hypotheses within the same authorized Case, surfacing supporting/contradicting/insufficient
// evidence, transparent confidence deltas, and unresolved tensions without mutating any state (CAP-INV-103).
func (s *HypothesisService) CompareHypotheses(ctx context.Context, caller CallerContext, caseID string, hypothesisIDs []string) (HypothesisComparison, error) {
	if !validStrictID(caseID) || len(hypothesisIDs) < 2 || len(hypothesisIDs) > 20 {
		return HypothesisComparison{}, ErrInvalidInput
	}
	seenIDs := make(map[string]bool, len(hypothesisIDs))
	orderedIDs := make([]string, 0, len(hypothesisIDs))
	for _, id := range hypothesisIDs {
		if !validStrictID(id) || seenIDs[id] {
			return HypothesisComparison{}, ErrInvalidInput
		}
		seenIDs[id] = true
		orderedIDs = append(orderedIDs, id)
	}
	if err := validateCaller(ctx, caller, PermHypothesisRead); err != nil {
		return HypothesisComparison{}, err
	}
	if !hasPermission(caller.Permissions, PermCaseRead) || !hasPermission(caller.Permissions, PermEvidenceRead) {
		return HypothesisComparison{}, ErrUnauthorized
	}
	// Pre-verify non-artifact linked Evidence sources outside the store lock to avoid lock re-entry (F01).
	nonArtifactAllowed := make(map[string]bool)
	nonArtifactRevs := make(map[string]uint64)
	if !isNilInterface(s.sourceResolver) {
		for _, hid := range orderedIDs {
			hSnap, exists := s.store.GetHypothesis(caller.TenantRef, hid)
			if !exists || hSnap.EnvironmentRef != caller.EnvironmentRef || hSnap.CaseID != caseID {
				continue
			}
			for _, lnk := range hSnap.EvidenceLinks {
				if _, seen := nonArtifactRevs[lnk.EvidenceID]; seen {
					continue
				}
				evSnap, eOK := s.store.GetEvidence(caller.TenantRef, lnk.EvidenceID)
				if !eOK || evSnap.EnvironmentRef != caller.EnvironmentRef || evSnap.CaseID != caseID || evSnap.SourceKind == "artifact" {
					continue
				}
				nonArtifactRevs[lnk.EvidenceID] = evSnap.Revision
				if _, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, caseID, evSnap.SourceKind, evSnap.SourceID, evSnap.Origin); vErr == nil {
					nonArtifactAllowed[lnk.EvidenceID] = true
				}
			}
		}
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return HypothesisComparison{}, err
	}
	defer unlock()
	c, ok := s.store.cases[scopedKey{caller.TenantRef, caseID}]
	if !ok || c.EnvironmentRef != caller.EnvironmentRef || !isObjectAuthorized(ctx, s.objAuth, caller, "case", caseID) {
		return HypothesisComparison{}, ErrNotFound
	}
	now := s.now()
	entries := make([]ComparedHypothesisEntry, 0, len(orderedIDs))
	evSupportHyps := make(map[string][]string)
	evContraHyps := make(map[string][]string)
	evAllHyps := make(map[string]map[string]bool)
	tensions := make([]HypothesisTension, 0)

	for _, hid := range orderedIDs {
		h, exists := s.store.hypotheses[scopedKey{caller.TenantRef, hid}]
		if !exists || h.EnvironmentRef != caller.EnvironmentRef || h.CaseID != caseID ||
			!isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", hid) {
			return HypothesisComparison{}, ErrNotFound
		}
		supersedesID := h.SupersedesID
		if supersedesID != "" && !isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", supersedesID) {
			supersedesID = ""
		}
		supersededByID := h.SupersededByID
		if supersededByID != "" && !isObjectAuthorized(ctx, s.objAuth, caller, "hypothesis", supersededByID) {
			supersededByID = ""
		}
		entry := ComparedHypothesisEntry{
			HypothesisID:         h.HypothesisID,
			Version:              h.Version,
			State:                h.State,
			Statement:            h.Statement,
			ConfirmationCriteria: h.ConfirmationCriteria,
			RefutationCriteria:   h.RefutationCriteria,
			AuthorRef:            h.AuthorRef,
			AIProposed:           h.AIProposed,
			AgentRef:             h.AgentRef,
			AgentVersion:         h.AgentVersion,
			ToolCallRefs:         append([]string(nil), h.ToolCallRefs...),
			Supporting:           make([]HypothesisEvidenceSummary, 0),
			Contradicting:        make([]HypothesisEvidenceSummary, 0),
			Insufficient:         make([]HypothesisEvidenceSummary, 0),
			ConfidenceFactors:    make([]string, 0),
			SupersedesID:         supersedesID,
			SupersededByID:       supersededByID,
			Revision:             h.Revision,
		}
		score := 0
		for _, lnk := range h.EvidenceLinks {
			ev, eOK := s.store.evidence[scopedKey{caller.TenantRef, lnk.EvidenceID}]
			if !eOK || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != caseID {
				continue
			}
			// F01: enforce live object-level revocation & backing-source authorization on every indirect Evidence reference!
			if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, caseID, ev) {
				continue
			}
			if ev.SourceKind != "artifact" && !isNilInterface(s.sourceResolver) {
				if rev, seen := nonArtifactRevs[ev.EvidenceID]; !seen || rev != ev.Revision || !nonArtifactAllowed[ev.EvidenceID] {
					continue
				}
			}
			confRating, relRating := "", ""
			if len(ev.Assessments) > 0 {
				latest := ev.Assessments[len(ev.Assessments)-1]
				confRating = latest.Confidence.Rating
				relRating = latest.Reliability.Rating
			}
			inactive := isInactiveEvidenceState(ev.State)
			sum := HypothesisEvidenceSummary{
				EvidenceID:         ev.EvidenceID,
				Relation:           lnk.Relation,
				EvidenceState:      ev.State,
				QualificationState: ev.QualificationState,
				ConfidenceRating:   confRating,
				ReliabilityRating:  relRating,
				StaleOrInactive:    inactive,
				Rationale:          lnk.Rationale,
			}
			if evAllHyps[ev.EvidenceID] == nil {
				evAllHyps[ev.EvidenceID] = make(map[string]bool)
			}
			evAllHyps[ev.EvidenceID][h.HypothesisID] = true

			switch lnk.Relation {
			case "support":
				entry.Supporting = append(entry.Supporting, sum)
				evSupportHyps[ev.EvidenceID] = append(evSupportHyps[ev.EvidenceID], h.HypothesisID)
				if !inactive && ev.State == EvidenceQualified && (ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
					delta := 20 + evidenceRatingBonus(confRating)
					score += delta
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("+%d qualified-support:%s", delta, ev.EvidenceID))
				} else if inactive {
					score -= 10
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("-10 inactive-support:%s(%s)", ev.EvidenceID, ev.State))
					kind := "inactive-backing-evidence"
					if ev.State == EvidenceContested {
						kind = "contested-backing-evidence"
					}
					tensions = append(tensions, HypothesisTension{
						Kind: kind, EvidenceID: ev.EvidenceID, HypothesisIDs: []string{h.HypothesisID},
						Description: fmt.Sprintf("supporting evidence %s is %s", ev.EvidenceID, ev.State),
					})
				} else if ev.QualificationState == QualInsufficient || ev.QualificationState == QualNeedsCollection {
					score -= 5
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("-5 %s-support:%s", ev.QualificationState, ev.EvidenceID))
					tensions = append(tensions, HypothesisTension{
						Kind: string(ev.QualificationState) + "-backing-evidence", EvidenceID: ev.EvidenceID, HypothesisIDs: []string{h.HypothesisID},
						Description: fmt.Sprintf("supporting evidence %s is marked %s", ev.EvidenceID, ev.QualificationState),
					})
				} else {
					score += 5
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("+5 unreviewed-support:%s", ev.EvidenceID))
				}
			case "contradiction":
				entry.Contradicting = append(entry.Contradicting, sum)
				evContraHyps[ev.EvidenceID] = append(evContraHyps[ev.EvidenceID], h.HypothesisID)
				if !inactive {
					delta := 25 + evidenceRatingBonus(confRating)
					if delta < 10 {
						delta = 10
					}
					score -= delta
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("-%d contradiction:%s", delta, ev.EvidenceID))
					tensions = append(tensions, HypothesisTension{
						Kind: "unresolved-contradiction", EvidenceID: ev.EvidenceID, HypothesisIDs: []string{h.HypothesisID},
						Description: fmt.Sprintf("hypothesis %s has unresolved contradicting evidence %s", h.HypothesisID, ev.EvidenceID),
					})
				} else {
					entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("0 inactive-contradiction:%s(%s)", ev.EvidenceID, ev.State))
				}
			default:
				entry.Insufficient = append(entry.Insufficient, sum)
				entry.ConfidenceFactors = append(entry.ConfidenceFactors, fmt.Sprintf("0 insufficient:%s", ev.EvidenceID))
			}
		}
		if h.AIProposed && h.State == HypothesisProposed {
			tensions = append(tensions, HypothesisTension{
				Kind: "ai-proposal-unreviewed", HypothesisIDs: []string{h.HypothesisID},
				Description: fmt.Sprintf("AI-proposed hypothesis %s awaits human analyst review", h.HypothesisID),
			})
		}
		if h.State == HypothesisSuperseded {
			desc := fmt.Sprintf("hypothesis %s has been superseded", h.HypothesisID)
			if supersededByID != "" {
				desc = fmt.Sprintf("hypothesis %s has been superseded by %s", h.HypothesisID, supersededByID)
			}
			tensions = append(tensions, HypothesisTension{
				Kind: "superseded-in-comparison", HypothesisIDs: []string{h.HypothesisID},
				Description: desc,
			})
		}
		entry.ConfidenceScore = score
		entries = append(entries, entry)
	}

	sharedIDs := make([]string, 0)
	for evID, hyps := range evAllHyps {
		if len(hyps) >= 2 {
			sharedIDs = append(sharedIDs, evID)
		}
	}
	sort.Strings(sharedIDs)
	for _, evID := range sharedIDs {
		sup := evSupportHyps[evID]
		con := evContraHyps[evID]
		if len(sup) > 0 && len(con) > 0 {
			combined := make([]string, 0, len(sup)+len(con))
			seen := make(map[string]bool)
			for _, id := range append(append([]string(nil), sup...), con...) {
				if !seen[id] {
					seen[id] = true
					combined = append(combined, id)
				}
			}
			sort.Strings(combined)
			tensions = append(tensions, HypothesisTension{
				Kind: "shared-evidence-opposite-stance", EvidenceID: evID, HypothesisIDs: combined,
				Description: fmt.Sprintf("evidence %s supports %v while contradicting %v", evID, sup, con),
			})
		}
	}

	deltas := make([]HypothesisConfidenceDelta, 0, len(entries)*(len(entries)-1)/2)
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			diff := entries[i].ConfidenceScore - entries[j].ConfidenceScore
			deltas = append(deltas, HypothesisConfidenceDelta{
				LeftHypothesisID:  entries[i].HypothesisID,
				RightHypothesisID: entries[j].HypothesisID,
				Delta:             diff,
				Summary:           fmt.Sprintf("%s (%d) vs %s (%d): delta %+d", entries[i].HypothesisID, entries[i].ConfidenceScore, entries[j].HypothesisID, entries[j].ConfidenceScore, diff),
			})
		}
	}
	compID := newOpaqueID("hcmp")
	audit := AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "hypothesis.compare", Capability: "CAP-INV-103",
		TargetKind: "case", TargetID: caseID,
		Rationale:     fmt.Sprintf("compared %d hypotheses: %s", len(orderedIDs), strings.Join(orderedIDs, ",")),
		CorrelationID: caller.CorrelationID,
	}
	return HypothesisComparison{
		ComparisonID:       compID,
		CaseID:             caseID,
		TenantRef:          caller.TenantRef,
		EnvironmentRef:     caller.EnvironmentRef,
		Hypotheses:         entries,
		SharedEvidenceIDs:  sharedIDs,
		ConfidenceDeltas:   deltas,
		UnresolvedTensions: tensions,
		MutatedAnyState:    false,
		ConfirmedFinding:   false,
		ComparedAt:         now,
		Audit:              audit,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-INV-104: AnnotateEntity & PrepareEntityPivot
// -------------------------------------------------------------------------

type AnnotateEntityRequest struct {
	EntityID         string
	ExpectedRevision uint64
	Body             string
	Aliases          []string
	Rationale        string
}

func hasSubstantiveEntityIdentifier(s string) bool {
	for _, r := range s {
		if r != ' ' && r != '\t' && r != '\r' && r != '\n' && r != '*' && r != '%' && r != '?' {
			return true
		}
	}
	return false
}

func quoteEventSearchLiteral(val string) string {
	var sb strings.Builder
	sb.Grow(len(val) + 2)
	sb.WriteByte('"')
	for _, r := range val {
		if r == '\\' || r == '"' {
			sb.WriteByte('\\')
		}
		sb.WriteRune(r)
	}
	sb.WriteByte('"')
	return sb.String()
}

func sanitizeEntityAliases(in []string) ([]string, error) {
	if len(in) > 20 {
		return nil, ErrInvalidInput
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if !validFreeText(trimmed, 128) || strings.ContainsAny(trimmed, "*%?\r\n\t") || !hasSubstantiveEntityIdentifier(trimmed) {
			return nil, ErrInvalidInput
		}
		if !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return out, nil
}

// AnnotateEntity appends an immutable, versioned Case-scoped annotation (and optional observed aliases)
// to an Entity without mutating canonical Shared Entity identity (CAP-INV-104, OPEN-013, A07 CAS).
func (s *ObjectLinkService) AnnotateEntity(ctx context.Context, caller CallerContext, req AnnotateEntityRequest) (EntityRefRecord, error) {
	cleanAliases, aErr := sanitizeEntityAliases(req.Aliases)
	if !validStrictID(req.EntityID) || req.ExpectedRevision == 0 || !validFreeText(req.Body, 2000) ||
		!validFreeText(req.Rationale, 500) || aErr != nil {
		return EntityRefRecord{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermEntityRead) {
		return EntityRefRecord{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermInvestigateEntityManage, "CAP-INV-104", "entity.annotate", req.EntityID); err != nil {
		return EntityRefRecord{}, err
	}
	k := scopedKey{caller.TenantRef, req.EntityID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityRefRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.entities[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return EntityRefRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", orig.EntityID) {
		return EntityRefRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return EntityRefRecord{}, err
	}
	if orig.Revision != req.ExpectedRevision {
		return EntityRefRecord{}, ErrConflict
	}
	if orig.State == EntityMerged || orig.State == EntitySuperseded {
		return EntityRefRecord{}, fmt.Errorf("%w: merged or superseded entity cannot be annotated", ErrForbiddenInvariant)
	}
	now := s.now()
	updated := cloneEntityRecord(orig)
	ann := EntityAnnotation{
		AnnotationID:  newOpaqueID("eann"),
		Version:       len(orig.Annotations) + 1,
		Body:          strings.TrimSpace(req.Body),
		Aliases:       cleanAliases,
		AuthorRef:     caller.ActorRef,
		CreatedAt:     now,
		CorrelationID: caller.CorrelationID,
	}
	updated.Annotations = append(updated.Annotations, ann)
	if len(cleanAliases) > 0 {
		mergedAliases := make(map[string]bool, len(updated.Aliases)+len(cleanAliases))
		for _, existing := range updated.Aliases {
			mergedAliases[existing] = true
		}
		for _, alias := range cleanAliases {
			if alias != updated.Value {
				mergedAliases[alias] = true
			}
		}
		all := make([]string, 0, len(mergedAliases))
		for alias := range mergedAliases {
			all = append(all, alias)
		}
		sort.Strings(all)
		if len(all) > 32 {
			return EntityRefRecord{}, ErrInvalidInput
		}
		updated.Aliases = all
	}
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.annotate", Capability: "CAP-INV-104", TargetKind: "entity", TargetID: req.EntityID,
		Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.entities[k] = cloneEntityRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.entities[k] = orig
		return EntityRefRecord{}, err
	}
	return cloneEntityRecord(updated), nil
}

type EntityPivotTarget string

const (
	PivotTargetEventSearch EntityPivotTarget = "event-search"
	PivotTargetTimeline    EntityPivotTarget = "timeline"
	PivotTargetCase        EntityPivotTarget = "case"
)

func (t EntityPivotTarget) IsValid() bool {
	return t == PivotTargetEventSearch || t == PivotTargetTimeline || t == PivotTargetCase
}

type PrepareEntityPivotRequest struct {
	EntityID       string
	Target         EntityPivotTarget
	TimeStart      time.Time
	TimeEnd        time.Time
	IncludeAliases bool
	ReturnOrigin   string
}

type EntityPivotDraft struct {
	DraftID                  string            `json:"draft_id"`
	Target                   EntityPivotTarget `json:"target"`
	TargetCapability         string            `json:"target_capability"`
	TenantRef                string            `json:"tenant_ref"`
	EnvironmentRef           string            `json:"environment_ref"`
	CaseID                   string            `json:"case_id"`
	EntityID                 string            `json:"entity_id"`
	EntityType               string            `json:"entity_type"`
	Identifiers              []string          `json:"identifiers"`
	TimeStart                string            `json:"time_start,omitempty"`
	TimeEnd                  string            `json:"time_end,omitempty"`
	QueryDraft               string            `json:"query_draft,omitempty"`
	LinkedCaseIDs            []string          `json:"linked_case_ids,omitempty"`
	ReturnContext            map[string]string `json:"return_context"`
	PermissionTransferDenied bool              `json:"permission_transfer_denied"`
	EntityMutated            bool              `json:"entity_mutated"`
	PreparedBy               string            `json:"prepared_by"`
	PreparedAt               time.Time         `json:"prepared_at"`
	Audit                    AuditEntry        `json:"audit"`
}

// PrepareEntityPivot prepares a read-only (Class 0), injection-safe cross-module pivot draft from a
// Case-scoped Entity to Event Search, Timeline, or Case without executing queries, mutating the Entity,
// or transferring permissions across product boundaries (CAP-INV-104).
func (s *ObjectLinkService) PrepareEntityPivot(ctx context.Context, caller CallerContext, req PrepareEntityPivotRequest) (EntityPivotDraft, error) {
	if !validStrictID(req.EntityID) || !req.Target.IsValid() {
		return EntityPivotDraft{}, ErrInvalidInput
	}
	returnOrigin := req.ReturnOrigin
	if returnOrigin == "" {
		returnOrigin = "case-workspace"
	} else if !validStrictID(returnOrigin) {
		return EntityPivotDraft{}, ErrInvalidInput
	}
	if !req.TimeStart.IsZero() || !req.TimeEnd.IsZero() {
		if req.TimeStart.IsZero() || req.TimeEnd.IsZero() || !req.TimeStart.Before(req.TimeEnd) || req.TimeEnd.Sub(req.TimeStart) > 366*24*time.Hour {
			return EntityPivotDraft{}, ErrInvalidInput
		}
	}
	if err := validateCaller(ctx, caller, PermEntityRead); err != nil {
		return EntityPivotDraft{}, err
	}
	if !hasPermission(caller.Permissions, PermCaseRead) {
		return EntityPivotDraft{}, ErrUnauthorized
	}
	var targetCap string
	switch req.Target {
	case PivotTargetEventSearch:
		if !hasPermission(caller.Permissions, PermSearchExecute) {
			return EntityPivotDraft{}, ErrUnauthorized
		}
		targetCap = "CAP-INV-002"
	case PivotTargetTimeline:
		if !hasPermission(caller.Permissions, PermTimelineEntryRead) {
			return EntityPivotDraft{}, ErrUnauthorized
		}
		targetCap = "CAP-INV-110"
	case PivotTargetCase:
		targetCap = "CAP-INV-102"
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EntityPivotDraft{}, err
	}
	defer unlock()
	ent, ok := s.store.entities[scopedKey{caller.TenantRef, req.EntityID}]
	if !ok || ent.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "entity", ent.EntityID) {
		return EntityPivotDraft{}, ErrNotFound
	}
	c, cOK := s.store.cases[scopedKey{caller.TenantRef, ent.CaseID}]
	if !cOK || c.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", ent.CaseID) {
		return EntityPivotDraft{}, ErrNotFound
	}
	now := s.now()
	tStart, tEnd := req.TimeStart.UTC(), req.TimeEnd.UTC()
	if tStart.IsZero() && tEnd.IsZero() {
		var minObs, maxObs time.Time
		for _, lnk := range s.store.objectLinks {
			if lnk.TenantRef == caller.TenantRef && lnk.EnvironmentRef == caller.EnvironmentRef && lnk.CaseID == ent.CaseID &&
				((lnk.FromKind == "entity" && lnk.FromID == ent.EntityID) || (lnk.ToKind == "entity" && lnk.ToID == ent.EntityID)) &&
				!lnk.ObservedAt.IsZero() {
				// F01 / P1-4: Exclude links referencing transitively unauthorized/revoked objects or revoked sources from pivot time window.
				if !s.store.isCaseObjectEndpointAuthorizedLocked(ctx, s.objAuth, caller, ent.CaseID, lnk.FromKind, lnk.FromID) ||
					!s.store.isCaseObjectEndpointAuthorizedLocked(ctx, s.objAuth, caller, ent.CaseID, lnk.ToKind, lnk.ToID) ||
					(lnk.SourceRef != "" && !isObjectAuthorized(ctx, s.objAuth, caller, "object-link-source", lnk.SourceRef)) {
					continue
				}
				if minObs.IsZero() || lnk.ObservedAt.Before(minObs) {
					minObs = lnk.ObservedAt.UTC()
				}
				if maxObs.IsZero() || lnk.ObservedAt.After(maxObs) {
					maxObs = lnk.ObservedAt.UTC()
				}
			}
		}
		if !minObs.IsZero() {
			tStart = minObs.Add(-5 * time.Minute)
			tEnd = maxObs.Add(5 * time.Minute)
			if tEnd.Sub(tStart) > 366*24*time.Hour {
				tStart = tEnd.Add(-366 * 24 * time.Hour)
			}
		}
	}
	idSet := make(map[string]bool)
	identifiers := make([]string, 0, 1+len(ent.Aliases))
	if validFreeText(ent.Value, 256) && !strings.ContainsAny(ent.Value, "*%?\r\n\t") && hasSubstantiveEntityIdentifier(ent.Value) {
		idSet[ent.Value] = true
		identifiers = append(identifiers, ent.Value)
	}
	if req.IncludeAliases {
		for _, alias := range ent.Aliases {
			if !idSet[alias] && validFreeText(alias, 128) && !strings.ContainsAny(alias, "*%?\r\n\t") && hasSubstantiveEntityIdentifier(alias) {
				idSet[alias] = true
				identifiers = append(identifiers, alias)
			}
		}
	}
	if len(identifiers) == 0 {
		return EntityPivotDraft{}, ErrForbiddenInvariant
	}
	sort.Strings(identifiers)
	queryDraft := ""
	if req.Target == PivotTargetEventSearch {
		if strings.ContainsAny(ent.EntityType, "*%?\r\n\t") || !hasSubstantiveEntityIdentifier(ent.EntityType) {
			return EntityPivotDraft{}, ErrForbiddenInvariant
		}
		clauses := make([]string, 0, len(identifiers))
		for _, ident := range identifiers {
			clauses = append(clauses, "entity_value = "+quoteEventSearchLiteral(ident))
		}
		queryDraft = fmt.Sprintf("entity_type = %s AND (%s)", quoteEventSearchLiteral(ent.EntityType), strings.Join(clauses, " OR "))
	}
	retCtx := map[string]string{
		"tenant_ref":      caller.TenantRef,
		"environment_ref": caller.EnvironmentRef,
		"case_id":         ent.CaseID,
		"entity_id":       ent.EntityID,
		"origin":          returnOrigin,
	}
	if caller.CorrelationID != "" {
		retCtx["correlation_id"] = caller.CorrelationID
	}
	if ent.MergedIntoID != "" && isObjectAuthorized(ctx, s.objAuth, caller, "entity", ent.MergedIntoID) {
		retCtx["merged_into_id"] = ent.MergedIntoID
	}
	startStr, endStr := "", ""
	if !tStart.IsZero() {
		startStr = tStart.Format(time.RFC3339)
		endStr = tEnd.Format(time.RFC3339)
	}
	draftID := newOpaqueID("epiv")
	audit := AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "entity.prepare-pivot:" + string(req.Target), Capability: "CAP-INV-104",
		TargetKind: "entity", TargetID: ent.EntityID,
		Rationale:     fmt.Sprintf("prepared pivot draft %s to %s", draftID, req.Target),
		CorrelationID: caller.CorrelationID,
	}
	return EntityPivotDraft{
		DraftID:                  draftID,
		Target:                   req.Target,
		TargetCapability:         targetCap,
		TenantRef:                caller.TenantRef,
		EnvironmentRef:           caller.EnvironmentRef,
		CaseID:                   ent.CaseID,
		EntityID:                 ent.EntityID,
		EntityType:               ent.EntityType,
		Identifiers:              identifiers,
		TimeStart:                startStr,
		TimeEnd:                  endStr,
		QueryDraft:               queryDraft,
		LinkedCaseIDs:            []string{ent.CaseID},
		ReturnContext:            retCtx,
		PermissionTransferDenied: true,
		EntityMutated:            false,
		PreparedBy:               caller.ActorRef,
		PreparedAt:               now,
		Audit:                    audit,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-INV-105: PrepareArtifactExport (OPEN-014 Reference-Only Export Prep)
// -------------------------------------------------------------------------

type PrepareArtifactExportRequest struct {
	ArtifactID         string
	Format             string // "json" or "manifest"
	Classification     string // "internal", "confidential", "restricted"
	RecipientRef       string
	IncludeDerivatives bool
	AllowRestricted    bool
	Rationale          string
}

type ArtifactExportDerivativeRef struct {
	ArtifactID       string        `json:"artifact_id"`
	ParentArtifactID string        `json:"parent_artifact_id"`
	ArtifactType     string        `json:"artifact_type"`
	Transformation   string        `json:"transformation"`
	Producer         string        `json:"producer"`
	Version          int           `json:"version"`
	State            ArtifactState `json:"state"`
	DigestRef        string        `json:"digest_ref,omitempty"`
}

type ArtifactExportPackage struct {
	ExportPrepID           string                        `json:"export_prep_id"`
	TenantRef              string                        `json:"tenant_ref"`
	EnvironmentRef         string                        `json:"environment_ref"`
	CaseID                 string                        `json:"case_id"`
	ArtifactID             string                        `json:"artifact_id"`
	ArtifactVersion        int                           `json:"artifact_version"`
	ArtifactType           string                        `json:"artifact_type"`
	ArtifactState          ArtifactState                 `json:"artifact_state"`
	Origin                 string                        `json:"origin"`
	AcquisitionMethod      string                        `json:"acquisition_method"`
	SourceRef              string                        `json:"source_ref,omitempty"`
	DigestRef              string                        `json:"digest_ref,omitempty"`
	PromotedFromAttachment string                        `json:"promoted_from_attachment,omitempty"`
	OriginNoteRef          string                        `json:"origin_note_ref,omitempty"`
	Derivatives            []ArtifactExportDerivativeRef `json:"derivatives,omitempty"`
	Format                 string                        `json:"format"`
	Classification         string                        `json:"classification"`
	RecipientRef           string                        `json:"recipient_ref"`
	RedactionsApplied      []string                      `json:"redactions_applied,omitempty"`
	ReferenceOnly          bool                          `json:"reference_only"`
	Open014Compliant       bool                          `json:"open_014_compliant"`
	IsEvidence             bool                          `json:"is_evidence"`
	ExportEngineOwned      bool                          `json:"export_engine_owned"`
	ExternalEngineStatus   string                        `json:"external_engine_status"`
	ManifestDigest         string                        `json:"manifest_digest"`
	PreparedBy             string                        `json:"prepared_by"`
	PreparedAt             time.Time                     `json:"prepared_at"`
	Audit                  AuditEntry                    `json:"audit"`
}

func validExportFormat(f string) bool {
	return f == "json" || f == "manifest"
}

func validExportClassification(c string) bool {
	return c == "internal" || c == "confidential" || c == "restricted"
}

func computeCanonicalExportDigest(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func isInactiveArtifactState(st ArtifactState) bool {
	return st == ArtifactRetired || st == ArtifactUnavailable || st == ArtifactMetadataPending || st == ArtifactSuperseded
}

// artifactLineageFlagsLocked inspects art and all its ParentArtifactID ancestors for restricted or inactive states.
func (s *InvestigateCaseStore) artifactLineageFlagsLocked(tenant, env, caseID string, art ArtifactRecord) (hasRestricted bool, hasInactive bool) {
	seen := map[string]bool{art.ArtifactID: true}
	cur := art
	for {
		if cur.State == ArtifactRestricted {
			hasRestricted = true
		}
		if isInactiveArtifactState(cur.State) {
			hasInactive = true
		}
		if cur.ParentArtifactID == "" || seen[cur.ParentArtifactID] {
			break
		}
		parent, ok := s.artifacts[scopedKey{tenant, cur.ParentArtifactID}]
		if !ok || parent.EnvironmentRef != env || parent.CaseID != caseID {
			hasInactive = true
			break
		}
		seen[parent.ArtifactID] = true
		cur = parent
	}
	return hasRestricted, hasInactive
}

// PrepareArtifactExport prepares an OPEN-014 reference-only Artifact export manifest package
// with classification/sensitivity enforcement, durable audit trail, and an honest Shared Export Engine boundary (CAP-INV-105).
func (s *ArtifactService) PrepareArtifactExport(ctx context.Context, caller CallerContext, req PrepareArtifactExportRequest) (ArtifactExportPackage, error) {
	if !validStrictID(req.ArtifactID) || !validExportFormat(req.Format) || !validExportClassification(req.Classification) ||
		!validStrictID(req.RecipientRef) || containsRawSecret(req.RecipientRef) || !validFreeText(req.Rationale, 500) {
		return ArtifactExportPackage{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermArtifactRead) || !hasPermission(caller.Permissions, PermCaseRead) {
		return ArtifactExportPackage{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermSharedReportExport, "CAP-INV-105", "artifact.prepare-export", req.ArtifactID); err != nil {
		return ArtifactExportPackage{}, err
	}
	k := scopedKey{caller.TenantRef, req.ArtifactID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ArtifactExportPackage{}, err
	}
	defer unlock()
	orig, ok := s.store.artifacts[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactExportPackage{}, ErrNotFound
	}
	c, cOK := s.store.cases[scopedKey{caller.TenantRef, orig.CaseID}]
	if !cOK || c.EnvironmentRef != caller.EnvironmentRef {
		return ArtifactExportPackage{}, ErrNotFound
	}
	// F02: Fail closed if Case, primary Artifact, any ancestor along ParentArtifactID, or primary source/attachment/note is revoked!
	if !s.store.isArtifactLineageAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return ArtifactExportPackage{}, ErrNotFound
	}
	lineageRestricted, lineageInactive := s.store.artifactLineageFlagsLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID, orig)
	if lineageInactive {
		return ArtifactExportPackage{}, fmt.Errorf("%w: artifact %s or an ancestor is inactive and cannot be exported", ErrForbiddenInvariant, orig.ArtifactID)
	}
	canExportRestricted := req.AllowRestricted && req.Classification == "restricted" && hasPermission(caller.Permissions, PermArtifactManage)
	redactions := make([]string, 0)
	if lineageRestricted {
		if !canExportRestricted {
			return ArtifactExportPackage{}, fmt.Errorf("%w: restricted artifact lineage export requires elevated authorization and restricted classification", ErrUnauthorized)
		}
		redactions = append(redactions, "restricted-artifact-reference-only-no-raw-payload")
	}
	var derivatives []ArtifactExportDerivativeRef
	if req.IncludeDerivatives {
		excludedRestricted := false
		excludedInactive := false
		// Traverse strictly through export-eligible & live-authorized nodes so revoked, restricted,
		// or inactive subtrees are completely pruned without leaking downstream derivatives or oracle markers (F02).
		eligible := map[string]bool{orig.ArtifactID: true}
		changed := true
		for changed {
			changed = false
			for _, candidate := range s.store.artifacts {
				if candidate.TenantRef != caller.TenantRef || candidate.EnvironmentRef != caller.EnvironmentRef ||
					candidate.CaseID != orig.CaseID || candidate.ParentArtifactID == "" ||
					!eligible[candidate.ParentArtifactID] || eligible[candidate.ArtifactID] {
					continue
				}
				// F02: Silently prune revoked/unauthorized derivatives and their entire subtrees with ZERO RedactionsApplied oracle!
				if !isObjectAuthorized(ctx, s.objAuth, caller, "artifact", candidate.ArtifactID) ||
					!isArtifactSourceAuthorized(ctx, s.objAuth, caller, candidate) {
					continue
				}
				if isInactiveArtifactState(candidate.State) {
					excludedInactive = true
					continue
				}
				if candidate.State == ArtifactRestricted && !canExportRestricted {
					excludedRestricted = true
					continue
				}
				eligible[candidate.ArtifactID] = true
				changed = true
			}
		}
		for id := range eligible {
			if id == orig.ArtifactID {
				continue
			}
			d := s.store.artifacts[scopedKey{caller.TenantRef, id}]
			derivatives = append(derivatives, ArtifactExportDerivativeRef{
				ArtifactID:       d.ArtifactID,
				ParentArtifactID: d.ParentArtifactID,
				ArtifactType:     d.ArtifactType,
				Transformation:   d.Transformation,
				Producer:         d.Producer,
				Version:          d.Version,
				State:            d.State,
				DigestRef:        d.DigestRef,
			})
		}
		sort.Slice(derivatives, func(i, j int) bool { return derivatives[i].ArtifactID < derivatives[j].ArtifactID })
		if excludedRestricted {
			redactions = append(redactions, "excluded-unauthorized-restricted-derivatives")
		}
		if excludedInactive {
			redactions = append(redactions, "excluded-inactive-or-incomplete-derivatives")
		}
	}
	now := s.now()
	prepID := newOpaqueID("aexp")
	audit := AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "artifact.prepare-export:" + req.Format, Capability: "CAP-INV-105",
		TargetKind: "artifact", TargetID: orig.ArtifactID,
		Rationale:     strings.TrimSpace(req.Rationale),
		CorrelationID: caller.CorrelationID,
	}
	pkg := ArtifactExportPackage{
		ExportPrepID:           prepID,
		TenantRef:              caller.TenantRef,
		EnvironmentRef:         caller.EnvironmentRef,
		CaseID:                 orig.CaseID,
		ArtifactID:             orig.ArtifactID,
		ArtifactVersion:        orig.Version,
		ArtifactType:           orig.ArtifactType,
		ArtifactState:          orig.State,
		Origin:                 orig.Origin,
		AcquisitionMethod:      orig.AcquisitionMethod,
		SourceRef:              orig.SourceRef,
		DigestRef:              orig.DigestRef,
		PromotedFromAttachment: orig.PromotedAttachment,
		OriginNoteRef:          orig.OriginNoteRef,
		Derivatives:            derivatives,
		Format:                 req.Format,
		Classification:         req.Classification,
		RecipientRef:           req.RecipientRef,
		RedactionsApplied:      redactions,
		ReferenceOnly:          true,
		Open014Compliant:       true,
		IsEvidence:             false,
		ExportEngineOwned:      false,
		ExternalEngineStatus:   "pending-shared-export-engine",
		PreparedBy:             caller.ActorRef,
		PreparedAt:             now,
		Audit:                  audit,
	}
	digest, dErr := computeCanonicalExportDigest(pkg)
	if dErr != nil {
		return ArtifactExportPackage{}, dErr
	}
	pkg.ManifestDigest = digest
	updated := cloneArtifactRecord(orig)
	updated.AuditTrail = append(updated.AuditTrail, audit)
	updated.Revision++
	updated.UpdatedAt = now
	s.store.artifacts[k] = cloneArtifactRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.artifacts[k] = orig
		return ArtifactExportPackage{}, err
	}
	return pkg, nil
}

// -------------------------------------------------------------------------
// CAP-INV-107: SupersedeEvidence & PrepareEvidenceExportPackage
// -------------------------------------------------------------------------

func sanitizeTransformations(in []string) ([]string, error) {
	if len(in) > 32 {
		return nil, ErrInvalidInput
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if !validFreeText(trimmed, 256) {
			return nil, ErrInvalidInput
		}
		out = append(out, trimmed)
	}
	return out, nil
}

type SupersedeEvidenceRequest struct {
	OlderEvidenceID   string
	ExpectedRevision  uint64
	SourceKind        string
	SourceID          string
	Origin            string
	AcquisitionMethod string
	QualificationNote string
	ContentDigest     string
	Transformations   []string
	Rationale         string
}

type SupersedeEvidenceResult struct {
	Predecessor   EvidenceRecord `json:"predecessor"`
	Successor     EvidenceRecord `json:"successor"`
	NotifiedCount int            `json:"notified_findings"`
}

// SupersedeEvidence non-destructively supersedes an Evidence record, preserving the predecessor's
// provenance, assessments, contests, and chain of custody immutably, creating an unreviewed successor
// carrying the inherited custody chain, and notifying all dependent Findings (CAP-INV-107).
func (s *EvidenceService) SupersedeEvidence(ctx context.Context, caller CallerContext, req SupersedeEvidenceRequest) (SupersedeEvidenceResult, error) {
	cleanTransforms, tErr := sanitizeTransformations(req.Transformations)
	if !validStrictID(req.OlderEvidenceID) || req.ExpectedRevision == 0 ||
		!validFreeText(req.QualificationNote, 1000) || !validFreeText(req.Rationale, 500) ||
		!validOptionalText(req.Origin, 500) || !validOptionalText(req.AcquisitionMethod, 500) ||
		!validOptionalText(req.ContentDigest, 200) || tErr != nil {
		return SupersedeEvidenceResult{}, ErrInvalidInput
	}
	if req.SourceKind != "" && !validEvidenceSourceKind(req.SourceKind) {
		return SupersedeEvidenceResult{}, ErrInvalidInput
	}
	if req.SourceID != "" && !validStrictID(req.SourceID) {
		return SupersedeEvidenceResult{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		return SupersedeEvidenceResult{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceManage, "CAP-INV-107", "evidence.supersede", req.OlderEvidenceID); err != nil {
		return SupersedeEvidenceResult{}, err
	}
	snap, ok := s.store.GetEvidence(caller.TenantRef, req.OlderEvidenceID)
	if !ok || snap.EnvironmentRef != caller.EnvironmentRef {
		return SupersedeEvidenceResult{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", snap.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "evidence", snap.EvidenceID) {
		return SupersedeEvidenceResult{}, ErrNotFound
	}
	effKind := req.SourceKind
	if effKind == "" {
		effKind = snap.SourceKind
	}
	effSourceID := req.SourceID
	if effSourceID == "" {
		effSourceID = snap.SourceID
	}
	effOrigin := strings.TrimSpace(req.Origin)
	if effOrigin == "" {
		effOrigin = snap.Origin
	}
	effAcq := strings.TrimSpace(req.AcquisitionMethod)
	if effAcq == "" {
		effAcq = snap.AcquisitionMethod
	}
	if effKind == "artifact" {
		if !hasPermission(caller.Permissions, PermArtifactRead) {
			return SupersedeEvidenceResult{}, ErrUnauthorized
		}
	} else {
		if _, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, snap.CaseID, effKind, effSourceID, effOrigin); vErr != nil {
			return SupersedeEvidenceResult{}, vErr
		}
	}

	oldKey := scopedKey{caller.TenantRef, req.OlderEvidenceID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return SupersedeEvidenceResult{}, err
	}
	defer unlock()
	orig, ok := s.store.evidence[oldKey]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return SupersedeEvidenceResult{}, ErrNotFound
	}
	if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return SupersedeEvidenceResult{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return SupersedeEvidenceResult{}, err
	}
	if orig.Revision != req.ExpectedRevision {
		return SupersedeEvidenceResult{}, ErrConflict
	}
	if orig.State == EvidenceSuperseded || orig.SupersededByID != "" {
		return SupersedeEvidenceResult{}, ErrConflict
	}
	if orig.State == EvidenceWithdrawn {
		return SupersedeEvidenceResult{}, fmt.Errorf("%w: withdrawn evidence cannot be superseded", ErrForbiddenInvariant)
	}
	if !s.store.isEvidenceSourceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, effKind, effSourceID, effOrigin) {
		return SupersedeEvidenceResult{}, ErrNotFound
	}
	restrictedLineage := orig.State == EvidenceRestricted
	restrictedArtifactBacked := false
	if orig.SourceKind == "artifact" {
		if oldArt, oOK := s.store.artifacts[scopedKey{caller.TenantRef, orig.SourceID}]; oOK && oldArt.EnvironmentRef == caller.EnvironmentRef && oldArt.CaseID == orig.CaseID {
			if artRes, _ := s.store.artifactLineageFlagsLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID, oldArt); artRes {
				restrictedLineage = true
				restrictedArtifactBacked = true
			}
		}
	}
	effDigest := strings.TrimSpace(req.ContentDigest)
	if effKind == "artifact" {
		art, aOK := s.store.artifacts[scopedKey{caller.TenantRef, effSourceID}]
		if !aOK || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != orig.CaseID {
			return SupersedeEvidenceResult{}, ErrNotFound
		}
		artRes, artInact := s.store.artifactLineageFlagsLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID, art)
		if strings.TrimSpace(art.Origin) == "" || strings.TrimSpace(art.AcquisitionMethod) == "" || artInact {
			return SupersedeEvidenceResult{}, ErrForbiddenInvariant
		}
		if artRes {
			restrictedLineage = true
			restrictedArtifactBacked = true
		}
		if effDigest == "" {
			effDigest = art.DigestRef
		}
	}
	if restrictedLineage {
		if !hasPermission(caller.Permissions, PermEvidenceVerify) {
			return SupersedeEvidenceResult{}, fmt.Errorf("%w: superseding restricted evidence requires perm.investigate.evidence.verify", ErrUnauthorized)
		}
		if restrictedArtifactBacked && !hasPermission(caller.Permissions, PermArtifactManage) {
			return SupersedeEvidenceResult{}, fmt.Errorf("%w: superseding restricted-artifact-backed evidence requires perm.investigate.artifact.manage", ErrUnauthorized)
		}
	}
	if effDigest == "" && effKind == orig.SourceKind && effSourceID == orig.SourceID {
		effDigest = orig.ContentDigest
	}
	now := s.now()
	newID := newOpaqueID("evd")
	inheritedChain := append([]CustodyEvent(nil), orig.CustodyChain...)
	if len(inheritedChain) == 0 {
		inheritedChain = append(inheritedChain, CustodyEvent{
			EventID:       newOpaqueID("cst"),
			Timestamp:     orig.CreatedAt,
			ActorRef:      orig.AuthorRef,
			Action:        "created",
			SourceKind:    orig.SourceKind,
			SourceID:      orig.SourceID,
			ContentDigest: orig.ContentDigest,
			Rationale:     orig.QualificationNote,
		})
	}
	successorChain := append(append([]CustodyEvent(nil), inheritedChain...), CustodyEvent{
		EventID:         newOpaqueID("cst"),
		Timestamp:       now,
		ActorRef:        caller.ActorRef,
		Action:          "superseded",
		SourceKind:      effKind,
		SourceID:        effSourceID,
		ContentDigest:   effDigest,
		PriorEvidenceID: orig.EvidenceID,
		Rationale:       strings.TrimSpace(req.Rationale),
	})
	mergedTransforms := append([]string(nil), orig.Transformations...)
	mergedTransforms = append(mergedTransforms, cleanTransforms...)

	successorState := EvidenceDraft
	if restrictedLineage {
		successorState = EvidenceRestricted
	}
	successor := EvidenceRecord{
		EvidenceID:         newID,
		CaseID:             orig.CaseID,
		TenantRef:          caller.TenantRef,
		EnvironmentRef:     caller.EnvironmentRef,
		SourceKind:         effKind,
		SourceID:           effSourceID,
		Origin:             effOrigin,
		AcquisitionMethod:  effAcq,
		QualificationNote:  strings.TrimSpace(req.QualificationNote),
		ContentDigest:      effDigest,
		Transformations:    mergedTransforms,
		CustodyChain:       successorChain,
		State:              successorState,
		QualificationState: QualUnreviewed,
		Version:            orig.Version + 1,
		SupersedesID:       orig.EvidenceID,
		AuthorRef:          caller.ActorRef,
		Revision:           1,
		CreatedAt:          now,
		UpdatedAt:          now,
		AuditTrail: []AuditEntry{{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "evidence.supersede-create", Capability: "CAP-INV-107",
			TargetKind: "evidence", TargetID: newID,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		}},
	}
	updatedOld := cloneEvidenceRecord(orig)
	updatedOld.State = EvidenceSuperseded
	updatedOld.SupersededByID = newID
	updatedOld.Revision++
	updatedOld.UpdatedAt = now
	updatedOld.CustodyChain = append(inheritedChain, CustodyEvent{
		EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "superseded", SourceKind: orig.SourceKind, SourceID: orig.SourceID,
		ContentDigest: orig.ContentDigest, Rationale: "superseded by " + newID,
	})
	updatedOld.AuditTrail = append(updatedOld.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.superseded", Capability: "CAP-INV-107",
		TargetKind: "evidence", TargetID: orig.EvidenceID,
		Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
	})

	origNotifLen := len(s.store.notifications)
	notified, rollbackFindings := s.notifyAffectedFindingsLocked(caller, orig.EvidenceID, "evidence-superseded:"+newID, now)
	newKey := scopedKey{caller.TenantRef, newID}
	s.store.evidence[oldKey] = cloneEvidenceRecord(updatedOld)
	s.store.evidence[newKey] = cloneEvidenceRecord(successor)
	if err := s.store.persistLocked(); err != nil {
		s.store.evidence[oldKey] = orig
		delete(s.store.evidence, newKey)
		for fk, fv := range rollbackFindings {
			s.store.findings[fk] = fv
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return SupersedeEvidenceResult{}, err
	}
	return SupersedeEvidenceResult{
		Predecessor:   cloneEvidenceRecord(updatedOld),
		Successor:     cloneEvidenceRecord(successor),
		NotifiedCount: notified,
	}, nil
}

type PrepareEvidenceExportRequest struct {
	CaseID          string
	EvidenceIDs     []string
	Format          string // "json" or "manifest"
	Classification  string // "internal", "confidential", "restricted"
	RecipientRef    string
	AllowRestricted bool
	Rationale       string
}

type EvidenceCustodyManifestEntry struct {
	EvidenceID         string                  `json:"evidence_id"`
	Version            int                     `json:"version"`
	State              EvidenceState           `json:"state"`
	QualificationState QualificationState      `json:"qualification_state"`
	SourceKind         string                  `json:"source_kind"`
	SourceID           string                  `json:"source_id"`
	Origin             string                  `json:"origin"`
	AcquisitionMethod  string                  `json:"acquisition_method"`
	ContentDigest      string                  `json:"content_digest,omitempty"`
	Transformations    []string                `json:"transformations,omitempty"`
	SupersedesID       string                  `json:"supersedes_id,omitempty"`
	SupersededByID     string                  `json:"superseded_by_id,omitempty"`
	CustodyChain       []CustodyEvent          `json:"custody_chain"`
	Assessments        []EvidenceQualification `json:"assessments,omitempty"`
	Contests           []EvidenceContest       `json:"contests,omitempty"`
	IntegrityHash      string                  `json:"integrity_hash"`
}

type EvidenceExportPackage struct {
	ExportPrepID         string                         `json:"export_prep_id"`
	TenantRef            string                         `json:"tenant_ref"`
	EnvironmentRef       string                         `json:"environment_ref"`
	CaseID               string                         `json:"case_id"`
	Format               string                         `json:"format"`
	Classification       string                         `json:"classification"`
	RecipientRef         string                         `json:"recipient_ref"`
	Entries              []EvidenceCustodyManifestEntry `json:"entries"`
	RedactionsApplied    []string                       `json:"redactions_applied,omitempty"`
	ReferenceOnly        bool                           `json:"reference_only"`
	ExportEngineOwned    bool                           `json:"export_engine_owned"`
	ExternalEngineStatus string                         `json:"external_engine_status"`
	ManifestDigest       string                         `json:"manifest_digest"`
	PreparedBy           string                         `json:"prepared_by"`
	PreparedAt           time.Time                      `json:"prepared_at"`
	Audit                AuditEntry                     `json:"audit"`
}

// PrepareEvidenceExportPackage builds an OPEN-014 reference-only Evidence chain-of-custody export
// manifest package for 1..100 same-case Evidence items, enforcing perm.investigate.evidence.export,
// classification controls, durable export audit logging, and an honest Shared Export Engine boundary (CAP-INV-107).
func (s *EvidenceService) PrepareEvidenceExportPackage(ctx context.Context, caller CallerContext, req PrepareEvidenceExportRequest) (EvidenceExportPackage, error) {
	dedupIDs, dErr := dedupeStrictIDs(req.EvidenceIDs)
	if !validStrictID(req.CaseID) || dErr != nil || len(dedupIDs) == 0 || len(dedupIDs) > 100 ||
		!validExportFormat(req.Format) || !validExportClassification(req.Classification) ||
		!validStrictID(req.RecipientRef) || containsRawSecret(req.RecipientRef) || !validFreeText(req.Rationale, 500) {
		return EvidenceExportPackage{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) || !hasPermission(caller.Permissions, PermCaseRead) {
		return EvidenceExportPackage{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceExport, "CAP-INV-107", "evidence.prepare-export", req.CaseID); err != nil {
		return EvidenceExportPackage{}, err
	}
	sort.Strings(dedupIDs)
	// P2-2: Check Case and requested Evidence object authorization BEFORE non-artifact source probes
	// so revoked objects always collapse uniformly to ErrNotFound.
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) {
		return EvidenceExportPackage{}, ErrNotFound
	}
	// F02 / P2-1: Pre-verify every non-artifact Evidence source (and transitive predecessors/successors)
	// live outside the store lock to avoid lock re-entry.
	nonArtifactRevs := make(map[string]uint64)
	deniedAncEv := make(map[string]bool)
	checkedRel := make(map[string]bool)
	checkRelatedNonArt := func(relID string) {
		for cur := relID; cur != "" && !checkedRel[cur]; {
			checkedRel[cur] = true
			relSnap, rOK := s.store.GetEvidence(caller.TenantRef, cur)
			if !rOK || relSnap.EnvironmentRef != caller.EnvironmentRef || relSnap.CaseID != req.CaseID {
				break
			}
			if relSnap.SourceKind != "artifact" {
				if avail, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, req.CaseID, relSnap.SourceKind, relSnap.SourceID, relSnap.Origin); vErr != nil || !avail {
					deniedAncEv[cur] = true
				}
			}
			cur = relSnap.SupersedesID
		}
	}
	for _, evID := range dedupIDs {
		evSnap, exists := s.store.GetEvidence(caller.TenantRef, evID)
		if !exists || evSnap.EnvironmentRef != caller.EnvironmentRef || evSnap.CaseID != req.CaseID ||
			!isObjectAuthorized(ctx, s.objAuth, caller, "evidence", evID) {
			return EvidenceExportPackage{}, ErrNotFound
		}
		if evSnap.SourceKind != "artifact" {
			available, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, req.CaseID, evSnap.SourceKind, evSnap.SourceID, evSnap.Origin)
			if vErr != nil {
				return EvidenceExportPackage{}, vErr
			}
			if !available {
				return EvidenceExportPackage{}, fmt.Errorf("%w: backing source for evidence %s is unavailable", ErrForbiddenInvariant, evID)
			}
			nonArtifactRevs[evID] = evSnap.Revision
		}
		if evSnap.SupersedesID != "" {
			checkRelatedNonArt(evSnap.SupersedesID)
		}
		if evSnap.SupersededByID != "" && !checkedRel[evSnap.SupersededByID] {
			checkedRel[evSnap.SupersededByID] = true
			if succSnap, sOK := s.store.GetEvidence(caller.TenantRef, evSnap.SupersededByID); sOK &&
				succSnap.EnvironmentRef == caller.EnvironmentRef && succSnap.CaseID == req.CaseID && succSnap.SourceKind != "artifact" {
				if avail, vErr := verifyNonArtifactSource(ctx, s.sourceResolver, caller, req.CaseID, succSnap.SourceKind, succSnap.SourceID, succSnap.Origin); vErr != nil || !avail {
					deniedAncEv[evSnap.SupersededByID] = true
				}
			}
		}
	}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return EvidenceExportPackage{}, err
	}
	defer unlock()
	c, cOK := s.store.cases[scopedKey{caller.TenantRef, req.CaseID}]
	if !cOK || c.EnvironmentRef != caller.EnvironmentRef ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "case", req.CaseID) {
		return EvidenceExportPackage{}, ErrNotFound
	}
	now := s.now()
	prepID := newOpaqueID("eexp")
	entries := make([]EvidenceCustodyManifestEntry, 0, len(dedupIDs))
	redactions := make([]string, 0)
	originals := make(map[scopedKey]EvidenceRecord, len(dedupIDs))

	for _, evID := range dedupIDs {
		ek := scopedKey{caller.TenantRef, evID}
		ev, ok := s.store.evidence[ek]
		if !ok || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != req.CaseID {
			return EvidenceExportPackage{}, ErrNotFound
		}
		if ev.SourceKind == "artifact" && !hasPermission(caller.Permissions, PermArtifactRead) {
			return EvidenceExportPackage{}, ErrUnauthorized
		}
		// F02: Enforce live object-level revocation on Evidence, backing Artifact + ancestor lineage, and non-artifact sources!
		if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, req.CaseID, ev) {
			return EvidenceExportPackage{}, ErrNotFound
		}
		if ev.SourceKind != "artifact" {
			if rev, verified := nonArtifactRevs[evID]; !verified || rev != ev.Revision {
				return EvidenceExportPackage{}, ErrConflict
			}
		}
		if ev.State == EvidenceUnavailable {
			return EvidenceExportPackage{}, fmt.Errorf("%w: unavailable evidence %s cannot be exported", ErrForbiddenInvariant, evID)
		}
		evRestricted := ev.State == EvidenceRestricted
		artRestricted := false
		if ev.SourceKind == "artifact" {
			art, aOK := s.store.artifacts[scopedKey{caller.TenantRef, ev.SourceID}]
			if !aOK || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != req.CaseID {
				return EvidenceExportPackage{}, ErrNotFound
			}
			artRes, artInact := s.store.artifactLineageFlagsLocked(caller.TenantRef, caller.EnvironmentRef, req.CaseID, art)
			if artInact {
				return EvidenceExportPackage{}, fmt.Errorf("%w: backing artifact lineage for evidence %s is inactive", ErrForbiddenInvariant, evID)
			}
			if artRes {
				evRestricted = true
				artRestricted = true
			}
		}
		if evRestricted {
			if !req.AllowRestricted || req.Classification != "restricted" || !hasPermission(caller.Permissions, PermEvidenceVerify) ||
				(artRestricted && !hasPermission(caller.Permissions, PermArtifactManage)) {
				return EvidenceExportPackage{}, fmt.Errorf("%w: restricted evidence %s export requires elevated verification authority and restricted classification", ErrUnauthorized, evID)
			}
			redactions = append(redactions, "restricted-evidence-reference-only:"+evID)
		}
		// F02 / P2-1: Sanitize transitive predecessor/successor provenance, custody chain, and inherited transformations
		// (including resolver-denied non-artifact predecessors/successors) BEFORE computing IntegrityHash and ManifestDigest!
		supersedesID, supersededByID, transforms, chain := s.store.sanitizeEvidenceForExportWithDeniedLocked(ctx, s.objAuth, caller, req.CaseID, ev, deniedAncEv)
		entry := EvidenceCustodyManifestEntry{
			EvidenceID:         ev.EvidenceID,
			Version:            ev.Version,
			State:              ev.State,
			QualificationState: ev.QualificationState,
			SourceKind:         ev.SourceKind,
			SourceID:           ev.SourceID,
			Origin:             ev.Origin,
			AcquisitionMethod:  ev.AcquisitionMethod,
			ContentDigest:      ev.ContentDigest,
			Transformations:    transforms,
			SupersedesID:       supersedesID,
			SupersededByID:     supersededByID,
			CustodyChain:       chain,
			Assessments:        append([]EvidenceQualification(nil), ev.Assessments...),
			Contests:           append([]EvidenceContest(nil), ev.Contests...),
		}
		ih, hErr := computeCanonicalExportDigest(entry)
		if hErr != nil {
			return EvidenceExportPackage{}, hErr
		}
		entry.IntegrityHash = ih
		entries = append(entries, entry)
		originals[ek] = ev
	}

	pkgAudit := AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.prepare-export:" + req.Format, Capability: "CAP-INV-107",
		TargetKind: "case", TargetID: req.CaseID,
		Rationale:     strings.TrimSpace(req.Rationale),
		CorrelationID: caller.CorrelationID,
	}
	pkg := EvidenceExportPackage{
		ExportPrepID:         prepID,
		TenantRef:            caller.TenantRef,
		EnvironmentRef:       caller.EnvironmentRef,
		CaseID:               req.CaseID,
		Format:               req.Format,
		Classification:       req.Classification,
		RecipientRef:         req.RecipientRef,
		Entries:              entries,
		RedactionsApplied:    redactions,
		ReferenceOnly:        true,
		ExportEngineOwned:    false,
		ExternalEngineStatus: "pending-shared-export-engine",
		PreparedBy:           caller.ActorRef,
		PreparedAt:           now,
		Audit:                pkgAudit,
	}
	digest, dErr := computeCanonicalExportDigest(pkg)
	if dErr != nil {
		return EvidenceExportPackage{}, dErr
	}
	pkg.ManifestDigest = digest

	for ek, orig := range originals {
		upd := cloneEvidenceRecord(orig)
		if len(upd.CustodyChain) == 0 {
			upd.CustodyChain = append(upd.CustodyChain, CustodyEvent{
				EventID:       "cst-genesis-" + orig.EvidenceID,
				Timestamp:     orig.CreatedAt,
				ActorRef:      orig.AuthorRef,
				Action:        "created",
				SourceKind:    orig.SourceKind,
				SourceID:      orig.SourceID,
				ContentDigest: orig.ContentDigest,
				Rationale:     orig.QualificationNote,
			})
		}
		upd.CustodyChain = append(upd.CustodyChain, CustodyEvent{
			EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "export-prepared", SourceKind: orig.SourceKind, SourceID: orig.SourceID,
			ContentDigest: orig.ContentDigest, Rationale: fmt.Sprintf("export_prep=%s recipient=%s", prepID, req.RecipientRef),
		})
		upd.AuditTrail = append(upd.AuditTrail, AuditEntry{
			AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
			Action: "evidence.prepare-export:" + req.Format, Capability: "CAP-INV-107",
			TargetKind: "evidence", TargetID: orig.EvidenceID,
			Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
		})
		upd.Revision++
		upd.UpdatedAt = now
		s.store.evidence[ek] = upd
	}
	if err := s.store.persistLocked(); err != nil {
		for ek, orig := range originals {
			s.store.evidence[ek] = orig
		}
		return EvidenceExportPackage{}, err
	}
	return pkg, nil
}

// -------------------------------------------------------------------------
// CAP-INV-108: ResolveContest (SoD-Enforced Contest Resolution Workflow)
// -------------------------------------------------------------------------

type ContestDisposition string

const (
	ContestUpheld          ContestDisposition = "upheld"
	ContestDismissed       ContestDisposition = "dismissed"
	ContestNeedsCollection ContestDisposition = "needs-collection"
	ContestSuperseded      ContestDisposition = "superseded"
)

func (d ContestDisposition) IsValid() bool {
	return d == ContestUpheld || d == ContestDismissed || d == ContestNeedsCollection || d == ContestSuperseded
}

type ResolveContestRequest struct {
	EvidenceID          string
	ContestID           string
	ExpectedRevision    uint64
	Disposition         ContestDisposition
	ResolutionRationale string
	CollectionRationale string
}

type ResolveContestResult struct {
	Evidence        EvidenceRecord          `json:"evidence"`
	ResolvedContest EvidenceContest         `json:"resolved_contest"`
	CollectionDraft *CollectionRequestDraft `json:"collection_draft,omitempty"`
	NotifiedCount   int                     `json:"notified_findings"`
}

// ResolveContest resolves an open EvidenceContest with mandatory optimistic concurrency,
// Separation of Duties (resolver != contest filer; and for dismissal resolver != evidence author),
// honest non-destructive state transitions (never auto-reconfirming Findings), and durable audit (CAP-INV-108).
func (s *EvidenceService) ResolveContest(ctx context.Context, caller CallerContext, req ResolveContestRequest) (ResolveContestResult, error) {
	if !validStrictID(req.EvidenceID) || !validStrictID(req.ContestID) || req.ExpectedRevision == 0 ||
		!req.Disposition.IsValid() || !validFreeText(req.ResolutionRationale, 500) {
		return ResolveContestResult{}, ErrInvalidInput
	}
	if req.Disposition == ContestNeedsCollection {
		if !validFreeText(req.CollectionRationale, 500) {
			return ResolveContestResult{}, ErrInvalidInput
		}
		if !hasPermission(caller.Permissions, PermCollectionRequestManage) {
			return ResolveContestResult{}, ErrUnauthorized
		}
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		return ResolveContestResult{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermEvidenceVerify, "CAP-INV-108", "evidence.resolve-contest", req.EvidenceID); err != nil {
		return ResolveContestResult{}, err
	}
	k := scopedKey{caller.TenantRef, req.EvidenceID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return ResolveContestResult{}, err
	}
	defer unlock()
	orig, ok := s.store.evidence[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return ResolveContestResult{}, ErrNotFound
	}
	if !s.store.isEvidenceAuthorizedLocked(ctx, s.objAuth, caller, orig.CaseID, orig) {
		return ResolveContestResult{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return ResolveContestResult{}, err
	}
	if orig.Revision != req.ExpectedRevision {
		return ResolveContestResult{}, ErrConflict
	}
	if orig.State == EvidenceWithdrawn || orig.State == EvidenceSuperseded || orig.State == EvidenceUnavailable {
		return ResolveContestResult{}, fmt.Errorf("%w: evidence in state %s cannot resolve contests", ErrForbiddenInvariant, orig.State)
	}
	targetIdx := -1
	for i, c := range orig.Contests {
		if c.ContestID == req.ContestID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return ResolveContestResult{}, ErrNotFound
	}
	targetContest := orig.Contests[targetIdx]
	if targetContest.Resolved {
		return ResolveContestResult{}, ErrConflict
	}
	// CAP-INV-108 Separation of Duties:
	// 1. Contest filer cannot self-resolve their own contest.
	// 2. Evidence author cannot self-dismiss a contest raised against their own evidence.
	if caller.ActorRef == targetContest.ContestedBy {
		return ResolveContestResult{}, fmt.Errorf("%w: separation of duties forbids contest filer from self-resolving", ErrUnauthorized)
	}
	if req.Disposition == ContestDismissed && caller.ActorRef == orig.AuthorRef {
		return ResolveContestResult{}, fmt.Errorf("%w: separation of duties forbids evidence author from dismissing contest", ErrUnauthorized)
	}

	now := s.now()
	updated := cloneEvidenceRecord(orig)
	updated.Contests[targetIdx].Resolved = true
	updated.Contests[targetIdx].Disposition = string(req.Disposition)
	updated.Contests[targetIdx].ResolvedBy = caller.ActorRef
	updated.Contests[targetIdx].Resolution = strings.TrimSpace(req.ResolutionRationale)
	updated.Contests[targetIdx].ResolvedAt = now

	openRemaining := 0
	for _, c := range updated.Contests {
		if !c.Resolved {
			openRemaining++
		}
	}
	var draft *CollectionRequestDraft
	notified := 0
	var rollbackFindings map[scopedKey]FindingRecord
	origNotifLen := len(s.store.notifications)

	switch req.Disposition {
	case ContestUpheld, ContestSuperseded:
		notified, rollbackFindings = s.notifyAffectedFindingsLocked(caller, orig.EvidenceID, "contest-resolved:"+string(req.Disposition), now)
	case ContestNeedsCollection:
		draft = &CollectionRequestDraft{
			DraftID:        newOpaqueID("collreq"),
			CaseID:         orig.CaseID,
			EvidenceID:     orig.EvidenceID,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			Rationale:      strings.TrimSpace(req.CollectionRationale),
			Executed:       false,
			PreparedBy:     caller.ActorRef,
			PreparedAt:     now,
		}
		notified, rollbackFindings = s.notifyAffectedFindingsLocked(caller, orig.EvidenceID, "contest-resolved:needs-collection", now)
	}
	if openRemaining > 0 {
		updated.State = EvidenceContested
		updated.QualificationState = QualContested
	} else {
		switch req.Disposition {
		case ContestUpheld, ContestSuperseded:
			updated.State = EvidenceDraft
			updated.QualificationState = QualInsufficient
		case ContestNeedsCollection:
			updated.State = EvidenceDraft
			updated.QualificationState = QualNeedsCollection
		case ContestDismissed:
			// Conservative transition: moves to QualReviewing / EvidenceDraft so an independent reviewer
			// explicitly runs ReviewAndQualify before re-establishing EvidenceQualified or confirming Findings.
			updated.State = EvidenceDraft
			updated.QualificationState = QualReviewing
		}
	}
	updated.Revision++
	updated.UpdatedAt = now
	updated.CustodyChain = append(updated.CustodyChain, CustodyEvent{
		EventID: newOpaqueID("cst"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "contest-resolved", SourceKind: orig.SourceKind, SourceID: orig.SourceID,
		ContentDigest: orig.ContentDigest, Rationale: fmt.Sprintf("%s:%s", req.Disposition, strings.TrimSpace(req.ResolutionRationale)),
	})
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "evidence.resolve-contest:" + string(req.Disposition), Capability: "CAP-INV-108",
		TargetKind: "evidence", TargetID: orig.EvidenceID,
		Rationale: strings.TrimSpace(req.ResolutionRationale), CorrelationID: caller.CorrelationID,
	})

	s.store.evidence[k] = cloneEvidenceRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.evidence[k] = orig
		for fk, fv := range rollbackFindings {
			s.store.findings[fk] = fv
		}
		s.store.notifications = s.store.notifications[:origNotifLen]
		return ResolveContestResult{}, err
	}
	return ResolveContestResult{
		Evidence:        cloneEvidenceRecord(updated),
		ResolvedContest: updated.Contests[targetIdx],
		CollectionDraft: draft,
		NotifiedCount:   notified,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-INV-109: WithdrawFinding (Non-Destructive Finding Withdrawal)
// -------------------------------------------------------------------------

type WithdrawFindingRequest struct {
	FindingID        string
	ExpectedRevision uint64
	Rationale        string
}

// WithdrawFinding non-destructively withdraws a Finding with mandatory rationale, optimistic concurrency,
// elevated approval + SoD for Confirmed Findings, and immutable historical preservation (CAP-INV-109).
func (s *FindingService) WithdrawFinding(ctx context.Context, caller CallerContext, req WithdrawFindingRequest) (FindingRecord, error) {
	if !validStrictID(req.FindingID) || req.ExpectedRevision == 0 || !validFreeText(req.Rationale, 500) {
		return FindingRecord{}, ErrInvalidInput
	}
	if !hasPermission(caller.Permissions, PermFindingRead) {
		return FindingRecord{}, ErrUnauthorized
	}
	if err := authorizeMutation(ctx, s.policy, caller, PermFindingManage, "CAP-INV-109", "finding.withdraw", req.FindingID); err != nil {
		return FindingRecord{}, err
	}
	k := scopedKey{caller.TenantRef, req.FindingID}
	unlock, err := s.store.lockAndReload(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	defer unlock()
	orig, ok := s.store.findings[k]
	if !ok || orig.EnvironmentRef != caller.EnvironmentRef {
		return FindingRecord{}, ErrNotFound
	}
	if !isObjectAuthorized(ctx, s.objAuth, caller, "case", orig.CaseID) ||
		!isObjectAuthorized(ctx, s.objAuth, caller, "finding", orig.FindingID) {
		return FindingRecord{}, ErrNotFound
	}
	if _, err := s.store.requireOpenCaseLocked(caller.TenantRef, caller.EnvironmentRef, orig.CaseID); err != nil {
		return FindingRecord{}, err
	}
	if orig.Revision != req.ExpectedRevision {
		return FindingRecord{}, ErrConflict
	}
	if orig.State == FindingWithdrawn || orig.State == FindingSuperseded {
		return FindingRecord{}, ErrConflict
	}
	if orig.AIProposed && caller.ActorRef == orig.AgentRef {
		return FindingRecord{}, fmt.Errorf("%w: AI agent cannot unilaterally withdraw a finding", ErrUnauthorized)
	}
	if orig.State == FindingConfirmed || orig.ReviewerRef != "" {
		if !hasPermission(caller.Permissions, PermFindingApprove) {
			return FindingRecord{}, fmt.Errorf("%w: withdrawing a peer-confirmed finding requires perm.investigate.finding.approve", ErrUnauthorized)
		}
		if caller.ActorRef == orig.AuthorRef {
			return FindingRecord{}, fmt.Errorf("%w: separation of duties forbids original author from unilaterally withdrawing peer-confirmed finding", ErrUnauthorized)
		}
	}
	now := s.now()
	updated := cloneFindingRecord(orig)
	updated.State = FindingWithdrawn
	updated.WithdrawReason = strings.TrimSpace(req.Rationale)
	updated.WithdrawnBy = caller.ActorRef
	updated.WithdrawnAt = &now
	updated.NeedsReReview = false
	updated.CreatedDecision = false
	updated.CreatedResult = false
	updated.Revision++
	updated.UpdatedAt = now
	updated.AuditTrail = append(updated.AuditTrail, AuditEntry{
		AuditID: newOpaqueID("aud"), Timestamp: now, ActorRef: caller.ActorRef,
		Action: "finding.withdraw", Capability: "CAP-INV-109",
		TargetKind: "finding", TargetID: req.FindingID,
		Rationale: strings.TrimSpace(req.Rationale), CorrelationID: caller.CorrelationID,
	})
	s.store.findings[k] = cloneFindingRecord(updated)
	if err := s.store.persistLocked(); err != nil {
		s.store.findings[k] = orig
		return FindingRecord{}, err
	}
	return cloneFindingRecord(updated), nil
}
