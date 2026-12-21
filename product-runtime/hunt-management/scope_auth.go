package huntmanagement

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ReferenceResolutionRequest carries the minimum scope/reference tuple passed to
// a canonical owner resolver (Shared Capabilities, Investigate, or Command) to
// resolve a linked object and re-evaluate caller permissions server-side (AUDIT-J).
type ReferenceResolutionRequest struct {
	Kind           ReferenceKind
	ID             string
	Version        string
	TenantRef      string
	EnvironmentRef string
	CorrelationID  string
	Caller         *CallerContext
}

// ResolvedReference is the authoritative owner response for a linked Hunt object.
// Tenant-scoped canonical objects (Query, Hypothesis, Case, Incident) do not require
// EnvironmentRef; execution-bound SearchJob objects MUST carry EnvironmentRef.
type ResolvedReference struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	QueryRef       string
	State          ReferenceState
	Version        string
	ProvenanceRef  string
}

// ReferenceOwnerResolver resolves linked Hunt objects against their canonical owners
// and re-evaluates permissions server-side instead of trusting caller-supplied decisions.
type ReferenceOwnerResolver interface {
	ResolveReference(ctx context.Context, req ReferenceResolutionRequest) (ResolvedReference, error)
}

// ProjectAuthorized produces an authoritative Hunt workspace projection (AUDIT-J):
//   - Requires non-nil active ctx, non-nil ReferenceOwnerResolver, and explicit non-empty AuthorizedEnvironments.
//   - Rejects wildcard/control-character scopes and cross-tenant/cross-environment references.
//   - Resolves EVERY linked object via its canonical owner port (ignoring caller-supplied AccessDecision/State/TenantRef/EnvironmentRef).
//   - Enforces mandatory EnvironmentRef matching on execution-bound ReferenceSearchJob objects,
//     while preserving tenant-only canonical scoping on Query, Hypothesis, Case, and Incident objects
//     (enforcing EnvironmentRef match only when an explicit EnvironmentRef is attached).
//   - Marks Projection.Authoritative = true so consumers cleanly distinguish authoritative projections from local projections.
func ProjectAuthorized(ctx context.Context, in Input, resolver ReferenceOwnerResolver) Result {
	result := Result{AuditRequired: true}
	reject := func(code ErrorCode) Result {
		result.ErrorCode = code
		return result
	}

	if ctx == nil || ctx.Err() != nil || isNilInterface(resolver) {
		return reject(ErrorOwnerResolverRequired)
	}
	if strings.TrimSpace(in.MutationRequested) != "" {
		return reject(ErrorMutationOpenDecision)
	}
	if strings.TrimSpace(in.TenantRef) == "" {
		return reject(ErrorMissingTenant)
	}
	if isWildcardScope(in.TenantRef) || !validScopeRef(in.TenantRef) {
		return reject(ErrorWildcardTenant)
	}
	if !containsValidScope(in.AuthorizedTenants, in.TenantRef) {
		return reject(ErrorCrossTenant)
	}
	if strings.TrimSpace(in.EnvironmentRef) == "" {
		return reject(ErrorMissingEnvironment)
	}
	if isWildcardScope(in.EnvironmentRef) || !validScopeRef(in.EnvironmentRef) {
		return reject(ErrorWildcardEnvironment)
	}
	if len(in.AuthorizedEnvironments) == 0 || !containsValidScope(in.AuthorizedEnvironments, in.EnvironmentRef) {
		return reject(ErrorUnauthorizedEnvironment)
	}
	if strings.TrimSpace(in.Question) == "" {
		return reject(ErrorMissingQuestion)
	}
	if strings.TrimSpace(in.Scope) == "" {
		return reject(ErrorMissingScope)
	}
	start, errStart := time.Parse(time.RFC3339, in.TimeStart)
	end, errEnd := time.Parse(time.RFC3339, in.TimeEnd)
	if errStart != nil || errEnd != nil || !start.Before(end) {
		return reject(ErrorInvalidTimeRange)
	}
	if strings.TrimSpace(in.OwnerRef) == "" {
		return reject(ErrorMissingOwner)
	}

	contributors := make([]string, len(in.ContributorRefs))
	for i, contributor := range in.ContributorRefs {
		if strings.TrimSpace(contributor) == "" {
			return reject(ErrorInvalidContributor)
		}
		contributors[i] = contributor
	}

	projected := make([]ProjectedReference, 0, len(in.References))
	limitations := make([]string, 0, len(in.References))
	visibleQueries := map[string]bool{}
	for _, ref := range in.References {
		owner, ok := canonicalOwner(ref.Kind)
		if !ok || strings.TrimSpace(ref.ID) == "" || isWildcardScope(ref.ID) || !validScopeRef(ref.ID) {
			return reject(ErrorInvalidReference)
		}
		resolved, err := resolver.ResolveReference(ctx, ReferenceResolutionRequest{
			Kind:           ref.Kind,
			ID:             ref.ID,
			Version:        ref.Version,
			TenantRef:      in.TenantRef,
			EnvironmentRef: in.EnvironmentRef,
			CorrelationID:  in.CorrelationID,
			Caller:         in.Caller,
		})
		if err != nil {
			return reject(ErrorOwnerResolutionFailed)
		}
		if !resolved.Exists || !resolved.Allowed {
			return reject(ErrorReferenceAccessDenied)
		}
		if resolved.TenantRef != in.TenantRef {
			return reject(ErrorCrossTenantReference)
		}
		if ref.Kind == ReferenceSearchJob {
			if strings.TrimSpace(resolved.EnvironmentRef) == "" {
				return reject(ErrorMissingReferenceEnvironment)
			}
			if isWildcardScope(resolved.EnvironmentRef) || !validScopeRef(resolved.EnvironmentRef) || resolved.EnvironmentRef != in.EnvironmentRef {
				return reject(ErrorCrossEnvironmentReference)
			}
		} else if resolved.EnvironmentRef != "" {
			if isWildcardScope(resolved.EnvironmentRef) || !validScopeRef(resolved.EnvironmentRef) || resolved.EnvironmentRef != in.EnvironmentRef {
				return reject(ErrorCrossEnvironmentReference)
			}
		}
		switch resolved.State {
		case ReferenceAvailable:
		case ReferenceStale, ReferencePartial, ReferenceUnavailable:
			limitations = append(limitations, string(ref.Kind)+":"+ref.ID+":"+string(resolved.State))
		default:
			return reject(ErrorInvalidReferenceState)
		}
		if ref.Kind == ReferenceQuery {
			visibleQueries[ref.ID] = true
		}
		projected = append(projected, ProjectedReference{
			Kind:           ref.Kind,
			ID:             ref.ID,
			TenantRef:      resolved.TenantRef,
			EnvironmentRef: resolved.EnvironmentRef,
			QueryRef:       resolved.QueryRef,
			State:          resolved.State,
			CanonicalOwner: owner,
			Version:        resolved.Version,
			ProvenanceRef:  resolved.ProvenanceRef,
		})
	}
	for _, ref := range projected {
		if ref.Kind == ReferenceSearchJob &&
			(strings.TrimSpace(ref.QueryRef) == "" || !visibleQueries[ref.QueryRef]) {
			return reject(ErrorSearchJobQueryNotVisible)
		}
	}

	sort.Strings(limitations)
	result.Allowed = true
	result.Projection = &Projection{
		TenantRef:       in.TenantRef,
		EnvironmentRef:  in.EnvironmentRef,
		Question:        in.Question,
		Scope:           in.Scope,
		TimeRange:       TimeRange{Start: in.TimeStart, End: in.TimeEnd},
		OwnerRef:        in.OwnerRef,
		ContributorRefs: contributors,
		References:      projected,
		Limitations:     limitations,
		Complete:        len(limitations) == 0,
		Authoritative:   true,
		CorrelationID:   in.CorrelationID,
	}
	return result
}

func isWildcardScope(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed == "*" || trimmed == "%" || strings.EqualFold(trimmed, "all") ||
		strings.Contains(trimmed, "*") || strings.Contains(trimmed, "%")
}

func validScopeRef(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func containsValidScope(values []string, want string) bool {
	if !validScopeRef(want) || isWildcardScope(want) {
		return false
	}
	for _, value := range values {
		if value == want && validScopeRef(value) && !isWildcardScope(value) {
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
