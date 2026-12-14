package contextenvelope

import (
	"context"
	"reflect"
	"strings"
)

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
	Allowed              bool   `json:"allowed"`
	ReturnOrigin         string `json:"return_origin"`
	Scrubbed             bool   `json:"scrubbed"`
	Reason               string `json:"reason"`
	ProtectedRefsVisible bool   `json:"protected_refs_visible"`
	TraceMinimalOnly     bool   `json:"trace_minimal_only"`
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

// ProjectAuthorized runs Project and re-authorizes any surviving ReturnOrigin (and its
// embedded object references) through authorizer, scrubbing inaccessible return routes
// without leaking denied object IDs (AUDIT-L).
func ProjectAuthorized(ctx context.Context, in Input, authorizer ReturnRouteAuthorizer) Result {
	if ctx == nil || ctx.Err() != nil || isNilInterface(authorizer) {
		return masked(StatePermissionDenied, "return-authorizer-required")
	}
	res := Project(in)
	if res.Error != "" || !res.ProtectedRefsVisible || res.ReturnOrigin == "" {
		return res
	}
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
		if err == nil && isSafeCollectionReturnRoute(decision.SafeFallbackRoute) {
			res.ReturnOrigin = decision.SafeFallbackRoute
		} else {
			res.ReturnOrigin = ""
		}
		return res
	}
	return res
}

// EvaluateReturn re-validates scope continuity and re-authorizes the ReturnOrigin
// and any embedded object references at navigation-return time (AUDIT-L).
// Revocation, tenant/environment drift, or inaccessible object references fail closed
// and scrub the protected return route.
func EvaluateReturn(ctx context.Context, envelope Result, current ReturnScope, authorizer ReturnRouteAuthorizer) ReturnEvaluation {
	scrub := func(reason, fallback string) ReturnEvaluation {
		safe := ""
		if isSafeCollectionReturnRoute(fallback) {
			safe = fallback
		}
		return ReturnEvaluation{
			Allowed:              false,
			ReturnOrigin:         safe,
			Scrubbed:             true,
			Reason:               reason,
			ProtectedRefsVisible: false,
			TraceMinimalOnly:     true,
		}
	}

	if ctx == nil || ctx.Err() != nil || isNilInterface(authorizer) {
		return scrub("return-authorizer-required", "")
	}
	if envelope.Error != "" || !envelope.ProtectedRefsVisible ||
		(envelope.State != StateContextValid && envelope.State != StateContextIncompatible) ||
		envelope.ReturnOrigin == "" || !validReturnOrigin(envelope.ReturnOrigin) {
		return scrub("return-origin-unavailable", "")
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
