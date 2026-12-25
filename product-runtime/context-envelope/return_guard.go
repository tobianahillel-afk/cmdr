package contextenvelope

import (
	"context"
	"reflect"
	"strings"
	"time"
)

// DestinationContextAuthRequest carries the raw context transition parameters to a
// server-side DestinationContextAuthorizer so destination authorization, freshness,
// and environment compatibility are ALWAYS computed server-side (CTX-01).
type DestinationContextAuthRequest struct {
	SourceProduct        string
	DestinationProduct   string
	SourceTenantRef      string
	DestinationTenantRef string
	EnvironmentRef       string
	EnvironmentTenantRef string
	ReturnOrigin         string
}

// DestinationContextAuthDecision is the authoritative server-computed verdict for a
// cross-product navigation projection. Client-supplied Allow/ContextFresh/EnvironmentCompatible
// flags are NEVER accepted when a DestinationContextAuthorizer is wired (CTX-01).
type DestinationContextAuthDecision struct {
	Allowed                        bool
	ContextFresh                   bool
	DestinationRequiresEnvironment bool
	EnvironmentCompatible          bool
	IssuedAt                       *time.Time
	ExpiresAt                      *time.Time
}

// DestinationContextAuthorizer independently computes destination authorization,
// context freshness, environment requirements, and environment compatibility server-side,
// even when ReturnOrigin is empty (CTX-01).
type DestinationContextAuthorizer interface {
	AuthorizeDestinationContext(ctx context.Context, req DestinationContextAuthRequest) (DestinationContextAuthDecision, error)
}

// ReturnRouteAuthRequest carries canonical route components and any embedded
// object reference segments to a server-side ReturnRouteAuthorizer (AUDIT-L).
type ReturnRouteAuthRequest struct {
	TenantRef          string
	EnvironmentRef     string
	SourceProduct      string
	DestinationProduct string
	ReturnOrigin       string
	ProductRoot        string
	Collection         string
	EmbeddedObjectRefs []string
}

// ReturnRouteAuthDecision is the authoritative server-side permission verdict for
// preserving or returning to a ReturnOrigin route. SafeFallbackRoute, when provided
// on denial, is only accepted if it is a canonical non-object collection route.
type ReturnRouteAuthDecision struct {
	Allowed           bool
	SafeFallbackRoute string
}

// ReturnRouteAuthorizer re-evaluates caller permissions for a canonical ReturnOrigin
// route and every object reference embedded in its path segments (AUDIT-L).
type ReturnRouteAuthorizer interface {
	AuthorizeReturnRoute(ctx context.Context, req ReturnRouteAuthRequest) (ReturnRouteAuthDecision, error)
}

// ReturnScope identifies the caller's live authorized scope when executing a return
// transition back to a previously projected ReturnOrigin.
type ReturnScope struct {
	TenantRef              string
	EnvironmentRef         string
	AuthorizedTenants      []string
	AuthorizedEnvironments []string
}

// ReturnEvaluation is the deterministic outcome of re-authorizing a ReturnOrigin on return.
type ReturnEvaluation struct {
	Allowed              bool             `json:"allowed"`
	ReturnOrigin         string           `json:"return_origin"`
	Scrubbed             bool             `json:"scrubbed"`
	Reason               string           `json:"reason"`
	ProtectedRefsVisible bool             `json:"protected_refs_visible"`
	TraceMinimalOnly     bool             `json:"trace_minimal_only"`
	ReturnSurfaceKind    RouteSurfaceKind `json:"return_surface_kind,omitempty"`
}

// ExtractReturnRouteRefs validates origin against the canonical route allowlist and
// extracts its product root, optional collection segment, and any embedded object
// reference segments (segments[2:]).
func ExtractReturnRouteRefs(origin string) (productRoot, collection string, objectRefs []string, ok bool) {
	if origin == "" || !validReturnOrigin(origin) {
		return "", "", nil, false
	}
	segments := strings.Split(origin[1:], "/")
	productRoot = segments[0]
	if len(segments) >= 2 {
		collection = segments[1]
	}
	if len(segments) >= 3 {
		objectRefs = append([]string(nil), segments[2:]...)
	}
	return productRoot, collection, objectRefs, true
}

