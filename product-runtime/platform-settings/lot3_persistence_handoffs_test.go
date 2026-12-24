package platformsettings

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

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestLot3_SET02_DurableAuthenticatedExternalHandoffs(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	clock := now
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "secrets-set02.json")

	store, err := NewFileSecretReferenceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	ownerAuth := NewDefaultTechnicalOwnerAuthorizer()
	ownerAuth.AuthorizeOwner("vault-sec-owner", "tenant-a", "env-prod", "rotate-underlying-secret")
	ownerAuth.AuthorizeOwner("vault-sec-owner", "tenant-a", "env-prod", "revoke-underlying-credential")

	svc, _, _ := newTestConfiguredSecretService(store, func() time.Time { return clock })
	svc.WithTechnicalOwnerAuthorizer(ownerAuth).WithHandoffTTL(30 * time.Minute)

	admin := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "su-set02")
	readerDev := NewAuthContext("reader-dev", "tenant-a", PermPlatformSettingsSecretRefRead).
		WithEnvironment("env-dev", "env-dev")

	// Register two active secrets in env-prod.
	for _, refID := range []string{"sec-h1", "sec-h2"} {
		if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
			TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: refID,
			Purpose: "external credential", SecretType: "api-token", OpaqueLocator: "opaque:" + refID,
			InitialState: SecretRefStateActive,
		}); err != nil {
			t.Fatalf("register %s failed: %v", refID, err)
		}
	}

	// 1. Prepare handoff with idempotency key & expiration; verify durable persistence across reopen.
	handoff, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "vault-sec-owner",
		Constraints: []string{"zero-plaintext"}, Reason: "scheduled rotation",
		IdempotencyKey: "idem-rot-1",
	})
	if err != nil || handoff == nil || handoff.Status != HandoffStatusPrepared || handoff.ExpiresAt.IsZero() {
		t.Fatalf("SET-02: expected durable prepared handoff, got %#v err=%v", handoff, err)
	}

	// Idempotent prepare returns exact same persisted handoff; conflicting idempotency key fails!
	handoffDup, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "vault-sec-owner",
		Reason: "retry", IdempotencyKey: "idem-rot-1",
	})
	if err != nil || handoffDup.HandoffID != handoff.HandoffID {
		t.Fatalf("SET-02: idempotent handoff prepare mismatch: %#v vs %#v err=%v", handoffDup, handoff, err)
	}
	if _, err := svc.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "vault-sec-owner",
		Reason: "conflict", IdempotencyKey: "idem-rot-1",
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("SET-02: conflicting idempotency_key must fail with ErrAlreadyExists, got %v", err)
	}

	// Reopen store in a brand-new service instance -> handoff must survive restart and respect env isolation!
	reopened, err := NewFileSecretReferenceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	svc2, _, _ := newTestConfiguredSecretService(reopened, func() time.Time { return clock })
	svc2.WithTechnicalOwnerAuthorizer(ownerAuth)

	gotH, err := svc2.GetExternalOperationHandoff(ctx, admin, "tenant-a", "env-prod", handoff.HandoffID)
	if err != nil || gotH.HandoffID != handoff.HandoffID || gotH.Status != HandoffStatusPrepared {
		t.Fatalf("SET-02: reopened handoff lookup failed: %#v err=%v", gotH, err)
	}
	if _, err := svc2.GetExternalOperationHandoff(ctx, readerDev, "tenant-a", "", handoff.HandoffID); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("SET-02/SET-07: cross-env handoff lookup must fail uniformly with ErrHandoffNotFound, got %v", err)
	}
	devList, err := svc2.ListExternalOperationHandoffs(ctx, readerDev, "tenant-a", "")
	if err != nil || len(devList) != 0 {
		t.Fatalf("SET-02/SET-07: env-dev reader must not list env-prod handoffs, got %#v err=%v", devList, err)
	}
	prodList, err := svc2.ListExternalOperationHandoffs(ctx, admin, "tenant-a", "sec-h1")
	if err != nil || len(prodList) != 1 {
		t.Fatalf("SET-02: env-prod admin must list 1 handoff, got %#v err=%v", prodList, err)
	}

	// 2. Unauthenticated technical owner (self-declared req.TechnicalOwner only!) MUST FAIL CLOSED.
	if _, err := svc2.RecordObservedExternalOutcome(ctx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "unauthenticated claim", ObservedAt: clock,
	}); !errors.Is(err, ErrUnauthorizedTechnicalOwner) {
		t.Fatalf("SET-02: self-declared technical_owner without server auth ctx must fail closed, got %v", err)
	}

	// 3. Mismatched authenticated technical owner, unregistered owner, unknown handoff, wrong ref/op, pre-dated timestamp -> ALL FAIL CLOSED!
	wrongOwnerCtx := withTestTechnicalOwner(ctx, "rogue-owner", "tenant-a", "env-prod", "rotate-underlying-secret")
	if _, err := svc2.RecordObservedExternalOutcome(wrongOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "spoofed owner", ObservedAt: clock,
	}); !errors.Is(err, ErrUnauthorizedTechnicalOwner) {
		t.Fatalf("SET-02: mismatched authenticated owner must fail closed, got %v", err)
	}

	validOwnerCtx := withTestTechnicalOwner(ctx, "vault-sec-owner", "tenant-a", "env-prod", "rotate-underlying-secret", "revoke-underlying-credential")
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: "hnd-unknown-fabricated", TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "unknown handoff", ObservedAt: clock,
	}); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("SET-02: unknown handoff must fail with ErrHandoffNotFound, got %v", err)
	}
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "wrong ref", ObservedAt: clock,
	}); !errors.Is(err, ErrHandoffMismatch) {
		t.Fatalf("SET-02: handoff targeting sec-h1 applied to sec-h2 must fail with ErrHandoffMismatch, got %v", err)
	}
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "revoke-underlying-credential", Result: "success", Summary: "wrong op", ObservedAt: clock,
	}); !errors.Is(err, ErrHandoffMismatch) {
		t.Fatalf("SET-02: mismatched handoff operation must fail with ErrHandoffMismatch, got %v", err)
	}
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "time travel",
		ObservedAt: now.Add(-time.Minute),
	}); !errors.Is(err, ErrInvalidTimestamp) {
		t.Fatalf("SET-02: observed_at preceding prepared_at must fail with ErrInvalidTimestamp, got %v", err)
	}

	// Revoking owner authority before outcome blocks recording; restoring allows it.
	ownerAuth.RevokeOwner("vault-sec-owner", "tenant-a", "env-prod", "rotate-underlying-secret")
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "revoked owner", ObservedAt: clock,
	}); !errors.Is(err, ErrUnauthorizedTechnicalOwner) {
		t.Fatalf("SET-02: revoked technical owner must fail closed, got %v", err)
	}
	ownerAuth.AuthorizeOwner("vault-sec-owner", "tenant-a", "env-prod", "rotate-underlying-secret")

	// 4. Valid authenticated outcome succeeds, persists completed handoff, supports idempotent replay, and rejects conflicting replay!
	clock = now.Add(2 * time.Minute)
	updated, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success",
		Summary: "rotated externally", EvidenceRef: "ext-ev-001", IdempotencyKey: "out-idem-1",
		ObservedAt: clock,
	})
	if err != nil || updated.Version != 2 || updated.ExternalRotationStatus != ExternalOpStatusObservedSuccess {
		t.Fatalf("SET-02: valid authenticated outcome failed: %#v err=%v", updated, err)
	}
	// Identical replay succeeds idempotently WITHOUT incrementing version!
	replayed, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 1,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success",
		Summary: "rotated externally", EvidenceRef: "ext-ev-001", IdempotencyKey: "out-idem-1",
		ObservedAt: clock,
	})
	if err != nil || replayed.Version != 2 {
		t.Fatalf("SET-02: idempotent replay must return existing state v2, got %#v err=%v", replayed, err)
	}
	// Conflicting replay MUST fail with ErrHandoffAlreadyCompleted!
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h1", ExpectedVersion: 2,
		HandoffID: handoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "error",
		Summary: "conflicting result", IdempotencyKey: "out-idem-2", ObservedAt: clock,
	}); !errors.Is(err, ErrHandoffAlreadyCompleted) {
		t.Fatalf("SET-02: conflicting outcome replay must fail with ErrHandoffAlreadyCompleted, got %v", err)
	}

	// 5. Expired handoff MUST fail with ErrHandoffExpired!
	expHandoff, err := svc2.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2",
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "vault-sec-owner",
		Reason: "short ttl", ExpiresAt: clock.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(10 * time.Minute)
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2", ExpectedVersion: 1,
		HandoffID: expHandoff.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "rotate-underlying-secret", Result: "success", Summary: "too late", ObservedAt: clock,
	}); !errors.Is(err, ErrHandoffExpired) {
		t.Fatalf("SET-02: expired handoff must fail with ErrHandoffExpired, got %v", err)
	}

	// 6. Persistence/audit failure during PrepareExternalOperationHandoff MUST NOT return a prepared handoff!
	admin = admin.WithStepUp(clock.Add(-time.Minute), "su-set02-fresh")
	infoBeforeFail, err := os.Stat(storePath)
	if err != nil {
		t.Fatal(err)
	}
	// Cap snapshot strictly between current file size (so Get succeeds) and new snapshot size (so SaveHandoffWithAudit fails).
	reopened.maxSnapshotBytes = int(infoBeforeFail.Size()) + 16
	if h, err := svc2.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2",
		Operation: "revoke-underlying-credential", TargetTechnicalOwner: "vault-sec-owner",
		Reason: "must fail atomically",
	}); !errors.Is(err, ErrAuditPersistenceFailed) || h != nil {
		t.Fatalf("SET-02: persistence failure must return nil handoff + ErrAuditPersistenceFailed, got h=%#v err=%v", h, err)
	}
	if h, err := svc2.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2",
		Operation: "revoke-underlying-credential", Reason: "blocked persistence fail",
	}); !errors.Is(err, ErrAuditPersistenceFailed) || h != nil {
		t.Fatalf("SET-02: blocked handoff persistence failure must return nil + ErrAuditPersistenceFailed, got h=%#v err=%v", h, err)
	}
	reopened.maxSnapshotBytes = maxSnapshotBytes

	// 7. Blocked-no-canonical-owner handoff cannot later accept an outcome.
	blockedH, err := svc2.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2",
		Operation: "revoke-underlying-credential", Reason: "no owner assigned",
	})
	if !errors.Is(err, ErrExternalOwnerUnassigned) || blockedH == nil {
		t.Fatalf("expected ErrExternalOwnerUnassigned, got %#v err=%v", blockedH, err)
	}
	if _, err := svc2.RecordObservedExternalOutcome(validOwnerCtx, admin, RecordObservedExternalOutcomeRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "sec-h2", ExpectedVersion: 1,
		HandoffID: blockedH.HandoffID, TechnicalOwner: "vault-sec-owner",
		Operation: "revoke-underlying-credential", Result: "success", Summary: "cannot complete blocked", ObservedAt: clock,
	}); !errors.Is(err, ErrExternalOwnerUnassigned) {
		t.Fatalf("SET-02: blocked handoff must reject outcome with ErrExternalOwnerUnassigned, got %v", err)
	}
}

