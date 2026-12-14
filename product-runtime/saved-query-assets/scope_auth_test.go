package savedqueryassets

import (
	"context"
	"errors"
	"testing"
)

type stubAssetResolver struct {
	asset  func(ctx context.Context, tenantRef, assetID string, kind AssetKind) (ResolvedAsset, error)
	query  func(ctx context.Context, tenantRef, queryRef, queryVersion string) (ResolvedQuery, error)
	source func(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error)
	linked func(ctx context.Context, tenantRef, linkedAssetRef, role string) (ResolvedLinkedAsset, error)
}

func (s *stubAssetResolver) ResolveAsset(ctx context.Context, tenantRef, assetID string, kind AssetKind) (ResolvedAsset, error) {
	return s.asset(ctx, tenantRef, assetID, kind)
}
func (s *stubAssetResolver) ResolveQuery(ctx context.Context, tenantRef, queryRef, queryVersion string) (ResolvedQuery, error) {
	return s.query(ctx, tenantRef, queryRef, queryVersion)
}
func (s *stubAssetResolver) ResolveSource(ctx context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error) {
	return s.source(ctx, tenantRef, sourceID, fieldNames)
}
func (s *stubAssetResolver) ResolveLinkedAsset(ctx context.Context, tenantRef, linkedAssetRef, role string) (ResolvedLinkedAsset, error) {
	return s.linked(ctx, tenantRef, linkedAssetRef, role)
}

func newAllowingAssetResolver() *stubAssetResolver {
	return &stubAssetResolver{
		asset: func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
			return ResolvedAsset{
				Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
				AuthorRef: "author-1", ValidationState: ValidationValidated,
				RequiredSourceIDs:      []string{"source-edr"},
				RequiredFieldsBySource: map[string][]string{"source-edr": {"host.name"}},
				ParameterNames:         []string{"host"}, LineageRef: "asset-parent-1",
				ReplacementAssetRef: "asset-next-1",
			}, nil
		},
		query: func(_ context.Context, tenantRef, _, version string) (ResolvedQuery, error) {
			return ResolvedQuery{Exists: true, Allowed: true, TenantRef: tenantRef, Version: version}, nil
		},
		source: func(_ context.Context, tenantRef, _ string, fieldNames []string) (ResolvedSource, error) {
			fields := make([]ResolvedField, len(fieldNames))
			for i, name := range fieldNames {
				fields[i] = ResolvedField{Name: name, Allowed: true, State: FieldAvailable}
			}
			// CAP-SET-012: Data Source is tenant-scoped (EnvironmentRef intentionally empty).
			return ResolvedSource{Exists: true, Allowed: true, TenantRef: tenantRef, State: SourceAvailable, Fields: fields}, nil
		},
		linked: func(_ context.Context, tenantRef, _, _ string) (ResolvedLinkedAsset, error) {
			return ResolvedLinkedAsset{Exists: true, Allowed: true, TenantRef: tenantRef}, nil
		},
	}
}

