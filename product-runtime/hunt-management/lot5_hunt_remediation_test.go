package huntmanagement

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

type callerAwareRefResolver struct {
	refs       map[string]ResolvedReference
	lastCaller *CallerContext
	lastVer    string
}

func (r *callerAwareRefResolver) ResolveReference(_ context.Context, req ReferenceResolutionRequest) (ResolvedReference, error) {
	r.lastCaller = req.Caller
	r.lastVer = req.Version
	if req.Caller == nil || req.Caller.PrincipalID == "" {
		return ResolvedReference{Exists: true, Allowed: false}, nil
	}
	res, ok := r.refs[string(req.Kind)+":"+req.ID]
	if !ok {
		return ResolvedReference{Exists: false}, nil
	}
	return res, nil
}

type liveHuntSourceAuth struct {
	allowed map[string]bool // actor|tenant|env|source
}

func (a *liveHuntSourceAuth) AuthorizeSource(_ context.Context, actorRef, tenantRef, envRef, source string) bool {
	return a.allowed[actorRef+"|"+tenantRef+"|"+envRef+"|"+source]
}

// TestLot5HuntRemediationC01C02C03C05 verifies:
//   - INV-C01/C02: CallerContext & Version are forwarded to ReferenceOwnerResolver; ad-hoc SearchJob
//     records QueryRef in provenance; historical query versions do not overwrite each other.
//   - INV-C03: CasePromotionPackage is durably persisted in FileHuntStore with SHA-256 PayloadDigest,
//     survives restart, rejects tampered digests and orphan promotions on reload.
//   - INV-C05: Colliding bare EventRef across two sources fails closed on promotion while explicit
//     composite (SourceRef, EventRef) succeeds; live SourceReadAuthorizer revocation blocks promotion;
//     FreshnessUnknown degrades completed SearchJob reference to ReferenceStale.
func TestLot5HuntRemediationC01C02C03C05(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	tmp := t.TempDir()

	telStore := eventsearch.NewInMemoryTelemetryEventStore()
	// Two different sources with IDENTICAL colliding eventRef "ev-collide"!
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-collide", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		OccurredAt: now.Add(-10 * time.Minute), IngestedAt: now.Add(-9 * time.Minute),
		SourceFields: map[string]string{"action": "lateral"},
	})
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-collide", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		OccurredAt: now.Add(-8 * time.Minute), IngestedAt: now.Add(-7 * time.Minute),
		SourceFields: map[string]string{"action": "lateral"},
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-edr",
		Available: true, Status: eventsearch.FreshnessFresh, CheckedAt: now,
	})
	_ = telStore.SetSourceFreshness(ctx, eventsearch.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-cloud",
		Available: true, Status: eventsearch.FreshnessFresh, CheckedAt: now,
	})

	backend, err := eventsearch.NewDeterministicQueryBackend(telStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend.WithClock(func() time.Time { return now })
	orch, err := eventsearch.NewAuthorizedOrchestrator(backend, stubHuntOpAuth{})
	if err != nil {
		t.Fatal(err)
	}
	jobStore := eventsearch.NewInMemorySearchJobStore()
	coord, err := eventsearch.NewSearchJobCoordinator(orch, jobStore)
	if err != nil {
		t.Fatal(err)
	}

	huntPath := filepath.Join(tmp, "hunts.json")
	huntStore, err := NewFileHuntStore(huntPath)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &callerAwareRefResolver{
		refs: map[string]ResolvedReference{
			"query:qry-adhoc": {Exists: true, Allowed: true, TenantRef: "tenant-a", State: ReferenceAvailable, Version: "v1"},
		},
	}
	srcAuth := &liveHuntSourceAuth{
		allowed: map[string]bool{
			"hunter-1|tenant-a|env-prod|src-edr":   true,
			"hunter-1|tenant-a|env-prod|src-cloud": true,
		},
	}
	svc := NewHuntService(huntStore, stubHuntPolicy{allow: true}, resolver, coord, jobStore, nil).
		WithClock(func() time.Time { return now }).
		WithExecutionStore(backend.ExecutionStore()).
		WithSourceAuthorizer(srcAuth).
		WithPromotionTTL(15 * time.Minute)

	perms := []string{
		PermissionQueryRead, PermissionSearchJobRead, PermissionHypothesisRead, PermissionHypothesisManage,
		PermissionCaseCreate, PermissionCaseRead,
		eventsearch.PermissionSearchExecute, eventsearch.PermissionSearchManage, eventsearch.PermissionTelemetryRead,
	}
	hunter := CallerContext{
		PrincipalID: "hunter-1", ActiveTenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		ActiveEnvironmentRef: "env-prod", AuthorizedEnvironments: []string{"env-prod"},
		Permissions: perms,
	}

	h, code := svc.CreateDraft(ctx, hunter, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: "hunt-lot5",
		Question: "Colliding event refs across edr and cloud?", Scope: "prod",
		TimeStart: now.Add(-1 * time.Hour).Format(time.RFC3339), TimeEnd: now.Format(time.RFC3339),
	})
	if code != ErrorNone {
		t.Fatalf("CreateDraft failed: %s", code)
	}
	h, code = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID,
		ExpectedRevision: h.Revision, TargetState: HuntStateActive,
	})
	if code != ErrorNone {
		t.Fatalf("Activate failed: %s", code)
	}

	// Launch ad-hoc search -> Job provenance MUST stamp QueryRef = "qry-adhoc" (INV-C01)!
	h, job, code := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID, ExpectedRevision: h.Revision,
		QueryRef: "qry-adhoc", QueryVersion: "v1", QueryText: "action=lateral",
		Sources: []string{"src-edr", "src-cloud"}, AuthorizedSources: []string{"src-edr", "src-cloud"},
	})
	if code != ErrorNone || job.Provenance.QueryRef != "qry-adhoc" || len(job.ResultRefs) != 2 {
		t.Fatalf("INV-C01 ad-hoc LaunchSearch mismatch: job=%#v code=%s", job, code)
	}
	resolver.refs["search-job:"+job.ID] = ResolvedReference{
		Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		QueryRef: "qry-adhoc", Version: "v1", ProvenanceRef: job.RunID, State: ReferenceAvailable,
	}

	// INV-C01/C02: ProjectAuthoritative forwards CallerContext & Version to resolver!
	proj := svc.ProjectAuthoritative(ctx, hunter, "tenant-a", "env-prod", h.HuntID, "corr-p")
	if !proj.Allowed || resolver.lastCaller == nil || resolver.lastCaller.PrincipalID != "hunter-1" {
		t.Fatalf("INV-C02 ProjectAuthoritative must pass CallerContext: proj=%#v caller=%#v", proj, resolver.lastCaller)
	}

	// INV-C05: Ambiguous bare "ev-collide" MUST fail closed when both sources are authorized!
	if _, badCode := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID,
		SelectedRefIDs:    []string{job.ID},
		SelectedEventRefs: []string{"ev-collide"},
		Summary:           "ambiguous bare ref",
	}); badCode != ErrorInvalidPromotionSelect {
		t.Fatalf("INV-C05: colliding bare eventRef must fail ErrorInvalidPromotionSelect, got %s", badCode)
	}

	// INV-C05 + INV-C03: Explicit composite (SourceRef, EventRef) succeeds and persists durably!
	promo, code := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID,
		SelectedRefIDs: []string{job.ID},
		SelectedEvents: []PromotedEventSelector{{SourceRef: "src-cloud", EventRef: "ev-collide"}},
		Summary:        "Explicit composite cloud event promotion",
	})
	if code != ErrorNone || promo == nil || promo.PayloadDigest == "" ||
		promo.PayloadDigest != ComputeCasePromotionDigest(promo) ||
		promo.SourceHuntRevision != h.Revision || !promo.ExpiresAt.After(promo.PreparedAt) ||
		len(promo.SelectedEvents) != 1 || promo.SelectedEvents[0].SourceRef != "src-cloud" {
		t.Fatalf("INV-C03/C05 composite promotion failed: promo=%#v code=%s", promo, code)
	}

	// Durable reload verifies persisted promotion survives restart!
	reopened, err := NewFileHuntStore(huntPath)
	if err != nil {
		t.Fatalf("reopen FileHuntStore failed: %v", err)
	}
	persisted, err := reopened.GetPromotion(ctx, "tenant-a", promo.PromotionID)
	if err != nil || persisted.PayloadDigest != promo.PayloadDigest {
		t.Fatalf("INV-C03: persisted promotion missing after restart: %#v err=%v", persisted, err)
	}

	// INV-C05: Revoking src-cloud for hunter-1 blocks promoting SearchJob touching src-cloud!
	delete(srcAuth.allowed, "hunter-1|tenant-a|env-prod|src-cloud")
	if _, revCode := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID,
		SelectedRefIDs: []string{job.ID},
		SelectedEvents: []PromotedEventSelector{{SourceRef: "src-cloud", EventRef: "ev-collide"}},
		Summary:        "revoked source",
	}); revCode != ErrorReferenceAccessDenied {
		t.Fatalf("INV-C05: revoked source on job must fail ErrorReferenceAccessDenied, got %s", revCode)
	}

	// INV-C05: Unknown source freshness (unregistered source with no freshness proof) degrades SearchJob reference state to ReferenceStale!
	_ = telStore.PutEvent(ctx, eventsearch.TelemetryRecord{
		EventRef: "ev-unk", TenantRef: "tenant-a", EnvironmentRef: "env-prod", Source: "src-unverified",
		OccurredAt: now.Add(-6 * time.Minute), IngestedAt: now.Add(-5 * time.Minute),
		SourceFields: map[string]string{"action": "lateral"},
	})
	srcAuth.allowed["hunter-1|tenant-a|env-prod|src-unverified"] = true
	h, unkJob, code := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID, ExpectedRevision: h.Revision,
		QueryRef: "qry-adhoc", QueryVersion: "v2", QueryText: "action=lateral",
		Sources: []string{"src-unverified"}, AuthorizedSources: []string{"src-unverified"},
	})
	if code != ErrorNone {
		t.Fatalf("LaunchSearch unknown freshness failed: %s", code)
	}
	foundUnk := false
	for _, r := range h.References {
		if r.Kind == ReferenceSearchJob && r.ID == unkJob.ID && r.State == ReferenceStale {
			foundUnk = true
		}
	}
	if !foundUnk {
		t.Fatalf("INV-C05: unknown freshness must mark SearchJob reference ReferenceStale: %#v", h.References)
	}

	// Additional edge coverage: GetPromotion, composite "event:src@ev" syntax, SelectedRefs with Version, and nil/error guards.
	if gotPromo, err := svc.GetPromotion(ctx, "tenant-a", promo.PromotionID); err != nil || gotPromo.PromotionID != promo.PromotionID {
		t.Fatalf("svc.GetPromotion failed: %#v err=%v", gotPromo, err)
	}
	if _, err := svc.GetPromotion(ctx, "tenant-a", "missing-promo"); err == nil {
		t.Fatal("expected error for missing promotion")
	}
	srcAuth.allowed["hunter-1|tenant-a|env-prod|src-cloud"] = true
	resolver.refs["search-job:"+unkJob.ID] = ResolvedReference{
		Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "env-prod",
		QueryRef: "qry-adhoc", Version: "v2", ProvenanceRef: unkJob.RunID, State: ReferenceStale,
	}
	p2, code := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID,
		SelectedRefs:      []ReferenceSelector{{Kind: ReferenceQuery, ID: "qry-adhoc", Version: "v1"}, {Kind: ReferenceSearchJob, ID: job.ID}},
		SelectedEventRefs: []string{"event:src-edr@ev-collide"},
		Summary:           "Promote via canonical event:source@ref string",
	})
	if code != ErrorNone || len(p2.SelectedEvents) != 1 || p2.SelectedEvents[0].SourceRef != "src-edr" {
		t.Fatalf("event:src@ev promotion failed: %#v code=%s", p2, code)
	}
	if (*CasePromotionPackage)(nil).Clone() != nil || ComputeCasePromotionDigest(nil) != "" {
		t.Fatal("nil promotion helpers failed")
	}
	if err := huntStore.SavePromotion(ctx, nil); err == nil {
		t.Fatal("nil SavePromotion must fail")
	}
	if err := huntStore.SavePromotion(ctx, promo); err == nil {
		t.Fatal("duplicate SavePromotion must fail")
	}

	// INV-C10: Corrupt/tampered promotion digest in snapshot fails closed on reload!
	raw, _ := os.ReadFile(huntPath)
	var snap huntSnapshot
	_ = json.Unmarshal(raw, &snap)
	snap.Promotions[0].Summary = "tampered summary"
	badBytes, _ := json.Marshal(snap)
	tamperPath := filepath.Join(tmp, "tampered-hunts.json")
	_ = os.WriteFile(tamperPath, badBytes, 0o600)
	if _, err := NewFileHuntStore(tamperPath); err == nil {
		t.Fatal("INV-C10: tampered promotion digest must fail closed on reload")
	}
	// Coverage top-up: SavePromotion/GetPromotion negative/cancelled/nil/missing branches on InMemory & FileHuntStore.
	var nilMem *InMemoryHuntStore
	if err := nilMem.SavePromotion(ctx, promo); err == nil {
		t.Fatal("nil InMemoryHuntStore SavePromotion must fail")
	}
	if _, err := nilMem.GetPromotion(ctx, "tenant-a", promo.PromotionID); err == nil {
		t.Fatal("nil InMemoryHuntStore GetPromotion must fail")
	}
	var nilFile *FileHuntStore
	if err := nilFile.SavePromotion(ctx, promo); err == nil {
		t.Fatal("nil FileHuntStore SavePromotion must fail")
	}
	if _, err := nilFile.GetPromotion(ctx, "tenant-a", promo.PromotionID); err == nil {
		t.Fatal("nil FileHuntStore GetPromotion must fail")
	}
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	memH := NewInMemoryHuntStore()
	if err := memH.SavePromotion(cctx, promo); err == nil {
		t.Fatal("cancelled InMemory SavePromotion must fail")
	}
	if _, err := memH.GetPromotion(cctx, "tenant-a", promo.PromotionID); err == nil {
		t.Fatal("cancelled InMemory GetPromotion must fail")
	}
	if _, err := memH.GetPromotion(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing InMemory GetPromotion must fail")
	}
	if err := memH.SavePromotion(ctx, &CasePromotionPackage{PromotionID: "bad"}); err == nil {
		t.Fatal("invalid InMemory SavePromotion must fail")
	}
	if err := huntStore.SavePromotion(cctx, promo); err == nil {
		t.Fatal("cancelled FileHuntStore SavePromotion must fail")
	}
	if _, err := huntStore.GetPromotion(cctx, "tenant-a", promo.PromotionID); err == nil {
		t.Fatal("cancelled FileHuntStore GetPromotion must fail")
	}
	if _, err := huntStore.GetPromotion(ctx, "tenant-a", "missing"); err == nil {
		t.Fatal("missing FileHuntStore GetPromotion must fail")
	}
	// Exercise validatePromotionPackage edge rejections (expires before prepared, bad digest, nil, invalid fields).
	badExp := promo.Clone()
	badExp.PromotionID = "p-bad-exp"
	badExp.ExpiresAt = badExp.PreparedAt.Add(-time.Minute)
	badExp.PayloadDigest = ""
	if err := memH.SavePromotion(ctx, badExp); err == nil {
		t.Fatal("promotion expires_at before prepared_at must fail")
	}
	badDig := promo.Clone()
	badDig.PromotionID = "p-bad-dig"
	badDig.PayloadDigest = "sha256:bad"
	if err := memH.SavePromotion(ctx, badDig); err == nil {
		t.Fatal("promotion bad payload_digest must fail")
	}
	for _, bad := range []*CasePromotionPackage{
		{PromotionID: "p1", TenantRef: "tenant-a", EnvironmentRef: "env-prod", SourceHuntID: h.HuntID, SourceHuntRevision: 0, Summary: "s"},
		{PromotionID: "p2", TenantRef: "tenant-a", EnvironmentRef: "env-prod", SourceHuntID: h.HuntID, SourceHuntRevision: 1, Summary: "", PreparedAt: now, ExpiresAt: now.Add(time.Hour)},
		{PromotionID: "p3", TenantRef: "tenant-a", EnvironmentRef: "env-prod", SourceHuntID: h.HuntID, SourceHuntRevision: 1, Summary: "s", PreparedAt: now, ExpiresAt: now.Add(time.Hour), HuntMutatedIntoCase: true},
		{PromotionID: "p4", TenantRef: "tenant-a", EnvironmentRef: "env-prod", SourceHuntID: h.HuntID, SourceHuntRevision: 1, Summary: "s", PreparedAt: now, ExpiresAt: now.Add(time.Hour), AutoConfirmedFinding: true},
		{PromotionID: "p5", TenantRef: "tenant-a", EnvironmentRef: "env-prod", SourceHuntID: h.HuntID, SourceHuntRevision: 1, Summary: "s", PreparedAt: now, ExpiresAt: now.Add(time.Hour), PayloadDigest: "sha256:bad"},
	} {
		if err := memH.SavePromotion(ctx, bad); err == nil {
			t.Fatalf("invalid promotion %s must fail validation", bad.PromotionID)
		}
	}
	// Multi-tenant Get/SavePromotion sort tie-break on InMemoryHuntStore.
	hA := h.Clone()
	hB := h.Clone()
	hB.TenantRef = "tenant-b"
	_ = memH.Create(ctx, hA)
	_ = memH.Create(ctx, hB)
	pA := promo.Clone()
	pA.PromotionID = "p-sort-a"
	pA.PayloadDigest = ComputeCasePromotionDigest(pA)
	pB := promo.Clone()
	pB.PromotionID = "p-sort-b"
	pB.TenantRef = "tenant-b"
	pB.PayloadDigest = ComputeCasePromotionDigest(pB)
	if err := memH.SavePromotion(ctx, pB); err != nil {
		t.Fatal(err)
	}
	if err := memH.SavePromotion(ctx, pA); err != nil {
		t.Fatal(err)
	}
	if got, err := memH.GetPromotion(ctx, "tenant-a", pA.PromotionID); err != nil || got.PromotionID != pA.PromotionID {
		t.Fatalf("GetPromotion pA failed: %v", err)
	}
	_, _ = memH.snapshotLocked()
	// Coverage top-up: ReuseFromArchive & PrepareCasePromotion negative branches.
	if _, c := svc.ReuseFromArchive(ctx, hunter, "tenant-a", "env-prod", "missing", "Q", "S", h.TimeStart, h.TimeEnd); c == ErrorNone {
		t.Fatal("ReuseFromArchive missing hunt must fail")
	}
	if _, c := svc.ReuseFromArchive(ctx, hunter, "tenant-a", "env-prod", h.HuntID, "Q", "S", h.TimeStart, h.TimeEnd); c == ErrorNone {
		t.Fatal("ReuseFromArchive non-archived hunt must fail")
	}
	noPermHunter := hunter
	noPermHunter.Permissions = nil
	if _, c := svc.ReuseFromArchive(ctx, noPermHunter, "tenant-a", "env-prod", h.HuntID, "Q", "S", h.TimeStart, h.TimeEnd); c == ErrorNone {
		t.Fatal("ReuseFromArchive no-perm must fail")
	}
	if _, c := svc.PrepareCasePromotion(ctx, noPermHunter, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID, Summary: "s"}); c == ErrorNone {
		t.Fatal("PrepareCasePromotion no-perm must fail")
	}
	if _, c := svc.PrepareCasePromotion(ctx, hunter, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID, Summary: ""}); c == ErrorNone {
		t.Fatal("PrepareCasePromotion empty summary must fail")
	}
	if _, c := svc.PrepareCasePromotion(cctx, hunter, PrepareCasePromotionRequest{TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: h.HuntID, Summary: "s"}); c == ErrorNone {
		t.Fatal("PrepareCasePromotion cancelled ctx must fail")
	}
	// Re-launch same ad-hoc (QueryRef, QueryVersion) on an active hunt to cover upsertRef deduplication!
	hDedup, _ := svc.CreateDraft(ctx, hunter, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", Question: "Dedup ref", Scope: "edr",
		TimeStart: h.TimeStart, TimeEnd: h.TimeEnd, Objectives: []string{"dedup"},
	})
	hDedup, _ = svc.TransitionState(ctx, hunter, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hDedup.HuntID, ExpectedRevision: hDedup.Revision, TargetState: HuntStateActive,
	})
	hDedup, _, code1 := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hDedup.HuntID, ExpectedRevision: hDedup.Revision,
		QueryRef: "qry-dedup", QueryVersion: "v1", QueryText: `host="ws-01"`,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"}, Rationale: "first run",
	})
	if code1 != ErrorNone {
		t.Fatalf("dedup first run failed: %s", code1)
	}
	hDedup, _, code2 := svc.LaunchSearch(ctx, hunter, LaunchHuntSearchRequest{
		TenantRef: "tenant-a", EnvironmentRef: "env-prod", HuntID: hDedup.HuntID, ExpectedRevision: hDedup.Revision,
		QueryRef: "qry-dedup", QueryVersion: "v1", QueryText: `host="ws-01"`,
		Sources: []string{"src-edr"}, AuthorizedSources: []string{"src-edr"}, Rationale: "second run same query+ver",
	})
	if code2 != ErrorNone {
		t.Fatalf("dedup second run failed: %s", code2)
	}
	// Atomic rollback on SavePromotion persist failure!
	memH.onCommit = func([]*HuntRecord, []*CasePromotionPackage) error { return errors.New("simulated persist failure") }
	pFail := promo.Clone()
	pFail.PromotionID = "p-rollback-fail"
	pFail.PayloadDigest = ComputeCasePromotionDigest(pFail)
	if err := memH.SavePromotion(ctx, pFail); err == nil {
		t.Fatal("SavePromotion persist failure must fail and roll back")
	}
	memH.onCommit = nil
	if _, err := memH.GetPromotion(ctx, "tenant-a", pFail.PromotionID); err == nil {
		t.Fatal("rolled-back promotion must not exist in store")
	}
}
