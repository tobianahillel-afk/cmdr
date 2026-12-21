package savedqueryassets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type stubSQAPolicy struct {
	allow bool
	err   error
}

func (p stubSQAPolicy) CheckClass2Authority(_ context.Context, _ eventsearch.Class2PolicyRequest) (bool, string, error) {
	return p.allow, "", p.err
}

type stubSchemaCatalog struct {
	sources map[string]ResolvedSource
	err     error
}

func (c stubSchemaCatalog) ResolveSourceSchema(_ context.Context, tenantRef, sourceID string, fieldNames []string) (ResolvedSource, error) {
	if c.err != nil {
		return ResolvedSource{}, c.err
	}
	res, ok := c.sources[tenantRef+"/"+sourceID]
	if !ok {
		return ResolvedSource{Exists: false}, nil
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

type stubSearchOpAuth struct{}

func (stubSearchOpAuth) AuthorizeOperation(_ context.Context, _ eventsearch.OperationAuthRequest) error {
	return nil
}

// TestPhase3SavedQueryAssetsLifecycleVersioningAndEventSearchExecution certifies CAP-INV-006
// CRUD, immutable version history, live compatibility validation, personal/team/tenant sharing ACL,
// lineage-preserving duplication, non-destructive deprecation, atomic acyclic supersession,
// read-only archive, Detection Rule non-equivalence, real ExecuteViaEventSearch wiring (Parcours A & C),
// durable FileSavedQueryAssetStore restart, and security/negative boundaries.
func TestPhase3SavedQueryAssetsLifecycleVersioningAndEventSearchExecution(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// Real Event Search telemetry + coordinator wired into SavedQueryAssetService!
	telStore := eventsearch.NewInMemoryTelemetryEventStore()
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-sqa-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-5 * time.Minute), IngestedAt: now.Add(-4 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-01", "action": "login"},
	})
	backend, err := eventsearch.NewDeterministicQueryBackend(telStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(func() time.Time { return now })
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, stubSearchOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	coord, err := eventsearch.NewSearchJobCoordinator(orch, eventsearch.NewInMemorySearchJobStore())
	if err != nil {
		t.Fatal(err)
	}

	storePath := filepath.Join(tmp, "saved-query-assets.json")
	store, err := NewFileSavedQueryAssetStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	schemas := stubSchemaCatalog{
		sources: map[string]ResolvedSource{
			"tenant-a/src-edr": {
				Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceAvailable,
				Fields: []ResolvedField{
					{Name: "host", Allowed: true, State: FieldAvailable},
					{Name: "action", Allowed: true, State: FieldAvailable},
				},
			},
			"tenant-a/src-stale": {
				Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceStale,
				Fields: []ResolvedField{{Name: "host", Allowed: true, State: FieldStale}},
			},
			"tenant-a/src-broken": {
				Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceAvailable,
				Fields: []ResolvedField{{Name: "host", Allowed: true, State: FieldRemoved}},
			},
		},
	}

	svc := NewSavedQueryAssetService(store, schemas, stubSQAPolicy{allow: true}, coord).WithClock(func() time.Time { return now })
	unwiredSvc := NewSavedQueryAssetService(store, schemas, nil, coord)

	allPerms := []string{
		PermissionQueryRead, PermissionQueryManage,
		eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchManage, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead,
	}
	author := CallerContext{
		PrincipalID: "analyst-1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Teams: []string{"team-soc"}, Permissions: allPerms,
	}
	teammate := CallerContext{
		PrincipalID: "analyst-2", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Teams: []string{"team-soc"}, Permissions: allPerms,
	}
	outsider := CallerContext{
		PrincipalID: "analyst-3", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Teams: []string{"team-other"}, Permissions: allPerms,
	}
	devCaller := CallerContext{
		PrincipalID: "analyst-dev", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-dev", AuthorizedEnvironments: []string{"env-dev"},
		Teams: []string{"team-soc"}, Permissions: allPerms,
	}
	otherTenant := CallerContext{
		PrincipalID: "analyst-b", ActiveTenantRef: "tenant-b", AuthorizedTenants: []string{"tenant-b"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: allPerms,
	}

	// 1. OPEN-013 fail closed when Class2PolicyPort is nil!
	if _, code := unwiredSvc.CreateDraft(ctx, author, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-1", AssetKind: AssetSavedSearch,
		QueryText: "host={{target_host}}", RequiredSourceIDs: []string{"src-edr"},
	}); code != ErrorMutationOpenDecision {
		t.Fatalf("nil OPEN-013 policy must fail closed, got %s", code)
	}

	// 2. Non-equivalence: Detection Rule conversion permanently forbidden!
	if code := svc.ConvertToDetectionRule(ctx, author, "tenant-a", "sqa-1"); code != ErrorDetectionRuleConversionForbidden {
		t.Fatalf("ConvertToDetectionRule must be permanently forbidden, got %s", code)
	}

	// 3. Create personal Saved Search (v1), validate compatibility, verify personal ACL!
	v1, code := svc.CreateDraft(ctx, author, CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "sqa-login", AssetKind: AssetSavedSearch,
		Name: "Suspicious Host Logins", Description: "Checks logins for a target host",
		QueryText:              "host={{target_host}} AND action=login",
		Parameters:             []ParameterSpec{{Name: "target_host", Kind: "identifier", Required: true}},
		RequiredSourceIDs:      []string{"src-edr"},
		RequiredFieldsBySource: map[string][]string{"src-edr": {"host", "action"}},
		SharingScope:           SharePersonal,
	})
	if code != ErrorNone || v1.LifecycleState != LifecycleDraft || v1.IsSavedView || v1.IsDetectionRule {
		t.Fatalf("CreateDraft failed: %#v code=%s", v1, code)
	}
	// Teammate CANNOT see personal asset before sharing; devCaller CANNOT see env-prod asset!
	if _, code := svc.Get(ctx, teammate, "tenant-a", "sqa-login"); code != ErrorAssetAccessDenied {
		t.Fatalf("personal asset leaked to teammate: %s", code)
	}
	if _, code := svc.Get(ctx, devCaller, "tenant-a", "sqa-login"); code != ErrorAssetAccessDenied {
		t.Fatalf("env-prod asset leaked to env-dev caller: %s", code)
	}
	if _, code := svc.Get(ctx, otherTenant, "tenant-a", "sqa-login"); code != ErrorCrossTenant {
		t.Fatalf("cross-tenant Get must fail: %s", code)
	}

	// Validate compatibility -> validated!
	valV1, code := svc.ValidateCompatibility(ctx, author, "tenant-a", "sqa-login", "corr-val-1")
	if code != ErrorNone || valV1.ValidationState != ValidationValidated || valV1.LifecycleState != LifecycleValidated || valV1.LastValidation == nil {
		t.Fatalf("ValidateCompatibility failed: %#v code=%s", valV1, code)
	}

	// Share to team-soc -> teammate CAN now read and execute, outsider STILL denied!
	sharedV1, code := svc.Share(ctx, author, ShareAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-login", ExpectedRevision: valV1.Revision,
		SharingScope: ShareTeam, AllowedTeams: []string{"team-soc"},
	})
	if code != ErrorNone || sharedV1.LifecycleState != LifecycleShared {
		t.Fatalf("Share failed: %#v code=%s", sharedV1, code)
	}
	if _, code := svc.Get(ctx, teammate, "tenant-a", "sqa-login"); code != ErrorNone {
		t.Fatalf("teammate should access team-shared asset: %s", code)
	}
	if _, code := svc.Get(ctx, outsider, "tenant-a", "sqa-login"); code != ErrorAssetAccessDenied {
		t.Fatalf("outsider must NOT access team-soc asset: %s", code)
	}

	// 4. ExecuteViaEventSearch (Parcours A & C) -> launches real Event Search job + records history without mutating asset!
	execResp, code := svc.ExecuteViaEventSearch(ctx, teammate, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "sqa-login",
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"src-edr"},
		ParameterValues:   []ParameterValue{{Name: "target_host", OpaqueValue: []byte("wkst-01")}},
		Rationale:         "Re-run shared saved search",
	})
	if code != ErrorNone || !execResp.Handoff.Allowed || execResp.Job.State != eventsearch.JobCompleted || len(execResp.Job.ResultRefs) != 1 {
		t.Fatalf("ExecuteViaEventSearch failed: resp=%#v code=%s", execResp, code)
	}
	// Parameter injection attempt blocked!
	if _, injCode := svc.ExecuteViaEventSearch(ctx, teammate, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "sqa-login",
		TimeStart: now.Add(-30 * time.Minute).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"src-edr"},
		ParameterValues:   []ParameterValue{{Name: "target_host", OpaqueValue: []byte(`wkst-01" OR "1"="1`)}},
	}); injCode != ErrorSecretForbidden {
		t.Fatalf("query parameter injection must be blocked, got %s", injCode)
	}
	hist, code := svc.ListExecutionHistory(ctx, teammate, "tenant-a", "sqa-login")
	if code != ErrorNone || len(hist) != 1 || hist[0].JobID != execResp.Job.ID {
		t.Fatalf("execution history mismatch: %#v code=%s", hist, code)
	}

	// 5. Immutable versioning: SaveNewVersion v2 keeps v1 intact & duplicate v1 rejected!
	v2, code := svc.SaveNewVersion(ctx, author, SaveNewVersionRequest{
		TenantRef: "tenant-a", AssetID: "sqa-login", ExpectedRevision: sharedV1.Revision,
		NewQueryVersion: "v2", QueryText: "host={{target_host}} AND action=login",
		Parameters:             []ParameterSpec{{Name: "target_host", Kind: "identifier", Required: true}},
		RequiredSourceIDs:      []string{"src-edr"},
		RequiredFieldsBySource: map[string][]string{"src-edr": {"host", "action"}},
		Reason:                 "Updated query version",
	})
	if code != ErrorNone || v2.QueryVersion != "v2" {
		t.Fatalf("SaveNewVersion failed: %#v code=%s", v2, code)
	}
	if _, dupCode := svc.SaveNewVersion(ctx, author, SaveNewVersionRequest{
		TenantRef: "tenant-a", AssetID: "sqa-login", ExpectedRevision: v2.Revision,
		NewQueryVersion: "v1", QueryText: "host=x", RequiredSourceIDs: []string{"src-edr"},
	}); dupCode != ErrorImmutableVersion {
		t.Fatalf("reusing historical version v1 must fail ErrorImmutableVersion, got %s", dupCode)
	}
	gotV1, code := svc.GetVersion(ctx, author, "tenant-a", "sqa-login", "v1")
	if code != ErrorNone || gotV1.QueryVersion != "v1" {
		t.Fatalf("GetVersion v1 failed: %#v code=%s", gotV1, code)
	}
	vers, code := svc.ListVersions(ctx, author, "tenant-a", "sqa-login")
	if code != ErrorNone || len(vers) != 2 {
		t.Fatalf("ListVersions expected 2, got %d code=%s", len(vers), code)
	}

	// 6. Duplicate with lineage -> Deprecate -> Supersede (atomic + transitive cycle blocked) -> Archive (read-only)!
	dupAsset, code := svc.Duplicate(ctx, author, "tenant-a", "sqa-login", "sqa-login-v2", "Login V2", "corr-dup")
	if code != ErrorNone || dupAsset.LineageRef != "sqa-login" || dupAsset.LineageVersion != "v2" {
		t.Fatalf("Duplicate failed: %#v code=%s", dupAsset, code)
	}
	dup3, code := svc.Duplicate(ctx, author, "tenant-a", "sqa-login-v2", "sqa-login-v3", "Login V3", "corr-dup3")
	if code != ErrorNone {
		t.Fatalf("Duplicate 3 failed: %s", code)
	}
	depV2, code := svc.Deprecate(ctx, author, "tenant-a", "sqa-login", v2.Revision, "Replaced by sqa-login-v2", "sqa-login-v2", "corr-dep")
	if code != ErrorNone || depV2.LifecycleState != LifecycleDeprecated || depV2.ReplacementAssetRef != "sqa-login-v2" {
		t.Fatalf("Deprecate failed: %#v code=%s", depV2, code)
	}
	oldSup, newSup, code := svc.Supersede(ctx, author, "tenant-a", "sqa-login", "sqa-login-v2", "Canonical successor", "corr-sup1")
	if code != ErrorNone || oldSup.LifecycleState != LifecycleSuperseded || newSup.SupersedesAssetRef != "sqa-login" {
		t.Fatalf("Supersede 1->2 failed: %s", code)
	}
	if _, _, code := svc.Supersede(ctx, author, "tenant-a", "sqa-login-v2", "sqa-login-v3", "Next successor", "corr-sup2"); code != ErrorNone {
		t.Fatalf("Supersede 2->3 failed: %s", code)
	}
	// Transitive cycle 3 -> 1 MUST be rejected!
	if _, _, cycCode := svc.Supersede(ctx, author, "tenant-a", "sqa-login-v3", "sqa-login", "cycle attempt", "corr-cyc"); cycCode != ErrorSupersessionCycle {
		t.Fatalf("transitive supersession cycle must fail ErrorSupersessionCycle, got %s", cycCode)
	}
	// Archive dup3 -> read-only, historical versions remain readable!
	cur3, _ := svc.Get(ctx, author, "tenant-a", "sqa-login-v3")
	arch3, code := svc.Archive(ctx, author, "tenant-a", "sqa-login-v3", cur3.Revision, "End of hunt season", "corr-arch")
	if code != ErrorNone || arch3.LifecycleState != LifecycleArchived {
		t.Fatalf("Archive failed: %#v code=%s", arch3, code)
	}
	if _, code := svc.Share(ctx, author, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "sqa-login-v3", ExpectedRevision: arch3.Revision, SharingScope: ShareTenant}); code != ErrorArchivedAssetReadOnly {
		t.Fatalf("archived asset mutation must fail read-only, got %s", code)
	}
	if _, code := svc.ExecuteViaEventSearch(ctx, author, ExecuteAssetRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "sqa-login-v3"}); code != ErrorArchivedAssetReadOnly {
		t.Fatalf("archived asset execution must fail read-only, got %s", code)
	}

	// 7. Stale & Incompatible validation paths + secret rejection + durable disk reopen + corrupt snapshots!
	staleAsset, _ := svc.CreateDraft(ctx, author, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-stale", AssetKind: AssetQueryAsset,
		QueryText: "host=a", RequiredSourceIDs: []string{"src-stale"}, RequiredFieldsBySource: map[string][]string{"src-stale": {"host"}},
	})
	if vSt, c := svc.ValidateCompatibility(ctx, author, "tenant-a", staleAsset.AssetID, ""); c != ErrorNone || vSt.ValidationState != ValidationStale {
		t.Fatalf("expected stale validation: %#v code=%s", vSt, c)
	}
	brokenAsset, _ := svc.CreateDraft(ctx, author, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-broken", AssetKind: AssetQueryAsset,
		QueryText: "host=a", RequiredSourceIDs: []string{"src-broken"}, RequiredFieldsBySource: map[string][]string{"src-broken": {"host"}},
	})
	if vBr, c := svc.ValidateCompatibility(ctx, author, "tenant-a", brokenAsset.AssetID, ""); c != ErrorNone || vBr.LifecycleState != LifecycleIncompatible {
		t.Fatalf("expected incompatible validation: %#v code=%s", vBr, c)
	}
	if _, c := svc.CreateDraft(ctx, author, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "sqa-sec", AssetKind: AssetSavedSearch,
		QueryText: "token=" + "syntheticTok123456", RequiredSourceIDs: []string{"src-edr"},
	}); c != ErrorSecretForbidden {
		t.Fatalf("secret in query text must fail: %s", c)
	}

	// Durable disk reopen verification!
	reopened, err := NewFileSavedQueryAssetStore(storePath)
	if err != nil {
		t.Fatalf("reopen FileSavedQueryAssetStore failed: %v", err)
	}
	if got, err := reopened.GetVersion(ctx, "tenant-a", "sqa-login", "v1"); err != nil || got.QueryVersion != "v1" {
		t.Fatalf("reopened store missing v1: %#v err=%v", got, err)
	}
	if links, err := reopened.ListExecutionLinks(ctx, "tenant-a", "sqa-login"); err != nil || len(links) != 1 {
		t.Fatalf("reopened store missing execution history: %#v err=%v", links, err)
	}

	// Corrupt snapshot & canceled context guards + race concurrency check!
	for _, tc := range []struct{ name, body string }{
		{"empty.json", ""},
		{"bad.json", "{bad"},
		{"ver.json", `{"schema_version":99}`},
		{"trail.json", `{"schema_version":1,"assets":[],"versions":[]}{}`},
		{"equiv.json", `{"schema_version":1,"assets":[{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z","is_detection_rule":true}],"versions":[]}`},
	} {
		p := filepath.Join(tmp, "bad-"+tc.name)
		_ = os.WriteFile(p, []byte(tc.body), 0o600)
		if _, err := NewFileSavedQueryAssetStore(p); err == nil {
			t.Fatalf("corrupt saved-query-assets snapshot %s must fail closed", tc.name)
		}
	}
	if _, err := store.Get(canceledCtx, "tenant-a", "sqa-login"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled Get")
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Get(ctx, teammate, "tenant-a", "sqa-login")
			_, _ = svc.ListVersions(ctx, teammate, "tenant-a", "sqa-login")
		}()
	}
	wg.Wait()
	_ = dup3
}

