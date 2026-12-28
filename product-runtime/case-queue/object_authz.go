package casequeue

import (
	"context"
	"strings"

	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

// ObjectAuthorizerPort enforces live per-object revocation and indirect-reference authorization
// across Investigate domain services (CAP-INV-101..110, F01, F02).
// Implementations MUST NOT re-enter InvestigateCaseStore locks so calls remain deadlock-free
// when invoked inside store-locked domain operations.
type ObjectAuthorizerPort interface {
	AuthorizeObjectRead(ctx context.Context, caller CallerContext, kind, objectID string) (bool, error)
}

func isObjectAuthorized(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, kind, objectID string) bool {
	if isNilInterface(auth) {
		return true
	}
	if ctx == nil || ctx.Err() != nil || strings.TrimSpace(kind) == "" || strings.TrimSpace(objectID) == "" {
		return false
	}
	allowed, err := auth.AuthorizeObjectRead(ctx, caller, kind, objectID)
	return err == nil && allowed
}

func parseEventOrigin(origin string) (sourceRef, eventRef string, ok bool) {
	rest, has := strings.CutPrefix(strings.TrimSpace(origin), "event:")
	if !has {
		return "", "", false
	}
	src, ev, sep := strings.Cut(rest, "@")
	if !sep || strings.TrimSpace(src) == "" || strings.TrimSpace(ev) == "" {
		return "", "", false
	}
	return src, ev, true
}

func isArtifactSourceAuthorized(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, art ArtifactRecord) bool {
	if isNilInterface(auth) {
		return true
	}
	if src, evRef, isEvent := parseEventOrigin(art.Origin); isEvent {
		if !hasPermission(caller.Permissions, search.PermissionTelemetryRead) {
			return false
		}
		if !isObjectAuthorized(ctx, auth, caller, "telemetry-source", src) ||
			!isObjectAuthorized(ctx, auth, caller, "telemetry-event", evRef) ||
			!isObjectAuthorized(ctx, auth, caller, "telemetry-event", src+"@"+evRef) {
			return false
		}
	}
	if strings.TrimSpace(art.SourceRef) != "" {
		if !isObjectAuthorized(ctx, auth, caller, "artifact-source", art.SourceRef) {
			return false
		}
	}
	if strings.TrimSpace(art.PromotedAttachment) != "" {
		if !isObjectAuthorized(ctx, auth, caller, "attachment", art.PromotedAttachment) {
			return false
		}
	}
	if strings.TrimSpace(art.OriginNoteRef) != "" {
		if !isObjectAuthorized(ctx, auth, caller, "note", art.OriginNoteRef) {
			return false
		}
	}
	return true
}

// isArtifactLineageAuthorizedLocked checks authorization of art, its source/attachment/note refs,
// and EVERY ancestor along ParentArtifactID (cycle-guarded). Caller must hold s.mu.
func (s *InvestigateCaseStore) isArtifactLineageAuthorizedLocked(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, caseID string, art ArtifactRecord) bool {
	if !isObjectAuthorized(ctx, auth, caller, "case", caseID) {
		return false
	}
	seen := make(map[string]bool)
	cur := art
	for {
		if cur.ArtifactID == "" || seen[cur.ArtifactID] {
			return true
		}
		seen[cur.ArtifactID] = true
		if cur.TenantRef != caller.TenantRef || cur.EnvironmentRef != caller.EnvironmentRef || cur.CaseID != caseID {
			return false
		}
		if !isObjectAuthorized(ctx, auth, caller, "artifact", cur.ArtifactID) {
			return false
		}
		if !isArtifactSourceAuthorized(ctx, auth, caller, cur) {
			return false
		}
		if cur.ParentArtifactID == "" {
			return true
		}
		parent, ok := s.artifacts[scopedKey{caller.TenantRef, cur.ParentArtifactID}]
		if !ok || parent.EnvironmentRef != caller.EnvironmentRef || parent.CaseID != caseID {
			return false
		}
		cur = parent
	}
}

// isEvidenceAuthorizedLocked verifies live authorization for ev, its Case, and its backing source
// (artifact + full ancestor chain, or non-artifact source permissions + object revocation).
// Non-artifact external resolvers that may read InvestigateCaseStore must be checked outside s.mu.
func (s *InvestigateCaseStore) isEvidenceAuthorizedLocked(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, caseID string, ev EvidenceRecord) bool {
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		return false
	}
	if ev.TenantRef != caller.TenantRef || ev.EnvironmentRef != caller.EnvironmentRef || ev.CaseID != caseID {
		return false
	}
	if !isObjectAuthorized(ctx, auth, caller, "case", caseID) ||
		!isObjectAuthorized(ctx, auth, caller, "evidence", ev.EvidenceID) {
		return false
	}
	return s.isEvidenceSourceAuthorizedLocked(ctx, auth, caller, caseID, ev.SourceKind, ev.SourceID, ev.Origin)
}

