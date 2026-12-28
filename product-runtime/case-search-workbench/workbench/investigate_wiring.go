package workbench

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	inspectionhost "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type scopedRevocationKey struct {
	tenant string
	env    string
	kind   string
	id     string
}

// UnifiedClass2Policy enforces OPEN-013 across all seven Investigate runtime modules
// with live revocable toggle and zero silent bypasses.
type UnifiedClass2Policy struct {
	mu      sync.RWMutex
	denied  bool
	blocked map[string]bool
}

func NewUnifiedClass2Policy() *UnifiedClass2Policy {
	return &UnifiedClass2Policy{blocked: make(map[string]bool)}
}

func (p *UnifiedClass2Policy) SetDenied(v bool) {
	p.mu.Lock()
	p.denied = v
	p.mu.Unlock()
}

func (p *UnifiedClass2Policy) check(ctx context.Context, action string) (bool, string, error) {
	if ctx == nil || ctx.Err() != nil {
		return false, "context-cancelled", context.Canceled
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.denied || p.blocked[action] {
		return false, "open-013-policy-denied", nil
	}
	return true, "open-013-policy-allow", nil
}

func (p *UnifiedClass2Policy) CheckClass2Authority(ctx context.Context, req search.Class2PolicyRequest) (bool, string, error) {
	return p.check(ctx, req.Action)
}

type inspectionPolicyAdapter struct{ base *UnifiedClass2Policy }

func (a inspectionPolicyAdapter) CheckClass2Authority(ctx context.Context, req inspection.Class2PolicyRequest) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

type casePolicyAdapter struct{ base *UnifiedClass2Policy }

func (a casePolicyAdapter) CheckClass2Authority(ctx context.Context, req casequeue.Class2PolicyRequest) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

type timelinePolicyAdapter struct{ base *UnifiedClass2Policy }

func (a timelinePolicyAdapter) CheckClass2Authority(ctx context.Context, req timeline.TimelineClass2Request) (bool, string, error) {
	return a.base.check(ctx, req.Action)
}

// StoreCaseAuthority wires investigation-timeline CaseAuthorityPort directly to durable InvestigateCaseStore.
type StoreCaseAuthority struct {
	store   *casequeue.InvestigateCaseStore
	mu      sync.RWMutex
	revoked map[scopedRevocationKey]bool
}

func NewStoreCaseAuthority(store *casequeue.InvestigateCaseStore) *StoreCaseAuthority {
	return &StoreCaseAuthority{
		store:   store,
		revoked: make(map[scopedRevocationKey]bool),
	}
}

func (a *StoreCaseAuthority) RevokeCaseForScope(tenantRef, envRef, caseID string) {
	a.mu.Lock()
	a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: "case", id: caseID}] = true
	a.mu.Unlock()
}

func (a *StoreCaseAuthority) IsRevoked(tenantRef, envRef, caseID string) bool {
	if a == nil {
		return true
	}
	a.mu.RLock()
	rev := a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: "case", id: caseID}]
	a.mu.RUnlock()
	return rev
}

func (a *StoreCaseAuthority) ListCasesForScope(ctx context.Context, tenantRef, environmentRef string) ([]string, error) {
	if a == nil || a.store == nil || ctx == nil || ctx.Err() != nil {
		return nil, errors.New("case authority unavailable")
	}
	list := a.store.ListCases(tenantRef, environmentRef)
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.CaseID)
	}
	return ids, nil
}

func (a *StoreCaseAuthority) AuthorizeCaseRead(ctx context.Context, principal timeline.PrincipalIdentity, caseID string) (string, error) {
	if a == nil || a.store == nil || ctx == nil || ctx.Err() != nil {
		return "deny", nil
	}
	a.mu.RLock()
	revoked := a.revoked[scopedRevocationKey{tenant: principal.TenantRef, env: principal.EnvironmentRef, kind: "case", id: caseID}]
	a.mu.RUnlock()
	if revoked || !principalHasPerm(principal.Permissions, casequeue.PermCaseRead) {
		return "deny", nil
	}
	c, ok := a.store.GetCase(principal.TenantRef, caseID)
	if !ok || c.EnvironmentRef != principal.EnvironmentRef {
		return "deny", nil
	}
	return "allow", nil
}

// opAuthSourceAdapter bridges any search.OperationAuthorizer that does not expose a dedicated
// AuthorizeSource method into hunt.SourceReadAuthorizer fail-closed (INV-C05).
type opAuthSourceAdapter struct {
	opAuth search.OperationAuthorizer
}

func (a opAuthSourceAdapter) AuthorizeSource(ctx context.Context, actorRef, tenantRef, envRef, source string) bool {
	if a.opAuth == nil || ctx == nil || ctx.Err() != nil ||
		!validWorkbenchRef(actorRef) || !validWorkbenchRef(tenantRef) ||
		!validWorkbenchRef(envRef) || !validWorkbenchRef(source) {
		return false
	}
	return a.opAuth.AuthorizeOperation(ctx, search.OperationAuthRequest{
		Operation:      search.OpJobRead,
		ActorRef:       actorRef,
		TenantRef:      tenantRef,
		EnvironmentRef: envRef,
		Sources:        []string{source},
		Rationale:      "authorize-source-read",
	}) == nil
}

func deriveWorkspaceSourceAuthorizer(opAuth search.OperationAuthorizer) hunt.SourceReadAuthorizer {
	if direct, ok := opAuth.(hunt.SourceReadAuthorizer); ok && direct != nil {
		return direct
	}
	return opAuthSourceAdapter{opAuth: opAuth}
}

func isFreshnessRecordLiveAvailable(fresh search.SourceFreshness, found bool, err error, now time.Time) bool {
	if err != nil || !found || !fresh.Available || fresh.Stale {
		return false
	}
	if !fresh.ExpiresAt.IsZero() && !now.IsZero() && !now.UTC().Before(fresh.ExpiresAt.UTC()) {
		return false
	}
	switch fresh.Status {
	case search.FreshnessUnknown, search.FreshnessUnavailable, search.FreshnessReadFailed, search.FreshnessUnauthorized, search.FreshnessStale:
		return false
	case "":
		return !fresh.CheckedAt.IsZero()
	case search.FreshnessAvailable, search.FreshnessFresh:
		return !fresh.CheckedAt.IsZero()
	default:
		return false
	}
}

// StoreSourceAuthority wires investigation-timeline SourceAuthorityPort directly to FileTelemetryEventStore,
// InvestigateCaseStore, and the unified per-actor source authority, strictly enforcing composite
// (source, eventRef) identity, live per-actor source authorization, and freshness degradation (INV-C05 / R-10).
type StoreSourceAuthority struct {
	events     search.TelemetryEventStore
	cases      *casequeue.InvestigateCaseStore
	sourceAuth hunt.SourceReadAuthorizer
	mu         sync.RWMutex
	revoked    map[scopedRevocationKey]bool
}

func NewStoreSourceAuthority(events search.TelemetryEventStore, cases *casequeue.InvestigateCaseStore) *StoreSourceAuthority {
	return &StoreSourceAuthority{
		events:  events,
		cases:   cases,
		revoked: make(map[scopedRevocationKey]bool),
	}
}

// WithSourceAuthorizer wires the unified canonical per-actor telemetry source authorizer (INV-C05).
func (a *StoreSourceAuthority) WithSourceAuthorizer(auth hunt.SourceReadAuthorizer) *StoreSourceAuthority {
	if a != nil && auth != nil {
		a.sourceAuth = auth
	}
	return a
}

func (a *StoreSourceAuthority) RevokeObject(tenantRef, envRef, kind, objectID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: objectID}] = true
	a.mu.Unlock()
}

// IsObjectRevoked reports whether a scoped object has been explicitly revoked in this authority.
func (a *StoreSourceAuthority) IsObjectRevoked(tenantRef, envRef, kind, objectID string) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	rev := a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: objectID}]
	a.mu.RUnlock()
	return rev
}

func caseHasLinkedEvent(c casequeue.CaseRecord, source, eventRef string) bool {
	for _, lnk := range c.EventLinks {
		if lnk.EventRef == eventRef && (source == "" || lnk.SourceRef == source) {
			return true
		}
	}
	return false
}

func expectedSourcePermission(kind string) (string, bool) {
	switch kind {
	case "telemetry-event":
		return search.PermissionTelemetryRead, true
	case "artifact":
		return casequeue.PermArtifactRead, true
	case "evidence":
		return casequeue.PermEvidenceRead, true
	case "hypothesis":
		return casequeue.PermHypothesisRead, true
	case "finding":
		return casequeue.PermFindingRead, true
	default:
		return "", false
	}
}