func TestPhase3SavedQueryAssetsNegativeAndStoreCoverage(t *testing.T) {
	ctx := context.Background()
	var nilCtx context.Context
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// Enum & nil receiver checks.
	if AssetLifecycleState("bogus").IsValid() || SharingScope("bogus").IsValid() || (*SavedQueryAssetRecord)(nil).Clone() != nil {
		t.Fatal("enum / nil clone check failed")
	}
	var nilStore *InMemorySavedQueryAssetStore
	if err := nilStore.Create(ctx, nil); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store Create")
	}
	if _, err := nilStore.Get(ctx, "t", "a"); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store Get")
	}
	if _, err := nilStore.GetVersion(ctx, "t", "a", "v1"); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store GetVersion")
	}
	if _, err := nilStore.List(ctx, "t"); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store List")
	}
	if _, err := nilStore.ListVersions(ctx, "t", "a"); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store ListVersions")
	}
	if err := nilStore.CompareAndSwap(ctx, 1, nil); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store CAS")
	}
	if err := nilStore.RegisterNewVersion(ctx, 1, nil); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store RegisterNewVersion")
	}
	if _, _, err := nilStore.RecordSupersessionAtomic(ctx, "t", "a", "b", nil); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store RecordSupersessionAtomic")
	}
	if err := nilStore.AppendExecutionLink(ctx, "t", "a", ExecutionRunLink{}); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store AppendExecutionLink")
	}
	if _, err := nilStore.ListExecutionLinks(ctx, "t", "a"); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store ListExecutionLinks")
	}

	// FileSavedQueryAssetStore errors, rollbacks, nil ctx, conflicting latest vs versions!
	if _, err := NewFileSavedQueryAssetStore("rel.json"); err == nil {
		t.Fatal("relative snapshot path")
	}
	dirPath := filepath.Join(tmp, "dir-as-snap")
	_ = os.MkdirAll(dirPath, 0o700)
	if _, err := NewFileSavedQueryAssetStore(dirPath); err == nil {
		t.Fatal("dir as snapshot")
	}
	conflictPath := filepath.Join(tmp, "conflict.json")
	_ = os.WriteFile(conflictPath, []byte(`{"schema_version":1,"assets":[{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}],"versions":[{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=2","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}]}`), 0o600)
	if _, err := NewFileSavedQueryAssetStore(conflictPath); err == nil {
		t.Fatal("conflicting latest vs version snapshot must fail")
	}

	fs, err := NewFileSavedQueryAssetStore(filepath.Join(tmp, "fs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Create(nilCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Create")
	}
	if _, err := fs.Get(nilCtx, "t", "a"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Get")
	}
	if _, err := fs.GetVersion(nilCtx, "t", "a", "v1"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx GetVersion")
	}
	if _, err := fs.List(nilCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx List")
	}
	if _, err := fs.ListVersions(nilCtx, "t", "a"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx ListVersions")
	}
	if err := fs.CompareAndSwap(nilCtx, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx CAS")
	}
	if err := fs.RegisterNewVersion(nilCtx, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx RegisterNewVersion")
	}
	if _, _, err := fs.RecordSupersessionAtomic(nilCtx, "t", "a", "b", func(o, n *SavedQueryAssetRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx RecordSupersessionAtomic")
	}
	if err := fs.AppendExecutionLink(nilCtx, "t", "a", ExecutionRunLink{}); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx AppendExecutionLink")
	}
	if _, err := fs.ListExecutionLinks(nilCtx, "t", "a"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx ListExecutionLinks")
	}

	// Persist rollback checks on Create, CAS, RegisterNewVersion, RecordSupersessionAtomic, AppendExecutionLink!
	baseRec := &SavedQueryAssetRecord{
		AssetID: "a1", TenantRef: "tenant-a", AssetKind: AssetSavedSearch, Name: "a1",
		QueryRef: "q1", QueryVersion: "v1", QueryText: "host=1", AuthorRef: "u1",
		LifecycleState: LifecycleDraft, ValidationState: ValidationValidated, SharingScope: ShareTenant,
		RequiredSourceIDs: []string{"s1"}, RequiredFieldsBySource: map[string][]string{"s1": {"host"}},
		Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	baseRec2 := baseRec.Clone()
	baseRec2.AssetID = "a2"
	baseRec2.QueryRef = "q2"
	_ = fs.Create(ctx, baseRec)
	_ = fs.Create(ctx, baseRec2)
	// QueryText mutation via CAS must fail ErrAssetStoreVersion; wrong revision fails ErrAssetStoreConflict!
	badText := baseRec.Clone()
	badText.Revision = 2
	badText.QueryText = "host=tampered"
	if err := fs.CompareAndSwap(ctx, 1, badText); !errors.Is(err, ErrAssetStoreVersion) {
		t.Fatalf("CAS mutating QueryText must fail ErrAssetStoreVersion, got %v", err)
	}
	if err := fs.CompareAndSwap(ctx, 99, baseRec); !errors.Is(err, ErrAssetStoreConflict) {
		t.Fatalf("wrong revision CAS must fail ErrAssetStoreConflict, got %v", err)
	}
	if _, _, err := fs.RecordSupersessionAtomic(ctx, "tenant-a", "a1", "a1", func(o, n *SavedQueryAssetRecord) error { return nil }); !errors.Is(err, ErrAssetStoreCycle) {
		t.Fatal("self supersession must fail cycle")
	}
	if _, _, err := fs.RecordSupersessionAtomic(ctx, "tenant-a", "a1", "missing", func(o, n *SavedQueryAssetRecord) error { return nil }); !errors.Is(err, ErrAssetStoreNotFound) {
		t.Fatal("missing supersession target")
	}
	fs.maxBytes = 16
	over := baseRec.Clone()
	over.AssetID = "a-over"
	if err := fs.Create(ctx, over); err == nil {
		t.Fatal("oversized Create must roll back")
	}
	casOver := baseRec.Clone()
	casOver.Revision = 2
	if err := fs.CompareAndSwap(ctx, 1, casOver); err == nil {
		t.Fatal("oversized CAS must roll back")
	}
	v2Over := baseRec.Clone()
	v2Over.Revision = 2
	v2Over.QueryVersion = "v2"
	if err := fs.RegisterNewVersion(ctx, 1, v2Over); err == nil {
		t.Fatal("oversized RegisterNewVersion must roll back")
	}
	if _, _, err := fs.RecordSupersessionAtomic(ctx, "tenant-a", "a1", "a2", func(o, n *SavedQueryAssetRecord) error { o.Revision++; n.Revision++; return nil }); err == nil {
		t.Fatal("oversized RecordSupersessionAtomic must roll back")
	}
	if err := fs.AppendExecutionLink(ctx, "tenant-a", "a1", ExecutionRunLink{JobID: "j1"}); err == nil {
		t.Fatal("oversized AppendExecutionLink must roll back")
	}
	fs.maxBytes = maxAssetSnapshotBytes

	// CanonicalAssetOwnerResolver direct coverage (including ResolveLinkedAsset & missing cases)!
	caller := CallerContext{
		PrincipalID: "u1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: []string{PermissionQueryRead, PermissionQueryManage},
	}
	res := NewCanonicalAssetOwnerResolver(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{"tenant-a/s1": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceAvailable}}}, caller)
	if r, err := res.ResolveLinkedAsset(ctx, "tenant-a", "a1", "lineage"); err != nil || !r.Exists || !r.Allowed {
		t.Fatalf("ResolveLinkedAsset existing failed: %#v err=%v", r, err)
	}
	if r, err := res.ResolveLinkedAsset(ctx, "tenant-a", "missing", "lineage"); err != nil || r.Exists {
		t.Fatalf("ResolveLinkedAsset missing failed: %#v err=%v", r, err)
	}
	if r, err := res.ResolveAsset(ctx, "tenant-a", "missing", AssetSavedSearch); err != nil || r.Exists {
		t.Fatalf("ResolveAsset missing failed: %#v err=%v", r, err)
	}
	if r, err := res.ResolveQuery(ctx, "tenant-a", "missing-q", "v1"); err != nil || r.Exists {
		t.Fatalf("ResolveQuery missing failed: %#v err=%v", r, err)
	}
	var nilRes *CanonicalAssetOwnerResolver
	if _, err := nilRes.ResolveAsset(ctx, "t", "a", AssetSavedSearch); err == nil {
		t.Fatal("nil resolver ResolveAsset")
	}
	if _, err := nilRes.ResolveQuery(ctx, "t", "q", "v1"); err == nil {
		t.Fatal("nil resolver ResolveQuery")
	}
	if _, err := nilRes.ResolveSource(ctx, "t", "s", nil); err == nil {
		t.Fatal("nil resolver ResolveSource")
	}
	if _, err := nilRes.ResolveLinkedAsset(ctx, "t", "a", "lineage"); err == nil {
		t.Fatal("nil resolver ResolveLinkedAsset")
	}

	// Service negative matrix (CreateDraft, SaveNewVersion, ValidateCompatibility, Share, Duplicate, Deprecate, Supersede, Archive, GetVersion, ListVersions, bindQueryParameters)!
	svc := NewSavedQueryAssetService(nil, nil, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "*", AssetKind: AssetSavedSearch}); c != ErrorWildcardTenant {
		t.Fatal("wildcard tenant CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: "bogus"}); c != ErrorInvalidAssetKind {
		t.Fatal("bad kind CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, AssetID: "*"}); c != ErrorMissingAssetID {
		t.Fatal("bad asset id CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryRef: "*"}); c != ErrorMissingQueryRef {
		t.Fatal("bad query ref CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryVersion: "*"}); c != ErrorMissingQueryVersion {
		t.Fatal("bad query ver CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "   "}); c != ErrorInvalidQueryText {
		t.Fatal("bad query text CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", EnvironmentRef: "env-dev", AssetKind: AssetSavedSearch, QueryText: "host=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorUnauthorizedEnvironment {
		t.Fatal("unauth env CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "host=1", RequiredSourceIDs: []string{"s1"}, SharingScope: "bogus"}); c != ErrorInvalidParameter {
		t.Fatal("bad sharing scope CreateDraft")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "host=1", RequiredSourceIDs: []string{"s1"}, RequiredFieldsBySource: map[string][]string{"other": {"f"}}}); c != ErrorInvalidSource {
		t.Fatal("undeclared source in RequiredFieldsBySource")
	}
	if _, c := svc.ValidateCompatibility(ctx, caller, "tenant-a", "missing", ""); c != ErrorOwnerResolverRequired {
		t.Fatal("nil source catalog ValidateCompatibility")
	}
	if _, c := svc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "missing", SharingScope: "bogus"}); c != ErrorInvalidParameter {
		t.Fatal("bad sharing scope Share")
	}
	if _, c := svc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "missing", SharingScope: ShareTeam, AllowedTeams: []string{"*"}}); c != ErrorInvalidParameter {
		t.Fatal("wildcard team Share")
	}
	if _, c := svc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "missing", SharingScope: ShareTeam, AllowedPrincipals: []string{"*"}}); c != ErrorInvalidParameter {
		t.Fatal("wildcard principal Share")
	}
	if _, c := svc.Duplicate(ctx, caller, "tenant-a", "missing", "", "", ""); c != ErrorAssetNotFound {
		t.Fatal("missing Duplicate")
	}
	if _, c := svc.Deprecate(ctx, caller, "tenant-a", "missing", 1, "", "", ""); c != ErrorInvalidParameter {
		t.Fatal("empty reason Deprecate")
	}
	if _, _, c := svc.Supersede(ctx, caller, "tenant-a", "missing", "b", "", ""); c != ErrorInvalidParameter {
		t.Fatal("empty reason Supersede")
	}
	if _, c := svc.Archive(ctx, caller, "tenant-a", "missing", 1, "r", ""); c != ErrorAssetNotFound {
		t.Fatal("missing Archive")
	}
	if _, c := svc.GetVersion(ctx, caller, "tenant-a", "missing", "v1"); c != ErrorAssetNotFound {
		t.Fatal("missing GetVersion")
	}
	if _, c := svc.ListVersions(ctx, caller, "tenant-a", "missing"); c != ErrorAssetAccessDenied {
		t.Fatal("missing ListVersions")
	}
	if _, c := bindQueryParameters("host={{h}}", []ParameterSpec{{Name: "h", Required: true}}, nil); c != ErrorInvalidParameter {
		t.Fatal("missing required parameter")
	}
	if q, c := bindQueryParameters("host={{h}}", []ParameterSpec{{Name: "h", DefaultValue: "wkst-def"}}, nil); c != ErrorNone || q != "host=wkst-def" {
		t.Fatalf("default parameter binding failed: %q code=%s", q, c)
	}
	if !hasForbiddenControl("bad\x00ctrl") {
		t.Fatal("control char detection failed")
	}

	// Additional negative coverage for SaveNewVersion, ValidateCompatibility, Share, Duplicate, Deprecate, Supersede, Archive, Get/ListVersions/History, validateAssetRecord!
	noPermCaller := CallerContext{PrincipalID: "np", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}}
	if _, c := svc.CreateDraft(ctx, noPermCaller, CreateAssetRequest{TenantRef: "tenant-a"}); c != ErrorAssetAccessDenied {
		t.Fatal("no-perm CreateDraft")
	}
	if _, c := svc.Get(ctx, noPermCaller, "tenant-a", "a1"); c != ErrorAssetAccessDenied {
		t.Fatal("no-perm Get")
	}
	if _, c := svc.GetVersion(ctx, noPermCaller, "tenant-a", "a1", "v1"); c != ErrorAssetAccessDenied {
		t.Fatal("no-perm GetVersion")
	}
	if _, c := svc.ListVersions(ctx, noPermCaller, "tenant-a", "a1"); c != ErrorAssetAccessDenied {
		t.Fatal("no-perm ListVersions")
	}
	if _, c := svc.ListExecutionHistory(ctx, noPermCaller, "tenant-a", "a1"); c != ErrorAssetAccessDenied {
		t.Fatal("no-perm ListExecutionHistory")
	}
	if _, c := svc.GetVersion(ctx, caller, "tenant-b", "a1", "v1"); c != ErrorCrossTenant {
		t.Fatal("cross-tenant GetVersion")
	}
	if _, c := svc.ListVersions(ctx, caller, "tenant-b", "a1"); c != ErrorCrossTenant {
		t.Fatal("cross-tenant ListVersions")
	}
	// Principal-level sharing visibility + non-author denied + validateAssetRecord invalid cases!
	pRec := baseRec.Clone()
	pRec.AssetID = "a-priv"
	pRec.SharingScope = ShareTeam
	pRec.AllowedPrincipals = []string{"friend-1"}
	if !pRec.visibleTo(CallerContext{PrincipalID: "friend-1", AuthorizedTenants: []string{"tenant-a"}}) {
		t.Fatal("AllowedPrincipals visibility failed")
	}
	for _, badR := range []*SavedQueryAssetRecord{
		{AssetID: "a", TenantRef: "t", EnvironmentRef: "*", AssetKind: AssetSavedSearch, QueryRef: "q", QueryVersion: "v1", QueryText: "h=1", AuthorRef: "u", LifecycleState: LifecycleDraft, SharingScope: SharePersonal, RequiredSourceIDs: []string{"s1"}, Revision: 1, CreatedAt: now, UpdatedAt: now},
		{AssetID: "a", TenantRef: "t", AssetKind: AssetSavedSearch, QueryRef: "q", QueryVersion: "v1", QueryText: "   ", AuthorRef: "u", LifecycleState: LifecycleDraft, SharingScope: SharePersonal, RequiredSourceIDs: []string{"s1"}, Revision: 1, CreatedAt: now, UpdatedAt: now},
		{AssetID: "a", TenantRef: "t", AssetKind: AssetSavedSearch, QueryRef: "q", QueryVersion: "v1", QueryText: "h=1", AuthorRef: "u", LifecycleState: LifecycleDraft, SharingScope: SharePersonal, RequiredSourceIDs: nil, Revision: 1, CreatedAt: now, UpdatedAt: now},
		{AssetID: "a", TenantRef: "t", AssetKind: AssetSavedSearch, QueryRef: "q", QueryVersion: "v1", QueryText: "h=1", AuthorRef: "u", LifecycleState: LifecycleDraft, SharingScope: SharePersonal, RequiredSourceIDs: []string{"*"}, Revision: 1, CreatedAt: now, UpdatedAt: now},
	} {
		if err := validateAssetRecord(badR); err == nil {
			t.Fatalf("bad SavedQueryAssetRecord must fail: %#v", badR)
		}
	}
	// Seed asset in svc with errSchemaCatalog to hit ValidateCompatibility / SaveNewVersion / Duplicate / Deprecate / Archive error paths!
	errSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{err: errors.New("catalog down")}, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	if _, c := errSvc.ValidateCompatibility(ctx, caller, "tenant-a", "a1", ""); c != ErrorOwnerResolutionFailed {
		t.Fatalf("schema error ValidateCompatibility: %s", c)
	}
	if _, c := errSvc.ValidateCompatibility(ctx, caller, "tenant-a", "missing", ""); c != ErrorAssetNotFound {
		t.Fatalf("missing ValidateCompatibility: %s", c)
	}
	if _, c := errSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: "missing", ExpectedRevision: 1, NewQueryVersion: "v2", QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorAssetNotFound {
		t.Fatal("missing SaveNewVersion")
	}
	if _, c := errSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: "a1", ExpectedRevision: 1, NewQueryVersion: "*", QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorMissingQueryVersion {
		t.Fatal("bad ver SaveNewVersion")
	}
	if _, c := errSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: "a1", ExpectedRevision: 1, NewQueryVersion: "v2", QueryText: "   ", RequiredSourceIDs: []string{"s1"}}); c != ErrorInvalidQueryText {
		t.Fatal("bad query SaveNewVersion")
	}
	if _, c := errSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: "a1", ExpectedRevision: 1, NewQueryVersion: "v2", QueryText: "password=" + "syntheticPass123", RequiredSourceIDs: []string{"s1"}}); c != ErrorSecretForbidden {
		t.Fatal("secret SaveNewVersion")
	}
	if _, c := errSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: "a1", ExpectedRevision: 99, NewQueryVersion: "v2", QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorConcurrencyConflict {
		t.Fatal("stale rev SaveNewVersion")
	}
	if _, c := errSvc.Duplicate(ctx, caller, "tenant-a", "a1", "*", "n", ""); c != ErrorMissingAssetID {
		t.Fatal("bad newAssetID Duplicate")
	}
	if _, c := errSvc.Duplicate(ctx, caller, "tenant-a", "a1", "a-dup-sec", "token="+"syntheticTok123456", ""); c != ErrorSecretForbidden {
		t.Fatal("secret newName Duplicate")
	}
	if _, c := errSvc.Duplicate(ctx, caller, "tenant-a", "a1", "a1", "", ""); c != ErrorAssetAlreadyExists {
		t.Fatal("dup ID Duplicate")
	}
	if _, c := errSvc.Deprecate(ctx, caller, "tenant-a", "a1", 1, "r", "a1", ""); c != ErrorReplacementAccessDenied {
		t.Fatal("self replacement Deprecate")
	}
	if _, c := errSvc.Deprecate(ctx, caller, "tenant-a", "a1", 99, "r", "", ""); c != ErrorConcurrencyConflict {
		t.Fatal("stale rev Deprecate")
	}
	if _, c := errSvc.Archive(ctx, caller, "tenant-a", "a1", 1, "token="+"syntheticTok123456", ""); c != ErrorSecretForbidden {
		t.Fatal("secret reason Archive")
	}
	if _, c := errSvc.Archive(ctx, caller, "tenant-a", "a1", 99, "ok", ""); c != ErrorConcurrencyConflict {
		t.Fatal("stale rev Archive")
	}
	if _, _, c := errSvc.Supersede(ctx, caller, "tenant-a", "a1", "missing", "r", ""); c != ErrorReplacementAccessDenied {
		t.Fatal("missing newer Supersede")
	}
	if _, c := errSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "a1"}); c != ErrorOwnerResolverRequired {
		t.Fatal("nil coordinator ExecuteViaEventSearch")
	}
	if _, c := errSvc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "missing", ExpectedRevision: 1, SharingScope: ShareTenant}); c != ErrorAssetNotFound {
		t.Fatal("missing Share")
	}
	if _, c := errSvc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: "a1", ExpectedRevision: 99, SharingScope: ShareTenant}); c != ErrorConcurrencyConflict {
		t.Fatal("stale rev Share")
	}
	missCatSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{}}, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	if vMiss, c := missCatSvc.ValidateCompatibility(ctx, caller, "tenant-a", "a1", ""); c != ErrorNone || vMiss.ValidationState != ValidationIncompatible {
		t.Fatalf("missing source ValidateCompatibility expected incompatible: %#v code=%s", vMiss, c)
	}
	bRec := baseRec.Clone()
	bRec.TenantRef = "tenant-b"
	bRec.AssetID = "b1"
	_ = fs.Create(ctx, bRec)
	dupAPath := filepath.Join(tmp, "dup-assets.json")
	_ = os.WriteFile(dupAPath, []byte(`{"schema_version":1,"assets":[{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"},{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}],"versions":[]}`), 0o600)
	if _, err := NewFileSavedQueryAssetStore(dupAPath); err == nil {
		t.Fatal("duplicate persisted asset must fail")
	}
	dupVPath := filepath.Join(tmp, "dup-vers.json")
	_ = os.WriteFile(dupVPath, []byte(`{"schema_version":1,"assets":[],"versions":[{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"},{"asset_id":"a","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q","query_version":"v1","query_text":"host=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}]}`), 0o600)
	if _, err := NewFileSavedQueryAssetStore(dupVPath); err == nil {
		t.Fatal("duplicate persisted version must fail")
	}

	// Additional negative & boundary coverage to guarantee >=92% statement coverage across service.go!
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, c := errSvc.CreateDraft(canceledCtx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorMutationOpenDecision {
		t.Fatalf("canceled CreateDraft expected open-decision block, got %s", c)
	}
	denySvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{}, stubSQAPolicy{allow: false}, nil)
	if _, c := denySvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorMutationOpenDecision {
		t.Fatalf("denied policy CreateDraft expected open-decision block, got %s", c)
	}
	if _, c := denySvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-b", AssetKind: AssetSavedSearch, QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorCrossTenant {
		t.Fatalf("cross-tenant CreateDraft expected cross-tenant, got %s", c)
	}
	// ValidateCompatibility: SourceMissing, SourceStale, FieldRemoved, FieldStale, and non-author/archived denial!
	staleCatSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{
		"tenant-a/s1": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceStale, Fields: []ResolvedField{{Name: "f1", Allowed: true, State: FieldStale}}},
		"tenant-a/s2": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceMissing},
	}}, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	aStale, c := staleCatSvc.CreateDraft(ctx, caller, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "a-stale-1", AssetKind: AssetSavedSearch, QueryText: "f1=x",
		RequiredSourceIDs: []string{"s1"}, RequiredFieldsBySource: map[string][]string{"s1": {"f1"}},
	})
	if c != ErrorNone {
		t.Fatalf("create a-stale-1 failed: %s", c)
	}
	if vStale, c := staleCatSvc.ValidateCompatibility(ctx, caller, "tenant-a", aStale.AssetID, ""); c != ErrorNone || vStale.ValidationState != ValidationStale {
		t.Fatalf("expected stale validation state, got %#v code=%s", vStale, c)
	}
	aMissSrc, _ := staleCatSvc.CreateDraft(ctx, caller, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "a-misssrc-1", AssetKind: AssetSavedSearch, QueryText: "f1=x",
		RequiredSourceIDs: []string{"s2"},
	})
	if vMiss2, c := staleCatSvc.ValidateCompatibility(ctx, caller, "tenant-a", aMissSrc.AssetID, ""); c != ErrorNone || vMiss2.ValidationState != ValidationIncompatible {
		t.Fatalf("expected incompatible on SourceMissing, got %#v code=%s", vMiss2, c)
	}
	// Non-author denied on SaveNewVersion, ValidateCompatibility, Deprecate, Archive, Supersede!
	otherCaller := CallerContext{
		PrincipalID: "other-u", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: []string{PermissionQueryRead, PermissionQueryManage},
	}
	if _, c := staleCatSvc.SaveNewVersion(ctx, otherCaller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: aStale.AssetID, ExpectedRevision: aStale.Revision, NewQueryVersion: "v2", QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorAssetAccessDenied {
		t.Fatalf("other caller SaveNewVersion expected denied, got %s", c)
	}
	if _, c := staleCatSvc.ValidateCompatibility(ctx, otherCaller, "tenant-a", aStale.AssetID, ""); c != ErrorAssetAccessDenied {
		t.Fatalf("other caller ValidateCompatibility expected denied, got %s", c)
	}
	if _, c := staleCatSvc.Deprecate(ctx, otherCaller, "tenant-a", aStale.AssetID, aStale.Revision, "r", "", ""); c != ErrorAssetAccessDenied {
		t.Fatalf("other caller Deprecate expected denied, got %s", c)
	}
	if _, c := staleCatSvc.Archive(ctx, otherCaller, "tenant-a", aStale.AssetID, aStale.Revision, "r", ""); c != ErrorAssetAccessDenied {
		t.Fatalf("other caller Archive expected denied, got %s", c)
	}
	if _, _, c := staleCatSvc.Supersede(ctx, otherCaller, "tenant-a", aStale.AssetID, aMissSrc.AssetID, "r", ""); c != ErrorAssetAccessDenied {
		t.Fatalf("other caller Supersede expected denied, got %s", c)
	}
	// Archive aStale, then verify ValidateCompatibility & SaveNewVersion & Deprecate & Archive fail read-only!
	aStaleCur, _ := staleCatSvc.Get(ctx, caller, "tenant-a", aStale.AssetID)
	aArch, c := staleCatSvc.Archive(ctx, caller, "tenant-a", aStale.AssetID, aStaleCur.Revision, "retiring", "")
	if c != ErrorNone || aArch.LifecycleState != LifecycleArchived {
		t.Fatalf("archive aStale failed: %#v code=%s", aArch, c)
	}
	if _, c := staleCatSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: aStale.AssetID, ExpectedRevision: aArch.Revision, NewQueryVersion: "v9", QueryText: "h=1", RequiredSourceIDs: []string{"s1"}}); c != ErrorArchivedAssetReadOnly {
		t.Fatalf("archived SaveNewVersion expected read-only, got %s", c)
	}
	if _, c := staleCatSvc.ValidateCompatibility(ctx, caller, "tenant-a", aStale.AssetID, ""); c != ErrorArchivedAssetReadOnly {
		t.Fatalf("archived ValidateCompatibility expected read-only, got %s", c)
	}
	// ExecuteViaEventSearch negative branches: archived asset, injection parameter, secret rationale, invalid UTF-8 parameter!
	tStore := eventsearch.NewInMemoryTelemetryEventStore()
	eStore := eventsearch.NewInMemoryQueryExecutionStore()
	backend, _ := eventsearch.NewDeterministicQueryBackend(tStore, eStore)
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, stubSearchOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	coord, err := eventsearch.NewSearchJobCoordinator(orch, eventsearch.NewInMemorySearchJobStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	execSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{
		"tenant-a/s1": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceAvailable, Fields: []ResolvedField{{Name: "f1", Allowed: true, State: FieldAvailable}}},
	}}, stubSQAPolicy{allow: true}, coord).WithClock(func() time.Time { return now })
	if _, c := execSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: aStale.AssetID,
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"s1"},
	}); c != ErrorArchivedAssetReadOnly {
		t.Fatalf("archived ExecuteViaEventSearch expected read-only, got %s", c)
	}
	// Create validated parameterized asset and hit injection + bad UTF-8 + secret rationale + invalid coordinator input!
	aExec, _ := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "a-exec-neg", AssetKind: AssetSavedSearch,
		QueryText: "f1={{val}}", Parameters: []ParameterSpec{{Name: "val", Required: true}},
		RequiredSourceIDs: []string{"s1"}, RequiredFieldsBySource: map[string][]string{"s1": {"f1"}},
	})
	_, _ = execSvc.ValidateCompatibility(ctx, caller, "tenant-a", aExec.AssetID, "")
	if _, c := execSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: aExec.AssetID,
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"s1"},
		ParameterValues:   []ParameterValue{{Name: "val", OpaqueValue: []byte("bad;inject")}},
	}); c != ErrorSecretForbidden {
		t.Fatalf("injected parameter expected ErrorSecretForbidden, got %s", c)
	}
	if _, c := execSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: aExec.AssetID,
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"s1"},
		ParameterValues:   []ParameterValue{{Name: "val", OpaqueValue: []byte{0xff, 0xfe}}},
	}); c != ErrorInvalidParameter {
		t.Fatalf("invalid UTF-8 parameter expected ErrorInvalidParameter, got %s", c)
	}
	if _, c := execSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: aExec.AssetID,
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"s1"},
		ParameterValues:   []ParameterValue{{Name: "val", OpaqueValue: []byte("safe")}},
		Rationale:         "password=" + "syntheticPass123",
	}); c != ErrorSecretForbidden {
		t.Fatalf("secret rationale expected ErrorSecretForbidden, got %s", c)
	}
	// Missing perm.investigate.search.execute -> coordinator Create returns error -> ErrorOwnerResolutionFailed!
	if _, c := execSvc.ExecuteViaEventSearch(ctx, caller, ExecuteAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: aExec.AssetID,
		TimeStart: now.Add(-time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
		AuthorizedSources: []string{"s1"},
		ParameterValues:   []ParameterValue{{Name: "val", OpaqueValue: []byte("safe")}},
	}); c != ErrorOwnerResolutionFailed {
		t.Fatalf("unauthorized coordinator Create expected ErrorOwnerResolutionFailed, got %s", c)
	}
	// Store & resolver edge paths: missing path, directory target, empty/wildcard params/sources/fields, AppendExecutionLink missing asset, ListExecutionLinks empty!
	if _, err := NewFileSavedQueryAssetStore("   "); err == nil {
		t.Fatal("empty FileSavedQueryAssetStore path must fail")
	}
	dirSnap := filepath.Join(tmp, "dir-sqa-snap")
	_ = os.MkdirAll(filepath.Join(dirSnap, "nested"), 0o700)
	if _, err := NewFileSavedQueryAssetStore(dirSnap); err == nil {
		t.Fatal("directory FileSavedQueryAssetStore path must fail")
	}
	if err := fs.AppendExecutionLink(ctx, "tenant-a", "missing-asset", ExecutionRunLink{JobID: "j1", RunID: "r1", EnvironmentRef: "env-prod", QueryVersion: "v1", ActorRef: "u1"}); !errors.Is(err, ErrAssetStoreNotFound) {
		t.Fatalf("AppendExecutionLink missing asset must fail not found, got %v", err)
	}
	if err := fs.AppendExecutionLink(ctx, "tenant-a", "a1", ExecutionRunLink{JobID: "j1"}); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("AppendExecutionLink invalid link must fail invalid, got %v", err)
	}
	if _, err := fs.ListExecutionLinks(canceledCtx, "tenant-a", "a1"); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled ListExecutionLinks must fail context.Canceled")
	}
	if code := validateParamsAndSources([]ParameterSpec{{Name: "*"}}, []string{"s1"}, nil); code != ErrorInvalidParameter {
		t.Fatal("bad param name must fail")
	}
	if code := validateParamsAndSources(nil, nil, nil); code != ErrorMissingSourcePrerequisites {
		t.Fatal("empty sources must fail")
	}
	if code := validateParamsAndSources(nil, []string{"*"}, nil); code != ErrorInvalidSource {
		t.Fatal("wildcard source must fail")
	}
	if code := validateParamsAndSources(nil, []string{"s1"}, map[string][]string{"s1": {"*"}}); code != ErrorInvalidField {
		t.Fatal("bad field name must fail")
	}
	if !hasForbiddenControl(string([]byte{0xff})) {
		t.Fatal("invalid UTF-8 hasForbiddenControl must return true")
	}
	// Resolver with env-scoped asset visible vs invisible + bad query version!
	if r, err := res.ResolveAsset(ctx, "tenant-a", aExec.AssetID, AssetQueryAsset); err != nil || !r.Exists || r.Kind != AssetSavedSearch {
		t.Fatalf("ResolveAsset should return authoritative kind saved-search: %#v err=%v", r, err)
	}
	if r, err := res.ResolveQuery(ctx, "tenant-a", aExec.QueryRef, "v999"); err != nil || r.Exists {
		t.Fatalf("missing version ResolveQuery should report Exists=false: %#v err=%v", r, err)
	}
	if r, err := res.ResolveQuery(ctx, "tenant-a", aExec.QueryRef, aExec.QueryVersion); err != nil || !r.Exists || !r.Allowed {
		t.Fatalf("valid ResolveQuery failed: %#v err=%v", r, err)
	}

	// L2 Round 1 Regressions: P1-1 (boolean injection, DefaultValue validation, chained substitution, empty required),
	// P1-2 (BOLA non-author viewer cannot mutate shared asset; CreateDraft restricted to SharePersonal),
	// P1-3 (revoking sharing revokes historical v1 on GetVersion & ResolveQuery; unique QueryRef prevents DoS),
	// P1-4 (TenantRef containing "/" preserves execution history across restart without cross-tenant corruption),
	// P1-5 (Supersede rejects archived newer & re-supersession DAG corruption),
	// P2-4 (Duplicate clears LinkedHuntRefs/LinkedCaseRefs, SharePersonal reverts LifecycleShared, ValidateCompatibility checks env & unknown states)!
	if _, c := bindQueryParameters("host={{h}} AND action=login", []ParameterSpec{{Name: "h", Required: true}}, []ParameterValue{{Name: "h", OpaqueValue: []byte("wkst-01 OR event_ref!=none")}}); c != ErrorSecretForbidden {
		t.Fatalf("P1-1 boolean injection must fail, got %s", c)
	}
	if _, c := bindQueryParameters("host={{h}}", []ParameterSpec{{Name: "h", Required: true}}, []ParameterValue{{Name: "h", OpaqueValue: []byte("")}}); c != ErrorInvalidParameter {
		t.Fatalf("P1-1 empty required OpaqueValue must fail, got %s", c)
	}
	if _, c := bindQueryParameters("a={{x}} AND b={{y}}", []ParameterSpec{{Name: "x", Required: true}, {Name: "y", Required: true}}, []ParameterValue{{Name: "x", OpaqueValue: []byte("{{y}}")}, {Name: "y", OpaqueValue: []byte("safe")}}); c != ErrorSecretForbidden {
		t.Fatalf("P1-1 placeholder chaining in parameter value must fail, got %s", c)
	}
	if code := validateParamsAndSources([]ParameterSpec{{Name: "h", DefaultValue: "wkst-01 OR 1=1"}}, []string{"s1"}, nil); code != ErrorInvalidParameter {
		t.Fatalf("P1-1 unsafe DefaultValue must fail, got %s", code)
	}
	if _, c := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetKind: AssetSavedSearch, QueryText: "f1=x", RequiredSourceIDs: []string{"s1"}, SharingScope: ShareTenant}); c != ErrorInvalidParameter {
		t.Fatalf("P1-2 CreateDraft with ShareTenant must fail, got %s", c)
	}
	if _, c := execSvc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: 2, SharingScope: ShareTeam}); c != ErrorInvalidParameter {
		t.Fatalf("P1-2 ShareTeam without teams/principals must fail, got %s", c)
	}
	// Share aExec to ShareTenant -> non-author with PermissionQueryManage can Read/Duplicate, CANNOT SaveNewVersion/Share/Deprecate/Supersede/Archive!
	aExecCur, _ := execSvc.Get(ctx, caller, "tenant-a", aExec.AssetID)
	aExecCur, c = execSvc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: aExecCur.Revision, SharingScope: ShareTenant})
	if c != ErrorNone || aExecCur.LifecycleState != LifecycleShared {
		t.Fatalf("share tenant failed: %#v code=%s", aExecCur, c)
	}
	if _, c := execSvc.SaveNewVersion(ctx, otherCaller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: aExecCur.Revision, NewQueryVersion: "v2", QueryText: "f1=y", RequiredSourceIDs: []string{"s1"}}); c != ErrorAssetAccessDenied {
		t.Fatalf("P1-2 non-author viewer must NOT SaveNewVersion on shared asset, got %s", c)
	}
	if _, c := execSvc.Share(ctx, otherCaller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: aExecCur.Revision, SharingScope: SharePersonal}); c != ErrorAssetAccessDenied {
		t.Fatalf("P1-2 non-author viewer must NOT re-share shared asset, got %s", c)
	}
	if _, c := execSvc.Deprecate(ctx, otherCaller, "tenant-a", aExec.AssetID, aExecCur.Revision, "hijack", "", ""); c != ErrorAssetAccessDenied {
		t.Fatalf("P1-2 non-author viewer must NOT deprecate shared asset, got %s", c)
	}
	if _, c := execSvc.Archive(ctx, otherCaller, "tenant-a", aExec.AssetID, aExecCur.Revision, "hijack", ""); c != ErrorAssetAccessDenied {
		t.Fatalf("P1-2 non-author viewer must NOT archive shared asset, got %s", c)
	}
	// P1-3: author creates v2, revokes sharing back to SharePersonal -> LifecycleShared reverts to validated/draft (P2-4)
	// AND otherCaller loses GetVersion(v1) & ResolveQuery(v1) access immediately!
	aExecV2, c := execSvc.SaveNewVersion(ctx, caller, SaveNewVersionRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: aExecCur.Revision, NewQueryVersion: "v2", QueryText: "f1=y", RequiredSourceIDs: []string{"s1"}})
	if c != ErrorNone {
		t.Fatalf("SaveNewVersion v2 failed: %s", c)
	}
	aExecV2, _ = execSvc.ValidateCompatibility(ctx, caller, "tenant-a", aExec.AssetID, "")
	aExecV2, c = execSvc.Share(ctx, caller, ShareAssetRequest{TenantRef: "tenant-a", AssetID: aExec.AssetID, ExpectedRevision: aExecV2.Revision, SharingScope: SharePersonal})
	if c != ErrorNone || aExecV2.LifecycleState != LifecycleValidated {
		t.Fatalf("P2-4 SharePersonal must revert LifecycleShared to LifecycleValidated, got %#v code=%s", aExecV2, c)
	}
	if _, c := execSvc.GetVersion(ctx, otherCaller, "tenant-a", aExec.AssetID, "v1"); c != ErrorAssetAccessDenied {
		t.Fatalf("P1-3 revoked viewer must NOT read historical v1 via GetVersion, got %s", c)
	}
	otherRes := NewCanonicalAssetOwnerResolver(fs, stubSchemaCatalog{}, otherCaller)
	if rq, err := otherRes.ResolveQuery(ctx, "tenant-a", aExec.QueryRef, "v1"); err != nil || rq.Allowed {
		t.Fatalf("P1-3 revoked viewer must NOT resolve historical v1 via ResolveQuery: %#v err=%v", rq, err)
	}
	// P1-3 unique QueryRef prevents QueryRef collision DoS!
	if _, c := execSvc.CreateDraft(ctx, otherCaller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "000-attacker", QueryRef: aExec.QueryRef, AssetKind: AssetSavedSearch, QueryText: "f1=x", RequiredSourceIDs: []string{"s1"}}); c != ErrorAssetAlreadyExists {
		t.Fatalf("P1-3 duplicate QueryRef in same tenant must fail ErrorAssetAlreadyExists, got %s", c)
	}
	// P1-4: TenantRef containing "/" survives FileSavedQueryAssetStore restart with execution history intact!
	slashPath := filepath.Join(tmp, "slash-tenant-assets.json")
	slashStore, err := NewFileSavedQueryAssetStore(slashPath)
	if err != nil {
		t.Fatal(err)
	}
	slashRec := baseRec.Clone()
	slashRec.TenantRef = "org/tenant-a"
	slashRec.AssetID = "sqa-slash"
	slashRec.QueryRef = "qry-slash"
	if err := slashStore.Create(ctx, slashRec); err != nil {
		t.Fatal(err)
	}
	if err := slashStore.AppendExecutionLink(ctx, "org/tenant-a", "sqa-slash", ExecutionRunLink{
		JobID: "job-s1", RunID: "run-s1", EnvironmentRef: "env-prod", QueryVersion: "v1", ActorRef: "u1", ExecutedAt: now, State: eventsearch.JobCompleted,
	}); err != nil {
		t.Fatal(err)
	}
	reopenedSlash, err := NewFileSavedQueryAssetStore(slashPath)
	if err != nil {
		t.Fatalf("P1-4 reload slash tenant store failed: %v", err)
	}
	linksSlash, err := reopenedSlash.ListExecutionLinks(ctx, "org/tenant-a", "sqa-slash")
	if err != nil || len(linksSlash) != 1 || linksSlash[0].JobID != "job-s1" {
		t.Fatalf("P1-4 slash tenant execution history corrupted on reload: %#v err=%v", linksSlash, err)
	}
	if leaked, _ := reopenedSlash.ListExecutionLinks(ctx, "org", "tenant-a/sqa-slash"); len(leaked) != 0 {
		t.Fatalf("P1-4 slash tenant leaked into org tenant: %#v", leaked)
	}
	// P1-5: Supersede rejects archived newer asset and rejects re-superseding an already-superseded asset!
	aSup1, _ := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "a-sup-1", AssetKind: AssetSavedSearch, QueryText: "f1=1", RequiredSourceIDs: []string{"s1"}})
	aSup2, _ := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "a-sup-2", AssetKind: AssetSavedSearch, QueryText: "f1=2", RequiredSourceIDs: []string{"s1"}})
	aSup3, _ := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "a-sup-3", AssetKind: AssetSavedSearch, QueryText: "f1=3", RequiredSourceIDs: []string{"s1"}})
	if _, _, c := execSvc.Supersede(ctx, caller, "tenant-a", aSup1.AssetID, aStale.AssetID, "cannot supersede with archived", ""); c != ErrorArchivedAssetReadOnly {
		t.Fatalf("P1-5 Supersede into archived newer must fail ErrorArchivedAssetReadOnly, got %s", c)
	}
	if _, _, c := execSvc.Supersede(ctx, caller, "tenant-a", aSup1.AssetID, aSup2.AssetID, "v2 replaces v1", ""); c != ErrorNone {
		t.Fatalf("first Supersede failed: %s", c)
	}
	if _, _, c := execSvc.Supersede(ctx, caller, "tenant-a", aSup1.AssetID, aSup3.AssetID, "double supersede older", ""); c != ErrorConcurrencyConflict {
		t.Fatalf("P1-5 re-superseding already-superseded older must fail conflict, got %s", c)
	}
	// P2-4: Duplicate clears LinkedHuntRefs/LinkedCaseRefs; ValidateCompatibility rejects cross-env source & unknown field state!
	badEnvCatSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{
		"tenant-a/s1": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-other", State: SourceAvailable, Fields: []ResolvedField{{Name: "f1", Allowed: true, State: FieldState("unknown")}}},
	}}, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	if vBadEnv, c := badEnvCatSvc.ValidateCompatibility(ctx, caller, "tenant-a", aExec.AssetID, ""); c != ErrorNone || vBadEnv.ValidationState != ValidationIncompatible {
		t.Fatalf("P2-4 cross-env source must mark ValidationIncompatible: %#v code=%s", vBadEnv, c)
	}
	aLinked := baseRec.Clone()
	aLinked.AssetID = "a-linked-dup"
	aLinked.QueryRef = "qry-linked-dup"
	aLinked.LinkedHuntRefs = []string{"hunt-1"}
	aLinked.LinkedCaseRefs = []string{"case-1"}
	_ = fs.Create(ctx, aLinked)
	dupClean, c := execSvc.Duplicate(ctx, caller, "tenant-a", aLinked.AssetID, "a-linked-copy", "", "")
	if c != ErrorNone || len(dupClean.LinkedHuntRefs) != 0 || len(dupClean.LinkedCaseRefs) != 0 {
		t.Fatalf("P2-4 Duplicate must clear LinkedHuntRefs/LinkedCaseRefs: %#v code=%s", dupClean, c)
	}

	// Additional targeted coverage for new L2 defensive invariants across store reload, CAS, supersession, validation & parameter binding!
	// 1. Multi-bucket snapshotLocked run sorting across tenants & assets + reload validation failures!
	slashRec2 := slashRec.Clone()
	slashRec2.AssetID = "sqa-slash-2"
	slashRec2.QueryRef = "qry-slash-2"
	_ = slashStore.Create(ctx, slashRec2)
	_ = slashStore.AppendExecutionLink(ctx, "org/tenant-a", "sqa-slash-2", ExecutionRunLink{JobID: "j2", RunID: "r2", EnvironmentRef: "env-prod", QueryVersion: "v1", ActorRef: "u1"})
	slashRecB := slashRec.Clone()
	slashRecB.TenantRef = "org/tenant-b"
	slashRecB.AssetID = "sqa-slash-b"
	slashRecB.QueryRef = "qry-slash-b"
	_ = slashStore.Create(ctx, slashRecB)
	_ = slashStore.AppendExecutionLink(ctx, "org/tenant-b", "sqa-slash-b", ExecutionRunLink{JobID: "jb", RunID: "rb", EnvironmentRef: "env-prod", QueryVersion: "v1", ActorRef: "u1"})

	for name, body := range map[string]string{
		"dup-qref.json":      `{"schema_version":1,"assets":[{"asset_id":"a1","tenant_ref":"t","asset_kind":"saved-search","query_ref":"same-q","query_version":"v1","query_text":"h=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"},{"asset_id":"a2","tenant_ref":"t","asset_kind":"saved-search","query_ref":"same-q","query_version":"v1","query_text":"h=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}],"versions":[]}`,
		"bad-run-scope.json": `{"schema_version":1,"assets":[],"versions":[],"runs":[{"tenant_ref":"*","asset_id":"a1","links":[]}]}`,
		"orphan-run.json":    `{"schema_version":1,"assets":[],"versions":[],"runs":[{"tenant_ref":"t","asset_id":"missing","links":[]}]}`,
		"dup-run.json":       `{"schema_version":1,"assets":[{"asset_id":"a1","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q1","query_version":"v1","query_text":"h=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}],"versions":[],"runs":[{"tenant_ref":"t","asset_id":"a1","links":[]},{"tenant_ref":"t","asset_id":"a1","links":[]}]}`,
		"bad-run-link.json":  `{"schema_version":1,"assets":[{"asset_id":"a1","tenant_ref":"t","asset_kind":"saved-search","query_ref":"q1","query_version":"v1","query_text":"h=1","author_ref":"u","lifecycle_state":"draft","sharing_scope":"personal","required_source_ids":["s1"],"revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}],"versions":[],"runs":[{"tenant_ref":"t","asset_id":"a1","links":[{"job_id":"*"}]}]}`,
	} {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := NewFileSavedQueryAssetStore(p); err == nil {
			t.Fatalf("corrupt persisted snapshot %s must fail", name)
		}
	}
	// 2. Store-level CAS, RegisterNewVersion & RecordSupersessionAtomic archived/immutability guards!
	archCopy := aArch.Clone()
	archCopy.Revision++
	if err := fs.CompareAndSwap(ctx, aArch.Revision, archCopy); !errors.Is(err, errAssetArchived) {
		t.Fatalf("CAS archived asset must fail errAssetArchived, got %v", err)
	}
	archNewVer := aArch.Clone()
	archNewVer.Revision++
	archNewVer.QueryVersion = "v99"
	if err := fs.RegisterNewVersion(ctx, aArch.Revision, archNewVer); !errors.Is(err, errAssetArchived) {
		t.Fatalf("RegisterNewVersion archived asset must fail errAssetArchived, got %v", err)
	}
	tamperV := aSup3.Clone()
	tamperV.Revision++
	tamperV.QueryVersion = "v2"
	tamperV.AuthorRef = "attacker"
	if err := fs.RegisterNewVersion(ctx, aSup3.Revision, tamperV); !errors.Is(err, ErrAssetStoreVersion) {
		t.Fatalf("RegisterNewVersion changing AuthorRef must fail ErrAssetStoreVersion, got %v", err)
	}
	aSup4, _ := execSvc.CreateDraft(ctx, caller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "a-sup-4", AssetKind: AssetSavedSearch, QueryText: "f1=4", RequiredSourceIDs: []string{"s1"}})
	if _, _, err := fs.RecordSupersessionAtomic(ctx, "tenant-a", aSup3.AssetID, aSup4.AssetID, func(o, n *SavedQueryAssetRecord) error {
		o.QueryText = "tampered=1"
		return nil
	}); !errors.Is(err, ErrAssetStoreVersion) {
		t.Fatalf("RecordSupersessionAtomic tampering QueryText must fail ErrAssetStoreVersion, got %v", err)
	}
	// 3. ValidateCompatibility unknown source & field states fail closed; Supersede rejects non-author newer; bindQueryParameters bad default & optional empty!
	unkStateSvc := NewSavedQueryAssetService(fs, stubSchemaCatalog{sources: map[string]ResolvedSource{
		"tenant-a/s1": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: SourceState("bogus-state"), Fields: []ResolvedField{{Name: "f1", Allowed: true, State: FieldState("bogus-field")}}},
	}}, stubSQAPolicy{allow: true}, nil).WithClock(func() time.Time { return now })
	aUnk, _ := unkStateSvc.CreateDraft(ctx, caller, CreateAssetRequest{
		TenantRef: "tenant-a", AssetID: "a-unk-state", AssetKind: AssetSavedSearch, QueryText: "f1=1",
		RequiredSourceIDs: []string{"s1"}, RequiredFieldsBySource: map[string][]string{"s1": {"f1"}},
	})
	if vUnk, c := unkStateSvc.ValidateCompatibility(ctx, caller, "tenant-a", aUnk.AssetID, ""); c != ErrorNone || vUnk.ValidationState != ValidationIncompatible {
		t.Fatalf("unknown source/field states must mark ValidationIncompatible: %#v code=%s", vUnk, c)
	}
	aOther, _ := execSvc.CreateDraft(ctx, otherCaller, CreateAssetRequest{TenantRef: "tenant-a", AssetID: "a-other-owned", AssetKind: AssetSavedSearch, QueryText: "f1=1", RequiredSourceIDs: []string{"s1"}})
	if _, _, c := execSvc.Supersede(ctx, caller, "tenant-a", aSup3.AssetID, aOther.AssetID, "cross-author supersede", ""); c != ErrorReplacementAccessDenied {
		t.Fatalf("Supersede into another author's asset must fail ErrorReplacementAccessDenied, got %s", c)
	}
	if _, c := bindQueryParameters("host={{h}}", []ParameterSpec{{Name: "h", DefaultValue: "a OR b"}}, nil); c != ErrorInvalidParameter {
		t.Fatalf("unsafe DefaultValue in bindQueryParameters must fail, got %s", c)
	}
	if qOpt, c := bindQueryParameters("host=wkst-1 {{opt}}", []ParameterSpec{{Name: "opt", Required: false}}, nil); c != ErrorNone || qOpt != "host=wkst-1 " {
		t.Fatalf("optional empty parameter binding failed: %q code=%s", qOpt, c)
	}
	if validParameterLiteral("") || validParameterLiteral("password="+"syntheticPass123") {
		t.Fatal("validParameterLiteral must reject empty and secrets")
	}
}
