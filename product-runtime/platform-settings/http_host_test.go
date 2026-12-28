package platformsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func newTestSettingsHTTPStack(t *testing.T) (
	http.Handler,
	*VerifiedSettingsSessionResolver,
	*SecretReferenceService,
	*DependencyProjectionService,
	*ContextPreservationService,
	[]byte,
	*time.Time,
) {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	sessPath := filepath.Join(dir, "sessions.json")
	sessions, err := NewDurableVerifiedSettingsSessionResolver(sessPath)
	if err != nil {
		t.Fatalf("NewDurableVerifiedSettingsSessionResolver: %v", err)
	}
	sessions.WithClock(clock)

	secStore, err := NewFileSecretReferenceStore(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatalf("NewFileSecretReferenceStore: %v", err)
	}
	govGate := NewDefaultClass2GovernanceGate()
	for _, act := range []string{
		ActionSecretRegister, ActionSecretActivate, ActionSecretStartRotation,
		ActionSecretCompleteRotation, ActionSecretRevoke, ActionSecretExpire,
		ActionSecretExternalRotate, ActionSecretExternalRevoke, ActionSecretRecordExternalOutcome,
	} {
		govGate.AllowScope("tenant-a", "env-prod", act)
	}
	techAuth := NewDefaultTechnicalOwnerAuthorizer()
	techAuth.AuthorizeOwner("vault-owner-1", "tenant-a", "env-prod", "rotate-underlying-secret")

	secSvc := NewSecretReferenceService(secStore).
		WithClock(clock).
		WithSoDPolicy(CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(DefaultStepUpPolicy{MaxAge: 15 * time.Minute}).
		WithClass2GovernanceGate(govGate).
		WithTechnicalOwnerAuthorizer(techAuth)

	depStore, err := NewFileDependencyProjectionStore(filepath.Join(dir, "deps.json"))
	if err != nil {
		t.Fatalf("NewFileDependencyProjectionStore: %v", err)
	}
	prodAuth := NewDefaultHealthProducerAuthorizer()
	prodAuth.AuthorizeProducer("health-monitor-1", "tenant-a", "env-prod", "runtime-studio-1")
	depSvc := NewDependencyProjectionService(depStore).
		WithClock(clock).
		WithHealthProducerAuthorizer(prodAuth)

	ctxSvc := NewContextPreservationService(secStore, depStore)

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-settings-test")

	handler, err := NewSettingsHTTPHandler(SettingsHTTPConfig{
		Sessions:        sessions,
		ContextSvc:      ctxSvc,
		SecretsSvc:      secSvc,
		DependenciesSvc: depSvc,
		TechnicalOwnerResolver: func(r *http.Request, auth AuthContext) (AuthenticatedTechnicalOwner, bool) {
			if r.Header.Get("X-Test-Server-Tech-Owner") == "vault-owner-1" {
				return AuthenticatedTechnicalOwner{
					OwnerID:       "vault-owner-1",
					TenantID:      auth.TenantID,
					EnvironmentID: auth.EnvironmentID,
				}, true
			}
			return AuthenticatedTechnicalOwner{}, false
		},
		HealthProducerResolver: func(r *http.Request, auth AuthContext) (AuthenticatedHealthProducer, bool) {
			if r.Header.Get("X-Test-Server-Health-Producer") == "health-monitor-1" {
				return AuthenticatedHealthProducer{
					ProducerID:    "health-monitor-1",
					TenantID:      auth.TenantID,
					EnvironmentID: auth.EnvironmentID,
					AllowedKinds:  []DependencyKind{DependencyKindRuntime, DependencyKindProvider, DependencyKindIntegration},
				}, true
			}
			return AuthenticatedHealthProducer{}, false
		},
		CSRFSecret: csrfSecret,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("NewSettingsHTTPHandler: %v", err)
	}
	return handler, sessions, secSvc, depSvc, ctxSvc, csrfSecret, &now
}

func testAdminAuth(principal, tenant, env string) AuthContext {
	return AuthContext{
		PrincipalID:                    principal,
		TenantID:                       tenant,
		EnvironmentID:                  env,
		AuthorizedTenants:              []string{tenant},
		AuthorizedEnvironments:         []string{env},
		ExplicitAuthorizedTenants:      true,
		ExplicitAuthorizedEnvironments: true,
		Permissions: map[string]bool{
			PermPlatformSettingsTenantRead:          true,
			PermPlatformSettingsTenantManage:        true,
			PermPlatformSettingsEnvironmentRead:     true,
			PermPlatformSettingsEnvironmentManage:   true,
			PermPlatformSettingsSecretRefRead:       true,
			PermPlatformSettingsSecretRefManage:     true,
			PermPlatformSettingsModelProviderRead:   true,
			PermPlatformSettingsModelProviderManage: true,
			PermPlatformSettingsIntegrationRead:     true,
			PermPlatformSettingsIntegrationManage:   true,
			PermPlatformSettingsSandboxRead:         true,
			PermPlatformSettingsSandboxManage:       true,
			PermSettingsHealthRead:                  true,
		},
	}
}

func doSettingsReq(
	t *testing.T,
	h http.Handler,
	method, target, token, contentType string,
	body []byte,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, target, bytes.NewReader(body))
	} else {
		req = httptest.NewRequest(method, target, http.NoBody)
	}
	req.Host = "settings.cmdr.local"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func fetchSettingsCSRF(t *testing.T, h http.Handler, token string) string {
	t.Helper()
	rr := doSettingsReq(t, h, http.MethodGet, "/settings/context", token, "", nil, map[string]string{
		"Accept": "application/json",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 fetching CSRF token, got %d: %s", rr.Code, rr.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal CSRF payload: %v", err)
	}
	tok, _ := payload["csrf_token"].(string)
	if len(tok) != 64 {
		t.Fatalf("expected 64-char hex CSRF token, got %q", tok)
	}
	return tok
}

func TestSettingsHTTPConstructorValidation(t *testing.T) {
	if _, err := NewSettingsHTTPHandler(SettingsHTTPConfig{}); err == nil {
		t.Fatal("expected error for nil services")
	}
	dir := t.TempDir()
	sessions := NewVerifiedSettingsSessionResolver()
	secStore, _ := NewFileSecretReferenceStore(filepath.Join(dir, "s.json"))
	depStore, _ := NewFileDependencyProjectionStore(filepath.Join(dir, "d.json"))
	if _, err := NewSettingsHTTPHandler(SettingsHTTPConfig{
		Sessions:        sessions,
		ContextSvc:      NewContextPreservationService(secStore, depStore),
		SecretsSvc:      NewSecretReferenceService(secStore),
		DependenciesSvc: NewDependencyProjectionService(depStore),
		CSRFSecret:      []byte("short"),
	}); err == nil {
		t.Fatal("expected error for short CSRF secret")
	}
	if sessions.IsDurable() {
		t.Fatal("in-memory resolver should not report durable")
	}
	if _, err := NewDurableVerifiedSettingsSessionResolver("   "); err == nil {
		t.Fatal("expected error for blank durable session path")
	}
}

func TestSettingsDurableSessionRestartRevocationAndSecurity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	r1, err := NewDurableVerifiedSettingsSessionResolver(path)
	if err != nil {
		t.Fatalf("open r1: %v", err)
	}
	r1.WithClock(clock)
	if !r1.IsDurable() {
		t.Fatal("expected durable resolver")
	}
	admin := testAdminAuth("admin-1", "tenant-a", "env-prod")
	if err := r1.RegisterSession("tok-durable-alpha-01", admin, now.Add(time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	// Reject invalid tokens, wildcards, or identity rebinding.
	if err := r1.RegisterSession("short", admin, now.Add(time.Hour)); err == nil {
		t.Fatal("expected rejection for short token")
	}
	badAuth := admin
	badAuth.TenantID = "*"
	if err := r1.RegisterSession("tok-durable-bad-01", badAuth, now.Add(time.Hour)); err == nil {
		t.Fatal("expected rejection for wildcard tenant")
	}
	otherAdmin := testAdminAuth("admin-2", "tenant-a", "env-prod")
	if err := r1.RegisterSession("tok-durable-alpha-01", otherAdmin, now.Add(time.Hour)); err == nil {
		t.Fatal("expected rejection for identity rebinding")
	}
	// Verify raw token is NEVER stored on disk.
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	if strings.Contains(string(rawBytes), "tok-durable-alpha-01") {
		t.Fatal("raw session token leaked into durable session file")
	}

	// Simulate restart with fresh resolver instance.
	r2, err := NewDurableVerifiedSettingsSessionResolver(path)
	if err != nil {
		t.Fatalf("reopen r2: %v", err)
	}
	r2.WithClock(clock)

	// Cookie auth succeeds, dual Authorization+cookie fails closed.
	reqCookie := httptest.NewRequest(http.MethodGet, "/settings/context", http.NoBody)
	reqCookie.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-durable-alpha-01"})
	if _, got, err := r2.ResolveSettingsSession(reqCookie); err != nil || got.PrincipalID != "admin-1" {
		t.Fatalf("cookie session resolution failed: err=%v auth=%+v", err, got)
	}
	reqDual := httptest.NewRequest(http.MethodGet, "/settings/context", http.NoBody)
	reqDual.Header.Set("Authorization", "Bearer tok-durable-alpha-01")
	reqDual.AddCookie(&http.Cookie{Name: "cmdr_session", Value: "tok-durable-alpha-01"})
	if _, _, err := r2.ResolveSettingsSession(reqDual); err == nil {
		t.Fatal("dual Authorization+cookie must fail closed")
	}
	reqBadScheme := httptest.NewRequest(http.MethodGet, "/settings/context", http.NoBody)
	reqBadScheme.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	if _, _, err := r2.ResolveSettingsSession(reqBadScheme); err == nil {
		t.Fatal("non-Bearer Authorization must fail closed")
	}

	// Dynamic permission revoke/grant + step-up + offline overrides.
	r2.RevokePermission("admin-1", "tenant-a", PermPlatformSettingsSecretRefManage)
	r2.GrantPermission("admin-1", "tenant-a", PermPlatformSettingsTenantRead)
	r2.SetStepUp("admin-1", "tenant-a", true, now, "mfa-ev-1")
	r2.SetOffline("admin-1", "tenant-a", true)
	reqBearer := httptest.NewRequest(http.MethodGet, "/settings/context", http.NoBody)
	reqBearer.Header.Set("Authorization", "Bearer tok-durable-alpha-01")
	_, got, err := r2.ResolveSettingsSession(reqBearer)
	if err != nil {
		t.Fatalf("resolve bearer: %v", err)
	}
	if got.Permissions[PermPlatformSettingsSecretRefManage] || !got.StepUpVerified || !got.Offline {
		t.Fatalf("expected live overrides applied, got %+v", got)
	}

	// Expiry fails closed.
	now = now.Add(2 * time.Hour)
	if _, _, err := r2.ResolveSettingsSession(reqBearer); err != ErrSettingsSessionExpired {
		t.Fatalf("expected ErrSettingsSessionExpired, got %v", err)
	}
	now = now.Add(-2 * time.Hour)

	// Permanent revocation survives restart and blocks resurrection.
	if err := r2.RevokeSession("tok-durable-alpha-01"); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	r3, err := NewDurableVerifiedSettingsSessionResolver(path)
	if err != nil {
		t.Fatalf("reopen r3: %v", err)
	}
	r3.WithClock(clock)
	if _, _, err := r3.ResolveSettingsSession(reqBearer); err == nil {
		t.Fatal("revoked session must remain rejected after restart")
	}
	if err := r3.RegisterSession("tok-durable-alpha-01", admin, now.Add(time.Hour)); err == nil {
		t.Fatal("revoked session token must never be resurrected")
	}

	// Corrupt session snapshot fails closed.
	badPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(badPath, []byte(`{"schema_version":99,"sessions":[]}`), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := NewDurableVerifiedSettingsSessionResolver(badPath); err == nil {
		t.Fatal("expected error for unsupported schema version")
	}
}

func TestSettingsHTTPFullEndToEndLifecycleAndHTMLViews(t *testing.T) {
	h, sessions, _, _, _, _, now := newTestSettingsHTTPStack(t)

	creator := testAdminAuth("admin-creator", "tenant-a", "env-prod")
	approver := testAdminAuth("admin-approver", "tenant-a", "env-prod")
	tenantB := testAdminAuth("admin-b", "tenant-b", "env-prod")

	const tokCreator = "tok-settings-creator-1"
	const tokApprover = "tok-settings-approver-1"
	const tokTenantB = "tok-settings-tenantb-1"
	if err := sessions.RegisterSession(tokCreator, creator, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("register creator: %v", err)
	}
	if err := sessions.RegisterSession(tokApprover, approver, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("register approver: %v", err)
	}
	if err := sessions.RegisterSession(tokTenantB, tenantB, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("register tenant-b: %v", err)
	}

	csrfCreator := fetchSettingsCSRF(t, h, tokCreator)
	csrfApprover := fetchSettingsCSRF(t, h, tokApprover)

	// 1. GET /settings/context HTML renders Context Bar, empty state, and escaped XSS-safe output.
	rr := doSettingsReq(t, h, http.MethodGet, "/settings/context?return=/settings/secrets", tokCreator, "", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /settings/context HTML expected 200, got %d", rr.Code)
	}
	htmlBody := rr.Body.String()
	for _, want := range []string{
		`aria-label="Context bar"`, `tenant-a`, `env-prod`, `data-context="return-link" href="/settings/secrets"`,
		`data-ui-state="empty"`, `name="_csrf"`,
	} {
		if !strings.Contains(htmlBody, want) {
			t.Fatalf("GET /settings/context HTML missing %q", want)
		}
	}
	if csp := rr.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") {
		t.Fatalf("unexpected CSP header: %q", csp)
	}
	// F06: Unwired foreign ?return=/studio/tools is scrubbed fail-closed from return-link.
	rrForbRet := doSettingsReq(t, h, http.MethodGet, "/settings/context?return=/studio/tools", tokCreator, "", nil, nil)
	if rrForbRet.Code != http.StatusOK || strings.Contains(rrForbRet.Body.String(), `data-context="return-link"`) {
		t.Fatalf("F06 unwired foreign ?return= must be scrubbed fail-closed, got %d", rrForbRet.Code)
	}

	// F08: Synthetic ?ui_state= must be rejected with 400 Bad Request across all values; offline comes from real server state!
	for _, st := range []string{"loading", "empty", "partial", "stale", "partial-stale", "error", "offline"} {
		rSt := doSettingsReq(t, h, http.MethodGet, "/settings/context?ui_state="+st, tokCreator, "", nil, nil)
		if rSt.Code != http.StatusBadRequest {
			t.Fatalf("F08 synthetic ui_state %q expected 400, got %d", st, rSt.Code)
		}
	}
	sessions.SetOffline("admin-creator", "tenant-a", true)
	rOff := doSettingsReq(t, h, http.MethodGet, "/settings/context", tokCreator, "", nil, nil)
	if rOff.Code != http.StatusOK || !strings.Contains(rOff.Body.String(), `data-ui-state="offline"`) || !strings.Contains(rOff.Body.String(), `disabled`) {
		t.Fatalf("real offline state on /settings/context failed: status=%d", rOff.Code)
	}
	sessions.SetOffline("admin-creator", "tenant-a", false)

	// 2. POST /settings/context/project (JSON) and POST /settings/context/evaluate-return.
	projBody, _ := json.Marshal(map[string]any{
		"_csrf":               csrfCreator,
		"source_product":      "Settings",
		"destination_product": "Settings",
		"environment_ref":     "env-prod",
		"return_origin":       "/settings/secrets",
		"correlation_id":      "corr-ctx-1",
	})
	rrProj := doSettingsReq(t, h, http.MethodPost, "/settings/context/project", tokCreator, "application/json", projBody, map[string]string{
		"Origin":         "http://settings.cmdr.local",
		"Sec-Fetch-Site": "same-origin",
	})
	if rrProj.Code != http.StatusOK {
		t.Fatalf("POST /settings/context/project expected 200, got %d: %s", rrProj.Code, rrProj.Body.String())
	}
	var projResp struct {
		Envelope contextenvelope.Result `json:"envelope"`
	}
	if err := json.Unmarshal(rrProj.Body.Bytes(), &projResp); err != nil {
		t.Fatalf("decode project response: %v", err)
	}
	if !projResp.Envelope.ServerAuthorized || projResp.Envelope.ReturnOrigin != "/settings/secrets" {
		t.Fatalf("unexpected projected envelope: %+v", projResp.Envelope)
	}
	evalBody, _ := json.Marshal(map[string]any{
		"envelope":       projResp.Envelope,
		"correlation_id": "corr-ctx-2",
	})
	rrEval := doSettingsReq(t, h, http.MethodPost, "/settings/context/evaluate-return", tokCreator, "application/json", evalBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrEval.Code != http.StatusOK {
		t.Fatalf("POST /settings/context/evaluate-return expected 200, got %d: %s", rrEval.Code, rrEval.Body.String())
	}

	// 3. POST /settings/secrets/register via application/x-www-form-urlencoded (HTML form path).
	form := url.Values{
		"_csrf":             {csrfCreator},
		"ref_id":            {"sec-api-key-1"},
		"purpose":           {"CMDR Studio <script>alert(1)</script> connector"},
		"secret_type":       {"api-key"},
		"opaque_locator":    {"vault://kv/tenant-a/env-prod/sec-api-key-1"},
		"allowed_consumers": {"cmdr-studio,platform-settings"},
		"allowed_scopes":    {"read:intel,execute:query"},
		"expires_at":        {now.Add(24 * time.Hour).Format(time.RFC3339)},
		"reason":            {"initial-registration"},
	}
	rrReg := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/register", tokCreator, "application/x-www-form-urlencoded", []byte(form.Encode()), nil)
	if rrReg.Code != http.StatusCreated {
		t.Fatalf("POST /settings/secrets/register expected 201, got %d: %s", rrReg.Code, rrReg.Body.String())
	}
	if !strings.Contains(rrReg.Body.String(), `"value_exposed":false`) || !strings.Contains(rrReg.Body.String(), `"masked_value":"***"`) {
		t.Fatalf("register response must enforce masked output: %s", rrReg.Body.String())
	}

	// GET /settings/secrets HTML escapes XSS payload & masks secret value.
	rrSecList := doSettingsReq(t, h, http.MethodGet, "/settings/secrets", tokCreator, "", nil, nil)
	if rrSecList.Code != http.StatusOK {
		t.Fatalf("GET /settings/secrets expected 200, got %d", rrSecList.Code)
	}
	if strings.Contains(rrSecList.Body.String(), "<script>alert(1)</script>") {
		t.Fatal("XSS payload was not HTML-escaped in /settings/secrets")
	}
	if !strings.Contains(rrSecList.Body.String(), "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(rrSecList.Body.String(), "***") {
		t.Fatal("expected escaped purpose and *** masking in /settings/secrets")
	}
	// JSON list returns value_exposed=false.
	rrSecListJSON := doSettingsReq(t, h, http.MethodGet, "/settings/secrets", tokCreator, "", nil, map[string]string{"Accept": "application/json"})
	if rrSecListJSON.Code != http.StatusOK || !strings.Contains(rrSecListJSON.Body.String(), `"value_exposed":false`) {
		t.Fatalf("GET /settings/secrets JSON failed: %d %s", rrSecListJSON.Code, rrSecListJSON.Body.String())
	}

	// 4. POST /settings/secrets/validate (Class 1 zero-mutation).
	valBody, _ := json.Marshal(map[string]any{"ref_id": "sec-api-key-1"})
	rrVal := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokCreator, "application/json", valBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrVal.Code != http.StatusOK {
		t.Fatalf("POST /settings/secrets/validate expected 200, got %d: %s", rrVal.Code, rrVal.Body.String())
	}

	// 5. POST /settings/secrets/transition:
	//    (a) Client attempting to spoof step_up_verified in JSON is rejected 400 (DisallowUnknownFields).
	spoofBody, _ := json.Marshal(map[string]any{
		"ref_id":           "sec-api-key-1",
		"expected_version": 1,
		"target_state":     "active",
		"reason":           "activate",
		"step_up_verified": true,
	})
	rrSpoof := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", spoofBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrSpoof.Code != http.StatusBadRequest {
		t.Fatalf("client step_up_verified spoofing must fail 400, got %d", rrSpoof.Code)
	}
	//    (b) Activate pending -> active succeeds (version 1 -> 2).
	actBody, _ := json.Marshal(map[string]any{
		"ref_id":           "sec-api-key-1",
		"expected_version": 1,
		"target_state":     "active",
		"reason":           "activate-secret",
	})
	rrAct := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", actBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrAct.Code != http.StatusOK {
		t.Fatalf("pending->active transition expected 200, got %d: %s", rrAct.Code, rrAct.Body.String())
	}
	//    (c) Sensitive transition active -> rotating WITHOUT server-side step-up is rejected 403!
	rotBody, _ := json.Marshal(map[string]any{
		"ref_id":           "sec-api-key-1",
		"expected_version": 2,
		"target_state":     "rotating",
		"reason":           "start-rotation",
	})
	rrNoStepUp := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", rotBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrNoStepUp.Code != http.StatusForbidden {
		t.Fatalf("missing server step-up on active->rotating must fail 403, got %d: %s", rrNoStepUp.Code, rrNoStepUp.Body.String())
	}
	//    (d) Approver WITH server step-up starts rotation active -> rotating (version 2 -> 3).
	sessions.SetStepUp("admin-approver", "tenant-a", true, *now, "mfa-approver-1")
	rrRot := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", rotBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrRot.Code != http.StatusOK {
		t.Fatalf("step-up approver start-rotation expected 200, got %d: %s", rrRot.Code, rrRot.Body.String())
	}
	//    (e) Creator WITH server step-up trying to complete rotation rotating -> active fails 403 due to CreatorDistinctSoDPolicy!
	sessions.SetStepUp("admin-creator", "tenant-a", true, *now, "mfa-creator-1")
	completeRotBody, _ := json.Marshal(map[string]any{
		"ref_id":             "sec-api-key-1",
		"expected_version":   3,
		"target_state":       "active",
		"new_opaque_locator": "vault://kv/tenant-a/env-prod/sec-api-key-1-v2",
		"reason":             "complete-rotation",
	})
	rrSoD := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokCreator, "application/json", completeRotBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrSoD.Code != http.StatusForbidden {
		t.Fatalf("SoD creator-distinct on complete-rotation must fail 403, got %d: %s", rrSoD.Code, rrSoD.Body.String())
	}
	//    (f) Distinct approver WITH server step-up completes rotation rotating -> active (version 3 -> 4).
	rrComp := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", completeRotBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrComp.Code != http.StatusOK {
		t.Fatalf("distinct step-up approver complete-rotation expected 200, got %d: %s", rrComp.Code, rrComp.Body.String())
	}
	//    (g) Stale CAS expected_version=3 returns 409 Conflict.
	rrCAS := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokApprover, "application/json", completeRotBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrCAS.Code != http.StatusConflict {
		t.Fatalf("stale expected_version must fail 409, got %d: %s", rrCAS.Code, rrCAS.Body.String())
	}

	// 6. POST /settings/secrets/handoff:
	//    (a) Blank owner returns honest 409 Conflict with blocked-no-canonical-owner handoff payload.
	blockedHandoffBody, _ := json.Marshal(map[string]any{
		"ref_id":    "sec-api-key-1",
		"operation": "rotate-underlying-secret",
		"reason":    "scheduled-rotation",
	})
	rrBlockedH := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/handoff", tokApprover, "application/json", blockedHandoffBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrBlockedH.Code != http.StatusConflict || !strings.Contains(rrBlockedH.Body.String(), "blocked-no-canonical-owner") {
		t.Fatalf("blank owner handoff must return 409 with blocked-no-canonical-owner, got %d: %s", rrBlockedH.Code, rrBlockedH.Body.String())
	}
	//    (b) Valid technical owner creates handoff 201.
	okHandoffBody, _ := json.Marshal(map[string]any{
		"ref_id":                 "sec-api-key-1",
		"operation":              "rotate-underlying-secret",
		"target_technical_owner": "vault-owner-1",
		"reason":                 "scheduled-rotation",
		"expires_at":             now.Add(1 * time.Hour).Format(time.RFC3339),
	})
	rrHandoff := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/handoff", tokApprover, "application/json", okHandoffBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrHandoff.Code != http.StatusCreated {
		t.Fatalf("valid handoff expected 201, got %d: %s", rrHandoff.Code, rrHandoff.Body.String())
	}
	var handoffResp struct {
		Handoff ExternalOperationHandoff `json:"handoff"`
	}
	if err := json.Unmarshal(rrHandoff.Body.Bytes(), &handoffResp); err != nil {
		t.Fatalf("decode handoff: %v", err)
	}

	// 7. POST /settings/secrets/external-outcome:
	//    (a) Without server-verified TechnicalOwnerResolver header -> 403 (never self-declared!).
	outBody, _ := json.Marshal(map[string]any{
		"ref_id":           "sec-api-key-1",
		"expected_version": 4,
		"handoff_id":       handoffResp.Handoff.HandoffID,
		"technical_owner":  "vault-owner-1",
		"operation":        "rotate-underlying-secret",
		"result":           "success",
		"summary":          "Vault rotated key version 42",
		"evidence_ref":     "vault-audit-42",
		"observed_at":      now.Format(time.RFC3339),
	})
	rrForgedOwner := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/external-outcome", tokApprover, "application/json", outBody, map[string]string{
		"X-CSRF-Token": csrfApprover,
	})
	if rrForgedOwner.Code != http.StatusForbidden {
		t.Fatalf("self-declared technical_owner without server resolver must fail 403, got %d", rrForgedOwner.Code)
	}
	//    (b) With server-attested TechnicalOwner -> 200 OK.
	rrAttestedOwner := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/external-outcome", tokApprover, "application/json", outBody, map[string]string{
		"X-CSRF-Token":             csrfApprover,
		"X-Test-Server-Tech-Owner": "vault-owner-1",
	})
	if rrAttestedOwner.Code != http.StatusOK {
		t.Fatalf("server-attested external outcome expected 200, got %d: %s", rrAttestedOwner.Code, rrAttestedOwner.Body.String())
	}

	// GET /settings/secrets/{ref_id} HTML & JSON show distinct ref state vs external outcome + SET-AUD-001 audit log.
	rrSecDetail := doSettingsReq(t, h, http.MethodGet, "/settings/secrets/sec-api-key-1", tokCreator, "", nil, nil)
	if rrSecDetail.Code != http.StatusOK {
		t.Fatalf("GET /settings/secrets/sec-api-key-1 HTML expected 200, got %d", rrSecDetail.Code)
	}
	for _, want := range []string{"sec-api-key-1", "observed-success", "SET-AUD-001", "External Operation Handoffs", "***"} {
		if !strings.Contains(rrSecDetail.Body.String(), want) {
			t.Fatalf("secret detail HTML missing %q", want)
		}
	}
	rrSecDetailJSON := doSettingsReq(t, h, http.MethodGet, "/settings/secrets/sec-api-key-1", tokCreator, "", nil, map[string]string{"Accept": "application/json"})
	if rrSecDetailJSON.Code != http.StatusOK || !strings.Contains(rrSecDetailJSON.Body.String(), `"observed-success"`) {
		t.Fatalf("secret detail JSON failed: %d %s", rrSecDetailJSON.Code, rrSecDetailJSON.Body.String())
	}

	// Cross-tenant anti-oracle: tenant-b probing sec-api-key-1 gets uniform 404.
	rrCrossTenant := doSettingsReq(t, h, http.MethodGet, "/settings/secrets/sec-api-key-1", tokTenantB, "", nil, map[string]string{"Accept": "application/json"})
	if rrCrossTenant.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant secret probe must return 404, got %d", rrCrossTenant.Code)
	}

	// 8. Dependencies lifecycle: upsert -> health (forged 403 vs attested 200) -> consumers -> revoke -> GET list/detail HTML+JSON.
	upsertBody, _ := json.Marshal(map[string]any{
		"ref_id":                 "runtime-studio-1",
		"kind":                   "runtime",
		"display_name":           "CMDR Studio Runner",
		"health_state":           "available",
		"compatible_asset_kinds": []string{"tool"},
		"allowed_consumers":      []string{"cmdr-studio"},
		"checked_at":             now.Format(time.RFC3339),
		"expires_at":             now.Add(20 * time.Minute).Format(time.RFC3339),
		"authoritative_source":   "platform-health-monitor",
		"evidence_ref":           "health-ev-1",
	})
	rrUpsert := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/upsert", tokCreator, "application/json", upsertBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrUpsert.Code != http.StatusOK {
		t.Fatalf("POST /settings/dependencies/upsert expected 200, got %d: %s", rrUpsert.Code, rrUpsert.Body.String())
	}

	healthBody, _ := json.Marshal(map[string]any{
		"ref_id":               "runtime-studio-1",
		"expected_version":     1,
		"health_state":         "degraded",
		"checked_at":           now.Add(1 * time.Minute).Format(time.RFC3339),
		"expires_at":           now.Add(20 * time.Minute).Format(time.RFC3339),
		"authoritative_source": "platform-health-monitor",
		"evidence_ref":         "health-ev-2",
		"message":              "elevated latency",
	})
	rrForgedHealth := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/health", tokCreator, "application/json", healthBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrForgedHealth.Code != http.StatusForbidden {
		t.Fatalf("forged health producer without server resolver must fail 403, got %d", rrForgedHealth.Code)
	}
	rrOKHealth := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/health", tokCreator, "application/json", healthBody, map[string]string{
		"X-CSRF-Token":                  csrfCreator,
		"X-Test-Server-Health-Producer": "health-monitor-1",
	})
	if rrOKHealth.Code != http.StatusOK {
		t.Fatalf("attested health report expected 200, got %d: %s", rrOKHealth.Code, rrOKHealth.Body.String())
	}

	// GET /settings/dependencies detects degraded state -> partial UI banner.
	rrDepList := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies?kind=runtime", tokCreator, "", nil, nil)
	if rrDepList.Code != http.StatusOK || !strings.Contains(rrDepList.Body.String(), `data-ui-state="partial"`) {
		t.Fatalf("GET /settings/dependencies HTML expected 200 + partial state, got %d", rrDepList.Code)
	}
	rrDepDetail := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies/runtime-studio-1", tokCreator, "", nil, nil)
	if rrDepDetail.Code != http.StatusOK || !strings.Contains(rrDepDetail.Body.String(), "elevated latency") {
		t.Fatalf("GET /settings/dependencies/{id} HTML failed: %d", rrDepDetail.Code)
	}
	rrDepDetailJSON := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies/runtime-studio-1", tokCreator, "", nil, map[string]string{"Accept": "application/json"})
	if rrDepDetailJSON.Code != http.StatusOK || !strings.Contains(rrDepDetailJSON.Body.String(), `"degraded"`) {
		t.Fatalf("GET /settings/dependencies/{id} JSON failed: %d", rrDepDetailJSON.Code)
	}

	// Update consumers & revoke via form-urlencoded.
	consBody, _ := json.Marshal(map[string]any{
		"ref_id":            "runtime-studio-1",
		"expected_version":  2,
		"allowed_consumers": []string{"cmdr-studio", "platform-settings"},
		"reason":            "add-settings-consumer",
	})
	rrCons := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/consumers", tokCreator, "application/json", consBody, map[string]string{
		"X-CSRF-Token": csrfCreator,
	})
	if rrCons.Code != http.StatusOK {
		t.Fatalf("POST /settings/dependencies/consumers expected 200, got %d: %s", rrCons.Code, rrCons.Body.String())
	}
	revForm := url.Values{
		"_csrf":            {csrfCreator},
		"ref_id":           {"runtime-studio-1"},
		"expected_version": {"3"},
		"revoked":          {"true"},
		"reason":           {"maintenance-window"},
	}
	rrRev := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/revoke", tokCreator, "application/x-www-form-urlencoded", []byte(revForm.Encode()), nil)
	if rrRev.Code != http.StatusOK {
		t.Fatalf("POST /settings/dependencies/revoke expected 200, got %d: %s", rrRev.Code, rrRev.Body.String())
	}
}

