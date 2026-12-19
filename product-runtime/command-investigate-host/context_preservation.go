package commandinvestigatehost

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// -------------------------------------------------------------------------
// First-Party Server-Side WorkspaceSessionResolver (workqueue.SessionResolver, §49)
// -------------------------------------------------------------------------

var (
	ErrSessionUnauthorized = errors.New("session unauthorized")
	ErrSessionExpired      = errors.New("session expired")
)

type registeredSession struct {
	scope     queue.SessionScope
	expiresAt time.Time
	revoked   bool
}

// WorkspaceSessionResolver is a first-party, fail-closed server-side session resolver
// implementing workqueue.SessionResolver and Timeline principal resolution.
// Sessions are keyed strictly by SHA-256 digests of server-registered opaque tokens,
// revoked tokens can never be resurrected, duplicate auth headers/cookies fail closed,
// and client-supplied tenant/principal headers or queries are never trusted.
type WorkspaceSessionResolver struct {
	mu       sync.RWMutex
	sessions map[[32]byte]registeredSession
	now      func() time.Time
}

// NewWorkspaceSessionResolver constructs a fail-closed WorkspaceSessionResolver.
func NewWorkspaceSessionResolver() *WorkspaceSessionResolver {
	return &WorkspaceSessionResolver{
		sessions: make(map[[32]byte]registeredSession),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the clock safely under mutex synchronization.
func (r *WorkspaceSessionResolver) WithClock(fn func() time.Time) *WorkspaceSessionResolver {
	if r != nil && fn != nil {
		r.mu.Lock()
		r.now = fn
		r.mu.Unlock()
	}
	return r
}

// RegisterSession registers a verified server-side opaque session token bound to an exact scope.
// Re-registering a previously revoked token is permanently forbidden.
func (r *WorkspaceSessionResolver) RegisterSession(token string, scope queue.SessionScope, expiresAt time.Time) error {
	if r == nil || !validSessionToken(token) || !validScopeRef(scope.Principal) ||
		!validScopeRef(scope.Tenant) || !validScopeRef(scope.Environment) || expiresAt.IsZero() {
		return ErrSessionUnauthorized
	}
	digest := sha256.Sum256([]byte(token))
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, exists := r.sessions[digest]; exists && prev.revoked {
		return ErrSessionUnauthorized
	}
	r.sessions[digest] = registeredSession{scope: scope, expiresAt: expiresAt.UTC()}
	return nil
}

// RevokeSession immediately and permanently invalidates a registered opaque session token.
func (r *WorkspaceSessionResolver) RevokeSession(token string) {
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

func extractOpaqueSessionToken(req *http.Request) string {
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
			if validSessionToken(tok) {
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
	if matches == 1 && validSessionToken(sessionCookie) {
		return sessionCookie
	}
	return ""
}

func validSessionToken(tok string) bool {
	if len(tok) < 8 || len(tok) > 256 || !utf8.ValidString(tok) {
		return false
	}
	for _, r := range tok {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validScopeRef(v string) bool {
	if len(v) == 0 || len(v) > 128 || strings.TrimSpace(v) != v || !utf8.ValidString(v) {
		return false
	}
	if strings.EqualFold(v, "all") {
		return false
	}
	for _, r := range v {
		if r == '*' || r == '%' || r == '/' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// ResolveSession implements workqueue.SessionResolver fail-closed from the SHA-256 token registry.
func (r *WorkspaceSessionResolver) ResolveSession(ctx context.Context, req *http.Request) (queue.SessionScope, error) {
	if r == nil || ctx == nil || ctx.Err() != nil || req == nil {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	tok := extractOpaqueSessionToken(req)
	if tok == "" {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	digest := sha256.Sum256([]byte(tok))
	r.mu.RLock()
	entry, ok := r.sessions[digest]
	nowFn := r.now
	r.mu.RUnlock()
	if !ok || entry.revoked {
		return queue.SessionScope{}, ErrSessionUnauthorized
	}
	if !nowFn().UTC().Before(entry.expiresAt) {
		return queue.SessionScope{}, ErrSessionExpired
	}
	return entry.scope, nil
}

// ResolveTimelinePrincipal resolves an independent Investigation Timeline principal from the
// same verified server-side session registry without translating Command permissions into Case access.
func (r *WorkspaceSessionResolver) ResolveTimelinePrincipal(req *http.Request) (timeline.PrincipalIdentity, error) {
	if req == nil {
		return timeline.PrincipalIdentity{}, ErrSessionUnauthorized
	}
	scope, err := r.ResolveSession(req.Context(), req)
	if err != nil {
		return timeline.PrincipalIdentity{}, err
	}
	return timeline.PrincipalIdentity{
		ActorRef:       scope.Principal,
		TenantRef:      scope.Tenant,
		EnvironmentRef: scope.Environment,
	}, nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Command & Command<->Investigate Context Envelope Integration
// -------------------------------------------------------------------------

// CommandInvestigateReturnAuthorizer implements contextenvelope.ReturnRouteAuthorizer
// against live CommandStore, CommandOwner (Incidents/Tasks), CaseBridge (Cases), and WorkspaceCommandAuthorizer.
type CommandInvestigateReturnAuthorizer struct {
	principal string
	tenant    string
	env       string
	auth      *WorkspaceCommandAuthorizer
	store     *queue.FileCommandStore
	owner     *queue.CanonicalCommandOwner
	cases     *WorkspaceInvestigateCaseBridge
}

// NewCommandInvestigateReturnAuthorizer binds a verified principal and live workspace owners.
func NewCommandInvestigateReturnAuthorizer(
	principal, tenant, env string,
	auth *WorkspaceCommandAuthorizer,
	store *queue.FileCommandStore,
	owner *queue.CanonicalCommandOwner,
	cases *WorkspaceInvestigateCaseBridge,
) *CommandInvestigateReturnAuthorizer {
	return &CommandInvestigateReturnAuthorizer{
		principal: principal,
		tenant:    tenant,
		env:       env,
		auth:      auth,
		store:     store,
		owner:     owner,
		cases:     cases,
	}
}

func (a *CommandInvestigateReturnAuthorizer) canReadWorkQueue(ctx context.Context, tenant, env string) bool {
	if a.auth == nil {
		return false
	}
	if ok, err := a.auth.HasPermission(ctx, a.principal, tenant, env, queue.PermCommandRead); err == nil && ok {
		return true
	}
	if ok, err := a.auth.HasPermission(ctx, a.principal, tenant, env, queue.PermIncidentRead); err == nil && ok {
		return true
	}
	return false
}

func (a *CommandInvestigateReturnAuthorizer) safeCommandFallback(ctx context.Context, tenant, env string) string {
	if a.canReadWorkQueue(ctx, tenant, env) {
		return "/command/work-queue"
	}
	return ""
}

// AuthorizeReturnRoute re-authorizes Command and Investigate return routes and embedded
// Incident, Task, or Case identifiers without transferring permissions between products.
func (a *CommandInvestigateReturnAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil || a.auth == nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if !validScopeRef(a.principal) || !validScopeRef(req.TenantRef) || !validScopeRef(req.EnvironmentRef) {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if a.tenant != req.TenantRef || a.env != req.EnvironmentRef {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}

	switch req.ProductRoot {
	case "command":
		switch req.Collection {
		case "", "work-queue":
			if len(req.EmbeddedObjectRefs) == 0 && a.canReadWorkQueue(ctx, req.TenantRef, req.EnvironmentRef) {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		case "incidents", "incident-detail":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermIncidentRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.owner == nil || a.store == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			ok, err := a.owner.CanRead(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.Incident, req.EmbeddedObjectRefs[0])
			if err != nil || !ok {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if _, exists := a.store.GetIncident(req.TenantRef, req.EnvironmentRef, req.EmbeddedObjectRefs[0]); !exists {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		case "tasks":
			if len(req.EmbeddedObjectRefs) == 0 {
				ok, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermCommandRead)
				if err == nil && ok {
					return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
				}
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.owner == nil || a.store == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			ok, err := a.owner.CanRead(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.Task, req.EmbeddedObjectRefs[0])
			if err != nil || !ok {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			if _, exists := a.store.GetTask(req.TenantRef, req.EnvironmentRef, req.EmbeddedObjectRefs[0]); !exists {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		default:
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: a.safeCommandFallback(ctx, req.TenantRef, req.EnvironmentRef)}, nil
		}

	case "investigate":
		hasCaseRead, err := a.auth.HasPermission(ctx, a.principal, req.TenantRef, req.EnvironmentRef, queue.PermInvestigateCaseRead)
		if err != nil || !hasCaseRead {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
		}
		switch req.Collection {
		case "cases", "case-timeline":
			if len(req.EmbeddedObjectRefs) == 0 {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
			}
			if len(req.EmbeddedObjectRefs) != 1 || a.cases == nil {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			verdict, err := a.cases.AuthorizeCaseRead(ctx, timeline.PrincipalIdentity{
				ActorRef:       a.principal,
				TenantRef:      req.TenantRef,
				EnvironmentRef: req.EnvironmentRef,
			}, req.EmbeddedObjectRefs[0])
			if err != nil || verdict != "allow" {
				return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
			}
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		default:
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/investigate/cases"}, nil
		}

	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
}

// ProjectCommandContext validates live caller identity & tenant/environment scope BEFORE
// invoking contextenvelope.ProjectAuthorized, failing closed on any scope mismatch.
func (w *CommandInvestigateWorkspace) ProjectCommandContext(
	ctx context.Context,
	principal, tenant, env string,
	in contextenvelope.Input,
) contextenvelope.Result {
	if w == nil {
		return contextenvelope.ProjectAuthorized(ctx, in, nil)
	}
	if !validScopeRef(principal) || !validScopeRef(tenant) || !validScopeRef(env) ||
		in.DestinationTenantRef != tenant || (in.EnvironmentRef != "" && in.EnvironmentRef != env) {
		in.DestinationAuthorization = contextenvelope.AuthorizationDeny
	}
	authz := NewCommandInvestigateReturnAuthorizer(principal, tenant, env, w.Auth, w.CommandStore, w.CommandOwner, w.CaseBridge)
	return contextenvelope.ProjectAuthorized(ctx, in, authz)
}

// EvaluateCommandReturn re-authorizes a projected Context Envelope on return navigation.
func (w *CommandInvestigateWorkspace) EvaluateCommandReturn(
	ctx context.Context,
	principal, tenant, env string,
	authorizedTenants, authorizedEnvs []string,
	envelope contextenvelope.Result,
) contextenvelope.ReturnEvaluation {
	if w == nil {
		return contextenvelope.EvaluateReturn(ctx, envelope, contextenvelope.ReturnScope{}, nil)
	}
	authz := NewCommandInvestigateReturnAuthorizer(principal, tenant, env, w.Auth, w.CommandStore, w.CommandOwner, w.CaseBridge)
	scope := contextenvelope.ReturnScope{
		TenantRef:              tenant,
		EnvironmentRef:         env,
		AuthorizedTenants:      append([]string(nil), authorizedTenants...),
		AuthorizedEnvironments: append([]string(nil), authorizedEnvs...),
	}
	return contextenvelope.EvaluateReturn(ctx, envelope, scope, authz)
}

func isValidWorkQueueView(v string) bool {
	for _, sv := range queue.SystemViews {
		if string(sv) == v {
			return true
		}
	}
	return false
}

func isValidWorkQueueSelection(sel string) bool {
	kind, id, ok := strings.Cut(sel, ":")
	if !ok || (kind != string(queue.Incident) && kind != string(queue.Task)) {
		return false
	}
	return validScopeRef(id) && !strings.Contains(id, ":")
}

// BuildWorkQueueReturnURL composes a safe /command/work-queue return URL guaranteed to satisfy
// workqueue.NewHTTPHandler's strict query grammar, preserving validated view/status/owner/sort/selected
// presentation parameters ONLY when the context-envelope return evaluation succeeded without scrubbing.
func BuildWorkQueueReturnURL(eval contextenvelope.ReturnEvaluation, view, status, owner, sortBy, selected string) string {
	if !eval.Allowed || eval.Scrubbed {
		return eval.ReturnOrigin
	}
	if eval.ReturnOrigin != "/command/work-queue" {
		return eval.ReturnOrigin
	}
	q := url.Values{}
	if isValidWorkQueueView(view) {
		q.Set("view", view)
	}
	if len(status) <= 64 && validScopeRef(status) {
		q.Set("status", status)
	}
	if validScopeRef(owner) {
		q.Set("owner", owner)
	}
	if sortBy == "newest" || sortBy == "oldest" {
		q.Set("sort", sortBy)
	}
	if isValidWorkQueueSelection(selected) {
		q.Set("selected", selected)
	}
	if len(q) == 0 {
		return eval.ReturnOrigin
	}
	return eval.ReturnOrigin + "?" + q.Encode()
}