// isSafeCollectionReturnRoute returns true strictly for canonical 1- or 2-segment
// product collection routes containing zero embedded object identifiers.
func isSafeCollectionReturnRoute(route string) bool {
	if route == "" || !validReturnOrigin(route) {
		return false
	}
	segments := strings.Split(route[1:], "/")
	return len(segments) >= 1 && len(segments) <= 2
}

// ProjectAuthorized runs server-side destination authorization (requiring authorizer
// to implement DestinationContextAuthorizer, EVEN when ReturnOrigin is empty — CTX-01),
// runs Project, enforces a non-nil RouteRegistry (CTX-02 / R-15), and re-authorizes
// any surviving ReturnOrigin (and its embedded object references) through authorizer,
// scrubbing inaccessible or unregistered return routes without leaking denied object IDs.
func ProjectAuthorized(ctx context.Context, in Input, authorizer ReturnRouteAuthorizer) Result {
	if ctx == nil || ctx.Err() != nil || isNilInterface(authorizer) {
		return masked(StatePermissionDenied, "return-authorizer-required")
	}
	destAuth, ok := authorizer.(DestinationContextAuthorizer)
	if !ok || isNilInterface(destAuth) {
		return masked(StatePermissionDenied, "destination-authorizer-required")
	}
	var reg *RouteRegistry
	if rp, ok := authorizer.(RouteRegistryProvider); ok && !isNilInterface(rp) {
		reg = rp.RouteRegistry()
	}
	return projectWithServerAuth(ctx, in, destAuth, authorizer, reg)
}

// ProjectServerAuthorized is the strict server-computed projection entry point required
// by CTX-01 & CTX-02: it REQUIRES a non-nil DestinationContextAuthorizer, ReturnRouteAuthorizer,
// and RouteRegistry (never bypassing registry validation via reg == nil), and ignores all
// client-supplied Allow/ContextFresh/EnvironmentCompatible flags (even when ReturnOrigin == "").
func ProjectServerAuthorized(
	ctx context.Context,
	in Input,
	destAuth DestinationContextAuthorizer,
	returnAuth ReturnRouteAuthorizer,
	reg *RouteRegistry,
) Result {
	if ctx == nil || ctx.Err() != nil || isNilInterface(destAuth) || isNilInterface(returnAuth) || reg == nil {
		return masked(StatePermissionDenied, "server-authorizer-required")
	}
	return projectWithServerAuth(ctx, in, destAuth, returnAuth, reg)
}

func projectWithServerAuth(
	ctx context.Context,
	in Input,
	destAuth DestinationContextAuthorizer,
	returnAuth ReturnRouteAuthorizer,
	reg *RouteRegistry,
) Result {
	if reg == nil {
		return masked(StatePermissionDenied, "route-registry-required")
	}
	// Syntactic & source-missing guards run before server PDP calls so malformed inputs
	// return deterministic contract ErrorCodes without probing owners.
	if !validReturnOrigin(in.ReturnOrigin) {
		return invalid(ErrorUnsafeReturnOrigin)
	}
	if in.SourceTenantRef == "" {
		return masked(StateSourceMissing, "source-missing")
	}
	if !validReference(in.SourceTenantRef) || !validReference(in.DestinationTenantRef) {
		return invalid(ErrorInvalidTenantRef)
	}

	// CTX-01: Overwrite ALL declarative client flags with server-computed authority,
	// unconditionally even when in.ReturnOrigin == "".
	decision, err := destAuth.AuthorizeDestinationContext(ctx, DestinationContextAuthRequest{
		SourceProduct:        in.SourceProduct,
		DestinationProduct:   in.DestinationProduct,
		SourceTenantRef:      in.SourceTenantRef,
		DestinationTenantRef: in.DestinationTenantRef,
		EnvironmentRef:       in.EnvironmentRef,
		EnvironmentTenantRef: in.EnvironmentTenantRef,
		ReturnOrigin:         in.ReturnOrigin,
	})
	if err != nil || !decision.Allowed {
		return masked(StatePermissionDenied, "permission-denied")
	}
	if decision.IssuedAt != nil && decision.ExpiresAt != nil && !decision.ExpiresAt.After(*decision.IssuedAt) {
		return masked(StateExpired, "expired")
	}
	in.DestinationAuthorization = AuthorizationAllow
	in.ContextFresh = decision.ContextFresh
	in.DestinationRequiresEnvironment = decision.DestinationRequiresEnvironment
	in.EnvironmentCompatible = decision.EnvironmentCompatible

	res := projectReturnOnly(ctx, in, returnAuth, reg)
	if res.Error == "" && res.ProtectedRefsVisible {
		res.ServerAuthorized = true
		if decision.IssuedAt != nil {
			t := decision.IssuedAt.UTC()
			res.IssuedAt = &t
		}
		if decision.ExpiresAt != nil {
			t := decision.ExpiresAt.UTC()
			res.ExpiresAt = &t
		}
	}
	return res
}