func TestSettingsHTTPAdversarialGuardsAndPermissionDenials(t *testing.T) {
	h, sessions, _, _, _, _, now := newTestSettingsHTTPStack(t)

	admin := testAdminAuth("admin-1", "tenant-a", "env-prod")
	lowPriv := AuthContext{
		PrincipalID:                    "viewer-1",
		TenantID:                       "tenant-a",
		EnvironmentID:                  "env-prod",
		AuthorizedTenants:              []string{"tenant-a"},
		AuthorizedEnvironments:         []string{"env-prod"},
		ExplicitAuthorizedTenants:      true,
		ExplicitAuthorizedEnvironments: true,
		Permissions:                    map[string]bool{},
	}
	const tokAdmin = "tok-settings-adv-admin"
	const tokLow = "tok-settings-adv-low"
	_ = sessions.RegisterSession(tokAdmin, admin, now.Add(time.Hour))
	_ = sessions.RegisterSession(tokLow, lowPriv, now.Add(time.Hour))
	csrfAdmin := fetchSettingsCSRF(t, h, tokAdmin)

	// 1. Unauthenticated requests fail 401.
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/secrets", "", "", nil, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET expected 401, got %d", rr.Code)
	}
	// 2. Method mismatch -> 405 with Allow header.
	if rr := doSettingsReq(t, h, http.MethodDelete, "/settings/secrets", tokAdmin, "", nil, nil); rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("DELETE on GET route expected 405+Allow:GET, got %d %q", rr.Code, rr.Header().Get("Allow"))
	}
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/secrets/register", tokAdmin, "", nil, nil); rr.Code != http.StatusMethodNotAllowed || rr.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET on POST route expected 405+Allow:POST, got %d %q", rr.Code, rr.Header().Get("Allow"))
	}
	// 3. Unknown routes -> 404.
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/unknown", tokAdmin, "", nil, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", rr.Code)
	}
	// 4. Client-supplied scope query params & invalid ui_state/kind -> 400.
	for _, bad := range []string{
		"/settings/secrets?tenant=tenant-b",
		"/settings/secrets?step_up=true",
		"/settings/secrets?ui_state=hacked",
		"/settings/secrets?kind=runtime",
		"/settings/dependencies?kind=invalid",
		"/settings/secrets/bad..id",
		"/settings/dependencies/bad..id",
	} {
		if rr := doSettingsReq(t, h, http.MethodGet, bad, tokAdmin, "", nil, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("bad GET %q expected 400, got %d", bad, rr.Code)
		}
	}
	// 5. Cross-origin Origin / Sec-Fetch-Site / missing or forged CSRF -> 403.
	body := []byte(`{"ref_id":"sec-1"}`)
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "application/json", body, map[string]string{
		"Origin":       "https://evil.example",
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin Origin expected 403, got %d", rr.Code)
	}
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "application/json", body, map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"X-CSRF-Token":   csrfAdmin,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", rr.Code)
	}
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "application/json", body, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF expected 403, got %d", rr.Code)
	}
	// 6. Unsupported Content-Type -> 415; trailing JSON -> 400.
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "text/plain", body, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain POST expected 415, got %d", rr.Code)
	}
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "application/json", []byte(`{"ref_id":"sec-1"}{"extra":1}`), map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON expected 400, got %d", rr.Code)
	}
	// 7. Raw secret material rejected 400 on /settings/secrets/register (with server step-up active).
	sessions.SetStepUp("admin-1", "tenant-a", true, *now, "mfa-admin-1")
	rawSecretBody, _ := json.Marshal(map[string]any{
		"ref_id":         "sec-raw-bad",
		"purpose":        "test",
		"secret_type":    "api-key",
		"opaque_locator": "-----BEGIN PRIVATE KEY-----fake-material",
		"reason":         "bad",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/register", tokAdmin, "application/json", rawSecretBody, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusBadRequest {
		t.Fatalf("raw secret locator expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	// 8. Unauthorized viewer sees "Sensitive metadata unavailable" HTML on /settings/secrets and 403 on context/dependencies.
	for _, route := range []string{"/settings/context", "/settings/secrets", "/settings/dependencies"} {
		rrHTML := doSettingsReq(t, h, http.MethodGet, route, tokLow, "", nil, nil)
		if rrHTML.Code != http.StatusForbidden || !strings.Contains(rrHTML.Body.String(), `data-ui-state="permission-denied"`) {
			t.Fatalf("low-priv HTML %s expected 403 permission-denied, got %d", route, rrHTML.Code)
		}
		if route == "/settings/secrets" && !strings.Contains(rrHTML.Body.String(), "Sensitive metadata unavailable") {
			t.Fatal("/settings/secrets denied HTML must render 'Sensitive metadata unavailable'")
		}
		rrJSON := doSettingsReq(t, h, http.MethodGet, route, tokLow, "", nil, map[string]string{"Accept": "application/json"})
		if rrJSON.Code != http.StatusForbidden {
			t.Fatalf("low-priv JSON %s expected 403, got %d", route, rrJSON.Code)
		}
	}
	// 9. Offline mode disables HTML forms and rejects POST mutations with 409 Conflict.
	sessions.SetOffline("admin-1", "tenant-a", true)
	rrOffHTML := doSettingsReq(t, h, http.MethodGet, "/settings/secrets", tokAdmin, "", nil, nil)
	if rrOffHTML.Code != http.StatusOK || !strings.Contains(rrOffHTML.Body.String(), `data-ui-state="offline"`) {
		t.Fatalf("offline /settings/secrets HTML expected 200+offline, got %d", rrOffHTML.Code)
	}
	regBody, _ := json.Marshal(map[string]any{
		"ref_id":         "sec-off-1",
		"purpose":        "offline test",
		"secret_type":    "api-key",
		"opaque_locator": "vault://kv/tenant-a/env-prod/sec-off-1",
		"reason":         "offline",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/register", tokAdmin, "application/json", regBody, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusConflict {
		t.Fatalf("offline POST mutation must fail 409, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestSettingsHTTPEdgeCasesCoverageAndAutoDegradedStates(t *testing.T) {
	h, sessions, _, depSvc, _, csrfSecret, now := newTestSettingsHTTPStack(t)

	admin := testAdminAuth("admin-cov", "tenant-a", "env-prod")
	lowPriv := AuthContext{
		PrincipalID: "viewer-cov", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		ExplicitAuthorizedTenants: true, ExplicitAuthorizedEnvironments: true,
		Permissions: map[string]bool{},
	}
	const tokAdmin = "tok-settings-cov-admin"
	const tokLow = "tok-settings-cov-low"
	_ = sessions.RegisterSession(tokAdmin, admin, now.Add(2*time.Hour))
	_ = sessions.RegisterSession(tokLow, lowPriv, now.Add(2*time.Hour))
	csrfAdmin := fetchSettingsCSRF(t, h, tokAdmin)

	// Exercise in-memory VerifiedSettingsSessionResolver (non-durable) + nil receivers.
	mem := NewVerifiedSettingsSessionResolver()
	mem.WithClock(func() time.Time { return *now })
	if err := mem.RegisterSession("tok-inmem-01", admin, now.Add(time.Hour)); err != nil {
		t.Fatalf("in-mem RegisterSession: %v", err)
	}
	reqMem := httptest.NewRequest(http.MethodGet, "/settings/context", http.NoBody)
	reqMem.Header.Set("Authorization", "Bearer tok-inmem-01")
	if _, got, err := mem.ResolveSettingsSession(reqMem); err != nil || got.PrincipalID != "admin-cov" {
		t.Fatalf("in-mem resolve failed: %v", err)
	}
	_ = mem.RevokeSession("tok-inmem-01")
	if _, _, err := mem.ResolveSettingsSession(reqMem); err == nil {
		t.Fatal("in-mem revoked session must fail")
	}
	// Nil-safe guard methods and invalid session auth paths.
	var nilSess *VerifiedSettingsSessionResolver
	nilSess.RevokePermission("a", "b", "c")
	nilSess.GrantPermission("a", "b", "c")
	nilSess.SetStepUp("a", "b", true, *now, "ev")
	nilSess.SetOffline("a", "b", true)
	if nilSess.IsDurable() {
		t.Fatal("nil session resolver cannot be durable")
	}
	if _, _, err := nilSess.ResolveSettingsSession(nil); err == nil {
		t.Fatal("nil resolver must fail closed")
	}
	badEnv := admin
	badEnv.EnvironmentID = "*"
	if err := mem.RegisterSession("tok-inmem-badenv", badEnv, now.Add(time.Hour)); err == nil {
		t.Fatal("wildcard env must fail")
	}
	badAuthTenants := admin
	badAuthTenants.AuthorizedTenants = []string{"*"}
	if err := mem.RegisterSession("tok-inmem-badat", badAuthTenants, now.Add(time.Hour)); err == nil {
		t.Fatal("wildcard authorized tenant must fail")
	}
	badAuthEnvs := admin
	badAuthEnvs.AuthorizedEnvironments = []string{"*"}
	if err := mem.RegisterSession("tok-inmem-badae", badAuthEnvs, now.Add(time.Hour)); err == nil {
		t.Fatal("wildcard authorized env must fail")
	}

	// Project context first so GET /settings/context renders non-empty diagnostics HTML table!
	projOK, _ := json.Marshal(map[string]any{
		"source_product":      "Settings",
		"destination_product": "Settings",
		"return_origin":       "/settings/secrets",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/context/project", tokAdmin, "application/json", projOK, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusOK {
		t.Fatalf("project ok expected 200, got %d", rr.Code)
	}
	rrCtxPop := doSettingsReq(t, h, http.MethodGet, "/settings/context?return=/settings/dependencies", tokAdmin, "", nil, nil)
	if rrCtxPop.Code != http.StatusOK || !strings.Contains(rrCtxPop.Body.String(), "<table>") {
		t.Fatalf("populated /settings/context HTML expected table, got %d", rrCtxPop.Code)
	}
	// Foreign destination product fails 403 on /settings/context/project.
	projForeign, _ := json.Marshal(map[string]any{
		"source_product":      "Settings",
		"destination_product": "Investigate",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/context/project", tokAdmin, "application/json", projForeign, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("foreign destination expected 403, got %d: %s", rr.Code, rr.Body.String())
	}

	// CSRF mismatch between body _csrf and X-CSRF-Token header -> 403; duplicate Origin/Sec-Fetch-Site -> 403.
	mismatchBody, _ := json.Marshal(map[string]any{"_csrf": csrfAdmin, "ref_id": "sec-x"})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/validate", tokAdmin, "application/json", mismatchBody, map[string]string{
		"X-CSRF-Token": strings.Repeat("a", 64),
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("CSRF mismatch expected 403, got %d", rr.Code)
	}
	reqDup := httptest.NewRequest(http.MethodPost, "/settings/secrets/validate", bytes.NewReader([]byte(`{"ref_id":"sec-x"}`)))
	reqDup.Host = "settings.cmdr.local"
	reqDup.Header.Set("Authorization", "Bearer "+tokAdmin)
	reqDup.Header.Set("Content-Type", "application/json")
	reqDup.Header.Add("Origin", "http://settings.cmdr.local")
	reqDup.Header.Add("Origin", "http://settings.cmdr.local")
	rrDup := httptest.NewRecorder()
	h.ServeHTTP(rrDup, reqDup)
	if rrDup.Code != http.StatusForbidden {
		t.Fatalf("duplicate Origin header expected 403, got %d", rrDup.Code)
	}
	reqDupSFS := httptest.NewRequest(http.MethodPost, "/settings/secrets/validate", bytes.NewReader([]byte(`{"ref_id":"sec-x"}`)))
	reqDupSFS.Host = "settings.cmdr.local"
	reqDupSFS.Header.Set("Authorization", "Bearer "+tokAdmin)
	reqDupSFS.Header.Set("Content-Type", "application/json")
	reqDupSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	reqDupSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	rrDupSFS := httptest.NewRecorder()
	h.ServeHTTP(rrDupSFS, reqDupSFS)
	if rrDupSFS.Code != http.StatusForbidden {
		t.Fatalf("duplicate Sec-Fetch-Site header expected 403, got %d", rrDupSFS.Code)
	}

	// Invalid RFC3339 timestamps across POST endpoints -> 400.
	badTSCases := []struct {
		path string
		body map[string]any
		hdrs map[string]string
	}{
		{"/settings/secrets/register", map[string]any{"ref_id": "s1", "purpose": "p", "secret_type": "api-key", "opaque_locator": "vault://k/1", "expires_at": "not-a-time"}, nil},
		{"/settings/secrets/transition", map[string]any{"ref_id": "s1", "expected_version": 1, "target_state": "active", "new_expires_at": "not-a-time", "reason": "r"}, nil},
		{"/settings/secrets/handoff", map[string]any{"ref_id": "s1", "operation": "rotate-underlying-secret", "reason": "r", "expires_at": "not-a-time"}, nil},
		{"/settings/secrets/external-outcome", map[string]any{"ref_id": "s1", "expected_version": 1, "handoff_id": "h1", "technical_owner": "vault-owner-1", "operation": "rotate-underlying-secret", "result": "success", "summary": "ok", "observed_at": "not-a-time"}, map[string]string{"X-Test-Server-Tech-Owner": "vault-owner-1"}},
		{"/settings/dependencies/upsert", map[string]any{"ref_id": "d1", "kind": "runtime", "display_name": "D1", "health_state": "available", "checked_at": "not-a-time", "authoritative_source": "m", "evidence_ref": "e"}, nil},
		{"/settings/dependencies/upsert", map[string]any{"ref_id": "d1", "kind": "runtime", "display_name": "D1", "health_state": "available", "expires_at": "not-a-time", "authoritative_source": "m", "evidence_ref": "e"}, nil},
		{"/settings/dependencies/health", map[string]any{"ref_id": "d1", "expected_version": 1, "health_state": "available", "checked_at": "not-a-time", "authoritative_source": "m", "evidence_ref": "e"}, map[string]string{"X-Test-Server-Health-Producer": "health-monitor-1"}},
		{"/settings/dependencies/health", map[string]any{"ref_id": "d1", "expected_version": 1, "health_state": "available", "expires_at": "not-a-time", "authoritative_source": "m", "evidence_ref": "e"}, map[string]string{"X-Test-Server-Health-Producer": "health-monitor-1"}},
	}
	for _, tc := range badTSCases {
		raw, _ := json.Marshal(tc.body)
		hdrs := map[string]string{"X-CSRF-Token": csrfAdmin}
		for k, v := range tc.hdrs {
			hdrs[k] = v
		}
		if rr := doSettingsReq(t, h, http.MethodPost, tc.path, tokAdmin, "application/json", raw, hdrs); rr.Code != http.StatusBadRequest {
			t.Fatalf("bad timestamp on %s expected 400, got %d: %s", tc.path, rr.Code, rr.Body.String())
		}
	}

	// Bad form integer / bad form field -> 400.
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/secrets/transition", tokAdmin, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrfAdmin+"&ref_id=s1&expected_version=notanint&target_state=active&reason=r"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad form expected_version expected 400, got %d", rr.Code)
	}

	// Detail 403 HTML for low-priv caller on /settings/secrets/{id} and /settings/dependencies/{id}.
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/secrets/any-sec", tokLow, "", nil, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("low-priv secret detail HTML expected 403, got %d", rr.Code)
	}
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies/any-dep", tokLow, "", nil, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("low-priv dep detail HTML expected 403, got %d", rr.Code)
	}
	// Detail 404 for unknown dependency.
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies/missing-dep", tokAdmin, "", nil, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("missing dep detail expected 404, got %d", rr.Code)
	}

	// Auto-detection of stale + partial-stale on /settings/dependencies when one dep is stale and another is degraded!
	_, _ = depSvc.UpsertProjection(httptest.NewRequest(http.MethodGet, "/", http.NoBody).Context(), admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "dep-degraded",
		Kind: DependencyKindProvider, DisplayName: "Degraded Provider", HealthState: DependencyStateDegraded,
		CheckedAt: *now, ExpiresAt: now.Add(2 * time.Hour),
		AuthoritativeSource: "mon", EvidenceRef: "ev-deg",
	})
	_, _ = depSvc.UpsertProjection(httptest.NewRequest(http.MethodGet, "/", http.NoBody).Context(), admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "dep-stale",
		Kind: DependencyKindIntegration, DisplayName: "Stale Integration", HealthState: DependencyStateAvailable,
		CheckedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-1 * time.Hour),
		AuthoritativeSource: "mon", EvidenceRef: "ev-stale",
	})
	rrPS := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies", tokAdmin, "", nil, map[string]string{"Accept": "application/json"})
	if rrPS.Code != http.StatusOK || !strings.Contains(rrPS.Body.String(), `"partial-stale"`) {
		t.Fatalf("expected auto-detected partial-stale on /settings/dependencies, got %d: %s", rrPS.Code, rrPS.Body.String())
	}
	rrStaleDetail := doSettingsReq(t, h, http.MethodGet, "/settings/dependencies/dep-stale", tokAdmin, "", nil, map[string]string{"Accept": "application/json"})
	if rrStaleDetail.Code != http.StatusOK || !strings.Contains(rrStaleDetail.Body.String(), `"stale"`) {
		t.Fatalf("expected auto-detected stale on dep-stale, got %d: %s", rrStaleDetail.Code, rrStaleDetail.Body.String())
	}

	// Server-authorized return path rejects unsafe URLs, unmounted routes, and unwired foreign routes (F06).
	sh := h.(*settingsHTTPHandler)
	testCtx := httptest.NewRequest(http.MethodGet, "/", http.NoBody).Context()
	if isSyntacticallySafeSettingsReturnPath("//evil.example") || sh.authorizeReturnPath(testCtx, admin, "/settings/general") != "" {
		t.Fatal("unsafe or unmounted return path must be rejected")
	}
	if sh.authorizeReturnPath(testCtx, admin, "/studio/control-room") != "" || sh.authorizeReturnPath(testCtx, admin, "/settings/secrets") != "/settings/secrets" {
		t.Fatal("unwired foreign return must fail closed while authorized Settings route succeeds")
	}

	// Nil TechnicalOwnerResolver / HealthProducerResolver handler fails closed 403.
	dir2 := t.TempDir()
	secStore2, _ := NewFileSecretReferenceStore(filepath.Join(dir2, "s2.json"))
	depStore2, _ := NewFileDependencyProjectionStore(filepath.Join(dir2, "d2.json"))
	hNoResolvers, err := NewSettingsHTTPHandler(SettingsHTTPConfig{
		Sessions:        sessions,
		ContextSvc:      NewContextPreservationService(secStore2, depStore2),
		SecretsSvc:      NewSecretReferenceService(secStore2),
		DependenciesSvc: NewDependencyProjectionService(depStore2),
		CSRFSecret:      csrfSecret,
	})
	if err != nil {
		t.Fatalf("hNoResolvers: %v", err)
	}
	outRaw, _ := json.Marshal(map[string]any{
		"ref_id": "s1", "expected_version": 1, "handoff_id": "h1", "technical_owner": "o1",
		"operation": "rotate-underlying-secret", "result": "success", "summary": "ok",
		"observed_at": now.Format(time.RFC3339),
	})
	if rr := doSettingsReq(t, hNoResolvers, http.MethodPost, "/settings/secrets/external-outcome", tokAdmin, "application/json", outRaw, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("nil TechnicalOwnerResolver expected 403, got %d", rr.Code)
	}
	hRaw, _ := json.Marshal(map[string]any{
		"ref_id": "d1", "expected_version": 1, "health_state": "available",
		"authoritative_source": "m", "evidence_ref": "e",
	})
	if rr := doSettingsReq(t, hNoResolvers, http.MethodPost, "/settings/dependencies/health", tokAdmin, "application/json", hRaw, map[string]string{
		"X-CSRF-Token": csrfAdmin,
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("nil HealthProducerResolver expected 403, got %d", rr.Code)
	}
}

