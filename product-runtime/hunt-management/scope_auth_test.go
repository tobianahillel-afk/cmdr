package huntmanagement

import (
	"context"
	"errors"
	"testing"
)

type stubRefResolver struct {
	resolve func(ctx context.Context, req ReferenceResolutionRequest) (ResolvedReference, error)
}

func (s *stubRefResolver) ResolveReference(ctx context.Context, req ReferenceResolutionRequest) (ResolvedReference, error) {
	return s.resolve(ctx, req)
}

func TestAUDIT_J_HuntScopeAndOwnerResolution(t *testing.T) {
	ctx := context.Background()

	// 1. Local Project rejects wildcard/unauthorized environments and cross-environment references,
	// while keeping Authoritative=false and NOT requiring EnvironmentRef on tenant-scoped objects.
	in := validInput()
	in.AuthorizedEnvironments = []string{"env-prod"}
	in.References = []Reference{
		{Kind: ReferenceQuery, ID: "qry-1", TenantRef: "tenant-a", AccessDecision: AccessAllow, State: ReferenceAvailable},
		{Kind: ReferenceSearchJob, ID: "job-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", AccessDecision: AccessAllow, QueryRef: "qry-1", State: ReferenceAvailable},
	}
	got := Project(in)
	if !got.Allowed || got.Projection == nil || got.Projection.Authoritative {
		t.Fatalf("expected non-authoritative allowed local projection, got %#v", got)
	}
	if got.Projection.References[1].EnvironmentRef != "env-prod" {
		t.Fatalf("expected SearchJob EnvironmentRef preserved, got %#v", got.Projection.References[1])
	}

	// Wildcard tenant / environment / unauthorized environment / cross-environment ref rejected.
	for _, tc := range []struct {
		name   string
		mutate func(*Input)
		want   ErrorCode
	}{
		{"wildcard_tenant_percent", func(x *Input) { x.TenantRef = "%" }, ErrorWildcardTenant},
		{"wildcard_tenant_all", func(x *Input) { x.TenantRef = "ALL" }, ErrorWildcardTenant},
		{"wildcard_env_star", func(x *Input) { x.EnvironmentRef = "*" }, ErrorWildcardEnvironment},
		{"wildcard_env_all", func(x *Input) { x.EnvironmentRef = "all" }, ErrorWildcardEnvironment},
		{"unauthorized_env", func(x *Input) { x.AuthorizedEnvironments = []string{"env-staging"} }, ErrorUnauthorizedEnvironment},
		{"cross_env_ref", func(x *Input) { x.References[1].EnvironmentRef = "env-other" }, ErrorCrossEnvironmentReference},
		{"wildcard_env_ref", func(x *Input) { x.References[0].EnvironmentRef = "*" }, ErrorCrossEnvironmentReference},
	} {
		t.Run("local_"+tc.name, func(t *testing.T) {
			cp := validInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			cp.References = []Reference{
				{Kind: ReferenceQuery, ID: "qry-1", TenantRef: "tenant-a", AccessDecision: AccessAllow, State: ReferenceAvailable},
				{Kind: ReferenceSearchJob, ID: "job-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", AccessDecision: AccessAllow, QueryRef: "qry-1", State: ReferenceAvailable},
			}
			tc.mutate(&cp)
			res := Project(cp)
			if res.Allowed || res.ErrorCode != tc.want || res.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, res.Allowed, res.ErrorCode, res.Projection, tc.want)
			}
		})
	}

	// 2. ProjectAuthorized fails closed on nil/canceled ctx, nil/typed-nil resolver, or missing AuthorizedEnvironments.
	var typedNil *stubRefResolver
	if res := ProjectAuthorized(nil, in, &stubRefResolver{}); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx must fail closed: %#v", res)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if res := ProjectAuthorized(canceledCtx, in, &stubRefResolver{}); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("canceled ctx must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, in, nil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil resolver must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, in, typedNil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("typed-nil resolver must fail closed: %#v", res)
	}
	noEnvIn := validInput()
	noEnvIn.AuthorizedEnvironments = nil
	if res := ProjectAuthorized(ctx, noEnvIn, &stubRefResolver{}); res.Allowed || res.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("missing AuthorizedEnvironments must fail closed: %#v", res)
	}

	// 3. Authoritative resolution: caller-supplied AccessAllow is IGNORED when owner denies;
	// tenant-scoped Query/Hypothesis/Case/Incident succeed WITHOUT EnvironmentRef;
	// execution-bound SearchJob MUST carry matching EnvironmentRef.
	resolver := &stubRefResolver{resolve: func(_ context.Context, req ReferenceResolutionRequest) (ResolvedReference, error) {
		switch req.ID {
		case "qry-1":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v2", ProvenanceRef: "owner-q"}, nil
		case "hyp-1":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferencePartial, Version: "v1"}, nil
		case "case-1":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable}, nil
		case "inc-1":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceStale}, nil
		case "job-1":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryRef: "qry-1", State: ReferenceAvailable, Version: "run-1"}, nil
		case "job-no-env":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", QueryRef: "qry-1", State: ReferenceAvailable}, nil
		case "job-other-env":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-dev", QueryRef: "qry-1", State: ReferenceAvailable}, nil
		case "case-other-env":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-dev", State: ReferenceAvailable}, nil
		case "case-other-tenant":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-b", State: ReferenceAvailable}, nil
		case "denied-case":
			return ResolvedReference{Exists: true, Allowed: false, TenantRef: "tenant-a", State: ReferenceAvailable}, nil
		case "err-ref":
			return ResolvedReference{}, errors.New("owner unavailable")
		case "bad-state":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceState("forged")}, nil
		case "orphan-job":
			return ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryRef: "qry-hidden", State: ReferenceAvailable}, nil
		default:
			return ResolvedReference{Exists: false}, nil
		}
	}}

	// Positive authoritative projection: caller even lies with AccessDeny / wrong TenantRef on input,
	// demonstrating owner resolver is the sole authority.
	authIn := validInput()
	authIn.AuthorizedEnvironments = []string{"env-prod"}
	authIn.ContributorRefs = []string{"hunter-2"}
	authIn.References = []Reference{
		{Kind: ReferenceQuery, ID: "qry-1", TenantRef: "ignored", AccessDecision: AccessDeny},
		{Kind: ReferenceHypothesis, ID: "hyp-1"},
		{Kind: ReferenceCase, ID: "case-1"},
		{Kind: ReferenceIncident, ID: "inc-1"},
		{Kind: ReferenceSearchJob, ID: "job-1"},
	}
	authRes := ProjectAuthorized(ctx, authIn, resolver)
	if !authRes.Allowed || authRes.Projection == nil || !authRes.Projection.Authoritative {
		t.Fatalf("expected authoritative projection, got %#v", authRes)
	}
	if len(authRes.Projection.References) != 5 || authRes.Projection.Complete {
		t.Fatalf("expected 5 projected refs with stale/partial limitations, got %#v", authRes.Projection)
	}
	if authRes.Projection.References[0].EnvironmentRef != "" || authRes.Projection.References[4].EnvironmentRef != "env-prod" {
		t.Fatalf("tenant-scoped query must keep empty env and SearchJob must carry env-prod: %#v", authRes.Projection.References)
	}

	// Negative authoritative cases.
	for _, tc := range []struct {
		name   string
		mutate func(*Input)
		want   ErrorCode
	}{
		{"mutation_blocked", func(x *Input) { x.MutationRequested = "close-hunt" }, ErrorMutationOpenDecision},
		{"missing_tenant", func(x *Input) { x.TenantRef = "" }, ErrorMissingTenant},
		{"wildcard_tenant", func(x *Input) { x.TenantRef = "*" }, ErrorWildcardTenant},
		{"cross_tenant", func(x *Input) { x.AuthorizedTenants = []string{"tenant-b"} }, ErrorCrossTenant},
		{"missing_env", func(x *Input) { x.EnvironmentRef = "" }, ErrorMissingEnvironment},
		{"wildcard_env", func(x *Input) { x.EnvironmentRef = "%" }, ErrorWildcardEnvironment},
		{"missing_question", func(x *Input) { x.Question = "" }, ErrorMissingQuestion},
		{"missing_scope", func(x *Input) { x.Scope = "" }, ErrorMissingScope},
		{"bad_time", func(x *Input) { x.TimeEnd = x.TimeStart }, ErrorInvalidTimeRange},
		{"missing_owner", func(x *Input) { x.OwnerRef = "" }, ErrorMissingOwner},
		{"bad_contributor", func(x *Input) { x.ContributorRefs = []string{" "} }, ErrorInvalidContributor},
		{"invalid_ref_kind", func(x *Input) { x.References = []Reference{{Kind: "bad", ID: "x"}} }, ErrorInvalidReference},
		{"owner_error", func(x *Input) { x.References = []Reference{{Kind: ReferenceCase, ID: "err-ref"}} }, ErrorOwnerResolutionFailed},
		{"owner_denied_overrides_caller_allow", func(x *Input) {
			x.References = []Reference{{Kind: ReferenceCase, ID: "denied-case", TenantRef: "tenant-a", AccessDecision: AccessAllow}}
		}, ErrorReferenceAccessDenied},
		{"owner_missing_ref", func(x *Input) { x.References = []Reference{{Kind: ReferenceCase, ID: "missing-id"}} }, ErrorReferenceAccessDenied},
		{"owner_cross_tenant", func(x *Input) { x.References = []Reference{{Kind: ReferenceCase, ID: "case-other-tenant"}} }, ErrorCrossTenantReference},
		{"search_job_missing_env", func(x *Input) {
			x.References = []Reference{{Kind: ReferenceQuery, ID: "qry-1"}, {Kind: ReferenceSearchJob, ID: "job-no-env"}}
		}, ErrorMissingReferenceEnvironment},
		{"search_job_cross_env", func(x *Input) {
			x.References = []Reference{{Kind: ReferenceQuery, ID: "qry-1"}, {Kind: ReferenceSearchJob, ID: "job-other-env"}}
		}, ErrorCrossEnvironmentReference},
		{"case_explicit_cross_env", func(x *Input) { x.References = []Reference{{Kind: ReferenceCase, ID: "case-other-env"}} }, ErrorCrossEnvironmentReference},
		{"invalid_resolved_state", func(x *Input) { x.References = []Reference{{Kind: ReferenceCase, ID: "bad-state"}} }, ErrorInvalidReferenceState},
		{"search_job_hidden_query", func(x *Input) { x.References = []Reference{{Kind: ReferenceSearchJob, ID: "orphan-job"}} }, ErrorSearchJobQueryNotVisible},
	} {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			cp := validInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			tc.mutate(&cp)
			res := ProjectAuthorized(ctx, cp, resolver)
			if res.Allowed || res.ErrorCode != tc.want || res.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, res.Allowed, res.ErrorCode, res.Projection, tc.want)
			}
		})
	}
}
