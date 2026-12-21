package casequeue

import (
	"context"
	"errors"
	"testing"
)

type stubQueueResolver struct {
	view     func(ctx context.Context, tenantRef, viewID, version string) (ResolvedSavedView, error)
	caseFn   func(ctx context.Context, tenantRef, caseID string) (ResolvedCase, error)
	incident func(ctx context.Context, tenantRef, incidentID string) (ResolvedIncident, error)
	finding  func(ctx context.Context, tenantRef, caseID, findingID string) (ResolvedFinding, error)
}

func (s *stubQueueResolver) ResolveSavedView(ctx context.Context, tenantRef, viewID, version string) (ResolvedSavedView, error) {
	return s.view(ctx, tenantRef, viewID, version)
}
func (s *stubQueueResolver) ResolveCase(ctx context.Context, tenantRef, caseID string) (ResolvedCase, error) {
	return s.caseFn(ctx, tenantRef, caseID)
}
func (s *stubQueueResolver) ResolveIncident(ctx context.Context, tenantRef, incidentID string) (ResolvedIncident, error) {
	return s.incident(ctx, tenantRef, incidentID)
}
func (s *stubQueueResolver) ResolveFinding(ctx context.Context, tenantRef, caseID, findingID string) (ResolvedFinding, error) {
	return s.finding(ctx, tenantRef, caseID, findingID)
}

func newAllowingQueueResolver() *stubQueueResolver {
	return &stubQueueResolver{
		view: func(_ context.Context, tenantRef, _, version string) (ResolvedSavedView, error) {
			return ResolvedSavedView{
				Exists: true, Allowed: true, TenantRef: tenantRef, Version: version,
				Fields:  []SavedViewField{{Name: "title", AccessDecision: "allow"}},
				Filters: []SavedViewFilter{{Field: "status", Values: []string{"triage"}, AccessDecision: "allow"}},
				Sort:    []SavedViewSort{{Field: "updated_at", Direction: "desc", AccessDecision: "allow"}},
			}, nil
		},
		caseFn: func(_ context.Context, tenantRef, caseID string) (ResolvedCase, error) {
			return ResolvedCase{
				Exists: true, Allowed: true, TenantRef: tenantRef,
				HumanID: "CASE-100", Title: "Investigation " + caseID, Status: "triage",
				Owner: "analyst-1", NextAction: "review", UpdatedAt: "2026-10-01T10:00:00Z",
				Freshness: "available", ActivityState: "available",
				LinkedIncidentIDs: []string{"inc-1"},
			}, nil
		},
		incident: func(_ context.Context, tenantRef, _ string) (ResolvedIncident, error) {
			return ResolvedIncident{
				Exists: true, Allowed: true, TenantRef: tenantRef,
				State: "available", Priority: "P1", Impact: "high", Owner: "ic-1",
				UpdatedAt: "2026-10-01T10:00:00Z",
			}, nil
		},
		finding: func(_ context.Context, tenantRef, caseID, _ string) (ResolvedFinding, error) {
			return ResolvedFinding{
				Exists: true, Allowed: true, TenantRef: tenantRef, CaseID: caseID,
				State: "available", Status: "confirmed", UpdatedAt: "2026-10-01T10:00:00Z",
			}, nil
		},
	}
}

