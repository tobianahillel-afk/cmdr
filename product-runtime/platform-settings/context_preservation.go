package platformsettings

import (
	"context"
	"strings"
	"sync"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

// Canonical Platform Settings tenant/environment permissions from cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md.
const (
	PermPlatformSettingsTenantRead        = "perm.platform-settings.tenant.read"
	PermPlatformSettingsTenantManage      = "perm.platform-settings.tenant.manage"
	PermSettingsTenantRead                = "perm.settings.tenant.read"
	PermSettingsTenantManage              = "perm.settings.tenant.manage"
	PermPlatformSettingsEnvironmentRead   = "perm.platform-settings.environment.read"
	PermPlatformSettingsEnvironmentManage = "perm.platform-settings.environment.manage"
)

// -------------------------------------------------------------------------
// First-Party Fail-Closed OPEN-013 Class2GovernanceGate (§49)
// -------------------------------------------------------------------------

type class2ScopeKey struct {
	tenantID string
	envID    string
	action   string
}

// DefaultClass2GovernanceGate is a first-party, revocable OPEN-013 policy gate.
// It fails CLOSED by default until an explicit non-wildcard authorized scope grants authority.
type DefaultClass2GovernanceGate struct {
	mu      sync.RWMutex
	allowed map[class2ScopeKey]bool
}

// NewDefaultClass2GovernanceGate constructs a fail-closed Class-2 governance gate.
func NewDefaultClass2GovernanceGate() *DefaultClass2GovernanceGate {
	return &DefaultClass2GovernanceGate{allowed: make(map[class2ScopeKey]bool)}
}

// AllowScope explicitly authorizes a non-wildcard (tenant, environment, action) Class-2 scope.
func (g *DefaultClass2GovernanceGate) AllowScope(tenantID, envID, action string) {
	if g == nil || !validIdentifier(tenantID) || isWildcardScope(tenantID) ||
		!validIdentifier(action) || isWildcardScope(action) {
		return
	}
	if envID != "" && (!validIdentifier(envID) || isWildcardScope(envID)) {
		return
	}
	g.mu.Lock()
	g.allowed[class2ScopeKey{tenantID: tenantID, envID: envID, action: action}] = true
	g.mu.Unlock()
}

// RevokeScope immediately revokes a previously authorized Class-2 scope.
func (g *DefaultClass2GovernanceGate) RevokeScope(tenantID, envID, action string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.allowed, class2ScopeKey{tenantID: tenantID, envID: envID, action: action})
	g.mu.Unlock()
}

// EvaluateClass2Authority implements Class2GovernanceGate strictly fail-closed under OPEN-013.
func (g *DefaultClass2GovernanceGate) EvaluateClass2Authority(ctx context.Context, req Class2GovernanceRequest) (bool, string, error) {
	if g == nil || ctx == nil || ctx.Err() != nil {
		return false, "governance-context-unavailable", ErrGovernancePolicyBlocked
	}
	if !validIdentifier(req.TenantID) || isWildcardScope(req.TenantID) ||
		!validIdentifier(req.ActorPrincipalID) || isWildcardScope(req.ActorPrincipalID) ||
		!validIdentifier(req.Action) || isWildcardScope(req.Action) {
		return false, "invalid-governance-request", nil
	}
	if req.EnvironmentID != "" && (!validIdentifier(req.EnvironmentID) || isWildcardScope(req.EnvironmentID)) {
		return false, "invalid-governance-environment", nil
	}
	g.mu.RLock()
	ok := g.allowed[class2ScopeKey{tenantID: req.TenantID, envID: req.EnvironmentID, action: req.Action}]
	g.mu.RUnlock()
	if !ok {
		return false, "OPEN-013: Class-2 governance authority not granted for scope", nil
	}
	return true, "policy-authorized", nil
}

// -------------------------------------------------------------------------
// CAP-SET-004 — Cross-Product Tenant & Environment Context Preservation
// -------------------------------------------------------------------------

type contextCorrelationKey struct{}

// WithContextCorrelationID attaches a sanitized correlation ID to ctx for CAP-SET-004 §20 tracing.
func WithContextCorrelationID(ctx context.Context, correlationID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextCorrelationKey{}, correlationID)
}

func correlationIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(contextCorrelationKey{}).(string); ok {
		return sanitizeAuditField(v)
	}
	return ""
}