func (s *InvestigateCaseStore) isEvidenceSourceAuthorizedLocked(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, caseID, sourceKind, sourceID, origin string) bool {
	switch sourceKind {
	case "artifact":
		if !hasPermission(caller.Permissions, PermArtifactRead) {
			return false
		}
		art, ok := s.artifacts[scopedKey{caller.TenantRef, sourceID}]
		if !ok || art.EnvironmentRef != caller.EnvironmentRef || art.CaseID != caseID {
			return false
		}
		return s.isArtifactLineageAuthorizedLocked(ctx, auth, caller, caseID, art)
	case "telemetry-event":
		if isNilInterface(auth) {
			return true
		}
		if !hasPermission(caller.Permissions, search.PermissionTelemetryRead) {
			return false
		}
		if !isObjectAuthorized(ctx, auth, caller, "telemetry-event", sourceID) {
			return false
		}
		if src, evRef, isEvent := parseEventOrigin(origin); isEvent {
			if !isObjectAuthorized(ctx, auth, caller, "telemetry-source", src) ||
				!isObjectAuthorized(ctx, auth, caller, "telemetry-event", evRef) ||
				!isObjectAuthorized(ctx, auth, caller, "telemetry-event", src+"@"+evRef) {
				return false
			}
		}
		return true
	case "result":
		if isNilInterface(auth) {
			return true
		}
		if !hasPermission(caller.Permissions, "perm.govern.result.read") {
			return false
		}
		return isObjectAuthorized(ctx, auth, caller, "result", sourceID)
	case "document":
		if isNilInterface(auth) {
			return true
		}
		return isObjectAuthorized(ctx, auth, caller, "document", sourceID)
	default:
		return false
	}
}

func (s *InvestigateCaseStore) isEvidenceCustodyEventAuthorizedLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID string,
	ev CustodyEvent,
) bool {
	if ev.PriorEvidenceID != "" {
		if !isObjectAuthorized(ctx, auth, caller, "evidence", ev.PriorEvidenceID) {
			return false
		}
		if prior, ok := s.evidence[scopedKey{caller.TenantRef, ev.PriorEvidenceID}]; ok {
			if !s.isEvidenceAuthorizedLocked(ctx, auth, caller, caseID, prior) {
				return false
			}
		}
	}
	if ev.SourceKind != "" && ev.SourceID != "" {
		if !s.isEvidenceSourceAuthorizedLocked(ctx, auth, caller, caseID, ev.SourceKind, ev.SourceID, "") {
			return false
		}
	}
	return true
}

func (s *InvestigateCaseStore) sanitizeCustodyRationaleLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID, rationale string,
) string {
	const supPrefix = "superseded by "
	if strings.HasPrefix(rationale, supPrefix) {
		succID := strings.TrimSpace(strings.TrimPrefix(rationale, supPrefix))
		if succID != "" {
			if !isObjectAuthorized(ctx, auth, caller, "evidence", succID) {
				return "superseded"
			}
			if succ, ok := s.evidence[scopedKey{caller.TenantRef, succID}]; ok {
				if !s.isEvidenceAuthorizedLocked(ctx, auth, caller, caseID, succ) {
					return "superseded"
				}
			}
		}
	}
	return rationale
}

