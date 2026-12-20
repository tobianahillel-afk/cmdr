package inspectionhost

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLot2_CTX05_VerifiedSessionResolverUnambiguousImmutableAndDurable(t *testing.T) {
	now := time.Date(2026, 12, 20, 17, 30, 0, 0, time.UTC)
	tmp := t.TempDir()
	storePath := filepath.Join(tmp, "insp-sessions.json")
	route := "/api/investigate/event-inspection"

	// Ephemeral vs durable honesty check.
	ephem := NewVerifiedSessionResolver()
	if ephem.IsDurable() {
		t.Fatal("CTX-05: in-memory NewVerifiedSessionResolver must report IsDurable() == false")
	}
	var nilRes *VerifiedSessionResolver
	if nilRes.IsDurable() {
		t.Fatal("nil resolver must report IsDurable() == false")
	}

	res, err := NewDurableVerifiedSessionResolver(storePath)
	if err != nil {
		t.Fatalf("NewDurableVerifiedSessionResolver failed: %v", err)
	}
	if !res.IsDurable() {
		t.Fatal("CTX-05: file-backed resolver must report IsDurable() == true")
	}
	res.WithClock(func() time.Time { return now })

	tokA := "insp-opaque-" + "token-alpha-01"
	tokB := "insp-opaque-" + "token-bravo-02"
	tokC := "insp-opaque-" + "token-charlie-03"
	sessAlice := Session{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}
	sessBob := Session{Principal: "bob", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}

	// 1. Register valid token & reject invalid/wildcard sessions.
	if err := res.RegisterSession(tokA, sessAlice, now.Add(30*time.Minute)); err != nil {
		t.Fatalf("RegisterSession tokA failed: %v", err)
	}
	for _, bad := range []Session{
		{Principal: "", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}},
		{Principal: "*", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}},
		{Principal: "alice", Tenant: "*", Environment: "prod", AuthorizedEnvironments: []string{"prod"}},
		{Principal: "alice", Tenant: "tenant-a", Environment: "*", AuthorizedEnvironments: []string{"*"}},
		{Principal: "alice", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{}},
	} {
		if err := res.RegisterSession("insp-opaque-bad-01", bad, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
			t.Fatalf("CTX-05: invalid/wildcard session %+v must fail registration, got %v", bad, err)
		}
	}

	// 2. Reassigning an active token to a different identity or expiry MUST fail closed!
	if err := res.RegisterSession(tokA, sessBob, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: reassigning active token to bob must fail closed, got %v", err)
	}
	if err := res.RegisterSession(tokA, sessAlice, now.Add(2*time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: re-registering active token must fail closed, got %v", err)
	}

	// 3. Duplicate header, duplicate cookie, AND simultaneous Authorization + cmdr_session MUST ALL fail closed!
	dupHdr := httptest.NewRequest(http.MethodPost, route, nil)
	dupHdr.Header.Add("Authorization", "Bearer "+tokA)
	dupHdr.Header.Add("Authorization", "Bearer "+tokA)
	if _, _, err := res.ResolveInspectionSession(dupHdr); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: duplicate Authorization headers must fail closed, got %v", err)
	}

	dupCookie := httptest.NewRequest(http.MethodPost, route, nil)
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	dupCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, _, err := res.ResolveInspectionSession(dupCookie); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: duplicate cmdr_session cookies must fail closed, got %v", err)
	}

	dualIdentical := httptest.NewRequest(http.MethodPost, route, nil)
	dualIdentical.Header.Set("Authorization", "Bearer "+tokA)
	dualIdentical.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, _, err := res.ResolveInspectionSession(dualIdentical); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: simultaneous Authorization + cmdr_session (even identical) must fail closed, got %v", err)
	}

	dualConflict := httptest.NewRequest(http.MethodPost, route, nil)
	dualConflict.Header.Set("Authorization", "Bearer "+tokA)
	dualConflict.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokB})
	if _, _, err := res.ResolveInspectionSession(dualConflict); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: contradictory Authorization + cmdr_session must fail closed, got %v", err)
	}

	dualMalformed := httptest.NewRequest(http.MethodPost, route, nil)
	dualMalformed.Header.Set("Authorization", "Basic bad")
	dualMalformed.AddCookie(&http.Cookie{Name: "cmdr_session", Value: tokA})
	if _, _, err := res.ResolveInspectionSession(dualMalformed); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: malformed Authorization + valid cookie must fail closed, got %v", err)
	}

	blankAuth := httptest.NewRequest(http.MethodPost, route, nil)
	blankAuth.Header.Set("Authorization", "   ")
	if _, _, err := res.ResolveInspectionSession(blankAuth); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: blank Authorization header must fail closed, got %v", err)
	}

	// 4. Explicit RotateSession atomically revokes tokA and activates tokB!
	if err := res.RotateSession(tokA, tokA, sessAlice, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: rotating token onto itself must fail closed, got %v", err)
	}
	if err := res.RotateSession(tokA, tokB, sessAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("CTX-05: legitimate RotateSession failed: %v", err)
	}
	reqA := httptest.NewRequest(http.MethodPost, route, nil)
	reqA.Header.Set("Authorization", "Bearer "+tokA)
	if _, _, err := res.ResolveInspectionSession(reqA); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: rotated-out tokA must be immediately revoked, got %v", err)
	}
	reqB := httptest.NewRequest(http.MethodPost, route, nil)
	reqB.Header.Set("Authorization", "Bearer "+tokB)
	if _, got, err := res.ResolveInspectionSession(reqB); err != nil || got.Principal != "alice" {
		t.Fatalf("CTX-05: rotated-in tokB must resolve cleanly, got %+v err=%v", got, err)
	}
	if err := res.RotateSession(tokA, tokC, sessAlice, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: rotating revoked token must fail closed, got %v", err)
	}
	if err := res.RotateSession(tokB, tokA, sessAlice, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: rotating onto already-revoked token must fail closed, got %v", err)
	}

	// 5. Verify raw tokens NEVER appear on disk (only SHA-256 digests)!
	rawDisk, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read durable session file: %v", err)
	}
	if strings.Contains(string(rawDisk), tokA) || strings.Contains(string(rawDisk), tokB) {
		t.Fatal("CTX-05: raw inspection session token leaked onto disk snapshot!")
	}

	// 6. Reopen from disk (process restart): revocations persist and cannot be resurrected!
	reopened, err := NewDurableVerifiedSessionResolver(storePath)
	if err != nil {
		t.Fatalf("reopen durable inspection session resolver failed: %v", err)
	}
	reopened.WithClock(func() time.Time { return now })
	if _, _, err := reopened.ResolveInspectionSession(reqA); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: tokA revocation must survive restart, got %v", err)
	}
	if err := reopened.RegisterSession(tokA, sessAlice, now.Add(2*time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: tokA must not be resurrectable after restart, got %v", err)
	}
	if _, got, err := reopened.ResolveInspectionSession(reqB); err != nil || got.Principal != "alice" {
		t.Fatalf("CTX-05: active tokB must survive restart, got %+v err=%v", got, err)
	}

	// 7. Expiration check + rotating expired token + durable RevokeSessionErr across second restart.
	reopened.WithClock(func() time.Time { return now.Add(2 * time.Hour) })
	if _, _, err := reopened.ResolveInspectionSession(reqB); !errors.Is(err, ErrInspectionExpired) {
		t.Fatalf("CTX-05: expired token must return ErrInspectionExpired, got %v", err)
	}
	if err := reopened.RotateSession(tokB, tokC, sessAlice, now.Add(3*time.Hour)); !errors.Is(err, ErrInspectionExpired) {
		t.Fatalf("CTX-05: rotating expired token must return ErrInspectionExpired, got %v", err)
	}
	reopened.WithClock(func() time.Time { return now })
	if err := reopened.RevokeSessionErr(tokB); err != nil {
		t.Fatalf("RevokeSessionErr failed: %v", err)
	}
	reopened2, err := NewDurableVerifiedSessionResolver(storePath)
	if err != nil {
		t.Fatalf("second reopen failed: %v", err)
	}
	reopened2.WithClock(func() time.Time { return now })
	if _, _, err := reopened2.ResolveInspectionSession(reqB); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("CTX-05: tokB revocation must survive second restart, got %v", err)
	}

	// P2-5: Wildcard principal ("all", "ALL", "*") & path traversal ("a/b", "a..b") MUST be rejected;
	// RotateSession MUST reject cross-principal and cross-tenant identity changes!
	for _, badPrincipal := range []string{"all", "ALL", "*", "alice/evil", "alice\\evil", "alice..evil"} {
		if err := reopened2.RegisterSession("tok-ctx05-bad-p-"+badPrincipal+"-12345", Session{
			Principal: badPrincipal, Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"},
		}, now.Add(time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
			t.Fatalf("P2-5: invalid/wildcard principal %q must fail RegisterSession, got %v", badPrincipal, err)
		}
		if validInspectionSessionScope(Session{Principal: badPrincipal, Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, "tenant-a", "prod") {
			t.Fatalf("P2-5: validInspectionSessionScope must reject principal %q", badPrincipal)
		}
	}
	tokCross := "tok-ctx05-insp-cross-ident-1"
	if err := reopened2.RegisterSession(tokCross, sessAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokCross: %v", err)
	}
	if err := reopened2.RotateSession(tokCross, "tok-ctx05-insp-cross-prin-1", Session{Principal: "bob", Tenant: "tenant-a", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(2*time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("P2-5: cross-principal RotateSession must fail closed, got %v", err)
	}
	if err := reopened2.RotateSession(tokCross, "tok-ctx05-insp-cross-ten-1", Session{Principal: "alice", Tenant: "tenant-b", Environment: "prod", AuthorizedEnvironments: []string{"prod"}}, now.Add(2*time.Hour)); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("P2-5: cross-tenant RotateSession must fail closed, got %v", err)
	}

	// Codex P1 (PRRT_kwDOR7G4ec7GrDoK): Persistence failure on RevokeSessionErr / RevokeSession MUST
	// still revoke the token in memory (fail closed) while surfacing the persistence error on RevokeSessionErr!
	failPath := filepath.Join(tmp, "insp-revoke-fail-store.json")
	failRes, err := NewDurableVerifiedSessionResolver(failPath)
	if err != nil {
		t.Fatalf("new failRes: %v", err)
	}
	failRes.WithClock(func() time.Time { return now })
	tokFail1 := "tok-codex-p1-insp-diskfail-1"
	tokFail2 := "tok-codex-p1-insp-diskfail-2"
	if err := failRes.RegisterSession(tokFail1, sessAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokFail1: %v", err)
	}
	if err := failRes.RegisterSession(tokFail2, sessAlice, now.Add(time.Hour)); err != nil {
		t.Fatalf("register tokFail2: %v", err)
	}
	_ = os.Remove(failPath)
	if err := os.MkdirAll(filepath.Join(failPath, "blocker"), 0o750); err != nil {
		t.Fatalf("setup dir blocker: %v", err)
	}
	if err := failRes.RevokeSessionErr(tokFail1); err == nil {
		t.Fatal("Codex P1: RevokeSessionErr must return persistence error when storePath is unwritable")
	}
	reqFail1 := httptest.NewRequest(http.MethodGet, "/api/event-inspection", nil)
	reqFail1.Header.Set("Authorization", "Bearer "+tokFail1)
	if _, _, err := failRes.ResolveInspectionSession(reqFail1); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("Codex P1: token revoked during disk persistence error must fail closed in memory, got %v", err)
	}
	failRes.RevokeSession(tokFail2)
	reqFail2 := httptest.NewRequest(http.MethodGet, "/api/event-inspection", nil)
	reqFail2.Header.Set("Authorization", "Bearer "+tokFail2)
	if _, _, err := failRes.ResolveInspectionSession(reqFail2); !errors.Is(err, ErrInspectionUnauthorized) {
		t.Fatalf("Codex P1: RevokeSession wrapper must fail closed in memory even on disk failure, got %v", err)
	}
	// Opening a directory as a durable store must fail closed with ErrInspectionStoreCorrupt.
	if _, err := NewDurableVerifiedSessionResolver(failPath); !errors.Is(err, ErrInspectionStoreCorrupt) {
		t.Fatalf("opening directory as inspection session store must fail closed, got %v", err)
	}

	// 8. Corrupt / empty / invalid snapshots fail closed!
	if _, err := NewDurableVerifiedSessionResolver(""); !errors.Is(err, ErrInspectionStoreCorrupt) {
		t.Fatalf("empty path must fail closed, got %v", err)
	}
	for name, body := range map[string]string{
		"empty.json":       "",
		"bad_json.json":    "{bad",
		"bad_schema.json":  `{"schema_version":99,"sessions":[]}`,
		"unknown_fld.json": `{"schema_version":1,"extra":true,"sessions":[]}`,
		"trailing.json":    `{"schema_version":1,"sessions":[]} {}`,
		"bad_hex.json":     `{"schema_version":1,"sessions":[{"token_sha256":"zz","session":{"Principal":"a","Tenant":"t","Environment":"e","AuthorizedEnvironments":["e"]},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"bad_scope.json":   `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","session":{"Principal":"a","Tenant":"*","Environment":"e","AuthorizedEnvironments":["e"]},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"wild_prin.json":   `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","session":{"Principal":"all","Tenant":"t","Environment":"e","AuthorizedEnvironments":["e"]},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"bad_envs.json":    `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","session":{"Principal":"a","Tenant":"t","Environment":"e","AuthorizedEnvironments":[]},"expires_at":"2026-12-20T18:00:00Z"}]}`,
		"dup_digest.json":  `{"schema_version":1,"sessions":[{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","session":{"Principal":"a","Tenant":"t","Environment":"e","AuthorizedEnvironments":["e"]},"expires_at":"2026-12-20T18:00:00Z"},{"token_sha256":"0000000000000000000000000000000000000000000000000000000000000000","session":{"Principal":"b","Tenant":"t","Environment":"e","AuthorizedEnvironments":["e"]},"expires_at":"2026-12-20T18:00:00Z"}]}`,
	} {
		p := filepath.Join(tmp, name)
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := NewDurableVerifiedSessionResolver(p); !errors.Is(err, ErrInspectionStoreCorrupt) {
			t.Fatalf("CTX-05: corrupt snapshot %s must fail closed with ErrInspectionStoreCorrupt, got %v", name, err)
		}
	}
}