// SettingsReturnRouteAuthorizer implements contextenvelope.ReturnRouteAuthorizer
// against live Platform Settings stores and caller AuthContext without creating
// an embedded IAM engine (CAP-SET-004 §4, §19, §21).
type SettingsReturnRouteAuthorizer struct {
	auth    AuthContext
	secrets SecretReferenceStore
	deps    DependencyProjectionStore
}

// NewSettingsReturnRouteAuthorizer binds a verified caller AuthContext and live
// Settings stores for server-side ReturnOrigin re-authorization.
func NewSettingsReturnRouteAuthorizer(auth AuthContext, secrets SecretReferenceStore, deps DependencyProjectionStore) *SettingsReturnRouteAuthorizer {
	return &SettingsReturnRouteAuthorizer{auth: auth, secrets: secrets, deps: deps}
}

// AuthorizeReturnRoute re-authorizes Settings return routes and any embedded
// Secret Reference or Dependency Projection identifiers on live storage.
func (a *SettingsReturnRouteAuthorizer) AuthorizeReturnRoute(ctx context.Context, req contextenvelope.ReturnRouteAuthRequest) (contextenvelope.ReturnRouteAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if err := validateCallerScope(a.auth, req.TenantRef, req.EnvironmentRef); err != nil {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}
	if req.ProductRoot != "settings" {
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false}, nil
	}

	safeRoot := a.safeSettingsFallback()
	switch req.Collection {
	case "", "general", "context":
		if len(req.EmbeddedObjectRefs) == 0 && a.hasAnySettingsRead() {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
	case "tenants":
		if len(req.EmbeddedObjectRefs) == 0 && a.canReadTenants() {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
	case "environments":
		if len(req.EmbeddedObjectRefs) == 0 && a.canReadEnvironments() {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
	case "secrets":
		if !a.canReadSecrets() {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.secrets == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/secrets"}, nil
		}
		refID := req.EmbeddedObjectRefs[0]
		ref, err := a.secrets.Get(ctx, req.TenantRef, refID)
		if err != nil || ref == nil || ref.State == SecretRefStateRevoked {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/secrets"}, nil
		}
		if ref.EnvironmentID != "" && ref.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/secrets"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
	case "dependencies":
		if !a.canReadDependencies() {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
		}
		if len(req.EmbeddedObjectRefs) == 0 {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
		}
		if len(req.EmbeddedObjectRefs) != 1 || a.deps == nil {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/dependencies"}, nil
		}
		depID := req.EmbeddedObjectRefs[0]
		dep, err := a.deps.Get(ctx, req.TenantRef, depID)
		if err != nil || dep == nil || dep.Revoked || !a.auth.CanReadDependencyKind(dep.Kind) {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/dependencies"}, nil
		}
		if dep.EnvironmentID != "" && dep.EnvironmentID != req.EnvironmentRef {
			return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: "/settings/dependencies"}, nil
		}
		return contextenvelope.ReturnRouteAuthDecision{Allowed: true}, nil
	default:
		return contextenvelope.ReturnRouteAuthDecision{Allowed: false, SafeFallbackRoute: safeRoot}, nil
	}
}

func (a *SettingsReturnRouteAuthorizer) canReadSecrets() bool {
	return a.auth.CanReadSecretReference()
}

func (a *SettingsReturnRouteAuthorizer) canReadDependencies() bool {
	return a.auth.CanReadAnyDependency()
}

func (a *SettingsReturnRouteAuthorizer) canReadTenants() bool {
	return a.auth.Permissions[PermPlatformSettingsTenantRead] ||
		a.auth.Permissions[PermPlatformSettingsTenantManage] ||
		a.auth.Permissions[PermSettingsTenantRead] ||
		a.auth.Permissions[PermSettingsTenantManage]
}

func (a *SettingsReturnRouteAuthorizer) canReadEnvironments() bool {
	return a.auth.Permissions[PermPlatformSettingsEnvironmentRead] ||
		a.auth.Permissions[PermPlatformSettingsEnvironmentManage]
}

func (a *SettingsReturnRouteAuthorizer) hasAnySettingsRead() bool {
	return a.canReadSecrets() || a.canReadDependencies() || a.canReadTenants() ||
		a.canReadEnvironments() || a.auth.Permissions[PermSettingsHealthRead]
}

// SettingsMountedRoutes returns the exact HTTP routes genuinely mounted by NewSettingsHTTPHandler (CTX-02 / R-15).
func SettingsMountedRoutes() []contextenvelope.RouteEntry {
	return []contextenvelope.RouteEntry{
		{Path: "/settings/context", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowedQueryParams: []string{"ui_state", "return"}, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		{Path: "/settings/context/project", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		{Path: "/settings/context/evaluate-return", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		{Path: "/settings/secrets", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowObjectSuffix: true, MaxObjectSegments: 1, AllowedQueryParams: []string{"ui_state", "return"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefRead}},
		{Path: "/settings/secrets/register", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefManage}},
		{Path: "/settings/secrets/validate", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefRead}},
		{Path: "/settings/secrets/transition", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefManage}},
		{Path: "/settings/secrets/handoff", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefManage}},
		{Path: "/settings/secrets/external-outcome", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsSecretRefManage}},
		{Path: "/settings/dependencies", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"GET"}, AllowObjectSuffix: true, MaxObjectSegments: 1, AllowedQueryParams: []string{"ui_state", "return", "kind"}, RequiredPermissions: []string{PermPlatformSettingsIntegrationRead}},
		{Path: "/settings/dependencies/upsert", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsIntegrationManage}},
		{Path: "/settings/dependencies/health", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermSettingsHealthRead}},
		{Path: "/settings/dependencies/consumers", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsIntegrationManage}},
		{Path: "/settings/dependencies/revoke", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceMountedHTTP, Methods: []string{"POST"}, RequiredPermissions: []string{PermPlatformSettingsIntegrationManage}},
	}
}

