package savedqueryassets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventsearch "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

func TestLot3_INV_C10_FileSavedQueryAssetStoreMultiInstanceAndGraphCorruption(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 17, 45, 0, 0, time.UTC)
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "multi-sqa.json")

	s1, err := NewFileSavedQueryAssetStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewFileSavedQueryAssetStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	mkAsset := func(id string) *SavedQueryAssetRecord {
		return &SavedQueryAssetRecord{
			AssetID: id, TenantRef: "tenant-a", EnvironmentRef: "env-prod",
			AssetKind: AssetSavedSearch, Name: "Query " + id,
			QueryRef: "qref-" + id, QueryVersion: "qv-1", QueryText: "severity=high",
			AuthorRef: "analyst-1", LifecycleState: LifecycleDraft, ValidationState: ValidationValidated,
			SharingScope: SharePersonal, RequiredSourceIDs: []string{"siem-edr"},
			RequiredFieldsBySource: map[string][]string{"siem-edr": {"host"}},
			Revision:               1, CreatedAt: now, UpdatedAt: now,
		}
	}

	// 1. Two independent instances concurrently creating assets -> zero lost writes!
	var wg sync.WaitGroup
	errCh := make(chan error, 10)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			if e := s1.Create(ctx, mkAsset(fmt.Sprintf("sqa-a-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			if e := s2.Create(ctx, mkAsset(fmt.Sprintf("sqa-b-%02d", idx))); e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("FileSavedQueryAssetStore multi-instance Create failed: %v", e)
	}
	if list, err := s1.List(ctx, "tenant-a"); err != nil || len(list) != 8 {
		t.Fatalf("FileSavedQueryAssetStore lost writes: len=%d err=%v", len(list), err)
	}
	// Cross-instance visibility on Get, GetVersion, ListVersions, AppendExecutionLink, ListExecutionLinks, RegisterNewVersion, RecordSupersessionAtomic!
	a0, err := s2.Get(ctx, "tenant-a", "sqa-a-00")
	if err != nil {
		t.Fatal(err)
	}
	v2 := a0.Clone()
	v2.QueryVersion = "qv-2"
	v2.Revision = 2
	v2.UpdatedAt = now.Add(time.Second)
	if err := s2.RegisterNewVersion(ctx, 1, v2); err != nil {
		t.Fatal(err)
	}
	if gotV2, err := s1.GetVersion(ctx, "tenant-a", "sqa-a-00", "qv-2"); err != nil || gotV2.QueryVersion != "qv-2" {
		t.Fatalf("cross-instance GetVersion failed: %#v err=%v", gotV2, err)
	}
	if vers, err := s1.ListVersions(ctx, "tenant-a", "sqa-a-00"); err != nil || len(vers) != 2 {
		t.Fatalf("cross-instance ListVersions failed: len=%d err=%v", len(vers), err)
	}
	if err := s1.AppendExecutionLink(ctx, "tenant-a", "sqa-a-00", ExecutionRunLink{
		JobID: "job-1", RunID: "run-1", EnvironmentRef: "env-prod", QueryVersion: "qv-2",
		ActorRef: "analyst-1", ExecutedAt: now.Add(2 * time.Second), State: eventsearch.JobCompleted, CorrelationID: "corr-1",
	}); err != nil {
		t.Fatal(err)
	}
	if links, err := s2.ListExecutionLinks(ctx, "tenant-a", "sqa-a-00"); err != nil || len(links) != 1 {
		t.Fatalf("cross-instance ListExecutionLinks failed: len=%d err=%v", len(links), err)
	}
	if _, _, err := s1.RecordSupersessionAtomic(ctx, "tenant-a", "sqa-a-01", "sqa-a-02", func(older, newer *SavedQueryAssetRecord) error {
		older.LifecycleState = LifecycleSuperseded
		older.SupersededByAssetRef = newer.AssetID
		older.Revision++
		newer.SupersedesAssetRef = older.AssetID
		newer.Revision++
		return nil
	}); err != nil {
		t.Fatalf("cross-instance RecordSupersessionAtomic failed: %v", err)
	}

	// Competing CAS across instances on sqa-b-00 -> 1 winner, 1 conflict!
	b0, err := s1.Get(ctx, "tenant-a", "sqa-b-00")
	if err != nil {
		t.Fatal(err)
	}
	var wins, conflicts int32
	var wgCAS sync.WaitGroup
	for idx, st := range []*FileSavedQueryAssetStore{s1, s2} {
		wgCAS.Add(1)
		go func(i int, target *FileSavedQueryAssetStore) {
			defer wgCAS.Done()
			next := b0.Clone()
			next.Revision = 2
			next.Name = fmt.Sprintf("updated-%d", i)
			next.UpdatedAt = now.Add(time.Second)
			e := target.CompareAndSwap(ctx, 1, next)
			if e == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(e, ErrAssetStoreConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected sqa CAS error: %v", e)
			}
		}(idx, st)
	}
	wgCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("FileSavedQueryAssetStore competing CAS: wins=%d conflicts=%d", wins, conflicts)
	}

	// 2. INV-C10 Controlled corruption tests on reload: orphan version, broken supersession link, cyclic supersession, orphan run version!
	tEnd := now.Format(time.RFC3339)
	assetJSON := func(id, qref, qver, supBy, sup string) string {
		return fmt.Sprintf(`{"asset_id":%q,"tenant_ref":"t1","environment_ref":"prod","asset_kind":"saved-search","name":"T","query_ref":%q,"query_version":%q,"query_text":"x=1","author_ref":"a1","lifecycle_state":"validated","validation_state":"validated","sharing_scope":"personal","required_source_ids":["s1"],"required_fields_by_source":{"s1":["host"]},"superseded_by_asset_ref":%q,"supersedes_asset_ref":%q,"revision":1,"created_at":%q,"updated_at":%q}`,
			id, qref, qver, supBy, sup, tEnd, tEnd)
	}
	corruptCases := map[string]string{
		"orphan_version":  fmt.Sprintf(`{"schema_version":1,"assets":[],"versions":[%s]}`, assetJSON("a1", "q1", "qv1", "", "")),
		"broken_sup_link": fmt.Sprintf(`{"schema_version":1,"assets":[%s],"versions":[]}`, assetJSON("a1", "q1", "qv1", "missing", "")),
		"non_reciprocal":  fmt.Sprintf(`{"schema_version":1,"assets":[%s,%s],"versions":[]}`, assetJSON("a1", "q1", "qv1", "a2", ""), assetJSON("a2", "q2", "qv1", "", "")),
		"cyclic_sup":      fmt.Sprintf(`{"schema_version":1,"assets":[%s,%s],"versions":[]}`, assetJSON("a1", "q1", "qv1", "a2", "a2"), assetJSON("a2", "q2", "qv1", "a1", "a1")),
		"orphan_run_ver":  fmt.Sprintf(`{"schema_version":1,"assets":[%s],"versions":[],"runs":[{"tenant_ref":"t1","asset_id":"a1","links":[{"job_id":"j1","run_id":"r1","environment_ref":"prod","query_version":"qv-missing","actor_ref":"a1","executed_at":%q,"state":"completed","correlation_id":"c1"}]}]}`, assetJSON("a1", "q1", "qv1", "", ""), tEnd),
	}
	for name, body := range corruptCases {
		p := filepath.Join(tmp, name+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileSavedQueryAssetStore(p); !errors.Is(err, ErrAssetStoreInvalid) {
			t.Fatalf("INV-C10 %s: expected ErrAssetStoreInvalid, got %v", name, err)
		}
	}

	// 3. Stale lock recovery, lock timeout, canceled/nil ctx guards.
	stalePath := filepath.Join(tmp, "stale-sqa.json")
	_ = os.WriteFile(stalePath+".lock", []byte(`{"pid":99999}`), 0o600)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(stalePath+".lock", old, old)
	if _, err := NewFileSavedQueryAssetStore(stalePath); err != nil {
		t.Fatalf("stale sqa lock recovery failed: %v", err)
	}
	heldPath := filepath.Join(tmp, "held-sqa.json")
	holdHeld, err := acquireSavedQueryFileLock(ctx, heldPath)
	if err != nil {
		t.Fatalf("acquire held-sqa lock: %v", err)
	}
	defer holdHeld()
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&sqaFileLockTimeoutOverride, 0) })
	if _, err := acquireSavedQueryFileLock(ctx, heldPath); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout, got %v", err)
	}
	holdHeld()
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, 0)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireSavedQueryFileLock(canceledCtx, heldPath); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled lock")
	}
	if _, err := acquireSavedQueryFileLock(ctx, ""); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("expected invalid empty lock path")
	}
	var nilStore *FileSavedQueryAssetStore
	if err := nilStore.Create(ctx, mkAsset("x")); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatal("nil store Create must fail")
	}
	if err := s1.Create(nil, mkAsset("x")); !errors.Is(err, context.Canceled) {
		t.Fatal("nil ctx Create must fail")
	}
	if err := s1.Create(canceledCtx, mkAsset("x")); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled ctx Create must fail")
	}

	// Held lock fails closed across all 10 FileSavedQueryAssetStore methods + dir sync guard.
	if err := syncSavedQueryDir(filepath.Join(tmp, "missing-dir")); err == nil {
		t.Fatal("expected syncSavedQueryDir error")
	}
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&sqaFileLockTimeoutOverride, 0) })
	holdSQA, err := acquireSavedQueryFileLock(ctx, storePath)
	if err != nil {
		t.Fatalf("holdSQA: %v", err)
	}
	defer holdSQA()
	if _, err := NewFileSavedQueryAssetStore(storePath); err == nil {
		t.Fatal("expected lock timeout opening FileSavedQueryAssetStore")
	}
	if err := s1.Create(ctx, mkAsset("locked")); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on Create, got %v", err)
	}
	if _, err := s1.Get(ctx, "tenant-a", "a-a-00"); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on Get, got %v", err)
	}
	if _, err := s1.GetVersion(ctx, "tenant-a", "a-a-00", "v1"); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on GetVersion, got %v", err)
	}
	if _, err := s1.List(ctx, "tenant-a"); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on List, got %v", err)
	}
	if _, err := s1.ListVersions(ctx, "tenant-a", "a-a-00"); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on ListVersions, got %v", err)
	}
	if err := s1.CompareAndSwap(ctx, 1, mkAsset("a-a-00")); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on CompareAndSwap, got %v", err)
	}
	if err := s1.RegisterNewVersion(ctx, 1, mkAsset("a-a-00")); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on RegisterNewVersion, got %v", err)
	}
	if _, _, err := s1.RecordSupersessionAtomic(ctx, "tenant-a", "a-a-00", "a-b-00", func(_, _ *SavedQueryAssetRecord) error { return nil }); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on RecordSupersessionAtomic, got %v", err)
	}
	if err := s1.AppendExecutionLink(ctx, "tenant-a", "a-a-00", ExecutionRunLink{RunID: "r1", QueryVersion: "v1"}); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on AppendExecutionLink, got %v", err)
	}
	if _, err := s1.ListExecutionLinks(ctx, "tenant-a", "a-a-00"); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout on ListExecutionLinks, got %v", err)
	}
	if _, err := acquireSavedQueryFileLock(nil, storePath); !errors.Is(err, ErrAssetStoreLockTimeout) {
		t.Fatalf("expected ErrAssetStoreLockTimeout with nil ctx, got %v", err)
	}
	holdSQA()

	// Exercise rollback paths on all 5 write operations when writeSnapshotAtomic fails (directory target / oversized write).
	rbPath := filepath.Join(tmp, "rb-sqa.json")
	rbStore, err := NewFileSavedQueryAssetStore(rbPath)
	if err != nil {
		t.Fatalf("rbStore: %v", err)
	}
	rbA := mkAsset("rb-a")
	rbB := mkAsset("rb-b")
	if err := rbStore.Create(ctx, rbA); err != nil {
		t.Fatalf("seed rbA: %v", err)
	}
	if err := rbStore.Create(ctx, rbB); err != nil {
		t.Fatalf("seed rbB: %v", err)
	}
	fi, _ := os.Stat(rbPath)
	// Set limit slightly above existing file size so reloadLocked succeeds, then larger writes fail & roll back cleanly!
	rbStore.maxBytes = int(fi.Size()) + 10
	big := mkAsset("rb-c")
	big.QueryText = "event.kind:alert AND payload.extra:01234567890123456789012345678901234567890123456789"
	if err := rbStore.Create(ctx, big); err == nil {
		t.Fatal("expected size error on Create")
	}
	updA := mkAsset("rb-a")
	updA.Revision = 2
	updA.Description = big.QueryText
	if err := rbStore.CompareAndSwap(ctx, 1, updA); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("expected ErrAssetStoreInvalid on CompareAndSwap rollback, got %v", err)
	}
	v2A := mkAsset("rb-a")
	v2A.Revision = 2
	v2A.QueryVersion = "v2"
	v2A.QueryText = big.QueryText
	if err := rbStore.RegisterNewVersion(ctx, 1, v2A); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("expected ErrAssetStoreInvalid on RegisterNewVersion rollback, got %v", err)
	}
	if _, _, err := rbStore.RecordSupersessionAtomic(ctx, "tenant-a", "rb-a", "rb-b", func(older, newer *SavedQueryAssetRecord) error {
		older.Description = big.QueryText
		return nil
	}); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("expected ErrAssetStoreInvalid on RecordSupersessionAtomic rollback, got %v", err)
	}
	if err := rbStore.AppendExecutionLink(ctx, "tenant-a", "rb-a", ExecutionRunLink{
		JobID: "job-big-01", RunID: "run-big-01234567890123456789", EnvironmentRef: "env-prod",
		QueryVersion: "qv-1", ActorRef: "alice", ExecutedAt: now, State: eventsearch.JobCompleted,
		CorrelationID: "corr-big-01234567890123456789",
	}); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("expected ErrAssetStoreInvalid on AppendExecutionLink rollback, got %v", err)
	}
	// Verify clean rollback preserved rbA at Revision 1 with no v2 or execution links, and verify direct read methods.
	rbStore.maxBytes = maxAssetSnapshotBytes
	if gotA, err := rbStore.Get(ctx, "tenant-a", "rb-a"); err != nil || gotA.Revision != 1 {
		t.Fatalf("expected clean rollback of rb-a at rev 1, got %+v err=%v", gotA, err)
	}
	if gotV1, err := rbStore.GetVersion(ctx, "tenant-a", "rb-a", "qv-1"); err != nil || gotV1.QueryVersion != "qv-1" {
		t.Fatalf("expected rb-a qv-1 readable, got %+v err=%v", gotV1, err)
	}
	if all, err := rbStore.List(ctx, "tenant-a"); err != nil || len(all) != 2 {
		t.Fatalf("expected 2 assets after rollback, got %d err=%v", len(all), err)
	}
	if vers, err := rbStore.ListVersions(ctx, "tenant-a", "rb-a"); err != nil || len(vers) != 1 {
		t.Fatalf("expected 1 version after rollback, got %d err=%v", len(vers), err)
	}
	if links, err := rbStore.ListExecutionLinks(ctx, "tenant-a", "rb-a"); err != nil || len(links) != 0 {
		t.Fatalf("expected 0 links after rollback, got %d err=%v", len(links), err)
	}
	// Verify writeSnapshotAtomic directory rejection directly.
	dirStore := &FileSavedQueryAssetStore{path: t.TempDir(), maxBytes: maxAssetSnapshotBytes}
	if err := dirStore.writeSnapshotAtomic(nil, nil, nil); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("expected ErrAssetStoreInvalid writing to dir, got %v", err)
	}

	// Additional INV-C10 reloadLocked corruption branches: duplicate query_ref, version metadata mismatch,
	// duplicate version, conflicting latest/version, self/broken reverse supersession, and duplicate run bucket.
	dupQ1, dupQ2 := mkAsset("dq-1"), mkAsset("dq-2")
	dupQ2.QueryRef = dupQ1.QueryRef
	metaParent, metaVer := mkAsset("mv-1"), mkAsset("mv-1")
	metaVer.QueryVersion = "qv-2"
	metaVer.EnvironmentRef = "env-other"
	dupVParent, dupV1, dupV2 := mkAsset("dv-1"), mkAsset("dv-1"), mkAsset("dv-1")
	dupV1.QueryVersion = "qv-2"
	dupV2.QueryVersion = "qv-2"
	confParent, confVer := mkAsset("cf-1"), mkAsset("cf-1")
	confVer.Description = "diverged-from-latest"
	selfRev := mkAsset("sr-1")
	selfRev.SupersedesAssetRef = "sr-1"
	brokenRev := mkAsset("br-1")
	brokenRev.SupersedesAssetRef = "br-missing"
	runBase := mkAsset("rb-run")
	validRun := ExecutionRunLink{
		JobID: "job-1", RunID: "run-1", EnvironmentRef: "env-prod",
		QueryVersion: "qv-1", ActorRef: "alice", ExecutedAt: now, State: eventsearch.JobCompleted,
		CorrelationID: "corr-1",
	}
	extraCorrupt := []struct {
		name string
		snap savedAssetSnapshot
	}{
		{"duplicate query_ref", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{dupQ1, dupQ2}}},
		{"version metadata mismatch", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{metaParent}, Versions: []*SavedQueryAssetRecord{metaVer}}},
		{"duplicate version", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{dupVParent}, Versions: []*SavedQueryAssetRecord{dupV1, dupV2}}},
		{"conflicting latest and version", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{confParent}, Versions: []*SavedQueryAssetRecord{confVer}}},
		{"self reverse supersession", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{selfRev}}},
		{"broken reverse supersession", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{brokenRev}}},
		{"duplicate run bucket", savedAssetSnapshot{SchemaVersion: 1, Assets: []*SavedQueryAssetRecord{runBase}, Runs: []persistedAssetRuns{
			{TenantRef: "tenant-a", AssetID: "rb-run", Links: []ExecutionRunLink{validRun}},
			{TenantRef: "tenant-a", AssetID: "rb-run", Links: []ExecutionRunLink{validRun}},
		}}},
	}
	for _, tc := range extraCorrupt {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "extra-corrupt.json")
			if err := (&FileSavedQueryAssetStore{path: p, maxBytes: maxAssetSnapshotBytes}).writeSnapshotAtomic(tc.snap.Assets, tc.snap.Versions, tc.snap.Runs); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			if _, err := NewFileSavedQueryAssetStore(p); !errors.Is(err, ErrAssetStoreInvalid) {
				t.Fatalf("%s: expected ErrAssetStoreInvalid, got %v", tc.name, err)
			}
		})
	}

	// Lot 3 P2-2 regression: AppendExecutionLink MUST reject unknown QueryVersion on write so store stays reopenable!
	if err := rbStore.AppendExecutionLink(ctx, "tenant-a", "rb-a", ExecutionRunLink{
		JobID: "job-badver", RunID: "run-badver", EnvironmentRef: "env-prod",
		QueryVersion: "qv-nonexistent", ActorRef: "alice", ExecutedAt: now, State: eventsearch.JobCompleted,
		CorrelationID: "corr-badver",
	}); !errors.Is(err, ErrAssetStoreInvalid) {
		t.Fatalf("P2-2: expected ErrAssetStoreInvalid for unknown QueryVersion on AppendExecutionLink, got %v", err)
	}
	if _, err := NewFileSavedQueryAssetStore(rbPath); err != nil {
		t.Fatalf("P2-2: store must remain reopenable after rejected bad execution link: %v", err)
	}

	// Lot 3 P1-2 regression: verified unlock ownership & stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(tmp, "sqa-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&sqaStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireSavedQueryFileLock(ctx, racePath)
			if e != nil {
				t.Errorf("concurrent stale reclaim failed: %v", e)
				return
			}
			if cur := atomic.AddInt32(&active, 1); cur != 1 {
				t.Errorf("P1-2: mutual exclusion violated: active=%d", cur)
			}
			time.Sleep(2 * time.Millisecond)
			atomic.AddInt32(&active, -1)
			ul()
		}()
	}
	rWG.Wait()
}

func TestLot3_CodexP1_LiveLockExceedingTTLNeverReclaimed(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "codex-p1-live-ttl.json")
	lockPath := storePath + ".lock"
	atomic.StoreInt64(&sqaStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&sqaStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&sqaFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireSavedQueryFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireSavedQueryFileLock(context.Background(), storePath); !errors.Is(err, ErrAssetStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireSavedQueryFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireSavedQueryFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait while lock is held returns context.DeadlineExceeded cleanly.
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireSavedQueryFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireSavedQueryFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	atomic.StoreInt64(&sqaFileLockTimeoutOverride, int64(20*time.Millisecond))
	if _, err := acquireSavedQueryFileLock(nil, storePath); !errors.Is(err, ErrAssetStoreLockTimeout) {
		uHold2()
		t.Fatalf("expected ErrAssetStoreLockTimeout with nil ctx while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireSavedQueryFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
		t.Fatal("expected error when lock parent path is a regular file")
	}

	// tryLockFileHandle on closed file returns an OS error.
	closedF, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	_ = closedF.Close()
	if locked, err := tryLockFileHandle(closedF); locked || err == nil {
		t.Fatalf("expected error locking closed file handle, got locked=%v err=%v", locked, err)
	}
}