func (a *StoreSourceAuthority) ResolveSourceIdentity(ctx context.Context, tenantRef, environmentRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	if a == nil || a.cases == nil || a.events == nil || ctx == nil || ctx.Err() != nil {
		return timeline.SourceOwnerIdentity{}, errors.New("source authority unavailable")
	}
	parts := strings.SplitN(sourceRef, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return timeline.SourceOwnerIdentity{}, errors.New("invalid canonical source reference")
	}
	c, caseOK := a.cases.GetCase(tenantRef, caseID)
	if !caseOK || c.EnvironmentRef != environmentRef {
		return timeline.SourceOwnerIdentity{}, errors.New("case unavailable")
	}
	prefix, id := parts[0], parts[1]
	switch prefix {
	case "event":
		sub := strings.SplitN(id, "@", 2)
		if len(sub) != 2 || sub[0] == "" || sub[1] == "" || !caseHasLinkedEvent(c, sub[0], sub[1]) {
			return timeline.SourceOwnerIdentity{}, errors.New("event not linked to case")
		}
		// INV-C05: Preserve exact composite (source@eventRef) identity so colliding EventRefs across
		// distinct telemetry sources never alias or bypass individual source revocation!
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "telemetry-event", ObjectID: sub[0] + "@" + sub[1],
			Tenant: tenantRef, Environment: environmentRef, CaseID: caseID,
		}, nil
	case "artifact":
		art, ok := a.cases.GetArtifact(tenantRef, id)
		if !ok || art.EnvironmentRef != environmentRef || art.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("artifact not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "artifact", ObjectID: art.ArtifactID,
			Tenant: art.TenantRef, Environment: art.EnvironmentRef, CaseID: art.CaseID,
		}, nil
	case "evidence":
		ev, ok := a.cases.GetEvidence(tenantRef, id)
		if !ok || ev.EnvironmentRef != environmentRef || ev.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("evidence not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "evidence", ObjectID: ev.EvidenceID,
			Tenant: ev.TenantRef, Environment: ev.EnvironmentRef, CaseID: ev.CaseID,
		}, nil
	case "hypothesis":
		h, ok := a.cases.GetHypothesis(tenantRef, id)
		if !ok || h.EnvironmentRef != environmentRef || h.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("hypothesis not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "hypothesis", ObjectID: h.HypothesisID,
			Tenant: h.TenantRef, Environment: h.EnvironmentRef, CaseID: h.CaseID,
		}, nil
	case "finding":
		f, ok := a.cases.GetFinding(tenantRef, id)
		if !ok || f.EnvironmentRef != environmentRef || f.CaseID != caseID {
			return timeline.SourceOwnerIdentity{}, errors.New("finding not found")
		}
		return timeline.SourceOwnerIdentity{
			Reference: sourceRef, Kind: "finding", ObjectID: f.FindingID,
			Tenant: f.TenantRef, Environment: f.EnvironmentRef, CaseID: f.CaseID,
		}, nil
	default:
		return timeline.SourceOwnerIdentity{}, errors.New("unsupported source kind")
	}
}

// AuthorizeSourceRead re-verifies tenant/env binding, canonical kind->permission mapping,
// unified per-actor source authority, scoped revocation, composite event identity, and live
// availability/freshness distinguishing "deny" vs "missing" (INV-C05 / INV-C09 / R-10).
func (a *StoreSourceAuthority) AuthorizeSourceRead(ctx context.Context, principal timeline.PrincipalIdentity, ident timeline.SourceOwnerIdentity, permission string) (string, error) {
	if a == nil || a.cases == nil || a.events == nil || ctx == nil || ctx.Err() != nil {
		return "deny", nil
	}
	if ident.Tenant != principal.TenantRef || ident.Environment != principal.EnvironmentRef {
		return "deny", nil
	}
	wantPerm, supported := expectedSourcePermission(ident.Kind)
	if !supported || permission != wantPerm || !principalHasPerm(principal.Permissions, wantPerm) {
		return "deny", nil
	}
	a.mu.RLock()
	revoked := a.revoked[scopedRevocationKey{tenant: ident.Tenant, env: ident.Environment, kind: ident.Kind, id: ident.ObjectID}]
	a.mu.RUnlock()
	if revoked {
		return "deny", nil
	}
	c, caseOK := a.cases.GetCase(ident.Tenant, ident.CaseID)
	if !caseOK || c.EnvironmentRef != ident.Environment {
		return "deny", nil
	}
	switch ident.Kind {
	case "telemetry-event":
		srcRef, evRef, hasSep := strings.Cut(ident.ObjectID, "@")
		if !hasSep && strings.HasPrefix(ident.Reference, "event:") {
			srcRef, evRef, hasSep = strings.Cut(strings.TrimPrefix(ident.Reference, "event:"), "@")
		}
		if !hasSep || srcRef == "" || evRef == "" {
			return "deny", nil
		}
		if a.isRevoked(ident.Tenant, ident.Environment, "telemetry-event", evRef) ||
			a.isRevoked(ident.Tenant, ident.Environment, "telemetry-source", srcRef) {
			return "deny", nil
		}
		if a.sourceAuth != nil && !a.sourceAuth.AuthorizeSource(ctx, principal.ActorRef, ident.Tenant, ident.Environment, srcRef) {
			return "deny", nil
		}
		if !caseHasLinkedEvent(c, srcRef, evRef) {
			return "deny", nil
		}
		if _, err := a.events.GetEvent(ctx, ident.Tenant, ident.Environment, srcRef, evRef); err != nil {
			if errors.Is(err, search.ErrTelemetryEventNotFound) {
				return "missing", nil
			}
			return "unknown", nil
		}
		fresh, found, fErr := a.events.GetSourceFreshness(ctx, ident.Tenant, ident.Environment, srcRef)
		if fErr != nil || !found {
			return "unknown", nil
		}
		if fresh.Status == search.FreshnessUnauthorized {
			return "deny", nil
		}
		if fresh.Status == search.FreshnessUnknown || (!fresh.ExpiresAt.IsZero() && !time.Now().UTC().Before(fresh.ExpiresAt.UTC())) {
			return "unknown", nil
		}
		if !fresh.Available || fresh.Status == search.FreshnessUnavailable || fresh.Status == search.FreshnessReadFailed {
			return "missing", nil
		}
		return "allow", nil
	case "artifact":
		art, ok := a.cases.GetArtifact(ident.Tenant, ident.ObjectID)
		if !ok || art.EnvironmentRef != ident.Environment || art.CaseID != ident.CaseID {
			return "deny", nil
		}
		if !a.isArtifactLineageTimelineAllowed(ctx, principal, art) {
			return "deny", nil
		}
		if art.State == casequeue.ArtifactRetired {
			return "missing", nil
		}
	case "evidence":
		ev, ok := a.cases.GetEvidence(ident.Tenant, ident.ObjectID)
		if !ok || ev.EnvironmentRef != ident.Environment || ev.CaseID != ident.CaseID {
			return "deny", nil
		}
		if !a.isEvidenceBackingTimelineAllowed(ctx, principal, ev) {
			return "deny", nil
		}
		if ev.State == casequeue.EvidenceUnavailable {
			return "missing", nil
		}
	case "hypothesis":
		h, ok := a.cases.GetHypothesis(ident.Tenant, ident.ObjectID)
		if !ok || h.EnvironmentRef != ident.Environment || h.CaseID != ident.CaseID {
			return "deny", nil
		}
	case "finding":
		f, ok := a.cases.GetFinding(ident.Tenant, ident.ObjectID)
		if !ok || f.EnvironmentRef != ident.Environment || f.CaseID != ident.CaseID {
			return "deny", nil
		}
	}
	return "allow", nil
}

func (a *StoreSourceAuthority) isArtifactLineageTimelineAllowed(ctx context.Context, principal timeline.PrincipalIdentity, art casequeue.ArtifactRecord) bool {
	seen := make(map[string]bool)
	cur := art
	for {
		if cur.ArtifactID == "" || seen[cur.ArtifactID] {
			return true
		}
		seen[cur.ArtifactID] = true
		if a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "artifact", cur.ArtifactID) {
			return false
		}
		if strings.HasPrefix(cur.Origin, "event:") {
			src, evRef, sep := strings.Cut(strings.TrimPrefix(cur.Origin, "event:"), "@")
			if sep && src != "" && evRef != "" {
				if !principalHasPerm(principal.Permissions, search.PermissionTelemetryRead) ||
					a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-source", src) ||
					a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-event", evRef) ||
					a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-event", src+"@"+evRef) {
					return false
				}
				if a.sourceAuth != nil && !a.sourceAuth.AuthorizeSource(ctx, principal.ActorRef, principal.TenantRef, principal.EnvironmentRef, src) {
					return false
				}
				if a.events != nil {
					if fr, ok, fErr := a.events.GetSourceFreshness(ctx, principal.TenantRef, principal.EnvironmentRef, src); fErr == nil && ok && fr.Status == search.FreshnessUnauthorized {
						return false
					}
				}
			}
		}
		if cur.SourceRef != "" && a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "artifact-source", cur.SourceRef) {
			return false
		}
		if cur.PromotedAttachment != "" && a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "attachment", cur.PromotedAttachment) {
			return false
		}
		if cur.OriginNoteRef != "" && a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "note", cur.OriginNoteRef) {
			return false
		}
		if cur.ParentArtifactID == "" {
			return true
		}
		parent, ok := a.cases.GetArtifact(principal.TenantRef, cur.ParentArtifactID)
		if !ok || parent.EnvironmentRef != principal.EnvironmentRef || parent.CaseID != cur.CaseID {
			return false
		}
		cur = parent
	}
}

