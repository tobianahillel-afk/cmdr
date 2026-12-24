package contextenvelope

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// RouteSurfaceKind distinguishes genuinely mounted HTTP routes from logical domain
// surface contracts that do not expose an HTTP endpoint in this repository (CTX-02 / R-15).
type RouteSurfaceKind string

const (
	SurfaceMountedHTTP    RouteSurfaceKind = "mounted-http"
	SurfaceDomainContract RouteSurfaceKind = "domain-surface-contract"
)

// RouteEntry describes one canonical product surface bound to its owning module,
// surface kind, HTTP methods (when mounted), allowed query parameters, and required permissions.
type RouteEntry struct {
	Path                string           `json:"path"`
	OwnerModule         string           `json:"owner_module"`
	Product             string           `json:"product"`
	SurfaceKind         RouteSurfaceKind `json:"surface_kind"`
	Methods             []string         `json:"methods,omitempty"`
	AllowedQueryParams  []string         `json:"allowed_query_params,omitempty"`
	RequiredPermissions []string         `json:"required_permissions,omitempty"`
	AllowObjectSuffix   bool             `json:"allow_object_suffix,omitempty"`
	MaxObjectSegments   int              `json:"max_object_segments,omitempty"`
}

// RouteRegistry is an immutable, fail-closed registry of real application routes
// and logical domain surface contracts (CTX-02 / R-15). Unregistered routes are rejected.
type RouteRegistry struct {
	exact map[string]RouteEntry
	order []string
}

// RouteRegistryProvider may be implemented by a ReturnRouteAuthorizer to bind
// ProjectAuthorized and EvaluateReturn strictly to registered application routes.
type RouteRegistryProvider interface {
	RouteRegistry() *RouteRegistry
}

func cloneRouteEntry(in RouteEntry) RouteEntry {
	out := in
	if len(in.Methods) > 0 {
		out.Methods = append([]string(nil), in.Methods...)
	}
	if len(in.AllowedQueryParams) > 0 {
		out.AllowedQueryParams = append([]string(nil), in.AllowedQueryParams...)
	}
	if len(in.RequiredPermissions) > 0 {
		out.RequiredPermissions = append([]string(nil), in.RequiredPermissions...)
	}
	return out
}

func validateRouteEntry(e RouteEntry) error {
	if e.Path == "" || !validReturnOrigin(e.Path) {
		return fmt.Errorf("invalid route path %q", e.Path)
	}
	if strings.TrimSpace(e.OwnerModule) == "" || strings.TrimSpace(e.Product) == "" {
		return fmt.Errorf("route %q requires owner_module and product", e.Path)
	}
	switch e.SurfaceKind {
	case SurfaceMountedHTTP:
		if len(e.Methods) == 0 {
			return fmt.Errorf("mounted HTTP route %q requires at least one HTTP method", e.Path)
		}
		for _, m := range e.Methods {
			if m != "GET" && m != "POST" && m != "PUT" && m != "PATCH" && m != "DELETE" {
				return fmt.Errorf("mounted HTTP route %q has unsupported method %q", e.Path, m)
			}
		}
	case SurfaceDomainContract:
		if len(e.Methods) > 0 {
			return fmt.Errorf("domain surface contract %q must not claim HTTP methods", e.Path)
		}
	default:
		return fmt.Errorf("route %q has invalid surface kind %q", e.Path, e.SurfaceKind)
	}
	if e.AllowObjectSuffix {
		if e.MaxObjectSegments < 1 || e.MaxObjectSegments > 3 {
			return fmt.Errorf("route %q with AllowObjectSuffix requires MaxObjectSegments in [1,3]", e.Path)
		}
	} else if e.MaxObjectSegments != 0 {
		return fmt.Errorf("route %q without AllowObjectSuffix must have MaxObjectSegments == 0", e.Path)
	}
	return nil
}

// NewRouteRegistry validates and builds an immutable RouteRegistry.
func NewRouteRegistry(entries ...RouteEntry) (*RouteRegistry, error) {
	if len(entries) == 0 {
		return nil, errors.New("route registry requires at least one route entry")
	}
	exact := make(map[string]RouteEntry, len(entries))
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		if err := validateRouteEntry(entry); err != nil {
			return nil, err
		}
		if _, dup := exact[entry.Path]; dup {
			return nil, fmt.Errorf("duplicate route entry %q", entry.Path)
		}
		exact[entry.Path] = cloneRouteEntry(entry)
		order = append(order, entry.Path)
	}
	sort.Strings(order)
	return &RouteRegistry{exact: exact, order: order}, nil
}

// Merge combines multiple RouteRegistries into one immutable registry, rejecting duplicate paths.
func MergeRouteRegistries(registries ...*RouteRegistry) (*RouteRegistry, error) {
	var merged []RouteEntry
	for _, reg := range registries {
		if reg == nil {
			continue
		}
		merged = append(merged, reg.Entries()...)
	}
	return NewRouteRegistry(merged...)
}

// Entries returns a deterministic sorted copy of all registered route entries.
func (r *RouteRegistry) Entries() []RouteEntry {
	if r == nil {
		return nil
	}
	out := make([]RouteEntry, 0, len(r.order))
	for _, p := range r.order {
		out = append(out, cloneRouteEntry(r.exact[p]))
	}
	return out
}

// Lookup resolves origin against registered routes (exact path first, then longest
// matching prefix with AllowObjectSuffix=true within MaxObjectSegments).
func (r *RouteRegistry) Lookup(origin string) (RouteEntry, []string, bool) {
	if r == nil || origin == "" || !validReturnOrigin(origin) {
		return RouteEntry{}, nil, false
	}
	if e, ok := r.exact[origin]; ok {
		return cloneRouteEntry(e), nil, true
	}
	segments := strings.Split(origin[1:], "/")
	for prefixLen := len(segments) - 1; prefixLen >= 1; prefixLen-- {
		prefix := "/" + strings.Join(segments[:prefixLen], "/")
		e, ok := r.exact[prefix]
		if !ok || !e.AllowObjectSuffix {
			continue
		}
		suffix := segments[prefixLen:]
		if len(suffix) >= 1 && len(suffix) <= e.MaxObjectSegments {
			return cloneRouteEntry(e), append([]string(nil), suffix...), true
		}
	}
	return RouteEntry{}, nil, false
}

// IsMountedHTTP returns true ONLY if origin resolves to a genuinely mounted HTTP route.
func (r *RouteRegistry) IsMountedHTTP(origin string) bool {
	e, _, ok := r.Lookup(origin)
	return ok && e.SurfaceKind == SurfaceMountedHTTP
}
