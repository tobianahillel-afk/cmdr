package huntmanagement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	savedqueryassets "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

type stubHuntPolicy struct {
	allow bool
	err   error
}

func (p stubHuntPolicy) CheckClass2Authority(_ context.Context, _ eventsearch.Class2PolicyRequest) (bool, string, error) {
	return p.allow, "", p.err
}

type stubHuntRefResolver struct {
	refs map[string]ResolvedReference
	err  error
}

func (r stubHuntRefResolver) ResolveReference(_ context.Context, req ReferenceResolutionRequest) (ResolvedReference, error) {
	if r.err != nil {
		return ResolvedReference{}, r.err
	}
	res, ok := r.refs[string(req.Kind)+":"+req.ID]
	if !ok {
		return ResolvedReference{Exists: false}, nil
	}
	return res, nil
}

type stubSchemaCatalog struct{}

func (stubSchemaCatalog) ResolveSourceSchema(_ context.Context, tenantRef, sourceID string, fieldNames []string) (savedqueryassets.ResolvedSource, error) {
	fields := make([]savedqueryassets.ResolvedField, 0, len(fieldNames))
	for _, fn := range fieldNames {
		fields = append(fields, savedqueryassets.ResolvedField{Name: fn, Allowed: true, State: savedqueryassets.FieldAvailable})
	}
	return savedqueryassets.ResolvedSource{
		Exists: true, Allowed: true, TenantRef: tenantRef, State: savedqueryassets.SourceAvailable, Fields: fields,
	}, nil
}

type stubHuntOpAuth struct{}

func (stubHuntOpAuth) AuthorizeOperation(_ context.Context, _ eventsearch.OperationAuthRequest) error {
	return nil
}