// SettingsRouteRegistry binds mounted Platform Settings HTTP routes (SurfaceMountedHTTP) separately from
// still-unmounted domain surface contracts (/settings, /settings/general, /settings/tenants, /settings/environments, CTX-02 / R-15).
func SettingsRouteRegistry() *contextenvelope.RouteRegistry {
	entries := append(SettingsMountedRoutes(),
		contextenvelope.RouteEntry{Path: "/settings", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		contextenvelope.RouteEntry{Path: "/settings/general", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		contextenvelope.RouteEntry{Path: "/settings/tenants", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermPlatformSettingsTenantRead}},
		contextenvelope.RouteEntry{Path: "/settings/environments", OwnerModule: "platform-settings", Product: "settings", SurfaceKind: contextenvelope.SurfaceDomainContract, RequiredPermissions: []string{PermPlatformSettingsEnvironmentRead}},
	)
	reg, err := contextenvelope.NewRouteRegistry(entries...)
	if err != nil {
		panic("invalid SettingsRouteRegistry: " + err.Error())
	}
	return reg
}

var settingsRegistry = SettingsRouteRegistry()

// RouteRegistry implements contextenvelope.RouteRegistryProvider (CTX-02 / R-15).
func (a *SettingsReturnRouteAuthorizer) RouteRegistry() *contextenvelope.RouteRegistry {
	return settingsRegistry
}

func isSettingsDestinationProduct(dest string) bool {
	switch strings.ToLower(strings.TrimSpace(dest)) {
	case "", "settings", "platform settings", "platform-settings":
		return true
	default:
		return false
	}
}

// AuthorizeDestinationContext computes destination authorization, freshness, and environment
// compatibility strictly server-side from live Settings AuthContext (even when ReturnOrigin == "", CTX-01).
// SettingsReturnRouteAuthorizer authorizes ONLY Settings destinations — foreign DestinationProduct
// transitions MUST supply the destination product's own DestinationContextAuthorizer.
func (a *SettingsReturnRouteAuthorizer) AuthorizeDestinationContext(ctx context.Context, req contextenvelope.DestinationContextAuthRequest) (contextenvelope.DestinationContextAuthDecision, error) {
	if a == nil || ctx == nil || ctx.Err() != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !isSettingsDestinationProduct(req.DestinationProduct) {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if err := validateCallerScope(a.auth, req.DestinationTenantRef, req.EnvironmentRef); err != nil {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	if !a.hasAnySettingsRead() {
		return contextenvelope.DestinationContextAuthDecision{Allowed: false}, nil
	}
	now := time.Now().UTC()
	exp := now.Add(15 * time.Minute)
	envCompat := req.EnvironmentRef == "" || (req.EnvironmentTenantRef == req.DestinationTenantRef &&
		(a.auth.EnvironmentID == "" || a.auth.EnvironmentID == req.EnvironmentRef))
	return contextenvelope.DestinationContextAuthDecision{
		Allowed:                        true,
		ContextFresh:                   true,
		DestinationRequiresEnvironment: false,
		EnvironmentCompatible:          envCompat,
		IssuedAt:                       &now,
		ExpiresAt:                      &exp,
	}, nil
}

func (a *SettingsReturnRouteAuthorizer) safeSettingsFallback() string {
	if a.hasAnySettingsRead() {
		return "/settings"
	}
	return ""
}

// ContextAuditRecord captures minimal non-sensitive diagnostic telemetry for CAP-SET-004 §20
// without ever recording raw payloads, denied object IDs, or secret material.
// In-memory records are diagnostic telemetry only (DiagnosticOnly=true) unless persisted via a durable audit sink (SET-07).
type ContextAuditRecord struct {
	Operation        string    `json:"operation"`
	CorrelationID    string    `json:"correlation_id,omitempty"`
	ActorPrincipalID string    `json:"actor_principal_id"`
	TenantRef        string    `json:"tenant_ref,omitempty"`
	EnvironmentRef   string    `json:"environment_ref,omitempty"`
	SourceProduct    string    `json:"source_product,omitempty"`
	DestProduct      string    `json:"destination_product,omitempty"`
	State            string    `json:"state"`
	Scrubbed         bool      `json:"scrubbed"`
	Reason           string    `json:"reason,omitempty"`
	TraceMinimalOnly bool      `json:"trace_minimal_only"`
	DiagnosticOnly   bool      `json:"diagnostic_only"`
	Timestamp        time.Time `json:"timestamp"`
}

// ContextPreservationService is the canonical Platform Settings service for CAP-SET-004,
// coordinating cross-product Context Envelope projection, return re-authorization, and
// minimal leak-free diagnostic tracing (plus optional durable audit sink).
type ContextPreservationService struct {
	secrets   SecretReferenceStore
	deps      DependencyProjectionStore
	auditSink func(ctx context.Context, ev AdministrativeAuditEvent) error
	now       func() time.Time
	seq       uint64
	mu        sync.Mutex
	audit     []ContextAuditRecord
}

// WithAuditSink attaches a durable audit sink so CAP-SET-004 context events are persisted rather than held only in memory (SET-07).
func (s *ContextPreservationService) WithAuditSink(fn func(ctx context.Context, ev AdministrativeAuditEvent) error) *ContextPreservationService {
	if s != nil {
		s.auditSink = fn
	}
	return s
}

// NewContextPreservationService creates a CAP-SET-004 ContextPreservationService.
func NewContextPreservationService(secrets SecretReferenceStore, deps DependencyProjectionStore) *ContextPreservationService {
	return &ContextPreservationService{
		secrets: secrets,
		deps:    deps,
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// ProjectCrossProductContext computes destination authorization, freshness, environment compatibility,
// and return-route authorization strictly server-side via SettingsReturnRouteAuthorizer (ONLY for Settings
// destinations) or a caller-provided DestinationContextAuthorizer for foreign DestinationProduct transitions,
// NEVER falling back to Settings read permissions to self-authorize foreign products (CTX-01 / CTX-02).
func (s *ContextPreservationService) ProjectCrossProductContext(
	ctx context.Context,
	auth AuthContext,
	in contextenvelope.Input,
	authorizer contextenvelope.ReturnRouteAuthorizer,
) contextenvelope.Result {
	if s == nil {
		return contextenvelope.ProjectAuthorized(ctx, in, nil)
	}
	settingsAuthz := NewSettingsReturnRouteAuthorizer(auth, s.secrets, s.deps)
	var destAuth contextenvelope.DestinationContextAuthorizer
	if isSettingsDestinationProduct(in.DestinationProduct) {
		destAuth = settingsAuthz
	}
	var reg *contextenvelope.RouteRegistry = settingsRegistry
	if authorizer == nil {
		authorizer = settingsAuthz
	} else {
		if da, ok := authorizer.(contextenvelope.DestinationContextAuthorizer); ok {
			destAuth = da
		}
		if rp, ok := authorizer.(contextenvelope.RouteRegistryProvider); ok {
			reg = rp.RouteRegistry()
		}
	}
	return s.projectAndAudit(ctx, auth, in, destAuth, authorizer, reg)
}

// ProjectCrossProductContextWithDestination projects a Context Envelope to a foreign destination
// product using an explicit destination-owned DestinationContextAuthorizer while verifying Settings
// return routes against SettingsReturnRouteAuthorizer (or a caller-supplied returnAuth) and RouteRegistry (CTX-01 / CTX-02).
func (s *ContextPreservationService) ProjectCrossProductContextWithDestination(
	ctx context.Context,
	auth AuthContext,
	in contextenvelope.Input,
	destAuth contextenvelope.DestinationContextAuthorizer,
	returnAuth contextenvelope.ReturnRouteAuthorizer,
) contextenvelope.Result {
	if s == nil {
		return contextenvelope.ProjectAuthorized(ctx, in, nil)
	}
	settingsAuthz := NewSettingsReturnRouteAuthorizer(auth, s.secrets, s.deps)
	var reg *contextenvelope.RouteRegistry = settingsRegistry
	if returnAuth == nil {
		returnAuth = settingsAuthz
	} else if rp, ok := returnAuth.(contextenvelope.RouteRegistryProvider); ok {
		reg = rp.RouteRegistry()
	}
	return s.projectAndAudit(ctx, auth, in, destAuth, returnAuth, reg)
}

func (s *ContextPreservationService) projectAndAudit(
	ctx context.Context,
	auth AuthContext,
	in contextenvelope.Input,
	destAuth contextenvelope.DestinationContextAuthorizer,
	returnAuth contextenvelope.ReturnRouteAuthorizer,
	reg *contextenvelope.RouteRegistry,
) contextenvelope.Result {
	var res contextenvelope.Result
	if err := validateCallerScope(auth, in.DestinationTenantRef, in.EnvironmentRef); err != nil {
		in.DestinationAuthorization = contextenvelope.AuthorizationDeny
		res = contextenvelope.ProjectAuthorized(ctx, in, nil)
	} else {
		res = contextenvelope.ProjectServerAuthorized(ctx, in, destAuth, returnAuth, reg)
	}
	scrubbed := in.ReturnOrigin != "" && res.ReturnOrigin != in.ReturnOrigin
	reason := string(res.Error)
	if reason == "" {
		reason = res.ClearedReason
	}
	s.recordAudit(ctx, ContextAuditRecord{
		Operation:        "context.project",
		CorrelationID:    correlationIDFromContext(ctx),
		ActorPrincipalID: sanitizeAuditActor(auth.PrincipalID),
		TenantRef:        res.TenantRef,
		EnvironmentRef:   res.EnvironmentRef,
		SourceProduct:    sanitizeAuditField(in.SourceProduct),
		DestProduct:      sanitizeAuditField(in.DestinationProduct),
		State:            string(res.State),
		Scrubbed:         scrubbed,
		Reason:           reason,
		TraceMinimalOnly: res.TraceMinimalOnly,
		DiagnosticOnly:   s.auditSink == nil,
		Timestamp:        s.now(),
	})
	return res
}

func cloneStringsPreserveEmpty(src []string, explicit bool) []string {
	if src == nil && !explicit {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// EvaluateCrossProductReturn runs contextenvelope.EvaluateReturn on return navigation
// and records a minimal non-sensitive audit event without leaking denied or foreign IDs.
func (s *ContextPreservationService) EvaluateCrossProductReturn(
	ctx context.Context,
	auth AuthContext,
	envelope contextenvelope.Result,
	authorizer contextenvelope.ReturnRouteAuthorizer,
) contextenvelope.ReturnEvaluation {
	if s == nil {
		return contextenvelope.EvaluateReturn(ctx, envelope, contextenvelope.ReturnScope{}, nil)
	}
	if authorizer == nil {
		authorizer = NewSettingsReturnRouteAuthorizer(auth, s.secrets, s.deps)
	}
	scope := contextenvelope.ReturnScope{
		TenantRef:              auth.TenantID,
		EnvironmentRef:         auth.EnvironmentID,
		AuthorizedTenants:      cloneStringsPreserveEmpty(auth.AuthorizedTenants, auth.ExplicitAuthorizedTenants),
		AuthorizedEnvironments: cloneStringsPreserveEmpty(auth.AuthorizedEnvironments, auth.ExplicitAuthorizedEnvironments),
	}
	// CTX-04: Explicitly empty authorized tenant or environment sets MUST fail closed on return evaluation.
	if (auth.ExplicitAuthorizedTenants || auth.AuthorizedTenants != nil) && !containsExact(auth.AuthorizedTenants, auth.TenantID) {
		scope.TenantRef = ""
		scope.AuthorizedTenants = []string{}
	}
	if (auth.ExplicitAuthorizedEnvironments || auth.AuthorizedEnvironments != nil) && auth.EnvironmentID != "" && !containsExact(auth.AuthorizedEnvironments, auth.EnvironmentID) {
		scope.EnvironmentRef = ""
		scope.AuthorizedEnvironments = []string{}
	}
	eval := contextenvelope.EvaluateReturn(ctx, envelope, scope, authorizer)
	state := "return-allowed"
	if !eval.Allowed {
		state = "return-scrubbed"
	}
	s.recordAudit(ctx, ContextAuditRecord{
		Operation:        "context.evaluate-return",
		CorrelationID:    correlationIDFromContext(ctx),
		ActorPrincipalID: sanitizeAuditActor(auth.PrincipalID),
		TenantRef:        sanitizeAuditField(auth.TenantID),
		EnvironmentRef:   sanitizeAuditField(auth.EnvironmentID),
		State:            state,
		Scrubbed:         eval.Scrubbed,
		Reason:           eval.Reason,
		TraceMinimalOnly: eval.TraceMinimalOnly,
		DiagnosticOnly:   s.auditSink == nil,
		Timestamp:        s.now(),
	})
	return eval
}

// AuditRecords returns a snapshot copy of in-memory diagnostic CAP-SET-004 trace entries (not durable audit proof).
func (s *ContextPreservationService) AuditRecords() []ContextAuditRecord {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ContextAuditRecord, len(s.audit))
	copy(out, s.audit)
	return out
}

// ListContextDiagnosticsForScope returns only diagnostic trace records visible within auth's authorized tenant & environment scope (SET-07).
func (s *ContextPreservationService) ListContextDiagnosticsForScope(auth AuthContext, tenantID string) ([]ContextAuditRecord, error) {
	if s == nil {
		return nil, nil
	}
	if err := validateCallerScope(auth, tenantID, ""); err != nil {
		return nil, err
	}
	if !auth.CanReadSecretReference() && !auth.CanReadAnyDependency() &&
		!auth.HasPermission(PermPlatformSettingsTenantRead) && !auth.HasPermission(PermPlatformSettingsTenantManage) &&
		!auth.HasPermission(PermSettingsTenantRead) && !auth.HasPermission(PermSettingsTenantManage) &&
		!auth.HasPermission(PermPlatformSettingsEnvironmentRead) && !auth.HasPermission(PermPlatformSettingsEnvironmentManage) &&
		!auth.HasPermission(PermSettingsHealthRead) {
		return nil, ErrPermissionDenied
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ContextAuditRecord, 0, len(s.audit))
	for _, rec := range s.audit {
		if rec.TenantRef != tenantID {
			continue
		}
		if rec.EnvironmentRef != "" {
			if err := validateCallerScope(auth, rec.TenantRef, rec.EnvironmentRef); err != nil {
				continue
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *ContextPreservationService) recordAudit(ctx context.Context, rec ContextAuditRecord) {
	s.mu.Lock()
	sink := s.auditSink
	s.mu.Unlock()
	if sink != nil {
		if err := sink(ctx, AdministrativeAuditEvent{
			EventID:          generateRestartSafeID("aud-ctx004", &s.seq),
			CorrelationID:    rec.CorrelationID,
			ActorPrincipalID: rec.ActorPrincipalID,
			TenantID:         rec.TenantRef,
			EnvironmentID:    rec.EnvironmentRef,
			Action:           rec.Operation,
			Outcome:          rec.State,
			Reason:           rec.Reason,
			Timestamp:        rec.Timestamp,
		}); err != nil {
			rec.DiagnosticOnly = true
		}
	}
	s.mu.Lock()
	const maxAuditRecords = 1024
	if len(s.audit) >= maxAuditRecords {
		s.audit = append(s.audit[1:], rec)
	} else {
		s.audit = append(s.audit, rec)
	}
	s.mu.Unlock()
}

func sanitizeAuditActor(actor string) string {
	if validIdentifier(actor) && !isWildcardScope(actor) {
		return actor
	}
	return "unknown"
}

func sanitizeAuditField(v string) string {
	tr := strings.TrimSpace(v)
	if len(tr) == 0 || len(tr) > 64 || containsRawSecretMaterial(tr) || isWildcardScope(tr) {
		return ""
	}
	if validIdentifier(tr) {
		return tr
	}
	return ""
}
