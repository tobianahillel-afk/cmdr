package inspectionhost

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	inspection "github.com/tobianahillel-afk/cmdr/product-runtime/event-inspection"
	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

var (
	ErrInspectionUnauthorized = errors.New("inspection session unauthorized")
	ErrInspectionExpired      = errors.New("inspection session expired")
)

// -------------------------------------------------------------------------
// First-Party Server-Side VerifiedSessionResolver (SessionResolver, §49)
// -------------------------------------------------------------------------

type registeredInspectionSession struct {
	session   Session
	expiresAt time.Time
	revoked   bool
}

// VerifiedSessionResolver is a first-party, fail-closed server-side SessionResolver.
// Sessions are keyed by SHA-256 token digests, revoked tokens cannot be resurrected,
// duplicate auth headers/cookies fail closed, and AuthorizedEnvironments is strictly
// validated against resolvedAuthorizedEnvironments without silent synthesis.
type VerifiedSessionResolver struct {
	mu       sync.RWMutex
	sessions map[[32]byte]registeredInspectionSession
	now      func() time.Time
}

// NewVerifiedSessionResolver constructs an empty fail-closed VerifiedSessionResolver.
func NewVerifiedSessionResolver() *VerifiedSessionResolver {
	return &VerifiedSessionResolver{
		sessions: make(map[[32]byte]registeredInspectionSession),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the clock safely under mutex synchronization.
func (r *VerifiedSessionResolver) WithClock(fn func() time.Time) *VerifiedSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

func validOpaqueToken(tok string) bool {
	if len(tok) < 8 || len(tok) > 256 || !utf8.ValidString(tok) {
		return false
	}
	for _, c := range tok {
		if unicode.IsControl(c) || unicode.IsSpace(c) {
			return false
		}
	}
	return true
}

// RegisterSession binds an opaque server-side token to a strictly validated Session scope and expiry.
// Session.AuthorizedEnvironments MUST be non-empty, valid, non-wildcard, and include Session.Environment.
func (r *VerifiedSessionResolver) RegisterSession(token string, session Session, expiresAt time.Time) error {
	if r == nil || !validOpaqueToken(token) || !validRef(session.Principal) ||
		!validRef(session.Tenant) || isWildcardScope(session.Tenant) ||
		!validRef(session.Environment) || isWildcardScope(session.Environment) || expiresAt.IsZero() {
		return ErrInspectionUnauthorized
	}
	authEnvs, ok := resolvedAuthorizedEnvironments(session)
	if !ok {
		return ErrInspectionUnauthorized
	}
	cp := session
	cp.AuthorizedEnvironments = authEnvs
	digest := sha256.Sum256([]byte(token))
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, exists := r.sessions[digest]; exists && prev.revoked {
		return ErrInspectionUnauthorized
	}
	r.sessions[digest] = registeredInspectionSession{session: cp, expiresAt: expiresAt.UTC()}
	return nil
}

// RevokeSession immediately and permanently revokes a registered session token.
func (r *VerifiedSessionResolver) RevokeSession(token string) {
	if r == nil || token == "" {
		return
	}
	digest := sha256.Sum256([]byte(token))
	r.mu.Lock()
	if s, ok := r.sessions[digest]; ok {
		s.revoked = true
		r.sessions[digest] = s
	}
	r.mu.Unlock()
}

func extractToken(req *http.Request) string {
	if req == nil {
		return ""
	}
	authValues := req.Header.Values("Authorization")
	if len(authValues) > 1 {
		return ""
	}
	if len(authValues) == 1 && strings.TrimSpace(authValues[0]) != "" {
		parts := strings.SplitN(strings.TrimSpace(authValues[0]), " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			tok := strings.TrimSpace(parts[1])
			if validOpaqueToken(tok) {
				return tok
			}
		}
		return ""
	}
	var sessionCookie string
	matches := 0
	for _, c := range req.Cookies() {
		if c != nil && c.Name == "cmdr_session" {
			matches++
			sessionCookie = strings.TrimSpace(c.Value)
		}
	}
	if matches == 1 && validOpaqueToken(sessionCookie) {
		return sessionCookie
	}
	return ""
}

// ResolveInspectionSession implements SessionResolver fail-closed.
func (r *VerifiedSessionResolver) ResolveInspectionSession(req *http.Request) (context.Context, Session, error) {
	if r == nil || req == nil || req.Context() == nil || req.Context().Err() != nil {
		return nil, Session{}, ErrInspectionUnauthorized
	}
	tok := extractToken(req)
	if tok == "" {
		return nil, Session{}, ErrInspectionUnauthorized
	}
	digest := sha256.Sum256([]byte(tok))
	r.mu.RLock()
	entry, ok := r.sessions[digest]
	nowFn := r.now
	r.mu.RUnlock()
	if !ok || entry.revoked {
		return nil, Session{}, ErrInspectionUnauthorized
	}
	if !nowFn().UTC().Before(entry.expiresAt) {
		return nil, Session{}, ErrInspectionExpired
	}
	cp := entry.session
	cp.AuthorizedEnvironments = append([]string(nil), entry.session.AuthorizedEnvironments...)
	return req.Context(), cp, nil
}

// -------------------------------------------------------------------------
// First-Party CanonicalInspectionAccessPolicy
// Implements SearchResultAccessPolicy, TelemetryAccessPolicy, PivotAuthorizer (§49)
// Uses ONLY canonical catalog permissions (0 invented perm.* IDs, CAP-SET-004 §21).
// -------------------------------------------------------------------------

type policyPrincipalKey struct {
	principal string
	tenant    string
	env       string
}

type policySourceKey struct {
	principal string
	tenant    string
	env       string
	source    string
}

// CanonicalInspectionAccessPolicy provides live, revocable, tenant- and environment-isolated
// authorization using canonical catalog permissions (eventsearch.PermissionSearchJobRead,
// eventsearch.PermissionTelemetryRead, eventsearch.PermissionQueryRead, eventsearch.PermissionSearchExecute)
// paired with host-owned raw/rendered/pivot access controls and classified-field redactions.
type CanonicalInspectionAccessPolicy struct {
	mu           sync.RWMutex
	perms        map[policyPrincipalKey]map[string]bool
	rawAccess    map[policyPrincipalKey]bool
	renderAccess map[policyPrincipalKey]bool
	pivotAccess  map[policyPrincipalKey]bool
	sources      map[policySourceKey]bool
	redacted     map[policySourceKey]map[string]bool
}

// NewCanonicalInspectionAccessPolicy creates a fail-closed CanonicalInspectionAccessPolicy.
func NewCanonicalInspectionAccessPolicy() *CanonicalInspectionAccessPolicy {
	return &CanonicalInspectionAccessPolicy{
		perms:        make(map[policyPrincipalKey]map[string]bool),
		rawAccess:    make(map[policyPrincipalKey]bool),
		renderAccess: make(map[policyPrincipalKey]bool),
		pivotAccess:  make(map[policyPrincipalKey]bool),
		sources:      make(map[policySourceKey]bool),
		redacted:     make(map[policySourceKey]map[string]bool),
	}
}

// Grant grants one or more canonical catalog permissions in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) Grant(principal, tenant, env string, perms ...string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := policyPrincipalKey{principal: principal, tenant: tenant, env: env}
	if p.perms[k] == nil {
		p.perms[k] = make(map[string]bool)
	}
	for _, perm := range perms {
		p.perms[k][perm] = true
	}
}

// RevokePermission revokes a canonical catalog permission in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) RevokePermission(principal, tenant, env, perm string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	k := policyPrincipalKey{principal: principal, tenant: tenant, env: env}
	if p.perms[k] != nil {
		delete(p.perms[k], perm)
	}
	p.mu.Unlock()
}

