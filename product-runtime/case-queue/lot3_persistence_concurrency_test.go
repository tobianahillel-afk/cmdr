package casequeue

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

func TestLot3CaseQueueMultiInstanceConcurrencyAndCAS(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "investigate-multi.json")

	storeA, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("storeA: %v", err)
	}
	storeB, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("storeB: %v", err)
	}

	svcA, err := NewCaseService(storeA, allowAllClass2{}, nil)
	if err != nil {
		t.Fatalf("svcA: %v", err)
	}
	svcB, err := NewCaseService(storeB, allowAllClass2{}, nil)
	if err != nil {
		t.Fatalf("svcB: %v", err)
	}

	alice := fullCaller("alice")
	bob := fullCaller("bob")

	// Concurrent Case creation across two independent store instances sharing one backing file: zero lost writes.
	const perInstance = 6
	var wg sync.WaitGroup
	errCh := make(chan error, perInstance*2)
	for i := 0; i < perInstance; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, e := svcA.CreateCase(ctx, alice, CreateCaseRequest{
				Title: fmt.Sprintf("Case A-%d", idx), Objective: "Obj A", Scope: "Scope A",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			_, e := svcB.CreateCase(ctx, bob, CreateCaseRequest{
				Title: fmt.Sprintf("Case B-%d", idx), Objective: "Obj B", Scope: "Scope B",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent CreateCase error: %v", e)
	}

	allA := storeA.ListCases("tenant-a", "prod")
	allB := storeB.ListCases("tenant-a", "prod")
	if len(allA) != perInstance*2 || len(allB) != perInstance*2 {
		t.Fatalf("expected %d cases visible from both instances, got A=%d B=%d", perInstance*2, len(allA), len(allB))
	}

	// Competing CAS UpdateMetadata from two instances targeting the same Case at revision 1: exactly one wins, one gets ErrConflict.
	target := allA[0]
	var wins, conflicts int32
	var casWG sync.WaitGroup
	casWG.Add(2)
	go func() {
		defer casWG.Done()
		_, e := svcA.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{
			CaseID: target.CaseID, ExpectedRevision: target.Revision,
			Objective: "Updated by A", Scope: "Scope A", Rationale: "race-a",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected error A: %v", e)
		}
	}()
	go func() {
		defer casWG.Done()
		_, e := svcB.UpdateMetadata(ctx, bob, UpdateCaseMetadataRequest{
			CaseID: target.CaseID, ExpectedRevision: target.Revision,
			Objective: "Updated by B", Scope: "Scope B", Rationale: "race-b",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected error B: %v", e)
		}
	}()
	casWG.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 win + 1 ErrConflict across competing CAS, got wins=%d conflicts=%d", wins, conflicts)
	}

	// SavedView written on A is immediately resolved and revoked across B.
	viewSvcA, _ := NewSavedViewService(storeA, allowAllClass2{})
	viewSvcB, _ := NewSavedViewService(storeB, allowAllClass2{})
	saved, err := viewSvcA.SaveView(ctx, alice, SaveViewRequest{
		ViewID: "view-multi-1", Name: "Shared Queue", Version: "v1", SharedWith: []string{"bob"},
		Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}},
	})
	if err != nil {
		t.Fatalf("SaveView: %v", err)
	}
	resB := &CanonicalCaseQueueResolver{Store: storeB, Caller: bob}
	resolved, err := resB.ResolveSavedView(ctx, "tenant-a", saved.ViewID, "v1")
	if err != nil || !resolved.Exists || !resolved.Allowed {
		t.Fatalf("expected instance B to resolve view saved by A, got %+v err=%v", resolved, err)
	}
	if _, err := viewSvcA.RevokeView(ctx, alice, saved.ViewID, "retired"); err != nil {
		t.Fatalf("RevokeView: %v", err)
	}
	resolvedAfter, err := resB.ResolveSavedView(ctx, "tenant-a", saved.ViewID, "v1")
	if err != nil || resolvedAfter.Allowed {
		t.Fatalf("expected revoked view to be denied on instance B immediately, got %+v err=%v", resolvedAfter, err)
	}
	_ = viewSvcB

	// Verify 0o600 permissions on persisted snapshot (non-Windows).
	if fi, err := os.Stat(storePath); err != nil {
		t.Fatalf("stat store: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 permissions, got %o", fi.Mode().Perm())
	}
}