func (a *StoreSourceAuthority) isEvidenceBackingTimelineAllowed(ctx context.Context, principal timeline.PrincipalIdentity, ev casequeue.EvidenceRecord) bool {
	switch ev.SourceKind {
	case "artifact":
		if !principalHasPerm(principal.Permissions, casequeue.PermArtifactRead) {
			return false
		}
		art, ok := a.cases.GetArtifact(principal.TenantRef, ev.SourceID)
		if !ok || art.EnvironmentRef != principal.EnvironmentRef || art.CaseID != ev.CaseID {
			return false
		}
		return a.isArtifactLineageTimelineAllowed(ctx, principal, art)
	case "telemetry-event":
		if !principalHasPerm(principal.Permissions, search.PermissionTelemetryRead) ||
			a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-event", ev.SourceID) {
			return false
		}
		if strings.HasPrefix(ev.Origin, "event:") {
			src, evRef, sep := strings.Cut(strings.TrimPrefix(ev.Origin, "event:"), "@")
			if sep && src != "" && evRef != "" {
				if a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-source", src) ||
					a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-event", evRef) ||
					a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "telemetry-event", src+"@"+evRef) {
					return false
				}
				if a.sourceAuth != nil && !a.sourceAuth.AuthorizeSource(ctx, principal.ActorRef, principal.TenantRef, principal.EnvironmentRef, src) {
					return false
				}
				if a.events != nil {
					if fr, ok, fErr := a.events.GetSourceFreshness(ctx, principal.TenantRef, principal.EnvironmentRef, src); fErr == nil && ok && fr.Status == search.FreshnessUnauthorized {
						return false
					}
				}
			}
		}
		return true
	case "result":
		return principalHasPerm(principal.Permissions, "perm.govern.result.read") &&
			!a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "result", ev.SourceID)
	case "document":
		return !a.isRevoked(principal.TenantRef, principal.EnvironmentRef, "document", ev.SourceID)
	default:
		return false
	}
}

func (a *StoreSourceAuthority) isRevoked(tenantRef, envRef, kind, id string) bool {
	if a == nil {
		return true
	}
	a.mu.RLock()
	rev := a.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: id}]
	a.mu.RUnlock()
	return rev
}

// RegisteredExternalSource represents an owner-verified external "result" or "document" source
// registered in the workspace for CAP-INV-107 Evidence creation and qualification.
type RegisteredExternalSource struct {
	TenantRef      string
	EnvironmentRef string
	CaseID         string
	Kind           string // "result" or "document"
	ID             string
	Available      bool
}

// WorkspaceEvidenceSourceResolver resolves and authorizes non-artifact Evidence sources
// ("telemetry-event", "result", "document") live against TelemetryStore, CaseStore, unified
// per-actor source authority, and explicit registries (CAP-INV-107 / INV-C05).
type WorkspaceEvidenceSourceResolver struct {
	events     search.TelemetryEventStore
	cases      *casequeue.InvestigateCaseStore
	srcAuth    *StoreSourceAuthority
	sourceAuth hunt.SourceReadAuthorizer
	mu         sync.RWMutex
	external   map[scopedRevocationKey]RegisteredExternalSource
}

func NewWorkspaceEvidenceSourceResolver(events search.TelemetryEventStore, cases *casequeue.InvestigateCaseStore, srcAuth *StoreSourceAuthority) *WorkspaceEvidenceSourceResolver {
	return &WorkspaceEvidenceSourceResolver{
		events:   events,
		cases:    cases,
		srcAuth:  srcAuth,
		external: make(map[scopedRevocationKey]RegisteredExternalSource),
	}
}

// WithSourceAuthorizer wires the unified canonical per-actor telemetry source authorizer (INV-C05).
func (r *WorkspaceEvidenceSourceResolver) WithSourceAuthorizer(auth hunt.SourceReadAuthorizer) *WorkspaceEvidenceSourceResolver {
	if r != nil && auth != nil {
		r.sourceAuth = auth
	}
	return r
}

func (r *WorkspaceEvidenceSourceResolver) RegisterExternalSource(src RegisteredExternalSource) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.external[scopedRevocationKey{tenant: src.TenantRef, env: src.EnvironmentRef, kind: src.Kind, id: src.ID}] = src
	r.mu.Unlock()
}

func hasCallerPerm(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}

