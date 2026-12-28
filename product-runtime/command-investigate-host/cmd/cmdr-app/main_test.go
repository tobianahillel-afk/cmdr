package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type failingEntropyReader struct{}

func (failingEntropyReader) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestCmdrAppCredentialsAndLoopbackValidation(t *testing.T) {
	if _, err := appCredentialsFrom(nil); err == nil {
		t.Fatal("nil reader must fail")
	}
	if _, err := appCredentialsFrom(failingEntropyReader{}); err == nil {
		t.Fatal("failing entropy reader must refuse startup")
	}
	creds, err := newAppCredentials()
	if err != nil || !creds.valid() {
		t.Fatalf("newAppCredentials failed: %v", err)
	}
	if err := validateLoopbackAddr("127.0.0.1:8080"); err != nil {
		t.Fatalf("loopback IPv4 must pass: %v", err)
	}
	if err := validateLoopbackAddr("localhost:0"); err != nil {
		t.Fatalf("localhost must pass: %v", err)
	}
	if err := validateLoopbackAddr("0.0.0.0:8080"); err == nil {
		t.Fatal("0.0.0.0 must be rejected")
	}
	if err := validateLoopbackAddr("not-a-host-port"); err == nil {
		t.Fatal("malformed addr must be rejected")
	}
}