// isCaseObjectEndpointAuthorizedLocked verifies live authorization for any canonical Case object endpoint
// referenced by ObjectLinks or AuditEntries: Artifact -> full lineage + source authz,
// Evidence -> full backing source + lineage authz, Hypothesis/Finding/Entity -> object + parent Case authz (P1-4).
func (s *InvestigateCaseStore) isCaseObjectEndpointAuthorizedLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID, kind, id string,
) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	id = strings.TrimSpace(id)
	if k == "" || id == "" {
		return false
	}
	switch k {
	case "artifact":
		if !hasPermission(caller.Permissions, PermArtifactRead) {
			return false
		}
		art, ok := s.artifacts[scopedKey{caller.TenantRef, id}]
		if !ok {
			return isObjectAuthorized(ctx, auth, caller, "artifact", id)
		}
		if art.EnvironmentRef != caller.EnvironmentRef || (caseID != "" && art.CaseID != caseID) {
			return false
		}
		return s.isArtifactLineageAuthorizedLocked(ctx, auth, caller, art.CaseID, art)
	case "evidence":
		if !hasPermission(caller.Permissions, PermEvidenceRead) {
			return false
		}
		ev, ok := s.evidence[scopedKey{caller.TenantRef, id}]
		if !ok {
			return isObjectAuthorized(ctx, auth, caller, "evidence", id)
		}
		if ev.EnvironmentRef != caller.EnvironmentRef || (caseID != "" && ev.CaseID != caseID) {
			return false
		}
		return s.isEvidenceAuthorizedLocked(ctx, auth, caller, ev.CaseID, ev)
	case "hypothesis":
		if !isObjectAuthorized(ctx, auth, caller, "hypothesis", id) {
			return false
		}
		if h, ok := s.hypotheses[scopedKey{caller.TenantRef, id}]; ok {
			if h.EnvironmentRef != caller.EnvironmentRef || (caseID != "" && h.CaseID != caseID) ||
				!isObjectAuthorized(ctx, auth, caller, "case", h.CaseID) {
				return false
			}
		}
		return true
	case "finding":
		if !isObjectAuthorized(ctx, auth, caller, "finding", id) {
			return false
		}
		if f, ok := s.findings[scopedKey{caller.TenantRef, id}]; ok {
			if f.EnvironmentRef != caller.EnvironmentRef || (caseID != "" && f.CaseID != caseID) ||
				!isObjectAuthorized(ctx, auth, caller, "case", f.CaseID) {
				return false
			}
		}
		return true
	case "entity":
		if !isObjectAuthorized(ctx, auth, caller, "entity", id) {
			return false
		}
		if e, ok := s.entities[scopedKey{caller.TenantRef, id}]; ok {
			if e.EnvironmentRef != caller.EnvironmentRef || (caseID != "" && e.CaseID != caseID) ||
				!isObjectAuthorized(ctx, auth, caller, "case", e.CaseID) {
				return false
			}
		}
		return true
	default:
		return isObjectAuthorized(ctx, auth, caller, k, id)
	}
}

// IsCaseObjectEndpointAuthorized acquires s.mu.RLock and evaluates transitive authorization for
// a Case object endpoint (Artifact lineage, Evidence backing source, Entity/Hypothesis/Finding/etc.) (P1-4).
func (s *InvestigateCaseStore) IsCaseObjectEndpointAuthorized(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID, kind, id string,
) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isCaseObjectEndpointAuthorizedLocked(ctx, auth, caller, caseID, kind, id)
}