func TestAUDIT_J_CaseQueueScopeAndOwnerResolution(t *testing.T) {
	ctx := context.Background()

	// 1. Local Project rejects wildcard/unauthorized environment and cross-environment linked objects,
	// while preserving tenant-scoped canonical behavior (empty EnvironmentRef on Case/Incident/Finding/SavedView).
	for _, tc := range []struct {
		name   string
		mutate func(*Input)
		want   ErrorCode
	}{
		{"wildcard_tenant_percent", func(x *Input) { x.TenantRef = "%" }, ErrorWildcardTenant},
		{"wildcard_env_star", func(x *Input) { x.EnvironmentRef = "*" }, ErrorWildcardEnvironment},
		{"unauthorized_env", func(x *Input) { x.AuthorizedEnvironments = []string{"env-other"} }, ErrorUnauthorizedEnvironment},
		{"cross_env_saved_view", func(x *Input) {
			x.SavedView = &SavedView{ID: "sv-1", TenantRef: "tenant-a", EnvironmentRef: "env-other", Version: "v1", AccessDecision: "allow"}
		}, ErrorCrossEnvironmentSavedView},
		{"cross_env_case", func(x *Input) { x.Cases[0].EnvironmentRef = "env-other" }, ErrorCrossEnvironmentCase},
		{"cross_env_incident", func(x *Input) {
			x.Cases[0].Incident = &IncidentContext{ID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "env-other", AccessDecision: "allow", State: "available"}
		}, ErrorCrossEnvironmentIncident},
		{"cross_env_finding", func(x *Input) {
			x.Cases[0].Findings = []FindingContext{{ID: "f-1", TenantRef: "tenant-a", EnvironmentRef: "env-other", CaseID: "case-a", AccessDecision: "allow", State: "available"}}
		}, ErrorCrossEnvironmentFinding},
	} {
		t.Run("local_"+tc.name, func(t *testing.T) {
			cp := baseInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			tc.mutate(&cp)
			res := Project(cp)
			if res.Allowed || res.ErrorCode != tc.want || res.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, res.Allowed, res.ErrorCode, res.Projection, tc.want)
			}
		})
	}

	// 2. ProjectAuthorized + OpenCaseWorkspaceAuthorized + RestoreCaseQueueAuthorized.
	resolver := newAllowingQueueResolver()
	var typedNil *stubQueueResolver
	authIn := baseInput()
	authIn.AuthorizedEnvironments = []string{"env-prod"}
	authIn.SavedView = &SavedView{ID: "sv-1", TenantRef: "ignored", Version: "v1", AccessDecision: "deny"}
	authIn.Cases[0].AccessDecision = "deny" // caller-asserted flag must be ignored by owner resolver
	authIn.Cases[0].Incident = &IncidentContext{ID: "inc-1", TenantRef: "ignored", AccessDecision: "deny"}
	authIn.Cases[0].Findings = []FindingContext{{ID: "f-1", TenantRef: "ignored", CaseID: "case-a", AccessDecision: "deny"}}

	if res := ProjectAuthorized(nil, authIn, resolver); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, authIn, nil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil resolver must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, authIn, typedNil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("typed-nil resolver must fail closed: %#v", res)
	}
	noEnv := baseInput()
	if res := ProjectAuthorized(ctx, noEnv, resolver); res.Allowed || res.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("empty AuthorizedEnvironments must fail closed: %#v", res)
	}

	res := ProjectAuthorized(ctx, authIn, resolver)
	if !res.Allowed || res.Projection == nil || !res.Projection.Authoritative || len(res.Projection.Rows) != 1 {
		t.Fatalf("expected authoritative projection with 1 row, got %#v", res)
	}
	if res.Projection.Rows[0].IncidentPriority != "P1" || len(res.Projection.Rows[0].FindingStatuses) != 1 {
		t.Fatalf("expected owner-resolved incident & finding context, got %#v", res.Projection.Rows[0])
	}

	// OpenCaseWorkspaceAuthorized & RestoreCaseQueueAuthorized happy path + revocation path.
	opened := OpenCaseWorkspaceAuthorized(ctx, authIn, "case-a", 120, OriginCaseQueue, resolver)
	if !opened.Allowed || opened.Handoff == nil || !opened.Handoff.Authoritative {
		t.Fatalf("expected authoritative workspace handoff, got %#v", opened)
	}
	restored, errCode := RestoreCaseQueueAuthorized(ctx, opened.Handoff.ReturnToken, authIn, resolver)
	if errCode != ErrorNone || restored.SelectedCaseID != "case-a" {
		t.Fatalf("expected authoritative restore to succeed, got state=%+v err=%q", restored, errCode)
	}
	// Revoking Case access in owner blocks restore!
	revokedResolver := newAllowingQueueResolver()
	revokedResolver.caseFn = func(_ context.Context, tenantRef, _ string) (ResolvedCase, error) {
		return ResolvedCase{Exists: true, Allowed: false, TenantRef: tenantRef}, nil
	}
	if _, errCode := RestoreCaseQueueAuthorized(ctx, opened.Handoff.ReturnToken, authIn, revokedResolver); errCode != ErrorCaseNotVisible {
		t.Fatalf("revoked Case must block RestoreCaseQueueAuthorized with ErrorCaseNotVisible, got %q", errCode)
	}
	if h := OpenCaseWorkspaceAuthorized(nil, authIn, "case-a", 0, OriginCaseQueue, resolver); h.Allowed || h.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx OpenCaseWorkspaceAuthorized must fail closed: %#v", h)
	}
	if _, errCode := RestoreCaseQueueAuthorized(nil, opened.Handoff.ReturnToken, authIn, resolver); errCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx RestoreCaseQueueAuthorized must fail closed: %q", errCode)
	}

	// Owner-filtered denials on SavedView, Case, Incident, Finding degrade cleanly with permission-filtered diagnostics.
	partialDenied := newAllowingQueueResolver()
	partialDenied.view = func(context.Context, string, string, string) (ResolvedSavedView, error) {
		return ResolvedSavedView{Exists: false, Allowed: false}, nil
	}
	partialDenied.incident = func(context.Context, string, string) (ResolvedIncident, error) {
		return ResolvedIncident{Exists: true, Allowed: false}, nil
	}
	partialDenied.finding = func(context.Context, string, string, string) (ResolvedFinding, error) {
		return ResolvedFinding{Exists: true, Allowed: false}, nil
	}
	pRes := ProjectAuthorized(ctx, authIn, partialDenied)
	if !pRes.Allowed || pRes.Projection == nil || pRes.Projection.PermissionFilteredElements != 2 || pRes.Projection.Rows[0].Case.Incident != nil || len(pRes.Projection.Rows[0].Case.Findings) != 0 {
		t.Fatalf("expected denied incident/finding filtered cleanly and saved view fallback, got %#v", pRes)
	}

	// Negative / cross-scope / error paths in ProjectAuthorized.
	for _, tc := range []struct {
		name     string
		mutateIn func(*Input)
		mutateR  func(*stubQueueResolver)
		want     ErrorCode
	}{
		{"mutation_blocked", func(x *Input) { x.MutationRequested = "assign" }, nil, ErrorMutationOpenDecision},
		{"export_blocked", func(x *Input) { x.ExportRequested = true }, nil, ErrorExportForbidden},
		{"wq_blocked", func(x *Input) { x.WorkQueueAggregationRequested = true }, nil, ErrorWorkQueueAggregationForbidden},
		{"missing_tenant", func(x *Input) { x.TenantRef = "" }, nil, ErrorMissingTenant},
		{"wildcard_tenant", func(x *Input) { x.TenantRef = "*" }, nil, ErrorWildcardTenant},
		{"cross_tenant", func(x *Input) { x.AuthorizedTenants = []string{"tenant-b"} }, nil, ErrorCrossTenant},
		{"missing_env", func(x *Input) { x.EnvironmentRef = "" }, nil, ErrorMissingEnvironment},
		{"wildcard_env", func(x *Input) { x.EnvironmentRef = "all" }, nil, ErrorWildcardEnvironment},
		{"missing_sv_id", func(x *Input) { x.SavedView = &SavedView{Version: "v1"} }, nil, ErrorMissingSavedViewID},
		{"missing_sv_ver", func(x *Input) { x.SavedView = &SavedView{ID: "sv-1"} }, nil, ErrorMissingSavedViewVersion},
		{"sv_err", nil, func(r *stubQueueResolver) {
			r.view = func(context.Context, string, string, string) (ResolvedSavedView, error) {
				return ResolvedSavedView{}, errors.New("e")
			}
		}, ErrorOwnerResolutionFailed},
		{"sv_cross_tenant", nil, func(r *stubQueueResolver) {
			r.view = func(context.Context, string, string, string) (ResolvedSavedView, error) {
				return ResolvedSavedView{Exists: true, Allowed: true, TenantRef: "tenant-b", Version: "v1"}, nil
			}
		}, ErrorCrossTenantSavedView},
		{"sv_cross_env", nil, func(r *stubQueueResolver) {
			r.view = func(_ context.Context, t, _, v string) (ResolvedSavedView, error) {
				return ResolvedSavedView{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other", Version: v}, nil
			}
		}, ErrorCrossEnvironmentSavedView},
		{"sv_missing_ver_from_owner", nil, func(r *stubQueueResolver) {
			r.view = func(_ context.Context, t, _, _ string) (ResolvedSavedView, error) {
				return ResolvedSavedView{Exists: true, Allowed: true, TenantRef: t, Version: ""}, nil
			}
		}, ErrorMissingSavedViewVersion},
		{"missing_case_id", func(x *Input) { x.Cases = []CaseSnapshot{{ID: ""}} }, nil, ErrorMissingCaseID},
		{"case_err", nil, func(r *stubQueueResolver) {
			r.caseFn = func(context.Context, string, string) (ResolvedCase, error) { return ResolvedCase{}, errors.New("e") }
		}, ErrorOwnerResolutionFailed},
		{"case_cross_tenant", nil, func(r *stubQueueResolver) {
			r.caseFn = func(context.Context, string, string) (ResolvedCase, error) {
				return ResolvedCase{Exists: true, Allowed: true, TenantRef: "tenant-b"}, nil
			}
		}, ErrorCrossTenantCase},
		{"case_cross_env", nil, func(r *stubQueueResolver) {
			r.caseFn = func(_ context.Context, t, _ string) (ResolvedCase, error) {
				return ResolvedCase{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other"}, nil
			}
		}, ErrorCrossEnvironmentCase},
		{"inc_err", nil, func(r *stubQueueResolver) {
			r.incident = func(context.Context, string, string) (ResolvedIncident, error) {
				return ResolvedIncident{}, errors.New("e")
			}
		}, ErrorOwnerResolutionFailed},
		{"inc_cross_tenant", nil, func(r *stubQueueResolver) {
			r.incident = func(context.Context, string, string) (ResolvedIncident, error) {
				return ResolvedIncident{Exists: true, Allowed: true, TenantRef: "tenant-b"}, nil
			}
		}, ErrorCrossTenantIncident},
		{"inc_cross_env", nil, func(r *stubQueueResolver) {
			r.incident = func(_ context.Context, t, _ string) (ResolvedIncident, error) {
				return ResolvedIncident{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other"}, nil
			}
		}, ErrorCrossEnvironmentIncident},
		{"finding_err", nil, func(r *stubQueueResolver) {
			r.finding = func(context.Context, string, string, string) (ResolvedFinding, error) {
				return ResolvedFinding{}, errors.New("e")
			}
		}, ErrorOwnerResolutionFailed},
		{"finding_cross_tenant", nil, func(r *stubQueueResolver) {
			r.finding = func(context.Context, string, string, string) (ResolvedFinding, error) {
				return ResolvedFinding{Exists: true, Allowed: true, TenantRef: "tenant-b", CaseID: "case-a"}, nil
			}
		}, ErrorCrossTenantFinding},
		{"finding_cross_env", nil, func(r *stubQueueResolver) {
			r.finding = func(_ context.Context, t, c, _ string) (ResolvedFinding, error) {
				return ResolvedFinding{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other", CaseID: c}, nil
			}
		}, ErrorCrossEnvironmentFinding},
		{"finding_case_mismatch", nil, func(r *stubQueueResolver) {
			r.finding = func(_ context.Context, t, _, _ string) (ResolvedFinding, error) {
				return ResolvedFinding{Exists: true, Allowed: true, TenantRef: t, CaseID: "case-other"}, nil
			}
		}, ErrorFindingCaseMismatch},
		{"empty_incident_id", func(x *Input) { x.Cases[0].Incident.ID = "" }, nil, ErrorInvalidIncidentState},
		{"empty_finding_id", func(x *Input) { x.Cases[0].Findings[0].ID = "" }, nil, ErrorInvalidFindingState},
		{"bidi_case_id", func(x *Input) { x.Cases[0].ID = "case\u202e1" }, nil, ErrorMissingCaseID},
	} {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			cp := baseInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			cp.SavedView = &SavedView{ID: "sv-1", TenantRef: "tenant-a", Version: "v1", AccessDecision: "allow"}
			cp.Cases[0].Incident = &IncidentContext{ID: "inc-1", TenantRef: "tenant-a", AccessDecision: "allow", State: "available"}
			cp.Cases[0].Findings = []FindingContext{{ID: "f-1", TenantRef: "tenant-a", CaseID: "case-a", AccessDecision: "allow", State: "available"}}
			if tc.mutateIn != nil {
				tc.mutateIn(&cp)
			}
			r := newAllowingQueueResolver()
			if tc.mutateR != nil {
				tc.mutateR(r)
			}
			got := ProjectAuthorized(ctx, cp, r)
			if got.Allowed || got.ErrorCode != tc.want || got.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, got.Allowed, got.ErrorCode, got.Projection, tc.want)
			}
		})
	}
}