// AllowRawAccess grants host-owned raw telemetry payload visibility (paired with PermissionTelemetryRead).
func (p *CanonicalInspectionAccessPolicy) AllowRawAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.rawAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokeRawAccess revokes host-owned raw telemetry payload visibility.
func (p *CanonicalInspectionAccessPolicy) RevokeRawAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.rawAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowRenderedAccess grants host-owned rendered telemetry payload visibility (paired with PermissionTelemetryRead).
func (p *CanonicalInspectionAccessPolicy) AllowRenderedAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.renderAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokeRenderedAccess revokes host-owned rendered telemetry payload visibility.
func (p *CanonicalInspectionAccessPolicy) RevokeRenderedAccess(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.renderAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowPivotDraft grants host-owned pivot-draft creation (paired with canonical Search/Query permission).
func (p *CanonicalInspectionAccessPolicy) AllowPivotDraft(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.pivotAccess[policyPrincipalKey{principal: principal, tenant: tenant, env: env}] = true
	p.mu.Unlock()
}

// RevokePivotDraft revokes host-owned pivot-draft creation.
func (p *CanonicalInspectionAccessPolicy) RevokePivotDraft(principal, tenant, env string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.pivotAccess, policyPrincipalKey{principal: principal, tenant: tenant, env: env})
	p.mu.Unlock()
}