func (r *WorkspaceEvidenceSourceResolver) ResolveEvidenceSource(ctx context.Context, caller casequeue.CallerContext, caseID, sourceKind, sourceID, origin string) (casequeue.ResolvedEvidenceSource, error) {
	if r == nil || r.cases == nil || r.events == nil || ctx == nil || ctx.Err() != nil {
		return casequeue.ResolvedEvidenceSource{}, nil
	}
	if r.srcAuth != nil && r.srcAuth.isRevoked(caller.TenantRef, caller.EnvironmentRef, sourceKind, sourceID) {
		return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
	}
	switch sourceKind {
	case "telemetry-event":
		if !hasCallerPerm(caller.Permissions, search.PermissionTelemetryRead) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		rest, ok := strings.CutPrefix(origin, "event:")
		srcRef, evID, sep := strings.Cut(rest, "@")
		if !ok || !sep || evID != sourceID || srcRef == "" {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		if r.srcAuth != nil && (r.srcAuth.isRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", srcRef+"@"+sourceID) ||
			r.srcAuth.isRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", srcRef)) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		if r.sourceAuth != nil && !r.sourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, srcRef) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		c, cOK := r.cases.GetCase(caller.TenantRef, caseID)
		if !cOK || c.EnvironmentRef != caller.EnvironmentRef || !caseHasLinkedEvent(c, srcRef, sourceID) {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		if _, err := r.events.GetEvent(ctx, caller.TenantRef, caller.EnvironmentRef, srcRef, sourceID); err != nil {
			if errors.Is(err, search.ErrTelemetryEventNotFound) {
				return casequeue.ResolvedEvidenceSource{}, nil
			}
			return casequeue.ResolvedEvidenceSource{}, err
		}
		// INV-C05: Freshness errors or unknown freshness NEVER silently assume Available=true!
		fresh, found, fErr := r.events.GetSourceFreshness(ctx, caller.TenantRef, caller.EnvironmentRef, srcRef)
		if fErr != nil {
			return casequeue.ResolvedEvidenceSource{}, fErr
		}
		if found && fresh.Status == search.FreshnessUnauthorized {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		available := isFreshnessRecordLiveAvailable(fresh, found, nil, time.Now().UTC())
		return casequeue.ResolvedEvidenceSource{
			Exists: true, Allowed: true, Available: available,
			TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID,
		}, nil
	case "result", "document":
		wantPerm := casequeue.PermEvidenceRead
		if sourceKind == "result" {
			wantPerm = "perm.govern.result.read"
		}
		if !hasCallerPerm(caller.Permissions, wantPerm) {
			return casequeue.ResolvedEvidenceSource{Exists: true, Allowed: false, TenantRef: caller.TenantRef, EnvironmentRef: caller.EnvironmentRef, CaseID: caseID}, nil
		}
		r.mu.RLock()
		ext, ok := r.external[scopedRevocationKey{tenant: caller.TenantRef, env: caller.EnvironmentRef, kind: sourceKind, id: sourceID}]
		r.mu.RUnlock()
		if !ok || (ext.CaseID != "" && ext.CaseID != caseID) {
			return casequeue.ResolvedEvidenceSource{}, nil
		}
		return casequeue.ResolvedEvidenceSource{
			Exists: true, Allowed: true, Available: ext.Available,
			TenantRef: ext.TenantRef, EnvironmentRef: ext.EnvironmentRef, CaseID: ext.CaseID,
		}, nil
	default:
		return casequeue.ResolvedEvidenceSource{}, nil
	}
}

// WorkspaceReferenceResolver wires Hunt Management ReferenceOwnerResolver to live SearchJobStore,
// SavedQueryAssetService (enforcing real sharing ACLs + historical versions), QueryExecutionStore,
// InvestigateCaseStore, IncidentReadPort, and unified per-actor source authority (INV-C01 / INV-C02 / INV-C05).
type WorkspaceReferenceResolver struct {
	jobs        search.SearchJobStore
	execs       search.QueryExecutionStore
	assets      savedquery.SavedQueryAssetStore
	queryAssets *savedquery.SavedQueryAssetService
	cases       *casequeue.InvestigateCaseStore
	caseAuth    *StoreCaseAuthority
	srcAuth     *StoreSourceAuthority
	incidents   casequeue.IncidentReadPort
	sourceAuth  hunt.SourceReadAuthorizer
	now         func() time.Time
	mu          sync.RWMutex
	revoked     map[scopedRevocationKey]bool
}

func NewWorkspaceReferenceResolver(jobs search.SearchJobStore, assets savedquery.SavedQueryAssetStore, cases *casequeue.InvestigateCaseStore) *WorkspaceReferenceResolver {
	return &WorkspaceReferenceResolver{
		jobs:    jobs,
		assets:  assets,
		cases:   cases,
		now:     func() time.Time { return time.Now().UTC() },
		revoked: make(map[scopedRevocationKey]bool),
	}
}

func (r *WorkspaceReferenceResolver) WithExecutionStore(execs search.QueryExecutionStore) *WorkspaceReferenceResolver {
	if r != nil {
		r.execs = execs
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithQueryAssetService(svc *savedquery.SavedQueryAssetService) *WorkspaceReferenceResolver {
	if r != nil {
		r.queryAssets = svc
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithSourceAuthorizer(auth hunt.SourceReadAuthorizer) *WorkspaceReferenceResolver {
	if r != nil && auth != nil {
		r.sourceAuth = auth
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithIncidentPort(inc casequeue.IncidentReadPort) *WorkspaceReferenceResolver {
	if r != nil {
		r.incidents = inc
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithClock(fn func() time.Time) *WorkspaceReferenceResolver {
	if r != nil && fn != nil {
		r.now = fn
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithCaseAuthority(auth *StoreCaseAuthority) *WorkspaceReferenceResolver {
	if r != nil {
		r.caseAuth = auth
	}
	return r
}

func (r *WorkspaceReferenceResolver) WithSourceAuthority(auth *StoreSourceAuthority) *WorkspaceReferenceResolver {
	if r != nil {
		r.srcAuth = auth
	}
	return r
}

func (r *WorkspaceReferenceResolver) IsReferenceRevoked(tenantRef, envRef, kind, id string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	rev := r.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: kind, id: id}]
	r.mu.RUnlock()
	return rev
}

func (r *WorkspaceReferenceResolver) RevokeReference(tenantRef, envRef string, kind hunt.ReferenceKind, id string) {
	r.mu.Lock()
	r.revoked[scopedRevocationKey{tenant: tenantRef, env: envRef, kind: string(kind), id: id}] = true
	r.mu.Unlock()
}

func (r *WorkspaceReferenceResolver) isSavedQueryRevoked(tenantRef, envRef, idOrQueryRef string) bool {
	if r == nil || idOrQueryRef == "" {
		return false
	}
	if r.IsReferenceRevoked(tenantRef, envRef, string(hunt.ReferenceQuery), idOrQueryRef) ||
		r.IsReferenceRevoked(tenantRef, envRef, "saved-query", idOrQueryRef) {
		return true
	}
	if r.srcAuth != nil && (r.srcAuth.IsObjectRevoked(tenantRef, envRef, "saved-query", idOrQueryRef) ||
		r.srcAuth.IsObjectRevoked(tenantRef, envRef, "query", idOrQueryRef)) {
		return true
	}
	return false
}

func (r *WorkspaceReferenceResolver) ResolveReference(ctx context.Context, req hunt.ReferenceResolutionRequest) (hunt.ResolvedReference, error) {
	if r == nil || ctx == nil || ctx.Err() != nil {
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
	r.mu.RLock()
	revoked := r.revoked[scopedRevocationKey{tenant: req.TenantRef, env: req.EnvironmentRef, kind: string(req.Kind), id: req.ID}]
	r.mu.RUnlock()
	if revoked {
		return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
	}
	if r.srcAuth != nil {
		if r.srcAuth.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, string(req.Kind), req.ID) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		if req.Kind == hunt.ReferenceQuery && r.srcAuth.IsObjectRevoked(req.TenantRef, req.EnvironmentRef, "saved-query", req.ID) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
	}
	if req.Kind == hunt.ReferenceCase && r.caseAuth != nil && r.caseAuth.IsRevoked(req.TenantRef, req.EnvironmentRef, req.ID) {
		return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
	}
	// INV-C02: Authenticated caller context is mandatory and must match the requested tenant/env scope.
	if req.Caller == nil || !validWorkbenchRef(req.Caller.PrincipalID) {
		return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
	}
	caller := req.Caller
	if caller.ActiveTenantRef != req.TenantRef || !principalHasPerm(caller.AuthorizedTenants, req.TenantRef) {
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
	if req.EnvironmentRef != "" && (caller.ActiveEnvironmentRef != req.EnvironmentRef || !principalHasPerm(caller.AuthorizedEnvironments, req.EnvironmentRef)) {
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
	switch req.Kind {
	case hunt.ReferenceSearchJob:
		if !principalHasPerm(caller.Permissions, hunt.PermissionSearchJobRead) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		job, err := r.jobs.Get(ctx, req.TenantRef, req.ID)
		if err != nil {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		if len(job.Provenance.Sources) == 0 {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		if r.sourceAuth != nil {
			for _, src := range job.Provenance.Sources {
				if !r.sourceAuth.AuthorizeSource(ctx, caller.PrincipalID, job.Provenance.TenantRef, job.Provenance.EnvironmentRef, src) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
			}
		}
		// P1-02 / INV-C02: Search Jobs derived from a Saved Query Asset MUST enforce live Saved Query ACLs
		// so private/team Saved Query Jobs cannot be promoted or returned to unauthorized peers!
		if r.queryAssets != nil && (job.Provenance.SavedAssetID != "" || job.Provenance.QueryRef != "") {
			sqaCaller := savedquery.CallerContext{
				PrincipalID:            caller.PrincipalID,
				ActiveTenantRef:        caller.ActiveTenantRef,
				AuthorizedTenants:      caller.AuthorizedTenants,
				ActiveEnvironmentRef:   caller.ActiveEnvironmentRef,
				AuthorizedEnvironments: caller.AuthorizedEnvironments,
				Teams:                  caller.Teams,
				Permissions:            caller.Permissions,
			}
			if job.Provenance.SavedAssetID != "" {
				if r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, job.Provenance.SavedAssetID) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
				rec, aCode := r.queryAssets.Get(ctx, sqaCaller, req.TenantRef, job.Provenance.SavedAssetID)
				if aCode != savedquery.ErrorNone || rec == nil ||
					r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, rec.AssetID) ||
					r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, rec.QueryRef) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
			} else if job.Provenance.QueryRef != "" {
				if r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, job.Provenance.QueryRef) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
				latest, _, qCode := r.queryAssets.ResolveAuthorizedByQueryRef(ctx, sqaCaller, req.TenantRef, job.Provenance.EnvironmentRef, job.Provenance.QueryRef, job.Provenance.QueryVersion)
				if qCode != savedquery.ErrorNone && qCode != savedquery.ErrorAssetNotFound {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
				if qCode == savedquery.ErrorNone && latest != nil &&
					(r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, latest.AssetID) ||
						r.isSavedQueryRevoked(req.TenantRef, job.Provenance.EnvironmentRef, latest.QueryRef)) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
			}
		}
		state := hunt.ReferenceUnavailable
		switch job.State {
		case search.JobCompleted:
			state = hunt.ReferenceAvailable
		case search.JobPartial:
			state = hunt.ReferencePartial
		}
		if (state == hunt.ReferenceAvailable || state == hunt.ReferencePartial) && r.execs != nil && job.RunID != "" {
			execRec, execErr := r.execs.GetExecution(ctx, req.TenantRef, job.RunID)
			if execErr != nil || search.ValidateExecutionBinding(job, execRec) != nil {
				state = hunt.ReferenceStale
			} else if !execRec.ExpiresAt.IsZero() && !r.now().Before(execRec.ExpiresAt.UTC()) {
				state = hunt.ReferenceStale
			} else {
				for _, fr := range execRec.SourceFreshness {
					if fr.Status == search.FreshnessUnauthorized {
						return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
					}
					if fr.Stale || !fr.Available ||
						fr.Status == search.FreshnessStale ||
						fr.Status == search.FreshnessUnknown ||
						fr.Status == search.FreshnessUnavailable ||
						fr.Status == search.FreshnessReadFailed {
						state = hunt.ReferenceStale
					}
				}
			}
		}
		// INV-C01: Return complete canonical Search Job provenance (QueryRef, Version, ProvenanceRef=RunID).
		return hunt.ResolvedReference{
			Exists:         true,
			Allowed:        true,
			TenantRef:      job.Provenance.TenantRef,
			EnvironmentRef: job.Provenance.EnvironmentRef,
			QueryRef:       job.Provenance.QueryRef,
			Version:        job.Provenance.QueryVersion,
			ProvenanceRef:  job.RunID,
			State:          state,
		}, nil
	case hunt.ReferenceQuery:
		if !principalHasPerm(caller.Permissions, savedquery.PermissionQueryRead) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		// 1. Canonical Saved Query Asset owner enforcement (INV-C02: private/team/tenant ACL + historical version!).
		if r.queryAssets != nil {
			sqaCaller := savedquery.CallerContext{
				PrincipalID:            caller.PrincipalID,
				ActiveTenantRef:        caller.ActiveTenantRef,
				AuthorizedTenants:      caller.AuthorizedTenants,
				ActiveEnvironmentRef:   caller.ActiveEnvironmentRef,
				AuthorizedEnvironments: caller.AuthorizedEnvironments,
				Teams:                  caller.Teams,
				Permissions:            caller.Permissions,
			}
			latest, verRec, code := r.queryAssets.ResolveAuthorizedByQueryRef(ctx, sqaCaller, req.TenantRef, req.EnvironmentRef, req.ID, req.Version)
			switch code {
			case savedquery.ErrorNone:
				// P1-2: Enforce live revocation on BOTH canonical AssetID and QueryRef!
				if r.isSavedQueryRevoked(req.TenantRef, req.EnvironmentRef, latest.AssetID) ||
					r.isSavedQueryRevoked(req.TenantRef, req.EnvironmentRef, latest.QueryRef) {
					return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
				}
				state := hunt.ReferenceAvailable
				switch latest.LifecycleState {
				case savedquery.LifecycleIncompatible, savedquery.LifecycleArchived:
					state = hunt.ReferenceUnavailable
				case savedquery.LifecycleDeprecated, savedquery.LifecycleSuperseded:
					state = hunt.ReferenceStale
				}
				return hunt.ResolvedReference{
					Exists:         true,
					Allowed:        true,
					TenantRef:      latest.TenantRef,
					EnvironmentRef: latest.EnvironmentRef,
					QueryRef:       latest.QueryRef,
					Version:        verRec.QueryVersion,
					ProvenanceRef:  latest.AssetID,
					State:          state,
				}, nil
			case savedquery.ErrorAssetAccessDenied, savedquery.ErrorCrossTenant, savedquery.ErrorUnauthorizedEnvironment:
				// Never fall through on ACL denial: Hunt MUST NOT bypass private/team Saved Query ACLs!
				return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
			case savedquery.ErrorAssetNotFound:
				// Continue to ad-hoc Search Job query resolution below!
			default:
				return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
			}
		}
		// 2. Canonical ad-hoc Query resolution via SearchJobStore provenance (INV-C01).
		if r.jobs != nil && principalHasPerm(caller.Permissions, hunt.PermissionSearchJobRead) {
			jobs, jErr := r.jobs.ListByTenant(ctx, req.TenantRef)
			if jErr == nil {
				for _, job := range jobs {
					if job.Provenance.SavedAssetID != "" {
						continue
					}
					if job.Provenance.QueryRef != req.ID {
						continue
					}
					if req.EnvironmentRef != "" && job.Provenance.EnvironmentRef != req.EnvironmentRef {
						continue
					}
					if req.Version != "" && job.Provenance.QueryVersion != req.Version {
						continue
					}
					if r.sourceAuth != nil {
						allSrcOK := len(job.Provenance.Sources) > 0
						for _, src := range job.Provenance.Sources {
							if !r.sourceAuth.AuthorizeSource(ctx, caller.PrincipalID, job.Provenance.TenantRef, job.Provenance.EnvironmentRef, src) {
								allSrcOK = false
								break
							}
						}
						if !allSrcOK {
							return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
						}
					}
					return hunt.ResolvedReference{
						Exists:         true,
						Allowed:        true,
						TenantRef:      job.Provenance.TenantRef,
						EnvironmentRef: job.Provenance.EnvironmentRef,
						QueryRef:       job.Provenance.QueryRef,
						Version:        job.Provenance.QueryVersion,
						ProvenanceRef:  job.ID,
						State:          hunt.ReferenceAvailable,
					}, nil
				}
			}
		}
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	case hunt.ReferenceHypothesis:
		if !principalHasPerm(caller.Permissions, casequeue.PermHypothesisRead) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		h, ok := r.cases.GetHypothesis(req.TenantRef, req.ID)
		if !ok {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		if r.caseAuth != nil && r.caseAuth.IsRevoked(req.TenantRef, req.EnvironmentRef, h.CaseID) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: h.TenantRef,
			EnvironmentRef: h.EnvironmentRef, State: hunt.ReferenceAvailable,
		}, nil
	case hunt.ReferenceCase:
		if !principalHasPerm(caller.Permissions, casequeue.PermCaseRead) {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		c, ok := r.cases.GetCase(req.TenantRef, req.ID)
		if !ok {
			return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: c.TenantRef,
			EnvironmentRef: c.EnvironmentRef, State: hunt.ReferenceAvailable,
		}, nil
	case hunt.ReferenceIncident:
		if !principalHasPerm(caller.Permissions, casequeue.PermIncidentRead) || r.incidents == nil {
			return hunt.ResolvedReference{Exists: true, Allowed: false}, nil
		}
		incCtx := WithCommandIncidentPrincipal(ctx, caller.PrincipalID)
		ri, err := r.incidents.ResolveIncidentReadOnly(incCtx, req.TenantRef, req.EnvironmentRef, req.ID)
		if err != nil {
			return hunt.ResolvedReference{}, err
		}
		if !ri.Exists || !ri.Allowed {
			return hunt.ResolvedReference{Exists: ri.Exists, Allowed: false}, nil
		}
		return hunt.ResolvedReference{
			Exists: true, Allowed: true, TenantRef: ri.TenantRef,
			EnvironmentRef: ri.EnvironmentRef, State: hunt.ReferenceAvailable,
		}, nil
	default:
		return hunt.ResolvedReference{Exists: false, Allowed: false}, nil
	}
}

// WorkspaceHandoffVerifier implements casequeue.CaseHandoffVerifierPort by verifying every
// Hunt promotion, Event Search link, Event Inspection link, Artifact proposal, and Evidence
// candidate against its durable server-side handoff store, SHA-256 payload digest, expiry TTL,
// canonical SearchJob/Query/Telemetry owners, and live per-actor permissions (INV-C03).
type WorkspaceHandoffVerifier struct {
	ws  *InvestigateWorkspace
	now func() time.Time
}

func NewWorkspaceHandoffVerifier(ws *InvestigateWorkspace) *WorkspaceHandoffVerifier {
	return &WorkspaceHandoffVerifier{
		ws:  ws,
		now: func() time.Time { return time.Now().UTC() },
	}
}

func (v *WorkspaceHandoffVerifier) WithClock(fn func() time.Time) *WorkspaceHandoffVerifier {
	if v != nil && fn != nil {
		v.now = fn
	}
	return v
}

func (v *WorkspaceHandoffVerifier) VerifyHuntPromotion(ctx context.Context, caller casequeue.CallerContext, pkg *hunt.CasePromotionPackage) (*hunt.CasePromotionPackage, error) {
	if v == nil || v.ws == nil || pkg == nil || ctx == nil || ctx.Err() != nil {
		return nil, casequeue.ErrUnauthorized
	}
	stored, err := v.ws.HuntStore.GetPromotion(ctx, caller.TenantRef, pkg.PromotionID)
	if err != nil || stored == nil {
		return nil, casequeue.ErrUnauthorized
	}
	if stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef {
		return nil, casequeue.ErrUnauthorized
	}
	storedDigest := hunt.ComputeCasePromotionDigest(stored)
	if stored.PayloadDigest == "" || stored.PayloadDigest != storedDigest ||
		hunt.ComputeCasePromotionDigest(pkg) != storedDigest {
		return nil, casequeue.ErrUnauthorized
	}
	now := v.now().UTC()
	if stored.ExpiresAt.IsZero() || !now.Before(stored.ExpiresAt.UTC()) {
		return nil, casequeue.ErrConflict
	}
	hRec, hErr := v.ws.HuntStore.Get(ctx, caller.TenantRef, stored.SourceHuntID)
	if hErr != nil || hRec.EnvironmentRef != caller.EnvironmentRef {
		return nil, casequeue.ErrUnauthorized
	}
	if v.ws.SourceAuthority != nil && v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "hunt", stored.SourceHuntID) {
		return nil, casequeue.ErrUnauthorized
	}
	// P1-03: Enforce exact Hunt revision & active/non-archived state so stale/archived Hunt promotions fail closed!
	if stored.SourceHuntRevision == 0 || hRec.Revision != stored.SourceHuntRevision || hRec.State == hunt.HuntStateArchived {
		return nil, casequeue.ErrConflict
	}
	huntCaller := hunt.CallerContext{
		PrincipalID:            caller.ActorRef,
		ActiveTenantRef:        caller.TenantRef,
		AuthorizedTenants:      caller.AuthorizedTenants,
		ActiveEnvironmentRef:   caller.EnvironmentRef,
		AuthorizedEnvironments: caller.AuthorizedEnvironments,
		Teams:                  caller.Teams,
		Permissions:            caller.Permissions,
	}
	for _, ref := range stored.SelectedReferences {
		res, rErr := v.ws.RefResolver.ResolveReference(ctx, hunt.ReferenceResolutionRequest{
			Kind:           ref.Kind,
			ID:             ref.ID,
			Version:        ref.Version,
			TenantRef:      caller.TenantRef,
			EnvironmentRef: caller.EnvironmentRef,
			CorrelationID:  caller.CorrelationID,
			Caller:         &huntCaller,
		})
		if rErr != nil || !res.Exists || !res.Allowed || res.TenantRef != caller.TenantRef ||
			(res.EnvironmentRef != "" && res.EnvironmentRef != caller.EnvironmentRef) {
			return nil, casequeue.ErrUnauthorized
		}
		if ref.Kind == hunt.ReferenceSearchJob {
			job, jErr := v.ws.JobStore.Get(ctx, caller.TenantRef, ref.ID)
			if jErr != nil || job.Provenance.EnvironmentRef != caller.EnvironmentRef {
				return nil, casequeue.ErrUnauthorized
			}
			if v.ws.ExecutionStore == nil {
				return nil, casequeue.ErrUnauthorized
			}
			execRec, eErr := v.ws.ExecutionStore.GetExecution(ctx, caller.TenantRef, job.RunID)
			if eErr != nil || search.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
				return nil, casequeue.ErrConflict
			}
		}
	}
	for _, ev := range stored.SelectedEvents {
		if !hasCallerPerm(caller.Permissions, search.PermissionTelemetryRead) || !hasCallerPerm(caller.Permissions, search.PermissionSearchJobRead) {
			return nil, casequeue.ErrUnauthorized
		}
		if v.ws.SourceAuth != nil && !v.ws.SourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, ev.SourceRef) {
			return nil, casequeue.ErrUnauthorized
		}
		if v.ws.SourceAuthority != nil && (v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", ev.SourceRef) ||
			v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", ev.EventRef) ||
			v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", ev.SourceRef+"@"+ev.EventRef)) {
			return nil, casequeue.ErrUnauthorized
		}
		if ev.JobID != "" {
			job, jErr := v.ws.JobStore.Get(ctx, caller.TenantRef, ev.JobID)
			if jErr != nil || job.Provenance.EnvironmentRef != caller.EnvironmentRef || (ev.RunID != "" && job.RunID != ev.RunID) {
				return nil, casequeue.ErrUnauthorized
			}
			if v.ws.ExecutionStore == nil {
				return nil, casequeue.ErrUnauthorized
			}
			execRec, eErr := v.ws.ExecutionStore.GetExecution(ctx, caller.TenantRef, job.RunID)
			if eErr != nil || search.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
				return nil, casequeue.ErrConflict
			}
			foundInJob := false
			for _, rr := range job.ResultRefs {
				if rr.Source == ev.SourceRef && rr.Ref == ev.EventRef {
					foundInJob = true
					break
				}
			}
			if !foundInJob {
				return nil, casequeue.ErrUnauthorized
			}
		}
		if _, eErr := v.ws.TelemetryStore.GetEvent(ctx, caller.TenantRef, caller.EnvironmentRef, ev.SourceRef, ev.EventRef); eErr != nil {
			return nil, casequeue.ErrUnauthorized
		}
	}
	return stored.Clone(), nil
}

func (v *WorkspaceHandoffVerifier) VerifyEventSearchLink(ctx context.Context, caller casequeue.CallerContext, draft *search.CaseResultLinkDraft) (*search.CaseResultLinkDraft, error) {
	if v == nil || v.ws == nil || draft == nil || ctx == nil || ctx.Err() != nil {
		return nil, casequeue.ErrUnauthorized
	}
	if !hasCallerPerm(caller.Permissions, search.PermissionSearchJobRead) || !hasCallerPerm(caller.Permissions, search.PermissionTelemetryRead) {
		return nil, casequeue.ErrUnauthorized
	}
	stored, err := v.ws.SearchHandoffStore.GetDraft(ctx, caller.TenantRef, draft.DraftID)
	if err != nil {
		return nil, casequeue.ErrUnauthorized
	}
	if stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef || stored.CaseRef != draft.CaseRef {
		return nil, casequeue.ErrUnauthorized
	}
	storedDigest := search.ComputeCaseResultLinkDigest(stored)
	if stored.PayloadDigest == "" || stored.PayloadDigest != storedDigest ||
		search.ComputeCaseResultLinkDigest(*draft) != storedDigest {
		return nil, casequeue.ErrUnauthorized
	}
	now := v.now().UTC()
	if stored.ExpiresAt.IsZero() || !now.Before(stored.ExpiresAt.UTC()) {
		return nil, casequeue.ErrConflict
	}
	job, jErr := v.ws.JobStore.Get(ctx, caller.TenantRef, stored.JobID)
	if jErr != nil || job.RunID != stored.RunID || job.Provenance.EnvironmentRef != caller.EnvironmentRef ||
		(stored.QueryVersion != "" && job.Provenance.QueryVersion != stored.QueryVersion) {
		return nil, casequeue.ErrUnauthorized
	}
	if v.ws.ExecutionStore == nil {
		return nil, casequeue.ErrUnauthorized
	}
	execRec, eErr := v.ws.ExecutionStore.GetExecution(ctx, caller.TenantRef, job.RunID)
	if eErr != nil || search.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
		return nil, casequeue.ErrConflict
	}
	for _, rr := range stored.SelectedResults {
		if v.ws.SourceAuth != nil && !v.ws.SourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, rr.Source) {
			return nil, casequeue.ErrUnauthorized
		}
		if v.ws.SourceAuthority != nil && (v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", rr.Source) ||
			v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", rr.Ref) ||
			v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", rr.Source+"@"+rr.Ref)) {
			return nil, casequeue.ErrUnauthorized
		}
		found := false
		for _, jrr := range job.ResultRefs {
			if jrr.Source == rr.Source && jrr.Ref == rr.Ref {
				found = true
				break
			}
		}
		if !found {
			return nil, casequeue.ErrUnauthorized
		}
		if _, eErr := v.ws.TelemetryStore.GetEvent(ctx, caller.TenantRef, caller.EnvironmentRef, rr.Source, rr.Ref); eErr != nil {
			return nil, casequeue.ErrUnauthorized
		}
	}
	cp := stored
	cp.SelectedResults = append([]search.ResultReference(nil), stored.SelectedResults...)
	return &cp, nil
}

func (v *WorkspaceHandoffVerifier) verifyInspectionOrigin(ctx context.Context, caller casequeue.CallerContext, jobID, runID, sourceRef, eventRef string, expiresAt time.Time) error {
	if !hasCallerPerm(caller.Permissions, search.PermissionTelemetryRead) || !hasCallerPerm(caller.Permissions, search.PermissionSearchJobRead) {
		return casequeue.ErrUnauthorized
	}
	now := v.now().UTC()
	if expiresAt.IsZero() || !now.Before(expiresAt.UTC()) {
		return casequeue.ErrConflict
	}
	if v.ws.SourceAuth != nil && !v.ws.SourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, sourceRef) {
		return casequeue.ErrUnauthorized
	}
	if v.ws.SourceAuthority != nil && (v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", sourceRef) ||
		v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", eventRef) ||
		v.ws.SourceAuthority.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", sourceRef+"@"+eventRef)) {
		return casequeue.ErrUnauthorized
	}
	if jobID != "" {
		job, jErr := v.ws.JobStore.Get(ctx, caller.TenantRef, jobID)
		if jErr != nil || job.Provenance.EnvironmentRef != caller.EnvironmentRef || (runID != "" && job.RunID != runID) {
			return casequeue.ErrUnauthorized
		}
		if v.ws.ExecutionStore == nil {
			return casequeue.ErrUnauthorized
		}
		execRec, eErr := v.ws.ExecutionStore.GetExecution(ctx, caller.TenantRef, job.RunID)
		if eErr != nil || search.ValidateExecutionBinding(job, execRec) != nil || execRec.ExpiresAt.IsZero() || !now.Before(execRec.ExpiresAt.UTC()) {
			return casequeue.ErrConflict
		}
		found := false
		for _, rr := range job.ResultRefs {
			if rr.Source == sourceRef && rr.Ref == eventRef {
				found = true
				break
			}
		}
		if !found {
			return casequeue.ErrUnauthorized
		}
	}
	if _, eErr := v.ws.TelemetryStore.GetEvent(ctx, caller.TenantRef, caller.EnvironmentRef, sourceRef, eventRef); eErr != nil {
		return casequeue.ErrUnauthorized
	}
	return nil
}

func (v *WorkspaceHandoffVerifier) VerifyEventInspectionLink(ctx context.Context, caller casequeue.CallerContext, draft *inspection.CaseEventLinkDraft) (*inspection.CaseEventLinkDraft, error) {
	if v == nil || v.ws == nil || draft == nil || ctx == nil || ctx.Err() != nil {
		return nil, casequeue.ErrUnauthorized
	}
	stored, err := v.ws.InspectionHandoffStore.GetCaseLinkDraft(ctx, caller.TenantRef, draft.DraftID)
	if err != nil || stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef || stored.CaseRef != draft.CaseRef {
		return nil, casequeue.ErrUnauthorized
	}
	storedDigest := inspection.ComputeCaseEventLinkDigest(stored)
	if stored.PayloadDigest == "" || stored.PayloadDigest != storedDigest ||
		inspection.ComputeCaseEventLinkDigest(*draft) != storedDigest {
		return nil, casequeue.ErrUnauthorized
	}
	if err := v.verifyInspectionOrigin(ctx, caller, stored.JobID, stored.RunID, stored.SourceRef, stored.EventRef, stored.ExpiresAt); err != nil {
		return nil, err
	}
	cp := stored
	return &cp, nil
}

func (v *WorkspaceHandoffVerifier) VerifyArtifactProposal(ctx context.Context, caller casequeue.CallerContext, draft *inspection.ArtifactProposalDraft) (*inspection.ArtifactProposalDraft, error) {
	if v == nil || v.ws == nil || draft == nil || ctx == nil || ctx.Err() != nil {
		return nil, casequeue.ErrUnauthorized
	}
	stored, err := v.ws.InspectionHandoffStore.GetArtifactProposalDraft(ctx, caller.TenantRef, draft.DraftID)
	if err != nil || stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef || stored.CaseRef != draft.CaseRef {
		return nil, casequeue.ErrUnauthorized
	}
	storedDigest := inspection.ComputeArtifactProposalDigest(stored)
	if stored.PayloadDigest == "" || stored.PayloadDigest != storedDigest ||
		inspection.ComputeArtifactProposalDigest(*draft) != storedDigest {
		return nil, casequeue.ErrUnauthorized
	}
	if err := v.verifyInspectionOrigin(ctx, caller, stored.JobID, stored.RunID, stored.SourceRef, stored.EventRef, stored.ExpiresAt); err != nil {
		return nil, err
	}
	cp := stored
	return &cp, nil
}

func (v *WorkspaceHandoffVerifier) VerifyEvidenceCandidate(ctx context.Context, caller casequeue.CallerContext, draft *inspection.EvidenceCandidateDraft) (*inspection.EvidenceCandidateDraft, error) {
	if v == nil || v.ws == nil || draft == nil || ctx == nil || ctx.Err() != nil {
		return nil, casequeue.ErrUnauthorized
	}
	stored, err := v.ws.InspectionHandoffStore.GetEvidenceCandidateDraft(ctx, caller.TenantRef, draft.DraftID)
	if err != nil || stored.TenantRef != caller.TenantRef || stored.EnvironmentRef != caller.EnvironmentRef || stored.CaseRef != draft.CaseRef {
		return nil, casequeue.ErrUnauthorized
	}
	storedDigest := inspection.ComputeEvidenceCandidateDigest(stored)
	if stored.PayloadDigest == "" || stored.PayloadDigest != storedDigest ||
		inspection.ComputeEvidenceCandidateDigest(*draft) != storedDigest {
		return nil, casequeue.ErrUnauthorized
	}
	if err := v.verifyInspectionOrigin(ctx, caller, stored.JobID, stored.RunID, stored.SourceRef, stored.EventRef, stored.ExpiresAt); err != nil {
		return nil, err
	}
	cp := stored
	return &cp, nil
}

// WorkspaceObjectAuthorizer implements casequeue.ObjectAuthorizerPort unifying CaseAuthority,
// SourceAuthority, SourceAuth, RefResolver, and IncidentReadPort without re-entering CaseStore locks (F01/F02).
type WorkspaceObjectAuthorizer struct {
	caseAuth   *StoreCaseAuthority
	srcAuth    *StoreSourceAuthority
	sourceAuth hunt.SourceReadAuthorizer
	refRes     *WorkspaceReferenceResolver
	incidents  casequeue.IncidentReadPort
}

func NewWorkspaceObjectAuthorizer(
	caseAuth *StoreCaseAuthority,
	srcAuth *StoreSourceAuthority,
	sourceAuth hunt.SourceReadAuthorizer,
	refRes *WorkspaceReferenceResolver,
	incidents casequeue.IncidentReadPort,
) *WorkspaceObjectAuthorizer {
	return &WorkspaceObjectAuthorizer{
		caseAuth:   caseAuth,
		srcAuth:    srcAuth,
		sourceAuth: sourceAuth,
		refRes:     refRes,
		incidents:  incidents,
	}
}

func (a *WorkspaceObjectAuthorizer) AuthorizeObjectRead(ctx context.Context, caller casequeue.CallerContext, kind, objectID string) (bool, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return false, nil
	}
	k := strings.ToLower(strings.TrimSpace(kind))
	id := strings.TrimSpace(objectID)
	if k == "" || id == "" {
		return false, nil
	}
	if k == "case" && a.caseAuth != nil && a.caseAuth.IsRevoked(caller.TenantRef, caller.EnvironmentRef, id) {
		return false, nil
	}
	if a.srcAuth != nil {
		if a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, k, id) {
			return false, nil
		}
		if k == "query" && a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "saved-query", id) {
			return false, nil
		}
		if k == "saved-query" && a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "query", id) {
			return false, nil
		}
	}
	if a.refRes != nil {
		if a.refRes.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, k, id) {
			return false, nil
		}
		if k == "saved-query" && a.refRes.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, string(hunt.ReferenceQuery), id) {
			return false, nil
		}
		if k == "query" && a.refRes.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, "saved-query", id) {
			return false, nil
		}
		if k == "search-job" && a.refRes.IsReferenceRevoked(caller.TenantRef, caller.EnvironmentRef, string(hunt.ReferenceSearchJob), id) {
			return false, nil
		}
	}
	switch k {
	case "object-link-source":
		if a.srcAuth != nil && (a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", id) ||
			a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "object-link-source", id)) {
			return false, nil
		}
	case "telemetry-source":
		if a.sourceAuth != nil && !a.sourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, id) {
			return false, nil
		}
	case "telemetry-event":
		if src, evRef, sep := strings.Cut(id, "@"); sep && src != "" && evRef != "" {
			if a.srcAuth != nil && (a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-source", src) ||
				a.srcAuth.IsObjectRevoked(caller.TenantRef, caller.EnvironmentRef, "telemetry-event", evRef)) {
				return false, nil
			}
			if a.sourceAuth != nil && !a.sourceAuth.AuthorizeSource(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, src) {
				return false, nil
			}
		}
	case "incident":
		if a.incidents != nil {
			incCtx := WithCommandIncidentPrincipal(ctx, caller.ActorRef)
			ri, err := a.incidents.ResolveIncidentReadOnly(incCtx, caller.TenantRef, caller.EnvironmentRef, id)
			if err != nil || !ri.Exists || !ri.Allowed || ri.TenantRef != caller.TenantRef ||
				(ri.EnvironmentRef != "" && ri.EnvironmentRef != caller.EnvironmentRef) {
				return false, nil
			}
		}
	}
	return true, nil
}

