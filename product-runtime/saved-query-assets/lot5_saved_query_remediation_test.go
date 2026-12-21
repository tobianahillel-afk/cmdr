package savedqueryassets

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type envScopedStubCatalog struct {
	byEnv map[string]ResolvedSource // tenant/env/source
}

func (c envScopedStubCatalog) ResolveSourceSchema(_ context.Context, tenantRef, sourceID string, _ []string) (ResolvedSource, error) {
	return ResolvedSource{Exists: false, Allowed: false, TenantRef: tenantRef, State: SourceMissing}, nil
}

func (c envScopedStubCatalog) ResolveSourceSchemaForEnvironment(_ context.Context, tenantRef, envRef, sourceID string, fieldNames []string) (ResolvedSource, error) {
	res, ok := c.byEnv[tenantRef+"/"+envRef+"/"+sourceID]
	if !ok {
		return ResolvedSource{Exists: false, Allowed: false, TenantRef: tenantRef, EnvironmentRef: envRef, State: SourceMissing}, nil
	}
	if len(res.Fields) == 0 && len(fieldNames) > 0 {
		out := res
		out.Fields = make([]ResolvedField, 0, len(fieldNames))
		for _, fn := range fieldNames {
			out.Fields = append(out.Fields, ResolvedField{Name: fn, Allowed: true, State: FieldAvailable})
		}
		return out, nil
	}
	return res, nil
}

type liveSourceOpAuth struct {
	deniedSources map[string]bool // actor|env|source
	deniedOps     map[string]bool // actor|op
}

func (a *liveSourceOpAuth) AuthorizeOperation(_ context.Context, req eventsearch.OperationAuthRequest) error {
	if a.deniedOps[req.ActorRef+"|"+string(req.Operation)] {
		return eventsearch.ErrOperationUnauthorized
	}
	for _, s := range req.Sources {
		if a.deniedSources[req.ActorRef+"|"+req.EnvironmentRef+"|"+s] {
			return eventsearch.ErrOperationUnauthorized
		}
	}
	return nil
}