// TestPhase3HuntLifecycleSearchInconclusiveAndSelectivePromotion certifies CAP-INV-005 full
// 7-state Hunt lifecycle (draft, active, paused, blocked, completed, inconclusive, archived),
// real Event Search + Saved Query Asset execution, mandatory inconclusive closure on partial
// sources (never auto-confirming Findings), selective Case promotion package with return context,
// archive immutability + ReuseFromArchive, durable FileHuntStore restart, and security negatives.
func TestPhase3HuntLifecycleSearchInconclusiveAndSelectivePromotion(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	// Real Event Search + Saved Query Assets stack wired into HuntService!
	telStore := eventsearch.NewInMemoryTelemetryEventStore()
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-hunt-1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now.Add(-9 * time.Minute),
		SourceFields: map[string]string{"host": "wkst-01", "action": "lateral"},
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, Status: eventsearch.FreshnessFresh, CheckedAt: now,
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		Available: false, CheckedAt: now, FailureCode: "source-offline",
	})
	backend, _ := eventsearch.NewDeterministicQueryBackend(telStore, nil)
	backend.WithClock(func() time.Time { return now })
	orch, _ := eventsearch.NewAuthorizedOrchestrator(backend, stubHuntOpAuth{})
	jobStore := eventsearch.NewInMemorySearchJobStore()
	coord, _ := eventsearch.NewSearchJobCoordinator(orch, jobStore)

	sqaSvc := savedqueryassets.NewSavedQueryAssetService(
		savedqueryassets.NewInMemorySavedQueryAssetStore(),
		stubSchemaCatalog{},
		stubHuntPolicy{allow: true},
		coord,
	).WithClock(func() time.Time { return now })

	allPerms := []string{
		PermissionQueryRead, PermissionSearchJobRead, PermissionHypothesisRead, PermissionHypothesisManage,
		PermissionCaseCreate, PermissionCaseRead,
		savedqueryassets.PermissionQueryManage,
		eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchManage, eventsearch.PermissionTelemetryRead,
	}
	hunter := CallerContext{
		PrincipalID: "hunter-1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: allPerms,
	}
	devHunter := CallerContext{
		PrincipalID: "hunter-dev", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-dev", AuthorizedEnvironments: []string{"env-dev"},
		Permissions: allPerms,
	}
	noPerm := CallerContext{
		PrincipalID: "viewer-0", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
	}

	// Prepare a validated Saved Query Asset to execute directly from the Hunt!
	sqaCaller := savedqueryassets.CallerContext{
		PrincipalID: hunter.PrincipalID, ActiveTenantRef: hunter.ActiveTenantRef, AuthorizedTenants: hunter.AuthorizedTenants,
		ActiveEnvironmentRef: hunter.ActiveEnvironmentRef, AuthorizedEnvironments: hunter.AuthorizedEnvironments,
		Permissions: allPerms,
	}
	sqaDraft, _ := sqaSvc.CreateDraft(ctx, sqaCaller, savedqueryassets.CreateAssetRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", AssetID: "sqa-lateral", AssetKind: savedqueryassets.AssetQueryAsset,
		QueryText: "action=lateral", RequiredSourceIDs: []string{"src-edr"},
		RequiredFieldsBySource: map[string][]string{"src-edr": {"action"}},
	})
	_, _ = sqaSvc.ValidateCompatibility(ctx, sqaCaller, "tenant-a", sqaDraft.AssetID, "")

	huntPath := filepath.Join(tmp, "hunts.json")
	huntStore, err := NewFileHuntStore(huntPath)
	if err != nil {
		t.Fatal(err)
	}
	resolver := stubHuntRefResolver{
		refs: map[string]ResolvedReference{
			"hypothesis:hyp-1":      {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1", ProvenanceRef: "prov-h1"},
			"query:qry-1":           {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1", ProvenanceRef: "prov-q1"},
			"query:qry-partial":     {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1"},
			"query:qry-sqa-lateral": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1"},
			"case:case-99":          {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1"},
			"hypothesis:hyp-b":      {Exists: true, Allowed: true, TenantRef: "tenant-b", State: ReferenceAvailable},
		},
	}
	svc := NewHuntService(huntStore, stubHuntPolicy{allow: true}, resolver, coord, jobStore, sqaSvc).WithClock(func() time.Time { return now }).WithExecutionStore(backend.ExecutionStore())
	unwiredSvc := NewHuntService(huntStore, nil, resolver, coord, jobStore, sqaSvc)

	tStart := now.Add(-1 * time.Hour).Format(time.RFC3339)
	tEnd := now.Format(time.RFC3339)

	// 1. OPEN-013 fail-closed check & permission/scope checks!
	if _, code := unwiredSvc.CreateDraft(ctx, hunter, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Lateral movement?", Scope: "corp-edr", TimeStart: tStart, TimeEnd: tEnd,
	}); code != ErrorMutationOpenDecision {
		t.Fatalf("nil OPEN-013 policy must fail closed, got %s", code)
	}
	if _, code := svc.CreateDraft(ctx, noPerm, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd,
	}); code != ErrorHuntPermissionDenied {
		t.Fatalf("missing permission must fail: %s", code)
	}
	if !HuntStateInconclusive.IsValid() || HuntState("bogus").IsValid() {
		t.Fatal("HuntState IsValid check failed")
	}

	// 2. Create draft -> manage contributors -> active -> paused -> blocked -> active!
	h1, code := svc.CreateDraft(ctx, hunter, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "hunt-lateral-01",
		Question: "Did compromised host pivot laterally?", Scope: "prod-workstations",
		Objectives: []string{"Inspect lateral logon chains"}, TimeStart: tStart, TimeEnd: tEnd,
		ContributorRefs: []string{"analyst-2"},
	})
	if code != ErrorNone || h1.State != HuntStateDraft || h1.IsCase || h1.IsWorkQueue || h1.IsDetectionRule || h1.AutoConfirmedFinding {
		t.Fatalf("CreateDraft failed: %#v code=%s", h1, code)
	}
	h1, code = svc.ManageContributors(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, h1.Revision, []string{"analyst-3"}, []string{"analyst-2"}, "corr-c")
	if code != ErrorNone || len(h1.ContributorRefs) != 1 || h1.ContributorRefs[0] != "analyst-3" {
		t.Fatalf("ManageContributors failed: %#v code=%s", h1, code)
	}
	for _, st := range []HuntState{HuntStateActive, HuntStatePaused, HuntStateBlocked, HuntStateActive} {
		h1, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
			TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID,
			ExpectedRevision: h1.Revision, TargetState: st, Reason: "transition to " + string(st),
		})
		if code != ErrorNone || h1.State != st {
			t.Fatalf("transition to %s failed: %s", st, code)
		}
	}

	// 3. Link Hypothesis (AUDIT-J owner verified; cross-tenant rejected!)
	h1, code = svc.LinkReference(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, h1.Revision, Reference{Kind: ReferenceHypothesis, ID: "hyp-1"}, "corr-lh")
	if code != ErrorNone {
		t.Fatalf("LinkReference hypothesis failed: %s", code)
	}
	if _, xCode := svc.LinkReference(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, h1.Revision, Reference{Kind: ReferenceHypothesis, ID: "hyp-b"}, "corr-x"); xCode != ErrorCrossTenantReference {
		t.Fatalf("cross-tenant reference link must fail, got %s", xCode)
	}

	// 4. LaunchSearch via partial sources (src-edr OK, src-cloud offline) -> attaches JobPartial!
	h1, partJob, code := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID, ExpectedRevision: h1.Revision,
		QueryRef: "qry-partial", QueryVersion: "v1", QueryText: "action=lateral",
		Sources: []string{"src-edr", "src-cloud"}, AuthorizedSources: []string{"src-edr", "src-cloud"},
		Rationale: "Initial partial hunt sweep",
	})
	if code != ErrorNone || partJob.State != eventsearch.JobPartial {
		t.Fatalf("LaunchSearch partial failed: job=%#v code=%s", partJob, code)
	}
	resolver.refs["search-job:"+partJob.ID] = ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryRef: "qry-partial", State: ReferencePartial}

	// 5. CAP-INV-005 §32 CRITICAL RULE: attempting HuntStateCompleted when partial/degraded sources exist MUST FAIL with ErrorInconclusiveRequired!
	if _, cCode := svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID, ExpectedRevision: h1.Revision,
		TargetState: HuntStateCompleted, Conclusion: "Claiming complete despite missing cloud telemetry",
	}); cCode != ErrorInconclusiveRequired {
		t.Fatalf("completed closure with partial sources MUST fail ErrorInconclusiveRequired, got %s", cCode)
	}
	// Closing as HuntStateInconclusive succeeds explicitly, preserving BOTH system & analyst Limitations (P1-8)!
	h1, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID, ExpectedRevision: h1.Revision,
		TargetState: HuntStateInconclusive, Conclusion: "EDR hit observed but cloud telemetry unavailable",
		Limitations: []string{"src-cloud offline during hunt window"},
	})
	if code != ErrorNone || h1.State != HuntStateInconclusive || h1.AutoConfirmedFinding || h1.ClosedAt.IsZero() || len(h1.Limitations) != 2 {
		t.Fatalf("inconclusive closure must preserve system + analyst limitations: %#v code=%s", h1, code)
	}

	// 6. Selective Case Promotion Package (live owner re-auth + AuthorizedSources check, P1-7; never mutates Hunt into Case)!
	promo, code := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID,
		SelectedRefIDs:    []string{partJob.ID, "hyp-1"},
		SelectedEventRefs: []string{"ev-hunt-1"},
		AuthorizedSources: []string{"src-edr"},
		Summary:           "Promote confirmed lateral EDR hit and hypothesis for Case triage",
	})
	if code != ErrorNone || promo.SourceHuntID != h1.HuntID || promo.ReturnContext != "/investigate/hunts/"+h1.HuntID ||
		promo.HuntMutatedIntoCase || promo.AutoConfirmedFinding || len(promo.SelectedEventRefs) != 1 ||
		len(promo.SelectedEvents) != 1 || promo.SelectedEvents[0].EventRef != "ev-hunt-1" ||
		promo.SelectedEvents[0].SourceRef != "src-edr" || promo.SelectedEvents[0].JobID != partJob.ID {
		t.Fatalf("PrepareCasePromotion failed: %#v code=%s", promo, code)
	}
	// Unlinked event promotion & unauthorized source promotion rejected (P1-7)!
	if _, badCode := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID,
		SelectedRefIDs: []string{partJob.ID}, SelectedEventRefs: []string{"ev-forged-999"}, AuthorizedSources: []string{"src-edr"}, Summary: "bad",
	}); badCode != ErrorInvalidPromotionSelect {
		t.Fatalf("forged event promotion must fail ErrorInvalidPromotionSelect, got %s", badCode)
	}
	if _, unauthSrcCode := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID,
		SelectedRefIDs: []string{partJob.ID}, SelectedEventRefs: []string{"ev-hunt-1"}, AuthorizedSources: []string{"src-other"}, Summary: "bad",
	}); unauthSrcCode != ErrorInvalidPromotionSelect {
		t.Fatalf("P1-7 unauthorized source event promotion must fail, got %s", unauthSrcCode)
	}
	// Caller with only CaseCreate (no SearchJobRead/TelemetryRead) cannot promote SearchJob/events (P1-7)!
	caseOnlyCaller := hunter
	caseOnlyCaller.Permissions = []string{PermissionCaseCreate}
	if _, permCode := svc.PrepareCasePromotion(ctx, caseOnlyCaller, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID,
		SelectedRefIDs: []string{partJob.ID}, SelectedEventRefs: []string{"ev-hunt-1"}, AuthorizedSources: []string{"src-edr"}, Summary: "no-read",
	}); permCode != ErrorHuntPermissionDenied {
		t.Fatalf("P1-7 promoting SearchJob without read perms must fail ErrorHuntPermissionDenied, got %s", permCode)
	}

	// 7. Archive -> strictly read-only -> ReuseFromArchive creates new draft with DerivedFromHuntID while archive stays immutable!
	h1, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h1.HuntID, ExpectedRevision: h1.Revision,
		TargetState: HuntStateArchived, Reason: "Archive inconclusive hunt",
	})
	if code != ErrorNone || h1.State != HuntStateArchived || h1.ArchivedAt.IsZero() {
		t.Fatalf("Archive failed: %#v code=%s", h1, code)
	}
	if _, roCode := svc.ManageContributors(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, h1.Revision, []string{"x"}, nil, ""); roCode != ErrorHuntArchivedReadOnly {
		t.Fatalf("archived hunt mutation must fail read-only, got %s", roCode)
	}
	reused, code := svc.ReuseFromArchive(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, "hunt-lateral-02", "", "", "corr-reuse")
	if code != ErrorNone || reused.State != HuntStateDraft || reused.DerivedFromHuntID != h1.HuntID {
		t.Fatalf("ReuseFromArchive failed: %#v code=%s", reused, code)
	}

	// 8. Activate reused Hunt -> LaunchSearch via Saved Query Asset (healthy src-edr only) -> close cleanly as HuntStateCompleted!
	reused, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: reused.HuntID, ExpectedRevision: reused.Revision,
		TargetState: HuntStateActive,
	})
	if code != ErrorNone {
		t.Fatalf("activate reused hunt failed: %s", code)
	}
	reused, fullJob, code := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: reused.HuntID, ExpectedRevision: reused.Revision,
		SavedAssetID: "sqa-lateral", AuthorizedSources: []string{"src-edr"}, Rationale: "Run validated saved query asset",
	})
	if code != ErrorNone || fullJob.State != eventsearch.JobCompleted {
		t.Fatalf("LaunchSearch via SavedQueryAsset failed: job=%#v code=%s", fullJob, code)
	}
	resolver.refs["search-job:"+fullJob.ID] = ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryRef: "qry-sqa-lateral", State: ReferenceAvailable}
	reused, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: reused.HuntID, ExpectedRevision: reused.Revision,
		TargetState: HuntStateCompleted, Conclusion: "All scoped EDR sources verified cleanly",
	})
	if code != ErrorNone || reused.State != HuntStateCompleted {
		t.Fatalf("completed closure with clean run failed: %#v code=%s", reused, code)
	}

	// 9. Cross-env isolation, ProjectAuthoritative, durable reopen, corrupt snapshots, and -race concurrency!
	if _, code := svc.Get(ctx, devHunter, "tenant-a", "env-prod", h1.HuntID); code != ErrorUnauthorizedEnvironment {
		t.Fatalf("env-dev caller must not access env-prod hunt: %s", code)
	}
	delete(resolver.refs, "search-job:"+partJob.ID)
	proj := svc.ProjectAuthoritative(ctx, hunter, "tenant-a", "env-prod", h1.HuntID, "corr-proj")
	if proj.Allowed {
		// Expected fail-closed once partJob is unregistered in stubRefResolver (proving live owner check runs!).
		t.Fatalf("expected live owner check to fail for unregistered ref: %#v", proj)
	}
	reopened, err := NewFileHuntStore(huntPath)
	if err != nil {
		t.Fatalf("reopen FileHuntStore failed: %v", err)
	}
	if list, err := reopened.List(ctx, "tenant-a"); err != nil || len(list) != 2 {
		t.Fatalf("reopened hunt store mismatch: len=%d err=%v", len(list), err)
	}
	for _, tc := range []struct{ name, body string }{
		{"empty.json", ""},
		{"bad.json", "{bad"},
		{"ver.json", `{"schema_version":99}`},
		{"trail.json", `{"schema_version":1,"hunts":[]}{}`},
		{"equiv.json", `{"schema_version":1,"hunts":[{"hunt_id":"h","tenant_ref":"t","environment_ref":"e","question":"q","scope":"s","time_start":"2026-12-17T10:00:00Z","time_end":"2026-12-17T11:00:00Z","owner_ref":"o","state":"draft","revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z","is_case":true}]}`},
	} {
		p := filepath.Join(tmp, "bad-"+tc.name)
		_ = os.WriteFile(p, []byte(tc.body), 0o600)
		if _, err := NewFileHuntStore(p); err == nil {
			t.Fatalf("corrupt hunt snapshot %s must fail closed", tc.name)
		}
	}
	if _, err := huntStore.Get(canceledCtx, "tenant-a", h1.HuntID); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled Get")
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Get(ctx, hunter, "tenant-a", "env-prod", h1.HuntID)
		}()
	}
	wg.Wait()
}