// InvestigateWorkspace composes all seven Investigate runtime modules over durable disk storage.
type InvestigateWorkspace struct {
	Dir                    string
	Policy                 *UnifiedClass2Policy
	SourceAuth             hunt.SourceReadAuthorizer
	ObjectAuthorizer       *WorkspaceObjectAuthorizer
	TelemetryStore         *search.FileTelemetryEventStore
	ExecutionStore         *search.FileQueryExecutionStore
	JobStore               *search.FileSearchJobStore
	SearchHandoffStore     *search.FileCaseLinkHandoffStore
	InspectionHandoffStore *inspection.FileInspectionHandoffStore
	InspectionAuditStore   *FileInspectionActionAuditStore
	Backend                *search.DeterministicQueryBackend
	SearchCoordinator      *search.SearchJobCoordinator
	AssetStore             *savedquery.FileSavedQueryAssetStore
	QueryAssets            *savedquery.SavedQueryAssetService
	HuntStore              *hunt.FileHuntStore
	RefResolver            *WorkspaceReferenceResolver
	Hunts                  *hunt.HuntService
	CaseStore              *casequeue.InvestigateCaseStore
	HandoffVerifier        *WorkspaceHandoffVerifier
	Cases                  *casequeue.CaseService
	SavedViews             *casequeue.SavedViewService
	Hypotheses             *casequeue.HypothesisService
	ObjectLinks            *casequeue.ObjectLinkService
	Artifacts              *casequeue.ArtifactService
	EvidenceSources        *WorkspaceEvidenceSourceResolver
	Evidence               *casequeue.EvidenceService
	Findings               *casequeue.FindingService
	CaseAuthority          *StoreCaseAuthority
	SourceAuthority        *StoreSourceAuthority
	TimelineStore          *timeline.FileTimelineEntryStore
	TimelineMutations      *timeline.TimelineMutationService
}