// sanitizeEvidenceForExportWithDeniedLocked removes revoked or resolver-denied predecessor/successor
// references, custody chain entries, and inherited transformations belonging exclusively to revoked
// predecessors before IntegrityHash / ManifestDigest computation (F01 / F02 / P2-1).
// Does NOT mutate canonical records in s.evidence.
func (s *InvestigateCaseStore) sanitizeEvidenceForExportWithDeniedLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID string,
	ev EvidenceRecord,
	deniedEv map[string]bool,
) (supersedesID, supersededByID string, transformations []string, chain []CustodyEvent) {
	supersedesID = ev.SupersedesID
	revokedEventIDs := make(map[string]bool)
	revokedPredIDs := make(map[string]bool)
	var revokedPredTransforms []string

	// Walk the entire supersession ancestry chain: any revoked predecessor (or predecessor with
	// revoked/resolver-denied backing source) marks ALL of its custody event IDs and inherited transformations for removal.
	seenAnc := map[string]bool{ev.EvidenceID: true}
	curID := ev.SupersedesID
	directPredRevoked := false
	for curID != "" && !seenAnc[curID] {
		seenAnc[curID] = true
		anc, ok := s.evidence[scopedKey{caller.TenantRef, curID}]
		ancUnauthorized := deniedEv[curID] ||
			!isObjectAuthorized(ctx, auth, caller, "evidence", curID) ||
			(ok && !s.isEvidenceAuthorizedLocked(ctx, auth, caller, caseID, anc))
		if ancUnauthorized {
			revokedPredIDs[curID] = true
			if curID == ev.SupersedesID {
				directPredRevoked = true
			}
			revokedEventIDs["cst-genesis-"+curID] = true
			if ok {
				for _, ce := range anc.CustodyChain {
					if ce.EventID != "" {
						revokedEventIDs[ce.EventID] = true
					}
				}
				if len(anc.Transformations) > len(revokedPredTransforms) {
					revokedPredTransforms = anc.Transformations
				}
			}
		}
		if !ok {
			break
		}
		curID = anc.SupersedesID
	}
	if directPredRevoked {
		supersedesID = ""
	}

	supersededByID = ev.SupersededByID
	if supersededByID != "" {
		succ, ok := s.evidence[scopedKey{caller.TenantRef, supersededByID}]
		if deniedEv[supersededByID] ||
			!isObjectAuthorized(ctx, auth, caller, "evidence", supersededByID) ||
			(ok && !s.isEvidenceAuthorizedLocked(ctx, auth, caller, caseID, succ)) {
			supersededByID = ""
		}
	}

	transformations = append([]string(nil), ev.Transformations...)
	if len(revokedPredTransforms) > 0 && len(transformations) >= len(revokedPredTransforms) {
		matchesPrefix := true
		for i := range revokedPredTransforms {
			if transformations[i] != revokedPredTransforms[i] {
				matchesPrefix = false
				break
			}
		}
		if matchesPrefix {
			transformations = append([]string(nil), transformations[len(revokedPredTransforms):]...)
		}
	}

	rawChain := ev.CustodyChain
	if len(rawChain) == 0 {
		rawChain = []CustodyEvent{{
			EventID:       "cst-genesis-" + ev.EvidenceID,
			Timestamp:     ev.CreatedAt,
			ActorRef:      ev.AuthorRef,
			Action:        "created",
			SourceKind:    ev.SourceKind,
			SourceID:      ev.SourceID,
			ContentDigest: ev.ContentDigest,
			Rationale:     ev.QualificationNote,
		}}
	}
	sanitizeRationale := func(rat string) string {
		const supPrefix = "superseded by "
		if strings.HasPrefix(rat, supPrefix) {
			sid := strings.TrimSpace(strings.TrimPrefix(rat, supPrefix))
			if sid != "" && deniedEv[sid] {
				return "superseded"
			}
		}
		return s.sanitizeCustodyRationaleLocked(ctx, auth, caller, caseID, rat)
	}
	chain = make([]CustodyEvent, 0, len(rawChain))
	for _, ce := range rawChain {
		if ce.EventID != "" && revokedEventIDs[ce.EventID] {
			continue
		}
		if ce.PriorEvidenceID != "" {
			prior, ok := s.evidence[scopedKey{caller.TenantRef, ce.PriorEvidenceID}]
			priorUnauthorized := revokedPredIDs[ce.PriorEvidenceID] ||
				deniedEv[ce.PriorEvidenceID] ||
				!isObjectAuthorized(ctx, auth, caller, "evidence", ce.PriorEvidenceID) ||
				(ok && !s.isEvidenceAuthorizedLocked(ctx, auth, caller, caseID, prior))
			if priorUnauthorized {
				// If this is ev's own creation-via-supersede event whose SourceID is ev's own authorized source,
				// keep the event without leaking the revoked PriorEvidenceID or predecessor rationale;
				// otherwise drop the inherited predecessor event completely.
				if ce.Action == "superseded" && ce.SourceKind == ev.SourceKind && ce.SourceID == ev.SourceID &&
					s.isEvidenceSourceAuthorizedLocked(ctx, auth, caller, caseID, ce.SourceKind, ce.SourceID, ev.Origin) {
					sanitized := ce
					sanitized.PriorEvidenceID = ""
					sanitized.Rationale = sanitizeRationale(sanitized.Rationale)
					chain = append(chain, sanitized)
				}
				continue
			}
		}
		originHint := ""
		if ce.SourceKind == ev.SourceKind && ce.SourceID == ev.SourceID {
			originHint = ev.Origin
		}
		if ce.SourceKind != "" && ce.SourceID != "" &&
			!s.isEvidenceSourceAuthorizedLocked(ctx, auth, caller, caseID, ce.SourceKind, ce.SourceID, originHint) {
			continue
		}
		if !s.isEvidenceCustodyEventAuthorizedLocked(ctx, auth, caller, caseID, ce) {
			continue
		}
		sanitized := ce
		sanitized.Rationale = sanitizeRationale(sanitized.Rationale)
		chain = append(chain, sanitized)
	}
	if len(chain) == 0 {
		chain = []CustodyEvent{{
			EventID:       "cst-genesis-" + ev.EvidenceID,
			Timestamp:     ev.CreatedAt,
			ActorRef:      ev.AuthorRef,
			Action:        "created",
			SourceKind:    ev.SourceKind,
			SourceID:      ev.SourceID,
			ContentDigest: ev.ContentDigest,
			Rationale:     ev.QualificationNote,
		}}
	}
	return supersedesID, supersededByID, transformations, chain
}

