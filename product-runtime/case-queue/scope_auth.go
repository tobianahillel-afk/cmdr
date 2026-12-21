package casequeue

import (
	"context"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ResolvedSavedView is the authoritative Shared Capabilities resolution of a Saved View
// and its field/filter/sort permissions (OBJ-SAVED_VIEW).
type ResolvedSavedView struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	Version        string
	Fields         []SavedViewField
	Filters        []SavedViewFilter
	Sort           []SavedViewSort
}

// ResolvedCase is the authoritative Investigate resolution of a Case snapshot (OBJ-CASE).
type ResolvedCase struct {
	Exists            bool
	Allowed           bool
	TenantRef         string
	EnvironmentRef    string
	HumanID           string
	Title             string
	Status            string
	Owner             string
	NextAction        string
	UpdatedAt         string
	Freshness         string
	ActivityState     string
	LinkedIncidentIDs []string
}

// ResolvedIncident is the authoritative Command resolution of optional Incident context (OBJ-INCIDENT).
type ResolvedIncident struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	State          string
	Priority       string
	Impact         string
	Owner          string
	UpdatedAt      string
	LinkedCaseIDs  []string
}

// ResolvedFinding is the authoritative Investigate resolution of a Case-linked Finding (OBJ-FINDING).
type ResolvedFinding struct {
	Exists         bool
	Allowed        bool
	TenantRef      string
	EnvironmentRef string
	CaseID         string
	State          string
	Status         string
	UpdatedAt      string
}

// CaseQueueOwnerResolver resolves Saved Views (Shared Capabilities), Cases & Findings (Investigate),
// and optional Incident context (Command) server-side instead of trusting caller-asserted flags (AUDIT-J).
type CaseQueueOwnerResolver interface {
	ResolveSavedView(ctx context.Context, tenantRef, viewID, version string) (ResolvedSavedView, error)
	ResolveCase(ctx context.Context, tenantRef, caseID string) (ResolvedCase, error)
	ResolveIncident(ctx context.Context, tenantRef, incidentID string) (ResolvedIncident, error)
	ResolveFinding(ctx context.Context, tenantRef, caseID, findingID string) (ResolvedFinding, error)
}