func TestPhase3HuntManagementNegativeAndStoreCoverage(t *testing.T) {
	ctx := context.Background()
	var nilCtx context.Context
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	tStart := now.Add(-1 * time.Hour).Format(time.RFC3339)
	tEnd := now.Format(time.RFC3339)
	tmp := t.TempDir()

	if (*HuntRecord)(nil).Clone() != nil {
		t.Fatal("nil HuntRecord clone")
	}
	var nilStore *InMemoryHuntStore
	if err := nilStore.Create(ctx, nil); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("nil store Create")
	}
	if _, err := nilStore.Get(ctx, "t", "h"); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("nil store Get")
	}
	if _, err := nilStore.List(ctx, "t"); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("nil store List")
	}
	if err := nilStore.CompareAndSwap(ctx, 1, nil); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("nil store CAS")
	}

	if _, err := NewFileHuntStore("rel.json"); err == nil {
		t.Fatal("relative hunt path")
	}
	dirPath := filepath.Join(tmp, "dir-hunt")
	_ = os.MkdirAll(dirPath, 0o700)
	if _, err := NewFileHuntStore(dirPath); err == nil {
		t.Fatal("dir hunt snapshot")
	}
	fs, err := NewFileHuntStore(filepath.Join(tmp, "fh.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Create(nilCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Create")
	}
	if _, err := fs.Get(nilCtx, "t", "h"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Get")
	}
	if _, err := fs.List(nilCtx, "t"); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx List")
	}
	if err := fs.CompareAndSwap(nilCtx, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx CAS")
	}

	validH := &HuntRecord{
		HuntID: "h1", TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		Question: "q", Scope: "s", TimeStart: tStart, TimeEnd: tEnd, OwnerRef: "u1",
		State: HuntStateDraft, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := fs.Create(ctx, validH); err != nil {
		t.Fatal(err)
	}
	if err := fs.Create(ctx, validH); !errors.Is(err, ErrHuntStoreExists) {
		t.Fatal("dup Create")
	}
	if err := fs.CompareAndSwap(ctx, 99, validH); !errors.Is(err, ErrHuntStoreConflict) {
		t.Fatal("stale CAS")
	}
	fs.maxBytes = 16
	hOver := validH.Clone()
	hOver.HuntID = "h-over"
	if err := fs.Create(ctx, hOver); err == nil {
		t.Fatal("oversized Create rollback")
	}
	hCas := validH.Clone()
	hCas.Revision = 2
	if err := fs.CompareAndSwap(ctx, 1, hCas); err == nil {
		t.Fatal("oversized CAS rollback")
	}
	fs.maxBytes = maxHuntSnapshotBytes

	// Service negative matrix across CreateDraft, TransitionState, ManageContributors, LinkReference, LaunchSearch, PrepareCasePromotion, ReuseFromArchive!
	allPerms := []string{PermissionQueryRead, PermissionHypothesisManage, PermissionCaseCreate}
	caller := CallerContext{
		PrincipalID: "h1-owner", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: allPerms,
	}
	badResolver := stubHuntRefResolver{
		refs: map[string]ResolvedReference{
			"search-job:sj-noenv":  {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, QueryRef: "q1"},
			"search-job:sj-badenv": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-dev", State: ReferenceAvailable, QueryRef: "q1"},
			"search-job:sj-noq":    {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: ReferenceAvailable, QueryRef: "missing-q"},
			"query:q1":             {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable},
			"query:q-badstate":     {Exists: true, Allowed: true, TenantRef: "tenant-a", State: "bogus"},
			"query:q-denied":       {Exists: true, Allowed: false, TenantRef: "tenant-a", State: ReferenceAvailable},
			"search-job:sj-ok":     {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", State: ReferenceAvailable, QueryRef: "q1"},
		},
	}
	svc := NewHuntService(nil, stubHuntPolicy{allow: true}, badResolver, nil, nil, nil).WithClock(func() time.Time { return now })
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "*", EnvironmentRef: "env-prod"}); c != ErrorWildcardTenant {
		t.Fatal("wildcard tenant")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "*"}); c != ErrorWildcardEnvironment {
		t.Fatal("wildcard env")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "*"}); c != ErrorInvalidReference {
		t.Fatal("wildcard hunt id")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: ""}); c != ErrorMissingQuestion {
		t.Fatal("empty question")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: ""}); c != ErrorMissingScope {
		t.Fatal("empty scope")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tEnd, TimeEnd: tStart}); c != ErrorInvalidTimeRange {
		t.Fatal("bad time range")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd, OwnerRef: "*"}); c != ErrorMissingOwner {
		t.Fatal("bad owner")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd, Objectives: []string{"password=" + "syntheticPass123"}}); c != ErrorSecretMaterialForbidden {
		t.Fatal("secret in objective")
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd, ContributorRefs: []string{"*"}}); c != ErrorInvalidContributor {
		t.Fatal("bad contributor")
	}

	h, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd})
	if c != ErrorNone {
		t.Fatalf("create h-neg failed: %s", c)
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: 1, TargetState: "bogus"}); c != ErrorIllegalHuntTransition {
		t.Fatal("bogus target state")
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: 1, TargetState: HuntStateCompleted}); c != ErrorIllegalHuntTransition {
		t.Fatal("draft -> completed illegal")
	}
	// LinkReference error branches: no env on SearchJob, bad env, missing query, invalid state, denied, then attach q1 -> sj-ok + update!
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 1, Reference{Kind: ReferenceSearchJob, ID: "sj-noenv"}, ""); c != ErrorMissingReferenceEnvironment {
		t.Fatalf("expected missing ref env, got %s", c)
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 1, Reference{Kind: ReferenceSearchJob, ID: "sj-badenv"}, ""); c != ErrorCrossEnvironmentReference {
		t.Fatalf("expected cross env ref, got %s", c)
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 1, Reference{Kind: ReferenceSearchJob, ID: "sj-noq"}, ""); c != ErrorSearchJobQueryNotVisible {
		t.Fatalf("expected query not visible, got %s", c)
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 1, Reference{Kind: ReferenceQuery, ID: "q-badstate"}, ""); c != ErrorInvalidReferenceState {
		t.Fatalf("expected invalid ref state, got %s", c)
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 1, Reference{Kind: ReferenceQuery, ID: "q-denied"}, ""); c != ErrorReferenceAccessDenied {
		t.Fatalf("expected ref denied, got %s", c)
	}
	h, c = svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, Reference{Kind: ReferenceQuery, ID: "q1"}, "")
	if c != ErrorNone {
		t.Fatalf("attach q1 failed: %s", c)
	}
	h, c = svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, Reference{Kind: ReferenceSearchJob, ID: "sj-ok"}, "")
	if c != ErrorNone {
		t.Fatalf("attach sj-ok failed: %s", c)
	}
	// Replacing existing reference ID updates in place cleanly!
	h, c = svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, Reference{Kind: ReferenceSearchJob, ID: "sj-ok"}, "")
	if c != ErrorNone {
		t.Fatalf("replace sj-ok failed: %s", c)
	}
	// LaunchSearch on draft hunt fails illegal transition; on active without coordinator fails owner resolver required!
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision}); c != ErrorIllegalHuntTransition {
		t.Fatalf("launch on draft must fail illegal transition, got %s", c)
	}
	h, _ = svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateActive})
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: 999}); c != ErrorHuntConcurrencyConflict {
		t.Fatalf("stale rev LaunchSearch must fail conflict, got %s", c)
	}
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, SavedAssetID: "sqa-1"}); c != ErrorOwnerResolverRequired {
		t.Fatalf("nil queryAssets LaunchSearch must fail resolver required, got %s", c)
	}
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, QueryRef: "q1", QueryVersion: "v1", QueryText: "a=1"}); c != ErrorOwnerResolverRequired {
		t.Fatalf("nil coordinator LaunchSearch must fail resolver required, got %s", c)
	}
	// Inconclusive without limitations & missing conclusion rejected!
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateInconclusive, Conclusion: ""}); c != ErrorMissingConclusion {
		t.Fatalf("empty conclusion must fail: %s", c)
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateInconclusive, Conclusion: "partial"}); c != ErrorMissingLimitations {
		t.Fatalf("inconclusive without limitations must fail: %s", c)
	}
	// ReuseFromArchive on non-archived hunt fails illegal transition!
	if _, c := svc.ReuseFromArchive(ctx, caller, "tenant-a", "env-prod", "h-neg", "h-new", "", "", ""); c != ErrorIllegalHuntTransition {
		t.Fatalf("reuse non-archived must fail: %s", c)
	}
	if validSafeText("ctrl\x00bad") {
		t.Fatal("control rune text must fail")
	}

	// Additional negative coverage for TransitionState, ManageContributors, LinkReference, PrepareCasePromotion, ReuseFromArchive, Get, ProjectAuthoritative!
	if _, c := svc.Get(ctx, caller, "tenant-b", "env-prod", "h-neg"); c != ErrorCrossTenant {
		t.Fatal("cross-tenant Get")
	}
	noReadCaller := CallerContext{PrincipalID: "nr", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"}, ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"}}
	if _, c := svc.Get(ctx, noReadCaller, "tenant-a", "env-prod", "h-neg"); c != ErrorHuntPermissionDenied {
		t.Fatal("no-perm Get")
	}
	if _, c := svc.Get(ctx, caller, "tenant-a", "env-prod", "missing"); c != ErrorHuntNotFound {
		t.Fatal("missing Get")
	}
	if p := svc.ProjectAuthoritative(ctx, noReadCaller, "tenant-a", "env-prod", "h-neg", ""); p.Allowed || p.ErrorCode != ErrorHuntPermissionDenied {
		t.Fatal("no-perm ProjectAuthoritative")
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "missing", ExpectedRevision: 1, TargetState: HuntStateActive}); c != ErrorHuntNotFound {
		t.Fatal("missing TransitionState")
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStatePaused, Reason: "token=" + "syntheticTok123456"}); c != ErrorSecretMaterialForbidden {
		t.Fatal("secret reason TransitionState")
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: 999, TargetState: HuntStatePaused}); c != ErrorHuntConcurrencyConflict {
		t.Fatal("stale rev TransitionState")
	}
	if _, c := svc.ManageContributors(ctx, caller, "tenant-a", "env-prod", "missing", 1, nil, nil, ""); c != ErrorHuntNotFound {
		t.Fatal("missing ManageContributors")
	}
	if _, c := svc.ManageContributors(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, []string{"*"}, nil, ""); c != ErrorInvalidContributor {
		t.Fatal("bad add ManageContributors")
	}
	if _, c := svc.ManageContributors(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, nil, []string{"*"}, ""); c != ErrorInvalidContributor {
		t.Fatal("bad remove ManageContributors")
	}
	if _, c := svc.ManageContributors(ctx, caller, "tenant-a", "env-prod", "h-neg", 999, []string{"c2"}, nil, ""); c != ErrorHuntConcurrencyConflict {
		t.Fatal("stale rev ManageContributors")
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "missing", 1, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorHuntNotFound {
		t.Fatal("missing LinkReference")
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, Reference{Kind: "bogus", ID: "x"}, ""); c != ErrorInvalidReference {
		t.Fatal("bad kind LinkReference")
	}
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", 999, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorHuntConcurrencyConflict {
		t.Fatal("stale rev LinkReference")
	}
	if _, c := svc.PrepareCasePromotion(ctx, caller, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "missing", SelectedRefIDs: []string{"q1"}, Summary: "s"}); c != ErrorHuntNotFound {
		t.Fatal("missing PrepareCasePromotion")
	}
	if _, c := svc.PrepareCasePromotion(ctx, caller, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", SelectedRefIDs: nil, Summary: "s"}); c != ErrorInvalidPromotionSelect {
		t.Fatal("empty selection PrepareCasePromotion")
	}
	if _, c := svc.PrepareCasePromotion(ctx, caller, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", SelectedRefIDs: []string{"unknown-ref"}, Summary: "s"}); c != ErrorInvalidPromotionSelect {
		t.Fatal("unattached ref PrepareCasePromotion")
	}
	// Archive h-neg then test ReuseFromArchive bad time range & bad newHuntID!
	h, _ = svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateCompleted, Conclusion: "done"})
	h, _ = svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateArchived})
	if _, c := svc.ReuseFromArchive(ctx, caller, "tenant-a", "env-prod", "missing", "h2", "", "", ""); c != ErrorHuntNotFound {
		t.Fatal("missing ReuseFromArchive")
	}
	if _, c := svc.ReuseFromArchive(ctx, caller, "tenant-a", "env-prod", "h-neg", "h2", tEnd, tStart, ""); c != ErrorInvalidTimeRange {
		t.Fatal("bad time ReuseFromArchive")
	}
	if _, c := svc.ReuseFromArchive(ctx, caller, "tenant-a", "env-prod", "h-neg", "*", "", "", ""); c != ErrorInvalidReference {
		t.Fatal("bad new ID ReuseFromArchive")
	}
	if _, c := svc.ReuseFromArchive(ctx, caller, "tenant-a", "env-prod", "h-neg", "h-neg", "", "", ""); c != ErrorHuntAlreadyExists {
		t.Fatal("dup new ID ReuseFromArchive")
	}
	// Archived hunt LaunchSearch & LinkReference fail read-only!
	if _, c := svc.LinkReference(ctx, caller, "tenant-a", "env-prod", "h-neg", h.Revision, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorHuntArchivedReadOnly {
		t.Fatal("archived LinkReference")
	}
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision}); c != ErrorHuntArchivedReadOnly {
		t.Fatal("archived LaunchSearch")
	}
	// Erroring resolver & nil resolver checks!
	errResSvc := NewHuntService(nil, stubHuntPolicy{allow: true}, stubHuntRefResolver{err: errors.New("boom")}, nil, nil, nil)
	hErr, _ := errResSvc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-err", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd})
	if _, c := errResSvc.LinkReference(ctx, caller, "tenant-a", "env-prod", hErr.HuntID, hErr.Revision, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorOwnerResolutionFailed {
		t.Fatal("errored resolver LinkReference")
	}
	nilResSvc := NewHuntService(nil, stubHuntPolicy{allow: true}, nil, nil, nil, nil)
	if _, c := nilResSvc.LinkReference(ctx, caller, "tenant-a", "env-prod", "x", 1, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorOwnerResolverRequired {
		t.Fatal("nil resolver LinkReference")
	}
	// Multi-tenant FileHuntStore sorting, validHuntTransition archived->false, validateHuntRecord bad time, ProjectAuthoritative success, PrepareCasePromotion illegal state!
	hB := validH.Clone()
	hB.TenantRef = "tenant-b"
	hB.HuntID = "hb-1"
	_ = fs.Create(ctx, hB)
	if validHuntTransition(HuntStateArchived, HuntStateActive) {
		t.Fatal("archived cannot transition")
	}
	badTimeH := validH.Clone()
	badTimeH.TimeStart = tEnd
	badTimeH.TimeEnd = tStart
	if err := validateHuntRecord(badTimeH); err == nil {
		t.Fatal("inverted time range must fail validateHuntRecord")
	}
	if _, c := svc.PrepareCasePromotion(ctx, caller, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", SelectedRefIDs: []string{"q1"}, Summary: "s"}); c != ErrorIllegalHuntTransition {
		t.Fatalf("promoting archived hunt must fail illegal transition, got %s", c)
	}
	// Active hunt with registered refs passes ProjectAuthoritative!
	hOk, _ := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-proj-ok", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd})
	hOk, _ = svc.LinkReference(ctx, caller, "tenant-a", "env-prod", hOk.HuntID, hOk.Revision, Reference{Kind: ReferenceQuery, ID: "q1"}, "")
	if p := svc.ProjectAuthoritative(ctx, caller, "tenant-a", "env-prod", hOk.HuntID, "corr-ok"); !p.Allowed || p.Projection == nil || !p.Projection.Authoritative {
		t.Fatalf("ProjectAuthoritative expected allowed: %#v", p)
	}
	// Reopen FileHuntStore with multi-tenant records + duplicate persisted hunt failure!
	dupHPath := filepath.Join(tmp, "dup-hunts.json")
	_ = os.WriteFile(dupHPath, []byte(`{"schema_version":1,"hunts":[{"hunt_id":"h","tenant_ref":"t","environment_ref":"e","question":"q","scope":"s","time_start":"2026-12-17T10:00:00Z","time_end":"2026-12-17T11:00:00Z","owner_ref":"o","state":"draft","revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"},{"hunt_id":"h","tenant_ref":"t","environment_ref":"e","question":"q","scope":"s","time_start":"2026-12-17T10:00:00Z","time_end":"2026-12-17T11:00:00Z","owner_ref":"o","state":"draft","revision":1,"created_at":"2026-12-17T10:00:00Z","updated_at":"2026-12-17T10:00:00Z"}]}`), 0o600)
	if _, err := NewFileHuntStore(dupHPath); err == nil {
		t.Fatal("duplicate persisted hunt must fail")
	}
	if _, err := fs.List(ctx, "tenant-b"); err != nil {
		t.Fatal(err)
	}

	// Additional negative & boundary coverage to guarantee >=92% statement coverage across hunt-management/service.go!
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	if _, c := svc.CreateDraft(canceledCtx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd}); c != ErrorMutationOpenDecision {
		t.Fatalf("canceled CreateDraft expected open-decision block, got %s", c)
	}
	denySvc := NewHuntService(fs, stubHuntPolicy{allow: false}, nil, nil, nil, nil)
	if _, c := denySvc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd}); c != ErrorMutationOpenDecision {
		t.Fatalf("denied policy CreateDraft expected open-decision block, got %s", c)
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-b", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd}); c != ErrorCrossTenant {
		t.Fatalf("cross-tenant CreateDraft expected cross-tenant, got %s", c)
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-dev", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd}); c != ErrorUnauthorizedEnvironment {
		t.Fatalf("unauth env CreateDraft expected unauthorized env, got %s", c)
	}
	if _, c := svc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hOk.HuntID, Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd}); c != ErrorHuntAlreadyExists {
		t.Fatalf("duplicate HuntID CreateDraft expected already exists, got %s", c)
	}
	// Wrong environment on TransitionState, ManageContributors, LinkReference, LaunchSearch, PrepareCasePromotion!
	dualEnvCaller := CallerContext{
		PrincipalID: "u1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-staging", AuthorizedEnvironments: []string{"env-prod", "env-staging"},
		Permissions: caller.Permissions,
	}
	if _, c := svc.TransitionState(ctx, dualEnvCaller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-staging", HuntID: hOk.HuntID, ExpectedRevision: hOk.Revision, TargetState: HuntStateActive}); c != ErrorHuntNotFound {
		t.Fatalf("wrong env TransitionState expected not found, got %s", c)
	}
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-neg", ExpectedRevision: h.Revision, TargetState: HuntStateActive}); c != ErrorHuntArchivedReadOnly {
		t.Fatalf("archived TransitionState expected read-only, got %s", c)
	}
	hActive, _ := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hOk.HuntID, ExpectedRevision: hOk.Revision, TargetState: HuntStateActive})
	if _, c := svc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hActive.HuntID, ExpectedRevision: hActive.Revision, TargetState: HuntStateInconclusive, Conclusion: "partial", Limitations: []string{"password=" + "syntheticPass123"}}); c != ErrorSecretMaterialForbidden {
		t.Fatalf("secret limitation expected ErrorSecretMaterialForbidden, got %s", c)
	}
	if _, c := svc.ManageContributors(ctx, dualEnvCaller, "tenant-a", "env-staging", hActive.HuntID, hActive.Revision, []string{"c2"}, nil, ""); c != ErrorHuntNotFound {
		t.Fatalf("wrong env ManageContributors expected not found, got %s", c)
	}
	if _, c := svc.LinkReference(ctx, dualEnvCaller, "tenant-a", "env-staging", hActive.HuntID, hActive.Revision, Reference{Kind: ReferenceQuery, ID: "q1"}, ""); c != ErrorHuntNotFound {
		t.Fatalf("wrong env LinkReference expected not found, got %s", c)
	}
	if _, _, c := svc.LaunchSearch(ctx, dualEnvCaller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-staging", HuntID: hActive.HuntID, ExpectedRevision: hActive.Revision}); c != ErrorHuntNotFound {
		t.Fatalf("wrong env LaunchSearch expected not found, got %s", c)
	}
	if _, _, c := svc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hActive.HuntID, ExpectedRevision: hActive.Revision, Rationale: "password=" + "syntheticPass123"}); c != ErrorSecretMaterialForbidden {
		t.Fatalf("secret rationale LaunchSearch expected secret forbidden, got %s", c)
	}
	// LaunchSearch with real coordinator & SavedQueryAssetService covering missing SavedAssetID,
	// ad-hoc invalid query, partial/unavailable SearchJob state + upsertRef update branch!
	tStore := eventsearch.NewInMemoryTelemetryEventStore()
	_ = tStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "s-down", Available: false, FailureCode: "down", CheckedAt: now})
	eStore := eventsearch.NewInMemoryQueryExecutionStore()
	backend, _ := eventsearch.NewDeterministicQueryBackend(tStore, eStore)
	backend.WithClock(func() time.Time { return now })
	jStore := eventsearch.NewInMemorySearchJobStore()
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, stubHuntOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	sqaSvc := savedqueryassets.NewSavedQueryAssetService(nil, nil, stubHuntPolicy{allow: true}, coord)
	wiredSvc := NewHuntService(fs, stubHuntPolicy{allow: true}, nil, coord, jStore, sqaSvc).WithClock(func() time.Time { return now })
	hW, _ := wiredSvc.CreateDraft(ctx, caller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-wired-neg", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd})
	hW, _ = wiredSvc.TransitionState(ctx, caller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hW.HuntID, ExpectedRevision: hW.Revision, TargetState: HuntStateActive})
	if _, _, c := wiredSvc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hW.HuntID, ExpectedRevision: hW.Revision, SavedAssetID: "missing-sqa"}); c != ErrorReferenceAccessDenied {
		t.Fatalf("missing SavedAssetID expected ref denied, got %s", c)
	}
	if _, _, c := wiredSvc.LaunchSearch(ctx, caller, LaunchHuntSearchRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hW.HuntID, ExpectedRevision: hW.Revision, QueryRef: "*", QueryVersion: "v1", QueryText: "a=1"}); c != ErrorInvalidReference {
		t.Fatalf("bad QueryRef expected invalid ref, got %s", c)
	}
	// Run ad-hoc search against unavailable source -> JobFailed/ReferenceUnavailable -> appends limitation; then re-run same QueryRef to hit upsertRef in-place update!
	searchCaller := CallerContext{
		PrincipalID: "u1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: []string{PermissionQueryRead, PermissionHypothesisRead, PermissionHypothesisManage, PermissionCaseCreate, eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchManage, eventsearch.PermissionSearchJobRead, eventsearch.PermissionTelemetryRead},
	}
	hW2, _, c := wiredSvc.LaunchSearch(ctx, searchCaller, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hW.HuntID, ExpectedRevision: hW.Revision,
		QueryRef: "q-adhoc", QueryVersion: "v1", QueryText: "host=wkst-1", Sources: []string{"s-down"}, AuthorizedSources: []string{"s-down"},
	})
	if c != ErrorNone || len(hW2.Limitations) == 0 {
		t.Fatalf("unavailable source LaunchSearch expected limitations appended: %#v code=%s", hW2, c)
	}
	hW3, _, c := wiredSvc.LaunchSearch(ctx, searchCaller, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hW2.HuntID, ExpectedRevision: hW2.Revision,
		QueryRef: "q-adhoc", QueryVersion: "v2", QueryText: "host=wkst-1", Sources: []string{"s-down"}, AuthorizedSources: []string{"s-down"},
	})
	if c != ErrorNone || hW3.Revision != hW2.Revision+1 {
		t.Fatalf("second LaunchSearch updating same QueryRef failed: %#v code=%s", hW3, c)
	}
	// Store negative edges: empty path, directory snapshot, invalid CompareAndSwap!
	if _, err := NewFileHuntStore("   "); err == nil {
		t.Fatal("empty FileHuntStore path must fail")
	}
	dirSnap := filepath.Join(tmp, "dir-hunt-snap")
	_ = os.MkdirAll(filepath.Join(dirSnap, "nested"), 0o700)
	if _, err := NewFileHuntStore(dirSnap); err == nil {
		t.Fatal("directory FileHuntStore path must fail")
	}
	if err := fs.CompareAndSwap(ctx, 1, &HuntRecord{HuntID: "missing", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd, OwnerRef: "o", State: HuntStateDraft, Revision: 2, CreatedAt: now, UpdatedAt: now}); !errors.Is(err, ErrHuntStoreNotFound) {
		t.Fatal("CAS missing hunt must fail not found")
	}
	if err := fs.CompareAndSwap(ctx, 1, nil); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatal("CAS nil record must fail invalid")
	}

	// L2 Round 1 Regressions: P1-7 (live revocation blocks PrepareCasePromotion, Kind/ID collision disambiguation via SelectedRefs),
	// P1-8 (stale source downgrades JobCompleted to ReferenceStale & forces ErrorInconclusiveRequired; declared req.Limitations blocks Completed),
	// P2-4 (validateHuntRecord requires valid OwnerRef, CAS rejects env/CreatedAt/AuditTrail tampering)!
	staleTelStore := eventsearch.NewInMemoryTelemetryEventStore()
	_ = staleTelStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-stale",
		Available: true, Stale: true, CheckedAt: now,
	})
	staleExecStore := eventsearch.NewInMemoryQueryExecutionStore()
	staleBackend, _ := eventsearch.NewDeterministicQueryBackend(staleTelStore, staleExecStore)
	staleBackend.WithClock(func() time.Time { return now })
	staleOrch, _ := eventsearch.NewAuthorizedOrchestrator(staleBackend, stubHuntOpAuth{})
	staleJobStore := eventsearch.NewInMemorySearchJobStore()
	staleCoord, _ := eventsearch.NewSearchJobCoordinator(staleOrch, staleJobStore)
	dynResolver := stubHuntRefResolver{refs: map[string]ResolvedReference{
		"query:shared-id":      {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable},
		"hypothesis:shared-id": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable},
	}}
	l2Svc := NewHuntService(NewInMemoryHuntStore(), stubHuntPolicy{allow: true}, dynResolver, staleCoord, staleJobStore, nil).
		WithClock(func() time.Time { return now }).
		WithExecutionStore(staleExecStore)
	hStale, _ := l2Svc.CreateDraft(ctx, searchCaller, CreateHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "h-stale-l2", Question: "Q", Scope: "S", TimeStart: tStart, TimeEnd: tEnd})
	hStale, _ = l2Svc.TransitionState(ctx, searchCaller, TransitionHuntRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision, TargetState: HuntStateActive})
	hStale, staleJob, c := l2Svc.LaunchSearch(ctx, searchCaller, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision,
		QueryRef: "shared-id", QueryVersion: "v1", QueryText: "host=wkst-1", Sources: []string{"src-stale"}, AuthorizedSources: []string{"src-stale"},
	})
	if c != ErrorNone || staleJob.State != eventsearch.JobCompleted || len(hStale.Limitations) == 0 {
		t.Fatalf("P1-8 stale source must record stale limitation even on JobCompleted: %#v job=%#v code=%s", hStale, staleJob, c)
	}
	dynResolver.refs["search-job:"+staleJob.ID] = ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod", QueryRef: "shared-id", State: ReferenceStale}
	if _, c := l2Svc.TransitionState(ctx, searchCaller, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID, ExpectedRevision: hStale.Revision,
		TargetState: HuntStateCompleted, Conclusion: "claiming complete on stale source",
	}); c != ErrorInconclusiveRequired {
		t.Fatalf("P1-8 Completed on stale source must fail ErrorInconclusiveRequired, got %s", c)
	}
	// P1-7: attach Hypothesis with same ID "shared-id" -> SelectedRefIDs must fail closed on ambiguity; SelectedRefs disambiguates!
	hStale, c = l2Svc.LinkReference(ctx, searchCaller, "tenant-a", "env-prod", hStale.HuntID, hStale.Revision, Reference{Kind: ReferenceHypothesis, ID: "shared-id"}, "")
	if c != ErrorNone {
		t.Fatalf("link hypothesis shared-id failed: %s", c)
	}
	if _, c := l2Svc.PrepareCasePromotion(ctx, searchCaller, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID,
		SelectedRefIDs: []string{"shared-id"}, Summary: "ambiguous",
	}); c != ErrorInvalidPromotionSelect {
		t.Fatalf("P1-7 ambiguous SelectedRefIDs across kinds must fail closed, got %s", c)
	}
	if pkg, c := l2Svc.PrepareCasePromotion(ctx, searchCaller, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID,
		SelectedRefs: []ReferenceSelector{{Kind: ReferenceHypothesis, ID: "shared-id"}}, Summary: "disambiguated",
	}); c != ErrorNone || len(pkg.SelectedReferences) != 1 || pkg.SelectedReferences[0].Kind != ReferenceHypothesis {
		t.Fatalf("P1-7 SelectedRefs disambiguation failed: %#v code=%s", pkg, c)
	}
	// P1-7: revoking hypothesis access blocks PrepareCasePromotion!
	dynResolver.refs["hypothesis:shared-id"] = ResolvedReference{Exists: true, Allowed: false, TenantRef: "tenant-a", State: ReferenceAvailable}
	if _, c := l2Svc.PrepareCasePromotion(ctx, searchCaller, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hStale.HuntID,
		SelectedRefs: []ReferenceSelector{{Kind: ReferenceHypothesis, ID: "shared-id"}}, Summary: "revoked",
	}); c != ErrorReferenceAccessDenied {
		t.Fatalf("P1-7 revoked ref must block PrepareCasePromotion, got %s", c)
	}
	// P2-4: validateHuntRecord rejects missing OwnerRef & CAS rejects EnvironmentRef/AuditTrail tampering!
	noOwnerH := validH.Clone()
	noOwnerH.OwnerRef = ""
	if err := validateHuntRecord(noOwnerH); err == nil {
		t.Fatal("P2-4 empty OwnerRef must fail validateHuntRecord")
	}
	tamperH := validH.Clone()
	tamperH.Revision = 2
	tamperH.EnvironmentRef = "env-other"
	if err := fs.CompareAndSwap(ctx, 1, tamperH); !errors.Is(err, ErrHuntStoreInvalid) {
		t.Fatalf("P2-4 CAS env mutation must fail invalid, got %v", err)
	}
}