func TestLot3_SET03_RestartAndMultiInstanceUniqueIDsAndNoLostWrites(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	secretPath := filepath.Join(tmp, "multi-secret.json")
	depPath := filepath.Join(tmp, "multi-dep.json")

	// Open TWO independent FileSecretReferenceStore instances on the EXACT SAME FILE (STD-02 / R-07).
	store1, err := NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	store2, err := NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	svc1, _, _ := newTestConfiguredSecretService(store1, func() time.Time { return now })
	svc2, _, _ := newTestConfiguredSecretService(store2, func() time.Time { return now })
	admin1 := NewAuthContext("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-1")
	admin2 := NewAuthContext("admin-2", "tenant-a", PermPlatformSettingsSecretRefManage).WithStepUp(now.Add(-time.Minute), "su-2")

	// Concurrent independent creates from two separate store instances MUST NOT lose any write!
	const perInstance = 8
	var wg sync.WaitGroup
	errCh := make(chan error, perInstance*2)
	for i := 0; i < perInstance; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, err := svc1.RegisterSecretReference(ctx, admin1, RegisterSecretReferenceRequest{
				TenantID: "tenant-a", RefID: fmt.Sprintf("sec-inst1-%02d", idx),
				Purpose: "inst1", SecretType: "api-token", OpaqueLocator: fmt.Sprintf("opaque:1:%d", idx),
				InitialState: SecretRefStateActive,
			})
			if err != nil {
				errCh <- err
			}
		}(i)
		go func(idx int) {
			defer wg.Done()
			_, err := svc2.RegisterSecretReference(ctx, admin2, RegisterSecretReferenceRequest{
				TenantID: "tenant-a", RefID: fmt.Sprintf("sec-inst2-%02d", idx),
				Purpose: "inst2", SecretType: "api-token", OpaqueLocator: fmt.Sprintf("opaque:2:%d", idx),
				InitialState: SecretRefStateActive,
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent multi-instance secret registration failed: %v", e)
	}

	// Both instances immediately observe all 16 references (reload-before-read, zero stale cache).
	list1, err := store1.List(ctx, "tenant-a")
	if err != nil || len(list1) != perInstance*2 {
		t.Fatalf("store1 lost writes: got %d want %d (err=%v)", len(list1), perInstance*2, err)
	}
	list2, err := store2.List(ctx, "tenant-a")
	if err != nil || len(list2) != perInstance*2 {
		t.Fatalf("store2 lost writes: got %d want %d (err=%v)", len(list2), perInstance*2, err)
	}

	// Competing CAS on the exact same secret across two instances: exactly ONE wins, the other gets ErrVersionConflict!
	var wins int32
	var conflicts int32
	var wgCAS sync.WaitGroup
	for idx, s := range []*SecretReferenceService{svc1, svc2} {
		wgCAS.Add(1)
		go func(i int, target *SecretReferenceService) {
			defer wgCAS.Done()
			actor := admin1
			if i == 1 {
				actor = admin2
			}
			_, err := target.TransitionSecretReference(ctx, actor, TransitionSecretReferenceRequest{
				TenantID: "tenant-a", RefID: "sec-inst1-00", ExpectedVersion: 1,
				TargetState: SecretRefStateRotating, Reason: fmt.Sprintf("race-%d", i),
			})
			if err == nil {
				atomic.AddInt32(&wins, 1)
			} else if errors.Is(err, ErrVersionConflict) {
				atomic.AddInt32(&conflicts, 1)
			} else {
				t.Errorf("unexpected CAS error from instance %d: %v", i, err)
			}
		}(idx, s)
	}
	wgCAS.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("STD-02/R-01: expected exactly 1 CAS winner and 1 ErrVersionConflict across instances, got wins=%d conflicts=%d", wins, conflicts)
	}

	// Restart simulation (SET-03): fresh service instance with reset seq=0 MUST produce globally unique audit/handoff/correlation IDs!
	store3, err := NewFileSecretReferenceStore(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	svc3, _, _ := newTestConfiguredSecretService(store3, func() time.Time { return now })
	if _, err := svc3.RegisterSecretReference(ctx, admin1, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-after-restart",
		Purpose: "restart", SecretType: "api-token", OpaqueLocator: "opaque:restart", InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatalf("SET-03: post-restart registration must not collide on audit EventID, got %v", err)
	}
	audits, err := store3.ListAudit(ctx, "tenant-a", "")
	if err != nil || len(audits) < perInstance*2+2 {
		t.Fatalf("expected persisted unique audits, got len=%d err=%v", len(audits), err)
	}
	seenEvents := make(map[string]bool, len(audits))
	for _, ev := range audits {
		if seenEvents[ev.EventID] {
			t.Fatalf("SET-03: duplicate audit event_id detected: %s", ev.EventID)
		}
		seenEvents[ev.EventID] = true
	}
	// Duplicate audit EventID explicitly rejected by store!
	if err := store3.AppendAudit(ctx, audits[0]); !errors.Is(err, ErrDuplicateIdentifier) {
		t.Fatalf("SET-03: duplicate EventID must be rejected with ErrDuplicateIdentifier, got %v", err)
	}

	// Same multi-instance no-lost-writes proof on FileDependencyProjectionStore!
	dep1, err := NewFileDependencyProjectionStore(depPath)
	if err != nil {
		t.Fatal(err)
	}
	dep2, err := NewFileDependencyProjectionStore(depPath)
	if err != nil {
		t.Fatal(err)
	}
	depSvc1 := NewDependencyProjectionService(dep1).WithClock(func() time.Time { return now })
	depSvc2 := NewDependencyProjectionService(dep2).WithClock(func() time.Time { return now })
	depAdmin := NewAuthContext("dep-admin", "tenant-a", PermPlatformSettingsModelProviderManage)

	var wgDep sync.WaitGroup
	depErrCh := make(chan error, 12)
	for i := 0; i < 6; i++ {
		wgDep.Add(2)
		go func(idx int) {
			defer wgDep.Done()
			_, err := depSvc1.UpsertProjection(ctx, depAdmin, UpsertDependencyProjectionRequest{
				TenantID: "tenant-a", RefID: fmt.Sprintf("prov-a-%02d", idx), Kind: DependencyKindProvider,
				DisplayName: "A", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
				CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "probe-a", EvidenceRef: "ev-a",
			})
			if err != nil {
				depErrCh <- err
			}
		}(i)
		go func(idx int) {
			defer wgDep.Done()
			_, err := depSvc2.UpsertProjection(ctx, depAdmin, UpsertDependencyProjectionRequest{
				TenantID: "tenant-a", RefID: fmt.Sprintf("prov-b-%02d", idx), Kind: DependencyKindProvider,
				DisplayName: "B", HealthState: DependencyStateAvailable, AllowedConsumers: []string{"cmdr-studio"},
				CheckedAt: now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "probe-b", EvidenceRef: "ev-b",
			})
			if err != nil {
				depErrCh <- err
			}
		}(i)
	}
	wgDep.Wait()
	close(depErrCh)
	for e := range depErrCh {
		t.Fatalf("concurrent multi-instance dependency upsert failed: %v", e)
	}
	allDeps, err := dep1.List(ctx, "tenant-a")
	if err != nil || len(allDeps) != 12 {
		t.Fatalf("FileDependencyProjectionStore lost concurrent multi-instance writes: got %d want 12 (err=%v)", len(allDeps), err)
	}
}

func TestLot3_FileLockRecoveryAndStrictSnapshotValidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Stale lock recovery succeeds automatically.
	stalePath := filepath.Join(tmp, "stale-test.json")
	staleLock := stalePath + ".lock"
	if err := os.WriteFile(staleLock, []byte(`{"pid":99999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(staleLock, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	st, err := NewFileSecretReferenceStore(stalePath)
	if err != nil {
		t.Fatalf("stale lock should be recovered cleanly, got %v", err)
	}
	if _, err := st.List(ctx, "tenant-a"); err != nil {
		t.Fatalf("list after stale lock recovery failed: %v", err)
	}

	// 2. Active lock held past timeout fails closed with ErrLockTimeout.
	lockedPath := filepath.Join(tmp, "locked-test.json")
	holdLocked, err := acquireFileLock(ctx, lockedPath)
	if err != nil {
		t.Fatalf("acquire locked-test lock: %v", err)
	}
	defer holdLocked()
	atomic.StoreInt64(&fileLockTimeoutOverride, int64(25*time.Millisecond))
	t.Cleanup(func() { atomic.StoreInt64(&fileLockTimeoutOverride, 0) })
	if _, err := acquireFileLock(ctx, lockedPath); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("expected ErrLockTimeout on held lock, got %v", err)
	}
	holdLocked()
	atomic.StoreInt64(&fileLockTimeoutOverride, 0)

	// 3. Unknown JSON fields, trailing JSON tokens, orphan handoffs, duplicate audit EventIDs, invalid dependency timestamps -> ErrCorruptSnapshot!
	corruptCases := []struct {
		name string
		body string
	}{
		{"unknown_field", `{"schema_version":1,"references":[],"extra_field":true}`},
		{"trailing_tokens", `{"schema_version":1,"references":[]} {"junk":1}`},
		{"orphan_handoff", `{"schema_version":1,"references":[],"handoffs":[{"handoff_id":"h1","ref_id":"missing","tenant_id":"tenant-a","reference_version":1,"operation":"rotate-underlying-secret","target_technical_owner":"sec-owner","actor_principal_id":"admin","correlation_id":"c1","prepared_at":"2026-12-20T12:00:00Z","status":"handoff-prepared","executed_by_settings":false,"ownership_retained_by":"Settings"}]}`},
		{"duplicate_audit_id", `{"schema_version":1,"references":[],"audit":[{"event_id":"ev-dup","action":"register-reference","outcome":"allowed"},{"event_id":"ev-dup","action":"register-reference","outcome":"allowed"}]}`},
		{"zero_version_ref", `{"schema_version":1,"references":[{"tenant_id":"tenant-a","ref_id":"r1","state":"active","version":0}]}`},
	}
	for _, tc := range corruptCases {
		p := filepath.Join(tmp, tc.name+".json")
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileSecretReferenceStore(p); !errors.Is(err, ErrCorruptSnapshot) {
			t.Fatalf("%s: expected ErrCorruptSnapshot, got %v", tc.name, err)
		}
	}

	// Dependency corrupt cases: unknown field & inverted CheckedAt/ExpiresAt.
	depBadPath := filepath.Join(tmp, "dep-bad-time.json")
	depBadBody := `{"schema_version":1,"projections":[{"tenant_id":"tenant-a","ref_id":"p1","kind":"provider","health_state":"available","owner":"Settings","checked_at":"2026-12-20T12:00:00Z","expires_at":"2026-12-20T11:00:00Z"}]}`
	if err := os.WriteFile(depBadPath, []byte(depBadBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileDependencyProjectionStore(depBadPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("inverted dependency timestamps must fail with ErrCorruptSnapshot, got %v", err)
	}
	depUnknownPath := filepath.Join(tmp, "dep-unknown.json")
	if err := os.WriteFile(depUnknownPath, []byte(`{"schema_version":1,"projections":[],"unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileDependencyProjectionStore(depUnknownPath); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("unknown field in dependency snapshot must fail with ErrCorruptSnapshot, got %v", err)
	}

	// 4. ContextPreservationService durable audit sink emits restart-safe unique EventIDs!
	ctxSecStore := NewInMemorySecretReferenceStore()
	ctxSvc := NewContextPreservationService(ctxSecStore, NewInMemoryDependencyProjectionStore()).
		WithAuditSink(func(c context.Context, ev AdministrativeAuditEvent) error {
			if ev.EventID == "" {
				return errors.New("missing event_id")
			}
			return nil
		})
	auth := NewAuthContext("admin-a", "tenant-a", PermPlatformSettingsSecretRefRead).WithEnvironment("env-prod", "env-prod")
	proj := ctxSvc.ProjectCrossProductContext(ctx, auth, contextenvelope.Input{
		SourceProduct:            "settings",
		DestinationProduct:       "settings",
		SourceTenantRef:          "tenant-a",
		DestinationTenantRef:     "tenant-a",
		EnvironmentRef:           "env-prod",
		DestinationAuthorization: contextenvelope.AuthorizationAllow,
		ReturnOrigin:             "/settings/secrets",
	}, nil)
	_ = ctxSvc.EvaluateCrossProductReturn(ctx, auth, proj, nil)
	if recs := ctxSvc.AuditRecords(); len(recs) < 2 || recs[0].DiagnosticOnly {
		t.Fatalf("expected non-diagnostic durable audit sink success with unique EventID, got %#v", recs)
	}

	// 5. Exercise InMemory & File store validation/error/edge branches for >=91% security-critical coverage.
	if (*ExternalOperationHandoff)(nil).Clone() != nil || (*ObservedExternalOutcome)(nil).Clone() != nil {
		t.Fatal("nil Clone must return nil")
	}
	if isValidHandoffStatus("unknown") || isValidExternalOpStatus("unknown-op") {
		t.Fatal("invalid enum status must return false")
	}
	if _, ok := AuthenticatedTechnicalOwnerFromContext(nil); ok {
		t.Fatal("nil context must not return authenticated technical owner")
	}
	nilCtxOwner := WithAuthenticatedTechnicalOwner(nil, AuthenticatedTechnicalOwner{OwnerID: "o1", TenantID: "t1", AllowedOperations: []string{"rotate-underlying-secret"}})
	if gotOwner, ok := AuthenticatedTechnicalOwnerFromContext(nilCtxOwner); !ok || gotOwner.OwnerID != "o1" {
		t.Fatalf("unexpected technical owner from nil-parent ctx: %#v ok=%v", gotOwner, ok)
	}
	ownerAuth := NewDefaultTechnicalOwnerAuthorizer()
	ownerAuth.AuthorizeOwner("*", "tenant-a", "", "rotate-underlying-secret")   // ignored wildcard
	ownerAuth.AuthorizeOwner("o1", "tenant-a", "*", "rotate-underlying-secret") // ignored wildcard env
	ownerAuth.RevokeOwner("o1", "tenant-a", "", "rotate-underlying-secret")     // no-op
	if ok, _, err := (*DefaultTechnicalOwnerAuthorizer)(nil).AuthorizeTechnicalOwner(ctx, AuthenticatedTechnicalOwner{}, nil); ok || err == nil {
		t.Fatal("nil authorizer must fail closed")
	}
	sampleH := &ExternalOperationHandoff{
		HandoffID: "h-auth", RefID: "r1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o1",
		ActorPrincipalID: "admin", CorrelationID: "c1", PreparedAt: time.Now().UTC(),
		Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	for _, badOwner := range []AuthenticatedTechnicalOwner{
		{OwnerID: "*", TenantID: "tenant-a"},
		{OwnerID: "other", TenantID: "tenant-a", EnvironmentID: "env-prod"},
		{OwnerID: "o1", TenantID: "tenant-b", EnvironmentID: "env-prod"},
		{OwnerID: "o1", TenantID: "tenant-a", EnvironmentID: "env-dev"},
		{OwnerID: "o1", TenantID: "tenant-a", EnvironmentID: "env-prod", AllowedOperations: []string{"revoke-underlying-credential"}},
		{OwnerID: "o1", TenantID: "tenant-a", EnvironmentID: "env-prod"},
	} {
		if ok, _, _ := ownerAuth.AuthorizeTechnicalOwner(ctx, badOwner, sampleH); ok {
			t.Fatalf("expected technical owner denial for %#v", badOwner)
		}
	}

	// Direct validator rejections (secret ref, handoff, outcome, audit, dependency projection).
	now := time.Now().UTC()
	mem := NewInMemorySecretReferenceStore()
	if err := mem.Create(ctx, nil); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("nil ref: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", EnvironmentID: "bad/e", Version: 1, State: SecretRefStateActive}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad env: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Owner: "Other", Version: 1, State: SecretRefStateActive}); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("bad owner: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: "bad"}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad state: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: SecretRefStateActive, ExternalRotationStatus: "bad"}); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("bad ext status: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: SecretRefStateActive, OpaqueLocator: "password=" + "syntheticPass123"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret locator: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: SecretRefStateActive, AllowedConsumers: []string{"bad/c"}}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad consumer: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: SecretRefStateActive, AllowedScopes: []string{"bad/s"}}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("bad scope: %v", err)
	}
	if err := mem.Create(ctx, &SecretReference{TenantID: "t1", RefID: "r1", Version: 1, State: SecretRefStateActive, LastObservedExternalOutcome: &ObservedExternalOutcome{
		OutcomeID: "o1", HandoffID: "h1", RefID: "other", TenantID: "t1", TechnicalOwner: "to", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now, RecordedBy: "a",
	}}); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("mismatched outcome ref: %v", err)
	}
	validRef := &SecretReference{TenantID: "t1", RefID: "r1", Owner: CanonicalOwnerSettings, Version: 1, State: SecretRefStateActive}
	if err := mem.Create(ctx, validRef); err != nil {
		t.Fatal(err)
	}
	validAudit := AdministrativeAuditEvent{EventID: "ev-1", Action: ActionSecretRegister, Outcome: "allowed", Timestamp: now}
	if err := mem.AppendAudit(ctx, validAudit); err != nil {
		t.Fatal(err)
	}
	if err := mem.AppendAudit(ctx, validAudit); !errors.Is(err, ErrDuplicateIdentifier) {
		t.Fatalf("duplicate mem audit: %v", err)
	}
	if err := mem.AppendAudit(ctx, AdministrativeAuditEvent{EventID: "", Action: "a", Outcome: "allowed"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty audit id: %v", err)
	}
	if err := mem.AppendAudit(ctx, AdministrativeAuditEvent{EventID: "ev-2", Action: "", Outcome: "allowed"}); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("empty action: %v", err)
	}
	if err := mem.AppendAudit(ctx, AdministrativeAuditEvent{EventID: "ev-2", Action: "a", Outcome: "weird"}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("bad audit outcome: %v", err)
	}
	if err := mem.AppendAudit(ctx, AdministrativeAuditEvent{EventID: "ev-2", Action: "a", Outcome: "allowed", Reason: "password=" + "syntheticPass123"}); !errors.Is(err, ErrRawSecretRejected) {
		t.Fatalf("raw secret audit reason: %v", err)
	}
	// Handoff store operations on InMemory store (save, get, idempotency lookup, list, duplicate, outcome, conflict).
	h1 := &ExternalOperationHandoff{
		HandoffID: "h-mem-1", RefID: "r1", TenantID: "t1", ReferenceVersion: 1,
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", ActorPrincipalID: "admin",
		CorrelationID: "corr-1", IdempotencyKey: "idem-mem-1", PreparedAt: now, ExpiresAt: now.Add(time.Hour),
		Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	if err := mem.SaveHandoffWithAudit(ctx, h1, AdministrativeAuditEvent{EventID: "ev-h1", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); err != nil {
		t.Fatal(err)
	}
	if err := mem.SaveHandoffWithAudit(ctx, h1, AdministrativeAuditEvent{EventID: "ev-h1-dup", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrDuplicateIdentifier) {
		t.Fatalf("dup handoff id: %v", err)
	}
	h1SameIdem := h1.Clone()
	h1SameIdem.HandoffID = "h-mem-2"
	if err := mem.SaveHandoffWithAudit(ctx, h1SameIdem, AdministrativeAuditEvent{EventID: "ev-h2", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("dup idem key: %v", err)
	}
	if got, err := mem.GetHandoffByIdempotencyKey(ctx, "t1", "idem-mem-1"); err != nil || got.HandoffID != "h-mem-1" {
		t.Fatalf("mem GetHandoffByIdempotencyKey failed: %#v err=%v", got, err)
	}
	if _, err := mem.GetHandoffByIdempotencyKey(ctx, "t1", ""); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("empty idem key: %v", err)
	}
	if list, err := mem.ListHandoffs(ctx, "t1", "r1"); err != nil || len(list) != 1 {
		t.Fatalf("mem ListHandoffs failed: %#v err=%v", list, err)
	}
	// Record outcome on InMemory store + duplicate/completed error checks.
	completedH := h1.Clone()
	completedH.Status = HandoffStatusCompletedSuccess
	completedH.ObservedOutcome = &ObservedExternalOutcome{
		OutcomeID: "out-mem-1", HandoffID: "h-mem-1", RefID: "r1", TenantID: "t1",
		TechnicalOwner: "sec-owner", Operation: "rotate-underlying-secret", Result: "success",
		Summary: "rotated", CorrelationID: "corr-1", ObservedAt: now, RecordedBy: "admin",
	}
	nextRef := validRef.Clone()
	nextRef.Version = 2
	if err := mem.RecordHandoffOutcomeWithAudit(ctx, 1, nextRef, completedH, AdministrativeAuditEvent{EventID: "ev-out-1", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); err != nil {
		t.Fatal(err)
	}
	if err := mem.RecordHandoffOutcomeWithAudit(ctx, 2, nextRef, completedH, AdministrativeAuditEvent{EventID: "ev-out-2", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrHandoffAlreadyCompleted) {
		t.Fatalf("completed handoff must reject second outcome: %v", err)
	}
	// Handoff validator negative branches.
	for _, badH := range []*ExternalOperationHandoff{
		nil,
		{HandoffID: "bad/id"},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", EnvironmentID: "bad/e", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 0, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "bad", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: "bad", OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, ExecutedBySettings: true, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: "Other"},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, Status: HandoffStatusBlockedNoOwner, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", IdempotencyKey: "bad/key", PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", PreparedAt: now, ExpiresAt: now.Add(-time.Second), Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
		{HandoffID: "h", RefID: "r1", TenantID: "t1", ReferenceVersion: 1, Operation: "rotate-underlying-secret", TargetTechnicalOwner: "o", ActorPrincipalID: "a", CorrelationID: "c", Constraints: []string{"password=" + "syntheticPass99"}, PreparedAt: now, Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings},
	} {
		if err := validateHandoffForStore(badH); err == nil {
			t.Fatalf("expected validateHandoffForStore error for %#v", badH)
		}
	}
	// Dependency projection validator negative branches.
	for _, badDep := range []*DependencyProjection{
		nil,
		{TenantID: "bad/t", RefID: "r1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable},
		{TenantID: "t1", RefID: "r1", EnvironmentID: "bad/e", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable},
		{TenantID: "t1", RefID: "r1", Kind: "bad", HealthState: DependencyStateAvailable},
		{TenantID: "t1", RefID: "r1", Kind: DependencyKindProvider, HealthState: "bad"},
		{TenantID: "t1", RefID: "r1", Owner: "Other", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable},
		{TenantID: "t1", RefID: "r1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable, DisplayName: "password=" + "syntheticPass123"},
		{TenantID: "t1", RefID: "r1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable, CompatibleAssetKinds: []string{"bad/k"}},
		{TenantID: "t1", RefID: "r1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable, AllowedConsumers: []string{"bad/c"}},
	} {
		if err := validateDependencyProjectionForStore(badDep); err == nil {
			t.Fatalf("expected validateDependencyProjectionForStore error for %#v", badDep)
		}
	}
}

func TestLot3_PlatformSettingsStoreAndValidatorEdgeCoverage(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	now := time.Now().UTC()
	tmp := t.TempDir()

	// validateObservedOutcomeForStore all guard paths.
	for _, badOut := range []*ObservedExternalOutcome{
		{OutcomeID: "bad/id", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", EnvironmentID: "bad/e", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "bad-op", Result: "success", Summary: "ok", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "bad-res", Summary: "ok", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", EvidenceRef: "password=" + "syntheticPass123", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", IdempotencyKey: "bad/key", ObservedAt: now, RecordedBy: "a"},
		{OutcomeID: "o1", HandoffID: "h1", RefID: "r1", TenantID: "t1", TechnicalOwner: "o", Operation: "rotate-underlying-secret", Result: "success", Summary: "ok", RecordedBy: "a"},
	} {
		if err := validateObservedOutcomeForStore(badOut); !errors.Is(err, ErrCorruptSnapshot) {
			t.Fatalf("expected ErrCorruptSnapshot for %#v, got %v", badOut, err)
		}
	}

	// File lock & non-regular file guards.
	if _, err := acquireFileLock(canceledCtx, filepath.Join(tmp, "x.json")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := acquireFileLock(ctx, ""); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier for empty lock path, got %v", err)
	}
	dirAsFile := filepath.Join(tmp, "subdir")
	if err := os.MkdirAll(dirAsFile, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readBoundedSnapshotFile(dirAsFile, 1024); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("expected ErrCorruptSnapshot reading directory as store file, got %v", err)
	}

	// FileSecretReferenceStore & InMemorySecretReferenceStore handoff/audit error branches.
	fsPath := filepath.Join(tmp, "edge-sec.json")
	fs, err := NewFileSecretReferenceStore(fsPath)
	if err != nil {
		t.Fatal(err)
	}
	mem := NewInMemorySecretReferenceStore()
	validRef := &SecretReference{TenantID: "t1", RefID: "r1", Owner: CanonicalOwnerSettings, Version: 1, State: SecretRefStateActive}
	ev1 := AdministrativeAuditEvent{EventID: "ev-e1", Action: ActionSecretRegister, Outcome: "allowed", Timestamp: now}
	validH := &ExternalOperationHandoff{
		HandoffID: "h-e1", RefID: "r1", TenantID: "t1", ReferenceVersion: 1,
		Operation: "rotate-underlying-secret", TargetTechnicalOwner: "sec-owner", ActorPrincipalID: "admin",
		CorrelationID: "c1", IdempotencyKey: "ik-1", PreparedAt: now, ExpiresAt: now.Add(time.Hour),
		Status: HandoffStatusPrepared, OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	completedH := validH.Clone()
	completedH.Status = HandoffStatusCompletedSuccess
	completedH.ObservedOutcome = &ObservedExternalOutcome{
		OutcomeID: "out-e1", HandoffID: "h-e1", RefID: "r1", TenantID: "t1",
		TechnicalOwner: "sec-owner", Operation: "rotate-underlying-secret", Result: "success",
		Summary: "done", CorrelationID: "c1", ObservedAt: now, RecordedBy: "admin",
	}
	for _, st := range []SecretReferenceStore{mem, fs} {
		// Missing ref on handoff save.
		if err := st.SaveHandoffWithAudit(ctx, validH, ev1); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound saving handoff without ref, got %v", err)
		}
		if err := st.CreateWithAudit(ctx, validRef, ev1); err != nil {
			t.Fatal(err)
		}
		// Duplicate audit EventID on CreateWithAudit / CASWithAudit / SaveHandoffWithAudit / AppendAudit.
		ref2 := &SecretReference{TenantID: "t1", RefID: "r2", Owner: CanonicalOwnerSettings, Version: 1, State: SecretRefStateActive}
		if err := st.CreateWithAudit(ctx, ref2, ev1); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate EventID on CreateWithAudit, got %v", err)
		}
		v2Ref := validRef.Clone()
		v2Ref.Version = 2
		if err := st.CompareAndSwapWithAudit(ctx, 1, v2Ref, ev1); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate EventID on CASWithAudit, got %v", err)
		}
		if err := st.SaveHandoffWithAudit(ctx, validH, ev1); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate EventID on SaveHandoffWithAudit, got %v", err)
		}
		if err := st.SaveHandoffWithAudit(ctx, validH, AdministrativeAuditEvent{EventID: "ev-e2", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveHandoffWithAudit(ctx, validH, AdministrativeAuditEvent{EventID: "ev-e3", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate HandoffID, got %v", err)
		}
		dupIk := validH.Clone()
		dupIk.HandoffID = "h-e2"
		if err := st.SaveHandoffWithAudit(ctx, dupIk, AdministrativeAuditEvent{EventID: "ev-e4", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("expected duplicate IdempotencyKey, got %v", err)
		}
		// RecordHandoffOutcomeWithAudit guards: missing outcome, stale version, duplicate EventID, missing handoff, duplicate OutcomeID.
		noOutH := validH.Clone()
		if err := st.RecordHandoffOutcomeWithAudit(ctx, 1, v2Ref, noOutH, AdministrativeAuditEvent{EventID: "ev-e5", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("expected ErrInvalidState for nil ObservedOutcome, got %v", err)
		}
		if err := st.RecordHandoffOutcomeWithAudit(ctx, 99, v2Ref, completedH, AdministrativeAuditEvent{EventID: "ev-e6", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("expected ErrVersionConflict, got %v", err)
		}
		if err := st.RecordHandoffOutcomeWithAudit(ctx, 1, v2Ref, completedH, ev1); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate EventID on outcome, got %v", err)
		}
		if err := st.RecordHandoffOutcomeWithAudit(ctx, 1, v2Ref, completedH, AdministrativeAuditEvent{EventID: "ev-e7", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); err != nil {
			t.Fatal(err)
		}
		// Second handoff with colliding OutcomeID fails!
		h3 := validH.Clone()
		h3.HandoffID = "h-e3"
		h3.IdempotencyKey = ""
		if err := st.SaveHandoffWithAudit(ctx, h3, AdministrativeAuditEvent{EventID: "ev-e8", Action: ActionSecretExternalRotate, Outcome: "allowed", Timestamp: now}); err != nil {
			t.Fatal(err)
		}
		h3Done := h3.Clone()
		h3Done.Status = HandoffStatusCompletedSuccess
		h3Done.ObservedOutcome = completedH.ObservedOutcome.Clone()
		h3Done.ObservedOutcome.HandoffID = "h-e3"
		v3Ref := v2Ref.Clone()
		v3Ref.Version = 3
		if err := st.RecordHandoffOutcomeWithAudit(ctx, 2, v3Ref, h3Done, AdministrativeAuditEvent{EventID: "ev-e9", Action: ActionSecretRecordExternalOutcome, Outcome: "allowed", Timestamp: now}); !errors.Is(err, ErrDuplicateIdentifier) {
			t.Fatalf("expected duplicate OutcomeID rejection, got %v", err)
		}
		// Canceled context guards on all handoff store methods.
		if err := st.SaveHandoffWithAudit(canceledCtx, validH, ev1); !errors.Is(err, context.Canceled) {
			t.Fatal("expected canceled SaveHandoffWithAudit")
		}
		if _, err := st.GetHandoff(canceledCtx, "t1", "h-e1"); !errors.Is(err, context.Canceled) {
			t.Fatal("expected canceled GetHandoff")
		}
		if _, err := st.GetHandoffByIdempotencyKey(canceledCtx, "t1", "ik-1"); !errors.Is(err, context.Canceled) {
			t.Fatal("expected canceled GetHandoffByIdempotencyKey")
		}
		if _, err := st.ListHandoffs(canceledCtx, "t1", "r1"); !errors.Is(err, context.Canceled) {
			t.Fatal("expected canceled ListHandoffs")
		}
		if err := st.RecordHandoffOutcomeWithAudit(canceledCtx, 1, v2Ref, completedH, ev1); !errors.Is(err, context.Canceled) {
			t.Fatal("expected canceled RecordHandoffOutcomeWithAudit")
		}
		if _, err := st.GetHandoffByIdempotencyKey(ctx, "t1", ""); !errors.Is(err, ErrHandoffNotFound) {
			t.Fatal("expected ErrHandoffNotFound for empty idem key")
		}
	}

	// Service GetExternalOperationHandoff & ListExternalOperationHandoffs guard paths.
	svc, _, _ := newTestConfiguredSecretService(fs, func() time.Time { return now })
	noPerm := NewAuthContext("no-perm", "t1")
	reader := NewAuthContext("reader", "t1", PermPlatformSettingsSecretRefRead)
	if _, err := svc.GetExternalOperationHandoff(ctx, noPerm, "t1", "", "h-e1"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied on GetExternalOperationHandoff, got %v", err)
	}
	if _, err := svc.GetExternalOperationHandoff(ctx, reader, "t1", "", "bad/id"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on GetExternalOperationHandoff, got %v", err)
	}
	if _, err := svc.GetExternalOperationHandoff(ctx, reader, "other", "", "h-e1"); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("expected ErrCrossTenant on GetExternalOperationHandoff, got %v", err)
	}
	if _, err := svc.ListExternalOperationHandoffs(ctx, noPerm, "t1", ""); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied on ListExternalOperationHandoffs, got %v", err)
	}
	if _, err := svc.ListExternalOperationHandoffs(ctx, reader, "t1", "bad/id"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier on ListExternalOperationHandoffs, got %v", err)
	}
	if _, err := svc.ListExternalOperationHandoffs(ctx, reader, "other", ""); !errors.Is(err, ErrCrossTenant) {
		t.Fatalf("expected ErrCrossTenant on ListExternalOperationHandoffs, got %v", err)
	}

	// FileDependencyProjectionStore Put/Get/UpsertAtomic canceled & error branches.
	depStore, err := NewFileDependencyProjectionStore(filepath.Join(tmp, "edge-dep.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := depStore.Put(canceledCtx, &DependencyProjection{TenantID: "t1", RefID: "p1", Kind: DependencyKindProvider, HealthState: DependencyStateAvailable}); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled dep Put")
	}
	if err := depStore.Put(ctx, nil); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("expected ErrInvalidIdentifier nil dep Put")
	}
	if err := depStore.Put(ctx, &DependencyProjection{TenantID: "t1", RefID: "p1", Owner: CanonicalOwnerSettings, Kind: DependencyKindProvider, HealthState: DependencyStateAvailable}); err != nil {
		t.Fatal(err)
	}
	if _, err := depStore.Get(canceledCtx, "t1", "p1"); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled dep Get")
	}
	if _, err := depStore.Get(ctx, "t1", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatal("expected ErrNotFound dep Get")
	}
	if _, err := depStore.UpsertAtomic(canceledCtx, "t1", "p1", nil); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled dep UpsertAtomic")
	}
	if _, err := depStore.UpsertAtomic(ctx, "bad/t", "p1", nil); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatal("expected ErrInvalidIdentifier dep UpsertAtomic")
	}

	// Lot 3 P3-2 regression: validateHandoffForStore rejects completed status without outcome and non-completed status with outcome!
	badCompleted := &ExternalOperationHandoff{
		HandoffID: "hnd-bad-1", RefID: "sec-1", TenantID: "t1", Operation: "rotate-underlying-secret",
		TargetTechnicalOwner: "vault-ops", ActorPrincipalID: "adm", CorrelationID: "corr-1",
		Status: HandoffStatusCompletedSuccess, PreparedAt: now, OwnershipRetainedBy: CanonicalOwnerSettings,
	}
	if err := validateHandoffForStore(badCompleted); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("P3-2: completed handoff without ObservedOutcome must fail, got %v", err)
	}
	badPrepared := &ExternalOperationHandoff{
		HandoffID: "hnd-bad-2", RefID: "sec-1", TenantID: "t1", Operation: "rotate-underlying-secret",
		TargetTechnicalOwner: "vault-ops", ActorPrincipalID: "adm", CorrelationID: "corr-2",
		Status: HandoffStatusPrepared, PreparedAt: now, OwnershipRetainedBy: CanonicalOwnerSettings,
		ObservedOutcome: &ObservedExternalOutcome{
			OutcomeID: "out-1", HandoffID: "hnd-bad-2", TenantID: "t1", RefID: "sec-1",
			Operation: "rotate-underlying-secret", TechnicalOwner: "vault-ops", Result: "success",
			Summary: "rotated", EvidenceRef: "ev-1", CorrelationID: "corr-2", ObservedAt: now, RecordedBy: "adm",
		},
	}
	if err := validateHandoffForStore(badPrepared); !errors.Is(err, ErrCorruptSnapshot) {
		t.Fatalf("P3-2: prepared handoff carrying ObservedOutcome must fail, got %v", err)
	}

	// Lot 3 P3-1 regression: concurrent identical PrepareExternalOperationHandoff with same IdempotencyKey succeeds idempotently!
	idemPath := filepath.Join(tmp, "idem-race.json")
	idemStore1, err := NewFileSecretReferenceStore(idemPath)
	if err != nil {
		t.Fatal(err)
	}
	idemStore2, err := NewFileSecretReferenceStore(idemPath)
	if err != nil {
		t.Fatal(err)
	}
	idemSvc1, _, _ := newTestConfiguredSecretService(idemStore1, func() time.Time { return now })
	idemSvc2, _, _ := newTestConfiguredSecretService(idemStore2, func() time.Time { return now })
	adm1 := NewAuthContext("adm-1", "tenant-a", PermPlatformSettingsSecretRefManage, PermPlatformSettingsSecretRefRead).WithStepUp(now.Add(-time.Minute), "su-1")
	if _, err := idemSvc1.RegisterSecretReference(ctx, adm1, RegisterSecretReferenceRequest{
		TenantID: "tenant-a", RefID: "sec-idem-race", Purpose: "idem", SecretType: "api-token",
		OpaqueLocator: "opaque:idem-race", InitialState: SecretRefStateActive,
	}); err != nil {
		t.Fatal(err)
	}
	var idemWG sync.WaitGroup
	idemIDs := make([]string, 6)
	for i := 0; i < 6; i++ {
		idemWG.Add(1)
		go func(idx int) {
			defer idemWG.Done()
			target := idemSvc1
			if idx%2 == 1 {
				target = idemSvc2
			}
			h, e := target.PrepareExternalOperationHandoff(ctx, adm1, ExternalOperationHandoffRequest{
				TenantID: "tenant-a", RefID: "sec-idem-race", Operation: "rotate-underlying-secret",
				TargetTechnicalOwner: "vault-ops", IdempotencyKey: "idem-concurrent-01",
				Reason: "concurrent rotation prep",
			})
			if e != nil {
				t.Errorf("P3-1: concurrent idempotent handoff prep failed: %v", e)
				return
			}
			idemIDs[idx] = h.HandoffID
		}(i)
	}
	idemWG.Wait()
	for i := 1; i < len(idemIDs); i++ {
		if idemIDs[i] == "" || idemIDs[i] != idemIDs[0] {
			t.Fatalf("P3-1: expected identical idempotent HandoffID across concurrent callers, got %v", idemIDs)
		}
	}

	// Lot 3 P1-2 regression: verified unlock ownership + stale .reclaim contention mutual exclusion.
	racePath := filepath.Join(tmp, "settings-race.json")
	_ = os.WriteFile(racePath+".lock", []byte(`{"pid":99999,"token":"dead"}`), 0o600)
	_ = os.WriteFile(racePath+".lock.reclaim", []byte("stale"), 0o600)
	staleTime := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(racePath+".lock", staleTime, staleTime)
	_ = os.Chtimes(racePath+".lock.reclaim", staleTime, staleTime)
	atomic.StoreInt64(&staleFileLockTTLOverride, int64(500*time.Millisecond))
	atomic.StoreInt64(&fileLockTimeoutOverride, int64(5*time.Second))
	t.Cleanup(func() {
		atomic.StoreInt64(&staleFileLockTTLOverride, 0)
		atomic.StoreInt64(&fileLockTimeoutOverride, 0)
	})
	var active int32
	var rWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			ul, e := acquireFileLock(ctx, racePath)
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
	atomic.StoreInt64(&staleFileLockTTLOverride, int64(15*time.Millisecond))
	atomic.StoreInt64(&fileLockTimeoutOverride, int64(45*time.Millisecond))
	t.Cleanup(func() {
		atomic.StoreInt64(&staleFileLockTTLOverride, 0)
		atomic.StoreInt64(&fileLockTimeoutOverride, 0)
	})

	// Kernel-enforced lock: live holder is NEVER evicted even when ModTime is backdated far past any TTL!
	uLive, err := acquireFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("acquire live lock: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	old := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(lockPath, old, old)

	if _, err := acquireFileLock(context.Background(), storePath); !errors.Is(err, ErrLockTimeout) {
		uLive()
		t.Fatalf("Codex P1: live kernel lock exceeding TTL admitted a second writer: %v", err)
	}
	uLive()

	// After live holder releases, acquisition succeeds immediately even though the lockfile anchor remains on disk.
	uNext, err := acquireFileLock(context.Background(), storePath)
	if err != nil {
		t.Fatalf("expected acquisition after live unlock, got %v", err)
	}
	uNext()

	// Directory at lockPath is rejected fail-closed.
	dirStore := filepath.Join(t.TempDir(), "dir-lock-store.json")
	if err := os.Mkdir(dirStore+".lock", 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if _, err := acquireFileLock(context.Background(), dirStore); err == nil {
		t.Fatal("expected error when lockPath is a directory")
	}
}

func TestLot3_CodexP2_BlockedHandoffIdempotentRetryPreservesError(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	admin := NewAuthContext("adm-codex-p2", "tenant-a", PermPlatformSettingsSecretRefManage, PermPlatformSettingsSecretRefRead).
		WithStepUp(now.Add(-time.Minute), "su-codex-p2")

	runScenario := func(t *testing.T, name string, store SecretReferenceStore) {
		t.Helper()
		svc, _, _ := newTestConfiguredSecretService(store, func() time.Time { return now })
		if _, err := svc.RegisterSecretReference(ctx, admin, RegisterSecretReferenceRequest{
			TenantID: "tenant-a", RefID: "sec-blocked-retry", Purpose: "codex-p2", SecretType: "api-token",
			OpaqueLocator: "opaque:codex-p2", InitialState: SecretRefStateActive,
		}); err != nil {
			t.Fatalf("%s register: %v", name, err)
		}
		req := ExternalOperationHandoffRequest{
			TenantID: "tenant-a", RefID: "sec-blocked-retry", Operation: "rotate-underlying-secret",
			TargetTechnicalOwner: "", IdempotencyKey: "idem-blocked-owner-01", Reason: "missing owner",
		}
		first, err1 := svc.PrepareExternalOperationHandoff(ctx, admin, req)
		if !errors.Is(err1, ErrExternalOwnerUnassigned) || first == nil || first.Status != HandoffStatusBlockedNoOwner {
			t.Fatalf("%s first call: want blocked + ErrExternalOwnerUnassigned, got handoff=%#v err=%v", name, first, err1)
		}
		// Identical sequential retry MUST preserve ErrExternalOwnerUnassigned and return the exact same blocked handoff!
		retry, err2 := svc.PrepareExternalOperationHandoff(ctx, admin, req)
		if !errors.Is(err2, ErrExternalOwnerUnassigned) || retry == nil || retry.Status != HandoffStatusBlockedNoOwner || retry.HandoffID != first.HandoffID {
			t.Fatalf("%s retry call: Codex P2 violated — want same blocked handoff %s + ErrExternalOwnerUnassigned, got handoff=%#v err=%v", name, first.HandoffID, retry, err2)
		}
		// Reusing the same idempotency key with a different owner MUST still fail with ErrAlreadyExists!
		conflictReq := req
		conflictReq.TargetTechnicalOwner = "vault-ops"
		if _, err3 := svc.PrepareExternalOperationHandoff(ctx, admin, conflictReq); !errors.Is(err3, ErrAlreadyExists) {
			t.Fatalf("%s conflicting retry: want ErrAlreadyExists, got %v", name, err3)
		}
	}

	runScenario(t, "in-memory", NewInMemorySecretReferenceStore())

	filePath := filepath.Join(t.TempDir(), "codex-p2-blocked.json")
	fs1, err := NewFileSecretReferenceStore(filePath)
	if err != nil {
		t.Fatal(err)
	}
	runScenario(t, "durable-file", fs1)

	// Concurrent blocked retries with same IdempotencyKey across two store instances MUST all return ErrExternalOwnerUnassigned!
	fs2, err := NewFileSecretReferenceStore(filePath)
	if err != nil {
		t.Fatal(err)
	}
	svc1, _, _ := newTestConfiguredSecretService(fs1, func() time.Time { return now })
	svc2, _, _ := newTestConfiguredSecretService(fs2, func() time.Time { return now })
	var wg sync.WaitGroup
	ids := make([]string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			target := svc1
			if idx%2 == 1 {
				target = svc2
			}
			h, e := target.PrepareExternalOperationHandoff(ctx, admin, ExternalOperationHandoffRequest{
				TenantID: "tenant-a", RefID: "sec-blocked-retry", Operation: "rotate-underlying-secret",
				TargetTechnicalOwner: "", IdempotencyKey: "idem-blocked-concurrent-01", Reason: "concurrent missing owner",
			})
			if !errors.Is(e, ErrExternalOwnerUnassigned) || h == nil || h.Status != HandoffStatusBlockedNoOwner {
				t.Errorf("concurrent blocked retry %d: want blocked + ErrExternalOwnerUnassigned, got h=%#v err=%v", idx, h, e)
				return
			}
			ids[idx] = h.HandoffID
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(ids); i++ {
		if ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("concurrent blocked retries returned divergent HandoffIDs: %v", ids)
		}
	}
}