func TestSettingsHTTPL2Round2SecurityRegressions(t *testing.T) {
	h, sessions, _, depSvc, _, _, now := newTestSettingsHTTPStack(t)

	// P1-1 + CTX-04: Session with explicit empty AuthorizedTenants fails registration closed.
	emptyATS := testAdminAuth("empty-ats", "tenant-a", "env-prod")
	emptyATS.AuthorizedTenants = []string{}
	emptyATS.ExplicitAuthorizedTenants = true
	if err := sessions.RegisterSession("tok-empty-ats-01", emptyATS, now.Add(time.Hour)); err == nil {
		t.Fatal("P1-1: explicit empty AuthorizedTenants must fail RegisterSession")
	}

	// P1-2: Dual-namespace alias RevokePermission revokes BOTH perm.settings.secret.manage AND perm.platform-settings.secret-reference.manage!
	aliasAdmin := AuthContext{
		PrincipalID: "alias-admin", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		ExplicitAuthorizedTenants: true, ExplicitAuthorizedEnvironments: true,
		Permissions: map[string]bool{
			PermSettingsSecretManage:       true,
			PermSettingsSecretReadMetadata: true,
		},
	}
	const tokAlias = "tok-settings-alias-01"
	if err := sessions.RegisterSession(tokAlias, aliasAdmin, now.Add(time.Hour)); err != nil {
		t.Fatalf("register alias admin: %v", err)
	}
	sessions.RevokePermission("alias-admin", "tenant-a", PermPlatformSettingsSecretRefManage)
	reqAlias := httptest.NewRequest(http.MethodGet, "/settings/secrets", http.NoBody)
	reqAlias.Header.Set("Authorization", "Bearer "+tokAlias)
	_, resolvedAlias, err := sessions.ResolveSettingsSession(reqAlias)
	if err != nil {
		t.Fatalf("resolve alias admin: %v", err)
	}
	if resolvedAlias.CanManageSecretReference() {
		t.Fatal("P1-2: revoking canonical alias must revoke PermSettingsSecretManage too")
	}
	for _, perm := range []string{
		PermPlatformSettingsTenantRead, PermSettingsTenantRead, PermPlatformSettingsTenantManage, PermSettingsTenantManage,
		PermPlatformSettingsSecretRefRead, PermSettingsSecretReadMetadata, PermSettingsSecretManage,
		PermPlatformSettingsModelProviderRead, PermSettingsModelRead, PermPlatformSettingsModelProviderManage, PermSettingsModelManage,
		PermPlatformSettingsIntegrationRead, PermSettingsSourceRead, PermPlatformSettingsIntegrationManage, PermSettingsSourceManage,
		PermPlatformSettingsSandboxRead, PermSettingsSandboxRead, PermPlatformSettingsSandboxManage, PermSettingsSandboxManage,
	} {
		if len(settingsPermissionAliases(perm)) != 2 {
			t.Fatalf("P1-2: expected bidirectional alias pair for %s", perm)
		}
	}

	// P1-3: Duplicate registration of an existing active/expired token digest fails closed, and pre-revoking an unregistered token blocks later registration.
	if err := sessions.RegisterSession(tokAlias, aliasAdmin, now.Add(2*time.Hour)); err == nil {
		t.Fatal("P1-3: duplicate RegisterSession of existing token must fail closed")
	}
	_ = sessions.RevokeSession("tok-pre-tombstone-01")
	if err := sessions.RegisterSession("tok-pre-tombstone-01", aliasAdmin, now.Add(time.Hour)); err == nil {
		t.Fatal("P1-3: pre-revoked token tombstone must block future registration")
	}

	// P1-1: Offline POST /settings/dependencies/health -> 409 Conflict; cross-env scope -> 403; offline /settings/context/project -> 409.
	admin := testAdminAuth("admin-l2", "tenant-a", "env-prod")
	const tokAdmin = "tok-settings-l2-admin"
	if err := sessions.RegisterSession(tokAdmin, admin, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("register admin: %v", err)
	}
	csrf := fetchSettingsCSRF(t, h, tokAdmin)
	_, _ = depSvc.UpsertProjection(httptest.NewRequest(http.MethodGet, "/", http.NoBody).Context(), admin, UpsertDependencyProjectionRequest{
		TenantID: "tenant-a", EnvironmentID: "env-prod", RefID: "runtime-studio-1",
		Kind: DependencyKindRuntime, DisplayName: "Runner", HealthState: DependencyStateAvailable,
		CheckedAt: *now, ExpiresAt: now.Add(time.Hour), AuthoritativeSource: "mon", EvidenceRef: "ev-1",
	})
	crossEnvHealth, _ := json.Marshal(map[string]any{
		"ref_id": "runtime-studio-1", "environment_id": "env-staging", "expected_version": 1,
		"health_state": "degraded", "authoritative_source": "mon", "evidence_ref": "ev-2",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/health", tokAdmin, "application/json", crossEnvHealth, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Health-Producer": "health-monitor-1",
	}); rr.Code != http.StatusForbidden {
		t.Fatalf("P1-1: cross-env /settings/dependencies/health expected 403, got %d: %s", rr.Code, rr.Body.String())
	}
	sessions.SetOffline("admin-l2", "tenant-a", true)
	validHealth, _ := json.Marshal(map[string]any{
		"ref_id": "runtime-studio-1", "expected_version": 1,
		"health_state": "degraded", "authoritative_source": "mon", "evidence_ref": "ev-2",
	})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/health", tokAdmin, "application/json", validHealth, map[string]string{
		"X-CSRF-Token": csrf, "X-Test-Server-Health-Producer": "health-monitor-1",
	}); rr.Code != http.StatusConflict {
		t.Fatalf("P1-1: offline /settings/dependencies/health expected 409, got %d: %s", rr.Code, rr.Body.String())
	}
	projBody, _ := json.Marshal(map[string]any{"source_product": "Settings", "destination_product": "Settings"})
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/context/project", tokAdmin, "application/json", projBody, map[string]string{
		"X-CSRF-Token": csrf,
	}); rr.Code != http.StatusConflict {
		t.Fatalf("P3-4: offline /settings/context/project expected 409, got %d", rr.Code)
	}
	sessions.SetOffline("admin-l2", "tenant-a", false)

	// P2-2: authorizeReturnPath rejects POST-only action routes.
	shP2 := h.(*settingsHTTPHandler)
	p2Ctx := httptest.NewRequest(http.MethodGet, "/", http.NoBody).Context()
	for _, postOnly := range []string{"/settings/secrets/register", "/settings/dependencies/upsert", "/settings/context/project"} {
		if got := shP2.authorizeReturnPath(p2Ctx, admin, postOnly); got != "" {
			t.Fatalf("P2-2: authorizeReturnPath must reject POST-only %s, got %q", postOnly, got)
		}
	}

	// P2-3: Strict uint64 & boolean form parsing rejects trailing garbage and invalid booleans (400).
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/revoke", tokAdmin, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&ref_id=runtime-studio-1&expected_version=1abc&revoked=true&reason=r"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("P2-3: expected_version=1abc must fail 400, got %d", rr.Code)
	}
	if rr := doSettingsReq(t, h, http.MethodPost, "/settings/dependencies/revoke", tokAdmin, "application/x-www-form-urlencoded",
		[]byte("_csrf="+csrf+"&ref_id=runtime-studio-1&expected_version=1&revoked=yes&reason=r"), nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("P2-3: revoked=yes must fail 400 instead of silently coercing false, got %d", rr.Code)
	}

	// P3-1: JSON responses omit Access-Control-Allow-Origin and include CSP.
	rrHdr := doSettingsReq(t, h, http.MethodGet, "/settings/context", tokAdmin, "", nil, map[string]string{"Accept": "application/json"})
	if _, present := rrHdr.Header()["Access-Control-Allow-Origin"]; present {
		t.Fatal("P3-1: Access-Control-Allow-Origin header must be omitted, not set empty")
	}
	if !strings.Contains(rrHdr.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatal("P3-1: JSON response must carry CSP header")
	}

	// P3-4: Environment-read-only caller is authorized on GET /settings/context.
	envReader := AuthContext{
		PrincipalID: "env-reader-1", TenantID: "tenant-a", EnvironmentID: "env-prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"env-prod"},
		ExplicitAuthorizedTenants: true, ExplicitAuthorizedEnvironments: true,
		Permissions: map[string]bool{PermPlatformSettingsEnvironmentRead: true},
	}
	_ = sessions.RegisterSession("tok-env-reader-01", envReader, now.Add(time.Hour))
	if rr := doSettingsReq(t, h, http.MethodGet, "/settings/context", "tok-env-reader-01", "", nil, map[string]string{"Accept": "application/json"}); rr.Code != http.StatusOK {
		t.Fatalf("P3-4: PermPlatformSettingsEnvironmentRead caller expected 200 on /settings/context, got %d", rr.Code)
	}
}