func resolveAuthorizedInput(ctx context.Context, in Input, resolver CaseQueueOwnerResolver) (Input, ErrorCode) {
	if ctx == nil || ctx.Err() != nil || isNilInterface(resolver) {
		return Input{}, ErrorOwnerResolverRequired
	}
	if strings.TrimSpace(in.MutationRequested) != "" {
		return Input{}, ErrorMutationOpenDecision
	}
	if in.ExportRequested {
		return Input{}, ErrorExportForbidden
	}
	if in.WorkQueueAggregationRequested {
		return Input{}, ErrorWorkQueueAggregationForbidden
	}
	if strings.TrimSpace(in.TenantRef) == "" {
		return Input{}, ErrorMissingTenant
	}
	if isWildcardScope(in.TenantRef) || !validScopeRef(in.TenantRef) {
		return Input{}, ErrorWildcardTenant
	}
	if !containsValidScope(in.AuthorizedTenants, in.TenantRef) {
		return Input{}, ErrorCrossTenant
	}
	if strings.TrimSpace(in.EnvironmentRef) == "" {
		return Input{}, ErrorMissingEnvironment
	}
	if isWildcardScope(in.EnvironmentRef) || !validScopeRef(in.EnvironmentRef) {
		return Input{}, ErrorWildcardEnvironment
	}
	if len(in.AuthorizedEnvironments) == 0 || !containsValidScope(in.AuthorizedEnvironments, in.EnvironmentRef) {
		return Input{}, ErrorUnauthorizedEnvironment
	}

	resolvedIn := cloneInputForSavedView(in)
	if in.SavedView != nil {
		view := in.SavedView
		if strings.TrimSpace(view.ID) == "" || isWildcardScope(view.ID) || !validScopeRef(view.ID) {
			return Input{}, ErrorMissingSavedViewID
		}
		if strings.TrimSpace(view.Version) == "" {
			return Input{}, ErrorMissingSavedViewVersion
		}
		rv, err := resolver.ResolveSavedView(ctx, in.TenantRef, view.ID, view.Version)
		if err != nil {
			return Input{}, ErrorOwnerResolutionFailed
		}
		if !rv.Exists || !rv.Allowed {
			resolvedIn.SavedView = &SavedView{
				ID: view.ID, TenantRef: in.TenantRef, Version: view.Version, AccessDecision: "deny",
			}
		} else {
			if rv.TenantRef != in.TenantRef {
				return Input{}, ErrorCrossTenantSavedView
			}
			if rv.EnvironmentRef != "" {
				if isWildcardScope(rv.EnvironmentRef) || !validScopeRef(rv.EnvironmentRef) || rv.EnvironmentRef != in.EnvironmentRef {
					return Input{}, ErrorCrossEnvironmentSavedView
				}
			}
			version := rv.Version
			if strings.TrimSpace(version) == "" {
				return Input{}, ErrorMissingSavedViewVersion
			}
			// R-12: Exact requested Saved View version match is mandatory (never silently substitute another version).
			if version != view.Version {
				return Input{}, ErrorSavedViewVersionMismatch
			}
			resolvedIn.SavedView = &SavedView{
				ID:             view.ID,
				TenantRef:      rv.TenantRef,
				EnvironmentRef: rv.EnvironmentRef,
				Version:        version,
				AccessDecision: "allow",
				Fields:         append([]SavedViewField{}, rv.Fields...),
				Filters:        cloneSavedViewFilters(rv.Filters),
				Sort:           append([]SavedViewSort{}, rv.Sort...),
			}
		}
	}

	resolvedCases := make([]CaseSnapshot, 0, len(in.Cases))
	for _, item := range in.Cases {
		if strings.TrimSpace(item.ID) == "" || isWildcardScope(item.ID) || !validScopeRef(item.ID) {
			return Input{}, ErrorMissingCaseID
		}
		rc, err := resolver.ResolveCase(ctx, in.TenantRef, item.ID)
		if err != nil {
			return Input{}, ErrorOwnerResolutionFailed
		}
		if !rc.Exists || !rc.Allowed {
			resolvedCases = append(resolvedCases, CaseSnapshot{
				ID: item.ID, TenantRef: in.TenantRef, AccessDecision: "deny",
			})
			continue
		}
		if rc.TenantRef != in.TenantRef {
			return Input{}, ErrorCrossTenantCase
		}
		if rc.EnvironmentRef != "" {
			if isWildcardScope(rc.EnvironmentRef) || !validScopeRef(rc.EnvironmentRef) || rc.EnvironmentRef != in.EnvironmentRef {
				return Input{}, ErrorCrossEnvironmentCase
			}
		}
		snap := CaseSnapshot{
			ID:             item.ID,
			TenantRef:      rc.TenantRef,
			EnvironmentRef: rc.EnvironmentRef,
			HumanID:        rc.HumanID,
			Title:          rc.Title,
			Status:         rc.Status,
			Owner:          rc.Owner,
			NextAction:     rc.NextAction,
			UpdatedAt:      rc.UpdatedAt,
			AccessDecision: "allow",
			Freshness:      rc.Freshness,
			ActivityState:  rc.ActivityState,
		}
		if item.Incident != nil {
			if strings.TrimSpace(item.Incident.ID) == "" || isWildcardScope(item.Incident.ID) || !validScopeRef(item.Incident.ID) {
				return Input{}, ErrorInvalidIncidentState
			}
			ri, iErr := resolver.ResolveIncident(ctx, in.TenantRef, item.Incident.ID)
			if iErr != nil {
				return Input{}, ErrorOwnerResolutionFailed
			}
			if !ri.Exists || !ri.Allowed {
				snap.Incident = &IncidentContext{
					ID: item.Incident.ID, TenantRef: in.TenantRef, AccessDecision: "deny",
				}
			} else {
				if ri.TenantRef != in.TenantRef {
					return Input{}, ErrorCrossTenantIncident
				}
				if ri.EnvironmentRef != "" {
					if isWildcardScope(ri.EnvironmentRef) || !validScopeRef(ri.EnvironmentRef) || ri.EnvironmentRef != in.EnvironmentRef {
						return Input{}, ErrorCrossEnvironmentIncident
					}
				}
				// INV-C07 / R-11: Verify canonical Case <-> Incident association instead of trusting
				// two individually accessible IDs supplied by the caller.
				if !containsValidScope(rc.LinkedIncidentIDs, item.Incident.ID) {
					return Input{}, ErrorIncidentCaseMismatch
				}
				if len(ri.LinkedCaseIDs) > 0 && !containsValidScope(ri.LinkedCaseIDs, item.ID) {
					return Input{}, ErrorIncidentCaseMismatch
				}
				snap.Incident = &IncidentContext{
					ID:             item.Incident.ID,
					TenantRef:      ri.TenantRef,
					EnvironmentRef: ri.EnvironmentRef,
					AccessDecision: "allow",
					State:          ri.State,
					Priority:       ri.Priority,
					Impact:         ri.Impact,
					Owner:          ri.Owner,
					UpdatedAt:      ri.UpdatedAt,
				}
			}
		}
		for _, f := range item.Findings {
			if strings.TrimSpace(f.ID) == "" || isWildcardScope(f.ID) || !validScopeRef(f.ID) {
				return Input{}, ErrorInvalidFindingState
			}
			rf, fErr := resolver.ResolveFinding(ctx, in.TenantRef, item.ID, f.ID)
			if fErr != nil {
				return Input{}, ErrorOwnerResolutionFailed
			}
			if !rf.Exists || !rf.Allowed {
				snap.Findings = append(snap.Findings, FindingContext{
					ID: f.ID, TenantRef: in.TenantRef, CaseID: item.ID, AccessDecision: "deny",
				})
				continue
			}
			if rf.TenantRef != in.TenantRef {
				return Input{}, ErrorCrossTenantFinding
			}
			if rf.EnvironmentRef != "" {
				if isWildcardScope(rf.EnvironmentRef) || !validScopeRef(rf.EnvironmentRef) || rf.EnvironmentRef != in.EnvironmentRef {
					return Input{}, ErrorCrossEnvironmentFinding
				}
			}
			if rf.CaseID != item.ID {
				return Input{}, ErrorFindingCaseMismatch
			}
			snap.Findings = append(snap.Findings, FindingContext{
				ID:             f.ID,
				TenantRef:      rf.TenantRef,
				EnvironmentRef: rf.EnvironmentRef,
				CaseID:         rf.CaseID,
				AccessDecision: "allow",
				State:          rf.State,
				Status:         rf.Status,
				UpdatedAt:      rf.UpdatedAt,
			})
		}
		resolvedCases = append(resolvedCases, snap)
	}
	resolvedIn.Cases = resolvedCases
	return resolvedIn, ErrorNone
}