func TestLot3CaseQueueINVC10CorruptionValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	validCase := CaseRecord{
		CaseID: "case-1", HumanID: "CASE-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		Title: "T", Objective: "O", Scope: "S", State: CaseOpen, OwnerRef: "alice",
		Freshness: "available", ActivityState: "available", MetadataVersion: 1, Revision: 1,
		CreatedAt: now, UpdatedAt: now,
	}
	validArtifact := ArtifactRecord{
		ArtifactID: "art-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		ArtifactType: "log", Origin: "edr", AcquisitionMethod: "api", Version: 1,
		State: ArtifactAvailable, OwnerRef: "alice", Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	validQualEvidence := EvidenceRecord{
		EvidenceID: "evd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		SourceKind: "artifact", SourceID: "art-1", Origin: "edr", AcquisitionMethod: "api",
		QualificationNote: "verified", State: EvidenceQualified, QualificationState: QualQualified,
		Version: 1, AuthorRef: "alice", Revision: 1, CreatedAt: now, UpdatedAt: now,
		Assessments: []EvidenceQualification{{
			AssessmentID: "qual-1", State: QualQualified,
			Integrity:   DimensionAssessment{Rating: "high", Rationale: "ok"},
			Relevance:   DimensionAssessment{Rating: "high", Rationale: "ok"},
			Reliability: DimensionAssessment{Rating: "high", Rationale: "ok"},
			Confidence:  DimensionAssessment{Rating: "high", Rationale: "ok"},
			ReviewerRef: "bob", AssessedAt: now,
		}},
	}

	writeSnap := func(t *testing.T, snap investigateStoreSnapshot) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "corrupt.json")
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return p
	}

	cases := []struct {
		name string
		snap investigateStoreSnapshot
	}{
		{
			name: "case updated_at before created_at",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases: []CaseRecord{{
					CaseID: "case-1", HumanID: "CASE-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: CaseOpen, Revision: 1, CreatedAt: now, UpdatedAt: now.Add(-time.Minute),
				}},
			},
		},
		{
			name: "orphan hypothesis",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Hypotheses: []HypothesisRecord{{
					HypothesisID: "hyp-1", CaseID: "case-missing", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: HypothesisProposed, Version: 1, Revision: 1,
				}},
			},
		},
		{
			name: "orphan entity",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Entities: []EntityRefRecord{{
					EntityID: "ent-1", CaseID: "case-missing", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: EntityCandidate, Revision: 1,
				}},
			},
		},
		{
			name: "entity merge cycle",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Entities: []EntityRefRecord{
					{EntityID: "ent-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: EntityMerged, MergedIntoID: "ent-2", Revision: 1},
					{EntityID: "ent-2", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: EntityMerged, MergedIntoID: "ent-1", Revision: 1},
				},
			},
		},
		{
			name: "orphan artifact",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts: []ArtifactRecord{{
					ArtifactID: "art-x", CaseID: "case-missing", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: ArtifactAvailable, Revision: 1,
				}},
			},
		},
		{
			name: "artifact parent cycle",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts: []ArtifactRecord{
					{ArtifactID: "art-a", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: ArtifactDerivative, ParentArtifactID: "art-b", Revision: 1},
					{ArtifactID: "art-b", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: ArtifactDerivative, ParentArtifactID: "art-a", Revision: 1},
				},
			},
		},
		{
			name: "evidence referencing missing backing artifact",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Evidence: []EvidenceRecord{{
					EvidenceID: "evd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					SourceKind: "artifact", SourceID: "art-missing", State: EvidenceDraft, QualificationState: QualUnreviewed, Revision: 1,
				}},
			},
		},
		{
			name: "qualified evidence without assessments",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence: []EvidenceRecord{{
					EvidenceID: "evd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					SourceKind: "artifact", SourceID: "art-1", Origin: "edr", AcquisitionMethod: "api",
					State: EvidenceQualified, QualificationState: QualQualified, Revision: 1,
				}},
			},
		},
		{
			name: "hypothesis broken supersession reciprocity",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Hypotheses: []HypothesisRecord{
					{HypothesisID: "hyp-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: HypothesisSuperseded, SupersededByID: "hyp-2", Version: 1, Revision: 1},
					{HypothesisID: "hyp-2", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: HypothesisProposed, Version: 2, Revision: 1},
				},
			},
		},
		{
			name: "hypothesis supersession cycle",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Hypotheses: []HypothesisRecord{
					{HypothesisID: "hyp-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: HypothesisSuperseded, SupersedesID: "hyp-2", SupersededByID: "hyp-2", Version: 1, Revision: 1},
					{HypothesisID: "hyp-2", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: HypothesisSuperseded, SupersedesID: "hyp-1", SupersededByID: "hyp-1", Version: 2, Revision: 1},
				},
			},
		},
		{
			name: "evidence supersession cycle",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence: []EvidenceRecord{
					{EvidenceID: "evd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceKind: "artifact", SourceID: "art-1", State: EvidenceSuperseded, QualificationState: QualUnreviewed, SupersedesID: "evd-2", SupersededByID: "evd-2", Revision: 1},
					{EvidenceID: "evd-2", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", SourceKind: "artifact", SourceID: "art-1", State: EvidenceSuperseded, QualificationState: QualUnreviewed, SupersedesID: "evd-1", SupersededByID: "evd-1", Revision: 1},
				},
			},
		},
		{
			name: "confirmed finding violating SoD",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence:      []EvidenceRecord{validQualEvidence},
				Findings: []FindingRecord{{
					FindingID: "fnd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: FindingConfirmed, SupportingEvidenceIDs: []string{"evd-1"},
					AuthorRef: "alice", ReviewerRef: "alice", Revision: 1,
				}},
			},
		},
		{
			name: "confirmed finding without qualified support",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence: []EvidenceRecord{{
					EvidenceID: "evd-draft", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					SourceKind: "artifact", SourceID: "art-1", State: EvidenceDraft, QualificationState: QualUnreviewed, Revision: 1,
				}},
				Findings: []FindingRecord{{
					FindingID: "fnd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: FindingConfirmed, SupportingEvidenceIDs: []string{"evd-draft"},
					AuthorRef: "alice", ReviewerRef: "bob", Revision: 1,
				}},
			},
		},
		{
			name: "finding support and contradict overlap",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence:      []EvidenceRecord{validQualEvidence},
				Findings: []FindingRecord{{
					FindingID: "fnd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					State: FindingDraft, SupportingEvidenceIDs: []string{"evd-1"}, ContradictingIDs: []string{"evd-1"},
					AuthorRef: "alice", Revision: 1,
				}},
			},
		},
		{
			name: "finding supersession cycle",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Artifacts:     []ArtifactRecord{validArtifact},
				Evidence:      []EvidenceRecord{validQualEvidence},
				Findings: []FindingRecord{
					{FindingID: "fnd-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: FindingSuperseded, SupportingEvidenceIDs: []string{"evd-1"}, SupersedesID: "fnd-2", SupersededByID: "fnd-2", AuthorRef: "alice", Revision: 1},
					{FindingID: "fnd-2", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod", State: FindingSuperseded, SupportingEvidenceIDs: []string{"evd-1"}, SupersedesID: "fnd-1", SupersededByID: "fnd-1", AuthorRef: "alice", Revision: 1},
				},
			},
		},
		{
			name: "object link referencing missing entity",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				ObjectLinks: []ObjectLinkRecord{{
					LinkID: "olnk-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					FromKind: "case", FromID: "case-1", ToKind: "entity", ToID: "ent-missing",
				}},
			},
		},
		{
			name: "orphan notification referencing missing finding",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				Notifications: []FindingNotification{{
					NotificationID: "fntf-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					FindingID: "fnd-missing", EvidenceID: "evd-1",
				}},
			},
		},
		{
			name: "merge proposal referencing missing entities",
			snap: investigateStoreSnapshot{
				SchemaVersion: 1,
				Cases:         []CaseRecord{validCase},
				MergeProps: []EntityMergeProposal{{
					ProposalID: "mrg-1", CaseID: "case-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					SourceEntityID: "ent-a", TargetEntityID: "ent-b", SilentMergeDenied: true,
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSnap(t, tc.snap)
			if _, err := NewFileInvestigateCaseStore(p); !errors.Is(err, ErrStoreInvalid) {
				t.Fatalf("expected ErrStoreInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestLot3CaseQueueStaleLockRecoveryAndTimeout(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "lock-test.json")
	lockPath := storePath + ".lock"

	// Stale lock recovery.
	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&caseStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&caseStaleFileLockTTLOverride, 0) })

	unlock, err := acquireCaseStoreFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	// Fresh held lock timeout.
	atomic.StoreInt64(&caseStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&caseFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&caseFileLockTimeoutOverride, 0) })

	hold, err := acquireCaseStoreFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireCaseStoreFileLock(context.Background(), storePath); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("expected ErrStoreLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireCaseStoreFileLock(canceledCtx, storePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireCaseStoreFileLock(context.Background(), ""); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected ErrStoreInvalid on empty lock path, got %v", err)
	}
	if err := syncCaseStoreDir(filepath.Join(t.TempDir(), "missing-dir")); err == nil {
		t.Fatal("expected syncCaseStoreDir error")
	}
	if err := writeBoundedRegularSnapshot(t.TempDir(), ".cmdr-c-*.tmp", map[string]string{"a": "b"}, 1024); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected ErrStoreInvalid writing to directory, got %v", err)
	}
	if err := writeBoundedRegularSnapshot(filepath.Join(t.TempDir(), "small.json"), ".cmdr-c-*.tmp", map[string]string{"a": "0123456789abcdef"}, 8); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected ErrStoreInvalid on oversized payload, got %v", err)
	}
	if _, err := NewFileInvestigateCaseStore(storePath); !errors.Is(err, ErrStoreInvalid) {
		t.Fatalf("expected ErrStoreInvalid opening locked store, got %v", err)
	}
	hold()

	// Exercise fail-closed lock timeout across all Investigate services & store readers.
	st, err := NewFileInvestigateCaseStore(storePath)
	if err != nil {
		t.Fatalf("NewFileInvestigateCaseStore: %v", err)
	}
	caseSvc, _ := NewCaseService(st, allowAllClass2{}, nil)
	viewSvc, _ := NewSavedViewService(st, allowAllClass2{})
	hypSvc, _ := NewHypothesisService(st, allowAllClass2{})
	objSvc, _ := NewObjectLinkService(st, allowAllClass2{})
	artSvc, _ := NewArtifactService(st, allowAllClass2{})
	evSvc, _ := NewEvidenceService(st, allowAllClass2{})
	fndSvc, _ := NewFindingService(st, allowAllClass2{})
	alice := fullCaller("alice")
	alice.Permissions = append(alice.Permissions, PermSharedEntityManage)
	ctx := context.Background()

	c, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "Seed", Objective: "Obj", Scope: "Scope"})
	if err != nil {
		t.Fatalf("seed CreateCase: %v", err)
	}
	art, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "log", Origin: "edr", AcquisitionMethod: "api"})
	if err != nil {
		t.Fatalf("seed RegisterArtifact: %v", err)
	}
	ev, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID, Origin: "edr", AcquisitionMethod: "api", QualificationNote: "note"})
	if err != nil {
		t.Fatalf("seed CreateEvidence: %v", err)
	}
	fnd, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c.CaseID, Title: "F1", Summary: "S1", SupportingEvidenceIDs: []string{ev.EvidenceID}})
	if err != nil {
		t.Fatalf("seed AuthorFinding: %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, alice, fnd.FindingID, "ready"); err != nil {
		t.Fatalf("seed SubmitForReview: %v", err)
	}

	hold2, err := acquireCaseStoreFileLock(ctx, storePath)
	if err != nil {
		t.Fatalf("hold2: %v", err)
	}
	defer hold2()

	if _, ok := st.GetCase("tenant-a", c.CaseID); ok {
		t.Fatal("GetCase should fail closed under held lock")
	}
	if got := st.ListCases("tenant-a", "prod"); got != nil {
		t.Fatal("ListCases should fail closed under held lock")
	}
	if got := st.ListFindingsForCase("tenant-a", c.CaseID); got != nil {
		t.Fatal("ListFindingsForCase should fail closed under held lock")
	}
	if _, ok := st.GetArtifact("tenant-a", art.ArtifactID); ok {
		t.Fatal("GetArtifact should fail closed under held lock")
	}
	if _, ok := st.GetEvidence("tenant-a", ev.EvidenceID); ok {
		t.Fatal("GetEvidence should fail closed under held lock")
	}
	if _, ok := st.GetHypothesis("tenant-a", "h1"); ok {
		t.Fatal("GetHypothesis should fail closed under held lock")
	}
	if _, ok := st.GetFinding("tenant-a", fnd.FindingID); ok {
		t.Fatal("GetFinding should fail closed under held lock")
	}
	if got := st.NotificationsForFinding("tenant-a", "prod", fnd.FindingID); got != nil {
		t.Fatal("NotificationsForFinding should fail closed under held lock")
	}
	if _, err := caseSvc.CreateCase(ctx, alice, CreateCaseRequest{Title: "L", Objective: "O", Scope: "S"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("CreateCase lock timeout: %v", err)
	}
	if _, err := caseSvc.UpdateMetadata(ctx, alice, UpdateCaseMetadataRequest{CaseID: c.CaseID, Objective: "O2", Scope: "S2", Rationale: "r"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("UpdateMetadata lock timeout: %v", err)
	}
	if _, err := viewSvc.SaveView(ctx, alice, SaveViewRequest{Name: "V", Version: "v1", Fields: []SavedViewField{{Name: "title", AccessDecision: "allow"}}}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("SaveView lock timeout: %v", err)
	}
	if _, err := viewSvc.RevokeView(ctx, alice, "v1", "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("RevokeView lock timeout: %v", err)
	}
	res := &CanonicalCaseQueueResolver{Store: st, Caller: alice}
	if _, err := res.ResolveSavedView(ctx, "tenant-a", "v1", "v1"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("ResolveSavedView lock timeout: %v", err)
	}
	if _, err := hypSvc.ProposeHypothesis(ctx, alice, ProposeHypothesisRequest{CaseID: c.CaseID, Statement: "S", ConfirmationCriteria: "C", RefutationCriteria: "R"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("ProposeHypothesis lock timeout: %v", err)
	}
	if _, err := hypSvc.LinkEvidence(ctx, alice, "h1", ev.EvidenceID, "support", "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("LinkEvidence lock timeout: %v", err)
	}
	if _, err := hypSvc.TransitionState(ctx, alice, "h1", HypothesisTesting, "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("TransitionState lock timeout: %v", err)
	}
	if _, err := hypSvc.SupersedeHypothesis(ctx, alice, "h1", "S2", "C2", "R2", "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("SupersedeHypothesis lock timeout: %v", err)
	}
	if _, err := objSvc.RegisterEntity(ctx, alice, c.CaseID, "ip", "10.0.0.1", EntityCandidate); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("RegisterEntity lock timeout: %v", err)
	}
	if _, err := objSvc.LinkObjects(ctx, alice, LinkObjectsRequest{CaseID: c.CaseID, FromKind: "case", FromID: c.CaseID, ToKind: "artifact", ToID: art.ArtifactID, RelationType: "contains", SourceRef: "edr", ObservedAt: time.Now().UTC()}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("LinkObjects lock timeout: %v", err)
	}
	if _, err := objSvc.FlagConflict(ctx, alice, "e1", "conflict"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("FlagConflict lock timeout: %v", err)
	}
	if _, err := objSvc.ProposeMerge(ctx, alice, "e1", "e2", "dup"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("ProposeMerge lock timeout: %v", err)
	}
	if _, err := objSvc.ApproveMergeBySharedOwner(ctx, alice, "m1", "ok"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("ApproveMergeBySharedOwner lock timeout: %v", err)
	}
	if _, err := artSvc.RegisterArtifact(ctx, alice, RegisterArtifactRequest{CaseID: c.CaseID, ArtifactType: "log", Origin: "edr", AcquisitionMethod: "api"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("RegisterArtifact lock timeout: %v", err)
	}
	if _, err := artSvc.CreateDerivative(ctx, alice, art.ArtifactID, "parsed", "parse", "tool-1", "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("CreateDerivative lock timeout: %v", err)
	}
	if _, err := artSvc.MarkCandidateEvidence(ctx, alice, art.ArtifactID, "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("MarkCandidateEvidence lock timeout: %v", err)
	}
	if _, err := artSvc.RetireArtifact(ctx, alice, art.ArtifactID, "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("RetireArtifact lock timeout: %v", err)
	}
	if _, err := evSvc.CreateEvidence(ctx, alice, CreateEvidenceRequest{CaseID: c.CaseID, SourceKind: "artifact", SourceID: art.ArtifactID, Origin: "edr", AcquisitionMethod: "api", QualificationNote: "n"}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("CreateEvidence lock timeout: %v", err)
	}
	if _, _, err := evSvc.ContestEvidence(ctx, alice, ev.EvidenceID, "reason"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("ContestEvidence lock timeout: %v", err)
	}
	if _, _, err := evSvc.WithdrawEvidence(ctx, alice, ev.EvidenceID, "reason"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("WithdrawEvidence lock timeout: %v", err)
	}
	if _, err := fndSvc.AuthorFinding(ctx, alice, AuthorFindingRequest{CaseID: c.CaseID, Title: "F2", Summary: "S2", SupportingEvidenceIDs: []string{ev.EvidenceID}}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("AuthorFinding lock timeout: %v", err)
	}
	if _, err := fndSvc.SubmitForReview(ctx, alice, fnd.FindingID, "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("SubmitForReview lock timeout: %v", err)
	}
	if _, err := fndSvc.DisputeFinding(ctx, alice, fnd.FindingID, "r"); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("DisputeFinding lock timeout: %v", err)
	}
	if _, err := fndSvc.SupersedeFinding(ctx, alice, fnd.FindingID, "F3", "S3", "r", []string{ev.EvidenceID}); !errors.Is(err, ErrStoreLockTimeout) {
		t.Fatalf("SupersedeFinding lock timeout: %v", err)
	}

	// Lot 3 P1-2 regression: verified unlock ownership & stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(t.TempDir(), "cq-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&caseStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&caseFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireCaseStoreFileLock(ctx, racePath)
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
	atomic.StoreInt64(&caseStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&caseFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&caseStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&caseFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireCaseStoreFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireCaseStoreFileLock(context.Background(), storePath); !errors.Is(err, ErrStoreLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireCaseStoreFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireCaseStoreFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}
}