func TestSettingsDurableSessionPermissionRevocationPersistsAcrossResolvers(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "durable-settings-sessions.json")
	now := time.Now().UTC().Truncate(time.Second)

	r1, err := NewDurableVerifiedSettingsSessionResolver(storePath)
	if err != nil {
		t.Fatalf("open r1: %v", err)
	}
	r1.WithClock(func() time.Time { return now })

	rConcurrent, err := NewDurableVerifiedSettingsSessionResolver(storePath)
	if err != nil {
		t.Fatalf("open rConcurrent: %v", err)
	}
	rConcurrent.WithClock(func() time.Time { return now })

	admin := testAdminAuth("admin-persist", "tenant-a", "env-prod")
	const tok = "tok-settings-persist-rev-01"
	if err := r1.RegisterSession(tok, admin, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Revoke secret management permission on r1; must persist atomically across reopened & concurrent resolvers.
	r1.RevokePermission("admin-persist", "tenant-a", PermSettingsSecretManage)

	// Registering another session must preserve persisted permission overrides.
	other := testAdminAuth("admin-other", "tenant-a", "env-prod")
	if err := r1.RegisterSession("tok-settings-persist-other", other, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("RegisterSession other: %v", err)
	}

	rReopened, err := NewDurableVerifiedSettingsSessionResolver(storePath)
	if err != nil {
		t.Fatalf("reopen rReopened: %v", err)
	}
	rReopened.WithClock(func() time.Time { return now })

	for name, res := range map[string]*VerifiedSettingsSessionResolver{
		"reopened":   rReopened,
		"concurrent": rConcurrent,
	} {
		req := httptest.NewRequest(http.MethodGet, "/settings/secrets", http.NoBody)
		req.Header.Set("Authorization", "Bearer "+tok)
		_, gotAuth, rErr := res.ResolveSettingsSession(req)
		if rErr != nil {
			t.Fatalf("%s ResolveSettingsSession failed: %v", name, rErr)
		}
		if gotAuth.HasPermission(PermSettingsSecretManage) || gotAuth.HasPermission(PermPlatformSettingsSecretRefManage) {
			t.Fatalf("%s resolver resurrected revoked secret-manage permission: %+v", name, gotAuth.Permissions)
		}
		if !gotAuth.HasPermission(PermSettingsSecretReadMetadata) {
			t.Fatalf("%s resolver unexpectedly dropped unrelated read permission", name)
		}
	}

	// Re-granting on rReopened must persist and become visible to rConcurrent.
	rReopened.GrantPermission("admin-persist", "tenant-a", PermSettingsSecretManage)
	reqAfterGrant := httptest.NewRequest(http.MethodGet, "/settings/secrets", http.NoBody)
	reqAfterGrant.Header.Set("Authorization", "Bearer "+tok)
	_, gotAfterGrant, rErr := rConcurrent.ResolveSettingsSession(reqAfterGrant)
	if rErr != nil {
		t.Fatalf("concurrent resolve after grant failed: %v", rErr)
	}
	if !gotAfterGrant.HasPermission(PermSettingsSecretManage) || !gotAfterGrant.HasPermission(PermPlatformSettingsSecretRefManage) {
		t.Fatalf("concurrent resolver did not observe persisted GrantPermission: %+v", gotAfterGrant.Permissions)
	}

	// Non-durable in-memory GrantPermission/RevokePermission and corrupt permission_overrides fail closed.
	mem := NewVerifiedSettingsSessionResolver()
	mem.RevokePermission("u1", "tenant-a", PermSettingsSecretManage)
	mem.GrantPermission("u1", "tenant-a", PermSettingsSecretManage)
	// Invalid scope identifiers on durable resolver are safely ignored without corrupting store.
	r1.RevokePermission("*", "tenant-a", PermSettingsSecretManage)
	r1.GrantPermission("*", "tenant-a", PermSettingsSecretManage)

	for name, badJSON := range map[string]string{
		"bad_scope":  fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"*","tenant_id":"tenant-a","revoked":[%q]}]}`, PermSettingsSecretManage),
		"dup_scope":  fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[%q]},{"principal_id":"u1","tenant_id":"tenant-a","granted":[%q]}]}`, PermSettingsSecretManage, PermSettingsSecretReadMetadata),
		"empty_rev":  `{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[""]}]}`,
		"empty_grnt": `{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","granted":[""]}]}`,
		"conflict":   fmt.Sprintf(`{"schema_version":1,"sessions":[],"permission_overrides":[{"principal_id":"u1","tenant_id":"tenant-a","revoked":[%q],"granted":[%q]}]}`, PermSettingsSecretManage, PermPlatformSettingsSecretRefManage),
	} {
		corruptPath := filepath.Join(t.TempDir(), name+".json")
		if err := os.WriteFile(corruptPath, []byte(badJSON), 0o600); err != nil {
			t.Fatalf("write corrupt %s: %v", name, err)
		}
		if _, err := NewDurableVerifiedSettingsSessionResolver(corruptPath); err == nil {
			t.Fatalf("expected corrupt permission_overrides %s to fail closed", name)
		}
	}

	// L2 P1-2: ApplyLiveOverrides applies live grant/revoke/step-up/offline overrides and fails closed on nil/invalid auth!
	if _, err := (*VerifiedSettingsSessionResolver)(nil).ApplyLiveOverrides(nil, admin); err == nil {
		t.Fatal("nil Settings ApplyLiveOverrides must fail closed")
	}
	if _, err := rReopened.ApplyLiveOverrides(nil, AuthContext{}); err == nil {
		t.Fatal("invalid auth ApplyLiveOverrides must fail closed")
	}
	rReopened.RevokePermission("admin-persist", "tenant-a", PermSettingsSecretManage)
	rReopened.SetStepUp("admin-persist", "tenant-a", true, now, "ev-su-1")
	rReopened.SetOffline("admin-persist", "tenant-a", true)
	liveAdmin, aErr := rReopened.ApplyLiveOverrides(nil, admin)
	if aErr != nil || liveAdmin.HasPermission(PermSettingsSecretManage) || !liveAdmin.StepUpVerified || !liveAdmin.Offline {
		t.Fatalf("ApplyLiveOverrides did not apply revoke/step-up/offline: %v %+v", aErr, liveAdmin)
	}
	rReopened.GrantPermission("admin-persist", "tenant-a", PermSettingsSecretManage)
	liveAdmin2, aErr := rReopened.ApplyLiveOverrides(nil, admin)
	if aErr != nil || !liveAdmin2.HasPermission(PermSettingsSecretManage) {
		t.Fatalf("ApplyLiveOverrides did not apply grant: %v %+v", aErr, liveAdmin2)
	}

	// Codex P2: ResolveActiveAuthForScope recovers persisted active sessions after reopen, intersects concurrent sessions, and fails closed!
	if _, ok := (*VerifiedSettingsSessionResolver)(nil).ResolveActiveAuthForScope(nil, "admin-persist", "tenant-a", "env-prod"); ok {
		t.Fatal("nil Settings ResolveActiveAuthForScope must fail closed")
	}
	if _, ok := rReopened.ResolveActiveAuthForScope(nil, "unknown-user", "tenant-a", "env-prod"); ok {
		t.Fatal("missing Settings ResolveActiveAuthForScope must fail closed")
	}
	recSet, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-persist", "tenant-a", "env-prod")
	if !ok || !recSet.HasPermission(PermSettingsSecretReadMetadata) || !recSet.StepUpVerified || !recSet.Offline {
		t.Fatalf("ResolveActiveAuthForScope expected active reopened perms/step-up/offline: ok=%v %+v", ok, recSet)
	}
	narrowAdmin := NewAuthContext("admin-persist", "tenant-a", PermSettingsSecretReadMetadata).WithEnvironment("env-prod", "env-prod")
	if err := rReopened.RegisterSession("tok-settings-narrow-concurrent", narrowAdmin, now.Add(time.Hour)); err != nil {
		t.Fatalf("register narrow settings session: %v", err)
	}
	rReopened.RevokePermission("admin-persist", "tenant-a", PermSettingsSecretManage)
	interSet, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-persist", "tenant-a", "env-prod")
	if !ok || !interSet.HasPermission(PermSettingsSecretReadMetadata) || interSet.HasPermission(PermSettingsSecretManage) {
		t.Fatalf("Settings ResolveActiveAuthForScope intersection/revocation failed: ok=%v %+v", ok, interSet)
	}
	_ = rReopened.RevokeSession("tok-settings-narrow-concurrent")
	// Exercise AuthorizedEnvironments secondary env match, unauthorized env rejection, and cancelled ctx fail-closed!
	multiEnvAdmin := NewAuthContext("admin-multienv", "tenant-a", PermSettingsSecretReadMetadata).WithEnvironment("env-prod", "env-prod", "env-staging")
	if err := rReopened.RegisterSession("tok-settings-multienv", multiEnvAdmin, now.Add(time.Hour)); err != nil {
		t.Fatalf("register multiEnv session: %v", err)
	}
	if gotME, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-multienv", "tenant-a", "env-staging"); !ok || gotME.EnvironmentID != "env-staging" {
		t.Fatalf("expected secondary AuthorizedEnvironments match for env-staging, got ok=%v %+v", ok, gotME)
	}
	if _, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-multienv", "tenant-a", "env-other"); ok {
		t.Fatal("unauthorized env-other must fail closed")
	}
	rReopened.GrantPermission("admin-multienv", "tenant-a", PermSettingsHealthRead)
	if gotG, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-multienv", "tenant-a", "env-prod"); !ok || !gotG.HasPermission(PermSettingsHealthRead) {
		t.Fatalf("expected granted perm on ResolveActiveAuthForScope: ok=%v %+v", ok, gotG)
	}
	_ = rReopened.RevokeSession("tok-settings-multienv")
	if _, ok := rReopened.ResolveActiveAuthForScope(nil, "admin-multienv", "tenant-a", "env-prod"); ok {
		t.Fatal("revoked session must fail closed")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := rReopened.ResolveActiveAuthForScope(cancelledCtx, "admin-persist", "tenant-a", "env-prod"); ok {
		t.Fatal("cancelled context must fail closed on ResolveActiveAuthForScope")
	}
	if _, err := rReopened.ApplyLiveOverrides(cancelledCtx, admin); err == nil {
		t.Fatal("cancelled context must fail closed on ApplyLiveOverrides")
	}
}