func extractTokenAfterPrefix(text, prefix string) string {
	idx := strings.Index(text, prefix)
	if idx < 0 {
		return ""
	}
	ref := strings.TrimSpace(text[idx+len(prefix):])
	if sep := strings.IndexAny(ref, ": ,;()"); sep >= 0 {
		ref = ref[:sep]
	}
	return strings.TrimSpace(ref)
}

func (s *InvestigateCaseStore) auditEntryReferencesRevokedLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID string,
	e AuditEntry,
	deniedEv map[string]bool,
) bool {
	if isNilInterface(auth) && len(deniedEv) == 0 {
		return false
	}
	checkRef := func(kind, ref string) bool {
		if ref == "" {
			return false
		}
		if kind == "evidence" && deniedEv[ref] {
			return true
		}
		return !s.isCaseObjectEndpointAuthorizedLocked(ctx, auth, caller, caseID, kind, ref)
	}
	if e.TargetKind != "" && e.TargetID != "" && checkRef(e.TargetKind, e.TargetID) {
		return true
	}
	// Check embedded secondary IDs recorded by real canonical actions (incl. finding.needs-re-review:<role>:<reason>
	// and evidence.backing-artifact-retired:<artID>) AND embedded IDs in AuditEntry.Rationale (P1-1).
	for _, pair := range []struct {
		prefix string
		kind   string
	}{
		{"backing-artifact-retired:", "artifact"},
		{"evidence-superseded:", "evidence"},
		{"entity.merged-into:", "entity"},
		{"hypothesis.link-evidence:", "evidence"},
		{"case.link-incident:", "incident"},
		{"case.accept-hunt:", "hunt"},
	} {
		if ref := extractTokenAfterPrefix(e.Action, pair.prefix); ref != "" && checkRef(pair.kind, ref) {
			return true
		}
		if ref := extractTokenAfterPrefix(e.Rationale, pair.prefix); ref != "" && checkRef(pair.kind, ref) {
			return true
		}
	}
	// Real invalidateFindingsForEvidenceLocked writes Rationale: "<role> evidence <evidenceID> <reason>".
	for _, ratPrefix := range []string{"supporting evidence ", "contradicting evidence "} {
		if ref := extractTokenAfterPrefix(e.Rationale, ratPrefix); ref != "" && checkRef("evidence", ref) {
			return true
		}
	}
	return false
}