// ProjectAuthorized produces an authoritative Case Queue projection by resolving every
// Saved View, Case, Incident, and Finding through canonical owners (AUDIT-J).
func ProjectAuthorized(ctx context.Context, in Input, resolver CaseQueueOwnerResolver) Result {
	resolvedIn, code := resolveAuthorizedInput(ctx, in, resolver)
	if code != ErrorNone {
		return Result{AuditRequired: true, ErrorCode: code}
	}
	res := ProjectWithSavedViewFallback(resolvedIn)
	if res.Allowed && res.Projection != nil {
		res.Projection.Authoritative = true
	}
	return res
}

// OpenCaseWorkspaceAuthorized validates the selected Case against an authoritative
// owner-resolved projection before emitting a read-only workspace handoff (AUDIT-J).
func OpenCaseWorkspaceAuthorized(ctx context.Context, in Input, selectedCaseID string, scroll int, origin string, resolver CaseQueueOwnerResolver) HandoffResult {
	resolvedIn, code := resolveAuthorizedInput(ctx, in, resolver)
	if code != ErrorNone {
		return HandoffResult{AuditRequired: true, ErrorCode: code}
	}
	handoff := OpenCaseWorkspace(resolvedIn, selectedCaseID, scroll, origin)
	if handoff.Allowed && handoff.Handoff != nil {
		handoff.Handoff.Authoritative = true
	}
	return handoff
}

// RestoreCaseQueueAuthorized re-evaluates Case Queue return state against authoritative
// owners so revoked Cases or changed Saved Views cannot be restored (AUDIT-J).
func RestoreCaseQueueAuthorized(ctx context.Context, token string, current Input, resolver CaseQueueOwnerResolver) (ReturnState, ErrorCode) {
	resolvedIn, code := resolveAuthorizedInput(ctx, current, resolver)
	if code != ErrorNone {
		return ReturnState{}, code
	}
	return RestoreCaseQueue(token, resolvedIn)
}

func cloneSavedViewFilters(in []SavedViewFilter) []SavedViewFilter {
	out := make([]SavedViewFilter, len(in))
	for i, f := range in {
		out[i] = SavedViewFilter{
			Field:          f.Field,
			Values:         append([]string{}, f.Values...),
			AccessDecision: f.AccessDecision,
		}
	}
	return out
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