func TestCmdrAppSeededWorkspaceFrontDoorAndRestartPersistence(t *testing.T) {
	dir := t.TempDir()
	creds, err := newAppCredentials()
	if err != nil {
		t.Fatalf("newAppCredentials: %v", err)
	}
	ws, err := buildSeededUnifiedCMDRWorkspace(dir, creds)
	if err != nil {
		t.Fatalf("buildSeededUnifiedCMDRWorkspace: %v", err)
	}
	h, err := newUnifiedCMDRFrontDoor(ws, creds)
	if err != nil {
		t.Fatalf("newUnifiedCMDRFrontDoor: %v", err)
	}
	if _, err := newUnifiedCMDRFrontDoor(nil, creds); err == nil {
		t.Fatal("nil workspace must fail")
	}
	if _, err := buildSeededUnifiedCMDRWorkspace(dir, appCredentials{}); err == nil {
		t.Fatal("invalid creds must fail")
	}

	reqWithBasic := func(path, user, pass, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
		if user != "" {
			r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+pass)))
		}
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 1. Unauthenticated browser request prompts Basic auth (401); wrong password -> 401.
	if rec := reqWithBasic("/", "", "", "text/html"); rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("expected 401 Basic challenge, got %d", rec.Code)
	}
	if rec := reqWithBasic("/", "operator", "wrong-password", "text/html"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password expected 401, got %d", rec.Code)
	}

	// 2. Operator Basic Auth accesses unified Home and all 4 products on the SAME server.
	for _, path := range []string{
		"/", "/command/incidents", "/investigate/cases", "/studio/library", "/studio/skills", "/settings/context", "/settings/secrets",
	} {
		rec := reqWithBasic(path, "operator", creds.operatorPassword, "text/html")
		if rec.Code != http.StatusOK {
			t.Fatalf("operator GET %s expected 200, got %d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// 3. command-only persona sees ONLY Command and gets 403 on Investigate, Studio, Settings.
	if rec := reqWithBasic("/", "command-only", creds.commandOnlyPassword, "text/html"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "/command/incidents") ||
		strings.Contains(rec.Body.String(), "/studio/library") ||
		strings.Contains(rec.Body.String(), "/settings/secrets") {
		t.Fatalf("command-only home leaked foreign product links: %d %s", rec.Code, rec.Body.String())
	}
	if rec := reqWithBasic("/command/incidents", "command-only", creds.commandOnlyPassword, "text/html"); rec.Code != http.StatusOK {
		t.Fatalf("command-only /command/incidents expected 200, got %d", rec.Code)
	}
	for _, denied := range []string{"/investigate/cases", "/studio/library", "/settings/secrets"} {
		if rec := reqWithBasic(denied, "command-only", creds.commandOnlyPassword, "text/html"); rec.Code != http.StatusForbidden {
			t.Fatalf("command-only %s expected 403, got %d", denied, rec.Code)
		}
	}

	// 4. Bearer token works directly as well.
	rBearer := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rBearer.Header.Set("Authorization", "Bearer "+creds.operatorToken)
	rBearer.Header.Set("Accept", "application/json")
	recB := httptest.NewRecorder()
	h.ServeHTTP(recB, rBearer)
	if recB.Code != http.StatusOK || !strings.Contains(recB.Body.String(), `"application":"CMDR"`) {
		t.Fatalf("bearer JSON home failed: %d %s", recB.Code, recB.Body.String())
	}

	// 4b. L2 P1-3 security regressions: duplicate Authorization headers, Basic+cookie dual-channel, non-loopback Host, nil URL!
	rDup := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rDup.Header.Add("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("operator:"+creds.operatorPassword)))
	rDup.Header.Add("Authorization", "Bearer "+creds.commandOnlyToken)
	recDup := httptest.NewRecorder()
	h.ServeHTTP(recDup, rDup)
	if recDup.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate Authorization headers expected 401, got %d", recDup.Code)
	}
	rDual := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rDual.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("operator:"+creds.operatorPassword)))
	rDual.AddCookie(&http.Cookie{Name: "cmdr_session", Value: creds.operatorToken})
	recDual := httptest.NewRecorder()
	h.ServeHTTP(recDual, rDual)
	if recDual.Code != http.StatusUnauthorized {
		t.Fatalf("simultaneous Basic + cmdr_session cookie expected 401, got %d", recDual.Code)
	}
	rBadHost := httptest.NewRequest(http.MethodGet, "http://evil.example:8080/", nil)
	rBadHost.Host = "evil.example:8080"
	rBadHost.Header.Set("Authorization", "Bearer "+creds.operatorToken)
	recBadHost := httptest.NewRecorder()
	h.ServeHTTP(recBadHost, rBadHost)
	if recBadHost.Code != http.StatusForbidden {
		t.Fatalf("non-loopback Host expected 403, got %d", recBadHost.Code)
	}
	recNil := httptest.NewRecorder()
	h.ServeHTTP(recNil, &http.Request{})
	if recNil.Code != http.StatusBadRequest {
		t.Fatalf("nil URL request expected 400, got %d", recNil.Code)
	}
	if !isLoopbackHostHeader("LOCALHOST:8080") || !isLoopbackHostHeader("[::1]:8080") || isLoopbackHostHeader("") {
		t.Fatal("isLoopbackHostHeader edge check failed")
	}

	// 5. Idempotent reload on the SAME workspace dir preserves seeded data without duplicate errors.
	creds2, _ := newAppCredentials()
	ws2, err := buildSeededUnifiedCMDRWorkspace(dir, creds2)
	if err != nil {
		t.Fatalf("idempotent reload failed: %v", err)
	}
	if _, ok := ws2.Command.CommandStore.GetIncident(appTenant, appEnvironment, "inc-lab-1"); !ok {
		t.Fatal("seeded incident missing after reload")
	}

	// 6. run() rejects non-loopback address cleanly without starting server,
	// and runWithContext() boots a real loopback server on 127.0.0.1:0 and shuts down cleanly!
	var out bytes.Buffer
	if err := run([]string{"-addr", "0.0.0.0:9999"}, &out); err == nil {
		t.Fatal("run() must reject non-loopback addr")
	}
	if err := run([]string{"-bad-flag"}, &out); err == nil {
		t.Fatal("run() must reject invalid flags")
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	var liveOut bytes.Buffer
	if err := runWithContext(runCtx, []string{"-addr", "127.0.0.1:0"}, &liveOut); err != nil {
		t.Fatalf("runWithContext loopback startup failed: %v", err)
	}
	if !strings.Contains(liveOut.String(), "CMDR Unified Local Application listening on http://127.0.0.1:") {
		t.Fatalf("expected startup banner, got: %s", liveOut.String())
	}
	// Exercise explicit -workspace-dir & failing stdout writer error branch + nil BasicAuth.
	if _, ok := creds.tokenForBasicAuth(nil); ok {
		t.Fatal("nil request must fail tokenForBasicAuth")
	}
	if err := runWithContext(runCtx, []string{"-addr", "127.0.0.1:0", "-workspace-dir", dir}, failingWriter{}); err == nil {
		t.Fatal("failing stdout writer must return error")
	}
}
