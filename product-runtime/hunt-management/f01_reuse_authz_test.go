package huntmanagement

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestF01_ReuseFromArchive_ReauthorizesArchivedQueryReferences verifies F01 on HuntService.ReuseFromArchive:
// archived Query references are live re-authorized via ReferenceResolver, silently dropping revoked,
// cross-tenant, cross-environment, or errored queries (and never copying historical SearchJob refs),
// while preserving valid authorized Query references and exercising defensive error branches.
func TestF01_ReuseFromArchive_ReauthorizesArchivedQueryReferences(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	store, err := NewFileHuntStore(filepath.Join(t.TempDir(), "hunts.json"))
	if err != nil {
		t.Fatalf("NewFileHuntStore: %v", err)
	}
	resolver := stubHuntRefResolver{
		refs: map[string]ResolvedReference{
			"query:q-ok":        {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: ReferenceAvailable},
			"query:q-revoked":   {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: ReferenceAvailable},
			"query:q-other-env": {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: ReferenceAvailable},
			"case:case-1":       {Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "prod", State: ReferenceAvailable},
		},
	}
	svc := NewHuntService(store, stubHuntPolicy{allow: true}, &resolver, nil, nil, nil).WithClock(func() time.Time { return now })

	alice := CallerContext{
		PrincipalID:            "alice",
		ActiveTenantRef:        "tenant-a",
		AuthorizedTenants:      []string{"tenant-a"},
		ActiveEnvironmentRef:   "prod",
		AuthorizedEnvironments: []string{"prod"},
		Permissions:            []string{PermissionHypothesisRead, PermissionHypothesisManage, PermissionQueryRead, PermissionSearchJobRead, PermissionCaseRead, PermissionCaseCreate},
	}

	h, code := svc.CreateDraft(ctx, alice, CreateHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: "hunt-arch-f01",
		Question: "Detect suspicious lateral movement", Scope: "prod-corp", Objectives: []string{"verify-rdp"},
		TimeStart: now.Add(-2 * time.Hour).Format(time.RFC3339), TimeEnd: now.Add(-time.Hour).Format(time.RFC3339),
		OwnerRef: "alice", CorrelationID: "corr-f01-h1",
	})
	if code != ErrorNone || h == nil {
		t.Fatalf("CreateDraft: %v", code)
	}
	for _, ref := range []Reference{
		{Kind: ReferenceQuery, ID: "q-ok", Version: "v1"},
		{Kind: ReferenceQuery, ID: "q-revoked", Version: "v1"},
		{Kind: ReferenceQuery, ID: "q-other-env", Version: "v1"},
		{Kind: ReferenceCase, ID: "case-1"},
	} {
		h, code = svc.LinkReference(ctx, alice, "tenant-a", "prod", h.HuntID, h.Revision, ref, "corr-link")
		if code != ErrorNone {
			t.Fatalf("LinkReference %s: %v", ref.ID, code)
		}
	}

	// Non-archived hunt cannot be reused.
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, "hunt-bad-state", "", "", "corr-bad"); c != ErrorIllegalHuntTransition {
		t.Fatalf("expected ErrorIllegalHuntTransition for draft hunt, got %v", c)
	}

	// Archive the hunt cleanly: draft -> active -> completed -> archived.
	h, code = svc.TransitionState(ctx, alice, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: h.HuntID, ExpectedRevision: h.Revision,
		TargetState: HuntStateActive, Reason: "start", CorrelationID: "corr-act",
	})
	if code != ErrorNone {
		t.Fatalf("Transition active: %v", code)
	}
	h, code = svc.TransitionState(ctx, alice, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: h.HuntID, ExpectedRevision: h.Revision,
		TargetState: HuntStateInconclusive, Conclusion: "inconclusive",
		Limitations: []string{"bounded archival test", "search-job:job-rev-lim:partial"},
		Reason:      "done", CorrelationID: "corr-comp",
	})
	if code != ErrorNone {
		t.Fatalf("Transition completed: %v", code)
	}
	// R2-P3-1: PrepareCasePromotion excludes unauthorized/revoked search-job Limitation markers before PayloadDigest.
	promo, pCode := svc.PrepareCasePromotion(ctx, alice, PrepareCasePromotionRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: h.HuntID,
		SelectedRefIDs: []string{"q-ok"}, Summary: "r2-p3-1 promo", CorrelationID: "corr-promo",
	})
	if pCode != ErrorNone || promo == nil {
		t.Fatalf("PrepareCasePromotion: %v", pCode)
	}
	if len(promo.Limitations) != 1 || promo.Limitations[0] != "bounded archival test" {
		t.Fatalf("R2-P3-1 regression: expected revoked search-job limitation stripped, got %+v", promo.Limitations)
	}
	h, code = svc.TransitionState(ctx, alice, TransitionHuntRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", HuntID: h.HuntID, ExpectedRevision: h.Revision,
		TargetState: HuntStateArchived, Reason: "archive", CorrelationID: "corr-arch",
	})
	if code != ErrorNone {
		t.Fatalf("Transition archived: %v", code)
	}

	// Now revoke q-revoked and move q-other-env to staging BEFORE ReuseFromArchive!
	resolver.refs["query:q-revoked"] = ResolvedReference{Exists: true, Allowed: false, TenantRef: "tenant-a", EnvironmentRef: "prod"}
	resolver.refs["query:q-other-env"] = ResolvedReference{Exists: true, Allowed: true, TenantRef: "tenant-a", EnvironmentRef: "staging", State: ReferenceAvailable}

	reused, rCode := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, "", "", "", "corr-reuse")
	if rCode != ErrorNone || reused == nil {
		t.Fatalf("ReuseFromArchive: %v", rCode)
	}
	if len(reused.References) != 1 || reused.References[0].Kind != ReferenceQuery || reused.References[0].ID != "q-ok" {
		t.Fatalf("F01 regression: ReuseFromArchive expected only live-authorized q-ok, got %+v", reused.References)
	}
	if reused.DerivedFromHuntID != h.HuntID {
		t.Fatalf("expected DerivedFromHuntID=%s, got %s", h.HuntID, reused.DerivedFromHuntID)
	}

	// P2-3: ReuseFromArchive with nil or typed-nil ReferenceOwnerResolver MUST fail closed (0 queries copied, no panic).
	var typedNilRes *stubHuntRefResolver
	nilResSvc := NewHuntService(store, stubHuntPolicy{allow: true}, typedNilRes, nil, nil, nil).WithClock(func() time.Time { return now })
	reusedNoRes, nrCode := nilResSvc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, "hunt-reuse-nilres", "", "", "corr-nilres")
	if nrCode != ErrorNone || reusedNoRes == nil {
		t.Fatalf("ReuseFromArchive typed-nil resolver: %v", nrCode)
	}
	if len(reusedNoRes.References) != 0 {
		t.Fatalf("P2-3 regression: expected 0 copied queries when resolver is typed-nil, got %+v", reusedNoRes.References)
	}

	// Error & defensive branches in ReuseFromArchive + GetPromotion + store guards.
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", "missing-hunt", "h-x", "", "", "corr"); c != ErrorHuntNotFound {
		t.Fatalf("expected ErrorHuntNotFound, got %v", c)
	}
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, h.HuntID, "", "", "corr"); c != ErrorHuntAlreadyExists {
		t.Fatalf("expected ErrorHuntAlreadyExists for self ID, got %v", c)
	}
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, "h-bad-time", now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), "corr"); c != ErrorInvalidTimeRange {
		t.Fatalf("expected ErrorInvalidTimeRange, got %v", c)
	}
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, "*", "", "", "corr"); c != ErrorInvalidReference {
		t.Fatalf("expected ErrorInvalidReference for wildcard newHuntID, got %v", c)
	}
	if _, c := svc.ReuseFromArchive(ctx, alice, "tenant-a", "prod", h.HuntID, reused.HuntID, "", "", "corr"); c != ErrorHuntAlreadyExists {
		t.Fatalf("expected ErrorHuntAlreadyExists for existing newHuntID, got %v", c)
	}
	if _, c := svc.ReuseFromArchive(canceledCtx, alice, "tenant-a", "prod", h.HuntID, "h-cancel", "", "", "corr"); c != ErrorMutationOpenDecision {
		t.Fatalf("expected ErrorMutationOpenDecision on canceled ctx, got %v", c)
	}

	// GetPromotion & InMemoryHuntStore canceled/nil context branches.
	if _, err := svc.GetPromotion(canceledCtx, "tenant-a", "prom-1"); err == nil {
		t.Fatal("expected error on canceled GetPromotion")
	}
	if _, err := (*HuntService)(nil).GetPromotion(ctx, "tenant-a", "prom-1"); err == nil {
		t.Fatal("expected error on nil HuntService.GetPromotion")
	}
	mem := NewInMemoryHuntStore()
	if err := mem.Create(canceledCtx, h); err == nil {
		t.Fatal("expected error on canceled Create")
	}
	if _, err := mem.Get(canceledCtx, "tenant-a", h.HuntID); err == nil {
		t.Fatal("expected error on canceled Get")
	}
	if _, err := mem.List(canceledCtx, "tenant-a"); err == nil {
		t.Fatal("expected error on canceled List")
	}
	if err := mem.CompareAndSwap(canceledCtx, 1, h); err == nil {
		t.Fatal("expected error on canceled CompareAndSwap")
	}
	if err := mem.SavePromotion(canceledCtx, &CasePromotionPackage{}); err == nil {
		t.Fatal("expected error on canceled SavePromotion")
	}
	if _, err := (*InMemoryHuntStore)(nil).Get(ctx, "tenant-a", "x"); err == nil {
		t.Fatal("expected error on nil InMemoryHuntStore.Get")
	}
	if _, err := (*InMemoryHuntStore)(nil).List(ctx, "tenant-a"); err == nil {
		t.Fatal("expected error on nil InMemoryHuntStore.List")
	}
	if err := (*InMemoryHuntStore)(nil).CompareAndSwap(ctx, 1, h); err == nil {
		t.Fatal("expected error on nil InMemoryHuntStore.CompareAndSwap")
	}
	if err := (*InMemoryHuntStore)(nil).SavePromotion(ctx, &CasePromotionPackage{}); err == nil {
		t.Fatal("expected error on nil InMemoryHuntStore.SavePromotion")
	}
}