func NewInvestigateWorkspace(
	dir string,
	opAuth search.OperationAuthorizer,
	schemaCatalog savedquery.SourceSchemaCatalog,
	incidents casequeue.IncidentReadPort,
) (*InvestigateWorkspace, error) {
	if !filepath.IsAbs(dir) || opAuth == nil || schemaCatalog == nil {
		return nil, errors.New("investigate workspace requires absolute dir, authorizer, and schema catalog")
	}
	var firstErr error
	capture := func(err error) {
		if firstErr == nil && err != nil {
			firstErr = err
		}
	}
	telStore, err := search.NewFileTelemetryEventStore(filepath.Join(dir, "telemetry.json"))
	capture(err)
	execStore, err := search.NewFileQueryExecutionStore(filepath.Join(dir, "executions.json"))
	capture(err)
	jobStore, err := search.NewFileSearchJobStore(filepath.Join(dir, "jobs.json"))
	capture(err)
	searchHandoffs, err := search.NewFileCaseLinkHandoffStore(filepath.Join(dir, "search-handoffs.json"))
	capture(err)
	inspHandoffs, err := inspection.NewFileInspectionHandoffStore(filepath.Join(dir, "inspection-handoffs.json"))
	capture(err)
	inspAudit, err := NewFileInspectionActionAuditStore(filepath.Join(dir, "inspection-action-audit.json"))
	capture(err)
	assetStore, err := savedquery.NewFileSavedQueryAssetStore(filepath.Join(dir, "query-assets.json"))
	capture(err)
	caseStore, err := casequeue.NewFileInvestigateCaseStore(filepath.Join(dir, "cases.json"))
	capture(err)
	huntStore, err := hunt.NewFileHuntStore(filepath.Join(dir, "hunts.json"))
	capture(err)
	tlStore, err := timeline.NewFileTimelineEntryStore(filepath.Join(dir, "timeline.json"))
	capture(err)
	if firstErr != nil {
		return nil, firstErr
	}
	sourceAuth := deriveWorkspaceSourceAuthorizer(opAuth)
	backend, err := search.NewDeterministicQueryBackend(telStore, execStore)
	capture(err)
	if rp, ok := opAuth.(search.TelemetryReadPolicy); ok && rp != nil && backend != nil {
		backend.WithReadPolicy(rp)
	}
	orch, err := search.NewAuthorizedOrchestrator(backend, opAuth)
	capture(err)
	coord, err := search.NewSearchJobCoordinator(orch, jobStore, search.WithExecutionStore(execStore))
	capture(err)
	policy := NewUnifiedClass2Policy()
	assetSvc := savedquery.NewSavedQueryAssetService(assetStore, schemaCatalog, policy, coord).WithExecutionStore(execStore)
	refResolver := NewWorkspaceReferenceResolver(jobStore, assetStore, caseStore).
		WithExecutionStore(execStore).
		WithQueryAssetService(assetSvc).
		WithSourceAuthorizer(sourceAuth).
		WithIncidentPort(incidents)
	huntSvc := hunt.NewHuntService(huntStore, policy, refResolver, coord, jobStore, assetSvc).
		WithExecutionStore(execStore).
		WithSourceAuthorizer(sourceAuth)

	cPol := casePolicyAdapter{base: policy}
	caseSvc, err := casequeue.NewCaseService(caseStore, cPol, incidents)
	capture(err)
	viewSvc, err := casequeue.NewSavedViewService(caseStore, cPol)
	capture(err)
	hypSvc, err := casequeue.NewHypothesisService(caseStore, cPol)
	capture(err)
	linkSvc, err := casequeue.NewObjectLinkService(caseStore, cPol)
	capture(err)
	artSvc, err := casequeue.NewArtifactService(caseStore, cPol)
	capture(err)
	caseAuth := NewStoreCaseAuthority(caseStore)
	srcAuth := NewStoreSourceAuthority(telStore, caseStore).WithSourceAuthorizer(sourceAuth)
	refResolver.WithCaseAuthority(caseAuth).WithSourceAuthority(srcAuth)
	objAuth := NewWorkspaceObjectAuthorizer(caseAuth, srcAuth, sourceAuth, refResolver, incidents)
	evSrcResolver := NewWorkspaceEvidenceSourceResolver(telStore, caseStore, srcAuth).WithSourceAuthorizer(sourceAuth)
	caseSvc.WithObjectAuthorizer(objAuth)
	hypSvc.WithObjectAuthorizer(objAuth).WithSourceResolver(evSrcResolver)
	linkSvc.WithObjectAuthorizer(objAuth)
	artSvc.WithObjectAuthorizer(objAuth)
	evSvc, err := casequeue.NewEvidenceService(caseStore, cPol)
	capture(err)
	evSvc.WithSourceResolver(evSrcResolver).WithObjectAuthorizer(objAuth)
	fndSvc, err := casequeue.NewFindingService(caseStore, cPol)
	capture(err)
	fndSvc.WithSourceResolver(evSrcResolver).WithObjectAuthorizer(objAuth)
	tlSvc, err := timeline.NewTimelineMutationService(tlStore, timelinePolicyAdapter{base: policy}, caseAuth, srcAuth)
	capture(err)
	if firstErr != nil {
		return nil, firstErr
	}

	ws := &InvestigateWorkspace{
		Dir:                    dir,
		Policy:                 policy,
		SourceAuth:             sourceAuth,
		ObjectAuthorizer:       objAuth,
		TelemetryStore:         telStore,
		ExecutionStore:         execStore,
		JobStore:               jobStore,
		SearchHandoffStore:     searchHandoffs,
		InspectionHandoffStore: inspHandoffs,
		InspectionAuditStore:   inspAudit,
		Backend:                backend,
		SearchCoordinator:      coord,
		AssetStore:             assetStore,
		QueryAssets:            assetSvc,
		HuntStore:              huntStore,
		RefResolver:            refResolver,
		Hunts:                  huntSvc,
		CaseStore:              caseStore,
		Cases:                  caseSvc,
		SavedViews:             viewSvc,
		Hypotheses:             hypSvc,
		ObjectLinks:            linkSvc,
		Artifacts:              artSvc,
		EvidenceSources:        evSrcResolver,
		Evidence:               evSvc,
		Findings:               fndSvc,
		CaseAuthority:          caseAuth,
		SourceAuthority:        srcAuth,
		TimelineStore:          tlStore,
		TimelineMutations:      tlSvc,
	}
	verifier := NewWorkspaceHandoffVerifier(ws)
	ws.HandoffVerifier = verifier
	ws.Cases.WithHandoffVerifier(verifier)
	ws.Artifacts.WithHandoffVerifier(verifier)
	ws.Evidence.WithHandoffVerifier(verifier)
	return ws, nil
}

