package commandinvestigatehost

import (
	"context"
	"errors"
	"net/http"
	"strings"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// WorkspaceCommandCallerResolver bridges a verified server-side SessionResolver and
// live WorkspaceCommandAuthorizer into workqueue.CommandCallerSessionResolver without
// ever trusting client-supplied identity, tenant, environment, or permission headers.
type WorkspaceCommandCallerResolver struct {
	sessions queue.SessionResolver
	auth     *WorkspaceCommandAuthorizer
}

// NewWorkspaceCommandCallerResolver constructs a fail-closed server-side CommandCallerSessionResolver.
func NewWorkspaceCommandCallerResolver(sessions queue.SessionResolver, auth *WorkspaceCommandAuthorizer) (*WorkspaceCommandCallerResolver, error) {
	if sessions == nil || auth == nil {
		return nil, errors.New("workspace command caller resolver requires session resolver and authorizer")
	}
	return &WorkspaceCommandCallerResolver{sessions: sessions, auth: auth}, nil
}

// ResolveCommandCaller authenticates the request strictly via the server-side SessionResolver
// and binds live permissions from WorkspaceCommandAuthorizer.
func (r *WorkspaceCommandCallerResolver) ResolveCommandCaller(req *http.Request) (context.Context, queue.CommandCallerContext, error) {
	if r == nil || r.sessions == nil || r.auth == nil || req == nil {
		return nil, queue.CommandCallerContext{}, ErrSessionUnauthorized
	}
	scope, err := r.sessions.ResolveSession(req.Context(), req)
	if err != nil {
		return nil, queue.CommandCallerContext{}, err
	}
	perms := r.auth.GrantedPermissions(scope.Principal, scope.Tenant, scope.Environment)
	caller := queue.CommandCallerContext{
		ActorRef:               scope.Principal,
		TenantRef:              scope.Tenant,
		EnvironmentRef:         scope.Environment,
		AuthorizedTenants:      []string{scope.Tenant},
		AuthorizedEnvironments: []string{scope.Environment},
		Permissions:            perms,
		CorrelationID:          "cmd-http-" + scope.Principal,
	}
	return req.Context(), caller, nil
}

// workspaceTimelineSessionBridge wraps an independent Timeline principal resolver and
// binds ONLY live Investigate / Shared timeline permissions (never translating Command
// permissions into Investigate permissions).
type workspaceTimelineSessionBridge struct {
	tlAuth func(*http.Request) (timeline.PrincipalIdentity, error)
	auth   *WorkspaceCommandAuthorizer
}

func isTimelineAllowedPermNamespace(perm string) bool {
	switch perm {
	case queue.PermInvestigateCaseRead,
		timeline.PermTimelineManage,
		"perm.shared-capabilities.timeline-entry.read",
		"perm.investigate.artifact.read",
		"perm.investigate.evidence.read",
		"perm.investigate.hypothesis.read",
		"perm.investigate.finding.read",
		"perm.shared-capabilities.telemetry-event.read":
		return true
	default:
		return false
	}
}

func (b *workspaceTimelineSessionBridge) resolvePrincipal(req *http.Request) (timeline.PrincipalIdentity, error) {
	if b == nil || b.tlAuth == nil || b.auth == nil || req == nil {
		return timeline.PrincipalIdentity{}, ErrSessionUnauthorized
	}
	p, err := b.tlAuth(req)
	if err != nil {
		return timeline.PrincipalIdentity{}, err
	}
	if !validScopeRef(p.ActorRef) || !validScopeRef(p.TenantRef) || !validScopeRef(p.EnvironmentRef) {
		return timeline.PrincipalIdentity{}, ErrSessionUnauthorized
	}
	if len(p.AuthorizedTenants) == 0 {
		p.AuthorizedTenants = []string{p.TenantRef}
	}
	if len(p.AuthorizedEnvironments) == 0 {
		p.AuthorizedEnvironments = []string{p.EnvironmentRef}
	}
	if p.CorrelationID == "" {
		p.CorrelationID = "tl-http-" + p.ActorRef
	}
	livePerms := b.auth.GrantedPermissions(p.ActorRef, p.TenantRef, p.EnvironmentRef)
	liveSet := make(map[string]bool, len(livePerms))
	for _, perm := range livePerms {
		if isTimelineAllowedPermNamespace(perm) {
			liveSet[perm] = true
		}
	}
	if len(p.Permissions) == 0 {
		filtered := make([]string, 0, len(liveSet))
		for _, perm := range livePerms {
			if liveSet[perm] {
				filtered = append(filtered, perm)
			}
		}
		p.Permissions = filtered
	} else {
		filtered := make([]string, 0, len(p.Permissions))
		for _, perm := range p.Permissions {
			if liveSet[perm] {
				filtered = append(filtered, perm)
			}
		}
		p.Permissions = filtered
	}
	return p, nil
}

// NewSameOriginInteractiveHTTPHandler composes the preserved read-only legacy endpoints
// (/command/work-queue, /command/incident-detail, /case-timeline — completely unchanged)
// alongside the mounted interactive Command HTML/POST surfaces and interactive Timeline surfaces.
func (w *CommandInvestigateWorkspace) NewSameOriginInteractiveHTTPHandler(
	cmdSessions queue.SessionResolver,
	tlAuth func(*http.Request) (timeline.PrincipalIdentity, error),
	csrfSecret []byte,
) (http.Handler, error) {
	return w.NewSameOriginInteractiveHTTPHandlerWithReturnAuthorizers(cmdSessions, tlAuth, csrfSecret, nil, nil)
}

// NewSameOriginInteractiveHTTPHandlerWithReturnAuthorizers composes the Command & Timeline interactive
// HTTP handler with explicit server-side owner-backed return-route authorizers (F06).
func (w *CommandInvestigateWorkspace) NewSameOriginInteractiveHTTPHandlerWithReturnAuthorizers(
	cmdSessions queue.SessionResolver,
	tlAuth func(*http.Request) (timeline.PrincipalIdentity, error),
	csrfSecret []byte,
	cmdRetAuth queue.CommandReturnAuthorizerFunc,
	tlRetAuth timeline.TimelineReturnAuthorizerFunc,
) (http.Handler, error) {
	if w == nil || cmdSessions == nil || tlAuth == nil {
		return nil, errors.New("workspace and independent command and timeline session resolvers are required")
	}
	if len(csrfSecret) < 32 {
		return nil, errors.New("interactive HTTP handler requires CSRF secret >= 32 bytes")
	}
	legacy, err := w.NewSameOriginHTTPHandler(cmdSessions, tlAuth)
	if err != nil {
		return nil, err
	}
	cmdResolver, err := NewWorkspaceCommandCallerResolver(cmdSessions, w.Auth)
	if err != nil {
		return nil, err
	}
	if cmdRetAuth == nil {
		cmdRetAuth = func(ctx context.Context, caller queue.CommandCallerContext, raw string) (string, bool) {
			switch raw {
			case "/case-timeline":
				if ok, err := w.Auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, queue.PermInvestigateCaseRead); err == nil && ok {
					return raw, true
				}
			case "/investigate/timeline":
				okCase, err1 := w.Auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, queue.PermInvestigateCaseRead)
				okTL, err2 := w.Auth.HasPermission(ctx, caller.ActorRef, caller.TenantRef, caller.EnvironmentRef, "perm.shared-capabilities.timeline-entry.read")
				if err1 == nil && err2 == nil && okCase && okTL {
					return raw, true
				}
			}
			return "", false
		}
	}
	if tlRetAuth == nil {
		tlRetAuth = func(ctx context.Context, p timeline.PrincipalIdentity, raw string) (string, bool) {
			switch raw {
			case "/command/work-queue", "/command/tasks":
				if ok, err := w.Auth.HasPermission(ctx, p.ActorRef, p.TenantRef, p.EnvironmentRef, queue.PermCommandRead); err == nil && ok {
					return raw, true
				}
			case "/command/incidents":
				if ok, err := w.Auth.HasPermission(ctx, p.ActorRef, p.TenantRef, p.EnvironmentRef, queue.PermIncidentRead); err == nil && ok {
					return raw, true
				}
			}
			return "", false
		}
	}
	cmdMut, err := queue.NewCommandMutationsHTTPHandler(queue.CommandMutationsHTTPConfig{
		Sessions:              cmdResolver,
		Store:                 w.CommandStore,
		Owner:                 w.CommandOwner,
		Auth:                  w.CommandOwner,
		QueueSvc:              w.QueueSvc,
		AssignmentSvc:         w.AssignmentSvc,
		OwnershipSvc:          w.OwnershipSvc,
		PrioritySvc:           w.PrioritySvc,
		SLASvc:                w.SLASvc,
		IncidentSvc:           w.IncidentSvc,
		TaskSvc:               w.TaskSvc,
		BulkSvc:               w.BulkSvc,
		EscalationSvc:         w.EscalationSvc,
		ReturnRouteAuthorizer: cmdRetAuth,
		CSRFSecret:            csrfSecret,
	})
	if err != nil {
		return nil, err
	}
	tlBridge := &workspaceTimelineSessionBridge{tlAuth: tlAuth, auth: w.Auth}
	tlProvider, err := timeline.NewCanonicalTimelineProvider(
		tlBridge.resolvePrincipal,
		w.TimelineStore,
		w.CaseBridge,
		&WorkspaceTimelineSourceBridge{auth: w.Auth, cases: w.CaseBridge},
	)
	if err != nil {
		return nil, err
	}
	tlMut, err := timeline.NewTimelineMutationsHTTPHandler(timeline.TimelineMutationsHTTPConfig{
		Sessions:              tlProvider,
		Checker:               tlProvider,
		Catalog:               tlProvider,
		Entries:               tlProvider,
		Sources:               tlProvider,
		Mutations:             w.TimelineMutations,
		ReturnRouteAuthorizer: tlRetAuth,
		CSRFSecret:            csrfSecret,
	})
	if err != nil {
		return nil, err
	}

	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		if r == nil || r.URL == nil {
			http.Error(rw, "request unavailable", http.StatusBadRequest)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/command/work-queue" || p == "/command/incident-detail" || p == "/case-timeline":
			legacy.ServeHTTP(rw, r)
		case p == "/investigate/timeline" || strings.HasPrefix(p, "/investigate/timeline/"):
			tlMut.ServeHTTP(rw, r)
		case strings.HasPrefix(p, "/command/"):
			cmdMut.ServeHTTP(rw, r)
		default:
			http.NotFound(rw, r)
		}
	}), nil
}