func projectReturnOnly(ctx context.Context, in Input, authorizer ReturnRouteAuthorizer, reg *RouteRegistry) Result {
	res := Project(in)
	if res.Error != "" || !res.ProtectedRefsVisible || res.ReturnOrigin == "" {
		return res
	}
	if reg == nil {
		res.ReturnOrigin = ""
		res.ReturnSurfaceKind = ""
		return res
	}
	acceptFallback := func(route string) (string, RouteSurfaceKind) {
		if !isSafeCollectionReturnRoute(route) {
			return "", ""
		}
		entry, suffix, ok := reg.Lookup(route)
		if !ok || len(suffix) != 0 {
			return "", ""
		}
		return route, entry.SurfaceKind
	}
	entry, _, registered := reg.Lookup(res.ReturnOrigin)
	if !registered {
		res.ReturnOrigin = ""
		return res
	}
	surfaceKind := entry.SurfaceKind
	root, collection, refs, ok := ExtractReturnRouteRefs(res.ReturnOrigin)
	if !ok {
		res.ReturnOrigin = ""
		return res
	}
	decision, err := authorizer.AuthorizeReturnRoute(ctx, ReturnRouteAuthRequest{
		TenantRef:          res.TenantRef,
		EnvironmentRef:     res.EnvironmentRef,
		SourceProduct:      in.SourceProduct,
		DestinationProduct: in.DestinationProduct,
		ReturnOrigin:       res.ReturnOrigin,
		ProductRoot:        root,
		Collection:         collection,
		EmbeddedObjectRefs: refs,
	})
	if err != nil || !decision.Allowed {
		if err == nil {
			fb, fbKind := acceptFallback(decision.SafeFallbackRoute)
			res.ReturnOrigin = fb
			res.ReturnSurfaceKind = fbKind
		} else {
			res.ReturnOrigin = ""
			res.ReturnSurfaceKind = ""
		}
		return res
	}
	res.ReturnSurfaceKind = surfaceKind
	return res
}

// EvaluateReturn re-validates scope continuity, server-issued expiry, RouteRegistry
// membership (when provided), and live re-authorization of the ReturnOrigin and any
// embedded object references at navigation-return time (AUDIT-L / CTX-01..03).
func EvaluateReturn(ctx context.Context, envelope Result, current ReturnScope, authorizer ReturnRouteAuthorizer) ReturnEvaluation {
	return EvaluateReturnAt(ctx, time.Now().UTC(), envelope, current, authorizer)
}

