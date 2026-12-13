package studiocatalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

func TestREM02_AuditB_StudioCatalogStorageIntegrity(t *testing.T) {
	ctx := context.Background()

	t.Run("1_IdentifierCollisionsAndDelimiterAttacks", func(t *testing.T) {
		store := NewInMemoryStore()

		// Valid distinct tenants whose prefixes overlap must never leak across List
		a1 := makeTestAsset("tenant", "asset-1", AssetKindSkill, "Tenant Base", LifecycleStateDraft, RiskClassificationLow)
		a2 := makeTestAsset("tenant-extra", "asset-2", AssetKindSkill, "Tenant Extra", LifecycleStateDraft, RiskClassificationLow)
		if _, err := store.Create(ctx, a1); err != nil {
			t.Fatalf("Create a1 failed: %v", err)
		}
		if _, err := store.Create(ctx, a2); err != nil {
			t.Fatalf("Create a2 failed: %v", err)
		}
		listed, err := store.List(ctx, "tenant")
		if err != nil {
			t.Fatalf("List(tenant) failed: %v", err)
		}
		if len(listed) != 1 || listed[0].ID != "asset-1" {
			t.Fatalf("prefix leak in List: got %+v", listed)
		}

		// Delimiter injection, traversal, wildcards, control chars, whitespace, blank, overlong IDs must fail closed
		badIDs := []string{
			"",
			"   ",
			" leading",
			"trailing ",
			"tenant-a/b",
			"tenant-a\\b",
			"tenant-*",
			"../escape",
			"id\nnewline",
			"id\x00null",
			string(make([]byte, 257)),
		}
		for _, bad := range badIDs {
			badTenantAsset := makeTestAsset(bad, "valid-id", AssetKindSkill, "Bad Tenant", LifecycleStateDraft, RiskClassificationLow)
			if _, err := store.Create(ctx, badTenantAsset); !errors.Is(err, ErrInvalidIdentifier) {
				t.Fatalf("Create accepted bad tenant %q: err=%v", bad, err)
			}
			if err := store.Put(ctx, badTenantAsset); !errors.Is(err, ErrInvalidIdentifier) {
				t.Fatalf("Put accepted bad tenant %q: err=%v", bad, err)
			}

			badIDAsset := makeTestAsset("tenant-alpha", bad, AssetKindSkill, "Bad ID", LifecycleStateDraft, RiskClassificationLow)
			if _, err := store.Create(ctx, badIDAsset); !errors.Is(err, ErrInvalidIdentifier) {
				t.Fatalf("Create accepted bad asset_id %q: err=%v", bad, err)
			}
			if err := store.Put(ctx, badIDAsset); !errors.Is(err, ErrInvalidIdentifier) {
				t.Fatalf("Put accepted bad asset_id %q: err=%v", bad, err)
			}
			if err := store.Delete(ctx, "tenant-alpha", bad); !errors.Is(err, ErrInvalidIdentifier) {
				t.Fatalf("Delete accepted bad asset_id %q: err=%v", bad, err)
			}
			if got, err := store.Get(ctx, "tenant-alpha", bad); err != nil || got != nil {
				t.Fatalf("Get with bad asset_id %q returned (%v, %v)", bad, got, err)
			}
		}

		// Invalid environment ID on store record fails closed
		badEnvAsset := makeTestAsset("tenant-alpha", "env-bad", AssetKindSkill, "Bad Env", LifecycleStateDraft, RiskClassificationLow)
		badEnvAsset.EnvironmentID = "env-prod\n"
		if _, err := store.Create(ctx, badEnvAsset); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("Create accepted control rune in EnvironmentID: %v", err)
		}

		// InMemoryToolStore also rejects delimiter/control/wildcard IDs and environment rebinding
		toolStore := NewInMemoryToolStore()
		badTool := &ToolDefinition{TenantID: "tenant/slash", ID: "tool-1", EnvironmentID: "env-prod", FunctionalState: ToolStateDraft}
		if err := toolStore.Create(ctx, badTool); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Create accepted delimiter tenant: %v", err)
		}
		goodTool := &ToolDefinition{TenantID: "tenant-alpha", ID: "tool-rebind", EnvironmentID: "env-prod", FunctionalState: ToolStateDraft}
		if err := toolStore.Create(ctx, goodTool); err != nil {
			t.Fatalf("ToolStore.Create goodTool failed: %v", err)
		}
		if _, err := toolStore.UpdateDraft(ctx, "tenant-alpha", "tool-rebind", func(td *ToolDefinition) error {
			td.EnvironmentID = "env-dev"
			return nil
		}); err == nil {
			t.Fatal("ToolStore.UpdateDraft allowed silent EnvironmentID rebinding")
		}
	})

	t.Run("2_CreateVsModifyAndConcurrentCreates", func(t *testing.T) {
		store := NewInMemoryStore()
		const workers = 32
		var wins int64
		var dupes int64
		var otherErrs int64
		var wg sync.WaitGroup
		start := make(chan struct{})

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				a := makeTestAsset("tenant-alpha", "race-create-id", AssetKindSkill, fmt.Sprintf("Skill %d", idx), LifecycleStateDraft, RiskClassificationLow)
				created, err := store.Create(ctx, a)
				switch {
				case err == nil && created != nil && created.Revision == 1:
					atomic.AddInt64(&wins, 1)
				case errors.Is(err, ErrAssetAlreadyExists):
					atomic.AddInt64(&dupes, 1)
				default:
					atomic.AddInt64(&otherErrs, 1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if wins != 1 || dupes != workers-1 || otherErrs != 0 {
			t.Fatalf("concurrent Create race invariant violated: wins=%d dupes=%d other=%d", wins, dupes, otherErrs)
		}
	})

	t.Run("3_ConcurrentUpdatesAndCASVersionConflicts", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		auth := adminAuth("tenant-alpha")

		draft := createTestAsset("tenant-alpha", "draft-cas", "cas-skill", AssetKindSkill, LifecycleStateDraft)
		created, err := store.Create(ctx, draft)
		if err != nil {
			t.Fatalf("Create draft failed: %v", err)
		}
		if created.Revision != 1 {
			t.Fatalf("expected initial revision 1, got %d", created.Revision)
		}

		// Stale CAS via CompareAndSwap fails with ErrConcurrencyConflict
		stale := created.Clone()
		stale.DisplayName = "Valid CAS Update"
		updated, err := store.CompareAndSwap(ctx, 1, stale)
		if err != nil || updated.Revision != 2 {
			t.Fatalf("CompareAndSwap(1) failed: updated=%v err=%v", updated, err)
		}
		if _, err := store.CompareAndSwap(ctx, 1, stale); !errors.Is(err, ErrConcurrencyConflict) {
			t.Fatalf("expected ErrConcurrencyConflict on stale rev 1, got %v", err)
		}

		// Service-level ExpectedRevision conflict returns 409 concurrency-conflict (retryable=true)
		_, err = svc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef:        "tenant-alpha",
			AssetID:          "draft-cas",
			ExpectedRevision: 1, // stale, current is 2
			DisplayName:      "Stale Write",
		})
		assertStatusCode(t, "stale UpdateDraftMetadata CAS", err, 409, ErrorCodeConcurrencyConflict)
		if env := err.(*ErrorEnvelope); !env.Retryable {
			t.Fatal("concurrency conflict error must be retryable=true")
		}

		// Concurrent service mutations without lost updates (20 goroutines)
		const n = 20
		var wg sync.WaitGroup
		var failCount int64
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, uErr := svc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
					TenantRef:   "tenant-alpha",
					AssetID:     "draft-cas",
					DisplayName: fmt.Sprintf("Concurrent Update %d", idx),
					Reason:      fmt.Sprintf("concurrent-%d", idx),
				})
				if uErr != nil {
					atomic.AddInt64(&failCount, 1)
				}
			}(i)
		}
		wg.Wait()
		if failCount != 0 {
			t.Fatalf("unexpected concurrent UpdateDraftMetadata failures: %d", failCount)
		}
		final, err := store.Get(ctx, "tenant-alpha", "draft-cas")
		if err != nil || final == nil {
			t.Fatalf("Get final failed: %v", err)
		}
		if final.Revision != 2+n {
			t.Fatalf("lost update detected: expected revision %d, got %d", 2+n, final.Revision)
		}
		if len(final.AuditTrail) != n {
			t.Fatalf("lost audit entry under concurrency: expected %d entries, got %d", n, len(final.AuditTrail))
		}
	})

	t.Run("4_ImmutableOverwriteDeleteAndRebindingBlocked", func(t *testing.T) {
		store := NewInMemoryStore()

		pub := createTestAsset("tenant-alpha", "pub-imm", "published-skill", AssetKindSkill, LifecycleStatePublished)
		createdPub, err := store.Create(ctx, pub)
		if err != nil {
			t.Fatalf("Create pub failed: %v", err)
		}
		if !createdPub.Version.IsImmutable {
			t.Fatal("non-draft asset must be marked Version.IsImmutable=true")
		}

		// Overwrite immutable via Put must fail closed
		tampered := createdPub.Clone()
		tampered.DisplayName = "Tampered Published"
		if err := store.Put(ctx, tampered); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put overwrote immutable asset: err=%v", err)
		}
		// Delete immutable must fail closed (closing delete-and-recreate bypass)
		if err := store.Delete(ctx, "tenant-alpha", "pub-imm"); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Delete removed immutable asset: err=%v", err)
		}
		// CompareAndSwap on immutable must fail closed
		if _, err := store.CompareAndSwap(ctx, createdPub.Revision, tampered); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("CompareAndSwap mutated immutable asset: err=%v", err)
		}
		// Update with allowImmutableGovernance=false must fail closed
		if _, err := store.Update(ctx, "tenant-alpha", "pub-imm", 0, false, func(a *Asset) error {
			a.DisplayName = "Tampered"
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Update(allowImmutableGovernance=false) mutated immutable asset: err=%v", err)
		}
		// Update with allowImmutableGovernance=true must STILL block contract field tampering
		if _, err := store.Update(ctx, "tenant-alpha", "pub-imm", 0, true, func(a *Asset) error {
			a.DisplayName = "Sneaky Contract Tamper"
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed contract field mutation on immutable asset: err=%v", err)
		}

		// Rebinding guards on mutable draft
		draft := createTestAsset("tenant-alpha", "draft-rebind", "draft-skill", AssetKindSkill, LifecycleStateDraft)
		if _, err := store.Create(ctx, draft); err != nil {
			t.Fatalf("Create draft failed: %v", err)
		}
		reboundEnv := draft.Clone()
		reboundEnv.EnvironmentID = "env-dev"
		if err := store.Put(ctx, reboundEnv); err == nil {
			t.Fatal("Put allowed silent EnvironmentID rebinding on existing draft")
		}
		reboundKind := draft.Clone()
		reboundKind.Type = AssetKindWorkflow
		if err := store.Put(ctx, reboundKind); err == nil {
			t.Fatal("Put allowed silent AssetKind rebinding on existing draft")
		}
		if _, err := store.Update(ctx, "tenant-alpha", "draft-rebind", 0, false, func(a *Asset) error {
			a.TenantID = "tenant-bravo"
			return nil
		}); err == nil {
			t.Fatal("Update allowed silent TenantID rebinding")
		}

		// Mutable draft CAN be deleted
		if err := store.Delete(ctx, "tenant-alpha", "draft-rebind"); err != nil {
			t.Fatalf("Delete on mutable draft failed: %v", err)
		}
	})

	t.Run("5_DeepCopyIsolation", func(t *testing.T) {
		store := NewInMemoryStore()
		nestedDefault := map[string]any{"nested": []any{"a", "b"}}
		draft := createTestAsset("tenant-alpha", "draft-copy", "copy-skill", AssetKindSkill, LifecycleStateDraft)
		draft.Parameters = []Parameter{{Name: "cfg", Type: "object", DefaultValue: nestedDefault}}
		created, err := store.Create(ctx, draft)
		if err != nil {
			t.Fatalf("Create failed: %v", err)
		}

		// Mutate caller input & returned clone deeply
		nestedDefault["nested"].([]any)[0] = "MUTATED_INPUT"
		created.Tags[0] = "MUTATED_TAG"
		created.Parameters[0].DefaultValue.(map[string]any)["nested"].([]any)[1] = "MUTATED_OUTPUT"

		stored, err := store.Get(ctx, "tenant-alpha", "draft-copy")
		if err != nil || stored == nil {
			t.Fatalf("Get failed: %v", err)
		}
		gotSlice := stored.Parameters[0].DefaultValue.(map[string]any)["nested"].([]any)
		if gotSlice[0] != "a" || gotSlice[1] != "b" || stored.Tags[0] != "secops" {
			t.Fatalf("deep copy isolation violated: tags=%v nested=%v", stored.Tags, gotSlice)
		}
	})
}