// AllowSource grants read access to a specific telemetry source in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) AllowSource(principal, tenant, env, source string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.sources[policySourceKey{principal: principal, tenant: tenant, env: env, source: source}] = true
	p.mu.Unlock()
}

// RevokeSource revokes access to a specific telemetry source in (principal, tenant, env).
func (p *CanonicalInspectionAccessPolicy) RevokeSource(principal, tenant, env, source string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.sources, policySourceKey{principal: principal, tenant: tenant, env: env, source: source})
	p.mu.Unlock()
}

// SetRedactedFields configures server-owned classified fields that must be redacted (and blocked from pivot).
func (p *CanonicalInspectionAccessPolicy) SetRedactedFields(principal, tenant, env, source string, fields ...string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := policySourceKey{principal: principal, tenant: tenant, env: env, source: source}
	if len(fields) == 0 {
		delete(p.redacted, k)
		return
	}
	m := make(map[string]bool, len(fields))
	for _, f := range fields {
		m[f] = true
	}
	p.redacted[k] = m
}

func (p *CanonicalInspectionAccessPolicy) hasPermLocked(principal, tenant, env, perm string) bool {
	return p.perms[policyPrincipalKey{principal: principal, tenant: tenant, env: env}][perm]
}

// CanReadSearchJobSource implements SearchResultAccessPolicy fail-closed using canonical PermissionSearchJobRead.
func (p *CanonicalInspectionAccessPolicy) CanReadSearchJobSource(ctx context.Context, session Session, jobID, source string) (bool, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validRef(jobID) || !validRef(source) {
		return false, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchJobRead) {
		return false, nil
	}
	return p.sources[policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: source}], nil
}

// EvaluateTelemetryAccess implements TelemetryAccessPolicy with canonical PermissionTelemetryRead,
// independent raw/rendered policy grants, and classified field redactions.
func (p *CanonicalInspectionAccessPolicy) EvaluateTelemetryAccess(ctx context.Context, session Session, source, eventRef string) (TelemetryAccessDecision, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validRef(source) || !validRef(eventRef) {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pk := policyPrincipalKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment}
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionTelemetryRead) {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	sk := policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: source}
	if !p.sources[sk] {
		return TelemetryAccessDecision{Allowed: false}, nil
	}
	rawDec := inspection.AccessDeny
	if p.rawAccess[pk] {
		rawDec = inspection.AccessAllow
	}
	renderDec := inspection.AccessDeny
	if p.renderAccess[pk] {
		renderDec = inspection.AccessAllow
	}
	var redacted map[string]bool
	if srcRedacted := p.redacted[sk]; len(srcRedacted) > 0 {
		redacted = make(map[string]bool, len(srcRedacted))
		for f, on := range srcRedacted {
			redacted[f] = on
		}
	}
	return TelemetryAccessDecision{
		Allowed:        true,
		RawDecision:    rawDec,
		RenderDecision: renderDec,
		RedactedFields: redacted,
	}, nil
}

// CanDraftPivot implements PivotAuthorizer independently from telemetry-event.read: requires
// explicit AllowPivotDraft AND canonical Query/Search permission, and blocks redacted fields.
func (p *CanonicalInspectionAccessPolicy) CanDraftPivot(ctx context.Context, session Session, req Request, field, _ string) (bool, error) {
	if p == nil || ctx == nil || ctx.Err() != nil || !validField(field) {
		return false, nil
	}
	if session.Tenant != req.TenantRef || session.Environment != req.EnvironmentRef {
		return false, nil
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pk := policyPrincipalKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment}
	if !p.pivotAccess[pk] {
		return false, nil
	}
	if !p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionSearchExecute) &&
		!p.hasPermLocked(session.Principal, session.Tenant, session.Environment, eventsearch.PermissionQueryRead) {
		return false, nil
	}
	sk := policySourceKey{principal: session.Principal, tenant: session.Tenant, env: session.Environment, source: req.SourceHint}
	if !p.sources[sk] || p.redacted[sk][field] {
		return false, nil
	}
	return true, nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Event Inspection Context Envelope Projection & Return Guard