func TestAUDIT_J_SavedQueryAssetsScopeAndOwnerResolution(t *testing.T) {
	ctx := context.Background()

	// 1. Local Project hardening: rejects wildcard/unauthorized environment, cross-environment query/source,
	// denied source/field, and cross-tenant/denied lineage & replacement while keeping CAP-SET-012 tenant-scoped sources working.
	for _, tc := range []struct {
		name   string
		mutate func(*Input)
		want   ErrorCode
	}{
		{"wildcard_tenant_all", func(x *Input) { x.TenantRef = "all" }, ErrorWildcardTenant},
		{"wildcard_env_star", func(x *Input) { x.EnvironmentRef = "*" }, ErrorWildcardEnvironment},
		{"unauthorized_env", func(x *Input) { x.AuthorizedEnvironments = []string{"env-other"} }, ErrorUnauthorizedEnvironment},
		{"cross_env_query", func(x *Input) { x.QueryEnvironmentRef = "env-other" }, ErrorCrossEnvironmentQuery},
		{"cross_env_source", func(x *Input) { x.Sources[0].EnvironmentRef = "env-other" }, ErrorCrossEnvironmentSource},
		{"denied_source", func(x *Input) { x.Sources[0].AccessDecision = AccessDeny }, ErrorSourceAccessDenied},
		{"denied_field", func(x *Input) { x.Sources[0].Fields[0].AccessDecision = AccessDeny }, ErrorFieldAccessDenied},
		{"cross_tenant_lineage", func(x *Input) { x.LineageRef = "p1"; x.LineageTenantRef = "tenant-b" }, ErrorCrossTenantLineage},
		{"denied_lineage", func(x *Input) { x.LineageRef = "p1"; x.LineageAccessDecision = AccessDeny }, ErrorLineageAccessDenied},
		{"cross_tenant_replacement", func(x *Input) { x.ReplacementAssetRef = "r1"; x.ReplacementTenantRef = "tenant-b" }, ErrorCrossTenantReplacement},
		{"denied_replacement", func(x *Input) { x.ReplacementAssetRef = "r1"; x.ReplacementAccessDecision = AccessDeny }, ErrorReplacementAccessDenied},
	} {
		t.Run("local_"+tc.name, func(t *testing.T) {
			cp := validInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			tc.mutate(&cp)
			res := Project(cp)
			if res.Allowed || res.ErrorCode != tc.want || res.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, res.Allowed, res.ErrorCode, res.Projection, tc.want)
			}
		})
	}

	// Local Project succeeds with tenant-scoped Data Source (empty EnvironmentRef) and Authoritative=false.
	localIn := validInput()
	localIn.AuthorizedEnvironments = []string{"env-prod"}
	localRes := Project(localIn)
	if !localRes.Allowed || localRes.Projection == nil || localRes.Projection.Authoritative {
		t.Fatalf("expected non-authoritative allowed local projection, got %#v", localRes)
	}
	// BuildExecutionHandoff rejects unauthorized environment when AuthorizedEnvironments is supplied.
	if h := BuildExecutionHandoff(localRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-dev"},
	}); h.Allowed || h.ErrorCode != ErrorHandoffScopeMismatch {
		t.Fatalf("expected handoff scope mismatch on unauthorized env, got %#v", h)
	}

	// 2. ProjectAuthorized + BuildExecutionHandoffAuthorized positive & negative paths.
	resolver := newAllowingAssetResolver()
	var typedNil *stubAssetResolver
	if res := ProjectAuthorized(nil, localIn, resolver); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, localIn, nil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil resolver must fail closed: %#v", res)
	}
	if res := ProjectAuthorized(ctx, localIn, typedNil); res.Allowed || res.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("typed-nil resolver must fail closed: %#v", res)
	}
	noEnv := validInput()
	if res := ProjectAuthorized(ctx, noEnv, resolver); res.Allowed || res.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("missing AuthorizedEnvironments must fail closed: %#v", res)
	}

	// Caller-asserted AccessDeny is ignored when authoritative owner allows; CAP-SET-012 tenant-scoped source succeeds.
	authIn := validInput()
	authIn.AuthorizedEnvironments = []string{"env-prod"}
	authIn.AssetAccessDecision = AccessDeny
	authIn.QueryAccessDecision = AccessDeny
	authRes := ProjectAuthorized(ctx, authIn, resolver)
	if !authRes.Allowed || authRes.Projection == nil || !authRes.Projection.Authoritative || !authRes.HandoffEligible {
		t.Fatalf("expected authoritative eligible projection, got %#v", authRes)
	}

	// HandoffAuthorized succeeds on authoritative projection, rejects local (non-authoritative) projection!
	if h := BuildExecutionHandoffAuthorized(ctx, localRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, resolver); h.Allowed || h.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("BuildExecutionHandoffAuthorized must reject non-authoritative projection, got %#v", h)
	}
	if h := BuildExecutionHandoffAuthorized(nil, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, resolver); h.Allowed || h.ErrorCode != ErrorOwnerResolverRequired {
		t.Fatalf("nil ctx handoff must fail closed: %#v", h)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, Result{}, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, resolver); h.Allowed || h.ErrorCode != ErrorHandoffProjectionUnavailable {
		t.Fatalf("unavailable projection handoff must fail closed: %#v", h)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	}, resolver); h.Allowed || h.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("missing AuthorizedEnvironments in handoff must fail closed: %#v", h)
	}
	hOK := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		ParameterValues: []ParameterValue{{Name: "host", OpaqueValue: []byte("web-01")}},
	}, resolver)
	if !hOK.Allowed || hOK.Draft == nil || !hOK.Draft.Authoritative {
		t.Fatalf("expected authoritative handoff draft, got %#v", hOK)
	}

	// Permission revocation between projection and handoff must fail closed!
	revokedResolver := newAllowingAssetResolver()
	revokedResolver.source = func(_ context.Context, tenantRef, _ string, _ []string) (ResolvedSource, error) {
		return ResolvedSource{Exists: true, Allowed: false, TenantRef: tenantRef, State: SourceAvailable}, nil
	}
	if h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, revokedResolver); h.Allowed || h.ErrorCode != ErrorSourceAccessDenied {
		t.Fatalf("revoked source at handoff time must fail closed, got %#v", h)
	}

	// Owner denial / stale / incompatible / cross-scope / error paths in ProjectAuthorized & HandoffAuthorized.
	for _, tc := range []struct {
		name     string
		mutateIn func(*Input)
		mutateR  func(*stubAssetResolver)
		want     ErrorCode
	}{
		{"mutation_blocked", func(x *Input) { x.MutationRequested = "save" }, nil, ErrorMutationOpenDecision},
		{"exec_blocked", func(x *Input) { x.SearchJobExecutionRequested = true }, nil, ErrorSearchJobExecutionForbidden},
		{"missing_tenant", func(x *Input) { x.TenantRef = "" }, nil, ErrorMissingTenant},
		{"wildcard_tenant", func(x *Input) { x.TenantRef = "*" }, nil, ErrorWildcardTenant},
		{"cross_tenant", func(x *Input) { x.AuthorizedTenants = []string{"tenant-b"} }, nil, ErrorCrossTenant},
		{"missing_env", func(x *Input) { x.EnvironmentRef = "" }, nil, ErrorMissingEnvironment},
		{"wildcard_env", func(x *Input) { x.EnvironmentRef = "%" }, nil, ErrorWildcardEnvironment},
		{"missing_asset", func(x *Input) { x.AssetID = "" }, nil, ErrorMissingAssetID},
		{"bad_kind", func(x *Input) { x.AssetKind = "invalid" }, nil, ErrorInvalidAssetKind},
		{"missing_query", func(x *Input) { x.QueryRef = "" }, nil, ErrorMissingQueryRef},
		{"missing_qver", func(x *Input) { x.QueryVersion = "" }, nil, ErrorMissingQueryVersion},
		{"missing_sources", func(x *Input) { x.Sources = nil }, nil, ErrorMissingSourcePrerequisites},
		{"asset_err", nil, func(r *stubAssetResolver) {
			r.asset = func(context.Context, string, string, AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{}, errors.New("boom")
			}
		}, ErrorOwnerResolutionFailed},
		{"asset_denied", nil, func(r *stubAssetResolver) {
			r.asset = func(context.Context, string, string, AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: false}, nil
			}
		}, ErrorAssetAccessDenied},
		{"asset_cross_tenant", nil, func(r *stubAssetResolver) {
			r.asset = func(context.Context, string, string, AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: "tenant-b", Kind: AssetSavedSearch, AuthorRef: "a"}, nil
			}
		}, ErrorCrossTenant},
		{"query_denied", nil, func(r *stubAssetResolver) {
			r.query = func(context.Context, string, string, string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: true, Allowed: false}, nil
			}
		}, ErrorQueryAccessDenied},
		{"query_cross_env", nil, func(r *stubAssetResolver) {
			r.query = func(_ context.Context, t, _, v string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other", Version: v}, nil
			}
		}, ErrorCrossEnvironmentQuery},
		{"lineage_denied", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, t, _, role string) (ResolvedLinkedAsset, error) {
				return ResolvedLinkedAsset{Exists: true, Allowed: role != "lineage", TenantRef: t}, nil
			}
		}, ErrorLineageAccessDenied},
		{"lineage_cross_tenant", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, _, _, _ string) (ResolvedLinkedAsset, error) {
				return ResolvedLinkedAsset{Exists: true, Allowed: true, TenantRef: "tenant-b"}, nil
			}
		}, ErrorCrossTenantLineage},
		{"replacement_denied", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, t, _, role string) (ResolvedLinkedAsset, error) {
				return ResolvedLinkedAsset{Exists: true, Allowed: role != "replacement", TenantRef: t}, nil
			}
		}, ErrorReplacementAccessDenied},
		{"source_cross_env", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other", State: SourceAvailable}, nil
			}
		}, ErrorCrossEnvironmentSource},
		{"field_denied", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{{Name: "host.name", Allowed: false, State: FieldAvailable}}}, nil
			}
		}, ErrorFieldAccessDenied},
		{"asset_kind_mismatch", nil, func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, _ AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: AssetQueryAsset, AuthorRef: "a"}, nil
			}
		}, ErrorInvalidAssetKind},
		{"asset_missing_author", nil, func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: ""}, nil
			}
		}, ErrorMissingAuthor},
		{"asset_bad_validation_state", nil, func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a", ValidationState: "bad"}, nil
			}
		}, ErrorInvalidValidationState},
		{"asset_empty_param", nil, func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a", ValidationState: ValidationValidated, ParameterNames: []string{" "}}, nil
			}
		}, ErrorInvalidParameter},
		{"query_err", nil, func(r *stubAssetResolver) {
			r.query = func(context.Context, string, string, string) (ResolvedQuery, error) {
				return ResolvedQuery{}, errors.New("qerr")
			}
		}, ErrorOwnerResolutionFailed},
		{"query_cross_tenant", nil, func(r *stubAssetResolver) {
			r.query = func(_ context.Context, _, _, v string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: true, Allowed: true, TenantRef: "tenant-b", Version: v}, nil
			}
		}, ErrorCrossTenantQuery},
		{"query_version_mismatch", nil, func(r *stubAssetResolver) {
			r.query = func(_ context.Context, t, _, _ string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: true, Allowed: true, TenantRef: t, Version: "v999"}, nil
			}
		}, ErrorMissingQueryVersion},
		{"lineage_err", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, _, _, _ string) (ResolvedLinkedAsset, error) {
				return ResolvedLinkedAsset{}, errors.New("lerr")
			}
		}, ErrorOwnerResolutionFailed},
		{"replacement_err", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, t, _, role string) (ResolvedLinkedAsset, error) {
				if role == "replacement" {
					return ResolvedLinkedAsset{}, errors.New("rerr")
				}
				return ResolvedLinkedAsset{Exists: true, Allowed: true, TenantRef: t}, nil
			}
		}, ErrorOwnerResolutionFailed},
		{"replacement_cross_tenant", nil, func(r *stubAssetResolver) {
			r.linked = func(_ context.Context, t, _, role string) (ResolvedLinkedAsset, error) {
				if role == "replacement" {
					return ResolvedLinkedAsset{Exists: true, Allowed: true, TenantRef: "tenant-b"}, nil
				}
				return ResolvedLinkedAsset{Exists: true, Allowed: true, TenantRef: t}, nil
			}
		}, ErrorCrossTenantReplacement},
		{"empty_req_source_id", func(x *Input) { x.Sources[0].ID = "" }, nil, ErrorInvalidSource},
		{"empty_req_field_name", func(x *Input) { x.Sources[0].Fields[0].Name = "" }, nil, ErrorInvalidField},
		{"source_err", nil, func(r *stubAssetResolver) {
			r.source = func(context.Context, string, string, []string) (ResolvedSource, error) {
				return ResolvedSource{}, errors.New("serr")
			}
		}, ErrorOwnerResolutionFailed},
		{"source_denied", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: false, TenantRef: t}, nil
			}
		}, ErrorSourceAccessDenied},
		{"source_cross_tenant", nil, func(r *stubAssetResolver) {
			r.source = func(context.Context, string, string, []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: "tenant-b", State: SourceAvailable}, nil
			}
		}, ErrorCrossTenantSource},
		{"source_bad_state", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: "bad"}, nil
			}
		}, ErrorInvalidSourceState},
		{"resolved_empty_field_name", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{{Name: "", Allowed: true, State: FieldAvailable}}}, nil
			}
		}, ErrorInvalidField},
		{"resolved_bad_field_state", nil, func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{{Name: "f", Allowed: true, State: "bad"}}}, nil
			}
		}, ErrorInvalidFieldState},
	} {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			cp := validInput()
			cp.AuthorizedEnvironments = []string{"env-prod"}
			if tc.mutateIn != nil {
				tc.mutateIn(&cp)
			}
			r := newAllowingAssetResolver()
			if tc.mutateR != nil {
				tc.mutateR(r)
			}
			res := ProjectAuthorized(ctx, cp, r)
			if res.Allowed || res.ErrorCode != tc.want || res.Projection != nil {
				t.Fatalf("case %s: got allowed=%t err=%q proj=%v, want %q", tc.name, res.Allowed, res.ErrorCode, res.Projection, tc.want)
			}
		})
	}

	// Verify stale & incompatible diagnostics in ProjectAuthorized.
	staleR := newAllowingAssetResolver()
	staleR.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a",
			ValidationState: ValidationStale, ParameterNames: []string{"host"},
			RequiredFieldsBySource: map[string][]string{"source-edr": {"host.name"}},
		}, nil
	}
	staleR.source = func(_ context.Context, t, _ string, fieldNames []string) (ResolvedSource, error) {
		fields := make([]ResolvedField, len(fieldNames))
		for i, name := range fieldNames {
			fields[i] = ResolvedField{Name: name, Allowed: true, State: FieldStale}
		}
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceStale, Fields: fields}, nil
	}
	if sr := ProjectAuthorized(ctx, authIn, staleR); !sr.Allowed || sr.Compatibility != "stale" || sr.HandoffEligible {
		t.Fatalf("expected stale non-eligible authoritative projection, got %#v", sr)
	}
	incompR := newAllowingAssetResolver()
	incompR.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceMissing}, nil
	}
	if ir := ProjectAuthorized(ctx, authIn, incompR); !ir.Allowed || ir.Compatibility != "incompatible" || ir.HandoffEligible {
		t.Fatalf("expected incompatible non-eligible authoritative projection, got %#v", ir)
	}

	// L2 Round 1 [P1-1]: Non-authoritative BuildExecutionHandoff must NEVER stamp Draft.Authoritative=true
	// even when given an authoritative projection (only BuildExecutionHandoffAuthorized may set Authoritative=true).
	if nonAuthH := BuildExecutionHandoff(authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod",
	}); !nonAuthH.Allowed || nonAuthH.Draft == nil || nonAuthH.Draft.Authoritative {
		t.Fatalf("P1-1: BuildExecutionHandoff must never return Draft.Authoritative=true without live re-evaluation: %#v", nonAuthH)
	}

	// L2 Round 1 [P1-2]: Omitted/unreturned prerequisite fields fail closed in BOTH ProjectAuthorized and BuildExecutionHandoffAuthorized,
	// and empty Sources slice fails closed at handoff time.
	omittedFieldR := newAllowingAssetResolver()
	omittedFieldR.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: nil}, nil
	}
	if pr := ProjectAuthorized(ctx, authIn, omittedFieldR); pr.Allowed || pr.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("P1-2: omitted required fields in ResolveSource must fail closed in ProjectAuthorized, got %#v", pr)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, omittedFieldR); h.Allowed || h.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("P1-2: omitted required fields in ResolveSource must fail closed in BuildExecutionHandoffAuthorized, got %#v", h)
	}
	dupFieldR := newAllowingAssetResolver()
	dupFieldR.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{
			{Name: "host.name", Allowed: true, State: FieldAvailable},
			{Name: "host.name", Allowed: true, State: FieldAvailable},
		}}, nil
	}
	if pr := ProjectAuthorized(ctx, authIn, dupFieldR); pr.Allowed || pr.ErrorCode != ErrorInvalidField {
		t.Fatalf("P1-2: duplicate resolved fields must fail closed in ProjectAuthorized, got %#v", pr)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, dupFieldR); h.Allowed || h.ErrorCode != ErrorInvalidField {
		t.Fatalf("P1-2: duplicate resolved fields must fail closed in BuildExecutionHandoffAuthorized, got %#v", h)
	}
	emptySrcProj := authRes
	cpEmpty := *authRes.Projection
	cpEmpty.Sources = nil
	emptySrcProj.Projection = &cpEmpty
	if h := BuildExecutionHandoff(emptySrcProj, HandoffInput{TenantRef: "tenant-a", EnvironmentRef: "env-prod"}); h.Allowed || h.ErrorCode != ErrorHandoffIneligible {
		t.Fatalf("P1-2: empty Sources slice must fail closed in BuildExecutionHandoff, got %#v", h)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, emptySrcProj, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, resolver); h.Allowed || h.ErrorCode != ErrorHandoffIneligible {
		t.Fatalf("P1-2: empty Sources slice must fail closed in BuildExecutionHandoffAuthorized, got %#v", h)
	}

	// L2 Round 1 [P2-2]: Canonical asset bindings (QueryRef, QueryVersion, RequiredSourceIDs),
	// AssetID/AssetKind validation in BuildExecutionHandoff, and live Kind/ParameterNames checks in BuildExecutionHandoffAuthorized.
	badAssetIDProj := authRes
	cpBadAsset := *authRes.Projection
	cpBadAsset.AssetID = ""
	badAssetIDProj.Projection = &cpBadAsset
	if h := BuildExecutionHandoff(badAssetIDProj, HandoffInput{TenantRef: "tenant-a", EnvironmentRef: "env-prod"}); h.Allowed || h.ErrorCode != ErrorHandoffScopeMismatch {
		t.Fatalf("P2-2: empty AssetID must fail closed in BuildExecutionHandoff, got %#v", h)
	}
	boundR := newAllowingAssetResolver()
	boundR.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a",
			ValidationState: ValidationValidated, QueryRef: "qry-canonical-other",
			QueryVersion: "v1", RequiredSourceIDs: []string{"source-edr"}, ParameterNames: []string{"host"},
		}, nil
	}
	if pr := ProjectAuthorized(ctx, authIn, boundR); pr.Allowed || pr.ErrorCode != ErrorMissingQueryRef {
		t.Fatalf("P2-2: detached QueryRef must fail closed against canonical ResolvedAsset.QueryRef, got %#v", pr)
	}
	boundVerR := newAllowingAssetResolver()
	boundVerR.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a",
			ValidationState: ValidationValidated, QueryRef: authIn.QueryRef,
			QueryVersion: "v-canonical-other", ParameterNames: []string{"host"},
		}, nil
	}
	if pr := ProjectAuthorized(ctx, authIn, boundVerR); pr.Allowed || pr.ErrorCode != ErrorMissingQueryVersion {
		t.Fatalf("P2-2: detached QueryVersion must fail closed against canonical ResolvedAsset.QueryVersion, got %#v", pr)
	}
	boundSrcR := newAllowingAssetResolver()
	boundSrcR.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: t, Kind: k, AuthorRef: "a",
			ValidationState: ValidationValidated, RequiredSourceIDs: []string{"source-edr", "source-siem-required"},
			ParameterNames: []string{"host"},
		}, nil
	}
	if pr := ProjectAuthorized(ctx, authIn, boundSrcR); pr.Allowed || pr.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("P2-2: stripped required Data Source must fail closed against canonical ResolvedAsset.RequiredSourceIDs, got %#v", pr)
	}
	// Live handoff rejects removed parameter, mismatched Kind, mismatched canonical QueryRef/QueryVersion, and stripped RequiredSourceIDs.
	for _, tc := range []struct {
		name    string
		mutateR func(*stubAssetResolver)
		want    ErrorCode
	}{
		{"handoff_kind_mismatch", func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, _ AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: AssetQueryAsset, ValidationState: ValidationValidated, ParameterNames: []string{"host"}}, nil
			}
		}, ErrorInvalidAssetKind},
		{"handoff_removed_param", func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, ValidationState: ValidationValidated, ParameterNames: []string{"other_param"}}, nil
			}
		}, ErrorHandoffUnknownParameter},
		{"handoff_query_ref_drift", func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, ValidationState: ValidationValidated, QueryRef: "qry-new", ParameterNames: []string{"host"}}, nil
			}
		}, ErrorMissingQueryRef},
		{"handoff_query_ver_drift", func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, ValidationState: ValidationValidated, QueryVersion: "v-new", ParameterNames: []string{"host"}}, nil
			}
		}, ErrorMissingQueryVersion},
		{"handoff_required_source_drift", func(r *stubAssetResolver) {
			r.asset = func(_ context.Context, t, _ string, k AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: true, Allowed: true, TenantRef: t, Kind: k, ValidationState: ValidationValidated, RequiredSourceIDs: []string{"source-added"}, ParameterNames: []string{"host"}}, nil
			}
		}, ErrorMissingSourcePrerequisites},
	} {
		t.Run("P2_2_"+tc.name, func(t *testing.T) {
			r := newAllowingAssetResolver()
			tc.mutateR(r)
			h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
				TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
				ParameterValues: []ParameterValue{{Name: "host", OpaqueValue: []byte("web-01")}},
			}, r)
			if h.Allowed || h.ErrorCode != tc.want {
				t.Fatalf("case %s: got allowed=%t err=%q, want %q", tc.name, h.Allowed, h.ErrorCode, tc.want)
			}
		})
	}

	// Verify handoff fails closed when asset/query/source/field drifts after projection.
	for _, tc := range []struct {
		name    string
		mutateR func(*stubAssetResolver)
		want    ErrorCode
	}{
		{"handoff_asset_err", func(r *stubAssetResolver) {
			r.asset = func(context.Context, string, string, AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{}, errors.New("e")
			}
		}, ErrorOwnerResolutionFailed},
		{"handoff_asset_denied", func(r *stubAssetResolver) {
			r.asset = func(context.Context, string, string, AssetKind) (ResolvedAsset, error) {
				return ResolvedAsset{Exists: false}, nil
			}
		}, ErrorAssetAccessDenied},
		{"handoff_query_denied", func(r *stubAssetResolver) {
			r.query = func(context.Context, string, string, string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: false}, nil
			}
		}, ErrorQueryAccessDenied},
		{"handoff_query_cross_env", func(r *stubAssetResolver) {
			r.query = func(_ context.Context, t, _, v string) (ResolvedQuery, error) {
				return ResolvedQuery{Exists: true, Allowed: true, TenantRef: t, EnvironmentRef: "env-other", Version: v}, nil
			}
		}, ErrorCrossEnvironmentQuery},
		{"handoff_source_stale", func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceStale}, nil
			}
		}, ErrorHandoffIneligible},
		{"handoff_field_denied", func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{{Name: "host.name", Allowed: false, State: FieldAvailable}}}, nil
			}
		}, ErrorFieldAccessDenied},
		{"handoff_field_removed", func(r *stubAssetResolver) {
			r.source = func(_ context.Context, t, _ string, _ []string) (ResolvedSource, error) {
				return ResolvedSource{Exists: true, Allowed: true, TenantRef: t, State: SourceAvailable, Fields: []ResolvedField{{Name: "host.name", Allowed: true, State: FieldRemoved}}}, nil
			}
		}, ErrorHandoffIneligible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAllowingAssetResolver()
			tc.mutateR(r)
			h := BuildExecutionHandoffAuthorized(ctx, authRes, HandoffInput{
				TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
			}, r)
			if h.Allowed || h.ErrorCode != tc.want {
				t.Fatalf("case %s: got allowed=%t err=%q, want %q", tc.name, h.Allowed, h.ErrorCode, tc.want)
			}
		})
	}
}

