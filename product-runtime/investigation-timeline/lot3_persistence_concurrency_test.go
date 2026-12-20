package investigationtimeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLot3TimelineMultiInstanceConcurrencyAndCAS(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "timeline-multi.json")

	storeA, err := NewFileTimelineEntryStore(storePath)
	if err != nil {
		t.Fatalf("storeA: %v", err)
	}
	storeB, err := NewFileTimelineEntryStore(storePath)
	if err != nil {
		t.Fatalf("storeB: %v", err)
	}

	casePort := &stubCaseAuthPort{cases: map[string]bool{"case-1": true}, denyPrincip: map[string]bool{}}
	srcPort := &stubSourceAuthPort{
		sources: map[string]SourceOwnerIdentity{
			"src:ev1": {Reference: "src:ev1", Kind: "telemetry-event", ObjectID: "ev-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
		},
		denied: map[string]bool{},
	}
	svcA, err := NewTimelineMutationService(storeA, stubTimelinePolicy{}, casePort, srcPort)
	if err != nil {
		t.Fatalf("svcA: %v", err)
	}
	svcB, err := NewTimelineMutationService(storeB, stubTimelinePolicy{}, casePort, srcPort)
	if err != nil {
		t.Fatalf("svcB: %v", err)
	}

	alice := testPrincipal("alice")
	bob := testPrincipal("bob")

	// Concurrent CreateEntry across two independent store instances sharing one file: zero lost writes.
	const perInst = 6
	var wg sync.WaitGroup
	errCh := make(chan error, perInst*2)
	for i := 0; i < perInst; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, e := svcA.CreateEntry(ctx, alice, CreateTimelineEntryRequest{
				CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "UTC",
				SourceRef: "src:ev1", Provenance: fmt.Sprintf("prov-a-%d", idx), Rationale: "multi-a",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			_, e := svcB.CreateEntry(ctx, bob, CreateTimelineEntryRequest{
				CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:01:00Z", Timezone: "UTC",
				SourceRef: "src:ev1", Provenance: fmt.Sprintf("prov-b-%d", idx), Rationale: "multi-b",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent CreateEntry error: %v", e)
	}

	listA := storeA.ListCaseEntries("tenant-a", "prod", "case-1")
	listB := storeB.ListCaseEntries("tenant-a", "prod", "case-1")
	if len(listA) != perInst*2 || len(listB) != perInst*2 {
		t.Fatalf("expected %d timeline entries on both instances, got A=%d B=%d", perInst*2, len(listA), len(listB))
	}

	// Competing CorrectEntry against the same predecessor across two instances: exactly 1 succeeds, 1 gets ErrTimelineConflict.
	targetID := listA[0].Entry.ID
	var wins, conflicts int32
	var casWG sync.WaitGroup
	casWG.Add(2)
	go func() {
		defer casWG.Done()
		_, e := svcA.CorrectEntry(ctx, alice, CorrectTimelineEntryRequest{
			PredecessorID: targetID, Kind: "observed", SourceTime: "2026-12-10T10:05:00Z", Timezone: "UTC",
			Provenance: "corrected-a", Reason: "fix-a",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrTimelineConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected CorrectEntry error A: %v", e)
		}
	}()
	go func() {
		defer casWG.Done()
		_, e := svcB.CorrectEntry(ctx, bob, CorrectTimelineEntryRequest{
			PredecessorID: targetID, Kind: "observed", SourceTime: "2026-12-10T10:06:00Z", Timezone: "UTC",
			Provenance: "corrected-b", Reason: "fix-b",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrTimelineConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected CorrectEntry error B: %v", e)
		}
	}()
	casWG.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 win + 1 ErrTimelineConflict across competing CorrectEntry, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Dispute recorded on B is immediately visible on A via Get reload.
	disputed, err := svcB.DisputeEntry(ctx, bob, listA[1].Entry.ID, "contested timestamp")
	if err != nil {
		t.Fatalf("DisputeEntry: %v", err)
	}
	gotA, ok := storeA.Get("tenant-a", disputed.Entry.ID)
	if !ok || len(gotA.Disputes) != 1 {
		t.Fatalf("expected instance A to see dispute written by B, got ok=%v disputes=%d", ok, len(gotA.Disputes))
	}

	if fi, err := os.Stat(storePath); err != nil {
		t.Fatalf("stat store: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 permissions, got %o", fi.Mode().Perm())
	}
}

func TestLot3TimelineINVC10CorruptionValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	baseEntry := func(id string, ver int) StoredTimelineEntry {
		return StoredTimelineEntry{
			CaseID: "case-1", EnvironmentRef: "prod",
			Entry: Entry{
				ID: id, Kind: "observed", Tenant: "tenant-a", SourcePermission: "allow",
				Timezone: "UTC", SourceTime: "2026-12-10T10:00:00Z", SourceRef: "src:ev1",
				Provenance: "edr", Version: ver,
			},
			AuthorRef: "alice", Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
	}

	writeSnap := func(t *testing.T, snap timelineStoreSnapshot) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "corrupt-tl.json")
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return p
	}

	// 1. updated_at before created_at
	eTime := baseEntry("tle-1", 1)
	eTime.UpdatedAt = now.Add(-time.Minute)

	// 2. duplicate audit ID
	eDupAudit := baseEntry("tle-1", 1)
	eDupAudit.AuditTrail = []TimelineAuditEntry{
		{AuditID: "tla-1", Timestamp: now, ActorRef: "alice", Action: "create", EntryID: "tle-1"},
		{AuditID: "tla-1", Timestamp: now, ActorRef: "alice", Action: "dispute", EntryID: "tle-1"},
	}

	// 3. missing supersedes target
	eOrphanSup := baseEntry("tle-2", 2)
	eOrphanSup.Entry.Supersedes = "tle-missing"

	// 4. non-reciprocal superseded_by
	eNonRecip1 := baseEntry("tle-1", 1)
	eNonRecip1.SupersededByID = "tle-2"
	eNonRecip2 := baseEntry("tle-2", 2)

	// 5. non-monotonic version across supersession
	eBadVer1 := baseEntry("tle-1", 2)
	eBadVer1.SupersededByID = "tle-2"
	eBadVer2 := baseEntry("tle-2", 2)
	eBadVer2.Entry.Supersedes = "tle-1"

	// 6. self-superseding entry
	eSelf := baseEntry("tle-1", 1)
	eSelf.Entry.Supersedes = "tle-1"

	// 7. self-superseded_by entry
	eSelfBy := baseEntry("tle-1", 1)
	eSelfBy.SupersededByID = "tle-1"

	// 8. 2-node supersession cycle (would trip version or cycle check)
	eCyc1 := baseEntry("tle-1", 1)
	eCyc1.Entry.Supersedes = "tle-2"
	eCyc1.SupersededByID = "tle-2"
	eCyc2 := baseEntry("tle-2", 2)
	eCyc2.Entry.Supersedes = "tle-1"
	eCyc2.SupersededByID = "tle-1"

	cases := []struct {
		name    string
		entries []StoredTimelineEntry
	}{
		{"updated_at precedes created_at", []StoredTimelineEntry{eTime}},
		{"duplicate audit id", []StoredTimelineEntry{eDupAudit}},
		{"missing supersedes target", []StoredTimelineEntry{eOrphanSup}},
		{"non-reciprocal superseded_by", []StoredTimelineEntry{eNonRecip1, eNonRecip2}},
		{"non-monotonic version", []StoredTimelineEntry{eBadVer1, eBadVer2}},
		{"self supersedes", []StoredTimelineEntry{eSelf}},
		{"self superseded_by", []StoredTimelineEntry{eSelfBy}},
		{"supersession cycle", []StoredTimelineEntry{eCyc1, eCyc2}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSnap(t, timelineStoreSnapshot{SchemaVersion: 1, Entries: tc.entries})
			if _, err := NewFileTimelineEntryStore(p); !errors.Is(err, ErrTimelineStoreInvalid) {
				t.Fatalf("expected ErrTimelineStoreInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestLot3TimelineStaleLockRecoveryAndTimeout(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "tl-lock.json")
	lockPath := storePath + ".lock"

	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&tlStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&tlStaleFileLockTTLOverride, 0) })

	unlock, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	atomic.StoreInt64(&tlStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&tlFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&tlFileLockTimeoutOverride, 0) })

	hold, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireTimelineFileLock(context.Background(), storePath); !errors.Is(err, ErrTimelineLockTimeout) {
		t.Fatalf("expected ErrTimelineLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireTimelineFileLock(canceledCtx, storePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireTimelineFileLock(context.Background(), ""); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected invalid lock path error, got %v", err)
	}
	if err := syncTimelineDir(filepath.Join(t.TempDir(), "missing-dir")); err == nil {
		t.Fatal("expected syncTimelineDir error")
	}

	// Held lock fails closed on NewFileTimelineEntryStore, Get, ListCaseEntries, CreateEntry, CorrectEntry, DisputeEntry.
	if _, err := NewFileTimelineEntryStore(storePath); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid under held lock, got %v", err)
	}
	hold()

	st, err := NewFileTimelineEntryStore(storePath)
	if err != nil {
		t.Fatalf("NewFileTimelineEntryStore: %v", err)
	}
	casePort := &stubCaseAuthPort{cases: map[string]bool{"case-1": true}, denyPrincip: map[string]bool{}}
	srcPort := &stubSourceAuthPort{
		sources: map[string]SourceOwnerIdentity{
			"src:ev1": {Reference: "src:ev1", Kind: "telemetry-event", ObjectID: "ev-1", Tenant: "tenant-a", Environment: "prod", CaseID: "case-1"},
		},
		denied: map[string]bool{},
	}
	svc, err := NewTimelineMutationService(st, stubTimelinePolicy{}, casePort, srcPort)
	if err != nil {
		t.Fatalf("NewTimelineMutationService: %v", err)
	}
	alice := testPrincipal("alice")
	created, err := svc.CreateEntry(context.Background(), alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "UTC",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("seed CreateEntry: %v", err)
	}

	hold2, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold2: %v", err)
	}
	if _, ok := st.Get("tenant-a", created.Entry.ID); ok {
		t.Fatal("expected Get false under held lock")
	}
	if got := st.ListCaseEntries("tenant-a", "prod", "case-1"); got != nil {
		t.Fatalf("expected nil ListCaseEntries under held lock, got %v", got)
	}
	if _, err := svc.CreateEntry(context.Background(), alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:01:00Z", Timezone: "UTC",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "blocked",
	}); !errors.Is(err, ErrTimelineLockTimeout) {
		t.Fatalf("expected ErrTimelineLockTimeout on CreateEntry, got %v", err)
	}
	if _, err := svc.DisputeEntry(context.Background(), alice, created.Entry.ID, "blocked"); !errors.Is(err, ErrTimelineLockTimeout) && !errors.Is(err, ErrTimelineNotFound) {
		t.Fatalf("expected fail-closed error on DisputeEntry under held lock, got %v", err)
	}
	hold2()

	// Corrupt snapshot on disk -> lockAndReload fails closed on CreateEntry/CorrectEntry/DisputeEntry.
	if err := os.WriteFile(storePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt store: %v", err)
	}
	if _, err := svc.CreateEntry(context.Background(), alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:02:00Z", Timezone: "UTC",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "corrupt",
	}); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid on corrupt CreateEntry, got %v", err)
	}
	if _, err := svc.DisputeEntry(context.Background(), alice, created.Entry.ID, "corrupt"); !errors.Is(err, ErrTimelineStoreInvalid) && !errors.Is(err, ErrTimelineNotFound) {
		t.Fatalf("expected fail-closed error on corrupt DisputeEntry, got %v", err)
	}
	// Empty/trailing/wrong-version/directory snapshot guards.
	for name, raw := range map[string][]byte{
		"empty":         []byte("   "),
		"trailing":      []byte(`{"schema_version":1,"entries":[]} {}`),
		"wrong_version": []byte(`{"schema_version":9,"entries":[]}`),
	} {
		p := filepath.Join(t.TempDir(), name+".json")
		_ = os.WriteFile(p, raw, 0o600)
		if _, err := NewFileTimelineEntryStore(p); !errors.Is(err, ErrTimelineStoreInvalid) {
			t.Fatalf("%s: expected ErrTimelineStoreInvalid, got %v", name, err)
		}
	}
	if _, err := NewFileTimelineEntryStore(t.TempDir()); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected directory store rejection, got %v", err)
	}

	// Verify nil-context lock timeout, writeBoundedTimelineFile guards, and persistLocked rollbacks on Create/Correct/Dispute.
	rbPath := filepath.Join(t.TempDir(), "rb-timeline.json")
	rbStore, err := NewFileTimelineEntryStore(rbPath)
	if err != nil {
		t.Fatalf("rbStore: %v", err)
	}
	rbSvc, err := NewTimelineMutationService(rbStore, stubTimelinePolicy{}, casePort, srcPort)
	if err != nil {
		t.Fatalf("rbSvc: %v", err)
	}
	seedEntry, err := rbSvc.CreateEntry(context.Background(), alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:00:00Z", Timezone: "UTC",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "seed-rb",
	})
	if err != nil {
		t.Fatalf("seed rb: %v", err)
	}
	// Tighten maxWriteBytes so reloadLocked succeeds while persistLocked fails and exercises rollback cleanly.
	rbStore.maxWriteBytes = 32
	if _, err := rbSvc.CreateEntry(context.Background(), alice, CreateTimelineEntryRequest{
		CaseID: "case-1", Kind: "observed", SourceTime: "2026-12-10T10:01:00Z", Timezone: "UTC",
		SourceRef: "src:ev1", Provenance: "edr", Rationale: "fail-create",
	}); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid on CreateEntry rollback, got %v", err)
	}
	if _, err := rbSvc.CorrectEntry(context.Background(), alice, CorrectTimelineEntryRequest{
		PredecessorID: seedEntry.Entry.ID, Kind: "observed", SourceTime: "2026-12-10T10:02:00Z", Timezone: "UTC",
		Provenance: "edr-corrected", Reason: "fail-correct",
	}); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid on CorrectEntry rollback, got %v", err)
	}
	if _, err := rbSvc.DisputeEntry(context.Background(), alice, seedEntry.Entry.ID, "fail-dispute"); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid on DisputeEntry rollback, got %v", err)
	}
	rbStore.maxWriteBytes = 0
	if got := rbStore.ListCaseEntries("tenant-a", "prod", "case-1"); len(got) != 1 || got[0].SupersededByID != "" || len(got[0].Disputes) != 0 {
		t.Fatalf("expected clean rollback preserving single seeded entry, got %+v", got)
	}
	if err := writeBoundedTimelineFile(t.TempDir(), ".cmdr-timeline-*.tmp", timelineStoreSnapshot{SchemaVersion: 1}, maxTimelineStoreBytes); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected directory target error in writeBoundedTimelineFile, got %v", err)
	}
	if err := writeBoundedTimelineFile(filepath.Join(t.TempDir(), "bad-json.json"), ".cmdr-timeline-*.tmp", make(chan int), maxTimelineStoreBytes); err == nil {
		t.Fatal("expected marshal error in writeBoundedTimelineFile")
	}
	holdNil, err := acquireTimelineFileLock(context.Background(), rbPath)
	if err != nil {
		t.Fatalf("holdNil: %v", err)
	}
	if _, err := acquireTimelineFileLock(nil, rbPath); !errors.Is(err, ErrTimelineLockTimeout) { //nolint:staticcheck // intentional nil-context defensive check
		t.Fatalf("expected ErrTimelineLockTimeout with nil ctx, got %v", err)
	}
	holdNil()

	// Lot 3 P1-2 regression: multi-contender kernel lock mutual exclusion with pre-existing lockfile.
	racePath := filepath.Join(t.TempDir(), "tl-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&tlStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&tlFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireTimelineFileLock(context.Background(), racePath)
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
	atomic.StoreInt64(&tlStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&tlFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&tlStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&tlFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireTimelineFileLock(context.Background(), storePath); !errors.Is(err, ErrTimelineLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireTimelineFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}

	// Context cancellation mid-wait and nil-ctx timeout while lock is held.
	atomic.StoreInt64(&tlFileLockTimeoutOverride, int64(2*time.Second))
	uHold2, err := acquireTimelineFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire hold2: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waitCancel()
	if _, err := acquireTimelineFileLock(waitCtx, storePath); !errors.Is(err, context.DeadlineExceeded) {
		uHold2()
		t.Fatalf("expected context.DeadlineExceeded while waiting on held lock, got %v", err)
	}
	atomic.StoreInt64(&tlFileLockTimeoutOverride, int64(20*time.Millisecond))
	if _, err := acquireTimelineFileLock(nil, storePath); !errors.Is(err, ErrTimelineLockTimeout) {
		uHold2()
		t.Fatalf("expected ErrTimelineLockTimeout with nil ctx while waiting on held lock, got %v", err)
	}
	uHold2()

	// Parent path blocked by a regular file fails closed on os.MkdirAll.
	blocker := filepath.Join(t.TempDir(), "file-blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := acquireTimelineFileLock(context.Background(), filepath.Join(blocker, "nested.json")); err == nil {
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

	// readBoundedTimelineFile guards: empty path, directory path, oversized file.
	if _, _, err := readBoundedTimelineFile("", 1024); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid for empty snapshot path, got %v", err)
	}
	if _, _, err := readBoundedTimelineFile(t.TempDir(), 1024); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid for directory snapshot path, got %v", err)
	}
	bigFile := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(bigFile, []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("write bigFile: %v", err)
	}
	if _, _, err := readBoundedTimelineFile(bigFile, 8); !errors.Is(err, ErrTimelineStoreInvalid) {
		t.Fatalf("expected ErrTimelineStoreInvalid for oversized snapshot, got %v", err)
	}
}
