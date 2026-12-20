package commandinvestigatehost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestLot2_CTX05_WorkspaceSessionResolverUnambiguousImmutableAndDurable(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "ws-sessions.json")

	// Ephemeral vs durable honesty check.
	ephem := NewWorkspaceSessionResolver()
	if ephem.IsDurable() {
		t.Fatal("CTX-05: in-memory NewWorkspaceSessionResolver must report IsDurable() == false")
	}
	var nilRes *WorkspaceSessionResolver
	if nilRes.IsDurable() {
		t.Fatal("nil resolver must report IsDurable() == false")
	}

	res, err := NewDurableWorkspaceSessionResolver(storePath)
	if err != nil {
		t.Fatalf("NewDurableWorkspaceSessionResolver failed: %v", err)
	}
	if !res.IsDurable() {
		t.Fatal("CTX-05: file-backed resolver must report IsDurable() == true")
	}
	res.WithClock(func() time.Time { return now })

	tokA := "ws-opaque-" + "token-alpha-01"
	tokB := "ws-opaque-" + "token-bravo-02"
	tokC := "ws-opaque-" + "token-charlie-03"
	scopeAlice := queue.SessionScope{Principal: "alice", Tenant: "tenant-a", Environment: "prod"}
	scopeBob := queue.SessionScope{Principal: "bob", Tenant: "tenant-a", Environment: "prod"}

	// 1. Register valid token & reject invalid/wildcard principals/tenants/envs.
	if err := res.RegisterSession(tokA, scopeAlice, now.Add(30*time.Minute)); err != nil {
		t.Fatalf("RegisterSession tokA failed: %v", err)
	}
	for _, badScope := range []queue.SessionScope{
		{Principal: "", Tenant: "tenant-a", Environment: "prod"},
		{Principal: "*", Tenant: "tenant-a", Environment: "prod"},
		{Principal: "all", Tenant: "tenant-a", Environment: "prod"},
		{Principal: "alice", Tenant: "*", Environment: "prod"},
		{Principal: "alice", Tenant: "tenant-a", Environment: "*"},
	} {
		if err := res.RegisterSession("ws-opaque-bad-scope-01", badScope, now.Add(time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
			t.Fatalf("CTX-05: invalid/wildcard scope %+v must fail registration, got %v", badScope, err)
		}
	}

	// 2. Reassignment of an ALREADY ACTIVE token to a new identity or expiry MUST fail closed!
	if err := res.RegisterSession(tokA, scopeBob, now.Add(time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: reassigning active token to bob must fail closed, got %v", err)
	}
	if err := res.RegisterSession(tokA, scopeAlice, now.Add(2*time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: re-registering active token must fail closed, got %v", err)
	}

	// 3. Duplicate Authorization header, duplicate cmdr_session cookie, AND simultaneous Authorization + cmdr_session MUST ALL fail closed!
	dupHdr := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dupHdr.Header.Add("Authorization", "Bearer "+tokA)
	dupHdr.Header.Add("Authorization", "Bearer "+tokA)
	if _, err := res.ResolveSession(ctx, dupHdr); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: duplicate Authorization headers must fail closed, got %v", err)
	}

	dupCookie := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, err := res.ResolveSession(ctx, dupCookie); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: duplicate cmdr_session cookies must fail closed, got %v", err)
	}

	dualIdentical := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dualIdentical.Header.Set("Authorization", "Bearer "+tokA)
	dualIdentical.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, err := res.ResolveSession(ctx, dualIdentical); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: simultaneous Authorization + cmdr_session (even identical) must fail closed, got %v", err)
	}

	dualConflict := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dualConflict.Header.Set("Authorization", "Bearer "+tokA)
	dualConflict.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokB})
	if _, err := res.ResolveSession(ctx, dualConflict); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: contradictory Authorization + cmdr_session must fail closed, got %v", err)
	}

	dualMalformedHdr := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	dualMalformedHdr.Header.Set("Authorization", "Basic invalid")
	dualMalformedHdr.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, err := res.ResolveSession(ctx, dualMalformedHdr); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: malformed Authorization + valid cookie must fail closed (no silent fallback), got %v", err)
	}

	blankAuth := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	blankAuth.Header.Set("Authorization", "   ")
	if _, err := res.ResolveSession(ctx, blankAuth); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: blank Authorization header must fail closed, got %v", err)
	}

	// 4. Explicit RotateSession atomically revokes tokA and activates tokB!
	if err := res.RotateSession(tokA, tokA, scopeAlice, now.Add(time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: rotating token onto itself must fail closed, got %v", err)
	}
	if err := res.RotateSession(tokA, tokB, scopeAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("CTX-05: legitimate RotateSession failed: %v", err)
	}
	reqA := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	reqA.Header.Set("Authorization", "Bearer "+tokA)
	if _, err := res.ResolveSession(ctx, reqA); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: rotated-out tokA must be immediately revoked, got %v", err)
	}
	reqB := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	reqB.Header.Set("Authorization", "Bearer "+tokB)
	if got, err := res.ResolveSession(ctx, reqB); err != nil || got.Principal != "alice" {
		t.Fatalf("CTX-05: rotated-in tokB must resolve cleanly, got %+v err=%v", got, err)
	}
	// Rotating an already revoked token fails closed; rotating onto already-used tokA fails closed!
	if err := res.RotateSession(tokA, tokC, scopeAlice, now.Add(time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: rotating revoked token must fail closed, got %v", err)
	}
	if err := res.RotateSession(tokB, tokA, scopeAlice, now.Add(time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: rotating onto previously revoked token must fail closed, got %v", err)
	}

	// 5. Verify raw tokens NEVER appear on disk (only SHA-256 digests)!
	rawDisk, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read durable session file: %v", err)
	}
	if strings.Contains(string(rawDisk), tokA) || strings.Contains(string(rawDisk), tokB) {
		t.Fatal("CTX-05: raw session token leaked onto disk snapshot!")
	}

	// 6. Reopen from disk (process restart simulation): tokA stays permanently revoked & cannot be resurrected, tokB stays active until expiry!
	reopened, err := NewDurableWorkspaceSessionResolver(storePath)
	if err != nil {
		t.Fatalf("reopen durable session resolver failed: %v", err)
	}
	reopened.WithClock(func() time.Time { return now })
	if _, err := reopened.ResolveSession(ctx, reqA); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: tokA revocation must survive restart, got %v", err)
	}
	if err := reopened.RegisterSession(tokA, scopeAlice, now.Add(2*time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: tokA must not be resurrectable after restart, got %v", err)
	}
	if got, err := reopened.ResolveSession(ctx, reqB); err != nil || got.Principal != "alice" {
		t.Fatalf("CTX-05: active tokB must survive restart, got %+v err=%v", got, err)
	}

	// 7. Expiration check + rotating expired token fails with ErrSessionExpired; revoking tokB survives second restart!
	reopened.WithClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, err := reopened.ResolveSession(ctx, reqB); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("CTX-05: expired token must return ErrSessionExpired, got %v", err)
	}
	if err := reopened.RotateSession(tokB, tokC, scopeAlice, now.Add(3*time.Hour)); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("CTX-05: rotating expired token must return ErrSessionExpired, got %v", err)
	}
	reopened.WithClock(func() time.Time { return now })
	if err := reopened.RevokeSessionErr(tokB); err != nil {
		t.Fatalf("RevokeSessionErr failed: %v", err)
	}
	reopened2, err := NewDurableWorkspaceSessionResolver(storePath)
	if err != nil {
		t.Fatalf("second reopen failed: %v", err)
	}
	reopened2.WithClock(func() time.Time { return now })
	if _, err := reopened2.ResolveSession(ctx, reqB); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("CTX-05: tokB revocation must survive second restart, got %v", err)
	}

	// P2-5: RotateSession MUST reject cross-principal or cross-tenant identity reassignment!
	tokCross := "tok-ctx05-cross-identity-check-1"
	if err := reopened2.RegisterSession(tokCross, scopeAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokCross: %v", err)
	}
	if err := reopened2.RotateSession(tokCross, "tok-ctx05-cross-principal-new-1", queue.SessionScope{Principal: "bob", Tenant: "tenant-a", Environment: "prod"}, now.Add(2*time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P2-5: cross-principal RotateSession must fail closed, got %v", err)
	}
	if err := reopened2.RotateSession(tokCross, "tok-ctx05-cross-tenant-new-1", queue.SessionScope{Principal: "alice", Tenant: "tenant-b", Environment: "prod"}, now.Add(2*time.Hour)); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("P2-5: cross-tenant RotateSession must fail closed, got %v", err)
	}

	// Codex P1 (PRRT_kwDOR7G4ec7GrDoK): Persistence failure on RevokeSessionErr / RevokeSession MUST
	// still revoke the token in memory (fail closed) while surfacing the persistence error on RevokeSessionErr!
	failPath := filepath.Join(tmp, "revoke-fail-store.json")
	failRes, err := NewDurableWorkspaceSessionResolver(failPath)
	if err != nil {
		t.Fatalf("new failRes: %v", err)
	}
	failRes.WithClock(func() time.Time { return now })
	tokFail1 := "tok-codex-p1-revoke-diskfail-1"
	tokFail2 := "tok-codex-p1-revoke-diskfail-2"
	if err := failRes.RegisterSession(tokFail1, scopeAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokFail1: %v", err)
	}
	if err := failRes.RegisterSession(tokFail2, scopeAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokFail2: %v", err)
	}
	// Replace file with a non-empty directory so os.Rename(tmp, failPath) deterministically fails across all OSes!
	_ = os.Remove(failPath)
	if err := os.MkdirAll(filepath.Join(failPath, "blocker"), 0o750); err != nil {
		t.Fatalf("setup dir blocker: %v", err)
	}
	if err := failRes.RevokeSessionErr(tokFail1); err == nil {
		t.Fatal("Codex P1: RevokeSessionErr must return persistence error when storePath is unwritable")
	}
	reqFail1 := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	reqFail1.Header.Set("Authorization", "Bearer "+tokFail1)
	if _, err := failRes.ResolveSession(ctx, reqFail1); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("Codex P1: token revoked during disk persistence error must fail closed in memory, got %v", err)
	}
	failRes.RevokeSession(tokFail2)
	reqFail2 := httptest.NewRequest(http.MethodGet, "/command/work-queue", nil)
	reqFail2.Header.Set("Authorization", "Bearer "+tokFail2)
	if _, err := failRes.ResolveSession(ctx, reqFail2); !errors.Is(err, ErrSessionUnauthorized) {
		t.Fatalf("Codex P1: RevokeSession wrapper must fail closed in memory even on disk failure, got %v", err)
	}
	// Opening a directory as a durable store must fail closed with ErrSessionStoreCorrupt.
	if _, err := NewDurableWorkspaceSessionResolver(failPath); !errors.Is(err, ErrSessionStoreCorrupt) {
		t.Fatalf("opening directory as session store must fail closed, got %v", err)
	}

	// 8. Corrupt / empty / empty-path / duplicate-digest / invalid-schema snapshots fail closed!
	if _, err := NewDurableWorkspaceSessionResolver(""); !errors.Is(err, ErrSessionStoreCorrupt) {
		t.Fatalf("empty path must fail closed, got %v", err)
	}
	for name, body := range map[string]string{
		"empty.json":       "",
		"bad_json.json":    "{bad",
		"bad_schema.json":  `{"schema_version":99,"sessions":[]}`,
		"unknown_fld.json": `{"schema_version":1,"extra":true,"sessions":[]}`,
		"trailing.json":    `{"schema_version":1,"sessions":[]} {}`,
		"bad_hex.json":     `{"schema_version":1,"sessions":[{"token_sha256":"zz","scope":{"principal":"a","tenant":"t","environment":"e"},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"bad_scope.json":   `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","scope":{"principal":"*","tenant":"t","environment":"e"},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"dup_digest.json":  `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","scope":{"principal":"a","tenant":"t","environment":"e"},"expires_at":"2026-12-20T18:00:00Z"},{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","scope":{"principal":"b","tenant":"t","environment":"e"},"expires_at":"2026-12-20T18:00:00Z"}]}`,
	} {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := NewDurableWorkspaceSessionResolver(p); !errors.Is(err, ErrSessionStoreCorrupt) {
			t.Fatalf("CTX-05: corrupt snapshot %s must fail closed with ErrSessionStoreCorrupt, got %v", name, err)
		}
	}
}