// -------------------------------------------------------------------------

type pivotReturnAuthorizer struct {
	session Session
}

func (a pivotReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.TenantRef != a.session.Tenant || req.EnvironmentRef != a.session.Environment {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot == "investigate" && req.Collection == "event-search" && len(req.EmbeddedObjectRefs) == 0 {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
	}
	return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
}

// InspectionReturnRouteAuthorizer implements contextenvelope.ReturnRouteAuthorizer against
// live CanonicalInspectionAccessPolicy canonical permissions for Event Search & Event Inspection routes.
type InspectionReturnRouteAuthorizer struct {
	session Session
	policy  *CanonicalInspectionAccessPolicy
}

// NewInspectionReturnRouteAuthorizer constructs a fail-closed ReturnRouteAuthorizer for Inspection transitions.
func NewInspectionReturnRouteAuthorizer(session Session, policy *CanonicalInspectionAccessPolicy) *InspectionReturnRouteAuthorizer {
	return &InspectionReturnRouteAuthorizer{session: session, policy: policy}
}

func validInspectionSessionScope(session Session, tenantRef, envRef string) bool {
	if !validRef(session.Principal) || !validRef(session.Tenant) || isWildcardScope(session.Tenant) ||
		!validRef(session.Environment) || isWildcardScope(session.Environment) {
		return false
	}
	if _, ok := resolvedAuthorizedEnvironments(session); !ok {
		return false
	}
	if tenantRef != session.Tenant {
		return false
	}
	if envRef != "" && envRef != session.Environment {
		return false
	}
	return true
}

// AuthorizeReturnRoute re-authorizes Investigate Event Search and Event Inspection routes.
func (a *InspectionReturnRouteAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || a.policy == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !validInspectionSessionScope(a.session, req.TenantRef, req.EnvironmentRef) || req.ProductRoot != "investigate" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	a.policy.mu.RLock()
	canSearch := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchJobRead) ||
		a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionSearchExecute)
	canEvent := a.policy.hasPermLocked(a.session.Principal, a.session.Tenant, a.session.Environment, eventsearch.PermissionTelemetryRead)
	a.policy.mu.RUnlock()

	switch req.Collection {
	case "", "event-search":
		if len(req.EmbeddedObjectRefs) == 0 && canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	case "event-inspection":
		if len(req.EmbeddedObjectRefs) == 0 && canEvent {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	default:
		if canSearch {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/event-search"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
}

// ProjectInspectionContext validates live Session scope BEFORE invoking contextenvelope.ProjectAuthorized.
func ProjectInspectionContext(ctx context.Context, session Session, policy *CanonicalInspectionAccessPolicy, in contextenvelope.Input) contextenvelope.Result {
	if policy == nil || !validInspectionSessionScope(session, in.DestinationTenantRef, in.EnvironmentRef) {
		in.DestinationAuthorization = contextenvelope.AuthorizationDeny
	}
	return contextenvelope.ProjectAuthorized(ctx, in, NewInspectionReturnRouteAuthorizer(session, policy))
}

// EvaluateInspectionReturn re-authorizes a projected Inspection Context Envelope on return
// strictly using Session.AuthorizedEnvironments without synthesizing missing environment grants.
func EvaluateInspectionReturn(ctx context.Context, session Session, policy *CanonicalInspectionAccessPolicy, authorizedTenants []string, envelope contextenvelope.Result) contextenvelope.ReturnEvaluation {
	scope := contextenvelope.ReturnScope{
		TenantRef:              session.Tenant,
		EnvironmentRef:         session.Environment,
		AuthorizedTenants:      append([]string(nil), authorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), session.AuthorizedEnvironments...),
	}
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, NewInspectionReturnRouteAuthorizer(session, policy))
}