func TestCodexPR253_CanonicalRequiredFieldsCompleteness(t *testing.T) {
	ctx := context.Background()

	// 1. Exact Codex repro: denying host.name rejects original input AND input with cleared Fields list.
	denyHostR := newAllowingAssetResolver()
	denyHostR.source = func(_ context.Context, tenantRef, _ string, fieldNames []string) (ResolvedSource, error) {
		fields := make([]ResolvedField, len(fieldNames))
		for i, name := range fieldNames {
			fields[i] = ResolvedField{Name: name, Allowed: name != "host.name", State: FieldAvailable}
		}
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: tenantRef, State: SourceAvailable, Fields: fields}, nil
	}
	origIn := validInput()
	origIn.AuthorizedEnvironments = []string{"env-prod"}
	if r := ProjectAuthorized(ctx, origIn, denyHostR); r.Allowed || r.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("expected original denied host.name rejection, got %#v", r)
	}
	clearedIn := validInput()
	clearedIn.AuthorizedEnvironments = []string{"env-prod"}
	clearedIn.Sources[0].Fields = nil
	if r := ProjectAuthorized(ctx, clearedIn, denyHostR); r.Allowed || r.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("Codex P2: clearing Input.Sources[].Fields must NOT bypass denied canonical required field, got %#v", r)
	}

	// 2. CAP-INV-006: removed canonical required field makes projection incompatible even when caller clears Input.Sources[].Fields.
	removedHostR := newAllowingAssetResolver()
	removedHostR.source = func(_ context.Context, tenantRef, _ string, fieldNames []string) (ResolvedSource, error) {
		fields := make([]ResolvedField, len(fieldNames))
		for i, name := range fieldNames {
			st := FieldAvailable
			if name == "host.name" {
				st = FieldRemoved
			}
			fields[i] = ResolvedField{Name: name, Allowed: true, State: st}
		}
		return ResolvedSource{Exists: true, Allowed: true, TenantRef: tenantRef, State: SourceAvailable, Fields: fields}, nil
	}
	remRes := ProjectAuthorized(ctx, clearedIn, removedHostR)
	if !remRes.Allowed || remRes.Compatibility != "incompatible" || remRes.HandoffEligible {
		t.Fatalf("Codex P2: removed canonical required field must mark asset incompatible & ineligible, got %#v", remRes)
	}

	// 3. Recovery: when canonical required field is allowed, clearing caller Fields still recovers it in Projection & Handoff Draft.
	allowR := newAllowingAssetResolver()
	recRes := ProjectAuthorized(ctx, clearedIn, allowR)
	if !recRes.Allowed || recRes.Projection == nil || len(recRes.Projection.Sources) != 1 || len(recRes.Projection.Sources[0].Fields) != 1 || recRes.Projection.Sources[0].Fields[0].Name != "host.name" {
		t.Fatalf("Codex P2: expected canonical host.name recovered in Projection, got %#v", recRes)
	}
	recH := BuildExecutionHandoffAuthorized(ctx, recRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, allowR)
	if !recH.Allowed || recH.Draft == nil || !recH.Draft.Authoritative || len(recH.Draft.Sources) != 1 || len(recH.Draft.Sources[0].RequiredFields) != 1 || recH.Draft.Sources[0].RequiredFields[0] != "host.name" {
		t.Fatalf("Codex P2: expected canonical host.name preserved in Handoff Draft, got %#v", recH)
	}

	// 4. Canonical required fields declared by ResolvedQuery alone are also enforced.
	queryDeclaredR := newAllowingAssetResolver()
	queryDeclaredR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			ParameterNames: []string{"host"},
		}, nil
	}
	queryDeclaredR.query = func(_ context.Context, tenantRef, _, version string) (ResolvedQuery, error) {
		return ResolvedQuery{
			Exists: true, Allowed: true, TenantRef: tenantRef, Version: version,
			RequiredFieldsBySource: map[string][]string{"source-edr": {"host.name", "event.action"}},
		}, nil
	}
	qRes := ProjectAuthorized(ctx, clearedIn, queryDeclaredR)
	if !qRes.Allowed || qRes.Projection == nil || len(qRes.Projection.Sources[0].Fields) != 2 {
		t.Fatalf("expected query-declared canonical fields recovered, got %#v", qRes)
	}
	queryDeniedR := *queryDeclaredR
	queryDeniedR.source = denyHostR.source
	if r := ProjectAuthorized(ctx, clearedIn, &queryDeniedR); r.Allowed || r.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("expected query-declared denied field rejection, got %#v", r)
	}

	// 5. Tampered projection & live drift at BuildExecutionHandoffAuthorized fail closed.
	tamperedProj := recRes
	cpProj := *recRes.Projection
	cpProj.Sources = []ProjectedSource{{ID: "source-edr", TenantRef: "tenant-a", State: SourceAvailable, Fields: nil}}
	tamperedProj.Projection = &cpProj
	if h := BuildExecutionHandoffAuthorized(ctx, tamperedProj, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, denyHostR); h.Allowed || h.ErrorCode != ErrorFieldAccessDenied {
		t.Fatalf("tampered projection missing denied canonical field must return ErrorFieldAccessDenied, got %#v", h)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, tamperedProj, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, allowR); h.Allowed || h.ErrorCode != ErrorHandoffIneligible {
		t.Fatalf("tampered projection missing canonical field must return ErrorHandoffIneligible, got %#v", h)
	}
	driftFieldR := newAllowingAssetResolver()
	driftFieldR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			RequiredFieldsBySource: map[string][]string{"source-edr": {"host.name", "process.pid"}},
			ParameterNames:         []string{"host"},
		}, nil
	}
	if h := BuildExecutionHandoffAuthorized(ctx, recRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, driftFieldR); h.Allowed || h.ErrorCode != ErrorHandoffIneligible {
		t.Fatalf("live drift adding canonical required field must fail closed with ErrorHandoffIneligible, got %#v", h)
	}

	// 6. Undeclared canonical prerequisites, duplicate sources/fields, extra undeclared source, and invalid canonical IDs fail closed.
	undeclaredR := newAllowingAssetResolver()
	undeclaredR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			ParameterNames: []string{"host"},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, undeclaredR); r.Allowed || r.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("undeclared canonical prerequisites must fail closed in ProjectAuthorized, got %#v", r)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, recRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, undeclaredR); h.Allowed || h.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("undeclared canonical prerequisites must fail closed in BuildExecutionHandoffAuthorized, got %#v", h)
	}

	dupSrcIn := validInput()
	dupSrcIn.AuthorizedEnvironments = []string{"env-prod"}
	dupSrcIn.Sources = append(dupSrcIn.Sources, dupSrcIn.Sources[0])
	if r := ProjectAuthorized(ctx, dupSrcIn, allowR); r.Allowed || r.ErrorCode != ErrorInvalidSource {
		t.Fatalf("duplicate input source must fail closed, got %#v", r)
	}
	extraSrcIn := validInput()
	extraSrcIn.AuthorizedEnvironments = []string{"env-prod"}
	extraSrcIn.Sources = append(extraSrcIn.Sources, Source{ID: "source-undeclared", TenantRef: "tenant-a", State: SourceAvailable})
	if r := ProjectAuthorized(ctx, extraSrcIn, allowR); r.Allowed || r.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("undeclared extra source must fail closed, got %#v", r)
	}
	dupFieldIn := validInput()
	dupFieldIn.AuthorizedEnvironments = []string{"env-prod"}
	dupFieldIn.Sources[0].Fields = []Field{{Name: "host.name", State: FieldAvailable}, {Name: "host.name", State: FieldAvailable}}
	if r := ProjectAuthorized(ctx, dupFieldIn, allowR); r.Allowed || r.ErrorCode != ErrorInvalidField {
		t.Fatalf("duplicate caller field must fail closed, got %#v", r)
	}

	badCanonicalSrcR := newAllowingAssetResolver()
	badCanonicalSrcR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			RequiredSourceIDs: []string{"*"},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, badCanonicalSrcR); r.Allowed || r.ErrorCode != ErrorInvalidSource {
		t.Fatalf("wildcard canonical source ID must fail closed, got %#v", r)
	}
	badCanonicalQuerySrcR := newAllowingAssetResolver()
	badCanonicalQuerySrcR.query = func(_ context.Context, tenantRef, _, version string) (ResolvedQuery, error) {
		return ResolvedQuery{
			Exists: true, Allowed: true, TenantRef: tenantRef, Version: version,
			RequiredSourceIDs: []string{"*"},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, badCanonicalQuerySrcR); r.Allowed || r.ErrorCode != ErrorInvalidSource {
		t.Fatalf("wildcard canonical query source ID must fail closed, got %#v", r)
	}
	badCanonicalMapSrcR := newAllowingAssetResolver()
	badCanonicalMapSrcR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			RequiredFieldsBySource: map[string][]string{"*": {"host.name"}},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, badCanonicalMapSrcR); r.Allowed || r.ErrorCode != ErrorInvalidSource {
		t.Fatalf("wildcard canonical RequiredFieldsBySource key must fail closed, got %#v", r)
	}
	badCanonicalFieldR := newAllowingAssetResolver()
	badCanonicalFieldR.query = func(_ context.Context, tenantRef, _, version string) (ResolvedQuery, error) {
		return ResolvedQuery{
			Exists: true, Allowed: true, TenantRef: tenantRef, Version: version,
			RequiredFieldsBySource: map[string][]string{"source-edr": {" "}},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, badCanonicalFieldR); r.Allowed || r.ErrorCode != ErrorInvalidField {
		t.Fatalf("blank canonical required field must fail closed, got %#v", r)
	}
	noFieldMapSrcR := newAllowingAssetResolver()
	noFieldMapSrcR.asset = func(_ context.Context, tenantRef, _ string, kind AssetKind) (ResolvedAsset, error) {
		return ResolvedAsset{
			Exists: true, Allowed: true, TenantRef: tenantRef, Kind: kind,
			AuthorRef: "author-1", ValidationState: ValidationValidated,
			RequiredSourceIDs: []string{"source-edr"},
		}, nil
	}
	if r := ProjectAuthorized(ctx, origIn, noFieldMapSrcR); r.Allowed || r.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("source in RequiredSourceIDs without RequiredFieldsBySource entry must fail closed, got %#v", r)
	}
	if h := BuildExecutionHandoffAuthorized(ctx, recRes, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, noFieldMapSrcR); h.Allowed || h.ErrorCode != ErrorMissingSourcePrerequisites {
		t.Fatalf("handoff with source missing RequiredFieldsBySource entry must fail closed, got %#v", h)
	}
	badDraftSrcProj := recRes
	cpBadSrc := *recRes.Projection
	cpBadSrc.Sources = []ProjectedSource{
		{ID: "source-edr", TenantRef: "tenant-a", State: SourceAvailable, Fields: []ProjectedField{{Name: "host.name", State: FieldAvailable}}},
		{ID: "source-edr", TenantRef: "tenant-a", State: SourceAvailable, Fields: []ProjectedField{{Name: "host.name", State: FieldAvailable}}},
	}
	badDraftSrcProj.Projection = &cpBadSrc
	if h := BuildExecutionHandoffAuthorized(ctx, badDraftSrcProj, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, allowR); h.Allowed || h.ErrorCode != ErrorInvalidSource {
		t.Fatalf("duplicate draft source must fail closed in handoff, got %#v", h)
	}
	badDraftFieldProj := recRes
	cpBadFld := *recRes.Projection
	cpBadFld.Sources = []ProjectedSource{
		{ID: "source-edr", TenantRef: "tenant-a", State: SourceAvailable, Fields: []ProjectedField{{Name: "host.name", State: FieldAvailable}, {Name: "host.name", State: FieldAvailable}}},
	}
	badDraftFieldProj.Projection = &cpBadFld
	if h := BuildExecutionHandoffAuthorized(ctx, badDraftFieldProj, HandoffInput{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}, allowR); h.Allowed || h.ErrorCode != ErrorInvalidField {
		t.Fatalf("duplicate draft field must fail closed in handoff, got %#v", h)
	}
}
