package investigationtimeline

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type f01ToggleSourceAuth struct {
	revoked map[string]bool
}

func (a *f01ToggleSourceAuth) ResolveSourceIdentity(_ context.Context, tenantRef, envRef, caseID, sourceRef string) (SourceOwnerIdentity, error) {
	return SourceOwnerIdentity{
		Reference: sourceRef, Kind: "artifact", ObjectID: sourceRef,
		Tenant: tenantRef, Environment: envRef, CaseID: caseID,
	}, nil
}

func (a *f01ToggleSourceAuth) AuthorizeSourceRead(_ context.Context, _ PrincipalIdentity, ident SourceOwnerIdentity, _ string) (string, error) {
	if a.revoked[ident.Reference] {
		return "deny", nil
	}
	return "allow", nil
}

type f01AllowCaseAuth struct{}

func (f01AllowCaseAuth) ListCasesForScope(_ context.Context, _, _ string) ([]string, error) {
	return []string{"case-tl-1"}, nil
}
func (f01AllowCaseAuth) AuthorizeCaseRead(_ context.Context, _ PrincipalIdentity, _ string) (string, error) {
	return "allow", nil
}

type f01AllowPolicy struct{}

func (f01AllowPolicy) CheckClass2Authority(_ context.Context, _ TimelineClass2Request) (bool, string, error) {
	return true, "allow", nil
}

// TestF01_TimelineDisputeEntryScrubsUnauthorizedSuccessor verifies that DisputeEntry scrubs
// SupersededByID when the successor timeline entry's backing source has been revoked (F01).
func TestF01_TimelineDisputeEntryScrubsUnauthorizedSuccessor(t *testing.T) {
	ctx := context.Background()
	store, err := NewFileTimelineEntryStore(filepath.Join(t.TempDir(), "timeline.json"))
	if err != nil {
		t.Fatalf("NewFileTimelineEntryStore: %v", err)
	}
	srcAuth := &f01ToggleSourceAuth{revoked: map[string]bool{}}
	svc, err := NewTimelineMutationService(store, f01AllowPolicy{}, f01AllowCaseAuth{}, srcAuth)
	if err != nil {
		t.Fatalf("NewTimelineMutationService: %v", err)
	}
	prin := PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{PermTimelineManage, "perm.investigate.case.read", "perm.investigate.artifact.read"},
	}
	now := time.Now().UTC().Truncate(time.Second)
	e1, err := svc.CreateEntry(ctx, prin, CreateTimelineEntryRequest{
		CaseID: "case-tl-1", Kind: "observed", SourceTime: now.Add(-time.Minute).Format(time.RFC3339),
		Timezone: "UTC", SourceRef: "artifact:art-1", Provenance: "sensor-edr", Description: "first entry", Rationale: "create",
	})
	if err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	succ, err := svc.CorrectEntry(ctx, prin, CorrectTimelineEntryRequest{
		PredecessorID: e1.Entry.ID, ExpectedRevision: e1.Revision,
		Kind: "observed", SourceTime: now.Format(time.RFC3339), Timezone: "UTC",
		SourceRef: "artifact:art-2", Provenance: "sensor-edr", Description: "corrected entry", Reason: "replace source",
	})
	if err != nil {
		t.Fatalf("CorrectEntry: %v", err)
	}
	e1Updated, ok := store.Get("tenant-a", e1.Entry.ID)
	if !ok || e1Updated.SupersededByID != succ.Entry.ID {
		t.Fatalf("expected original SupersededByID=%s, got %q", succ.Entry.ID, e1Updated.SupersededByID)
	}

	// Revoke successor's source artifact:art-2 -> disputing e1 MUST scrub SupersededByID from returned copy!
	srcAuth.revoked["artifact:art-2"] = true
	disputed, err := svc.DisputeEntry(ctx, prin, e1.Entry.ID, "contesting timestamp")
	if err != nil {
		t.Fatalf("DisputeEntry: %v", err)
	}
	if disputed.SupersededByID != "" {
		t.Fatalf("F01 regression: DisputeEntry leaked revoked successor ID %q", disputed.SupersededByID)
	}
	// Restore art-2 and revoke predecessor's source artifact:art-1 -> disputing succ MUST scrub Entry.Supersedes (P1-5)!
	srcAuth.revoked["artifact:art-2"] = false
	srcAuth.revoked["artifact:art-1"] = true
	disputedSucc, err := svc.DisputeEntry(ctx, prin, succ.Entry.ID, "contesting corrected entry")
	if err != nil {
		t.Fatalf("DisputeEntry succ: %v", err)
	}
	if disputedSucc.Entry.Supersedes != "" {
		t.Fatalf("F01 P1-5 regression: DisputeEntry leaked revoked predecessor Entry.Supersedes %q", disputedSucc.Entry.Supersedes)
	}
	// Canonical store record keeps immutable lineage untouched.
	storedSucc, ok := store.Get("tenant-a", succ.Entry.ID)
	if !ok || storedSucc.Entry.Supersedes != e1.Entry.ID {
		t.Fatalf("expected canonical store Entry.Supersedes=%s untouched, got %q", e1.Entry.ID, storedSucc.Entry.Supersedes)
	}
}