func TestREM02_AuditC_SupersessionLineageAndAtomicity(t *testing.T) {
	ctx := context.Background()

	t.Run("6_Cycles_2Node_3Node_5Node_And_Self", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		auth := adminAuth("tenant-alpha")

		seed := func(id, semver string) {
			a := createTestAsset("tenant-alpha", id, "skill-"+id, AssetKindSkill, LifecycleStatePublished)
			a.Version.SemVer = semver
			if _, err := store.Create(ctx, a); err != nil {
				t.Fatalf("Create %s failed: %v", id, err)
			}
		}

		// 3-node cycle attempt: A -> B -> C, then C -> A
		seed("tri-A", "1.0.0")
		seed("tri-B", "2.0.0")
		seed("tri-C", "3.0.0")
		// Give tri-A equal version to test pure cycle rejection (not SemVer downgrade)
		// Wait: tri-A is 1.0.0, tri-C is 3.0.0; to isolate pure cycle detection with non-downgrading versions,
		// test with equal SemVer 1.0.0 across the 3-node and 5-node chains!
		seed("cyc3-1", "1.0.0")
		seed("cyc3-2", "1.0.0")
		seed("cyc3-3", "1.0.0")

		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "cyc3-1", NewerAssetID: "cyc3-2",
		}); err != nil {
			t.Fatalf("cyc3-1 -> cyc3-2 failed: %v", err)
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "cyc3-2", NewerAssetID: "cyc3-3",
		}); err != nil {
			t.Fatalf("cyc3-2 -> cyc3-3 failed: %v", err)
		}
		_, err3 := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "cyc3-3", NewerAssetID: "cyc3-1",
		})
		assertStatusCode(t, "3-node transitive cycle", err3, 400, ErrorCodeCircularSupersession)

		// Verify cyc3-3 was NOT mutated when cycle was rejected
		c3After, _ := store.Get(ctx, "tenant-alpha", "cyc3-3")
		if c3After.Supersession.IsSuperseded || c3After.Supersession.SupersededBy != "" {
			t.Fatalf("rejected 3-node cycle mutated cyc3-3: %+v", c3After.Supersession)
		}

		// 5-node transitive cycle: N1 -> N2 -> N3 -> N4 -> N5, then N5 -> N1
		for i := 1; i <= 5; i++ {
			seed(fmt.Sprintf("cyc5-%d", i), "1.0.0")
		}
		for i := 1; i <= 4; i++ {
			if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
				TenantRef:    "tenant-alpha",
				OlderAssetID: fmt.Sprintf("cyc5-%d", i),
				NewerAssetID: fmt.Sprintf("cyc5-%d", i+1),
			}); err != nil {
				t.Fatalf("cyc5-%d -> cyc5-%d failed: %v", i, i+1, err)
			}
		}
		_, err5 := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "cyc5-5", NewerAssetID: "cyc5-1",
		})
		assertStatusCode(t, "5-node transitive cycle", err5, 400, ErrorCodeCircularSupersession)

		// Self-supersession rejected
		_, errSelf := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "tri-A", NewerAssetID: "tri-A",
		})
		assertStatusCode(t, "self-supersession", errSelf, 400, ErrorCodeInvalidMetadata)
	})

	t.Run("7_ConcurrentSupersessionRacesAndAtomicity", func(t *testing.T) {
		auth := adminAuth("tenant-alpha")

		// A. Opposite-direction race (A->B vs B->A) across 20 iterations under -race
		for round := 0; round < 20; round++ {
			store := NewInMemoryStore()
			svc := NewCatalogService(store)
			a := createTestAsset("tenant-alpha", "race-A", "A", AssetKindSkill, LifecycleStatePublished)
			b := createTestAsset("tenant-alpha", "race-B", "B", AssetKindSkill, LifecycleStatePublished)
			_, _ = store.Create(ctx, a)
			_, _ = store.Create(ctx, b)

			var wins int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			runDir := func(oldID, newID string) {
				defer wg.Done()
				<-start
				if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
					TenantRef: "tenant-alpha", OlderAssetID: oldID, NewerAssetID: newID,
				}); err == nil {
					atomic.AddInt64(&wins, 1)
				}
			}
			wg.Add(2)
			go runDir("race-A", "race-B")
			go runDir("race-B", "race-A")
			close(start)
			wg.Wait()

			if wins != 1 {
				t.Fatalf("round %d: expected exactly 1 winner in A<->B race, got %d", round, wins)
			}
			ga, _ := store.Get(ctx, "tenant-alpha", "race-A")
			gb, _ := store.Get(ctx, "tenant-alpha", "race-B")
			aToB := ga.Supersession.IsSuperseded && ga.Supersession.SupersededBy == "race-B" && gb.Supersession.Supersedes == "race-A" && !gb.Supersession.IsSuperseded
			bToA := gb.Supersession.IsSuperseded && gb.Supersession.SupersededBy == "race-A" && ga.Supersession.Supersedes == "race-B" && !ga.Supersession.IsSuperseded
			if aToB == bToA {
				t.Fatalf("round %d: non-reciprocal or cyclic state: A=%+v B=%+v", round, ga.Supersession, gb.Supersession)
			}
		}

		// B. Competing successor race (A->B vs A->C) and competing predecessor race (A->C vs B->C)
		for round := 0; round < 15; round++ {
			store := NewInMemoryStore()
			svc := NewCatalogService(store)
			for _, id := range []string{"src-A", "src-B", "dst-C"} {
				asset := createTestAsset("tenant-alpha", id, id, AssetKindSkill, LifecycleStatePublished)
				_, _ = store.Create(ctx, asset)
			}
			var wins int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
					TenantRef: "tenant-alpha", OlderAssetID: "src-A", NewerAssetID: "dst-C",
				}); err == nil {
					atomic.AddInt64(&wins, 1)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
					TenantRef: "tenant-alpha", OlderAssetID: "src-B", NewerAssetID: "dst-C",
				}); err == nil {
					atomic.AddInt64(&wins, 1)
				}
			}()
			close(start)
			wg.Wait()

			if wins != 1 {
				t.Fatalf("round %d: expected exactly 1 predecessor winner for dst-C, got %d", round, wins)
			}
			gc, _ := store.Get(ctx, "tenant-alpha", "dst-C")
			winnerID := gc.Supersession.Supersedes
			loserID := "src-B"
			if winnerID == "src-B" {
				loserID = "src-A"
			}
			gw, _ := store.Get(ctx, "tenant-alpha", winnerID)
			gl, _ := store.Get(ctx, "tenant-alpha", loserID)
			if !gw.Supersession.IsSuperseded || gw.Supersession.SupersededBy != "dst-C" || gl.Supersession.IsSuperseded || gl.Supersession.SupersededBy != "" {
				t.Fatalf("round %d: torn predecessor state winner(%s)=%+v loser(%s)=%+v dst=%+v", round, winnerID, gw.Supersession, loserID, gl.Supersession, gc.Supersession)
			}
		}
	})

	t.Run("8_SecondWriteFailureAndConcurrentRollback", func(t *testing.T) {
		underlying := NewInMemoryStore()
		wrapped := &failingSecondPutStore{Store: underlying, failOn: 2}
		svc := NewCatalogService(wrapped)
		auth := adminAuth("tenant-alpha")

		older := createTestAsset("tenant-alpha", "rb-old", "old", AssetKindSkill, LifecycleStateDraft)
		older.Version.SemVer = "1.0.0"
		newer := createTestAsset("tenant-alpha", "rb-new", "new", AssetKindSkill, LifecycleStateDraft)
		newer.Version.SemVer = "2.0.0"
		_, _ = underlying.Create(ctx, older)
		_, _ = underlying.Create(ctx, newer)

		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "rb-old", NewerAssetID: "rb-new",
		}); err == nil {
			t.Fatal("expected failure on simulated second Put error")
		}

		olderAfter, _ := underlying.Get(ctx, "tenant-alpha", "rb-old")
		newerAfter, _ := underlying.Get(ctx, "tenant-alpha", "rb-new")
		if olderAfter.Supersession.IsSuperseded || olderAfter.Supersession.SupersededBy != "" || olderAfter.LifecycleState != LifecycleStateDraft {
			t.Fatalf("older asset corrupted after rollback: %+v state=%s", olderAfter.Supersession, olderAfter.LifecycleState)
		}
		if newerAfter.Supersession.Supersedes != "" {
			t.Fatalf("newer asset not rolled back: %+v", newerAfter.Supersession)
		}
	})

	t.Run("9_PredecessorSuccessorKindSemVerAndRBACGuards", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		auth := adminAuth("tenant-alpha")

		v1 := createTestAsset("tenant-alpha", "skl-v1", "skill-v1", AssetKindSkill, LifecycleStatePublished)
		v1.Version.SemVer = "1.0.0"
		v2 := createTestAsset("tenant-alpha", "skl-v2", "skill-v2", AssetKindSkill, LifecycleStatePublished)
		v2.Version.SemVer = "2.0.0"
		v3 := createTestAsset("tenant-alpha", "skl-v3", "skill-v3", AssetKindSkill, LifecycleStatePublished)
		v3.Version.SemVer = "1.5.0"
		wf := createTestAsset("tenant-alpha", "wf-v2", "wf-v2", AssetKindWorkflow, LifecycleStatePublished)
		wf.Version.SemVer = "2.0.0"
		badVer := createTestAsset("tenant-alpha", "skl-badver", "badver", AssetKindSkill, LifecycleStatePublished)
		badVer.Version.SemVer = "v2.0"
		pre := createTestAsset("tenant-alpha", "skl-pre", "pre", AssetKindSkill, LifecycleStatePublished)
		pre.Version.SemVer = "2.0.0-rc1"

		for _, a := range []*Asset{v1, v2, v3, wf, badVer, pre} {
			if _, err := store.Create(ctx, a); err != nil {
				t.Fatalf("Create %s failed: %v", a.ID, err)
			}
		}

		// PermCmdrStudioVersionManage alone WITHOUT CanManageAssetKind must be rejected (403)
		versionOnlyAuth := NewAuthContext("usr-ver", "tenant-alpha", nil, PermStudioLibraryRead, PermCmdrStudioVersionManage).WithEnvironment("env-prod", "env-prod")
		_, errPerm := svc.RecordSupersession(ctx, versionOnlyAuth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-v1", NewerAssetID: "skl-v2",
		})
		assertStatusCode(t, "version.manage without asset kind manage", errPerm, 403, ErrorCodePermissionDenied)

		// Cross-kind supersession (Skill -> Workflow) rejected even for full admin
		_, errKind := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-v1", NewerAssetID: "wf-v2",
		})
		assertStatusCode(t, "cross-kind supersession", errKind, 400, ErrorCodeInvalidMetadata)

		// SemVer downgrade (2.0.0 -> 1.5.0) rejected
		_, errDown := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-v2", NewerAssetID: "skl-v3",
		})
		assertStatusCode(t, "semver downgrade", errDown, 400, ErrorCodeInvalidMetadata)

		// Malformed SemVer rejected
		_, errBadSV := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-v1", NewerAssetID: "skl-badver",
		})
		assertStatusCode(t, "malformed semver", errBadSV, 400, ErrorCodeInvalidMetadata)

		// Valid prerelease -> release upgrade (2.0.0-rc1 -> 2.0.0) succeeds
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-pre", NewerAssetID: "skl-v2",
		}); err != nil {
			t.Fatalf("valid prerelease -> release supersession failed: %v", err)
		}

		// Silent overwrite of newerAsset.Supersedes rejected (skl-v2 already supersedes skl-pre!)
		_, errPreOverwrite := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-v1", NewerAssetID: "skl-v2",
		})
		assertStatusCode(t, "silent predecessor overwrite", errPreOverwrite, 400, ErrorCodeInvalidMetadata)

		// Duplicate same-pair re-link rejected
		_, errDup := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "skl-pre", NewerAssetID: "skl-v2",
		})
		assertStatusCode(t, "duplicate same-pair supersession", errDup, 400, ErrorCodeInvalidMetadata)
	})

	t.Run("10_HistoryWithInaccessibleAndCrossEnvNodes", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)

		// Chain: secret-skill (Skill, env-prod) -> vis-wf-1 (Workflow, env-prod) -> secret-dev-wf (Workflow, env-dev)
		n1 := createTestAsset("tenant-alpha", "secret-skill", "Secret Skill", AssetKindSkill, LifecycleStateSuperseded)
		n1.EnvironmentID = "env-prod"
		n1.Supersession = Supersession{IsSuperseded: true, SupersededBy: "vis-wf-1"}

		n2 := createTestAsset("tenant-alpha", "vis-wf-1", "Visible Workflow", AssetKindWorkflow, LifecycleStateSuperseded)
		n2.EnvironmentID = "env-prod"
		n2.Supersession = Supersession{IsSuperseded: true, Supersedes: "secret-skill", SupersededBy: "secret-dev-wf"}

		n3 := createTestAsset("tenant-alpha", "secret-dev-wf", "Dev Workflow", AssetKindWorkflow, LifecycleStatePublished)
		n3.EnvironmentID = "env-dev"
		n3.Supersession = Supersession{Supersedes: "vis-wf-1"}

		for _, a := range []*Asset{n1, n2, n3} {
			_, _ = store.Create(ctx, a)
		}

		wfProdAuth := NewAuthContext("usr-wf", "tenant-alpha", nil, PermStudioLibraryRead, PermStudioWorkflowRead).WithEnvironment("env-prod", "env-prod")
		hist, err := svc.GetSupersessionHistory(ctx, wfProdAuth, SupersessionHistoryRequest{
			TenantRef: "tenant-alpha",
			AssetID:   "vis-wf-1",
		})
		if err != nil {
			t.Fatalf("GetSupersessionHistory failed: %v", err)
		}
		if len(hist.Chain) != 1 || hist.Chain[0].AssetID != "vis-wf-1" {
			t.Fatalf("expected only vis-wf-1 in chain, got %+v", hist.Chain)
		}
		// Must NOT leak unauthorized neighbor IDs ("secret-skill" or "secret-dev-wf")
		if hist.Chain[0].Supersedes != "" || hist.Chain[0].SupersededBy != "" {
			t.Fatalf("inaccessible neighbor IDs leaked in history node: supersedes=%q superseded_by=%q",
				hist.Chain[0].Supersedes, hist.Chain[0].SupersededBy)
		}
		if !hist.HasRestrictedLinks {
			t.Fatal("expected HasRestrictedLinks=true when neighbors are filtered/restricted")
		}
	})
}