// TestLot5SavedQueryRemediationINVS04C01C02C06C08 verifies:
//   - INV-S04: parameterized template validation via unified parser (valid template accepted, malformed rejected).
//   - INV-C01/C02: ResolveAuthorizedByQueryRef, historical version execution under live latest ACL,
//     immediate historical revocation upon unsharing, and active-environment mismatch rejection.
//   - INV-C06: Prod+Test execution history strictly filters by caller authorized/active environments,
//     PermissionSearchJobRead, live SearchJobCoordinator.Get + source authorization, and correlation privacy.
//   - INV-C08: EnvironmentSourceSchemaCatalog isolates identical source IDs across prod and test environments.
func TestLot5SavedQueryRemediationINVS04C01C02C06C08(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	telStore := eventsearch.NewInMemoryTelemetryEventStore()
	for _, env := range []string{"env-prod", "env-test"} {
		_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
			EventRef: "ev-" + env, TenantRef: "tenant-a", EnvironmentRef: env, Source: "src-edr",
			OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
			SourceFields: map[string]string{"host": "wkst-01", "action": "login"},
		})
	}
	backend, err := eventsearch.NewDeterministicQueryBackend(telStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(func() time.Time { return now })
	opAuth := &liveSourceOpAuth{
		deniedSources: make(map[string]bool),
		deniedOps:     make(map[string]bool),
	}
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, opAuth)
	if err != nil {
		t.Fatal(err)
	}
	jobStore := eventsearch.NewInMemorySearchJobStore()
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jobStore)
	if err != nil {
		t.Fatal(err)
	}

	envCatalog := envScopedStubCatalog{
		byEnv: map[string]ResolvedSource{
			"tenant-a/env-prod/src-edr": {
				Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: SourceAvailable,
				Fields: []ResolvedField{
					{Name: "host", Allowed: true, State: FieldAvailable},
					{Name: "action", Allowed: true, State: FieldAvailable},
				},
			},
			"tenant-a/env-test/src-edr": {
				Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-test", State: SourceAvailable,
				Fields: []ResolvedField{
					{Name: "host", Allowed: true, State: FieldAvailable},
					{Name: "action", Allowed: true, State: FieldAvailable},
				},
			},
		},
	}

	store, err := NewFileSavedQueryAssetStore(filepath.Join(tmp, "assets.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := NewSavedQueryAssetService(store, envCatalog, stubSQAPolicy{allow: true}, coord).
		WithClock(func() time.Time { return now }).
		WithExecutionStore(backend.ExecutionStore())

	fullPerms := []string{
		PermissionQueryRead, PermissionQueryManage,
		eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchManage,
		eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead,
	}
	authorBoth := CallerContext{
		PrincipalID: "alice", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod", "env-test"},
		Teams: []string{"team-soc"}, Permissions: fullPerms,
	}
	authorTest := authorBoth
	authorTest.ActiveEnvironmentRef = "env-test"

	prodOnlyTeammate := CallerContext{
		PrincipalID: "bob", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Teams: []string{"team-soc"}, Permissions: fullPerms,
	}
	outsider := CallerContext{
		PrincipalID: "eve", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Teams: []string{"team-other"}, Permissions: fullPerms,
	}

	// INV-S04: malformed query template MUST fail closed while valid parameterized template succeeds!
	if _, code := svc.CreateDraft(ctx, authorBoth, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-bad", AssetKind: AssetSavedSearch,
		QueryText: "host={{target}} AND (action=login", RequiredSourceIDs: []string{"src-edr"},
	}); code != ErrorInvalidQueryText {
		t.Fatalf("INV-S04: unbalanced template must fail ErrorInvalidQueryText, got %s", code)
	}

	// Tenant-scoped asset (EnvironmentRef="") runnable in both env-prod and env-test!
	v1, code := svc.CreateDraft(ctx, authorBoth, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-multi-env", AssetKind: AssetSavedSearch,
		Name: "Multi-Env Login Search", QueryRef: "qry-multi-env", QueryVersion: "v1",
		QueryText:              "host={{target}} AND action=login",
		Parameters:             []ParameterSpec{{Name: "target", Kind: "identifier", Required: true}},
		RequiredSourceIDs:      []string{"src-edr"},
		RequiredFieldsBySource: map[string][]string{"src-edr": {"host", "action"}},
	})
	if code != ErrorNone {
		t.Fatalf("CreateDraft failed: %s", code)
	}
	// INV-C08: ValidateCompatibility resolves via EnvironmentSourceSchemaCatalog for active env!
	v1, code = svc.ValidateCompatibility(ctx, authorBoth, "tenant-a", v1.AssetID, "corr-v1")
	if code != ErrorNone || v1.ValidationState != ValidationValidated {
		t.Fatalf("INV-C08 ValidateCompatibility failed: %#v code=%s", v1, code)
	}
	v1, code = svc.Share(ctx, authorBoth, ShareAssetRequest{
		TenantRef: "tenant-a", AssetID: v1.AssetID, ExpectedRevision: v1.Revision,
		SharingScope: ShareTeam, AllowedTeams: []string{"team-soc"},
	})
	if code != ErrorNone {
		t.Fatalf("Share failed: %s", code)
	}

	// Save v2 and validate it -> v1 remains executable historically under live latest ACL!
	v2, code := svc.SaveNewVersion(ctx, authorBoth, SaveNewVersionRequest{
		TenantRef: "tenant-a", AssetID: v1.AssetID, ExpectedRevision: v1.Revision,
		NewQueryVersion: "v2", QueryText: "action=login",
		RequiredSourceIDs:      []string{"src-edr"},
		RequiredFieldsBySource: map[string][]string{"src-edr": {"action"}},
		Reason:                 "Broaden query",
	})
	if code != ErrorNone {
		t.Fatalf("SaveNewVersion v2 failed: %s", code)
	}
	v2, code = svc.ValidateCompatibility(ctx, authorBoth, "tenant-a", v2.AssetID, "corr-v2")
	if code != ErrorNone {
		t.Fatalf("Validate v2 failed: %s", code)
	}

	// INV-C01: Execute historical version v1 in env-prod AND latest v2 in env-test!
	prodExec, code := svc.ExecuteViaEventSearch(ctx, authorBoth, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: v1.AssetID, QueryVersion: "v1",
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"src-edr"},
		ParameterValues:   []ParameterValue{{Name: "target", OpaqueValue: []byte("wkst-01")}},
		CorrelationID:     "corr-prod-secret",
	})
	if code != ErrorNone || prodExec.Job.Provenance.QueryRef != "qry-multi-env" ||
		prodExec.Job.Provenance.SavedAssetID != "sqa-multi-env" || prodExec.Job.Provenance.QueryVersion != "v1" {
		t.Fatalf("INV-C01 historical v1 execution provenance mismatch: job=%#v code=%s", prodExec.Job, code)
	}
	testExec, code := svc.ExecuteViaEventSearch(ctx, authorTest, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-test", AssetID: v1.AssetID,
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"src-edr"},
		CorrelationID:     "corr-test-secret",
	})
	if code != ErrorNone || testExec.Job.Provenance.EnvironmentRef != "env-test" || testExec.Job.Provenance.QueryVersion != "v2" {
		t.Fatalf("env-test v2 execution failed: job=%#v code=%s", testExec.Job, code)
	}

	// INV-C06: Prod-only teammate sees ONLY env-prod run (never env-test!), and cross-actor CorrelationID is redacted!
	bobHist, code := svc.ListExecutionHistory(ctx, prodOnlyTeammate, "tenant-a", v1.AssetID)
	if code != ErrorNone || len(bobHist) != 1 || bobHist[0].JobID != prodExec.Job.ID || bobHist[0].EnvironmentRef != "env-prod" {
		t.Fatalf("INV-C06: prod-only teammate must see ONLY env-prod run, got %#v code=%s", bobHist, code)
	}
	if bobHist[0].CorrelationID != "" {
		t.Fatalf("INV-C06: cross-actor correlation ID must be redacted for non-owner teammate, got %q", bobHist[0].CorrelationID)
	}
	// Missing PermissionSearchJobRead -> denied!
	noJobRead := prodOnlyTeammate
	noJobRead.Permissions = []string{PermissionQueryRead}
	if _, code := svc.ListExecutionHistory(ctx, noJobRead, "tenant-a", v1.AssetID); code != ErrorAssetAccessDenied {
		t.Fatalf("INV-C06: missing PermissionSearchJobRead must fail ErrorAssetAccessDenied, got %s", code)
	}
	// Live source revocation hides runs touching that source!
	opAuth.deniedSources["bob|env-prod|src-edr"] = true
	bobAfterRevoke, code := svc.ListExecutionHistory(ctx, prodOnlyTeammate, "tenant-a", v1.AssetID)
	if code != ErrorNone || len(bobAfterRevoke) != 0 {
		t.Fatalf("INV-C06: revoked source must filter execution history to 0, got %#v code=%s", bobAfterRevoke, code)
	}
	delete(opAuth.deniedSources, "bob|env-prod|src-edr")

	// INV-C02: ResolveAuthorizedByQueryRef enforces live ACL + historical version + unshare revocation!
	lat, histV1, code := svc.ResolveAuthorizedByQueryRef(ctx, prodOnlyTeammate, "tenant-a", "env-prod", "qry-multi-env", "v1")
	if code != ErrorNone || lat.QueryVersion != "v2" || histV1.QueryVersion != "v1" {
		t.Fatalf("INV-C02 ResolveAuthorizedByQueryRef failed: lat=%#v v1=%#v code=%s", lat, histV1, code)
	}
	if _, _, oCode := svc.ResolveAuthorizedByQueryRef(ctx, outsider, "tenant-a", "env-prod", "qry-multi-env", "v1"); oCode != ErrorAssetAccessDenied {
		t.Fatalf("INV-C02: outsider must NOT resolve team-shared query, got %s", oCode)
	}
	// Unshare -> bob immediately loses access to BOTH latest AND historical v1!
	_, code = svc.Share(ctx, authorBoth, ShareAssetRequest{
		TenantRef: "tenant-a", AssetID: v1.AssetID, ExpectedRevision: v2.Revision,
		SharingScope: SharePersonal,
	})
	if code != ErrorNone {
		t.Fatalf("unshare failed: %s", code)
	}
	if _, _, revCode := svc.ResolveAuthorizedByQueryRef(ctx, prodOnlyTeammate, "tenant-a", "env-prod", "qry-multi-env", "v1"); revCode != ErrorAssetAccessDenied {
		t.Fatalf("INV-C02: unsharing must immediately revoke historical v1 access, got %s", revCode)
	}

	// INV-C08: Environment-scoped source revocation in env-prod does NOT corrupt env-test!
	envCatalog.byEnv["tenant-a/env-prod/src-edr"] = ResolvedSource{
		Exists: true, Allowed: false, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: SourceAvailable,
	}
	if vProd, c := svc.ValidateCompatibility(ctx, authorBoth, "tenant-a", v1.AssetID, "corr-env-prod"); c != ErrorNone || vProd.ValidationState != ValidationIncompatible {
		t.Fatalf("INV-C08: revoked env-prod source must invalidate in env-prod, got %#v code=%s", vProd, c)
	}
	if vTest, c := svc.ValidateCompatibility(ctx, authorTest, "tenant-a", v1.AssetID, "corr-env-test"); c != ErrorNone || vTest.ValidationState != ValidationValidated {
		t.Fatalf("INV-C08: healthy env-test source must remain valid in env-test, got %#v code=%s", vTest, c)
	}

	// Additional edge branches for ResolveAuthorizedByQueryRef, ListExecutionHistoryFiltered, and active-env isolation:
	if _, _, c := svc.ResolveAuthorizedByQueryRef(ctx, authorBoth, "tenant-b", "env-prod", "qry-multi-env", ""); c != ErrorCrossTenant {
		t.Fatalf("expected ErrorCrossTenant, got %s", c)
	}
	if _, _, c := svc.ResolveAuthorizedByQueryRef(ctx, prodOnlyTeammate, "tenant-a", "env-test", "qry-multi-env", ""); c != ErrorUnauthorizedEnvironment {
		t.Fatalf("expected ErrorUnauthorizedEnvironment, got %s", c)
	}
	if _, _, c := svc.ResolveAuthorizedByQueryRef(ctx, authorBoth, "tenant-a", "env-prod", "*", ""); c != ErrorMissingQueryRef {
		t.Fatalf("expected ErrorMissingQueryRef, got %s", c)
	}
	if _, _, c := svc.ResolveAuthorizedByQueryRef(ctx, authorBoth, "tenant-a", "env-prod", "qry-unknown", ""); c != ErrorAssetNotFound {
		t.Fatalf("expected ErrorAssetNotFound, got %s", c)
	}
	if _, _, c := svc.ResolveAuthorizedByQueryRef(ctx, authorBoth, "tenant-a", "env-prod", "qry-multi-env", "v99"); c != ErrorAssetNotFound {
		t.Fatalf("expected ErrorAssetNotFound for unknown historical version, got %s", c)
	}
	if _, c := svc.ListExecutionHistoryFiltered(ctx, prodOnlyTeammate, "tenant-a", v1.AssetID, ExecutionHistoryFilter{EnvironmentRef: "env-test"}); c != ErrorAssetAccessDenied && c != ErrorUnauthorizedEnvironment {
		t.Fatalf("expected env filter denial, got %s", c)
	}
	if list, c := svc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{EnvironmentRef: "env-prod", ActorRef: "alice", QueryVersion: "v1"}); c != ErrorNone || len(list) != 1 || list[0].CorrelationID != "corr-prod-secret" {
		t.Fatalf("author filtered history mismatch: %#v code=%s", list, c)
	}
	if list, c := svc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{ActorRef: "other-actor"}); c != ErrorNone || len(list) != 0 {
		t.Fatalf("actor filter mismatch: %#v code=%s", list, c)
	}
	if list, c := svc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{QueryVersion: "v2"}); c != ErrorNone || len(list) != 0 {
		t.Fatalf("version+active-env filter mismatch: %#v code=%s", list, c)
	}
	// Coverage top-up: ListExecutionHistoryFiltered nil/cancelled/bad-filter/nil-coord + ResolveAsset & ListExecutionLinks edges.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, c := (*SavedQueryAssetService)(nil).ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{}); c != ErrorOwnerResolverRequired {
		t.Fatalf("nil svc ListExecutionHistoryFiltered expected ErrorOwnerResolverRequired, got %s", c)
	}
	if _, c := svc.ListExecutionHistoryFiltered(cctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{}); c != ErrorOwnerResolverRequired {
		t.Fatalf("cancelled ListExecutionHistoryFiltered expected ErrorOwnerResolverRequired, got %s", c)
	}
	if _, c := svc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{EnvironmentRef: "*"}); c != ErrorUnauthorizedEnvironment {
		t.Fatalf("wildcard env filter expected ErrorUnauthorizedEnvironment, got %s", c)
	}
	if _, c := svc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{EnvironmentRef: "env-test"}); c != ErrorUnauthorizedEnvironment {
		t.Fatalf("non-active env filter expected ErrorUnauthorizedEnvironment, got %s", c)
	}
	noCoordSvc := NewSavedQueryAssetService(store, envCatalog, stubSQAPolicy{allow: true}, nil)
	if _, c := noCoordSvc.ListExecutionHistoryFiltered(ctx, authorBoth, "tenant-a", v1.AssetID, ExecutionHistoryFilter{}); c != ErrorOwnerResolverRequired {
		t.Fatalf("nil coordinator ListExecutionHistoryFiltered expected ErrorOwnerResolverRequired, got %s", c)
	}
	var nilStore *InMemorySavedQueryAssetStore
	if _, err := nilStore.ListExecutionLinks(ctx, "tenant-a", v1.AssetID); err == nil {
		t.Fatal("nil store ListExecutionLinks must fail")
	}
	memSQA := NewInMemorySavedQueryAssetStore()
	if _, err := memSQA.ListExecutionLinks(cctx, "tenant-a", v1.AssetID); err == nil {
		t.Fatal("cancelled store ListExecutionLinks must fail")
	}
	if links, err := memSQA.ListExecutionLinks(ctx, "*", v1.AssetID); err != nil || len(links) != 0 {
		t.Fatalf("wildcard tenant ListExecutionLinks must return empty, got %+v err=%v", links, err)
	}
	resOwner := NewCanonicalAssetOwnerResolver(store, envCatalog, authorBoth).WithEnvironment("env-prod").WithQueryVersion("v99")
	if _, err := resOwner.ResolveAsset(cctx, "tenant-a", v1.AssetID, AssetSavedSearch); err == nil {
		t.Fatal("cancelled ResolveAsset must fail")
	}
	if r, err := resOwner.ResolveAsset(ctx, "tenant-a", v1.AssetID, AssetSavedSearch); err != nil || r.Exists {
		t.Fatalf("missing pinned version ResolveAsset expected Exists=false, got %+v err=%v", r, err)
	}
	if r, err := resOwner.ResolveAsset(ctx, "tenant-a", "missing-asset", AssetSavedSearch); err != nil || r.Exists {
		t.Fatalf("missing asset ResolveAsset expected Exists=false, got %+v err=%v", r, err)
	}
	if _, err := (*CanonicalAssetOwnerResolver)(nil).ResolveAsset(ctx, "tenant-a", v1.AssetID, AssetSavedSearch); err == nil {
		t.Fatal("nil CanonicalAssetOwnerResolver must fail")
	}
	if _, _, c := (*SavedQueryAssetService)(nil).ResolveAuthorizedByQueryRef(ctx, authorBoth, "tenant-a", "env-prod", "qry-multi-env", ""); c != ErrorOwnerResolverRequired {
		t.Fatalf("nil ResolveAuthorizedByQueryRef expected ErrorOwnerResolverRequired, got %s", c)
	}
	if _, _, c := svc.ResolveAuthorizedByQueryRef(cctx, authorBoth, "tenant-a", "env-prod", "qry-multi-env", ""); c != ErrorOwnerResolverRequired {
		t.Fatalf("cancelled ResolveAuthorizedByQueryRef expected ErrorOwnerResolverRequired, got %s", c)
	}
	// Cover field-level incompatible / stale / removed branches in ValidateCompatibility!
	envCatalog.byEnv["tenant-a/env-prod/src-edr"] = ResolvedSource{
		Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: SourceAvailable,
		Fields: []ResolvedField{
			{Name: "host", Allowed: true, State: FieldStale},
			{Name: "action", Allowed: false, State: FieldRemoved},
		},
	}
	if vFieldBad, c := svc.ValidateCompatibility(ctx, authorBoth, "tenant-a", v1.AssetID, "corr-field-bad"); c != ErrorNone || vFieldBad.ValidationState != ValidationIncompatible {
		t.Fatalf("expected incompatible on disallowed field, got %+v code=%s", vFieldBad, c)
	}
	envCatalog.byEnv["tenant-a/env-prod/src-edr"] = ResolvedSource{
		Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: SourceAvailable,
		Fields: []ResolvedField{
			{Name: "host", Allowed: true, State: FieldStale},
			{Name: "action", Allowed: true, State: FieldMissing},
		},
	}
	if vFieldMiss, c := svc.ValidateCompatibility(ctx, authorBoth, "tenant-a", v1.AssetID, "corr-field-miss"); c != ErrorNone || vFieldMiss.ValidationState != ValidationIncompatible {
		t.Fatalf("expected incompatible on missing field, got %+v code=%s", vFieldMiss, c)
	}
	// P2-01: Reject ':' operator injection, brackets '[', ']', and reserved keywords AND/OR/NOT in validParameterLiteral!
	for _, badTok := range []string{"host:prod-db-01", "arr[0]", "a]b", "AND", "OR", "NOT"} {
		if validParameterLiteral(badTok) {
			t.Fatalf("P2-01: validParameterLiteral must reject %q", badTok)
		}
	}
}
