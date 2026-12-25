package workqueue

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

func TestLot3CommandStoreMultiInstanceConcurrencyAndCAS(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "command-multi.json")

	storeA, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("storeA: %v", err)
	}
	storeB, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("storeB: %v", err)
	}

	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.Grant("bob", "tenant-a", "prod", fullCmdPerms()...)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner)
	auth.GrantOwnerService("bob", "tenant-a", "prod", OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner)
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	incSvcA, err := NewIncidentService(storeA, pol, nil, nil)
	if err != nil {
		t.Fatalf("incSvcA: %v", err)
	}
	incSvcA.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)
	incSvcB, err := NewIncidentService(storeB, pol, nil, nil)
	if err != nil {
		t.Fatalf("incSvcB: %v", err)
	}
	incSvcB.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth)

	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	bob := makeCmdCaller("bob", "tenant-a", "prod", DeploymentInternal)

	// Concurrent Incident creates across two independent FileCommandStore instances sharing one file: zero lost writes.
	const perInst = 6
	var wg sync.WaitGroup
	errCh := make(chan error, perInst*2)
	for i := 0; i < perInst; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, e := incSvcA.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{
				IncidentID: fmt.Sprintf("inc-a-%d", idx), Title: fmt.Sprintf("Incident A-%d", idx),
				SourceRef: "siem", SourceVersion: "v1",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			_, e := incSvcB.CreateOrDeduplicateIncident(ctx, bob, CreateIncidentRequest{
				IncidentID: fmt.Sprintf("inc-b-%d", idx), Title: fmt.Sprintf("Incident B-%d", idx),
				SourceRef: "edr", SourceVersion: "v1",
			})
			if e != nil {
				errCh <- e
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent CreateIncident error: %v", e)
	}

	listA := storeA.ListIncidents("tenant-a", "prod")
	listB := storeB.ListIncidents("tenant-a", "prod")
	if len(listA) != perInst*2 || len(listB) != perInst*2 {
		t.Fatalf("expected %d incidents visible from both instances, got A=%d B=%d", perInst*2, len(listA), len(listB))
	}

	// Competing CAS TransitionIncident across two instances on the same incident at revision 2: exactly 1 succeeds, 1 gets ErrCommandConflict.
	target := listA[0]
	if err := incSvcA.UpdateSourceFreshness(ctx, alice, Incident, target.IncidentID, liveTargetRev(incSvcA.store, alice, Incident, target.IncidentID), *freshOwnerSource(time.Now().UTC(), "siem"), "seed fresh for CAS"); err != nil {
		t.Fatalf("UpdateSourceFreshness: %v", err)
	}
	target, _ = storeA.GetIncident("tenant-a", "prod", target.IncidentID)
	var wins, conflicts int32
	var casWG sync.WaitGroup
	casWG.Add(2)
	go func() {
		defer casWG.Done()
		_, e := incSvcA.TransitionIncident(ctx, alice, TransitionIncidentRequest{
			IncidentID: target.IncidentID, ExpectedRevision: target.Revision,
			TargetState: IncidentTriaged, Rationale: "triage-a",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrCommandConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected error A: %v", e)
		}
	}()
	go func() {
		defer casWG.Done()
		_, e := incSvcB.TransitionIncident(ctx, bob, TransitionIncidentRequest{
			IncidentID: target.IncidentID, ExpectedRevision: target.Revision,
			TargetState: IncidentTriaged, Rationale: "triage-b",
		})
		if e == nil {
			atomic.AddInt32(&wins, 1)
		} else if errors.Is(e, ErrCommandConflict) {
			atomic.AddInt32(&conflicts, 1)
		} else {
			t.Errorf("unexpected error B: %v", e)
		}
	}()
	casWG.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 win + 1 ErrCommandConflict across competing CAS, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Verify CanonicalCommandOwner on instance B immediately sees Task created on instance A.
	tskSvcA, _ := NewTaskService(storeA, pol)
	tskSvcA.WithAuthorizer(auth).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	createdTask, err := tskSvcA.CreateTask(ctx, alice, CreateTaskRequest{
		TaskID: "tsk-multi-1", Title: "Follow up", ExpectedResult: "Verified",
		SourceKind: "incident", SourceID: target.IncidentID, IncidentID: target.IncidentID,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	gotTaskB, ok := storeB.GetTask("tenant-a", "prod", createdTask.TaskID)
	if !ok || gotTaskB.IncidentID != target.IncidentID {
		t.Fatalf("expected storeB to see task written by storeA, got ok=%v task=%+v", ok, gotTaskB)
	}

	if fi, err := os.Stat(storePath); err != nil {
		t.Fatalf("stat store: %v", err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("expected 0o600 permissions, got %o", fi.Mode().Perm())
	}
}

func TestLot3CommandStoreCMD11CorruptionValidation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	validInc := CommandIncidentRecord{
		IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		DeploymentMode: DeploymentInternal, Title: "Valid Incident", State: IncidentNew,
		SourceRef: "siem", SourceVersion: "v1", Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	validTask := CommandTaskRecord{
		TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
		DeploymentMode: DeploymentInternal, Title: "Valid Task", ExpectedResult: "Done",
		SourceKind: "incident", SourceID: "inc-1", IncidentID: "inc-1", State: TaskOpen,
		Revision: 1, CreatedAt: now, UpdatedAt: now,
	}

	writeSnap := func(t *testing.T, snap commandStoreSnapshot) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "corrupt-cmd.json")
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return p
	}

	past := now.Add(-time.Minute)
	earlier := now.Add(-2 * time.Minute)
	cases := []struct {
		name string
		snap commandStoreSnapshot
	}{
		{
			name: "incident updated_at precedes created_at",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: past,
				}},
			},
		},
		{
			name: "closed incident missing close_reason",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentClosed,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "non-closed incident with duplicate_of_id",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{
					validInc,
					{
						IncidentID: "inc-2", TenantRef: "tenant-a", EnvironmentRef: "prod",
						DeploymentMode: DeploymentInternal, Title: "T2", State: IncidentTriaged,
						DuplicateOfID: "inc-1", Revision: 1, CreatedAt: now, UpdatedAt: now,
					},
				},
			},
		},
		{
			name: "incident duplicate chain",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{
					validInc,
					{
						IncidentID: "inc-2", TenantRef: "tenant-a", EnvironmentRef: "prod",
						DeploymentMode: DeploymentInternal, Title: "T2", State: IncidentClosed,
						DuplicateOfID: "inc-1", CloseReason: "dup1", Revision: 1, CreatedAt: now, UpdatedAt: now,
					},
					{
						IncidentID: "inc-3", TenantRef: "tenant-a", EnvironmentRef: "prod",
						DeploymentMode: DeploymentInternal, Title: "T3", State: IncidentClosed,
						DuplicateOfID: "inc-2", CloseReason: "dup2", Revision: 1, CreatedAt: now, UpdatedAt: now,
					},
				},
			},
		},
		{
			name: "incident self duplicate",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentClosed,
					DuplicateOfID: "inc-1", CloseReason: "self", Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "incident references missing alert",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					AlertIDs: []string{"al-missing"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "incident references missing sla policy",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					SLAPolicyID: "pol-missing", Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "incident linked to missing task",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					LinkedTaskIDs: []string{"tsk-missing"}, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "incident unclosed non-final ownership period",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					OwnershipHistory: []OwnershipPeriod{
						{OwnerRef: "alice", StartedAt: earlier, ChangedBy: "alice"},
						{OwnerRef: "bob", StartedAt: now, ChangedBy: "alice"},
					},
				}},
			},
		},
		{
			name: "incident ownership period ended_at precedes started_at",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					OwnershipHistory: []OwnershipPeriod{
						{OwnerRef: "alice", StartedAt: now, EndedAt: &earlier, ChangedBy: "alice"},
					},
				}},
			},
		},
		{
			name: "incident sla pause resumed_at precedes paused_at",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					SLAPauses: []SLAPauseInterval{
						{PausedAt: now, ResumedAt: &earlier, ActorRef: "alice"},
					},
				}},
			},
		},
		{
			name: "incident non-monotonic audit timestamps",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					AuditTrail: []CommandAuditEntry{
						{AuditID: "aud-1", Timestamp: now, ActorRef: "alice", Action: "a"},
						{AuditID: "aud-2", Timestamp: earlier, ActorRef: "alice", Action: "b"},
					},
				}},
			},
		},
		{
			name: "terminal task missing close_reason",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents:     []CommandIncidentRecord{validInc},
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
					SourceKind: "standalone", State: TaskDone, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "task referencing missing incident",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
					SourceKind: "incident", SourceID: "inc-missing", IncidentID: "inc-missing",
					State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "task dependency cycle",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents:     []CommandIncidentRecord{validInc},
				Tasks: []CommandTaskRecord{
					{
						TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
						DeploymentMode: DeploymentInternal, Title: "T1", ExpectedResult: "E1",
						SourceKind: "standalone", State: TaskOpen, DependsOnTaskIDs: []string{"tsk-2"},
						Revision: 1, CreatedAt: now, UpdatedAt: now,
					},
					{
						TaskID: "tsk-2", TenantRef: "tenant-a", EnvironmentRef: "prod",
						DeploymentMode: DeploymentInternal, Title: "T2", ExpectedResult: "E2",
						SourceKind: "standalone", State: TaskOpen, DependsOnTaskIDs: []string{"tsk-1"},
						Revision: 1, CreatedAt: now, UpdatedAt: now,
					},
				},
			},
		},
		{
			name: "task self dependency",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T1", ExpectedResult: "E1",
					SourceKind: "standalone", State: TaskOpen, DependsOnTaskIDs: []string{"tsk-1"},
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "task missing dependency",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T1", ExpectedResult: "E1",
					SourceKind: "standalone", State: TaskOpen, DependsOnTaskIDs: []string{"tsk-missing"},
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "orphan canonical ownership for missing incident",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				CanonicalOwnership: []CanonicalOwnershipRecord{{
					Kind: Incident, ObjectID: "inc-missing", TenantRef: "tenant-a", EnvironmentRef: "prod",
					ProductOwner: "alice", RegisterSource: "cmdb", RegisterVersion: "v1", IdentityStatus: "resolved",
				}},
			},
		},
		{
			name: "orphan escalation for missing task",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents:     []CommandIncidentRecord{validInc},
				Tasks:         []CommandTaskRecord{validTask},
				Escalations: []EscalationRecord{{
					EscalationID: "esc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					TargetKind: Task, TargetID: "tsk-missing", Type: EscalationFunctional,
					State: EscalationSent, InitiatedBy: "alice", TargetRecipientRef: "bob",
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "bulk job retry cycle",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				BulkJobs: []BulkJobRecord{
					{JobID: "bj-1", PreviewID: "bp-1", TenantRef: "tenant-a", EnvironmentRef: "prod", ActorRef: "alice", State: "completed", RetryOfJobID: "bj-2"},
					{JobID: "bj-2", PreviewID: "bp-2", TenantRef: "tenant-a", EnvironmentRef: "prod", ActorRef: "alice", State: "completed", RetryOfJobID: "bj-1"},
				},
			},
		},
		{
			name: "bulk job missing retry parent",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				BulkJobs: []BulkJobRecord{
					{JobID: "bj-1", PreviewID: "bp-1", TenantRef: "tenant-a", EnvironmentRef: "prod", ActorRef: "alice", State: "completed", RetryOfJobID: "bj-missing"},
				},
			},
		},
		{
			name: "incident invalid owner_ref",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					OwnerRef: "bad owner/id", Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "incident unclosed non-final sla pause",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					SLAPauses: []SLAPauseInterval{
						{PausedAt: earlier, ActorRef: "alice"},
						{PausedAt: now, ActorRef: "alice"},
					},
				}},
			},
		},
		{
			name: "incident duplicate audit id",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Incidents: []CommandIncidentRecord{{
					IncidentID: "inc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", State: IncidentNew,
					Revision: 1, CreatedAt: now, UpdatedAt: now,
					AuditTrail: []CommandAuditEntry{
						{AuditID: "aud-1", Timestamp: earlier, ActorRef: "alice", Action: "a"},
						{AuditID: "aud-1", Timestamp: now, ActorRef: "alice", Action: "b"},
					},
				}},
			},
		},
		{
			name: "task updated_at precedes created_at",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
					SourceKind: "standalone", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: earlier,
				}},
			},
		},
		{
			name: "task referencing missing source alert",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
					SourceKind: "alert", SourceID: "al-missing", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "task referencing missing sla policy",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Tasks: []CommandTaskRecord{{
					TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
					SourceKind: "standalone", SLAPolicyID: "pol-missing", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "orphan canonical ownership for missing task",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				CanonicalOwnership: []CanonicalOwnershipRecord{{
					Kind: Task, ObjectID: "tsk-missing", TenantRef: "tenant-a", EnvironmentRef: "prod",
					ProductOwner: "alice", RegisterSource: "cmdb", RegisterVersion: "v1", IdentityStatus: "resolved",
				}},
			},
		},
		{
			name: "orphan escalation for missing incident",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Escalations: []EscalationRecord{{
					EscalationID: "esc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					TargetKind: Incident, TargetID: "inc-missing", Type: EscalationFunctional,
					State: EscalationSent, InitiatedBy: "alice", TargetRecipientRef: "bob",
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "escalation invalid target kind",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				Escalations: []EscalationRecord{{
					EscalationID: "esc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					TargetKind: Kind("unknown"), TargetID: "x", Type: EscalationFunctional,
					State: EscalationSent, InitiatedBy: "alice", TargetRecipientRef: "bob",
					Revision: 1, CreatedAt: now, UpdatedAt: now,
				}},
			},
		},
		{
			name: "saved view updated_at precedes created_at",
			snap: commandStoreSnapshot{
				SchemaVersion: 1,
				SavedViews: []CommandSavedViewRecord{{
					ViewID: "sv-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
					Name: "V", OwnerRef: "alice", BaseView: All, Version: "v1",
					Revision: 1, CreatedAt: now, UpdatedAt: earlier,
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSnap(t, tc.snap)
			if _, err := NewFileCommandStore(p); !errors.Is(err, ErrCommandStoreInvalid) {
				t.Fatalf("expected ErrCommandStoreInvalid for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestLot3CommandStoreStaleLockRecoveryAndTimeout(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "cmd-lock.json")
	lockPath := storePath + ".lock"

	if err := os.WriteFile(lockPath, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)
	atomic.StoreInt64(&cmdStaleFileLockTTLOverride, int64(20*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&cmdStaleFileLockTTLOverride, 0) })

	unlock, err := acquireCommandFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected stale lock recovery, got %v", err)
	}
	unlock()

	atomic.StoreInt64(&cmdStaleFileLockTTLOverride, int64(10*time.Second))
	atomic.StoreInt64(&cmdFileLockTimeoutOverride, int64(30*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&cmdFileLockTimeoutOverride, 0) })

	hold, err := acquireCommandFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer hold()

	if _, err := acquireCommandFileLock(context.Background(), storePath); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("expected ErrCommandLockTimeout, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireCommandFileLock(canceledCtx, storePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireCommandFileLock(context.Background(), ""); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected invalid lock path error, got %v", err)
	}
	if err := syncCommandStoreDir(filepath.Join(t.TempDir(), "nonexistent-dir")); err == nil {
		t.Fatal("expected syncCommandStoreDir error for nonexistent dir")
	}

	// Lock timeout & corrupt-reload fail-closed paths on FileCommandStore constructors and readers.
	if _, err := NewFileCommandStore(storePath); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected NewFileCommandStore lock timeout wrapped as ErrCommandStoreInvalid, got %v", err)
	}
	hold()

	store, err := NewFileCommandStore(storePath)
	if err != nil {
		t.Fatalf("NewFileCommandStore after unlock: %v", err)
	}
	// Corrupt snapshot on disk -> all Get/List readers fail closed without returning stale cache.
	if err := os.WriteFile(storePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt store: %v", err)
	}
	if _, ok := store.GetIncident("t", "e", "i"); ok {
		t.Fatal("expected GetIncident false on corrupt store")
	}
	if got := store.ListIncidents("t", "e"); got != nil {
		t.Fatalf("expected nil ListIncidents on corrupt store, got %v", got)
	}
	if _, ok := store.GetTask("t", "e", "k"); ok {
		t.Fatal("expected GetTask false on corrupt store")
	}
	if got := store.ListTasks("t", "e"); got != nil {
		t.Fatalf("expected nil ListTasks on corrupt store, got %v", got)
	}
	if _, ok := store.GetAlert("t", "e", "a"); ok {
		t.Fatal("expected GetAlert false on corrupt store")
	}
	if _, ok := store.GetEscalation("t", "e", "e1"); ok {
		t.Fatal("expected GetEscalation false on corrupt store")
	}
	if _, ok := store.GetSavedView("t", "e", "v1"); ok {
		t.Fatal("expected GetSavedView false on corrupt store")
	}
	if _, ok := store.GetBulkJob("t", "e", "b1"); ok {
		t.Fatal("expected GetBulkJob false on corrupt store")
	}

	// cmdWriteBoundedRegularSnapshot error guards (directory target + size limit exceeded).
	if err := cmdWriteBoundedRegularSnapshot(t.TempDir(), ".cmdr-test-*.tmp", map[string]string{"a": "b"}, 1024); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected ErrCommandStoreInvalid writing to directory, got %v", err)
	}
	if err := cmdWriteBoundedRegularSnapshot(filepath.Join(t.TempDir(), "small.json"), ".cmdr-test-*.tmp", map[string]string{"a": "0123456789abcdef"}, 8); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected ErrCommandStoreInvalid on oversized payload, got %v", err)
	}

	// Ownership history bad owner_ref & team_ref + invalid pause actor + persistLocked graph guard.
	now := time.Now().UTC()
	if err := validateCommandOwnershipHistory([]OwnershipPeriod{{OwnerRef: "bad owner", StartedAt: now, ChangedBy: "alice"}}); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected bad owner_ref error, got %v", err)
	}
	if err := validateCommandOwnershipHistory([]OwnershipPeriod{{TeamRef: "*", StartedAt: now, ChangedBy: "alice"}}); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected bad team_ref error, got %v", err)
	}
	if err := validateCommandSLAPauses([]SLAPauseInterval{{PausedAt: time.Time{}, ActorRef: "alice"}}); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected zero paused_at error, got %v", err)
	}
	if err := validateCommandAuditTrail([]CommandAuditEntry{{AuditID: "", ActorRef: "alice"}}); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected invalid audit id error, got %v", err)
	}
	// persistLocked refuses to write a corrupt in-memory graph to disk.
	guardPath := filepath.Join(t.TempDir(), "guard.json")
	guardStore, err := NewFileCommandStore(guardPath)
	if err != nil {
		t.Fatalf("guardStore: %v", err)
	}
	guardStore.incidents[cmdScopedKey{"tenant-a", "prod", "inc-bad"}] = CommandIncidentRecord{
		IncidentID: "inc-bad", TenantRef: "tenant-a", EnvironmentRef: "prod",
		DeploymentMode: DeploymentInternal, Title: "Bad", State: IncidentClosed,
		CloseReason: "", Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := guardStore.persistLocked(); !errors.Is(err, ErrCommandStoreInvalid) {
		t.Fatalf("expected persistLocked to reject invalid closed incident, got %v", err)
	}
	// Additional CMD-11 graph validation branches on Task/SavedView/Escalation/BulkJob.
	badSnaps := []commandStoreSnapshot{
		{
			SchemaVersion: 1,
			Tasks: []CommandTaskRecord{{
				TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
				SourceKind: "standalone", OwnerRef: "bad owner", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
			}},
		},
		{
			SchemaVersion: 1,
			Tasks: []CommandTaskRecord{{
				TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
				SourceKind: "standalone", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				OwnershipHistory: []OwnershipPeriod{{StartedAt: time.Time{}, ChangedBy: "alice"}},
			}},
		},
		{
			SchemaVersion: 1,
			Tasks: []CommandTaskRecord{{
				TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
				SourceKind: "standalone", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				SLAPauses: []SLAPauseInterval{{PausedAt: time.Time{}, ActorRef: "alice"}},
			}},
		},
		{
			SchemaVersion: 1,
			Tasks: []CommandTaskRecord{{
				TaskID: "tsk-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				DeploymentMode: DeploymentInternal, Title: "T", ExpectedResult: "E",
				SourceKind: "standalone", State: TaskOpen, Revision: 1, CreatedAt: now, UpdatedAt: now,
				AuditTrail: []CommandAuditEntry{{AuditID: "", ActorRef: "alice"}},
			}},
		},
		{
			SchemaVersion: 1,
			SavedViews: []CommandSavedViewRecord{{
				ViewID: "sv-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				Name: "V", OwnerRef: "alice", BaseView: All, Version: "v1", Revision: 1,
				AuditTrail: []CommandAuditEntry{{AuditID: "", ActorRef: "alice"}},
			}},
		},
		{
			SchemaVersion: 1,
			Escalations: []EscalationRecord{{
				EscalationID: "esc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				TargetKind: Incident, TargetID: "inc-1", Type: EscalationFunctional,
				State: EscalationSent, InitiatedBy: "alice", TargetRecipientRef: "bob",
				Revision: 1, CreatedAt: now, UpdatedAt: now.Add(-time.Minute),
			}},
		},
		{
			SchemaVersion: 1,
			Escalations: []EscalationRecord{{
				EscalationID: "esc-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				TargetKind: Incident, TargetID: "inc-1", Type: EscalationFunctional,
				State: EscalationSent, InitiatedBy: "alice", TargetRecipientRef: "bob",
				Revision: 1, CreatedAt: now, UpdatedAt: now,
				AuditTrail: []CommandAuditEntry{{AuditID: "", ActorRef: "alice"}},
			}},
		},
		{
			SchemaVersion: 1,
			BulkJobs: []BulkJobRecord{{
				JobID: "bj-1", PreviewID: "bp-1", TenantRef: "tenant-a", EnvironmentRef: "prod",
				ActorRef: "alice", State: "completed",
				AuditTrail: []CommandAuditEntry{{AuditID: "", ActorRef: "alice"}},
			}},
		},
	}
	for i, bs := range badSnaps {
		if _, err := validateCommandSnapshotGraph(bs); !errors.Is(err, ErrCommandStoreInvalid) {
			t.Fatalf("badSnap[%d]: expected ErrCommandStoreInvalid, got %v", i, err)
		}
	}

	// Held lock fails closed across Command services (Incident, Task, SavedView, Assignment, SLA, Freshness, Escalation, Owner).
	svcPath := filepath.Join(t.TempDir(), "cmd-svc-lock.json")
	svcStore, err := NewFileCommandStore(svcPath)
	if err != nil {
		t.Fatalf("svcStore: %v", err)
	}
	pol := &stubCmdPolicy{}
	auth := newStubCmdAuth()
	auth.Grant("alice", "tenant-a", "prod", fullCmdPerms()...)
	auth.GrantOwnerService("alice", "tenant-a", "prod", OwnerDomainAlertProducer, OwnerDomainFreshnessPublisher, OwnerDomainOwnershipRegister, OwnerDomainSLAPolicyOwner)
	idRes := newDefaultStubCmdIdentityResolver("tenant-a", "prod")
	owner, _ := NewCanonicalCommandOwner(svcStore, auth, nil)
	incSvc, _ := NewIncidentService(svcStore, pol, nil, nil)
	incSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth)
	tskSvc, _ := NewTaskService(svcStore, pol)
	tskSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	queueSvc, _ := NewCommandQueueService(svcStore, owner, pol)
	queueSvc.WithAuthorizer(owner)
	assignSvc, _ := NewAssignmentService(svcStore, pol)
	assignSvc.WithAuthorizer(owner).WithIdentityResolver(idRes)
	ownSvc, _ := NewOwnershipService(svcStore, pol)
	ownSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	slaSvc, _ := NewSLAService(svcStore, pol)
	slaSvc.WithAuthorizer(owner).WithOwnerServiceAuthorizer(auth).WithIdentityResolver(idRes)
	escSvc, _ := NewEscalationService(svcStore, pol, nil, nil)
	escSvc.WithAuthorizer(owner).WithIdentityResolver(idRes)
	alice := makeCmdCaller("alice", "tenant-a", "prod", DeploymentInternal)
	ctx := context.Background()

	hSvc, err := acquireCommandFileLock(ctx, svcPath)
	if err != nil {
		t.Fatalf("hSvc: %v", err)
	}
	defer hSvc()
	if _, err := owner.List(ctx, "tenant-a", "prod"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("owner.List lock timeout: %v", err)
	}
	if _, err := incSvc.IngestAlertOrSignal(ctx, alice, IngestAlertRequest{AlertID: "al-1", Kind: "alert", DedupKey: "k1", Severity: "low", Status: "open", SourceRef: "s", SourceVersion: "v1", ObservedAt: now}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("IngestAlertOrSignal lock timeout: %v", err)
	}
	if _, err := incSvc.CreateOrDeduplicateIncident(ctx, alice, CreateIncidentRequest{IncidentID: "inc-l", Title: "L", SourceRef: "s", SourceVersion: "v1"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("CreateOrDeduplicateIncident lock timeout: %v", err)
	}
	if _, err := incSvc.TransitionIncident(ctx, alice, TransitionIncidentRequest{IncidentID: "inc-l", ExpectedRevision: 1, TargetState: IncidentTriaged, Rationale: "r"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("TransitionIncident lock timeout: %v", err)
	}
	if _, err := tskSvc.CreateTask(ctx, alice, CreateTaskRequest{TaskID: "tsk-l", Title: "L", ExpectedResult: "E", SourceKind: "standalone"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("CreateTask lock timeout: %v", err)
	}
	if _, err := tskSvc.AddDependency(ctx, alice, "tsk-l", liveTargetRev(tskSvc.store, alice, Task, "tsk-l"), "tsk-d", "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("AddDependency lock timeout: %v", err)
	}
	if _, err := tskSvc.TransitionTask(ctx, alice, "tsk-l", 1, TaskReopened, "", "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("TransitionTask(Reopened) lock timeout: %v", err)
	}
	if _, err := tskSvc.CloseTask(ctx, alice, CloseTaskRequest{TaskID: "tsk-l", ExpectedRevision: 1, TerminalState: TaskDone, Outcome: "ok", CloseReason: "done"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("CloseTask lock timeout: %v", err)
	}
	if _, err := queueSvc.SaveView(ctx, alice, SaveCommandViewRequest{ViewID: "sv-l", Name: "V", BaseView: All, Version: "v1"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("SaveView lock timeout: %v", err)
	}
	if _, err := queueSvc.RevokeView(ctx, alice, "sv-l", liveSavedViewRev(queueSvc.store, alice, "sv-l"), "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("RevokeView lock timeout: %v", err)
	}
	if _, err := queueSvc.AcknowledgeStaleness(ctx, alice, Incident, "inc-l", liveTargetRev(queueSvc.store, alice, Incident, "inc-l"), "r", false); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("AcknowledgeStaleness lock timeout: %v", err)
	}
	if err := assignSvc.mutateTargetWithOptions(ctx, alice, Incident, "inc-l", 1, false, "a", "CAP-CMD-103", "r", func(*CommandIncidentRecord, time.Time) error { return nil }, nil); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("mutateTargetWithOptions lock timeout: %v", err)
	}
	// Lot 3 P2-1 regression: mutateTargetWithOptions MUST honor caller ctx cancellation during file-lock contention!
	canceledMutCtx, cancelMut := context.WithCancel(ctx)
	cancelMut()
	if err := assignSvc.mutateTargetWithOptions(canceledMutCtx, alice, Incident, "inc-l", 1, false, "a", "CAP-CMD-103", "r", func(*CommandIncidentRecord, time.Time) error { return nil }, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("P2-1: expected context.Canceled in mutateTargetWithOptions, got %v", err)
	}
	if _, err := ownSvc.RegisterCanonicalOwnership(ctx, alice, RegisterCanonicalOwnershipRequest{Kind: Incident, ObjectID: "inc-l", ProductOwner: "alice", RegisterSource: "cmdb", RegisterVersion: "v1", IdentityStatus: "resolved"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("RegisterCanonicalOwnership lock timeout: %v", err)
	}
	if _, err := slaSvc.RegisterPolicy(ctx, alice, SLAPolicyRecord{PolicyID: "pol-l", Version: "v1", PolicySource: "s", CalendarSource: "c", Timezone: "UTC", TargetSeconds: 60}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("RegisterPolicy lock timeout: %v", err)
	}
	if _, err := slaSvc.CreateBreachFollowUp(ctx, alice, Incident, "inc-l", liveTargetRev(slaSvc.store, alice, Incident, "inc-l"), "bob", "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("CreateBreachFollowUp lock timeout: %v", err)
	}
	if _, err := escSvc.CreateEscalation(ctx, alice, CreateEscalationRequest{TargetKind: Incident, TargetID: "inc-l", Type: EscalationFunctional, TargetRecipientRef: "bob", DeadlineAt: now.Add(time.Hour), Rationale: "r"}); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("CreateEscalation lock timeout: %v", err)
	}
	if _, err := escSvc.AcceptEscalation(ctx, alice, "esc-l", liveEscRev(escSvc.store, alice, "esc-l"), true, "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("AcceptEscalation lock timeout: %v", err)
	}
	if _, err := escSvc.DeclineOrReturnEscalation(ctx, alice, "esc-l", liveEscRev(escSvc.store, alice, "esc-l"), EscalationDeclined, "r"); !errors.Is(err, ErrCommandLockTimeout) {
		t.Fatalf("DeclineOrReturnEscalation lock timeout: %v", err)
	}

	// Lot 3 P1-2 regression: verified unlock ownership & stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(t.TempDir(), "wq-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&cmdStaleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&cmdFileLockTimeoutOverride, int64(5*time.Second))
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireCommandFileLock(ctx, racePath)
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
	atomic.StoreInt64(&cmdStaleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&cmdFileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&cmdStaleFileLockTTLOverride, 0)
		atomic.StoreInt64(&cmdFileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireCommandFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireCommandFileLock(context.Background(), storePath); !errors.Is(err, ErrCommandLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireCommandFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireCommandFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}
}