func (s *InvestigateCaseStore) filterAuditTrailLocked(
	ctx context.Context,
	auth ObjectAuthorizerPort,
	caller CallerContext,
	caseID string,
	trail []AuditEntry,
	deniedEv map[string]bool,
) []AuditEntry {
	if len(trail) == 0 || (isNilInterface(auth) && len(deniedEv) == 0) {
		return append([]AuditEntry(nil), trail...)
	}
	out := make([]AuditEntry, 0, len(trail))
	for _, e := range trail {
		if s.auditEntryReferencesRevokedLocked(ctx, auth, caller, caseID, e, deniedEv) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// SanitizeHypothesisForCaller returns a read-only projection of h with all unauthorized/revoked
// indirect references (EvidenceLinks, SupersedesID, SupersededByID, AuditTrail) scrubbed (F01).
func (s *InvestigateCaseStore) SanitizeHypothesisForCaller(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, h HypothesisRecord) HypothesisRecord {
	return s.SanitizeHypothesisForCallerWithDenied(ctx, auth, caller, h, nil)
}

// SanitizeHypothesisForCallerWithDenied additionally excludes non-artifact Evidence IDs denied by
// an external EvidenceSourceResolverPort computed outside s.mu (P2-1).
func (s *InvestigateCaseStore) SanitizeHypothesisForCallerWithDenied(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, h HypothesisRecord, deniedEv map[string]bool) HypothesisRecord {
	out := cloneHypothesisRecord(h)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if out.SupersedesID != "" && !isObjectAuthorized(ctx, auth, caller, "hypothesis", out.SupersedesID) {
		out.SupersedesID = ""
	}
	if out.SupersededByID != "" && !isObjectAuthorized(ctx, auth, caller, "hypothesis", out.SupersededByID) {
		out.SupersededByID = ""
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		out.EvidenceLinks = nil
	} else if len(out.EvidenceLinks) > 0 {
		kept := make([]HypothesisEvidenceLink, 0, len(out.EvidenceLinks))
		for _, lnk := range out.EvidenceLinks {
			if deniedEv[lnk.EvidenceID] {
				continue
			}
			ev, ok := s.evidence[scopedKey{caller.TenantRef, lnk.EvidenceID}]
			if !ok || !s.isEvidenceAuthorizedLocked(ctx, auth, caller, out.CaseID, ev) {
				continue
			}
			kept = append(kept, lnk)
		}
		out.EvidenceLinks = kept
	}
	out.AuditTrail = s.filterAuditTrailLocked(ctx, auth, caller, out.CaseID, out.AuditTrail, deniedEv)
	return out
}

// SanitizeFindingForCaller returns a read-only projection of f with all unauthorized/revoked
// indirect references (SupportingEvidenceIDs, ContradictingIDs, HypothesisIDs, Supersedes/By, AuditTrail) scrubbed (F01).
func (s *InvestigateCaseStore) SanitizeFindingForCaller(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, f FindingRecord) FindingRecord {
	return s.SanitizeFindingForCallerWithDenied(ctx, auth, caller, f, nil)
}

// SanitizeFindingForCallerWithDenied additionally excludes non-artifact Evidence IDs denied by
// an external EvidenceSourceResolverPort computed outside s.mu (P1-1 / P2-1).
func (s *InvestigateCaseStore) SanitizeFindingForCallerWithDenied(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, f FindingRecord, deniedEv map[string]bool) FindingRecord {
	out := cloneFindingRecord(f)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if out.SupersedesID != "" && !isObjectAuthorized(ctx, auth, caller, "finding", out.SupersedesID) {
		out.SupersedesID = ""
	}
	if out.SupersededByID != "" && !isObjectAuthorized(ctx, auth, caller, "finding", out.SupersededByID) {
		out.SupersededByID = ""
	}
	if !hasPermission(caller.Permissions, PermEvidenceRead) {
		out.SupportingEvidenceIDs = nil
		out.ContradictingIDs = nil
	} else {
		filterEvs := func(ids []string) []string {
			if len(ids) == 0 {
				return nil
			}
			kept := make([]string, 0, len(ids))
			for _, id := range ids {
				if deniedEv[id] {
					continue
				}
				ev, ok := s.evidence[scopedKey{caller.TenantRef, id}]
				if !ok || !s.isEvidenceAuthorizedLocked(ctx, auth, caller, out.CaseID, ev) {
					continue
				}
				kept = append(kept, id)
			}
			return kept
		}
		out.SupportingEvidenceIDs = filterEvs(out.SupportingEvidenceIDs)
		out.ContradictingIDs = filterEvs(out.ContradictingIDs)
	}
	if !hasPermission(caller.Permissions, PermHypothesisRead) {
		out.HypothesisIDs = nil
	} else if len(out.HypothesisIDs) > 0 {
		kept := make([]string, 0, len(out.HypothesisIDs))
		for _, hid := range out.HypothesisIDs {
			if !isObjectAuthorized(ctx, auth, caller, "hypothesis", hid) {
				continue
			}
			kept = append(kept, hid)
		}
		out.HypothesisIDs = kept
	}
	out.AuditTrail = s.filterAuditTrailLocked(ctx, auth, caller, out.CaseID, out.AuditTrail, deniedEv)
	return out
}

// SanitizeEvidenceForCaller returns a read-only projection of ev with revoked supersession links,
// custody chain references, inherited transformations, and audit entries scrubbed (F01/F02).
// Returns (zero, false) if ev itself or its backing source lineage is unauthorized/revoked.
func (s *InvestigateCaseStore) SanitizeEvidenceForCaller(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, ev EvidenceRecord) (EvidenceRecord, bool) {
	return s.SanitizeEvidenceForCallerWithDenied(ctx, auth, caller, ev, nil)
}

// SanitizeEvidenceForCallerWithDenied additionally excludes resolver-denied non-artifact predecessors/successors (P2-1).
func (s *InvestigateCaseStore) SanitizeEvidenceForCallerWithDenied(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, ev EvidenceRecord, deniedEv map[string]bool) (EvidenceRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if deniedEv[ev.EvidenceID] || !s.isEvidenceAuthorizedLocked(ctx, auth, caller, ev.CaseID, ev) {
		return EvidenceRecord{}, false
	}
	out := cloneEvidenceRecord(ev)
	sup, supBy, transforms, chain := s.sanitizeEvidenceForExportWithDeniedLocked(ctx, auth, caller, ev.CaseID, ev, deniedEv)
	out.SupersedesID = sup
	out.SupersededByID = supBy
	out.Transformations = transforms
	out.CustodyChain = chain
	out.AuditTrail = s.filterAuditTrailLocked(ctx, auth, caller, ev.CaseID, out.AuditTrail, deniedEv)
	return out, true
}

// SanitizeArtifactForCaller returns a read-only projection of art after verifying its full lineage
// and source authorization. Returns (zero, false) if art, any ancestor, or its source is revoked (F01/F02).
func (s *InvestigateCaseStore) SanitizeArtifactForCaller(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, art ArtifactRecord) (ArtifactRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !hasPermission(caller.Permissions, PermArtifactRead) ||
		!s.isArtifactLineageAuthorizedLocked(ctx, auth, caller, art.CaseID, art) {
		return ArtifactRecord{}, false
	}
	out := cloneArtifactRecord(art)
	out.AuditTrail = s.filterAuditTrailLocked(ctx, auth, caller, art.CaseID, out.AuditTrail, nil)
	return out, true
}

// SanitizeEntityForCaller scrubs revoked MergedIntoID and revoked audit trail references (F01).
func (s *InvestigateCaseStore) SanitizeEntityForCaller(ctx context.Context, auth ObjectAuthorizerPort, caller CallerContext, e EntityRefRecord) EntityRefRecord {
	out := cloneEntityRecord(e)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if out.MergedIntoID != "" && !isObjectAuthorized(ctx, auth, caller, "entity", out.MergedIntoID) {
		out.MergedIntoID = ""
	}
	out.AuditTrail = s.filterAuditTrailLocked(ctx, auth, caller, out.CaseID, out.AuditTrail, nil)
	return out
}