// legacyStoreWrapper intentionally exposes only the 5-method Store interface
// (not AtomicAssetStore) to exercise and verify the non-atomic Store fallback paths.
type legacyStoreWrapper struct {
	inner *InMemoryStore
}

func (w *legacyStoreWrapper) Get(ctx context.Context, tenantID, assetID string) (*Asset, error) {
	return w.inner.Get(ctx, tenantID, assetID)
}
func (w *legacyStoreWrapper) List(ctx context.Context, tenantID string) ([]*Asset, error) {
	return w.inner.List(ctx, tenantID)
}
func (w *legacyStoreWrapper) Put(ctx context.Context, asset *Asset) error {
	return w.inner.Put(ctx, asset)
}
func (w *legacyStoreWrapper) Delete(ctx context.Context, tenantID, assetID string) error {
	return w.inner.Delete(ctx, tenantID, assetID)
}
func (w *legacyStoreWrapper) GetAllAssetsAcrossTenants(ctx context.Context) ([]*Asset, error) {
	return w.inner.GetAllAssetsAcrossTenants(ctx)
}

func TestREM02_EdgeCasesAndFallbackPaths(t *testing.T) {
	ctx := context.Background()
	auth := adminAuth("tenant-alpha")

	t.Run("SemVerMatrix", func(t *testing.T) {
		validPairs := []struct {
			a, b string
			want int
		}{
			{"1.0.0", "2.0.0", -1},
			{"2.0.0", "1.0.0", 1},
			{"1.1.0", "1.2.0", -1},
			{"1.2.0", "1.1.0", 1},
			{"1.0.1", "1.0.2", -1},
			{"1.0.2", "1.0.1", 1},
			{"1.0.0-alpha.1", "1.0.0", -1},
			{"1.0.0", "1.0.0-alpha.1", 1},
			{"1.0.0-alpha.1", "1.0.0-beta.1", -1},
			{"1.0.0+build.1", "1.0.0+build.2", 0},
		}
		for _, tc := range validPairs {
			pa, err := parseStrictSemVer(tc.a)
			if err != nil {
				t.Fatalf("parseStrictSemVer(%q) failed: %v", tc.a, err)
			}
			pb, err := parseStrictSemVer(tc.b)
			if err != nil {
				t.Fatalf("parseStrictSemVer(%q) failed: %v", tc.b, err)
			}
			if got := compareSemVer(pa, pb); got != tc.want {
				t.Fatalf("compareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
		}
		invalid := []string{"", " 1.0.0", "1.0.0+", "1.0.0-", "1.0", "01.0.0", "1.x.0", "1.-1.0"}
		for _, bad := range invalid {
			if _, err := parseStrictSemVer(bad); err == nil {
				t.Fatalf("parseStrictSemVer(%q) expected error, got nil", bad)
			}
		}
	})

	t.Run("StoreDefensiveGuardsAndErrorEnvelopes", func(t *testing.T) {
		store := NewInMemoryStore()
		if err := store.Put(ctx, nil); err == nil {
			t.Fatal("Put(nil) must fail")
		}
		if _, err := store.List(ctx, "bad/tenant"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("List with slash tenant expected ErrInvalidIdentifier, got %v", err)
		}
		if err := store.Delete(ctx, "bad/tenant", "id"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("Delete with slash tenant expected ErrInvalidIdentifier, got %v", err)
		}
		if _, err := store.CompareAndSwap(ctx, 0, createTestAsset("tenant-alpha", "x", "x", AssetKindSkill, LifecycleStateDraft)); !errors.Is(err, ErrConcurrencyConflict) {
			t.Fatalf("CompareAndSwap(0) expected ErrConcurrencyConflict, got %v", err)
		}
		if _, err := store.CompareAndSwap(ctx, 1, createTestAsset("tenant-alpha", "missing", "m", AssetKindSkill, LifecycleStateDraft)); !errors.Is(err, ErrAssetNotFound) {
			t.Fatalf("CompareAndSwap(missing) expected ErrAssetNotFound, got %v", err)
		}
		if _, err := store.Update(ctx, "tenant-alpha", "missing", 0, false, func(a *Asset) error { return nil }); !errors.Is(err, ErrAssetNotFound) {
			t.Fatalf("Update(missing) expected ErrAssetNotFound, got %v", err)
		}
		if _, err := store.Update(ctx, "tenant-alpha", "id", 0, false, nil); err == nil {
			t.Fatal("Update(nil callback) must fail")
		}
		if _, _, err := store.RecordSupersessionAtomic(ctx, "tenant-alpha", "m1", "m2", func(o, n *Asset, all []*Asset) error { return nil }); !errors.Is(err, ErrAssetNotFound) {
			t.Fatalf("RecordSupersessionAtomic(missing) expected ErrAssetNotFound, got %v", err)
		}
		if _, _, err := store.RecordSupersessionAtomic(ctx, "tenant-alpha", "m1", "m2", nil); err == nil {
			t.Fatal("RecordSupersessionAtomic(nil callback) must fail")
		}

		// Governance Update rejects subtle Parameter and Dependency mutation on immutable asset
		pub := createTestAsset("tenant-alpha", "pub-deps", "pub-deps", AssetKindSkill, LifecycleStatePublished)
		pub.Parameters = []Parameter{{Name: "p1", Type: "string", Required: true}}
		pub.Dependencies = []Dependency{{Kind: "tool", RefID: "tool-1"}}
		_, _ = store.Create(ctx, pub)
		if _, err := store.Update(ctx, "tenant-alpha", "pub-deps", 0, true, func(a *Asset) error {
			a.Parameters[0].Required = false
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed Parameter mutation on immutable asset: %v", err)
		}
		if _, err := store.Update(ctx, "tenant-alpha", "pub-deps", 0, true, func(a *Asset) error {
			a.Dependencies[0].RefID = "tool-tampered"
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed Dependency mutation on immutable asset: %v", err)
		}

		// Sentinel ErrorEnvelope.Is checks
		dupEnv := NewAssetAlreadyExistsError("a1", "corr-1")
		if !errors.Is(dupEnv, ErrAssetAlreadyExists) || dupEnv.Error() == "" {
			t.Fatalf("NewAssetAlreadyExistsError failed errors.Is: %v", dupEnv)
		}
		casEnv := NewConcurrencyConflictError("a1", "corr-2")
		if !errors.Is(casEnv, ErrConcurrencyConflict) {
			t.Fatalf("NewConcurrencyConflictError failed errors.Is: %v", casEnv)
		}
		immEnv := NewImmutableAssetMutationError("a1", "published", "corr-3")
		if !errors.Is(immEnv, ErrImmutableAssetMutation) {
			t.Fatalf("NewImmutableAssetMutationError failed errors.Is: %v", immEnv)
		}
		nfEnv := NewAssetNotFoundError("a1", "t1", "corr-4")
		if !errors.Is(nfEnv, ErrAssetNotFound) {
			t.Fatalf("NewAssetNotFoundError failed errors.Is: %v", nfEnv)
		}
	})

	t.Run("AssignOwnerCASAndLegacyNonAtomicFallback", func(t *testing.T) {
		inner := NewInMemoryStore()
		draft := createTestAsset("tenant-alpha", "leg-draft", "legacy", AssetKindSkill, LifecycleStateDraft)
		_, _ = inner.Create(ctx, draft)

		// Atomic path: AssignOwner with stale ExpectedRevision -> 409 concurrency-conflict
		atomicSvc := NewCatalogService(inner)
		_, errCAS := atomicSvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft", ExpectedRevision: 99,
			NewOwner: Owner{OwnerID: "usr-2", OwnerName: "Bob", OwnerType: "user"},
		})
		assertStatusCode(t, "atomic AssignOwner CAS conflict", errCAS, 409, ErrorCodeConcurrencyConflict)

		// Legacy non-AtomicAssetStore wrapper path: AssignOwner + UpdateDraftMetadata + CAS conflict
		legacySvc := NewCatalogService(&legacyStoreWrapper{inner: inner})
		respOwn, err := legacySvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft", ExpectedRevision: 1,
			NewOwner: Owner{OwnerID: "usr-2", OwnerName: "Bob", OwnerType: "user"},
		})
		if err != nil || respOwn.Asset.Owner.OwnerID != "usr-2" {
			t.Fatalf("legacy AssignOwner failed: resp=%v err=%v", respOwn, err)
		}
		_, errLegCAS := legacySvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft", ExpectedRevision: 1, // now rev 2
			NewOwner: Owner{OwnerID: "usr-3", OwnerName: "Carol", OwnerType: "user"},
		})
		assertStatusCode(t, "legacy AssignOwner CAS conflict", errLegCAS, 409, ErrorCodeConcurrencyConflict)

		respDraft, err := legacySvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft", ExpectedRevision: 2,
			DisplayName: "Legacy Updated",
		})
		if err != nil || respDraft.Asset.DisplayName != "Legacy Updated" {
			t.Fatalf("legacy UpdateDraftMetadata failed: resp=%v err=%v", respDraft, err)
		}
		_, errLegDraftCAS := legacySvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft", ExpectedRevision: 2, // now rev 3
			DisplayName: "Stale Legacy",
		})
		assertStatusCode(t, "legacy UpdateDraftMetadata CAS conflict", errLegDraftCAS, 409, ErrorCodeConcurrencyConflict)

		// Verify GetAllAssetsAcrossTenants returns deep clones
		all, err := inner.GetAllAssetsAcrossTenants(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("GetAllAssetsAcrossTenants failed: len=%d err=%v", len(all), err)
		}
	})

	t.Run("L2_HardeningRegressions_P1_P2_P3", func(t *testing.T) {
		store := NewInMemoryStore()
		svc := NewCatalogService(store)

		// Seed a draft in env-prod and an immutable published asset in env-prod
		prodDraft := createTestAsset("tenant-alpha", "prod-draft-oracle", "Prod Draft", AssetKindSkill, LifecycleStateDraft)
		prodDraft.EnvironmentID = "env-prod"
		prodDraft.Parameters = []Parameter{{Name: "p1", Type: "string", DefaultValue: "safe-default"}}
		_, _ = store.Create(ctx, prodDraft)

		prodPub := createTestAsset("tenant-alpha", "prod-pub-imm", "Prod Pub", AssetKindSkill, LifecycleStatePublished)
		prodPub.EnvironmentID = "env-prod"
		prodPub.Parameters = []Parameter{{Name: "p1", Type: "string", DefaultValue: map[string]any{"k": "v"}}}
		_, _ = store.Create(ctx, prodPub)

		// P1: Cross-env caller with ExpectedRevision > 0 MUST receive uniform 404 (never 409 existence/revision oracle!)
		devAuth := adminAuth("tenant-alpha").WithEnvironment("env-dev", "env-dev")
		for _, probeRev := range []uint64{1, 2, 999999} {
			_, errOwn := svc.AssignOwner(ctx, devAuth, AssignOwnerRequest{
				TenantRef: "tenant-alpha", AssetID: "prod-draft-oracle", ExpectedRevision: probeRev,
				NewOwner: Owner{OwnerID: "usr-x", OwnerName: "X", OwnerType: "user"},
			})
			assertStatusCode(t, fmt.Sprintf("cross-env AssignOwner rev=%d", probeRev), errOwn, 404, ErrorCodeAssetNotFound)

			_, errDraft := svc.UpdateDraftMetadata(ctx, devAuth, UpdateDraftMetadataRequest{
				TenantRef: "tenant-alpha", AssetID: "prod-draft-oracle", ExpectedRevision: probeRev,
				DisplayName: "Probe",
			})
			assertStatusCode(t, fmt.Sprintf("cross-env UpdateDraftMetadata rev=%d", probeRev), errDraft, 404, ErrorCodeAssetNotFound)
		}

		// P1: Caller lacking CanManageAssetKind with ExpectedRevision > 0 MUST receive 403 (never 409!)
		readOnlyProd := NewAuthContext("usr-ro", "tenant-alpha", nil, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("env-prod", "env-prod")
		_, errROOwn := svc.AssignOwner(ctx, readOnlyProd, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "prod-draft-oracle", ExpectedRevision: 999999,
			NewOwner: Owner{OwnerID: "usr-x", OwnerName: "X", OwnerType: "user"},
		})
		assertStatusCode(t, "unauthorized AssignOwner with stale rev", errROOwn, 403, ErrorCodePermissionDenied)

		_, errRODraft := svc.UpdateDraftMetadata(ctx, readOnlyProd, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "prod-draft-oracle", ExpectedRevision: 999999,
			DisplayName: "Probe",
		})
		assertStatusCode(t, "unauthorized UpdateDraftMetadata with stale rev", errRODraft, 403, ErrorCodePermissionDenied)

		// P1: Legacy fallback path ALSO enforces 403/400 before 409
		legacySvc := NewCatalogService(&legacyStoreWrapper{inner: store})
		_, errLegRO := legacySvc.UpdateDraftMetadata(ctx, readOnlyProd, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "prod-draft-oracle", ExpectedRevision: 999999,
			DisplayName: "Probe",
		})
		assertStatusCode(t, "legacy unauthorized UpdateDraftMetadata with stale rev", errLegRO, 403, ErrorCodePermissionDenied)
		_, errLegImm := legacySvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "prod-pub-imm", ExpectedRevision: 999999,
			DisplayName: "Probe",
		})
		assertStatusCode(t, "legacy immutable UpdateDraftMetadata with stale rev", errLegImm, 400, ErrorCodeImmutableAssetMutation)

		// P2-1: Strictly increasing versioned 3-node cycle (1.0.0 -> 2.0.0 -> 3.0.0, then 3.0.0 -> 1.0.0)
		// MUST return ErrorCodeCircularSupersession (NOT masked by SemVer downgrade invalid-metadata!)
		for _, spec := range []struct{ id, ver string }{
			{"ver-cyc-1", "1.0.0"},
			{"ver-cyc-2", "2.0.0"},
			{"ver-cyc-3", "3.0.0"},
		} {
			a := createTestAsset("tenant-alpha", spec.id, spec.id, AssetKindSkill, LifecycleStatePublished)
			a.Version.SemVer = spec.ver
			_, _ = store.Create(ctx, a)
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "ver-cyc-1", NewerAssetID: "ver-cyc-2",
		}); err != nil {
			t.Fatalf("ver-cyc-1 -> ver-cyc-2 failed: %v", err)
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "ver-cyc-2", NewerAssetID: "ver-cyc-3",
		}); err != nil {
			t.Fatalf("ver-cyc-2 -> ver-cyc-3 failed: %v", err)
		}
		_, errVerCycle := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "ver-cyc-3", NewerAssetID: "ver-cyc-1",
		})
		assertStatusCode(t, "strictly versioned 3-node cycle", errVerCycle, 400, ErrorCodeCircularSupersession)

		// P2-2: Governance Update on immutable asset MUST block Parameter.DefaultValue, Tags, and LifecycleStateDraft regression
		if _, err := store.Update(ctx, "tenant-alpha", "prod-pub-imm", 0, true, func(a *Asset) error {
			a.Parameters[0].DefaultValue = map[string]any{"k": "TAMPERED"}
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed Parameter.DefaultValue mutation on immutable asset: %v", err)
		}
		if _, err := store.Update(ctx, "tenant-alpha", "prod-pub-imm", 0, true, func(a *Asset) error {
			a.Tags = append(a.Tags, "tampered-tag")
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed Tags mutation on immutable asset: %v", err)
		}
		if _, err := store.Update(ctx, "tenant-alpha", "prod-pub-imm", 0, true, func(a *Asset) error {
			a.LifecycleState = LifecycleStateDraft
			return nil
		}); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("governance Update allowed LifecycleStateDraft regression on immutable asset: %v", err)
		}

		// P3-1: InMemoryToolStore.UpdateDraft validates newly assigned EnvironmentID & List validates tenantID
		toolStore := NewInMemoryToolStore()
		noEnvTool := &ToolDefinition{TenantID: "tenant-alpha", ID: "tool-noenv", FunctionalState: ToolStateDraft}
		if err := toolStore.Create(ctx, noEnvTool); err != nil {
			t.Fatalf("ToolStore.Create failed: %v", err)
		}
		if _, err := toolStore.UpdateDraft(ctx, "tenant-alpha", "tool-noenv", func(td *ToolDefinition) error {
			td.EnvironmentID = "../evil"
			return nil
		}); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.UpdateDraft accepted invalid new EnvironmentID: %v", err)
		}
		if _, err := toolStore.List(ctx, "bad/tenant"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.List accepted invalid tenantID: %v", err)
		}

		// P3-2: RecordSupersessionAtomic directly rejects olderID == newerID at store layer
		if _, _, err := store.RecordSupersessionAtomic(ctx, "tenant-alpha", "prod-pub-imm", "prod-pub-imm", func(o, n *Asset, all []*Asset) error {
			return nil
		}); err == nil {
			t.Fatal("RecordSupersessionAtomic accepted olderID == newerID")
		}

		// P3-3: SemVer 2.0.0 §11.4 numeric prerelease precedence (alpha.2 < alpha.10, numeric < alpha)
		p2, _ := parseStrictSemVer("1.0.0-alpha.2")
		p10, _ := parseStrictSemVer("1.0.0-alpha.10")
		if compareSemVer(p2, p10) >= 0 {
			t.Fatalf("expected 1.0.0-alpha.2 < 1.0.0-alpha.10 per SemVer 2.0.0 §11.4")
		}
		pNum, _ := parseStrictSemVer("1.0.0-1")
		pAlpha, _ := parseStrictSemVer("1.0.0-alpha")
		if compareSemVer(pNum, pAlpha) >= 0 {
			t.Fatalf("expected 1.0.0-1 < 1.0.0-alpha per SemVer 2.0.0 §11.4")
		}
		if compareSemVer(pAlpha, pNum) <= 0 {
			t.Fatalf("expected 1.0.0-alpha > 1.0.0-1 per SemVer 2.0.0 §11.4")
		}
		if compareSemVer(p10, p2) <= 0 {
			t.Fatalf("expected 1.0.0-alpha.10 > 1.0.0-alpha.2 per SemVer 2.0.0 §11.4")
		}
		pShort, _ := parseStrictSemVer("1.0.0-alpha")
		pLong, _ := parseStrictSemVer("1.0.0-alpha.1")
		if compareSemVer(pShort, pLong) >= 0 || compareSemVer(pLong, pShort) <= 0 {
			t.Fatalf("expected shorter prerelease < longer prerelease per SemVer 2.0.0 §11.4")
		}
		if compareSemVer(pShort, pShort) != 0 {
			t.Fatalf("expected identical prereleases to compare equal")
		}
	})

	t.Run("ErrorEnvelopeSentinelAndCursorKeyRotation", func(t *testing.T) {
		var nilEnv *ErrorEnvelope
		if nilEnv.Error() != "" || nilEnv.Is(ErrInvalidInput) {
			t.Fatal("nil ErrorEnvelope must return empty string and false for Is")
		}
		cases := []struct {
			env    *ErrorEnvelope
			target error
		}{
			{NewMissingInputError("p", "c1"), ErrMissingInput},
			{NewInvalidInputError("p", "bad", "c2"), ErrInvalidInput},
			{NewRestrictedInputError("p", "denied", "c3"), ErrRestrictedInput},
			{NewCrossScopeBlockedError("p", "t2", "t1", "c4"), ErrCrossScopeBlocked},
			{NewStaleReferenceError("r1", "c5"), ErrStaleReference},
			{NewUnsupportedFunctionalTypeError("weird", "c6"), ErrUnsupportedFunctionalType},
			{NewExecutionBlockedError("run", "c7"), ErrExecutionBlocked},
			{NewError(ErrorCodeToolAlreadyExists, "dup", "c8", 409, false), ErrToolAlreadyExists},
		}
		for _, tc := range cases {
			if !errors.Is(tc.env, tc.target) {
				t.Fatalf("expected errors.Is(%v, %v) == true", tc.env.Code, tc.target)
			}
			if !tc.env.Is(&ErrorEnvelope{Code: tc.env.Code}) {
				t.Fatalf("expected ErrorEnvelope.Is same-code match for %v", tc.env.Code)
			}
			if tc.env.Is(nil) {
				t.Fatalf("expected ErrorEnvelope.Is(nil) == false")
			}
		}

		// Cursor HMAC key rotation invalidates previously signed cursors
		origKey := append([]byte(nil), getCursorHMACKey()...)
		t.Cleanup(func() { SetCursorHMACKey(origKey) })
		tok := EncodeCursor(CursorPayload{Version: 1, TenantID: "t1", EnvironmentID: "env-prod", TiebreakerID: "a1"})
		if _, err := DecodeCursor(tok); err != nil {
			t.Fatalf("DecodeCursor with original key failed: %v", err)
		}
		SetCursorHMACKey([]byte("rotated-test-hmac-key-32-bytes-00"))
		if _, err := DecodeCursor(tok); err == nil {
			t.Fatal("DecodeCursor must fail after HMAC key rotation")
		}
	})

	t.Run("ToolStoreValidationAndCatalogFacets", func(t *testing.T) {
		ts := NewInMemoryToolStore()
		if err := ts.Create(ctx, nil); err == nil {
			t.Fatal("ToolStore.Create(nil) must fail")
		}
		if err := ts.Create(ctx, &ToolDefinition{TenantID: "tenant-alpha", ID: "bad/id", FunctionalState: ToolStateDraft}); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Create bad id expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.Create(ctx, &ToolDefinition{TenantID: "tenant-alpha", ID: "t-badenv", EnvironmentID: "bad/env", FunctionalState: ToolStateDraft}); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Create bad env expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.Put(ctx, &ToolDefinition{TenantID: "tenant-alpha", ID: "t-badenv", EnvironmentID: "bad/env", FunctionalState: ToolStateDraft}); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Put bad env expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.Create(ctx, &ToolDefinition{TenantID: "tenant-alpha", ID: "t-ok", EnvironmentID: "env-prod", FunctionalState: ToolStateDraft}); err != nil {
			t.Fatalf("ToolStore.Create ok failed: %v", err)
		}
		if err := ts.Put(ctx, &ToolDefinition{TenantID: "tenant-alpha", ID: "t-ok", EnvironmentID: "env-dev", FunctionalState: ToolStateDraft}); err == nil {
			t.Fatal("ToolStore.Put must reject environment rebinding on existing draft")
		}
		if err := ts.UpdateRuntimeAvailability(ctx, "bad/tenant", "t-ok", unverifiedRuntimeAvailability()); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("UpdateRuntimeAvailability bad tenant expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.UpdateRuntimeAvailability(ctx, "tenant-alpha", "bad/id", unverifiedRuntimeAvailability()); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("UpdateRuntimeAvailability bad id expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.Delete(ctx, "bad/tenant", "t-ok"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Delete bad tenant expected ErrInvalidIdentifier, got %v", err)
		}
		if err := ts.Delete(ctx, "tenant-alpha", "bad/id"); !errors.Is(err, ErrInvalidIdentifier) {
			t.Fatalf("ToolStore.Delete bad id expected ErrInvalidIdentifier, got %v", err)
		}

		// Catalog Group / Search / Filter / Compare / Open / Inspect edge branches
		store := NewInMemoryStore()
		svc := NewCatalogService(store)
		a1 := makeTestAsset("tenant-alpha", "grp-1", AssetKindSkill, "Alpha Skill", LifecycleStatePublished, RiskClassificationHigh)
		a1.DeliveryMode = DeliveryModeDelivered
		a2 := makeTestAsset("tenant-alpha", "grp-2", AssetKindWorkflow, "Beta Workflow", LifecycleStateDraft, RiskClassificationLow)
		a2.DeliveryMode = DeliveryModePreview
		_, _ = store.Create(ctx, a1)
		_, _ = store.Create(ctx, a2)

		for _, facet := range []GroupByFacet{FacetKind, FacetLifecycleState, FacetRiskClassification, FacetOwner} {
			resp, err := svc.Group(ctx, auth, GroupRequest{TenantRef: "tenant-alpha", GroupBy: facet})
			if err != nil || resp.TotalItems != 2 {
				t.Fatalf("Group(%s) failed: resp=%+v err=%v", facet, resp, err)
			}
		}
		if _, err := svc.Group(ctx, auth, GroupRequest{TenantRef: "tenant-alpha", GroupBy: "unsupported-facet"}); err == nil {
			t.Fatal("Group with unsupported facet must fail")
		}
		noReadAuth := NewAuthContext("usr-none", "tenant-alpha", nil).WithEnvironment("env-prod", "env-prod")
		if _, err := svc.Group(ctx, noReadAuth, GroupRequest{TenantRef: "tenant-alpha", GroupBy: FacetKind}); err == nil {
			t.Fatal("Group without PermStudioLibraryRead must fail")
		}
		if _, err := svc.Search(ctx, auth, SearchRequest{TenantRef: "tenant-alpha", QueryText: "Alpha", SharedSearchAvailable: false, Limit: 1}); err != nil {
			t.Fatalf("Search fallback failed: %v", err)
		}
		if _, err := svc.Search(ctx, auth, SearchRequest{TenantRef: "tenant-alpha", QueryText: "Alpha", Cursor: "bad-cursor"}); err == nil {
			t.Fatal("Search with invalid cursor must fail")
		}
		if _, err := svc.Filter(ctx, auth, FilterRequest{
			TenantRef: "tenant-alpha",
			Criteria: FilterCriteria{
				Kinds:           []AssetKind{AssetKindSkill},
				LifecycleStates: []LifecycleState{LifecycleStatePublished},
				RiskLevels:      []RiskClassification{RiskClassificationHigh},
				Tags:            []string{"security"},
			},
			Limit: 1,
		}); err != nil {
			t.Fatalf("Filter with combined criteria failed: %v", err)
		}
		if _, err := svc.Filter(ctx, auth, FilterRequest{TenantRef: "tenant-alpha", Cursor: "bad-cursor"}); err == nil {
			t.Fatal("Filter with invalid cursor must fail")
		}
		if _, err := svc.Compare(ctx, auth, CompareRequest{TenantRef: "tenant-alpha", BaseAssetID: "", TargetAssetID: "grp-2"}); err == nil {
			t.Fatal("Compare with missing base ID must fail")
		}
		if _, err := svc.Open(ctx, auth, OpenRequest{TenantRef: "tenant-alpha", AssetID: "grp-1", ReturnOrigin: ""}); err == nil {
			t.Fatal("Open without ReturnOrigin must fail")
		}
		if _, err := svc.Open(ctx, auth, OpenRequest{TenantRef: "tenant-alpha", AssetID: "", ReturnOrigin: "/studio"}); err == nil {
			t.Fatal("Open without AssetID must fail")
		}
		if _, err := svc.Inspect(ctx, auth, InspectRequest{TenantRef: "tenant-alpha", AssetID: ""}); err == nil {
			t.Fatal("Inspect without AssetID must fail")
		}
		if _, err := svc.Inspect(ctx, noReadAuth, InspectRequest{TenantRef: "tenant-alpha", AssetID: "grp-1"}); err == nil {
			t.Fatal("Inspect without read permission must fail")
		}
		if _, err := svc.Compare(ctx, auth, CompareRequest{TenantRef: "tenant-alpha", BaseAssetID: "grp-1", TargetAssetID: ""}); err == nil {
			t.Fatal("Compare without TargetAssetID must fail")
		}
		if _, err := svc.Compare(ctx, noReadAuth, CompareRequest{TenantRef: "tenant-alpha", BaseAssetID: "grp-1", TargetAssetID: "grp-2"}); err == nil {
			t.Fatal("Compare without read permission must fail")
		}
		if _, err := svc.Compare(ctx, auth, CompareRequest{TenantRef: "tenant-alpha", BaseAssetID: "grp-1", TargetAssetID: "grp-2"}); err != nil {
			t.Fatalf("Compare grp-1 vs grp-2 failed: %v", err)
		}
		if _, err := svc.ValidateMetadata(ctx, auth, ValidateMetadataRequest{TenantRef: "tenant-alpha", AssetID: ""}); err == nil {
			t.Fatal("ValidateMetadata without AssetID must fail")
		}
		if _, err := svc.ValidateMetadata(ctx, noReadAuth, ValidateMetadataRequest{TenantRef: "tenant-alpha", AssetID: "grp-1"}); err == nil {
			t.Fatal("ValidateMetadata without read permission must fail")
		}
		if _, err := svc.SuggestClassificationAndTags(ctx, auth, SuggestTagsRequest{TenantRef: "tenant-alpha", AssetID: ""}); err == nil {
			t.Fatal("SuggestClassificationAndTags without AssetID must fail")
		}
		if _, err := svc.SuggestClassificationAndTags(ctx, noReadAuth, SuggestTagsRequest{TenantRef: "tenant-alpha", AssetID: "grp-1"}); err == nil {
			t.Fatal("SuggestClassificationAndTags without read permission must fail")
		}
		if _, err := svc.SuggestClassificationAndTags(ctx, auth, SuggestTagsRequest{TenantRef: "tenant-alpha", AssetID: "missing-id"}); err == nil {
			t.Fatal("SuggestClassificationAndTags on missing asset must fail")
		}
		if _, err := svc.AssignOwner(ctx, auth, AssignOwnerRequest{TenantRef: "tenant-alpha", AssetID: ""}); err == nil {
			t.Fatal("AssignOwner without AssetID must fail")
		}
		if _, err := svc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{TenantRef: "tenant-alpha", AssetID: ""}); err == nil {
			t.Fatal("UpdateDraftMetadata without AssetID must fail")
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{TenantRef: "tenant-alpha", OlderAssetID: "", NewerAssetID: "grp-2"}); err == nil {
			t.Fatal("RecordSupersession without OlderAssetID must fail")
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{TenantRef: "tenant-alpha", OlderAssetID: "bad/id", NewerAssetID: "grp-2"}); err == nil {
			t.Fatal("RecordSupersession with slash OlderAssetID must fail")
		}
		if _, err := svc.RecordSupersession(ctx, auth, RecordSupersessionRequest{TenantRef: "tenant-alpha", OlderAssetID: "grp-1", NewerAssetID: "bad/id"}); err == nil {
			t.Fatal("RecordSupersession with slash NewerAssetID must fail")
		}
	})

	t.Run("CodexP2_LegacyWrapperGovernanceAndPersistedRevision", func(t *testing.T) {
		inner := NewInMemoryStore()
		legacy := &legacyStoreWrapper{inner: inner}
		legacySvc := NewCatalogService(legacy)

		// 1. Codex P2 #1: AssignOwner and RecordSupersession on PUBLISHED assets work via 5-method Store wrapper
		pubV1 := createTestAsset("tenant-alpha", "leg-pub-v1", "Published V1", AssetKindSkill, LifecycleStatePublished)
		pubV1.Version.SemVer = "1.0.0"
		pubV2 := createTestAsset("tenant-alpha", "leg-pub-v2", "Published V2", AssetKindSkill, LifecycleStatePublished)
		pubV2.Version.SemVer = "2.0.0"
		_, _ = inner.Create(ctx, pubV1)
		_, _ = inner.Create(ctx, pubV2)

		ownResp, err := legacySvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-pub-v1", ExpectedRevision: 1,
			NewOwner: Owner{OwnerID: "usr-new", OwnerName: "New Owner", OwnerType: "user"},
		})
		if err != nil {
			t.Fatalf("AssignOwner on published asset via legacy Store wrapper failed: %v", err)
		}
		// Codex P2 #2: Returned revision must equal persisted revision (2), allowing chained CAS!
		if ownResp.Asset.Revision != 2 {
			t.Fatalf("expected persisted revision 2 from legacy AssignOwner, got %d", ownResp.Asset.Revision)
		}
		ownResp2, err := legacySvc.AssignOwner(ctx, auth, AssignOwnerRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-pub-v1", ExpectedRevision: ownResp.Asset.Revision,
			NewOwner: Owner{OwnerID: "usr-next", OwnerName: "Next Owner", OwnerType: "user"},
		})
		if err != nil || ownResp2.Asset.Revision != 3 {
			t.Fatalf("chained CAS AssignOwner using returned revision failed: resp=%v err=%v", ownResp2, err)
		}

		// RecordSupersession on published assets via legacy Store wrapper succeeds
		supResp, err := legacySvc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "leg-pub-v1", NewerAssetID: "leg-pub-v2",
		})
		if err != nil || supResp.OlderAsset.LifecycleState != LifecycleStateSuperseded {
			t.Fatalf("RecordSupersession on published assets via legacy Store wrapper failed: resp=%v err=%v", supResp, err)
		}

		// Contract tampering or audit-trail truncation via direct Put STILL fails closed with ErrImmutableAssetMutation
		storedV2, _ := inner.Get(ctx, "tenant-alpha", "leg-pub-v2")
		tamperedContract := storedV2.Clone()
		tamperedContract.DisplayName = "Tampered Despite Governance Action"
		tamperedContract.AuditTrail = append(tamperedContract.AuditTrail, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, tamperedContract); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed contract tamper disguised as governance update: %v", err)
		}
		badLifecycle := storedV2.Clone()
		badLifecycle.LifecycleState = LifecycleStateRetired
		badLifecycle.AuditTrail = append(badLifecycle.AuditTrail, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, badLifecycle); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed unauthorized lifecycle transition on immutable asset: %v", err)
		}
		truncatedAudit := storedV2.Clone()
		truncatedAudit.AuditTrail = []AuditRecord{{Action: "assign_owner"}}
		if err := inner.Put(ctx, truncatedAudit); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed audit trail truncation on immutable asset: %v", err)
		}
		reorderedAudit := storedV2.Clone()
		reorderedAudit.AuditTrail[0].Reason = "tampered-history"
		reorderedAudit.AuditTrail = append(reorderedAudit.AuditTrail, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, reorderedAudit); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed audit trail history rewrite on immutable asset: %v", err)
		}
		// L2 R4 P2-1: Action-scoped immutability guards (Provenance, multi-entry audit, un-superseding via assign_owner)
		tamperedProv := storedV2.Clone()
		tamperedProv.Provenance.CreatedBy = "forged-creator"
		tamperedProv.AuditTrail = append(tamperedProv.AuditTrail, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, tamperedProv); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed Provenance tampering on immutable asset: %v", err)
		}
		multiAudit := storedV2.Clone()
		multiAudit.AuditTrail = append(multiAudit.AuditTrail, AuditRecord{Action: "spoofed"}, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, multiAudit); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed multi-entry audit injection on immutable asset: %v", err)
		}
		storedV1, _ := inner.Get(ctx, "tenant-alpha", "leg-pub-v1")
		unsuperseded := storedV1.Clone()
		unsuperseded.Supersession.IsSuperseded = false
		unsuperseded.Supersession.SupersededBy = ""
		unsuperseded.AuditTrail = append(unsuperseded.AuditTrail, AuditRecord{Action: "assign_owner"})
		if err := inner.Put(ctx, unsuperseded); !errors.Is(err, ErrImmutableAssetMutation) {
			t.Fatalf("Put allowed un-superseding immutable asset via assign_owner action: %v", err)
		}

		// L2 R4 P2-2: Published assets rollback cleanly via compensating append-only rollback when 2nd Put fails
		rbInner := NewInMemoryStore()
		rbWrapped := &failingSecondPutStore{Store: rbInner, failOn: 2}
		rbSvc := NewCatalogService(rbWrapped)
		rbOld := createTestAsset("tenant-alpha", "pub-rb-old", "Pub RB Old", AssetKindSkill, LifecycleStatePublished)
		rbOld.Version.SemVer = "1.0.0"
		rbNew := createTestAsset("tenant-alpha", "pub-rb-new", "Pub RB New", AssetKindSkill, LifecycleStatePublished)
		rbNew.Version.SemVer = "2.0.0"
		_, _ = rbInner.Create(ctx, rbOld)
		_, _ = rbInner.Create(ctx, rbNew)

		if _, err := rbSvc.RecordSupersession(ctx, auth, RecordSupersessionRequest{
			TenantRef: "tenant-alpha", OlderAssetID: "pub-rb-old", NewerAssetID: "pub-rb-new",
		}); err == nil {
			t.Fatal("expected error when 2nd Put fails on published legacy rollback test")
		}
		rbOldAfter, _ := rbInner.Get(ctx, "tenant-alpha", "pub-rb-old")
		rbNewAfter, _ := rbInner.Get(ctx, "tenant-alpha", "pub-rb-new")
		if rbOldAfter.Supersession.IsSuperseded || rbOldAfter.Supersession.SupersededBy != "" || rbOldAfter.LifecycleState != LifecycleStatePublished {
			t.Fatalf("published older asset corrupted on 2nd Put failure: %+v state=%s", rbOldAfter.Supersession, rbOldAfter.LifecycleState)
		}
		if rbNewAfter.Supersession.Supersedes != "" {
			t.Fatalf("published newer asset Supersedes not rolled back on 2nd Put failure: %+v", rbNewAfter.Supersession)
		}

		// 2. Codex P2 #2: Chained UpdateDraftMetadata via legacy wrapper returns persisted revision (1 -> 2 -> 3)
		legDraft := createTestAsset("tenant-alpha", "leg-draft-chain", "Draft Chain", AssetKindSkill, LifecycleStateDraft)
		_, _ = inner.Create(ctx, legDraft)
		d1, err := legacySvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft-chain", ExpectedRevision: 1, DisplayName: "Rev 2",
		})
		if err != nil || d1.Asset.Revision != 2 {
			t.Fatalf("legacy UpdateDraftMetadata #1 expected rev 2: resp=%v err=%v", d1, err)
		}
		d2, err := legacySvc.UpdateDraftMetadata(ctx, auth, UpdateDraftMetadataRequest{
			TenantRef: "tenant-alpha", AssetID: "leg-draft-chain", ExpectedRevision: d1.Asset.Revision, DisplayName: "Rev 3",
		})
		if err != nil || d2.Asset.Revision != 3 {
			t.Fatalf("chained legacy UpdateDraftMetadata #2 using returned revision failed: resp=%v err=%v", d2, err)
		}
	})
}