// EvaluateReturnAt executes EvaluateReturn deterministically at a caller-supplied clock instant.
// A06: RouteRegistry is MANDATORY (fail-closed with "route-registry-required" when nil).
func EvaluateReturnAt(ctx context.Context, now time.Time, envelope Result, current ReturnScope, authorizer ReturnRouteAuthorizer) ReturnEvaluation {
	var reg *RouteRegistry
	if rp, ok := authorizer.(RouteRegistryProvider); ok && !isNilInterface(rp) {
		reg = rp.RouteRegistry()
	}
	scrub := func(reason, fallback string) ReturnEvaluation {
		safe := ""
		var safeKind RouteSurfaceKind
		if reg != nil && isSafeCollectionReturnRoute(fallback) {
			if entry, suffix, ok := reg.Lookup(fallback); ok && len(suffix) == 0 {
				safe = fallback
				safeKind = entry.SurfaceKind
			}
		}
		return ReturnEvaluation{
			Allowed:              false,
			ReturnOrigin:         safe,
			Scrubbed:             true,
			Reason:               reason,
			ProtectedRefsVisible: false,
			TraceMinimalOnly:     true,
			ReturnSurfaceKind:    safeKind,
		}
	}

	if ctx == nil || ctx.Err() != nil || isNilInterface(authorizer) {
		return scrub("return-authorizer-required", "")
	}
	if reg == nil {
		return scrub("route-registry-required", "")
	}
	if envelope.Error != "" || !envelope.ProtectedRefsVisible ||
		(envelope.State != StateContextValid && envelope.State != StateContextIncompatible) ||
		envelope.ReturnOrigin == "" || !validReturnOrigin(envelope.ReturnOrigin) {
		return scrub("return-origin-unavailable", "")
	}
	if envelope.IssuedAt != nil && envelope.ExpiresAt != nil && !envelope.ExpiresAt.After(*envelope.IssuedAt) {
		return scrub("context-expired", "")
	}
	if envelope.ExpiresAt != nil && !now.UTC().Before(envelope.ExpiresAt.UTC()) {
		return scrub("context-expired", "")
	}
	if envelope.State == StateContextIncompatible && scrubObjectReturnOrigin(envelope.ReturnOrigin) != envelope.ReturnOrigin {
		return scrub("return-origin-unavailable", "")
	}
	if !validReference(current.TenantRef) || !containsValidReference(current.AuthorizedTenants, current.TenantRef) ||
		envelope.TenantRef != current.TenantRef {
		return scrub("tenant-changed", "")
	}
	if current.EnvironmentRef != "" {
		if !validReference(current.EnvironmentRef) ||
			!containsValidReference(current.AuthorizedEnvironments, current.EnvironmentRef) {
			return scrub("environment-changed", "")
		}
	}
	if envelope.EnvironmentRef != "" {
		if current.EnvironmentRef == "" || envelope.EnvironmentRef != current.EnvironmentRef {
			return scrub("environment-changed", "")
		}
	}

	entry, _, registered := reg.Lookup(envelope.ReturnOrigin)
	if !registered {
		return scrub("route-unregistered", "")
	}
	surfaceKind := entry.SurfaceKind

	root, collection, refs, ok := ExtractReturnRouteRefs(envelope.ReturnOrigin)
	if !ok {
		return scrub("return-origin-unavailable", "")
	}
	decision, err := authorizer.AuthorizeReturnRoute(ctx, ReturnRouteAuthRequest{
		TenantRef:          current.TenantRef,
		EnvironmentRef:     current.EnvironmentRef,
		ReturnOrigin:       envelope.ReturnOrigin,
		ProductRoot:        root,
		Collection:         collection,
		EmbeddedObjectRefs: refs,
	})
	if err != nil {
		return scrub("return-authorization-failed", "")
	}
	if !decision.Allowed {
		return scrub("return-permission-denied", decision.SafeFallbackRoute)
	}
	return ReturnEvaluation{
		Allowed:              true,
		ReturnOrigin:         envelope.ReturnOrigin,
		Scrubbed:             false,
		Reason:               "",
		ProtectedRefsVisible: true,
		TraceMinimalOnly:     false,
		ReturnSurfaceKind:    surfaceKind,
	}
}

func containsValidReference(values []string, want string) bool {
	if !validReference(want) {
		return false
	}
	for _, value := range values {
		if value == want && validReference(value) {
			return true
		}
	}
	return false
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