// NewInspectionHTTPHandler wires CAP-INV-004 Event Inspection HTTP host to durable SearchJobStore,
// QueryExecutionStore (enforcing execution binding & TTL expiry), and TelemetryEventStore.
func (w *InvestigateWorkspace) NewInspectionHTTPHandler(
	sessions inspectionhost.SessionResolver,
	searchPol inspectionhost.SearchResultAccessPolicy,
	telPol inspectionhost.TelemetryAccessPolicy,
) (http.Handler, error) {
	searchOwner, err := inspectionhost.NewSearchJobStoreOwner(w.JobStore, searchPol)
	if err != nil {
		return nil, err
	}
	searchOwner.WithExecutionStore(w.ExecutionStore)
	telOwner, err := inspectionhost.NewTelemetryStoreOwner(w.TelemetryStore, telPol)
	if err != nil {
		return nil, err
	}
	return inspectionhost.NewHandler(sessions, searchOwner, telOwner)
}

// NewTimelineHTTPHandlers wires CAP-INV-110 Investigation Timeline HTTP handlers to durable stores & owner ports.
func (w *InvestigateWorkspace) NewTimelineHTTPHandlers(
	auth func(*http.Request) (timeline.PrincipalIdentity, error),
) (timeline.CaseInvestigationHTTPHandlers, error) {
	prov, err := timeline.NewCanonicalTimelineProvider(auth, w.TimelineStore, w.CaseAuthority, w.SourceAuthority)
	if err != nil {
		return timeline.CaseInvestigationHTTPHandlers{}, err
	}
	return timeline.NewCaseInvestigationHTTPHandlers(prov, prov, prov, prov, prov, prov)
}

func principalHasPerm(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}
